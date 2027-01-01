package photostore

import (
	"context"
	"database/sql"
	"errors"
	"path"

	"go.kenn.io/docbank/internal/canonical"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/vaultrecord"
)

func (s *Photos) ImportMediaInputArtifact(
	ctx context.Context, request processingstore.MediaInputArtifactRequest,
) (processingstore.MediaPublicationReceipt, error) {
	if err := processingstore.ValidateMediaInputAuthority(request.Kind, request.Origin, request.Provider,
		request.Language, request.InputSHA); err != nil {
		return processingstore.MediaPublicationReceipt{}, err
	}
	if request.ByteLength < 1 || !path.IsAbs(request.VirtualPath) ||
		path.Clean(request.VirtualPath) != request.VirtualPath {
		return processingstore.MediaPublicationReceipt{}, processingstore.ErrMediaOperationConflict
	}
	receiptRaw, err := s.WithMediaOperation(ctx, request.Operation, func(tx *sql.Tx) (string, error) {
		var sourceID, sourceVersionID string
		var visible int
		if err := tx.QueryRowContext(ctx, `SELECT source_id,COALESCE(source_version_id,''),visible
			FROM media_occurrences WHERE occurrence_id=$1 AND caller_principal=$2`, corestore.StoredString(s.PostgresSchema != "", request.OccurrenceID), corestore.StoredString(s.PostgresSchema != "", request.Operation.Principal)).Scan(&sourceID, &sourceVersionID, &visible); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return "", corestore.ErrNotFound
			}
			return "", err
		}
		if visible == 0 || sourceID != request.Operation.SourceID || sourceVersionID == "" ||
			sourceVersionID != request.SourceVersionID {
			return "", corestore.ErrNotFound
		}
		versionID, err := s.retainMediaInputArtifactTx(ctx, tx, request, "")
		if err != nil {
			return "", err
		}
		// A trashed recording can still receive text, which belongs in the trash with it.
		if err := s.trashRecordingTextTx(ctx, tx, `input.input_id=$1`,
			corestore.StoredString(s.PostgresSchema != "", request.InputID)); err != nil {
			return "", err
		}
		receipt := processingstore.MediaPublicationReceipt{VaultUID: s.Vault, SourceID: sourceID,
			SourceVersionID: sourceVersionID, ContentVersionID: versionID,
			OccurrenceID: request.OccurrenceID, OperationID: request.Operation.ID,
			OperationState: processingstore.MediaOperationSucceeded, CoverageState: "unprocessed", SuppliedInputID: request.InputID}
		encoded, err := canonical.Marshal(receipt)
		return string(encoded), err
	})
	if err != nil {
		return processingstore.MediaPublicationReceipt{}, err
	}
	return canonical.Decode[processingstore.MediaPublicationReceipt]([]byte(receiptRaw))
}

// RecordMediaOccurrenceRevocation hides one occurrence and trashes the
// transcripts and captions that no other live recording uses.
func (s *Photos) RecordMediaOccurrenceRevocation(
	ctx context.Context, op processingstore.MediaOperation, occurrenceID, expectedRevision string,
) (processingstore.MediaPublicationReceipt, error) {
	return s.RevokeMediaOccurrence(ctx, op, occurrenceID, expectedRevision, func(tx *sql.Tx) error {
		return s.trashRecordingTextTx(ctx, tx, `input.occurrence_id=$1`,
			corestore.StoredString(s.PostgresSchema != "", occurrenceID))
	})
}

// RetainRemoteRecordingMedia binds one inspected original to a caller-visible
// remote occurrence and records the original as its first media input.
func (s *Photos) RetainRemoteRecordingMedia(
	ctx context.Context, request processingstore.MediaInputArtifactRequest,
) (processingstore.MediaPublicationReceipt, error) {
	if request.Operation.Verb != "import_recording_artifact" || request.Operation.SourceID == "" ||
		request.Kind != "media" || request.ByteLength < 1 ||
		!canonical.IsSHA256Hex(request.InputID) || !canonical.IsSHA256Hex(request.InputSHA) {
		return processingstore.MediaPublicationReceipt{}, processingstore.ErrMediaOperationConflict
	}
	if err := processingstore.ValidateMediaInputAuthority(request.Kind, request.Origin, request.Provider,
		request.Language, request.InputSHA); err != nil {
		return processingstore.MediaPublicationReceipt{}, err
	}
	if err := processingstore.ValidateBoundedMediaText("media input media type", request.MediaType, 128, false); err != nil ||
		!path.IsAbs(request.VirtualPath) || path.Clean(request.VirtualPath) != request.VirtualPath {
		return processingstore.MediaPublicationReceipt{}, processingstore.ErrMediaOperationConflict
	}
	receiptRaw, err := s.WithMediaOperation(ctx, request.Operation, func(tx *sql.Tx) (string, error) {
		var sourceID, sourceVersionID, sourceKind, captureJSON string
		var visible int
		err := tx.QueryRowContext(ctx, `SELECT o.source_id,COALESCE(o.source_version_id,''),o.visible,
			s.kind,o.message_json FROM media_occurrences o
			JOIN media_sources s ON s.source_id=o.source_id
			WHERE o.occurrence_id=$1 AND o.caller_principal=$2`, corestore.StoredString(s.PostgresSchema != "", request.OccurrenceID), corestore.StoredString(s.PostgresSchema != "", request.Operation.Principal)).Scan(
			&sourceID, &sourceVersionID, &visible, &sourceKind, &captureJSON)
		if errors.Is(err, sql.ErrNoRows) {
			return "", corestore.ErrNotFound
		}
		if err != nil {
			return "", err
		}
		if visible == 0 || sourceID != request.Operation.SourceID || sourceKind != "remote_recording" {
			return "", corestore.ErrNotFound
		}
		if request.SourceVersionID != "" && request.SourceVersionID != sourceVersionID {
			return "", corestore.ErrNotFound
		}

		var contentVersionID string
		if sourceVersionID != "" {
			var blobHash, mediaType string
			var sourceBytes int64
			err := tx.QueryRowContext(ctx, `SELECT v.content_version_id,c.blob_hash,c.size,
				COALESCE(c.mime_type,'') FROM media_source_versions v
				JOIN content_versions c ON c.version_id=v.content_version_id
				WHERE v.source_version_id=$1 AND v.source_id=$2`, corestore.StoredString(s.PostgresSchema != "", sourceVersionID), corestore.StoredString(s.PostgresSchema != "", sourceID)).Scan(
				&contentVersionID, &blobHash, &sourceBytes, &mediaType)
			if errors.Is(err, sql.ErrNoRows) {
				return "", corestore.ErrNotFound
			}
			if err != nil {
				return "", err
			}
			if blobHash != request.InputSHA || sourceBytes != request.ByteLength || mediaType != request.MediaType {
				return "", processingstore.ErrMediaSourceConflict
			}
		} else {
			err := tx.QueryRowContext(ctx, `SELECT v.source_version_id,v.content_version_id
				FROM media_source_versions v JOIN content_versions c
				ON c.version_id=v.content_version_id
				WHERE v.source_id=$1 AND c.blob_hash=$2 AND c.size=$3 AND COALESCE(c.mime_type,'')=$4
				ORDER BY v.revision DESC LIMIT 1`, corestore.StoredString(s.PostgresSchema != "", sourceID), request.InputSHA, request.ByteLength, corestore.StoredString(s.PostgresSchema != "", request.MediaType)).Scan(&sourceVersionID, &contentVersionID)
			if errors.Is(err, sql.ErrNoRows) {
				content, sealErr := s.sealMediaContentTx(ctx, tx, request.VirtualPath, corestore.ContentVersion{
					BlobHash: request.InputSHA, Size: request.ByteLength, MimeType: request.MediaType}, request.Physical)
				if sealErr != nil {
					return "", sealErr
				}
				var currentRevision int64
				if headErr := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(revision),0) FROM media_source_versions WHERE source_id=$1`, corestore.StoredString(s.PostgresSchema != "", sourceID)).Scan(&currentRevision); headErr != nil {
					return "", headErr
				}
				sourceVersionID, sealErr = corestore.NewUUIDv4()
				if sealErr != nil {
					return "", sealErr
				}
				if err := s.PublishMediaSourceVersionTx(ctx, tx, processingstore.MediaSourceVersionInput{
					ID: sourceVersionID, SourceID: sourceID, ContentVersionID: content.ID,
					CaptureJSON: captureJSON,
					Revision:    currentRevision + 1, ExpectedHeadRevision: currentRevision,
					BindOccurrenceIDs: []string{request.OccurrenceID},
				}); err != nil {
					return "", err
				}
				contentVersionID = content.ID
			} else if err != nil {
				return "", err
			} else {
				result, updateErr := tx.ExecContext(ctx, `UPDATE media_occurrences SET source_version_id=$1
					WHERE occurrence_id=$2 AND source_id=$3 AND caller_principal=$4 AND visible=1
						AND source_version_id IS NULL`, corestore.StoredString(s.PostgresSchema != "", sourceVersionID), corestore.StoredString(s.PostgresSchema != "", request.OccurrenceID), corestore.StoredString(s.PostgresSchema != "", sourceID), corestore.StoredString(s.PostgresSchema != "", request.Operation.Principal))
				if updateErr != nil {
					return "", updateErr
				}
				changed, updateErr := result.RowsAffected()
				if updateErr != nil {
					return "", updateErr
				}
				if changed != 1 {
					return "", corestore.ErrNotFound
				}
			}
		}

		if err := s.EnsureBlobTx(ctx, tx, request.InputSHA, request.ByteLength, request.Physical); err != nil {
			return "", err
		}

		request.SourceVersionID = sourceVersionID
		if _, err := s.retainMediaInputArtifactTx(ctx, tx, request, contentVersionID); err != nil {
			if s.IsUniqueViolation(err) {
				return "", processingstore.ErrMediaOperationConflict
			}
			return "", err
		}
		receipt := processingstore.MediaPublicationReceipt{VaultUID: s.Vault, SourceID: sourceID,
			SourceVersionID: sourceVersionID, ContentVersionID: contentVersionID,
			OccurrenceID: request.OccurrenceID, OperationID: request.Operation.ID,
			Outcome: "content_available", CoverageState: "unprocessed",
			OperationState: processingstore.MediaOperationSucceeded, SuppliedInputID: request.InputID}
		encoded, err := canonical.Marshal(receipt)
		return string(encoded), err
	})
	if err != nil {
		return processingstore.MediaPublicationReceipt{}, err
	}
	return canonical.Decode[processingstore.MediaPublicationReceipt]([]byte(receiptRaw))
}

// retainMediaInputArtifactTx reuses exact input authority or seals a new input.
// A supplied content version keeps a remote original on its source version.
func (s *Photos) retainMediaInputArtifactTx(
	ctx context.Context, tx *sql.Tx, request processingstore.MediaInputArtifactRequest, contentVersionID string,
) (string, error) {
	var versionID string
	var matches bool
	err := tx.QueryRowContext(ctx, `SELECT i.content_version_id,
		i.occurrence_id=$1 AND i.source_id=$2 AND i.source_version_id=$3
		AND i.kind=$4 AND i.origin=$5 AND i.provider=$6 AND i.language=$7 AND i.input_sha256=$8
		AND c.blob_hash=$9 AND c.size=$10 AND COALESCE(c.mime_type,'')=$11
		FROM media_input_artifacts i JOIN content_versions c ON c.version_id=i.content_version_id
		WHERE i.input_id=$12`, corestore.StoredString(s.PostgresSchema != "", request.OccurrenceID), corestore.StoredString(s.PostgresSchema != "", request.Operation.SourceID), corestore.StoredString(s.PostgresSchema != "", request.SourceVersionID), request.Kind, corestore.StoredString(s.PostgresSchema != "", request.Origin), corestore.StoredString(s.PostgresSchema != "", request.Provider), corestore.StoredString(s.PostgresSchema != "", request.Language), request.InputSHA, request.InputSHA,
		request.ByteLength, corestore.StoredString(s.PostgresSchema != "", request.MediaType), corestore.StoredString(s.PostgresSchema != "", request.InputID)).Scan(&versionID, &matches)
	if err == nil {
		if !matches || (contentVersionID != "" && contentVersionID != versionID) {
			return "", processingstore.ErrMediaOperationConflict
		}
		return versionID, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	if contentVersionID == "" {
		version, err := s.sealMediaContentTx(ctx, tx, request.VirtualPath, corestore.ContentVersion{
			BlobHash: request.InputSHA, Size: request.ByteLength, MimeType: request.MediaType}, request.Physical)
		if err != nil {
			return "", err
		}
		contentVersionID = version.ID
	}
	err = processingstore.InsertMediaInputArtifactTx(ctx, tx, processingstore.MetadataMediaInputArtifact{InputID: request.InputID, OccurrenceID: request.OccurrenceID, SourceID: request.Operation.SourceID, SourceVersionID: &request.SourceVersionID, ContentVersionID: contentVersionID, Kind: request.Kind, Origin: request.Origin, Provider: request.Provider, Language: request.Language, InputSHA256: request.InputSHA, CreatedAt: corestore.NowRFC3339()}, s.PostgresSchema != "")

	return contentVersionID, err
}

// sealMediaContentTx commits core content and its source fact only with
// media authority and the operation receipt. Conflicts roll back directory creation too.
func (s *Photos) sealMediaContentTx(
	ctx context.Context, tx *sql.Tx, virtualPath string, content corestore.ContentVersion, physical corestore.BlobPhysical,
) (corestore.ContentVersion, error) {
	if content.Size < 1 || !path.IsAbs(virtualPath) || path.Clean(virtualPath) != virtualPath {
		return corestore.ContentVersion{}, processingstore.ErrMediaOperationConflict
	}
	const description = "Retained supplied media"
	reference := "sha256:" + content.BlobHash
	existing, err := s.NodeByPathIn(ctx, tx, virtualPath)
	if err == nil {
		if existing.IsDir() || existing.BlobHash != content.BlobHash ||
			existing.Size != content.Size || existing.MimeType != content.MimeType {
			return corestore.ContentVersion{}, processingstore.ErrMediaOperationConflict
		}
		matched, err := activeProvenanceMatchesTx(ctx, tx, existing.ID,
			vaultrecord.CallerSuppliedSourceKindPrefix+"media", description, reference, "")
		if err != nil {
			return corestore.ContentVersion{}, err
		}
		if !matched {
			return corestore.ContentVersion{}, processingstore.ErrMediaOperationConflict
		}
		receipt, err := s.ConfirmContentWithReceiptTx(ctx, tx, existing, existing.Revision,
			content.BlobHash, content.Size, content.MimeType, physical)
		return receipt.Version, err
	}
	if !errors.Is(err, corestore.ErrNotFound) {
		return corestore.ContentVersion{}, err
	}
	run, err := s.BeginCallerSuppliedIngest(ctx, "media", description)
	if err != nil {
		return corestore.ContentVersion{}, err
	}
	segments, err := NormalizeIngestDirectorySegments(virtualPath, corestore.SplitPath(path.Dir(virtualPath)))
	if err != nil {
		return corestore.ContentVersion{}, err
	}
	plan := IngestDirectoryPlan{AnchorID: s.Root, Segments: segments}
	receipt, _, _, err := s.IngestFileTx(ctx, tx, run, 0, path.Base(virtualPath),
		content.BlobHash, content.Size, content.MimeType, reference, "",
		IngestFileOptions{Exact: true, CompleteReceipt: true, DirectoryPlan: &plan}, physical)
	return receipt.Version, err
}
