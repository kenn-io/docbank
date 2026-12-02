package main

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"image/color"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/media/mediatest"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/apiclient"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/processing"
	kitdaemon "go.kenn.io/kit/daemon"
	"go.kenn.io/kit/embedclient"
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
		if opts.Confirm == nil {
			return embedlocal.Installation{}, errors.New("download needs approval")
		}
		approved, err := opts.Confirm(ctx, 1234)
		require.NoError(t, err)
		require.True(t, approved)
		installed = true
		return embedlocal.Installation{Executable: "synthetic", DataDir: t.TempDir()}, nil
	}
	origin := func(ctx context.Context, model string, confirm func(context.Context, int64) (bool, error)) (string, error) {
		return localEmbeddingOriginWithRuntime(ctx, model, confirm, endpoint, install)
	}
	_, err := origin(t.Context(), embedlocal.FaceModel, nil)
	require.ErrorContains(t, err, "download needs approval")
	require.False(t, installed)
	require.NoError(t, faceSetupStartup(origin, nil)(t.Context(), false, 1234))
	require.True(t, installed)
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
	startup := faceSetupStartup(origin, stop)
	require.Error(t, startup(t.Context(), false, 0))
	require.Zero(t, stopped)
	require.NoError(t, startup(t.Context(), true, 0))
	require.Equal(t, 1, stopped)
}

func seedFaceBundle(t *testing.T, dir string) string {
	t.Helper()
	bundle := filepath.Join(dir, "bin", "v0.48.2-face.7")
	require.NoError(t, os.MkdirAll(bundle, 0700))
	files := []string{"kennembed", "libonnxruntime.so.1.23.2"}
	if runtime.GOOS == "darwin" {
		files = []string{"kennembed", "libonnxruntime.1.23.2.dylib"}
	}
	if runtime.GOOS == "windows" {
		files = []string{"kennembed.exe", "onnxruntime.dll", "msvcp140.dll", "msvcp140_1.dll", "vcruntime140.dll", "vcruntime140_1.dll"}
	}
	for _, name := range files {
		require.NoError(t, os.WriteFile(filepath.Join(bundle, name), []byte("synthetic"), 0700))
	}
	return filepath.Join(bundle, files[0])
}

func TestFaceDownloadReviewTracksVerifiedCache(t *testing.T) {
	dir := t.TempDir()
	executable := seedFaceBundle(t, dir)
	modelDir := filepath.Join(dir, embedlocal.FaceModel, "af6d057c9b0ec4071d4c49c80e3539258798b609")
	require.NoError(t, os.MkdirAll(modelDir, 0700))
	corrupt, err := os.Create(filepath.Join(modelDir, "yunet.onnx"))
	require.NoError(t, err)
	require.NoError(t, corrupt.Truncate(232589))
	require.NoError(t, corrupt.Close())
	advisory, err := embedlocal.Inspect(t.Context(), embedlocal.Options{DataDir: dir, Model: embedlocal.FaceModel, SkipOllama: true})
	require.NoError(t, err)
	reviewed, err := faceDownloadBytesInDir(t.Context(), dir)
	require.NoError(t, err)
	require.Equal(t, advisory.DownloadBytes+232589, reviewed)
	// The helper bundle disappears after review; the installer must stop before downloading.
	require.NoError(t, os.Remove(executable))
	origin := func(ctx context.Context, _ string, confirm func(context.Context, int64) (bool, error)) (string, error) {
		_, err := embedlocal.Install(ctx, embedlocal.InstallOptions{DataDir: dir, Model: embedlocal.FaceModel, Confirm: confirm})
		if err != nil {
			return "", fmt.Errorf("install embeddings: %w", err)
		}
		return "", nil
	}
	err = faceSetupStartup(origin, nil)(t.Context(), false, reviewed)
	require.ErrorIs(t, err, processing.ErrPlanChanged)
	updated, err := faceDownloadBytesInDir(t.Context(), dir)
	require.NoError(t, err)
	require.Greater(t, updated, reviewed)
}

func TestFaceSetupRouteRefreshesChangedDownload(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("DO_NOT_TRACK", "1")
	root := t.TempDir()
	t.Setenv("DOCBANK_HOME", root)
	dir, err := embedlocal.DefaultDir()
	require.NoError(t, err)
	executable := seedFaceBundle(t, dir)
	startServe(t)
	record := waitForDaemon(t, root)
	client := daemonconn.New("http://"+record.Address, record.Metadata["api_key"])
	defer func() { require.NoError(t, client.Close()) }()
	plan, err := client.API().PlanFaces(t.Context())
	require.NoError(t, err)
	require.False(t, *plan.Enabled)
	require.NoError(t, os.Remove(executable))
	_, err = client.API().ApplyFaces(t.Context(), &apiclient.ApplyFacesRequestOptions{Body: &api.FaceSetupApplyRequest{PlanFingerprint: plan.Fingerprint, Consent: true, DownloadBytes: *plan.DownloadBytes}})
	require.Error(t, err)
	status, ok := daemonconn.ResponseStatus(err)
	require.True(t, ok)
	require.Equal(t, http.StatusConflict, status)
	updated, err := client.API().PlanFaces(t.Context())
	require.NoError(t, err)
	require.False(t, *updated.Enabled)
	require.Greater(t, *updated.DownloadBytes, *plan.DownloadBytes)
}

func TestFacesCLIKeepsReviewedFingerprint(t *testing.T) {
	homeDir := t.TempDir()
	t.Setenv("HOME", homeDir)
	t.Setenv("USERPROFILE", homeDir)
	first, changed := strings.Repeat("a", 64), strings.Repeat("b", 64)
	plans := 0
	var applied api.FaceSetupApplyRequest
	setupFakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "POST /api/v1/processing/faces/plans":
			plans++
			fingerprint := first
			if plans > 1 {
				fingerprint = changed
			}
			assert.NoError(t, json.MarshalWrite(w, api.LocalTextPlan{Fingerprint: fingerprint, DownloadBytes: new(int64)}))
		case "POST /api/v1/processing/faces/setup":
			if !assert.NoError(t, json.UnmarshalRead(r.Body, &applied)) {
				return
			}
			w.WriteHeader(http.StatusConflict)
			assert.NoError(t, json.MarshalWrite(w, api.Error{Status: http.StatusConflict, Code: "processing_plan_changed", Detail: "processing plan changed"}))
		default:
			http.NotFound(w, r)
		}
	})
	server := httptest.NewServer(localTextDiscoveryHandler(embedlocal.FaceModel))
	t.Cleanup(server.Close)
	dir, err := embedlocal.DefaultDir()
	require.NoError(t, err)
	endpoint, err := kitdaemon.ParseEndpoint(server.URL, kitdaemon.ParseEndpointOptions{TCPPolicy: kitdaemon.RequireLoopback})
	require.NoError(t, err)
	_, err = (kitdaemon.RuntimeStore{Dir: dir, Prefix: embedlocal.Service}).Write(kitdaemon.NewRuntimeRecord(embedlocal.Service, embedlocal.Version, endpoint))
	require.NoError(t, err)
	_, err = runCLI(t, "processing", "faces")
	require.Error(t, err)
	require.Equal(t, 2, plans)
	require.Equal(t, first, applied.PlanFingerprint)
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
	require.ErrorContains(t, stopOldEmbeddingServerInDir(t.Context(), dir, rec.PID), "recorded process identity")
}

func TestServeFaceSuggestionsFollowSetupAndRestart(t *testing.T) {
	homeDir := t.TempDir()
	t.Setenv("HOME", homeDir)
	t.Setenv("USERPROFILE", homeDir)
	t.Setenv("DO_NOT_TRACK", "1")
	root := t.TempDir()
	t.Setenv("DOCBANK_HOME", root)
	server := httptest.NewServer(localTextDiscoveryHandler(embedlocal.FaceModel))
	t.Cleanup(server.Close)
	dir, err := embedlocal.DefaultDir()
	require.NoError(t, err)
	endpoint, err := kitdaemon.ParseEndpoint(server.URL, kitdaemon.ParseEndpointOptions{TCPPolicy: kitdaemon.RequireLoopback})
	require.NoError(t, err)
	_, err = (kitdaemon.RuntimeStore{Dir: dir, Prefix: embedlocal.Service}).Write(kitdaemon.NewRuntimeRecord(embedlocal.Service, embedlocal.Version, endpoint))
	require.NoError(t, err)

	stop := startServe(t)
	record := waitForDaemon(t, root)
	client := daemonconn.New("http://"+record.Address, record.Metadata["api_key"])
	list, err := client.API().ListJobs(t.Context())
	require.NoError(t, err)
	for _, job := range list.Items {
		require.NotEqual(t, "process:face-suggestions", job.Name)
	}
	plan, err := client.API().PlanFaces(t.Context())
	require.NoError(t, err)
	// Repeated setup must succeed when the worker is already registered.
	for range 2 {
		_, err = client.API().ApplyFaces(t.Context(), &apiclient.ApplyFacesRequestOptions{Body: &api.FaceSetupApplyRequest{PlanFingerprint: plan.Fingerprint, Consent: true, DownloadBytes: *plan.DownloadBytes}})
		require.NoError(t, err)
	}
	list, err = client.API().ListJobs(t.Context())
	require.NoError(t, err)
	index := slices.IndexFunc(list.Items, func(job api.Job) bool { return job.Name == "process:face-suggestions" })
	require.NotEqual(t, -1, index)
	require.Equal(t, "running", list.Items[index].Status)

	stop()
	startServe(t)
	record = waitForDaemon(t, root)
	client = daemonconn.New("http://"+record.Address, record.Metadata["api_key"])
	list, err = client.API().ListJobs(t.Context())
	require.NoError(t, err)
	index = slices.IndexFunc(list.Items, func(job api.Job) bool { return job.Name == "process:face-suggestions" })
	require.NotEqual(t, -1, index)
	require.Equal(t, "running", list.Items[index].Status)
}
func TestServeFaceSuggestionsRegisteredAfterRestoreWithVectorHeads(t *testing.T) {
	homeDir := t.TempDir()
	t.Setenv("HOME", homeDir)
	t.Setenv("USERPROFILE", homeDir)
	t.Setenv("DO_NOT_TRACK", "1")
	root := t.TempDir()
	t.Setenv("DOCBANK_HOME", root)
	repo := filepath.Join(t.TempDir(), "repo")
	require.NoError(t, os.WriteFile(filepath.Join(root, "config.toml"), []byte("[backup]\nrepo = "+strconv.Quote(filepath.ToSlash(repo))+"\n"), 0o600))
	discovery := localTextDiscoveryHandler(embedlocal.FaceModel)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/faces" {
			discovery.ServeHTTP(w, r)
			return
		}
		var request embedclient.FaceRequest
		if !assert.NoError(t, json.UnmarshalRead(r.Body, &request)) {
			return
		}
		response := embedclient.FaceResponse{Model: embedclient.FaceModel, Revision: embedclient.FaceRevision, Recipe: embedclient.FaceRecipe, Data: make([]embedclient.FaceResult, len(request.Boxes))}
		for i := range response.Data {
			response.Data[i].Index = i
			response.Data[i].Embedding = make([]float32, 512)
			response.Data[i].Embedding[0] = 1
		}
		assert.NoError(t, json.MarshalWrite(w, response))
	}))
	t.Cleanup(server.Close)
	dir, err := embedlocal.DefaultDir()
	require.NoError(t, err)
	endpoint, err := kitdaemon.ParseEndpoint(server.URL, kitdaemon.ParseEndpointOptions{TCPPolicy: kitdaemon.RequireLoopback})
	require.NoError(t, err)
	_, err = (kitdaemon.RuntimeStore{Dir: dir, Prefix: embedlocal.Service}).Write(kitdaemon.NewRuntimeRecord(embedlocal.Service, embedlocal.Version, endpoint))
	require.NoError(t, err)
	stop := startServe(t)
	record := waitForDaemon(t, root)
	client := daemonconn.New("http://"+record.Address, record.Metadata["api_key"])
	plan, err := client.API().PlanFaces(t.Context())
	require.NoError(t, err)
	require.Equal(t, "local-faces", plan.Profile)
	_, err = client.API().ApplyFaces(t.Context(), &apiclient.ApplyFacesRequestOptions{Body: &api.FaceSetupApplyRequest{PlanFingerprint: plan.Fingerprint, Consent: true, DownloadBytes: *plan.DownloadBytes}})
	require.NoError(t, err)
	require.NoError(t, client.Close())
	stop()
	stop = startServe(t)
	record = waitForDaemon(t, root)
	client = daemonconn.New("http://"+record.Address, record.Metadata["api_key"])
	photo := filepath.Join(t.TempDir(), "faces.jpg")
	require.NoError(t, os.WriteFile(photo, mediatest.JPEG(1024, 768, color.White), 0o600))
	_, err = runCLI(t, "add", photo, "--dest", "/photos")
	require.NoError(t, err)
	node, err := client.API().ResolvePath(t.Context(), &apiclient.ResolvePathRequestOptions{Query: &apiclient.ResolvePathQuery{Path: "/photos/faces.jpg"}})
	require.NoError(t, err)
	for _, x := range []float64{.1, .6} {
		_, err = client.CreatePhotoFace(t.Context(), node.CurrentVersionID, api.CreatePhotoFaceRequest{FaceID: uuid.New().String(), Box: &document.FaceBox{X: x, Y: .1, Width: .2, Height: .3}})
		require.NoError(t, err)
	}
	for range 3 {
		wakeDaemon(t)
		settleDaemon(t)
	}
	require.NoError(t, client.Close())
	stop()
	stop = startServe(t)
	record = waitForDaemon(t, root)
	client = daemonconn.New("http://"+record.Address, record.Metadata["api_key"])
	for range 3 {
		wakeDaemon(t)
		settleDaemon(t)
	}
	require.NoError(t, client.Close())
	wakeDaemon(t)
	settleDaemon(t)
	_, err = runCLI(t, "backup", "init")
	require.NoError(t, err)
	_, err = runCLI(t, "backup", "create", "--jobs", "1")
	require.NoError(t, err)
	restoredRoot := filepath.Join(t.TempDir(), "restored")
	_, err = runCLI(t, "backup", "restore", "--target", restoredRoot, "--jobs", "1")
	require.NoError(t, err)

	stop()
	t.Setenv("DOCBANK_HOME", restoredRoot)
	stop = startServe(t)
	record = waitForDaemon(t, restoredRoot)
	client = daemonconn.New("http://"+record.Address, record.Metadata["api_key"])
	jobs, err := client.API().ListJobs(t.Context())
	require.NoError(t, err)
	require.Equal(t, "running", requireJob(t, *jobs, "process:face-suggestions").Status)
	require.NoError(t, client.Close())
	stop()
}
