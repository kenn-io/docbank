package photostore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"go.kenn.io/docbank/internal/canonical"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
)

// RetainSuppliedMedia records one successful local retention operation. The
// same source bytes reuse the existing source revision while a distinct
// caller occurrence keeps its own immutable authority.
func (s *Photos) RetainSuppliedMedia(
	ctx context.Context, request processingstore.MediaPublicationRequest,
) (processingstore.MediaPublicationReceipt, error) {
	if request.Operation.SourceID != request.SourceID || request.Operation.Verb != "submit_supplied_media" {
		return processingstore.MediaPublicationReceipt{}, processingstore.ErrMediaOperationConflict
	}
	if request.Occurrence.SourceID != request.SourceID || request.Occurrence.ID != "" ||
		request.Occurrence.SourceVersionID != "" {
		return processingstore.MediaPublicationReceipt{}, processingstore.ErrMediaOccurrenceConflict
	}
	if !canonical.IsSHA256Hex(request.SourceID) || !canonical.IsSHA256Hex(request.ContentVersion.BlobHash) {
		return processingstore.MediaPublicationReceipt{}, processingstore.ErrMediaSourceConflict
	}
	if err := processingstore.CanonicalJSONText(request.CaptureJSON, "media capture claim"); err != nil {
		return processingstore.MediaPublicationReceipt{}, processingstore.ErrMediaSourceConflict
	}
	if request.ProcessingProfile != "" {
		if err := processingstore.ValidateBoundedMediaText("media processing profile", request.ProcessingProfile, 128, false); err != nil {
			return processingstore.MediaPublicationReceipt{}, err
		}
		if !canonical.IsSHA256Hex(request.ProcessingProfileFingerprint) ||
			request.ProcessingPrincipal != request.ProcessingAuthorization.Principal ||
			request.ProcessingScope != request.ProcessingAuthorization.Scope ||
			request.ProcessingProfileFingerprint != request.ProcessingAuthorization.ProfileFingerprint ||
			request.ProcessingAuthorization.PriorAuthorization == nil {
			return processingstore.MediaPublicationReceipt{}, processingstore.ErrMediaOperationConflict
		}
		if _, err := processingstore.NormalizeConsentAuthority(request.ProcessingAuthorization); err != nil {
			return processingstore.MediaPublicationReceipt{}, err
		}
	} else if request.SuppliedInputID != "" || request.ProcessingPrincipal != "" ||
		request.ProcessingScope != "" || request.ProcessingProfileFingerprint != "" ||
		request.ProcessingAuthorization.PriorAuthorization != nil ||
		request.ProcessingAuthorization.Principal != "" {
		return processingstore.MediaPublicationReceipt{}, processingstore.ErrMediaOperationConflict
	}

	receiptJSON, err := s.WithMediaOperation(ctx, request.Operation, func(tx *sql.Tx) (string, error) {
		if request.ContentVersion.ID == "" {
			version, err := s.sealMediaContentTx(ctx, tx, request.VirtualPath, request.ContentVersion, request.Physical)
			if err != nil {
				return "", err
			}
			request.ContentVersion = version
		} else {
			node, err := corestore.NodeByIDTx(ctx, tx, request.ContentVersion.NodeID)
			if err != nil {
				return "", err
			}
			if node.TrashedAt != nil {
				root, err := trashRootTx(ctx, tx, node)
				if err != nil {
					return "", err
				}
				return "", fmt.Errorf("%w; run `docbank document restore id:%d`, then submit it again",
					processingstore.ErrMediaRecordingTrashed, root.ID)
			}
		}
		if err := s.EnsureSuppliedMediaSourceTx(ctx, tx, request.SourceID); err != nil {
			return "", err
		}
		var sourceVersionID string
		var revision int64
		err := tx.QueryRowContext(ctx, `SELECT source_version_id,revision FROM media_source_versions
			WHERE source_id=$1 AND content_version_id=$2
				AND revision=(SELECT MAX(revision) FROM media_source_versions WHERE source_id=$3)`, corestore.StoredString(s.PostgresSchema != "", request.SourceID), request.ContentVersion.ID, corestore.StoredString(s.PostgresSchema != "", request.SourceID)).Scan(&sourceVersionID, &revision)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return "", err
		}
		if errors.Is(err, sql.ErrNoRows) {
			if scanErr := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(revision),0) FROM media_source_versions WHERE source_id=$1`, corestore.StoredString(s.PostgresSchema != "", request.SourceID)).Scan(&revision); scanErr != nil {
				return "", scanErr
			}
			if revision != 0 {
				return "", processingstore.ErrMediaSourceConflict
			}
			sourceVersionID, err = corestore.NewUUIDv4()
			if err != nil {
				return "", err
			}
		}
		storedOccurrence, found, err := s.MediaOccurrenceByRevisionTx(ctx, tx,
			request.Occurrence.Principal, request.Occurrence.Ref, request.Occurrence.Revision)
		if err != nil {
			return "", err
		}
		occurrenceID := storedOccurrence.ID
		if !found {
			occurrenceID, err = corestore.NewUUIDv4()
			if err != nil {
				return "", err
			}
		}
		occurrence := request.Occurrence
		occurrence.ID = occurrenceID
		if revision != 0 {
			occurrence.SourceVersionID = sourceVersionID
		}
		if err := s.DeclareMediaOccurrenceTx(ctx, tx, occurrence); err != nil {
			return "", err
		}
		if revision == 0 {
			if err := s.PublishMediaSourceVersionTx(ctx, tx, processingstore.MediaSourceVersionInput{
				ID: sourceVersionID, SourceID: request.SourceID,
				ContentVersionID: request.ContentVersion.ID, CaptureJSON: request.CaptureJSON,
				Revision: 1, ExpectedHeadRevision: 0,
				BindOccurrenceIDs: []string{occurrenceID},
			}); err != nil {
				return "", err
			}
		}
		operationState, coverageState := processingstore.MediaOperationSucceeded, "unprocessed"
		if request.ProcessingProfile != "" {
			operationState, coverageState = processingstore.MediaOperationQueued, "pending"
		}
		receipt := processingstore.MediaPublicationReceipt{
			VaultUID: s.Vault, SourceID: request.SourceID, SourceVersionID: sourceVersionID,
			ContentVersionID: request.ContentVersion.ID, OccurrenceID: occurrenceID,
			OperationID: request.Operation.ID, CoverageState: coverageState, OperationState: operationState,
			ProcessingNodeID: request.ContentVersion.NodeID, ProcessingProfile: request.ProcessingProfile,
			SuppliedInputID: request.SuppliedInputID, ProcessingPrincipal: request.ProcessingPrincipal,
			ProcessingScope:              request.ProcessingScope,
			ProcessingProfileFingerprint: request.ProcessingProfileFingerprint,
			ProcessingAuthorization:      request.ProcessingAuthorization,
		}
		encoded, err := canonical.Marshal(receipt)
		return string(encoded), err
	})
	if err != nil {
		return processingstore.MediaPublicationReceipt{}, err
	}
	receipt, err := canonical.Decode[processingstore.MediaPublicationReceipt]([]byte(receiptJSON))
	if err != nil {
		return processingstore.MediaPublicationReceipt{}, fmt.Errorf("decoding retained media receipt: %w", err)
	}
	return receipt, nil
}
