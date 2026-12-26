package store

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"go.kenn.io/docbank/internal/vaultrecord"
	"maps"
	"slices"
	"time"
)

const maxTrashPageSize = 1000

// Trash soft-deletes a live node and its live subtree as a unit. All subtree
// rows share one trashed_at stamp; only the top node records its original
// location for restore. Unless ifRev is UnconditionalRev, the mutation
// fails with ErrStaleRevision unless ifRev matches the node's current
// revision. Returns the node as it stands after trashing, plus its
// pre-trash path — computed inside the same transaction, because trashing
// re-parents the node (making the path uncomputable afterwards) and a
// concurrent ancestor move could stale a path captured beforehand.
func (s *Store) Trash(ctx context.Context, id, ifRev int64) (Node, string, error) {
	s.photoPublicationTreeMu.Lock()
	defer s.photoPublicationTreeMu.Unlock()
	if id == s.rootID {
		return Node{}, "", ErrIsRoot
	}
	var trashed Node
	var origPath string
	err := s.withStorageTx(ctx, func(tx *sql.Tx) error {
		n, err := nodeByIDTx(ctx, tx, id)
		if err != nil {
			return err
		}
		active, err := auditAuthorityActiveTx(ctx, tx)
		if err != nil {
			return err
		}
		if active {
			trashed, origPath, err = s.trashAuditedTx(ctx, tx, n, ifRev, false)
			return err
		}
		if n.TrashedAt != nil {
			return fmt.Errorf("node %d already trashed: %w", id, ErrNotFound)
		}
		if ifRev != UnconditionalRev && n.Revision != ifRev {
			return fmt.Errorf("node %d at revision %d, expected %d: %w",
				id, n.Revision, ifRev, ErrStaleRevision)
		}
		if origPath, err = pathOf(ctx, tx, id); err != nil {
			return err
		}
		if err := s.trashNodeTx(ctx, tx, n, nowRFC3339()); err != nil {
			return err
		}
		trashed, err = nodeByIDTx(ctx, tx, id)
		return err
	})
	if err != nil {
		return Node{}, "", err
	}
	return trashed, origPath, nil
}

// TrashPath resolves path and trashes the node inside one transaction, so a
// concurrent move cannot relocate the node or an ancestor between resolution
// and mutation. Returns the node that was trashed and its canonical
// pre-trash path (see Trash).
func (s *Store) TrashPath(ctx context.Context, path string) (Node, string, error) {
	return s.TrashPathRevision(ctx, path, UnconditionalRev)
}

// TrashPathRevision is TrashPath with an exact optional revision precondition.
func (s *Store) TrashPathRevision(
	ctx context.Context, path string, ifRev int64,
) (Node, string, error) {
	s.photoPublicationTreeMu.Lock()
	defer s.photoPublicationTreeMu.Unlock()
	var trashed Node
	var origPath string
	err := s.withStorageTx(ctx, func(tx *sql.Tx) error {
		n, err := s.nodeByPath(ctx, tx, path)
		if err != nil {
			return fmt.Errorf("resolving %q: %w", path, err)
		}
		if n.ID == s.rootID {
			return ErrIsRoot
		}
		active, err := auditAuthorityActiveTx(ctx, tx)
		if err != nil {
			return err
		}
		if active {
			trashed, origPath, err = s.trashAuditedTx(
				ctx, tx, n, ifRev, false,
			)
			return err
		}
		if ifRev != UnconditionalRev && n.Revision != ifRev {
			return fmt.Errorf("node %d at revision %d, expected %d: %w",
				n.ID, n.Revision, ifRev, ErrStaleRevision)
		}
		if origPath, err = pathOf(ctx, tx, n.ID); err != nil {
			return err
		}
		if err := s.trashNodeTx(ctx, tx, n, nowRFC3339()); err != nil {
			return err
		}
		trashed, err = nodeByIDTx(ctx, tx, n.ID)
		return err
	})
	if err != nil {
		return Node{}, "", err
	}
	return trashed, origPath, nil
}

// trashNodeTx trashes a live node n (pre-checked by the caller) and its live
// subtree within the caller's transaction.
func (s *Store) trashNodeTx(ctx context.Context, tx *sql.Tx, n Node, now string) error {
	return s.trashSubtreeTx(ctx, tx, n, now, false)
}

func (s *Store) trashSubtreeTx(ctx context.Context, tx *sql.Tx, n Node, now string, wholePhoto bool) error {
	assets := map[string]bool{}
	var changeIDs []int64
	removed, trashedNodes := map[string]int64{}, map[int64]Node{}
	if err := queryRows(ctx, tx, `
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
             WHERE f.node_id=nodes.id AND f.role IN ('raw','image') AND EXISTS (
                 SELECT 1 FROM photo_files other WHERE other.asset_id=f.asset_id
                 AND other.file_id<>f.file_id AND other.role IN ('raw','image'))),
            (SELECT sidecar_of_file_id FROM photo_files WHERE node_id=nodes.id),
			(SELECT o.node_id FROM photo_files f JOIN photo_files o ON o.file_id=f.sidecar_of_file_id WHERE f.node_id=nodes.id)`, []any{n.ID, now, now}, func(rows *sql.Rows) error {
		var node Node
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
		s.rootID, *n.ParentID, n.Name, n.ID); err != nil {
		return fmt.Errorf("recording trash origin of node %d: %w", n.ID, err)
	}
	if !wholePhoto {
		if err := s.refreshPhotoDisplaysTx(ctx, tx, slices.Sorted(maps.Keys(assets)), true); err != nil {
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
	if err := recordVaultChangesTx(ctx, tx, "trashed", changeIDs...); err != nil {
		return err
	}
	trashedNodes[n.ID] = Node{ID: n.ID, Name: n.Name, ParentID: &s.rootID}
	if err := s.refreshTrashedNodeWorkTx(ctx, tx, trashedNodes, n); err != nil {
		return err
	}
	return bumpRevisionTx(ctx, tx, *n.ParentID, now)
}

// The mutation returns the names and parents needed for sidecar pairing, so a
// subtree needs no node-by-node metadata reload. Close its result set first.
func (s *Store) refreshTrashedNodeWorkTx(ctx context.Context, tx *sql.Tx, nodes map[int64]Node, prior Node) error {
	if s.postgresSchema == "" {
		return nil
	}
	ids := make([]int64, 0, len(nodes))
	for id := range nodes {
		ids = append(ids, id)
	}
	if err := invalidateNodeVectorMembershipTx(ctx, tx, true, ids, false); err != nil {
		return err
	}
	for id, node := range nodes {
		var before *Node
		if id == prior.ID {
			before = &prior
		}
		if err := s.refreshNodePhotoWorkTx(ctx, tx, node, before); err != nil {
			return err
		}
	}
	return nil
}

// nextFreeNameTx finds the smallest free suffix candidate among live
// siblings: name, "name (2)", "name (3)", ...
func nextFreeNameTx(ctx context.Context, tx *sql.Tx, parentID int64, name string) (string, error) {
	base, ext := vaultrecord.SplitSuffix(name)
	// Keep the common original-name and first-suffix cases as point lookups.
	for n := 1; n <= 2; n++ {
		candidate := vaultrecord.SuffixedName(base, ext, n)
		var one int
		err := tx.QueryRowContext(ctx,
			`SELECT 1 FROM nodes WHERE parent_id = $1 AND name = $2 AND trashed_at IS NULL`,
			parentID, candidate).Scan(&one)
		if errors.Is(err, sql.ErrNoRows) {
			return candidate, nil
		}
		if err != nil {
			return "", fmt.Errorf("probing name %q: %w", candidate, err)
		}
	}
	// Probe exact candidates through the live sibling index in one statement.
	// Stop at the first gap, including when later suffixes are already taken.
	var ordinal int
	err := tx.QueryRowContext(ctx, `
		WITH RECURSIVE candidates(n) AS (
			SELECT 3
			UNION ALL
			SELECT n + 1 FROM candidates
			WHERE EXISTS (
				SELECT 1 FROM nodes WHERE parent_id = $1 AND trashed_at IS NULL
				AND name = $2 || ' (' || candidates.n || ')' || $3
			)
		)
		SELECT MAX(n) FROM candidates`, parentID, base, ext).Scan(&ordinal)
	if err != nil {
		return "", fmt.Errorf("finding free suffix for %q: %w", name, err)
	}
	return vaultrecord.SuffixedName(base, ext, ordinal), nil
}

// Restore returns a trash root or photo member to its original location (or the tree root if
// that location is gone), re-suffixing on conflict. Descendants trashed in
// earlier separate operations stay trashed unless photo-group recovery includes them.
// A photo member inside a trash folder also restores that folder and its other contents.
// Unless ifRev is
// UnconditionalRev, the mutation fails with ErrStaleRevision unless ifRev
// matches the node's current revision. The returned canonical path is captured
// in the restore transaction with the returned node.
func (s *Store) Restore(ctx context.Context, id, ifRev int64) (Node, string, error) {
	var restored Node
	var restoredPath string
	err := s.withStorageTx(ctx, func(tx *sql.Tx) error {
		n, err := nodeByIDTx(ctx, tx, id)
		if err != nil {
			return err
		}
		active, err := auditAuthorityActiveTx(ctx, tx)
		if err != nil {
			return err
		}
		restored, err = s.restorePhotoGroupTx(ctx, tx, n, ifRev, active)
		if err == nil {
			restoredPath, err = pathOf(ctx, tx, restored.ID)
		}
		return err
	})
	if err != nil {
		return Node{}, "", err
	}
	return restored, restoredPath, nil
}

type restoreTarget struct {
	destID         int64
	originParentID *int64
	originalName   string
	finalName      string
}

func (s *Store) restoreTargetTx(ctx context.Context, tx *sql.Tx, node Node) (restoreTarget, error) {
	var trashParent sql.NullInt64
	var trashName sql.NullString
	if err := tx.QueryRowContext(ctx,
		`SELECT trash_parent, trash_name FROM nodes WHERE id = $1`, node.ID,
	).Scan(&trashParent, &trashName); err != nil {
		return restoreTarget{}, fmt.Errorf("reading trash origin of node %d: %w", node.ID, err)
	}
	if !trashName.Valid {
		return restoreTarget{}, fmt.Errorf("node %d is not a trash root: %w", node.ID, ErrNotTrashed)
	}
	target := restoreTarget{destID: s.rootID, originalName: trashName.String}
	if trashParent.Valid {
		originParentID := trashParent.Int64
		target.originParentID = &originParentID
		if _, err := liveDirTx(ctx, tx, originParentID); err == nil {
			target.destID = originParentID
		} else if !errors.Is(err, ErrNotFound) && !errors.Is(err, ErrNotDir) {
			return restoreTarget{}, err
		}
	}
	finalName, err := nextFreeNameTx(ctx, tx, target.destID, target.originalName)
	if err != nil {
		return restoreTarget{}, err
	}
	target.finalName = finalName
	return target, nil
}

func (s *Store) restoreDescendantsSQL() string {
	arrayValues := (metadataJSONDialect{postgres: s.postgresSchema != ""}).arrayValues("$2")
	return `UPDATE nodes SET trashed_at = NULL, revision = revision + 1, modified_at = $1
		WHERE id IN (SELECT CAST(value AS BIGINT) FROM ` + arrayValues + `) AND id <> $3
		RETURNING id,name,parent_id`
}

func (s *Store) restoreNodeTx(
	ctx context.Context, tx *sql.Tx, node Node, target restoreTarget, now string,
) (Node, error) {
	ids, err := trashedSubtreeIDsTx(ctx, tx, node.ID, *node.TrashedAt)
	if err != nil {
		return Node{}, err
	}
	encodedIDs, err := json.Marshal(ids)
	if err != nil {
		return Node{}, fmt.Errorf("encoding trashed subtree of node %d: %w", node.ID, err)
	}
	// Reattach the top node FIRST — parent, final (possibly re-suffixed)
	// name, and liveness in one statement. Un-trashing before renaming
	// would trip the live-sibling unique index whenever the original
	// name was reused while this node sat in the trash.
	if _, err := tx.ExecContext(ctx,
		`UPDATE nodes SET parent_id = $1, name = $2, trashed_at = NULL,
		        trash_parent = NULL, trash_name = NULL,
		        revision = revision + 1, modified_at = $3 WHERE id = $4`,
		target.destID, target.finalName, now, node.ID); err != nil {
		return Node{}, fmt.Errorf("reattaching node %d: %w", node.ID, err)
	}
	// Then un-trash the descendants that share this operation's stamp.
	// Their (parent, name) pairs cannot conflict: nothing could be
	// created under a trashed directory in the interim.
	restoredNodes := map[int64]Node{node.ID: {ID: node.ID, Name: target.finalName, ParentID: &target.destID}}
	if err := queryRows(ctx, tx, s.restoreDescendantsSQL(),
		[]any{now, string(encodedIDs), node.ID}, func(rows *sql.Rows) error {
			var descendant Node
			if err := rows.Scan(&descendant.ID, &descendant.Name, &descendant.ParentID); err != nil {
				return err
			}
			restoredNodes[descendant.ID] = descendant
			return nil
		}); err != nil {
		return Node{}, fmt.Errorf("restoring subtree of node %d: %w", node.ID, err)
	}
	if err := s.refreshTrashedNodeWorkTx(ctx, tx, restoredNodes, node); err != nil {
		return Node{}, err
	}
	if err := bumpRevisionTx(ctx, tx, target.destID, now); err != nil {
		return Node{}, err
	}
	if err := recordVaultChangesTx(ctx, tx, "restored", ids...); err != nil {
		return Node{}, err
	}
	return nodeByIDTx(ctx, tx, node.ID)
}

// TrashedRoots lists restorable trash roots, newest first.
func (s *Store) TrashedRoots(ctx context.Context) ([]Node, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+nodeCols+` FROM `+nodeFrom+`
		 WHERE n.trash_name IS NOT NULL ORDER BY n.trashed_at DESC`)
	if err != nil {
		return nil, fmt.Errorf("listing trash: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var roots []Node
	for rows.Next() {
		n, err := scanNode(rows)
		if err != nil {
			return nil, err
		}
		roots = append(roots, n)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("listing trash: %w", err)
	}
	return roots, nil
}

// TrashItem is one paginated trash row. A grouped photo row names its asset,
// counts its trashed members, and carries the group's latest trash time.
type TrashItem struct {
	Node

	PhotoAssetID   string
	PhotoFileCount int
}

// TrashedRootsPage lists one bounded newest-first page of restorable trash
// roots and the complete root count from the same read snapshot.
func (s *Store) TrashedRootsPage(
	ctx context.Context, limit, offset int,
) ([]TrashItem, int, error) {
	return s.trashedRootsPage(ctx, limit, offset, nil)
}

// TrashCursor identifies the last row of a newest-first trash page.
type TrashCursor struct {
	TrashedAt string
	ID        int64
}

// TrashedRootsAfter lists rows following a cursor, with the total and whether
// another page exists in the same snapshot.
func (s *Store) TrashedRootsAfter(ctx context.Context, limit int, after TrashCursor) ([]TrashItem, int, bool, error) {
	items, total, err := s.trashedRootsPage(ctx, limit, 0, &after)
	if err != nil {
		return nil, 0, false, err
	}
	more := len(items) > limit
	if more {
		items = items[:limit]
	}
	return items, total, more, nil
}

func (s *Store) trashedRootsPage(ctx context.Context, limit, offset int, after *TrashCursor) ([]TrashItem, int, error) {
	if limit < 1 || limit > maxTrashPageSize {
		return nil, 0, fmt.Errorf(
			"trash limit must be between 1 and %d", maxTrashPageSize)
	}
	if offset < 0 {
		return nil, 0, errors.New("trash offset must not be negative")
	}

	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return nil, 0, fmt.Errorf("starting trash snapshot: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	const grouped = `WITH groups AS (
        SELECT n.id, file.asset_id,
        MAX(n.trashed_at) OVER (PARTITION BY COALESCE(file.asset_id, CAST(n.id AS TEXT))) AS latest_trash,
        ROW_NUMBER() OVER (PARTITION BY COALESCE(file.asset_id, CAST(n.id AS TEXT)) ORDER BY CASE WHEN file.file_id=asset.display_file_id THEN 1 ELSE 0 END DESC, n.trashed_at DESC, n.id DESC) AS representative
        FROM nodes n LEFT JOIN photo_files file ON file.node_id=n.id
        LEFT JOIN photo_assets asset ON asset.asset_id=file.asset_id
        WHERE n.trash_name IS NOT NULL
    ) `
	var total int
	// Counting needs only the grouping key, not the window sorts that select
	// each group's representative and latest trash time for the page below.
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(DISTINCT COALESCE(file.asset_id, CAST(n.id AS TEXT)))
		FROM nodes n LEFT JOIN photo_files file ON file.node_id=n.id
		WHERE n.trash_name IS NOT NULL`).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("counting trash: %w", err)
	}
	query :=
		grouped + `SELECT ` + nodeCols + `, COALESCE(g.asset_id, ''),
(SELECT COUNT(*) FROM photo_files member JOIN nodes file ON file.id=member.node_id WHERE member.asset_id=g.asset_id AND file.trashed_at IS NOT NULL), g.latest_trash
 FROM ` + nodeFrom + ` JOIN groups g ON g.id=n.id
		 WHERE g.representative=1`
	args := []any{limit, offset}
	if after != nil {
		args = []any{after.TrashedAt, after.ID, limit + 1}
		query += ` AND (g.latest_trash < $1 OR (g.latest_trash = $1 AND n.id < $2))`
		query += ` ORDER BY g.latest_trash DESC, n.id DESC LIMIT $3`
	} else {
		query += ` ORDER BY g.latest_trash DESC, n.id DESC LIMIT $1 OFFSET $2`
	}
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, 0, fmt.Errorf("listing trash page: %w", err)
	}
	defer func() { _ = rows.Close() }()

	roots := make([]TrashItem, 0)
	for rows.Next() {
		var item TrashItem
		var latestTrash string
		item.Node, err = scanNode(rows, &item.PhotoAssetID, &item.PhotoFileCount, &latestTrash)
		if err != nil {
			return nil, 0, err
		}
		item.TrashedAt = &latestTrash
		roots = append(roots, item)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("listing trash page: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, 0, fmt.Errorf("closing trash page: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, 0, fmt.Errorf("closing trash snapshot: %w", err)
	}
	return roots, total, nil
}

// TrashEmptyResult reports one trash-empty dry run or execution.
type TrashEmptyResult struct {
	Candidates int64
	Retained   int64
	Held       int64
	Deleted    int64
	More       bool
	Run        bool
}

// TrashEmpty reports trash roots older than the cutoff and, when run is true,
// hard-deletes them. A zero age selects every trash root, including any with
// a future timestamp caused by clock skew. Subtrees follow via ON DELETE
// CASCADE.
func (s *Store) TrashEmpty(ctx context.Context, olderThan time.Duration, run bool) (TrashEmptyResult, error) {
	return s.trashEmpty(ctx, olderThan, 0, run)
}

// TrashEmptyBounded finishes the last complete photo group even if it exceeds maxRoots.
// More reports whether another deletable root existed beyond this batch.
// Retained counts all age-matching roots retained by email publications or photo checkouts, outside the batch limit.
// Held counts photo-held roots that the batch reached before it stopped.
func (s *Store) TrashEmptyBounded(
	ctx context.Context, olderThan time.Duration, maxRoots int, run bool,
) (TrashEmptyResult, error) {
	if maxRoots <= 0 {
		return TrashEmptyResult{}, errors.New("maximum trash roots must be positive")
	}
	return s.trashEmpty(ctx, olderThan, maxRoots, run)
}

func (s *Store) trashEmpty(
	ctx context.Context, olderThan time.Duration, maxRoots int, run bool,
) (TrashEmptyResult, error) {
	rep := TrashEmptyResult{Run: run}
	where := `trash_name IS NOT NULL`
	var args []any
	if olderThan > 0 {
		where += ` AND trashed_at <= $1`
		args = append(args, Now().UTC().Add(-olderThan).Format(timestampLayout))
	}
	// Media, mailbox, and package authority retain exact content versions.
	// Exclude their source and attachment subtrees so a retained document
	// cannot abort deletion of unrelated trash roots.
	deletable := where + ` AND NOT EXISTS (
		WITH RECURSIVE subtree(id) AS (
			SELECT nodes.id
			UNION ALL
			SELECT child.id FROM nodes child JOIN subtree parent ON child.parent_id=parent.id
		)
		SELECT 1 FROM content_versions version JOIN subtree ON subtree.id=version.node_id
		WHERE EXISTS (SELECT 1 FROM media_source_versions source
			WHERE source.content_version_id=version.version_id)
		   OR EXISTS (SELECT 1 FROM media_input_artifacts input
			WHERE input.content_version_id=version.version_id)
		   OR EXISTS (SELECT 1 FROM mailbox_transfer_receipts receipt
			WHERE receipt.target_version_id=version.version_id)
		   OR EXISTS (SELECT 1 FROM email_document_relations relation
			JOIN mailbox_transfer_receipts receipt ON receipt.document_publication_id=relation.operation_id
			WHERE relation.child_version_id=version.version_id)
		   OR EXISTS (SELECT 1 FROM collection_snapshot_members member
			WHERE member.content_version_id=version.version_id)
		   OR EXISTS (SELECT 1 FROM collection_snapshot_representations representation
			WHERE representation.content_version_id=version.version_id)
		   OR EXISTS (SELECT 1 FROM package_labels label
			WHERE label.content_version_id=version.version_id)
		   OR EXISTS (SELECT 1 FROM package_import_receipts receipt
			WHERE receipt.content_version_id=version.version_id)
	)`
	// Protect the entire trash root when any descendant version is retained.
	// UNION deduplicates ancestors shared by multiple retained occurrences.
	const retainedNodes = `WITH RECURSIVE retained(id) AS (
		SELECT v.node_id FROM content_versions v
		WHERE EXISTS(SELECT 1 FROM email_document_publications p WHERE p.parent_version_id=v.version_id)
		   OR EXISTS(SELECT 1 FROM email_document_relations r WHERE r.child_version_id=v.version_id)
		   OR EXISTS(SELECT 1 FROM photo_checkout_entries e JOIN photo_checkouts c ON c.checkout_id=e.checkout_id WHERE e.version_id=v.version_id AND (` + photoCheckoutHoldPredicate + `))
		UNION
		SELECT n.parent_id FROM nodes n JOIN retained r ON n.id=r.id WHERE n.parent_id IS NOT NULL
	) SELECT id FROM retained`
	deletable += ` AND id NOT IN (` + retainedNodes + `)`
	runTx := s.withReadTx
	if run {
		runTx = s.withLogicalTx
	}
	err := runTx(ctx, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM nodes WHERE `+where+` AND id IN (`+retainedNodes+`)`, args...).Scan(&rep.Retained); err != nil {
			return fmt.Errorf("counting retained trash roots: %w", err)
		}
		batch, err := s.photoTrashSelectionTx(ctx, tx, deletable, args, maxRoots)
		if err != nil {
			return err
		}
		selection, selectionArgs := batch.query, batch.args
		rep.More, rep.Held = batch.more, batch.held
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM (`+selection+`)`, selectionArgs...).Scan(&rep.Candidates); err != nil {
			return err
		}
		if !run {
			return nil
		}
		versionIDs, err := func() (_ []string, retErr error) {
			versionRows, err := tx.QueryContext(ctx, `
				WITH RECURSIVE roots(id) AS (`+selection+`),
				doomed(id) AS (
				  SELECT id FROM roots
				  UNION ALL
				  SELECT n.id FROM nodes n JOIN doomed d ON n.parent_id=d.id
				)
				SELECT v.version_id FROM content_versions v JOIN doomed d ON d.id=v.node_id
				ORDER BY v.version_id`, selectionArgs...)
			if err != nil {
				return nil, fmt.Errorf("listing rendition authority affected by trash empty: %w", err)
			}
			defer func() { retErr = errors.Join(retErr, versionRows.Close()) }()
			var result []string
			for versionRows.Next() {
				var versionID string
				if err := versionRows.Scan(&versionID); err != nil {
					return nil, fmt.Errorf("scanning rendition authority affected by trash empty: %w", err)
				}
				result = append(result, versionID)
			}
			if err := versionRows.Err(); err != nil {
				return nil, fmt.Errorf("listing rendition authority affected by trash empty: %w", err)
			}
			return result, nil
		}()
		if err != nil {
			return err
		}
		if err := s.deleteRenditionAuthorityForVersionsTx(ctx, tx, versionIDs); err != nil {
			return err
		}
		doomedIDs, err := doomedNodeIDsTx(ctx, tx, selection, selectionArgs...)
		if err != nil {
			return fmt.Errorf("listing nodes affected by trash empty: %w", err)
		}
		if err := recordVaultChangesTx(ctx, tx, "removed", doomedIDs...); err != nil {
			return err
		}
		if err := s.adjustPhotosForPurgedNodesTx(ctx, tx, doomedIDs); err != nil {
			return err
		}
		// One trash-empty operation advances each affected tag once, even when
		// several assignments disappear. A row-level node_tags trigger would
		// instead expose physical cascade cardinality as revision semantics.
		if _, err := tx.ExecContext(ctx, `
			WITH RECURSIVE roots(id) AS (`+selection+`),
			doomed(id) AS (
			  SELECT id FROM roots
			  UNION ALL
			  SELECT n.id FROM nodes n JOIN doomed d ON n.parent_id = d.id
			)
			UPDATE tags SET revision = revision + 1, assignment_count = assignment_count - gone.n
			FROM (
			  SELECT nt.tag_id, COUNT(*) AS n FROM doomed d JOIN node_tags nt ON nt.node_id = d.id
			  GROUP BY nt.tag_id
			) gone WHERE tags.id = gone.tag_id`, selectionArgs...); err != nil {
			return fmt.Errorf("advancing tags affected by trash empty: %w", err)
		}
		if err := s.beforeContentVersionDeletionTx(ctx, tx, versionIDs); err != nil {
			return err
		}
		// Capture paired originals before cascading node deletion loses the old
		// sidecar names and parents. Ordinary nodes need no export-work lookup.
		var pairedAssets []string
		if s.postgresSchema != "" {
			err := queryRows(ctx, tx, `WITH RECURSIVE roots(id) AS (`+selection+`),
    doomed(id) AS (SELECT id FROM roots UNION ALL SELECT n.id FROM nodes n JOIN doomed d ON n.parent_id=d.id)
    SELECT DISTINCT f.asset_id FROM doomed d JOIN nodes sidecar ON sidecar.id=d.id
    JOIN nodes original ON original.parent_id=sidecar.parent_id AND original.name=left(sidecar.name,-4)
    JOIN photo_files f ON f.node_id=original.id
    WHERE right(sidecar.name,4)='.xmp' AND f.asset_id IS NOT NULL`, selectionArgs, func(rows *sql.Rows) error {
				var asset string
				if err := rows.Scan(&asset); err != nil {
					return err
				}
				pairedAssets = append(pairedAssets, asset)
				return nil
			})
			if err != nil {
				return fmt.Errorf("finding photo work affected by trash empty: %w", err)
			}
		}
		res, err := tx.ExecContext(ctx,
			`WITH roots(id) AS (`+selection+`) DELETE FROM nodes WHERE id IN (SELECT id FROM roots)`,
			selectionArgs...,
		)
		if err != nil {
			return fmt.Errorf("emptying trash: %w", err)
		}
		for _, asset := range pairedAssets {
			if err := s.refreshPhotoAssetWorkTx(ctx, tx, asset); err != nil {
				return err
			}
		}
		rep.Deleted, err = res.RowsAffected()
		if err != nil {
			return fmt.Errorf("emptying trash: %w", err)
		}
		return nil
	})
	if err != nil {
		return TrashEmptyResult{}, err
	}
	return rep, nil
}
