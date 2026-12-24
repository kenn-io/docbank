package audithistory

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"time"

	"go.kenn.io/docbank/internal/audit"
	"go.kenn.io/docbank/internal/vaultrecord"
)

type AuditTopologyRow struct {
	ID          int64
	ParentID    sql.NullInt64
	Name        string
	Kind        string
	CreatedAt   string
	ModifiedAt  string
	TrashedAt   sql.NullString
	TrashParent sql.NullInt64
	TrashName   sql.NullString
}

const AuditNodeStateLive = "live"

const AuditNodeStateTrash = "trash"

const AuditPathStateKind = "path_state"

const AuditPathField = "path"

const AuditStateField = "state"

func CurrentAuditTopology(ctx context.Context, tx metadataQuerier) ([]audit.Record, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id,parent_id,name,kind,created_at,modified_at,
		trashed_at,trash_parent,trash_name FROM nodes ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("reading current audit topology: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var records []audit.Record
	for rows.Next() {
		var row AuditTopologyRow
		if err := rows.Scan(&row.ID, &row.ParentID, &row.Name, &row.Kind, &row.CreatedAt,
			&row.ModifiedAt, &row.TrashedAt, &row.TrashParent, &row.TrashName); err != nil {
			return nil, fmt.Errorf("scanning current audit topology: %w", err)
		}
		record, err := TopologyRecord(row)
		if err != nil {
			return nil, err
		}
		records = append(records, record)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading current audit topology: %w", err)
	}
	return records, nil
}

func TopologyRecord(row AuditTopologyRow) (audit.Record, error) {
	nodeID, err := PositiveAuditNodeID(row.ID)
	if err != nil {
		return audit.Record{}, err
	}
	parent := audit.Absent()
	if row.ParentID.Valid {
		parentID, idErr := PositiveAuditNodeID(row.ParentID.Int64)
		if idErr != nil {
			return audit.Record{}, idErr
		}
		parent = audit.Unsigned(parentID)
	}
	createdAt, err := audit.Timestamp(row.CreatedAt)
	if err != nil {
		return audit.Record{}, fmt.Errorf("encoding topology node %d creation time: %w", row.ID, err)
	}
	modifiedAt, err := audit.Timestamp(row.ModifiedAt)
	if err != nil {
		return audit.Record{}, fmt.Errorf("encoding topology node %d modification time: %w", row.ID, err)
	}
	trashedAt := audit.Absent()
	state := AuditNodeStateLive
	if row.TrashedAt.Valid {
		state = AuditNodeStateTrash
		trashedAt, err = audit.Timestamp(row.TrashedAt.String)
		if err != nil {
			return audit.Record{}, fmt.Errorf("encoding topology node %d trash time: %w", row.ID, err)
		}
	}
	origin, err := topologyOrigin(row, nodeID)
	if err != nil {
		return audit.Record{}, err
	}
	kindValue, err := audit.Text(row.Kind)
	if err != nil {
		return audit.Record{}, err
	}
	stateValue, err := audit.Text(state)
	if err != nil {
		return audit.Record{}, err
	}
	return audit.Record{Kind: "topology_node", Fields: []audit.Field{
		{Name: vaultrecord.MetadataNodeIDField, Value: audit.Unsigned(nodeID)},
		{Name: "parent_id", Value: parent},
		{Name: "name", Value: audit.Bytes([]byte(row.Name))},
		{Name: "node_kind", Value: kindValue},
		{Name: AuditStateField, Value: stateValue},
		{Name: AuditOriginField, Value: origin},
		{Name: vaultrecord.MetadataCreatedAtField, Value: createdAt},
		{Name: "modified_at", Value: modifiedAt},
		{Name: "trashed_at", Value: trashedAt},
	}}, nil
}

func topologyOrigin(row AuditTopologyRow, nodeID uint64) (audit.Value, error) {
	if !row.TrashName.Valid {
		return audit.Absent(), nil
	}
	if row.TrashParent.Valid {
		parentID, err := PositiveAuditNodeID(row.TrashParent.Int64)
		if err != nil {
			return audit.Value{}, err
		}
		return audit.Nested(audit.Record{Kind: "known_origin", Fields: []audit.Field{
			{Name: vaultrecord.MetadataNodeIDField, Value: audit.Unsigned(nodeID)},
			{Name: "parent_id", Value: audit.Unsigned(parentID)},
			{Name: "name", Value: audit.Bytes([]byte(row.TrashName.String))},
		}}), nil
	}
	return audit.Nested(audit.Record{Kind: "unknown_origin", Fields: []audit.Field{
		{Name: vaultrecord.MetadataNodeIDField, Value: audit.Unsigned(nodeID)},
		{Name: "parent_id", Value: audit.Absent()},
		{Name: "name", Value: audit.Bytes([]byte(row.TrashName.String))},
	}}), nil
}

func CurrentAuditAttachmentsForLayout(
	ctx context.Context, tx metadataQuerier, layout vaultrecord.MetadataSourceLayout,
) ([]audit.Record, error) {
	var records []audit.Record
	appenders := []func(context.Context, metadataQuerier, *[]audit.Record) error{
		appendAuditIngests, appendAuditProvenance,
	}
	if layout.HasPostV3Metadata() {
		appenders = append(appenders, appendAuditProvenanceVersionBindings)
	}
	appenders = append(appenders,
		appendAuditTagAssignments, appendAuditTagDefinitions,
		appendAuditDerivativePurgeSuppressions,
	)
	if layout.SchemaVersion >= vaultrecord.PhotoAuthoredStorageSchemaVersion {
		appenders = append(appenders, appendAuditPhotoAuthored)
	}
	if layout.SchemaVersion >= vaultrecord.PhotoBurstStorageSchemaVersion {
		appenders = append(appenders, appendAuditPhotoBurst)
	}
	for _, appendRecords := range appenders {
		if err := appendRecords(ctx, tx, &records); err != nil {
			return nil, err
		}
	}
	if err := SortAuditRecordsByCanonicalIdentity(records, AttachedAuditIdentity); err != nil {
		return nil, fmt.Errorf("sorting current attached metadata: %w", err)
	}
	return records, nil
}

func appendAuditProvenanceVersionBindings(
	ctx context.Context, tx metadataQuerier, records *[]audit.Record,
) error {
	rows, err := tx.QueryContext(ctx, `SELECT provenance_identity,content_version_id,
		observed_at,basis_ref FROM provenance_version_bindings`)
	if err != nil {
		return fmt.Errorf("reading audit provenance version bindings: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var binding vaultrecord.ProvenanceVersionBinding
		if err := rows.Scan(&binding.ProvenanceIdentity, &binding.ContentVersionID,
			&binding.ObservedAt, &binding.BasisRef); err != nil {
			return fmt.Errorf("scanning audit provenance version binding: %w", err)
		}
		record, err := ProvenanceVersionBindingAuditRecord(binding)
		if err != nil {
			return err
		}
		*records = append(*records, record)
	}
	return vaultrecord.RowsError("audit provenance version bindings", rows.Err())
}

func appendAuditIngests(ctx context.Context, tx metadataQuerier, records *[]audit.Record) error {
	rows, err := tx.QueryContext(ctx, `SELECT id,started_at,source_kind,source_desc FROM ingests`)
	if err != nil {
		return fmt.Errorf("reading audit ingests: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id, startedAt, sourceKind, sourceDesc string
		if err := rows.Scan(&id, &startedAt, &sourceKind, &sourceDesc); err != nil {
			return fmt.Errorf("scanning audit ingest: %w", err)
		}
		record, err := IngestAuditRecord(vaultrecord.MetadataIngest{
			Type: vaultrecord.MetadataIngestType, ID: id, StartedAt: startedAt,
			SourceKind: sourceKind, SourceDesc: sourceDesc,
		})
		if err != nil {
			return err
		}
		*records = append(*records, record)
	}
	return vaultrecord.RowsError("audit ingests", rows.Err())
}

func appendAuditProvenance(ctx context.Context, tx metadataQuerier, records *[]audit.Record) error {
	rows, err := tx.QueryContext(ctx, `SELECT identity,node_id,ingest_id,original_path,
		original_mtime,supersedes FROM provenance`)
	if err != nil {
		return fmt.Errorf("reading audit provenance: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var identity, ingestID, originalPath string
		var nodeID int64
		var originalMTime, supersedes sql.NullString
		if err := rows.Scan(&identity, &nodeID, &ingestID, &originalPath,
			&originalMTime, &supersedes); err != nil {
			return fmt.Errorf("scanning audit provenance: %w", err)
		}
		record, err := ProvenanceAuditRecord(identity, nodeID, ingestID, originalPath,
			originalMTime, supersedes)
		if err != nil {
			return err
		}
		*records = append(*records, record)
	}
	return vaultrecord.RowsError("audit provenance", rows.Err())
}

func ProvenanceAuditRecord(
	identity string, nodeID int64, ingestID, originalPath string,
	originalMTime, supersedes sql.NullString,
) (audit.Record, error) {
	auditNodeID, err := PositiveAuditNodeID(nodeID)
	if err != nil {
		return audit.Record{}, err
	}
	identityValue, err := audit.DigestHex(identity)
	if err != nil {
		return audit.Record{}, err
	}
	ingestValue, err := audit.UUID(ingestID)
	if err != nil {
		return audit.Record{}, err
	}
	mtimeValue := audit.Absent()
	if originalMTime.Valid {
		parsed, parseErr := time.Parse(time.RFC3339Nano, originalMTime.String)
		if parseErr != nil {
			return audit.Record{}, fmt.Errorf("parsing provenance mtime: %w", parseErr)
		}
		mtimeValue, err = audit.Timestamp(parsed.UTC().Format(timestampLayout))
		if err != nil {
			return audit.Record{}, err
		}
	}
	supersedesValue := audit.Absent()
	if supersedes.Valid {
		supersedesValue, err = audit.DigestHex(supersedes.String)
		if err != nil {
			return audit.Record{}, err
		}
	}
	return audit.Record{Kind: "provenance", Fields: []audit.Field{
		{Name: "identity", Value: identityValue},
		{Name: vaultrecord.MetadataNodeIDField, Value: audit.Unsigned(auditNodeID)},
		{Name: "ingest_id", Value: ingestValue},
		{Name: "original_path", Value: audit.Bytes([]byte(originalPath))},
		{Name: "original_mtime", Value: mtimeValue},
		{Name: "supersedes", Value: supersedesValue},
	}}, nil
}

func appendAuditTagAssignments(ctx context.Context, tx metadataQuerier, records *[]audit.Record) error {
	rows, err := tx.QueryContext(ctx, `SELECT tag_id,node_id FROM node_tags`)
	if err != nil {
		return fmt.Errorf("reading audit tag assignments: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var tagID string
		var nodeID int64
		if err := rows.Scan(&tagID, &nodeID); err != nil {
			return fmt.Errorf("scanning audit tag assignment: %w", err)
		}
		auditNodeID, err := PositiveAuditNodeID(nodeID)
		if err != nil {
			return err
		}
		tagValue, err := audit.UUID(tagID)
		if err != nil {
			return err
		}
		*records = append(*records, audit.Record{Kind: AuditTagAssignmentKind, Fields: []audit.Field{
			{Name: "tag_id", Value: tagValue},
			{Name: vaultrecord.MetadataNodeIDField, Value: audit.Unsigned(auditNodeID)},
		}})
	}
	return vaultrecord.RowsError("audit tag assignments", rows.Err())
}

func appendAuditTagDefinitions(ctx context.Context, tx metadataQuerier, records *[]audit.Record) error {
	rows, err := tx.QueryContext(ctx, `SELECT id,name FROM tags`)
	if err != nil {
		return fmt.Errorf("reading audit tag definitions: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var tagID, name string
		if err := rows.Scan(&tagID, &name); err != nil {
			return fmt.Errorf("scanning audit tag definition: %w", err)
		}
		record, err := TagDefinitionAuditRecord(vaultrecord.Tag{ID: tagID, Name: name})
		if err != nil {
			return err
		}
		*records = append(*records, record)
	}
	return vaultrecord.RowsError("audit tag definitions", rows.Err())
}

func TagDefinitionAuditRecord(tag vaultrecord.Tag) (audit.Record, error) {
	tagValue, err := audit.UUID(tag.ID)
	if err != nil {
		return audit.Record{}, err
	}
	nameValue, err := audit.Text(tag.Name)
	if err != nil {
		return audit.Record{}, err
	}
	return audit.Record{Kind: AuditTagDefinitionKind, Fields: []audit.Field{
		{Name: "tag_id", Value: tagValue}, {Name: "name", Value: nameValue},
	}}, nil
}

func AttachedAuditIdentity(record audit.Record) (audit.Record, error) {
	switch record.Kind {
	case vaultrecord.MetadataIngestType:
		value, err := AuditField(record, "ingest_id")
		return audit.Record{Kind: "ingest_identity", Fields: []audit.Field{{Name: "ingest_id", Value: value}}}, err
	case "provenance":
		value, err := AuditField(record, "identity")
		return audit.Record{Kind: "provenance_identity_ref", Fields: []audit.Field{{Name: "identity", Value: value}}}, err
	case vaultrecord.MetadataProvenanceVersionBindingType:
		provenanceIdentity, err := AuditField(record, "provenance_identity")
		if err != nil {
			return audit.Record{}, err
		}
		contentVersionID, err := AuditField(record, "content_version_id")
		return audit.Record{Kind: "provenance_version_binding_identity", Fields: []audit.Field{
			{Name: "provenance_identity", Value: provenanceIdentity},
			{Name: "content_version_id", Value: contentVersionID},
		}}, err
	case "photo_authored":
		value, err := AuditField(record, "file_id")
		return audit.Record{Kind: "photo_authored_identity", Fields: []audit.Field{{Name: "file_id", Value: value}}}, err
	case AuditTagAssignmentKind:
		tagID, err := AuditField(record, "tag_id")
		if err != nil {
			return audit.Record{}, err
		}
		nodeID, err := AuditField(record, vaultrecord.MetadataNodeIDField)
		return audit.Record{Kind: "tag_assignment_identity", Fields: []audit.Field{
			{Name: "tag_id", Value: tagID}, {Name: vaultrecord.MetadataNodeIDField, Value: nodeID},
		}}, err
	case AuditTagDefinitionKind:
		value, err := AuditField(record, "tag_id")
		return audit.Record{Kind: "tag_definition_identity", Fields: []audit.Field{{Name: "tag_id", Value: value}}}, err
	case auditPhotoRepresentativeKind, auditPhotoBurstSettingsKind:
		return audit.PhotoDecisionIdentity(record)
	case auditDerivativePurgeSuppressionKind:
		fields := make([]audit.Field, 0, 3)
		for _, name := range []string{vaultrecord.ColumnSourceSHA256, "profile_fingerprint", "build_id"} {
			value, err := AuditField(record, name)
			if err != nil {
				return audit.Record{}, err
			}
			fields = append(fields, audit.Field{Name: name, Value: value})
		}
		return audit.Record{Kind: "derivative_purge_suppression_identity", Fields: fields}, nil
	default:
		return audit.Record{}, fmt.Errorf("record kind %q has no attached-metadata identity", record.Kind)
	}
}

func AttachedAuditKey(record audit.Record) (string, error) {
	identity, err := AttachedAuditIdentity(record)
	if err != nil {
		return "", err
	}
	encoded, err := audit.Encode(identity)
	if err != nil {
		return "", err
	}
	return record.Kind + "\x00" + string(encoded), nil
}

func AuditRecordsForNodes(records []audit.Record, members map[uint64]bool) ([]audit.Record, error) {
	selected := make([]audit.Record, 0)
	ingests := make(map[string]bool)
	provenanceIdentities := make(map[string]bool)
	tags := make(map[string]bool)
	for _, record := range records {
		switch record.Kind {
		case "provenance":
			nodeID, err := AuditUnsignedField(record, vaultrecord.MetadataNodeIDField)
			if err != nil {
				return nil, err
			}
			if members[nodeID] {
				selected = append(selected, record)
				identity, err := AuditDigestField(record, "identity")
				if err != nil {
					return nil, err
				}
				provenanceIdentities[identity] = true
				ingestID, err := AuditUUIDField(record, "ingest_id")
				if err != nil {
					return nil, err
				}
				ingests[ingestID] = true
			}
		case "photo_authored":
			nodeID, err := AuditUnsignedField(record, vaultrecord.MetadataNodeIDField)
			if err != nil {
				return nil, err
			}
			if members[nodeID] {
				selected = append(selected, record)
			}
		case AuditTagAssignmentKind:
			nodeID, err := AuditUnsignedField(record, vaultrecord.MetadataNodeIDField)
			if err != nil {
				return nil, err
			}
			if members[nodeID] {
				selected = append(selected, record)
				tagID, err := AuditUUIDField(record, "tag_id")
				if err != nil {
					return nil, err
				}
				tags[tagID] = true
			}
		}
	}
	for _, record := range records {
		switch record.Kind {
		case vaultrecord.MetadataIngestType:
			id, err := AuditUUIDField(record, "ingest_id")
			if err != nil {
				return nil, err
			}
			if ingests[id] {
				selected = append(selected, record)
			}
		case AuditTagDefinitionKind:
			id, err := AuditUUIDField(record, "tag_id")
			if err != nil {
				return nil, err
			}
			if tags[id] {
				selected = append(selected, record)
			}
		case vaultrecord.MetadataProvenanceVersionBindingType:
			identity, err := AuditDigestField(record, "provenance_identity")
			if err != nil {
				return nil, err
			}
			if provenanceIdentities[identity] {
				selected = append(selected, record)
			}
		}
	}
	if err := SortAuditRecordsByCanonicalIdentity(selected, AttachedAuditIdentity); err != nil {
		return nil, err
	}
	return selected, nil
}

func AuditMemberSet(values []uint64) map[uint64]bool {
	result := make(map[uint64]bool, len(values))
	for _, value := range values {
		result[value] = true
	}
	return result
}

func SortedAuditMembers(members map[uint64]bool) []uint64 {
	result := make([]uint64, 0, len(members))
	for id := range members {
		result = append(result, id)
	}
	slices.Sort(result)
	return result
}
