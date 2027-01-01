package processingstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"go.kenn.io/docbank/document/bundle"
	"go.kenn.io/docbank/internal/corestore"
)

func checkExportVersionsRetained(ctx context.Context, q corestore.MetadataQuerier, versions []string) error {
	for _, id := range versions {
		var expiry string
		err := q.QueryRowContext(ctx, `SELECT s.expires_at FROM export_sources s JOIN export_members m ON m.source_id=s.id WHERE m.version_id=$1 ORDER BY s.expires_at DESC LIMIT 1`, id).Scan(&expiry)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		return fmt.Errorf("%w until %s; try again after that time (releasing a finished export brings it forward)", bundle.ErrRetained, expiry)
	}
	return nil
}
