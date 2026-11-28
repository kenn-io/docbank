package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"image/color"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/apiclient"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/home"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/kit/embedclient"
	"go.kenn.io/kit/embedserver"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/media"
	"go.kenn.io/docbank/document/media/mediatest"
	"go.kenn.io/docbank/document/voyage"
	"go.kenn.io/docbank/document/voyage/voyagetest"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/processing"
)

func TestLocalTextServerPairsMedia(t *testing.T) {
	cfg := localTextSourceConfig(t, "http://127.0.0.1:12345", "source-revision", "prefix-free", "DOCBANK_TEST_SOURCE_KEY")
	media := cfg.EmbeddingProfiles["semantic"]
	media.InputKind = string(document.EmbeddingInputOriginalFile)
	media.MaxInputTokens = 0
	media.Chunk = config.EmbeddingChunkConfig{}
	media.Runtime = new(*media.Runtime)
	media.Runtime.AdapterContract = voyageEmbeddingAdapter
	cfg.EmbeddingProfiles["media"] = media
	recipe := cfg.ProcessingProfiles["archive"]
	recipe.Embeddings = append(recipe.Embeddings, "media")
	cfg.ProcessingProfiles["archive"] = recipe
	target := processing.LocalTextTarget{Server: "auto", EmbeddingServer: "http://127.0.0.1:12345/api/v1/servers/example", EmbeddingModel: "gemini-embedding-2", EmbeddingDimensions: 2}
	candidate, retained, err := localTextServerCandidate(cfg, target, "archive")
	require.NoError(t, err)
	require.Contains(t, candidate.ProcessingProfiles["archive"].Embeddings, "media-kit")
	require.Equal(t, "media", candidate.EmbeddingProfiles["media-kit"].Runtime.MediaFallbackBinding)
	require.Contains(t, retained, "archive: media over 20 MiB, six PDF pages, or two minutes remains with Voyage and supports export only")
	target.EmbeddingModel = "text-model"
	candidate, retained, err = localTextServerCandidate(cfg, target, "archive")
	require.NoError(t, err)
	require.NotContains(t, candidate.ProcessingProfiles["archive"].Embeddings, "media-kit")
	require.Contains(t, retained, "archive: media stays with its provider for this text-only model")
}

func TestLocalTextServerMovesKitMedia(t *testing.T) {
	cfg := localTextSourceConfig(t, "http://127.0.0.1:12345", "source-revision", "prefix-free", "DOCBANK_TEST_SOURCE_KEY")
	media := cfg.EmbeddingProfiles["semantic"]
	media.InputKind = string(document.EmbeddingInputOriginalFile)
	media.MaxInputTokens = 0
	media.Chunk = config.EmbeddingChunkConfig{}
	media, err := serverEmbedding(media, processing.LocalTextTarget{EmbeddingServer: "http://127.0.0.1:12345/v1", EmbeddingModel: "gemini-embedding-2", EmbeddingDimensions: 2}, true, "")
	require.NoError(t, err)
	cfg.EmbeddingProfiles["media"] = media
	recipe := cfg.ProcessingProfiles["archive"]
	recipe.Rendition = ""
	recipe.Embeddings = []string{"media"}
	cfg.ProcessingProfiles["archive"] = recipe
	target := processing.LocalTextTarget{EmbeddingServer: "http://127.0.0.1:12346/v1", EmbeddingModel: "gemini-embedding-2", EmbeddingDimensions: 2}
	candidate, _, err := localTextServerCandidate(cfg, target, "archive")
	require.NoError(t, err)
	require.Equal(t, target.EmbeddingServer, candidate.EmbeddingProfiles["media"].Embedder.BaseURL)
	require.Empty(t, candidate.EmbeddingProfiles["media"].Runtime.MediaFallbackBinding)

}

func TestLocalTextServerKeepsContextualText(t *testing.T) {
	cfg := localTextSourceConfig(t, "http://127.0.0.1:12345", "source-revision", "prefix-free", "DOCBANK_TEST_SOURCE_KEY")
	p := cfg.EmbeddingProfiles["semantic"]
	p.Model = "voyage-context-4"
	cfg.EmbeddingProfiles["semantic"] = p
	target := processing.LocalTextTarget{EmbeddingServer: "http://127.0.0.1:12345/v1", EmbeddingModel: "gemini-embedding-2", EmbeddingDimensions: 2}
	_, retained, err := localTextServerCandidate(cfg, target, "archive")
	require.ErrorIs(t, err, processing.ErrProfileNotConfigured)
	require.Contains(t, retained, "archive: contextual text stays with its provider")
}

func TestLocalTextServerRestoreUnavailable(t *testing.T) {
	bin := buildDocbank(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", os.Getenv("HOME"))
	t.Setenv("DO_NOT_TRACK", "1")
	root := t.TempDir()
	t.Setenv("DOCBANK_HOME", root)
	require.NoError(t, saveLocalText(root, config.LocalTextConfig{Profiles: []string{config.LocalTextProfile}, EmbeddingServer: "http://127.0.0.1:12345/embeddings", EmbeddingModel: "gemini-embedding-2", EmbeddingDimensions: 2}))
	t.Cleanup(func() { _, _ = daemonconn.Stop(context.Background(), root) })
	output, err := exec.CommandContext(t.Context(), bin, "daemon", "start").CombinedOutput()
	require.NoError(t, err, string(output))
	waitForDaemon(t, root)
}

type serverTestBackend struct{}

func (serverTestBackend) Encode(_ context.Context, dims int, inputs []embedclient.Input) ([][]float32, error) {
	vectors := make([][]float32, len(inputs))
	for i := range inputs {
		vectors[i] = make([]float32, dims)
		vectors[i][0] = 1
	}
	return vectors, nil
}

func addSyntheticVoyageMedia(t *testing.T, root string, cfg config.Config) config.Config {
	t.Helper()
	p := cfg.EmbeddingProfiles["semantic"]
	p.InputKind = string(document.EmbeddingInputOriginalFile)
	p.Model, p.Dimensions = voyage.DefaultModel, voyage.DefaultDimension
	p.DescriptorID = voyage.EmbeddingProviderID
	p.DocumentFormatter, p.QueryFormatter = voyage.EmbeddingDocumentFormatterV1, voyage.EmbeddingQueryFormatterV1
	p.CompatibilityID = "voyage/test-space/v1"
	p.ModelInput = config.EmbeddingModelInputConfig{Profile: "custom/v1", CompatibilityID: p.CompatibilityID, Document: config.EmbeddingModelInputEncoderConfig{Mode: "document", Template: "{{content}}"}, Query: config.EmbeddingModelInputEncoderConfig{Mode: "query", Template: "{{content}}"}}
	p.Chunk, p.MaxInputTokens = config.EmbeddingChunkConfig{}, 0
	p.MaxInputBytes, p.MaxBatchItems, p.MaxResponseBytes = 1<<20, 8, 1<<20
	p.TrustBoundary = string(document.EmbeddingTrustHostedProvider)
	p.Runtime = new(*p.Runtime)
	p.Runtime.AdapterContract, p.Runtime.Endpoint = voyageEmbeddingAdapter, voyage.DefaultEndpoint
	p.Runtime.DeploymentEpoch, p.Runtime.ProviderRevisionHeader = "", ""
	p.Runtime.MaxRequestBytes = voyage.MaxRequestBytes
	p.Runtime.AllowedCIDRs = []string{"0.0.0.0/0", "::/0"}
	p.Runtime.CapabilityManifest = filepath.Join(root, "voyage-capabilities.json")
	policy, err := voyage.NewPolicy(voyage.PolicyConfig{Model: p.Model, Dimension: p.Dimensions, Media: media.Policy{MaxBytes: p.MaxInputBytes, AllowStill: true, AllowVideo: true}, MaxBatchItems: p.MaxBatchItems, MaxRequestBytes: p.Runtime.MaxRequestBytes, MaxResponseBytes: p.MaxResponseBytes})
	require.NoError(t, err)
	manifest, err := voyagetest.SyntheticManifest(policy)
	require.NoError(t, err)
	f, err := os.Create(p.Runtime.CapabilityManifest)
	require.NoError(t, err)
	require.NoError(t, voyage.EncodeCapabilityManifest(f, manifest))
	require.NoError(t, f.Close())
	p.Runtime.ModelRevision, err = voyage.DirectFileModelRevision(policy, manifest)
	require.NoError(t, err)
	cfg.EmbeddingProfiles["media"] = p
	input, err := cfg.EmbeddingModelInput("media")
	require.NoError(t, err)
	provider := voyageRuntimeProfile(p, input)
	provider.Mode, provider.Policy, provider.CapabilityManifest = voyage.EmbeddingModeDirectFile, policy, manifest
	provider, err = finalizeVoyageEmbeddingDescriptor(provider)
	require.NoError(t, err)
	p.DescriptorFingerprint = provider.Descriptor.Fingerprint
	cfg.EmbeddingProfiles["media"] = p
	recipe := cfg.ProcessingProfiles["archive"]
	recipe.Rendition = ""
	recipe.Embeddings = []string{"media"}
	recipe.RetainSanitizedMarkdown = false
	recipe.RetainProviderMarkdown = false
	cfg.ProcessingProfiles["photos"] = recipe
	return cfg
}

func TestLocalTextServerDaemonRestart(t *testing.T) {
	bin := buildDocbank(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", os.Getenv("HOME"))
	t.Setenv("DO_NOT_TRACK", "1")
	t.Setenv("DOCBANK_TEST_SOURCE_KEY", "synthetic")
	server := httptest.NewServer(http.StripPrefix("/api/v1/servers/example", embedserver.Handler(serverTestBackend{}, []string{"gemini-embedding-2"})))
	defer server.Close()
	root := t.TempDir()
	t.Setenv("DOCBANK_HOME", root)
	cfg := localTextSourceConfig(t, "http://127.0.0.1:12345", "source-revision", "prefix-free", "DOCBANK_TEST_SOURCE_KEY")
	cfg = addSyntheticVoyageMedia(t, root, cfg)
	unused := cfg.ProcessingProfiles["archive"]
	unused.ConsentFingerprint = fmt.Sprintf("%x", sha256.Sum256([]byte("unused-consent")))
	cfg.ProcessingProfiles["unused"] = unused
	writeDaemonEmbeddingConfig(t, root, cfg)
	configPath := filepath.Join(root, "config.toml")
	configData, err := os.ReadFile(configPath)
	require.NoError(t, err)
	require.Contains(t, string(configData), "[embedding_profiles.media.runtime]\n")
	configData = bytes.Replace(configData, []byte("[embedding_profiles.media.runtime]\n"), []byte(fmt.Sprintf("[embedding_profiles.media.runtime]\ncapability_manifest = %q\n", cfg.EmbeddingProfiles["media"].Runtime.CapabilityManifest)), 1)
	require.NoError(t, os.WriteFile(configPath, configData, 0600))
	start := func() {
		output, err := exec.CommandContext(t.Context(), bin, "daemon", "start").CombinedOutput()
		require.NoError(t, err, string(output))
	}
	stop := func() { _, err := daemonconn.Stop(context.Background(), root); require.NoError(t, err) }
	t.Cleanup(func() { _, _ = daemonconn.Stop(context.Background(), root) })
	start()
	waitForDaemon(t, root)
	connection, err := daemonconn.Ensure(t.Context())
	require.NoError(t, err)
	layout, err := home.Resolve()
	require.NoError(t, err)
	catalog, err := store.Open(t.Context(), layout.DBPath())
	require.NoError(t, err)
	rootID := catalog.RootID()
	require.NoError(t, catalog.Close())
	for _, item := range []struct{ name, mime, profile, content string }{
		{"before.txt", "text/plain", "archive", "existing text"},
		{"before.png", "image/png", "photos", string(mediatest.PNG(16, 16, color.White))},
	} {
		hash := fmt.Sprintf("%x", sha256.Sum256([]byte(item.content)))
		receipt, err := connection.Upload(t.Context(), rootID, item.name, item.mime, hash, int64(len(item.content)), strings.NewReader(item.content))
		require.NoError(t, err)
		selector := api.ProcessingSelector{Profile: item.profile, NodeID: receipt.Node.ID, ContentVersionID: receipt.Node.CurrentVersionID}
		review, err := connection.API().PlanDocumentProcessing(t.Context(), &apiclient.PlanDocumentProcessingRequestOptions{Body: &api.ProcessingPlanRequest{Selector: selector}})
		require.NoError(t, err)
		_, err = connection.API().GrantDocumentProcessingConsent(t.Context(), &apiclient.GrantDocumentProcessingConsentRequestOptions{Body: &api.ProcessingConsentGrantRequest{Selector: selector, PlanFingerprint: review.Fingerprint}})
		require.NoError(t, err)
	}
	body := &api.LocalTextPlanRequest{Server: "auto", EmbeddingServer: server.URL + "/api/v1/servers/example", EmbeddingModel: "gemini-embedding-2", EmbeddingDimensions: 2}
	plan, err := connection.API().PlanLocalText(t.Context(), &apiclient.PlanLocalTextRequestOptions{Body: body})
	require.NoError(t, err)
	require.Len(t, plan.Profiles, 2, "%+v", plan)
	require.NoError(t, connection.Close())
	output, err := exec.CommandContext(t.Context(), bin, "processing", "local", "--embedding-server", body.EmbeddingServer, "--embedding-model", body.EmbeddingModel, "--embedding-dimensions", "2").CombinedOutput()
	require.NoError(t, err, string(output))
	t.Logf("terminal output:\n%s", output)
	require.Contains(t, string(output), "profile:     archive")
	require.Contains(t, string(output), "profile:     photos")
	require.Contains(t, string(output), "photos: media over 20 MiB, six PDF pages, or two minutes remains with Voyage and supports export only")
	choice, err := readLocalText(root)
	require.NoError(t, err)
	require.Equal(t, []string{"archive", "photos"}, choice.Profiles)
	waitForDaemon(t, root)
	connection, err = daemonconn.Ensure(t.Context())
	require.NoError(t, err)
	text := "lease renewal document"
	hash := fmt.Sprintf("%x", sha256.Sum256([]byte(text)))
	_, err = connection.Upload(t.Context(), rootID, "new.txt", "text/plain", hash, int64(len(text)), strings.NewReader(text))
	require.NoError(t, err)
	imageData := mediatest.PNG(16, 16, color.Black)
	imageHash := fmt.Sprintf("%x", sha256.Sum256(imageData))
	imageReceipt, err := connection.Upload(t.Context(), rootID, "image.png", "image/png", imageHash, int64(len(imageData)), bytes.NewReader(imageData))
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		result, err := connection.SearchDocuments(t.Context(), api.DocumentSearchRequest{Profile: "photos", Query: "image", Mode: "semantic", Limit: 5, Scope: &api.DocumentSearchScope{Kind: "all_live"}})
		if err == nil {
			for _, item := range result.Results {
				if item.NodeID == imageReceipt.Node.ID {
					return true
				}
			}
		}
		return false
	}, 20*time.Second, 100*time.Millisecond)
	require.Eventually(t, func() bool {
		result, err := connection.SearchDocuments(t.Context(), api.DocumentSearchRequest{Profile: "archive", Query: "lease renewal", Mode: "semantic", Limit: 2, Scope: &api.DocumentSearchScope{Kind: "all_live"}})
		return err == nil && len(result.Results) > 0
	}, 20*time.Second, 100*time.Millisecond)
	reject := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	defer reject.Close()
	rejectBody := &api.LocalTextPlanRequest{Server: "auto", EmbeddingServer: reject.URL, EmbeddingModel: body.EmbeddingModel, EmbeddingDimensions: body.EmbeddingDimensions}
	rejectPlan, err := connection.API().PlanLocalText(t.Context(), &apiclient.PlanLocalTextRequestOptions{Body: rejectBody})
	require.NoError(t, err)
	_, err = connection.API().ApplyLocalText(t.Context(), &apiclient.ApplyLocalTextRequestOptions{Body: &api.LocalTextApplyRequest{Server: rejectBody.Server, EmbeddingServer: rejectBody.EmbeddingServer, EmbeddingModel: rejectBody.EmbeddingModel, EmbeddingDimensions: rejectBody.EmbeddingDimensions, PlanFingerprint: rejectPlan.Fingerprint, Consent: true}})
	require.ErrorContains(t, err, "embedding server is unavailable")
	after, err := readLocalText(root)
	require.NoError(t, err)
	require.Equal(t, choice, after)
	require.NoError(t, connection.Close())
	stop()
	choice.Profiles = append(choice.Profiles, "removed")
	require.NoError(t, saveLocalText(root, choice))
	start()
	waitForDaemon(t, root)
}

func TestLocalTextServerFlags(t *testing.T) {
	for _, args := range [][]string{
		{"--embedding-server", "http://example.test"},
		{"--embedding-server", "http://example.test", "--embedding-model", "model", "--embedding-dimensions", "2", "--server", "auto"},
	} {
		cmd := newProcessingLocalCommand()
		cmd.SetArgs(args)
		require.Error(t, cmd.Execute())
	}
}
