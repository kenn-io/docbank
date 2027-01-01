package photostore

import (
	"context"
	"database/sql"

	"go.kenn.io/docbank/internal/corestore"
)

// PhotoCheckoutInspection keeps a requested root local to the durable job.
type PhotoCheckoutInspection struct {
	CheckoutID  string `json:"checkout_id"`
	Destination string `json:"destination"`
	Identity    string `json:"identity"`
}

// ReportPhotoCheckoutProgress preserves publication counters while hashing.
func (s *Photos) ReportPhotoCheckoutProgress(ctx context.Context, id string, files int64, receipt string) error {
	return s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `UPDATE storage_operations SET completed_objects=$1,receipt_json=$2,updated_at=$3 WHERE operation_id=$4 AND state='running'`, files, receipt, corestore.NowRFC3339(), id)
		return RequireOneStorageOperationRow(result, err, id, "reporting checkout verification")
	})
}
