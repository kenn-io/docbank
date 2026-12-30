package store

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"time"
)

// CreatePhotoCheckout freezes all bases and the local operation in one
// transaction. It resolves the selection before taking the write lock, because
// a full-library selection can take seconds, then verifies the resolved bases
// still exist. If pruning or purging removed one in between, it resolves again
// under the write lock.
func (s *Store) CreatePhotoCheckout(ctx context.Context, selection photostore.PhotoCheckoutSelection, destination, identity string, byteLimit int64) (photostore.PhotoCheckout, StorageOperation, photostore.PhotoCheckoutEstimate, error) {
	if byteLimit < 0 {
		return photostore.PhotoCheckout{}, StorageOperation{}, photostore.PhotoCheckoutEstimate{}, fmt.Errorf("%w: byte_limit must be nonnegative", photostore.ErrInvalidPhotoCheckout)
	}
	if selection.All && byteLimit == 0 {
		return photostore.PhotoCheckout{}, StorageOperation{}, photostore.PhotoCheckoutEstimate{}, fmt.Errorf("%w: all requires a positive byte_limit", photostore.ErrInvalidPhotoCheckout)
	}
	var entries []photostore.PhotoCheckoutEntry
	var estimate photostore.PhotoCheckoutEstimate
	if err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		var err error
		entries, estimate, err = s.CheckoutEntriesTx(ctx, tx, selection)
		return err
	}); err != nil {
		return photostore.PhotoCheckout{}, StorageOperation{}, photostore.PhotoCheckoutEstimate{}, err
	}
	checkout, operation, estimate, err := s.InsertPhotoCheckout(ctx, selection, destination, identity, byteLimit, func(*sql.Tx) ([]photostore.PhotoCheckoutEntry, photostore.PhotoCheckoutEstimate, error) {
		return entries, estimate, nil
	})
	if errors.Is(err, photostore.ErrPhotoCheckoutSelectionStale) {
		checkout, operation, estimate, err = s.InsertPhotoCheckout(ctx, selection, destination, identity, byteLimit, func(tx *sql.Tx) ([]photostore.PhotoCheckoutEntry, photostore.PhotoCheckoutEstimate, error) {
			return s.CheckoutEntriesTx(ctx, tx, selection)
		})
	}
	return checkout, operation, estimate, err
}

func (s *Store) InsertPhotoCheckout(ctx context.Context, selection photostore.PhotoCheckoutSelection, destination, identity string, byteLimit int64, resolve func(*sql.Tx) ([]photostore.PhotoCheckoutEntry, photostore.PhotoCheckoutEstimate, error)) (photostore.PhotoCheckout, StorageOperation, photostore.PhotoCheckoutEstimate, error) {
	var checkout photostore.PhotoCheckout
	var operation StorageOperation
	var estimate photostore.PhotoCheckoutEstimate
	err := s.WithLogicalTx(ctx, func(tx *sql.Tx) error {
		entries, resolved, err := resolve(tx)
		estimate = resolved
		if err != nil {
			return err
		}
		if byteLimit > 0 && estimate.Bytes > byteLimit {
			return fmt.Errorf("%w: selected bytes exceed byte_limit", photostore.ErrInvalidPhotoCheckout)
		}
		id, err := corestore.NewUUIDv4()
		if err != nil {
			return err
		}
		request, err := json.Marshal(struct {
			CheckoutID string `json:"checkout_id"`
		}{id})
		if err != nil {
			return err
		}
		input := localOperationCreate(processingstore.StorageOperationKindPhotoCheckout, string(request))
		input.TotalObjects = estimate.Files
		operation, err = createStorageOperationTx(ctx, tx, input)
		if err != nil {
			return err
		}
		encoded, err := json.Marshal(selection)
		if err != nil {
			return err
		}
		skipped, err := json.Marshal(estimate.SkippedPhotos)
		if err != nil {
			return err
		}
		checkout = photostore.PhotoCheckout{SkippedPhotos: estimate.SkippedPhotos, SkippedPhotoCount: estimate.SkippedPhotoCount, ID: id, Selection: selection, ByteLimit: byteLimit, CreatedAt: corestore.NowRFC3339(), Destination: destination, OperationID: operation.ID, State: "queued", LastOperationKind: processingstore.StorageOperationKindPhotoCheckout, LastOperationState: string(photostore.StorageOperationQueued), DestinationReserved: true, DestinationIdentity: identity}
		if checkout.SkippedPhotos == nil {
			checkout.SkippedPhotos = []photostore.PhotoCheckoutSkip{}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO photo_checkouts(checkout_id,selection_json,skipped_photos_json,skipped_photo_count,byte_limit,created_at,destination,operation_id,state,destination_reserved,destination_identity) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,1,$10)`, id, string(encoded), string(skipped), estimate.SkippedPhotoCount, byteLimit, checkout.CreatedAt, destination, operation.ID, checkout.State, identity); err != nil {
			return err
		}
		insert, err := tx.PrepareContext(ctx, `INSERT INTO photo_checkout_entries(checkout_id,file_id,asset_id,version_id,blob_hash,size,relative_path,sidecar_of_file_id) VALUES($1,$2,$3,$4,$5,$6,$7,$8)`)
		if err != nil {
			return err
		}
		defer func() { _ = insert.Close() }()
		for _, e := range entries {
			if _, err := insert.ExecContext(ctx, id, e.FileID, e.AssetID, e.VersionID, e.Hash, e.Size, e.Path, e.SidecarOfID); err != nil {
				return err
			}
		}
		var stale bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM photo_checkout_entries e LEFT JOIN content_versions v ON v.version_id=e.version_id LEFT JOIN photo_files f ON f.file_id=e.file_id
 WHERE e.checkout_id=$1 AND (v.version_id IS NULL OR f.file_id IS NULL OR v.node_id<>f.node_id))`, id).Scan(&stale); err != nil {
			return err
		}
		if stale {
			return photostore.ErrPhotoCheckoutSelectionStale
		}
		return nil
	})
	return checkout, operation, estimate, err
}

func (s *Store) FinishPhotoCheckout(ctx context.Context, id, operationID string, state photostore.StorageOperationState, receipt, failure string, retention time.Time) error {
	return s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE photo_checkout_entries SET base_held=1 WHERE checkout_id=$1 AND (published=1 OR file_id=(SELECT cursor FROM storage_operations WHERE operation_id=$2))`, id, operationID); err != nil {
			return err
		}
		if err := finishStorageOperationTx(ctx, tx, operationID, state, receipt, failure, retention); err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `UPDATE photo_checkouts SET state=$1,error=$2,retention_released=$3,destination_reserved=$4 WHERE checkout_id=$5 AND operation_id=$6`, string(state), boundedStorageOperationError(failure), corestore.BoolInt(state == StorageOperationFailed || state == StorageOperationCancelled), corestore.BoolInt(state != StorageOperationFailed && state != StorageOperationCancelled), id, operationID)
		if err := photostore.RequireOneStorageOperationRow(result, err, operationID, "finishing checkout"); err != nil {
			return err
		}
		return photostore.RetireRequestedCheckoutTx(ctx, tx, id)
	})
}
