package store

import (
	"context"
	"database/sql"
	"fmt"

	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/query"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/vaultrecord"
)

// BeginIngest prepares an authority-free ingest run. Its metadata is inserted
// atomically with the first file that actually imports, so audited vaults never
// contain a run whose provenance was committed in a separate transaction.
func (s *Store) BeginIngest(ctx context.Context, sourceKind, sourceDesc string) (photostore.IngestRun, error) {
	return s.BeginIngestWithLabel(ctx, sourceKind, sourceDesc, nil)
}

// BeginIngestWithLabel prepares an authority-free ingest run carrying an
// optional initial collection label. The run and label publish atomically with
// its first committed document observation.
func (s *Store) BeginIngestWithLabel(
	ctx context.Context, sourceKind, sourceDesc string, label *string,
) (photostore.IngestRun, error) {
	normalizedValue, hasLabel, err := querystore.NormalizeOptionalCollectionLabel(label)
	if err != nil {
		return photostore.IngestRun{}, err
	}
	if hasLabel && query.IsEmbeddedSourceKind(sourceKind) {
		return photostore.IngestRun{}, fmt.Errorf(
			"%w: caller-supplied provenance cannot define a collection label",
			querystore.ErrInvalidCollectionLabel,
		)
	}
	run, err := s.BeginIngestRun(ctx, sourceKind, sourceDesc, sourceKind == "watch")
	if err != nil {
		return photostore.IngestRun{}, err
	}
	if hasLabel {
		run.InitialLabel = &normalizedValue
	}
	return run, nil
}

// FindUploadedFile finds an existing upload without changing vault authority.
func (s *Store) FindUploadedFile(ctx context.Context, parentID int64, name, hash string, size int64) (corestore.Node, bool, error) {
	name, err := vaultrecord.NormalizeName(name)
	if err != nil {
		return corestore.Node{}, false, err
	}
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return corestore.Node{}, false, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := corestore.LiveDirTx(ctx, tx, parentID); err != nil {
		return corestore.Node{}, false, err
	}
	id, err := photostore.FindIngestMatchTx(ctx, tx, parentID, name, hash, "upload", "")
	if err != nil || id == 0 {
		return corestore.Node{}, false, err
	}
	node, err := corestore.NodeByIDTx(ctx, tx, id)
	if err != nil {
		return corestore.Node{}, false, err
	}
	if node.Size != size {
		return corestore.Node{}, false, nil
	}
	return node, true, nil
}

// IngestFile imports one already-durable blob as a node under parentID,
// applying the idempotency rule and recording provenance. Returns
// added=false when the content is already present under a candidate name.
func (s *Store) IngestFile(ctx context.Context, run photostore.IngestRun, parentID int64, name, blobHash string, size int64, mimeType, originalPath, originalMtime string, physical ...corestore.BlobPhysical) (corestore.Node, bool, error) {
	receipt, added, _, err := s.ingestFile(ctx, run, parentID, name, blobHash, size, mimeType,
		originalPath, originalMtime, photostore.IngestFileOptions{}, physical...)
	return receipt.Node, added, err
}

// IngestFilePlanned publishes missing directories and an ordinary import together.
func (s *Store) IngestFilePlanned(ctx context.Context, run photostore.IngestRun, plan photostore.IngestDirectoryPlan, name, blobHash string, size int64, mimeType, originalPath, originalMtime string, physical ...corestore.BlobPhysical) (corestore.Node, bool, error) {
	receipt, added, _, err := s.ingestFile(ctx, run, 0, name, blobHash, size, mimeType, originalPath, originalMtime, photostore.IngestFileOptions{DirectoryPlan: &plan}, physical...)
	return receipt.Node, added, err
}

// IngestFileExact creates a new document and never adopts an existing node.
// A taken name returns ErrExists, unless a document from the same watch holds
// it. The new document then gets a numbered suffix.
func (s *Store) IngestFileExact(ctx context.Context, run photostore.IngestRun, parentID int64, name, blobHash string, size int64, mimeType, originalPath, originalMtime string, physical ...corestore.BlobPhysical) (corestore.Node, error) {
	receipt, _, _, err := s.ingestFile(ctx, run, parentID, name, blobHash, size, mimeType,
		originalPath, originalMtime, photostore.IngestFileOptions{Exact: true}, physical...)
	return receipt.Node, err
}

// IngestFileExactTagged works like IngestFileExact and assigns existing tags atomically.
func (s *Store) IngestFileExactTagged(ctx context.Context, run photostore.IngestRun, parentID int64, name, blobHash string, size int64, mimeType, originalPath, originalMtime string, tags []string, queue bool, physical ...corestore.BlobPhysical) (corestore.Node, error) {
	receipt, _, _, err := s.ingestFile(ctx, run, parentID, name, blobHash, size, mimeType,
		originalPath, originalMtime, photostore.IngestFileOptions{Exact: true, Tags: tags, Queue: queue}, physical...)
	return receipt.Node, err
}

// IngestFileExactWithReceipt is the receipt-bearing form used by embedded
// immutable creation. File, version, provenance, ingest, and physical catalog
// authority commit in one metadata transaction.
func (s *Store) IngestFileExactWithReceipt(
	ctx context.Context, run photostore.IngestRun, parentID int64, name, blobHash string,
	size int64, mimeType, originalPath, originalMtime string, physical ...corestore.BlobPhysical,
) (corestore.ContentWriteReceipt, error) {
	receipt, _, _, err := s.ingestFile(ctx, run, parentID, name, blobHash, size, mimeType,
		originalPath, originalMtime, photostore.IngestFileOptions{Exact: true, CompleteReceipt: true}, physical...)
	return receipt, err
}

func (s *Store) ingestFile(
	ctx context.Context, run photostore.IngestRun, parentID int64, name, blobHash string,
	size int64, mimeType, originalPath, originalMtime string, options photostore.IngestFileOptions,
	physical ...corestore.BlobPhysical,
) (corestore.ContentWriteReceipt, bool, photostore.IngestDirectoryResolution, error) {
	var receipt corestore.ContentWriteReceipt
	var added bool
	var resolution photostore.IngestDirectoryResolution
	stored := false
	err := s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		var err error
		receipt, added, resolution, err = s.IngestFileTx(ctx, tx, run, parentID,
			name, blobHash, size, mimeType, originalPath, originalMtime, options, physical...)
		if err != nil || run.State == nil || run.Stored() {
			return err
		}
		return tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM ingests WHERE id=$1)`, run.ID()).Scan(&stored)
	})
	if err != nil {
		return corestore.ContentWriteReceipt{}, false, photostore.IngestDirectoryResolution{}, err
	}
	if stored {
		run.State.Stored.Store(true)
	}
	return receipt, added, resolution, nil
}
