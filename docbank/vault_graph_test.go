package docbank

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"runtime"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/lifecycle"
	"go.uber.org/fx"

	"go.kenn.io/docbank/internal/store"
)

func TestVaultCloseNamesAWorkerThatOutlivesItsDeadlineAndKeepsTheVault(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("an unfinished close keeps the vault's files open until the process exits, so the test directory cannot be removed")
	}
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		root := t.TempDir()
		vault, err := New(t.Context(), Config{Root: root})
		require.NoError(t, err)
		release := make(chan struct{})
		vault.startProcessingWorker(t.Context(), "synthetic.stuck", func(context.Context) error {
			// The worker ignores its canceled context.
			<-release
			return nil
		})

		begun := time.Now()
		closeErr := vault.Close()
		require.ErrorIs(t, closeErr, ErrCloseIncomplete)
		require.ErrorIs(t, closeErr, context.DeadlineExceeded)
		require.ErrorContains(t, closeErr, "workers did not stop: synthetic.stuck")
		assert.Equal(t, closeTimeout, time.Since(begun))

		// The worker may still be using the catalog and the root, so neither
		// was released.
		_, err = vault.metadata.BlobStores(t.Context())
		require.NoError(t, err, "the catalog must stay open under a running worker")
		_, err = New(t.Context(), Config{Root: root})
		require.ErrorIs(t, err, ErrVaultLocked)

		close(release)
		require.Equal(t, closeErr, vault.Close(), "a later Close reports the same unfinished close and releases nothing")
		_, err = New(t.Context(), Config{Root: root})
		require.ErrorIs(t, err, ErrVaultLocked)

		// The process would exit here. Close the catalog the unfinished close
		// left open, so its connection goroutines let the bubble end.
		require.NoError(t, vault.metadata.Close())
	})
}

// A host may drop a vault whose Close ran out of time. The garbage collector
// closes files that nothing refers to, and that must not release the vault's
// locks while the worker that outlived the deadline still runs.
func TestVaultDroppedAfterAnUnfinishedCloseKeepsItsLocks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("an unfinished close keeps the vault's files open until the process exits, so the test directory cannot be removed")
	}
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		root := t.TempDir()
		vault, err := New(t.Context(), Config{Root: root})
		require.NoError(t, err)
		release := make(chan struct{})
		vault.startProcessingWorker(t.Context(), "synthetic.stuck", func(context.Context) error {
			// The worker ignores its canceled context.
			<-release
			return nil
		})
		require.ErrorIs(t, vault.Close(), ErrCloseIncomplete)
		catalog := vault.metadata
		vault = nil //nolint:wastedassign // drops the host's last reference to the vault

		for range 20 {
			runtime.GC()
			runtime.Gosched()
			_, err := New(t.Context(), Config{Root: root})
			require.ErrorIs(t, err, ErrVaultLocked, "another owner took the vault while a worker was still running")
		}

		// The process would exit here. Let the worker return and close the
		// catalog the unfinished close left open, so the bubble can end.
		close(release)
		require.NoError(t, catalog.Close())
	})
}

func TestVaultCloseReportsAWorkerPanicWithItsStack(t *testing.T) {
	t.Parallel()
	vault, err := New(t.Context(), Config{Root: t.TempDir()})
	require.NoError(t, err)
	panicked := make(chan struct{})
	vault.startProcessingWorker(t.Context(), "synthetic.panicking", func(context.Context) error {
		defer close(panicked)
		panic("synthetic worker panic")
	})
	<-panicked
	err = vault.Close()
	require.ErrorContains(t, err, "panic: synthetic worker panic")
	require.ErrorContains(t, err, "TestVaultCloseReportsAWorkerPanicWithItsStack", "the stack must name where the worker panicked")
}

// A change in progress can hold Close past its deadline. The workers must
// still be told to stop, or they would run for the rest of the process.
func TestVaultCloseStopsTheWorkersWhenAChangeOutlivesItsDeadline(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("an unfinished close keeps the vault's files open until the process exits, so the test directory cannot be removed")
	}
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		vault, err := New(t.Context(), Config{Root: t.TempDir()})
		require.NoError(t, err)
		// A change that never finishes.
		require.NoError(t, vault.mutation.Lock(t.Context()))
		t.Cleanup(vault.mutation.Unlock)

		closeErr := vault.Close()
		require.ErrorIs(t, closeErr, context.DeadlineExceeded)
		require.ErrorIs(t, closeErr, ErrCloseIncomplete)
		require.ErrorContains(t, closeErr, "told the workers to stop, but a change in progress did not finish")

		synctest.Wait()
		for _, worker := range vault.workers.Snapshot() {
			assert.NotEqual(t, lifecycle.WorkerRunning, worker.State, "worker %s is still running", worker.Name)
		}

		// The process would exit here. Close the catalog the unfinished close
		// left open, so its connection goroutines let the bubble end.
		require.NoError(t, vault.metadata.Close())
	})
}

// lockedLog is a log destination that a test reads while workers write to it.
type lockedLog struct {
	mu   sync.Mutex
	text bytes.Buffer
}

func (l *lockedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	// A bytes.Buffer write does not fail.
	_, _ = l.text.Write(p)
	return len(p), nil
}

func (l *lockedLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.String()
}

// A host may keep a vault open for a long time, so a worker failure is logged
// when it happens. Close reports it too, but that can be much later.
//
//nolint:paralleltest // replaces the process-wide default logger
func TestVaultLogsAWorkerFailureWhileItIsOpen(t *testing.T) {
	for _, tt := range []struct {
		name string
		run  func(context.Context) error
		// logged is what the log must say about the failure.
		logged []string
		closed string
	}{
		{
			name:   "synthetic.failing",
			run:    func(context.Context) error { return assert.AnError },
			logged: []string{assert.AnError.Error()},
			closed: assert.AnError.Error(),
		},
		{
			name: "synthetic.panicking",
			run:  func(context.Context) error { panic("synthetic worker panic") },
			// The stack names where the worker panicked.
			logged: []string{"synthetic worker panic", "TestVaultLogsAWorkerFailureWhileItIsOpen"},
			closed: "panic: synthetic worker panic",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var logged lockedLog
			previous := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
			t.Cleanup(func() { slog.SetDefault(previous) })
			vault, err := New(t.Context(), Config{Root: t.TempDir()})
			require.NoError(t, err)
			vault.startProcessingWorker(t.Context(), tt.name, tt.run)

			// The worker group signals a failure once it has logged it.
			<-vault.workers.Failure()
			text := logged.String()
			assert.Contains(t, text, tt.name)
			for _, want := range tt.logged {
				assert.Contains(t, text, want)
			}
			require.ErrorContains(t, vault.Close(), tt.closed)
		})
	}
}

// Every release step can finish after the deadline has passed, because a step
// that is running is waited for. The vault is released then, and a host must
// not be told to restart.
func TestVaultCloseThatFinishesPastItsDeadlineIsNotIncomplete(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		root, err := os.OpenRoot(t.TempDir())
		require.NoError(t, err)
		app, err := lifecycle.New(t.Context(), nil, fx.Invoke(func(lc fx.Lifecycle) {
			// Stop hooks run newest first: the worker's failure is reported,
			// then the last release step outlasts the deadline and finishes.
			lc.Append(fx.StopHook(func() error {
				time.Sleep(closeTimeout + time.Second)
				return root.Close()
			}))
			lc.Append(fx.StopHook(func() error { return assert.AnError }))
		}))
		require.NoError(t, err)
		require.NoError(t, app.Start(t.Context()))
		vault := &Vault{app: app, root: root, lifecycle: store.NewWaitRWMutex()}

		closeErr := vault.Close()

		require.ErrorIs(t, closeErr, assert.AnError)
		require.NotErrorIs(t, closeErr, ErrCloseIncomplete)
	})
}

func TestVaultCloseReportsAWorkerFailure(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	vault, err := New(t.Context(), Config{Root: root})
	require.NoError(t, err)
	failed := make(chan struct{})
	vault.startProcessingWorker(t.Context(), "synthetic.failing", func(context.Context) error {
		defer close(failed)
		return assert.AnError
	})
	<-failed
	closeErr := vault.Close()
	require.ErrorIs(t, closeErr, assert.AnError)
	require.ErrorContains(t, closeErr, "worker synthetic.failing: ")

	// The failure is reported, and the vault is still released.
	require.NotErrorIs(t, closeErr, ErrCloseIncomplete)
	reopened, err := New(t.Context(), Config{Root: root})
	require.NoError(t, err)
	require.NoError(t, reopened.Close())
}
