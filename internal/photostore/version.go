package photostore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/vaultrecord"
)

// ReplaceContent installs one already-durable blob as a file's new immutable
// head. Unless ifRev is UnconditionalRev, the node must still be at ifRev;
// version creation, pointer replacement, and the node revision bump commit as
// one transaction.
func (s *Photos) ReplaceContent(
	ctx context.Context, nodeID, ifRev int64, blobHash string, size int64, mimeType string,
	physical ...corestore.BlobPhysical,
) (corestore.Node, corestore.ContentVersion, error) {
	receipt, err := s.ReplaceContentWithReceipt(
		ctx, nodeID, ifRev, blobHash, size, mimeType, physical...,
	)
	return receipt.Node, receipt.Version, err
}

// ReplaceContentWithReceipt installs a new immutable head and returns its
// complete authority from the committing transaction.
func (s *Photos) ReplaceContentWithReceipt(
	ctx context.Context, nodeID, ifRev int64, blobHash string, size int64, mimeType string,
	physical ...corestore.BlobPhysical,
) (corestore.ContentWriteReceipt, error) {
	if size < 0 {
		return corestore.ContentWriteReceipt{}, errors.New("content size must not be negative")
	}
	if err := corestore.ValidateUTF8Field("content MIME type", mimeType); err != nil {
		return corestore.ContentWriteReceipt{}, err
	}
	var receipt corestore.ContentWriteReceipt
	err := s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		n, err := corestore.NodeByIDTx(ctx, tx, nodeID)
		if err != nil {
			return err
		}
		receipt.Node, receipt.Version, err = s.ReplaceContentTx(
			ctx, tx, n, ifRev, blobHash, size, mimeType, physical...,
		)
		if err != nil {
			return err
		}
		receipt.Physical, err = corestore.AuthorizedPhysicalContentTx(ctx, tx, blobHash)
		return err
	})
	if err != nil {
		return corestore.ContentWriteReceipt{}, err
	}
	return receipt, nil
}

// ConfirmIngestedContentWithReceipt is the idempotent completion path for an
// embedded immutable create with provenance. It succeeds only when the
// existing node has the same content authority and an active matching source
// fact, so a retry cannot silently claim evidence that was never recorded.
func (s *Photos) ConfirmIngestedContentWithReceipt(
	ctx context.Context, nodeID, ifRev int64, blobHash string, size int64, mimeType,
	sourceKind, sourceDescription, sourceReference, sourceModifiedAt string,
	physical ...corestore.BlobPhysical,
) (corestore.ContentWriteReceipt, error) {
	if size < 0 {
		return corestore.ContentWriteReceipt{}, errors.New("content size must not be negative")
	}
	if err := corestore.ValidateUTF8Field("content MIME type", mimeType); err != nil {
		return corestore.ContentWriteReceipt{}, err
	}
	if err := validateProvenanceSourceFields(
		sourceKind, sourceDescription, sourceReference, sourceModifiedAt,
	); err != nil {
		return corestore.ContentWriteReceipt{}, err
	}
	storedSourceKind := vaultrecord.CallerSuppliedSourceKindPrefix + sourceKind
	var receipt corestore.ContentWriteReceipt
	err := s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		n, err := corestore.NodeByIDTx(ctx, tx, nodeID)
		if err != nil {
			return err
		}
		receipt, err = s.ConfirmContentWithReceiptTx(
			ctx, tx, n, ifRev, blobHash, size, mimeType, physical...,
		)
		if err != nil {
			return err
		}
		matched, err := activeProvenanceMatchesTx(
			ctx, tx, nodeID, storedSourceKind, sourceDescription,
			sourceReference, sourceModifiedAt,
		)
		if err != nil {
			return err
		}
		if !matched {
			return fmt.Errorf("node %d: %w", nodeID, corestore.ErrProvenanceMismatch)
		}
		return nil
	})
	if err != nil {
		return corestore.ContentWriteReceipt{}, err
	}
	return receipt, nil
}

// ReplaceContentForIngest applies a logical operational import to an existing
// file. A changed head and its collection membership commit together; an
// identical head records only the new observation and reports changed=false.
func (s *Photos) ReplaceContentForIngest(
	ctx context.Context, run IngestRun, nodeID, ifRev int64,
	blobHash string, size int64, mimeType, originalPath, originalMtime string,
	physical ...corestore.BlobPhysical,
) (corestore.ContentWriteReceipt, bool, error) {
	var receipt corestore.ContentWriteReceipt
	var changed bool
	err := s.WithIngestTx(ctx, run, func(tx *sql.Tx) error {
		var err error
		receipt, changed, err = s.ReplaceContentForIngestTx(ctx, tx, run, nodeID, ifRev,
			blobHash, size, mimeType, originalPath, originalMtime, physical...)
		return err
	})
	if err != nil {
		return corestore.ContentWriteReceipt{}, false, err
	}
	return receipt, changed, nil
}

func (s *Photos) ReplaceContentForIngestTx(
	ctx context.Context, tx *sql.Tx, run IngestRun, nodeID, ifRev int64,
	blobHash string, size int64, mimeType, originalPath, originalMtime string,
	physical ...corestore.BlobPhysical,
) (corestore.ContentWriteReceipt, bool, error) {
	if size < 0 {
		return corestore.ContentWriteReceipt{}, false, errors.New("content size must not be negative")
	}
	if err := corestore.ValidateUTF8Field("content MIME type", mimeType); err != nil {
		return corestore.ContentWriteReceipt{}, false, err
	}
	if err := ValidateIngestRecord(run.Record); err != nil {
		return corestore.ContentWriteReceipt{}, false, fmt.Errorf("validating ingest run: %w", err)
	}
	if err := RequireOperationalIngestRun(run); err != nil {
		return corestore.ContentWriteReceipt{}, false, err
	}
	var recordedMtime *string
	if originalMtime != "" {
		recordedMtime = &originalMtime
	}
	fact := corestore.MetadataProvenance{
		Type: vaultrecord.MetadataProvenanceType, NodeID: nodeID, IngestID: run.ID(),
		OriginalPath: originalPath, OriginalMTime: recordedMtime,
	}
	if err := validateProvenanceFields(fact); err != nil {
		return corestore.ContentWriteReceipt{}, false, fmt.Errorf("validating ingest provenance: %w", err)
	}
	identity, err := corestore.ProvenanceIdentity(fact)
	if err != nil {
		return corestore.ContentWriteReceipt{}, false, fmt.Errorf("identifying ingest observation: %w", err)
	}
	fact.Identity = identity
	var receipt corestore.ContentWriteReceipt
	prior, err := corestore.NodeByIDTx(ctx, tx, nodeID)
	if err != nil {
		return corestore.ContentWriteReceipt{}, false, err
	}
	sameContent := prior.BlobHash == blobHash && prior.Size == size
	if sameContent {
		receipt, err = s.ConfirmContentWithReceiptTx(
			ctx, tx, prior, ifRev, blobHash, size, prior.MimeType, physical...,
		)
	} else {
		receipt.Node, receipt.Version, err = s.ReplaceContentTx(
			ctx, tx, prior, ifRev, blobHash, size, mimeType, physical...,
		)
	}
	if err != nil {
		return corestore.ContentWriteReceipt{}, false, err
	}
	if sameContent && run.InitialLabel == nil {
		match, err := s.latestIngestObservationMatchesTx(ctx, tx, nodeID, run, originalPath, originalMtime, receipt.Node.CurrentVersionID)
		if err != nil {
			return corestore.ContentWriteReceipt{}, false, err
		}
		if match {
			return receipt, false, nil
		}
	}
	ingestAdded, err := s.EnsureIngestRunForMutationTx(ctx, tx, run)
	if err != nil {
		return corestore.ContentWriteReceipt{}, false, err
	}
	receipt.Node, err = s.ObserveOperationalIngestTx(
		ctx, tx, run, receipt.Node, fact, ingestAdded, receipt.Node.CurrentVersionID,
	)
	if err != nil {
		return corestore.ContentWriteReceipt{}, false, err
	}
	receipt.Physical, err = corestore.AuthorizedPhysicalContentTx(ctx, tx, blobHash)
	if err != nil {
		return corestore.ContentWriteReceipt{}, false, err
	}
	return receipt, !sameContent, nil
}

// SyncWatchedContent resolves a watched source's stable node and compares the
// incoming bytes with the last bytes accepted from that source. The source
// cursor is deliberately independent of the node's selected version: a manual
// edit or revert must survive daemon restart when the source did not change.
func (s *Photos) SyncWatchedContent(
	ctx context.Context, watchName, sourceRef, blobHash string, size int64, mimeType string, queue bool,
	physical ...corestore.BlobPhysical,
) (corestore.Node, corestore.ContentVersion, bool, error) {
	if err := ValidateWatchSourceRecord(MetadataWatchSource{
		Type: MetadataWatchSourceType, WatchName: watchName, SourceRef: sourceRef,
		NodeID: 1, BlobHash: blobHash, Size: size,
	}); err != nil {
		return corestore.Node{}, corestore.ContentVersion{}, false, err
	}
	if err := corestore.ValidateUTF8Field("content MIME type", mimeType); err != nil {
		return corestore.Node{}, corestore.ContentVersion{}, false, err
	}
	var (
		updated corestore.Node
		version corestore.ContentVersion
		changed bool
	)
	err := s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		cursor, n, err := corestore.WatchTargetTx(ctx, tx, watchName, sourceRef, s.PostgresSchema != "")
		if err != nil {
			return err
		}
		if cursor.Matches(blobHash, size) {
			if err := s.EnsureBlobTx(ctx, tx, blobHash, size, physical...); err != nil {
				return fmt.Errorf("reconciling unchanged watched content: %w", err)
			}
			if n.BlobHash != blobHash {
				if _, err := corestore.RequirePhysicalAuthorityTx(ctx, tx, n.BlobHash); err != nil {
					return fmt.Errorf("checking unchanged watched content: %w", err)
				}
			}
			updated = n
			return nil
		}
		if n.BlobHash == blobHash && n.Size == size {
			if err := s.EnsureBlobTx(ctx, tx, blobHash, size, physical...); err != nil {
				return fmt.Errorf("checking unchanged watched content: %w", err)
			}
			updated = n
			return corestore.UpdateWatchSourceTx(ctx, tx, watchName, sourceRef, blobHash, size, s.PostgresSchema != "", false, "")
		}
		updated, version, err = s.ReplaceContentTx(
			ctx, tx, n, corestore.UnconditionalRev, blobHash, size, mimeType, physical...,
		)
		if err != nil {
			return err
		}
		if err := corestore.UpdateWatchSourceTx(ctx, tx, watchName, sourceRef, blobHash, size, s.PostgresSchema != "", queue, version.ID); err != nil {
			return err
		}
		changed = true
		return nil
	})
	if err != nil {
		return corestore.Node{}, corestore.ContentVersion{}, false, err
	}
	return updated, version, changed, nil
}

func (s *Photos) ReplaceContentTx(
	ctx context.Context, tx *sql.Tx, n corestore.Node, ifRev int64,
	blobHash string, size int64, mimeType string, physical ...corestore.BlobPhysical,
) (corestore.Node, corestore.ContentVersion, error) {
	if err := corestore.ValidateContentReplacementTarget(n, ifRev); err != nil {
		return corestore.Node{}, corestore.ContentVersion{}, err
	}
	audited, err := corestore.AuditAuthorityActiveTx(ctx, tx)
	if err != nil {
		return corestore.Node{}, corestore.ContentVersion{}, err
	}
	if audited {
		return installAuditedContentVersionTx(
			ctx, tx, s, n, blobHash, size, mimeType, "content_replace", nil, physical...,
		)
	}
	if err := s.EnsureBlobTx(ctx, tx, blobHash, size, physical...); err != nil {
		return corestore.Node{}, corestore.ContentVersion{}, err
	}
	return s.InstallContentVersionTx(
		ctx, tx, n, blobHash, size, mimeType, "content_replace", nil,
	)
}

// RevertContent creates a new immutable head with the exact content authority
// and media type of sourceVersionID. It records the source identity rather than
// rewinding the node or changing any historical row.
func (s *Photos) RevertContent(
	ctx context.Context, nodeID, ifRev int64, sourceVersionID string,
) (corestore.Node, corestore.ContentVersion, corestore.ContentVersion, error) {
	if err := corestore.ValidateUUIDv4(sourceVersionID); err != nil {
		return corestore.Node{}, corestore.ContentVersion{}, corestore.ContentVersion{},
			fmt.Errorf("content version %q: %w", sourceVersionID, corestore.ErrNotFound)
	}
	var (
		updated corestore.Node
		version corestore.ContentVersion
		source  corestore.ContentVersion
	)
	err := s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		n, err := corestore.NodeByIDTx(ctx, tx, nodeID)
		if err != nil {
			return err
		}
		if err := corestore.ValidateContentReplacementTarget(n, ifRev); err != nil {
			return err
		}
		source, err = corestore.ScanContentVersion(tx.QueryRowContext(ctx,
			`SELECT `+corestore.ContentVersionCols+` FROM content_versions WHERE version_id = $1`, sourceVersionID))
		if err != nil {
			return fmt.Errorf("content version %q: %w", sourceVersionID, err)
		}
		if source.NodeID != nodeID {
			return fmt.Errorf("content version %s belongs to node %d, not node %d: %w",
				source.ID, source.NodeID, nodeID, corestore.ErrVersionNodeMismatch)
		}
		if source.ID == n.CurrentVersionID {
			return fmt.Errorf("content version %s is the current head of node %d: %w",
				source.ID, nodeID, corestore.ErrVersionAlreadyCurrent)
		}
		if source.NodeRevision >= n.Revision+1 {
			return fmt.Errorf("source version %s revision %d is not older than node %d next revision %d",
				source.ID, source.NodeRevision, nodeID, n.Revision+1)
		}
		catalogSize, err := corestore.RequirePhysicalAuthorityTx(ctx, tx, source.BlobHash)
		if err != nil {
			return fmt.Errorf("checking source blob %s: %w", source.BlobHash, err)
		}
		if catalogSize != source.Size {
			return fmt.Errorf("source version %s records %d bytes but blob %s records %d",
				source.ID, source.Size, source.BlobHash, catalogSize)
		}
		audited, err := corestore.AuditAuthorityActiveTx(ctx, tx)
		if err != nil {
			return err
		}
		if audited {
			updated, version, err = installAuditedContentVersionTx(
				ctx, tx, s, n, source.BlobHash, source.Size, source.MimeType,
				"content_revert", &source.ID,
			)
			return err
		}
		updated, version, err = s.InstallContentVersionTx(
			ctx, tx, n, source.BlobHash, source.Size, source.MimeType, "content_revert", &source.ID,
		)
		return err
	})
	if err != nil {
		return corestore.Node{}, corestore.ContentVersion{}, corestore.ContentVersion{}, err
	}
	return updated, version, source, nil
}

func (s *Photos) InstallContentVersionTx(
	ctx context.Context, tx *sql.Tx, n corestore.Node, blobHash string, size int64, mimeType, transitionKind string,
	sourceVersionID *string,
) (corestore.Node, corestore.ContentVersion, error) {
	operation, err := corestore.NewContentVersionOperation()
	if err != nil {
		return corestore.Node{}, corestore.ContentVersion{}, err
	}
	return s.installContentVersionWithOperationTx(
		ctx, tx, n, blobHash, size, mimeType, transitionKind, sourceVersionID, operation,
	)
}

func (s *Photos) installContentVersionWithOperationTx(
	ctx context.Context, tx *sql.Tx, n corestore.Node, blobHash string, size int64, mimeType, transitionKind string,
	sourceVersionID *string, operation corestore.ContentVersionOperation,
) (corestore.Node, corestore.ContentVersion, error) {
	newRevision := n.Revision + 1
	var recordedMIME *string
	if mimeType != "" {
		recordedMIME = &mimeType
	}
	if err := processingstore.InsertContentVersionTx(ctx, tx, processingstore.MetadataContentVersion{
		VersionID: operation.VersionID, NodeID: n.ID, BlobHash: blobHash, Size: size, MIMEType: recordedMIME,
		RecordedAt: operation.RecordedAt, NodeRevision: newRevision, IntroducedOperationID: operation.OperationID,
		TransitionKind: transitionKind, SourceVersionID: sourceVersionID,
	}, s.PostgresSchema != ""); err != nil {
		return corestore.Node{}, corestore.ContentVersion{}, fmt.Errorf(
			"recording %s content version for node %d: %w", transitionKind, n.ID, err)
	}
	if err := s.PromoteContentBlobTx(ctx, tx, blobHash); err != nil {
		return corestore.Node{}, corestore.ContentVersion{}, err
	}
	if err := s.QueueVersionTextTx(ctx, tx, operation.VersionID, blobHash, mimeType, size); err != nil {
		return corestore.Node{}, corestore.ContentVersion{}, err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE nodes SET current_version_id = $1, revision = $2, modified_at = $3 WHERE id = $4`,
		operation.VersionID, newRevision, operation.RecordedAt, n.ID); err != nil {
		return corestore.Node{}, corestore.ContentVersion{}, fmt.Errorf(
			"installing %s content version for node %d: %w", transitionKind, n.ID, err)
	}
	if err := corestore.InvalidateVectorMembershipTx(ctx, tx, s.PostgresSchema != "", `SELECT vector_space_id FROM embedding_heads
	 WHERE content_version_id IN ($1,$2)`, n.CurrentVersionID, operation.VersionID); err != nil {
		return corestore.Node{}, corestore.ContentVersion{}, err
	}
	updated, err := corestore.NodeByIDTx(ctx, tx, n.ID)
	if err != nil {
		return corestore.Node{}, corestore.ContentVersion{}, err
	}
	if n.MimeType != updated.MimeType {
		if id, ok, err := photoAssetOwningNodeTx(ctx, tx, n.ID); err != nil {
			return corestore.Node{}, corestore.ContentVersion{}, err
		} else if ok {
			if err := s.RefreshPhotoDisplaysTx(ctx, tx, []string{id}, true); err != nil {
				return corestore.Node{}, corestore.ContentVersion{}, err
			}
		}
	}
	if err := s.RefreshPhotoTimelineTx(ctx, tx, n.ID); err != nil {
		return corestore.Node{}, corestore.ContentVersion{}, err
	}
	if err := s.RefreshNodePhotoWorkTx(ctx, tx, updated, &n); err != nil {
		return corestore.Node{}, corestore.ContentVersion{}, err
	}
	version, err := corestore.ScanContentVersion(tx.QueryRowContext(ctx,
		`SELECT `+corestore.ContentVersionCols+` FROM content_versions WHERE version_id = $1`, operation.VersionID))
	if err != nil {
		return corestore.Node{}, corestore.ContentVersion{}, err
	}
	if err := corestore.RecordVaultChangesTx(ctx, tx, "version_added", n.ID); err != nil {
		return corestore.Node{}, corestore.ContentVersion{}, err
	}
	return updated, version, nil
}
