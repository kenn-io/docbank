package processing_test

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"uuid"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document/bundle"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processing"
	"go.kenn.io/docbank/internal/productionstore"
	"go.kenn.io/docbank/internal/store"
)

func TestReleaseRacesArchiveLease(t *testing.T) {
	t.Parallel()
	checkReleaseRacesArchiveLease(t, sqliteArchiveWorkerFixture)
}

func checkReleaseRacesArchiveLease(t *testing.T, open archiveWorkerFixtureFactory) {
	t.Helper()
	w, s, job, _ := open(t, api.NewOperationGate())
	_, err := w.RunOne(t.Context())
	require.NoError(t, err)
	start := make(chan struct{})
	released := make(chan error, 1)
	go func() {
		<-start
		released <- w.Release(t.Context(), "master", job.ID)
	}()
	close(start)
	file, _, unlease, leaseErr := w.Lease(t.Context(), "master", job.ID)
	releaseErr := <-released
	if errors.Is(leaseErr, corestore.ErrNotFound) {
		require.NoError(t, releaseErr)
	} else {
		require.NoError(t, leaseErr)
		t.Cleanup(unlease)
		require.ErrorIs(t, releaseErr, bundle.ErrRetained)
		_, err := file.Stat()
		require.NoError(t, err, "a winning lease keeps its open archive")
		unlease()
		require.NoError(t, w.Release(t.Context(), "master", job.ID))
	}
	_, err = s.ExportJob(t.Context(), "master", job.ID)
	require.ErrorIs(t, err, corestore.ErrNotFound)
}

func TestReleaseReclaimsCapacityWithoutRemovingLeasedArchives(t *testing.T) {
	t.Parallel()
	w, s, first, driver, dbPath := workerFixture(t, api.NewOperationGate())
	require.ErrorIs(t, w.Release(t.Context(), "master", first.ID), bundle.ErrConflict)
	_, err := w.RunOne(t.Context())
	require.NoError(t, err)
	request := bundle.JobRequest{OperationID: uuid.New().String(), PlanID: first.PlanID, Fingerprint: first.Fingerprint}
	second, err := s.QueueExportJob(t.Context(), "master", request)
	require.NoError(t, err)
	_, err = w.RunOne(t.Context())
	require.NoError(t, err)
	second, err = s.ExportJob(t.Context(), "master", second.ID)
	require.NoError(t, err)
	request.OperationID = uuid.New().String()
	_, err = s.QueueExportJob(t.Context(), "master", request)
	require.ErrorIs(t, err, productionstore.ErrExportJobCapacity)

	_, _, release, err := w.Lease(t.Context(), "master", first.ID)
	require.NoError(t, err)
	t.Cleanup(release)
	require.ErrorIs(t, w.Release(t.Context(), "other", first.ID), corestore.ErrNotFound)
	require.ErrorIs(t, w.Release(t.Context(), "master", first.ID), bundle.ErrRetained)
	archive := filepath.Join(filepath.Dir(dbPath), "export-archives", first.ID+".zip")
	require.FileExists(t, archive)
	release()
	require.NoError(t, w.Release(t.Context(), "master", first.ID))
	require.NoFileExists(t, archive)
	_, err = s.ExportJob(t.Context(), "master", first.ID)
	require.ErrorIs(t, err, corestore.ErrNotFound)
	require.ErrorIs(t, w.Release(t.Context(), "master", first.ID), corestore.ErrNotFound)
	var retainedUntil string
	require.NoError(t, driver.dbs[0].QueryRowContext(t.Context(), `SELECT expires_at FROM export_plans WHERE id=?`, first.PlanID).Scan(&retainedUntil))
	require.Equal(t, second.ExpiresAt, retainedUntil, "the other completed job keeps its retention")

	third, err := s.QueueExportJob(t.Context(), "master", request)
	require.NoError(t, err)
	_, err = w.RunOne(t.Context())
	require.NoError(t, err)
	third, err = s.ExportJob(t.Context(), "master", third.ID)
	require.NoError(t, err)
	require.Equal(t, "completed", third.State, "source bytes must still build another archive")
	plan, err := s.ExportPlan(t.Context(), "master", first.PlanID)
	require.NoError(t, err)
	require.NoError(t, w.Release(t.Context(), "master", second.ID))
	require.NoError(t, w.Release(t.Context(), "master", third.ID))
	require.NoError(t, driver.dbs[0].QueryRowContext(t.Context(), `SELECT expires_at FROM export_plans WHERE id=?`, first.PlanID).Scan(&retainedUntil))
	require.Equal(t, plan.ExpiresAt, retainedUntil, "release restores the original admission deadline")
}

func TestReleaseRetriesAfterArchiveRemovalAndStoreFailure(t *testing.T) {
	t.Parallel()
	w, s, job, driver, dbPath := workerFixture(t, api.NewOperationGate())
	_, err := w.RunOne(t.Context())
	require.NoError(t, err)
	db := driver.dbs[0]
	_, err = db.ExecContext(t.Context(), `CREATE TRIGGER fail_release BEFORE DELETE ON export_jobs BEGIN SELECT RAISE(ABORT, 'synthetic delete failure'); END`)
	require.NoError(t, err)
	require.ErrorContains(t, w.Release(t.Context(), "master", job.ID), "synthetic delete failure")
	require.NoFileExists(t, filepath.Join(filepath.Dir(dbPath), "export-archives", job.ID+".zip"))
	_, err = s.ExportJob(t.Context(), "master", job.ID)
	require.NoError(t, err, "a failed transaction leaves a retryable job")
	_, _, unlease, err := w.Lease(t.Context(), "master", job.ID)
	if unlease != nil {
		t.Cleanup(unlease)
	}
	require.ErrorIs(t, err, bundle.ErrExpired)
	_, err = db.ExecContext(t.Context(), `DROP TRIGGER fail_release`)
	require.NoError(t, err)
	require.NoError(t, w.Release(t.Context(), "master", job.ID))
}

func TestReleaseTerminalAndExpiredJobs(t *testing.T) {
	t.Parallel()
	for _, state := range []string{"canceled", "failed", "expired"} {
		t.Run(state, func(t *testing.T) {
			w, s, job, driver, _ := workerFixture(t, api.NewOperationGate())
			switch state {
			case "canceled":
				require.NoError(t, s.CancelExportJob(t.Context(), "master", job.ID))
			case "failed":
				claim, err := s.ClaimExportJob(t.Context())
				require.NoError(t, err)
				require.NoError(t, s.FinishExportJob(t.Context(), claim, nil, "", "synthetic failure"))
			case "expired":
				_, err := w.RunOne(t.Context())
				require.NoError(t, err)
				job, err = s.ExportJob(t.Context(), "master", job.ID)
				require.NoError(t, err)
				job.ExpiresAt = "2000-01-01T00:00:00.000000000Z"
				raw, err := json.Marshal(job)
				require.NoError(t, err)
				_, err = driver.dbs[0].ExecContext(t.Context(), `UPDATE export_jobs SET expires_at=?,canonical_json=? WHERE id=?`, job.ExpiresAt, raw, job.ID)
				require.NoError(t, err)
			}
			require.NoError(t, w.Release(t.Context(), "master", job.ID))
			_, err := s.ExportJob(t.Context(), "master", job.ID)
			require.ErrorIs(t, err, corestore.ErrNotFound)
		})
	}
}

func TestReleasePreservesJobWhenArchiveRemovalFails(t *testing.T) {
	t.Parallel()
	checkReleasePreservesJobWhenArchiveRemovalFails(t, sqliteArchiveWorkerFixture)
}

func checkReleasePreservesJobWhenArchiveRemovalFails(t *testing.T, open archiveWorkerFixtureFactory) {
	t.Helper()
	w, s, job, root := open(t, api.NewOperationGate())
	require.NoError(t, s.CancelExportJob(t.Context(), "master", job.ID))
	archive := filepath.Join(root, "export-archives", job.ID+".zip")
	require.NoError(t, os.MkdirAll(archive, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(archive, "synthetic-obstruction"), []byte("keep"), 0o600))
	require.Error(t, w.Release(t.Context(), "master", job.ID))
	retained, err := s.ExportJob(t.Context(), "master", job.ID)
	require.NoError(t, err)
	require.Equal(t, "canceled", retained.State)
}

type archiveWorkerFixtureFactory func(*testing.T, processing.RenditionMutationGate) (*processing.ExportWorker, *store.Store, bundle.Job, string)

func sqliteArchiveWorkerFixture(t *testing.T, gate processing.RenditionMutationGate) (*processing.ExportWorker, *store.Store, bundle.Job, string) {
	t.Helper()
	w, s, job, _, path := workerFixture(t, gate)
	return w, s, job, filepath.Dir(path)
}

func TestReleaseBrowserExportsOnStartup(t *testing.T) {
	t.Parallel()
	checkReleaseBrowserExportsOnStartup(t, sqliteArchiveWorkerFixture)
}

func checkReleaseBrowserExportsOnStartup(t *testing.T, open archiveWorkerFixtureFactory) {
	t.Helper()
	gate := api.NewOperationGate()
	var archive string
	var writes int
	stop := errors.New("stop after startup cleanup")
	w, s, cli, root := open(t, mutationFunc(func(ctx context.Context, fn func() error) error {
		if archive != "" {
			if _, err := os.Stat(archive); errors.Is(err, os.ErrNotExist) {
				return stop
			}
			writes++
			if writes > 10 {
				return errors.New("browser archive still present after startup")
			}
		}
		return gate.MutateContext(ctx, fn)
	}))
	ctx := t.Context()
	_, err := w.RunOne(ctx)
	require.NoError(t, err)
	n, err := s.NodeByPath(ctx, "/synthetic.txt")
	require.NoError(t, err)
	job := queueExportJob(t, s, "browser", n)
	_, err = w.RunOne(ctx)
	require.NoError(t, err)
	archive = filepath.Join(root, processing.ExportArchiveDirectory, job.ID+".zip")
	require.FileExists(t, archive)
	require.ErrorIs(t, w.Run(ctx), stop)
	require.NoFileExists(t, archive)
	_, err = s.ExportJob(ctx, "browser", job.ID)
	require.ErrorIs(t, err, corestore.ErrNotFound)
	require.FileExists(t, filepath.Join(root, processing.ExportArchiveDirectory, cli.ID+".zip"))
	_, err = s.ExportJob(ctx, "master", cli.ID)
	require.NoError(t, err)
}

//nolint:paralleltest // captures the process default logger
func TestReleaseBrowserExportsLogsUndeletableArchive(t *testing.T) {
	var logged bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	w, s, _, root := sqliteArchiveWorkerFixture(t, api.NewOperationGate())
	ctx := t.Context()
	n, err := s.NodeByPath(ctx, "/synthetic.txt")
	require.NoError(t, err)
	for _, owner := range []string{"first", "second", "third"} {
		queueExportJob(t, s, owner, n)
	}
	for range 4 {
		_, err = w.RunOne(ctx)
		require.NoError(t, err)
	}
	// Exports that expire at the same instant are released in ID order, so take roles from the list.
	finished, err := s.FinishedBrowserExportJobs(ctx, "")
	require.NoError(t, err)
	require.Len(t, finished, 3)
	leased, blocked, free := finished[0], finished[1], finished[2]
	_, _, unlease, err := w.Lease(ctx, leased.Owner, leased.ID)
	require.NoError(t, err)
	t.Cleanup(unlease)
	archive := func(job productionstore.BrowserExportJob) string {
		return filepath.Join(root, processing.ExportArchiveDirectory, job.ID+".zip")
	}
	require.NoError(t, os.Remove(archive(blocked)))
	require.NoError(t, os.MkdirAll(filepath.Join(archive(blocked), "keep"), 0o700))
	require.FileExists(t, archive(free))
	released, err := w.ReleaseBrowserExports(ctx, "", 1)
	require.NoError(t, err)
	require.Equal(t, 1, released)
	require.Contains(t, logged.String(), blocked.ID)
	require.FileExists(t, archive(leased))
	require.DirExists(t, archive(blocked))
	require.NoFileExists(t, archive(free))
	remaining, err := s.FinishedBrowserExportJobs(ctx, "")
	require.NoError(t, err)
	require.Equal(t, finished[:2], remaining)
}
