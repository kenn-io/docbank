package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"mime"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"go.kenn.io/kit/htmltext"
	"go.kenn.io/kit/packstore"
)

const (
	MaxExtractTextBytes = int64(16 << 20)
	ExtractionOK        = "ok"
	ExtractionFailed    = "failed"
)

// ExtractionCandidate is one catalog-authorized text blob that has not been
// processed by the current extractor version.
type ExtractionCandidate struct {
	BlobHash string
	Size     int64
}

// ExtractionResult is one complete, versioned derived-text attempt. Text is
// present only for a successful, terminally verified extraction.
type ExtractionResult struct {
	BlobHash         string
	Extractor        string
	ExtractorVersion int64
	Status           string
	Error            string
	Text             string
}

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

func markTextSearchableVersionTx(ctx context.Context, tx *sql.Tx, versionID string) error {
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO text_searchable_versions(version_id) VALUES($1)
		ON CONFLICT(version_id) DO NOTHING`, versionID); err != nil {
		return fmt.Errorf("recording text-search eligibility for %s: %w", versionID, err)
	}
	return nil
}

func enqueueTextBlobTx(ctx context.Context, tx *sql.Tx, blobHash string) error {
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO text_extraction_queue(blob_hash,next_attempt_at) VALUES($1,$2)
		ON CONFLICT(blob_hash) DO UPDATE SET next_attempt_at=excluded.next_attempt_at`,
		blobHash, nowRFC3339()); err != nil {
		return fmt.Errorf("queueing text extraction for %s: %w", blobHash, err)
	}
	return nil
}

func (s *Store) queueVersionTextTx(ctx context.Context, tx *sql.Tx, versionID, blobHash, mimeType string, size int64) error {
	v, _ := s.activeWriteTxs.Load(tx)
	flags, _ := v.(*writeTxFlags)
	if flags != nil && size > 0 && isPDFType(mimeType) {
		flags.pdf = true
	}
	if !SupportsTextExtractionMIME(mimeType) {
		return nil
	}
	suppressed, err := legacyTextVersionSuppressedTx(ctx, tx, blobHash, versionID)
	if err != nil {
		return fmt.Errorf("checking text-extraction purge suppression: %w", err)
	}
	if suppressed {
		return nil
	}
	if err := markTextSearchableVersionTx(ctx, tx, versionID); err != nil {
		return err
	}
	if err := enqueueTextBlobTx(ctx, tx, blobHash); err != nil {
		return err
	}
	if flags != nil {
		flags.text = true
	}
	return nil
}

func legacyTextExtractionSuppressedTx(
	ctx context.Context, tx metadataQuerier, blobHash string,
) (bool, error) {
	var extractor, status string
	var extractorVersion int64
	var text sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT extractor,extractor_version,status,text
		FROM extracted_text WHERE blob_hash=$1 AND extractor=$2`,
		blobHash, legacyPlainTextExtractor,
	).Scan(&extractor, &extractorVersion, &status, &text)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	if err == nil && extractorVersion == legacyPlainTextExtractorVersion &&
		status == ExtractionOK && text.Valid && utf8.ValidString(text.String) {
		buildID := legacyPlainTextBuildFingerprint(
			blobHash, extractor, extractorVersion, status, []byte(text.String))
		suppressed, err := derivativeBuildSuppressedTx(ctx, tx, blobHash, buildID)
		if err != nil || suppressed {
			return suppressed, err
		}
	}
	profile, err := legacyPlainTextProfile()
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
		suppressed, err := legacyDerivativeSuppressedTx(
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

func legacyTextVersionSuppressedTx(
	ctx context.Context, tx metadataQuerier, blobHash, versionID string,
) (bool, error) {
	profile, err := legacyPlainTextProfile()
	if err != nil {
		return false, err
	}
	return legacyDerivativeSuppressedTx(ctx, tx, blobHash, versionID, profile.Fingerprint)
}

// rebuildImportedTextExtractionStateTx reconstructs the derived search
// eligibility and work queue after every authoritative metadata record has
// been imported. Historical versions remain available for explicit version
// reads, but only selected heads can appear in ordinary search and therefore
// only selected heads need extraction work.
func rebuildImportedTextExtractionStateTx(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM text_searchable_versions`); err != nil {
		return fmt.Errorf("clearing imported text-search eligibility: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM text_extraction_queue`); err != nil {
		return fmt.Errorf("clearing imported text-extraction queue: %w", err)
	}
	type seed struct {
		versionID, hash, mimeType string
		hasExtraction             bool
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT v.version_id, v.blob_hash, COALESCE(v.mime_type, ''),
		       EXISTS(SELECT 1 FROM extracted_text e WHERE e.blob_hash=v.blob_hash)
		FROM content_versions v
		JOIN nodes n ON n.current_version_id=v.version_id
		ORDER BY v.version_id`)
	if err != nil {
		return fmt.Errorf("discovering imported text extraction work: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var seeds []seed
	for rows.Next() {
		var item seed
		if err := rows.Scan(
			&item.versionID, &item.hash, &item.mimeType, &item.hasExtraction,
		); err != nil {
			return fmt.Errorf("discovering imported text extraction work: scanning row: %w", err)
		}
		if SupportsTextExtractionMIME(item.mimeType) {
			seeds = append(seeds, item)
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("discovering imported text extraction work: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("discovering imported text extraction work: %w", err)
	}

	queued := make(map[string]struct{})
	for _, item := range seeds {
		suppressed, err := legacyTextVersionSuppressedTx(ctx, tx, item.hash, item.versionID)
		if err != nil {
			return fmt.Errorf("checking imported extraction purge suppression: %w", err)
		}
		if suppressed {
			continue
		}
		if err := markTextSearchableVersionTx(ctx, tx, item.versionID); err != nil {
			return err
		}
		if item.hasExtraction {
			continue
		}
		if _, exists := queued[item.hash]; exists {
			continue
		}
		queued[item.hash] = struct{}{}
		if err := enqueueTextBlobTx(ctx, tx, item.hash); err != nil {
			return err
		}
	}
	return nil
}

// SeedTextExtractionQueue discovers supported selected content once at daemon
// startup. Discovery reads a snapshot; projection writes recheck that each
// pending version is still current before taking effect.
// Later logical writes enqueue in Go while existing vaults converge here.
func (s *Store) SeedTextExtractionQueue(
	ctx context.Context, extractor string, version int64,
) error {
	return s.SeedTextExtractionQueueBatched(ctx, extractor, version, 256, nil)
}

// TextLimitFailure is the recorded error for text over MaxExtractTextBytes,
// whether the original or only its UTF-8 conversion is too large.
var TextLimitFailure = fmt.Sprintf("text exceeds the %d-byte extraction limit", MaxExtractTextBytes)

const legacyUTF8Failure = "content is not UTF-8 plain text"

// textExtractionSeedDiscoveryQuery scans current versions in version_id keyset
// order using CROSS JOIN so SQLite drives from content_versions(version_id) and
// joins nodes by INTEGER PRIMARY KEY without building a temporary B-tree, while
// remaining valid ANSI SQL for PostgreSQL.
const textExtractionSeedDiscoveryQuery = `
	SELECT v.version_id, v.blob_hash, COALESCE(v.mime_type, ''),
	       CASE WHEN e.blob_hash IS NULL OR e.extractor_version < $1
	            OR (e.extractor_version=$1 AND e.status='failed' AND e.error=$2) THEN 1 ELSE 0 END
	FROM content_versions v
	CROSS JOIN nodes n
	LEFT JOIN extracted_text e
	  ON e.blob_hash=v.blob_hash AND e.extractor=$3
	WHERE n.id = v.node_id
	  AND n.current_version_id = v.version_id
	  AND v.version_id > $4
	  AND (NOT EXISTS (SELECT 1 FROM text_searchable_versions sv WHERE sv.version_id=v.version_id)
	       OR e.blob_hash IS NULL OR e.extractor_version < $1
	       OR (e.extractor_version=$1 AND e.status='failed' AND e.error=$2))
	ORDER BY v.version_id
	LIMIT $5`

// SeedTextExtractionQueueBatched scans supported selected versions in bounded
// read pages outside mutate and commits each non-empty page inside mutate when
// non-nil, avoiding long mutation-gate or writer-lock holds during startup.
func (s *Store) SeedTextExtractionQueueBatched(
	ctx context.Context, extractor string, version int64, batchSize int,
	mutate func(context.Context, func() error) error,
) error {
	if extractor == "" || version < 1 {
		return errors.New("extractor name and positive version are required")
	}
	if batchSize <= 0 {
		batchSize = 256
	}
	if mutate == nil {
		mutate = func(_ context.Context, fn func() error) error { return fn() }
	}
	var legacyProfile string
	if extractor == legacyPlainTextExtractor && version == legacyPlainTextExtractorVersion {
		profile, err := legacyPlainTextProfile()
		if err != nil {
			return err
		}
		legacyProfile = profile.Fingerprint
	}
	type seed struct {
		versionID, hash, mimeType string
		needsExtraction           bool
	}
	queued := make(map[string]struct{})
	for after := ""; ; {
		if err := ctx.Err(); err != nil {
			return err
		}
		var seeds []seed
		scanned := 0
		err := s.withReadTx(ctx, func(tx *sql.Tx) error {
			rows, err := tx.QueryContext(ctx, textExtractionSeedDiscoveryQuery,
				version, storedString(s.postgresSchema != "", legacyUTF8Failure),
				storedString(s.postgresSchema != "", extractor), after, batchSize)
			if err != nil {
				return fmt.Errorf("discovering text extraction work: %w", err)
			}
			defer func() { _ = rows.Close() }()
			for rows.Next() {
				var item seed
				if err := rows.Scan(
					&item.versionID, &item.hash, &item.mimeType, &item.needsExtraction,
				); err != nil {
					return fmt.Errorf("discovering text extraction work: scanning row: %w", err)
				}
				scanned++
				after = item.versionID
				if !SupportsTextExtractionMIME(item.mimeType) {
					continue
				}
				seeds = append(seeds, item)
			}
			if err := rows.Err(); err != nil {
				return fmt.Errorf("discovering text extraction work: %w", err)
			}
			if err := rows.Close(); err != nil {
				return fmt.Errorf("discovering text extraction work: %w", err)
			}
			// PostgreSQL needs the cursor closed before further queries on this transaction.
			if legacyProfile != "" {
				eligible := seeds[:0]
				for _, item := range seeds {
					suppressed, err := legacyDerivativeSuppressedTx(ctx, tx, item.hash, item.versionID, legacyProfile)
					if err != nil {
						return fmt.Errorf("checking extraction purge suppression: %w", err)
					}
					if !suppressed {
						eligible = append(eligible, item)
					}
				}
				seeds = eligible
			}
			return nil
		})
		if err != nil {
			return err
		}
		if len(seeds) > 0 {
			if err := mutate(ctx, func() error {
				return s.withStorageTx(ctx, func(tx *sql.Tx) error {
					cached := make(map[string]struct{})
					for _, item := range seeds {
						var current bool
						if err := tx.QueryRowContext(ctx, `SELECT EXISTS(
							SELECT 1 FROM content_versions v
							JOIN nodes n ON n.id=v.node_id AND n.current_version_id=v.version_id
							WHERE v.version_id=$1)`, item.versionID).Scan(&current); err != nil {
							return fmt.Errorf("checking current text version: %w", err)
						}
						if !current {
							continue
						}
						if err := markTextSearchableVersionTx(ctx, tx, item.versionID); err != nil {
							return err
						}
						if !item.needsExtraction {
							if legacyProfile != "" {
								cached[item.hash] = struct{}{}
							}
							continue
						}
						if _, exists := queued[item.hash]; exists {
							continue
						}
						queued[item.hash] = struct{}{}
						if err := enqueueTextBlobTx(ctx, tx, item.hash); err != nil {
							return err
						}
					}
					// Maintenance may have published the index before these versions became eligible.
					if len(cached) > 0 {
						published, err := hasPublishedLexicalHeadTx(ctx, tx)
						if err != nil || !published {
							return err
						}
						for hash := range cached {
							if _, err := s.migrateLegacyPlainTextTx(ctx, tx, hash); err != nil {
								return err
							}
						}
					}
					return nil
				})
			}); err != nil {
				return err
			}
		}
		if scanned < batchSize {
			return nil
		}
	}
}

const pendingTextExtractionsQuery = `
	SELECT q.blob_hash, b.size
	FROM text_extraction_queue q
	JOIN blobs b ON b.hash=q.blob_hash
	WHERE EXISTS(
	  SELECT 1
	  FROM content_versions v
	  JOIN nodes n ON n.id=v.node_id AND n.current_version_id=v.version_id
	  JOIN text_searchable_versions sv ON sv.version_id=v.version_id
	  WHERE v.blob_hash=q.blob_hash
	)
	  AND q.next_attempt_at <= $1
	ORDER BY q.next_attempt_at, q.blob_hash
	LIMIT $2`

// PendingTextExtractions returns a bounded hash-ordered batch from the derived
// work queue. Logical writes and one startup seed of selected versions fill the
// queue, so steady-state polling never scans the version catalog.
func (s *Store) PendingTextExtractions(
	ctx context.Context, limit int,
) ([]ExtractionCandidate, error) {
	if limit < 1 || limit > 1000 {
		return nil, errors.New("extraction batch limit must be between 1 and 1000")
	}
	rows, err := s.db.QueryContext(ctx, pendingTextExtractionsQuery, nowRFC3339(), limit)
	if err != nil {
		return nil, fmt.Errorf("listing pending text extractions: %w", err)
	}
	defer func() { _ = rows.Close() }()
	items := make([]ExtractionCandidate, 0)
	for rows.Next() {
		var item ExtractionCandidate
		if err := rows.Scan(&item.BlobHash, &item.Size); err != nil {
			return nil, fmt.Errorf("listing pending text extractions: scanning row: %w", err)
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("listing pending text extractions: %w", err)
	}
	return items, nil
}

// DeferTextExtraction leaves a retryable item queued but moves it behind work
// that is ready now. The worker chooses the bounded delay in Go.
func (s *Store) DeferTextExtraction(
	ctx context.Context, blobHash string, notBefore time.Time,
) error {
	if _, err := packstore.ParseHash(blobHash); err != nil {
		return fmt.Errorf("invalid deferred blob hash: %w", err)
	}
	return s.withStorageTx(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `
			UPDATE text_extraction_queue SET next_attempt_at = $1 WHERE blob_hash = $2`,
			notBefore.UTC().Format(timestampLayout), blobHash)
		if err != nil {
			return fmt.Errorf("deferring text extraction for %s: %w", blobHash, err)
		}
		updated, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("deferring text extraction for %s: %w", blobHash, err)
		}
		if updated == 0 {
			return fmt.Errorf("text extraction %s: %w", blobHash, ErrNotFound)
		}
		return nil
	})
}

// RecordExtraction atomically replaces one extractor's derived result and its
// searchable projection. It never changes document, version, or audit state.
func (s *Store) RecordExtraction(ctx context.Context, result ExtractionResult) error {
	if _, err := packstore.ParseHash(result.BlobHash); err != nil {
		return fmt.Errorf("invalid extracted blob hash: %w", err)
	}
	if result.Extractor == "" || result.ExtractorVersion < 1 {
		return errors.New("extractor name and positive version are required")
	}
	if !utf8.ValidString(result.Extractor) || !utf8.ValidString(result.Error) ||
		!utf8.ValidString(result.Text) {
		return errors.New("extraction result is not valid UTF-8")
	}
	switch result.Status {
	case ExtractionOK:
		if result.Error != "" {
			return errors.New("successful extraction must not contain an error")
		}
	case ExtractionFailed:
		if result.Error == "" || result.Text != "" {
			return errors.New("failed extraction requires an error and no text")
		}
	default:
		return fmt.Errorf("invalid extraction status %q", result.Status)
	}

	legacyReplacement := result.Extractor == legacyPlainTextExtractor
	exactLegacyResult := result.Extractor == legacyPlainTextExtractor &&
		result.ExtractorVersion == legacyPlainTextExtractorVersion
	return s.withStorageTx(ctx, func(tx *sql.Tx) error {
		var exists bool
		if err := tx.QueryRowContext(ctx,
			`SELECT EXISTS(SELECT 1 FROM blobs WHERE hash = $1)`, result.BlobHash,
		).Scan(&exists); err != nil {
			return fmt.Errorf("checking extracted blob authority: %w", err)
		}
		if !exists {
			return fmt.Errorf("blob %s: %w", result.BlobHash, ErrNotFound)
		}
		if legacyReplacement && !exactLegacyResult {
			published, publishErr := hasPublishedLexicalHeadTx(ctx, tx)
			if publishErr != nil {
				return publishErr
			}
			if published {
				return fmt.Errorf(
					"unsupported newer plain-text extraction version %d after legacy authority migration",
					result.ExtractorVersion,
				)
			}
		}
		// A copy can arrive after queue discovery. Choose the shared text under the writer lock.
		original, converted, htmlFailed := result, result, false
		if exactLegacyResult {
			html, err := convertForHTMLCopiesTx(ctx, tx, &converted)
			if err != nil {
				return err
			}
			if html {
				result, htmlFailed = converted, converted.Status == ExtractionFailed
			}
			suppressed, err := extractionResultSuppressedTx(ctx, tx, original, converted)
			if err != nil {
				return err
			}
			if suppressed {
				if s.postgresSchema == "" {
					if _, err := tx.ExecContext(ctx, `DELETE FROM content_index WHERE row_id IN (
					SELECT rowid FROM extracted_text WHERE blob_hash=$1 AND extractor=$2
				)`, result.BlobHash, result.Extractor); err != nil {
						return fmt.Errorf("removing suppressed extraction search row: %w", err)
					}
				}
				if _, err := tx.ExecContext(ctx,
					`DELETE FROM extracted_text WHERE blob_hash=$1 AND extractor=$2`,
					result.BlobHash, result.Extractor); err != nil {
					return fmt.Errorf("removing suppressed extraction result: %w", err)
				}
				if _, err := tx.ExecContext(ctx,
					`DELETE FROM text_extraction_queue WHERE blob_hash=$1`, result.BlobHash); err != nil {
					return fmt.Errorf("clearing suppressed extraction work: %w", err)
				}
				return nil
			}
		}
		var storedVersion int64
		var storedStatus string
		var storedText sql.NullString
		err := tx.QueryRowContext(ctx, `
			SELECT extractor_version,status,text FROM extracted_text
			WHERE blob_hash=$1 AND extractor=$2`, result.BlobHash, storedString(s.postgresSchema != "", result.Extractor),
		).Scan(&storedVersion, &storedStatus, &storedText)
		if err == nil && result.ExtractorVersion < storedVersion {
			return fmt.Errorf(
				"extractor %s result version %d is older than stored version %d",
				result.Extractor, result.ExtractorVersion, storedVersion,
			)
		}
		if err == nil && result.ExtractorVersion == storedVersion &&
			storedStatus == ExtractionOK && result.Status == ExtractionFailed && !htmlFailed {
			return fmt.Errorf(
				"cannot replace a successful extraction with a same-version failure for extractor %s version %d",
				result.Extractor, result.ExtractorVersion,
			)
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("reading stored extraction version: %w", err)
		}
		if err := s.storeExtractionTx(ctx, tx, result, nowRFC3339()); err != nil {
			return err
		}
		// Revoke published source text on conversion failure, then clear the queue below.
		if exactLegacyResult && (result.Status == ExtractionOK || htmlFailed && storedStatus == ExtractionOK) {
			published, publishErr := hasPublishedLexicalHeadTx(ctx, tx)
			if publishErr != nil {
				return publishErr
			}
			if published {
				if _, err := s.migrateLegacyPlainTextTx(ctx, tx, result.BlobHash); err != nil {
					return fmt.Errorf("publishing legacy extraction authority transition: %w", err)
				}
				if !htmlFailed {
					return nil
				}
			} else if !htmlFailed {
				// The first publication includes this blob and queues earlier failures for retry.
				if _, err := s.migrateLegacyPlainTextTx(ctx, tx, ""); err != nil {
					return fmt.Errorf("migrating legacy text on first publication: %w", err)
				}
				return finishTextExtractionTx(ctx, tx, result.BlobHash)
			}
		}
		if storedText != (sql.NullString{String: result.Text, Valid: result.Status == ExtractionOK}) {
			if err := recordProcessedTx(ctx, tx, "", result.BlobHash); err != nil {
				return err
			}
		}
		return finishTextExtractionTx(ctx, tx, result.BlobHash)
	})
}

func (s *Store) storeExtractionTx(ctx context.Context, tx *sql.Tx, result ExtractionResult, extractedAt string) error {
	var extractErr, text any
	if result.Error != "" {
		extractErr = storedString(s.postgresSchema != "", result.Error)
	}
	if result.Status == ExtractionOK {
		text = storedString(s.postgresSchema != "", result.Text)
	}
	projectionColumn, projectionValue, projectionUpdate := "", "", ""
	args := []any{result.BlobHash, storedString(s.postgresSchema != "", result.Extractor), result.ExtractorVersion,
		result.Status, extractErr, text, extractedAt}
	if s.postgresSchema != "" {
		projectionColumn, projectionValue, projectionUpdate = ",search_text", ",$8", ",search_text=excluded.search_text"
		args = append(args, lexicalSearchText(result.Text))
	}
	if _, err := tx.ExecContext(ctx, `
			INSERT INTO extracted_text(
			  blob_hash,extractor,extractor_version,status,error,attempts,text,extracted_at`+projectionColumn+`
			) VALUES($1,$2,$3,$4,$5,1,$6,$7`+projectionValue+`)
			ON CONFLICT(blob_hash,extractor) DO UPDATE SET
			  extractor_version=excluded.extractor_version,
			  status=excluded.status,
			  error=excluded.error,
			  attempts=extracted_text.attempts+1,
			  text=excluded.text,
			  extracted_at=excluded.extracted_at`+projectionUpdate, args...); err != nil {
		return fmt.Errorf("recording text extraction: %w", err)
	}
	// FTS5 is a SQLite projection. PostgreSQL retains the same text and
	// rendition authority; its ranked search is qualified separately.
	if s.postgresSchema == "" {
		if err := replaceContentFTSTx(ctx, tx, result.BlobHash, result.Extractor, text); err != nil {
			return err
		}
	}
	return nil
}

func finishTextExtractionTx(ctx context.Context, tx *sql.Tx, blobHash string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM text_extraction_queue WHERE blob_hash = $1`, blobHash); err != nil {
		return fmt.Errorf("finishing text extraction: %w", err)
	}
	return nil
}

// Check the converted form against purges even after a rename. Only publish it
// when a current copy is HTML.
func convertForHTMLCopiesTx(ctx context.Context, tx *sql.Tx, result *ExtractionResult) (bool, error) {
	if result.Status != ExtractionOK {
		return false, nil
	}
	if converted, err := htmltext.Convert(result.Text, htmltext.Options{}); err == nil && int64(len(converted)) <= MaxExtractTextBytes {
		result.Text = converted
	} else {
		result.Status, result.Text, result.Error = ExtractionFailed, "", "cannot extract HTML within conversion limits"
	}
	return hasHTMLCopyTx(ctx, tx, result.BlobHash)
}

// A purged HTML copy still identifies the shared bytes as HTML.
func hasHTMLCopyTx(ctx context.Context, tx *sql.Tx, blobHash string) (bool, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT COALESCE(v.mime_type, '') FROM content_versions v
		JOIN nodes n ON n.id=v.node_id AND n.current_version_id=v.version_id
		WHERE v.blob_hash=$1
		  AND (lower(n.name) LIKE '%.html' OR lower(n.name) LIKE '%.htm' OR n.name NOT LIKE '%.%')`, blobHash)
	if err != nil {
		return false, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var mimeType string
		if err := rows.Scan(&mimeType); err != nil {
			return false, err
		}
		if mediaType, _, err := mime.ParseMediaType(mimeType); err == nil && mediaType == "text/html" {
			return true, nil
		}
	}
	return false, rows.Err()
}

// extractionResultSuppressedTx reports whether a purge covers any of one blob's
// forms of a legacy extraction result.
func extractionResultSuppressedTx(ctx context.Context, tx metadataQuerier, forms ...ExtractionResult) (bool, error) {
	for _, form := range slices.Compact(forms) {
		if form.Status != ExtractionOK {
			continue
		}
		buildID := legacyPlainTextBuildFingerprint(
			form.BlobHash, form.Extractor, form.ExtractorVersion, form.Status, []byte(form.Text))
		suppressed, err := derivativeBuildSuppressedTx(ctx, tx, form.BlobHash, buildID)
		if err != nil {
			return false, fmt.Errorf("checking extraction-result build suppression: %w", err)
		}
		if suppressed {
			return true, nil
		}
	}
	suppressed, err := legacyTextExtractionSuppressedTx(ctx, tx, forms[0].BlobHash)
	if err != nil {
		return false, fmt.Errorf("checking extraction-result purge suppression: %w", err)
	}
	return suppressed, nil
}

func hasPublishedLexicalHeadTx(ctx context.Context, tx *sql.Tx) (bool, error) {
	var published bool
	if err := tx.QueryRowContext(ctx, `
		SELECT EXISTS(SELECT 1 FROM rendition_lexical_heads WHERE singleton=1)
	`).Scan(&published); err != nil {
		return false, fmt.Errorf("checking published lexical authority: %w", err)
	}
	return published, nil
}

func replaceContentFTSTx(
	ctx context.Context, tx *sql.Tx, blobHash, extractor string, text any,
) error {
	var rowID int64
	if err := tx.QueryRowContext(ctx,
		`SELECT rowid FROM extracted_text WHERE blob_hash = $1 AND extractor = $2`,
		blobHash, extractor,
	).Scan(&rowID); err != nil {
		return fmt.Errorf("resolving extracted-text row: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM content_index WHERE row_id = $1`, rowID,
	); err != nil {
		return fmt.Errorf("removing prior content search row: %w", err)
	}
	if text == nil {
		return nil
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO content_index(row_id,blob_hash,extractor,text) VALUES($1,$2,$3,$4)`,
		rowID, blobHash, extractor, text,
	); err != nil {
		return fmt.Errorf("indexing extracted text: %w", err)
	}
	return nil
}
