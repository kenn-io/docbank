package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/lifecycle"
	"go.uber.org/fx"

	"go.kenn.io/docbank/document/pagerender"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/components"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/home"
	"go.kenn.io/docbank/internal/jobs"
	"go.kenn.io/docbank/internal/store"
	docsqlite "go.kenn.io/docbank/sqlite"
)

// A constructor with no provider fails here with "missing type: <T>" instead
// of when a daemon starts.
func TestDaemonGraphsHaveEveryProvider(t *testing.T) {
	life := &components.Lifetime{}
	require.NoError(t, fx.ValidateApp(fx.NopLogger,
		fx.Supply(daemonTestHooks{}, &daemonBuildEvents{}, &daemonStartupFailures{}, life),
		daemonComponents,
	))
	require.NoError(t, fx.ValidateApp(fx.NopLogger,
		fx.Supply(life),
		daemonVaultSupply(daemonVaultHostParams{}),
		daemonVaultComponents,
		fx.Invoke(func(*daemonVault) {}),
	))
}

// daemonRunHarness builds the daemon's start and stop hooks over an in-memory
// listener, a supervisor, and one stand-in for every resource the daemon
// holds, so their order can be observed on fake time.
type daemonRunHarness struct {
	supervisor *jobs.Supervisor
	// released reports whether the stand-in resource's stop hook ran.
	released bool
	// endLifetime ends the context the daemon's background work runs under.
	endLifetime context.CancelFunc
	// logged is what the daemon wrote to its log.
	logged bytes.Buffer
	app    *lifecycle.App
}

func newDaemonRunHarness(t *testing.T, root string, declared ...jobs.Job) *daemonRunHarness {
	t.Helper()
	lifetime, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	h := &daemonRunHarness{endLifetime: cancel}
	logger := slog.New(slog.NewTextHandler(&h.logged, nil))
	h.supervisor = jobs.New(lifetime, logger)
	listener := newMemListener()
	server := &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: http.NotFoundHandler()}
	t.Cleanup(func() { _ = server.Close() })
	serving := newDaemonHTTP([]servingHTTP{{name: "API", server: server, listener: listener}},
		nil, h.supervisor.Stop, func(context.Context) error { return nil })
	app, err := lifecycle.New(t.Context(), nil,
		fx.StopTimeout(daemonconn.ShutdownTimeout),
		fx.Supply(
			daemonTestHooks{}, logger, serving, h.supervisor,
			&components.Lifetime{Build: lifetime, Run: lifetime, Cancel: cancel},
			daemonVaultDir{home.Layout{Root: root}}, daemonListeners{api: listener, address: "127.0.0.1:0"},
			daemonMCP{}, daemonServing{stop: func() {}}, &daemonRuntimeFile{},
			daemonconn.NewRecord("127.0.0.1:0", "synthetic-key", "synthetic-token", ""),
			// A vault that waits for a schema upgrade starts no job at readiness.
			&daemonVaultHost{upgrade: &daemonStartupStatus{}},
			api.NewActivityTracker(),
		),
		fx.Provide(components.JobList(func() []jobs.Job { return declared })),
		// Stands for the store, the vault lock and every other resource: it is
		// built before runDaemon, so it is released after runDaemon's hooks.
		fx.Invoke(func(lc fx.Lifecycle) { lc.Append(fx.StopHook(func() { h.released = true })) }),
		fx.Invoke(runDaemon),
	)
	require.NoError(t, err)
	h.app = app
	return h
}

func TestDaemonKeepsItsResourcesWhileAJobOutlivesTheShutdownDeadline(t *testing.T) {
	root := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		h := newDaemonRunHarness(t, root, jobs.Job{Name: "synthetic.stuck", Run: func(context.Context) error {
			// The job ignores its canceled context.
			<-release
			return nil
		}})
		ctx, stop := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- h.app.Run(ctx) }()
		synctest.Wait()
		records, err := daemonconn.RuntimeStore(root).List()
		require.NoError(t, err)
		require.Len(t, records, 1, "a ready daemon publishes its runtime record")

		begun := time.Now()
		stop()
		err = <-done
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.ErrorContains(t, err, "workers did not stop: synthetic.stuck")
		assert.Equal(t, daemonconn.ShutdownTimeout, time.Since(begun))
		assert.False(t, h.released, "nothing the job may still use is released after the deadline")
		// A detached daemon has no terminal for its exit error, so the log
		// must say what did not stop.
		assert.Contains(t, h.logged.String(), "workers did not stop: synthetic.stuck")
		close(release)
	})
}

func TestDaemonJoinsItsJobsBeforeItReleasesResources(t *testing.T) {
	root := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		var h *daemonRunHarness
		releasedWhileRunning := false
		h = newDaemonRunHarness(t, root, jobs.Job{Name: "synthetic.slow", Run: func(ctx context.Context) error {
			<-ctx.Done()
			// The job takes a while to wind down after it is canceled.
			time.Sleep(daemonconn.ShutdownTimeout / 2)
			releasedWhileRunning = h.released
			return nil
		}})
		ctx, stop := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- h.app.Run(ctx) }()
		synctest.Wait()
		stop()
		require.NoError(t, <-done)
		assert.False(t, releasedWhileRunning, "resources must stay until the job has returned")
		assert.True(t, h.released)
	})
}

func TestDaemonThatFailsToBecomeReadyRunsNoJob(t *testing.T) {
	// The runtime record cannot be written under a path that is a file.
	root := filepath.Join(t.TempDir(), "not-a-directory")
	require.NoError(t, os.WriteFile(root, nil, 0o600))
	synctest.Test(t, func(t *testing.T) {
		ran := false
		h := newDaemonRunHarness(t, root, jobs.Job{Name: "synthetic.job", Run: func(context.Context) error {
			ran = true
			return nil
		}})
		err := h.app.Run(t.Context())
		require.ErrorContains(t, err, "writing daemon runtime record")
		synctest.Wait()
		assert.False(t, ran, "a daemon that failed to start must not have run a job")
		assert.Empty(t, h.supervisor.Snapshot())
		assert.True(t, h.released, "a failed start still releases what was built")
	})
}

func TestDaemonStoppedWhileItStartsItsJobsExitsCleanly(t *testing.T) {
	root := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		h := newDaemonRunHarness(t, root, jobs.Job{Name: "synthetic.job", Run: func(ctx context.Context) error {
			<-ctx.Done()
			return nil
		}})
		// One signal ends both the daemon's lifetime and the context Run
		// watches, and the lifetime can end first. The jobs then fail to start
		// before Run has seen the stop.
		h.endLifetime()
		ctx, stop := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- h.app.Run(ctx) }()
		synctest.Wait()
		stop()
		require.NoError(t, <-done, "a daemon stopped while it starts its jobs has not failed")
		assert.True(t, h.released, "the stopped daemon must release what it holds")
	})
}

func TestDaemonStoppedWhileItIsBuiltExitsCleanly(t *testing.T) {
	root := t.TempDir()
	t.Setenv("DOCBANK_HOME", root)
	ctx, stop := context.WithCancel(t.Context())
	// The stop request arrives while the daemon inspects its store, and the
	// store reports the canceled step the way it does: joined with a rollback.
	inspect := inspectReleasedSchemaUpgradeFunc
	t.Cleanup(func() { inspectReleasedSchemaUpgradeFunc = inspect })
	inspectReleasedSchemaUpgradeFunc = func(ctx context.Context, _ string, _ ...docsqlite.Driver) (store.ReleasedSchemaUpgradeStatus, error) {
		stop()
		<-ctx.Done()
		return store.ReleasedSchemaUpgradeStatus{}, errors.Join(fmt.Errorf("checkpointing temporary database: %w", ctx.Err()), nil)
	}
	require.NoError(t, serveDaemon(ctx, nil))

	// The daemon released the vault on its way out.
	dir, lock, err := home.Layout{Root: root}.OpenAndLockExclusive()
	require.NoError(t, err)
	require.NoError(t, lock.Release())
	require.NoError(t, dir.Close())
}

// The daemon serves before its jobs start. A request can then wait for the
// page runtime that a job qualifies, and a daemon stopped at that moment
// never runs the job. The wait must end with the vault's lifetime, or the
// request holds the shutdown for its whole grace period.
func TestPageRuntimeWaitEndsWhenTheDaemonStopsBeforeTheProbe(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		run, stop := context.WithCancel(t.Context())
		defer stop()
		holder := provideVaultPageRuntime(
			&components.Lifetime{Build: t.Context(), Run: run, Cancel: stop},
			daemonLoadedConfig{PageRuntime: &pagerender.Profile{}},
		)
		waited := make(chan *pagerender.Runtime, 1)
		go func() { waited <- holder.Wait(t.Context()) }()
		synctest.Wait()
		require.Empty(t, waited, "the wait ended while the probe could still run")

		stop()
		require.Nil(t, <-waited)
	})
}

// A signal that stops the daemon while it is built is a clean exit. A
// resource that then fails to release is not: the daemon reports it.
func TestDaemonStoppedWhileItIsBuiltStillReportsAFailedRelease(t *testing.T) {
	stopped, stop := context.WithCancel(t.Context())
	stop()
	unreleased := errors.New("release spool lock: read-only file system")
	for _, tt := range []struct {
		name string
		// release is what the stop hook reports while the build unwinds.
		release error
		want    error
	}{
		{name: "released"},
		{name: "release_failed", release: unreleased, want: unreleased},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := lifecycle.New(t.Context(), nil, fx.Invoke(func(lc fx.Lifecycle) error {
				lc.Append(fx.StopHook(func() error { return tt.release }))
				return fmt.Errorf("checkpointing temporary database: %w", context.Canceled)
			}))
			require.ErrorIs(t, err, context.Canceled)

			err = stoppedWhileBuilding(stopped, err)
			if tt.want == nil {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, tt.want)
		})
	}
}

// The daemon joins its jobs before it releases what they may use. This runs
// the real daemon, where the shutdown-order tests above use a stand-in
// resource: a job that has been told to stop and has not returned must still
// find the vault and its upload directory owned.
func TestDaemonKeepsTheVaultOwnedWhileAJobIsStillStopping(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	t.Setenv("DOCBANK_HOME", root)
	layout := home.Layout{Root: root}
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	done := make(chan error, 1)
	ready := make(chan serveReady, 1)
	go func() { done <- serveDaemon(ctx, func(r serveReady) { ready <- r }) }()
	var daemon serveReady
	select {
	case daemon = <-ready:
	case err := <-done:
		require.FailNowf(t, "the daemon returned before it was ready", "%v", err)
	}

	stopping, release := make(chan struct{}), make(chan struct{})
	require.NoError(t, daemon.jobs.Start("synthetic:stopping", func(ctx context.Context) error {
		<-ctx.Done()
		close(stopping)
		<-release
		return ctx.Err()
	}))
	stop()
	select {
	case <-stopping:
	case err := <-done:
		require.FailNowf(t, "the daemon returned under a running job", "%v", err)
	}

	// The job was told to stop and is still running.
	_, _, err = layout.OpenAndLockExclusive()
	require.ErrorIs(t, err, home.ErrVaultLocked, "the vault was released under a running job")
	_, err = home.TryLockProcessingSpool(layout.BlobTmpDir())
	require.ErrorIs(t, err, home.ErrProcessingSpoolLocked, "the upload directory was released under a running job")
	require.Empty(t, done, "the daemon returned under a running job")

	close(release)
	require.NoError(t, <-done)
	dir, lock, err := layout.OpenAndLockExclusive()
	require.NoError(t, err, "the daemon exited without releasing the vault")
	require.NoError(t, lock.Release())
	require.NoError(t, dir.Close())
}
