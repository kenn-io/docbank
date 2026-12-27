package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"go.kenn.io/docbank/internal/audit"
	"go.kenn.io/docbank/internal/audithistory"
	"go.kenn.io/docbank/internal/vaultrecord"
)

type auditedCreationBaseline struct {
	scope    auditScopeState
	record   audit.Record
	digest   audithistory.AuditRecordHash
	binding  audit.Record
	nodeID   uint64
	scopeID  audit.Value
	version  *audit.Record
	topology audit.Record
}

func (s *Store) persistAuditedNodeCreation(
	ctx context.Context, tx *sql.Tx,
	authority auditAuthorityState, scopes []auditScopeState,
	priorParent, resultingParent, created Node, version ContentVersion,
	operationID, recordedAt string, metadata *auditedCreationMetadata,
) error {
	if len(scopes) != 1 {
		return unsupportedAuditedNodeMutation(priorParent.ID)
	}
	operationSequence, err := nextAuditInteger("operation sequence", authority.sequence)
	if err != nil {
		return err
	}
	values, err := makeAuditedMutationValues(
		s.vaultID, authority.lineageID, operationID, recordedAt,
	)
	if err != nil {
		return err
	}
	priorParentTopology, err := auditTopologyForLiveNode(priorParent)
	if err != nil {
		return err
	}
	resultingParentTopology, err := auditTopologyForLiveNode(resultingParent)
	if err != nil {
		return err
	}
	createdTopology, err := auditTopologyForLiveNode(created)
	if err != nil {
		return err
	}
	topologyDelta, err := makeAuditedCreationTopologyDelta(
		values.operationID, priorParentTopology, resultingParentTopology, createdTopology,
	)
	if err != nil {
		return err
	}
	topologyDigest, err := audithistory.HashAuditRecord(topologyDelta)
	if err != nil {
		return err
	}
	baseline, err := buildAuditedCreationBaseline(
		ctx, tx, values, scopes[0], created, version, createdTopology, metadata,
	)
	if err != nil {
		return err
	}
	events, err := makeAuditedCreationEvents(
		values, baseline, created, topologyDigest, metadata,
	)
	if err != nil {
		return err
	}
	parentChange, err := makeAuditMemberStateChange(priorParent, resultingParent)
	if err != nil {
		return err
	}
	auditOperationSequence, err := audithistory.PositiveAuditInteger("operation sequence", operationSequence)
	if err != nil {
		return err
	}
	mutation := makeAuditedCreationMutation(
		values, auditOperationSequence, events, parentChange, baseline, topologyDigest, metadata,
	)
	mutationDigest, err := audithistory.HashAuditRecord(mutation)
	if err != nil {
		return err
	}
	if err := s.persistAuditedCreationRecords(
		ctx, tx, baseline, topologyDelta, mutation, metadata,
	); err != nil {
		return err
	}
	if err := advanceAuditedCreationScope(
		ctx, tx, values, baseline, mutationDigest,
	); err != nil {
		return err
	}
	nodeSequence, err := s.auditNodeSequence(ctx, tx)
	if err != nil {
		return err
	}
	allocation, err := makeAuditedCreationAllocationEntry(
		values, operationSequence, nodeSequence, created.ID,
		authority.allocationHead, mutationDigest.Value, topologyDigest.Value, metadata,
	)
	if err != nil {
		return err
	}
	allocationHead, err := audithistory.HashAuditRecord(allocation)
	if err != nil {
		return err
	}
	if err := insertAuditRecord(ctx, tx, allocation); err != nil {
		return err
	}
	allocationCount, err := nextAuditInteger("allocation entry count", authority.allocationCount)
	if err != nil {
		return err
	}
	return updateAuditAuthorityHead(ctx, tx, operationSequence, allocationCount, allocationHead.Text)
}

func auditTopologyForLiveNode(node Node) (audit.Record, error) {
	if node.ID <= 0 || node.TrashedAt != nil {
		return audit.Record{}, fmt.Errorf("node %d is not live audit topology", node.ID)
	}
	row := audithistory.AuditTopologyRow{
		ID: node.ID, Name: node.Name, Kind: node.Kind,
		CreatedAt: node.CreatedAt, ModifiedAt: node.ModifiedAt,
	}
	if node.ParentID != nil {
		row.ParentID = sql.NullInt64{Int64: *node.ParentID, Valid: true}
	}
	return audithistory.TopologyRecord(row)
}

func makeAuditedCreationTopologyDelta(
	operationID audit.Value, priorParent, resultingParent, created audit.Record,
) (audit.Record, error) {
	parentID, err := audithistory.AuditUnsignedField(priorParent, vaultrecord.MetadataNodeIDField)
	if err != nil {
		return audit.Record{}, err
	}
	createdID, err := audithistory.AuditUnsignedField(created, vaultrecord.MetadataNodeIDField)
	if err != nil {
		return audit.Record{}, err
	}
	changes := []audit.Record{
		{Kind: "topology_change", Fields: []audit.Field{
			{Name: vaultrecord.MetadataNodeIDField, Value: audit.Unsigned(parentID)},
			{Name: "pre", Value: audit.Nested(priorParent)},
			{Name: "post", Value: audit.Nested(resultingParent)},
		}},
		{Kind: "topology_change", Fields: []audit.Field{
			{Name: vaultrecord.MetadataNodeIDField, Value: audit.Unsigned(createdID)},
			{Name: "pre", Value: audit.Absent()},
			{Name: "post", Value: audit.Nested(created)},
		}},
	}
	if err := audithistory.SortAuditTopologyRecords(changes); err != nil {
		return audit.Record{}, err
	}
	return audit.Record{Kind: audithistory.AuditTopologyDeltaField, Fields: []audit.Field{
		{Name: audithistory.AuditOperationIDField, Value: operationID},
		{Name: "changes", Value: audit.List(auditNestedValues(changes)...)},
	}}, nil
}

func buildAuditedCreationBaseline(
	ctx context.Context,
	tx *sql.Tx, values auditedMutationValues,
	scope auditScopeState, created Node, version ContentVersion,
	createdTopology audit.Record, metadata *auditedCreationMetadata,
) (auditedCreationBaseline, error) {
	nodeID, err := audithistory.PositiveAuditNodeID(created.ID)
	if err != nil {
		return auditedCreationBaseline{}, err
	}
	state, err := auditMemberStateForNode(created)
	if err != nil {
		return auditedCreationBaseline{}, err
	}
	var versions []audit.Record
	var versionRecord *audit.Record
	if !created.IsDir() {
		record, err := auditRecordForContentVersion(version)
		if err != nil {
			return auditedCreationBaseline{}, err
		}
		versions = []audit.Record{record}
		versionRecord = &versions[0]
	}
	nodes, witnesses, err := auditCreationBaselineTopology(ctx, tx, created.ID, values.operationID)
	if err != nil {
		return auditedCreationBaseline{}, err
	}
	scopeID, err := audit.UUID(scope.scopeID)
	if err != nil {
		return auditedCreationBaseline{}, err
	}
	cause, err := audit.Text("node_create")
	if err != nil {
		return auditedCreationBaseline{}, err
	}
	eventKind, err := audit.Text("audit_inherit")
	if err != nil {
		return auditedCreationBaseline{}, err
	}
	initialValues := initialAuditValues{
		vaultID: values.vaultID, scopeID: scopeID, operationID: values.operationID,
		recordedAt: values.recordedAt, origin: values.origin, agentLabel: audit.Absent(),
		cause: cause, eventKind: eventKind,
	}
	record := makeInitialAuditBaseline(
		initialValues, nodeID, []uint64{nodeID}, []audit.Record{state},
		versions, auditedCreationBaselineAttachments(metadata), nodes, witnesses,
	)
	digest, err := audithistory.HashAuditRecord(record)
	if err != nil {
		return auditedCreationBaseline{}, err
	}
	binding := audit.Record{Kind: "baseline_binding", Fields: []audit.Field{
		{Name: audithistory.AuditScopeIDField, Value: scopeID},
		{Name: "target_node_id", Value: audit.Unsigned(nodeID)},
		{Name: "baseline_digest", Value: digest.Value},
	}}
	return auditedCreationBaseline{
		scope: scope, record: record, digest: digest, binding: binding,
		nodeID: nodeID, scopeID: scopeID,
		version: versionRecord, topology: createdTopology,
	}, nil
}

func auditMemberStateForNode(node Node) (audit.Record, error) {
	nodeID, err := audithistory.PositiveAuditNodeID(node.ID)
	if err != nil {
		return audit.Record{}, err
	}
	revision, err := audithistory.PositiveAuditRevision(node.Revision)
	if err != nil {
		return audit.Record{}, err
	}
	current, err := auditNodeCurrentVersion(node)
	if err != nil {
		return audit.Record{}, err
	}
	return audit.Record{Kind: "member_state", Fields: []audit.Field{
		{Name: vaultrecord.MetadataNodeIDField, Value: audit.Unsigned(nodeID)},
		{Name: "node_revision", Value: audit.Unsigned(revision)},
		{Name: "current_version_id", Value: current},
	}}, nil
}

func auditCreationBaselineTopology(
	ctx context.Context,
	tx *sql.Tx, nodeID int64, operationID audit.Value,
) ([]audit.Record, []audit.Record, error) {
	var nodes []audit.Record
	current := nodeID
	for {
		node, err := nodeByIDTx(ctx, tx, current)
		if err != nil {
			return nil, nil, err
		}
		record, err := auditTopologyForLiveNode(node)
		if err != nil {
			return nil, nil, err
		}
		nodes = append(nodes, record)
		if node.ParentID == nil {
			break
		}
		current = *node.ParentID
	}
	if err := audithistory.SortAuditTopologyRecords(nodes); err != nil {
		return nil, nil, err
	}
	witnesses := make([]audit.Record, 0, len(nodes)-1)
	createdID, err := audithistory.PositiveAuditNodeID(nodeID)
	if err != nil {
		return nil, nil, err
	}
	for _, node := range nodes {
		id, err := audithistory.AuditUnsignedField(node, vaultrecord.MetadataNodeIDField)
		if err != nil {
			return nil, nil, err
		}
		if id == createdID {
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
			{Name: "generation_operation_id", Value: operationID},
			{Name: "state_digest", Value: audit.Digest(stateDigest)},
		}})
	}
	return nodes, witnesses, nil
}

func makeAuditedCreationEvents(
	values auditedMutationValues, baseline auditedCreationBaseline,
	created Node, topologyDigest audithistory.AuditRecordHash, metadata *auditedCreationMetadata,
) ([]audit.Record, error) {
	eventCount := 2
	if !created.IsDir() {
		eventCount++
	}
	if metadata != nil {
		eventCount++
	}
	events := make([]audit.Record, 0, eventCount)
	for _, kind := range []string{"audit_inherit", "content_create", "node_create", "provenance_add"} {
		if kind == "content_create" && created.IsDir() {
			continue
		}
		if kind == "provenance_add" && metadata == nil {
			continue
		}
		event, err := makeAuditedCreationEvent(
			values, baseline, kind, uint64(len(events)), created, topologyDigest, metadata,
		)
		if err != nil {
			return nil, err
		}
		events = append(events, event)
	}
	return events, nil
}

func makeAuditedCreationEvent(
	values auditedMutationValues, baseline auditedCreationBaseline, kind string,
	ordinal uint64, created Node, topologyDigest audithistory.AuditRecordHash,
	metadata *auditedCreationMetadata,
) (audit.Record, error) {
	identity, err := audithistory.HashAuditRecord(audit.Record{Kind: "event_identity", Fields: []audit.Field{
		{Name: audithistory.AuditOperationIDField, Value: values.operationID},
		{Name: audithistory.AuditEventOrdinalField, Value: audit.Unsigned(ordinal)},
	}})
	if err != nil {
		return audit.Record{}, err
	}
	kindValue, err := audit.Text(kind)
	if err != nil {
		return audit.Record{}, err
	}
	current, err := auditNodeCurrentVersion(created)
	if err != nil {
		return audit.Record{}, err
	}
	target, pre, post := audit.Absent(), audit.Absent(), audit.Absent()
	topology, baselineDigest := audit.Absent(), audit.Absent()
	attachmentKind, attachmentIdentity := audit.Absent(), audit.Absent()
	switch kind {
	case "audit_inherit":
		target, baselineDigest = audit.Unsigned(baseline.nodeID), baseline.digest.Value
	case "content_create":
		if baseline.version == nil {
			return audit.Record{}, errors.New("content-create audit event lacks a version")
		}
		post = audit.Nested(*baseline.version)
	case "node_create":
		post, topology = audit.Nested(baseline.topology), topologyDigest.Value
	case "provenance_add":
		if metadata == nil {
			return audit.Record{}, errors.New("provenance-add event lacks attached metadata")
		}
		attachmentKind, err = audit.Text(metadata.provenance.Kind)
		if err != nil {
			return audit.Record{}, err
		}
		identity, identityErr := audithistory.AttachedAuditIdentity(metadata.provenance)
		if identityErr != nil {
			return audit.Record{}, identityErr
		}
		attachmentIdentity, post = audit.Nested(identity), audit.Nested(metadata.provenance)
	default:
		return audit.Record{}, fmt.Errorf("unsupported creation event kind %q", kind)
	}
	return audit.Record{Kind: "audit_event", Fields: []audit.Field{
		{Name: "event_id", Value: identity.Value},
		{Name: audithistory.AuditOperationIDField, Value: values.operationID},
		{Name: vaultrecord.MetadataNodeIDField, Value: audit.Unsigned(baseline.nodeID)},
		{Name: "event_kind", Value: kindValue},
		{Name: audithistory.AuditScopeIDField, Value: baseline.scopeID},
		{Name: "target_node_id", Value: target},
		{Name: "attachment_kind", Value: attachmentKind},
		{Name: "attachment_identity", Value: attachmentIdentity},
		{Name: "source_version_id", Value: audit.Absent()},
		{Name: audithistory.AuditEventOrdinalField, Value: audit.Unsigned(ordinal)},
		{Name: audithistory.AuditRecordedAtField, Value: values.recordedAt},
		{Name: "prior_node_revision", Value: audit.Unsigned(0)},
		{Name: "resulting_node_revision", Value: audit.Unsigned(1)},
		{Name: "prior_current_version_id", Value: audit.Absent()},
		{Name: "resulting_current_version_id", Value: current},
		{Name: audithistory.AuditOriginField, Value: values.origin},
		{Name: "agent_label", Value: audit.Absent()},
		{Name: "pre", Value: pre},
		{Name: "post", Value: post},
		{Name: audithistory.AuditTopologyDeltaField, Value: topology},
		{Name: "baseline_digest", Value: baselineDigest},
	}}, nil
}

func makeAuditedCreationMutation(
	values auditedMutationValues, sequence uint64, events []audit.Record,
	parentChange audit.Record, baseline auditedCreationBaseline,
	topologyDigest audithistory.AuditRecordHash, metadata *auditedCreationMetadata,
) audit.Record {
	groupingID, attachedDigest := audit.Absent(), audit.Absent()
	var attachedCount uint64
	if metadata != nil {
		groupingID = metadata.groupingID
		attachedCount = uint64(len(metadata.changes))
		attachedDigest = metadata.deltaDigest.Value
	}
	return audit.Record{Kind: "canonical_mutation", Fields: []audit.Field{
		{Name: audithistory.AuditVaultIDField, Value: values.vaultID},
		{Name: "operation_sequence", Value: audit.Unsigned(sequence)},
		{Name: audithistory.AuditOperationIDField, Value: values.operationID},
		{Name: "grouping_id", Value: groupingID},
		{Name: audithistory.AuditRecordedAtField, Value: values.recordedAt},
		{Name: audithistory.AuditOriginField, Value: values.origin},
		{Name: "agent_label", Value: audit.Absent()},
		{Name: "events", Value: audit.List(auditNestedValues(events)...)},
		{Name: "member_state_changes", Value: audit.List(audit.Nested(parentChange))},
		{Name: "baselines", Value: audit.List(audit.Nested(baseline.binding))},
		{Name: audithistory.AuditTopologyDeltaField, Value: topologyDigest.Value},
		{Name: "path_effect_count", Value: audit.Unsigned(0)},
		{Name: "path_effect_digest", Value: audit.Absent()},
		{Name: audithistory.AuditWitnessChangeCountField, Value: audit.Unsigned(0)},
		{Name: "witness_change_digest", Value: audit.Absent()},
		{Name: audithistory.AuditAttachedMetadataChangeCountField, Value: audit.Unsigned(attachedCount)},
		{Name: "attached_metadata_change_digest", Value: attachedDigest},
	}}
}

func (s *Store) persistAuditedCreationRecords(
	ctx context.Context, tx *sql.Tx, baseline auditedCreationBaseline,
	topologyDelta audit.Record, mutation audit.Record,
	metadata *auditedCreationMetadata,
) error {
	operationID, err := audithistory.AuditUUIDField(mutation, audithistory.AuditOperationIDField)
	if err != nil {
		return err
	}
	if err := insertAuditRecord(ctx, tx, baseline.record); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO audit_baselines(
		digest,scope_id,target_node_id,operation_id) VALUES($1,$2,$3,$4)`,
		baseline.digest.Text, baseline.scope.scopeID, baseline.nodeID,
		operationID); err != nil {
		return fmt.Errorf("creating inherited audit baseline: %w", err)
	}
	if err := s.insertAuditMembershipTx(ctx, tx, baseline.scope.scopeID, baseline.nodeID, baseline.digest.Text); err != nil {
		return fmt.Errorf("creating inherited audit membership for node %d: %w", baseline.nodeID, err)
	}
	if err := insertAuditRecord(ctx, tx, topologyDelta); err != nil {
		return err
	}
	if metadata != nil {
		if err := insertAuditRecord(ctx, tx, metadata.delta); err != nil {
			return err
		}
	}
	return insertAuditRecord(ctx, tx, mutation)
}

func advanceAuditedCreationScope(
	ctx context.Context, tx *sql.Tx, values auditedMutationValues,
	baseline auditedCreationBaseline, mutationDigest audithistory.AuditRecordHash,
) error {
	entryCount, err := nextAuditInteger("scope entry count", baseline.scope.entryCount)
	if err != nil {
		return err
	}
	entry, err := makeAuditScopeChainEntry(
		values, baseline.scope.scopeID, entryCount,
		baseline.scope.chainHead, mutationDigest.Value,
	)
	if err != nil {
		return err
	}
	head, err := audithistory.HashAuditRecord(entry)
	if err != nil {
		return err
	}
	if err := insertAuditRecord(ctx, tx, entry); err != nil {
		return err
	}
	return updateAuditScopeHead(ctx, tx, baseline.scope.scopeID, entryCount, head.Text)
}

func makeAuditedCreationAllocationEntry(
	values auditedMutationValues, sequence, nodeSequence, allocatedNodeID int64,
	previousHead string, mutationHash, topologyDigest audit.Value,
	metadata *auditedCreationMetadata,
) (audit.Record, error) {
	auditSequence, err := audithistory.PositiveAuditInteger("operation sequence", sequence)
	if err != nil {
		return audit.Record{}, err
	}
	auditNodeSequence, err := audithistory.PositiveAuditInteger("node ID high-water mark", nodeSequence)
	if err != nil {
		return audit.Record{}, err
	}
	auditAllocatedID, err := audithistory.PositiveAuditInteger("allocated node ID", allocatedNodeID)
	if err != nil {
		return audit.Record{}, err
	}
	previousValue, err := audit.DigestHex(previousHead)
	if err != nil {
		return audit.Record{}, err
	}
	attachedDigest := audit.Absent()
	var attachedCount uint64
	if metadata != nil {
		attachedDigest = metadata.deltaDigest.Value
		attachedCount = uint64(len(metadata.changes))
	}
	return audit.Record{Kind: "allocation_entry", Fields: []audit.Field{
		{Name: audithistory.AuditVaultIDField, Value: values.vaultID},
		{Name: "lineage_id", Value: values.lineageID},
		{Name: "previous_head", Value: previousValue},
		{Name: "operation_sequence", Value: audit.Unsigned(auditSequence)},
		{Name: audithistory.AuditOperationIDField, Value: values.operationID},
		{Name: "allocated_node_ids", Value: audit.List(audit.Unsigned(auditAllocatedID))},
		{Name: "node_id_high_water", Value: audit.Unsigned(auditNodeSequence)},
		{Name: "operation_sequence_high_water", Value: audit.Unsigned(auditSequence)},
		{Name: "has_audited_mutation", Value: audit.Bool(true)},
		{Name: "mutation_hash", Value: mutationHash},
		{Name: "has_topology_change", Value: audit.Bool(true)},
		{Name: audithistory.AuditTopologyDeltaField, Value: topologyDigest},
		{Name: "has_witness_change", Value: audit.Bool(false)},
		{Name: audithistory.AuditWitnessChangeCountField, Value: audit.Unsigned(0)},
		{Name: "witness_change_digest", Value: audit.Absent()},
		{Name: "has_attached_metadata_change", Value: audit.Bool(metadata != nil)},
		{Name: audithistory.AuditAttachedMetadataChangeCountField, Value: audit.Unsigned(attachedCount)},
		{Name: "attached_metadata_change_digest", Value: attachedDigest},
	}}, nil
}
