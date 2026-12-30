package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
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
func (s *Store) Trash(ctx context.Context, id, ifRev int64) (corestore.Node, string, error) {
	s.PhotoPublicationTreeMu.Lock()
	defer s.PhotoPublicationTreeMu.Unlock()
	if id == s.Root {
		return corestore.Node{}, "", corestore.ErrIsRoot
	}
	var trashed corestore.Node
	var origPath string
	err := s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		n, err := corestore.NodeByIDTx(ctx, tx, id)
		if err != nil {
			return err
		}
		active, err := corestore.AuditAuthorityActiveTx(ctx, tx)
		if err != nil {
			return err
		}
		if active {
			trashed, origPath, err = s.TrashAuditedTx(ctx, tx, n, ifRev, false)
			return err
		}
		if n.TrashedAt != nil {
			return fmt.Errorf("node %d already trashed: %w", id, corestore.ErrNotFound)
		}
		if ifRev != corestore.UnconditionalRev && n.Revision != ifRev {
			return fmt.Errorf("node %d at revision %d, expected %d: %w",
				id, n.Revision, ifRev, corestore.ErrStaleRevision)
		}
		if origPath, err = corestore.PathOf(ctx, tx, id); err != nil {
			return err
		}
		if err := s.TrashNodeTx(ctx, tx, n, corestore.NowRFC3339()); err != nil {
			return err
		}
		trashed, err = corestore.NodeByIDTx(ctx, tx, id)
		return err
	})
	if err != nil {
		return corestore.Node{}, "", err
	}
	return trashed, origPath, nil
}

// TrashPath resolves path and trashes the node inside one transaction, so a
// concurrent move cannot relocate the node or an ancestor between resolution
// and mutation. Returns the node that was trashed and its canonical
// pre-trash path (see Trash).
func (s *Store) TrashPath(ctx context.Context, path string) (corestore.Node, string, error) {
	return s.TrashPathRevision(ctx, path, corestore.UnconditionalRev)
}

// TrashPathRevision is TrashPath with an exact optional revision precondition.
func (s *Store) TrashPathRevision(
	ctx context.Context, path string, ifRev int64,
) (corestore.Node, string, error) {
	s.PhotoPublicationTreeMu.Lock()
	defer s.PhotoPublicationTreeMu.Unlock()
	var trashed corestore.Node
	var origPath string
	err := s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		n, err := s.NodeByPathIn(ctx, tx, path)
		if err != nil {
			return fmt.Errorf("resolving %q: %w", path, err)
		}
		if n.ID == s.Root {
			return corestore.ErrIsRoot
		}
		active, err := corestore.AuditAuthorityActiveTx(ctx, tx)
		if err != nil {
			return err
		}
		if active {
			trashed, origPath, err = s.TrashAuditedTx(
				ctx, tx, n, ifRev, false,
			)
			return err
		}
		if ifRev != corestore.UnconditionalRev && n.Revision != ifRev {
			return fmt.Errorf("node %d at revision %d, expected %d: %w",
				n.ID, n.Revision, ifRev, corestore.ErrStaleRevision)
		}
		if origPath, err = corestore.PathOf(ctx, tx, n.ID); err != nil {
			return err
		}
		if err := s.TrashNodeTx(ctx, tx, n, corestore.NowRFC3339()); err != nil {
			return err
		}
		trashed, err = corestore.NodeByIDTx(ctx, tx, n.ID)
		return err
	})
	if err != nil {
		return corestore.Node{}, "", err
	}
	return trashed, origPath, nil
}

// TrashNodeTx trashes a live node n (pre-checked by the caller) and its live
// subtree within the caller's transaction.
func (s *Store) TrashNodeTx(ctx context.Context, tx *sql.Tx, n corestore.Node, now string) error {
	return s.TrashSubtreeTx(ctx, tx, n, now, false)
}

// Restore returns a trash root or photo member to its original location (or the tree root if
// that location is gone), re-suffixing on conflict. Descendants trashed in
// earlier separate operations stay trashed unless photo-group recovery includes them.
// A photo member inside a trash folder also restores that folder and its other contents.
// Unless ifRev is
// UnconditionalRev, the mutation fails with ErrStaleRevision unless ifRev
// matches the node's current revision. The returned canonical path is captured
// in the restore transaction with the returned node.
func (s *Store) Restore(ctx context.Context, id, ifRev int64) (corestore.Node, string, error) {
	var restored corestore.Node
	var restoredPath string
	err := s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		n, err := corestore.NodeByIDTx(ctx, tx, id)
		if err != nil {
			return err
		}
		active, err := corestore.AuditAuthorityActiveTx(ctx, tx)
		if err != nil {
			return err
		}
		restored, err = s.RestorePhotoGroupTx(ctx, tx, n, ifRev, active)
		if err == nil {
			restoredPath, err = corestore.PathOf(ctx, tx, restored.ID)
		}
		return err
	})
	if err != nil {
		return corestore.Node{}, "", err
	}
	return restored, restoredPath, nil
}

// TrashedRoots lists restorable trash roots, newest first.
func (s *Store) TrashedRoots(ctx context.Context) ([]corestore.Node, error) {
	rows, err := s.DB.QueryContext(ctx,
		`SELECT `+corestore.NodeCols+` FROM `+corestore.NodeFrom+`
		 WHERE n.trash_name IS NOT NULL ORDER BY n.trashed_at DESC`)
	if err != nil {
		return nil, fmt.Errorf("listing trash: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var roots []corestore.Node
	for rows.Next() {
		n, err := corestore.ScanNode(rows)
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
	corestore.Node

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

	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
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
		grouped + `SELECT ` + corestore.NodeCols + `, COALESCE(g.asset_id, ''),
(SELECT COUNT(*) FROM photo_files member JOIN nodes file ON file.id=member.node_id WHERE member.asset_id=g.asset_id AND file.trashed_at IS NOT NULL), g.latest_trash
 FROM ` + corestore.NodeFrom + ` JOIN groups g ON g.id=n.id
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
		item.Node, err = corestore.ScanNode(rows, &item.PhotoAssetID, &item.PhotoFileCount, &latestTrash)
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
// Retained counts all age-matching roots whose content is still needed (see trashEmpty), outside the batch limit.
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
		args = append(args, corestore.Now().UTC().Add(-olderThan).Format(corestore.TimestampLayout))
	}
	// A trash root is retained when any version under it is still needed. Both
	// the retained count and the deletion selection use this one list, so a held
	// root never aborts deletion of unrelated roots.
	const retainedRoots = `WITH RECURSIVE doomed(root_id, id) AS (
		SELECT id, id FROM nodes WHERE trash_name IS NOT NULL
		UNION ALL
		SELECT d.root_id, n.id FROM nodes n JOIN doomed d ON n.parent_id=d.id
	)
	SELECT d.root_id FROM doomed d JOIN content_versions version ON version.node_id=d.id
	WHERE EXISTS (SELECT 1 FROM media_source_versions source
			WHERE source.content_version_id=version.version_id)
	   OR EXISTS (SELECT 1 FROM media_input_artifacts input
			WHERE input.content_version_id=version.version_id)
	   OR EXISTS (SELECT 1 FROM mailbox_transfer_receipts receipt
			WHERE receipt.target_version_id=version.version_id)
	   OR EXISTS (SELECT 1 FROM collection_snapshot_members member
			WHERE member.content_version_id=version.version_id)
	   OR EXISTS (SELECT 1 FROM collection_snapshot_representations representation
			WHERE representation.content_version_id=version.version_id)
	   OR EXISTS (SELECT 1 FROM package_labels label
			WHERE label.content_version_id=version.version_id)
	   OR EXISTS (SELECT 1 FROM package_import_receipts receipt
			WHERE receipt.content_version_id=version.version_id)
	   OR EXISTS (SELECT 1 FROM email_document_publications publication
			WHERE publication.parent_version_id=version.version_id)
	   OR EXISTS (SELECT 1 FROM email_document_relations relation
			WHERE relation.child_version_id=version.version_id)
	   OR EXISTS (SELECT 1 FROM photo_checkout_entries e JOIN photo_checkouts c ON c.checkout_id=e.checkout_id
			WHERE e.version_id=version.version_id AND (` + photostore.PhotoCheckoutHoldPredicate + `))
	   OR EXISTS (SELECT 1 FROM export_members held
			WHERE held.version_id=version.version_id)`
	deletable := where + ` AND id NOT IN (` + retainedRoots + `)`
	runTx := s.WithReadTx
	if run {
		runTx = s.WithLogicalTx
	}
	err := runTx(ctx, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM nodes WHERE `+where+` AND id IN (`+retainedRoots+`)`, args...).Scan(&rep.Retained); err != nil {
			return fmt.Errorf("counting retained trash roots: %w", err)
		}
		batch, err := s.PhotoTrashSelectionTx(ctx, tx, deletable, args, maxRoots)
		if err != nil {
			return err
		}
		selection, selectionArgs := batch.Query, batch.Args
		rep.More, rep.Held = batch.More, batch.Held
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
		if err := s.DeleteRenditionAuthorityForVersionsTx(ctx, tx, versionIDs); err != nil {
			return err
		}
		doomedIDs, err := photostore.DoomedNodeIDsTx(ctx, tx, selection, selectionArgs...)
		if err != nil {
			return fmt.Errorf("listing nodes affected by trash empty: %w", err)
		}
		if err := corestore.RecordVaultChangesTx(ctx, tx, "removed", doomedIDs...); err != nil {
			return err
		}
		if err := s.AdjustPhotosForPurgedNodesTx(ctx, tx, doomedIDs); err != nil {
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
		if err := s.BeforeContentVersionDeletionTx(ctx, tx, versionIDs); err != nil {
			return err
		}
		// Capture paired originals before cascading node deletion loses the old
		// sidecar names and parents. Ordinary nodes need no export-work lookup.
		var pairedAssets []string
		if s.PostgresSchema != "" {
			err := corestore.QueryRows(ctx, tx, `WITH RECURSIVE roots(id) AS (`+selection+`),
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
			if err := s.RefreshPhotoAssetWorkTx(ctx, tx, asset); err != nil {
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
