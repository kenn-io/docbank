package photostore

import (
	"context"
	"database/sql"

	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/vaultrecord"
)

// CreateFileWithReceipt creates a file node and returns its complete committed
// content authority.
func (s *Photos) CreateFileWithReceipt(
	ctx context.Context, parentID int64, name, blobHash string, size int64, mimeType string,
	physical ...corestore.BlobPhysical,
) (corestore.ContentWriteReceipt, error) {
	name, err := vaultrecord.NormalizeName(name)
	if err != nil {
		return corestore.ContentWriteReceipt{}, err
	}
	var receipt corestore.ContentWriteReceipt
	err = s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		receipt, err = s.CreateFileWithReceiptTx(ctx, tx, parentID, name, blobHash, size, mimeType, physical...)
		if err == nil {
			err = s.EnrollNewPhotoFileTx(ctx, tx, receipt.Node)
		}
		return err
	})
	if err != nil {
		return corestore.ContentWriteReceipt{}, err
	}
	return receipt, nil
}

// CreateFile creates a file node pointing at an already-durable blob.
func (s *Photos) CreateFile(
	ctx context.Context, parentID int64, name, blobHash string, size int64, mimeType string,
	physical ...corestore.BlobPhysical,
) (corestore.Node, error) {
	receipt, err := s.CreateFileWithReceipt(
		ctx, parentID, name, blobHash, size, mimeType, physical...,
	)
	return receipt.Node, err
}
