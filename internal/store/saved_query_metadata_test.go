package store_test

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
	"go.kenn.io/docbank/internal/vaultrecord"
)

func TestSavedQueryOldestReleasedSchemaUpgradeCreatesEmptyAuthority(t *testing.T) {
	t.Parallel()
	for _, test := range storetest.V090UpgradeDrivers() {
		t.Run(test.Name, func(t *testing.T) {
			dbPath := filepath.Join(t.TempDir(), "docbank.db")
			createV090Fixture(t, dbPath, test.Driver)

			s, err := store.Open(t.Context(), dbPath, test.Driver)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, s.Close()) })
			var schemaVersion int
			require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT schema_version FROM vault_metadata WHERE singleton=1`).Scan(&schemaVersion))
			assert.Equal(t, vaultrecord.CurrentStorageSchemaVersion, schemaVersion)
			rows, total, err := s.SavedQueries(t.Context(), "", 10, 0)
			require.NoError(t, err)
			assert.Zero(t, total)
			assert.Empty(t, rows)
		})
	}
}
