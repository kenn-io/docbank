package querystore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"unicode/utf8"

	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
)

// MigrateLegacyPlainText retains the portable extracted_text cache while
// moving its exact released plain-text/v1 successes under rendition authority.
// Catalog rows, version heads, the complete lexical projection, legacy FTS
// fencing, and fresh-work repair publish in one storage transaction.
func (s *Query) MigrateLegacyPlainText(
	ctx context.Context,
) (processingstore.LegacyMigrationReport, error) {
	profile, err := processingstore.LegacyPlainTextProfile()
	if err != nil {
		return processingstore.LegacyMigrationReport{}, err
	}
	report := processingstore.LegacyMigrationReport{ProfileFingerprint: profile.Fingerprint}
	err = s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		pending, err := s.LegacyPlainTextWorkPendingTx(ctx, tx, profile.Fingerprint)
		if err != nil || !pending {
			return err
		}
		report, err = s.MigrateLegacyPlainTextTx(ctx, tx, "")
		return err
	})
	if err != nil {
		return processingstore.LegacyMigrationReport{}, fmt.Errorf("migrating legacy plain-text authority: %w", err)
	}
	return report, nil
}

// ExtendMigratedLexicalHeadTx is ExtendLexicalHeadTx, but first migrates
// legacy text before the first publication. Once a head exists, migration
// treats legacy failures as final instead of queueing them for retry.
func (s *Query) ExtendMigratedLexicalHeadTx(
	ctx context.Context, tx *sql.Tx, buildIDs []string,
) (processingstore.LexicalGeneration, error) {
	published, err := HasPublishedLexicalHeadTx(ctx, tx)
	if err == nil && !published {
		_, err = s.MigrateLegacyPlainTextTx(ctx, tx, "")
	}
	if err != nil {
		return processingstore.LexicalGeneration{}, err
	}
	return ExtendLexicalHeadTx(ctx, tx, buildIDs, s.PostgresSchema != "")
}

// MigrateLegacyPlainTextTx publishes one blob, or the whole vault when blobHash is empty.
// A scoped caller must have established that the lexical head exists in tx.
func (s *Query) MigrateLegacyPlainTextTx(
	ctx context.Context, tx *sql.Tx, blobHash string,
) (processingstore.LegacyMigrationReport, error) {
	profile, err := processingstore.LegacyPlainTextProfile()
	if err != nil {
		return processingstore.LegacyMigrationReport{}, err
	}
	report := processingstore.LegacyMigrationReport{ProfileFingerprint: profile.Fingerprint}
	// The first cutover queues legacy failures for repair. Once published,
	// the current extractor owns terminal outcomes and retry scheduling.
	published := true
	if blobHash == "" {
		published, err = HasPublishedLexicalHeadTx(ctx, tx)
		if err != nil {
			return processingstore.LegacyMigrationReport{}, err
		}
	}
	rows, err := processingstore.ReadLegacyPlainTextRows(ctx, tx, blobHash)
	if err != nil {
		return processingstore.LegacyMigrationReport{}, err
	}
	selected, err := processingstore.ReadLegacySelectedVersions(ctx, tx, blobHash)
	if err != nil {
		return processingstore.LegacyMigrationReport{}, err
	}
	if len(rows) == 0 && len(selected) == 0 {
		return report, nil
	}
	selectedByBlob := make(map[string][]processingstore.LegacySelectedVersion)
	for _, version := range selected {
		selectedByBlob[version.BlobHash] = append(selectedByBlob[version.BlobHash], version)
	}

	eligible := make(map[string]processingstore.LegacyPlainTextRow)
	terminalFailures := make(map[string]bool)
	for _, row := range rows {
		if published && row.Extractor == processingstore.LegacyPlainTextExtractor &&
			row.ExtractorVersion == processingstore.LegacyPlainTextExtractorVersion && row.Status == processingstore.ExtractionFailed {
			terminalFailures[row.BlobHash] = true
		}
		if row.Extractor == processingstore.LegacyPlainTextExtractor &&
			row.ExtractorVersion > processingstore.LegacyPlainTextExtractorVersion &&
			row.Status == processingstore.ExtractionOK && row.Text.Valid && utf8.ValidString(row.Text.String) {
			if len(selectedByBlob[row.BlobHash]) != 0 {
				return processingstore.LegacyMigrationReport{}, fmt.Errorf(
					"unsupported newer plain-text extraction version %d for selected blob %s",
					row.ExtractorVersion, row.BlobHash,
				)
			}
		}
		if row.Extractor != processingstore.LegacyPlainTextExtractor ||
			row.ExtractorVersion != processingstore.LegacyPlainTextExtractorVersion ||
			row.Status != processingstore.ExtractionOK || !row.Text.Valid ||
			!utf8.ValidString(row.Text.String) {
			continue
		}
		suppressed, err := processingstore.LegacyTextExtractionSuppressedTx(ctx, tx, row.BlobHash)
		if err != nil {
			return processingstore.LegacyMigrationReport{}, fmt.Errorf("checking legacy derivative purge suppression: %w", err)
		}
		if suppressed {
			continue
		}
		buildID := processingstore.LegacyPlainTextBuildFingerprint(
			row.BlobHash, row.Extractor, row.ExtractorVersion, row.Status,
			[]byte(row.Text.String))
		buildSuppressed, err := processingstore.DerivativeBuildSuppressedTx(ctx, tx, row.BlobHash, buildID)
		if err != nil {
			return processingstore.LegacyMigrationReport{}, fmt.Errorf("checking legacy build purge suppression: %w", err)
		}
		if buildSuppressed {
			continue
		}
		if _, authorityErr := corestore.RequirePhysicalAuthorityTx(ctx, tx, row.BlobHash); authorityErr != nil {
			if errors.Is(authorityErr, corestore.ErrNotFound) ||
				errors.Is(authorityErr, corestore.ErrPhysicalAuthorityMissing) {
				continue
			}
			return processingstore.LegacyMigrationReport{}, fmt.Errorf("checking legacy plain-text blob %s: %w", row.BlobHash, authorityErr)
		}
		eligible[row.BlobHash] = row
	}
	report.EligibleRows = len(eligible)

	if len(eligible) != 0 {
		if err := processingstore.EnsureProcessingProfileTx(ctx, tx, profile, s.PostgresSchema != ""); err != nil {
			return processingstore.LegacyMigrationReport{}, fmt.Errorf("recording legacy plain-text profile: %w", err)
		}
	}
	for _, row := range rows {
		if _, ok := eligible[row.BlobHash]; !ok || row.Extractor != processingstore.LegacyPlainTextExtractor {
			continue
		}
		build, err := processingstore.LegacyPlainTextBuild(s.Vault, profile, row)
		if err != nil {
			return processingstore.LegacyMigrationReport{}, err
		}
		if err := processingstore.InsertLegacyRenditionBuildTx(ctx, tx, build, s.PostgresSchema != ""); err != nil {
			return processingstore.LegacyMigrationReport{}, err
		}
		report.MigratedBuilds++
	}

	if err := processingstore.RevokeStaleLegacyPlainTextHeadsTx(
		ctx, tx, selected, eligible, profile.Fingerprint, blobHash, s.PostgresSchema != "",
	); err != nil {
		return processingstore.LegacyMigrationReport{}, err
	}

	for _, version := range selected {
		row, ok := eligible[version.BlobHash]
		if !ok {
			continue
		}
		suppressed, err := processingstore.LegacyDerivativeSuppressedTx(
			ctx, tx, version.BlobHash, version.VersionID, profile.Fingerprint)
		if err != nil {
			return processingstore.LegacyMigrationReport{}, fmt.Errorf("checking legacy attachment purge suppression: %w", err)
		}
		if suppressed {
			continue
		}
		buildID := processingstore.LegacyPlainTextBuildFingerprint(
			row.BlobHash, row.Extractor, row.ExtractorVersion, row.Status,
			[]byte(row.Text.String),
		)
		attachmentID := processingstore.LegacyPlainTextAttachmentID(version.VersionID, buildID)
		attachment := processingstore.RenditionAttachmentRecord{
			ID: attachmentID, VaultID: s.Vault, ContentVersionID: version.VersionID,
			BuildID: buildID, Profile: profile, AttachedAt: row.ExtractedAt,
		}
		if err := processingstore.InsertLegacyRenditionAttachmentTx(ctx, tx, attachment, s.PostgresSchema != ""); err != nil {
			return processingstore.LegacyMigrationReport{}, err
		}
		if err := corestore.PublishRenditionHeadTx(ctx, tx, corestore.RenditionHeadRecord{ContentVersionID: version.VersionID, ProcessingProfileFingerprint: profile.Fingerprint, AttachmentID: attachmentID, PublishedAt: row.ExtractedAt}, s.PostgresSchema != ""); err != nil {
			return processingstore.LegacyMigrationReport{}, err
		}
		report.MigratedAttachments++
	}

	var generation processingstore.LexicalGeneration
	if blobHash == "" {
		generation, err = StageLegacyLexicalGenerationTx(ctx, tx, s.PostgresSchema != "")
	} else {
		var buildIDs []string
		buildIDs, err = photostore.LexicalBuildIDsTx(ctx, tx,
			`SELECT build_id FROM rendition_builds WHERE source_sha256=$1 ORDER BY build_id`, []any{blobHash})
		if err == nil {
			generation, err = appendLexicalGenerationTx(ctx, tx, buildIDs, s.PostgresSchema != "")
			if errors.Is(err, corestore.ErrNotFound) {
				generation, err = StageLegacyLexicalGenerationTx(ctx, tx, s.PostgresSchema != "")
			}
		}
	}
	if err != nil {
		return processingstore.LegacyMigrationReport{}, err
	}
	report.LexicalGenerationID = generation.ID

	if err := processingstore.CompareLegacyServingCompatibilityTx(
		ctx, tx, selected, eligible, profile.Fingerprint, blobHash, generation.ID,
	); err != nil {
		return processingstore.LegacyMigrationReport{}, err
	}

	queued := make(map[string]struct{})
	singleBlob := blobHash != ""
	for blobHash := range selectedByBlob {
		if _, migrated := eligible[blobHash]; migrated {
			if !singleBlob {
				continue
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM text_extraction_queue WHERE blob_hash=$1`, blobHash); err != nil {
				return processingstore.LegacyMigrationReport{}, fmt.Errorf("clearing migrated legacy plain-text work: %w", err)
			}
			continue
		}
		suppressed, err := processingstore.LegacyTextExtractionSuppressedTx(ctx, tx, blobHash)
		if err != nil {
			return processingstore.LegacyMigrationReport{}, fmt.Errorf("checking legacy repair purge suppression: %w", err)
		}
		if suppressed {
			if _, err := tx.ExecContext(ctx,
				`DELETE FROM text_extraction_queue WHERE blob_hash=$1`, blobHash); err != nil {
				return processingstore.LegacyMigrationReport{}, fmt.Errorf("clearing suppressed legacy repair work: %w", err)
			}
			continue
		}
		if terminalFailures[blobHash] {
			continue
		}
		queued[blobHash] = struct{}{}
		if _, err := tx.ExecContext(ctx, `INSERT INTO text_extraction_queue(blob_hash,next_attempt_at) VALUES($1,$2)
			ON CONFLICT(blob_hash) DO NOTHING`, blobHash, corestore.NowRFC3339(),
		); err != nil {
			return processingstore.LegacyMigrationReport{}, fmt.Errorf("queueing legacy plain-text repair for %s: %w", blobHash, err)
		}
	}
	report.QueuedBlobs = len(queued)

	// extracted_text remains portable and recoverable. Its FTS projection is
	// deliberately empty after the new lexical head becomes authoritative.
	if s.PostgresSchema == "" {
		if _, err := tx.ExecContext(ctx, `DELETE FROM content_index`); err != nil {
			return processingstore.LegacyMigrationReport{}, fmt.Errorf("fencing legacy plain-text search authority: %w", err)
		}
	}
	if err := s.PublishLexicalHeadTx(ctx, tx, generation.ID); err != nil {
		return processingstore.LegacyMigrationReport{}, fmt.Errorf("publishing migrated legacy lexical head: %w", err)
	}
	return report, nil
}

func StageLegacyLexicalGenerationTx(
	ctx context.Context, tx *sql.Tx,
	postgres bool,
) (processingstore.LexicalGeneration, error) {
	rows, err := photostore.ReadCatalogLexicalManifestRowsTx(ctx, tx, "")
	if err != nil {
		return processingstore.LexicalGeneration{}, err
	}
	buildIDs, err := LexicalCatalogBuildIDsTx(ctx, tx)
	if err != nil {
		return processingstore.LexicalGeneration{}, err
	}
	return stageLexicalGenerationRowsTx(ctx, tx, LexicalReplacementGenerationID(rows, buildIDs), buildIDs, rows, postgres)
}
