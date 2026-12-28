package querystore_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/storetest"
)

func TestSearchUnderPathMatchesDirectoryID(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	dir := storetest.MustDir(t, s, s.RootID(), "notes")
	nested := storetest.MustDir(t, s, dir.ID, "nested")
	for index, parent := range []int64{dir.ID, nested.ID, s.RootID()} {
		storetest.MustFile(t, s, parent, "mercury.txt", storetest.FakeHash(string(rune('a'+index))), 4, "text/plain")
	}
	byID, moreID, err := s.SearchPageWithOptions(ctx, "mercury", 10, querystore.SearchOptions{UnderNodeID: dir.ID})
	require.NoError(t, err)
	require.Len(t, byID, 2)
	byPath, morePath, err := s.SearchPageWithOptions(ctx, "mercury", 10, querystore.SearchOptions{UnderPath: "/notes"})
	require.NoError(t, err)
	require.Equal(t, byID, byPath)
	require.Equal(t, moreID, morePath)
	normalized, err := s.NormalizeProcessingSearchFilters(ctx, querystore.SearchOptions{UnderPath: "/notes"})
	require.NoError(t, err)
	require.Equal(t, dir.ID, normalized.UnderNodeID)
	require.Empty(t, normalized.UnderPath)
	fenceID, err := s.ResolveProcessingSourceFence(ctx, querystore.ProcessingSourceFenceRequest{Filters: &querystore.SearchOptions{UnderNodeID: dir.ID}})
	require.NoError(t, err)
	fencePath, err := s.ResolveProcessingSourceFence(ctx, querystore.ProcessingSourceFenceRequest{Filters: &querystore.SearchOptions{UnderPath: "/notes"}})
	require.NoError(t, err)
	require.Equal(t, fenceID, fencePath)
}
