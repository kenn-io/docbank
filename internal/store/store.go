// Package store implements the metadata catalog and virtual tree.
package store

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cenkalti/backoff/v7"
	"github.com/jackc/pgx/v5"

	"go.kenn.io/docbank/internal/recordtime"
	"go.kenn.io/docbank/internal/store/pgschema"
	docsqlite "go.kenn.io/docbank/sqlite"
)

//go:embed schema.sql
var schemaSQL string

// Keep one pending hint even when a commit races the worker's last poll.
type workSignal struct {
	once sync.Once
	ch   atomic.Pointer[chan struct{}]
}

func (w *workSignal) channel() chan struct{} {
	w.once.Do(func() { w.ch.Store(new(make(chan struct{}, 1))) })
	return *w.ch.Load()
}

func (w *workSignal) subscriber() chan struct{} {
	if ch := w.ch.Load(); ch != nil {
		return *ch
	}
	return nil
}

func (w *workSignal) notify() {
	select {
	case w.subscriber() <- struct{}{}:
	default:
	}
}

// PDFAdded wakes the automatic text scan after a PDF version commits.
func (s *Store) PDFAdded() <-chan struct{} { return s.pdfAdded.channel() }

// ScannedPDFAdded wakes the OCR scan independently of embedded text extraction.
func (s *Store) ScannedPDFAdded() <-chan struct{} { return s.scannedPDFAdded.channel() }

// TextAdded wakes the text extractor after a text version commits.
func (s *Store) TextAdded() <-chan struct{} { return s.textAdded.channel() }

func (s *Store) notifyPDFReaders() {
	s.pdfAdded.notify()
	s.scannedPDFAdded.notify()
}

type writeTxFlags struct {
	pdf  bool
	text bool
}

// RenditionQueued wakes one worker to drain ready jobs.
func (s *Store) RenditionQueued() <-chan struct{} { return s.renditionQueued.channel() }

// Store is the single access path to the docbank database.
type Store struct {
	pdfAdded                 workSignal
	scannedPDFAdded          workSignal
	textAdded                workSignal
	renditionQueued          workSignal
	db                       *sql.DB
	writeDB                  *sql.DB
	writeRevision            atomic.Uint64
	photoSearchRevision      atomic.Uint64
	commitsInFlight          atomic.Int32
	photoSearchMemo          photoSearchMemo
	photoSearchTest          *photoSearchTestHooks
	postgresConfig           *pgx.ConnConfig // Pinned runtime configuration for independently owned read pools.
	postgresSchema           string          // Empty for SQLite; PostgreSQL pools use this schema as their search path.
	postgresPrimaryBound     bool
	path                     string
	vaultDir                 string
	rootID                   int64
	vaultID                  string
	primaryStoreID           string
	driver                   docsqlite.Driver
	providerEgressMu         WaitRWMutex // Revocation waits here durably blocked, so synctest can observe it.
	laneControlsMu           sync.Mutex
	photoExportSlot          chan struct{}
	photoPublicationTreeMu   sync.RWMutex
	photoPublicationMu       sync.Mutex
	photoPublicationLocks    map[string]*photoPublicationLock
	photoEvents              photoEventFeed
	tagTrashMemoMu           sync.Mutex
	tagTrashMemos            map[string]tagTrashMemo
	vectorSourceMu           sync.Mutex
	vectorSourceMemos        map[string]vectorSourceMemo
	vectorBackend            vectorStoreState
	activeWriteTxs           sync.Map // *sql.Tx -> *writeTxFlags, whether the active write installed PDF or text content.
	photoHiddenNow           func() time.Time
	photoHiddenAuthMu        sync.Mutex // Serialize session creation and revocation across database commits.
	photoHiddenSessionsMu    sync.Mutex
	photoHiddenSessions      map[string]time.Time
	exportChunkSize          int // Test override for upload chunks and seal checks; zero uses bundle.ChunkMembers.
	maxPeopleInputRows       int // Test override; zero uses document.MaxPersonEdgesPerVersion+1.
	maxSearchSourceFenceIDs  int // Test override; zero uses MaxSearchSourceFenceIDs.
	maxOpenPersonCandidates  int // Test override; zero uses maxOpenPersonCandidates.
	photoEditReceiptMaxBytes int // Test override; zero uses maxBatchTagReceiptJSONBytes.
	mailboxMaxChunks         int // Test override; zero uses MailboxMaxChunks.
	photoFaceMaxRejections   int // Test override; zero uses maxPhotoFaceRejections.
	photoSetReceiptChunkSize int // Test override; zero uses 256.
	maxAuditEvidenceScopes   int // Test override; zero uses MaxAuditEvidenceScopes.
	renditionClaimScanLimit  int // Test override; zero uses 64.
	maxPhotoAuthoredTargets  int // Test override; zero uses maxBatchTagTargets.
	photoSelectChunkSize     int // Test override; zero uses photoSelectionChunkSize.
	activeLexicalCollectors  atomic.Int32
	lexicalCollectSeq        uint64 // Guarded by lexicalGenerationReaders.Mutex.
	beforeLexicalPinHook     func() // Test hook invoked between reading and pinning a retained lexical generation.
}

// currentStorageSchemaVersion identifies the canonical SQLite layout created
// by this binary. It is intentionally independent of metadata JSONL's logical
// format version: physical schema changes can rebuild through the same logical
// format without changing that portable contract.
const currentStorageSchemaVersion = 56
const auditEventSequenceStorageSchemaVersion = 46
const renditionFailureSizeStorageSchemaVersion = 56
const supersessionStorageSchemaVersion = 49
const photoSuggestionsStorageSchemaVersion = 43
const photoFaceDetectionStorageSchemaVersion = 43

const photoBurstStorageSchemaVersion = 41

// photoSettingsOverridesStorageSchemaVersion adds the backup schedule and hidden lifetime columns.
const photoSettingsOverridesStorageSchemaVersion = 43

const peopleStorageSchemaVersion = 15
const photoFacesStorageSchemaVersion = 35
const photoFaceDecisionsStorageSchemaVersion = 36
const photoSavedQueryRunsStorageSchemaVersion = 38

const pushSourcesStorageSchemaVersion = 35

// DefaultSQLiteDriver returns the build's standalone-compatible adapter: CGO
// builds use mattn/go-sqlite3 and no-CGO builds use modernc.org/sqlite.
func DefaultSQLiteDriver() docsqlite.Driver { return defaultSQLiteDriver() }

// OpenOptions controls which long-running maintenance steps Open performs
// synchronously versus deferring to caller-managed background jobs.
type OpenOptions struct {
	Driver docsqlite.Driver
	// DeferBackgroundMaintenance skips non-unique index builds on existing
	// current-schema databases, legacy plain-text migration, and photo
	// technical metadata re-projection during Open. Callers that enable this
	// must run EnsureNonUniqueIndexes, MigrateLegacyPlainText, and
	// RefreshPhotoTechnicalMetadata in background jobs.
	DeferBackgroundMaintenance bool
	// SkipReleasedSchemaUpgrade skips prepareReleasedSchemaUpgrade. Callers
	// use this after checking InspectReleasedSchemaUpgrade and completing any
	// required cutover themselves.
	SkipReleasedSchemaUpgrade bool
}

// Open opens (creating if needed) the database at path, applies the schema,
// and guarantees the root directory node exists. When driver is omitted, CGO
// builds use mattn/go-sqlite3 and no-CGO builds use modernc.org/sqlite.
func Open(ctx context.Context, path string, drivers ...docsqlite.Driver) (*Store, error) {
	if len(drivers) > 1 {
		return nil, errors.New("opening database: at most one sqlite driver may be supplied")
	}
	var driver docsqlite.Driver
	if len(drivers) == 1 {
		driver = drivers[0]
	}
	return OpenWithOptions(ctx, path, OpenOptions{Driver: driver})
}

// OpenWithOptions opens the database at path with explicit control over whether
// schema cutovers and long-running maintenance run synchronously or in
// caller-owned background jobs.
func OpenWithOptions(ctx context.Context, path string, opts OpenOptions) (*Store, error) {
	driver := opts.Driver
	if driver == nil {
		driver = DefaultSQLiteDriver()
	}
	if err := docsqlite.Validate(driver); err != nil {
		return nil, fmt.Errorf("opening database: %w", err)
	}
	if !opts.SkipReleasedSchemaUpgrade {
		if err := prepareReleasedSchemaUpgrade(ctx, path, driver); err != nil {
			return nil, withDevelopmentSchemaRecovery(path, err)
		}
	}
	s, err := openCurrentStoreWithOptions(ctx, path, driver, nil, opts.DeferBackgroundMaintenance)
	if err != nil {
		return nil, err
	}
	if err := s.RefreshCR2Previews(ctx); err != nil {
		return nil, errors.Join(err, s.Close())
	}
	if err := s.repairPhotoDisplays(ctx); err != nil {
		return nil, errors.Join(err, s.Close())
	}
	if !opts.DeferBackgroundMaintenance {
		if _, err := s.MigrateLegacyPlainText(ctx); err != nil {
			return nil, errors.Join(err, s.Close())
		}
		if err := s.refreshPhotoTechnicalMetadata(ctx); err != nil {
			return nil, errors.Join(err, s.Close())
		}
	}
	return s, nil
}

// OpenForRestore opens a current-schema staged database built from portable
// metadata without migrating legacy extraction state. Released on-disk schema
// upgrades belong to the ordinary Open path; restore validation must observe
// the logical snapshot exactly as it was imported, before that post-publication
// migration runs.
func OpenForRestore(ctx context.Context, path string, driver docsqlite.Driver) (*Store, error) {
	if err := docsqlite.Validate(driver); err != nil {
		return nil, fmt.Errorf("opening restore database: %w", err)
	}
	return openCurrentStore(ctx, path, driver, nil)
}

// openCurrentStore opens or creates a current-schema store. A new store adopts
// incarnation when it is non-nil and otherwise starts a fresh one.
func openCurrentStore(
	ctx context.Context,
	path string, driver docsqlite.Driver, incarnation *metadataProcessingIncarnation,
) (*Store, error) {
	return openCurrentStoreWithOptions(ctx, path, driver, incarnation, false)
}

func openCurrentStoreWithOptions(
	ctx context.Context,
	path string, driver docsqlite.Driver, incarnation *metadataProcessingIncarnation,
	deferNonUniqueIndexes bool,
) (*Store, error) {
	createFromSchemaTemplate(ctx, path, driver)
	// On Windows, SQLite's winOpen silently downgrades a read-write open to
	// SQLITE_OPEN_READONLY without retrying when a concurrent file creation or
	// scanner causes a brief sharing violation. Because the writer pool then
	// holds a read-only handle, close and reopen until the file opens writable.
	deadline := time.Now().Add(5 * time.Second)
	s, err := backoff.Retry(ctx, func() (*Store, error) {
		s, err := openCurrentStoreOnce(ctx, path, driver, incarnation, deferNonUniqueIndexes)
		if err == nil {
			return s, nil
		}
		if !isTransientReadOnlyOpen(path, err) || time.Now().After(deadline) {
			return nil, backoff.Permanent(err)
		}
		return nil, err
	}, backoff.WithBackOff(backoff.NewConstantBackOff(10*time.Millisecond)), backoff.WithMaxTries(0), backoff.WithMaxElapsedTime(0))
	if err != nil {
		retryErr := backoff.AsRetryError(err)
		if errors.Is(retryErr.Cause, backoff.ErrPermanent) {
			return nil, retryErr.LastErr
		}
		return nil, fmt.Errorf("opening database: %w", errors.Join(retryErr.Cause, retryErr.LastErr))
	}
	return s, nil
}

func openCurrentStoreOnce(
	ctx context.Context,
	path string, driver docsqlite.Driver, incarnation *metadataProcessingIncarnation,
	deferNonUniqueIndexes bool,
) (*Store, error) {
	db, err := driver.Open(path, docsqlite.OpenOptions{
		Access: docsqlite.Create, TransactionMode: docsqlite.Deferred,
	})
	if err != nil {
		return nil, fmt.Errorf("opening database %s with %s: %w", path, driver.Name(), err)
	}
	// Reuse SQLite connections across parallel backup and import reads.
	db.SetMaxIdleConns(32)
	writeDB, err := driver.Open(path, docsqlite.OpenOptions{
		Access: docsqlite.Create, TransactionMode: docsqlite.Immediate,
	})
	if err != nil {
		return nil, errors.Join(fmt.Errorf("opening database writer: %w", err), db.Close())
	}
	// Queue writers in database/sql instead of racing SQLite's busy timeout.
	// Read snapshots use the separate deferred pool and do not reserve the writer.
	writeDB.SetMaxOpenConns(1)
	s := &Store{db: db, writeDB: writeDB, path: path, vaultDir: filepath.Dir(path), driver: driver, providerEgressMu: NewWaitRWMutex(), photoHiddenSessions: make(map[string]time.Time), photoExportSlot: make(chan struct{}, 1)}
	if err := s.bootstrap(ctx, incarnation, deferNonUniqueIndexes); err != nil {
		_ = s.Close()
		return nil, err
	}
	// Initialize Kit's SQLite vector store outside any caller write transaction
	// so a cold write path (such as DecidePersonCandidate) cannot deadlock
	// waiting on s.writeDB's single connection.
	if _, err := s.vectorStore(ctx); err != nil {
		_ = s.Close()
		return nil, err
	}
	return s, nil
}

// checkReadOnlyOpenRetryable can be replaced in tests to simulate temporary
// sharing restrictions that persist through the write-access check.
var checkReadOnlyOpenRetryable = defaultCheckReadOnlyOpenRetryable

func isTransientReadOnlyOpen(path string, err error) bool {
	if err == nil || !strings.Contains(strings.ToLower(err.Error()), "readonly database") {
		return false
	}
	return checkReadOnlyOpenRetryable(path)
}

func defaultCheckReadOnlyOpenRetryable(path string) bool {
	file, openErr := os.OpenFile(path, os.O_RDWR, 0)
	if openErr == nil {
		_ = file.Close()
		return true
	}
	return isTemporaryWriteSharingError(path, openErr)
}

// bootstrap applies the schema and creates the root node if missing, all in
// one transaction, retrying SQLITE_BUSY. Both halves matter for concurrent
// first-time Opens: _txlock=immediate makes the transaction BEGIN IMMEDIATE
// (autocommit DDL upgrades a read lock mid-statement, which fails without
// invoking the busy handler), and the retry loop covers converting the fresh
// database to WAL, which needs an exclusive lock and likewise fails
// immediately while another connection is mid-bootstrap. Every statement is
// idempotent, so retrying the whole transaction is safe. The root
// insert-then-select stays a single atomic statement as extra insurance
// against racing a read-then-insert into the one_root unique index.
func (s *Store) bootstrap(ctx context.Context, incarnation *metadataProcessingIncarnation, deferNonUniqueIndexes bool) error {
	deadline := time.Now().Add(5 * time.Second)
	_, err := backoff.Retry(ctx, func() (struct{}, error) {
		err := s.bootstrapTx(ctx, incarnation, deferNonUniqueIndexes)
		if err == nil {
			return struct{}{}, nil
		}
		if !s.driver.IsBusy(err) || time.Now().After(deadline) {
			return struct{}{}, backoff.Permanent(err)
		}
		return struct{}{}, err
	}, backoff.WithBackOff(backoff.NewConstantBackOff(10*time.Millisecond)), backoff.WithMaxTries(0), backoff.WithMaxElapsedTime(0))
	if err != nil {
		retryErr := backoff.AsRetryError(err)
		if errors.Is(retryErr.Cause, backoff.ErrPermanent) {
			return retryErr.LastErr
		}
		// Only cancellation ends this otherwise unbounded retry early.
		return fmt.Errorf("bootstrapping database: %w", errors.Join(retryErr.Cause, retryErr.LastErr))
	}
	return nil
}

// applySchema bounds driver SQL-tail copying while keeping the caller's transaction.
func applySchema(ctx context.Context, tx *sql.Tx) error {
	for group := range strings.SplitSeq(schemaSQL, "\n\n") {
		if _, err := tx.ExecContext(ctx, group); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) bootstrapTx(ctx context.Context, incarnation *metadataProcessingIncarnation, deferNonUniqueIndexes bool) error {
	return s.withStorageTx(ctx, func(tx *sql.Tx) error {
		useCriticalOnly := false
		if deferNonUniqueIndexes {
			if err := tx.QueryRowContext(ctx,
				`SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='vault_metadata')`,
			).Scan(&useCriticalOnly); err != nil {
				return fmt.Errorf("checking existing schema tables: %w", err)
			}
		}
		if useCriticalOnly {
			if err := applyCriticalSchema(ctx, tx); err != nil {
				return fmt.Errorf("applying schema: %w", err)
			}
		} else {
			if err := applySchema(ctx, tx); err != nil {
				return fmt.Errorf("applying schema: %w", err)
			}
		}
		epoch, err := newUUIDv4()
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO vault_change_head(singleton,epoch) VALUES(1,$1) ON CONFLICT(singleton) DO NOTHING`, epoch); err != nil {
			return err
		}
		if err := initializeDocumentPeopleState(ctx, tx); err != nil {
			return fmt.Errorf("initializing document people state: %w", err)
		}
		if err := validateEmbeddingCatalogSchemaTx(ctx, tx); err != nil {
			return err
		}
		var schemaVersion int
		if err := tx.QueryRowContext(ctx, `
			SELECT vault_uid, schema_version FROM vault_metadata WHERE singleton = 1`).Scan(
			&s.vaultID, &schemaVersion,
		); errors.Is(err, sql.ErrNoRows) {
			// Only a new vault lacks an identity. Bootstrap commits the
			// identity with the root node, so a vault that has nodes lost its
			// identity row, and a new identity would make it look like a
			// different vault.
			var hasNodes bool
			if idErr := tx.QueryRowContext(ctx,
				`SELECT EXISTS(SELECT 1 FROM nodes)`).Scan(&hasNodes); idErr != nil {
				return fmt.Errorf("checking for existing vault data: %w", idErr)
			}
			if hasNodes {
				return errors.New("opening database: vault has data but no vault_metadata identity row; restore it from a backup")
			}
			vaultID, idErr := newDisplayUUID("vault")
			if idErr != nil {
				return fmt.Errorf("creating vault identity: %w", idErr)
			}
			if _, idErr = tx.ExecContext(ctx,
				`INSERT INTO vault_metadata(singleton, vault_uid, schema_version)
				 VALUES(1, ?, ?)`, vaultID, currentStorageSchemaVersion,
			); idErr != nil {
				return fmt.Errorf("creating vault identity: %w", idErr)
			}
			s.vaultID = vaultID
		} else if err != nil {
			return fmt.Errorf("looking up vault identity: %w", err)
		}
		if schemaVersion != 0 && schemaVersion != currentStorageSchemaVersion {
			return fmt.Errorf(
				"opening database: schema version %d does not match binary schema %d",
				schemaVersion, currentStorageSchemaVersion,
			)
		}
		if err := validateUUIDv4(s.vaultID); err != nil {
			return fmt.Errorf("validating vault identity: %w", err)
		}
		if err := ensureProcessingIncarnationTx(ctx, tx, incarnation); err != nil {
			return err
		}
		primary, err := ensurePrimaryBlobStoreTx(ctx, tx)
		if err != nil {
			return err
		}
		s.primaryStoreID = primary.ID
		now := nowRFC3339()
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO nodes (parent_id, name, kind, created_at, modified_at)
			 SELECT NULL, '', 'dir', ?, ?
			 WHERE NOT EXISTS (SELECT 1 FROM nodes WHERE parent_id IS NULL)`,
			now, now); err != nil {
			return fmt.Errorf("creating root node: %w", err)
		}
		if err := tx.QueryRowContext(ctx,
			`SELECT id FROM nodes WHERE parent_id IS NULL`).Scan(&s.rootID); err != nil {
			return fmt.Errorf("looking up root node: %w", err)
		}
		return nil
	})
}

func initializeDocumentPeopleState(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO document_people_state
		(singleton,binding_epoch,updated_at)
		VALUES(1,1,?) ON CONFLICT(singleton) DO NOTHING`, nowRFC3339())
	return err
}

// RootID returns the id of the tree root.
func (s *Store) RootID() int64 { return s.rootID }

// VaultID returns the stable logical identity preserved by metadata export,
// backup, and restore. Moving or restoring a vault does not change it.
func (s *Store) VaultID() string { return s.vaultID }

// PrimaryBlobStoreID returns the stable catalog identity of the built-in
// filesystem store.
func (s *Store) PrimaryBlobStoreID() string { return s.primaryStoreID }

// SQLiteDriver returns the exact adapter used by this store. Backup snapshots
// and embedded lifecycle helpers reuse it for every auxiliary connection.
func (s *Store) SQLiteDriver() docsqlite.Driver { return s.driver }

// Close closes both database pools.
func (s *Store) Close() error {
	s.closePhotoEvents()
	err := s.db.Close()
	if s.writeDB != nil {
		err = errors.Join(err, s.writeDB.Close())
	}
	return err
}

// Checkpoint truncates the WAL after all application writes have completed.
// Portable restore uses it before closing a freshly imported database so the
// main file is self-contained and no sidecar is required for publication.
func (s *Store) Checkpoint(ctx context.Context) error {
	var busy, logFrames, checkpointed int64
	if err := s.db.QueryRowContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`).Scan(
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

var (
	errBeginTx  = errors.New("beginning transaction")
	errCommitTx = errors.New("committing transaction")
)

// WriteRevision changes after committed storage writes. All users of this Store
// and its writer observe the same revision. A reopened Store starts unsettled.
func (s *Store) WriteRevision() uint64 { return s.writeRevision.Load() }

func preserveCanceledDBError(ctx context.Context, err error) error {
	return pgschema.PreserveCanceledDBError(ctx, err)
}

// withReadTx runs a consistent snapshot without reserving the writer.
func (s *Store) withReadTx(ctx context.Context, fn func(*sql.Tx) error) (retErr error) {
	defer func() {
		retErr = preserveCanceledDBError(ctx, retErr)
	}()
	conn, err := s.db.Conn(ctx)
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
	if s.postgresSchema != "" {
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

// withStorageTx is the transaction primitive for bootstrap, import, audit
// recording, and physical storage maintenance. User-visible metadata mutations
// use withLogicalTx so audited vaults fail closed unless that mutation has an
// explicit audit implementation in Go.
func (s *Store) withStorageTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	return s.storageTx(ctx, true, true, fn)
}

// isStorageWriterTx reports whether q is an active *sql.Tx created by
// storageTx (which already holds the store's single-writer lock: s.writeDB on
// SQLite or pg_advisory_xact_lock on PostgreSQL). Helpers inside such a
// transaction must not open a nested storageTx/withBookkeepingTx.
func (s *Store) isStorageWriterTx(q metadataQuerier) bool {
	tx, ok := q.(*sql.Tx)
	if !ok || tx == nil {
		return false
	}
	_, held := s.activeWriteTxs.Load(tx)
	return held
}

// withBookkeepingTx keeps vector-index reader leases and maintenance
// bookkeeping from waking embedding discovery or photo event subscribers.
func (s *Store) withBookkeepingTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	return s.storageTx(ctx, false, false, fn)
}

// withSerializedReadTx runs a read-only check serialized with storage writers
// without bumping writeRevision or emitting Photos invalidations.
func (s *Store) withSerializedReadTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	return s.storageTx(ctx, false, false, fn)
}

func (s *Store) storageTx(ctx context.Context, counts, notifyPhotos bool, fn func(tx *sql.Tx) error) (retErr error) {
	defer func() {
		// Cancellation may roll back or drop a driver connection before the
		// callback or Commit observes it. Preserve cancellation alongside
		// transaction and connection errors without masking unrelated failures.
		retErr = pgschema.PreserveCanceledDBError(ctx, retErr)
	}()
	conn, err := s.writeDB.Conn(ctx)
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
	if s.postgresSchema != "" {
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
		return fmt.Errorf("%w: %w", errBeginTx, err)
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
	if s.postgresSchema != "" {
		// Match SQLite's single-writer admission across PostgreSQL connections.
		// Locks are database-local; unrelated vault schemas have separate keys.
		if _, err := tx.ExecContext(ctx, `SELECT pg_catalog.pg_advisory_xact_lock(
			pg_catalog.hashtextextended('docbank:storage:' || $1, 0))`, s.postgresSchema); err != nil {
			return fmt.Errorf("acquiring storage writer: %w", err)
		}
	}
	// SQLite's temporary triggers narrow search cache and event invalidation to
	// tables Photos reads. Fall back to broad invalidation if capture fails.
	capture, dropped := (counts && s.hasPhotoSearchEntries() || notifyPhotos && s.hasPhotoSubscribers()) && s.postgresSchema == "", false
	if capture {
		if capture, err = s.photoEvents.beginPhotoCapture(ctx, tx); err != nil {
			return err
		}
	} else if notifyPhotos && s.photoEvents.installed.Load() {
		dropped = s.photoEvents.dropPhotoCapture(ctx, tx)
	}
	var before int64
	if counts && s.postgresSchema == "" {
		if err := tx.QueryRowContext(ctx, `SELECT total_changes()`).Scan(&before); err != nil {
			return err
		}
	}
	flags := &writeTxFlags{}
	s.activeWriteTxs.Store(tx, flags)
	defer s.activeWriteTxs.Delete(tx)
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
		if s.postgresSchema == "" {
			var after int64
			if err := tx.QueryRowContext(ctx, `SELECT total_changes()`).Scan(&after); err != nil {
				return err
			}
			wrote = after != before
		} else if err := tx.QueryRowContext(ctx, `SELECT pg_catalog.pg_current_xact_id_if_assigned() IS NOT NULL`).Scan(&wrote); err != nil {
			return err
		}
	}
	changed := capture && photoChanged(ctx, tx)
	if wrote {
		// Readers bracket their SQLite snapshot with this stamp, so a commit
		// cannot appear in the snapshot under the previous revision.
		s.commitsInFlight.Add(1)
		if !capture || changed {
			s.photoSearchRevision.Add(1)
		}
		if s.photoSearchTest != nil && s.photoSearchTest.beforeCommitHook != nil {
			s.photoSearchTest.beforeCommitHook()
		}
	}
	commitErr := tx.Commit()
	if wrote {
		s.writeRevision.Add(1)
		if !capture || changed {
			s.photoSearchRevision.Add(1)
		}
		s.commitsInFlight.Add(-1)
	}
	if commitErr != nil {
		return fmt.Errorf("%w: %w", errCommitTx, commitErr)
	}
	if flags.pdf {
		s.notifyPDFReaders()
	}
	if flags.text {
		s.textAdded.notify()
	}
	if dropped {
		s.photoEvents.installed.Store(false)
	}
	if notifyPhotos && (changed || !capture && s.hasPhotoSubscribers()) {
		s.publishPhotoChange()
	}
	return nil
}

func (s *Store) withStorageTxRetryBegin(ctx context.Context, fn func(tx *sql.Tx) error) error {
	if s.postgresSchema != "" {
		return s.withStorageTx(ctx, fn)
	}
	_, err := backoff.Retry(ctx, func() (struct{}, error) {
		err := s.withStorageTx(ctx, fn)
		if err != nil && (!errors.Is(err, errBeginTx) || !s.driver.IsBusy(err)) {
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

// withLogicalTx runs an ordinary metadata mutation. Once audit authority
// exists, every logical mutation must use a dedicated audited implementation;
// unsupported operations are rejected before they can alter state.
func (s *Store) withLogicalTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	return s.withStorageTx(ctx, func(tx *sql.Tx) error {
		if err := requireLogicalMutationSupported(ctx, tx); err != nil {
			return err
		}
		return fn(tx)
	})
}

func requireLogicalMutationSupported(ctx context.Context, q metadataQuerier) error {
	active, err := auditAuthorityActiveTx(ctx, q)
	if err != nil {
		return err
	}
	if active {
		return ErrAuditMutationUnsupported
	}
	return nil
}

const timestampLayout = pgschema.TimestampLayout

// Now returns the clock used by the vault for recorded times and expiries.
func Now() time.Time { return recordtime.Now() }

// Synthetic documents, their history and the export manifest all belong to
// the same fixture instant, even when bulk ingestion takes several minutes.
// Keep leases, retry eligibility and expiry checks on the advancing clock.
var catalogTime = Now

func catalogTimestamp() string { return catalogTime().UTC().Format(timestampLayout) }

func nowRFC3339() string {
	return Now().UTC().Format(timestampLayout)
}
