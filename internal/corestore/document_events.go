package corestore

import (
	"context"
	"database/sql"
	"fmt"
)

// InvalidateDocumentEventsForVersionsTx is the transaction seam for callers
// that change event inputs. Input changes, head invalidation, and dirty-state
// publication must commit or roll back together.
func (s *Core) InvalidateDocumentEventsForVersionsTx(
	ctx context.Context, tx *sql.Tx, versionIDs []string,
) (int64, error) {
	if err := InvalidateDocumentPeopleForVersionsTx(ctx, tx, versionIDs); err != nil {
		return 0, fmt.Errorf("invalidating document people: %w", err)
	}
	seen := make(map[string]struct{}, len(versionIDs))
	var invalidated int64
	for _, versionID := range versionIDs {
		if _, duplicate := seen[versionID]; duplicate {
			continue
		}
		seen[versionID] = struct{}{}
		result, err := tx.ExecContext(ctx,
			`DELETE FROM document_event_heads WHERE content_version_id=$1`, versionID)
		if err != nil {
			return 0, fmt.Errorf("invalidating document events for version %s: %w", versionID, err)
		}
		removed, err := result.RowsAffected()
		if err != nil {
			return 0, fmt.Errorf("counting invalidated document events for version %s: %w", versionID, err)
		}
		invalidated += removed

		var retained bool
		if err := tx.QueryRowContext(ctx,
			`SELECT EXISTS(SELECT 1 FROM content_versions WHERE version_id=$1)`, versionID,
		).Scan(&retained); err != nil {
			return 0, fmt.Errorf("checking document event version %s: %w", versionID, err)
		}
		if retained {
			if err := MarkDocumentEventDirtyTx(ctx, tx, versionID, "evidence changed"); err != nil {
				return 0, fmt.Errorf("marking document events for version %s dirty: %w", versionID, err)
			}
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM document_event_generations
			WHERE content_version_id=$1 AND NOT EXISTS(SELECT 1 FROM document_event_heads h
			WHERE h.generation_id=document_event_generations.generation_id)`, versionID); err != nil {
			return 0, fmt.Errorf("collecting unreferenced document event generations: %w", err)
		}
	}

	// SQLite's released delete trigger advances once per removed head.
	if s.PostgresSchema != "" && invalidated > 0 {
		if _, err := tx.ExecContext(ctx, `UPDATE document_event_state
			SET publication_epoch=publication_epoch+$1,updated_at=$2 WHERE singleton=1`, invalidated, NowRFC3339()); err != nil {
			return 0, fmt.Errorf("advancing document event publication epoch: %w", err)
		}
	}
	return invalidated, nil
}
