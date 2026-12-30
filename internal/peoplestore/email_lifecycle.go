package peoplestore

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"

	"go.kenn.io/docbank/internal/audithistory"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
)

// PurgeEmailCatalogTx shares the existing derivative purge transaction. Only
// All/version selectors address email inventories; rendition IDs keep their
// original selector meaning.
func PurgeEmailCatalogTx(ctx context.Context, tx *sql.Tx, request processingstore.PurgeRequest, asOf string, report *PurgeReport) ([]audithistory.DerivativePurgeSuppression, []string, []string, error) {
	var suppressions []audithistory.DerivativePurgeSuppression
	var affectedVersions []string
	if request.All || len(request.ContentVersionIDs) > 0 {
		versions, err := processingstore.LoadProcessingMetadataIDs(ctx, tx, "email purge version", `SELECT version_id FROM content_versions ORDER BY version_id`)
		if err != nil {
			return nil, nil, nil, err
		}
		selected := photostore.StringSet(request.ContentVersionIDs)
		for _, id := range versions {
			if _, ok := selected[id]; !request.All && !ok {
				continue
			}
			retained, err := processingstore.StringColumnTx(ctx, tx, "retaining email publications", `SELECT operation_id FROM email_document_publications WHERE parent_version_id=$1 ORDER BY operation_id`, id)
			if err != nil {
				return nil, nil, nil, err
			}
			if len(retained) != 0 {
				if request.All {
					continue
				}
				return nil, nil, nil, processingstore.EmailDocumentRetentionConflict(ctx, tx, retained)
			}
			v, err := photostore.EmailVersion(ctx, tx, id)
			if err != nil {
				return nil, nil, nil, err
			}
			generationIDs, err := processingstore.StringColumnTx(ctx, tx, "email generation", `SELECT generation_id FROM email_attachments WHERE content_version_id=$1 ORDER BY generation_id`, id)
			if err != nil {
				return nil, nil, nil, err
			}
			if len(generationIDs) == 0 && !photostore.EmailMIME(v.MimeType) {
				continue
			}
			if len(generationIDs) == 0 {
				suppressed, err := photostore.EmailInventorySuppressed(ctx, tx, v)
				if err != nil {
					return nil, nil, nil, err
				}
				if suppressed {
					continue
				}
				sum := sha256.Sum256([]byte("docbank-email-pending-generation/v1\x00" + v.BlobHash + "\x00" + v.ID))
				generationIDs = append(generationIDs, hex.EncodeToString(sum[:]))
			}
			affectedVersions = append(affectedVersions, id)
			for _, generationID := range generationIDs {
				suppressions = append(suppressions, audithistory.DerivativePurgeSuppression{SourceSHA256: v.BlobHash, ProfileFingerprint: processingstore.DerivativeAttachmentSuppressionScope(v.ID, photostore.EmailInventorySuppressionProfile), BuildID: generationID, PurgedAt: asOf, Active: true})
			}
			for _, entry := range []struct {
				query string
				count *int
			}{
				{`DELETE FROM email_heads WHERE content_version_id=$1`, &report.RemovedEmailHeads},
				{`DELETE FROM email_attachments WHERE content_version_id=$1`, &report.RemovedEmailAttachments},
			} {
				result, err := tx.ExecContext(ctx, entry.query, id)
				if err != nil {
					return nil, nil, nil, err
				}
				count, err := processingstore.RowsAffectedInt(result)
				if err != nil {
					return nil, nil, nil, err
				}
				*entry.count += count
			}
		}
	}
	// Generations have no independent source-blob root: an orphan is collectible.
	ids, err := processingstore.StringColumnTx(ctx, tx, "orphan email generation", `SELECT generation_id FROM email_generations g WHERE NOT EXISTS(SELECT 1 FROM email_attachments a WHERE a.generation_id=g.generation_id) ORDER BY generation_id`)
	if err != nil {
		return nil, nil, nil, err
	}
	var blobs []string
	for _, id := range ids {
		hashes, err := processingstore.StringColumnTx(ctx, tx, "email artifact", `SELECT blob_hash FROM email_part_artifacts WHERE generation_id=$1 ORDER BY blob_hash`, id)
		if err != nil {
			return nil, nil, nil, err
		}
		blobs = append(blobs, hashes...)
		result, err := tx.ExecContext(ctx, `DELETE FROM email_part_artifacts WHERE generation_id=$1`, id)
		if err != nil {
			return nil, nil, nil, err
		}
		count, err := processingstore.RowsAffectedInt(result)
		if err != nil {
			return nil, nil, nil, err
		}
		report.RemovedEmailPartArtifacts += count
		if _, err := tx.ExecContext(ctx, `DELETE FROM email_generations WHERE generation_id=$1`, id); err != nil {
			return nil, nil, nil, err
		}
		report.RemovedEmailGenerations++
	}
	return suppressions, blobs, affectedVersions, nil
}
