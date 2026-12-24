package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/BurntSushi/toml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/config"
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
	writeDaemonEmbeddingConfig(t, root, cfg)
	t.Setenv("DOCBANK_HOME", root)
	startServe(t)
	waitForDaemon(t, root)
	settleDaemon(t)
	assert.GreaterOrEqual(t, calls.Load(), int64(2), "background recovery must use the service-selected semantic space")
}

func TestStartEmbeddingWorkerIfReadySkipsMissingBindings(t *testing.T) {
	starter := &fakeEmbeddingJobStarter{}
	built := false
	err := startEmbeddingWorkerIfReady(starter, embeddingReady(false), func() (embeddingJobRunner, error) {
		built = true
		return embeddingRunnerFunc(func(context.Context) error { return nil }), nil
	})
	require.NoError(t, err)
	assert.False(t, built)
	assert.Empty(t, starter.name)
}

func TestStartEmbeddingWorkerIfReadyUsesSupervisorCancellation(t *testing.T) {
	starter := &fakeEmbeddingJobStarter{}
	err := startEmbeddingWorkerIfReady(starter, embeddingReady(true), func() (embeddingJobRunner, error) {
		return embeddingRunnerFunc(func(ctx context.Context) error {
			<-ctx.Done()
			return ctx.Err()
		}), nil
	})
	require.NoError(t, err)
	assert.Equal(t, "process:embeddings", starter.name)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, starter.run(ctx), context.Canceled)

	want := errors.New("synthetic configuration failure")
	err = startEmbeddingWorkerIfReady(&fakeEmbeddingJobStarter{}, embeddingReady(true), func() (embeddingJobRunner, error) {
		return nil, want
	})
	require.ErrorIs(t, err, want)
}

type embeddingReady bool

func (ready embeddingReady) Ready() bool { return bool(ready) }

type fakeEmbeddingJobStarter struct {
	name string
	run  func(context.Context) error
}

func (starter *fakeEmbeddingJobStarter) StartWorker(name string, run func(context.Context) error) error {
	starter.name, starter.run = name, run
	return nil
}

type embeddingRunnerFunc func(context.Context) error

func (run embeddingRunnerFunc) Run(ctx context.Context) error { return run(ctx) }

func writeDaemonEmbeddingConfig(t *testing.T, root string, cfg config.Config) {
	t.Helper()
	require.NoError(t, modelruntimetest.WriteDaemonASRConfig(root, cfg))
	var encoded bytes.Buffer
	profiles := maps.Clone(cfg.EmbeddingProfiles)
	for name, p := range profiles {
		p.Runtime, p.Embedder = nil, nil
		profiles[name] = p
	}
	require.NoError(t, toml.NewEncoder(&encoded).Encode(map[string]any{"embedding_profiles": profiles}))
	for name, p := range cfg.EmbeddingProfiles {
		if e := p.Embedder; e != nil {
			fmt.Fprintf(&encoded, "[embedding_profiles.%s.embedder]\n", name)
			require.NoError(t, toml.NewEncoder(&encoded).Encode(map[string]any{
				"base_url": e.BaseURL, "model": e.Model, "dims": e.Dims, "fingerprint_salt": e.FingerprintSalt,
				"batch_size": e.BatchSize, "timeout_seconds": e.TimeoutSeconds, "api_key": e.APIKey,
			}))
		}
		runtime := p.Runtime
		fmt.Fprintf(&encoded, "[embedding_profiles.%s.runtime]\n", name)
		require.NoError(t, toml.NewEncoder(&encoded).Encode(map[string]any{
			"adapter_contract": runtime.AdapterContract, "endpoint": runtime.Endpoint, "model_revision": runtime.ModelRevision, "deployment_epoch": runtime.DeploymentEpoch, "provider_revision_header": runtime.ProviderRevisionHeader,
			"request_timeout": runtime.RequestTimeout.Std().String(), "max_request_bytes": runtime.MaxRequestBytes, "allowed_cidrs": runtime.AllowedCIDRs, "proxy_mode": runtime.ProxyMode,
			"connect_timeout": runtime.ConnectTimeout.Std().String(), "keep_alive": runtime.KeepAlive.Std().String(), "tls_handshake_timeout": runtime.TLSHandshakeTimeout.Std().String(),
		}))
	}
	file, err := os.OpenFile(filepath.Join(root, "config.toml"), os.O_APPEND|os.O_WRONLY, 0o600)
	require.NoError(t, err)
	_, err = file.Write(encoded.Bytes())
	require.NoError(t, err)
	require.NoError(t, file.Close())
}
