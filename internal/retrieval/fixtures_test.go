package retrieval

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// The must helpers are setup steps that tests share. Each one fails the test when
// its step fails. Call the operation directly when its error is what is checked.

func mustSearch(tb testing.TB, target *Searcher, query Query) Report {
	tb.Helper()
	result, err := target.Search(tb.Context(), query)
	require.NoError(tb, err)
	return result
}

func mustSearcher(tb testing.TB, config SearcherConfig) *Searcher {
	tb.Helper()
	result, err := NewSearcher(config)
	require.NoError(tb, err)
	return result
}
