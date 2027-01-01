package corestore

import (
	"context"
	"fmt"
)

func AuditAuthorityActiveTx(ctx context.Context, tx RowQuerier) (bool, error) {
	var active bool
	if err := tx.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM audit_authority WHERE singleton=1)`,
	).Scan(&active); err != nil {
		return false, fmt.Errorf("checking audit authority: %w", err)
	}
	return active, nil
}

func UnsupportedAuditedNodeMutation(nodeID int64) error {
	return fmt.Errorf("node %d is not in an audit scope: %w", nodeID, ErrAuditMutationUnsupported)
}
