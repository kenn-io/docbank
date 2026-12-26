package audithistory

import (
	"errors"
	"fmt"
	"slices"

	"go.kenn.io/docbank/internal/audit"
	"go.kenn.io/docbank/internal/vaultrecord"
)

type replayedTagDeletion struct {
	tagID       string
	definition  audit.Record
	assignments map[uint64]audit.Record
	allNodes    []uint64
	candidates  []replayedAuditedTagCandidate
	digest      string
	changeCount uint64
}

func attachedDeltaContainsTagDelete(
	digest string, deltaRecords map[string]StoredAuditRecord,
) (bool, error) {
	delta, ok := deltaRecords[digest]
	if !ok {
		return false, errors.New("tag definition change lacks its attached-metadata delta")
	}
	changes, err := AuditRecordListField(delta.Record, "changes")
	if err != nil {
		return false, err
	}
	for _, change := range changes {
		kind, err := AuditTextField(change, "record_kind")
		if err != nil {
			return false, err
		}
		if kind != AuditTagDefinitionKind {
			continue
		}
		_, hasPre, err := optionalNestedAuditRecord(change, AuditPreField)
		if err != nil {
			return false, err
		}
		_, hasPost, err := optionalNestedAuditRecord(change, AuditPostField)
		if err != nil {
			return false, err
		}
		return hasPre && !hasPost, nil
	}
	return false, nil
}

func (replay *AuditedHistoryReplay) validateTagDeletionDelta(
	operationID, digest string, deltaRecords map[string]StoredAuditRecord,
	usedDeltas map[string]bool,
) (replayedTagDeletion, error) {
	delta, ok := deltaRecords[digest]
	if !ok || usedDeltas[digest] {
		return replayedTagDeletion{}, errors.New(
			"tag deletion lacks one unique attached-metadata delta",
		)
	}
	if err := requireAuditUUID(delta.Record, AuditOperationIDField, operationID); err != nil {
		return replayedTagDeletion{}, err
	}
	changes, err := AuditRecordListField(delta.Record, "changes")
	if err != nil {
		return replayedTagDeletion{}, err
	}
	if len(changes) == 0 {
		return replayedTagDeletion{}, errors.New("tag deletion has no attached-metadata changes")
	}
	transition := replayedTagDeletion{
		assignments: make(map[uint64]audit.Record), digest: digest,
	}
	for _, change := range changes {
		transition.changeCount++
		if err := requireAuditAbsent(change, AuditPostField); err != nil {
			return replayedTagDeletion{}, errors.New("tag deletion change post-state must be absent")
		}
		pre, err := AuditNestedField(change, AuditPreField)
		if err != nil {
			return replayedTagDeletion{}, err
		}
		kind, err := AuditTextField(change, "record_kind")
		if err != nil || kind != pre.Kind {
			return replayedTagDeletion{}, errors.New("tag deletion change has inconsistent record kind")
		}
		identity, err := AttachedAuditIdentity(pre)
		if err != nil {
			return replayedTagDeletion{}, err
		}
		storedIdentity, err := AuditNestedField(change, "stable_identity")
		if err != nil || !AuditRecordEqual(storedIdentity, identity) {
			return replayedTagDeletion{}, errors.New(
				"tag deletion change identity does not match its record",
			)
		}
		key, err := AttachedAuditKey(pre)
		if err != nil {
			return replayedTagDeletion{}, err
		}
		current, exists := replay.Attachments[key]
		if !exists || !AuditRecordEqual(current, pre) {
			return replayedTagDeletion{}, errors.New(
				"tag deletion pre-state does not match replayed metadata",
			)
		}
		switch pre.Kind {
		case AuditTagDefinitionKind:
			if transition.definition.Kind != "" {
				return replayedTagDeletion{}, errors.New("tag deletion repeats its definition tombstone")
			}
			if err := validateReplayedTagDefinition(pre); err != nil {
				return replayedTagDeletion{}, err
			}
			transition.definition = pre
			transition.tagID, err = AuditUUIDField(pre, "tag_id")
			if err != nil {
				return replayedTagDeletion{}, err
			}
		case AuditTagAssignmentKind:
			nodeID, err := AuditUnsignedField(pre, vaultrecord.MetadataNodeIDField)
			if err != nil {
				return replayedTagDeletion{}, err
			}
			if _, exists := transition.assignments[nodeID]; exists {
				return replayedTagDeletion{}, fmt.Errorf(
					"tag deletion repeats assignment for node %d", nodeID,
				)
			}
			transition.assignments[nodeID] = pre
			transition.allNodes = append(transition.allNodes, nodeID)
		default:
			return replayedTagDeletion{}, fmt.Errorf(
				"tag deletion contains unsupported %s tombstone", pre.Kind,
			)
		}
	}
	if transition.definition.Kind == "" {
		return replayedTagDeletion{}, errors.New("tag deletion lacks its definition tombstone")
	}
	slices.Sort(transition.allNodes)
	for _, nodeID := range transition.allNodes {
		assignmentTagID, err := AuditUUIDField(transition.assignments[nodeID], "tag_id")
		if err != nil {
			return replayedTagDeletion{}, err
		}
		if assignmentTagID != transition.tagID {
			return replayedTagDeletion{}, errors.New(
				"tag deletion includes an assignment for another definition",
			)
		}
	}
	expectedNodes, err := replay.tagAssignmentNodes(transition.tagID)
	if err != nil {
		return replayedTagDeletion{}, err
	}
	if !slices.Equal(transition.allNodes, expectedNodes) {
		return replayedTagDeletion{}, errors.New(
			"tag deletion tombstones do not match the complete assignment set",
		)
	}
	usedDeltas[digest] = true
	return transition, nil
}

func (replay *AuditedHistoryReplay) tagAssignmentNodes(tagID string) ([]uint64, error) {
	var result []uint64
	for _, record := range replay.Attachments {
		if record.Kind != AuditTagAssignmentKind {
			continue
		}
		currentTagID, err := AuditUUIDField(record, "tag_id")
		if err != nil {
			return nil, err
		}
		if currentTagID != tagID {
			continue
		}
		nodeID, err := AuditUnsignedField(record, vaultrecord.MetadataNodeIDField)
		if err != nil {
			return nil, err
		}
		result = append(result, nodeID)
	}
	slices.Sort(result)
	return result, nil
}

func (replay *AuditedHistoryReplay) ApplyTagDefinitionDelete(
	vaultID string, mutation, allocation StoredAuditRecord,
	scopeIDs []string, scopeEntries map[string]StoredAuditRecord,
	deltaRecords, eventRecords map[string]StoredAuditRecord,
	usedDeltas, usedEvents map[string]bool,
) error {
	operationID, err := AuditUUIDField(mutation.Record, AuditOperationIDField)
	if err != nil {
		return err
	}
	auditSequence, err := PositiveAuditInteger("operation sequence", replay.AllocationCount+1)
	if err != nil {
		return err
	}
	if err := requireAuditUUID(mutation.Record, AuditVaultIDField, vaultID); err != nil {
		return err
	}
	if err := requireAuditUnsigned(mutation.Record, "operation_sequence", auditSequence); err != nil {
		return err
	}
	if err := requireAuditAbsent(mutation.Record, "grouping_id"); err != nil {
		return err
	}
	digest, err := AuditDigestField(mutation.Record, "attached_metadata_change_digest")
	if err != nil {
		return err
	}
	transition, err := replay.validateTagDeletionDelta(
		operationID, digest, deltaRecords, usedDeltas,
	)
	if err != nil {
		return err
	}
	transition.candidates, err = replay.auditedTagDefinitionCandidates(transition.tagID)
	if err != nil {
		return err
	}
	if len(transition.candidates) == 0 {
		return errors.New("tag deletion fabricates an audited mutation without affected members")
	}
	if err := requireAuditedTagScopeFanout("deletion", scopeIDs, transition.candidates); err != nil {
		return err
	}
	if err := replay.validateTagDeleteEvents(
		mutation.Record, operationID, transition, eventRecords, usedEvents,
	); err != nil {
		return err
	}
	if err := replay.validateMemberStateChanges(
		mutation.Record, auditedTagCandidateNodeIDs(transition.candidates),
	); err != nil {
		return err
	}
	bindings, err := AuditRecordListField(mutation.Record, "baselines")
	if err != nil {
		return err
	}
	if len(bindings) != 0 {
		return errors.New("tag deletion cannot bind an enrollment baseline")
	}
	if err := requireAuditAbsentFields(
		mutation.Record, AuditTopologyDeltaField, "path_effect_digest", "witness_change_digest",
	); err != nil {
		return err
	}
	for _, field := range []string{"path_effect_count", AuditWitnessChangeCountField} {
		if err := requireAuditUnsigned(mutation.Record, field, 0); err != nil {
			return err
		}
	}
	if err := requireAuditUnsigned(
		mutation.Record, AuditAttachedMetadataChangeCountField, transition.changeCount,
	); err != nil {
		return err
	}
	if err := requireAuditDigest(
		mutation.Record, "attached_metadata_change_digest", transition.digest,
	); err != nil {
		return err
	}
	if err := replay.advanceScopes(vaultID, mutation, scopeIDs, scopeEntries); err != nil {
		return err
	}
	if err := replay.advanceAllocation(
		vaultID, operationID, mutation, allocation, transition.digest, transition.changeCount,
	); err != nil {
		return err
	}
	return replay.applyTagDeletionState(transition, &mutation.Record)
}

func (replay *AuditedHistoryReplay) validateTagDeleteEvents(
	mutation audit.Record, operationID string, transition replayedTagDeletion,
	eventRecords map[string]StoredAuditRecord, usedEvents map[string]bool,
) error {
	events, err := AuditRecordListField(mutation, "events")
	if err != nil {
		return err
	}
	if len(events) != len(transition.candidates)*2 {
		return errors.New("tag deletion event set does not match assigned audited nodes")
	}
	ordinal := uint64(0)
	for _, candidate := range transition.candidates {
		state := replay.States[candidate.nodeID]
		revision, err := AuditUnsignedField(state, "node_revision")
		if err != nil {
			return err
		}
		current, err := AuditOptionalUUIDField(state, "current_version_id")
		if err != nil {
			return err
		}
		expected := []struct {
			kind       string
			attachment audit.Record
		}{
			{"tag_delete", transition.definition},
			{"tag_unassign", transition.assignments[candidate.nodeID]},
		}
		for _, item := range expected {
			event := events[ordinal]
			if err := validateAuditEventWrapper(
				operationID, ordinal, event, eventRecords, usedEvents,
			); err != nil {
				return err
			}
			if err := validateTagDeleteEvent(
				mutation, event, operationID, ordinal, candidate.nodeID, revision, current,
				candidate.scopeID, item.kind, item.attachment,
			); err != nil {
				return err
			}
			ordinal++
		}
	}
	return nil
}

func validateTagDeleteEvent(
	mutation, event audit.Record, operationID string, ordinal, nodeID, revision uint64,
	current *string, scopeID, kind string, attachment audit.Record,
) error {
	identity, err := AttachedAuditIdentity(attachment)
	if err != nil {
		return err
	}
	storedIdentity, err := AuditNestedField(event, "attachment_identity")
	if err != nil || !AuditRecordEqual(storedIdentity, identity) {
		return fmt.Errorf("%s event identity does not match its attachment", kind)
	}
	checks := []func() error{
		func() error { return requireAuditUUID(event, AuditOperationIDField, operationID) },
		func() error { return requireAuditUnsigned(event, vaultrecord.MetadataNodeIDField, nodeID) },
		func() error { return RequireAuditText(event, "event_kind", kind) },
		func() error { return requireAuditUUID(event, AuditScopeIDField, scopeID) },
		func() error { return RequireAuditText(event, "attachment_kind", attachment.Kind) },
		func() error { return requireAuditUnsigned(event, AuditEventOrdinalField, ordinal) },
		func() error { return requireAuditUnsigned(event, "prior_node_revision", revision) },
		func() error { return requireAuditUnsigned(event, "resulting_node_revision", revision+1) },
		func() error { return requireAuditOptionalUUID(event, "prior_current_version_id", current) },
		func() error { return requireAuditOptionalUUID(event, "resulting_current_version_id", current) },
		func() error { return requireMatchingEventEnvelope(mutation, event) },
		func() error {
			return requireAuditAbsentFields(
				event, AuditTargetNodeIDField, AuditSourceVersionIDField, AuditTopologyDeltaField,
				AuditBaselineDigestField, AuditPostField,
			)
		},
	}
	for _, check := range checks {
		if err := check(); err != nil {
			return err
		}
	}
	pre, err := AuditNestedField(event, AuditPreField)
	if err != nil || !AuditRecordEqual(pre, attachment) {
		return fmt.Errorf("%s event pre-state does not match its delta", kind)
	}
	return nil
}

func (replay *AuditedHistoryReplay) applyTagDeletionState(
	transition replayedTagDeletion, mutation *audit.Record,
) error {
	definitionKey, err := AttachedAuditKey(transition.definition)
	if err != nil {
		return err
	}
	delete(replay.Attachments, definitionKey)
	for _, assignment := range transition.assignments {
		key, err := AttachedAuditKey(assignment)
		if err != nil {
			return err
		}
		delete(replay.Attachments, key)
	}
	return replay.applyTagAffectedNodeState(
		auditedTagCandidateNodeIDs(transition.candidates), mutation,
	)
}
