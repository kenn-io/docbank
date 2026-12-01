package main

import (
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/document/media/mediatest"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/apiclient"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/daemonconn"
)

func TestDaemonWatchTranscriptEmbeddingConsent(t *testing.T) {
	asr := newDaemonDoclingServer(t)
	var embeddingCalls atomic.Int64
	embedder := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		embeddingCalls.Add(1)
		var request struct {
			Input []string `json:"input"`
		}
		if !assert.NoError(t, json.UnmarshalRead(r.Body, &request)) {
			return
		}
		assert.Contains(t, strings.Join(request.Input, " "), "Telescope delivery")
		data := make([]map[string]any, len(request.Input))
		for i := range data {
			data[i] = map[string]any{"index": i, "embedding": []float32{1, 2}, "object": "embedding"}
		}
		w.Header().Set("Content-Type", "application/json")
		assert.NoError(t, json.MarshalWrite(w, map[string]any{"data": data, "model": "synthetic-model", "object": "list"}))
	}))
	t.Cleanup(embedder.Close)
	const embeddingKey = "DOCBANK_TEST_WATCH_EMBEDDING_KEY"
	embeddingConfig, _ := syntheticLoopbackOpenAIConfig(t, embedder.URL, embeddingKey)
	cfg, _ := doclingASRProcessingConfig(t, asr.URL())
	cfg.EmbeddingProfiles = embeddingConfig.EmbeddingProfiles
	cfg.CredentialBindings["semantic"] = embeddingConfig.CredentialBindings["semantic"]
	embedding := cfg.EmbeddingProfiles["semantic"]
	embedding.Chunk.Tokenizer = "unicode-runes"
	cfg.EmbeddingProfiles["semantic"] = embedding
	profile := cfg.ProcessingProfiles["asr"]
	profile.Embeddings = []string{"semantic"}
	cfg.ProcessingProfiles["asr"] = profile
	inbox := t.TempDir()
	cfg.Server.APIKey = daemonASRAPIKey
	cfg.Watches = []config.WatchConfig{{Name: "audio", Source: inbox, Destination: "/audio",
		Profiles: config.WatchProfiles{"audio_video": "asr"}, CaptureOnChange: true,
		SettleTime: config.Duration(time.Second), ScanInterval: config.Duration(time.Hour)}}
	require.NoError(t, cfg.Validate())
	root := t.TempDir()
	writeDaemonEmbeddingConfig(t, root, cfg)
	t.Setenv("DOCBANK_HOME", root)
	t.Setenv("DOCBANK_TEST_DOCLING_KEY", daemonASRProviderKey)
	t.Setenv(embeddingKey, "synthetic-embedding-key")
	startServe(t)
	daemon := daemonconn.New("http://"+waitForDaemon(t, root).Address, cfg.Server.APIKey)
	t.Cleanup(func() { require.NoError(t, daemon.Close()) })

	seed := filepath.Join(t.TempDir(), "review.wav")
	require.NoError(t, os.WriteFile(seed, mediatest.WAV(), 0600))
	_, err := runCLI(t, "add", seed, "--dest", "/review")
	require.NoError(t, err)
	node, err := daemon.API().ResolvePath(t.Context(), &apiclient.ResolvePathRequestOptions{
		Query: &apiclient.ResolvePathQuery{Path: "/review/review.wav"},
	})
	require.NoError(t, err)
	selector := api.ProcessingSelector{NodeID: node.ID, ContentVersionID: node.CurrentVersionID, Profile: "asr"}
	preview := func() *api.ProcessingPlan {
		t.Helper()
		plan, err := daemon.API().PlanDocumentProcessing(t.Context(), &apiclient.PlanDocumentProcessingRequestOptions{
			Body: &api.ProcessingPlanRequest{Selector: selector},
		})
		require.NoError(t, err)
		require.NotNil(t, plan.WatchEmbeddingConsent)
		return plan
	}
	grantBuild := func(plan *api.ProcessingPlan) {
		t.Helper()
		_, err := daemon.API().GrantDocumentProcessingConsent(t.Context(), &apiclient.GrantDocumentProcessingConsentRequestOptions{
			Body: &api.ProcessingConsentGrantRequest{Selector: selector, PlanFingerprint: plan.Fingerprint},
		})
		require.NoError(t, err)
	}
	plan := preview()
	require.Equal(t, "required", plan.WatchEmbeddingConsent.State)
	grantBuild(plan)
	require.NoError(t, os.WriteFile(filepath.Join(inbox, "memo.wav"), mediatest.WAV(), 0600))
	settleDaemon(t)
	require.EqualValues(t, 1, asr.submissions.Load())
	require.Zero(t, embeddingCalls.Load(), "build consent permits transcription alone")

	args := []string{"processing", "consent-watch-embeddings", "/review/review.wav", "--profile", "asr", "--plan-fingerprint", plan.WatchEmbeddingConsent.Fingerprint}
	_, err = runCLI(t, args...)
	require.ErrorContains(t, err, "--consent is required")
	_, err = runCLI(t, append(args, "--consent")...)
	require.NoError(t, err)
	settleDaemon(t)
	require.Positive(t, embeddingCalls.Load(), "opt-in picks up the published transcript")
	require.EqualValues(t, 1, asr.submissions.Load(), "backfill reuses the transcript")
	require.Equal(t, "active", preview().WatchEmbeddingConsent.State)

	_, err = daemon.API().RevokeDocumentProcessingConsent(t.Context())
	require.NoError(t, err)
	grantBuild(plan)
	plan = preview()
	require.Equal(t, "active", plan.ConsentState)
	require.Equal(t, "revoked", plan.WatchEmbeddingConsent.State)
}

func TestDaemonRejectsWatchProfileWithoutRuntime(t *testing.T) {
	for _, tc := range []struct {
		name    string
		profile string
		routes  map[string]string
	}{
		{name: "single", profile: "documents"},
		{name: "mapped", routes: map[string]string{"document": "documents", "audio_video": "asr"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, _ := mistralOCRProcessingConfig(t)
			profile := cfg.RenditionProfiles["documents"]
			profile.Runtime = nil
			cfg.RenditionProfiles["documents"] = profile
			asr, _ := doclingASRProcessingConfig(t, "http://127.0.0.1:1")
			cfg.RenditionProfiles["asr"] = asr.RenditionProfiles["asr"]
			cfg.ProcessingProfiles["asr"] = asr.ProcessingProfiles["asr"]
			cfg.Watches = []config.WatchConfig{{Name: "inbox", Source: t.TempDir(), Destination: "/inbox", Profile: tc.profile, Profiles: tc.routes, CaptureOnChange: true, SettleTime: config.Duration(time.Second), ScanInterval: config.Duration(time.Second)}}
			require.NoError(t, cfg.Validate())
			root := t.TempDir()
			require.NoError(t, writeDaemonASRConfig(root, cfg))
			t.Setenv("DOCBANK_HOME", root)
			require.ErrorContains(t, runServe(t.Context()), `watch "inbox" profile "documents" has no executable runtime`)
		})
	}
}

func TestDaemonWatchMediaProfilesAdmitImports(t *testing.T) {
	// Terminal provider responses preserve the durable admission evidence without
	// depending on a provider implementation or advancing a retry clock.
	var mu sync.Mutex
	received := make(map[string][]string)
	provider := func(profile string) *httptest.Server {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if err := r.ParseMultipartForm(1 << 20); err != nil {
				http.Error(w, "invalid multipart source", http.StatusBadRequest)
				return
			}
			defer func() { assert.NoError(t, r.MultipartForm.RemoveAll()) }()
			files := r.MultipartForm.File["files"]
			if len(files) != 1 {
				http.Error(w, "expected one source", http.StatusBadRequest)
				return
			}
			mu.Lock()
			received[profile] = append(received[profile], files[0].Filename)
			mu.Unlock()
			http.Error(w, "synthetic terminal rejection", http.StatusBadRequest)
		}))
		t.Cleanup(server.Close)
		return server
	}
	docs := provider("documents")
	audio := provider("asr")
	cfg, _ := doclingDocumentProcessingConfig(t, docs.URL)
	asr, _ := doclingASRProcessingConfig(t, audio.URL)
	cfg.RenditionProfiles["asr"] = asr.RenditionProfiles["asr"]
	cfg.ProcessingProfiles["asr"] = asr.ProcessingProfiles["asr"]
	for _, name := range []string{"documents", "asr"} {
		profile := cfg.RenditionProfiles[name]
		profile.DiscloseFilename = true
		cfg.RenditionProfiles[name] = profile
	}
	inbox := t.TempDir()
	cfg.Server.APIKey = daemonASRAPIKey
	cfg.Watches = []config.WatchConfig{{Name: "mixed", Source: inbox, Destination: "/mixed", Profiles: map[string]string{"document": "documents", "audio_video": "asr"}, CaptureOnChange: true, SettleTime: config.Duration(time.Second), ScanInterval: config.Duration(time.Hour)}}
	require.NoError(t, cfg.Validate())
	root := t.TempDir()
	require.NoError(t, writeDaemonASRConfig(root, cfg))
	t.Setenv("DOCBANK_TEST_DOCLING_KEY", daemonASRProviderKey)
	t.Setenv("DOCBANK_HOME", root)
	startServe(t)
	record := waitForDaemon(t, root)
	daemon := daemonconn.New("http://"+record.Address, cfg.Server.APIKey)
	t.Cleanup(func() { require.NoError(t, daemon.Close()) })
	sources := []struct {
		name, profile string
		content       []byte
	}{
		{"report.pdf", "documents", mediatest.PDF()},
		{"memo.wav", "asr", mediatest.WAV()},
	}
	// Grant both profile consents using sources outside the watched inbox.
	for _, source := range sources {
		path := filepath.Join(t.TempDir(), source.name)
		require.NoError(t, os.WriteFile(path, source.content, 0600))
		_, err := runCLI(t, "add", path, "--dest", "/consent")
		require.NoError(t, err)
		node, err := daemon.API().ResolvePath(t.Context(), &apiclient.ResolvePathRequestOptions{Query: &apiclient.ResolvePathQuery{Path: "/consent/" + source.name}})
		require.NoError(t, err)
		selector := api.ProcessingSelector{NodeID: node.ID, ContentVersionID: node.CurrentVersionID, Profile: source.profile}
		plan, err := daemon.API().PlanDocumentProcessing(t.Context(), &apiclient.PlanDocumentProcessingRequestOptions{Body: &api.ProcessingPlanRequest{Selector: selector}})
		require.NoError(t, err)
		_, err = daemon.API().GrantDocumentProcessingConsent(t.Context(), &apiclient.GrantDocumentProcessingConsentRequestOptions{Body: &api.ProcessingConsentGrantRequest{Selector: selector, PlanFingerprint: plan.Fingerprint}})
		require.NoError(t, err)
	}
	for _, source := range sources {
		require.NoError(t, os.WriteFile(filepath.Join(inbox, source.name), source.content, 0600))
	}
	settleDaemon(t)
	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, map[string][]string{"documents": {"report.pdf"}, "asr": {"memo.wav"}}, received)
}

func TestWatchProfileNames(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name    string
		watches []config.WatchConfig
		want    []string
	}{
		{name: "single profile", watches: []config.WatchConfig{{Profile: "docling"}}, want: []string{"docling"}},
		{
			name: "deduplicate and sort across watches",
			watches: []config.WatchConfig{
				{Profile: "docling"},
				{Profiles: map[string]string{"document": "docling", "audio_video": "asr", "image": "docling"}},
			},
			want: []string{"asr", "docling"},
		},
		{name: "empty names", watches: []config.WatchConfig{{}, {Profiles: map[string]string{"document": ""}}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, watchProfileNames(tt.watches))
		})
	}
}
