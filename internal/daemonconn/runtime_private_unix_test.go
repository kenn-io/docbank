//go:build !windows

package daemonconn

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestWriteRecordIsOwnerOnlyOnUnix(t *testing.T) {
	root := filepath.Join(t.TempDir(), "vault")
	require.NoError(t, os.Mkdir(root, 0o755))
	require.NoError(t, os.Chmod(root, 0o755)) // defeat the umask

	rec := NewRecord("127.0.0.1:4100", "synthetic-api-key", "synthetic-shutdown-token", "")
	path, err := WriteRecord(t.Context(), root, rec)
	require.NoError(t, err)
	require.Equal(t, filepath.Join(root, "daemon."+strconv.Itoa(rec.PID)+".json"), path)

	fileInfo, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), fileInfo.Mode().Perm(), "record holds api_key and shutdown_token")
	dirInfo, err := os.Stat(root)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o700), dirInfo.Mode().Perm())

	got, err := RuntimeStore(root).Read(path)
	require.NoError(t, err)
	require.Equal(t, "synthetic-api-key", got.Metadata[metaAPIKey])
	require.Equal(t, "synthetic-shutdown-token", got.Metadata[metaShutdownToken])
	require.Equal(t, rec.PID, got.PID)
	listed, err := RuntimeStore(root).List()
	require.NoError(t, err)
	require.Len(t, listed, 1)
}

func TestWriteRecordReplacesWiderExistingRecord(t *testing.T) {
	root := t.TempDir()
	rec := NewRecord("127.0.0.1:4100", "k", "t", "")
	path, err := RuntimeStore(root).Write(rec) // kit publishes 0644
	require.NoError(t, err)
	require.NoError(t, os.Chmod(path, 0o644))

	_, err = WriteRecord(t.Context(), root, rec)
	require.NoError(t, err)
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
}

func TestWriteRecordCanceledPublishesNothing(t *testing.T) {
	root := t.TempDir()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := WriteRecord(ctx, root, NewRecord("127.0.0.1:4100", "k", "t", ""))
	require.ErrorIs(t, err, context.Canceled)
	listed, err := RuntimeStore(root).List()
	require.NoError(t, err)
	require.Empty(t, listed)
}

// Starting a daemon must secure only the vault directory. Walking the vault on
// every start would make startup slower as it grows, so existing contents keep
// their own permissions.
func TestWriteRecordLeavesExistingContentsAlone(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "blobs")
	require.NoError(t, os.Mkdir(sub, 0o755))
	require.NoError(t, os.Chmod(sub, 0o755))
	file := filepath.Join(sub, "blob")
	require.NoError(t, os.WriteFile(file, []byte("synthetic"), 0o644))
	require.NoError(t, os.Chmod(file, 0o644))

	_, err := WriteRecord(t.Context(), root, NewRecord("127.0.0.1:4100", "k", "t", ""))
	require.NoError(t, err)

	subInfo, err := os.Stat(sub)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o755), subInfo.Mode().Perm())
	fileInfo, err := os.Stat(file)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o644), fileInfo.Mode().Perm())
}
