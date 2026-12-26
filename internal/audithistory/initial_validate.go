package audithistory

import (
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"

	"go.kenn.io/docbank/internal/audit"
	"go.kenn.io/docbank/internal/vaultrecord"
)

type InitialAuditAuthority struct {
	lineageID       string
	Sequence        int64
	genesisDigest   string
	allocationCount int64
	allocationHead  string
}

type InitialAuditScope struct {
	ScopeID      string
	targetNodeID uint64
	operationID  string
	EntryCount   int64
	chainHead    string
}

func ValidateAuditAuthority(
	ctx context.Context, tx metadataQuerier, vaultID string, nodeSequence int64,
) error {
	return ValidateAuditAuthorityForLayout(
		ctx, tx, vaultID, nodeSequence, vaultrecord.CurrentMetadataLayout(),
	)
}

func ValidateAuditAuthorityForLayout(
	ctx context.Context, tx metadataQuerier, vaultID string, nodeSequence int64,
	layout vaultrecord.MetadataSourceLayout,
) error {
	counts, err := AuditAuthorityCounts(ctx, tx)
	if err != nil {
		return err
	}
	if counts[0] == 0 {
		for index, count := range counts {
			if count != 0 {
				return fmt.Errorf("dormant audit authority has %d row(s) in relation %d", count, index)
			}
		}
		return nil
	}
	maxScopes := MaxAuditEvidenceScopes
	if layout.MaxAuditEvidenceScopes > 0 {
		maxScopes = layout.MaxAuditEvidenceScopes
	}
	if counts[1] > int64(maxScopes) {
		return fmt.Errorf(
			"audit authority has %d permanent scopes (maximum %d): %w",
			counts[1], maxScopes, vaultrecord.ErrAuditScopeLimit,
		)
	}
	if counts[0] != 1 || counts[1] < 1 || counts[2] < counts[1] || counts[3] == 0 {
		return fmt.Errorf("audit authority must contain one authority and at least one complete scope: counts=%v", counts)
	}
	authority, err := LoadAuditAuthorityProjection(ctx, tx)
	if err != nil {
		return err
	}
	records, err := LoadInitialAuditRecords(ctx, tx)
	if err != nil {
		return err
	}
	if layout.SchemaVersion >= auditEventSequenceStorageSchemaVersion {
		if err := validateAuditEventSequences(records); err != nil {
			return err
		}
	}
	scopes, err := LoadAuditScopeProjections(ctx, tx)
	if err != nil {
		return err
	}
	scope, err := InitialAuditScopeProjection(scopes, records)
	if err != nil {
		return err
	}
	initial, err := SelectInitialAuditRecords(authority, scope, records)
	if err != nil {
		return err
	}
	if err := validateInitialAuditRecords(
		ctx, tx, vaultID, authority, scope, initial,
	); err != nil {
		return err
	}
	return validateAuditedHistory(
		ctx, tx, vaultID, nodeSequence, authority, scopes, scope, records, initial, layout,
	)
}

func AuditAuthorityCounts(ctx context.Context, tx metadataQuerier) ([5]int64, error) {
	var counts [5]int64
	err := tx.QueryRowContext(ctx, `SELECT
		(SELECT COUNT(*) FROM audit_authority),
		(SELECT COUNT(*) FROM audit_scopes),
		(SELECT COUNT(*) FROM audit_baselines),
		(SELECT COUNT(*) FROM audit_memberships),
		(SELECT COUNT(*) FROM audit_records)`).Scan(
		&counts[0], &counts[1], &counts[2], &counts[3], &counts[4])
	if err != nil {
		return counts, fmt.Errorf("counting audit authority: %w", err)
	}
	return counts, nil
}

func LoadAuditAuthorityProjection(
	ctx context.Context, tx metadataQuerier,
) (InitialAuditAuthority, error) {
	var authority InitialAuditAuthority
	err := tx.QueryRowContext(ctx, `SELECT lineage_id,operation_sequence_high_water,
		allocation_genesis_digest,allocation_entry_count,allocation_head
		FROM audit_authority WHERE singleton=1`).Scan(
		&authority.lineageID, &authority.Sequence, &authority.genesisDigest,
		&authority.allocationCount, &authority.allocationHead)
	if err != nil {
		return authority, fmt.Errorf("reading initial audit authority: %w", err)
	}
	return authority, nil
}

func LoadAuditScopeProjections(
	ctx context.Context, tx metadataQuerier,
) ([]InitialAuditScope, error) {
	rows, err := tx.QueryContext(ctx, `SELECT scope_id,target_node_id,enable_operation_id,
		entry_count,chain_head FROM audit_scopes ORDER BY scope_id`)
	if err != nil {
		return nil, fmt.Errorf("reading audit scopes: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var scopes []InitialAuditScope
	for rows.Next() {
		var scope InitialAuditScope
		if err := rows.Scan(&scope.ScopeID, &scope.targetNodeID, &scope.operationID,
			&scope.EntryCount, &scope.chainHead); err != nil {
			return nil, fmt.Errorf("scanning audit scope: %w", err)
		}
		scopes = append(scopes, scope)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading audit scopes: %w", err)
	}
	return scopes, nil
}

func InitialAuditScopeProjection(
	scopes []InitialAuditScope, records map[string][]StoredAuditRecord,
) (InitialAuditScope, error) {
	var operationID string
	for _, mutation := range records["canonical_mutation"] {
		if mutation.Index.OperationSequence == nil || *mutation.Index.OperationSequence != 1 {
			continue
		}
		var err error
		operationID, err = AuditUUIDField(mutation.Record, AuditOperationIDField)
		if err != nil {
			return InitialAuditScope{}, err
		}
		break
	}
	if operationID == "" {
		return InitialAuditScope{}, errors.New("audit authority lacks its initial mutation")
	}
	var result InitialAuditScope
	for _, scope := range scopes {
		if scope.operationID != operationID {
			continue
		}
		if result.ScopeID != "" {
			return InitialAuditScope{}, errors.New("audit authority repeats its initial scope")
		}
		result = scope
	}
	if result.ScopeID == "" {
		return InitialAuditScope{}, errors.New("audit authority lacks its initial scope projection")
	}
	return result, nil
}

func LoadInitialAuditRecords(
	ctx context.Context, tx metadataQuerier,
) (map[string][]StoredAuditRecord, error) {
	rows, err := tx.QueryContext(ctx, `SELECT digest,kind,operation_id,operation_sequence,
		scope_id,entry_count,event_id,event_ordinal,node_id,record_json FROM audit_records`)
	if err != nil {
		return nil, fmt.Errorf("reading initial audit records: %w", err)
	}
	defer func() { _ = rows.Close() }()
	result := make(map[string][]StoredAuditRecord)
	for rows.Next() {
		var digest, kind, recordJSON string
		var operationID, scopeID, eventID sql.NullString
		var sequence, entryCount, ordinal, nodeID sql.NullInt64
		if err := rows.Scan(&digest, &kind, &operationID, &sequence, &scopeID,
			&entryCount, &eventID, &ordinal, &nodeID, &recordJSON); err != nil {
			return nil, fmt.Errorf("scanning initial audit record: %w", err)
		}
		record, index, canonical, err := ValidateAuditRecord(MetadataAuditRecord{
			Type: vaultrecord.MetadataAuditRecordType, Digest: digest, Record: []byte(recordJSON),
		})
		if err != nil {
			return nil, err
		}
		if kind != record.Kind || recordJSON != string(canonical) ||
			!sameNullString(operationID, index.OperationID) ||
			(kind != AuditEventField && !sameNullInt64(sequence, index.OperationSequence)) ||
			!sameNullString(scopeID, index.ScopeID) ||
			!sameNullInt64(entryCount, index.EntryCount) ||
			!sameNullString(eventID, index.EventID) ||
			!sameNullInt64(ordinal, index.EventOrdinal) ||
			!sameNullInt64(nodeID, index.NodeID) {
			return nil, fmt.Errorf("audit record %s relational index does not match canonical fields", digest)
		}
		if kind == AuditEventField && sequence.Valid {
			index.OperationSequence = &sequence.Int64
		}
		result[kind] = append(result[kind], StoredAuditRecord{
			Digest: digest, Record: record, Index: index,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading initial audit records: %w", err)
	}
	return result, nil
}

func sameNullString(value sql.NullString, expected *string) bool {
	return value.Valid == (expected != nil) && (!value.Valid || value.String == *expected)
}

func sameNullInt64(value sql.NullInt64, expected *int64) bool {
	return value.Valid == (expected != nil) && (!value.Valid || value.Int64 == *expected)
}

func SelectInitialAuditRecords(
	authority InitialAuditAuthority, scope InitialAuditScope,
	records map[string][]StoredAuditRecord,
) (map[string][]StoredAuditRecord, error) {
	for _, kind := range []string{
		"topology_genesis", "attached_metadata_genesis", "allocation_genesis",
	} {
		if len(records[kind]) != 1 {
			return nil, fmt.Errorf("audit authority has %d %s records, want 1", len(records[kind]), kind)
		}
	}
	if authority.Sequence < 1 || authority.allocationCount != authority.Sequence ||
		int64(len(records["canonical_mutation"])) > authority.Sequence ||
		int64(len(records["allocation_entry"])) != authority.allocationCount {
		return nil, errors.New("audit allocation projection does not match its operation records")
	}
	if scope.EntryCount < 1 {
		return nil, errors.New("initial audit scope projection has no chain records")
	}
	result := map[string][]StoredAuditRecord{
		"topology_genesis":          records["topology_genesis"],
		"attached_metadata_genesis": records["attached_metadata_genesis"],
		"allocation_genesis":        records["allocation_genesis"],
	}
	for _, record := range records["enrollment_baseline"] {
		operationID, err := AuditUUIDField(record.Record, AuditOperationIDField)
		if err != nil {
			return nil, err
		}
		if operationID == scope.operationID {
			result["enrollment_baseline"] = append(result["enrollment_baseline"], record)
		}
	}
	if len(result["enrollment_baseline"]) != 1 {
		return nil, fmt.Errorf("audit authority has %d initial enrollment baselines, want 1",
			len(result["enrollment_baseline"]))
	}
	selectors := []struct {
		kind  string
		match func(StoredAuditRecord) bool
	}{
		{"canonical_mutation", func(record StoredAuditRecord) bool {
			return record.Index.OperationSequence != nil && *record.Index.OperationSequence == 1
		}},
		{"allocation_entry", func(record StoredAuditRecord) bool {
			return record.Index.OperationSequence != nil && *record.Index.OperationSequence == 1
		}},
		{"scope_chain_entry", func(record StoredAuditRecord) bool {
			return record.Index.ScopeID != nil && *record.Index.ScopeID == scope.ScopeID &&
				record.Index.EntryCount != nil && *record.Index.EntryCount == 1
		}},
		{AuditEventField, func(record StoredAuditRecord) bool {
			return record.Index.OperationID != nil && *record.Index.OperationID == scope.operationID &&
				record.Index.EventOrdinal != nil && *record.Index.EventOrdinal == 0
		}},
	}
	for _, selector := range selectors {
		for _, record := range records[selector.kind] {
			if selector.match(record) {
				result[selector.kind] = append(result[selector.kind], record)
			}
		}
		if len(result[selector.kind]) != 1 {
			return nil, fmt.Errorf("audit authority has %d initial %s records, want 1",
				len(result[selector.kind]), selector.kind)
		}
	}
	return result, nil
}

func validateInitialAuditRecords(
	ctx context.Context, tx metadataQuerier, vaultID string,
	authority InitialAuditAuthority, scope InitialAuditScope,
	records map[string][]StoredAuditRecord,
) error {
	topology := records["topology_genesis"][0]
	attachments := records["attached_metadata_genesis"][0]
	allocationGenesis := records["allocation_genesis"][0]
	baseline := records["enrollment_baseline"][0]
	event := records[AuditEventField][0]
	mutation := records["canonical_mutation"][0]
	scopeEntry := records["scope_chain_entry"][0]
	allocationEntry := records["allocation_entry"][0]
	if err := ValidateInitialGenesis(vaultID, authority,
		topology, attachments, allocationGenesis); err != nil {
		return err
	}
	if err := validateInitialBaseline(
		ctx, tx, vaultID, scope, baseline, topology, attachments,
	); err != nil {
		return err
	}
	if err := validateInitialMutation(vaultID, scope, baseline, event, mutation); err != nil {
		return err
	}
	if err := validateInitialScopeChain(vaultID, scope, mutation, scopeEntry); err != nil {
		return err
	}
	genesisHighWater, err := AuditUnsignedField(allocationGenesis.Record, "node_id_high_water")
	if err != nil {
		return err
	}
	return validateInitialAllocation(vaultID, genesisHighWater, authority, scope,
		allocationGenesis, mutation, allocationEntry)
}

func ValidateInitialGenesis(
	vaultID string,
	authority InitialAuditAuthority, topology, attachments, allocation StoredAuditRecord,
) error {
	storedTopology, err := AuditRecordListField(topology.Record, "nodes")
	if err != nil {
		return err
	}
	if err := ValidateReplayedAuditTopology(storedTopology); err != nil {
		return fmt.Errorf("validating audit topology genesis: %w", err)
	}
	storedAttachments, err := AuditRecordListField(attachments.Record, "records")
	if err != nil {
		return err
	}
	for _, record := range []audit.Record{topology.Record, attachments.Record, allocation.Record} {
		if err := requireAuditUUID(record, AuditVaultIDField, vaultID); err != nil {
			return err
		}
		if err := requireAuditUUID(record, "lineage_id", authority.lineageID); err != nil {
			return err
		}
	}
	if allocation.Digest != authority.genesisDigest {
		return errors.New("audit allocation genesis pointer does not match its record")
	}
	if err := requireAuditAbsent(allocation.Record, "previous_head"); err != nil {
		return err
	}
	nodeHighWater, err := AuditUnsignedField(allocation.Record, "node_id_high_water")
	if err != nil {
		return fmt.Errorf("reading audit allocation genesis node high-water mark: %w", err)
	}
	if nodeHighWater == 0 {
		return errors.New("audit allocation genesis has an invalid node high-water mark")
	}
	var topologyHighWater uint64
	for _, node := range storedTopology {
		nodeID, err := AuditUnsignedField(node, vaultrecord.MetadataNodeIDField)
		if err != nil {
			return err
		}
		topologyHighWater = max(topologyHighWater, nodeID)
	}
	if nodeHighWater < topologyHighWater {
		return fmt.Errorf(
			"node ID high-water mark %d is below maximum node ID %d",
			nodeHighWater, topologyHighWater,
		)
	}
	if err := requireAuditUnsigned(allocation.Record, "operation_sequence_high_water", 0); err != nil {
		return err
	}
	if err := requireAuditUnsigned(allocation.Record, "topology_count", uint64(len(storedTopology))); err != nil {
		return err
	}
	if err := requireAuditDigest(allocation.Record, "topology_digest", topology.Digest); err != nil {
		return err
	}
	if err := requireAuditUnsigned(allocation.Record, "attached_metadata_count", uint64(len(storedAttachments))); err != nil {
		return err
	}
	return requireAuditDigest(allocation.Record, "attached_metadata_digest", attachments.Digest)
}

func validateInitialBaseline(
	ctx context.Context, tx metadataQuerier, vaultID string, scope InitialAuditScope,
	baseline, topology, attachments StoredAuditRecord,
) error {
	if err := requireAuditUUID(baseline.Record, AuditVaultIDField, vaultID); err != nil {
		return err
	}
	if err := requireAuditUUID(baseline.Record, AuditScopeIDField, scope.ScopeID); err != nil {
		return err
	}
	if err := requireAuditUnsigned(baseline.Record, "target_node_id", scope.targetNodeID); err != nil {
		return err
	}
	if err := requireAuditUUID(baseline.Record, AuditOperationIDField, scope.operationID); err != nil {
		return err
	}
	if err := RequireAuditText(baseline.Record, "cause", "explicit"); err != nil {
		return err
	}
	members, err := auditUnsignedListField(baseline.Record, "members")
	if err != nil {
		return err
	}
	genesisTopology, err := AuditRecordListField(topology.Record, "nodes")
	if err != nil {
		return err
	}
	expectedMembers, err := deriveInitialAuditMembersFromRecords(
		genesisTopology, scope.targetNodeID,
	)
	if err != nil {
		return err
	}
	if !slices.Equal(members, expectedMembers) {
		return errors.New("audit enrollment members do not match the protected closure")
	}
	if err := validateInitialMembershipRows(ctx, tx, scope, baseline.Digest, members); err != nil {
		return err
	}
	storedStates, err := AuditRecordListField(baseline.Record, "member_states")
	if err != nil {
		return err
	}
	storedVersions, err := AuditRecordListField(baseline.Record, "versions")
	if err != nil {
		return err
	}
	if err := validateInitialAuditMemberProjection(
		members, genesisTopology, storedStates, storedVersions,
	); err != nil {
		return err
	}
	allAttachments, err := AuditRecordListField(attachments.Record, "records")
	if err != nil {
		return err
	}
	expectedAttachments, err := AuditRecordsForNodes(allAttachments, AuditMemberSet(members))
	if err != nil {
		return err
	}
	storedAttachments, err := AuditRecordListField(baseline.Record, "attachments")
	if err != nil {
		return err
	}
	if !equalAuditRecordLists(storedAttachments, expectedAttachments) {
		return errors.New("audit enrollment attachments do not match current metadata")
	}
	return validateInitialBaselineTopology(
		baseline.Record, members, scope.operationID, genesisTopology,
	)
}

func validateInitialBaselineTopology(
	baseline audit.Record, members []uint64, operationID string, topology []audit.Record,
) error {
	expectedNodes, expectedWitnesses, err := InitialBaselineTopology(
		topology, members, operationID,
	)
	if err != nil {
		return err
	}
	storedNodes, err := AuditRecordListField(baseline, "nodes")
	if err != nil {
		return err
	}
	if !equalAuditRecordLists(storedNodes, expectedNodes) {
		return errors.New("audit enrollment topology does not match current dependencies")
	}
	storedWitnesses, err := AuditRecordListField(baseline, "witnesses")
	if err != nil {
		return err
	}
	if !equalAuditRecordLists(storedWitnesses, expectedWitnesses) {
		return errors.New("audit enrollment witnesses do not match topology dependencies")
	}
	return nil
}

func validateInitialMembershipRows(
	ctx context.Context, tx metadataQuerier, scope InitialAuditScope,
	baselineDigest string, members []uint64,
) error {
	var relationScope, relationOperation string
	var targetID uint64
	err := tx.QueryRowContext(ctx, `SELECT scope_id,target_node_id,operation_id
		FROM audit_baselines WHERE digest=$1`, baselineDigest).Scan(
		&relationScope, &targetID, &relationOperation)
	if err != nil {
		return fmt.Errorf("reading audit baseline relation: %w", err)
	}
	if relationScope != scope.ScopeID || targetID != scope.targetNodeID ||
		relationOperation != scope.operationID {
		return errors.New("audit baseline relation does not match its scope and operation")
	}
	rows, err := tx.QueryContext(ctx, `SELECT node_id,baseline_digest FROM audit_memberships
		WHERE scope_id=$1 AND baseline_digest=$2 ORDER BY node_id`, scope.ScopeID, baselineDigest)
	if err != nil {
		return fmt.Errorf("reading audit membership projection: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var projected []uint64
	for rows.Next() {
		var nodeID uint64
		var digest string
		if err := rows.Scan(&nodeID, &digest); err != nil {
			return fmt.Errorf("scanning audit membership projection: %w", err)
		}
		if digest != baselineDigest {
			return errors.New("audit membership points to the wrong baseline")
		}
		projected = append(projected, nodeID)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("reading audit membership projection: %w", err)
	}
	if !slices.Equal(projected, members) {
		return errors.New("audit membership projection does not match the baseline")
	}
	return nil
}

func validateInitialMutation(
	vaultID string, scope InitialAuditScope, baseline, eventWrapper,
	mutation StoredAuditRecord,
) error {
	return validateAuditEnrollmentMutation(
		vaultID, scope, baseline, eventWrapper, mutation, 1,
	)
}

func validateAuditEnrollmentMutation(
	vaultID string, scope InitialAuditScope, baseline, eventWrapper,
	mutation StoredAuditRecord, operationSequence uint64,
) error {
	event, err := AuditNestedField(eventWrapper.Record, AuditEventField)
	if err != nil {
		return err
	}
	if err := validateInitialEvent(scope, baseline, event); err != nil {
		return err
	}
	if err := requireAuditUUID(mutation.Record, AuditVaultIDField, vaultID); err != nil {
		return err
	}
	if err := requireAuditUnsigned(mutation.Record, "operation_sequence", operationSequence); err != nil {
		return err
	}
	if err := requireAuditUUID(mutation.Record, AuditOperationIDField, scope.operationID); err != nil {
		return err
	}
	if err := requireAuditAbsent(mutation.Record, "grouping_id"); err != nil {
		return err
	}
	events, err := AuditRecordListField(mutation.Record, "events")
	if err != nil {
		return err
	}
	if len(events) != 1 || !AuditRecordEqual(events[0], event) {
		return errors.New("initial audit mutation does not bind its enrollment event")
	}
	changes, err := AuditRecordListField(mutation.Record, "member_state_changes")
	if err != nil {
		return err
	}
	if len(changes) != 0 {
		return errors.New("initial audit enrollment must not contain member-state changes")
	}
	bindings, err := AuditRecordListField(mutation.Record, "baselines")
	if err != nil {
		return err
	}
	if len(bindings) != 1 {
		return errors.New("initial audit mutation must bind one enrollment baseline")
	}
	if err := validateInitialBaselineBinding(bindings[0], scope, baseline.Digest); err != nil {
		return err
	}
	if err := requireNoChangeMutationFields(mutation.Record); err != nil {
		return err
	}
	return requireMatchingEventEnvelope(mutation.Record, event)
}

func validateInitialEvent(scope InitialAuditScope, baseline StoredAuditRecord, event audit.Record) error {
	identityOperation, err := audit.UUID(scope.operationID)
	if err != nil {
		return err
	}
	identityDigest, err := audit.Hash(audit.Record{Kind: "event_identity", Fields: []audit.Field{
		{Name: AuditOperationIDField, Value: identityOperation},
		{Name: AuditEventOrdinalField, Value: audit.Unsigned(0)},
	}})
	if err != nil {
		return err
	}
	checks := []func() error{
		func() error { return requireAuditDigest(event, "event_id", hex.EncodeToString(identityDigest[:])) },
		func() error { return requireAuditUUID(event, AuditOperationIDField, scope.operationID) },
		func() error { return requireAuditUnsigned(event, vaultrecord.MetadataNodeIDField, scope.targetNodeID) },
		func() error { return RequireAuditText(event, "event_kind", "audit_enroll") },
		func() error { return requireAuditUUID(event, AuditScopeIDField, scope.ScopeID) },
		func() error { return requireAuditUnsigned(event, "target_node_id", scope.targetNodeID) },
		func() error { return requireAuditUnsigned(event, AuditEventOrdinalField, 0) },
		func() error { return requireAuditDigest(event, "baseline_digest", baseline.Digest) },
	}
	for _, check := range checks {
		if err := check(); err != nil {
			return err
		}
	}
	states, err := AuditRecordListField(baseline.Record, "member_states")
	if err != nil {
		return err
	}
	if err := validateInitialEventState(event, scope.targetNodeID, states); err != nil {
		return err
	}
	return requireAuditAbsentFields(event, "attachment_kind", "attachment_identity",
		"source_version_id", "pre", "post", AuditTopologyDeltaField)
}

func validateInitialEventState(event audit.Record, targetNodeID uint64, states []audit.Record) error {
	for _, state := range states {
		nodeID, err := AuditUnsignedField(state, vaultrecord.MetadataNodeIDField)
		if err != nil {
			return err
		}
		if nodeID != targetNodeID {
			continue
		}
		revision, err := AuditUnsignedField(state, "node_revision")
		if err != nil {
			return err
		}
		if err := requireAuditUnsigned(event, "prior_node_revision", revision); err != nil {
			return err
		}
		if err := requireAuditUnsigned(event, "resulting_node_revision", revision); err != nil {
			return err
		}
		current, err := AuditOptionalUUIDField(state, "current_version_id")
		if err != nil {
			return err
		}
		if err := requireAuditOptionalUUID(event, "prior_current_version_id", current); err != nil {
			return err
		}
		return requireAuditOptionalUUID(event, "resulting_current_version_id", current)
	}
	return errors.New("initial audit event target has no baseline member state")
}

func validateInitialBaselineBinding(record audit.Record, scope InitialAuditScope, digest string) error {
	if err := requireAuditUUID(record, AuditScopeIDField, scope.ScopeID); err != nil {
		return err
	}
	if err := requireAuditUnsigned(record, "target_node_id", scope.targetNodeID); err != nil {
		return err
	}
	return requireAuditDigest(record, "baseline_digest", digest)
}

func requireNoChangeMutationFields(record audit.Record) error {
	if err := requireAuditAbsentFields(record, AuditTopologyDeltaField, "path_effect_digest",
		"witness_change_digest", "attached_metadata_change_digest"); err != nil {
		return err
	}
	for _, field := range []string{
		"path_effect_count", AuditWitnessChangeCountField, AuditAttachedMetadataChangeCountField,
	} {
		if err := requireAuditUnsigned(record, field, 0); err != nil {
			return err
		}
	}
	return nil
}

func requireMatchingEventEnvelope(mutation, event audit.Record) error {
	for _, field := range []string{AuditRecordedAtField, AuditOriginField, "agent_label"} {
		left, err := AuditField(mutation, field)
		if err != nil {
			return err
		}
		right, err := AuditField(event, field)
		if err != nil {
			return err
		}
		if !equalAuditEnvelopeValue(left, right) {
			return fmt.Errorf("initial audit mutation and event disagree on %s", field)
		}
	}
	return nil
}

func validateInitialScopeChain(
	vaultID string, scope InitialAuditScope, mutation, entry StoredAuditRecord,
) error {
	if err := requireAuditUUID(entry.Record, AuditVaultIDField, vaultID); err != nil {
		return err
	}
	if err := requireAuditUUID(entry.Record, AuditScopeIDField, scope.ScopeID); err != nil {
		return err
	}
	if err := requireAuditUnsigned(entry.Record, "entry_count", 1); err != nil {
		return err
	}
	if err := requireAuditAbsent(entry.Record, "previous_head"); err != nil {
		return err
	}
	return requireAuditDigest(entry.Record, "mutation_hash", mutation.Digest)
}

func validateInitialAllocation(
	vaultID string, nodeHighWater uint64, authority InitialAuditAuthority,
	scope InitialAuditScope, genesis, mutation, entry StoredAuditRecord,
) error {
	if err := requireAuditUUID(entry.Record, AuditVaultIDField, vaultID); err != nil {
		return err
	}
	if err := requireAuditUUID(entry.Record, "lineage_id", authority.lineageID); err != nil {
		return err
	}
	if err := requireAuditDigest(entry.Record, "previous_head", genesis.Digest); err != nil {
		return err
	}
	if err := requireAuditUnsigned(entry.Record, "operation_sequence", 1); err != nil {
		return err
	}
	if err := requireAuditUUID(entry.Record, AuditOperationIDField, scope.operationID); err != nil {
		return err
	}
	allocated, err := auditUnsignedListField(entry.Record, "allocated_node_ids")
	if err != nil {
		return err
	}
	if len(allocated) != 0 {
		return errors.New("initial audit enrollment must not allocate node IDs")
	}
	for field, want := range map[string]uint64{
		"node_id_high_water":                  nodeHighWater,
		"operation_sequence_high_water":       1,
		AuditWitnessChangeCountField:          0,
		AuditAttachedMetadataChangeCountField: 0,
	} {
		if err := requireAuditUnsigned(entry.Record, field, want); err != nil {
			return err
		}
	}
	if err := requireAuditBool(entry.Record, "has_audited_mutation", true); err != nil {
		return err
	}
	if err := requireAuditDigest(entry.Record, "mutation_hash", mutation.Digest); err != nil {
		return err
	}
	for _, field := range []string{
		"has_topology_change", "has_witness_change", "has_attached_metadata_change",
	} {
		if err := requireAuditBool(entry.Record, field, false); err != nil {
			return err
		}
	}
	return requireAuditAbsentFields(entry.Record, AuditTopologyDeltaField, "witness_change_digest",
		"attached_metadata_change_digest")
}

func AuditRecordListField(record audit.Record, name string) ([]audit.Record, error) {
	values, err := auditListField(record, name)
	if err != nil {
		return nil, err
	}
	return auditRecordList(values)
}

func auditUnsignedListField(record audit.Record, name string) ([]uint64, error) {
	values, err := auditListField(record, name)
	if err != nil {
		return nil, err
	}
	return auditUnsignedList(values)
}

func requireAuditUUID(record audit.Record, name, want string) error {
	got, err := AuditUUIDField(record, name)
	if err != nil {
		return err
	}
	if got != want {
		return fmt.Errorf("audit field %s.%s is %q, want %q", record.Kind, name, got, want)
	}
	return nil
}

func requireAuditDigest(record audit.Record, name, want string) error {
	got, err := AuditDigestField(record, name)
	if err != nil {
		return err
	}
	if got != want {
		return fmt.Errorf("audit field %s.%s does not match", record.Kind, name)
	}
	return nil
}

func requireAuditUnsigned(record audit.Record, name string, want uint64) error {
	got, err := AuditUnsignedField(record, name)
	if err != nil {
		return err
	}
	if got != want {
		return fmt.Errorf("audit field %s.%s is %d, want %d", record.Kind, name, got, want)
	}
	return nil
}

func RequireAuditText(record audit.Record, name, want string) error {
	got, err := AuditTextField(record, name)
	if err != nil {
		return err
	}
	if got != want {
		return fmt.Errorf("audit field %s.%s is %q, want %q", record.Kind, name, got, want)
	}
	return nil
}

func requireAuditBool(record audit.Record, name string, want bool) error {
	got, err := auditBoolField(record, name)
	if err != nil {
		return err
	}
	if got != want {
		return fmt.Errorf("audit field %s.%s has the wrong boolean value", record.Kind, name)
	}
	return nil
}

func requireAuditOptionalUUID(record audit.Record, name string, want *string) error {
	got, err := AuditOptionalUUIDField(record, name)
	if err != nil {
		return err
	}
	if (got == nil) != (want == nil) || (got != nil && *got != *want) {
		return fmt.Errorf("audit field %s.%s does not match", record.Kind, name)
	}
	return nil
}

func requireAuditAbsent(record audit.Record, name string) error {
	value, err := AuditField(record, name)
	if err != nil {
		return err
	}
	if !value.IsAbsent() {
		return fmt.Errorf("audit field %s.%s must be absent", record.Kind, name)
	}
	return nil
}

func requireAuditAbsentFields(record audit.Record, fields ...string) error {
	for _, field := range fields {
		if err := requireAuditAbsent(record, field); err != nil {
			return err
		}
	}
	return nil
}

// equalAuditEnvelopeValue compares the optional text and timestamp field types
// shared by canonical mutations and their events.
func equalAuditEnvelopeValue(left, right audit.Value) bool {
	if left.IsAbsent() || right.IsAbsent() {
		return left.IsAbsent() && right.IsAbsent()
	}
	if leftText, ok := left.TextValue(); ok {
		rightText, rightOK := right.TextValue()
		return rightOK && leftText == rightText
	}
	if leftTime, ok := left.TimestampValue(); ok {
		rightTime, rightOK := right.TimestampValue()
		return rightOK && leftTime == rightTime
	}
	return false
}

func validateAuditEventSequences(records map[string][]StoredAuditRecord) error {
	sequences := make(map[string]int64)
	for _, mutation := range records["canonical_mutation"] {
		sequences[*mutation.Index.OperationID] = *mutation.Index.OperationSequence
	}
	for _, event := range records[AuditEventField] {
		sequence, ok := sequences[*event.Index.OperationID]
		if !ok || event.Index.OperationSequence == nil || *event.Index.OperationSequence != sequence {
			return fmt.Errorf("audit event %s sequence number does not match its operation record", event.Digest)
		}
	}
	return nil
}
