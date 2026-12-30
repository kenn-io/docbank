package corestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cenkalti/backoff/v7"
	"go.kenn.io/docbank/internal/recordtime"
	"go.kenn.io/docbank/internal/store/pgschema"
	docsqlite "go.kenn.io/docbank/sqlite"
)

// WorkSignal: Keep one pending hint even when a commit races the worker's last poll.
type WorkSignal struct {
	once sync.Once
	ch   atomic.Pointer[chan struct{}]
}

func (w *WorkSignal) Channel() chan struct{} {
	w.once.Do(func() { w.ch.Store(new(make(chan struct{}, 1))) })
	return *w.ch.Load()
}

func (w *WorkSignal) subscriber() chan struct{} {
	if ch := w.ch.Load(); ch != nil {
		return *ch
	}
	return nil
}

func (w *WorkSignal) Notify() {
	select {
	case w.subscriber() <- struct{}{}:
	default:
	}
}

// PDFAdded wakes the automatic text scan after a PDF version commits.
func (s *Core) PDFAdded() <-chan struct{} { return s.pdfAdded.Channel() }

// ScannedPDFAdded wakes the OCR scan independently of embedded text extraction.
func (s *Core) ScannedPDFAdded() <-chan struct{} { return s.scannedPDFAdded.Channel() }

// TextAdded wakes the text extractor after a text version commits.
func (s *Core) TextAdded() <-chan struct{} { return s.textAdded.Channel() }

func (s *Core) notifyPDFReaders() {
	s.pdfAdded.Notify()
	s.scannedPDFAdded.Notify()
}

type WriteTxFlags struct {
	PDF  bool
	Text bool
}

// RenditionQueued wakes one worker to drain ready jobs.
func (s *Core) RenditionQueued() <-chan struct{} { return s.RenditionQueue.Channel() }

const PhotoSuggestionsStorageSchemaVersion = 43

const PhotoFaceDetectionStorageSchemaVersion = 43

// PhotoSettingsOverridesStorageSchemaVersion adds the backup schedule and hidden lifetime columns.
const PhotoSettingsOverridesStorageSchemaVersion = 43

const PhotoFacesStorageSchemaVersion = 35

const PhotoFaceDecisionsStorageSchemaVersion = 36

const PhotoSavedQueryRunsStorageSchemaVersion = 38

// DefaultSQLiteDriver returns the build's standalone-compatible adapter: CGO
// builds use mattn/go-sqlite3 and no-CGO builds use modernc.org/sqlite.
func DefaultSQLiteDriver() docsqlite.Driver { return defaultSQLiteDriver() }

// RootID returns the id of the tree root.
func (s *Core) RootID() int64 { return s.Root }

// VaultID returns the stable logical identity preserved by metadata export,
// backup, and restore. Moving or restoring a vault does not change it.
func (s *Core) VaultID() string { return s.Vault }

// PrimaryBlobStoreID returns the stable catalog identity of the built-in
// filesystem store.
func (s *Core) PrimaryBlobStoreID() string { return s.PrimaryStoreID }

// SQLiteDriver returns the exact adapter used by this store. Backup snapshots
// and embedded lifecycle helpers reuse it for every auxiliary connection.
func (s *Core) SQLiteDriver() docsqlite.Driver { return s.Driver }

// Checkpoint truncates the WAL after all application writes have completed.
// Portable restore uses it before closing a freshly imported database so the
// main file is self-contained and no sidecar is required for publication.
func (s *Core) Checkpoint(ctx context.Context) error {
	var busy, logFrames, checkpointed int64
	if err := s.DB.QueryRowContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`).Scan(
		&busy, &logFrames, &checkpointed); err != nil {
		return fmt.Errorf("checkpointing database: %w", err)
	}
	if busy != 0 || logFrames != 0 {
		return fmt.Errorf(
			"checkpointing database: WAL remains busy=%d log=%d checkpointed=%d",
			busy, logFrames, checkpointed)
	}
	return nil
}

var ErrBeginTx = errors.New("beginning transaction")

var ErrCommitTx = errors.New("committing transaction")

// WriteRevision changes after committed storage writes. All users of this Store
// and its writer observe the same revision. A reopened Store starts unsettled.
func (s *Core) WriteRevision() uint64 { return s.writeRevision.Load() }

func PreserveCanceledDBError(ctx context.Context, err error) error {
	return pgschema.PreserveCanceledDBError(ctx, err)
}

// WithReadTx runs a consistent snapshot without reserving the writer.
func (s *Core) WithReadTx(ctx context.Context, fn func(*sql.Tx) error) (retErr error) {
	defer func() {
		retErr = PreserveCanceledDBError(ctx, retErr)
	}()
	conn, err := s.DB.Conn(ctx)
	if err != nil {
		return fmt.Errorf("beginning read transaction: %w", err)
	}
	defer func() {
		if closeErr := conn.Close(); closeErr != nil && !errors.Is(closeErr, sql.ErrConnDone) {
			retErr = errors.Join(retErr, closeErr)
		}
	}()
	opts := &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead}
	var tx *sql.Tx
	if s.PostgresSchema != "" {
		// Let cancellation reach BEGIN's network I/O, then detach it so we own
		// rollback completion before returning the connection to the pool.
		beginCtx, cancelBegin := context.WithCancel(context.WithoutCancel(ctx))
		defer cancelBegin()
		beginCancelled := make(chan struct{})
		stopBeginCancel := context.AfterFunc(ctx, func() {
			cancelBegin()
			close(beginCancelled)
		})
		tx, err = conn.BeginTx(beginCtx, opts)
		if !stopBeginCancel() {
			<-beginCancelled
		}
	} else {
		// SQLite BEGIN DEFERRED takes no lock and performs no network I/O.
		// Detaching BeginTx's context keeps database/sql's Tx.awaitDone from
		// rolling back and closing a SQLite connection after withReadTx returns.
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("beginning read transaction: %w", err)
		}
		tx, err = conn.BeginTx(context.WithoutCancel(ctx), opts)
	}
	if err != nil {
		return fmt.Errorf("beginning read transaction: %w", err)
	}
	rollbackDone := make(chan struct{})
	var rollbackErr error
	stopRollback := context.AfterFunc(ctx, func() {
		rollbackErr = tx.Rollback()
		close(rollbackDone)
	})
	defer func() {
		if !stopRollback() {
			<-rollbackDone
			if rollbackErr != nil && !errors.Is(rollbackErr, sql.ErrTxDone) {
				retErr = errors.Join(retErr, rollbackErr)
			}
		}
		if err := tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
			retErr = errors.Join(retErr, err)
		}
	}()
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return fmt.Errorf("committing read transaction: %w", errors.Join(err, ctxErr))
		}
		return fmt.Errorf("committing read transaction: %w", err)
	}
	return nil
}

// WithStorageTx is the transaction primitive for bootstrap, import, audit
// recording, and physical storage maintenance. User-visible metadata mutations
// use withLogicalTx so audited vaults fail closed unless that mutation has an
// explicit audit implementation in Go.
func (s *Core) WithStorageTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	return s.storageTx(ctx, true, true, fn)
}

// IsStorageWriterTx reports whether q is an active *sql.Tx created by
// storageTx (which already holds the store's single-writer lock: s.writeDB on
// SQLite or pg_advisory_xact_lock on PostgreSQL). Helpers inside such a
// transaction must not open a nested storageTx/withBookkeepingTx.
func (s *Core) IsStorageWriterTx(q MetadataQuerier) bool {
	tx, ok := q.(*sql.Tx)
	if !ok || tx == nil {
		return false
	}
	_, held := s.ActiveWriteTxs.Load(tx)
	return held
}

// WithBookkeepingTx keeps vector-index reader leases and maintenance
// bookkeeping from waking embedding discovery or photo event subscribers.
func (s *Core) WithBookkeepingTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	return s.storageTx(ctx, false, false, fn)
}

// WithSerializedReadTx runs a read-only check serialized with storage writers
// without bumping writeRevision or emitting Photos invalidations.
func (s *Core) WithSerializedReadTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	return s.storageTx(ctx, false, false, fn)
}

func (s *Core) storageTx(ctx context.Context, counts, notifyPhotos bool, fn func(tx *sql.Tx) error) (retErr error) {
	defer func() {
		// Cancellation may roll back or drop a driver connection before the
		// callback or Commit observes it. Preserve cancellation alongside
		// transaction and connection errors without masking unrelated failures.
		retErr = pgschema.PreserveCanceledDBError(ctx, retErr)
	}()
	conn, err := s.WriteDB.Conn(ctx)
	if err != nil {
		return fmt.Errorf("acquiring transaction connection: %w", err)
	}
	defer func() { retErr = errors.Join(retErr, conn.Close()) }()
	// Let cancellation reach BEGIN's network I/O, then detach it so we can
	// handle cancellation and rollback errors during the mutation.
	beginCtx, cancelBegin := context.WithCancel(context.WithoutCancel(ctx))
	defer cancelBegin()
	beginCancelled := make(chan struct{})
	stopBeginCancel := context.AfterFunc(ctx, func() {
		cancelBegin()
		close(beginCancelled)
	})
	var opts *sql.TxOptions
	if s.PostgresSchema != "" {
		// A waiting writer must read the preceding commit, not a snapshot
		// taken by the lock statement before that commit.
		opts = &sql.TxOptions{Isolation: sql.LevelReadCommitted}
	}
	// Cancellation racing a successful BEGIN may let database/sql roll back
	// first. Our Rollback then returns ErrTxDone without the driver's rollback
	// error; the deferred Conn.Close still waits for that rollback to finish.
	tx, err := conn.BeginTx(beginCtx, opts)
	if !stopBeginCancel() {
		<-beginCancelled
	}
	if err != nil {
		return fmt.Errorf("%w: %w", ErrBeginTx, err)
	}
	// Deferred before rollback so lexical collection finishes only after tx
	// commits or rolls back.
	defer s.finishLexicalCollection(tx)
	rollbackDone := make(chan struct{})
	var rollbackErr error
	stopRollback := context.AfterFunc(ctx, func() {
		rollbackErr = tx.Rollback()
		close(rollbackDone)
	})
	defer func() {
		if !stopRollback() {
			<-rollbackDone
			if rollbackErr != nil && !errors.Is(rollbackErr, sql.ErrTxDone) {
				retErr = errors.Join(retErr, rollbackErr)
			}
		}
		if err := tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
			retErr = errors.Join(retErr, err)
		}
	}()
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.PostgresSchema != "" {
		// Match SQLite's single-writer admission across PostgreSQL connections.
		// Locks are database-local; unrelated vault schemas have separate keys.
		if _, err := tx.ExecContext(ctx, `SELECT pg_catalog.pg_advisory_xact_lock(
			pg_catalog.hashtextextended('docbank:storage:' || $1, 0))`, s.PostgresSchema); err != nil {
			return fmt.Errorf("acquiring storage writer: %w", err)
		}
	}
	// SQLite's temporary triggers narrow search cache and event invalidation to
	// tables Photos reads. Fall back to broad invalidation if capture fails.
	capture, dropped := (counts && s.hasPhotoSearchEntries() || notifyPhotos && s.hasPhotoSubscribers()) && s.PostgresSchema == "", false
	if capture {
		if capture, err = s.PhotoEvents.beginPhotoCapture(ctx, tx); err != nil {
			return err
		}
	} else if notifyPhotos && s.PhotoEvents.installed.Load() {
		dropped = s.PhotoEvents.dropPhotoCapture(ctx, tx)
	}
	var before int64
	if counts && s.PostgresSchema == "" {
		if err := tx.QueryRowContext(ctx, `SELECT total_changes()`).Scan(&before); err != nil {
			return err
		}
	}
	flags := &WriteTxFlags{}
	s.ActiveWriteTxs.Store(tx, flags)
	defer s.ActiveWriteTxs.Delete(tx)
	if err := fn(tx); err != nil {
		if rbErr := tx.Rollback(); rbErr != nil {
			return fmt.Errorf("%w (rollback also failed: %w)", err, rbErr)
		}
		return err
	}
	if err := ctx.Err(); err != nil {
		return errors.Join(err, tx.Rollback())
	}
	wrote := false
	if counts {
		if s.PostgresSchema == "" {
			var after int64
			if err := tx.QueryRowContext(ctx, `SELECT total_changes()`).Scan(&after); err != nil {
				return err
			}
			wrote = after != before
		} else if err := tx.QueryRowContext(ctx, `SELECT pg_catalog.pg_current_xact_id_if_assigned() IS NOT NULL`).Scan(&wrote); err != nil {
			return err
		}
	}
	// Without capture, assume the write changed both.
	viewChanged, searchChanged := true, true
	if capture {
		viewChanged, searchChanged = photoChanged(ctx, tx)
	}
	searchChanged = searchChanged && wrote
	if searchChanged {
		// Readers bracket their SQLite snapshot with this stamp, so a commit
		// cannot appear in the snapshot under the previous revision. Other
		// commits stay out of it: a busy background job would always be in flight.
		s.PhotoSearchCommits.Add(1)
		s.PhotoSearchRevision.Add(1)
	}
	if wrote && s.PhotoSearchTest != nil && s.PhotoSearchTest.BeforeCommitHook != nil {
		s.PhotoSearchTest.BeforeCommitHook()
	}
	commitErr := tx.Commit()
	if wrote {
		s.writeRevision.Add(1)
	}
	if searchChanged {
		s.PhotoSearchRevision.Add(1)
		s.PhotoSearchCommits.Add(-1)
	}
	if commitErr != nil {
		return fmt.Errorf("%w: %w", ErrCommitTx, commitErr)
	}
	if flags.PDF {
		s.notifyPDFReaders()
	}
	if flags.Text {
		s.textAdded.Notify()
	}
	if dropped {
		s.PhotoEvents.installed.Store(false)
	}
	if notifyPhotos && viewChanged && (capture || s.hasPhotoSubscribers()) {
		s.publishPhotoChange()
	}
	return nil
}

func (s *Core) WithStorageTxRetryBegin(ctx context.Context, fn func(tx *sql.Tx) error) error {
	if s.PostgresSchema != "" {
		return s.WithStorageTx(ctx, fn)
	}
	_, err := backoff.Retry(ctx, func() (struct{}, error) {
		err := s.WithStorageTx(ctx, fn)
		if err != nil && (!errors.Is(err, ErrBeginTx) || !s.Driver.IsBusy(err)) {
			return struct{}{}, backoff.Permanent(err)
		}
		return struct{}{}, err
	}, backoff.WithBackOff(backoff.NewConstantBackOff(10*time.Millisecond)), backoff.WithMaxTries(0), backoff.WithMaxElapsedTime(0))
	if err != nil {
		lastErr := backoff.AsRetryError(err).LastErr
		if ctxErr := ctx.Err(); ctxErr != nil {
			return errors.Join(ctxErr, lastErr)
		}
		return lastErr
	}
	return nil
}

// WithLogicalTx runs an ordinary metadata mutation. Once audit authority
// exists, every logical mutation must use a dedicated audited implementation;
// unsupported operations are rejected before they can alter state.
func (s *Core) WithLogicalTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	return s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		if err := RequireLogicalMutationSupported(ctx, tx); err != nil {
			return err
		}
		return fn(tx)
	})
}

func RequireLogicalMutationSupported(ctx context.Context, q MetadataQuerier) error {
	active, err := AuditAuthorityActiveTx(ctx, q)
	if err != nil {
		return err
	}
	if active {
		return ErrAuditMutationUnsupported
	}
	return nil
}

const TimestampLayout = pgschema.TimestampLayout

// Now returns the clock used by the vault for recorded times and expiries.
func Now() time.Time { return recordtime.Now() }

// CatalogTime: Synthetic documents, their history and the export manifest all belong to
// the same fixture instant, even when bulk ingestion takes several minutes.
// Keep leases, retry eligibility and expiry checks on the advancing clock.
var CatalogTime = Now

func CatalogTimestamp() string { return CatalogTime().UTC().Format(TimestampLayout) }

func NowRFC3339() string {
	return Now().UTC().Format(TimestampLayout)
}
