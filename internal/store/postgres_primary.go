package store

import (
	"context"
	"database/sql"
	"fmt"
	"uuid"

	"go.kenn.io/kit/packstore"

	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/store/pgschema"
)

// InitializePostgresPrimary installs a fresh storage binding or verifies the
// existing binding. The publication callback runs under the catalog writer lock.
func InitializePostgresPrimary(
	ctx context.Context, db *sql.DB, cfg pgschema.Config, existing bool,
	publish func(context.Context, packstore.Ownership) error,
) (uuid.UUID, error) {
	if _, err := pgschema.Install(ctx, db, cfg); err != nil {
		return uuid.Nil(), err
	}
	s := New(&corestore.Core{DB: db, WriteDB: db, PostgresSchema: cfg.Schema})
	var id uuid.UUID
	err := s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		if err := corestore.SelectPostgresStorageSchema(ctx, tx, cfg.Schema); err != nil {
			return err
		}
		var bound bool
		var storeID, epoch string
		if err := tx.QueryRowContext(ctx, `SELECT v.vault_uid,v.primary_storage_bound,b.store_id,b.ownership_epoch
			FROM vault_metadata v CROSS JOIN blob_stores b
			WHERE v.singleton=1 AND b.role='primary'`).Scan(&id, &bound, &storeID, &epoch); err != nil {
			return fmt.Errorf("reading postgres primary storage: %w", err)
		}
		switch {
		case bound && existing:
			return publish(ctx, packstore.Ownership{
				Format: packstore.OwnershipFormatV1, Vault: id.String(),
				Store: packstore.StoreID(storeID), Epoch: epoch,
			})
		case bound:
			return corestore.ErrPostgresPrimaryBound
		case existing:
			return corestore.ErrPostgresPrimaryUnbound
		}
		if err := RequirePristineMetadataTarget(ctx, tx, true); err != nil {
			return err
		}
		ownership, err := corestore.BindPostgresPrimaryTx(ctx, tx)
		if err != nil {
			return err
		}
		return publish(ctx, ownership)
	})
	if err != nil {
		return uuid.Nil(), err
	}
	return id, nil
}
