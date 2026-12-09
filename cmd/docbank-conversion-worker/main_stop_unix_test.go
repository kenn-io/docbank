//go:build !windows

package main

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// workerStopCommand returns a worker command on a fresh spool and a free
// loopback port. It restores what a test replaces of the stop sequence.
func workerStopCommand(t *testing.T) (options Options, listen string, args []string) {
	t.Helper()
	stopTimeout, drainTimeout, previousRun, previousRelease := workerStopTimeout, workerDrainTimeout, runWorker, releaseSpool
	t.Cleanup(func() {
		workerStopTimeout, workerDrainTimeout, runWorker, releaseSpool = stopTimeout, drainTimeout, previousRun, previousRelease
	})
	options = Options{
		Directory: filepath.Join(t.TempDir(), "spool"), APIKey: testWorkerAPIKey,
		BackendURL: "http://127.0.0.1:5001", BackendKey: testBackendAPIKey,
		MaxSourceBytes: 64 << 20, MaxResultBytes: 64 << 20, MaxJobs: 128, MaxSpoolBytes: 40 << 30,
	}
	reserved, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	listen = reserved.Addr().String()
	require.NoError(t, reserved.Close())
	return options, listen, []string{"--directory", options.Directory, "--listen", listen, "--backend", options.BackendURL}
}

// A worker left running keeps its spool file open, which Windows will not
// let the test directory be removed under.
func TestWorkerCommandKeepsTheSpoolWhenItOutlivesItsDeadline(t *testing.T) {
	for _, tt := range []struct {
		name string
		// run replaces the worker's own. It gets the channel that the test
		// closes when it ends.
		run func(release <-chan struct{}) error
		// spoolInUse makes releasing the spool never finish.
		spoolInUse bool
		// stop is whether the test stops the command, or the worker's own
		// failure does.
		stop bool
		want string
	}{
		{
			name: "runner_ignores_the_stop",
			run:  func(release <-chan struct{}) error { <-release; return nil },
			stop: true,
			want: "conversion worker did not stop within 1ms and is exiting; start it again on the same spool",
		},
		{
			name:       "runner_failed_and_the_spool_stays_in_use",
			run:        func(<-chan struct{}) error { return errors.New("synthetic runner failure") },
			spoolInUse: true,
			want:       "conversion worker failed: synthetic runner failure; it did not stop within 1ms and is exiting",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			options, _, args := workerStopCommand(t)
			workerStopTimeout = time.Millisecond
			started, release := make(chan struct{}), make(chan struct{})
			var opened *Worker
			runWorker = func(worker *Worker, _ context.Context) error {
				opened = worker
				close(started)
				return tt.run(release)
			}
			if tt.spoolInUse {
				releaseSpool = func(*Worker) <-chan error { return make(chan error) }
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

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- run(ctx, args, workerCommandEnvironment, io.Discard) }()
			if tt.stop {
				select {
				case <-started:
				case err := <-done:
					require.FailNowf(t, "command returned before its worker ran", "%v", err)
				}
				cancel()
			}
			err := <-done
			require.ErrorIs(t, err, errStillRunning)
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

// The deadline is final: once it has passed, the command reports that and
// releases nothing, even when the runner has returned by then.
func TestWorkerCommandReleasesNothingOnceItsDeadlineHasPassed(t *testing.T) {
	_, _, args := workerStopCommand(t)
	// The deadline has passed before the stop begins.
	workerStopTimeout = 0
	started := make(chan struct{})
	var opened *Worker
	runWorker = func(worker *Worker, ctx context.Context) error {
		opened = worker
		close(started)
		<-ctx.Done()
		return ctx.Err()
	}
	releaseBegun := false
	releaseSpool = func(*Worker) <-chan error {
		releaseBegun = true
		return make(chan error)
	}
	t.Cleanup(func() {
		if opened != nil {
			assert.NoError(t, opened.Close())
		}
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- run(ctx, args, workerCommandEnvironment, io.Discard) }()
	select {
	case <-started:
	case err := <-done:
		require.FailNowf(t, "command returned before its worker ran", "%v", err)
	}
	cancel()

	err := <-done
	require.ErrorIs(t, err, errStillRunning)
	require.EqualError(t, err, "conversion worker did not stop within 0s and is exiting; start it again on the same spool")
	assert.False(t, releaseBegun, "the spool release began after the deadline had passed")
}

// A stop during an upload that never finishes is routine: a restart while a
// slow client is connected. The worker gives the request its drain time, then
// closes the connection, and that leaves time to release the spool.
func TestWorkerCommandEndsARequestThatOutlastsTheDrainAndReleasesTheSpool(t *testing.T) {
	options, listen, args := workerStopCommand(t)
	workerDrainTimeout = time.Millisecond
	started := make(chan struct{})
	pollSpool := runWorker
	runWorker = func(worker *Worker, ctx context.Context) error {
		close(started)
		return pollSpool(worker, ctx)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- run(ctx, args, workerCommandEnvironment, io.Discard) }()
	select {
	case <-started:
	case err := <-done:
		require.FailNowf(t, "command returned before its worker ran", "%v", err)
	}
	connection, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", listen)
	require.NoError(t, err)
	defer func() { _ = connection.Close() }()
	// The body never arrives. The server says "100 Continue" when the handler
	// starts to read it, which is when the request is in flight.
	_, err = io.WriteString(connection, "POST "+SubmitPath+" HTTP/1.1\r\nHost: worker\r\n"+
		"X-Api-Key: "+testWorkerAPIKey+"\r\n"+
		"Idempotency-Key: "+strings.Repeat("a", 64)+"\r\n"+
		SourceSHA256Header+": "+strings.Repeat("b", 64)+"\r\n"+
		"Content-Type: multipart/form-data; boundary=synthetic\r\nContent-Length: 1024\r\nExpect: 100-continue\r\n\r\n")
	require.NoError(t, err)
	status, err := bufio.NewReader(connection).ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "HTTP/1.1 100 Continue\r\n", status)

	cancel()

	err = <-done
	require.NotErrorIs(t, err, errStillRunning)
	require.ErrorIs(t, err, context.Canceled, "main reports a stop that finished in time as a clean exit")
	reopened, err := Open(t.Context(), options)
	require.NoError(t, err, "the spool was not released")
	require.NoError(t, reopened.Close())
}
