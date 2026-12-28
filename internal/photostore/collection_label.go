package photostore

import (
	"context"
	"database/sql"
)

func insertInitialCollectionLabelTx(
	ctx context.Context, tx *sql.Tx, run IngestRun,
) error {
	if run.InitialLabel == nil {
		return nil
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO collection_labels(
		ingest_id,label,revision,updated_at
	) VALUES($1,$2,1,$3)`, run.ID(), run.InitialLabel, run.Record.StartedAt)
	return err
}
