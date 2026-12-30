package auditstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/vaultrecord"
)

// NextFreeNameTx finds the smallest free suffix candidate among live
// siblings: name, "name (2)", "name (3)", ...
func NextFreeNameTx(ctx context.Context, tx *sql.Tx, parentID int64, name string) (string, error) {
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

type RestoreTarget struct {
	DestID         int64
	originParentID *int64
	originalName   string
	FinalName      string
}

func (s *Audit) RestoreTargetTx(ctx context.Context, tx *sql.Tx, node corestore.Node) (RestoreTarget, error) {
	var trashParent sql.NullInt64
	var trashName sql.NullString
	if err := tx.QueryRowContext(ctx,
		`SELECT trash_parent, trash_name FROM nodes WHERE id = $1`, node.ID,
	).Scan(&trashParent, &trashName); err != nil {
		return RestoreTarget{}, fmt.Errorf("reading trash origin of node %d: %w", node.ID, err)
	}
	if !trashName.Valid {
		return RestoreTarget{}, fmt.Errorf("node %d is not a trash root: %w", node.ID, corestore.ErrNotTrashed)
	}
	target := RestoreTarget{DestID: s.Root, originalName: trashName.String}
	if trashParent.Valid {
		originParentID := trashParent.Int64
		target.originParentID = &originParentID
		if _, err := corestore.LiveDirTx(ctx, tx, originParentID); err == nil {
			target.DestID = originParentID
		} else if !errors.Is(err, corestore.ErrNotFound) && !errors.Is(err, corestore.ErrNotDir) {
			return RestoreTarget{}, err
		}
	}
	finalName, err := NextFreeNameTx(ctx, tx, target.DestID, target.originalName)
	if err != nil {
		return RestoreTarget{}, err
	}
	target.FinalName = finalName
	return target, nil
}
