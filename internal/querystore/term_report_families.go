package querystore

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strconv"

	"go.kenn.io/docbank/internal/canonical"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/report"
)

type termRelationKey struct {
	operation string
	order     int
	child     sql.NullString
	relation  bool
}

type termRelationGroups struct {
	parent map[string]string
}

func newTermRelationGroups() *termRelationGroups {
	return &termRelationGroups{parent: make(map[string]string)}
}

func (g *termRelationGroups) root(id string) string {
	if g.parent[id] == "" {
		g.parent[id] = id
	}
	for g.parent[id] != id {
		g.parent[id] = g.parent[g.parent[id]]
		id = g.parent[id]
	}
	return id
}

func (g *termRelationGroups) join(a, b string) {
	a, b = g.root(a), g.root(b)
	if a == b {
		return
	}
	if a < b {
		g.parent[b] = a
	} else {
		g.parent[a] = b
	}
}

// readTermReportFamilyVersions follows email links in both directions and
// load-file family numbers from the report members, so chains that alternate
// between them stay connected outside the selection. Historical or trashed
// versions cannot connect groups.
func readTermReportFamilyVersions(ctx context.Context, q corestore.MetadataQuerier, budget report.Budget, frame *report.Frame, postgres bool) (string, error) {
	versionIDs := make([]string, len(frame.Members))
	for i, member := range frame.Members {
		versionIDs[i] = member.Identity.VersionID
	}
	selected, err := json.Marshal(versionIDs)
	if err != nil {
		return "", err
	}
	// A row is either a file version or a load-file record. Passing through the
	// record reaches its files without pairing them with every linked file.
	const current = `JOIN content_versions cv ON cv.version_id=%s
		JOIN nodes n ON n.id=cv.node_id AND n.current_version_id=cv.version_id
		WHERE n.kind='file' AND n.trashed_at IS NULL`
	const received = `(SELECT snapshot_id FROM packages WHERE direction='received')`
	traversal := `
		SELECT value,NULL,NULL FROM json_each($1)
		UNION
		SELECT r.child_version_id,NULL,NULL FROM family f
		JOIN email_document_publications p ON p.parent_version_id=f.version_id
		JOIN email_document_relations r ON r.operation_id=p.operation_id
		` + fmt.Sprintf(current, "r.child_version_id") + `
		UNION
		SELECT p.parent_version_id,NULL,NULL FROM family f
		JOIN email_document_relations r ON r.child_version_id=f.version_id
		JOIN email_document_publications p ON p.operation_id=r.operation_id
		` + fmt.Sprintf(current, "p.parent_version_id") + `
		UNION
		SELECT NULL,r.snapshot_id,r.occurrence_id FROM family f
		CROSS JOIN collection_snapshot_representations r ON r.content_version_id=f.version_id
		WHERE r.snapshot_id IN ` + received + `
		UNION
		SELECT r.content_version_id,NULL,NULL FROM family f
		CROSS JOIN collection_snapshot_representations r ON r.snapshot_id=f.snapshot_id AND r.occurrence_id=f.occurrence_id
		` + fmt.Sprintf(current, "r.content_version_id") + `
		UNION
		SELECT NULL,l.snapshot_id,l.target_id FROM family f
		CROSS JOIN package_links l ON l.snapshot_id=f.snapshot_id AND l.source_id=f.occurrence_id`
	if postgres {
		// PostgreSQL allows one recursive reference. Expand each frontier row
		// with index lookups inside that step, and join load-file links beside it.
		traversal = `
			SELECT value COLLATE "C",CAST(NULL AS TEXT) COLLATE "C",CAST(NULL AS BYTEA)
			FROM jsonb_array_elements_text(CAST($1 AS jsonb))
			UNION
			SELECT relative.* FROM family f
			LEFT JOIN package_links l ON l.snapshot_id=f.snapshot_id AND l.source_id=f.occurrence_id
			CROSS JOIN LATERAL (
				SELECT r.child_version_id,CAST(NULL AS TEXT),CAST(NULL AS BYTEA) FROM email_document_publications p
				JOIN email_document_relations r ON r.operation_id=p.operation_id
				` + fmt.Sprintf(current, "r.child_version_id") + ` AND p.parent_version_id=f.version_id
				UNION ALL
				SELECT p.parent_version_id,CAST(NULL AS TEXT),CAST(NULL AS BYTEA) FROM email_document_relations r
				JOIN email_document_publications p ON p.operation_id=r.operation_id
				` + fmt.Sprintf(current, "p.parent_version_id") + ` AND r.child_version_id=f.version_id
				UNION ALL
				SELECT CAST(NULL AS TEXT),r.snapshot_id,r.occurrence_id FROM collection_snapshot_representations r
				WHERE r.content_version_id=f.version_id AND r.snapshot_id IN ` + received + `
				UNION ALL
				SELECT r.content_version_id,CAST(NULL AS TEXT),CAST(NULL AS BYTEA) FROM collection_snapshot_representations r
				` + fmt.Sprintf(current, "r.content_version_id") + ` AND r.snapshot_id=f.snapshot_id AND r.occurrence_id=f.occurrence_id
				UNION ALL
				SELECT CAST(NULL AS TEXT),l.snapshot_id,l.target_id WHERE l.target_id IS NOT NULL
			) relative`
	}
	// A family number is the occurrence of one of the family's records, and
	// parents share it with their children, so it links every relative.
	rows, err := q.QueryContext(ctx, `WITH RECURSIVE package_links(snapshot_id,source_id,target_id) AS MATERIALIZED (
		SELECT snapshot_id,occurrence_id,family_id FROM collection_snapshot_members
		WHERE snapshot_id IN `+received+` AND family_id<>occurrence_id
		UNION ALL
		SELECT snapshot_id,family_id,occurrence_id FROM collection_snapshot_members
		WHERE snapshot_id IN `+received+` AND family_id<>occurrence_id
	), family(version_id,snapshot_id,occurrence_id) AS (`+traversal+`
	) SELECT version_id FROM family WHERE version_id IS NOT NULL`, string(selected))
	if err != nil {
		return "", err
	}
	defer func() { _ = rows.Close() }()
	reachable := make([]string, 0, len(versionIDs))
	for rows.Next() {
		var versionID string
		if err := rows.Scan(&versionID); err != nil {
			return "", err
		}
		if _, err := budget.Reserve(ctx, int64(64+len(versionID))); err != nil {
			return "", err
		}
		reachable = append(reachable, versionID)
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	encoded, err := json.Marshal(reachable)
	return string(encoded), err
}

func ReadTermReportFamilies(ctx context.Context, q corestore.MetadataQuerier, budget report.Budget, frame *report.Frame, postgres bool, records []TermPackageRecord, reachable string) error {
	rows, err := q.QueryContext(ctx, `SELECT p.operation_id,COALESCE(r.occurrence_order,0),r.child_version_id,r.operation_id IS NOT NULL
		FROM `+(corestore.MetadataJSONDialect{Postgres: postgres}).ArrayValues("$1")+`
		`+photostore.OrderedSQLiteJoin(postgres)+` email_document_publications p ON p.parent_version_id=value
		LEFT JOIN email_document_relations r ON r.operation_id=p.operation_id
		ORDER BY p.operation_id,r.occurrence_order`, reachable)
	if err != nil {
		return err
	}
	keys := make([]termRelationKey, 0)
	var relationCount int
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			_ = rows.Close() //nolint:sqlclosecheck // Close the cursor immediately on cancellation.
			return err
		}
		var key termRelationKey
		if err := rows.Scan(&key.operation, &key.order, &key.child, &key.relation); err != nil {
			_ = rows.Close()
			return err
		}
		if key.relation {
			if relationCount == 100000 {
				_ = rows.Close()
				return fmt.Errorf("%w: report family relation limit exceeded", report.ErrReportLimit)
			}
			relationCount++
		}
		if _, err := budget.Reserve(ctx, int64(256+len(key.operation)+len(key.child.String))); err != nil {
			_ = rows.Close()
			return err
		}
		keys = append(keys, key)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	groups := newTermRelationGroups()
	for _, m := range frame.Members {
		if m.RecordID != "" && m.RecordID != m.Identity.VersionID {
			groups.join(m.RecordID, m.Identity.VersionID)
		}
	}
	incomplete := make(map[string]bool)
	childParents := make(map[string]int)
	var publication EmailDocumentPublicationRecord
	var lastOperation string
	var parent report.Identity
	var parentCurrent bool
	for _, key := range keys {
		if err := ctx.Err(); err != nil {
			return err
		}
		if key.operation != lastOperation {
			publication, err = LoadEmailDocumentPublication(ctx, q, key.operation)
			if err != nil {
				return fmt.Errorf("report family publication %s: %w", key.operation, err)
			}
			lastOperation = key.operation
			identity := publication.Request.Parent
			parent, parentCurrent, err = currentTermRelationIdentity(ctx, q,
				identity.NodeID, identity.VersionID, identity.SHA256)
			if err != nil {
				return err
			}
			if parentCurrent && publication.Receipt.InventoryState != report.StateComplete {
				incomplete[parent.VersionID] = true
			}
		}
		if !key.relation && len(publication.Receipt.Relations) == 0 {
			continue
		}
		if key.order < 1 || key.order > len(publication.Receipt.Relations) {
			return processingstore.ErrEmailCorrupt
		}
		relation := publication.Receipt.Relations[key.order-1]
		if relation.Order != key.order || relation.OperationID != key.operation ||
			relation.Parent != publication.Request.Parent {
			return processingstore.ErrEmailCorrupt
		}
		if relation.Child == nil && key.child.Valid ||
			relation.Child != nil && (!key.child.Valid || relation.Child.VersionID != key.child.String) {
			return processingstore.ErrEmailCorrupt
		}
		if !parentCurrent {
			continue
		}
		if relation.Child == nil {
			incomplete[parent.VersionID] = true
			continue
		}
		child, childCurrent, err := currentTermRelationIdentity(ctx, q,
			relation.Child.NodeID, relation.Child.VersionID, relation.Child.SHA256)
		if err != nil {
			return err
		}
		if !childCurrent {
			incomplete[parent.VersionID] = true
			continue
		}
		encoded, err := canonical.Marshal(relation)
		if err != nil {
			return err
		}
		if _, err := budget.Reserve(ctx, int64(512+len(encoded))); err != nil {
			return err
		}
		digest := sha256.Sum256(encoded)
		frame.Relations = append(frame.Relations, report.Relation{
			Parent: parent, Child: child,
			EvidenceID:     key.operation + "#" + strconv.Itoa(key.order),
			EvidenceSHA256: hex.EncodeToString(digest[:]),
		})
		groups.join(parent.VersionID, child.VersionID)
		childParents[child.VersionID]++
	}
	if err := groups.addPackageFamilies(ctx, budget, frame, records, incomplete, relationCount); err != nil {
		return err
	}
	for versionID := range incomplete {
		if _, connected := groups.parent[versionID]; connected {
			incomplete[groups.root(versionID)] = true
		}
	}
	for i := range frame.Members {
		id := frame.Members[i].Identity.VersionID
		if _, connected := groups.parent[id]; !connected {
			if incomplete[id] {
				frame.Members[i].Coverage.FamilyState = "incomplete"
			}
			continue
		}
		root := groups.root(id)
		frame.Members[i].FamilyID = root
		if incomplete[root] {
			frame.Members[i].Coverage.FamilyState = "incomplete"
		}
	}
	sharedChildren := make([]string, 0)
	for child, parents := range childParents {
		if parents > 1 {
			sharedChildren = append(sharedChildren, child)
		}
	}
	slices.Sort(sharedChildren)
	for _, child := range sharedChildren {
		frame.Coverage.Warnings = append(frame.Coverage.Warnings,
			fmt.Sprintf("shared attachment child %s has %d parents", child, childParents[child]))
	}
	return nil
}

func currentTermRelationIdentity(ctx context.Context, q corestore.MetadataQuerier,
	nodeID int64, versionID, sha string,
) (report.Identity, bool, error) {
	var actual string
	err := q.QueryRowContext(ctx, `SELECT cv.blob_hash FROM nodes n JOIN content_versions cv
		ON cv.node_id=n.id AND cv.version_id=n.current_version_id
		WHERE n.id=$1 AND n.current_version_id=$2 AND n.kind='file' AND n.trashed_at IS NULL`,
		nodeID, versionID).Scan(&actual)
	if errors.Is(err, sql.ErrNoRows) {
		return report.Identity{}, false, nil
	}
	if err != nil {
		return report.Identity{}, false, err
	}
	if actual != sha {
		return report.Identity{}, false, processingstore.ErrEmailCorrupt
	}
	return report.Identity{NodeID: nodeID, VersionID: versionID, SHA256: sha}, true, nil
}

// addPackageFamilies joins the records that share a family number. A record
// without a surviving parent hangs from the family's first such record.
func (g *termRelationGroups) addPackageFamilies(ctx context.Context, budget report.Budget, frame *report.Frame, records []TermPackageRecord, incomplete map[string]bool, count int) error {
	type key struct{ snapshot, id string }
	representatives := make(map[key]report.Identity, len(records))
	for _, r := range records {
		representatives[key{r.snapshot, r.member.OccurrenceID}] = r.representative
	}
	heads := make(map[key]report.Identity)
	for _, r := range records {
		family := key{r.snapshot, r.member.FamilyID}
		if heads[family].NodeID == 0 && representatives[key{r.snapshot, r.member.ParentOccurrenceID}].NodeID == 0 {
			heads[family] = r.representative
		}
	}
	for _, r := range records {
		head := heads[key{r.snapshot, r.member.FamilyID}]
		if head.NodeID == 0 {
			continue
		}
		child := r.representative
		if child.NodeID == 0 {
			incomplete[head.VersionID] = true
			continue
		}
		parent := representatives[key{r.snapshot, r.member.ParentOccurrenceID}]
		shared := parent.NodeID == 0
		if shared {
			parent = head
		}
		if parent == child {
			continue
		}
		if count == 100000 {
			return fmt.Errorf("%w: report family relation limit exceeded", report.ErrReportLimit)
		}
		count++
		if _, err := budget.Reserve(ctx, 512); err != nil {
			return err
		}
		frame.Relations = append(frame.Relations, report.Relation{Parent: parent, Child: child, EvidenceID: r.snapshot + "#" + r.member.OccurrenceID, EvidenceSHA256: r.checksum, SharedFamily: shared})
		g.join(parent.VersionID, child.VersionID)
	}
	return nil
}
