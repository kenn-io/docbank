package store

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"time"
)

// PreparePhotoCheckoutOperation admits work after the caller's folder checks.
func (s *Store) PreparePhotoCheckoutOperation(ctx context.Context, request photostore.PhotoCheckoutInspection, kind string) (photostore.PhotoCheckout, StorageOperation, error) {
	var c photostore.PhotoCheckout
	var op StorageOperation
	err := s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		var err error
		c, err = photostore.ScanPhotoCheckout(tx.QueryRowContext(ctx, photostore.PhotoCheckoutSelect+` WHERE c.checkout_id=$1`, request.CheckoutID))
		if err != nil {
			return err
		}
		switch kind {
		case processingstore.StorageOperationKindPhotoCheckoutRebind:
			err = photostore.ValidatePhotoCheckoutRebind(c, "")
		case processingstore.StorageOperationKindPhotoCheckoutScan, processingstore.StorageOperationKindPhotoCheckoutCommit:
			err = photostore.ValidatePhotoCheckoutScanOrCommit(c, kind)
		default:
			return photostore.ErrInvalidPhotoCheckout
		}
		if err != nil {
			return err
		}
		encoded, err := json.Marshal(request)
		if err != nil {
			return err
		}
		var total int64
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM photo_checkout_entries WHERE checkout_id=$1`, c.ID).Scan(&total); err != nil {
			return err
		}
		create := localOperationCreate(kind, string(encoded))
		create.TotalObjects = total
		op, err = createStorageOperationTx(ctx, tx, create)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE photo_checkouts SET last_operation_id=$1 WHERE checkout_id=$2`, op.ID, c.ID)
		if err != nil {
			return err
		}
		c.LastOperationID, c.LastOperationKind, c.LastOperationState = op.ID, kind, string(photostore.StorageOperationQueued)
		return err
	})
	return c, op, err
}

func (s *Store) FinishPhotoCheckoutOperation(ctx context.Context, c photostore.PhotoCheckout, state photostore.StorageOperationState, receipt, failure string) error {
	return s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		var progress struct {
			Files int64 `json:"files"`
		}
		if err := json.Unmarshal([]byte(receipt), &progress); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE storage_operations SET completed_objects=CASE WHEN $1 THEN total_objects ELSE $2 END WHERE operation_id=$3`, state == StorageOperationCompleted, progress.Files, c.LastOperationID); err != nil {
			return err
		}
		if err := finishStorageOperationTx(ctx, tx, c.LastOperationID, state, receipt, failure, corestore.Now().Add(30*24*time.Hour)); err != nil {
			return err
		}
		return photostore.RetireRequestedCheckoutTx(ctx, tx, c.ID)
	})
}
