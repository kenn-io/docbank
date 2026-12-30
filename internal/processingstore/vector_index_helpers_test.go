package processingstore_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/store"
)

// vectorIndexGenerationExistsForTest reports whether a generation's catalog
// row remains.
func vectorIndexGenerationExistsForTest(tb testing.TB, s *store.Store, generationID string) bool {
	tb.Helper()
	var exists bool
	require.NoError(tb, s.DB.QueryRowContext(tb.Context(),
		`SELECT EXISTS(SELECT 1 FROM vector_index_generations WHERE generation_id=$1)`, generationID).Scan(&exists))
	return exists
}
