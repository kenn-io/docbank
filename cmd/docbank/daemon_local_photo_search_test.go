package main

import (
	"context"
	"errors"
	"fmt"
	"image/color"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/kenn-io/kennembed/embedserver"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document/media/mediatest"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/daemonservertest"
	"go.kenn.io/docbank/internal/localmodels"
	"go.kenn.io/docbank/internal/modelruntimetest"
	kitdaemon "go.kenn.io/kit/daemon"
	"go.kenn.io/kit/embedclient"
	"go.kenn.io/kit/embedconfig"
	"go.kenn.io/kit/embedlocal"
)

type photoSearchBackend struct {
	images  atomic.Int64
	indexed chan struct{}
}

func (b *photoSearchBackend) Encode(_ context.Context, _ int, inputs []embedclient.Input) ([][]float32, error) {
	vectors := make([][]float32, len(inputs))
	for i, input := range inputs {
		vectors[i] = make([]float32, 768)
		if input.Role == embedconfig.RoleDocument {
			if b.images.Add(1) == 1 {
				close(b.indexed)
			}
		}
		if strings.Contains(input.Text, "unrelated") {
			vectors[i][1] = 1
		} else {
			vectors[i][0] = 1
		}
	}
	return vectors, nil
}

func TestDaemonLocalPhotoSearchLifecycle(t *testing.T) {
	homeDir, root := t.TempDir(), t.TempDir()
	t.Setenv("HOME", homeDir)
	t.Setenv("USERPROFILE", homeDir)
	t.Setenv("DOCBANK_HOME", root)
	t.Setenv("DO_NOT_TRACK", "1")
	require.NoError(t, localmodels.SaveTextChoice(root, config.LocalTextConfig{Profile: config.LocalTextProfile, Server: "local"}))

	backend := &photoSearchBackend{indexed: make(chan struct{})}
	embed := embedserver.Handler(backend, []string{config.LocalPhotosModelID})
	discovery := modelruntimetest.LocalTextDiscoveryHandler(config.LocalPhotosModelID)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/ping" || r.URL.Path == "/v1/models" {
			discovery.ServeHTTP(w, r)
			return
		}
		embed.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	dir, err := embedlocal.DefaultDir()
	require.NoError(t, err)
	endpoint, err := kitdaemon.ParseEndpoint(server.URL, kitdaemon.ParseEndpointOptions{TCPPolicy: kitdaemon.RequireLoopback})
	require.NoError(t, err)
	_, err = (kitdaemon.RuntimeStore{Dir: dir, Prefix: embedlocal.Service}).Write(kitdaemon.NewRuntimeRecord(embedlocal.Service, embedlocal.Version, endpoint))
	require.NoError(t, err)

	started, release := make(chan struct{}), make(chan struct{})
	oldInstall, oldResolve := localmodels.InstallPhotoRuntime, localmodels.ResolvePhotoRuntimeModel
	localmodels.InstallPhotoRuntime = func(ctx context.Context, opts embedlocal.InstallOptions) (embedlocal.Installation, error) {
		if _, err := opts.Confirm(ctx, 100); err != nil {
			return embedlocal.Installation{}, fmt.Errorf("confirm download: %w", err)
		}
		close(started)
		select {
		case <-release:
			return embedlocal.Installation{Executable: "synthetic", DataDir: dir}, nil
		case <-ctx.Done():
			return embedlocal.Installation{}, ctx.Err()
		}
	}
	localmodels.ResolvePhotoRuntimeModel = func(_ context.Context, _ embedlocal.Installation, offline bool) (string, error) {
		if offline {
			return "", errors.New("not installed")
		}
		return config.LocalPhotosModelID, nil
	}
	t.Cleanup(func() { localmodels.InstallPhotoRuntime, localmodels.ResolvePhotoRuntimeModel = oldInstall, oldResolve })
	stop := daemonservertest.Start(t)
	defer stop()
	client, err := daemonconn.Ensure(t.Context())
	require.NoError(t, err)
	defer func() { require.NoError(t, client.Close()) }()
	photo := filepath.Join(t.TempDir(), "synthetic.jpg")
	require.NoError(t, os.WriteFile(photo, mediatest.JPEG(64, 64, color.White), 0600))
	_, err = runCLI(t, "add", photo, "--dest", "/photos")
	require.NoError(t, err)
	daemonservertest.Settle(t)
	search := func(text string) api.PhotoBrowsePage {
		page, err := client.BrowsePhotoAlbum(t.Context(), api.PhotoBrowseRequest{Query: api.QueryPayload(`{"mode":"semantic","text":"` + text + `"}`)})
		require.NoError(t, err)
		return page
	}
	first := search("synthetic")
	require.Len(t, first.Items, 1)
	require.Equal(t, "models_starting", first.FallbackReason)
	<-started
	require.Zero(t, backend.images.Load())
	close(release)
	<-backend.indexed
	daemonservertest.Settle(t)
	daemonservertest.Wake(t)
	daemonservertest.Settle(t)
	matched := search("matching")
	require.Equal(t, "semantic", matched.ActualMode)
	require.Len(t, matched.Items, 1)
	require.Empty(t, search("unrelated").Items)
	require.NoError(t, client.Close())
	stop()
	restarted, finishRestart := make(chan struct{}), make(chan struct{})
	localmodels.InstallPhotoRuntime = func(ctx context.Context, _ embedlocal.InstallOptions) (embedlocal.Installation, error) {
		close(restarted)
		select {
		case <-finishRestart:
			return embedlocal.Installation{Executable: "synthetic", DataDir: dir}, nil
		case <-ctx.Done():
			return embedlocal.Installation{}, ctx.Err()
		}
	}
	defer close(finishRestart)
	daemonservertest.Start(t)
	client, err = daemonconn.Ensure(t.Context())
	require.NoError(t, err)
	matched = search("matching")
	<-restarted
	require.Equal(t, "semantic", matched.ActualMode)
	require.Empty(t, matched.FallbackReason)
	require.Len(t, matched.Items, 1)
}
