package processingstore

import (
	"context"
	"database/sql"
	"encoding/json/v2"

	"go.kenn.io/docbank/internal/corestore"
)

func InvalidateNodeVectorMembershipTx(ctx context.Context, tx *sql.Tx, postgres bool, nodes []int64, imagesOnly bool) error {
	if !postgres || len(nodes) == 0 {
		return nil
	}
	encoded, err := json.Marshal(nodes)
	if err != nil {
		return err
	}
	return corestore.InvalidateVectorMembershipTx(ctx, tx, true, `SELECT h.vector_space_id
 FROM embedding_heads h JOIN nodes n ON n.current_version_id=h.content_version_id
 WHERE n.id IN (SELECT value::bigint FROM jsonb_array_elements_text($1::jsonb))
 AND (NOT $2 OR h.input_kind='image')`, string(encoded), imagesOnly)
}

// DeleteEmbeddingHeadsTx: Capture the affected spaces before deleting their last head. Cascades cannot
// recover those identities afterwards. Keep SQLite's statement and trigger owner.
func DeleteEmbeddingHeadsTx(ctx context.Context, tx *sql.Tx, postgres bool, where string, args ...any) (sql.Result, error) {
	if err := corestore.InvalidateVectorMembershipTx(ctx, tx, postgres, `SELECT vector_space_id FROM embedding_heads WHERE `+where, args...); err != nil {
		return nil, err
	}
	return tx.ExecContext(ctx, `DELETE FROM embedding_heads WHERE `+where, args...)
}

func DeleteRenditionHeadsTx(ctx context.Context, tx *sql.Tx, postgres bool, where string, args ...any) (sql.Result, error) {
	if err := corestore.InvalidateVectorMembershipTx(ctx, tx, postgres, `SELECT h.vector_space_id FROM embedding_heads h
 JOIN embedding_sets es ON es.embedding_set_id=h.embedding_set_id
 JOIN embedding_input_generations g ON g.generation_id=es.input_generation_id
 WHERE es.input_kind<>'image' AND g.attachment_id IN (SELECT attachment_id FROM rendition_heads WHERE `+where+`)`, args...); err != nil {
		return nil, err
	}
	return tx.ExecContext(ctx, `DELETE FROM rendition_heads WHERE `+where, args...)
}
