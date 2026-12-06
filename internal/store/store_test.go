package store

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	docsqlite "go.kenn.io/docbank/sqlite"
)

func newTestStore[T testing.TB](t T) *Store {
	t.Helper()
	s, err := Open(t.Context(), filepath.Join(t.TempDir(), "docbank.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	return s
}

// waitForPoolWaiter yields until a caller queues for one of db's connections
// after waits was read from db.Stats, until done delivers, or until ctx ends.
// database/sql reports a queued caller only through its pool statistics. It
// returns the delivered value and whether done delivered before any caller
// queued.
func waitForPoolWaiter[T any](ctx context.Context, db *sql.DB, waits int64, done <-chan T) (T, bool, error) {
	var zero T
	for db.Stats().WaitCount == waits {
		select {
		case got := <-done:
			return got, true, nil
		case <-ctx.Done():
			return zero, false, ctx.Err()
		default:
		}
		runtime.Gosched()
	}
	return zero, false, nil
}

// poolWaitBudget bounds a stalled waitForPoolWaiter; a passing run never
// reaches it.
const poolWaitBudget = 30 * time.Second

func TestStorageMutationDuringReadSnapshot(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	tx, err := s.db.BeginTx(t.Context(), &sql.TxOptions{ReadOnly: true})
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	var count int
	require.NoError(t, tx.QueryRowContext(t.Context(), `SELECT count(*) FROM nodes`).Scan(&count))
	require.Equal(t, 1, count)

	_, err = s.Mkdir(t.Context(), s.RootID(), "inbox")
	require.NoError(t, err)
	require.NoError(t, tx.QueryRowContext(t.Context(), `SELECT count(*) FROM nodes`).Scan(&count))
	require.Equal(t, 1, count, "the reader retains its original snapshot")
	require.NoError(t, tx.Commit())
	_, err = s.NodeByPath(t.Context(), "/inbox")
	require.NoError(t, err)
}

func TestStorageTransactionPreservesCancellationAfterRollback(t *testing.T) {
	t.Parallel()
	for _, phase := range []string{"callback", "commit"} {
		t.Run(phase, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := newTestStore(t)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				err := s.withStorageTx(ctx, func(tx *sql.Tx) error {
					cancel()
					synctest.Wait()
					var value int
					readErr := tx.QueryRowContext(t.Context(), "SELECT 1").Scan(&value)
					if phase == "callback" {
						return readErr
					}
					return nil
				})
				require.ErrorIs(t, err, context.Canceled)
				require.ErrorIs(t, err, sql.ErrTxDone)
			})
		})
	}
}

func TestReadTransactionPreservesCancellationAfterRollback(t *testing.T) {
	t.Parallel()
	for _, phase := range []string{"callback", "commit"} {
		t.Run(phase, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := newTestStore(t)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				err := s.withReadTx(ctx, func(tx *sql.Tx) error {
					cancel()
					synctest.Wait()
					var value int
					readErr := tx.QueryRowContext(t.Context(), "SELECT 1").Scan(&value)
					if phase == "callback" {
						return readErr
					}
					return nil
				})
				require.ErrorIs(t, err, context.Canceled)
				require.ErrorIs(t, err, sql.ErrTxDone)
			})
		})
	}
	t.Run("preserves unrelated domain error", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s := newTestStore(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			err := s.withReadTx(ctx, func(*sql.Tx) error {
				cancel()
				synctest.Wait()
				return ErrNotDir
			})
			require.ErrorIs(t, err, ErrNotDir)
			require.NotErrorIs(t, err, context.Canceled)
		})
	})
}

func TestOpenRejectsObsoletePreReleaseSchema(t *testing.T) {
	t.Parallel()
	dbPath := filepath.Join(t.TempDir(), "obsolete.db")
	driver := DefaultSQLiteDriver()
	db, err := driver.Open(dbPath, docsqlite.OpenOptions{
		Access: docsqlite.Create, TransactionMode: docsqlite.Immediate,
	})
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `
		CREATE TABLE blobs (
			hash TEXT PRIMARY KEY, size INTEGER NOT NULL, created_at TEXT NOT NULL
		)`)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	_, err = Open(t.Context(), dbPath, driver)
	require.ErrorContains(t, err, "unsupported schema")
}

func TestOpenBootstrapsRoot(t *testing.T) {
	t.Parallel()
	dbPath := filepath.Join(t.TempDir(), "docbank.db")
	s, err := Open(t.Context(), dbPath)
	require.NoError(t, err)
	rootID := s.RootID()
	assert.Positive(t, rootID)
	vaultID := s.VaultID()
	require.NoError(t, validateUUIDv4(vaultID))
	require.NoError(t, s.Close())

	// Reopen: same root, no duplicate.
	s2, err := Open(t.Context(), dbPath)
	require.NoError(t, err)
	defer func() { require.NoError(t, s2.Close()) }()
	assert.Equal(t, rootID, s2.RootID())
	assert.Equal(t, vaultID, s2.VaultID())

	var count int
	require.NoError(t, s2.db.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM nodes WHERE parent_id IS NULL`).Scan(&count))
	assert.Equal(t, 1, count)
}

func TestOpenSchemaFailureLeavesNoTables(t *testing.T) { //nolint:paralleltest // swaps the package-level schemaSQL
	originalSchema := schemaSQL
	t.Cleanup(func() { schemaSQL = originalSchema })
	schemaSQL += "\n\nINSERT INTO missing_schema_table VALUES (1);"

	dbPath := filepath.Join(t.TempDir(), "docbank.db")
	s, err := Open(t.Context(), dbPath)
	if s != nil {
		require.NoError(t, s.Close())
	}
	require.ErrorContains(t, err, "applying schema:")
	require.ErrorContains(t, err, "missing_schema_table")

	db, err := DefaultSQLiteDriver().Open(dbPath, docsqlite.OpenOptions{
		Access: docsqlite.ReadWriteExisting, TransactionMode: docsqlite.Immediate,
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	var tables int
	require.NoError(t, db.QueryRowContext(t.Context(),
		`SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = 'export_sources'`).Scan(&tables))
	require.Zero(t, tables, "a late schema error rolls back earlier groups")
}

func TestOpenConcurrentBootstrap(t *testing.T) { //nolint:paralleltest // owns concurrent opens within the five-second bootstrap budget
	dbPath := filepath.Join(t.TempDir(), "docbank.db")

	const n = 2
	var wg sync.WaitGroup
	stores := make([]*Store, n)
	errs := make([]error, n)
	for i := range n {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			stores[i], errs[i] = Open(t.Context(), dbPath)
		}(i)
	}
	wg.Wait()
	t.Cleanup(func() {
		for i := range n {
			if stores[i] != nil {
				assert.NoError(t, stores[i].Close())
			}
		}
	})

	for i := range n {
		require.NoError(t, errs[i])
		assert.Equal(t, stores[0].VaultID(), stores[i].VaultID())
	}

	var count int
	require.NoError(t, stores[0].db.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM nodes WHERE parent_id IS NULL`).Scan(&count))
	assert.Equal(t, 1, count)
}

type transientReadOnlyDriver struct {
	docsqlite.Driver

	writerOpens atomic.Int32
	failCount   int32
}

func (d *transientReadOnlyDriver) Open(path string, opts docsqlite.OpenOptions) (*sql.DB, error) {
	if opts.TransactionMode == docsqlite.Immediate && d.writerOpens.Add(1) <= d.failCount {
		return d.Driver.Open(path, docsqlite.OpenOptions{Access: docsqlite.ReadOnlyImmutable})
	}
	return d.Driver.Open(path, opts)
}

func TestOpenRetriesTransientReadOnlyWriterOpen(t *testing.T) { //nolint:paralleltest // overrides checkReadOnlyOpenRetryable for sharing-violation coverage
	dbPath := filepath.Join(t.TempDir(), "docbank.db")
	// Pre-create an empty regular file so the simulated read-only open hits
	// SQLITE_READONLY on bootstrap while the underlying file stays writable.
	require.NoError(t, os.WriteFile(dbPath, nil, 0o600))

	drv := &transientReadOnlyDriver{Driver: DefaultSQLiteDriver(), failCount: 1}
	s, err := Open(t.Context(), dbPath, drv)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	assert.Equal(t, int32(2), drv.writerOpens.Load())

	// Simulate a temporary sharing restriction that persists through the first
	// two write-access checks before clearing.
	sharingPath := filepath.Join(t.TempDir(), "sharing.db")
	require.NoError(t, os.WriteFile(sharingPath, nil, 0o600))
	origCheck := checkReadOnlyOpenRetryable
	t.Cleanup(func() { checkReadOnlyOpenRetryable = origCheck })
	var sharingChecks atomic.Int32
	checkReadOnlyOpenRetryable = func(path string) bool {
		if path == sharingPath && sharingChecks.Add(1) <= 2 {
			return true
		}
		return origCheck(path)
	}
	sharingDrv := &transientReadOnlyDriver{Driver: DefaultSQLiteDriver(), failCount: 2}
	sharingStore, err := Open(t.Context(), sharingPath, sharingDrv)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sharingStore.Close()) })
	assert.Equal(t, int32(3), sharingDrv.writerOpens.Load())
	assert.Equal(t, int32(2), sharingChecks.Load())

	if runtime.GOOS == "windows" {
		return
	}
	// A genuinely read-only file must fail immediately without retrying.
	roPath := filepath.Join(t.TempDir(), "readonly.db")
	require.NoError(t, os.WriteFile(roPath, nil, 0o444))
	t.Cleanup(func() { _ = os.Chmod(roPath, 0o600) })

	roDrv := &transientReadOnlyDriver{Driver: DefaultSQLiteDriver(), failCount: 5}
	roStore, err := Open(t.Context(), roPath, roDrv)
	if roStore != nil {
		_ = roStore.Close()
	}
	require.Error(t, err)
	assert.Equal(t, int32(1), roDrv.writerOpens.Load())
}

func TestSchemaForbidsSecondRoot(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	_, err := s.db.ExecContext(t.Context(),
		`INSERT INTO nodes (parent_id, name, kind, created_at, modified_at)
		 VALUES (NULL, 'root2', 'dir', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "UNIQUE")
}
