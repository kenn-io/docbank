package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/kit/packstore"
)

// BlobChecksumTarget identifies retained bytes whose auxiliary checksum is
// not yet known. The SHA-256 identity and size remain authoritative.
type BlobChecksumTarget struct {
	BlobSHA256 string
	Size       int64
}

// BlobChecksums returns auxiliary checksums for one retained SHA-256 blob.
func (s *Store) BlobChecksums(ctx context.Context, sha256 string) (corestore.BlobChecksumRecord, error) {
	if _, err := packstore.ParseHash(sha256); err != nil {
		return corestore.BlobChecksumRecord{}, fmt.Errorf("blob checksum %q: %w", sha256, corestore.ErrNotFound)
	}
	record := corestore.BlobChecksumRecord{}
	if err := s.DB.QueryRowContext(ctx,
		`SELECT blob_sha256,md5 FROM blob_checksums WHERE blob_sha256=$1`, sha256,
	).Scan(&record.BlobSHA256, &record.MD5); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return corestore.BlobChecksumRecord{}, corestore.ErrNotFound
		}
		return corestore.BlobChecksumRecord{}, fmt.Errorf("reading blob checksum %s: %w", sha256, err)
	}
	return record, nil
}

// RecordVerifiedBlobChecksum commits a locally computed auxiliary checksum.
// The caller must have read the exact bytes through a verified blob resolver.
func (s *Store) RecordVerifiedBlobChecksum(ctx context.Context, record corestore.BlobChecksumRecord) error {
	if err := corestore.ValidateBlobChecksumRecord(record); err != nil {
		return err
	}
	return s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		var present int
		if err := tx.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM blobs WHERE hash=$1`, record.BlobSHA256,
		).Scan(&present); err != nil {
			return fmt.Errorf("checking blob checksum target %s: %w", record.BlobSHA256, err)
		}
		if present != 1 {
			return fmt.Errorf("blob checksum target %s: %w", record.BlobSHA256, corestore.ErrNotFound)
		}
		return corestore.EnsureBlobChecksumTx(ctx, tx, record)
	})
}

// MissingBlobChecksumTargetsAfter returns the next ordered page after one
// SHA-256 cursor. Callers can keep later blobs progressing while a failed
// target waits for retry.
func (s *Store) MissingBlobChecksumTargetsAfter(
	ctx context.Context, afterSHA256 string, limit int,
) ([]BlobChecksumTarget, error) {
	if limit < 1 || limit > 1000 {
		return nil, errors.New("blob checksum backfill limit must be between 1 and 1000")
	}
	if afterSHA256 != "" {
		if err := processingstore.ValidateCatalogSHA256(afterSHA256, "blob checksum backfill cursor"); err != nil {
			return nil, err
		}
	}
	rows, err := s.DB.QueryContext(ctx, `
		SELECT b.hash,b.size FROM blobs b
		LEFT JOIN blob_checksums c ON c.blob_sha256=b.hash
		WHERE b.hash>? AND c.blob_sha256 IS NULL AND (
		  EXISTS(SELECT 1 FROM content_versions v WHERE v.blob_hash=b.hash)
		  OR EXISTS(SELECT 1 FROM rendition_artifacts a
		            WHERE a.blob_hash=b.hash AND a.role='sanitized_markdown')
		)
		ORDER BY b.hash LIMIT ?`, afterSHA256, limit)
	if err != nil {
		return nil, fmt.Errorf("listing missing blob checksums: %w", err)
	}
	defer func() { _ = rows.Close() }()
	targets := make([]BlobChecksumTarget, 0)
	for rows.Next() {
		var target BlobChecksumTarget
		if err := rows.Scan(&target.BlobSHA256, &target.Size); err != nil {
			return nil, fmt.Errorf("scanning missing blob checksum: %w", err)
		}
		targets = append(targets, target)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("listing missing blob checksums: %w", err)
	}
	return targets, nil
}
