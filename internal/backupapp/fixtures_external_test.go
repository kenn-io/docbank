package backupapp_test

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/backupapp"
	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/kit/backup"
	"go.kenn.io/kit/packstore"
)

// The must helpers are setup steps that tests share. Each one fails the test when
// its step fails. Call the operation directly when its error is what is checked.

func mustNodeAt(tb testing.TB, target *store.Store, path string) corestore.Node {
	tb.Helper()
	result, err := target.NodeByPath(tb.Context(), path)
	require.NoError(tb, err)
	return result
}

func mustBackup(tb testing.TB, repo *backup.Repo, version string, metadata *store.Store, blobs backupapp.BlobStreamer, opts backup.CreateOptions) *backup.Manifest {
	tb.Helper()
	result, err := backupapp.Create(tb.Context(), repo, version, metadata, blobs, opts)
	require.NoError(tb, err)
	return result
}

func mustRestoreBackup(tb testing.TB, repo *backup.Repo, version string, opts backup.RestoreOptions) *backup.RestoreResult {
	tb.Helper()
	result, err := backupapp.Restore(tb.Context(), repo, version, opts)
	require.NoError(tb, err)
	return result
}

func mustBlobs(tb testing.TB, catalog packstore.Catalog, blobsDir string) *blob.Store {
	tb.Helper()
	result, err := blob.New(catalog, blobsDir)
	require.NoError(tb, err)
	return result
}

func mustOpenStore(tb testing.TB, path string) *store.Store {
	tb.Helper()
	result, err := store.Open(tb.Context(), path)
	require.NoError(tb, err)
	return result
}

func newBackupRepo(tb testing.TB) *backup.Repo {
	tb.Helper()
	repo, err := backup.Init(filepath.Join(tb.TempDir(), "repo"))
	require.NoError(tb, err)
	return repo
}

// openRestored opens the database a restore published under target.
func openRestored(tb testing.TB, target string) *store.Store {
	tb.Helper()
	restored, err := store.OpenForRestore(tb.Context(), filepath.Join(target, "docbank.db"), corestore.DefaultSQLiteDriver())
	require.NoError(tb, err)
	tb.Cleanup(func() { require.NoError(tb, restored.Close()) })
	return restored
}
