package processingstore

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"

	"go.kenn.io/docbank/internal/corestore"
)

var ErrInvalidProcessingSourceFence = errors.New("invalid processing source fence")

var ErrProcessingSourceFenceStaleVersion = errors.New("content version is not current and live")

var ErrProcessingSourceFenceScopeTooLarge = errors.New("processing source fence scope is too large")

// ProcessingSourceFenceScopeError reports the complete observed population
// when no exact bounded fence can be returned.
type ProcessingSourceFenceScopeError struct {
	ObservedScopeCount int
}

func (e *ProcessingSourceFenceScopeError) Error() string {
	return fmt.Sprintf("%v: observed %d current live content versions; narrow the source scope",
		ErrProcessingSourceFenceScopeTooLarge, e.ObservedScopeCount)
}

func (e *ProcessingSourceFenceScopeError) Unwrap() error {
	return ErrProcessingSourceFenceScopeTooLarge
}

// ProcessingSourceFenceResolution is exact current/live authority from one read snapshot.
type ProcessingSourceFenceResolution struct {
	ContentVersionIDs  []string
	ObservedScopeCount int
}

// SetMaxSearchSourceFenceIDsForTest overrides MaxSearchSourceFenceIDs for tests.
func (s *Processing) SetMaxSearchSourceFenceIDsForTest(limit int) {
	s.maxSearchSourceFenceIDs = limit
}

func (s *Processing) SearchSourceFenceLimit() int {
	if s.maxSearchSourceFenceIDs > 0 {
		return s.maxSearchSourceFenceIDs
	}
	return MaxSearchSourceFenceIDs
}

func (s *Processing) ResolveExplicitProcessingSourceFence(
	ctx context.Context, ids []string,
) (_ ProcessingSourceFenceResolution, retErr error) {
	defer func() { retErr = corestore.PreserveCanceledDBError(ctx, retErr) }()
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return ProcessingSourceFenceResolution{}, fmt.Errorf("starting source-fence snapshot: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	encoded, err := json.Marshal(ids)
	if err != nil {
		return ProcessingSourceFenceResolution{}, fmt.Errorf("encoding source-fence identities: %w", err)
	}
	rows, err := tx.QueryContext(ctx, `
		WITH requested(version_id) AS (SELECT value FROM json_each(?))
		SELECT requested.version_id,
		       cv.version_id IS NOT NULL,
		       COALESCE(n.current_version_id=requested.version_id AND n.trashed_at IS NULL,0)
		FROM requested
		LEFT JOIN content_versions cv ON cv.version_id=requested.version_id
		LEFT JOIN nodes n ON n.id=cv.node_id
		ORDER BY requested.version_id`, string(encoded))
	if err != nil {
		return ProcessingSourceFenceResolution{}, fmt.Errorf("resolving source-fence identities: %w", err)
	}
	defer func() { _ = rows.Close() }()
	observed := 0
	for rows.Next() {
		var id string
		var exists, currentLive bool
		if err := rows.Scan(&id, &exists, &currentLive); err != nil {
			return ProcessingSourceFenceResolution{}, fmt.Errorf("reading source-fence identities: %w", err)
		}
		observed++
		if !exists {
			return ProcessingSourceFenceResolution{}, fmt.Errorf("content version: %w", corestore.ErrNotFound)
		}
		if !currentLive {
			return ProcessingSourceFenceResolution{}, ErrProcessingSourceFenceStaleVersion
		}
	}
	if err := rows.Err(); err != nil {
		return ProcessingSourceFenceResolution{}, fmt.Errorf("reading source-fence identities: %w", err)
	}
	if observed != len(ids) {
		return ProcessingSourceFenceResolution{}, errors.New("source-fence identity count disagrees")
	}
	if err := tx.Commit(); err != nil {
		return ProcessingSourceFenceResolution{}, fmt.Errorf("closing source-fence snapshot: %w", err)
	}
	return ProcessingSourceFenceResolution{ContentVersionIDs: ids, ObservedScopeCount: observed}, nil
}
