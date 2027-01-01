package store_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

// This contract qualifies directory normalization, not PostgreSQL ranking.
func checkSearchUnderPathNormalization(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s := open(t)
	ctx := t.Context()
	// The public schema counts characters; the store enforces UTF-8 bytes.
	require.NoError(t, querystore.ValidateSearchDirectoryScope(0, "/"+strings.Repeat("a", querystore.MaxSearchUnderPathBytes-1)))
	require.ErrorIs(t, querystore.ValidateSearchDirectoryScope(0, "/"+strings.Repeat("a", querystore.MaxSearchUnderPathBytes)), querystore.ErrInvalidSearchScope)
	require.ErrorIs(t, querystore.ValidateSearchDirectoryScope(0, "/"+strings.Repeat("é", 8192)), querystore.ErrInvalidSearchScope)
	dir := storetest.MustDir(t, s, s.RootID(), "Café")
	storetest.MustFile(t, s, dir.ID, "mercury.txt", storetest.FakeHash("ab"), 4, "text/plain")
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
	dir = storetest.MustNode(t, s, dir.ID)
	storetest.MustTrash(t, s, dir.ID, dir.Revision)
	_, err = s.NormalizeSearchOptions(ctx, querystore.SearchOptions{UnderPath: "/Café"})
	require.ErrorIs(t, err, corestore.ErrNotFound)
}
