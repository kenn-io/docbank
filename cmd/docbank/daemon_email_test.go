package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/home"
)

func TestDaemonProcessesEmailWithoutExternalRenditionProvider(t *testing.T) {
	_ = setupVaultHome(t)
	source := writeSourceFile(t, "message.eml", "Content-Type: text/plain; charset=utf-8\r\n\r\ndaemonemailmarker")
	mustCLI(t, "add", source, "--dest", "/mail")
	settleDaemon(t)
	out := mustCLI(t, "search", "daemonemailmarker")
	require.Contains(t, out, "/mail/message.eml")
}

func TestServeRecoversAbandonedProcessingSpoolBeforeBlobCleanup(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	layout := home.Layout{Root: root}
	require.NoError(t, layout.Ensure())
	spool := filepath.Join(layout.BlobTmpDir(), "docbank-email-abandoned")
	require.NoError(t, os.Mkdir(spool, 0o700))
	require.NoError(t, os.WriteFile(
		filepath.Join(spool, ".docbank-email-spool"), []byte("docbank-email-spool/v1\n"), 0o600,
	))
	require.NoError(t, os.WriteFile(filepath.Join(spool, "source"), []byte("abandoned"), 0o600))
	native := filepath.Join(layout.BlobTmpDir(), "native-pdf-abandoned")
	require.NoError(t, os.Mkdir(native, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(native, "source.pdf"), []byte("partial PDF"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(layout.BlobTmpDir(), "blob-unfinished"), []byte("partial"), 0o600))

	t.Setenv("DOCBANK_HOME", root)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	ready := make(chan struct{})
	go func() { done <- serveDaemon(ctx, func(serveReady) { close(ready) }) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(10 * time.Second):
			require.FailNow(t, "daemon did not stop after spool recovery")
		}
	})
	select {
	case <-ready:
	case err := <-done:
		require.FailNow(t, "daemon exited before becoming ready", "%v", err)
	}
	_, _, ok, err := daemonconn.Find(ctx, root)
	require.NoError(t, err)
	require.True(t, ok)
	entries, err := os.ReadDir(layout.BlobTmpDir())
	require.NoError(t, err)
	require.Empty(t, entries)
}
