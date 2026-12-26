package main

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/modelruntimetest"
)

type blockingStderrWriter struct {
	entered     chan struct{}
	enterOnce   sync.Once
	release     chan struct{}
	releaseOnce sync.Once

	mu  sync.Mutex
	buf bytes.Buffer
}

func newBlockingStderrWriter() *blockingStderrWriter {
	return &blockingStderrWriter{
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
}

func (w *blockingStderrWriter) Write(p []byte) (int, error) {
	w.enterOnce.Do(func() { close(w.entered) })
	<-w.release
	w.mu.Lock()
	defer w.mu.Unlock()
	_, _ = w.buf.Write(p)
	return len(p), nil
}

func (w *blockingStderrWriter) Release() {
	w.releaseOnce.Do(func() { close(w.release) })
}

func (w *blockingStderrWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

func TestDaemonDiscoverySucceedsWhenStderrBlocked(t *testing.T) {
	modelruntimetest.IsolateUserHome(t)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	vault := t.TempDir()
	t.Setenv("DOCBANK_HOME", vault)

	bw := newBlockingStderrWriter()
	previous := serveStderr
	serveStderr = bw
	t.Cleanup(func() { serveStderr = previous })

	stop := startServe(t)
	t.Cleanup(bw.Release)
	<-bw.entered

	// CLI discovery uses the standard 2-second probe timeout for both /api/ping
	// and /api/daemon/challenge and must succeed while stderr is completely blocked.
	_, info, ok, err := daemonconn.Find(t.Context(), vault)
	require.NoError(t, err)
	require.True(t, ok, "CLI discovery must find the ready daemon even when stderr is blocked")
	assert.True(t, info.OK)

	out := mustCLI(t, "ls", "/")
	assert.Contains(t, out, "SELECTOR")

	bw.Release()
	stop()

	logged := bw.String()
	assert.Contains(t, logged, `"msg":"docbank daemon listening"`)
	assert.Contains(t, logged, `"msg":"docbank daemon shutting down"`)
}

func TestDaemonStartsWithRetainedBlobStagingFile(t *testing.T) {
	vault := t.TempDir()
	t.Setenv("DOCBANK_HOME", vault)
	stuck := filepath.Join(vault, "blobs", "tmp", "stuck")
	createUnremovableBlobStagingEntry(t, stuck)
	second := filepath.Join(vault, "blobs", "tmp", "stuck-second")
	createUnremovableBlobStagingEntry(t, second)

	var logs bytes.Buffer
	previous := serveStderr
	serveStderr = &logs
	t.Cleanup(func() { serveStderr = previous })
	stop := startServe(t)
	_, info, ok, err := daemonconn.Find(t.Context(), vault)
	require.NoError(t, err)
	require.True(t, ok)
	assert.True(t, info.OK)
	stop()
	var warningFound bool
	for line := range strings.SplitSeq(logs.String(), "\n") {
		if strings.Contains(line, "blob staging file retained") {
			warningFound = true
			var record struct {
				Error string `json:"error"`
			}
			require.NoError(t, json.Unmarshal([]byte(line), &record))
			assert.Contains(t, record.Error, stuck)
			assert.NotContains(t, record.Error, "\n")
		}
	}
	require.True(t, warningFound, "blob staging warning was not logged")
}
