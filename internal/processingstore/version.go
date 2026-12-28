package processingstore

import (
	"context"
	"database/sql"

	"go.kenn.io/docbank/internal/corestore"
)

func InsertContentVersionTx(ctx context.Context, tx *sql.Tx, row MetadataContentVersion, postgres bool) error {
	const columns = "version_id,node_id,blob_hash,size,mime_type,recorded_at,node_revision,introduced_operation_id,transition_kind,source_version_id"
	const values = "$1,$2,$3,$4,$5,$6,$7,$8,$9,$10"
	statement := `INSERT INTO content_versions(` + columns + `) VALUES(` + values + `)`
	args := []any{row.VersionID, row.NodeID, row.BlobHash, row.Size, corestore.StoredOptionalString(postgres, row.MIMEType),
		row.RecordedAt, row.NodeRevision, row.IntroducedOperationID, row.TransitionKind, row.SourceVersionID}
	if postgres {
		statement = `INSERT INTO content_versions(` + columns + `,query_mime_family) VALUES(` + values + `,$11)`
		args = append(args, corestore.PostgresMIMEFamily(row.MIMEType))
	}
	_, err := tx.ExecContext(ctx, statement, args...)
	return err
}
