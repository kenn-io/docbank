package daemonconn

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sync"

	"go.kenn.io/docbank/internal/home"
	kitlogging "go.kenn.io/kit/logging"
)

// ServiceLogPrefix names the service's daily log files.
const ServiceLogPrefix = "docbank"

// LogRunFailure keeps a background daemon's error in the service log, which
// outlives the starter's temporary output. It creates no log folder.
func LogRunFailure(runErr error) {
	layout, err := home.Resolve()
	if err != nil {
		return
	}
	if _, err := os.Stat(layout.LogsDir()); err != nil {
		return
	}
	// The daemon has released the vault, so own it again to write. While
	// another process owns it, its log is not ours to write.
	lock, err := layout.TryLockExclusive()
	if err != nil {
		return
	}
	defer func() { _ = lock.Release() }()
	logger, result, err := kitlogging.NewLogger(kitlogging.Options{
		// The starter already gets the error on stderr.
		Stderr: io.Discard,
		File: kitlogging.FileOptions{
			Enabled:         true,
			Dir:             layout.LogsDir(),
			DailyFilePrefix: ServiceLogPrefix,
		},
	})
	if err != nil {
		return
	}
	defer func() { _ = result.Close() }()
	logger.Error("daemon stopped with an error", "error", runErr)
}

// NewestServiceLog returns the service's latest daily log, or "" without one.
func NewestServiceLog(layout home.Layout) string {
	// ReadDir sorts by name, so the last dated log is the newest.
	entries, err := os.ReadDir(layout.LogsDir())
	if err != nil {
		return ""
	}
	for _, entry := range slices.Backward(entries) {
		// The pattern is constant and valid, so Match cannot fail.
		if ok, _ := filepath.Match(ServiceLogPrefix+"-????-??-??.log", entry.Name()); ok {
			return filepath.Join(layout.LogsDir(), entry.Name())
		}
	}
	return ""
}

// NonBlockingWriter buffers writes up to maxBytes and drains them to dst on an
// on-demand goroutine so a stalled stderr pipe (such as a full anonymous pipe
// under a paused log reader) cannot stall daemon HTTP handlers, workers, or
// shutdown. Whole writes past the budget are dropped so line-delimited JSON
// output stays well-formed.
type NonBlockingWriter struct {
	dst      io.Writer
	maxBytes int

	mu     sync.Mutex
	queue  [][]byte
	queued int
	active bool
	closed bool
	done   chan struct{}
}

// NewNonBlockingWriter returns a NonBlockingWriter over dst.
func NewNonBlockingWriter(dst io.Writer, maxBytes int) *NonBlockingWriter {
	return &NonBlockingWriter{dst: dst, maxBytes: maxBytes}
}

func (w *NonBlockingWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	w.mu.Lock()
	if w.closed || w.queued+len(p) > w.maxBytes {
		w.mu.Unlock()
		return len(p), nil
	}
	chunk := bytes.Clone(p)
	w.queue = append(w.queue, chunk)
	w.queued += len(chunk)
	if !w.active {
		w.active = true
		w.done = make(chan struct{})
		go w.drain()
	}
	w.mu.Unlock()
	return len(p), nil
}

func (w *NonBlockingWriter) drain() {
	for {
		w.mu.Lock()
		if len(w.queue) == 0 {
			w.active = false
			close(w.done)
			w.mu.Unlock()
			return
		}
		chunk := w.queue[0]
		w.queue[0] = nil
		w.queue = w.queue[1:]
		if len(w.queue) == 0 {
			w.queue = nil
		}
		w.queued -= len(chunk)
		w.mu.Unlock()
		_, _ = w.dst.Write(chunk)
	}
}

// Close stops new writes and waits for queued ones until ctx ends.
func (w *NonBlockingWriter) Close(ctx context.Context) {
	w.mu.Lock()
	w.closed = true
	if !w.active {
		w.mu.Unlock()
		return
	}
	done := w.done
	w.mu.Unlock()
	select {
	case <-done:
	case <-ctx.Done():
	}
}
