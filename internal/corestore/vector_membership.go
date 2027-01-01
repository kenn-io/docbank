package corestore

import (
	"context"
	"database/sql"
	"fmt"
)

// InvalidateVectorMembershipTx: SQLite's released triggers own its revisions. PostgreSQL writers advance
// only affected spaces, in the transaction that changes serving membership.
func InvalidateVectorMembershipTx(ctx context.Context, tx *sql.Tx, postgres bool, spaces string, args ...any) error {
	if !postgres {
		return nil
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO vector_membership_epochs(vector_space_id,revision)
 SELECT DISTINCT vector_space_id,1 FROM (`+spaces+`) changed
 ORDER BY vector_space_id
 ON CONFLICT(vector_space_id) DO UPDATE SET revision=vector_membership_epochs.revision+1`, args...)
	if err != nil {
		return fmt.Errorf("invalidating vector membership: %w", err)
	}
	return nil
}
