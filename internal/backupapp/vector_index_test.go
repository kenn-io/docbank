package backupapp

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/store"
)

func TestRebuildRestoredVectorIndexesAcceptsVaultWithoutEmbeddingAuthority(t *testing.T) {
	metadata, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "docbank.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, metadata.Close()) })
	report, err := rebuildRestoredVectorIndexes(t.Context(), metadata, nil)
	require.NoError(t, err)
	require.Empty(t, report.Rebuilt)
	require.Empty(t, report.Unavailable)
}
