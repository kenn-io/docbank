package packagetest

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// BlockingWriter blocks every write until Release, like a full stderr pipe.
type BlockingWriter struct {
	Entered     chan struct{}
	enterOnce   sync.Once
	release     chan struct{}
	releaseOnce sync.Once

	mu  sync.Mutex
	buf bytes.Buffer
}

// NewBlockingWriter returns a writer that blocks until Release.
func NewBlockingWriter() *BlockingWriter {
	return &BlockingWriter{
		Entered: make(chan struct{}),
		release: make(chan struct{}),
	}
}

func (w *BlockingWriter) Write(p []byte) (int, error) {
	w.enterOnce.Do(func() { close(w.Entered) })
	<-w.release
	w.mu.Lock()
	defer w.mu.Unlock()
	_, _ = w.buf.Write(p)
	return len(p), nil
}

func (w *BlockingWriter) Release() {
	w.releaseOnce.Do(func() { close(w.release) })
}

func (w *BlockingWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

// Fresh SQLite initialization and shutdown can each exceed ten seconds on busy
// Windows CI runners. These tests check daemon behavior, not performance.
const (
	DaemonStartTimeout    = time.Minute
	DaemonShutdownTimeout = 30 * time.Second
)

// RunIsolated reruns the current test alone in a child process. It returns true in
// the child, which runs the test body, and false in the parent once the child passes.
func RunIsolated(t *testing.T) bool {
	t.Helper()
	const worker = "DOCBANK_TEST_PDFTEXT_RUNTIME_WORKER"
	if os.Getenv(worker) == t.Name() {
		return true
	}
	// PDFium qualifies whole-process RSS; earlier daemon heaps aren't its workload.
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	command := exec.CommandContext(ctx, os.Args[0], "-test.run=^"+t.Name()+"$", "-test.v") //nolint:gosec // Runs this test binary with the current test's name.
	command.Env = append(os.Environ(), worker+"="+t.Name())
	output, err := command.CombinedOutput()
	t.Log(string(output))
	require.NoError(t, err)
	return false
}
