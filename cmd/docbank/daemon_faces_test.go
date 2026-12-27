package main

import (
	"encoding/json/v2"
	"image/color"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/media/mediatest"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/apiclient"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/daemonservertest"
	"go.kenn.io/docbank/internal/modelruntimetest"
	"go.kenn.io/kit/embedclient"
	"go.kenn.io/kit/embedlocal"
)

func TestServeFaceSuggestionsRegisteredAfterRestoreWithVectorHeads(t *testing.T) {
	modelruntimetest.IsolateUserHome(t)
	t.Setenv("DO_NOT_TRACK", "1")
	root := t.TempDir()
	t.Setenv("DOCBANK_HOME", root)
	repo := filepath.Join(t.TempDir(), "repo")
	require.NoError(t, os.WriteFile(filepath.Join(root, "config.toml"), []byte("[backup]\nrepo = "+strconv.Quote(filepath.ToSlash(repo))+"\n"), 0o600))
	discovery := modelruntimetest.LocalTextDiscoveryHandler(embedlocal.FaceModel)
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
	modelruntimetest.RegisterLocalRuntime(t, server.URL)
	stop := daemonservertest.Start(t)
	record := daemonservertest.WaitFor(t, root)
	client := daemonconn.New("http://"+record.Address, record.Metadata["api_key"])
	plan, err := client.API().PlanFaces(t.Context())
	require.NoError(t, err)
	require.Equal(t, "local-faces", plan.Profile)
	_, err = client.API().ApplyFaces(t.Context(), &apiclient.ApplyFacesRequestOptions{Body: &api.FaceSetupApplyRequest{PlanFingerprint: plan.Fingerprint, Consent: true}})
	require.NoError(t, err)
	require.NoError(t, client.Close())
	stop()
	stop = daemonservertest.Start(t)
	record = daemonservertest.WaitFor(t, root)
	client = daemonconn.New("http://"+record.Address, record.Metadata["api_key"])
	photo := filepath.Join(t.TempDir(), "faces.jpg")
	require.NoError(t, os.WriteFile(photo, mediatest.JPEG(1024, 768, color.White), 0o600))
	mustCLI(t, "add", photo, "--dest", "/photos")
	node := daemonservertest.ResolveNode(t, client, "/photos/faces.jpg")
	for _, x := range []float64{.1, .6} {
		_, err = client.CreatePhotoFace(t.Context(), node.CurrentVersionID, api.CreatePhotoFaceRequest{FaceID: uuid.New().String(), Box: &document.FaceBox{X: x, Y: .1, Width: .2, Height: .3}})
		require.NoError(t, err)
	}
	for range 3 {
		daemonservertest.Wake(t)
		daemonservertest.Settle(t)
	}
	require.NoError(t, client.Close())
	stop()
	stop = daemonservertest.Start(t)
	record = daemonservertest.WaitFor(t, root)
	client = daemonconn.New("http://"+record.Address, record.Metadata["api_key"])
	for range 3 {
		daemonservertest.Wake(t)
		daemonservertest.Settle(t)
	}
	require.NoError(t, client.Close())
	daemonservertest.Wake(t)
	daemonservertest.Settle(t)
	mustCLI(t, "backup", "init")
	mustCLI(t, "backup", "create", "--jobs", "1")
	restoredRoot := filepath.Join(t.TempDir(), "restored")
	mustCLI(t, "backup", "restore", "--target", restoredRoot, "--jobs", "1")

	stop()
	t.Setenv("DOCBANK_HOME", restoredRoot)
	stop = daemonservertest.Start(t)
	record = daemonservertest.WaitFor(t, restoredRoot)
	client = daemonconn.New("http://"+record.Address, record.Metadata["api_key"])
	jobs, err := client.API().ListJobs(t.Context())
	require.NoError(t, err)
	require.Equal(t, "running", requireJob(t, *jobs, "process:face-suggestions").Status)
	require.NoError(t, client.Close())
	stop()
}
