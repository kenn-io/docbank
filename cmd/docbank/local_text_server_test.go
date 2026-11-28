package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"image/color"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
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
	"go.kenn.io/docbank/document/openaicompat"
	"go.kenn.io/docbank/document/voyage"
	"go.kenn.io/docbank/document/voyage/voyagetest"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/processing"
)

func TestLocalTextServerCandidate(t *testing.T) {
	cfg := localTextSourceConfig(t, "http://127.0.0.1:12345", "source-revision", "prefix-free", "DOCBANK_TEST_SOURCE_KEY")
	target := processing.LocalTextTarget{Server: "auto", EmbeddingServer: "http://127.0.0.1:12345/api/v1/servers/example", EmbeddingModel: "gemini-embedding-2", EmbeddingDimensions: 2}
	candidate, _, err := localTextServerCandidate(cfg, target, "archive")
	require.NoError(t, err)
	require.NoError(t, candidate.Validate())
	_, err = configureEmbeddingRuntimeBundle(candidate)
	require.NoError(t, err)
}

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
	require.Contains(t, retained, "archive: Voyage media stays with its provider for this text-only model")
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

	media.Runtime.MediaFallbackBinding = "voyage"
	cfg.EmbeddingProfiles["media"] = media
	voyageMedia := cfg.EmbeddingProfiles["semantic"]
	voyageMedia.InputKind = string(document.EmbeddingInputOriginalFile)
	voyageMedia.Chunk, voyageMedia.MaxInputTokens = config.EmbeddingChunkConfig{}, 0
	voyageMedia.Runtime = new(*voyageMedia.Runtime)
	voyageMedia.Runtime.AdapterContract = voyageEmbeddingAdapter
	cfg.EmbeddingProfiles["voyage"] = voyageMedia
	recipe.Embeddings = []string{"semantic", "voyage", "media"}
	cfg.ProcessingProfiles["archive"] = recipe
	candidate, retained, err := localTextServerCandidate(cfg, target, "archive")
	require.NoError(t, err)
	require.Equal(t, recipe.Embeddings, candidate.ProcessingProfiles["archive"].Embeddings)
	require.Equal(t, "voyage", candidate.EmbeddingProfiles["media"].Runtime.MediaFallbackBinding)
	require.Equal(t, target.EmbeddingServer, candidate.EmbeddingProfiles["media"].Embedder.BaseURL)
	require.NotEmpty(t, retained)
	target.EmbeddingModel = "text-model"
	candidate, retained, err = localTextServerCandidate(cfg, target, "archive")
	require.NoError(t, err)
	require.Equal(t, media.Embedder.BaseURL, candidate.EmbeddingProfiles["media"].Embedder.BaseURL)
	require.Contains(t, retained, "archive: Kit media stays with its provider for this text-only model")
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

func TestLocalTextServerCommand(t *testing.T) {
	bin := buildDocbank(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", os.Getenv("HOME"))
	t.Setenv("DO_NOT_TRACK", "1")
	root := t.TempDir()
	t.Setenv("DOCBANK_HOME", root)
	server := httptest.NewServer(http.StripPrefix("/api/v1/servers/example", embedserver.Handler(serverTestBackend{}, []string{"gemini-embedding-2"})))
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	t.Cleanup(func() { _, _ = daemonconn.Stop(context.Background(), root) })
	data, err := exec.CommandContext(ctx, bin, "daemon", "start").CombinedOutput()
	require.NoError(t, err, string(data))
	before := waitForDaemon(t, root)
	reject := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	defer reject.Close()
	data, err = exec.CommandContext(ctx, bin, "processing", "local", "--embedding-server", reject.URL, "--embedding-model", "gemini-embedding-2", "--embedding-dimensions", "2").CombinedOutput()
	require.Error(t, err, string(data))
	require.Contains(t, string(data), "embedding server is unavailable")
	choice, err := readLocalText(root)
	require.NoError(t, err)
	require.Empty(t, choice.EmbeddingServer)
	data, err = exec.CommandContext(ctx, bin, "processing", "local", "--embedding-server", server.URL+"/api/v1/servers/example", "--embedding-model", "gemini-embedding-2", "--embedding-dimensions", "2").CombinedOutput()
	require.NoError(t, err, string(data))
	output := string(data)
	t.Logf("terminal output:\n%s", output)
	require.Contains(t, output, "profile:     local-text")
	require.Contains(t, output, "Switched to the embedding server.")
	choice, err = readLocalText(root)
	require.NoError(t, err)
	require.Equal(t, []string{config.LocalTextProfile}, choice.Profiles)
	require.NotEqual(t, before.PID, waitForDaemon(t, root).PID)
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

type failingMediaBackend struct{ text, media atomic.Bool }

func (b *failingMediaBackend) Encode(ctx context.Context, dims int, inputs []embedclient.Input) ([][]float32, error) {
	for _, input := range inputs {
		if input.MediaType != "" {
			b.media.Store(true)
			return nil, errors.New("synthetic media failure")
		}
		if input.Role == "document" {
			b.text.Store(true)
		}
	}
	return (serverTestBackend{}).Encode(ctx, dims, inputs)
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
	t.Setenv("DOCBANK_TEST_SERVER_KEY", "synthetic")
	handler := embedserver.Handler(serverTestBackend{}, []string{"gemini-embedding-2"})
	server := httptest.NewServer(http.StripPrefix("/api/v1/servers/example", handler))
	defer server.Close()
	oldServer := httptest.NewServer(embedserver.Handler(serverTestBackend{}, []string{"gemini-embedding-2"}))
	defer oldServer.Close()
	root := t.TempDir()
	t.Setenv("DOCBANK_HOME", root)
	cfg := localTextSourceConfig(t, "http://127.0.0.1:12345", "source-revision", "prefix-free", "DOCBANK_TEST_SOURCE_KEY")
	cfg = addSyntheticVoyageMedia(t, root, cfg)
	kitMedia, err := serverEmbedding(cfg.EmbeddingProfiles["media"], processing.LocalTextTarget{EmbeddingServer: oldServer.URL, EmbeddingModel: "gemini-embedding-2", EmbeddingDimensions: 2}, true, "")
	require.NoError(t, err)
	kitMedia.Runtime.Anonymous = false
	cfg.EmbeddingProfiles["kit_media"] = kitMedia
	cfg.CredentialBindings["embedding-server"] = config.CredentialBindingConfig{EnvironmentVariable: "DOCBANK_TEST_SERVER_KEY"}
	resolved, err := cfg.EmbeddingProfile("kit_media")
	require.NoError(t, err)
	input, err := cfg.EmbeddingModelInput("kit_media")
	require.NoError(t, err)
	descriptor, _, err := finalizeOpenAIEmbeddingDescriptor(openaicompat.Profile{API: resolved.Embedder.API, Origin: resolved.Runtime.Endpoint, Descriptor: config.EmbeddingDescriptor(resolved, input), ModelInput: input, SecretBinding: resolved.CredentialBinding, DeploymentEpoch: resolved.Runtime.DeploymentEpoch, RequestTimeout: resolved.Runtime.RequestTimeout.Std(), MaxBatchItems: resolved.MaxBatchItems, MaxInputBytes: resolved.MaxInputBytes, MaxRequestBytes: resolved.Runtime.MaxRequestBytes, MaxResponseBytes: resolved.MaxResponseBytes, EgressPolicy: providerEgressPolicy(resolved.Runtime.ProviderEgressConfig)})
	require.NoError(t, err)
	kitMedia.DescriptorFingerprint = descriptor.Fingerprint
	cfg.EmbeddingProfiles["kit_media"] = kitMedia
	kitRecipe := cfg.ProcessingProfiles["photos"]
	kitRecipe.Embeddings = []string{"kit_media"}
	cfg.ProcessingProfiles["kit_photos"] = kitRecipe
	unused := cfg.ProcessingProfiles["archive"]
	unused.ConsentFingerprint = fmt.Sprintf("%x", sha256.Sum256([]byte("unused-consent")))
	cfg.ProcessingProfiles["unused"] = unused
	writeDaemonEmbeddingConfig(t, root, cfg)
	configPath := filepath.Join(root, "config.toml")
	configData, err := os.ReadFile(configPath)
	require.NoError(t, err)
	require.Contains(t, string(configData), "[embedding_profiles.media.runtime]\n")
	configData = bytes.Replace(configData, []byte("[embedding_profiles.media.runtime]\n"), []byte(fmt.Sprintf("[embedding_profiles.media.runtime]\ncapability_manifest = %q\n", cfg.EmbeddingProfiles["media"].Runtime.CapabilityManifest)), 1)
	configData = bytes.Replace(configData, []byte("[embedding_profiles.kit_media.embedder]\n"), []byte("[embedding_profiles.kit_media.embedder]\napi = 'kit'\n"), 1)
	require.NoError(t, os.WriteFile(configPath, configData, 0600))
	start := func() {
		output, err := exec.CommandContext(t.Context(), bin, "daemon", "start").CombinedOutput()
		require.NoError(t, err, string(output))
	}
	stop := func() {
		_, err := daemonconn.Stop(context.Background(), root)
		require.NoError(t, err)
	}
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
	var textSelector, kitSelector api.ProcessingSelector
	video := mediatest.H265MP4()
	padding := make([]byte, (20<<20)-len(video)-8)
	_, err = rand.New(rand.NewSource(1)).Read(padding)
	require.NoError(t, err)
	video = append(video, mediatest.Box("free", padding)...)
	for _, item := range []struct{ name, mime, profile, content string }{
		{"before.txt", "text/plain", "archive", "existing text"},
		{"before.png", "image/png", "photos", string(mediatest.PNG(16, 16, color.White))},
		{"kit.png", "image/png", "kit_photos", string(mediatest.PNG(16, 16, color.Black))},
		{"before.mp4", "video/mp4", "photos", string(video)},
	} {
		hash := fmt.Sprintf("%x", sha256.Sum256([]byte(item.content)))
		receipt, err := connection.Upload(t.Context(), rootID, item.name, item.mime, hash, int64(len(item.content)), strings.NewReader(item.content))
		require.NoError(t, err)
		selector := api.ProcessingSelector{Profile: item.profile, NodeID: receipt.Node.ID, ContentVersionID: receipt.Node.CurrentVersionID}
		if item.profile == "archive" {
			textSelector = selector
		} else if item.profile == "kit_photos" {
			kitSelector = selector
		}
		review, err := connection.API().PlanDocumentProcessing(t.Context(), &apiclient.PlanDocumentProcessingRequestOptions{Body: &api.ProcessingPlanRequest{Selector: selector}})
		require.NoError(t, err)
		_, err = connection.API().GrantDocumentProcessingConsent(t.Context(), &apiclient.GrantDocumentProcessingConsentRequestOptions{Body: &api.ProcessingConsentGrantRequest{Selector: selector, PlanFingerprint: review.Fingerprint}})
		require.NoError(t, err)
	}
	body := &api.LocalTextPlanRequest{Server: "auto", EmbeddingServer: server.URL + "/api/v1/servers/example", EmbeddingModel: "gemini-embedding-2", EmbeddingDimensions: 2}
	plan, err := connection.API().PlanLocalText(t.Context(), &apiclient.PlanLocalTextRequestOptions{Body: body})
	require.NoError(t, err)
	require.Len(t, plan.Profiles, 3, "%+v", plan)
	require.NoError(t, connection.Close())
	output, err := exec.CommandContext(t.Context(), bin, "processing", "local", "--embedding-server", body.EmbeddingServer, "--embedding-model", body.EmbeddingModel, "--embedding-dimensions", "2").CombinedOutput()
	require.NoError(t, err, string(output))
	t.Logf("terminal output:\n%s", output)
	require.Contains(t, string(output), "profile:     archive")
	require.Contains(t, string(output), "profile:     photos")
	require.Contains(t, string(output), "profile:     kit_photos")
	require.Contains(t, string(output), "retained:    embedding_vector_set, normalized_evidence, sanitized_markdown\n")
	require.Contains(t, string(output), "photos: media over 20 MiB, six PDF pages, or two minutes remains with Voyage and supports export only")
	require.True(t, strings.HasSuffix(string(output), "\nSwitched to the embedding server.\n"), "%s", output)
	choice, err := readLocalText(root)
	require.NoError(t, err)
	require.Equal(t, []string{"archive", "kit_photos", "photos"}, choice.Profiles)
	waitForDaemon(t, root)
	connection, err = daemonconn.Ensure(t.Context())
	require.NoError(t, err)
	defer connection.Close()
	kitPlan, err := connection.API().PlanDocumentProcessing(t.Context(), &apiclient.PlanDocumentProcessingRequestOptions{Body: &api.ProcessingPlanRequest{Selector: kitSelector}})
	require.NoError(t, err)
	for _, hop := range kitPlan.Flow {
		if hop.Capability == "embedding" {
			require.Equal(t, body.EmbeddingServer, hop.RuntimeDisclosure.Endpoint)
		}
	}
	text := "lease renewal document"
	hash := fmt.Sprintf("%x", sha256.Sum256([]byte(text)))
	_, err = connection.Upload(t.Context(), rootID, "new.txt", "text/plain", hash, int64(len(text)), strings.NewReader(text))
	require.NoError(t, err)
	imageData := mediatest.PNG(16, 16, color.Black)
	imageHash := fmt.Sprintf("%x", sha256.Sum256(imageData))
	imageReceipt, err := connection.Upload(t.Context(), rootID, "image.png", "image/png", imageHash, int64(len(imageData)), bytes.NewReader(imageData))
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		result, err := connection.SearchDocuments(t.Context(), api.DocumentSearchRequest{Profile: "photos", BindingID: "media-kit", Query: "image", Mode: "semantic", Limit: 5, Scope: &api.DocumentSearchScope{Kind: "all_live"}})
		if err != nil || len(result.Results) < 4 {
			return false
		}
		for _, item := range result.Results {
			if item.NodeID == imageReceipt.Node.ID {
				return true
			}
		}
		return false
	}, 20*time.Second, 100*time.Millisecond)
	require.Eventually(t, func() bool {
		result, err := connection.SearchDocuments(t.Context(), api.DocumentSearchRequest{Profile: "archive", Query: "lease renewal", Mode: "semantic", Limit: 2, Scope: &api.DocumentSearchScope{Kind: "all_live"}})
		return err == nil && len(result.Results) > 0
	}, 20*time.Second, 100*time.Millisecond)
	require.Eventually(t, func() bool {
		result, err := connection.SearchDocuments(t.Context(), api.DocumentSearchRequest{Profile: "kit_photos", BindingID: "kit_media", Query: "image", Mode: "semantic", Limit: 5, Scope: &api.DocumentSearchScope{Kind: "all_live"}})
		if err == nil {
			for _, item := range result.Results {
				if item.NodeID == imageReceipt.Node.ID {
					return true
				}
			}
		}
		return false
	}, 20*time.Second, 100*time.Millisecond)
	backend := &failingMediaBackend{}
	failing := httptest.NewServer(embedserver.Handler(backend, []string{"gemini-embedding-2"}))
	defer failing.Close()
	failBody := &api.LocalTextPlanRequest{Server: "auto", EmbeddingServer: failing.URL, EmbeddingModel: body.EmbeddingModel, EmbeddingDimensions: body.EmbeddingDimensions}
	failPlan, err := connection.API().PlanLocalText(t.Context(), &apiclient.PlanLocalTextRequestOptions{Body: failBody})
	require.NoError(t, err)
	failCtx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	_, err = connection.API().ApplyLocalText(failCtx, &apiclient.ApplyLocalTextRequestOptions{Body: &api.LocalTextApplyRequest{Server: failBody.Server, EmbeddingServer: failBody.EmbeddingServer, EmbeddingModel: failBody.EmbeddingModel, EmbeddingDimensions: failBody.EmbeddingDimensions, PlanFingerprint: failPlan.Fingerprint, Consent: true}})
	require.Error(t, err)
	require.NotErrorIs(t, err, context.DeadlineExceeded)
	require.True(t, backend.text.Load(), "first profile must rebuild before the media failure")
	require.True(t, backend.media.Load(), "second profile must reach the media server")
	afterFailure, err := readLocalText(root)
	require.NoError(t, err)
	require.Equal(t, choice, afterFailure)
	_ = connection.Close()
	connection, err = daemonconn.Ensure(t.Context())
	require.NoError(t, err)
	defer connection.Close()
	review, err := connection.API().PlanLocalText(t.Context(), &apiclient.PlanLocalTextRequestOptions{Body: body})
	require.NoError(t, err)
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, server.URL, http.StatusTemporaryRedirect)
	}))
	defer redirect.Close()
	redirectBody := &api.LocalTextPlanRequest{Server: "auto", EmbeddingServer: redirect.URL, EmbeddingModel: body.EmbeddingModel, EmbeddingDimensions: body.EmbeddingDimensions}
	redirectPlan, err := connection.API().PlanLocalText(t.Context(), &apiclient.PlanLocalTextRequestOptions{Body: redirectBody})
	require.NoError(t, err)
	_, err = connection.API().ApplyLocalText(t.Context(), &apiclient.ApplyLocalTextRequestOptions{Body: &api.LocalTextApplyRequest{Server: redirectBody.Server, EmbeddingServer: redirectBody.EmbeddingServer, EmbeddingModel: redirectBody.EmbeddingModel, EmbeddingDimensions: redirectBody.EmbeddingDimensions, PlanFingerprint: redirectPlan.Fingerprint, Consent: true}})
	require.Error(t, err)
	afterRedirect, err := readLocalText(root)
	require.NoError(t, err)
	require.Equal(t, choice, afterRedirect)
	server.Close()
	_, err = connection.API().ApplyLocalText(t.Context(), &apiclient.ApplyLocalTextRequestOptions{Body: &api.LocalTextApplyRequest{Server: body.Server, EmbeddingServer: body.EmbeddingServer, EmbeddingModel: body.EmbeddingModel, EmbeddingDimensions: body.EmbeddingDimensions, PlanFingerprint: review.Fingerprint, Consent: true}})
	require.Error(t, err)
	after, err := readLocalText(root)
	require.NoError(t, err)
	require.Equal(t, choice, after)
	require.NoError(t, connection.Close())
	stop()
	later := cfg.ProcessingProfiles["archive"]
	later.ConsentFingerprint = fmt.Sprintf("%x", sha256.Sum256([]byte("later-consent")))
	cfg.ProcessingProfiles["later"] = later
	writeDaemonEmbeddingConfig(t, root, cfg)
	configData, err = os.ReadFile(configPath)
	require.NoError(t, err)
	configData = bytes.Replace(configData, []byte("[embedding_profiles.media.runtime]\n"), []byte(fmt.Sprintf("[embedding_profiles.media.runtime]\ncapability_manifest = %q\n", cfg.EmbeddingProfiles["media"].Runtime.CapabilityManifest)), 1)
	configData = bytes.Replace(configData, []byte("[embedding_profiles.kit_media.embedder]\n"), []byte("[embedding_profiles.kit_media.embedder]\napi = 'kit'\n"), 1)
	require.NoError(t, os.WriteFile(configPath, configData, 0600))
	choice.Profiles = append(choice.Profiles, "removed")
	require.NoError(t, saveLocalText(root, choice))
	start()
	waitForDaemon(t, root)
	connection, err = daemonconn.Ensure(t.Context())
	require.NoError(t, err)
	defer connection.Close()
	textSelector.Profile = "later"
	laterPlan, err := connection.API().PlanDocumentProcessing(t.Context(), &apiclient.PlanDocumentProcessingRequestOptions{Body: &api.ProcessingPlanRequest{Selector: textSelector}})
	require.NoError(t, err)
	var foundEmbedding bool
	for _, hop := range laterPlan.Flow {
		if hop.Capability == "embedding" {
			foundEmbedding = true
			require.Equal(t, "http://127.0.0.1:12345", hop.RuntimeDisclosure.Endpoint)
		}
	}
	require.True(t, foundEmbedding)
}

func TestLocalTextServerFlags(t *testing.T) {
	for _, args := range [][]string{
		{"--embedding-server", "http://example.test"},
		{"--embedding-server", "bad-url", "--embedding-model", "model", "--embedding-dimensions", "2"},
		{"--embedding-server", "http://example.test", "--embedding-model", "model", "--embedding-dimensions", "1000001"},
		{"--embedding-server", "", "--embedding-model", "model", "--embedding-dimensions", "2"},
		{"--embedding-server", "http://example.test", "--embedding-model", "model", "--embedding-dimensions", "2", "--server", "auto"},
	} {
		cmd := newProcessingLocalCommand()
		cmd.SetArgs(args)
		require.Error(t, cmd.Execute())
	}
}
