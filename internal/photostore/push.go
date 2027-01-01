package photostore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path"
	"strings"
	"unicode/utf8"

	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/vaultrecord"
	"go.kenn.io/kit/packstore"
)

// PushSource identifies one portable client-owned source. Its cursor is keyed
// by push name and relative path; no client-side state or daemon filesystem
// path is involved.
type PushSource struct {
	Name       string
	Ref        string
	ModifiedAt string
}

// ValidatePushName checks a portable push name.
func ValidatePushName(name string) error {
	if name == "" || len(name) > 64 {
		return errors.New("push name must contain 1-64 characters")
	}
	for _, char := range name {
		if (char >= 'a' && char <= 'z') || (char >= '0' && char <= '9') || strings.ContainsRune("-_.", char) {
			continue
		}
		return errors.New("push name permits lowercase letters, digits, hyphens, underscores, and dots")
	}
	return nil
}

// ValidatePushRef checks a canonical source-relative slash path.
func ValidatePushRef(ref string) error {
	if !utf8.ValidString(ref) || len(ref) > 4096 || ref == "" || ref == "." || path.IsAbs(ref) ||
		ref == ".." || strings.HasPrefix(ref, "../") || path.Clean(ref) != ref {
		return errors.New("push source reference must be a canonical relative slash path of at most 4096 bytes")
	}
	for part := range strings.SplitSeq(ref, "/") {
		if _, err := vaultrecord.NormalizeName(part); err != nil {
			return err
		}
	}
	return nil
}

// ValidatePushSource checks a source identity and its modification time.
func ValidatePushSource(source PushSource) error {
	if err := ValidatePushName(source.Name); err != nil {
		return err
	}
	if err := ValidatePushRef(source.Ref); err != nil {
		return err
	}
	if len(source.ModifiedAt) > 64 {
		return errors.New("push modification time exceeds 64 bytes")
	}
	if source.ModifiedAt != "" {
		if err := validateProvenanceTime(source.ModifiedAt); err != nil {
			return err
		}
	}
	return nil
}

func InsertPushSourceTx(
	ctx context.Context, tx *sql.Tx, source PushSource, nodeID int64,
	provenanceIdentity, blobHash string, size int64, acceptedAt string,
) error {
	record := MetadataPushSource{
		Type: MetadataPushSourceType, PushName: source.Name, SourceRef: source.Ref,
		NodeID: nodeID, ProvenanceIdentity: provenanceIdentity,
		BlobHash: blobHash, Size: size, AcceptedAt: acceptedAt,
	}
	if err := ValidatePushSourceRecord(record); err != nil {
		return fmt.Errorf("validating pushed source %q/%q: %w", source.Name, source.Ref, err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO push_sources(
		push_name,source_ref,node_id,provenance_identity,blob_hash,size,accepted_at
	) VALUES($1,$2,$3,$4,$5,$6,$7)
	ON CONFLICT(push_name,source_ref) DO UPDATE SET
		node_id=excluded.node_id,
		provenance_identity=excluded.provenance_identity,
		blob_hash=excluded.blob_hash,
		size=excluded.size,
		accepted_at=excluded.accepted_at`,
		record.PushName, record.SourceRef, record.NodeID, record.ProvenanceIdentity,
		record.BlobHash, record.Size, record.AcceptedAt); err != nil {
		return fmt.Errorf("recording pushed source %q/%q: %w", source.Name, source.Ref, err)
	}
	return nil
}

func ValidatePushSourceRecord(record MetadataPushSource) error {
	if record.Type != MetadataPushSourceType || record.NodeID <= 0 || record.Size < 0 {
		return errors.New("invalid push source cursor")
	}
	if err := ValidatePushSource(PushSource{Name: record.PushName, Ref: record.SourceRef}); err != nil {
		return err
	}
	if _, err := packstore.ParseHash(record.ProvenanceIdentity); err != nil {
		return fmt.Errorf("invalid push source provenance identity: %w", err)
	}
	if _, err := packstore.ParseHash(record.BlobHash); err != nil {
		return fmt.Errorf("invalid push source blob hash: %w", err)
	}
	return corestore.CheckMetadataTime("push source accepted_at", record.AcceptedAt)
}
