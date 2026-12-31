package photostore

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"fmt"
	"maps"
	"slices"

	"go.kenn.io/docbank/internal/auditstore"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
)

func (s *Photos) TrashSubtreeTx(ctx context.Context, tx *sql.Tx, n corestore.Node, now string, wholePhoto bool) error {
	assets := map[string]bool{}
	var changeIDs []int64
	removed, trashedNodes := map[string]int64{}, map[int64]corestore.Node{}
	if err := corestore.QueryRows(ctx, tx, `
			WITH RECURSIVE subtree(id) AS (
				SELECT id FROM nodes WHERE id = $1
				UNION ALL
				SELECT n.id FROM nodes n
				JOIN subtree st ON n.parent_id = st.id
				WHERE n.trashed_at IS NULL
			)
			UPDATE nodes SET trashed_at = $2, revision = revision + 1, modified_at = $3
			WHERE id IN (SELECT id FROM subtree)
			RETURNING id,name,parent_id,
            (SELECT f.asset_id FROM photo_files f
             WHERE f.node_id=nodes.id AND f.role<>'sidecar' AND EXISTS (
                 SELECT 1 FROM photo_files other WHERE other.asset_id=f.asset_id
                 AND other.file_id<>f.file_id AND other.role<>'sidecar')),
            (SELECT sidecar_of_file_id FROM photo_files WHERE node_id=nodes.id),
			(SELECT o.node_id FROM photo_files f JOIN photo_files o ON o.file_id=f.sidecar_of_file_id WHERE f.node_id=nodes.id)`, []any{n.ID, now, now}, func(rows *sql.Rows) error {
		var node corestore.Node
		var assetID, fileID sql.NullString
		var originalNode sql.NullInt64
		if err := rows.Scan(&node.ID, &node.Name, &node.ParentID, &assetID, &fileID, &originalNode); err != nil {
			return err
		}
		if assetID.Valid {
			assets[assetID.String] = true
		}
		changeIDs = append(changeIDs, node.ID)
		trashedNodes[node.ID] = node
		if fileID.Valid {
			removed[fileID.String] = originalNode.Int64
		}
		return nil
	}); err != nil {
		return fmt.Errorf("trashing subtree of node %d: %w", n.ID, err)
	}
	// Detach the trash root from its original parent (parent_id has ON
	// DELETE CASCADE, so leaving it in place would silently destroy this
	// trash root if the original parent were ever hard-deleted). The
	// origin travels in trash_parent/trash_name; parent_id points at the
	// tree root because the one_root index forbids a second NULL parent.
	if _, err := tx.ExecContext(ctx, `UPDATE nodes SET parent_id = $1, trash_parent = $2, trash_name = $3 WHERE id = $4`,
		s.Root, *n.ParentID, n.Name, n.ID); err != nil {
		return fmt.Errorf("recording trash origin of node %d: %w", n.ID, err)
	}
	if !wholePhoto {
		if err := s.RefreshPhotoDisplaysTx(ctx, tx, slices.Sorted(maps.Keys(assets)), true); err != nil {
			return err
		}
	}
	for fileID, originalNode := range removed {
		// An original trashed in this operation is ineligible, and its restore brings the sidecar back with it.
		if _, together := trashedNodes[originalNode]; together {
			continue
		}
		if err := s.recordPhotoXMPDetachedTx(ctx, tx, fileID, false); err != nil {
			return err
		}
	}
	if err := corestore.RecordVaultChangesTx(ctx, tx, "trashed", changeIDs...); err != nil {
		return err
	}
	trashedNodes[n.ID] = corestore.Node{ID: n.ID, Name: n.Name, ParentID: &s.Root}
	if err := s.refreshTrashedNodeWorkTx(ctx, tx, trashedNodes, n); err != nil {
		return err
	}
	return corestore.BumpRevisionTx(ctx, tx, *n.ParentID, now)
}

// TrashNodeTx trashes a live node n (pre-checked by the caller) and its live
// subtree within the caller's transaction, along with the imported text of the
// recordings in it.
func (s *Photos) TrashNodeTx(ctx context.Context, tx *sql.Tx, n corestore.Node, now string, wholePhoto bool) error {
	if err := s.TrashSubtreeTx(ctx, tx, n, now, wholePhoto); err != nil {
		return err
	}
	return s.trashRecordingTextTx(ctx, tx, `recording.trashed_at=$1`, now)
}

// The mutation returns the names and parents needed for sidecar pairing, so a
// subtree needs no node-by-node metadata reload. Close its result set first.
func (s *Photos) refreshTrashedNodeWorkTx(ctx context.Context, tx *sql.Tx, nodes map[int64]corestore.Node, prior corestore.Node) error {
	if s.PostgresSchema == "" {
		return nil
	}
	ids := make([]int64, 0, len(nodes))
	for id := range nodes {
		ids = append(ids, id)
	}
	if err := processingstore.InvalidateNodeVectorMembershipTx(ctx, tx, true, ids, false); err != nil {
		return err
	}
	for id, node := range nodes {
		var before *corestore.Node
		if id == prior.ID {
			before = &prior
		}
		if err := s.RefreshNodePhotoWorkTx(ctx, tx, node, before); err != nil {
			return err
		}
	}
	return nil
}

func (s *Photos) RestoreDescendantsSQL() string {
	arrayValues := (corestore.MetadataJSONDialect{Postgres: s.PostgresSchema != ""}).ArrayValues("$2")
	return `UPDATE nodes SET trashed_at = NULL, revision = revision + 1, modified_at = $1
		WHERE id IN (SELECT CAST(value AS BIGINT) FROM ` + arrayValues + `) AND id <> $3
		RETURNING id,name,parent_id`
}

func (s *Photos) restoreNodeTx(
	ctx context.Context, tx *sql.Tx, node corestore.Node, target auditstore.RestoreTarget, now string,
) (corestore.Node, error) {
	ids, err := auditstore.TrashedSubtreeIDsTx(ctx, tx, node.ID, *node.TrashedAt)
	if err != nil {
		return corestore.Node{}, err
	}
	encodedIDs, err := json.Marshal(ids)
	if err != nil {
		return corestore.Node{}, fmt.Errorf("encoding trashed subtree of node %d: %w", node.ID, err)
	}
	// Reattach the top node FIRST — parent, final (possibly re-suffixed)
	// name, and liveness in one statement. Un-trashing before renaming
	// would trip the live-sibling unique index whenever the original
	// name was reused while this node sat in the trash.
	if _, err := tx.ExecContext(ctx,
		`UPDATE nodes SET parent_id = $1, name = $2, trashed_at = NULL,
		        trash_parent = NULL, trash_name = NULL,
		        revision = revision + 1, modified_at = $3 WHERE id = $4`,
		target.DestID, target.FinalName, now, node.ID); err != nil {
		return corestore.Node{}, fmt.Errorf("reattaching node %d: %w", node.ID, err)
	}
	// Then un-trash the descendants that share this operation's stamp.
	// Their (parent, name) pairs cannot conflict: nothing could be
	// created under a trashed directory in the interim.
	restoredNodes := map[int64]corestore.Node{node.ID: {ID: node.ID, Name: target.FinalName, ParentID: &target.DestID}}
	if err := corestore.QueryRows(ctx, tx, s.RestoreDescendantsSQL(),
		[]any{now, string(encodedIDs), node.ID}, func(rows *sql.Rows) error {
			var descendant corestore.Node
			if err := rows.Scan(&descendant.ID, &descendant.Name, &descendant.ParentID); err != nil {
				return err
			}
			restoredNodes[descendant.ID] = descendant
			return nil
		}); err != nil {
		return corestore.Node{}, fmt.Errorf("restoring subtree of node %d: %w", node.ID, err)
	}
	if err := s.refreshTrashedNodeWorkTx(ctx, tx, restoredNodes, node); err != nil {
		return corestore.Node{}, err
	}
	if err := corestore.BumpRevisionTx(ctx, tx, target.DestID, now); err != nil {
		return corestore.Node{}, err
	}
	if err := corestore.RecordVaultChangesTx(ctx, tx, "restored", ids...); err != nil {
		return corestore.Node{}, err
	}
	return corestore.NodeByIDTx(ctx, tx, node.ID)
}
