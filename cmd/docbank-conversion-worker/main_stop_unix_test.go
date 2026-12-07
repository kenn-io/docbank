//go:build !windows

package main

import (
	"context"
	"errors"
	"io"
	"net"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A worker left running keeps its spool file open, which Windows will not
// let the test directory be removed under.
func TestWorkerCommandKeepsTheSpoolWhenItOutlivesItsDeadline(t *testing.T) {
	for _, tt := range []struct {
		name string
		// run and closeSpool replace the worker's own. Each gets the channel
		// that the test closes when it ends.
		run        func(release <-chan struct{}) error
		closeSpool func(release <-chan struct{}) error
		// stop is whether the test stops the command, or the worker's own
		// failure does.
		stop bool
		want string
	}{
		{
			name: "runner_ignores_the_stop",
			run:  func(release <-chan struct{}) error { <-release; return nil },
			stop: true,
			want: "conversion worker did not stop within 1ms; it exits without releasing the spool",
		},
		{
			name:       "runner_failed_and_the_spool_stays_in_use",
			run:        func(<-chan struct{}) error { return errors.New("synthetic runner failure") },
			closeSpool: func(release <-chan struct{}) error { <-release; return nil },
			want:       "conversion worker failed: synthetic runner failure; it did not stop within 1ms and exits without releasing the spool",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			previousTimeout, previousRun, previousClose := workerStopTimeout, runWorker, closeSpool
			t.Cleanup(func() { workerStopTimeout, runWorker, closeSpool = previousTimeout, previousRun, previousClose })
			workerStopTimeout = time.Millisecond
			started, release := make(chan struct{}), make(chan struct{})
			var opened *Worker
			runWorker = func(worker *Worker, _ context.Context) error {
				opened = worker
				close(started)
				return tt.run(release)
			}
			if tt.closeSpool != nil {
				closeSpool = func(*Worker) error { return tt.closeSpool(release) }
			}

			options := Options{
				Directory: filepath.Join(t.TempDir(), "spool"), APIKey: testWorkerAPIKey,
				BackendURL: "http://127.0.0.1:5001", BackendKey: testBackendAPIKey,
				MaxSourceBytes: 64 << 20, MaxResultBytes: 64 << 20, MaxJobs: 128, MaxSpoolBytes: 40 << 30,
			}
			// The command left the spool owned. The test releases it before
			// its directory is removed: the lock is held by the directory's
			// identity, which a later directory can be given again.
			t.Cleanup(func() {
				close(release)
				if opened != nil {
					assert.NoError(t, opened.Close())
				}
			})
			reserved, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
			require.NoError(t, err)
			listen := reserved.Addr().String()
			require.NoError(t, reserved.Close())

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				done <- run(ctx, []string{"--directory", options.Directory, "--listen", listen, "--backend", options.BackendURL}, workerCommandEnvironment, io.Discard)
			}()
			if tt.stop {
				select {
				case <-started:
				case err := <-done:
					require.FailNowf(t, "command returned before its worker ran", "%v", err)
				}
				cancel()
			}
			err = <-done
			require.ErrorIs(t, err, errStillRunning)
			require.ErrorIs(t, err, context.DeadlineExceeded)
			// The operator reads this text, so it is one line with no Go
			// context error in it.
			require.EqualError(t, err, tt.want)

			// Something still uses the spool, so the command must not have
			// released it for another worker to take.
			_, err = Open(t.Context(), options)
			require.Error(t, err, "the spool was released while it was still in use")
		})
	}
}
