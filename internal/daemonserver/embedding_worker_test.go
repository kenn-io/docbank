package daemonserver_test

import (
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/daemonservertest"
	"go.kenn.io/docbank/internal/home"
	"go.kenn.io/docbank/internal/modelruntimetest"
	"go.kenn.io/docbank/internal/processing"
	"go.kenn.io/docbank/internal/store"
)

func TestDaemonRecoversSemanticSpaceEmbeddingJob(t *testing.T) {
	var calls atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			http.Error(w, "synthetic expired credential", http.StatusUnauthorized)
			return
		}
		var body struct {
			Input []string `json:"input"`
		}
		if !assert.NoError(t, json.UnmarshalRead(r.Body, &body)) {
			return
		}
		data := make([]map[string]any, len(body.Input))
		for i := range data {
			data[i] = map[string]any{"index": i, "embedding": []float32{1, 2}, "object": "embedding"}
		}
		w.Header().Set("Content-Type", "application/json")
		assert.NoError(t, json.MarshalWrite(w, map[string]any{"data": data, "model": "synthetic-model", "object": "list"}))
	}))
	t.Cleanup(server.Close)
	t.Setenv("DOCBANK_TEST_EMBEDDING_KEY", "synthetic-secret")
	cfg, _ := modelruntimetest.SyntheticLoopbackOpenAIConfig(t, server.URL, "DOCBANK_TEST_EMBEDDING_KEY")
	fingerprint, err := modelruntimetest.PlaintextFingerprint()
	require.NoError(t, err)
	plain := modelruntimetest.PlaintextProcessingConfig(fingerprint)
	cfg.RenditionProfiles, cfg.RetrievalProfiles, cfg.ProcessingProfiles = plain.RenditionProfiles, plain.RetrievalProfiles, plain.ProcessingProfiles
	profile := cfg.ProcessingProfiles["private-text"]
	profile.Embeddings = []string{"semantic"}
	cfg.ProcessingProfiles["private-text"] = profile
	embedding := cfg.EmbeddingProfiles["semantic"]
	embedding.Chunk.Tokenizer = "unicode-runes"
	cfg.EmbeddingProfiles["semantic"] = embedding
	require.NoError(t, cfg.Validate())
	root := t.TempDir()
	layout := home.Layout{Root: root}
	require.NoError(t, layout.Ensure())
	func() {
		catalog, err := store.Open(t.Context(), layout.DBPath())
		require.NoError(t, err)
		defer func() { require.NoError(t, catalog.Close()) }()
		blobs, err := blob.New(store.NewPackCatalog(catalog), layout.BlobsDir())
		require.NoError(t, err)
		defer func() { require.NoError(t, blobs.Close()) }()
		profiles := modelruntimetest.RuntimeProfiles(t, cfg)
		service, err := processing.NewService(t.Context(), processing.ServiceConfig{Catalog: catalog, Blobs: blobs, Gate: api.NewOperationGate(), Profiles: profiles, Principal: "daemon:operator", Scope: "document-processing", SpoolDirectory: layout.BlobTmpDir(), Lifecycle: t.Context()})
		require.NoError(t, err)
		defer func() { require.NoError(t, service.Shutdown(t.Context())) }()
		node := storeFile(t, catalog, blobs, catalog.RootID(), "selected.txt", "a selected document", "text/plain")
		selector := processing.Selector{Profile: "private-text", NodeID: node.ID, ContentVersionID: node.CurrentVersionID}
		plan, err := service.Plan(t.Context(), selector)
		require.NoError(t, err)
		job, err := service.Start(t.Context(), processing.StartRequest{Selector: selector, PlanFingerprint: plan.Fingerprint, Consent: true})
		require.ErrorIs(t, err, processing.ErrEmbeddingAuthorizationHeld)
		require.Len(t, job.EmbeddingJobIDs, 1)
		failed, err := catalog.EmbeddingJobByID(t.Context(), job.EmbeddingJobIDs[0])
		require.NoError(t, err)
		require.Equal(t, "failed", failed.State)
	}()
	require.EqualValues(t, 1, calls.Load())
	daemonservertest.WriteEmbeddingConfig(t, root, cfg)
	t.Setenv("DOCBANK_HOME", root)
	daemonservertest.Start(t)
	daemonservertest.WaitFor(t, root)
	daemonservertest.Settle(t)
	assert.GreaterOrEqual(t, calls.Load(), int64(2), "background recovery must use the service-selected semantic space")
}
