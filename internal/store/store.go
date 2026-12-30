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
	"time"

	"github.com/cenkalti/backoff/v7"
	"github.com/jackc/pgx/v5"

	"go.kenn.io/docbank/internal/auditstore"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/productionstore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/vaultrecord"
	docsqlite "go.kenn.io/docbank/sqlite"
)

//go:embed schema.sql
var SchemaSQL string

// Store is the single access path to the docbank database.
type Store struct {
	*productionstore.Productions
	*peoplestore.People
	*querystore.Query
	*photostore.Photos
	*processingstore.Processing
	*auditstore.Audit
	*corestore.Core

	PostgresConfig         *pgx.ConnConfig // Pinned runtime configuration for independently owned read pools.
	DBPath                 string
	MaxAuditEvidenceScopes int // Test override; zero uses MaxAuditEvidenceScopes.
}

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
	// SkipReleasedSchemaUpgrade skips PrepareReleasedSchemaUpgradeWith. Callers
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
		driver = corestore.DefaultSQLiteDriver()
	}
	if err := docsqlite.Validate(driver); err != nil {
		return nil, fmt.Errorf("opening database: %w", err)
	}
	if !opts.SkipReleasedSchemaUpgrade {
		if err := PrepareReleasedSchemaUpgradeWith(ctx, path, driver); err != nil {
			return nil, WithDevelopmentSchemaRecovery(path, err)
		}
	}
	s, err := openCurrentStoreWithOptions(ctx, path, driver, nil, opts.DeferBackgroundMaintenance)
	if err != nil {
		return nil, err
	}
	if err := s.RefreshCR2Previews(ctx); err != nil {
		return nil, errors.Join(err, s.Close())
	}
	if err := s.RepairPhotoDisplays(ctx); err != nil {
		return nil, errors.Join(err, s.Close())
	}
	if !opts.DeferBackgroundMaintenance {
		if _, err := s.MigrateLegacyPlainText(ctx); err != nil {
			return nil, errors.Join(err, s.Close())
		}
		if err := s.RefreshTechnicalMetadata(ctx); err != nil {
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
	return OpenCurrentStore(ctx, path, driver, nil)
}

// OpenCurrentStore opens or creates a current-schema store. A new store adopts
// incarnation when it is non-nil and otherwise starts a fresh one.
func OpenCurrentStore(
	ctx context.Context,
	path string, driver docsqlite.Driver, incarnation *processingstore.MetadataProcessingIncarnation,
) (*Store, error) {
	return openCurrentStoreWithOptions(ctx, path, driver, incarnation, false)
}

func openCurrentStoreWithOptions(
	ctx context.Context,
	path string, driver docsqlite.Driver, incarnation *processingstore.MetadataProcessingIncarnation,
	deferNonUniqueIndexes bool,
) (*Store, error) {
	CreateFromSchemaTemplate(ctx, path, driver)
	// On Windows, SQLite's winOpen silently downgrades a read-write open to
	// SQLITE_OPEN_READONLY without retrying when a concurrent file creation or
	// Scanner causes a brief sharing violation. Because the writer pool then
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
	path string, driver docsqlite.Driver, incarnation *processingstore.MetadataProcessingIncarnation,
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
	s := New(&corestore.Core{DB: db, WriteDB: writeDB, Driver: driver})
	s.DBPath = path
	s.VaultDir = filepath.Dir(path)
	if err := s.bootstrap(ctx, incarnation, deferNonUniqueIndexes); err != nil {
		_ = s.Close()
		return nil, err
	}
	// Initialize Kit's SQLite vector store outside any caller write transaction
	// so a cold write path (such as DecidePersonCandidate) cannot deadlock
	// waiting on s.writeDB's single connection.
	if _, err := s.VectorStore(ctx); err != nil {
		_ = s.Close()
		return nil, err
	}
	return s, nil
}

// CheckReadOnlyOpenRetryable can be replaced in tests to simulate temporary
// sharing restrictions that persist through the write-access check.
var CheckReadOnlyOpenRetryable = defaultCheckReadOnlyOpenRetryable

func isTransientReadOnlyOpen(path string, err error) bool {
	if err == nil || !strings.Contains(strings.ToLower(err.Error()), "readonly database") {
		return false
	}
	return CheckReadOnlyOpenRetryable(path)
}

func defaultCheckReadOnlyOpenRetryable(path string) bool {
	file, openErr := os.OpenFile(path, os.O_RDWR, 0)
	if openErr == nil {
		_ = file.Close()
		return true
	}
	return corestore.IsTemporaryWriteSharingError(path, openErr)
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
func (s *Store) bootstrap(ctx context.Context, incarnation *processingstore.MetadataProcessingIncarnation, deferNonUniqueIndexes bool) error {
	deadline := time.Now().Add(5 * time.Second)
	_, err := backoff.Retry(ctx, func() (struct{}, error) {
		err := s.bootstrapTx(ctx, incarnation, deferNonUniqueIndexes)
		if err == nil {
			return struct{}{}, nil
		}
		if !s.Driver.IsBusy(err) || time.Now().After(deadline) {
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

// ApplySchema bounds driver SQL-tail copying while keeping the caller's transaction.
func ApplySchema(ctx context.Context, tx *sql.Tx) error {
	for group := range strings.SplitSeq(SchemaSQL, "\n\n") {
		if _, err := tx.ExecContext(ctx, group); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) bootstrapTx(ctx context.Context, incarnation *processingstore.MetadataProcessingIncarnation, deferNonUniqueIndexes bool) error {
	return s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		useCriticalOnly := false
		if deferNonUniqueIndexes {
			if err := tx.QueryRowContext(ctx,
				`SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='vault_metadata')`,
			).Scan(&useCriticalOnly); err != nil {
				return fmt.Errorf("checking existing schema tables: %w", err)
			}
		}
		if useCriticalOnly {
			if err := ApplyCriticalSchema(ctx, tx); err != nil {
				return fmt.Errorf("applying schema: %w", err)
			}
		} else {
			if err := ApplySchema(ctx, tx); err != nil {
				return fmt.Errorf("applying schema: %w", err)
			}
		}
		epoch, err := corestore.NewUUIDv4()
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO vault_change_head(singleton,epoch) VALUES(1,$1) ON CONFLICT(singleton) DO NOTHING`, epoch); err != nil {
			return err
		}
		if err := InitializeDocumentPeopleState(ctx, tx); err != nil {
			return fmt.Errorf("initializing document people state: %w", err)
		}
		if err := processingstore.ValidateEmbeddingCatalogSchemaTx(ctx, tx); err != nil {
			return err
		}
		var schemaVersion int
		if err := tx.QueryRowContext(ctx, `
			SELECT vault_uid, schema_version FROM vault_metadata WHERE singleton = 1`).Scan(
			&s.Vault, &schemaVersion,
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
			vaultID, idErr := corestore.NewDisplayUUID("vault")
			if idErr != nil {
				return fmt.Errorf("creating vault identity: %w", idErr)
			}
			if _, idErr = tx.ExecContext(ctx,
				`INSERT INTO vault_metadata(singleton, vault_uid, schema_version)
				 VALUES(1, ?, ?)`, vaultID, vaultrecord.CurrentStorageSchemaVersion,
			); idErr != nil {
				return fmt.Errorf("creating vault identity: %w", idErr)
			}
			s.Vault = vaultID
		} else if err != nil {
			return fmt.Errorf("looking up vault identity: %w", err)
		}
		if schemaVersion != 0 && schemaVersion != vaultrecord.CurrentStorageSchemaVersion {
			return fmt.Errorf(
				"opening database: schema version %d does not match binary schema %d",
				schemaVersion, vaultrecord.CurrentStorageSchemaVersion,
			)
		}
		if err := corestore.ValidateUUIDv4(s.Vault); err != nil {
			return fmt.Errorf("validating vault identity: %w", err)
		}
		if err := processingstore.EnsureProcessingIncarnationTx(ctx, tx, incarnation); err != nil {
			return err
		}
		primary, err := corestore.EnsurePrimaryBlobStoreTx(ctx, tx)
		if err != nil {
			return err
		}
		s.PrimaryStoreID = primary.ID
		now := corestore.NowRFC3339()
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO nodes (parent_id, name, kind, created_at, modified_at)
			 SELECT NULL, '', 'dir', ?, ?
			 WHERE NOT EXISTS (SELECT 1 FROM nodes WHERE parent_id IS NULL)`,
			now, now); err != nil {
			return fmt.Errorf("creating root node: %w", err)
		}
		if err := tx.QueryRowContext(ctx,
			`SELECT id FROM nodes WHERE parent_id IS NULL`).Scan(&s.Root); err != nil {
			return fmt.Errorf("looking up root node: %w", err)
		}
		return nil
	})
}

func InitializeDocumentPeopleState(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO document_people_state
		(singleton,binding_epoch,updated_at)
		VALUES(1,1,?) ON CONFLICT(singleton) DO NOTHING`, corestore.NowRFC3339())
	return err
}

// Close closes both database pools.
func (s *Store) Close() error {
	s.ClosePhotoEvents()
	err := s.DB.Close()
	if s.WriteDB != nil {
		err = errors.Join(err, s.WriteDB.Close())
	}
	return err
}
