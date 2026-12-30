package corestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"go.kenn.io/kit/packstore"
)

const auxiliaryMD5Length = 32

// BlobChecksumRecord binds auxiliary interoperability metadata to Docbank's
// authoritative SHA-256 blob identity.
type BlobChecksumRecord struct {
	BlobSHA256 string `json:"blob_sha256"`
	MD5        string `json:"md5"`
}

func validateAuxiliaryMD5(value string) error {
	if len(value) != auxiliaryMD5Length || value != strings.ToLower(value) {
		return errors.New("auxiliary checksum must be canonical lowercase MD5")
	}
	for _, character := range value {
		if (character < '0' || character > '9') && (character < 'a' || character > 'f') {
			return errors.New("auxiliary checksum must be canonical lowercase MD5")
		}
	}
	return nil
}

func ValidateBlobChecksumRecord(record BlobChecksumRecord) error {
	parsed, err := packstore.ParseHash(record.BlobSHA256)
	if err != nil || parsed.String() != record.BlobSHA256 {
		return errors.New("blob checksum SHA-256 identity is invalid")
	}
	return validateAuxiliaryMD5(record.MD5)
}

func EnsureBlobChecksumTx(ctx context.Context, tx *sql.Tx, record BlobChecksumRecord) error {
	if record.MD5 == "" {
		return nil
	}
	if err := ValidateBlobChecksumRecord(record); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO blob_checksums(blob_sha256,md5) VALUES($1,$2)
		ON CONFLICT(blob_sha256) DO NOTHING`, record.BlobSHA256, record.MD5); err != nil {
		return fmt.Errorf("recording auxiliary checksum for blob %s: %w", record.BlobSHA256, err)
	}
	var stored string
	if err := tx.QueryRowContext(ctx, `SELECT md5 FROM blob_checksums WHERE blob_sha256=$1`,
		record.BlobSHA256).Scan(&stored); err != nil {
		return fmt.Errorf("reading auxiliary checksum for blob %s: %w", record.BlobSHA256, err)
	}
	if stored != record.MD5 {
		return fmt.Errorf("blob %s has different MD5 %s", record.BlobSHA256, stored)
	}
	return nil
}
