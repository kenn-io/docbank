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
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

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
	for _, name := range []string{"voyage", "text-only", "kit", "contextual"} {
		t.Run(name, func(t *testing.T) {
			cfg := localTextSourceConfig(t, "http://127.0.0.1:12345", "source-revision", "prefix-free", "DOCBANK_TEST_SOURCE_KEY")
			cfg = addSyntheticVoyageMedia(t, t.TempDir(), cfg)
			target := processing.LocalTextTarget{EmbeddingServer: "http://127.0.0.1:12346/v1", EmbeddingModel: "gemini-embedding-2", EmbeddingDimensions: 2}
			if name == "contextual" {
				p := cfg.EmbeddingProfiles["semantic"]
				p.Model = "voyage-context-4"
				cfg.EmbeddingProfiles["semantic"] = p
				_, retained, err := localTextServerCandidateWithBindings(cfg, target, "archive", nil)
				require.ErrorIs(t, err, processing.ErrProfileNotConfigured)
				require.Contains(t, retained, "archive: contextual text stays with its provider")
				return
			}
			switch name {
			case "kit":
				media, err := serverEmbedding(cfg.EmbeddingProfiles["media"], processing.LocalTextTarget{EmbeddingServer: "http://127.0.0.1:12345/v1", EmbeddingModel: target.EmbeddingModel, EmbeddingDimensions: 2}, true, "")
				require.NoError(t, err)
				cfg.EmbeddingProfiles["media"] = media
			case "text-only":
				target.EmbeddingModel = "text-model"
			}
			candidate, retained, err := localTextServerCandidateWithBindings(cfg, target, "photos", nil)
			if name == "text-only" {
				require.ErrorIs(t, err, processing.ErrProfileNotConfigured)
				require.Contains(t, retained, "photos: Voyage media stays with its provider for this text-only model")
				return
			}
			require.NoError(t, err)
			if name == "kit" {
				require.Equal(t, target.EmbeddingServer, candidate.EmbeddingProfiles["media"].Embedder.BaseURL)
				return
			}
			require.Contains(t, candidate.ProcessingProfiles["photos"].Embeddings, "media-kit")
			require.Equal(t, "media", candidate.EmbeddingProfiles["media-kit"].Runtime.MediaFallbackBinding)
			require.Contains(t, retained, "photos: unsupported media such as GIF, files over 20 MiB, PDFs over six pages, and MP4s over two minutes stay with Voyage and remain available for export")
		})
	}
}

func TestLocalTextServerPreviewExplainsGIF(t *testing.T) {
	cfg := localTextSourceConfig(t, "http://127.0.0.1:12345", "source-revision", "prefix-free", "DOCBANK_TEST_SOURCE_KEY")
	cfg = addSyntheticVoyageMedia(t, t.TempDir(), cfg)
	target := processing.LocalTextTarget{EmbeddingServer: "http://127.0.0.1:12346/v1", EmbeddingModel: "gemini-embedding-2", EmbeddingDimensions: 2}
	_, retained, err := localTextServerCandidateWithBindings(cfg, target, "photos", nil)
	require.NoError(t, err)
	var output bytes.Buffer
	cmd := newProcessingLocalCommand()
	cmd.SetOut(&output)
	require.NoError(t, writeLocalTextPlan(cmd, api.LocalTextPlan{Target: &target, Retained: retained}))
	require.Contains(t, output.String(), "GIF", "the preview must explain that GIF media stays with Voyage")
}

func TestLocalTextServerRetainsUnselectedProfiles(t *testing.T) {
	for _, oldModel := range []string{"text-model", "gemini-embedding-2"} {
		for _, newModel := range []string{"text-model", "gemini-embedding-2"} {
			t.Run(oldModel+"_to_"+newModel, func(t *testing.T) {
				root := t.TempDir()
				old := config.LocalTextConfig{Profiles: []string{"archive", "photos"}, EmbeddingServer: "http://server-a.example/v1", EmbeddingModel: oldModel, EmbeddingDimensions: 2}
				require.NoError(t, saveLocalText(root, old))
				target := processing.LocalTextTarget{EmbeddingServer: "http://server-b.example/v1", EmbeddingModel: newModel, EmbeddingDimensions: 2}
				// The photos profile lost consent and is absent from the second switch.
				choice, err := mergeLocalTextTargets(root, []string{"archive"}, target)
				require.NoError(t, err)
				seen := map[string]processing.LocalTextTarget{}
				_, _ = restoreLocalTextTargets(config.Config{}, map[string]processing.ProfileConfig{}, choice, func(target processing.LocalTextTarget, name string) (map[string]processing.ProfileConfig, config.Config, []string, error) {
					seen[name] = target
					return nil, config.Config{}, nil, errors.New("synthetic projection")
				}, slog.New(slog.NewTextHandler(io.Discard, nil)))
				require.Equal(t, target, seen["archive"])
				require.Equal(t, processing.LocalTextTarget{EmbeddingServer: old.EmbeddingServer, EmbeddingModel: old.EmbeddingModel, EmbeddingDimensions: old.EmbeddingDimensions}, seen["photos"], "an unselected profile must keep its previous server after restart")
			})
		}
	}
	t.Run("separate text and media servers", func(t *testing.T) {
		root := t.TempDir()
		media := config.LocalTextServer{Server: "http://server-a.example/v1", Model: "gemini-embedding-2", Dimensions: 2}
		old := config.LocalTextConfig{Profiles: []string{"archive", "photos"}, EmbeddingServer: "http://server-b.example/v1", EmbeddingModel: "text-model", EmbeddingDimensions: 2, MediaProfiles: map[string]config.LocalTextServer{"photos": media}}
		require.NoError(t, saveLocalText(root, old))
		target := processing.LocalTextTarget{EmbeddingServer: "http://server-c.example/v1", EmbeddingModel: "gemini-embedding-2", EmbeddingDimensions: 2}
		choice, err := mergeLocalTextTargets(root, []string{"archive"}, target)
		require.NoError(t, err)
		require.NoError(t, saveLocalText(root, choice))
		choice, err = readLocalText(root)
		require.NoError(t, err)
		seen := map[string]processing.LocalTextTarget{}
		_, _ = restoreLocalTextTargets(config.Config{}, map[string]processing.ProfileConfig{}, choice, func(target processing.LocalTextTarget, name string) (map[string]processing.ProfileConfig, config.Config, []string, error) {
			seen[name] = target
			return nil, config.Config{}, nil, errors.New("synthetic projection")
		}, slog.New(slog.NewTextHandler(io.Discard, nil)))
		require.Equal(t, processing.LocalTextTarget{EmbeddingServer: old.EmbeddingServer, EmbeddingModel: old.EmbeddingModel, EmbeddingDimensions: old.EmbeddingDimensions}, seen["photos"])
		require.Equal(t, media, choice.MediaProfiles["photos"])
	})
}

func TestLocalTextServerRetainedMediaIsDerivedFromRetainedProfile(t *testing.T) {
	root := t.TempDir()
	media := config.LocalTextServer{Server: "http://server-a.example/v1", Model: "gemini-embedding-2", Dimensions: 2}
	require.NoError(t, saveLocalText(root, config.LocalTextConfig{Profiles: []string{"archive", "photos"}, EmbeddingServer: media.Server, EmbeddingModel: media.Model, EmbeddingDimensions: media.Dimensions}))
	text := processing.LocalTextTarget{EmbeddingServer: "http://server-b.example/v1", EmbeddingModel: "text-model", EmbeddingDimensions: 2}
	choice, err := mergeLocalTextTargets(root, []string{"archive"}, text)
	require.NoError(t, err)
	require.Equal(t, media, choice.RetainedProfiles["photos"])
	require.NotContains(t, choice.MediaProfiles, "photos", "the retained profile already records its media server")
	require.Equal(t, media, choice.MediaProfiles["archive"])
	require.NoError(t, saveLocalText(root, choice))
	choice, err = mergeLocalTextTargets(root, []string{"photos"}, text)
	require.NoError(t, err)
	require.Equal(t, media, choice.MediaProfiles["photos"], "a later text-only switch must retain the omitted profile's media server")
	require.Equal(t, media, choice.MediaProfiles["archive"])
}

func TestLocalTextServerModelInputAndBindingCollision(t *testing.T) {
	cfg := localTextSourceConfig(t, "http://127.0.0.1:12345", "source-revision", "prefix-free", "DOCBANK_TEST_SOURCE_KEY")
	cfg = addSyntheticVoyageMedia(t, t.TempDir(), cfg)
	target := processing.LocalTextTarget{EmbeddingServer: "http://127.0.0.1:12346/v1", EmbeddingModel: "nomic-embed-text", EmbeddingDimensions: 2}
	candidate, _, err := localTextServerCandidateWithBindings(cfg, target, "archive", nil)
	require.NoError(t, err)
	input, err := candidate.EmbeddingModelInput("semantic")
	require.NoError(t, err)
	require.Equal(t, "search_document: passage", input.EncodeDocument("passage"))
	require.Equal(t, "search_query: question", input.EncodeQuery("question"))

	unrelated := cfg.EmbeddingProfiles["semantic"]
	cfg.EmbeddingProfiles["media-kit"] = unrelated
	target.EmbeddingModel = "gemini-embedding-2"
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

func TestLocalTextServerNomicTaggedModelInput(t *testing.T) {
	cfg := localTextSourceConfig(t, "http://127.0.0.1:12345", "source-revision", "prefix-free", "DOCBANK_TEST_SOURCE_KEY")
	target := processing.LocalTextTarget{EmbeddingServer: "http://127.0.0.1:12346/v1", EmbeddingModel: "nomic-embed-text:latest", EmbeddingDimensions: 2}
	candidate, _, err := localTextServerCandidateWithBindings(cfg, target, "archive", nil)
	require.NoError(t, err)
	require.Equal(t, "nomic-embed-text:latest", candidate.EmbeddingProfiles["semantic"].Embedder.Model)
	input, err := candidate.EmbeddingModelInput("semantic")
	require.NoError(t, err)
	require.Equal(t, "search_document: passage", input.EncodeDocument("passage"))
	require.Equal(t, "search_query: question", input.EncodeQuery("question"))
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
	var mixedSelector, retainedSelector api.ProcessingSelector
	for _, item := range []struct{ name, mime, profile, content string }{
		{"before.txt", "text/plain", "archive", "existing text"},
		{"before.png", "image/png", "photos", string(mediatest.PNG(16, 16, color.White))},
		{"mixed.png", "image/png", "mixed", string(mediatest.PNG(16, 16, color.White))},
		// Three minutes is past the server's two-minute video limit.
		{"long.mp4", "video/mp4", "photos", string(mediatest.MP4(16, 16, 3*60*1000))},
	} {
		hash := fmt.Sprintf("%x", sha256.Sum256([]byte(item.content)))
		receipt, err := connection.Upload(t.Context(), rootID, item.name, item.mime, hash, int64(len(item.content)), strings.NewReader(item.content))
		require.NoError(t, err)
		selector := api.ProcessingSelector{Profile: item.profile, NodeID: receipt.Node.ID, ContentVersionID: receipt.Node.CurrentVersionID}
		if item.profile == "mixed" {
			mixedSelector = selector
		}
		if item.name == "long.mp4" {
			retainedSelector = selector
		}
		review, err := connection.API().PlanDocumentProcessing(t.Context(), &apiclient.PlanDocumentProcessingRequestOptions{Body: &api.ProcessingPlanRequest{Selector: selector}})
		require.NoError(t, err)
		_, err = connection.API().GrantDocumentProcessingConsent(t.Context(), &apiclient.GrantDocumentProcessingConsentRequestOptions{Body: &api.ProcessingConsentGrantRequest{Selector: selector, PlanFingerprint: review.Fingerprint}})
		require.NoError(t, err)
	}
	require.NoError(t, connection.Close())
	output, err := exec.CommandContext(t.Context(), bin, "processing", "local", "--embedding-server", server.URL+"/api/v1/servers/example", "--embedding-model", "gemini-embedding-2", "--embedding-dimensions", "2").CombinedOutput()
	require.NoError(t, err, string(output))
	t.Logf("terminal output:\n%s", output)
	require.Contains(t, string(output), "profile:     archive")
	require.Contains(t, string(output), "profile:     photos")
	require.Contains(t, string(output), "documents before setup returns: archive 4, mixed 4, photos 4")
	require.Contains(t, string(output), "kept:        photos: unsupported media such as GIF, files over 20 MiB, PDFs over six pages, and MP4s over two minutes stay with Voyage and remain available for export")
	require.Contains(t, string(output), "Switched to the embedding server.")
	choice, err := readLocalText(root)
	require.NoError(t, err)
	require.Equal(t, []string{"archive", "mixed", "photos"}, choice.Profiles)
	refusal, err := exec.CommandContext(t.Context(), bin, "processing", "local", "--server", "local").CombinedOutput()
	require.Error(t, err)
	t.Logf("local switch refusal:\n%s", refusal)
	require.Contains(t, string(refusal), "embedding server is selected")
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
	t.Run("api similarity", func(t *testing.T) {
		vault, err := connection.API().VaultIdentity(t.Context())
		require.NoError(t, err)
		for _, tc := range []struct {
			selector api.ProcessingSelector
			binding  string
		}{{imageSelector, "media-kit"}, {retainedSelector, "media"}} {
			report, err := connection.SimilarDocuments(t.Context(), api.DocumentSimilarRequest{Selector: tc.selector, Limit: 5, Fence: api.DocumentSourceFence{VaultUID: vault.VaultID, ContentVersionIDs: []string{tc.selector.ContentVersionID}}})
			require.NoError(t, err)
			require.Equal(t, tc.binding, report.BindingID)
		}
		report, err := connection.SimilarDocuments(t.Context(), api.DocumentSimilarRequest{Selector: imageSelector, BindingID: "media", Limit: 5, Fence: api.DocumentSourceFence{VaultUID: vault.VaultID, ContentVersionIDs: []string{imageSelector.ContentVersionID}}})
		require.NoError(t, err)
		require.Equal(t, "media", report.BindingID, "an explicit binding remains authoritative")
		_, err = connection.SearchDocuments(t.Context(), api.DocumentSearchRequest{Profile: "photos", BindingID: "media", Query: "image", Mode: "semantic", Limit: 5, Scope: &api.DocumentSearchScope{Kind: "all_live"}})
		require.Error(t, err, "stored-vector similarity does not enable Voyage text queries")
	})
	t.Run("cli similarity", func(t *testing.T) {
		for _, tc := range []struct {
			selector api.ProcessingSelector
			binding  string
		}{{imageSelector, "media-kit"}, {retainedSelector, "media"}} {
			output, err := exec.CommandContext(t.Context(), bin, "search", "--similar-to", fmt.Sprintf("id:%d", tc.selector.NodeID), "--profile", "photos", "--source-version", tc.selector.ContentVersionID, "--json").CombinedOutput()
			require.NoError(t, err, string(output))
			var report api.DocumentSimilarReport
			require.NoError(t, json.Unmarshal(output, &report))
			require.Equal(t, tc.binding, report.BindingID)
		}
	})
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
	rejectBody := &api.LocalTextPlanRequest{Server: "auto", EmbeddingServer: reject.URL, EmbeddingModel: "gemini-embedding-2", EmbeddingDimensions: 2}
	rejectPlan, err := connection.API().PlanLocalText(t.Context(), &apiclient.PlanLocalTextRequestOptions{Body: rejectBody})
	require.NoError(t, err)
	_, err = connection.API().ApplyLocalText(t.Context(), &apiclient.ApplyLocalTextRequestOptions{Body: &api.LocalTextApplyRequest{Server: rejectBody.Server, EmbeddingServer: rejectBody.EmbeddingServer, EmbeddingModel: rejectBody.EmbeddingModel, EmbeddingDimensions: rejectBody.EmbeddingDimensions, PlanFingerprint: rejectPlan.Fingerprint, Consent: true}})
	require.ErrorContains(t, err, "embedding server is unavailable")
	after, err := readLocalText(root)
	require.NoError(t, err)
	require.Equal(t, choice, after)
	var requests atomic.Int64
	malformed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			embedserver.Handler(serverTestBackend{}, []string{"gemini-embedding-2"}).ServeHTTP(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"vectors":[]}`))
	}))
	defer malformed.Close()
	malformedBody := &api.LocalTextPlanRequest{Server: "auto", EmbeddingServer: malformed.URL, EmbeddingModel: "gemini-embedding-2", EmbeddingDimensions: 2}
	malformedPlan, err := connection.API().PlanLocalText(t.Context(), &apiclient.PlanLocalTextRequestOptions{Body: malformedBody})
	require.NoError(t, err)
	_, err = connection.API().ApplyLocalText(t.Context(), &apiclient.ApplyLocalTextRequestOptions{Body: &api.LocalTextApplyRequest{Server: malformedBody.Server, EmbeddingServer: malformedBody.EmbeddingServer, EmbeddingModel: malformedBody.EmbeddingModel, EmbeddingDimensions: malformedBody.EmbeddingDimensions, PlanFingerprint: malformedPlan.Fingerprint, Consent: true}})
	require.Error(t, err)
	require.Greater(t, requests.Load(), int64(1))
	afterMalformed, err := readLocalText(root)
	require.NoError(t, err)
	require.Equal(t, choice, afterMalformed)
	secondServer := httptest.NewServer(embedserver.Handler(serverTestBackend{}, []string{"gemini-embedding-2"}))
	defer secondServer.Close()
	mediaEndpoint := server.URL + "/api/v1/servers/example"
	t.Run("rejected document", func(t *testing.T) {
		for _, status := range []int{http.StatusBadRequest, http.StatusRequestEntityTooLarge} {
			t.Run(fmt.Sprint(status), func(t *testing.T) {
				var rejectedRequests atomic.Int64
				rejectDocuments := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if rejectedRequests.Add(1) == 1 {
						embedserver.Handler(serverTestBackend{}, []string{"gemini-embedding-2"}).ServeHTTP(w, r)
						return
					}
					http.Error(w, "synthetic document rejection", status)
				}))
				defer rejectDocuments.Close()
				rejectedBody := &api.LocalTextPlanRequest{Server: "auto", EmbeddingServer: rejectDocuments.URL, EmbeddingModel: "gemini-embedding-2", EmbeddingDimensions: 2}
				rejectedPlan, err := connection.API().PlanLocalText(t.Context(), &apiclient.PlanLocalTextRequestOptions{Body: rejectedBody})
				require.NoError(t, err)
				_, err = connection.API().ApplyLocalText(t.Context(), &apiclient.ApplyLocalTextRequestOptions{Body: &api.LocalTextApplyRequest{Server: rejectedBody.Server, EmbeddingServer: rejectedBody.EmbeddingServer, EmbeddingModel: rejectedBody.EmbeddingModel, EmbeddingDimensions: rejectedBody.EmbeddingDimensions, PlanFingerprint: rejectedPlan.Fingerprint, Consent: true}})
				require.ErrorContains(t, err, "processing consent was saved")
				require.Greater(t, rejectedRequests.Load(), int64(1))
				afterRejected, err := readLocalText(root)
				require.NoError(t, err)
				require.Equal(t, choice, afterRejected)
			})
		}
	})
	t.Run("pending restart", func(t *testing.T) {
		validBody := &api.LocalTextPlanRequest{Server: "auto", EmbeddingServer: secondServer.URL, EmbeddingModel: "gemini-embedding-2", EmbeddingDimensions: 2}
		secondBody := &api.LocalTextPlanRequest{Server: "auto", EmbeddingServer: server.URL, EmbeddingModel: "text-model", EmbeddingDimensions: 2}
		secondPlan, err := connection.API().PlanLocalText(t.Context(), &apiclient.PlanLocalTextRequestOptions{Body: secondBody})
		require.NoError(t, err)
		validPlan, err := connection.API().PlanLocalText(t.Context(), &apiclient.PlanLocalTextRequestOptions{Body: validBody})
		require.NoError(t, err)
		_, err = connection.API().ApplyLocalText(t.Context(), &apiclient.ApplyLocalTextRequestOptions{Body: &api.LocalTextApplyRequest{Server: validBody.Server, EmbeddingServer: validBody.EmbeddingServer, EmbeddingModel: validBody.EmbeddingModel, EmbeddingDimensions: validBody.EmbeddingDimensions, PlanFingerprint: validPlan.Fingerprint, Consent: true}})
		require.NoError(t, err)
		mediaEndpoint = secondServer.URL
		_, err = connection.API().PlanLocalText(t.Context(), &apiclient.PlanLocalTextRequestOptions{Body: secondBody})
		require.ErrorContains(t, err, "restart")
		_, err = connection.API().ApplyLocalText(t.Context(), &apiclient.ApplyLocalTextRequestOptions{Body: &api.LocalTextApplyRequest{Server: secondBody.Server, EmbeddingServer: secondBody.EmbeddingServer, EmbeddingModel: secondBody.EmbeddingModel, EmbeddingDimensions: secondBody.EmbeddingDimensions, PlanFingerprint: secondPlan.Fingerprint, Consent: true}})
		require.ErrorContains(t, err, "restart")
	})
	require.NoError(t, connection.Close())
	stopInProcess()
	start()
	textServer := httptest.NewServer(embedserver.Handler(serverTestBackend{}, []string{"text-model"}))
	defer textServer.Close()
	output, err = exec.CommandContext(t.Context(), bin, "processing", "local", "--embedding-server", textServer.URL, "--embedding-model", "text-model", "--embedding-dimensions", "2").CombinedOutput()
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
	require.Equal(t, mediaEndpoint, actualMediaEndpoint)
	require.Equal(t, textServer.URL, textEndpoint)
	require.NoError(t, connection.Close())
	stopAfterSwitch()
	choice, err = readLocalText(root)
	require.NoError(t, err)
	// A removed profile and a server address config now refuses both warn instead of blocking startup.
	choice.Profiles, choice.EmbeddingServer = append(choice.Profiles, "removed"), server.URL+"/embeddings"
	require.NoError(t, saveLocalText(root, choice))
	start()
	waitForDaemon(t, root)
}

func TestLocalTextServerFlags(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", os.Getenv("HOME"))
	t.Setenv("DOCBANK_HOME", t.TempDir())
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--embedding-server", "http://example.test"}, "must be provided together"},
		{[]string{"--embedding-server", "http://example.test", "--embedding-model", "model", "--embedding-dimensions", "2", "--server", "auto"}, "cannot be combined"},
	} {
		cmd := newProcessingLocalCommand()
		cmd.SetArgs(tc.args)
		require.ErrorContains(t, cmd.Execute(), tc.want)
	}
}
