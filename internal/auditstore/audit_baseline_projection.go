package auditstore

import (
	"context"
	"fmt"
	"go.kenn.io/docbank/internal/audithistory"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/vaultrecord"
)

func DeriveInitialAuditMembers(
	ctx context.Context, tx corestore.MetadataQuerier, targetNodeID uint64,
) ([]uint64, error) {
	rows, err := LoadAuditTopologyRows(ctx, tx)
	if err != nil {
		return nil, err
	}
	if err := ValidateAuditTrashOrigins(rows); err != nil {
		return nil, err
	}
	target, ok := rows[targetNodeID]
	if !ok || target.Kind != vaultrecord.NodeKindDir || target.TrashedAt.Valid {
		return nil, fmt.Errorf("audit enrollment target %d must be a live directory", targetNodeID)
	}
	children := make(map[uint64][]uint64)
	for id, row := range rows {
		if row.ParentID.Valid {
			parentID, err := audithistory.PositiveAuditNodeID(row.ParentID.Int64)
			if err != nil {
				return nil, err
			}
			children[parentID] = append(children[parentID], id)
		}
	}
	members := map[uint64]bool{targetNodeID: true}
	addDescendants(targetNodeID, rows, children, members, true)
	for changed := true; changed; {
		changed = false
		for id, row := range rows {
			if !row.TrashName.Valid || members[id] {
				continue
			}
			adopt := false
			if row.TrashParent.Valid {
				parentID, err := audithistory.PositiveAuditNodeID(row.TrashParent.Int64)
				if err != nil {
					return nil, err
				}
				adopt = members[parentID]
			}
			if !row.TrashParent.Valid && !target.ParentID.Valid {
				adopt = true
			}
			if adopt {
				members[id] = true
				addDescendants(id, rows, children, members, false)
				changed = true
			}
		}
	}
	if !target.ParentID.Valid && len(members) != len(rows) {
		return nil, fmt.Errorf(
			"root audit enrollment covers %d extant nodes, want %d", len(members), len(rows),
		)
	}
	return audithistory.SortedAuditMembers(members), nil
}

// ValidateAuditTrashOrigins follows the historical origin edge for detached
// trash roots and the live parent edge everywhere else. Every chain must end
// at the tree root or at an explicit unknown-origin trash anchor.
func ValidateAuditTrashOrigins(rows map[uint64]audithistory.AuditTopologyRow) error {
	roots := make(map[uint64]bool)
	for id, row := range rows {
		if row.TrashName.Valid {
			roots[id] = true
		}
	}
	for _, start := range audithistory.SortedAuditMembers(roots) {
		seen := make(map[uint64]bool)
		current := start
		for {
			if seen[current] {
				return fmt.Errorf("audit trash-origin topology contains a cycle at node %d", current)
			}
			seen[current] = true
			row, ok := rows[current]
			if !ok {
				return fmt.Errorf("audit trash-origin topology references missing node %d", current)
			}
			if row.TrashName.Valid {
				if !row.TrashParent.Valid {
					break
				}
				next, err := audithistory.PositiveAuditNodeID(row.TrashParent.Int64)
				if err != nil {
					return err
				}
				current = next
				continue
			}
			if !row.ParentID.Valid {
				break
			}
			next, err := audithistory.PositiveAuditNodeID(row.ParentID.Int64)
			if err != nil {
				return err
			}
			current = next
		}
	}
	return nil
}

func LoadAuditTopologyRows(ctx context.Context, tx corestore.MetadataQuerier) (map[uint64]audithistory.AuditTopologyRow, error) {
	queryRows, err := tx.QueryContext(ctx, `SELECT id,parent_id,name,kind,created_at,modified_at,
		trashed_at,trash_parent,trash_name FROM nodes ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("reading audit topology rows: %w", err)
	}
	defer func() { _ = queryRows.Close() }()
	result := make(map[uint64]audithistory.AuditTopologyRow)
	for queryRows.Next() {
		var row audithistory.AuditTopologyRow
		if err := queryRows.Scan(&row.ID, &row.ParentID, &row.Name, &row.Kind,
			&row.CreatedAt, &row.ModifiedAt, &row.TrashedAt, &row.TrashParent,
			&row.TrashName); err != nil {
			return nil, fmt.Errorf("scanning audit topology row: %w", err)
		}
		id, err := audithistory.PositiveAuditNodeID(row.ID)
		if err != nil {
			return nil, err
		}
		result[id] = row
	}
	if err := queryRows.Err(); err != nil {
		return nil, fmt.Errorf("reading audit topology rows: %w", err)
	}
	return result, nil
}

func addDescendants(
	root uint64, rows map[uint64]audithistory.AuditTopologyRow, children map[uint64][]uint64,
	members map[uint64]bool, liveOnly bool,
) {
	for _, child := range children[root] {
		if members[child] || (liveOnly && rows[child].TrashedAt.Valid) {
			continue
		}
		members[child] = true
		addDescendants(child, rows, children, members, liveOnly)
	}
}
