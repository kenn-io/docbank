package store

import (
	"errors"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/sqlite"
)

func TestRenditionCatalogFullClassifiesSQLiteFull(t *testing.T) {
	t.Parallel()
	driver := defaultSQLiteDriver()
	db, err := driver.Open(filepath.Join(t.TempDir(), "full.db"), sqlite.OpenOptions{Access: sqlite.Create})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	_, err = db.ExecContext(t.Context(), "CREATE TABLE data (value BLOB)")
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), "PRAGMA max_page_count = 2")
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), "INSERT INTO data VALUES (zeroblob(1048576))")
	require.Error(t, err)
	s := &Store{driver: driver}
	require.True(t, s.RenditionCatalogFull(fmt.Errorf("write catalog: %w", err)))
	require.False(t, s.RenditionCatalogFull(errors.New("database or disk is full")))
	require.False(t, s.RenditionJobErrorRetryable(err))
}
