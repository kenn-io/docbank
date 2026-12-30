package store_test

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
	docsqlite "go.kenn.io/docbank/sqlite"
)

func TestOpenExisting(t *testing.T) {
	t.Parallel()
	const releasedSchemaVersion = 28
	path := filepath.Join(t.TempDir(), "docbank.db")
	driver := corestore.DefaultSQLiteDriver()
	scratchDir := t.TempDir()
	_, err := store.OpenExisting(t.Context(), path, driver, scratchDir)
	require.ErrorIs(t, err, corestore.ErrNeedsOwner)
	s, err := store.Open(t.Context(), path, driver)
	require.NoError(t, err)
	id, root := s.VaultID(), s.RootID()
	require.NoError(t, s.Close())
	before, err := os.ReadFile(path)
	require.NoError(t, err)
	stale := store.UpgradeStagePath(path, releasedSchemaVersion)
	require.NoError(t, os.WriteFile(stale, []byte("stale"), 0o600))
	s, err = store.OpenExisting(t.Context(), path, driver, scratchDir)
	require.NoError(t, err)
	require.Equal(t, id, s.VaultID())
	require.Equal(t, root, s.RootID())
	storetest.MustNodeAt(t, s, "/")
	require.NoError(t, s.Close())
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, before, after)
	data, err := os.ReadFile(stale)
	require.NoError(t, err)
	require.Equal(t, "stale", string(data))
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		require.NoError(t, os.WriteFile(path+suffix, nil, 0o600))
		_, err = store.OpenExisting(t.Context(), path, driver, scratchDir)
		require.ErrorIs(t, err, corestore.ErrNeedsOwner)
		require.NoError(t, os.Remove(path+suffix))
	}
}

func TestOpenExistingRefusesReleasedAndFresh(t *testing.T) {
	t.Parallel()
	driver := corestore.DefaultSQLiteDriver()
	scratchDir := t.TempDir()
	t.Run("released", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "docbank.db")
		db, _ := newReleasedFixtureStore(t, path, driver, schemaV0150SQL, 28)
		require.NoError(t, db.Close())
		_, err := store.OpenExisting(t.Context(), path, driver, scratchDir)
		require.ErrorIs(t, err, corestore.ErrNeedsOwner)
	})
	t.Run("empty", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "docbank.db")
		require.NoError(t, os.WriteFile(path, nil, 0o600))
		_, err := store.OpenExisting(t.Context(), path, driver, scratchDir)
		require.ErrorIs(t, err, corestore.ErrNeedsOwner)
	})
	t.Run("newer schema", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "docbank.db")
		owner, err := store.Open(t.Context(), path, driver)
		require.NoError(t, err)
		require.NoError(t, owner.Close())
		db, err := driver.Open(path, docsqlite.OpenOptions{Access: docsqlite.ReadWriteExisting, TransactionMode: docsqlite.Deferred})
		require.NoError(t, err)
		storetest.MustExec(t, db, "UPDATE vault_metadata SET schema_version = 999999")
		require.NoError(t, db.Close())
		_, err = store.OpenExisting(t.Context(), path, driver, scratchDir)
		require.ErrorContains(t, err, "newer than binary")
		require.NotErrorIs(t, err, corestore.ErrNeedsOwner)
	})
	t.Run("development schema", func(t *testing.T) {
		root := t.TempDir()
		path := filepath.Join(root, "docbank.db")
		owner, err := store.Open(t.Context(), path, driver)
		require.NoError(t, err)
		require.NoError(t, owner.Close())
		db, err := driver.Open(path, docsqlite.OpenOptions{Access: docsqlite.ReadWriteExisting, TransactionMode: docsqlite.Deferred})
		require.NoError(t, err)
		storetest.MustExec(t, db, "UPDATE vault_metadata SET schema_version = 40")
		require.NoError(t, db.Close())
		_, err = store.OpenExisting(t.Context(), path, driver, scratchDir)
		require.ErrorIs(t, err, corestore.ErrUnsupportedDevelopmentSchema)
		require.ErrorContains(t, err, "development schema version 40 was never released")
		require.NotContains(t, err.Error(), "aside")
		require.NotContains(t, err.Error(), "default settings")
		require.NotContains(t, err.Error(), "Docbank again")
	})
}

func TestOpenExistingScratchUsesProvidedDirectory(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	scratch := t.TempDir()
	path := filepath.Join(root, "docbank.db")
	driver := &recordingScratchDriver{Driver: corestore.DefaultSQLiteDriver()}
	owner, err := store.Open(t.Context(), path, driver)
	require.NoError(t, err)
	require.NoError(t, owner.Close())
	driver.paths = nil
	reader, err := store.OpenExisting(t.Context(), path, driver, scratch)
	require.NoError(t, err)
	require.NoError(t, reader.Close())
	require.Len(t, driver.paths, 1)
	require.Equal(t, scratch, filepath.Dir(driver.paths[0]))
	entries, err := os.ReadDir(scratch)
	require.NoError(t, err)
	require.Empty(t, entries)
}

type recordingScratchDriver struct {
	docsqlite.Driver

	paths []string
}

func (d *recordingScratchDriver) Open(path string, opts docsqlite.OpenOptions) (*sql.DB, error) {
	if opts.Access == docsqlite.Create {
		d.paths = append(d.paths, path)
	}
	return d.Driver.Open(path, opts)
}
