package audithistory

import (
	"context"
	"database/sql"
	"fmt"
	"slices"

	"go.kenn.io/docbank/internal/audit"
	"go.kenn.io/docbank/internal/vaultrecord"
)

func PositiveAuditNodeID(value int64) (uint64, error) {
	if value <= 0 {
		return 0, fmt.Errorf("audit topology contains invalid node ID %d", value)
	}
	return uint64(value), nil
}

func CurrentAuditMemberStates(
	ctx context.Context, tx metadataQuerier, members []uint64,
) ([]audit.Record, error) {
	memberSet := AuditMemberSet(members)
	rows, err := tx.QueryContext(ctx, `SELECT id,revision,current_version_id FROM nodes ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("reading audit member states: %w", err)
	}
	defer func() { _ = rows.Close() }()
	result := make([]audit.Record, 0, len(members))
	for rows.Next() {
		var id, revision int64
		var current sql.NullString
		if err := rows.Scan(&id, &revision, &current); err != nil {
			return nil, fmt.Errorf("scanning audit member state: %w", err)
		}
		nodeID, err := PositiveAuditNodeID(id)
		if err != nil {
			return nil, err
		}
		if !memberSet[nodeID] {
			continue
		}
		if revision <= 0 {
			return nil, fmt.Errorf("audit member %d has invalid revision %d", id, revision)
		}
		currentValue := audit.Absent()
		if current.Valid {
			currentValue, err = audit.UUID(current.String)
			if err != nil {
				return nil, err
			}
		}
		result = append(result, audit.Record{Kind: "member_state", Fields: []audit.Field{
			{Name: vaultrecord.MetadataNodeIDField, Value: audit.Unsigned(nodeID)},
			// The positivity check above makes this conversion lossless.
			{Name: "node_revision", Value: audit.Unsigned(uint64(revision))},
			{Name: "current_version_id", Value: currentValue},
		}})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading audit member states: %w", err)
	}
	if len(result) != len(members) {
		return nil, fmt.Errorf("audit member state cardinality is %d, want %d", len(result), len(members))
	}
	return result, nil
}

func CurrentAuditVersions(
	ctx context.Context, tx metadataQuerier, members []uint64,
) ([]audit.Record, error) {
	memberSet := AuditMemberSet(members)
	rows, err := tx.QueryContext(ctx, `SELECT version_id,node_id,blob_hash,size,mime_type,
		recorded_at,node_revision,introduced_operation_id,transition_kind,source_version_id
		FROM content_versions ORDER BY node_id,version_id`)
	if err != nil {
		return nil, fmt.Errorf("reading audited content versions: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var result []audit.Record
	for rows.Next() {
		var versionID, blobHash, recordedAt, operationID, transition string
		var nodeID, size, revision int64
		var mediaType, source sql.NullString
		if err := rows.Scan(&versionID, &nodeID, &blobHash, &size, &mediaType,
			&recordedAt, &revision, &operationID, &transition, &source); err != nil {
			return nil, fmt.Errorf("scanning audited content version: %w", err)
		}
		auditNodeID, err := PositiveAuditNodeID(nodeID)
		if err != nil {
			return nil, err
		}
		if !memberSet[auditNodeID] {
			continue
		}
		if size < 0 || revision <= 0 {
			return nil, fmt.Errorf("audited content version %s has invalid size or revision", versionID)
		}
		// The range checks above make both conversions lossless.
		auditSize := uint64(size)
		auditRevision := uint64(revision)
		record, err := ContentVersionAuditRecord(versionID, blobHash, recordedAt,
			operationID, transition, auditNodeID, auditSize, auditRevision, mediaType, source)
		if err != nil {
			return nil, err
		}
		result = append(result, record)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading audited content versions: %w", err)
	}
	return result, nil
}

func ContentVersionAuditRecord(
	versionID, blobHash, recordedAt, operationID, transition string,
	nodeID, size, revision uint64, mediaType, source sql.NullString,
) (audit.Record, error) {
	versionValue, err := audit.UUID(versionID)
	if err != nil {
		return audit.Record{}, err
	}
	blobValue, err := audit.DigestHex(blobHash)
	if err != nil {
		return audit.Record{}, err
	}
	recordedValue, err := audit.Timestamp(recordedAt)
	if err != nil {
		return audit.Record{}, err
	}
	operationValue, err := audit.UUID(operationID)
	if err != nil {
		return audit.Record{}, err
	}
	transitionValue, err := audit.Text(transition)
	if err != nil {
		return audit.Record{}, err
	}
	mediaValue := audit.Absent()
	if mediaType.Valid {
		mediaValue, err = audit.Text(mediaType.String)
		if err != nil {
			return audit.Record{}, err
		}
	}
	sourceValue := audit.Absent()
	if source.Valid {
		sourceValue, err = audit.UUID(source.String)
		if err != nil {
			return audit.Record{}, err
		}
	}
	return audit.Record{Kind: "content_version", Fields: []audit.Field{
		{Name: "version_id", Value: versionValue},
		{Name: vaultrecord.MetadataNodeIDField, Value: audit.Unsigned(nodeID)},
		{Name: vaultrecord.ColumnBlobHash, Value: blobValue},
		{Name: vaultrecord.MetadataSizeField, Value: audit.Unsigned(size)},
		{Name: "media_type", Value: mediaValue},
		{Name: AuditRecordedAtField, Value: recordedValue},
		{Name: "node_revision", Value: audit.Unsigned(revision)},
		{Name: "introduced_operation_id", Value: operationValue},
		{Name: "transition_kind", Value: transitionValue},
		{Name: "source_version_id", Value: sourceValue},
	}}, nil
}

func InitialBaselineTopology(
	topology []audit.Record, members []uint64, generationOperationID string,
) ([]audit.Record, []audit.Record, error) {
	byID := make(map[uint64]audit.Record, len(topology))
	parents := make(map[uint64]*uint64, len(topology))
	originParents := make(map[uint64]*uint64)
	for _, record := range topology {
		id, err := AuditUnsignedField(record, vaultrecord.MetadataNodeIDField)
		if err != nil {
			return nil, nil, err
		}
		byID[id] = record
		parent, err := auditOptionalParentIDField(record)
		if err != nil {
			return nil, nil, err
		}
		parents[id] = parent
		originValue, err := AuditField(record, AuditOriginField)
		if err != nil {
			return nil, nil, err
		}
		if originValue.IsAbsent() {
			continue
		}
		origin, ok := originValue.RecordValue()
		if !ok {
			return nil, nil, fmt.Errorf("topology node %d has invalid origin", id)
		}
		if origin.Kind == "known_origin" {
			originParent, err := AuditUnsignedField(origin, "parent_id")
			if err != nil {
				return nil, nil, err
			}
			originParents[id] = &originParent
		}
	}
	closure := AuditMemberSet(members)
	for _, member := range members {
		addAuditAncestors(member, parents, closure)
		if parent := originParents[member]; parent != nil {
			closure[*parent] = true
			addAuditAncestors(*parent, parents, closure)
		}
	}
	ids := SortedAuditMembers(closure)
	nodes := make([]audit.Record, 0, len(ids))
	memberSet := AuditMemberSet(members)
	var witnesses []audit.Record
	generation, err := audit.UUID(generationOperationID)
	if err != nil {
		return nil, nil, err
	}
	for _, id := range ids {
		node, ok := byID[id]
		if !ok {
			return nil, nil, fmt.Errorf("baseline topology dependency node %d is missing", id)
		}
		nodes = append(nodes, node)
		if memberSet[id] {
			continue
		}
		stateDigest, err := audit.Hash(audit.Record{Kind: "witnessed_state", Fields: []audit.Field{
			{Name: "node", Value: audit.Nested(node)},
		}})
		if err != nil {
			return nil, nil, err
		}
		witnesses = append(witnesses, audit.Record{Kind: "witness", Fields: []audit.Field{
			{Name: vaultrecord.MetadataNodeIDField, Value: audit.Unsigned(id)},
			{Name: "generation_operation_id", Value: generation},
			{Name: "state_digest", Value: audit.Digest(stateDigest)},
		}})
	}
	return nodes, witnesses, nil
}

func addAuditAncestors(id uint64, parents map[uint64]*uint64, closure map[uint64]bool) {
	seen := make(map[uint64]bool)
	for parent := parents[id]; parent != nil && !seen[*parent]; parent = parents[*parent] {
		seen[*parent] = true
		closure[*parent] = true
	}
}

func auditOptionalParentIDField(record audit.Record) (*uint64, error) {
	value, err := AuditField(record, AuditParentIDField)
	if err != nil {
		return nil, err
	}
	if value.IsAbsent() {
		return nil, nil //nolint:nilnil // A nil pointer is the canonical absent optional integer.
	}
	result, ok := value.UnsignedValue()
	if !ok {
		return nil, fmt.Errorf(
			"audit field %s.%s is not optional unsigned", record.Kind, AuditParentIDField,
		)
	}
	return &result, nil
}

func equalAuditRecordLists(left, right []audit.Record) bool {
	return len(left) == len(right) && slices.EqualFunc(left, right, AuditRecordEqual)
}
