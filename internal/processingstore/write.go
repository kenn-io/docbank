package processingstore

import (
	"context"
	"database/sql"
	"fmt"

	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/vaultrecord"
)

func (s *Processing) CreateFileTx(
	ctx context.Context, tx *sql.Tx, parentID int64, name, blobHash string, size int64, mimeType string,
	physical ...corestore.BlobPhysical,
) (corestore.Node, corestore.ContentVersion, error) {
	operation, err := corestore.NewContentVersionOperation()
	if err != nil {
		return corestore.Node{}, corestore.ContentVersion{}, err
	}
	created, version, err := s.CreateFileWithOperationTx(
		ctx, tx, parentID, name, blobHash, size, mimeType, operation, physical...,
	)
	return created, version, err
}

func (s *Processing) CreateFileWithOperationTx(
	ctx context.Context, tx *sql.Tx, parentID int64, name, blobHash string, size int64, mimeType string,
	operation corestore.ContentVersionOperation, physical ...corestore.BlobPhysical,
) (corestore.Node, corestore.ContentVersion, error) {
	if err := corestore.ValidateUTF8Field("content MIME type", mimeType); err != nil {
		return corestore.Node{}, corestore.ContentVersion{}, err
	}
	if _, err := corestore.LiveDirTx(ctx, tx, parentID); err != nil {
		return corestore.Node{}, corestore.ContentVersion{}, err
	}
	if err := s.EnsureBlobTx(ctx, tx, blobHash, size, physical...); err != nil {
		return corestore.Node{}, corestore.ContentVersion{}, err
	}
	id, err := s.InsertNodeTx(ctx, tx, parentID, name, vaultrecord.NodeKindFile, &operation.VersionID, operation.RecordedAt)
	if s.IsUniqueViolation(err) {
		return corestore.Node{}, corestore.ContentVersion{}, fmt.Errorf(
			"creating file %q under node %d: %w", name, parentID, corestore.ErrExists)
	}
	if err != nil {
		return corestore.Node{}, corestore.ContentVersion{}, fmt.Errorf(
			"creating file %q under node %d: %w", name, parentID, err)
	}
	var recordedMIME *string
	if mimeType != "" {
		recordedMIME = &mimeType
	}
	if err := InsertContentVersionTx(ctx, tx, MetadataContentVersion{
		VersionID: operation.VersionID, NodeID: id, BlobHash: blobHash, Size: size, MIMEType: recordedMIME,
		RecordedAt: operation.RecordedAt, NodeRevision: 1, IntroducedOperationID: operation.OperationID,
		TransitionKind: "content_create",
	}, s.PostgresSchema != ""); err != nil {
		return corestore.Node{}, corestore.ContentVersion{}, fmt.Errorf(
			"recording initial content version for node %d: %w", id, err)
	}
	if err := s.PromoteContentBlobTx(ctx, tx, blobHash); err != nil {
		return corestore.Node{}, corestore.ContentVersion{}, err
	}
	if err := s.QueueVersionTextTx(ctx, tx, operation.VersionID, blobHash, mimeType, size); err != nil {
		return corestore.Node{}, corestore.ContentVersion{}, err
	}
	if err := corestore.BumpRevisionTx(ctx, tx, parentID, operation.RecordedAt); err != nil {
		return corestore.Node{}, corestore.ContentVersion{}, err
	}
	created, err := corestore.NodeByIDTx(ctx, tx, id)
	if err != nil {
		return corestore.Node{}, corestore.ContentVersion{}, err
	}
	version, err := corestore.ScanContentVersion(tx.QueryRowContext(ctx,
		`SELECT `+corestore.ContentVersionCols+` FROM content_versions WHERE version_id=$1`, operation.VersionID,
	))
	if err != nil {
		return corestore.Node{}, corestore.ContentVersion{}, err
	}
	if err := s.RefreshNodePhotoWorkTx(ctx, tx, created, nil); err != nil {
		return corestore.Node{}, corestore.ContentVersion{}, err
	}
	return created, version, nil
}

// CreateFileWithReceiptTx preserves ordinary audited creation when a domain
// operation publishes several files in one transaction.
func (s *Processing) CreateFileWithReceiptTx(
	ctx context.Context, tx *sql.Tx, parentID int64, name, blobHash string,
	size int64, mimeType string, physical ...corestore.BlobPhysical,
) (corestore.ContentWriteReceipt, error) {
	var receipt corestore.ContentWriteReceipt
	active, err := corestore.AuditAuthorityActiveTx(ctx, tx)
	if err != nil {
		return corestore.ContentWriteReceipt{}, err
	}
	if !active {
		receipt.Node, receipt.Version, err = s.CreateFileTx(
			ctx, tx, parentID, name, blobHash, size, mimeType, physical...,
		)
	} else {
		priorParent, err := corestore.LiveDirTx(ctx, tx, parentID)
		if err != nil {
			return corestore.ContentWriteReceipt{}, err
		}
		authority, scopes, _, err := s.LoadAuditedNodeAuthority(ctx, tx, parentID)
		if err != nil {
			return corestore.ContentWriteReceipt{}, err
		}
		operation, err := corestore.NewContentVersionOperation()
		if err != nil {
			return corestore.ContentWriteReceipt{}, err
		}
		receipt.Node, receipt.Version, err = s.CreateFileWithOperationTx(
			ctx, tx, parentID, name, blobHash, size, mimeType, operation, physical...,
		)
		if err != nil {
			return corestore.ContentWriteReceipt{}, err
		}
		resultingParent, err := corestore.NodeByIDTx(ctx, tx, parentID)
		if err != nil {
			return corestore.ContentWriteReceipt{}, err
		}
		if err := s.PersistAuditedNodeCreation(ctx, tx, authority, scopes,
			priorParent, resultingParent, receipt.Node, receipt.Version, operation.OperationID,
			operation.RecordedAt, nil); err != nil {
			return corestore.ContentWriteReceipt{}, err
		}
	}
	if err != nil {
		return corestore.ContentWriteReceipt{}, err
	}
	receipt.Physical, err = corestore.AuthorizedPhysicalContentTx(ctx, tx, blobHash)
	if err != nil {
		return corestore.ContentWriteReceipt{}, err
	}
	return receipt, nil
}
