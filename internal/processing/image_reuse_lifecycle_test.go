package processing

import (
	"context"
	"net/http/httptest"
	"testing"

	"github.com/kenn-io/kennembed/embedserver"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/query"
	"go.kenn.io/kit/embedclient"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/store"
)

type imageReuseBackend struct{ inputs []embedclient.Input }

func (b *imageReuseBackend) Encode(_ context.Context, _ int, inputs []embedclient.Input) ([][]float32, error) {
	b.inputs = append(b.inputs, inputs...)
	vectors := make([][]float32, len(inputs))
	for i := range vectors {
		vectors[i] = make([]float32, 768)
		vectors[i][0] = 1
	}
	return vectors, nil
}

func TestImageEmbeddingReuseLifecycle(t *testing.T) {
	t.Parallel()
	f := newPhotoDescriptionFixture(t)
	profile, descriptor, err := config.LocalPhotos()
	require.NoError(t, err)
	backend := &imageReuseBackend{}
	server := httptest.NewServer(embedserver.Handler(backend, []string{config.LocalPhotosModelID}))
	t.Cleanup(server.Close)
	provider, err := document.NewLocalPhotoProvider(descriptor, func(context.Context) (string, error) { return server.URL, nil })
	require.NoError(t, err)
	newService := func() *Service {
		service, err := NewService(t.Context(), ServiceConfig{Catalog: f.catalog, Blobs: f.blobs, Gate: newTestOperationGate(), SpoolDirectory: t.TempDir(), Lifecycle: t.Context(), Principal: "synthetic-operator", Scope: "document-processing", Profiles: map[string]ProfileConfig{"images": {Profile: profile, EmbeddingSimilarityFloors: map[string]float64{profile.Embeddings[0].Name: 0.2}, EmbeddingProviders: map[string]document.EmbeddingProvider{profile.Embeddings[0].Name: provider}}}})
		require.NoError(t, err)
		return service
	}
	service := newService()
	second, err := f.catalog.CreateFile(t.Context(), f.catalog.RootID(), "second-screenshot.jpg", f.written.Hash, f.written.Size, "image/jpeg", processingBlobPhysical(t, f.written))
	require.NoError(t, err)
	_, err = EnsureVisualPreview(t.Context(), f.catalog, f.blobs, second.CurrentVersionID, f.recipe)
	require.NoError(t, err)
	for _, node := range []corestore.Node{f.node, second} {
		selector := Selector{NodeID: node.ID, ContentVersionID: node.CurrentVersionID, Profile: "images"}
		plan, err := service.Plan(t.Context(), selector)
		require.NoError(t, err)
		job, err := service.Start(t.Context(), StartRequest{Selector: selector, PlanFingerprint: plan.Fingerprint, Consent: true})
		require.NoError(t, err)
		status, err := service.Status(t.Context(), job.ID)
		require.NoError(t, err)
		require.Equal(t, "completed", status.State)
	}
	require.Len(t, backend.inputs, 1)
	service.Stop()
	require.NoError(t, f.blobs.Close())
	require.NoError(t, f.catalog.Close())
	f.catalog, err = store.Open(t.Context(), f.databasePath)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, f.catalog.Close()) })
	f.blobs, err = blob.New(store.NewPackCatalog(f.catalog), f.blobDir)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, f.blobs.Close()) })
	service = newService()
	t.Cleanup(service.Stop)
	for _, authorization := range service.profileConsentRequests(service.profiles["images"]) {
		_, err = f.catalog.GrantConsent(t.Context(), processingstore.ProcessingConsentGrantRequest{Principal: service.principal, Scope: service.scope, ProfileFingerprint: service.profiles["images"].record.Fingerprint, DisclosureFingerprint: authorization.DisclosureFingerprint, InputClasses: authorization.InputClasses, RetainedArtifactClasses: authorization.RetainedArtifactClasses})
		require.NoError(t, err)
	}
	secondAsset, err := f.catalog.PhotoAssetForNode(t.Context(), second.ID)
	require.NoError(t, err)
	search := func(asset string) {
		t.Helper()
		result, err := service.SearchPhotos(t.Context(), photostore.PhotoBrowseRequest{Query: query.Query{V: 1, Syntax: "simple", Mode: "semantic", Text: "screenshot", Filters: query.Filters{AssetIDs: []string{asset}}, Sort: query.Sort{Field: "relevance", Direction: "desc"}}})
		require.NoError(t, err)
		require.Equal(t, "semantic", result.ActualMode, "fallback: %s", result.FallbackReason)
		require.Len(t, result.Members, 1)
		require.Equal(t, asset, result.Members[0].AssetID)
	}
	search(f.asset.ID)
	search(secondAsset.ID)
	_, _, err = f.catalog.TrashPath(t.Context(), "/synthetic-photo.jpg")
	require.NoError(t, err)
	require.NoError(t, service.rebuildVectorSpaces(t.Context(), []string{service.profiles["images"].vectorSpaces[profile.Embeddings[0].Name]}))
	search(secondAsset.ID)
}
