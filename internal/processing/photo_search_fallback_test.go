package processing

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/query"
	"go.kenn.io/docbank/internal/store"
)

func TestSearchPhotosUnbuiltIndexFallback(t *testing.T) {
	t.Parallel()
	x := newImageEmbeddingService(t, newPhotoDescriptionFixture(t))
	t.Cleanup(x.service.Stop)
	_, err := x.f.catalog.GrantConsent(t.Context(), store.ProcessingConsentGrantRequest{
		Principal: x.service.principal, Scope: x.service.scope,
		ProfileFingerprint:    x.service.profiles["images"].record.Fingerprint,
		DisclosureFingerprint: x.binding.DisclosureFingerprint,
		InputClasses:          []string{"query_text"}, RetainedArtifactClasses: []string{},
	})
	require.NoError(t, err)

	result, err := x.service.SearchPhotos(t.Context(), store.PhotoBrowseRequest{Query: query.Query{
		V: 1, Syntax: "simple", Mode: "semantic", Text: "harbor",
		Sort: query.Sort{Field: "relevance", Direction: "desc"},
	}})
	require.NoError(t, err)
	require.Equal(t, "index_unavailable", result.FallbackReason)
	x.f.grant(t, x.service, "images")
	video, err := x.f.catalog.CreateFile(t.Context(), x.f.catalog.RootID(), "synthetic-video.mp4", x.f.written.Hash, x.f.written.Size, "video/mp4", processingBlobPhysical(t, x.f.written))
	require.NoError(t, err)
	asset, err := x.f.catalog.PhotoAssetForNode(t.Context(), video.ID)
	require.NoError(t, err)
	profile := x.service.profiles["images"]
	for _, tc := range []struct {
		name, assetID, mode, fallback, actual string
	}{
		{"video", asset.ID, "semantic", "", "semantic"},
		{"video hybrid", asset.ID, "hybrid", "", "lexical"},
		{"photo", x.f.asset.ID, "semantic", "index_building", "lexical"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := store.PhotoBrowseRequest{Query: query.Query{V: 1, Syntax: "simple", Mode: tc.mode, Text: "harbor", Filters: query.Filters{AssetIDs: []string{tc.assetID}}, Sort: query.Sort{Field: "relevance", Direction: "desc"}}}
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

func TestLocalPhotoSearchStartsSetup(t *testing.T) {
	t.Parallel()
	f := newPhotoDescriptionFixture(t)
	profile, descriptor, err := config.LocalPhotos()
	require.NoError(t, err)
	provider, err := document.NewLocalPhotoProvider(descriptor, func(context.Context) (string, error) { t.Fatal("provider called during setup"); return "", nil })
	require.NoError(t, err)
	starts := 0
	service, err := NewService(t.Context(), ServiceConfig{Catalog: f.catalog, Blobs: f.blobs, Gate: newTestOperationGate(), SpoolDirectory: t.TempDir(), Lifecycle: t.Context(), Principal: "synthetic-operator", Scope: "document-processing", Profiles: map[string]ProfileConfig{config.LocalPhotosProfile: {Profile: profile, EmbeddingProviders: map[string]document.EmbeddingProvider{profile.Embeddings[0].Name: provider}, EmbeddingSimilarityFloors: map[string]float64{profile.Embeddings[0].Name: config.LocalPhotosMinSimilarity}}}, StartPhotoSetup: func(context.Context) string { starts++; return "models_downloading" }})
	require.NoError(t, err)
	t.Cleanup(service.Stop)
	result, err := service.SearchPhotos(t.Context(), store.PhotoBrowseRequest{Query: query.Query{V: 1, Syntax: "simple", Mode: "semantic", Text: "dog", Sort: query.Sort{Field: "relevance", Direction: "desc"}}})
	require.NoError(t, err)
	require.Equal(t, "models_downloading", result.FallbackReason)
	require.Equal(t, 1, starts)
}

func TestLocalPhotoSearchTerminalEmbeddingFailure(t *testing.T) {
	t.Parallel()
	f := newPhotoDescriptionFixture(t)
	x := newImageEmbeddingService(t, f)
	t.Cleanup(x.service.Stop)
	f.grant(t, x.service, "images")
	x.fake.runtime.mutate[x.binding.Name] = func(result document.EmbeddingResult) document.EmbeddingResult {
		result.Vectors = nil
		return result
	}
	worker, err := NewEmbeddingWorker(EmbeddingWorkerConfig{Catalog: f.catalog, Authority: f.catalog, Blobs: f.blobs, GenerationBlobs: f.blobs, Runtime: x.service.EmbeddingRuntimes(), Gate: newTestOperationGate(), Owner: "synthetic-images", RetryLimit: 3, RetryBaseDelay: time.Millisecond, MaxRetryDelay: time.Second, AttemptLifetime: 10 * time.Minute, MaxRows: 100, MaxDimensions: 100, MaxVectorBlobBytes: 1 << 20, LeaseDuration: time.Minute, IdleDelay: time.Millisecond, DescriptorFingerprints: []string{x.descriptor.Fingerprint}})
	require.NoError(t, err)
	_, err = worker.ScanOnce(t.Context())
	require.NoError(t, err)
	jobs, err := f.catalog.EmbeddingJobsForVersionProfile(t.Context(), f.node.CurrentVersionID, x.service.profiles["images"].record.Fingerprint)
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	require.Equal(t, "failed", jobs[0].State)
	request := store.PhotoBrowseRequest{Query: query.Query{V: 1, Syntax: "simple", Mode: "semantic", Text: "harbor", Sort: query.Sort{Field: "relevance", Direction: "desc"}}}
	text, scope, ok := photoSemanticScope(request.Query)
	require.True(t, ok)
	result, err := x.service.searchPhotoBinding(t.Context(), request, text, scope, x.service.profiles["images"], x.binding, x.provider, true, f.catalog.PhotoAssetIDsForNodes)
	require.NoError(t, err)
	require.Empty(t, result.FallbackReason)
	require.Equal(t, "semantic", result.ActualMode)
}
