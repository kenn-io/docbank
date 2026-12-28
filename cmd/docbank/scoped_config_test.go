package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/home"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/sqlite"
)

func TestDaemonStartReportsUnsupportedDevelopmentSchema(t *testing.T) {
	root := filepath.Join(t.TempDir(), "vault with spaces")
	require.NoError(t, os.Mkdir(root, 0700))
	t.Setenv("DOCBANK_HOME", root)
	path := filepath.Join(root, "docbank.db")
	catalog, err := store.Open(t.Context(), path)
	require.NoError(t, err)
	require.NoError(t, catalog.Close())
	db, err := corestore.DefaultSQLiteDriver().Open(path, sqlite.OpenOptions{Access: sqlite.ReadWriteExisting, TransactionMode: sqlite.Deferred})
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `UPDATE vault_metadata SET schema_version=40 WHERE singleton=1`)
	require.NoError(t, err)
	require.NoError(t, db.Close())
	child := exec.CommandContext(t.Context(), buildDocbank(t), "daemon", "start")
	output, err := child.CombinedOutput()
	require.Error(t, err)
	canonical, err := home.CanonicalRoot(root)
	require.NoError(t, err)
	require.Contains(t, string(output), `development schema version 40 was never released; move the contents of the vault folder "`+canonical+`" aside and keep the moved files, including config.toml. A new vault will be empty and use default settings. Start Docbank again`)
	require.NotContains(t, string(output), "daemon exited before becoming ready")
	require.NotContains(t, string(output), "hint:")
}

func TestDaemonAutoStartReportsInvalidConfig(t *testing.T) {
	root := t.TempDir()
	t.Setenv("DOCBANK_HOME", root)
	bin := buildDocbank(t)
	require.NoError(t, os.WriteFile(filepath.Join(root, "config.toml"), []byte("[web]\nsession_lifetime='1s'\n"), 0600))
	child := exec.CommandContext(t.Context(), bin, "search", "synthetic-query")
	output, err := child.CombinedOutput()
	require.Error(t, err)
	require.Contains(t, string(output), "daemon config invalid: [web] session_lifetime")
}
