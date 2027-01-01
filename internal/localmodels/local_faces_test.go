package localmodels

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/modelruntime"
	"go.kenn.io/docbank/internal/processing"
	kitdaemon "go.kenn.io/kit/daemon"
	"go.kenn.io/kit/embedlocal"
)

func TestFaceSetupApprovesMissingModelDownload(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", t.TempDir())
	installed := false
	endpoint := func(_ context.Context, opts embedlocal.Options) (string, error) {
		require.Equal(t, embedlocal.FaceModel, opts.Model)
		if !installed {
			return "", embedlocal.ErrNotFound
		}
		return "http://127.0.0.1:12345/v1", nil
	}
	install := func(ctx context.Context, opts embedlocal.InstallOptions) (embedlocal.Installation, error) {
		require.Equal(t, embedlocal.FaceModel, opts.Model)
		approved, err := opts.Confirm(ctx, 1234)
		if err != nil {
			return embedlocal.Installation{}, fmt.Errorf("confirm face download: %w", err)
		}
		if !approved {
			return embedlocal.Installation{}, nil
		}
		installed = true
		return embedlocal.Installation{Executable: "synthetic", DataDir: t.TempDir()}, nil
	}
	origin := func(ctx context.Context, model string, confirm func(context.Context, int64) (bool, error)) (string, error) {
		return modelruntime.LocalEmbeddingOriginWithRuntime(ctx, model, confirm, endpoint, install)
	}
	startup := FaceStartup(origin, nil)
	err := startup(t.Context(), false, 0)
	var changed *processing.FaceDownloadChangedError
	require.ErrorAs(t, err, &changed)
	require.EqualValues(t, 1234, changed.Bytes)
	require.False(t, installed)
	err = startup(t.Context(), false, 1234)
	require.NoError(t, err)
	require.True(t, installed)
}

func TestFaceDownloadReviewDoesNotRemoveInstallStage(t *testing.T) {
	dir := t.TempDir()
	stage := filepath.Join(dir, ".install-stage-synthetic")
	require.NoError(t, os.Mkdir(stage, 0700))
	reviewed, err := faceDownloadBytesInDir(t.Context(), dir)
	if intelMac {
		require.ErrorIs(t, err, processing.ErrBuiltInModelUnsupported)
	} else {
		require.NoError(t, err)
		require.Positive(t, reviewed)
	}
	require.DirExists(t, stage)
}

func TestFaceSetupRestartsOnlyOnRequest(t *testing.T) {
	var stopped int
	old := true
	origin := func(context.Context, string, func(context.Context, int64) (bool, error)) (string, error) {
		if old {
			return "", &embedlocal.RestartRequiredError{PID: 123}
		}
		return "http://localhost", nil
	}
	stop := func(_ context.Context, pid int) error { require.Equal(t, 123, pid); stopped++; old = false; return nil }
	startup := FaceStartup(origin, stop)
	err := startup(t.Context(), false, 0)
	var restart *embedlocal.RestartRequiredError
	require.ErrorAs(t, err, &restart)
	require.Equal(t, 123, restart.PID)
	require.Zero(t, stopped)
	require.NoError(t, startup(t.Context(), true, 0))
	require.Equal(t, 1, stopped)
}

func TestStopOldEmbeddingServerRejectsChangedProcess(t *testing.T) {
	dir := t.TempDir()
	mux := http.NewServeMux()
	mux.Handle(kitdaemon.DefaultPingPath, kitdaemon.NewPingHandler(kitdaemon.PingHandlerOptions{Service: embedlocal.Service, Version: embedlocal.Version}))
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	rec := kitdaemon.NewRuntimeRecord(embedlocal.Service, embedlocal.Version, kitdaemon.Endpoint{Network: kitdaemon.NetworkTCP, Address: server.Listener.Addr().String()})
	store := kitdaemon.RuntimeStore{Dir: dir, Prefix: embedlocal.Service}
	_, err := store.Write(rec)
	require.NoError(t, err)
	require.ErrorContains(t, stopOldEmbeddingServerInDir(t.Context(), dir, rec.PID+1), "changed")
	// An unknown identity cannot authorize signaling even when the PID matches.
	rec.ProcessIdentity, rec.ProcessIdentityV2 = "", ""
	_, err = store.Write(rec)
	require.NoError(t, err)
	require.ErrorContains(t, stopOldEmbeddingServerInDir(t.Context(), dir, rec.PID), "not signaling")
}
