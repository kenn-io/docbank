package processingstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"mime"
	"strings"
	"unicode/utf8"

	"go.kenn.io/docbank/internal/corestore"
)

const MaxExtractTextBytes = int64(16 << 20)

const ExtractionOK = "ok"

const ExtractionFailed = "failed"

// SupportsTextExtractionMIME reports whether originals use Docbank's text extraction path.
func SupportsTextExtractionMIME(value string) bool {
	mediaType, _, err := mime.ParseMediaType(value)
	if err != nil {
		return false
	}
	mediaType = strings.ToLower(mediaType)
	return strings.HasPrefix(mediaType, "text/") || mediaType == "application/json" ||
		mediaType == "application/x-ndjson" || mediaType == "application/jsonl" ||
		mediaType == "application/xml" || mediaType == "application/yaml" ||
		mediaType == "application/x-tex" || mediaType == "application/x-ruby" ||
		mediaType == "application/x-shellscript" || mediaType == "application/x-sh" ||
		mediaType == "application/x-subrip"
}

func MarkTextSearchableVersionTx(ctx context.Context, tx *sql.Tx, versionID string) error {
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO text_searchable_versions(version_id) VALUES($1)
		ON CONFLICT(version_id) DO NOTHING`, versionID); err != nil {
		return fmt.Errorf("recording text-search eligibility for %s: %w", versionID, err)
	}
	return nil
}

func EnqueueTextBlobTx(ctx context.Context, tx *sql.Tx, blobHash string) error {
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO text_extraction_queue(blob_hash,next_attempt_at) VALUES($1,$2)
		ON CONFLICT(blob_hash) DO UPDATE SET next_attempt_at=excluded.next_attempt_at`,
		blobHash, corestore.NowRFC3339()); err != nil {
		return fmt.Errorf("queueing text extraction for %s: %w", blobHash, err)
	}
	return nil
}

func (s *Processing) QueueVersionTextTx(ctx context.Context, tx *sql.Tx, versionID, blobHash, mimeType string, size int64) error {
	v, _ := s.ActiveWriteTxs.Load(tx)
	flags, _ := v.(*corestore.WriteTxFlags)
	if flags != nil && size > 0 && IsPDFType(mimeType) {
		flags.PDF = true
	}
	if !SupportsTextExtractionMIME(mimeType) {
		return nil
	}
	suppressed, err := LegacyTextVersionSuppressedTx(ctx, tx, blobHash, versionID)
	if err != nil {
		return fmt.Errorf("checking text-extraction purge suppression: %w", err)
	}
	if suppressed {
		return nil
	}
	if err := MarkTextSearchableVersionTx(ctx, tx, versionID); err != nil {
		return err
	}
	if err := EnqueueTextBlobTx(ctx, tx, blobHash); err != nil {
		return err
	}
	if flags != nil {
		flags.Text = true
	}
	return nil
}

func LegacyTextExtractionSuppressedTx(
	ctx context.Context, tx corestore.MetadataQuerier, blobHash string,
) (bool, error) {
	var extractor, status string
	var extractorVersion int64
	var text sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT extractor,extractor_version,status,text
		FROM extracted_text WHERE blob_hash=$1 AND extractor=$2`,
		blobHash, LegacyPlainTextExtractor,
	).Scan(&extractor, &extractorVersion, &status, &text)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	if err == nil && extractorVersion == LegacyPlainTextExtractorVersion &&
		status == ExtractionOK && text.Valid && utf8.ValidString(text.String) {
		buildID := LegacyPlainTextBuildFingerprint(
			blobHash, extractor, extractorVersion, status, []byte(text.String))
		suppressed, err := DerivativeBuildSuppressedTx(ctx, tx, blobHash, buildID)
		if err != nil || suppressed {
			return suppressed, err
		}
	}
	profile, err := LegacyPlainTextProfile()
	if err != nil {
		return false, err
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT v.version_id FROM content_versions v
		WHERE v.blob_hash=$1 ORDER BY v.version_id`, blobHash)
	if err != nil {
		return false, err
	}
	defer func() { _ = rows.Close() }()
	var versions []string
	for rows.Next() {
		var versionID string
		if err := rows.Scan(&versionID); err != nil {
			return false, err
		}
		versions = append(versions, versionID)
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	if err := rows.Close(); err != nil {
		return false, err
	}
	for _, versionID := range versions {
		suppressed, err := LegacyDerivativeSuppressedTx(
			ctx, tx, blobHash, versionID, profile.Fingerprint)
		if err != nil {
			return false, err
		}
		if !suppressed {
			return false, nil
		}
	}
	return true, nil
}

func LegacyTextVersionSuppressedTx(
	ctx context.Context, tx corestore.MetadataQuerier, blobHash, versionID string,
) (bool, error) {
	profile, err := LegacyPlainTextProfile()
	if err != nil {
		return false, err
	}
	return LegacyDerivativeSuppressedTx(ctx, tx, blobHash, versionID, profile.Fingerprint)
}
