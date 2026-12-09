package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kit/backup"

	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/home"
	"go.kenn.io/docbank/internal/jobs"
)

func TestBackupRestoreCoordinatorExcludesRestoreAndDaemon(t *testing.T) { //nolint:paralleltest // locks the per-user target-lock registry that every docbank process shares
	target := filepath.Join(t.TempDir(), "restore-target")
	require.NoError(t, os.MkdirAll(target, 0o700))
	root, err := os.OpenRoot(target)
	require.NoError(t, err)
	t.Cleanup(func() { _ = root.Close() })
	coordinator := newRestoreTargetCoordinator(target, "", "", true)
	lease, err := coordinator.AcquireRestoreTarget(t.Context(), root)
	require.NoError(t, err)

	_, err = (home.Layout{Root: target}).TryLockExclusive()
	require.ErrorIs(t, err, home.ErrVaultLocked,
		"daemon startup must conflict with a restore-held target")
	competingRoot, err := os.OpenRoot(target)
	require.NoError(t, err)
	defer func() { _ = competingRoot.Close() }()
	_, err = coordinator.AcquireRestoreTarget(t.Context(), competingRoot)
	var problem *Error
	require.ErrorAs(t, err, &problem)
	assert.Equal(t, "backup_restore_target_active", problem.Code)

	require.NoError(t, lease.Release())
	retryLock, err := (home.Layout{Root: target}).TryLockExclusive()
	require.NoError(t, err, "restore completion must release target ownership")
	require.NoError(t, retryLock.Release())
	lockInfo, err := os.Stat(filepath.Join(target, "vault.lock"))
	require.NoError(t, err)
	assert.True(t, lockInfo.Mode().IsRegular())
}

func TestRetainedRestoreTargetCoordinatorHoldsThroughInspection(t *testing.T) { //nolint:paralleltest // locks the per-user target-lock registry that every docbank process shares
	target := filepath.Join(t.TempDir(), "restore-target")
	require.NoError(t, os.MkdirAll(target, 0o700))
	root, err := os.OpenRoot(target)
	require.NoError(t, err)
	t.Cleanup(func() { _ = root.Close() })

	coordinator := newRestoreTargetCoordinator(target, "", "", true)
	require.NoError(t, coordinator.Prepare(t.Context()))
	retained := &retainedRestoreTargetCoordinator{
		restoreTargetCoordinator: coordinator,
	}
	kitLease, err := retained.AcquireRestoreTarget(t.Context(), root)
	require.NoError(t, err)
	require.NoError(t, kitLease.Release(), "Kit completes before inventory inspection")

	_, err = (home.Layout{Root: target}).TryLockExclusive()
	require.ErrorIs(t, err, home.ErrVaultLocked,
		"the restored target must remain exclusive while Docbank inspects it")

	require.NoError(t, retained.Release())
	daemonLock, err := (home.Layout{Root: target}).TryLockExclusive()
	require.NoError(t, err, "inspection completion must release target ownership")
	require.NoError(t, daemonLock.Release())
}

func TestBackupRestoreCoordinatorPinsTargetAcrossPathSwap(t *testing.T) { //nolint:paralleltest // locks the per-user target-lock registry that every docbank process shares
	if runtime.GOOS == "windows" {
		t.Skip("Windows prevents renaming the directory while its restore root is open")
	}
	base := t.TempDir()
	target := filepath.Join(base, "target")
	parked := filepath.Join(base, "parked")
	repository := filepath.Join(base, "repository")
	require.NoError(t, os.MkdirAll(target, 0o700))
	require.NoError(t, os.MkdirAll(repository, 0o700))
	root, err := os.OpenRoot(target)
	require.NoError(t, err)
	defer func() { _ = root.Close() }()
	coordinator := newRestoreTargetCoordinator(target, repository, "", true)
	lease, err := coordinator.AcquireRestoreTarget(t.Context(), root)
	require.NoError(t, err)
	defer func() { _ = lease.Release() }()

	require.NoError(t, os.Rename(target, parked))
	if err := os.Symlink(repository, target); err != nil {
		t.Skipf("creating a symlink requires additional platform permission: %v", err)
	}
	require.NoError(t, root.WriteFile("descriptor-write", []byte("pinned"), 0o600))
	content, err := os.ReadFile(filepath.Join(parked, "descriptor-write"))
	require.NoError(t, err)
	assert.Equal(t, "pinned", string(content))
	_, err = os.Stat(filepath.Join(repository, "descriptor-write"))
	require.ErrorIs(t, err, os.ErrNotExist,
		"writes through Kit's borrowed root must not follow the replaced pathname")
}

func TestBackupRestoreCoordinatorRejectsSwapBeforeAcquisition(t *testing.T) { //nolint:paralleltest // locks the per-user target-lock registry that every docbank process shares
	if runtime.GOOS == "windows" {
		t.Skip("Windows prevents renaming the directory while its restore root is open")
	}
	base := t.TempDir()
	target := filepath.Join(base, "target")
	parked := filepath.Join(base, "parked")
	repository := filepath.Join(base, "repository")
	require.NoError(t, os.MkdirAll(target, 0o700))
	require.NoError(t, os.MkdirAll(repository, 0o700))
	root, err := os.OpenRoot(target)
	require.NoError(t, err)
	defer func() { _ = root.Close() }()
	require.NoError(t, os.Rename(target, parked))
	if err := os.Symlink(repository, target); err != nil {
		t.Skipf("creating a symlink requires additional platform permission: %v", err)
	}

	coordinator := newRestoreTargetCoordinator(target, repository, "", true)
	_, err = coordinator.AcquireRestoreTarget(t.Context(), root)
	var problem *Error
	require.ErrorAs(t, err, &problem)
	assert.Equal(t, "validation", problem.Code)
	_, err = os.Stat(filepath.Join(repository, "vault.lock"))
	require.ErrorIs(t, err, os.ErrNotExist,
		"rejected replacement must not receive lock or restore files")
}

func TestBackupRestoreCoordinatorRejectsTargetBelowAnotherActiveVault(t *testing.T) { //nolint:paralleltest // locks the per-user target-lock registry that every docbank process shares
	vault := filepath.Join(t.TempDir(), "other-vault")
	target := filepath.Join(vault, "nested-restore")
	require.NoError(t, os.MkdirAll(target, 0o700))
	daemonLock, err := (home.Layout{Root: vault}).TryLockExclusive()
	require.NoError(t, err)
	defer func() { _ = daemonLock.Release() }()
	root, err := os.OpenRoot(target)
	require.NoError(t, err)
	defer func() { _ = root.Close() }()

	coordinator := newRestoreTargetCoordinator(target, "", "", true)
	_, err = coordinator.AcquireRestoreTarget(t.Context(), root)
	var problem *Error
	require.ErrorAs(t, err, &problem)
	assert.Equal(t, "backup_restore_target_active", problem.Code)
}

func TestBackupRestoreCoordinatorExcludesOverlappingTargets(t *testing.T) { //nolint:paralleltest // locks the per-user target-lock registry that every docbank process shares
	parent := filepath.Join(t.TempDir(), "restore")
	child := filepath.Join(parent, "nested")
	require.NoError(t, os.MkdirAll(child, 0o700))
	parentRoot, err := os.OpenRoot(parent)
	require.NoError(t, err)
	defer func() { _ = parentRoot.Close() }()
	childRoot, err := os.OpenRoot(child)
	require.NoError(t, err)
	defer func() { _ = childRoot.Close() }()
	parentCoordinator := newRestoreTargetCoordinator(parent, "", "", true)
	childCoordinator := newRestoreTargetCoordinator(child, "", "", true)

	parentLease, err := parentCoordinator.AcquireRestoreTarget(t.Context(), parentRoot)
	require.NoError(t, err)
	_, err = childCoordinator.AcquireRestoreTarget(t.Context(), childRoot)
	assertRestoreTargetActive(t, err)
	require.NoError(t, parentLease.Release())

	childLease, err := childCoordinator.AcquireRestoreTarget(t.Context(), childRoot)
	require.NoError(t, err)
	defer func() { _ = childLease.Release() }()
	_, err = parentCoordinator.AcquireRestoreTarget(t.Context(), parentRoot)
	assertRestoreTargetActive(t, err)
}

func TestBackupRestoreCoordinatorRejectsMissingDescendantBeforeCreation(t *testing.T) { //nolint:paralleltest // locks the per-user target-lock registry that every docbank process shares
	parent := filepath.Join(t.TempDir(), "active-restore")
	descendant := filepath.Join(parent, "docbank.db")
	require.NoError(t, os.Mkdir(parent, 0o700))
	parentRoot, err := os.OpenRoot(parent)
	require.NoError(t, err)
	defer func() { _ = parentRoot.Close() }()
	parentCoordinator := newRestoreTargetCoordinator(parent, "", "", true)
	parentLease, err := parentCoordinator.AcquireRestoreTarget(t.Context(), parentRoot)
	require.NoError(t, err)
	defer func() { _ = parentLease.Release() }()

	descendantCoordinator := newRestoreTargetCoordinator(descendant, "", "", true)
	err = descendantCoordinator.Prepare(t.Context())
	assertRestoreTargetActive(t, err)
	_, err = os.Lstat(descendant)
	require.ErrorIs(t, err, os.ErrNotExist,
		"coordination must reject a missing descendant before Kit can create it")
}

func assertRestoreTargetActive(t *testing.T, err error) {
	t.Helper()
	var problem *Error
	require.ErrorAs(t, err, &problem)
	assert.Equal(t, "backup_restore_target_active", problem.Code)
}

// A backup or restore stream that starts after the shutdown began must not do
// any work. context.AfterFunc cancels in a goroutine of its own, which can run
// after the work has finished.
func TestStreamThatStartsAfterShutdownBeganIsCanceledAtOnce(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		shutdown, begin := context.WithCancel(t.Context())
		begin()

		ctx, cancel := streamContext(t.Context(), shutdown)
		defer cancel()

		// No other goroutine has run since streamContext returned.
		require.ErrorIs(t, ctx.Err(), context.Canceled)
	})
}

// A stream that the shutdown canceled says so, and the client runs it again.
// A failure of the work's own must keep its message even while the daemon
// stops, because running the request again would not clear it.
func TestStreamErrorDuringShutdownKeepsAFailureOfItsOwn(t *testing.T) {
	t.Parallel()
	running := t.Context()
	stopping, begin := context.WithCancel(t.Context())
	begin()
	canceled := fmt.Errorf("restoring snapshot: %w", context.Canceled)
	for _, tt := range []struct {
		name     string
		shutdown context.Context
		err      error
		code     string
		detail   string
	}{
		{name: "canceled_by_the_shutdown", shutdown: stopping, err: canceled, code: "unavailable", detail: "the daemon stopped before the request finished; run it again"},
		{name: "canceled_backup_problem", shutdown: stopping, err: backupProblem(canceled), code: "unavailable", detail: "the daemon stopped before the request finished; run it again"},
		{name: "canceled_by_the_client", shutdown: running, err: canceled, code: "backup_failed", detail: "restoring snapshot: context canceled"},
		{name: "failure_during_the_shutdown", shutdown: stopping, err: errors.New("synthetic restore failure"), code: "backup_failed", detail: "synthetic restore failure"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			problem := stoppedOr(tt.shutdown, tt.err, backupProblem(tt.err))
			assert.Equal(t, tt.code, problem.Code)
			assert.Equal(t, tt.detail, problem.Detail)
		})
	}
}

// The store, restore-target and backup mappings each turn an unclassified
// failure into a generic problem. A cancellation must still be recognized
// after any of them, or a stream the shutdown ended reads as a daemon fault.
func TestMappedCancellationIsStillReportedAsAStoppedDaemon(t *testing.T) {
	t.Parallel()
	stopping, begin := context.WithCancel(t.Context())
	begin()
	canceled := fmt.Errorf("importing content: %w", context.Canceled)
	for name, mapped := range map[string]error{
		"store":          FromStoreError(canceled),
		"restore_target": restoreTargetProblem("preparing backup restore target", canceled),
		"backup":         backupProblem(canceled),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			problem := stoppedOr(stopping, mapped, ingestProblem(mapped))
			assert.Equal(t, "unavailable", problem.Code)
		})
	}
}

// failingReleaseCoordinator is a restore target whose release fails.
type failingReleaseCoordinator struct{ restoreTargetCoordinator }

func (failingReleaseCoordinator) Prepare(context.Context) error { return nil }

func (failingReleaseCoordinator) ReleasePreparation() error {
	return errors.New("synthetic release failure")
}

// A restore that the shutdown canceled, and whose target then could not be
// released, has a failure of its own. The client must see it: running the
// restore again would not clear it.
func TestRestoreCanceledByShutdownKeepsItsFailedRelease(t *testing.T) {
	t.Parallel()
	stopping, begin := context.WithCancel(t.Context())
	begin()
	canceledRestore := func(context.Context, *backup.Repo, string, backup.RestoreOptions) (*backup.RestoreResult, error) {
		return nil, fmt.Errorf("restoring snapshot: %w", context.Canceled)
	}

	_, err := restoreBackupSnapshotWith(
		stopping, nil, t.TempDir(), backupRestoreRequest{}, failingReleaseCoordinator{}, nil, canceledRestore, nil)

	problem := stoppedOr(stopping, err, backupProblem(err))
	assert.Equal(t, "backup_failed", problem.Code)
	assert.Equal(t, "restoring snapshot: context canceled; releasing backup restore target coordination: synthetic release failure", problem.Detail)
}

// Startup recovery can register the job of an operation that a request has
// just stored. The request then finds its job running and must not fail.
func TestRequestAcceptsAnOperationJobThatRecoveryStarted(t *testing.T) {
	t.Parallel()
	supervisor := jobs.New(t.Context(), slog.New(slog.DiscardHandler))
	t.Cleanup(func() {
		supervisor.Stop()
		require.NoError(t, supervisor.Shutdown(context.WithoutCancel(t.Context())))
	})
	const operationID = "synthetic-operation"
	runner := blob.PlacementRunner{}
	// Recovery registers the operation's job first. It waits for its context.
	require.NoError(t, supervisor.StartWorker("storage:"+operationID, func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	}))

	assert.True(t, operationJobRuns(runner.Start(supervisor, operationID)), "the request's own job is already running")

	supervisor.Stop()
	require.NoError(t, supervisor.Shutdown(context.WithoutCancel(t.Context())))
	assert.False(t, operationJobRuns(runner.Start(supervisor, operationID)), "a supervisor that stopped runs no job")
}
