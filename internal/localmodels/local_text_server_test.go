package localmodels

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/providerhttp"
	"go.kenn.io/docbank/document/voyage"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/modelruntime"
	"go.kenn.io/docbank/internal/modelruntimetest"
	"go.kenn.io/docbank/internal/processing"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/kennembed/embedserver"
	"go.kenn.io/kit/embedclient"
	"go.kenn.io/kit/embedlocal"
	"go.kenn.io/kit/secretref"
)

func TestLocalTextServerMediaEligibility(t *testing.T) {
	for _, name := range []string{"text-only", "kit", "unsupported-input"} {
		t.Run(name, func(t *testing.T) {
			cfg := modelruntimetest.LocalTextSourceConfig(t, "http://127.0.0.1:12345", "source-revision", "prefix-free", "DOCBANK_TEST_SOURCE_KEY")
			cfg = modelruntimetest.AddSyntheticVoyageMedia(t, t.TempDir(), cfg)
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
				profile.Runtime.AdapterContract = modelruntime.BridgeEmbeddingAdapterV2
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
	cfg := modelruntimetest.LocalTextSourceConfig(t, "http://127.0.0.1:12345", "source-revision", "prefix-free", "DOCBANK_TEST_SOURCE_KEY")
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
	cfg := modelruntimetest.LocalTextSourceConfig(t, "http://127.0.0.1:12345", "source-revision", "prefix-free", "DOCBANK_TEST_SOURCE_KEY")
	target := processing.LocalTextTarget{EmbeddingServer: "http://127.0.0.1:12346/v1", EmbeddingModel: embedlocal.Granite30MModel, EmbeddingDimensions: 384}
	candidate, _, err := localTextServerCandidateWithBindings(cfg, target, "archive", nil)
	require.NoError(t, err)
	profile, err := candidate.EmbeddingProfile("semantic")
	require.NoError(t, err)
	assert.Equal(t, 510, profile.Chunk.MaxTokens)
	assert.Equal(t, 510, profile.MaxInputTokens)
}

func TestLocalTextServerRetainsContextualText(t *testing.T) {
	cfg, profile := modelruntimetest.VoyageTextRuntimeConfig(t)
	profile.Model = voyage.ContextualModel
	profile.Runtime.ModelRevision = voyage.HostedAliasRevision
	profile.Runtime.DeploymentEpoch = voyage.HostedAliasRevision
	cfg.EmbeddingProfiles["voyage-text"] = profile
	input, err := cfg.EmbeddingModelInput("voyage-text")
	require.NoError(t, err)
	contextual := modelruntime.VoyageRuntimeProfile(profile, input)
	contextual.Mode, contextual.ChunkerVersion = voyage.EmbeddingModeContextual, "1.0.0"
	contextual.DeploymentEpoch = ""
	contextual.Descriptor.SupportsTextQuery = false
	pinned, err := modelruntime.FinalizeVoyageEmbeddingDescriptor(contextual)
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
		_, _ = RestoreTextTargets(config.Config{}, map[string]processing.ProfileConfig{}, choice, func(target processing.LocalTextTarget, name string) (map[string]processing.ProfileConfig, config.Config, []processing.LocalTextRetained, error) {
			seen[name] = target
			return nil, config.Config{}, nil, errors.New("synthetic projection")
		}, slog.New(slog.DiscardHandler))
		return seen
	}
	media := config.LocalTextServer{Server: "http://server-a.example/v1", Model: "gemini-embedding-2", Dimensions: 2}
	t.Run("derived media server", func(t *testing.T) {
		root := t.TempDir()
		require.NoError(t, SaveTextChoice(root, config.LocalTextConfig{Targets: map[string]config.LocalTextSelection{"archive": {Target: media}, "photos": {Target: media}}}))
		text := processing.LocalTextTarget{EmbeddingServer: "http://server-b.example/v1", EmbeddingModel: "text-model", EmbeddingDimensions: 2}
		choice, err := mergeLocalTextTargets(root, []string{"archive"}, text)
		require.NoError(t, err)
		seen := restore(choice)
		require.Equal(t, text, seen["archive"])
		require.Equal(t, processing.LocalTextTarget{EmbeddingServer: media.Server, EmbeddingModel: media.Model, EmbeddingDimensions: media.Dimensions}, seen["photos"])
		require.Equal(t, media, choice.Targets["photos"].Target)
		require.Nil(t, choice.Targets["photos"].Media)
		require.Equal(t, media, *choice.Targets["archive"].Media)
		require.NoError(t, SaveTextChoice(root, choice))
		choice, err = mergeLocalTextTargets(root, []string{"photos"}, text)
		require.NoError(t, err)
		require.Equal(t, media, *choice.Targets["photos"].Media)
		require.Equal(t, media, *choice.Targets["archive"].Media)
	})
	t.Run("refresh retained media key on same server", func(t *testing.T) {
		root := t.TempDir()
		require.NoError(t, SaveTextChoice(root, config.LocalTextConfig{Targets: map[string]config.LocalTextSelection{"archive": {Target: media}}}))
		text := processing.LocalTextTarget{EmbeddingServer: media.Server, EmbeddingModel: "text-model", EmbeddingDimensions: 2}
		first, moved := filepath.Join(root, "first.key"), filepath.Join(root, "moved.key")
		for _, file := range []string{first, moved, ""} {
			text.EmbeddingAPIKeyFile = file
			choice, err := mergeLocalTextTargets(root, []string{"archive"}, text)
			require.NoError(t, err)
			require.Equal(t, cmp.Or(file, moved), choice.Targets["archive"].Media.APIKeyFile)
			require.NoError(t, SaveTextChoice(root, choice))
		}
	})
	t.Run("separate server key files", func(t *testing.T) {
		root := t.TempDir()
		cfg := modelruntimetest.LocalTextSourceConfig(t, "http://127.0.0.1:12345", "source-revision", "prefix-free", "DOCBANK_TEST_SOURCE_KEY")
		cfg = modelruntimetest.AddSyntheticVoyageMedia(t, root, cfg)
		recipe := cfg.ProcessingProfiles["archive"]
		recipe.Embeddings = append(recipe.Embeddings, "media")
		cfg.ProcessingProfiles["archive"] = recipe
		text := processing.LocalTextTarget{EmbeddingServer: "http://127.0.0.1:12346/v1", EmbeddingModel: "text-model", EmbeddingDimensions: 2}
		anonymous, _, err := localTextServerCandidateWithBindings(cfg, text, "archive", nil)
		require.NoError(t, err)
		require.Equal(t, "credential:embedding-server", anonymous.EmbeddingProfiles["semantic"].CredentialBinding)
		previous := media
		previous.Server = "http://127.0.0.1:12347/v1"
		previous.APIKeyFile = filepath.Join(root, "media.key")
		text.EmbeddingAPIKeyFile = filepath.Join(root, "text.key")
		require.NoError(t, secretref.WriteFile(previous.APIKeyFile, "media-key"))
		require.NoError(t, secretref.WriteFile(text.EmbeddingAPIKeyFile, "text-key"))
		choice := config.LocalTextConfig{Targets: map[string]config.LocalTextSelection{"archive": {Target: previous}}}
		candidate, _, err := TextServerCandidate(cfg, choice, text, "archive")
		require.NoError(t, err)
		textProfile, mediaProfile := candidate.EmbeddingProfiles["semantic"], candidate.EmbeddingProfiles["media-kit"]
		require.Equal(t, text.EmbeddingAPIKeyFile, textProfile.Embedder.APIKey.File)
		require.Equal(t, previous.APIKeyFile, mediaProfile.Embedder.APIKey.File)
		require.NotEqual(t, textProfile.CredentialBinding, mediaProfile.CredentialBinding)
		_, err = modelruntime.ConfigureEmbeddingRuntimeBundle(candidate)
		require.NoError(t, err)
		text.EmbeddingServer = previous.Server
		candidate, _, err = TextServerCandidate(cfg, choice, text, "archive")
		require.NoError(t, err)
		require.Equal(t, text.EmbeddingAPIKeyFile, candidate.EmbeddingProfiles["media-kit"].Embedder.APIKey.File)
	})
	t.Run("separate text and media servers", func(t *testing.T) {
		root := t.TempDir()
		oldTarget := config.LocalTextServer{Server: "http://server-b.example/v1", Model: "text-model", Dimensions: 2}
		bindings := map[string]string{"media": "media-kit", "images": "images-kit"}
		old := config.LocalTextConfig{Targets: map[string]config.LocalTextSelection{"archive": {Target: oldTarget}, "photos": {Target: oldTarget, Media: &media, Bindings: bindings}}}
		require.NoError(t, SaveTextChoice(root, old))
		target := processing.LocalTextTarget{EmbeddingServer: "http://server-c.example/v1", EmbeddingModel: "gemini-embedding-2", EmbeddingDimensions: 2}
		choice, err := mergeLocalTextTargets(root, []string{"archive"}, target)
		require.NoError(t, err)
		require.NoError(t, SaveTextChoice(root, choice))
		choice, err = ReadTextChoice(root)
		require.NoError(t, err)
		seen := restore(choice)
		require.Equal(t, processing.LocalTextTarget{EmbeddingServer: oldTarget.Server, EmbeddingModel: oldTarget.Model, EmbeddingDimensions: oldTarget.Dimensions}, seen["photos"])
		require.Equal(t, media, *choice.Targets["photos"].Media)
		require.Equal(t, bindings, choice.Targets["photos"].Bindings)
	})
}

func TestLocalTextServerClearsRemovedMediaBindings(t *testing.T) {
	root := t.TempDir()
	cfg := modelruntimetest.LocalTextSourceConfig(t, "http://127.0.0.1:12345", "source-revision", "prefix-free", "DOCBANK_TEST_SOURCE_KEY")
	cfg = modelruntimetest.AddSyntheticVoyageMedia(t, root, cfg)
	oldServer := config.LocalTextServer{Server: "http://server-a.example/v1", Model: "gemini-embedding-2", Dimensions: 2}
	oldBindings := map[string]string{"media": "media-kit"}
	choice := config.LocalTextConfig{Targets: map[string]config.LocalTextSelection{"photos": {Target: oldServer, Bindings: oldBindings}, "archive": {Target: oldServer, Bindings: oldBindings}}}
	require.NoError(t, SaveTextChoice(root, choice))
	recipe := cfg.ProcessingProfiles["photos"]
	recipe.Embeddings = []string{"semantic"}
	recipe.Rendition = cfg.ProcessingProfiles["archive"].Rendition
	cfg.ProcessingProfiles["photos"] = recipe
	_, err := cfg.ProcessingProfile("photos")
	require.NoError(t, err)
	var restart atomic.Bool
	save := TextTargetSaver(root, &restart, SaveTextChoice, func(target processing.LocalTextTarget, name string) (config.Config, []processing.LocalTextRetained, error) {
		return TextServerCandidate(cfg, choice, target, name)
	})
	target := processing.LocalTextTarget{EmbeddingServer: "http://server-b.example/v1", EmbeddingModel: "gemini-embedding-2", EmbeddingDimensions: 2}
	require.NoError(t, save([]string{"photos"}, target))
	saved, err := ReadTextChoice(root)
	require.NoError(t, err)
	require.Empty(t, saved.Targets["photos"].Bindings)
	require.Equal(t, oldBindings, saved.Targets["archive"].Bindings)
	require.True(t, restart.Load())
}

func TestLocalTextServerFailedRestoreRemovesOriginalProfile(t *testing.T) {
	cfg := modelruntimetest.LocalTextSourceConfig(t, "http://127.0.0.1:12345", "source-revision", "prefix-free", "DOCBANK_TEST_SOURCE_KEY")
	cfg = modelruntimetest.AddSyntheticVoyageMedia(t, t.TempDir(), cfg)
	recipe := cfg.ProcessingProfiles["photos"]
	recipe.Embeddings = append(recipe.Embeddings, "media-kit")
	cfg.ProcessingProfiles["photos"] = recipe
	cfg.EmbeddingProfiles["media-kit"] = cfg.EmbeddingProfiles["media"]
	_, err := cfg.ProcessingProfile("photos")
	require.NoError(t, err)
	choice := config.LocalTextConfig{Targets: map[string]config.LocalTextSelection{"photos": {Target: config.LocalTextServer{Server: "http://server.example/v1", Model: "gemini-embedding-2", Dimensions: 2}, Bindings: map[string]string{"media": "media-kit"}}}}
	profiles := map[string]processing.ProfileConfig{"photos": {}}
	_, selected := RestoreTextTargets(cfg, profiles, choice, func(target processing.LocalTextTarget, name string) (map[string]processing.ProfileConfig, config.Config, []processing.LocalTextRetained, error) {
		candidate, retained, err := TextServerCandidate(cfg, choice, target, name)
		return nil, candidate, retained, err
	}, slog.New(slog.DiscardHandler))
	require.Empty(t, selected)
	require.NotContains(t, profiles, "photos")
}

func TestLocalTextServerRestoreSkipsAnOutdatedPDFProfile(t *testing.T) {
	cfg := modelruntimetest.LocalTextSourceConfig(t, "http://127.0.0.1:12345", "source-revision", "prefix-free", "DOCBANK_TEST_SOURCE_KEY")
	pdf := modelruntimetest.PDFTextRuntimeConfig(t)
	outdated := pdf.RenditionProfiles["pdf"]
	outdated.DescriptorFingerprint = strings.Repeat("0", 64)
	cfg.RenditionProfiles["pdf"] = outdated
	recipe := cfg.ProcessingProfiles["archive"]
	recipe.Rendition = "pdf"
	cfg.ProcessingProfiles["pdf-archive"] = recipe
	target := config.LocalTextSelection{Target: config.LocalTextServer{Server: "http://server.example/v1", Model: "text-model", Dimensions: 2}}
	choice := config.LocalTextConfig{Targets: map[string]config.LocalTextSelection{"archive": target, "pdf-archive": target}}
	profiles := modelruntimetest.RuntimeProfiles(t, cfg)
	require.NotContains(t, profiles, "pdf-archive")
	_, selected := RestoreTextTargets(cfg, profiles, choice, func(target processing.LocalTextTarget, name string) (map[string]processing.ProfileConfig, config.Config, []processing.LocalTextRetained, error) {
		candidate, retained, err := TextServerCandidate(cfg, choice, target, name)
		require.NoError(t, err)
		return modelruntimetest.RuntimeProfiles(t, candidate), candidate, retained, nil
	}, slog.New(slog.DiscardHandler))
	require.Equal(t, []string{"archive"}, selected, "other selections still apply")
	require.NotContains(t, profiles, "pdf-archive", "the service rejects a profile without a provider")
}

func TestLocalTextServerBindingCollision(t *testing.T) {
	cfg := modelruntimetest.LocalTextSourceConfig(t, "http://127.0.0.1:12345", "source-revision", "prefix-free", "DOCBANK_TEST_SOURCE_KEY")
	cfg = modelruntimetest.AddSyntheticVoyageMedia(t, t.TempDir(), cfg)
	target := processing.LocalTextTarget{EmbeddingServer: "http://127.0.0.1:12346/v1", EmbeddingModel: "gemini-embedding-2", EmbeddingDimensions: 2}
	candidate, retained, err := localTextServerCandidateWithBindings(cfg, target, "photos", nil)
	require.NoError(t, err)
	require.Contains(t, candidate.ProcessingProfiles["photos"].Embeddings, "media-kit")
	require.Equal(t, "media", candidate.EmbeddingProfiles["media-kit"].Runtime.MediaFallbackBinding)
	require.Contains(t, retained, processing.LocalTextRetained{Binding: "media", Reason: VoyageMediaRetained})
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

func TestLocalTextServerModelInput(t *testing.T) {
	cfg := modelruntimetest.LocalTextSourceConfig(t, "http://127.0.0.1:12345", "source-revision", "prefix-free", "DOCBANK_TEST_SOURCE_KEY")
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
			handler := embedserver.Handler(modelruntimetest.ServerTestBackend{}, []string{tc.model})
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
				require.Equal(t, "server/"+processingstore.LengthPrefixedSHA256(tc.model)+"/search/v1", profile.CompatibilityID)
			} else {
				require.Equal(t, "nomic/search/v1", profile.CompatibilityID)
			}
			candidate.EmbeddingProfiles = map[string]config.EmbeddingProfileConfig{"semantic": profile}
			bundle, err := modelruntime.ConfigureEmbeddingRuntimeBundle(candidate)
			require.NoError(t, err)
			provider := bundle.Providers["semantic"]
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

func TestLocalTextServerPlaintextEgress(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	defer server.Close()
	u, err := url.Parse(server.URL)
	require.NoError(t, err)
	cfg := modelruntimetest.LocalTextSourceConfig(t, server.URL, "source-revision", "prefix-free", "DOCBANK_TEST_SOURCE_KEY")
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
			resolver := modelruntimetest.SyntheticResolver{Address: netip.MustParseAddr(tc.ip)}
			if tc.want == "allowed" {
				resolver.Cancel = cancel
			}
			transport, err := providerhttp.NewTransport(modelruntime.ProviderEgressPolicy(profile.Runtime.ProviderEgressConfig), resolver)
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
