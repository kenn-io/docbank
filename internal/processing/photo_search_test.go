package processing

import (
	"encoding/json/v2"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/query"
	"go.kenn.io/docbank/internal/store"
)

func newMixedImageTextProfileService(t *testing.T, f *photoDescriptionFixture, x photoSearchFixture) (*Service, string, string) {
	t.Helper()
	var base document.ProcessingProfileV1
	require.NoError(t, json.Unmarshal(x.fake.profile.CanonicalProfile, &base))
	original := base.Embeddings[1]
	image := x.binding
	image.Name = "image"
	portable := x.portable
	portable.Embeddings = []document.EmbeddingBindingV1{image, original}
	service, err := NewService(t.Context(), ServiceConfig{Catalog: f.catalog, Blobs: f.blobs, Gate: newTestOperationGate(), SpoolDirectory: t.TempDir(), Lifecycle: t.Context(), Principal: "synthetic-operator", Scope: "document-processing", Profiles: map[string]ProfileConfig{"mixed": {Profile: portable, EmbeddingProviders: map[string]document.EmbeddingProvider{
		image.Name:    &embeddingWorkerProvider{runtime: x.fake.runtime, binding: image.Name, descriptor: x.descriptor},
		original.Name: &embeddingWorkerProvider{runtime: x.fake.runtime, binding: original.Name, descriptor: x.fake.descriptor},
	}}}})
	require.NoError(t, err)
	return service, original.Name, image.Name
}

func TestPhotoSemanticScopeKeepsBarePickFilter(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, syntax, text string
		meaning, scope     string
		supported          bool
	}{
		{"advanced bare pick", "advanced", "sunset pick", "sunset", "pick", true},
		{"advanced quoted pick", "advanced", `sunset "pick"`, "sunset pick", "", true},
		{"simple pick", "simple", "sunset pick", "sunset pick", "", true},
		{"advanced pick alone", "advanced", "pick", "", "pick", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			meaning, scope, supported := photoSemanticScope(query.Query{V: 1, Mode: "semantic", Syntax: tc.syntax, Text: tc.text})
			require.Equal(t, tc.supported, supported)
			if !supported {
				return
			}
			require.Equal(t, tc.meaning, meaning)
			require.Equal(t, tc.scope, scope.Text)
		})
	}
}

func TestDocumentSearchSelectsTextBindingInMixedProfile(t *testing.T) {
	t.Parallel()
	t.Run("image-only profile", func(t *testing.T) {
		x := newImageEmbeddingService(t, newPhotoDescriptionFixture(t))
		report, err := x.service.Search(t.Context(), SearchRequest{Profile: "images", Query: "unmatchednebula", Mode: "hybrid", Fence: SourceFence{VaultUID: x.f.catalog.VaultID(), ContentVersionIDs: []string{x.f.node.CurrentVersionID}}})
		require.NoError(t, err)
		require.Equal(t, "hybrid", string(report.RequestedMode))
		require.Equal(t, "lexical", string(report.ActualMode))
		require.Empty(t, report.Results)
		require.Empty(t, x.service.Profiles()[0].QueryEmbeddingBindings)
	})
	t.Run("mixed profile", func(t *testing.T) {
		f := newPhotoDescriptionFixture(t)
		x := newImageEmbeddingService(t, f)
		service, original, image := newMixedImageTextProfileService(t, f, x)
		require.Equal(t, []string{original}, service.Profiles()[0].QueryEmbeddingBindings)
		prepared, err := service.prepareSearch(SearchRequest{Query: "synthetic", Mode: "hybrid"}, service.profiles["mixed"])
		require.NoError(t, err)
		require.Equal(t, original, prepared.bindingID)
		err = service.ValidateSearch(t.Context(), SearchRequest{Profile: "mixed", Query: "synthetic", Mode: "hybrid", BindingID: image})
		require.ErrorIs(t, err, store.ErrNotFound)
	})
}

func TestPhotoSearchUsesReplacementVectorIndex(t *testing.T) {
	t.Parallel()
	checkPhotoSearchUsesReplacementVectorIndex(t, newPhotoDescriptionFixture)
}

func checkPhotoSearchUsesReplacementVectorIndex(t *testing.T, fixture photoDescriptionFixtureFactory) {
	t.Helper()
	x := photoSearchFixtureWithStore(t, fixture)
	request := store.PhotoBrowseRequest{Query: query.Query{V: 1, Syntax: "simple", Mode: "semantic", Text: "sunset", Sort: query.Sort{Field: "relevance", Direction: "desc"}}}
	for range 2 {
		ranked, err := x.service.SearchPhotos(t.Context(), request)
		require.NoError(t, err)
		require.Len(t, ranked.Members, 1)
	}
	request.Query.Filters.RatingMin = new(int64(0))
	ranked, err := x.service.SearchPhotos(t.Context(), request)
	require.NoError(t, err)
	require.Equal(t, "semantic", ranked.ActualMode)
	require.Len(t, ranked.Members, 1)
	request.Query.Filters.RatingMin = new(int64(1))
	ranked, err = x.service.SearchPhotos(t.Context(), request)
	require.NoError(t, err)
	require.Equal(t, "semantic", ranked.ActualMode)
	require.Empty(t, ranked.Members)
	request.Query.Filters.RatingMin = nil
	spaces, err := x.f.catalog.ListVectorIndexSpaces(t.Context())
	require.NoError(t, err)
	require.Len(t, spaces, 1)
	old, err := x.f.catalog.ActiveVectorIndexHead(t.Context(), spaces[0])
	require.NoError(t, err)
	node, err := x.f.catalog.CreateFile(t.Context(), x.f.catalog.RootID(), "new-photo.jpg", x.f.written.Hash, x.f.written.Size, "image/jpeg", processingBlobPhysical(t, x.f.written))
	require.NoError(t, err)
	_, err = EnsureVisualPreview(t.Context(), x.f.catalog, x.f.blobs, node.CurrentVersionID, x.f.recipe)
	require.NoError(t, err)
	version, err := x.f.catalog.ContentVersionByID(t.Context(), node.CurrentVersionID)
	require.NoError(t, err)
	_, err = x.service.runEmbeddings(t.Context(), version, x.service.profiles["images"], x.service.principal, x.service.scope, "", nil, processingRunOptions{})
	require.NoError(t, err)
	_, err = x.indexer.Rebuild(t.Context(), spaces[0])
	require.NoError(t, err)
	head, err := x.f.catalog.ActiveVectorIndexHead(t.Context(), spaces[0])
	require.NoError(t, err)
	require.NotEqual(t, old.GenerationID, head.GenerationID)
	ranked, err = x.service.SearchPhotos(t.Context(), request)
	require.NoError(t, err)
	require.Len(t, ranked.Members, 2)
	request.Query.Filters.CollapseDuplicates = true
	ranked, err = x.service.SearchPhotos(t.Context(), request)
	require.NoError(t, err)
	require.Equal(t, "semantic", ranked.ActualMode)
	require.Len(t, ranked.Members, 1)
}
