package processingstore

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"unicode/utf8"

	"go.kenn.io/docbank/internal/canonical"
	"go.kenn.io/docbank/internal/corestore"
)

// ErrMediaSourceConflict reports a stale source head or reuse of immutable
// source-version identity with different authority.
var ErrMediaSourceConflict = errors.New("media source revision conflict")

// ErrMediaRecordingTrashed refuses a resubmission of a trashed recording;
// accepting it would report success for a document the user cannot see.
var ErrMediaRecordingTrashed = errors.New("this recording is already stored but is in the trash")

// MediaSourceVersionInput publishes one exact retained recording revision.
// ExpectedHeadRevision is zero when the source has no published head.
type MediaSourceVersionInput struct {
	ID, SourceID, ContentVersionID, CaptureJSON string
	Revision, ExpectedHeadRevision              int64
	BindOccurrenceIDs                           []string
}

// MediaSourceKey returns the vault-scoped identity for supplied bytes or one
// provider recording. Remote source material is represented only by its
// digest; caller references never enter portable source authority.
func MediaSourceKey(kind, vaultUID, provider, originScope, sourceKey string) (string, error) {
	if err := corestore.ValidateUUIDv4(vaultUID); err != nil {
		return "", fmt.Errorf("invalid media vault identity: %w", err)
	}
	if !utf8.ValidString(sourceKey) || sourceKey == "" || len(sourceKey) > 8192 {
		return "", errors.New("invalid media source key")
	}
	switch kind {
	case "supplied_media":
		if provider != "" || originScope != "" || !canonical.IsSHA256Hex(sourceKey) {
			return "", errors.New("supplied source key must be the sealed digest")
		}
	case "remote_recording":
		if provider == "" || originScope == "" || len(provider) > 128 || len(originScope) > 256 ||
			!utf8.ValidString(provider) || !utf8.ValidString(originScope) {
			return "", errors.New("remote source requires provider and scope")
		}
	default:
		return "", errors.New("unknown media source kind")
	}
	h := sha256.New()
	for _, value := range []string{"media-source/v1", kind, vaultUID, provider, originScope, sourceKey} {
		_, _ = fmt.Fprintf(h, "%d:%s", len(value), value)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// PublishMediaSourceVersion atomically appends an immutable revision and binds only explicitly selected pending occurrences.
func (s *Processing) PublishMediaSourceVersion(ctx context.Context, in MediaSourceVersionInput) error {
	if err := validateMediaSourceVersionInput(in); err != nil {
		return err
	}
	return s.WithLogicalTx(ctx, func(tx *sql.Tx) error { return s.PublishMediaSourceVersionTx(ctx, tx, in) })
}

func (s *Processing) PublishMediaSourceVersionTx(ctx context.Context, tx *sql.Tx, in MediaSourceVersionInput) error {
	if err := validateMediaSourceVersionInput(in); err != nil {
		return err
	}
	var exists int
	if err := tx.QueryRowContext(ctx, `SELECT 1 FROM content_versions WHERE version_id=$1`, in.ContentVersionID).Scan(&exists); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return corestore.ErrNotFound
		}
		return err
	}
	var sourceID string
	if err := tx.QueryRowContext(ctx, `SELECT source_id FROM media_sources WHERE source_id=$1`, corestore.StoredString(s.PostgresSchema != "", in.SourceID)).Scan(&sourceID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return corestore.ErrNotFound
		}
		return err
	}
	var currentRevision int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(revision),0) FROM media_source_versions WHERE source_id=$1`, corestore.StoredString(s.PostgresSchema != "", in.SourceID)).Scan(&currentRevision); err != nil {
		return err
	}
	if currentRevision != in.ExpectedHeadRevision || in.Revision != currentRevision+1 {
		return ErrMediaSourceConflict
	}
	for _, occurrenceID := range in.BindOccurrenceIDs {
		var occurrenceSource string
		var bound sql.NullString
		if err := tx.QueryRowContext(ctx, `SELECT source_id,source_version_id FROM media_occurrences
				WHERE occurrence_id=$1`, corestore.StoredString(s.PostgresSchema != "", occurrenceID)).Scan(&occurrenceSource, &bound); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return corestore.ErrNotFound
			}
			return err
		}
		if occurrenceSource != in.SourceID || bound.Valid {
			return ErrMediaOccurrenceConflict
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO media_source_versions(
			source_version_id,source_id,revision,content_version_id,capture_json,created_at
		) VALUES($1,$2,$3,$4,$5,$6)`, corestore.StoredString(s.PostgresSchema != "", in.ID), corestore.StoredString(s.PostgresSchema != "", in.SourceID), in.Revision, in.ContentVersionID, in.CaptureJSON, corestore.NowRFC3339()); err != nil {
		if s.IsUniqueViolation(err) {
			return ErrMediaSourceConflict
		}
		return fmt.Errorf("publishing media source version: %w", err)
	}
	for _, occurrenceID := range in.BindOccurrenceIDs {
		if _, err := tx.ExecContext(ctx, `UPDATE media_occurrences SET source_version_id=$1
				WHERE occurrence_id=$2 AND source_id=$3 AND source_version_id IS NULL`, corestore.StoredString(s.PostgresSchema != "", in.ID), corestore.StoredString(s.PostgresSchema != "", occurrenceID), corestore.StoredString(s.PostgresSchema != "", in.SourceID)); err != nil {
			return err
		}
	}
	return nil
}

func validateMediaSourceVersionInput(in MediaSourceVersionInput) error {
	for _, field := range []struct {
		name, value string
	}{
		{"media source version ID", in.ID},
		{"media source ID", in.SourceID},
		{"media content version ID", in.ContentVersionID},
	} {
		if err := ValidateBoundedMediaText(field.name, field.value, 256, false); err != nil {
			return err
		}
	}
	if in.Revision < 1 || in.ExpectedHeadRevision < 0 || len(in.CaptureJSON) == 0 || len(in.CaptureJSON) > 64<<10 {
		return ErrMediaSourceConflict
	}
	if err := CanonicalJSONText(in.CaptureJSON, "media capture claim"); err != nil {
		return ErrMediaSourceConflict
	}
	seen := make(map[string]struct{}, len(in.BindOccurrenceIDs))
	for _, id := range in.BindOccurrenceIDs {
		if err := ValidateBoundedMediaText("media occurrence ID", id, 256, false); err != nil {
			return err
		}
		if _, exists := seen[id]; exists {
			return ErrMediaOccurrenceConflict
		}
		seen[id] = struct{}{}
	}
	return nil
}
