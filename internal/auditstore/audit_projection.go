package auditstore

import (
	"context"
	"fmt"

	"go.kenn.io/docbank/internal/audit"
	"go.kenn.io/docbank/internal/audithistory"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/vaultrecord"
)

// AuditMoveAffectsTrashOriginTx walks historical children, including inherited
// trash and roots outside the scope. Starting at children excludes the moved
// node's own origin. UNION ends cycles.
// Carrying the origin flag avoids a final nodes join that SQLite can turn into
// a table scan.
func AuditMoveAffectsTrashOriginTx(
	ctx context.Context, tx corestore.MetadataQuerier, scopeID string, movedID int64,
) (bool, error) {
	var affects bool
	err := tx.QueryRowContext(ctx, `WITH RECURSIVE descendants(id,known_origin) AS (
		SELECT id,trash_name IS NOT NULL AND trash_parent IS NOT NULL FROM nodes
		WHERE (parent_id=$1 AND trash_name IS NULL) OR (trash_parent=$1 AND trash_name IS NOT NULL)
		UNION
		SELECT n.id,n.trash_name IS NOT NULL AND n.trash_parent IS NOT NULL FROM descendants d JOIN nodes n
			ON (n.parent_id=d.id AND n.trash_name IS NULL) OR (n.trash_parent=d.id AND n.trash_name IS NOT NULL)
	) SELECT EXISTS(
		SELECT 1 FROM descendants d WHERE d.known_origin
			AND EXISTS(SELECT 1 FROM audit_memberships WHERE scope_id=$2 AND node_id=d.id)
	)`, movedID, scopeID).Scan(&affects)
	if err != nil {
		return false, fmt.Errorf("checking audit trash-origin paths: %w", err)
	}
	return affects, nil
}

func AuditTopologyForNodeTx(
	ctx context.Context, tx corestore.MetadataQuerier, nodeID int64,
) (audit.Record, error) {
	var row audithistory.AuditTopologyRow
	err := tx.QueryRowContext(ctx, `SELECT id,parent_id,name,kind,created_at,modified_at,
		trashed_at,trash_parent,trash_name FROM nodes WHERE id=$1`, nodeID).Scan(
		&row.ID, &row.ParentID, &row.Name, &row.Kind, &row.CreatedAt,
		&row.ModifiedAt, &row.TrashedAt, &row.TrashParent, &row.TrashName,
	)
	if err != nil {
		return audit.Record{}, fmt.Errorf("reading audit topology for node %d: %w", nodeID, err)
	}
	return audithistory.TopologyRecord(row)
}

func currentAuditAttachments(ctx context.Context, tx corestore.MetadataQuerier) ([]audit.Record, error) {
	return audithistory.CurrentAuditAttachmentsForLayout(ctx, tx, vaultrecord.CurrentMetadataLayout())
}

func AuditNestedValues(records []audit.Record) []audit.Value {
	values := make([]audit.Value, len(records))
	for index := range records {
		values[index] = audit.Nested(records[index])
	}
	return values
}
