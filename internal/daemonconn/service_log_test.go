package daemonconn

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/internal/home"
)

func TestNewestServiceLogSkipsOtherFiles(t *testing.T) {
	layout := home.Layout{Root: t.TempDir()}
	require.NoError(t, os.Mkdir(layout.LogsDir(), 0o700))
	for _, name := range []string{"docbank-2026-01-01.log", "docbank-2026-01-02.log", "docbank-2026-01-02.log.1"} {
		require.NoError(t, os.WriteFile(filepath.Join(layout.LogsDir(), name), nil, 0o600))
	}
	assert.Equal(t, filepath.Join(layout.LogsDir(), "docbank-2026-01-02.log"), NewestServiceLog(layout))
}

func TestRunFailureLogNeedsAnUnownedVaultWithLogs(t *testing.T) {
	layout := home.Layout{Root: t.TempDir()}
	t.Setenv("DOCBANK_HOME", layout.Root)
	failure := errors.New("synthetic start failure")

	LogRunFailure(failure)
	assert.NoDirExists(t, layout.LogsDir())

	require.NoError(t, os.Mkdir(layout.LogsDir(), 0o700))
	lock, err := layout.TryLockExclusive()
	require.NoError(t, err)
	t.Cleanup(func() { _ = lock.Release() })
	LogRunFailure(failure)
	assert.Empty(t, NewestServiceLog(layout))

	require.NoError(t, lock.Release())
	LogRunFailure(failure)
	logged, err := os.ReadFile(NewestServiceLog(layout))
	require.NoError(t, err)
	assert.Contains(t, string(logged), failure.Error())
}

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

func TestNonBlockingWriterBuffersDropsAndBoundsClose(t *testing.T) {
	t.Run("flushes writes in order on close", func(t *testing.T) {
		var dst bytes.Buffer
		w := NewNonBlockingWriter(&dst, 1024)
		for _, line := range []string{"first\n", "second\n", "third\n"} {
			n, err := w.Write([]byte(line))
			require.NoError(t, err)
			require.Equal(t, len(line), n)
		}
		w.Close(t.Context())
		assert.Equal(t, "first\nsecond\nthird\n", dst.String())
	})

	t.Run("drops whole writes past budget and respects canceled close", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			bw := newBlockingStderrWriter()
			w := NewNonBlockingWriter(bw, 16)

			// First write enters dst and blocks; subsequent writes buffer up to 16 bytes
			// and drop whole records beyond the budget without blocking Write.
			_, err := w.Write([]byte("line-1\n"))
			require.NoError(t, err)
			<-bw.entered
			_, err = w.Write([]byte("line-2\n"))
			require.NoError(t, err)
			_, err = w.Write([]byte("line-3-too-big-for-budget\n"))
			require.NoError(t, err)

			canceled, cancel := context.WithCancel(t.Context())
			cancel()
			w.Close(canceled)

			bw.Release()
			synctest.Wait()
			assert.Equal(t, "line-1\nline-2\n", bw.String())
		})
	})
}
