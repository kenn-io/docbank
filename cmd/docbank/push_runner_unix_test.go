//go:build unix

package main

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/internal/config"
)

// lockedFolder creates a readable file, an unreadable file, and an unreadable
// subdirectory. Permission bits do not restrict root.
func lockedFolder(t *testing.T) string {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("permission bits do not restrict root")
	}
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "a.txt"), []byte("locked"), 0o000))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "b.txt"), []byte("readable"), 0o600))
	require.NoError(t, os.Mkdir(filepath.Join(dir, "sealed"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "sealed", "c.txt"), []byte("inside"), 0o600))
	require.NoError(t, os.Chmod(filepath.Join(dir, "sealed"), 0o000))
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(dir, "sealed"), 0o700) })
	return dir
}

func TestPushReportsUnreadableEntriesAndContinues(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	dir := lockedFolder(t)
	opts := options(dir)
	var failed []string
	opts.Failure = func(ref string, _ error) error { failed = append(failed, ref); return nil }
	report, err := executePush(t.Context(), f.connection, opts)
	require.ErrorIs(t, err, errPushFilesFailed)
	assert.Equal(t, 1, report.Added)
	assert.Equal(t, 2, report.Failed)
	assert.Equal(t, []string{"a.txt", "sealed"}, failed)
}

func TestPushWatchReportsAnUnreadableFileOnceUntilItIsReadable(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f := newFixture(t)
		dir := lockedFolder(t)
		opts := options(dir)
		opts.Watch = true
		opts.Folder.SettleTime = config.Duration(100 * time.Millisecond)
		opts.Folder.ScanInterval = config.Duration(20 * time.Millisecond)
		failures := make(chan string, 16)
		opts.Failure = func(ref string, _ error) error { failures <- ref; return nil }
		events := make(chan string, 8)
		opts.Progress = func(_ string, outcome string) error { events <- outcome; return nil }
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() { _, err := executePush(ctx, f.connection, opts); done <- err }()
		assert.Equal(t, "added", next(t, events, "b.txt to be pushed"))
		// A new file needs a full settle window, so many scans pass before it is pushed.
		require.NoError(t, os.WriteFile(filepath.Join(dir, "d.txt"), []byte("later"), 0o600))
		assert.Equal(t, "added", next(t, events, "d.txt to be pushed"))
		assert.Len(t, failures, 2, "each unreadable entry is reported once across many scans")

		require.NoError(t, os.Chmod(filepath.Join(dir, "a.txt"), 0o600))
		assert.Equal(t, "added", next(t, events, "a.txt to be pushed once readable"))
		cancel()
		require.ErrorIs(t, <-done, context.Canceled)
	})
}

// A waiting file that can no longer be looked up has not been deleted.
func TestPushWatchCountsAWaitingFileInAFolderItCannotSearch(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("permission bits do not restrict root")
	}
	synctest.Test(t, func(t *testing.T) {
		f := newFixture(t)
		dir := t.TempDir()
		sub := filepath.Join(dir, "sub")
		require.NoError(t, os.Mkdir(sub, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(sub, "file.txt"), []byte("first"), 0o600))
		t.Cleanup(func() { _ = os.Chmod(sub, 0o700) })
		opts := options(dir)
		opts.Watch = true
		f.unavailable.Store(http.StatusServiceUnavailable)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan pushReport, 1)
		go func() { report, _ := executePush(ctx, f.connection, opts); done <- report }()
		time.Sleep(40 * time.Second)
		require.NoError(t, os.Chmod(sub, 0o600))
		cancel()
		assert.Equal(t, 1, (<-done).Waiting)
	})
}

// A file that becomes unreadable while it uploads cannot be rechecked
// afterwards. Push reports it and still pushes the files after it.
func TestPushReportsAFileThatBecomesUnreadableDuringUpload(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("permission bits do not restrict root")
	}
	f := newFixture(t)
	dir := t.TempDir()
	revoked := filepath.Join(dir, "a.txt")
	require.NoError(t, os.WriteFile(revoked, []byte("revoked"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "b.txt"), []byte("readable"), 0o600))
	revoke := func() { assert.NoError(t, os.Chmod(revoked, 0o000)) }
	f.onUpload.Store(&revoke)

	opts := options(dir)
	var failed []string
	opts.Failure = func(ref string, err error) error {
		failed = append(failed, ref)
		assert.ErrorIs(t, err, os.ErrPermission)
		return nil
	}
	report, err := executePush(t.Context(), f.connection, opts)
	require.ErrorIs(t, err, errPushFilesFailed)
	assert.Equal(t, []string{"a.txt"}, failed)
	assert.Equal(t, 1, report.Failed)
	b, err := f.store.NodeByPath(t.Context(), "/archive/b.txt")
	require.NoError(t, err, "files after the unreadable one are still pushed")
	assert.Equal(t, "readable", readNode(t, f, b.ID))
}
