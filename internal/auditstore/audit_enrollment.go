package auditstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"go.kenn.io/docbank/internal/audit"
	"go.kenn.io/docbank/internal/audithistory"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/vaultrecord"
)

type InitialAuditEnrollmentInput struct {
	TargetNodeID int64
	ScopeID      string
	OperationID  string
	LineageID    string
	RecordedAt   string
	Origin       string
	agentLabel   *string
}

type InitialAuditEnrollmentResult struct {
	ScopeID        string
	OperationID    string
	BaselineDigest string
	MemberCount    int
}

type InitialAuditEnrollmentSet struct {
	input                   InitialAuditEnrollmentInput
	NodeSequence            int64
	Members                 []uint64
	records                 []audit.Record
	AllocationGenesisDigest string
	BaselineDigest          string
	scopeHead               string
	allocationHead          string
}

type AdditionalAuditEnrollmentSet struct {
	input          InitialAuditEnrollmentInput
	authority      AuditAuthorityState
	NodeSequence   int64
	members        []uint64
	records        []audit.Record
	BaselineDigest string
	scopeHead      string
	AllocationHead string
}

type initialAuditValues struct {
	vaultID, scopeID, operationID, lineageID audit.Value
	recordedAt, origin, agentLabel           audit.Value
	cause, eventKind                         audit.Value
}

func (s *Audit) BuildInitialAuditEnrollment(
	ctx context.Context, tx corestore.MetadataQuerier, input InitialAuditEnrollmentInput,
) (InitialAuditEnrollmentSet, error) {
	if err := RequireNoValidityDeclarations(ctx, tx); err != nil {
		return InitialAuditEnrollmentSet{}, err
	}
	values, err := makeInitialAuditValues(s.Vault, input)
	if err != nil {
		return InitialAuditEnrollmentSet{}, err
	}
	if input.TargetNodeID <= 0 {
		return InitialAuditEnrollmentSet{}, fmt.Errorf(
			"audit enrollment target %d must be positive", input.TargetNodeID,
		)
	}
	nodeSequence, err := s.AuditNodeSequence(ctx, tx)
	if err != nil {
		return InitialAuditEnrollmentSet{}, err
	}
	if nodeSequence <= 0 {
		return InitialAuditEnrollmentSet{}, fmt.Errorf("invalid node ID high-water mark %d", nodeSequence)
	}
	// The positivity checks above make these conversions lossless.
	auditTargetNodeID := uint64(input.TargetNodeID)
	auditNodeSequence := uint64(nodeSequence)
	topology, err := audithistory.CurrentAuditTopology(ctx, tx)
	if err != nil {
		return InitialAuditEnrollmentSet{}, err
	}
	attachments, err := currentAuditAttachments(ctx, tx)
	if err != nil {
		return InitialAuditEnrollmentSet{}, err
	}
	topologyGenesis := audit.Record{Kind: "topology_genesis", Fields: []audit.Field{
		{Name: audithistory.AuditVaultIDField, Value: values.vaultID},
		{Name: "lineage_id", Value: values.lineageID},
		{Name: "nodes", Value: audit.List(AuditNestedValues(topology)...)},
	}}
	attachmentGenesis := audit.Record{Kind: "attached_metadata_genesis", Fields: []audit.Field{
		{Name: audithistory.AuditVaultIDField, Value: values.vaultID},
		{Name: "lineage_id", Value: values.lineageID},
		{Name: "records", Value: audit.List(AuditNestedValues(attachments)...)},
	}}
	topologyDigest, err := audithistory.HashAuditRecord(topologyGenesis)
	if err != nil {
		return InitialAuditEnrollmentSet{}, err
	}
	attachmentDigest, err := audithistory.HashAuditRecord(attachmentGenesis)
	if err != nil {
		return InitialAuditEnrollmentSet{}, err
	}
	allocationGenesis := makeInitialAllocationGenesis(
		values, auditNodeSequence, topology, topologyDigest, attachments, attachmentDigest,
	)
	allocationGenesisDigest, err := audithistory.HashAuditRecord(allocationGenesis)
	if err != nil {
		return InitialAuditEnrollmentSet{}, err
	}

	members, err := DeriveInitialAuditMembers(ctx, tx, auditTargetNodeID)
	if err != nil {
		return InitialAuditEnrollmentSet{}, err
	}
	states, err := audithistory.CurrentAuditMemberStates(ctx, tx, members)
	if err != nil {
		return InitialAuditEnrollmentSet{}, err
	}
	versions, err := audithistory.CurrentAuditVersions(ctx, tx, members)
	if err != nil {
		return InitialAuditEnrollmentSet{}, err
	}
	baselineAttachments, err := audithistory.AuditRecordsForNodes(attachments, audithistory.AuditMemberSet(members))
	if err != nil {
		return InitialAuditEnrollmentSet{}, err
	}
	baselineNodes, witnesses, err := audithistory.InitialBaselineTopology(topology, members, input.OperationID)
	if err != nil {
		return InitialAuditEnrollmentSet{}, err
	}
	baseline := makeInitialAuditBaseline(values, auditTargetNodeID, members,
		states, versions, baselineAttachments, baselineNodes, witnesses)
	baselineDigest, err := audithistory.HashAuditRecord(baseline)
	if err != nil {
		return InitialAuditEnrollmentSet{}, err
	}
	event, err := makeInitialAuditEnrollmentEvent(values, auditTargetNodeID, baselineDigest, states)
	if err != nil {
		return InitialAuditEnrollmentSet{}, err
	}
	mutation := makeAuditEnrollmentMutation(values, 1, auditTargetNodeID, baselineDigest, event)
	mutationDigest, err := audithistory.HashAuditRecord(mutation)
	if err != nil {
		return InitialAuditEnrollmentSet{}, err
	}
	scopeEntry := audit.Record{Kind: "scope_chain_entry", Fields: []audit.Field{
		{Name: audithistory.AuditVaultIDField, Value: values.vaultID},
		{Name: audithistory.AuditScopeIDField, Value: values.scopeID},
		{Name: "entry_count", Value: audit.Unsigned(1)},
		{Name: "previous_head", Value: audit.Absent()},
		{Name: "mutation_hash", Value: mutationDigest.Value},
	}}
	scopeHead, err := audithistory.HashAuditRecord(scopeEntry)
	if err != nil {
		return InitialAuditEnrollmentSet{}, err
	}
	allocationEntry := makeInitialAllocationEntry(
		values, auditNodeSequence, allocationGenesisDigest.Value, mutationDigest.Value,
	)
	allocationHead, err := audithistory.HashAuditRecord(allocationEntry)
	if err != nil {
		return InitialAuditEnrollmentSet{}, err
	}
	return InitialAuditEnrollmentSet{
		input:        input,
		NodeSequence: nodeSequence,
		Members:      members,
		records: []audit.Record{
			topologyGenesis, attachmentGenesis, allocationGenesis, baseline,
			mutation, scopeEntry, allocationEntry,
		},
		AllocationGenesisDigest: allocationGenesisDigest.Text,
		BaselineDigest:          baselineDigest.Text,
		scopeHead:               scopeHead.Text,
		allocationHead:          allocationHead.Text,
	}, nil
}

func (s *Audit) BuildAdditionalAuditEnrollment(
	ctx context.Context, tx *sql.Tx, input InitialAuditEnrollmentInput,
) (AdditionalAuditEnrollmentSet, error) {
	authority, nodeSequence, err := s.loadAuditAuthorityTx(ctx, tx)
	if err != nil {
		return AdditionalAuditEnrollmentSet{}, err
	}
	if input.LineageID != authority.LineageID {
		return AdditionalAuditEnrollmentSet{}, errors.New("audit enrollment lineage changed")
	}
	values, err := makeInitialAuditValues(s.Vault, input)
	if err != nil {
		return AdditionalAuditEnrollmentSet{}, err
	}
	if input.TargetNodeID <= 0 {
		return AdditionalAuditEnrollmentSet{}, fmt.Errorf(
			"audit enrollment target %d must be positive", input.TargetNodeID,
		)
	}
	targetNodeID := uint64(input.TargetNodeID)
	topology, err := audithistory.CurrentAuditTopology(ctx, tx)
	if err != nil {
		return AdditionalAuditEnrollmentSet{}, err
	}
	attachments, err := currentAuditAttachments(ctx, tx)
	if err != nil {
		return AdditionalAuditEnrollmentSet{}, err
	}
	members, err := DeriveInitialAuditMembers(ctx, tx, targetNodeID)
	if err != nil {
		return AdditionalAuditEnrollmentSet{}, err
	}
	if err := requireDisjointAuditMembers(ctx, tx, members); err != nil {
		return AdditionalAuditEnrollmentSet{}, err
	}
	states, err := audithistory.CurrentAuditMemberStates(ctx, tx, members)
	if err != nil {
		return AdditionalAuditEnrollmentSet{}, err
	}
	versions, err := audithistory.CurrentAuditVersions(ctx, tx, members)
	if err != nil {
		return AdditionalAuditEnrollmentSet{}, err
	}
	baselineAttachments, err := audithistory.AuditRecordsForNodes(attachments, audithistory.AuditMemberSet(members))
	if err != nil {
		return AdditionalAuditEnrollmentSet{}, err
	}
	baselineNodes, witnesses, err := audithistory.InitialBaselineTopology(topology, members, input.OperationID)
	if err != nil {
		return AdditionalAuditEnrollmentSet{}, err
	}
	baseline := makeInitialAuditBaseline(values, targetNodeID, members,
		states, versions, baselineAttachments, baselineNodes, witnesses)
	baselineDigest, err := audithistory.HashAuditRecord(baseline)
	if err != nil {
		return AdditionalAuditEnrollmentSet{}, err
	}
	event, err := makeInitialAuditEnrollmentEvent(values, targetNodeID, baselineDigest, states)
	if err != nil {
		return AdditionalAuditEnrollmentSet{}, err
	}
	operationSequence, err := nextAuditInteger("operation sequence", authority.sequence)
	if err != nil {
		return AdditionalAuditEnrollmentSet{}, err
	}
	auditOperationSequence, err := audithistory.PositiveAuditInteger("operation sequence", operationSequence)
	if err != nil {
		return AdditionalAuditEnrollmentSet{}, err
	}
	mutation := makeAuditEnrollmentMutation(
		values, auditOperationSequence, targetNodeID, baselineDigest, event,
	)
	mutationDigest, err := audithistory.HashAuditRecord(mutation)
	if err != nil {
		return AdditionalAuditEnrollmentSet{}, err
	}
	scopeEntry := audit.Record{Kind: "scope_chain_entry", Fields: []audit.Field{
		{Name: audithistory.AuditVaultIDField, Value: values.vaultID},
		{Name: audithistory.AuditScopeIDField, Value: values.scopeID},
		{Name: "entry_count", Value: audit.Unsigned(1)},
		{Name: "previous_head", Value: audit.Absent()},
		{Name: "mutation_hash", Value: mutationDigest.Value},
	}}
	scopeHead, err := audithistory.HashAuditRecord(scopeEntry)
	if err != nil {
		return AdditionalAuditEnrollmentSet{}, err
	}
	mutationValues := AuditedMutationValues{
		vaultID: values.vaultID, lineageID: values.lineageID,
		OperationID: values.operationID, recordedAt: values.recordedAt,
		origin: values.origin,
	}
	allocation, err := makeAuditAllocationEntry(
		mutationValues, operationSequence, nodeSequence,
		authority.allocationHead, mutationDigest.Value,
	)
	if err != nil {
		return AdditionalAuditEnrollmentSet{}, err
	}
	allocationHead, err := audithistory.HashAuditRecord(allocation)
	if err != nil {
		return AdditionalAuditEnrollmentSet{}, err
	}
	return AdditionalAuditEnrollmentSet{
		input: input, authority: authority, NodeSequence: nodeSequence, members: members,
		records:        []audit.Record{baseline, mutation, scopeEntry, allocation},
		BaselineDigest: baselineDigest.Text, scopeHead: scopeHead.Text,
		AllocationHead: allocationHead.Text,
	}, nil
}

func requireDisjointAuditMembers(
	ctx context.Context, tx corestore.MetadataQuerier, members []uint64,
) error {
	wanted := audithistory.AuditMemberSet(members)
	rows, err := tx.QueryContext(ctx,
		`SELECT scope_id,node_id FROM audit_memberships ORDER BY scope_id,node_id`)
	if err != nil {
		return fmt.Errorf("reading existing audit memberships: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var scopeID string
		var nodeID uint64
		if err := rows.Scan(&scopeID, &nodeID); err != nil {
			return fmt.Errorf("scanning existing audit membership: %w", err)
		}
		if wanted[nodeID] {
			return fmt.Errorf(
				"node %d is already protected by scope %s: %w",
				nodeID, scopeID, corestore.ErrAuditScopeOverlap,
			)
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("reading existing audit memberships: %w", err)
	}
	return nil
}

func makeInitialAuditValues(vaultID string, input InitialAuditEnrollmentInput) (initialAuditValues, error) {
	values := initialAuditValues{}
	constructors := []struct {
		name  string
		value string
		make  func(string) (audit.Value, error)
		out   *audit.Value
	}{
		{"vault ID", vaultID, audit.UUID, &values.vaultID},
		{"scope ID", input.ScopeID, audit.UUID, &values.scopeID},
		{"operation ID", input.OperationID, audit.UUID, &values.operationID},
		{"lineage ID", input.LineageID, audit.UUID, &values.lineageID},
		{"recorded time", input.RecordedAt, audit.Timestamp, &values.recordedAt},
		{audithistory.AuditOriginField, input.Origin, audit.Text, &values.origin},
		{"enrollment cause", "explicit", audit.Text, &values.cause},
		{"enrollment event kind", "audit_enroll", audit.Text, &values.eventKind},
	}
	for _, item := range constructors {
		value, err := item.make(item.value)
		if err != nil {
			return initialAuditValues{}, fmt.Errorf("encoding audit enrollment %s: %w", item.name, err)
		}
		*item.out = value
	}
	values.agentLabel = audit.Absent()
	if input.agentLabel != nil {
		label, err := audit.Text(*input.agentLabel)
		if err != nil {
			return initialAuditValues{}, fmt.Errorf("encoding audit enrollment agent label: %w", err)
		}
		values.agentLabel = label
	}
	return values, nil
}

func makeInitialAllocationGenesis(
	values initialAuditValues, nodeSequence uint64,
	topology []audit.Record, topologyDigest audithistory.AuditRecordHash,
	attachments []audit.Record, attachmentDigest audithistory.AuditRecordHash,
) audit.Record {
	return audit.Record{Kind: "allocation_genesis", Fields: []audit.Field{
		{Name: audithistory.AuditVaultIDField, Value: values.vaultID},
		{Name: "lineage_id", Value: values.lineageID},
		{Name: "previous_head", Value: audit.Absent()},
		{Name: "node_id_high_water", Value: audit.Unsigned(nodeSequence)},
		{Name: "operation_sequence_high_water", Value: audit.Unsigned(0)},
		{Name: "topology_count", Value: audit.Unsigned(uint64(len(topology)))},
		{Name: "topology_digest", Value: topologyDigest.Value},
		{Name: "attached_metadata_count", Value: audit.Unsigned(uint64(len(attachments)))},
		{Name: "attached_metadata_digest", Value: attachmentDigest.Value},
	}}
}

func makeInitialAuditBaseline(
	values initialAuditValues, targetNodeID uint64, members []uint64,
	states, versions, attachments, nodes, witnesses []audit.Record,
) audit.Record {
	memberValues := make([]audit.Value, len(members))
	for index, member := range members {
		memberValues[index] = audit.Unsigned(member)
	}
	return audit.Record{Kind: "enrollment_baseline", Fields: []audit.Field{
		{Name: audithistory.AuditVaultIDField, Value: values.vaultID},
		{Name: audithistory.AuditScopeIDField, Value: values.scopeID},
		{Name: "target_node_id", Value: audit.Unsigned(targetNodeID)},
		{Name: audithistory.AuditOperationIDField, Value: values.operationID},
		{Name: "cause", Value: values.cause},
		{Name: "members", Value: audit.List(memberValues...)},
		{Name: "member_states", Value: audit.List(AuditNestedValues(states)...)},
		{Name: "nodes", Value: audit.List(AuditNestedValues(nodes)...)},
		{Name: "versions", Value: audit.List(AuditNestedValues(versions)...)},
		{Name: "attachments", Value: audit.List(AuditNestedValues(attachments)...)},
		{Name: "witnesses", Value: audit.List(AuditNestedValues(witnesses)...)},
	}}
}

func makeInitialAuditEnrollmentEvent(
	values initialAuditValues, targetNodeID uint64, baselineDigest audithistory.AuditRecordHash,
	states []audit.Record,
) (audit.Record, error) {
	identityDigest, err := audithistory.HashAuditRecord(audit.Record{Kind: "event_identity", Fields: []audit.Field{
		{Name: audithistory.AuditOperationIDField, Value: values.operationID},
		{Name: audithistory.AuditEventOrdinalField, Value: audit.Unsigned(0)},
	}})
	if err != nil {
		return audit.Record{}, err
	}
	var targetState audit.Record
	for _, state := range states {
		id, err := audithistory.AuditUnsignedField(state, vaultrecord.MetadataNodeIDField)
		if err != nil {
			return audit.Record{}, err
		}
		if id == targetNodeID {
			targetState = state
			break
		}
	}
	if targetState.Kind == "" {
		return audit.Record{}, fmt.Errorf("audit enrollment target %d lacks member state", targetNodeID)
	}
	revision, err := audithistory.AuditUnsignedField(targetState, "node_revision")
	if err != nil {
		return audit.Record{}, err
	}
	current, err := audithistory.AuditField(targetState, "current_version_id")
	if err != nil {
		return audit.Record{}, err
	}
	return audit.Record{Kind: "audit_event", Fields: []audit.Field{
		{Name: "event_id", Value: identityDigest.Value},
		{Name: audithistory.AuditOperationIDField, Value: values.operationID},
		{Name: vaultrecord.MetadataNodeIDField, Value: audit.Unsigned(targetNodeID)},
		{Name: "event_kind", Value: values.eventKind},
		{Name: audithistory.AuditScopeIDField, Value: values.scopeID},
		{Name: "target_node_id", Value: audit.Unsigned(targetNodeID)},
		{Name: "attachment_kind", Value: audit.Absent()},
		{Name: "attachment_identity", Value: audit.Absent()},
		{Name: "source_version_id", Value: audit.Absent()},
		{Name: audithistory.AuditEventOrdinalField, Value: audit.Unsigned(0)},
		{Name: audithistory.AuditRecordedAtField, Value: values.recordedAt},
		{Name: "prior_node_revision", Value: audit.Unsigned(revision)},
		{Name: "resulting_node_revision", Value: audit.Unsigned(revision)},
		{Name: "prior_current_version_id", Value: current},
		{Name: "resulting_current_version_id", Value: current},
		{Name: audithistory.AuditOriginField, Value: values.origin},
		{Name: "agent_label", Value: values.agentLabel},
		{Name: "pre", Value: audit.Absent()},
		{Name: "post", Value: audit.Absent()},
		{Name: audithistory.AuditTopologyDeltaField, Value: audit.Absent()},
		{Name: "baseline_digest", Value: baselineDigest.Value},
	}}, nil
}

func makeAuditEnrollmentMutation(
	values initialAuditValues, operationSequence uint64, targetNodeID uint64,
	baselineDigest audithistory.AuditRecordHash, event audit.Record,
) audit.Record {
	binding := audit.Record{Kind: "baseline_binding", Fields: []audit.Field{
		{Name: audithistory.AuditScopeIDField, Value: values.scopeID},
		{Name: "target_node_id", Value: audit.Unsigned(targetNodeID)},
		{Name: "baseline_digest", Value: baselineDigest.Value},
	}}
	return audit.Record{Kind: "canonical_mutation", Fields: []audit.Field{
		{Name: audithistory.AuditVaultIDField, Value: values.vaultID},
		{Name: "operation_sequence", Value: audit.Unsigned(operationSequence)},
		{Name: audithistory.AuditOperationIDField, Value: values.operationID},
		{Name: "grouping_id", Value: audit.Absent()},
		{Name: audithistory.AuditRecordedAtField, Value: values.recordedAt},
		{Name: audithistory.AuditOriginField, Value: values.origin},
		{Name: "agent_label", Value: values.agentLabel},
		{Name: "events", Value: audit.List(audit.Nested(event))},
		{Name: "member_state_changes", Value: audit.List()},
		{Name: "baselines", Value: audit.List(audit.Nested(binding))},
		{Name: audithistory.AuditTopologyDeltaField, Value: audit.Absent()},
		{Name: "path_effect_count", Value: audit.Unsigned(0)},
		{Name: "path_effect_digest", Value: audit.Absent()},
		{Name: audithistory.AuditWitnessChangeCountField, Value: audit.Unsigned(0)},
		{Name: "witness_change_digest", Value: audit.Absent()},
		{Name: audithistory.AuditAttachedMetadataChangeCountField, Value: audit.Unsigned(0)},
		{Name: "attached_metadata_change_digest", Value: audit.Absent()},
	}}
}

func makeInitialAllocationEntry(
	values initialAuditValues, nodeSequence uint64,
	genesisDigest, mutationDigest audit.Value,
) audit.Record {
	return audit.Record{Kind: "allocation_entry", Fields: []audit.Field{
		{Name: audithistory.AuditVaultIDField, Value: values.vaultID},
		{Name: "lineage_id", Value: values.lineageID},
		{Name: "previous_head", Value: genesisDigest},
		{Name: "operation_sequence", Value: audit.Unsigned(1)},
		{Name: audithistory.AuditOperationIDField, Value: values.operationID},
		{Name: "allocated_node_ids", Value: audit.List()},
		{Name: "node_id_high_water", Value: audit.Unsigned(nodeSequence)},
		{Name: "operation_sequence_high_water", Value: audit.Unsigned(1)},
		{Name: "has_audited_mutation", Value: audit.Bool(true)},
		{Name: "mutation_hash", Value: mutationDigest},
		{Name: "has_topology_change", Value: audit.Bool(false)},
		{Name: audithistory.AuditTopologyDeltaField, Value: audit.Absent()},
		{Name: "has_witness_change", Value: audit.Bool(false)},
		{Name: audithistory.AuditWitnessChangeCountField, Value: audit.Unsigned(0)},
		{Name: "witness_change_digest", Value: audit.Absent()},
		{Name: "has_attached_metadata_change", Value: audit.Bool(false)},
		{Name: audithistory.AuditAttachedMetadataChangeCountField, Value: audit.Unsigned(0)},
		{Name: "attached_metadata_change_digest", Value: audit.Absent()},
	}}
}

func (s *Audit) PersistInitialAuditEnrollment(
	ctx context.Context, tx *sql.Tx, set InitialAuditEnrollmentSet,
) error {
	for _, record := range set.records {
		if err := InsertAuditRecord(ctx, tx, record); err != nil {
			return err
		}
	}
	input := set.input
	if _, err := tx.ExecContext(ctx, `INSERT INTO audit_authority(
		singleton,lineage_id,operation_sequence_high_water,allocation_genesis_digest,
		allocation_entry_count,allocation_head) VALUES(1,$1,1,$2,1,$3)`,
		input.LineageID, set.AllocationGenesisDigest, set.allocationHead); err != nil {
		return fmt.Errorf("creating audit authority: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO audit_scopes(
		scope_id,target_node_id,enable_operation_id,entry_count,chain_head)
		VALUES($1,$2,$3,1,$4)`, input.ScopeID, input.TargetNodeID,
		input.OperationID, set.scopeHead); err != nil {
		return fmt.Errorf("creating audit scope: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO audit_baselines(
		digest,scope_id,target_node_id,operation_id) VALUES($1,$2,$3,$4)`,
		set.BaselineDigest, input.ScopeID, input.TargetNodeID, input.OperationID); err != nil {
		return fmt.Errorf("creating audit baseline projection: %w", err)
	}
	for _, member := range set.Members {
		if err := insertAuditMembershipRow(ctx, tx, input.ScopeID, member, set.BaselineDigest); err != nil {
			return fmt.Errorf("creating audit membership for node %d: %w", member, err)
		}
	}
	return s.queueAuditPhotosTx(ctx, tx, nil)
}

func (s *Audit) PersistAdditionalAuditEnrollment(
	ctx context.Context, tx *sql.Tx, set AdditionalAuditEnrollmentSet,
) error {
	for _, record := range set.records {
		if err := InsertAuditRecord(ctx, tx, record); err != nil {
			return err
		}
	}
	input := set.input
	if _, err := tx.ExecContext(ctx, `INSERT INTO audit_scopes(
		scope_id,target_node_id,enable_operation_id,entry_count,chain_head)
		VALUES($1,$2,$3,1,$4)`, input.ScopeID, input.TargetNodeID,
		input.OperationID, set.scopeHead); err != nil {
		return fmt.Errorf("creating additional audit scope: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO audit_baselines(
		digest,scope_id,target_node_id,operation_id) VALUES($1,$2,$3,$4)`,
		set.BaselineDigest, input.ScopeID, input.TargetNodeID, input.OperationID); err != nil {
		return fmt.Errorf("creating additional audit baseline projection: %w", err)
	}
	for _, member := range set.members {
		if err := s.insertAuditMembershipTx(ctx, tx, input.ScopeID, member, set.BaselineDigest); err != nil {
			return fmt.Errorf("creating additional audit membership for node %d: %w", member, err)
		}
	}
	nextSequence, err := nextAuditInteger("operation sequence", set.authority.sequence)
	if err != nil {
		return err
	}
	nextCount, err := nextAuditInteger("allocation entry count", set.authority.allocationCount)
	if err != nil {
		return err
	}
	return updateAuditAuthorityHead(ctx, tx, nextSequence, nextCount, set.AllocationHead)
}

func InsertAuditRecord(ctx context.Context, tx *sql.Tx, record audit.Record) error {
	index, err := audithistory.IndexAuditRecord(record)
	if err != nil {
		return err
	}
	if err := insertIndexedAuditRecord(ctx, tx, record, index); err != nil {
		return err
	}
	if record.Kind == "canonical_mutation" {
		events, err := audithistory.AuditRecordListField(record, "events")
		if err != nil {
			return err
		}
		for _, event := range events {
			wrapper := auditEventWrapper(event)
			eventIndex, err := audithistory.IndexAuditRecord(wrapper)
			if err != nil {
				return err
			}
			eventIndex.OperationSequence = index.OperationSequence
			if err := insertIndexedAuditRecord(ctx, tx, wrapper, eventIndex); err != nil {
				return err
			}
		}
	}
	return nil
}

func auditEventWrapper(event audit.Record) audit.Record {
	return audit.Record{Kind: audithistory.AuditEventField, Fields: []audit.Field{
		{Name: audithistory.AuditEventField, Value: audit.Nested(event)},
	}}
}

func insertIndexedAuditRecord(ctx context.Context, tx *sql.Tx, record audit.Record, index audithistory.AuditRecordIndex) error {
	digest, err := audithistory.HashAuditRecord(record)
	if err != nil {
		return err
	}
	recordJSON, err := audit.MarshalJSONRecord(record)
	if err != nil {
		return fmt.Errorf("encoding %s audit record: %w", record.Kind, err)
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO audit_records(
		digest,kind,operation_id,operation_sequence,scope_id,entry_count,
		event_id,event_ordinal,node_id,record_json) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`,
		digest.Text, record.Kind, index.OperationID, index.OperationSequence,
		index.ScopeID, index.EntryCount, index.EventID, index.EventOrdinal,
		index.NodeID, string(recordJSON))
	if err != nil {
		return fmt.Errorf("storing %s audit record: %w", record.Kind, err)
	}
	return nil
}
