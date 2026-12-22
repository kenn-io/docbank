package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json/v2"
	"errors"
	"fmt"
	"image/color"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/apiclient"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/home"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/kit/embedclient"
	"go.kenn.io/kit/embedlocal"
	"go.kenn.io/kit/kennembed/embedserver"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/media"
	"go.kenn.io/docbank/document/media/mediatest"
	"go.kenn.io/docbank/document/providerhttp"
	"go.kenn.io/docbank/document/voyage"
	"go.kenn.io/docbank/document/voyage/voyagetest"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/processing"
)

func TestLocalTextServerMediaEligibility(t *testing.T) {
	for _, name := range []string{"text-only", "kit", "unsupported-input"} {
		t.Run(name, func(t *testing.T) {
			cfg := localTextSourceConfig(t, "http://127.0.0.1:12345", "source-revision", "prefix-free", "DOCBANK_TEST_SOURCE_KEY")
			cfg = addSyntheticVoyageMedia(t, t.TempDir(), cfg)
			target := processing.LocalTextTarget{EmbeddingServer: "http://127.0.0.1:12346/v1", EmbeddingModel: "gemini-embedding-2", EmbeddingDimensions: 2}
			switch name {
			case "kit":
				media, err := serverEmbedding(cfg.EmbeddingProfiles["media"], processing.LocalTextTarget{EmbeddingServer: "http://127.0.0.1:12345/v1", EmbeddingModel: target.EmbeddingModel, EmbeddingDimensions: 2}, true, "")
				require.NoError(t, err)
				cfg.EmbeddingProfiles["media"] = media
			case "text-only":
				target.EmbeddingModel = "text-model"
			case "unsupported-input":
				profile := cfg.EmbeddingProfiles["media"]
				profile.InputKind = string(document.EmbeddingInputImage)
				profile.Runtime.AdapterContract = bridgeEmbeddingAdapterV2
				profile.Runtime.Endpoint = "http://127.0.0.1:12345"
				profile.Runtime.CapabilityManifest = ""
				cfg.EmbeddingProfiles["media"] = profile
				require.NoError(t, cfg.Validate())
			}
			candidate, retained, err := localTextServerCandidateWithBindings(cfg, target, "photos", nil)
			if name == "text-only" {
				require.ErrorIs(t, err, processing.ErrProfileNotConfigured)
				require.Contains(t, retained, processing.LocalTextRetained{Binding: "media", Reason: "Voyage media stays with its provider for this text-only model"})
				return
			}
			if name == "unsupported-input" {
				require.ErrorIs(t, err, processing.ErrProfileNotConfigured)
				require.Contains(t, retained, processing.LocalTextRetained{Binding: "media", Reason: "image input stays with its provider because the embedding server switch does not support it"})
				return
			}
			require.NoError(t, err)
			require.Equal(t, target.EmbeddingServer, candidate.EmbeddingProfiles["media"].Embedder.BaseURL)
		})
	}
}

func TestLocalTextServerNemotronRenditionChunks(t *testing.T) {
	cfg := localTextSourceConfig(t, "http://127.0.0.1:12345", "source-revision", "prefix-free", "DOCBANK_TEST_SOURCE_KEY")
	source := cfg.EmbeddingProfiles["semantic"]
	target := processing.LocalTextTarget{
		EmbeddingServer:     "http://127.0.0.1:12346/v1",
		EmbeddingModel:      embedlocal.Nemotron35Embed8BModel,
		EmbeddingDimensions: 4096,
	}

	candidate, _, err := localTextServerCandidateWithBindings(cfg, target, "archive", nil)
	require.NoError(t, err)
	profile, err := candidate.EmbeddingProfile("semantic")
	require.NoError(t, err)
	require.Equal(t, string(document.EmbeddingInputRenditionChunk), profile.InputKind)
	require.Equal(t, source.Chunk, profile.Chunk)
	require.Equal(t, source.MaxInputTokens, profile.MaxInputTokens)
	require.Equal(t, 4096, profile.Dimensions)
	require.Equal(t, 8, profile.MaxBatchItems)
	require.Equal(t, "passage: {{content}}", profile.ModelInput.Document.Template)
	require.Equal(t, "query: {{content}}", profile.ModelInput.Query.Template)
	require.NotEqual(t, source.CompatibilityID, profile.CompatibilityID)
	require.NotEqual(t, source.DescriptorFingerprint, profile.DescriptorFingerprint)
	_, err = serverEmbedding(source, target, true, "")
	require.ErrorContains(t, err, "requires text input and 4096 dimensions")
	target.EmbeddingDimensions = 384
	_, err = serverEmbedding(source, target, false, "")
	require.ErrorContains(t, err, "requires text input and 4096 dimensions")
	for _, model := range []string{"maternion/Nemotron-3.5-Embed-8B-GGUF:Q8_0", "W4D/Nemotron-3.5-Embed-8B-GGUF:Q4_K_M", "hf.co/W4D/Nemotron-3.5-Embed-8B-GGUF:Q4_K_M"} {
		t.Run(model, func(t *testing.T) {
			target := target
			target.EmbeddingModel = model
			target.EmbeddingDimensions = 384
			_, err := serverEmbedding(source, target, false, "")
			require.ErrorContains(t, err, "requires text input and 4096 dimensions")
			target.EmbeddingDimensions = 4096
			profile, err := serverEmbedding(source, target, false, "")
			require.NoError(t, err)
			require.Equal(t, 8, profile.Embedder.BatchSize)
		})
	}
}

func TestLocalTextServerModelInputGraniteTokenLimit(t *testing.T) {
	cfg := localTextSourceConfig(t, "http://127.0.0.1:12345", "source-revision", "prefix-free", "DOCBANK_TEST_SOURCE_KEY")
	target := processing.LocalTextTarget{EmbeddingServer: "http://127.0.0.1:12346/v1", EmbeddingModel: embedlocal.Granite30MModel, EmbeddingDimensions: 384}
	candidate, _, err := localTextServerCandidateWithBindings(cfg, target, "archive", nil)
	require.NoError(t, err)
	profile, err := candidate.EmbeddingProfile("semantic")
	require.NoError(t, err)
	assert.Equal(t, 510, profile.Chunk.MaxTokens)
	assert.Equal(t, 510, profile.MaxInputTokens)
}

func TestLocalTextServerRetainsContextualText(t *testing.T) {
	cfg, profile := voyageTextRuntimeConfig(t)
	profile.Model = voyage.ContextualModel
	profile.Runtime.ModelRevision = voyage.HostedAliasRevision
	profile.Runtime.DeploymentEpoch = voyage.HostedAliasRevision
	cfg.EmbeddingProfiles["voyage-text"] = profile
	input, err := cfg.EmbeddingModelInput("voyage-text")
	require.NoError(t, err)
	contextual := voyageRuntimeProfile(profile, input)
	contextual.Mode, contextual.ChunkerVersion = voyage.EmbeddingModeContextual, "1.0.0"
	contextual.DeploymentEpoch = ""
	contextual.Descriptor.SupportsTextQuery = false
	pinned, err := finalizeVoyageEmbeddingDescriptor(contextual)
	require.NoError(t, err)
	profile.DescriptorFingerprint = pinned.Descriptor.Fingerprint
	cfg.EmbeddingProfiles["voyage-text"] = profile
	require.NoError(t, cfg.Validate())
	target := processing.LocalTextTarget{EmbeddingServer: "http://127.0.0.1:12346/v1", EmbeddingModel: "gemini-embedding-2", EmbeddingDimensions: 2}
	_, retained, err := localTextServerCandidateWithBindings(cfg, target, "private-text", nil)
	require.ErrorIs(t, err, processing.ErrProfileNotConfigured)
	require.Contains(t, retained, processing.LocalTextRetained{Binding: "voyage-text", Reason: "contextual text stays with its provider"})
}

func TestLocalTextServerRetainsUnselectedProfiles(t *testing.T) {
	restore := func(choice config.LocalTextConfig) map[string]processing.LocalTextTarget {
		seen := map[string]processing.LocalTextTarget{}
		_, _ = restoreLocalTextTargets(config.Config{}, map[string]processing.ProfileConfig{}, choice, func(target processing.LocalTextTarget, name string) (map[string]processing.ProfileConfig, config.Config, []processing.LocalTextRetained, error) {
			seen[name] = target
			return nil, config.Config{}, nil, errors.New("synthetic projection")
		}, slog.New(slog.DiscardHandler))
		return seen
	}
	media := config.LocalTextServer{Server: "http://server-a.example/v1", Model: "gemini-embedding-2", Dimensions: 2}
	t.Run("derived media server", func(t *testing.T) {
		root := t.TempDir()
		require.NoError(t, saveLocalText(root, config.LocalTextConfig{Targets: map[string]config.LocalTextSelection{"archive": {Target: media}, "photos": {Target: media}}}))
		text := processing.LocalTextTarget{EmbeddingServer: "http://server-b.example/v1", EmbeddingModel: "text-model", EmbeddingDimensions: 2}
		choice, err := mergeLocalTextTargets(root, []string{"archive"}, text)
		require.NoError(t, err)
		seen := restore(choice)
		require.Equal(t, text, seen["archive"])
		require.Equal(t, processing.LocalTextTarget{EmbeddingServer: media.Server, EmbeddingModel: media.Model, EmbeddingDimensions: media.Dimensions}, seen["photos"])
		require.Equal(t, media, choice.Targets["photos"].Target)
		require.Nil(t, choice.Targets["photos"].Media)
		require.Equal(t, media, *choice.Targets["archive"].Media)
		require.NoError(t, saveLocalText(root, choice))
		choice, err = mergeLocalTextTargets(root, []string{"photos"}, text)
		require.NoError(t, err)
		require.Equal(t, media, *choice.Targets["photos"].Media)
		require.Equal(t, media, *choice.Targets["archive"].Media)
	})
	t.Run("separate server key files", func(t *testing.T) {
		root := t.TempDir()
		cfg := localTextSourceConfig(t, "http://127.0.0.1:12345", "source-revision", "prefix-free", "DOCBANK_TEST_SOURCE_KEY")
		cfg = addSyntheticVoyageMedia(t, root, cfg)
		recipe := cfg.ProcessingProfiles["archive"]
		recipe.Embeddings = append(recipe.Embeddings, "media")
		cfg.ProcessingProfiles["archive"] = recipe
		text := processing.LocalTextTarget{EmbeddingServer: "http://127.0.0.1:12346/v1", EmbeddingModel: "text-model", EmbeddingDimensions: 2}
		anonymous, _, err := localTextServerCandidateWithBindings(cfg, text, "archive", nil)
		require.NoError(t, err)
		require.Equal(t, "credential:embedding-server", anonymous.EmbeddingProfiles["semantic"].CredentialBinding)
		cfg.CredentialBindings["embedding-server"] = config.CredentialBindingConfig{EnvironmentVariable: "DOCBANK_TEST_EXISTING_KEY"}
		previous := media
		previous.Server = "http://127.0.0.1:12347/v1"
		previous.APIKeyFile = filepath.Join(root, "media.key")
		text.EmbeddingAPIKeyFile = filepath.Join(root, "text.key")
		require.NoError(t, os.WriteFile(previous.APIKeyFile, []byte("media-key"), 0600))
		require.NoError(t, os.WriteFile(text.EmbeddingAPIKeyFile, []byte("text-key"), 0600))
		choice := config.LocalTextConfig{Targets: map[string]config.LocalTextSelection{"archive": {Target: previous}}}
		candidate, _, err := localTextServerCandidateWithRetainedMedia(cfg, choice, text, "archive")
		require.NoError(t, err)
		textProfile, mediaProfile := candidate.EmbeddingProfiles["semantic"], candidate.EmbeddingProfiles["media-kit"]
		require.Equal(t, text.EmbeddingAPIKeyFile, textProfile.Embedder.APIKey.File)
		require.Equal(t, previous.APIKeyFile, mediaProfile.Embedder.APIKey.File)
		require.NotEqual(t, textProfile.CredentialBinding, mediaProfile.CredentialBinding)
		_, err = configureEmbeddingRuntimeBundle(candidate)
		require.NoError(t, err)
	})
	t.Run("separate text and media servers", func(t *testing.T) {
		root := t.TempDir()
		oldTarget := config.LocalTextServer{Server: "http://server-b.example/v1", Model: "text-model", Dimensions: 2}
		bindings := map[string]string{"media": "media-kit", "images": "images-kit"}
		old := config.LocalTextConfig{Targets: map[string]config.LocalTextSelection{"archive": {Target: oldTarget}, "photos": {Target: oldTarget, Media: &media, Bindings: bindings}}}
		require.NoError(t, saveLocalText(root, old))
		target := processing.LocalTextTarget{EmbeddingServer: "http://server-c.example/v1", EmbeddingModel: "gemini-embedding-2", EmbeddingDimensions: 2}
		choice, err := mergeLocalTextTargets(root, []string{"archive"}, target)
		require.NoError(t, err)
		require.NoError(t, saveLocalText(root, choice))
		choice, err = readLocalText(root)
		require.NoError(t, err)
		seen := restore(choice)
		require.Equal(t, processing.LocalTextTarget{EmbeddingServer: oldTarget.Server, EmbeddingModel: oldTarget.Model, EmbeddingDimensions: oldTarget.Dimensions}, seen["photos"])
		require.Equal(t, media, *choice.Targets["photos"].Media)
		require.Equal(t, bindings, choice.Targets["photos"].Bindings)
	})
}

func TestLocalTextServerClearsRemovedMediaBindings(t *testing.T) {
	root := t.TempDir()
	cfg := localTextSourceConfig(t, "http://127.0.0.1:12345", "source-revision", "prefix-free", "DOCBANK_TEST_SOURCE_KEY")
	cfg = addSyntheticVoyageMedia(t, root, cfg)
	oldServer := config.LocalTextServer{Server: "http://server-a.example/v1", Model: "gemini-embedding-2", Dimensions: 2}
	oldBindings := map[string]string{"media": "media-kit"}
	choice := config.LocalTextConfig{Targets: map[string]config.LocalTextSelection{"photos": {Target: oldServer, Bindings: oldBindings}, "archive": {Target: oldServer, Bindings: oldBindings}}}
	require.NoError(t, saveLocalText(root, choice))
	recipe := cfg.ProcessingProfiles["photos"]
	recipe.Embeddings = []string{"semantic"}
	recipe.Rendition = cfg.ProcessingProfiles["archive"].Rendition
	cfg.ProcessingProfiles["photos"] = recipe
	_, err := cfg.ProcessingProfile("photos")
	require.NoError(t, err)
	var restart atomic.Bool
	save := localTextSaveTarget(root, &restart, saveLocalText, func(target processing.LocalTextTarget, name string) (config.Config, []processing.LocalTextRetained, error) {
		return localTextServerCandidateWithRetainedMedia(cfg, choice, target, name)
	})
	target := processing.LocalTextTarget{EmbeddingServer: "http://server-b.example/v1", EmbeddingModel: "gemini-embedding-2", EmbeddingDimensions: 2}
	require.NoError(t, save([]string{"photos"}, target))
	saved, err := readLocalText(root)
	require.NoError(t, err)
	require.Empty(t, saved.Targets["photos"].Bindings)
	require.Equal(t, oldBindings, saved.Targets["archive"].Bindings)
	require.True(t, restart.Load())
}

func TestLocalTextServerFailedRestoreRemovesOriginalProfile(t *testing.T) {
	cfg := localTextSourceConfig(t, "http://127.0.0.1:12345", "source-revision", "prefix-free", "DOCBANK_TEST_SOURCE_KEY")
	cfg = addSyntheticVoyageMedia(t, t.TempDir(), cfg)
	recipe := cfg.ProcessingProfiles["photos"]
	recipe.Embeddings = append(recipe.Embeddings, "media-kit")
	cfg.ProcessingProfiles["photos"] = recipe
	cfg.EmbeddingProfiles["media-kit"] = cfg.EmbeddingProfiles["media"]
	_, err := cfg.ProcessingProfile("photos")
	require.NoError(t, err)
	choice := config.LocalTextConfig{Targets: map[string]config.LocalTextSelection{"photos": {Target: config.LocalTextServer{Server: "http://server.example/v1", Model: "gemini-embedding-2", Dimensions: 2}, Bindings: map[string]string{"media": "media-kit"}}}}
	profiles := map[string]processing.ProfileConfig{"photos": {}}
	_, selected := restoreLocalTextTargets(cfg, profiles, choice, func(target processing.LocalTextTarget, name string) (map[string]processing.ProfileConfig, config.Config, []processing.LocalTextRetained, error) {
		candidate, retained, err := localTextServerCandidateWithRetainedMedia(cfg, choice, target, name)
		return nil, candidate, retained, err
	}, slog.New(slog.DiscardHandler))
	require.Empty(t, selected)
	require.NotContains(t, profiles, "photos")
}

func TestLocalTextServerBindingCollision(t *testing.T) {
	cfg := localTextSourceConfig(t, "http://127.0.0.1:12345", "source-revision", "prefix-free", "DOCBANK_TEST_SOURCE_KEY")
	cfg = addSyntheticVoyageMedia(t, t.TempDir(), cfg)
	target := processing.LocalTextTarget{EmbeddingServer: "http://127.0.0.1:12346/v1", EmbeddingModel: "gemini-embedding-2", EmbeddingDimensions: 2}
	candidate, retained, err := localTextServerCandidateWithBindings(cfg, target, "photos", nil)
	require.NoError(t, err)
	require.Contains(t, candidate.ProcessingProfiles["photos"].Embeddings, "media-kit")
	require.Equal(t, "media", candidate.EmbeddingProfiles["media-kit"].Runtime.MediaFallbackBinding)
	require.Contains(t, retained, processing.LocalTextRetained{Binding: "media", Reason: voyageMediaRetained})
	unrelated := cfg.EmbeddingProfiles["semantic"]
	cfg.EmbeddingProfiles["media-kit"] = unrelated
	candidate, _, err = localTextServerCandidateWithBindings(cfg, target, "photos", nil)
	require.NoError(t, err)
	bindings := candidate.ProcessingProfiles["photos"].Embeddings
	require.Len(t, bindings, 2)
	require.NotEqual(t, "media-kit", bindings[1])
	require.Equal(t, unrelated, candidate.EmbeddingProfiles["media-kit"])
	require.Equal(t, "media", candidate.EmbeddingProfiles[bindings[1]].Runtime.MediaFallbackBinding)

	repeated, _, err := localTextServerCandidateWithBindings(cfg, target, "photos", nil)
	require.NoError(t, err)
	require.Equal(t, bindings[1], repeated.ProcessingProfiles["photos"].Embeddings[1])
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

func TestLocalTextServerAPIKeyFile(t *testing.T) {
	bin := buildDocbank(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", os.Getenv("HOME"))
	t.Setenv("DO_NOT_TRACK", "1")
	t.Setenv("DOCBANK_TEST_SOURCE_KEY", "synthetic")
	const key = "synthetic-embedding-token"
	handler := embedserver.Handler(serverTestBackend{}, []string{"text-model"})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+key {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		handler.ServeHTTP(w, r)
	}))
	defer server.Close()
	root := t.TempDir()
	t.Setenv("DOCBANK_HOME", root)
	cfg := localTextSourceConfig(t, "http://127.0.0.1:12345", "source-revision", "prefix-free", "DOCBANK_TEST_SOURCE_KEY")
	writeDaemonEmbeddingConfig(t, root, cfg)
	t.Cleanup(func() { _, _ = daemonconn.Stop(context.WithoutCancel(t.Context()), root) })
	output, err := exec.CommandContext(t.Context(), bin, "daemon", "start").CombinedOutput()
	require.NoError(t, err, string(output))
	waitForDaemon(t, root)
	connection, err := daemonconn.Ensure(t.Context())
	require.NoError(t, err)
	layout, err := home.Resolve()
	require.NoError(t, err)
	catalog, err := store.Open(t.Context(), layout.DBPath())
	require.NoError(t, err)
	rootID := catalog.RootID()
	require.NoError(t, catalog.Close())
	const before = "synthetic import"
	receipt, err := connection.Upload(t.Context(), rootID, "before.txt", "text/plain", fmt.Sprintf("%x", sha256.Sum256([]byte(before))), int64(len(before)), strings.NewReader(before))
	require.NoError(t, err)
	selector := api.ProcessingSelector{Profile: "archive", NodeID: receipt.Node.ID, ContentVersionID: receipt.Node.CurrentVersionID}
	review, err := connection.API().PlanDocumentProcessing(t.Context(), &apiclient.PlanDocumentProcessingRequestOptions{Body: &api.ProcessingPlanRequest{Selector: selector}})
	require.NoError(t, err)
	_, err = connection.API().GrantDocumentProcessingConsent(t.Context(), &apiclient.GrantDocumentProcessingConsentRequestOptions{Body: &api.ProcessingConsentGrantRequest{Selector: selector, PlanFingerprint: review.Fingerprint}})
	require.NoError(t, err)
	require.NoError(t, connection.Close())
	args := []string{"processing", "local", "--embedding-server", server.URL, "--embedding-model", "text-model", "--embedding-dimensions", "2"}
	output, err = exec.CommandContext(t.Context(), bin, args...).CombinedOutput()
	require.Error(t, err)
	require.Contains(t, string(output), "embedding server choice was not saved")
	saved := filepath.Join(root, "local-text.json")
	require.NoFileExists(t, saved)
	path := filepath.Join(root, "api.key")
	require.NoError(t, os.WriteFile(path, []byte(key+"\n"), 0600))
	output, err = exec.CommandContext(t.Context(), bin, append(args, "--embedding-api-key-file", path)...).CombinedOutput()
	require.NoError(t, err, string(output))
	require.NotContains(t, string(output), key)
	data, err := os.ReadFile(saved)
	require.NoError(t, err)
	require.NotContains(t, string(data), key)
	choice, err := readLocalText(root)
	require.NoError(t, err)
	require.Equal(t, path, choice.Targets["archive"].Target.APIKeyFile)
	_, err = daemonconn.Stop(t.Context(), root)
	require.NoError(t, err)
	stop := startServe(t)
	defer stop()
	waitForDaemon(t, root)
	connection, err = daemonconn.Ensure(t.Context())
	require.NoError(t, err)
	defer connection.Close()
	text := "lease renewal document"
	hash := fmt.Sprintf("%x", sha256.Sum256([]byte(text)))
	textReceipt, err := connection.Upload(t.Context(), rootID, "new.txt", "text/plain", hash, int64(len(text)), strings.NewReader(text))
	require.NoError(t, err)
	settleDaemon(t)
	textResults, err := connection.SearchDocuments(t.Context(), api.DocumentSearchRequest{Profile: "archive", Query: "lease renewal", Mode: "semantic", Limit: 2, Scope: &api.DocumentSearchScope{Kind: "all_live"}})
	require.NoError(t, err)
	var textIDs []int64
	for _, item := range textResults.Results {
		textIDs = append(textIDs, item.NodeID)
	}
	require.Contains(t, textIDs, textReceipt.Node.ID)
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
	mixed := cfg.ProcessingProfiles["archive"]
	mixed.Embeddings = append(mixed.Embeddings, "media")
	cfg.ProcessingProfiles["mixed"] = mixed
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
	var mixedSelector api.ProcessingSelector
	for _, item := range []struct{ name, mime, profile, content string }{
		{"before.txt", "text/plain", "archive", "existing text"},
		{"before.png", "image/png", "photos", string(mediatest.PNG(16, 16, color.White))},
		{"mixed.png", "image/png", "mixed", string(mediatest.PNG(16, 16, color.White))},
	} {
		hash := fmt.Sprintf("%x", sha256.Sum256([]byte(item.content)))
		receipt, err := connection.Upload(t.Context(), rootID, item.name, item.mime, hash, int64(len(item.content)), strings.NewReader(item.content))
		require.NoError(t, err)
		selector := api.ProcessingSelector{Profile: item.profile, NodeID: receipt.Node.ID, ContentVersionID: receipt.Node.CurrentVersionID}
		if item.profile == "mixed" {
			mixedSelector = selector
		}
		review, err := connection.API().PlanDocumentProcessing(t.Context(), &apiclient.PlanDocumentProcessingRequestOptions{Body: &api.ProcessingPlanRequest{Selector: selector}})
		require.NoError(t, err)
		_, err = connection.API().GrantDocumentProcessingConsent(t.Context(), &apiclient.GrantDocumentProcessingConsentRequestOptions{Body: &api.ProcessingConsentGrantRequest{Selector: selector, PlanFingerprint: review.Fingerprint}})
		require.NoError(t, err)
	}
	report, err := connection.API().ReportLocalTextLanes(t.Context(), &apiclient.ReportLocalTextLanesRequestOptions{Body: &api.LocalTextPlanRequest{Server: "auto", EmbeddingServer: server.URL + "/api/v1/servers/example", EmbeddingModel: "gemini-embedding-2", EmbeddingDimensions: 2}})
	require.NoError(t, err)
	require.True(t, slices.ContainsFunc(report.Lanes, func(lane processing.LocalTextLane) bool {
		return lane.Profile == "photos" && lane.Binding == "media-kit"
	}), "report must include the selected Kit media binding")
	require.NoError(t, connection.Close())
	output, err := exec.CommandContext(t.Context(), bin, "processing", "local", "--embedding-server", server.URL+"/api/v1/servers/example", "--embedding-model", "gemini-embedding-2", "--embedding-dimensions", "2").CombinedOutput()
	require.NoError(t, err, string(output))
	t.Logf("terminal output:\n%s", output)
	require.Contains(t, string(output), "profiles:    archive, mixed, photos\n")
	require.Contains(t, string(output), "kept:        mixed: "+voyageMediaRetained+"\n")
	require.Contains(t, string(output), "kept:        photos: "+voyageMediaRetained+"\n")
	require.Contains(t, string(output), "Switched to the embedding server.")
	choice, err := readLocalText(root)
	require.NoError(t, err)
	require.Equal(t, []string{"archive", "mixed", "photos"}, slices.Sorted(maps.Keys(choice.Targets)))
	refusal, err := exec.CommandContext(t.Context(), bin, "processing", "local", "--server", "local").CombinedOutput()
	require.Error(t, err)
	t.Logf("local switch refusal:\n%s", refusal)
	require.Contains(t, string(refusal), "embedding server is selected; remove local-text.json")
	preserved, err := readLocalText(root)
	require.NoError(t, err)
	require.Equal(t, choice, preserved)
	stop()
	cfg.EmbeddingProfiles["media-kit"] = cfg.EmbeddingProfiles["semantic"]
	writeDaemonEmbeddingConfig(t, root, cfg)
	configData, err = os.ReadFile(configPath)
	require.NoError(t, err)
	configData = bytes.Replace(configData, []byte("[embedding_profiles.media.runtime]\n"), []byte(fmt.Sprintf("[embedding_profiles.media.runtime]\ncapability_manifest = %q\n", cfg.EmbeddingProfiles["media"].Runtime.CapabilityManifest)), 1)
	require.NoError(t, os.WriteFile(configPath, configData, 0600))
	stopInProcess := startServe(t)
	defer stopInProcess()
	waitForDaemon(t, root)
	connection, err = daemonconn.Ensure(t.Context())
	require.NoError(t, err)
	text := "lease renewal document"
	hash := fmt.Sprintf("%x", sha256.Sum256([]byte(text)))
	textReceipt, err := connection.Upload(t.Context(), rootID, "new.txt", "text/plain", hash, int64(len(text)), strings.NewReader(text))
	require.NoError(t, err)
	imageData := mediatest.PNG(16, 16, color.Black)
	imageHash := fmt.Sprintf("%x", sha256.Sum256(imageData))
	imageReceipt, err := connection.Upload(t.Context(), rootID, "image.png", "image/png", imageHash, int64(len(imageData)), bytes.NewReader(imageData))
	require.NoError(t, err)
	settleDaemon(t)
	imageSelector := api.ProcessingSelector{Profile: "photos", NodeID: imageReceipt.Node.ID, ContentVersionID: imageReceipt.Node.CurrentVersionID}
	imagePlan, err := connection.API().PlanDocumentProcessing(t.Context(), &apiclient.PlanDocumentProcessingRequestOptions{Body: &api.ProcessingPlanRequest{Selector: imageSelector}})
	require.NoError(t, err)
	imageJob, err := connection.StartProcessing(t.Context(), api.StartProcessingRequest{Selector: imageSelector, PlanFingerprint: imagePlan.Fingerprint}, imagePlan.ProfileFingerprint)
	require.NoError(t, err)
	imageStatus, err := connection.ProcessingStatus(t.Context(), imageJob.ID)
	require.NoError(t, err)
	require.Equal(t, "completed", imageStatus.State)
	imageResults, err := connection.SearchDocuments(t.Context(), api.DocumentSearchRequest{Profile: "photos", Query: "image", Mode: "semantic", Limit: 5, Scope: &api.DocumentSearchScope{Kind: "all_live"}})
	require.NoError(t, err)
	cliSearch, err := exec.CommandContext(t.Context(), bin, "search", "image", "--mode", "semantic", "--profile", "photos", "--source-version", imageReceipt.Node.CurrentVersionID, "--json").CombinedOutput()
	require.NoError(t, err, string(cliSearch))
	require.Contains(t, string(cliSearch), "image.png")
	var imageIDs []int64
	for _, item := range imageResults.Results {
		imageIDs = append(imageIDs, item.NodeID)
	}
	require.Contains(t, imageIDs, imageReceipt.Node.ID)
	mixedMedia, err := connection.SearchDocuments(t.Context(), api.DocumentSearchRequest{Profile: "mixed", BindingID: "media-kit", Query: "image", Mode: "semantic", Limit: 10, Scope: &api.DocumentSearchScope{Kind: "all_live"}})
	require.NoError(t, err)
	require.True(t, slices.ContainsFunc(mixedMedia.Results, func(result api.DocumentSearchResult) bool { return result.NodeID == mixedSelector.NodeID }), "setup must index the existing mixed-profile image")
	textResults, err := connection.SearchDocuments(t.Context(), api.DocumentSearchRequest{Profile: "archive", Query: "lease renewal", Mode: "semantic", Limit: 2, Scope: &api.DocumentSearchScope{Kind: "all_live"}})
	require.NoError(t, err)
	var textIDs []int64
	for _, item := range textResults.Results {
		textIDs = append(textIDs, item.NodeID)
	}
	require.Contains(t, textIDs, textReceipt.Node.ID)
	mixedText, err := connection.SearchDocuments(t.Context(), api.DocumentSearchRequest{Profile: "mixed", BindingID: "semantic", Query: "lease renewal", Mode: "semantic", Limit: 10, Scope: &api.DocumentSearchScope{Kind: "all_live"}})
	require.NoError(t, err)
	require.True(t, slices.ContainsFunc(mixedText.Results, func(result api.DocumentSearchResult) bool { return result.NodeID == textReceipt.Node.ID }), "mixed-profile text indexing must continue")
	reject := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	defer reject.Close()
	refusedOutput, err := exec.CommandContext(t.Context(), bin, "processing", "local", "--embedding-server", reject.URL, "--embedding-model", "gemini-embedding-2", "--embedding-dimensions", "2").CombinedOutput()
	require.Error(t, err)
	t.Logf("server refusal output:\n%s", refusedOutput)
	require.NotContains(t, string(refusedOutput), "processing consent was saved")
	require.Contains(t, string(refusedOutput), "embedding server choice was not saved.")
	after, err := readLocalText(root)
	require.NoError(t, err)
	require.Equal(t, choice, after)
	secondServer := httptest.NewServer(embedserver.Handler(serverTestBackend{}, []string{"gemini-embedding-2"}))
	defer secondServer.Close()
	validBody := &api.LocalTextPlanRequest{Server: "auto", EmbeddingServer: secondServer.URL, EmbeddingModel: "gemini-embedding-2", EmbeddingDimensions: 2}
	secondBody := &api.LocalTextPlanRequest{Server: "auto", EmbeddingServer: server.URL, EmbeddingModel: "text-model", EmbeddingDimensions: 2}
	secondPlan, err := connection.API().PlanLocalText(t.Context(), &apiclient.PlanLocalTextRequestOptions{Body: secondBody})
	require.NoError(t, err)
	validPlan, err := connection.API().PlanLocalText(t.Context(), &apiclient.PlanLocalTextRequestOptions{Body: validBody})
	require.NoError(t, err)
	_, err = connection.API().ApplyLocalText(t.Context(), &apiclient.ApplyLocalTextRequestOptions{Body: &api.LocalTextApplyRequest{Server: validBody.Server, EmbeddingServer: validBody.EmbeddingServer, EmbeddingModel: validBody.EmbeddingModel, EmbeddingDimensions: validBody.EmbeddingDimensions, PlanFingerprint: validPlan.Fingerprint, Consent: true}})
	require.NoError(t, err)
	t.Run("pending restart", func(t *testing.T) {
		_, err := connection.API().PlanLocalText(t.Context(), &apiclient.PlanLocalTextRequestOptions{Body: secondBody})
		require.ErrorContains(t, err, "restart")
		_, err = connection.API().ApplyLocalText(t.Context(), &apiclient.ApplyLocalTextRequestOptions{Body: &api.LocalTextApplyRequest{Server: secondBody.Server, EmbeddingServer: secondBody.EmbeddingServer, EmbeddingModel: secondBody.EmbeddingModel, EmbeddingDimensions: secondBody.EmbeddingDimensions, PlanFingerprint: secondPlan.Fingerprint, Consent: true}})
		require.ErrorContains(t, err, "restart")
	})
	require.NoError(t, connection.Close())
	stopInProcess()
	start()
	textServer := httptest.NewServer(embedserver.Handler(serverTestBackend{}, []string{embedlocal.Nemotron35Embed8BModel}))
	defer textServer.Close()
	output, err = exec.CommandContext(t.Context(), bin, "processing", "local", "--embedding-server", textServer.URL, "--embedding-model", embedlocal.Nemotron35Embed8BModel, "--embedding-dimensions", "4096").CombinedOutput()
	require.NoError(t, err, string(output))
	stop()
	stopAfterSwitch := startServe(t)
	defer stopAfterSwitch()
	connection, err = daemonconn.Ensure(t.Context())
	require.NoError(t, err)
	settleDaemon(t)
	imageStatus, err = connection.ProcessingStatus(t.Context(), imageJob.ID)
	require.NoError(t, err)
	require.Equal(t, "completed", imageStatus.State, "historical media work stays complete after the switch: %+v", imageStatus)
	newImage := mediatest.PNG(16, 16, color.RGBA{R: 255, A: 255})
	newImageHash := fmt.Sprintf("%x", sha256.Sum256(newImage))
	newImageReceipt, err := connection.Upload(t.Context(), rootID, "after-switch.png", "image/png", newImageHash, int64(len(newImage)), bytes.NewReader(newImage))
	require.NoError(t, err)
	settleDaemon(t)
	imageResults, err = connection.SearchDocuments(t.Context(), api.DocumentSearchRequest{Profile: "photos", Query: "image", Mode: "semantic", Limit: 5, Scope: &api.DocumentSearchScope{Kind: "all_live"}})
	require.NoError(t, err)
	imageIDs = nil
	for _, item := range imageResults.Results {
		imageIDs = append(imageIDs, item.NodeID)
	}
	require.Contains(t, imageIDs, imageReceipt.Node.ID)
	require.Contains(t, imageIDs, newImageReceipt.Node.ID)
	mixedMedia, err = connection.SearchDocuments(t.Context(), api.DocumentSearchRequest{Profile: "mixed", BindingID: "media-kit", Query: "image", Mode: "semantic", Limit: 10, Scope: &api.DocumentSearchScope{Kind: "all_live"}})
	require.NoError(t, err)
	require.True(t, slices.ContainsFunc(mixedMedia.Results, func(result api.DocumentSearchResult) bool { return result.NodeID == newImageReceipt.Node.ID }), "later imports must be indexed by the mixed profile")
	mixedPlan, err := connection.API().PlanDocumentProcessing(t.Context(), &apiclient.PlanDocumentProcessingRequestOptions{Body: &api.ProcessingPlanRequest{Selector: mixedSelector}})
	require.NoError(t, err)
	var actualMediaEndpoint, textEndpoint string
	for _, hop := range mixedPlan.Flow {
		if hop.Capability == "embedding" && slices.Contains(hop.InputClasses, "original_file") && hop.ProviderID == "openai-compatible.embeddings-v1" {
			actualMediaEndpoint = hop.RuntimeDisclosure.Endpoint
		}
		if hop.Capability == "embedding" && slices.Contains(hop.InputClasses, "rendition_chunk") {
			textEndpoint = hop.RuntimeDisclosure.Endpoint
		}
	}
	require.Equal(t, secondServer.URL, actualMediaEndpoint)
	require.Equal(t, textServer.URL, textEndpoint)
	nemotronResults, err := connection.SearchDocuments(t.Context(), api.DocumentSearchRequest{Profile: "archive", Query: "lease renewal", Mode: "semantic", Limit: 10, Scope: &api.DocumentSearchScope{Kind: "all_live"}})
	require.NoError(t, err)
	require.True(t, slices.ContainsFunc(nemotronResults.Results, func(result api.DocumentSearchResult) bool { return result.NodeID == textReceipt.Node.ID }), "selecting Nemotron must rebuild semantic search over existing extracted file text")
	require.NoError(t, connection.Close())
	stopAfterSwitch()
}

func TestLocalTextServerFlags(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", os.Getenv("HOME"))
	t.Setenv("DOCBANK_HOME", t.TempDir())
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--embedding-api-key-file", "key"}, "must be provided together"},
		{[]string{"--embedding-server", "http://example.test", "--embedding-model", "model", "--embedding-dimensions", "2", "--embedding-api-key-file="}, "--embedding-api-key-file needs a file path"},
		{[]string{"--embedding-server", "http://example.test", "--embedding-model", "model", "--embedding-dimensions", "2", "--embedding-api-key-file", filepath.Join(t.TempDir(), "missing")}, "--embedding-api-key-file: file is missing"},
		{[]string{"--embedding-server", "http://example.test"}, "must be provided together"},
		{[]string{"--embedding-server", "http://example.test", "--embedding-model", "model", "--embedding-dimensions", "2", "--server", "auto"}, "cannot be combined"},
	} {
		cmd := newProcessingLocalCommand()
		cmd.SetArgs(tc.args)
		require.ErrorContains(t, cmd.Execute(), tc.want)
	}
}

func TestLocalTextServerModelInput(t *testing.T) {
	cfg := localTextSourceConfig(t, "http://127.0.0.1:12345", "source-revision", "prefix-free", "DOCBANK_TEST_SOURCE_KEY")
	ids := map[string]bool{}
	for _, tc := range []struct{ model, document, query string }{
		{"embeddinggemma:latest", "title: none | text: synthetic passage", "task: search result | query: synthetic question"},
		{"ollama:embeddinggemma:latest", "title: none | text: synthetic passage", "task: search result | query: synthetic question"},
		{"library/embeddinggemma:latest", "title: none | text: synthetic passage", "task: search result | query: synthetic question"},
		{"registry.ollama.ai/library/embeddinggemma:latest", "title: none | text: synthetic passage", "task: search result | query: synthetic question"},
		{"embeddinggemma-2-text-r914f7f8", "title: none | text: synthetic passage", "task: search result | query: synthetic question"},
		{"embeddinggemma2-text-f32-768-v1", "title: none | text: synthetic passage", "task: search result | query: synthetic question"},
		{"ggml-org/embeddinggemma-300M-GGUF:Q8_0", "title: none | text: synthetic passage", "task: search result | query: synthetic question"},
		{"ollama:hf.co/ggml-org/embeddinggemma-300M-GGUF:Q8_0", "title: none | text: synthetic passage", "task: search result | query: synthetic question"},
		{"nomic-embed-text:v1.5", "search_document: synthetic passage", "search_query: synthetic question"},
		{"ollama:nomic-embed-text", "search_document: synthetic passage", "search_query: synthetic question"},
		{"library/nomic-embed-text:v1.5", "search_document: synthetic passage", "search_query: synthetic question"},
		{"registry.ollama.ai/library/nomic-embed-text:v1.5", "search_document: synthetic passage", "search_query: synthetic question"},
		{"nomic-ai/nomic-embed-text-v1.5-GGUF:F16", "search_document: synthetic passage", "search_query: synthetic question"},
		{embedlocal.Nemotron35Embed8BModel, "passage: synthetic passage", "query: synthetic question"},
		{"W4D/Nemotron-3.5-Embed-1B-GGUF:Q4_K_M", "passage: synthetic passage", "query: synthetic question"},
		{"W4D/Nemotron-3.5-Embed-1B-GGUF:Q8_0", "passage: synthetic passage", "query: synthetic question"},
		{"W4D/Nemotron-3.5-Embed-8B-GGUF:Q4_K_M", "passage: synthetic passage", "query: synthetic question"},
		{"hf.co/W4D/Nemotron-3.5-Embed-8B-GGUF:Q4_K_M", "passage: synthetic passage", "query: synthetic question"},
		{"bartowski/granite-embedding-30m-english-GGUF:F16", "synthetic passage", "synthetic question"},
		{"Example@V2", "synthetic passage", "synthetic question"},
		{strings.Repeat("m", 200), "synthetic passage", "synthetic question"},
	} {
		t.Run(tc.model, func(t *testing.T) {
			var received struct {
				Model  string              `json:"model"`
				Inputs []embedclient.Input `json:"inputs"`
			}
			handler := embedserver.Handler(serverTestBackend{}, []string{tc.model})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if !assert.NoError(t, err) {
					return
				}
				if !assert.NoError(t, json.Unmarshal(body, &received)) {
					return
				}
				r.Body = io.NopCloser(bytes.NewReader(body))
				handler.ServeHTTP(w, r)
			}))
			defer server.Close()
			dims := 2
			if tc.model == embedlocal.Nemotron35Embed8BModel || strings.Contains(tc.model, "Nemotron-3.5-Embed-8B-GGUF") {
				dims = 4096
			}
			target := processing.LocalTextTarget{EmbeddingServer: server.URL, EmbeddingModel: tc.model, EmbeddingDimensions: dims}
			candidate, _, err := localTextServerCandidateWithBindings(cfg, target, "archive", nil)
			require.NoError(t, err)
			profile := candidate.EmbeddingProfiles["semantic"]
			require.Equal(t, tc.model, profile.Embedder.Model)
			if !strings.Contains(tc.model, "nomic") {
				require.False(t, ids[profile.CompatibilityID])
				ids[profile.CompatibilityID] = true
				require.Equal(t, "server/"+store.LengthPrefixedSHA256(tc.model)+"/search/v1", profile.CompatibilityID)
			} else {
				require.Equal(t, "nomic/search/v1", profile.CompatibilityID)
			}
			candidate.EmbeddingProfiles = map[string]config.EmbeddingProfileConfig{"semantic": profile}
			bundle, err := configureEmbeddingRuntimeBundle(candidate)
			require.NoError(t, err)
			provider := bundle.providers["semantic"]
			descriptor := provider.Descriptor()
			auth := document.EmbeddingAuthorization{ProviderID: descriptor.ID, DescriptorFingerprint: descriptor.Fingerprint, PolicyFingerprint: descriptor.PolicyFingerprint, MaxBatchItems: 2, MaxInputBytes: 1024, MaxResponseBytes: 1 << 20}
			_, err = document.ExecuteEmbedding(t.Context(), provider, []document.EmbeddingInput{
				{Key: "document", Role: document.EmbeddingRoleDocument, Kind: document.EmbeddingInputRenditionChunk, Text: "synthetic passage"},
				{Key: "query", Role: document.EmbeddingRoleQuery, Kind: document.EmbeddingInputQueryText, Text: "synthetic question"},
			}, auth)
			require.NoError(t, err)
			require.Equal(t, tc.model, received.Model)
			require.Len(t, received.Inputs, 2)
			require.Equal(t, tc.document, received.Inputs[0].Text)
			require.Equal(t, tc.query, received.Inputs[1].Text)
		})
	}
}

type syntheticResolver struct {
	address netip.Addr
	cancel  context.CancelFunc
}

func (r syntheticResolver) LookupNetIP(context.Context, string, string) ([]netip.Addr, error) {
	if r.cancel != nil {
		r.cancel()
	}
	return []netip.Addr{r.address}, nil
}

func TestLocalTextServerPlaintextEgress(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	defer server.Close()
	u, err := url.Parse(server.URL)
	require.NoError(t, err)
	cfg := localTextSourceConfig(t, server.URL, "source-revision", "prefix-free", "DOCBANK_TEST_SOURCE_KEY")
	for _, tc := range []struct {
		name, scheme, ip string
		want             string
	}{{"loopback", "http", "127.0.0.1", "success"}, {"public HTTP", "http", "192.0.2.10", "denied"}, {"link-local HTTP", "http", "169.254.1.2", "denied"}, {"public HTTPS", "https", "192.0.2.10", "allowed"}} {
		t.Run(tc.name, func(t *testing.T) {
			target := processing.LocalTextTarget{EmbeddingServer: tc.scheme + "://server.example:" + u.Port(), EmbeddingModel: "synthetic-model", EmbeddingDimensions: 2}
			candidate, _, err := localTextServerCandidateWithBindings(cfg, target, "archive", nil)
			require.NoError(t, err)
			profile, err := candidate.EmbeddingProfile("semantic")
			require.NoError(t, err)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			resolver := syntheticResolver{address: netip.MustParseAddr(tc.ip)}
			if tc.want == "allowed" {
				resolver.cancel = cancel
			}
			transport, err := providerhttp.NewTransport(providerEgressPolicy(profile.Runtime.ProviderEgressConfig), resolver)
			require.NoError(t, err)
			defer transport.CloseIdleConnections()
			if tc.want == "allowed" {
				_, err = transport.DialTLSContext(ctx, "tcp", "server.example:"+u.Port())
				require.ErrorIs(t, err, context.Canceled)
				return
			}
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.EmbeddingServer, nil)
			require.NoError(t, err)
			resp, err := (&http.Client{Transport: transport}).Do(req)
			switch tc.want {
			case "success":
				require.NoError(t, err)
				require.NoError(t, resp.Body.Close())
				require.Equal(t, http.StatusNoContent, resp.StatusCode)
			case "denied":
				require.ErrorIs(t, err, providerhttp.ErrAddressDenied)
			}
		})
	}
}

func TestSharedEmbeddingServer(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", os.Getenv("HOME"))
	t.Setenv("DO_NOT_TRACK", "1")
	root := t.TempDir()
	t.Setenv("DOCBANK_HOME", root)
	var mu sync.Mutex
	models := map[string]int{}
	handler := embedserver.Handler(serverTestBackend{}, []string{"text-model", "text-model-2"})
	server := httptest.NewServer(http.StripPrefix("/api/v1/servers/alpha", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
			http.Error(w, "failed to read request body", http.StatusBadRequest)
			return
		}
		var request struct {
			Model string `json:"model"`
		}
		if json.Unmarshal(body, &request) == nil && request.Model != "" {
			mu.Lock()
			models[request.Model]++
			mu.Unlock()
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		handler.ServeHTTP(w, r)
	})))
	t.Cleanup(server.Close)
	record := func(model string, apps ...string) {
		t.Helper()
		current, _, err := embedlocal.ServerFor(sharedChoiceApp)
		require.NoError(t, err)
		current.URL, current.Model, current.Dimensions, current.Apps = server.URL+"/api/v1/servers/alpha", model, 2, apps
		require.NoError(t, embedlocal.RecordServer(t.Context(), current))
	}
	var connection *daemonconn.Connection
	var stop func()
	start := func() {
		t.Helper()
		var err error
		stop, _ = startServeReady(t)
		connection, err = daemonconn.Ensure(t.Context())
		require.NoError(t, err)
		settleDaemon(t)
	}
	restart := func() {
		t.Helper()
		require.NoError(t, connection.Close())
		stop()
		waitForDaemonStop(t, root)
		start()
	}
	status := func() api.LocalTextStatus {
		t.Helper()
		status, err := connection.API().GetLocalTextStatus(t.Context())
		require.NoError(t, err)
		return *status
	}

	start()
	layout, err := home.Resolve()
	require.NoError(t, err)
	catalog, err := store.Open(t.Context(), layout.DBPath())
	require.NoError(t, err)
	rootID := catalog.RootID()
	require.NoError(t, catalog.Close())
	text := "lease renewal document"
	receipt, err := connection.Upload(t.Context(), rootID, "lease.txt", "text/plain", fmt.Sprintf("%x", sha256.Sum256([]byte(text))), int64(len(text)), strings.NewReader(text))
	require.NoError(t, err)
	settleDaemon(t)
	found := func() bool {
		t.Helper()
		results, err := connection.SearchDocuments(t.Context(), api.DocumentSearchRequest{Profile: config.LocalTextProfile, Query: "lease renewal", Mode: "semantic", Limit: 5, Scope: &api.DocumentSearchScope{Kind: "all_live"}})
		require.NoError(t, err)
		return slices.ContainsFunc(results.Results, func(result api.DocumentSearchResult) bool { return result.NodeID == receipt.Node.ID })
	}

	record("text-model", "other-app")
	restart()
	require.False(t, status().Active, "a server that doesn't list Docbank is ignored")

	record("text-model", sharedChoiceApp)
	restart()
	got := status()
	require.True(t, got.Active)
	require.Equal(t, strings.TrimPrefix(server.URL, "http://")+"/api/v1/servers/alpha", got.Server)
	require.NoFileExists(t, filepath.Join(root, "local-text.json"))
	require.True(t, found(), "the existing document is embedded after restart")

	record("text-model-2", sharedChoiceApp)
	restart()
	defer func() { require.NoError(t, connection.Close()); stop() }()
	require.True(t, status().Active)
	mu.Lock()
	newModel := models["text-model-2"]
	mu.Unlock()
	require.Positive(t, newModel)
	require.True(t, found(), "the existing document is embedded with the new model")
}
func TestLocalTextReportCLI(t *testing.T) {
	t.Run("unavailable", func(t *testing.T) {
		t.Setenv("DOCBANK_HOME", filepath.Join(t.TempDir(), "absent"))
		out, err := runCLI(t, "processing", "local", "--dry-run", "--json")
		require.NoError(t, err)
		require.JSONEq(t, `{"available":false,"reason":"daemon_unavailable"}`, out)
		_, err = os.Stat(os.Getenv("DOCBANK_HOME"))
		require.ErrorIs(t, err, os.ErrNotExist)
	})
	t.Run("flag pairing", func(t *testing.T) {
		for _, flag := range []string{"--dry-run", "--json"} {
			cmd := newProcessingLocalCommand()
			cmd.SetArgs([]string{flag})
			require.ErrorContains(t, cmd.Execute(), "must be provided together")
		}
	})
	for _, tc := range []struct{ name, response, want string }{
		{"running", `{"lanes":[{"profile":"pdf","binding":"chunk","input_kind":"text","provider":"example","model":"model","endpoint":"https://example.com/v1","dimensions":2,"existing":true,"moves":true,"reason":""}]}`, `{"available":true,"lanes":[{"profile":"pdf","binding":"chunk","input_kind":"text","provider":"example","model":"model","endpoint":"https://example.com/v1","dimensions":2,"existing":true,"moves":true,"reason":""}]}`},
		{"reason passthrough", `{"lanes":[],"reason":"processing profile is not configured"}`, `{"available":true,"lanes":[],"reason":"processing profile is not configured"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupFakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "/api/v1/processing/local/lanes", r.URL.Path)
				assert.Equal(t, http.MethodPost, r.Method)
				var body api.LocalTextPlanRequest
				if assert.NoError(t, json.UnmarshalRead(r.Body, &body)) {
					assert.Equal(t, api.LocalTextPlanRequest{Server: "auto", EmbeddingServer: "https://192.0.2.1/v1", EmbeddingModel: "model", EmbeddingDimensions: 2}, body)
				}
				w.Header().Set("Content-Type", "application/json")
				_, err := io.WriteString(w, tc.response)
				assert.NoError(t, err)
			})
			out, err := runCLI(t, "processing", "local", "--dry-run", "--json", "--embedding-server", "https://192.0.2.1/v1", "--embedding-model", "model", "--embedding-dimensions", "2")
			require.NoError(t, err)
			require.JSONEq(t, tc.want, out)
		})
	}
}
