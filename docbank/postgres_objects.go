package docbank

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"uuid"

	"github.com/jackc/pgx/v5"
	"go.kenn.io/kit/objectstore"
	"go.kenn.io/kit/packstore"

	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/home"
	"go.kenn.io/docbank/internal/store"
)

var (
	// ErrOwnershipLost means the PostgreSQL connection that gave this process
	// the vault ended. Close the vault and open it again.
	ErrOwnershipLost = store.ErrVaultLockLost
	// ErrObjectStorageUnsupported means the operation needs local files and the
	// vault keeps its content in an object store.
	ErrObjectStorageUnsupported = blob.ErrObjectStorageUnsupported
)

// ObjectStore holds a vault's content outside the local disk. The stores in
// Kit's objectstore/gcs, objectstore/s3, and objectstore/local packages satisfy
// it. The application opens the store, chooses its credentials, and gives each
// vault its own empty prefix.
type ObjectStore = blob.Objects

// InitializePostgresObjects installs an empty vault whose content lives in
// objects. The caller owns the schema-owner pool. A repeated call with the same
// catalog and objects returns the vault's ID. Existing catalogs must already be
// at the current schema version.
//
// If an earlier attempt claimed objects without committing the catalog, it
// returns ErrPostgresPrimaryUnbound. Use a fresh prefix then.
func InitializePostgresObjects(
	ctx context.Context, owner *sql.DB, catalog PostgresCatalog, objects ObjectStore,
) (uuid.UUID, error) {
	if owner == nil || objects == nil {
		return uuid.Nil(), errors.New("docbank PostgreSQL initialization requires a schema-owner connection and an object store")
	}
	if err := catalog.schemaConfig().Validate(); err != nil {
		return uuid.Nil(), err
	}
	_, err := blob.ReadObjectOwnership(ctx, objects)
	claimed := err == nil
	if err != nil && !errors.Is(err, objectstore.ErrNotFound) {
		return uuid.Nil(), err
	}
	return store.InitializePostgresPrimary(ctx, owner, catalog.schemaConfig(), claimed,
		func(ctx context.Context, ownership packstore.Ownership) error {
			if claimed {
				return blob.CheckObjectOwnership(ctx, objects, ownership)
			}
			return blob.ClaimObjects(ctx, objects, ownership)
		})
}

// OpenPostgresObjects opens a vault created by InitializePostgresObjects.
// config.Root names a private local directory for work in progress. It holds
// nothing durable and is created if missing.
//
// A PostgreSQL session lock makes this process the vault's only owner, so the
// runtime connection must not go through a transaction-mode pooler. The call
// waits for the current owner to close until ctx ends. If the lock's connection
// drops, waiting writes and every later operation return ErrOwnershipLost, and
// a write in progress stops unless it already committed.
//
// Pack, Repack, GarbageCollect, and RepairContent need local files and return
// ErrObjectStorageUnsupported.
func OpenPostgresObjects(
	ctx context.Context, config Config, catalog PostgresCatalog, runtime *pgx.ConnConfig, objects ObjectStore,
) (_ *Vault, retErr error) {
	if config.SQLite != nil {
		return nil, errors.New("docbank PostgreSQL opening does not take a SQLite driver")
	}
	if config.LooseCompression.Enabled {
		return nil, errors.New("docbank object storage does not support loose compression")
	}
	if runtime == nil || objects == nil {
		return nil, errors.New("docbank PostgreSQL opening requires a runtime connection and an object store")
	}
	config, blobOptions, err := normalizeVaultConfig(ctx, config)
	if err != nil {
		return nil, err
	}
	blobOptions.Objects = objects
	owned, err := store.LockPostgresVault(ctx, runtime, catalog.schemaConfig())
	if err != nil {
		return nil, err
	}
	defer func() {
		if retErr != nil {
			retErr = errors.Join(retErr, owned.Release())
		}
	}()
	layout := home.Layout{Root: config.Root}
	vault, err := openVaultWithCatalog(ctx, config, blobOptions, layout, layout.OpenAndLockExclusive,
		func(ctx context.Context) (*store.Store, error) {
			if err := layout.EnsureDirectories(); err != nil {
				return nil, fmt.Errorf("preparing the vault's local directory: %w", err)
			}
			metadata, err := store.OpenPostgres(ctx, runtime, catalog.schemaConfig(), layout.Root)
			if err != nil {
				return nil, err
			}
			if !metadata.PostgresPrimaryBound() {
				return nil, errors.Join(ErrPostgresPrimaryUnbound, metadata.Close())
			}
			return metadata, nil
		}, owned,
	)
	if err != nil {
		return nil, err
	}
	context.AfterFunc(owned.Held(), vault.processingCancel)
	return vault, nil
}

// writeGate serializes a vault's writers. A writer that waited for its turn
// while the vault's lock was lost gets ErrOwnershipLost instead of a turn.
type writeGate struct {
	store.WaitRWMutex

	owned *store.PostgresVaultLock
}

func (g writeGate) Lock(ctx context.Context) error {
	if err := g.WaitRWMutex.Lock(ctx); err != nil {
		return err
	}
	if g.owned.Lost() {
		g.Unlock()
		return ErrOwnershipLost
	}
	return nil
}
