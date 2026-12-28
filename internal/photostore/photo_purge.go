package photostore

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"fmt"
	"go.kenn.io/docbank/internal/corestore"
)

// AdjustPhotosForPurgedNodesTx removes memberships before a permanent node
// deletion. Assets remain as empty, revisioned graph rows so receipts and later
// restore/import validation retain their identity.
func (s *Photos) AdjustPhotosForPurgedNodesTx(ctx context.Context, tx *sql.Tx, nodeIDs []int64) error {
	if len(nodeIDs) == 0 {
		return nil
	}
	assetIDs := make(map[string]struct{})
	var targetFileIDs []string
	var photoNodeIDs []int64
	for _, nodeID := range nodeIDs {
		rows, err := tx.QueryContext(ctx, `SELECT COALESCE(asset_id,''), file_id, role FROM photo_files WHERE node_id=$1`, nodeID)
		if err != nil {
			return fmt.Errorf("finding photo memberships for purged node %d: %w", nodeID, err)
		}
		for rows.Next() {
			var assetID, fileID, role string
			if err := rows.Scan(&assetID, &fileID, &role); err != nil {
				_ = rows.Close() //nolint:sqlclosecheck // close before returning the scan error.
				return err
			}
			photoNodeIDs = append(photoNodeIDs, nodeID)
			if assetID == "" {
				continue
			}
			assetIDs[assetID] = struct{}{}
			if PhotoSidecarTargetRole(role) {
				targetFileIDs = append(targetFileIDs, fileID)
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
	}
	for _, targetFileID := range targetFileIDs {
		rows, err := tx.QueryContext(ctx, `SELECT asset_id FROM photo_files WHERE sidecar_of_file_id=$1`, targetFileID)
		if err != nil {
			return fmt.Errorf("finding sidecars for purged photo source %s: %w", targetFileID, err)
		}
		for rows.Next() {
			var assetID string
			if err := rows.Scan(&assetID); err != nil {
				_ = rows.Close() //nolint:sqlclosecheck // close before returning the scan error.
				return err
			}
			assetIDs[assetID] = struct{}{}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
	}
	before := make(map[string]PhotoAsset, len(assetIDs))
	for assetID := range assetIDs {
		asset, err := PhotoAssetByIDQuery(ctx, tx, assetID)
		if err != nil {
			return err
		}
		before[assetID] = asset
	}
	for _, targetFileID := range targetFileIDs {
		if _, err := tx.ExecContext(ctx, `UPDATE photo_files SET asset_id=NULL,sidecar_of_file_id=NULL WHERE sidecar_of_file_id=$1`, targetFileID); err != nil {
			return fmt.Errorf("removing sidecars for purged photo source %s: %w", targetFileID, err)
		}
	}
	if len(photoNodeIDs) > 0 {
		encoded, err := json.Marshal(photoNodeIDs)
		if err != nil {
			return fmt.Errorf("encoding purged photo nodes: %w", err)
		}
		if _, err := tx.ExecContext(ctx, s.PurgedPhotoReceiptsSQL(), string(encoded)); err != nil {
			return fmt.Errorf("removing authored receipts for purged nodes: %w", err)
		}
	}
	for _, nodeID := range nodeIDs {
		if _, err := tx.ExecContext(ctx, `DELETE FROM photo_files WHERE node_id=$1`, nodeID); err != nil {
			return fmt.Errorf("removing photo membership for purged node %d: %w", nodeID, err)
		}
	}
	for _, old := range before {
		if _, err := s.commitPhotoAssetTx(ctx, tx, old, old, "purge"); err != nil {
			return fmt.Errorf("repairing photo asset %s after purge: %w", old.ID, err)
		}
		if err := s.RefreshPhotoAssetWorkTx(ctx, tx, old.ID); err != nil {
			return err
		}
		if err := ValidatePhotoAssetGraph(ctx, tx, old.ID); err != nil {
			return err
		}
	}
	return nil
}

func DoomedNodeIDsTx(ctx context.Context, tx *sql.Tx, selection string, args ...any) ([]int64, error) {
	rows, err := tx.QueryContext(ctx, `
		WITH RECURSIVE roots(id) AS (`+selection+`),
		doomed(id) AS (
		  SELECT id FROM roots
		  UNION ALL
		  SELECT n.id FROM nodes n JOIN doomed d ON n.parent_id=d.id
		)
		SELECT id FROM doomed ORDER BY id`, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (s *Photos) PurgedPhotoReceiptsSQL() string {
	d := corestore.MetadataJSONDialect{Postgres: s.PostgresSchema != ""}
	receiptTable := "photo_change_receipts r"
	if !d.Postgres {
		receiptTable += " INDEXED BY photo_change_receipts_xmp_file"
	}
	xmpReceipts := `SELECT receipt_id FROM ` + receiptTable + ` WHERE operation='xmp_sync' AND ` + d.IndexedText(d.ReceiptColumn("r"), "file_id") + ` IN (SELECT file_id FROM photo_files WHERE node_id IN (SELECT id FROM nodes_to_purge))`
	return `WITH RECURSIVE nodes_to_purge(id) AS (SELECT CAST(value AS BIGINT) FROM ` + d.ArrayValues("$1") + `), doomed(receipt_id) AS (` + xmpReceipts + `
 UNION
 SELECT r.receipt_id FROM photo_change_receipts r
 WHERE r.operation IN ('authored','authored_undo','authored_sidecar') AND
 (EXISTS (SELECT 1 FROM ` + d.ReceiptArray("after") + ` entry WHERE ` + d.Number("entry.value", "node_id") + ` IN (SELECT id FROM nodes_to_purge))
 OR ` + d.Number(d.ReceiptColumn("r"), "sidecar.node_id") + ` IN (SELECT id FROM nodes_to_purge))
 UNION
 SELECT r.receipt_id FROM photo_change_receipts r JOIN doomed d ON ` + d.Text(d.ReceiptColumn("r"), "undo_of") + `=d.receipt_id
 WHERE r.operation='authored_undo'
 ) DELETE FROM photo_change_receipts WHERE receipt_id IN (SELECT receipt_id FROM doomed)`
}
