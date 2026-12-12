package main

import (
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/home"
	"go.kenn.io/docbank/internal/processing"
	"go.kenn.io/docbank/internal/store"
	kitdaemon "go.kenn.io/kit/daemon"
	"go.kenn.io/kit/embedlocal"
)

func TestLegacySelectionFailureKeepsSemanticSearch(t *testing.T) {
	homeDir, root := t.TempDir(), t.TempDir()
	t.Setenv("HOME", homeDir)
	t.Setenv("USERPROFILE", homeDir)
	t.Setenv("DOCBANK_HOME", root)
	t.Setenv("DO_NOT_TRACK", "1")
	failed := make(chan struct{})
	var failureOnce sync.Once
	var failBackfill atomic.Bool
	ping := localTextDiscoveryHandler(embedlocal.TextModel)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/embeddings" {
			ping.ServeHTTP(w, r)
			return
		}
		var request struct {
			Input []string `json:"input"`
		}
		if !assert.NoError(t, json.UnmarshalRead(r.Body, &request)) {
			return
		}
		data := make([]map[string]any, len(request.Input))
		for i, input := range request.Input {
			vector := make([]float32, 768)
			if failBackfill.Load() && !strings.HasPrefix(input, "search_query:") {
				vector = make([]float32, 1)
				failureOnce.Do(func() { close(failed) })
			}
			vector[0] = 1
			data[i] = map[string]any{"index": i, "object": "embedding", "embedding": vector}
		}
		w.Header().Set("Content-Type", "application/json")
		assert.NoError(t, json.MarshalWrite(w, map[string]any{"object": "list", "model": embedlocal.TextModel, "data": data}))
	}))
	defer server.Close()
	dir, err := embedlocal.DefaultDir()
	require.NoError(t, err)
	endpoint, err := kitdaemon.ParseEndpoint(server.URL, kitdaemon.ParseEndpointOptions{TCPPolicy: kitdaemon.RequireLoopback})
	require.NoError(t, err)
	_, err = (kitdaemon.RuntimeStore{Dir: dir, Prefix: embedlocal.Service}).Write(kitdaemon.NewRuntimeRecord(embedlocal.Service, embedlocal.Version, endpoint))
	require.NoError(t, err)
	layout := home.Layout{Root: root}
	require.NoError(t, layout.Ensure())
	var profileFingerprint, badVersion string
	var indexedID int64
	func() {
		catalog, err := store.Open(t.Context(), layout.DBPath())
		require.NoError(t, err)
		defer func() { require.NoError(t, catalog.Close()) }()
		blobs, err := blob.New(store.NewPackCatalog(catalog), layout.BlobsDir())
		require.NoError(t, err)
		defer func() { require.NoError(t, blobs.Close()) }()
		cfg, err := localTextCandidate(config.Default(), "local", config.LocalTextProfile, "")
		require.NoError(t, err)
		bundle, err := configureEmbeddingRuntimeBundle(cfg)
		require.NoError(t, err)
		profiles, err := executableProcessingProfiles(cfg, bundle)
		require.NoError(t, err)
		service, err := processing.NewService(t.Context(), processing.ServiceConfig{Catalog: catalog, Blobs: blobs, Gate: api.NewOperationGate(), Profiles: profiles, Principal: "daemon:operator", Scope: "document-processing", SpoolDirectory: layout.BlobTmpDir()})
		require.NoError(t, err)
		defer service.Stop()
		add := func(name, content string) store.Node {
			t.Helper()
			written, err := blobs.WriteDetailedContext(t.Context(), strings.NewReader(content))
			require.NoError(t, err)
			encoding, err := written.EncodingName()
			require.NoError(t, err)
			node, err := catalog.CreateFile(t.Context(), catalog.RootID(), name, written.Hash, written.Size, "text/plain", store.BlobPhysical{Encoding: encoding, StoredBytes: written.StoredSize})
			require.NoError(t, err)
			return node
		}
		indexed := add("indexed.txt", "synthetic needle document")
		indexedID = indexed.ID
		selector := processing.Selector{Profile: config.LocalTextProfile, NodeID: indexed.ID, ContentVersionID: indexed.CurrentVersionID}
		plan, err := service.Plan(t.Context(), selector)
		require.NoError(t, err)
		_, err = service.Start(t.Context(), processing.StartRequest{Selector: selector, PlanFingerprint: plan.Fingerprint, Consent: true})
		require.NoError(t, err)
		profileFingerprint = plan.ProfileFingerprint
		badVersion = add("broken.txt", "broken synthetic document").CurrentVersionID
		active, err := service.ProfileConsentActive(t.Context(), config.LocalTextProfile)
		require.NoError(t, err)
		require.True(t, active)
	}()
	require.NoError(t, saveLocalText(root, config.LocalTextConfig{Profile: config.LocalTextProfile, Server: "local"}))
	failBackfill.Store(true)
	stop, _ := startServeReady(t)
	defer stop()
	wakeDaemon(t)
	select {
	case <-failed:
	case <-time.After(10 * time.Second):
		t.Fatal("legacy backfill did not reach the invalid embedding")
	}
	settleDaemon(t)
	catalog, err := store.Open(t.Context(), layout.DBPath())
	require.NoError(t, err)
	jobs, err := catalog.EmbeddingJobsForVersionProfile(t.Context(), badVersion, profileFingerprint)
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	require.Equal(t, "failed", jobs[0].State)
	require.Equal(t, store.EmbeddingFailureInvalidResponse, jobs[0].FailureCode)
	require.NoError(t, catalog.Close())
	connection, err := daemonconn.Ensure(t.Context())
	require.NoError(t, err)
	defer func() { require.NoError(t, connection.Close()) }()
	result, err := connection.SearchDocuments(t.Context(), api.DocumentSearchRequest{Profile: config.LocalTextProfile, Query: "needle", Mode: "semantic", Limit: 10, Scope: &api.DocumentSearchScope{Kind: "all_live"}})
	require.NoError(t, err)
	require.Equal(t, "semantic", result.ActualMode)
	require.NotEmpty(t, result.Results)
	require.Equal(t, indexedID, result.Results[0].NodeID)
}
