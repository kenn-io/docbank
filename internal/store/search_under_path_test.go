package store

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/querystore"
)

// This contract qualifies directory normalization, not PostgreSQL ranking.
func checkSearchUnderPathNormalization(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	s := open(t)
	ctx := t.Context()
	// The public schema counts characters; the store enforces UTF-8 bytes.
	require.NoError(t, querystore.ValidateSearchDirectoryScope(0, "/"+strings.Repeat("a", querystore.MaxSearchUnderPathBytes-1)))
	require.ErrorIs(t, querystore.ValidateSearchDirectoryScope(0, "/"+strings.Repeat("a", querystore.MaxSearchUnderPathBytes)), querystore.ErrInvalidSearchScope)
	require.ErrorIs(t, querystore.ValidateSearchDirectoryScope(0, "/"+strings.Repeat("é", 8192)), querystore.ErrInvalidSearchScope)
	dir := mustDir(t, s, s.RootID(), "Café")
	mustFile(t, s, dir.ID, "mercury.txt", fakeHash("ab"), 4, "text/plain")
	for _, path := range []string{"/Café", "/Cafe\u0301", "/Café/"} {
		normalized, err := s.NormalizeSearchOptions(ctx, querystore.SearchOptions{UnderPath: path})
		require.NoError(t, err, path)
		require.Equal(t, dir.ID, normalized.UnderNodeID)
		require.Empty(t, normalized.UnderPath)
		again, err := s.NormalizeSearchOptions(ctx, normalized)
		require.NoError(t, err)
		require.Equal(t, normalized, again)
	}
	normalized, err := s.NormalizeSearchOptions(ctx, querystore.SearchOptions{UnderPath: "/"})
	require.NoError(t, err)
	require.Equal(t, s.RootID(), normalized.UnderNodeID)
	for _, tc := range []struct {
		path string
		id   int64
		want error
	}{
		{"/café", 0, corestore.ErrNotFound},
		{"/missing", 0, corestore.ErrNotFound},
		{"/missing/..", 0, corestore.ErrNotFound},
		{"/Café/..", 0, querystore.ErrInvalidSearchScope},
		{"/Café/mercury.txt", 0, corestore.ErrNotDir},
		{"/Café", dir.ID, querystore.ErrInvalidSearchScope},
		{"relative", 0, querystore.ErrInvalidSearchScope},
		{"/" + strings.Repeat("é", 8192), 0, querystore.ErrInvalidSearchScope},
	} {
		_, err := s.NormalizeSearchOptions(ctx, querystore.SearchOptions{UnderPath: tc.path, UnderNodeID: tc.id})
		require.ErrorIs(t, err, tc.want)
	}
	dir = mustNode(t, s, dir.ID)
	mustTrash(t, s, dir.ID, dir.Revision)
	_, err = s.NormalizeSearchOptions(ctx, querystore.SearchOptions{UnderPath: "/Café"})
	require.ErrorIs(t, err, corestore.ErrNotFound)
}

func TestSearchUnderPathMatchesDirectoryID(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	dir := mustDir(t, s, s.RootID(), "notes")
	nested := mustDir(t, s, dir.ID, "nested")
	for index, parent := range []int64{dir.ID, nested.ID, s.RootID()} {
		mustFile(t, s, parent, "mercury.txt", fakeHash(string(rune('a'+index))), 4, "text/plain")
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
