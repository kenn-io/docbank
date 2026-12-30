package corestore

import (
	"context"
	"database/sql"
	"fmt"
)

func TagAssignmentNodeIDsTx(
	ctx context.Context, tx *sql.Tx, tagID string,
) ([]int64, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT node_id FROM node_tags WHERE tag_id=$1 ORDER BY node_id`, tagID,
	)
	if err != nil {
		return nil, fmt.Errorf("listing assignments for tag %s: %w", tagID, err)
	}
	defer func() { _ = rows.Close() }()
	var nodeIDs []int64
	for rows.Next() {
		var nodeID int64
		if err := rows.Scan(&nodeID); err != nil {
			return nil, fmt.Errorf("scanning tag %s assignment: %w", tagID, err)
		}
		nodeIDs = append(nodeIDs, nodeID)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("listing assignments for tag %s: %w", tagID, err)
	}
	return nodeIDs, nil
}
