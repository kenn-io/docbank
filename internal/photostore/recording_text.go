package photostore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
)

// recordingTextFrom selects the documents that hold a recording's imported
// transcripts and captions. A document someone has since edited is their own
// work, so it no longer counts.
const recordingTextFrom = ` FROM media_input_artifacts input
	JOIN content_versions stored ON stored.version_id=input.content_version_id
	JOIN nodes n ON n.id=stored.node_id
	JOIN content_versions latest ON latest.version_id=n.current_version_id AND latest.blob_hash=stored.blob_hash
	JOIN media_occurrences occurrence ON occurrence.occurrence_id=input.occurrence_id
	JOIN media_source_versions source ON source.source_version_id=input.source_version_id
	JOIN content_versions recorded ON recorded.version_id=source.content_version_id
	JOIN nodes recording ON recording.id=recorded.node_id
	WHERE input.kind IN ('` + processingstore.MediaInputTranscript + `','` + processingstore.MediaInputCaption + `')`

// trashRecordingTextTx trashes the live transcripts and captions of the
// recordings that match, unless another live recording still uses them.
func (s *Photos) trashRecordingTextTx(ctx context.Context, tx *sql.Tx, match string, arg any) error {
	nodes, err := recordingTextTx(ctx, tx, match+` AND n.trashed_at IS NULL AND NOT EXISTS (
		SELECT 1 FROM content_versions sibling
		JOIN media_input_artifacts used ON used.content_version_id=sibling.version_id
		JOIN media_occurrences user_occurrence ON user_occurrence.occurrence_id=used.occurrence_id
		JOIN media_source_versions user_source ON user_source.source_version_id=used.source_version_id
		JOIN content_versions user_recorded ON user_recorded.version_id=user_source.content_version_id
		JOIN nodes user_recording ON user_recording.id=user_recorded.node_id
		WHERE sibling.node_id=n.id AND user_occurrence.visible=1 AND user_recording.trashed_at IS NULL)`, arg)
	if err != nil || len(nodes) == 0 {
		return err
	}
	audited, err := corestore.AuditAuthorityActiveTx(ctx, tx)
	if err != nil {
		return err
	}
	now, err := corestore.NextTrashTimestampTx(ctx, tx, corestore.NowRFC3339())
	if err != nil {
		return err
	}
	for _, node := range nodes {
		if audited {
			_, _, err = s.trashSubtreeAuditedTx(ctx, tx, node, node.Revision, false)
		} else {
			err = s.TrashSubtreeTx(ctx, tx, node, now, false)
		}
		if err != nil && !errors.Is(err, corestore.ErrAuditMutationUnsupported) {
			return fmt.Errorf("trashing recording text %q: %w", node.Name, err)
		}
	}
	return nil
}

// trashedRecordingTextTx lists the transcripts and captions that left with the
// recordings trashed at the given time. One trashed before its recording was
// removed on its own, so it stays in the trash.
func trashedRecordingTextTx(ctx context.Context, tx *sql.Tx, trashedAt string) ([]corestore.Node, error) {
	return recordingTextTx(ctx, tx, `recording.trashed_at=$1 AND occurrence.visible=1
		AND n.trash_name IS NOT NULL AND n.trashed_at>=recording.trashed_at`, trashedAt)
}

func recordingTextTx(ctx context.Context, tx *sql.Tx, match string, arg any) ([]corestore.Node, error) {
	var ids []int64
	if err := corestore.QueryRows(ctx, tx, `SELECT DISTINCT n.id`+recordingTextFrom+` AND `+match+` ORDER BY n.id`,
		[]any{arg}, func(rows *sql.Rows) error {
			var id int64
			if err := rows.Scan(&id); err != nil {
				return err
			}
			ids = append(ids, id)
			return nil
		}); err != nil {
		return nil, fmt.Errorf("listing recording text: %w", err)
	}
	nodes := make([]corestore.Node, 0, len(ids))
	for _, id := range ids {
		node, err := corestore.NodeByIDTx(ctx, tx, id)
		if err != nil {
			return nil, err
		}
		nodes = append(nodes, node)
	}
	return nodes, nil
}
