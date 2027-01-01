package corestore

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// NextTrashTimestampTx keeps separate trash operations in strict time order.
// Restore uses these stamps to distinguish text removed with a recording from
// text the owner removed earlier. Clock ticks can repeat or move backward.
// The caller must hold the store's single-writer transaction.
func NextTrashTimestampTx(ctx context.Context, tx *sql.Tx, now string) (string, error) {
	var latest sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT MAX(trashed_at) FROM nodes WHERE trashed_at IS NOT NULL`).Scan(&latest); err != nil {
		return "", fmt.Errorf("reading latest trash timestamp: %w", err)
	}
	if !latest.Valid || now > latest.String {
		return now, nil
	}
	previous, err := time.Parse(TimestampLayout, latest.String)
	if err != nil {
		return "", fmt.Errorf("parsing latest trash timestamp: %w", err)
	}
	return previous.Add(time.Nanosecond).UTC().Format(TimestampLayout), nil
}
