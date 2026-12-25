package main

import (
	"crypto/sha256"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/apiclient"
	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/config"

	"go.kenn.io/docbank/internal/home"
	"go.kenn.io/docbank/internal/processing"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/kit/embedlocal"
)

func TestSavedLocalTextRevocationSkipsMigration(t *testing.T) {
	homeDir, root := t.TempDir(), t.TempDir()
	t.Setenv("HOME", homeDir)
	t.Setenv("USERPROFILE", homeDir)
	t.Setenv("DOCBANK_HOME", root)
	t.Setenv("DO_NOT_TRACK", "1")
	var requests atomic.Int64
	var embeddings atomic.Int64
	discovery := localTextDiscoveryHandler(embedlocal.Granite30MModel)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Method != http.MethodPost || r.URL.Path != "/v1/embeddings" {
			discovery.ServeHTTP(w, r)
			return
		}
		embeddings.Add(1)
		var req struct {
			Model string   `json:"model"`
			Input []string `json:"input"`
		}
		if !assert.NoError(t, json.UnmarshalRead(r.Body, &req)) {
			return
		}
		dimensions := 768
		if req.Model == embedlocal.Granite30MModel {
			dimensions = 384
		}
		data := make([]map[string]any, len(req.Input))
		for i := range data {
			vector := make([]float32, dimensions)
			vector[0] = 1
			data[i] = map[string]any{"index": i, "object": "embedding", "embedding": vector}
		}
		w.Header().Set("Content-Type", "application/json")
		assert.NoError(t, json.MarshalWrite(w, map[string]any{"object": "list", "model": req.Model, "data": data}))
	}))
	defer server.Close()
	registerLocalRuntime(t, server.URL)
	layout := home.Layout{Root: root}
	require.NoError(t, layout.Ensure())
	catalog, err := store.Open(t.Context(), layout.DBPath())
	require.NoError(t, err)
	blobs, err := blob.New(store.NewPackCatalog(catalog), layout.BlobsDir())
	require.NoError(t, err)
	cfg, err := localTextCandidate(config.Default(), "local", config.LocalTextProfile, embedlocal.TextModel)
	require.NoError(t, err)
	profiles := runtimeProfiles(t, cfg)
	service, err := processing.NewService(t.Context(), processing.ServiceConfig{Catalog: catalog, Blobs: blobs, Gate: api.NewOperationGate(), Profiles: profiles, Principal: "daemon:operator", Scope: "document-processing", SpoolDirectory: layout.BlobTmpDir()})
	require.NoError(t, err)
	_, err = service.RevokeConsent(t.Context())
	require.NoError(t, err)
	service.Stop()
	require.NoError(t, blobs.Close())
	require.NoError(t, catalog.Close())
	require.NoError(t, saveLocalText(root, config.LocalTextConfig{Profile: config.LocalTextProfile, Server: "local"}))
	stop, _ := startServeReady(t)
	defer stop()
	settleDaemon(t)
	connection := daemonClient(t)
	defer func() { require.NoError(t, connection.Close()) }()
	status, err := connection.API().GetLocalTextStatus(t.Context())
	require.NoError(t, err)
	require.False(t, status.Active)
	require.Zero(t, requests.Load())

	// Renewing consent indexes later imports without a restart.
	const text = "synthetic import"
	catalog, err = store.Open(t.Context(), layout.DBPath())
	require.NoError(t, err)
	rootID := catalog.RootID()
	require.NoError(t, catalog.Close())
	receipt, err := connection.Upload(t.Context(), rootID, "new.txt", "text/plain", fmt.Sprintf("%x", sha256.Sum256([]byte(text))), int64(len(text)), strings.NewReader(text))
	require.NoError(t, err)
	selector := api.ProcessingSelector{Profile: config.LocalTextProfile, NodeID: receipt.Node.ID, ContentVersionID: receipt.Node.CurrentVersionID}
	review, err := connection.API().PlanDocumentProcessing(t.Context(), &apiclient.PlanDocumentProcessingRequestOptions{Body: &api.ProcessingPlanRequest{Selector: selector}})
	require.NoError(t, err)
	_, err = connection.API().GrantDocumentProcessingConsent(t.Context(), &apiclient.GrantDocumentProcessingConsentRequestOptions{Body: &api.ProcessingConsentGrantRequest{Selector: selector, PlanFingerprint: review.Fingerprint}})
	require.NoError(t, err)
	settleDaemon(t)
	require.Positive(t, embeddings.Load(), "the import was never sent for indexing")
}
