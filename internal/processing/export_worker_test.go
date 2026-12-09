package processing_test

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"
	"uuid"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document/bundle"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/filepublish"
	"go.kenn.io/docbank/internal/processing"
	"go.kenn.io/docbank/internal/store"
	docsqlite "go.kenn.io/docbank/sqlite"
)

type contentionDriver struct {
	docsqlite.Driver

	dbs []*sql.DB
}

func (d *contentionDriver) Open(path string, options docsqlite.OpenOptions) (*sql.DB, error) {
	// A held SQLite lock fails a statement at once, so contention reaches
	// the worker's retry loop without SQLite sleeping on the wall clock.
	options.BusyTimeout = docsqlite.NoBusyWait
	db, err := d.Driver.Open(path, options)
	if err == nil {
		d.dbs = append(d.dbs, db)
	}
	return db, err
}

type mutationFunc func(context.Context, func() error) error

func (f mutationFunc) MutateContext(ctx context.Context, fn func() error) error {
	return f(ctx, fn)
}

func workerFixture(t *testing.T, gate processing.RenditionMutationGate) (*processing.ExportWorker, *store.Store, bundle.Job, *contentionDriver, string) {
	t.Helper()
	root := t.TempDir()
	driver := &contentionDriver{Driver: store.DefaultSQLiteDriver()}
	path := filepath.Join(root, "vault.db")
	catalog, err := store.Open(t.Context(), path, driver)
	require.NoError(t, err)
	worker, job := workerFixtureWithStore(t, gate, catalog, root, "master")
	return worker, catalog, job, driver, path
}

// workerFixtureWithStore queues one export that owner asked for.
func workerFixtureWithStore(t *testing.T, gate processing.RenditionMutationGate, catalog *store.Store, root, owner string) (*processing.ExportWorker, bundle.Job) {
	t.Helper()
	t.Cleanup(func() { require.NoError(t, catalog.Close()) })
	blobs, err := blob.New(store.NewPackCatalog(catalog), filepath.Join(root, "blobs"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, blobs.Close()) })
	hash, size, err := blobs.WriteContext(t.Context(), bytes.NewBufferString("synthetic original\n"))
	require.NoError(t, err)
	node, err := catalog.CreateFile(t.Context(), catalog.RootID(), "synthetic.txt", hash, size, "text/plain")
	require.NoError(t, err)
	source, err := catalog.CreateExportSource(t.Context(), owner, bundle.SourceRequest{OperationID: uuid.New().String(), Kind: "explicit", Members: []bundle.Member{{NodeID: node.ID, VersionID: node.CurrentVersionID, SHA256: hash, Size: size}}}, nil)
	require.NoError(t, err)
	plan, err := catalog.CreateExportPlan(t.Context(), owner, bundle.PlanRequest{OperationID: uuid.New().String(), SourceID: source.ID, MemberHash: source.MemberHash, Roles: []bundle.RolePolicy{{Role: "original"}}})
	require.NoError(t, err)
	job, err := catalog.QueueExportJob(t.Context(), owner, bundle.JobRequest{OperationID: uuid.New().String(), PlanID: plan.ID, Fingerprint: plan.Fingerprint})
	require.NoError(t, err)
	worker, err := processing.NewExportWorker(catalog, blobs, root, gate)
	require.NoError(t, err)
	return worker, job
}

func TestWorkerStartupRemovesOnlyAbandonedPhotoStages(t *testing.T) {
	t.Parallel()
	for _, state := range []string{"abandoned", "live"} {
		t.Run(state, func(t *testing.T) {
			now := time.Now()
			synctest.Test(t, func(t *testing.T) {
				// Export deadlines are wall-clock timestamps; start the fake clock at now.
				time.Sleep(time.Until(now))
				started := make(chan struct{})
				gate := api.NewOperationGate()
				calls := 0
				worker, catalog, job, _, path := workerFixture(t, mutationFunc(func(ctx context.Context, fn func() error) error {
					calls++
					if calls == 1 {
						close(started)
					}
					return gate.MutateContext(ctx, fn)
				}))
				dir := filepath.Join(filepath.Dir(path), processing.ExportArchiveDirectory)
				stagePath := filepath.Join(dir, ".export-photo-abandoned")
				var stage *filepublish.Stage
				var release func()
				if state == "live" {
					var err error
					release, err = catalog.AcquirePhotoExportPreparation(t.Context())
					require.NoError(t, err)
					defer func() {
						if release != nil {
							release()
						}
					}()
					stage, err = filepublish.CreateStage(dir, ".export-photo-")
					require.NoError(t, err)
					defer func() { require.NoError(t, stage.Cleanup()) }()
					stagePath = filepath.Dir(stage.Path())
				} else {
					require.NoError(t, os.Mkdir(stagePath, 0700))
					require.NoError(t, os.WriteFile(filepath.Join(stagePath, "payload.tmp"), []byte("synthetic render"), 0600))
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				done := make(chan error, 1)
				go func() { done <- worker.Run(ctx) }()
				<-started
				if stage != nil {
					// The worker now waits for the held preparation slot before cleanup.
					synctest.Wait()
					select {
					case err := <-done:
						t.Fatalf("worker stopped during live preparation: %v", err)
					default:
					}
					_, err := os.Stat(stage.Path())
					require.NoError(t, err)
					require.NoError(t, stage.Cleanup())
					release()
					release = nil
				}
				// Give the worker time to finish the job and go idle.
				time.Sleep(time.Minute)
				_, err := os.Stat(stagePath)
				require.ErrorIs(t, err, os.ErrNotExist)
				stored, err := catalog.ExportJob(ctx, "master", job.ID)
				require.NoError(t, err)
				require.Equal(t, "completed", stored.State)
				cancel()
				require.ErrorIs(t, <-done, context.Canceled)
			})
		})
	}
}

// The daemon cancels the exports of ended browser sessions before it takes a
// request. The worker starts later, so a session's export that it finds queued
// belongs to a session that is still open.
func TestWorkerStartupKeepsABrowserSessionsQueuedExport(t *testing.T) {
	t.Parallel()
	now := time.Now()
	synctest.Test(t, func(t *testing.T) {
		// Export deadlines are wall-clock timestamps; start the fake clock at now.
		time.Sleep(time.Until(now))
		root := t.TempDir()
		catalog, err := store.Open(t.Context(), filepath.Join(root, "vault.db"))
		require.NoError(t, err)
		worker, job := workerFixtureWithStore(t, api.NewOperationGate(), catalog, root, "browser-session")
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- worker.Run(ctx) }()
		// Give the worker time to finish the job and go idle.
		time.Sleep(time.Minute)
		stored, err := catalog.ExportJob(ctx, "browser-session", job.ID)
		require.NoError(t, err)
		require.Equal(t, "completed", stored.State)
		cancel()
		require.ErrorIs(t, <-done, context.Canceled)
	})
}

func TestWorkerRetriesCatalogContention(t *testing.T) {
	t.Parallel()
	for _, phase := range []string{"startup", "cleanup", "claim", "progress", "finish"} {
		t.Run(phase, func(t *testing.T) {
			now := time.Now()
			synctest.Test(t, func(t *testing.T) {
				// Export deadlines are wall-clock timestamps; start the fake clock at now.
				time.Sleep(time.Until(now))
				gate := api.NewOperationGate()
				var locker *sql.DB
				var catalog *store.Store
				type lockResult struct {
					tx  *sql.Tx
					err error
				}
				locked := make(chan lockResult, 1)
				calls := 0
				worker, catalog, job, driver, path := workerFixture(t, mutationFunc(func(ctx context.Context, fn func() error) error {
					calls++
					// RunOne claims, opens the source, advances progress, then publishes.
					target := map[string]int{"startup": 1, "cleanup": 1, "claim": 1, "progress": 3, "finish": 4}[phase]
					if calls == target {
						tx, err := locker.BeginTx(ctx, nil)
						if err != nil {
							return err
						}
						locked <- lockResult{tx, catalog.RequeueExportJobs(ctx)}
					}
					return gate.MutateContext(ctx, fn)
				}))
				var err error
				locker, err = driver.Driver.Open(path, docsqlite.OpenOptions{Access: docsqlite.ReadWriteExisting, TransactionMode: docsqlite.Immediate})
				require.NoError(t, err)
				defer func() { require.NoError(t, locker.Close()) }()
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				done := make(chan error, 1)
				go func() {
					switch phase {
					case "startup":
						done <- worker.Run(ctx)
					case "cleanup":
						done <- worker.Cleanup(ctx)
					default:
						_, err := worker.RunOne(ctx)
						done <- err
					}
				}()
				var tx *sql.Tx
				select {
				case result := <-locked:
					tx = result.tx
					err = result.err
				case err := <-done:
					t.Fatalf("worker stopped before contention: %v", err)
				}
				defer func() { _ = tx.Rollback() }()
				// The real competing transaction makes the catalog report contention.
				require.True(t, catalog.RenditionJobErrorRetryable(err), "expected SQLite contention, got %v", err)
				// Let the worker meet the held lock on several retries.
				time.Sleep(time.Second)
				select {
				case err := <-done:
					t.Fatalf("worker stopped during temporary contention: %v", err)
				default:
				}
				require.NoError(t, tx.Rollback())
				if phase == "startup" {
					// Give the worker time to finish the job and go idle.
					time.Sleep(time.Minute)
					stored, err := catalog.ExportJob(ctx, "master", job.ID)
					require.NoError(t, err)
					require.Equal(t, "completed", stored.State)
					cancel()
					require.ErrorIs(t, <-done, context.Canceled)
				} else {
					require.NoError(t, <-done)
				}
				if phase == "cleanup" {
					return
				}
				file, receipt, release, err := worker.Lease(t.Context(), "master", job.ID)
				require.NoError(t, err)
				defer release()
				verified, err := bundle.Verify(t.Context(), file, receipt.Size, job.Fingerprint)
				require.NoError(t, err)
				require.Equal(t, receipt, verified)
			})
		})
	}
}

func TestWorkerDoesNotFenceClaimOnTemporaryReadContention(t *testing.T) {
	t.Parallel()
	now := time.Now()
	synctest.Test(t, func(t *testing.T) {
		// Export deadlines are wall-clock timestamps; start the fake clock at now.
		time.Sleep(time.Until(now))
		opening, resume := make(chan struct{}), make(chan struct{})
		gate := api.NewOperationGate()
		calls := 0
		worker, catalog, job, driver, path := workerFixture(t, mutationFunc(func(ctx context.Context, fn func() error) error {
			calls++
			if calls == 2 {
				close(opening)
				select {
				case <-resume:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			return gate.MutateContext(ctx, fn)
		}))
		// Only the external locker should cause contention in this fixture.
		// Let the other SQLite connection take an exclusive lock while no query runs.
		for _, db := range driver.dbs {
			db.SetMaxOpenConns(1)
			db.SetMaxIdleConns(0)
		}
		locker, err := driver.Driver.Open(path, docsqlite.OpenOptions{Access: docsqlite.ReadWriteExisting, TransactionMode: docsqlite.Immediate})
		require.NoError(t, err)
		defer func() { require.NoError(t, locker.Close()) }()
		locker.SetMaxOpenConns(1)
		_, err = locker.ExecContext(t.Context(), "PRAGMA locking_mode=EXCLUSIVE")
		require.NoError(t, err)
		ctx := t.Context()
		done := make(chan error, 1)
		go func() { _, err := worker.RunOne(ctx); done <- err }()
		select {
		case <-opening:
		case err := <-done:
			t.Fatalf("worker stopped before opening its source: %v", err)
		}
		tx, err := locker.BeginTx(ctx, nil)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback() }()
		err = catalog.CheckExportClaim(ctx, store.ExportClaim{})
		require.True(t, catalog.RenditionJobErrorRetryable(err), "expected read contention, got %v", err)
		// Let several claim polls meet the read lock.
		time.Sleep(time.Second)
		// Keep resumed reads from racing the last connection's WAL teardown.
		for _, db := range driver.dbs {
			db.SetMaxIdleConns(2)
		}
		require.NoError(t, tx.Rollback())
		require.NoError(t, locker.Close())
		close(resume)
		require.NoError(t, <-done)
		stored, err := catalog.ExportJob(ctx, "master", job.ID)
		require.NoError(t, err)
		require.Equal(t, "completed", stored.State)
	})
}

func TestWorkerStopsOnPermanentCatalogError(t *testing.T) {
	t.Parallel()
	want := errors.New("permanent catalog failure")
	calls := 0
	worker, catalog, job, _, _ := workerFixture(t, mutationFunc(func(context.Context, func() error) error {
		calls++
		return want
	}))
	_, err := worker.RunOne(t.Context())
	require.ErrorIs(t, err, want)
	require.Equal(t, 1, calls)
	stored, err := catalog.ExportJob(t.Context(), "master", job.ID)
	require.NoError(t, err)
	require.Equal(t, "queued", stored.State)
}
