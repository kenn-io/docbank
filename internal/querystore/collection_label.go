package querystore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"go.kenn.io/docbank/internal/corestore"
)

// ErrInvalidCollectionLabel reports a label outside the canonical name policy.
var ErrInvalidCollectionLabel = errors.New("invalid collection label")

// CollectionLabel is the separately revisioned mutable name authority for one
// operational ingest collection.
type CollectionLabel struct {
	IngestID  string
	Label     *string
	Revision  int64
	UpdatedAt string
}

func NormalizeOptionalCollectionLabel(label *string) (string, bool, error) {
	if label == nil {
		return "", false, nil
	}
	normalized, err := normalizeLabelName(*label, ErrInvalidCollectionLabel)
	if err != nil {
		return "", false, err
	}
	return normalized, true, nil
}

func CollectionLabelTx(
	ctx context.Context, q corestore.RowQuerier, ingestID string, postgres bool,
) (CollectionLabel, bool, error) {
	var startedAt string
	var label, updatedAt, retained sql.NullString
	var revision sql.NullInt64
	err := q.QueryRowContext(ctx, `WITH `+CollectionMembershipSQL(postgres)+`
		SELECT i.started_at, l.label, l.revision, l.updated_at, l.ingest_id
		FROM ingests i LEFT JOIN collection_labels l ON l.ingest_id=i.id
		WHERE i.id=$1 AND NOT (`+(corestore.ProvenanceSQLDialect{Postgres: postgres}).Embedded("i.source_kind")+`)
		  AND (l.ingest_id IS NOT NULL OR EXISTS(
			SELECT 1 FROM collection_members cm WHERE cm.ingest_id=i.id
		  ))`, ingestID).Scan(&startedAt, &label, &revision, &updatedAt, &retained)
	if errors.Is(err, sql.ErrNoRows) {
		return CollectionLabel{}, false, corestore.ErrNotFound
	}
	if err != nil {
		return CollectionLabel{}, false, fmt.Errorf("reading collection label %q: %w", ingestID, err)
	}
	result := CollectionLabel{
		IngestID: ingestID, Label: corestore.StringPtr(label), Revision: 1, UpdatedAt: startedAt,
	}
	if retained.Valid {
		result.Revision = revision.Int64
		result.UpdatedAt = updatedAt.String
	}
	return result, retained.Valid, nil
}

// CollectionLabel returns the current label fence. Eligible unlabeled runs
// expose a virtual null label at revision one and their immutable start time.
func (s *Query) CollectionLabel(ctx context.Context, id string) (CollectionLabel, error) {
	if err := corestore.ValidateUUIDv4(id); err != nil {
		return CollectionLabel{}, fmt.Errorf("collection %q: %w", id, corestore.ErrNotFound)
	}
	label, _, err := CollectionLabelTx(ctx, s.DB, id, s.PostgresSchema != "")
	return label, err
}

// SetCollectionLabel applies one revision-fenced label mutation. Clearing a
// retained label preserves its row and revision history.
func (s *Query) SetCollectionLabel(
	ctx context.Context, id string, revision int64, label *string,
) (CollectionLabel, error) {
	if err := corestore.ValidateUUIDv4(id); err != nil {
		return CollectionLabel{}, fmt.Errorf("collection %q: %w", id, corestore.ErrNotFound)
	}
	normalizedValue, hasLabel, err := NormalizeOptionalCollectionLabel(label)
	if err != nil {
		return CollectionLabel{}, err
	}
	var normalized *string
	if hasLabel {
		normalized = &normalizedValue
	}
	var result CollectionLabel
	err = s.WithLogicalTx(ctx, func(tx *sql.Tx) error {
		current, retained, err := CollectionLabelTx(ctx, tx, id, s.PostgresSchema != "")
		if err != nil {
			return err
		}
		if revision != current.Revision {
			return fmt.Errorf("collection label %q at revision %d, expected %d: %w",
				id, current.Revision, revision, corestore.ErrStaleRevision)
		}
		if equalOptionalStrings(current.Label, normalized) {
			result = current
			return nil
		}
		updatedAt := monotonicCollectionLabelTime(current.UpdatedAt)
		if !retained {
			_, err = tx.ExecContext(ctx, `INSERT INTO collection_labels(
				ingest_id,label,revision,updated_at
			) VALUES($1,$2,2,$3)`, id, normalized, updatedAt)
		} else {
			_, err = tx.ExecContext(ctx, `UPDATE collection_labels
				SET label=$1, revision=revision+1, updated_at=$2
				WHERE ingest_id=$3`, normalized, updatedAt, id)
		}
		if err != nil {
			if s.IsUniqueViolation(err) {
				return fmt.Errorf("collection label %q: %w", optionalString(normalized), corestore.ErrExists)
			}
			return fmt.Errorf("updating collection label %q: %w", id, err)
		}
		result, _, err = CollectionLabelTx(ctx, tx, id, s.PostgresSchema != "")
		return err
	})
	if err != nil {
		return CollectionLabel{}, err
	}
	return result, nil
}

func equalOptionalStrings(left, right *string) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}

func optionalString(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func monotonicCollectionLabelTime(prior string) string {
	now := corestore.CatalogTimestamp()
	if now < prior {
		return prior
	}
	return now
}
