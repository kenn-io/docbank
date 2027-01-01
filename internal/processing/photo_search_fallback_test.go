package processing

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/query"
)

func TestSearchPhotosUnbuiltIndexFallback(t *testing.T) {
	t.Parallel()
	x := newImageEmbeddingService(t, newPhotoDescriptionFixture(t))
	t.Cleanup(x.service.Stop)
	mustConsent(t, x.f.catalog, processingstore.ProcessingConsentGrantRequest{
		Principal: x.service.principal, Scope: x.service.scope,
		ProfileFingerprint:    x.service.profiles["images"].record.Fingerprint,
		DisclosureFingerprint: x.binding.DisclosureFingerprint,
		InputClasses:          []string{"query_text"}, RetainedArtifactClasses: []string{},
	})

	result := mustSearchPhotos(t, x.service, photostore.PhotoBrowseRequest{Query: query.Query{
		V: 1, Syntax: "simple", Mode: "semantic", Text: "harbor",
		Sort: query.Sort{Field: "relevance", Direction: "desc"},
	}})
	require.Equal(t, "index_unavailable", result.FallbackReason)
	x.f.grant(t, x.service, "images")
	video := mustFile(t, x.f.catalog, x.f.catalog.RootID(), "synthetic-video.mp4", x.f.written.Hash, x.f.written.Size, "video/mp4", processingBlobPhysical(t, x.f.written))
	asset := mustAssetOf(t, x.f.catalog, video.ID)
	profile := x.service.profiles["images"]
	for _, tc := range []struct {
		name, assetID, mode, fallback, actual string
	}{
		{"video", asset.ID, "semantic", "", "semantic"},
		{"video hybrid", asset.ID, "hybrid", "", "lexical"},
		{"photo", x.f.asset.ID, "semantic", "index_building", "lexical"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := photostore.PhotoBrowseRequest{Query: query.Query{V: 1, Syntax: "simple", Mode: tc.mode, Text: "harbor", Filters: query.Filters{AssetIDs: []string{tc.assetID}}, Sort: query.Sort{Field: "relevance", Direction: "desc"}}}
			text, scope, ok := photoSemanticScope(request.Query)
			require.True(t, ok)
			result, err := x.service.searchPhotoBinding(t.Context(), request, text, scope, profile, x.binding, x.provider, true, x.f.catalog.PhotoAssetIDsForNodes)
			require.NoError(t, err)
			require.Equal(t, tc.fallback, result.FallbackReason)
			require.Equal(t, tc.actual, result.ActualMode)
			if tc.fallback == "" {
				require.Empty(t, result.Members)
			}
		})
	}
}

func TestLocalPhotoSearchDuringRestart(t *testing.T) {
	t.Parallel()
	x := newPhotoSearchFixture(t)
	t.Cleanup(x.service.Stop)
	profile := x.service.profiles["images"]
	delete(x.service.profiles, "images")
	x.service.profiles[config.LocalPhotosProfile] = profile
	x.service.startPhotoSetup = func(context.Context) string { return "" }
	state := "models_starting"
	x.service.photoSetupStatus = func() string { return state }
	request := photostore.PhotoBrowseRequest{Query: query.Query{V: 1, Syntax: "simple", Mode: "semantic", Text: "harbor", Sort: query.Sort{Field: "relevance", Direction: "desc"}}}
	result := mustSearchPhotos(t, x.service, request)
	require.Equal(t, "semantic", result.ActualMode)
	require.NotEmpty(t, result.Members)
	for _, state = range []string{"models_starting", "models_downloading", ""} {
		x.fake.runtime.mu.Lock()
		calls := x.fake.runtime.callsByBinding[x.binding.Name]
		x.fake.runtime.failures[x.binding.Name] = make([]error, calls+1)
		x.fake.runtime.failures[x.binding.Name][calls] = errors.New("helper unavailable")
		x.fake.runtime.mu.Unlock()
		result = mustSearchPhotos(t, x.service, request)
		want := state
		if want == "" {
			want = "provider_unavailable"
		}
		require.Equal(t, want, result.FallbackReason)
	}
}

func TestLocalPhotoSearchStartsSetup(t *testing.T) {
	t.Parallel()
	f := newPhotoDescriptionFixture(t)
	profile, descriptor, err := config.LocalPhotos()
	require.NoError(t, err)
	provider, err := document.NewLocalPhotoProvider(descriptor, func(context.Context) (string, error) { t.Fatal("provider called during setup"); return "", nil })
	require.NoError(t, err)
	starts := 0
	service := mustService(t, ServiceConfig{Catalog: f.catalog, Blobs: f.blobs, Gate: newTestOperationGate(), SpoolDirectory: t.TempDir(), Lifecycle: t.Context(), Principal: "synthetic-operator", Scope: "document-processing", Profiles: map[string]ProfileConfig{config.LocalPhotosProfile: {Profile: profile, EmbeddingProviders: map[string]document.EmbeddingProvider{profile.Embeddings[0].Name: provider}, EmbeddingSimilarityFloors: map[string]float64{profile.Embeddings[0].Name: config.LocalPhotosMinSimilarity}}}, StartPhotoSetup: func(context.Context) string { starts++; return "models_downloading" }})
	t.Cleanup(service.Stop)
	result := mustSearchPhotos(t, service, photostore.PhotoBrowseRequest{Query: query.Query{V: 1, Syntax: "simple", Mode: "semantic", Text: "dog", Sort: query.Sort{Field: "relevance", Direction: "desc"}}})
	require.Equal(t, "models_downloading", result.FallbackReason)
	require.Equal(t, 1, starts)
}

func TestSearchPhotosWithdrawalDuringQuery(t *testing.T) {
	t.Parallel()
	x := newPhotoSearchFixture(t)
	t.Cleanup(x.service.Stop)
	x.fake.runtime.block = true
	x.fake.runtime.onBlock = func() { mustServiceRevoke(t, x.service) }
	result, err := x.service.SearchPhotos(t.Context(), photostore.PhotoBrowseRequest{Query: query.Query{V: 1, Syntax: "simple", Mode: "semantic", Text: "sunset", Sort: query.Sort{Field: "relevance", Direction: "desc"}}})
	require.NoError(t, err)
	require.Equal(t, "consent_required", result.FallbackReason)
	require.Equal(t, "lexical", result.ActualMode)
}
