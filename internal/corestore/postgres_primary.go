package corestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"go.kenn.io/kit/packstore"
)

var ErrPostgresPrimaryBound = errors.New("postgres catalog already has bound primary storage")

var ErrPostgresPrimaryUnbound = errors.New("postgres catalog has no bound primary storage")

func BindPostgresPrimaryTx(ctx context.Context, tx *sql.Tx) (packstore.Ownership, error) {
	// A failed commit can leave files on disk. Only this attempt's epoch
	// becomes authoritative when the catalog commits.
	epoch, err := NewUUIDv4()
	if err != nil {
		return packstore.Ownership{}, err
	}
	var vaultID, storeID string
	if err := tx.QueryRowContext(ctx, `UPDATE vault_metadata SET primary_storage_bound=TRUE
		WHERE singleton=1 RETURNING vault_uid`).Scan(&vaultID); err != nil {
		return packstore.Ownership{}, fmt.Errorf("binding postgres primary storage: %w", err)
	}
	if err := tx.QueryRowContext(ctx, `UPDATE blob_stores SET ownership_epoch=$1
		WHERE role='primary' RETURNING store_id`, epoch).Scan(&storeID); err != nil {
		return packstore.Ownership{}, fmt.Errorf("assigning postgres primary storage epoch: %w", err)
	}
	return packstore.Ownership{
		Format: packstore.OwnershipFormatV1, Vault: vaultID,
		Store: packstore.StoreID(storeID), Epoch: epoch,
	}, nil
}
