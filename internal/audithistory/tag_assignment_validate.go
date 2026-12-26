package audithistory

import (
	"errors"
	"fmt"

	"go.kenn.io/docbank/internal/audit"
	"go.kenn.io/docbank/internal/vaultrecord"
)

type ReplayedTagAssignment struct {
	nodeID     uint64
	assignment audit.Record
	change     audit.Record
	digest     string
	assign     bool
}

func (replay *AuditedHistoryReplay) validateAttachmentMutation(vaultID string, mutation audit.Record) (string, error) {
	operationID, err := AuditUUIDField(mutation, AuditOperationIDField)
	if err != nil {
		return "", err
	}
	sequence, err := PositiveAuditInteger("operation sequence", replay.AllocationCount+1)
	if err != nil {
		return "", err
	}
	for _, check := range []func() error{
		func() error { return requireAuditUUID(mutation, AuditVaultIDField, vaultID) },
		func() error { return requireAuditUnsigned(mutation, "operation_sequence", sequence) },
		func() error {
			return requireAuditAbsentFields(mutation, "grouping_id", AuditTopologyDeltaField, "path_effect_digest", "witness_change_digest")
		},
		func() error { return requireAuditUnsigned(mutation, auditPathEffectCountField, 0) },
		func() error { return requireAuditUnsigned(mutation, AuditWitnessChangeCountField, 0) },
	} {
		if err := check(); err != nil {
			return "", err
		}
	}
	bindings, err := AuditRecordListField(mutation, "baselines")
	if err != nil {
		return "", err
	}
	if len(bindings) != 0 {
		return "", errors.New("attachment mutation cannot bind an enrollment baseline")
	}
	return operationID, nil
}

func validateAttachmentDelta(mutation audit.Record, operationID string, deltas map[string]StoredAuditRecord, used map[string]bool) (audit.Record, string, error) {
	digest, err := AuditDigestField(mutation, "attached_metadata_change_digest")
	if err != nil {
		return audit.Record{}, "", err
	}
	delta, ok := deltas[digest]
	if !ok || used[digest] {
		return audit.Record{}, "", errors.New("attachment mutation lacks one unique delta")
	}
	if err := requireAuditUUID(delta.Record, AuditOperationIDField, operationID); err != nil {
		return audit.Record{}, "", err
	}
	changes, err := AuditRecordListField(delta.Record, "changes")
	if err != nil {
		return audit.Record{}, "", err
	}
	if len(changes) != 1 {
		return audit.Record{}, "", errors.New("attachment mutation must contain exactly one change")
	}
	return changes[0], digest, nil
}

func (replay *AuditedHistoryReplay) validateAttachmentEventState(event audit.Record, nodeID uint64) error {
	state := replay.States[nodeID]
	revision, err := AuditUnsignedField(state, "node_revision")
	if err != nil {
		return err
	}
	current, err := AuditOptionalUUIDField(state, "current_version_id")
	if err != nil {
		return err
	}
	if err := requireAuditUnsigned(event, "prior_node_revision", revision); err != nil {
		return err
	}
	if err := requireAuditUnsigned(event, "resulting_node_revision", revision+1); err != nil {
		return err
	}
	for _, field := range []string{auditPriorCurrentVersionIDField, auditResultingCurrentVersionIDField} {
		if err := requireAuditOptionalUUID(event, field, current); err != nil {
			return err
		}
	}
	return nil
}

func (replay *AuditedHistoryReplay) ApplyTagAssignment(
	vaultID string, mutation, allocation, scopeEntry StoredAuditRecord,
	deltaRecords, eventRecords map[string]StoredAuditRecord,
	usedDeltas, usedEvents map[string]bool,
) error {
	operationID, err := replay.validateAttachmentMutation(vaultID, mutation.Record)
	if err != nil {
		return err
	}
	transition, err := replay.ValidateTagAssignmentDelta(
		mutation.Record, operationID, deltaRecords, usedDeltas,
	)
	if err != nil {
		return err
	}
	if err := replay.validateTagAssignmentEvent(
		mutation.Record, operationID, transition, eventRecords, usedEvents,
	); err != nil {
		return err
	}
	if err := replay.validateMemberStateChanges(
		mutation.Record, []uint64{transition.nodeID},
	); err != nil {
		return err
	}
	if err := requireAuditUnsigned(
		mutation.Record, AuditAttachedMetadataChangeCountField, 1,
	); err != nil {
		return err
	}
	if err := requireAuditDigest(
		mutation.Record, "attached_metadata_change_digest", transition.digest,
	); err != nil {
		return err
	}
	if err := replay.advanceScope(vaultID, mutation, scopeEntry); err != nil {
		return err
	}
	if err := replay.advanceAllocation(
		vaultID, operationID, mutation, allocation, transition.digest, 1,
	); err != nil {
		return err
	}
	return replay.applyTagAssignmentState(transition, mutation.Record)
}

func (replay *AuditedHistoryReplay) ValidateTagAssignmentDelta(
	mutation audit.Record, operationID string,
	deltaRecords map[string]StoredAuditRecord, usedDeltas map[string]bool,
) (ReplayedTagAssignment, error) {
	change, digest, err := validateAttachmentDelta(mutation, operationID, deltaRecords, usedDeltas)
	if err != nil {
		return ReplayedTagAssignment{}, err
	}
	if err := RequireAuditText(change, "record_kind", AuditTagAssignmentKind); err != nil {
		return ReplayedTagAssignment{}, err
	}
	pre, hasPre, preErr := optionalNestedAuditRecord(change, AuditPreField)
	post, hasPost, postErr := optionalNestedAuditRecord(change, AuditPostField)
	if preErr != nil {
		return ReplayedTagAssignment{}, preErr
	}
	if postErr != nil {
		return ReplayedTagAssignment{}, postErr
	}
	assign := !hasPre && hasPost
	if !assign && (!hasPre || hasPost) {
		return ReplayedTagAssignment{}, errors.New(
			"tag assignment delta is neither an assignment nor an unassignment",
		)
	}
	assignment := post
	if !hasPost {
		assignment = pre
	}
	if assignment.Kind != AuditTagAssignmentKind {
		return ReplayedTagAssignment{}, errors.New(
			"tag assignment delta carries the wrong record kind",
		)
	}
	identity, err := AttachedAuditIdentity(assignment)
	if err != nil {
		return ReplayedTagAssignment{}, err
	}
	storedIdentity, err := AuditNestedField(change, "stable_identity")
	if err != nil || !AuditRecordEqual(storedIdentity, identity) {
		return ReplayedTagAssignment{}, errors.New(
			"tag assignment delta identity does not match its record",
		)
	}
	nodeID, err := AuditUnsignedField(assignment, vaultrecord.MetadataNodeIDField)
	if err != nil || !replay.memberSet[nodeID] {
		return ReplayedTagAssignment{}, fmt.Errorf(
			"tag assignment targets unaudited node %d", nodeID,
		)
	}
	tagID, err := AuditUUIDField(assignment, "tag_id")
	if err != nil {
		return ReplayedTagAssignment{}, err
	}
	hasDefinition, err := replay.hasTagDefinition(tagID)
	if err != nil {
		return ReplayedTagAssignment{}, err
	}
	if !hasDefinition {
		return ReplayedTagAssignment{}, fmt.Errorf(
			"tag assignment references missing tag %s", tagID,
		)
	}
	key, err := AttachedAuditKey(assignment)
	if err != nil {
		return ReplayedTagAssignment{}, err
	}
	current, exists := replay.Attachments[key]
	if assign && exists {
		return ReplayedTagAssignment{}, errors.New("tag assignment already exists in replay")
	}
	if !assign && (!exists || !AuditRecordEqual(current, assignment)) {
		return ReplayedTagAssignment{}, errors.New(
			"tag unassignment does not match replayed metadata",
		)
	}
	usedDeltas[digest] = true
	return ReplayedTagAssignment{
		nodeID: nodeID, assignment: assignment, change: change,
		digest: digest, assign: assign,
	}, nil
}

func optionalNestedAuditRecord(record audit.Record, field string) (audit.Record, bool, error) {
	value, err := AuditField(record, field)
	if err != nil {
		return audit.Record{}, false, err
	}
	if value.IsAbsent() {
		return audit.Record{}, false, nil
	}
	nested, ok := value.RecordValue()
	if !ok {
		return audit.Record{}, false, fmt.Errorf(
			"audit field %s.%s must be a record", record.Kind, field,
		)
	}
	return nested, true, nil
}

func (replay *AuditedHistoryReplay) hasTagDefinition(tagID string) (bool, error) {
	for _, record := range replay.Attachments {
		if record.Kind != AuditTagDefinitionKind {
			continue
		}
		id, err := AuditUUIDField(record, "tag_id")
		if err != nil {
			return false, err
		}
		if id == tagID {
			return true, nil
		}
	}
	return false, nil
}

func (replay *AuditedHistoryReplay) validateTagAssignmentEvent(
	mutation audit.Record, operationID string, transition ReplayedTagAssignment,
	eventRecords map[string]StoredAuditRecord, usedEvents map[string]bool,
) error {
	events, err := AuditRecordListField(mutation, "events")
	if err != nil {
		return err
	}
	if len(events) != 1 {
		return errors.New("tag assignment mutation must contain one scope event")
	}
	event := events[0]
	if err := validateAuditEventWrapper(
		operationID, 0, event, eventRecords, usedEvents,
	); err != nil {
		return err
	}
	kind := "tag_assign"
	if !transition.assign {
		kind = "tag_unassign"
	}
	identity, err := AttachedAuditIdentity(transition.assignment)
	if err != nil {
		return err
	}
	storedIdentity, err := AuditNestedField(event, "attachment_identity")
	if err != nil || !AuditRecordEqual(storedIdentity, identity) {
		return errors.New("tag assignment event identity does not match its attachment")
	}
	if err := replay.validateAttachmentEventState(event, transition.nodeID); err != nil {
		return err
	}
	checks := []func() error{
		func() error { return requireAuditUUID(event, AuditOperationIDField, operationID) },
		func() error { return requireAuditUnsigned(event, vaultrecord.MetadataNodeIDField, transition.nodeID) },
		func() error { return RequireAuditText(event, "event_kind", kind) },
		func() error { return requireAuditUUID(event, AuditScopeIDField, replay.scopeID) },
		func() error { return RequireAuditText(event, "attachment_kind", AuditTagAssignmentKind) },
		func() error { return requireAuditUnsigned(event, AuditEventOrdinalField, 0) },
		func() error { return requireMatchingEventEnvelope(mutation, event) },
		func() error {
			return requireAuditAbsentFields(
				event, "target_node_id", "source_version_id", AuditTopologyDeltaField, "baseline_digest",
			)
		},
	}
	for _, check := range checks {
		if err := check(); err != nil {
			return err
		}
	}
	for _, field := range []string{AuditPreField, AuditPostField} {
		want, err := AuditField(transition.change, field)
		if err != nil {
			return err
		}
		got, err := AuditField(event, field)
		if err != nil {
			return err
		}
		if want.IsAbsent() != got.IsAbsent() {
			return fmt.Errorf("tag assignment event %s side does not match its delta", field)
		}
		if want.IsAbsent() {
			continue
		}
		wantRecord, wantOK := want.RecordValue()
		gotRecord, gotOK := got.RecordValue()
		if !wantOK || !gotOK || !AuditRecordEqual(wantRecord, gotRecord) {
			return fmt.Errorf("tag assignment event %s side does not match its delta", field)
		}
	}
	return nil
}

func (replay *AuditedHistoryReplay) applyTagAssignmentState(
	transition ReplayedTagAssignment, mutation audit.Record,
) error {
	key, err := AttachedAuditKey(transition.assignment)
	if err != nil {
		return err
	}
	if transition.assign {
		replay.Attachments[key] = transition.assignment
	} else {
		delete(replay.Attachments, key)
	}
	state := replay.States[transition.nodeID]
	revision, err := AuditUnsignedField(state, "node_revision")
	if err != nil {
		return err
	}
	current, err := AuditField(state, "current_version_id")
	if err != nil {
		return err
	}
	replay.States[transition.nodeID] = audit.Record{Kind: "member_state", Fields: []audit.Field{
		{Name: vaultrecord.MetadataNodeIDField, Value: audit.Unsigned(transition.nodeID)},
		{Name: "node_revision", Value: audit.Unsigned(revision + 1)},
		{Name: "current_version_id", Value: current},
	}}
	index, ok := replay.TopologyIndex[transition.nodeID]
	if !ok {
		return fmt.Errorf("tagged audited node %d is absent from topology", transition.nodeID)
	}
	modifiedAt, err := AuditField(mutation, AuditRecordedAtField)
	if err != nil {
		return err
	}
	replay.Topology[index], err = ReplaceAuditRecordField(
		replay.Topology[index], "modified_at", modifiedAt,
	)
	return err
}
