package daemonconn

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/processing"
)

func TestRedactionArchiveSnapshot(t *testing.T) {
	root := t.TempDir()
	t.Setenv("TMPDIR", root)
	t.Setenv("TMP", root)
	t.Setenv("TEMP", root)
	data := []byte("original archive bytes")
	snapshot, err := SnapshotRedactionArchive(t.Context(), bytes.NewReader(data), int64(len(data)))
	require.NoError(t, err)
	t.Cleanup(func() { _ = snapshot.Close() })
	clear(data)
	got, err := io.ReadAll(snapshot.File)
	require.NoError(t, err)
	require.Equal(t, "original archive bytes", string(got))
	require.Equal(t, fmt.Sprintf("%x", sha256.Sum256(got)), snapshot.SHA256)
	entries, err := os.ReadDir(snapshot.dir)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	info, err := snapshot.File.Stat()
	require.NoError(t, err)
	require.EqualValues(t, len(got), info.Size())
	_, err = snapshot.File.Write([]byte("changed"))
	require.Error(t, err)
	require.NoError(t, snapshot.Close())
	_, err = os.Stat(snapshot.dir)
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestRedactionArchiveSnapshotFailures(t *testing.T) {
	root := t.TempDir()
	t.Setenv("TMPDIR", root)
	t.Setenv("TMP", root)
	t.Setenv("TEMP", root)
	failure := errors.New("synthetic archive read failure")
	for _, test := range []struct {
		name   string
		reader io.Reader
		size   int64
		want   error
	}{
		{"read", snapshotErrorReader{failure}, 1, failure},
		{"short", bytes.NewReader(nil), 1, ErrIntegrity},
		{"long", bytes.NewReader([]byte("ab")), 1, ErrIntegrity},
		{"oversized", snapshotErrorReader{failure}, processing.MaxRedactionArchiveBytes + 1, ErrIntegrity},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := SnapshotRedactionArchive(t.Context(), test.reader, test.size)
			require.ErrorIs(t, err, test.want)
			entries, err := os.ReadDir(root)
			require.NoError(t, err)
			require.Empty(t, entries)
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	input := snapshotCancelReader{cancel: cancel, Reader: bytes.NewReader([]byte("abc"))}
	_, err := SnapshotRedactionArchive(ctx, input, 3)
	require.ErrorIs(t, err, context.Canceled)
	entries, err := os.ReadDir(root)
	require.NoError(t, err)
	require.Empty(t, entries)
	// Failure to create the private directory is an I/O error, not corrupted input.
	missing := filepath.Join(root, "missing")
	t.Setenv("TMPDIR", missing)
	t.Setenv("TMP", missing)
	t.Setenv("TEMP", missing)
	_, err = SnapshotRedactionArchive(t.Context(), bytes.NewReader([]byte("a")), 1)
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrIntegrity)
}

type snapshotErrorReader struct{ err error }

func (r snapshotErrorReader) Read([]byte) (int, error) { return 0, r.err }

type snapshotCancelReader struct {
	io.Reader

	cancel context.CancelFunc
}

func (r snapshotCancelReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	r.cancel()
	return n, err
}
