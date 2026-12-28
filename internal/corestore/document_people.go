package corestore

import (
	"context"
	"database/sql"
	"slices"
)

func InvalidateDocumentPeopleForVersionsTx(ctx context.Context, tx *sql.Tx, versionIDs []string) error {
	var removed int64
	for _, versionID := range slices.Compact(slices.Sorted(slices.Values(versionIDs))) {
		for _, query := range []string{
			`DELETE FROM document_people_heads WHERE content_version_id=$1`,
			`DELETE FROM document_people WHERE content_version_id=$1`,
		} {
			result, err := tx.ExecContext(ctx, query, versionID)
			if err != nil {
				return err
			}
			count, err := result.RowsAffected()
			if err != nil {
				return err
			}
			removed += count
		}
	}
	if removed == 0 {
		return nil
	}
	_, err := tx.ExecContext(ctx, `UPDATE document_people_state
		SET publication_epoch=publication_epoch+1,updated_at=$1 WHERE singleton=1`, NowRFC3339())
	return err
}

func BoolInt(value bool) int {
	if value {
		return 1
	}
	return 0
}
