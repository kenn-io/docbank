package document

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// The must helpers are setup steps that tests share. Each one fails the test when
// its step fails. Call the operation directly when its error is what is checked.

func mustNormalizeDocument(tb testing.TB, source SourceDocument, policy NormalizePolicy) NormalizedDocument {
	tb.Helper()
	result, err := NormalizeDocument(source, policy)
	require.NoError(tb, err)
	return result
}
