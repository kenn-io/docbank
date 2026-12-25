package main

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/pdfproduction"
)

func TestRedactionVerifyErrorClasses(t *testing.T) {
	memory := &pdfproduction.RSSLimitError{ObservedBytes: 2, LimitBytes: 1}
	err := redactionCLIError(memory)
	require.ErrorIs(t, err, memory)
	require.Equal(t, 5, commandExitCode(err, true))
	require.Equal(t, 6, commandExitCode(redactionCLIError(pdfproduction.ErrPDFIntegrity), true))
	failure := errors.New("synthetic local I/O failure")
	err = redactionCLIError(failure)
	require.ErrorIs(t, err, failure)
	require.Equal(t, 1, commandExitCode(err, true))
}

func TestRedactionVerificationUsesOnlySnapshot(t *testing.T) {
	if runRedactionVerificationInSubprocess(t) {
		return
	}
	f := newRedactionVerifyFixture(t)
	original := f.archive(t, "valid")
	root := t.TempDir()
	t.Setenv("TMPDIR", root)
	t.Setenv("TMP", root)
	t.Setenv("TEMP", root)
	input, err := os.Open(f.args[5])
	require.NoError(t, err)
	snapshot, err := daemonconn.SnapshotRedactionArchive(t.Context(), input, int64(len(original)))
	require.NoError(t, input.Close())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, snapshot.Close()) })
	// Later changes to the caller's file cannot change any check or the digest.
	require.NoError(t, os.WriteFile(f.args[5], []byte("replaced original"), 0600))
	contents, err := daemonconn.VerifyRedactionArchive(t.Context(), snapshot.File, snapshot.Size, f.review)
	require.NoError(t, err)
	reads := 0
	reader := snapshotObservedReader{ReaderAt: contents.PDF, observe: func() {
		reads++
		// Check on actual reads, including PDFium's OpenDocument callbacks. A
		// freezeFresh copy would already exist when it reads this source.
		entries, err := os.ReadDir(root)
		require.NoError(t, err)
		require.Len(t, entries, 1)
		require.Equal(t, filepath.Base(filepath.Dir(snapshot.File.Name())), entries[0].Name())
		entries, err = os.ReadDir(filepath.Dir(snapshot.File.Name()))
		require.NoError(t, err)
		require.Len(t, entries, 1)
		require.Equal(t, "archive.zip", entries[0].Name())
	}}
	require.NoError(t, pdfproduction.VerifySaved(t.Context(), reader, contents.PDF.Size(), f.review.Resolved, f.review.Recipe, nil))
	require.Positive(t, reads)
	require.Equal(t, redactionFixtureDigest(original).SHA256, snapshot.SHA256)
	info, err := snapshot.File.Stat()
	require.NoError(t, err)
	require.EqualValues(t, len(original), info.Size())
	t.Logf("single archive snapshot: %d bytes; %d PDF reader callbacks", info.Size(), reads)
}

type snapshotObservedReader struct {
	io.ReaderAt

	observe func()
}

func (r snapshotObservedReader) ReadAt(p []byte, offset int64) (int, error) {
	r.observe()
	return r.ReaderAt.ReadAt(p, offset)
}
