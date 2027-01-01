package photostore

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/vaultrecord"
	"slices"
)

// TrashPhotoAsset moves every live member to recoverable trash atomically.
func (s *Photos) TrashPhotoAsset(ctx context.Context, assetID string, revision int64) (PhotoAsset, error) {
	unlock, err := s.lockPhotoPublication(ctx, assetID)
	if err != nil {
		return PhotoAsset{}, err
	}
	defer unlock()
	var asset PhotoAsset
	err = s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		current, err := s.photoAssetForMutationTx(ctx, tx, assetID, revision, "trash")
		if err != nil {
			return err
		}
		nodes := make([]corestore.Node, 0, len(current.Files))
		for _, file := range current.Files {
			node, err := corestore.NodeByIDTx(ctx, tx, file.NodeID)
			if err != nil {
				return err
			}
			nodes = append(nodes, node)
		}
		audited, err := corestore.AuditAuthorityActiveTx(ctx, tx)
		if err != nil {
			return err
		}
		var trashed int
		asset, trashed, err = s.trashPhotoAssetTx(ctx, tx, current, nodes, audited)
		if err == nil && trashed == 0 {
			return fmt.Errorf("%w: photo has no live files to trash", vaultrecord.ErrInvalidPhotoAsset)
		}
		return err
	})
	return asset, err
}

// trashPhotoAssetTx trashes the live nodes, through audited trash when the
// caller found audit authority active in this transaction.
func (s *Photos) trashPhotoAssetTx(
	ctx context.Context, tx *sql.Tx, asset PhotoAsset, nodes []corestore.Node, audited bool,
) (PhotoAsset, int, error) {
	trashed := 0
	now, err := corestore.NextTrashTimestampTx(ctx, tx, corestore.NowRFC3339())
	if err != nil {
		return PhotoAsset{}, 0, err
	}
	for _, n := range nodes {
		if n.TrashedAt != nil {
			continue
		}
		if audited {
			_, _, err = s.TrashAuditedTx(ctx, tx, n, n.Revision, true)
		} else {
			err = s.TrashNodeTx(ctx, tx, n, now, true)
		}
		if err != nil {
			err = fmt.Errorf("photo %s, file %q: %w", asset.ID, n.Name, err)
			return PhotoAsset{}, 0, err
		}
		trashed++
	}
	if trashed == 0 {
		return PhotoAsset{}, 0, nil
	}
	result, err := s.commitPhotoAssetTx(ctx, tx, asset, asset, "trash")
	if err == nil {
		err = s.RefreshPhotoAssetWorkTx(ctx, tx, asset.ID)
	}
	return result, trashed, err
}

type photoTrashGroup struct {
	roots  map[int64]corestore.Node
	assets map[string]PhotoAsset
	live   bool
}

func trashRootTx(ctx context.Context, tx *sql.Tx, node corestore.Node) (corestore.Node, error) {
	for node.TrashedAt != nil {
		var name sql.NullString
		if err := tx.QueryRowContext(ctx, `SELECT trash_name FROM nodes WHERE id=$1`, node.ID).Scan(&name); err != nil {
			return corestore.Node{}, err
		}
		if name.Valid {
			return node, nil
		}
		if node.ParentID == nil {
			break
		}
		parent, err := corestore.NodeByIDTx(ctx, tx, *node.ParentID)
		if err != nil {
			return corestore.Node{}, err
		}
		if parent.TrashedAt == nil || *parent.TrashedAt != *node.TrashedAt {
			break
		}
		node = parent
	}
	return corestore.Node{}, fmt.Errorf("node %d has no trash root: %w", node.ID, corestore.ErrNotTrashed)
}

func photoTrashGroupTx(ctx context.Context, tx *sql.Tx, root corestore.Node) (photoTrashGroup, error) {
	group := photoTrashGroup{roots: map[int64]corestore.Node{root.ID: root}, assets: map[string]PhotoAsset{}}
	pending := []corestore.Node{root}
	for i := 0; i < len(pending); i++ {
		node := pending[i]
		ids, err := func() (ids []string, err error) {
			rows, err := tx.QueryContext(ctx, `WITH RECURSIVE tree(id) AS (
 SELECT id FROM nodes WHERE id=$1
 UNION ALL SELECT child.id FROM nodes child JOIN tree ON child.parent_id=tree.id)
 SELECT DISTINCT asset_id FROM photo_files WHERE asset_id IS NOT NULL AND node_id IN (SELECT id FROM tree)`, node.ID)
			if err != nil {
				return nil, err
			}
			defer func() {
				if closeErr := rows.Close(); err == nil {
					err = closeErr
				}
			}()
			for rows.Next() {
				var id string
				if err := rows.Scan(&id); err != nil {
					return nil, err
				}
				ids = append(ids, id)
			}
			return ids, rows.Err()
		}()
		if err != nil {
			return group, err
		}
		for _, id := range ids {
			if _, seen := group.assets[id]; seen {
				continue
			}
			asset, err := PhotoAssetByIDQuery(ctx, tx, id)
			if err != nil {
				return group, err
			}
			group.assets[id] = asset
			for _, file := range asset.Files {
				member, err := corestore.NodeByIDTx(ctx, tx, file.NodeID)
				if err != nil {
					return group, err
				}
				if member.TrashedAt == nil {
					group.live = true
					continue
				}
				peer, err := trashRootTx(ctx, tx, member)
				if err != nil {
					return group, err
				}
				if _, seen := group.roots[peer.ID]; !seen {
					group.roots[peer.ID] = peer
					pending = append(pending, peer)
				}
			}
		}
	}
	return group, nil
}

// restoreRootTx restores one trash root and the imported text that was trashed
// with the recordings in it.
func restoreRootTx(ctx context.Context, s *Photos, tx *sql.Tx, node corestore.Node, active bool) (corestore.Node, error) {
	if node.TrashedAt == nil {
		return corestore.Node{}, fmt.Errorf("node %d: %w", node.ID, corestore.ErrNotTrashed)
	}
	texts, err := trashedRecordingTextTx(ctx, tx, *node.TrashedAt)
	if err != nil {
		return corestore.Node{}, err
	}
	restored, err := restoreSubtreeTx(ctx, s, tx, node, active)
	if err != nil {
		return corestore.Node{}, err
	}
	for _, text := range texts {
		// In an audited vault, text whose folder is gone stays in the trash.
		if _, err := restoreSubtreeTx(ctx, s, tx, text, active); err != nil &&
			!errors.Is(err, corestore.ErrAuditMutationUnsupported) {
			return corestore.Node{}, fmt.Errorf("restoring recording text %q: %w", text.Name, err)
		}
	}
	return restored, nil
}

func restoreSubtreeTx(ctx context.Context, s *Photos, tx *sql.Tx, node corestore.Node, active bool) (corestore.Node, error) {
	if active {
		return s.restoreAuditedTx(ctx, tx, node, node.Revision)
	}
	target, err := s.RestoreTargetTx(ctx, tx, node)
	if err != nil {
		return corestore.Node{}, err
	}
	return s.restoreNodeTx(ctx, tx, node, target, corestore.NowRFC3339())
}

func (s *Photos) RestorePhotoGroupTx(ctx context.Context, tx *sql.Tx, node corestore.Node, ifRev int64, active bool) (corestore.Node, error) {
	if node.TrashedAt == nil {
		return corestore.Node{}, fmt.Errorf("node %d: %w", node.ID, corestore.ErrNotTrashed)
	}
	if ifRev != corestore.UnconditionalRev && node.Revision != ifRev {
		return corestore.Node{}, fmt.Errorf("node %d at revision %d, expected %d: %w",
			node.ID, node.Revision, ifRev, corestore.ErrStaleRevision)
	}
	_, owned, err := photoAssetOwningNodeTx(ctx, tx, node.ID)
	if err != nil {
		return corestore.Node{}, err
	}
	if !owned && !node.IsDir() {
		return restoreRootTx(ctx, s, tx, node, active)
	}
	root := node
	if owned {
		root, err = trashRootTx(ctx, tx, node)
		if err != nil {
			return corestore.Node{}, err
		}
	}
	group, err := photoTrashGroupTx(ctx, tx, root)
	if err != nil {
		return corestore.Node{}, err
	}
	if len(group.assets) == 0 {
		return restoreRootTx(ctx, s, tx, root, active)
	}
	order, err := photoRestoreOrderTx(ctx, tx, group.roots)
	if err != nil {
		return corestore.Node{}, err
	}
	for _, id := range order {
		current, err := corestore.NodeByIDTx(ctx, tx, id)
		if err != nil {
			return corestore.Node{}, err
		}
		if _, err = restoreRootTx(ctx, s, tx, current, active); err != nil {
			return corestore.Node{}, err
		}
	}
	for _, asset := range group.assets {
		if _, err := s.commitPhotoAssetTx(ctx, tx, asset, asset, "restore"); err != nil {
			return corestore.Node{}, err
		}
		if err := s.RefreshPhotoAssetWorkTx(ctx, tx, asset.ID); err != nil {
			return corestore.Node{}, err
		}
	}
	return corestore.NodeByIDTx(ctx, tx, node.ID)
}

func photoRestoreOrderTx(ctx context.Context, tx *sql.Tx, roots map[int64]corestore.Node) ([]int64, error) {
	dependencies := map[int64]int64{}
	var ids []int64
	for id := range roots {
		ids = append(ids, id)
		var parent sql.NullInt64
		if err := tx.QueryRowContext(ctx, `SELECT trash_parent FROM nodes WHERE id=$1`, id).Scan(&parent); err != nil {
			return nil, err
		}
		for parent.Valid {
			if _, selected := roots[parent.Int64]; selected {
				dependencies[id] = parent.Int64
				break
			}
			err := tx.QueryRowContext(ctx, `SELECT parent_id FROM nodes WHERE id=$1`, parent.Int64).Scan(&parent)
			if err == sql.ErrNoRows {
				break
			}
			if err != nil {
				return nil, err
			}
		}
	}
	slices.Sort(ids)
	var order []int64
	state := map[int64]int{}
	var visit func(int64) error
	visit = func(id int64) error {
		if state[id] == 2 {
			return nil
		}
		if state[id] == 1 {
			return fmt.Errorf("trash root %d has a cyclic original-parent dependency", id)
		}
		state[id] = 1
		if parent, ok := dependencies[id]; ok {
			if err := visit(parent); err != nil {
				return err
			}
		}
		state[id] = 2
		order = append(order, id)
		return nil
	}
	for _, id := range ids {
		if err := visit(id); err != nil {
			return nil, err
		}
	}
	return order, nil
}

// PhotoTrashSelection is one trash-empty batch. Held counts eligible roots kept
// because a connected photo member is live, too new, or retained.
type PhotoTrashSelection struct {
	Query string
	Args  []any
	More  bool
	Held  int64
}

func (s *Photos) PhotoTrashSelectionTx(ctx context.Context, tx *sql.Tx, eligibleWhere string, args []any, maxRoots int) (PhotoTrashSelection, error) {
	// Walk upward from photo members once, so ordinary folders need no inspection.
	rows, err := tx.QueryContext(ctx, `WITH RECURSIVE photo_nodes(id) AS (
 SELECT node_id FROM photo_files WHERE asset_id IS NOT NULL
 UNION SELECT n.parent_id FROM nodes n JOIN photo_nodes p ON n.id=p.id WHERE n.parent_id IS NOT NULL)
 SELECT id, id IN (SELECT id FROM photo_nodes) FROM nodes WHERE `+eligibleWhere+` ORDER BY trashed_at ASC, id ASC`, args...)
	if err != nil {
		return PhotoTrashSelection{}, err
	}
	defer func() { _ = rows.Close() }()
	type candidate struct {
		id    int64
		photo bool
	}
	var candidates []candidate
	eligible := map[int64]bool{}
	for rows.Next() {
		var item candidate
		if err := rows.Scan(&item.id, &item.photo); err != nil {
			return PhotoTrashSelection{}, err
		}
		candidates = append(candidates, item)
		eligible[item.id] = true
	}
	if err := rows.Err(); err != nil {
		return PhotoTrashSelection{}, err
	}
	if err := rows.Close(); err != nil {
		return PhotoTrashSelection{}, err
	}
	seen := map[int64]bool{}
	var selected []int64
	more := false
	var held int64
	for _, candidate := range candidates {
		id := candidate.id
		if seen[id] {
			continue
		}
		if !candidate.photo {
			if maxRoots > 0 && len(selected) >= maxRoots {
				more = true
				break
			}
			selected = append(selected, id)
			continue
		}
		node, err := corestore.NodeByIDTx(ctx, tx, id)
		if err != nil {
			return PhotoTrashSelection{}, err
		}
		group, err := photoTrashGroupTx(ctx, tx, node)
		if err != nil {
			return PhotoTrashSelection{}, err
		}
		allowed := !group.live
		for peer := range group.roots {
			seen[peer] = true
			allowed = allowed && eligible[peer]
		}
		if !allowed {
			for peer := range group.roots {
				if eligible[peer] {
					held++
				}
			}
			continue
		}
		if maxRoots > 0 && len(selected) >= maxRoots {
			more = true
			break
		}
		for peer := range group.roots {
			selected = append(selected, peer)
		}
	}
	encoded, err := json.Marshal(selected)
	if err != nil {
		return PhotoTrashSelection{}, err
	}
	return PhotoTrashSelection{
		Query: `SELECT CAST(value AS BIGINT) FROM ` + (corestore.MetadataJSONDialect{Postgres: s.PostgresSchema != ""}).ArrayValues("$1"), Args: []any{string(encoded)}, More: more, Held: held,
	}, nil
}
