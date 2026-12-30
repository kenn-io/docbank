package productionstore

import (
	"context"
	"database/sql"
	"errors"

	"go.kenn.io/docbank/document/bundle"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
)

// ReleaseExportJob authorizes a terminal job before removing its archive.
// The caller excludes new archive leases until this transaction finishes.
// Archive removal must tolerate a retry after a rolled-back transaction.
func (s *Productions) ReleaseExportJob(
	ctx context.Context, owner, id string, removeArchive func() error,
) error {
	return s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		var actual string
		if err := tx.QueryRowContext(ctx,
			`SELECT owner FROM export_jobs WHERE id=$1`, id).Scan(&actual); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return corestore.ErrNotFound
			}
			return err
		}
		if actual != owner {
			return corestore.ErrNotFound
		}
		job, err := loadExportJob(ctx, tx, id)
		if err != nil {
			return err
		}
		if job.State != "completed" && job.State != "canceled" && job.State != photostore.ExportFailedState {
			return bundle.ErrConflict
		}
		if err := removeArchive(); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM export_jobs WHERE id=$1`, id); err != nil {
			return err
		}
		return s.reduceExportRetention(ctx, tx, job.PlanID)
	})
}
