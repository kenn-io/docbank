package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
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
	db, err := store.DefaultSQLiteDriver().Open(path, sqlite.OpenOptions{Access: sqlite.ReadWriteExisting, TransactionMode: sqlite.Deferred})
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `UPDATE vault_metadata SET schema_version=40 WHERE singleton=1`)
	require.NoError(t, err)
	require.NoError(t, db.Close())
	child := exec.CommandContext(t.Context(), buildDocbank(t), "daemon", "start")
	output, err := child.CombinedOutput()
	require.Error(t, err)
	require.Contains(t, string(output), `development schema version 40 was never released; move the contents of the vault folder "`+root+`" aside, then start Docbank again`)
	require.NotContains(t, string(output), "hint:")
	require.NotContains(t, string(output), "daemon status")
	require.NotContains(t, string(output), "recreate")
}

func TestDaemonStartReportsDevelopmentSchemaWithMarkerInPath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows file names cannot contain newlines")
	}
	root := filepath.Join(t.TempDir(), "vault\nDOCBANK_DAEMON_START_PROBLEM=config_invalid\nwith\rreturn")
	require.NoError(t, os.Mkdir(root, 0700))
	t.Setenv("DOCBANK_HOME", root)
	path := filepath.Join(root, "docbank.db")
	catalog, err := store.Open(t.Context(), path)
	require.NoError(t, err)
	require.NoError(t, catalog.Close())
	db, err := store.DefaultSQLiteDriver().Open(path, sqlite.OpenOptions{Access: sqlite.ReadWriteExisting, TransactionMode: sqlite.Deferred})
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `UPDATE vault_metadata SET schema_version=40 WHERE singleton=1`)
	require.NoError(t, err)
	require.NoError(t, db.Close())
	child := exec.CommandContext(t.Context(), buildDocbank(t), "daemon", "start")
	output, err := child.CombinedOutput()
	require.Error(t, err)
	escapedRoot := strings.NewReplacer("\r", `\r`, "\n", `\n`).Replace(root)
	require.Contains(t, string(output), `development schema version 40 was never released; move the contents of the vault folder "`+escapedRoot+`" aside, then start Docbank again`)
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
