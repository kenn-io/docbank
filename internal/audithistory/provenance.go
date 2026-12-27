package audithistory

import (
	"errors"
	"fmt"
	"unicode/utf8"

	"go.kenn.io/docbank/internal/audit"
	"go.kenn.io/docbank/internal/query"
	"go.kenn.io/docbank/internal/vaultrecord"
)

const auditCurrentVersionIDField = "current_version_id"

const auditNodeRevisionField = "node_revision"

const auditPathEffectCountField = "path_effect_count"

type ReplayedProvenanceMutation struct {
	nodeID      uint64
	ingest      audit.Record
	provenance  audit.Record
	binding     audit.Record
	digest      string
	eventKind   string
	ingestAdded bool
}

func (replay *AuditedHistoryReplay) ApplyProvenanceMutation(
	vaultID string, mutation, allocation, scopeEntry StoredAuditRecord,
	deltaRecords, eventRecords map[string]StoredAuditRecord,
	usedDeltas, usedEvents map[string]bool,
) error {
	operationID, err := AuditUUIDField(mutation.Record, AuditOperationIDField)
	if err != nil {
		return err
	}
	sequence := replay.AllocationCount + 1
	if err := requireAuditUUID(mutation.Record, AuditVaultIDField, vaultID); err != nil {
		return err
	}
	auditSequence, err := PositiveAuditInteger("operation sequence", sequence)
	if err != nil {
		return err
	}
	if err := requireAuditUnsigned(mutation.Record, "operation_sequence", auditSequence); err != nil {
		return err
	}
	if err := requireAuditAbsent(mutation.Record, "grouping_id"); err != nil {
		return err
	}
	eventKind, err := auditedMutationFirstEventKind(mutation.Record)
	if err != nil {
		return err
	}
	var transition ReplayedProvenanceMutation
	if eventKind == "ingest_observe" {
		transition, err = replay.ValidateIngestObservationDelta(
			mutation.Record, operationID, deltaRecords, usedDeltas,
		)
	} else {
		transition, err = replay.ValidateProvenanceAppendDelta(
			mutation.Record, operationID, deltaRecords, usedDeltas,
		)
	}
	if err != nil {
		return err
	}
	if err := replay.ValidateProvenanceMutationEvent(
		operationID, mutation.Record, transition, eventRecords, usedEvents,
	); err != nil {
		return err
	}
	if err := replay.validateMemberStateChanges(mutation.Record, []uint64{transition.nodeID}); err != nil {
		return err
	}
	bindings, err := AuditRecordListField(mutation.Record, "baselines")
	if err != nil {
		return err
	}
	if len(bindings) != 0 {
		return errors.New("provenance mutation cannot bind an enrollment baseline")
	}
	if err := requireAuditAbsentFields(
		mutation.Record, AuditTopologyDeltaField, "path_effect_digest", "witness_change_digest",
	); err != nil {
		return err
	}
	for _, field := range []string{auditPathEffectCountField, AuditWitnessChangeCountField} {
		if err := requireAuditUnsigned(mutation.Record, field, 0); err != nil {
			return err
		}
	}
	changeCount := uint64(1)
	if transition.ingestAdded {
		changeCount = 2
	}
	if transition.binding.Kind != "" {
		changeCount++
	}
	if err := requireAuditUnsigned(mutation.Record, AuditAttachedMetadataChangeCountField, changeCount); err != nil {
		return err
	}
	if err := requireAuditDigest(mutation.Record, "attached_metadata_change_digest", transition.digest); err != nil {
		return err
	}
	if err := replay.advanceScope(vaultID, mutation, scopeEntry); err != nil {
		return err
	}
	if err := replay.advanceAllocation(vaultID, operationID, mutation, allocation, transition.digest, changeCount); err != nil {
		return err
	}
	return replay.applyProvenanceMutationState(transition, mutation.Record)
}

func (replay *AuditedHistoryReplay) ValidateProvenanceAppendDelta(
	mutation audit.Record, operationID string,
	deltaRecords map[string]StoredAuditRecord, usedDeltas map[string]bool,
) (ReplayedProvenanceMutation, error) {
	digest, err := AuditDigestField(mutation, "attached_metadata_change_digest")
	if err != nil {
		return ReplayedProvenanceMutation{}, err
	}
	delta, ok := deltaRecords[digest]
	if !ok || usedDeltas[digest] {
		return ReplayedProvenanceMutation{}, errors.New("provenance mutation lacks one unique attached-metadata delta")
	}
	if err := requireAuditUUID(delta.Record, AuditOperationIDField, operationID); err != nil {
		return ReplayedProvenanceMutation{}, err
	}
	changes, err := AuditRecordListField(delta.Record, "changes")
	if err != nil || len(changes) != 2 {
		return ReplayedProvenanceMutation{}, errors.New("provenance mutation must contain ingest and provenance changes")
	}
	var change, ingestChange audit.Record
	for _, candidate := range changes {
		kind, kindErr := AuditTextField(candidate, "record_kind")
		if kindErr != nil {
			return ReplayedProvenanceMutation{}, kindErr
		}
		_, hasPre, preErr := optionalNestedAuditRecord(candidate, AuditPreField)
		if preErr != nil || hasPre {
			return ReplayedProvenanceMutation{}, errors.New("provenance mutation changes an existing attachment")
		}
		_, hasPost, postErr := optionalNestedAuditRecord(candidate, AuditPostField)
		if postErr != nil || !hasPost {
			return ReplayedProvenanceMutation{}, errors.New("provenance mutation lacks an added attachment")
		}
		switch kind {
		case vaultrecord.MetadataProvenanceType:
			if change.Kind != "" {
				return ReplayedProvenanceMutation{}, errors.New("provenance mutation repeats its fact change")
			}
			change = candidate
		case vaultrecord.MetadataIngestType:
			if ingestChange.Kind != "" {
				return ReplayedProvenanceMutation{}, errors.New("provenance mutation repeats its ingest change")
			}
			ingestChange = candidate
		default:
			return ReplayedProvenanceMutation{}, fmt.Errorf("provenance mutation carries unsupported attachment %q", kind)
		}
	}
	if change.Kind == "" || ingestChange.Kind == "" {
		return ReplayedProvenanceMutation{}, errors.New("provenance mutation must add one ingest and one fact")
	}
	ingestPost, err := ValidateAuditedIngestAddition(ingestChange)
	if err != nil {
		return ReplayedProvenanceMutation{}, err
	}
	ingestKey, err := AttachedAuditKey(ingestPost)
	if err != nil {
		return ReplayedProvenanceMutation{}, err
	}
	if _, exists := replay.Attachments[ingestKey]; exists {
		return ReplayedProvenanceMutation{}, errors.New("provenance mutation reuses ingest identity")
	}
	post, _, err := optionalNestedAuditRecord(change, AuditPostField)
	if err != nil {
		return ReplayedProvenanceMutation{}, err
	}
	ingestID, err := AuditUUIDField(ingestPost, "ingest_id")
	if err != nil {
		return ReplayedProvenanceMutation{}, err
	}
	if err := validateReplayedIngest(ingestPost); err != nil {
		return ReplayedProvenanceMutation{}, err
	}
	if err := validateReplayedProvenance(post, ingestID); err != nil {
		return ReplayedProvenanceMutation{}, err
	}
	identity, err := AttachedAuditIdentity(post)
	if err != nil {
		return ReplayedProvenanceMutation{}, err
	}
	storedIdentity, err := AuditNestedField(change, "stable_identity")
	if err != nil || !AuditRecordEqual(storedIdentity, identity) {
		return ReplayedProvenanceMutation{}, errors.New("provenance delta identity does not match its record")
	}
	nodeID, err := AuditUnsignedField(post, vaultrecord.MetadataNodeIDField)
	if err != nil || !replay.memberSet[nodeID] {
		return ReplayedProvenanceMutation{}, fmt.Errorf("provenance mutation targets unaudited node %d", nodeID)
	}
	topologyIndex, ok := replay.TopologyIndex[nodeID]
	if !ok {
		return ReplayedProvenanceMutation{}, fmt.Errorf("provenance mutation target %d is absent from topology", nodeID)
	}
	nodeKind, err := AuditTextField(replay.Topology[topologyIndex], "node_kind")
	if err != nil {
		return ReplayedProvenanceMutation{}, err
	}
	if nodeKind != vaultrecord.NodeKindFile {
		return ReplayedProvenanceMutation{}, fmt.Errorf("provenance mutation targets non-file node %d", nodeID)
	}
	provenanceID, err := AuditDigestField(post, "identity")
	if err != nil {
		return ReplayedProvenanceMutation{}, err
	}
	key, err := AttachedAuditKey(post)
	if err != nil {
		return ReplayedProvenanceMutation{}, err
	}
	if _, exists := replay.Attachments[key]; exists {
		return ReplayedProvenanceMutation{}, fmt.Errorf("provenance mutation reuses identity %s", provenanceID)
	}
	supersedes, err := AuditOptionalDigestField(post, "supersedes")
	if err != nil {
		return ReplayedProvenanceMutation{}, err
	}
	if supersedes != nil {
		if err := replay.requireSupersedableProvenance(nodeID, *supersedes); err != nil {
			return ReplayedProvenanceMutation{}, err
		}
	}
	eventKind := "provenance_add"
	if supersedes != nil {
		eventKind = "provenance_supersede"
	}
	usedDeltas[digest] = true
	return ReplayedProvenanceMutation{
		nodeID: nodeID, provenance: post, digest: digest,
		ingest: ingestPost, ingestAdded: true, eventKind: eventKind,
	}, nil
}

func validateReplayedProvenance(record audit.Record, newIngest string) error {
	if record.Kind != vaultrecord.MetadataProvenanceType {
		return errors.New("provenance attachment has the wrong record kind")
	}
	nodeID, err := AuditUnsignedField(record, vaultrecord.MetadataNodeIDField)
	if err != nil {
		return err
	}
	ingestID, err := AuditUUIDField(record, "ingest_id")
	if err != nil {
		return err
	}
	if ingestID != newIngest {
		return errors.New("provenance fact does not bind its new ingest")
	}
	path, ok := AuditFieldBytes(record, "original_path")
	if !ok || len(path) == 0 || !utf8.Valid(path) {
		return errors.New("provenance attachment has invalid original path")
	}
	mtime, err := AuditOptionalTimestampField(record, "original_mtime")
	if err != nil {
		return err
	}
	supersedes, err := AuditOptionalDigestField(record, "supersedes")
	if err != nil {
		return err
	}
	identity, err := AuditDigestField(record, "identity")
	if err != nil {
		return err
	}
	ingestValue, err := audit.UUID(ingestID)
	if err != nil {
		return err
	}
	identityRecord := audit.Record{Kind: "provenance_identity", Fields: []audit.Field{
		{Name: "node_id", Value: audit.Unsigned(nodeID)},
		{Name: "ingest_id", Value: ingestValue},
		{Name: "original_path", Value: audit.Bytes(path)},
		{Name: "original_mtime", Value: audit.Absent()},
		{Name: "supersedes", Value: audit.Absent()},
	}}
	if mtime != nil {
		identityRecord.Fields[3].Value, err = audit.Timestamp(*mtime)
		if err != nil {
			return err
		}
	}
	if supersedes != nil {
		identityRecord.Fields[4].Value, err = audit.DigestHex(*supersedes)
		if err != nil {
			return err
		}
	}
	digest, err := HashAuditRecord(identityRecord)
	if err != nil {
		return err
	}
	if digest.Text != identity {
		return errors.New("provenance attachment identity does not match its immutable fields")
	}
	return nil
}

func AuditFieldBytes(record audit.Record, name string) ([]byte, bool) {
	value, err := AuditField(record, name)
	if err != nil {
		return nil, false
	}
	bytes, ok := value.BytesValue()
	return bytes, ok
}

func (replay *AuditedHistoryReplay) requireSupersedableProvenance(nodeID uint64, identity string) error {
	predecessor, err := replay.activeProvenanceRecord(nodeID, identity)
	if err != nil {
		return err
	}
	ingestID, err := AuditField(predecessor, "ingest_id")
	if err != nil {
		return err
	}
	key, err := AttachedAuditKey(audit.Record{Kind: vaultrecord.MetadataIngestType, Fields: []audit.Field{
		{Name: "ingest_id", Value: ingestID},
	}})
	if err != nil {
		return err
	}
	ingest, ok := replay.Attachments[key]
	if !ok {
		return errors.New("provenance predecessor references missing ingest")
	}
	sourceKind, err := AuditTextField(ingest, "source_kind")
	if err != nil {
		return err
	}
	if !query.IsEmbeddedSourceKind(sourceKind) {
		return errors.New("operational ingest provenance cannot be superseded")
	}
	return nil
}

func (replay *AuditedHistoryReplay) activeProvenanceRecord(
	nodeID uint64, identity string,
) (audit.Record, error) {
	var found bool
	var result audit.Record
	for _, record := range replay.Attachments {
		if record.Kind != vaultrecord.MetadataProvenanceType {
			continue
		}
		candidateID, err := AuditDigestField(record, "identity")
		if err != nil {
			return audit.Record{}, err
		}
		candidateNode, err := AuditUnsignedField(record, vaultrecord.MetadataNodeIDField)
		if err != nil {
			return audit.Record{}, err
		}
		if candidateID == identity {
			if candidateNode != nodeID {
				return audit.Record{}, errors.New("provenance predecessor belongs to another node")
			}
			found = true
			result = record
		}
		superseded, err := AuditOptionalDigestField(record, "supersedes")
		if err != nil {
			return audit.Record{}, err
		}
		if superseded != nil && *superseded == identity {
			return audit.Record{}, errors.New("provenance predecessor is already superseded")
		}
	}
	if !found {
		return audit.Record{}, errors.New("provenance predecessor is missing")
	}
	return result, nil
}

func (replay *AuditedHistoryReplay) ValidateProvenanceMutationEvent(
	operationID string, mutation audit.Record, transition ReplayedProvenanceMutation,
	eventRecords map[string]StoredAuditRecord, usedEvents map[string]bool,
) error {
	events, err := AuditRecordListField(mutation, "events")
	if err != nil || len(events) != 1 {
		return errors.New("provenance mutation must contain one scope event")
	}
	event := events[0]
	if err := validateAuditEventWrapper(operationID, 0, event, eventRecords, usedEvents); err != nil {
		return err
	}
	nodeID := transition.nodeID
	identity, err := AttachedAuditIdentity(transition.provenance)
	if err != nil {
		return err
	}
	storedIdentity, err := AuditNestedField(event, "attachment_identity")
	if err != nil || !AuditRecordEqual(storedIdentity, identity) {
		return errors.New("provenance event identity does not match its attachment")
	}
	eventKind := transition.eventKind
	var expectedPre audit.Record
	if eventKind == "provenance_supersede" {
		supersedes, err := AuditOptionalDigestField(transition.provenance, "supersedes")
		if err != nil || supersedes == nil {
			return errors.New("provenance supersession lacks its predecessor")
		}
		expectedPre, err = replay.activeProvenanceRecord(nodeID, *supersedes)
		if err != nil {
			return err
		}
	}
	state := replay.States[nodeID]
	priorRevision, err := AuditUnsignedField(state, auditNodeRevisionField)
	if err != nil {
		return err
	}
	current, err := AuditOptionalUUIDField(state, auditCurrentVersionIDField)
	if err != nil {
		return err
	}
	checks := []func() error{
		func() error { return requireAuditUUID(event, AuditOperationIDField, operationID) },
		func() error { return requireAuditUnsigned(event, vaultrecord.MetadataNodeIDField, nodeID) },
		func() error { return RequireAuditText(event, "event_kind", eventKind) },
		func() error { return requireAuditUUID(event, AuditScopeIDField, replay.scopeID) },
		func() error { return RequireAuditText(event, "attachment_kind", vaultrecord.MetadataProvenanceType) },
		func() error { return requireAuditUnsigned(event, AuditEventOrdinalField, 0) },
		func() error { return requireAuditUnsigned(event, "prior_node_revision", priorRevision) },
		func() error { return requireAuditUnsigned(event, "resulting_node_revision", priorRevision+1) },
		func() error { return requireAuditOptionalUUID(event, "prior_current_version_id", current) },
		func() error { return requireAuditOptionalUUID(event, "resulting_current_version_id", current) },
		func() error { return requireMatchingEventEnvelope(mutation, event) },
		func() error {
			return requireAuditAbsentFields(event, "target_node_id", "source_version_id", AuditTopologyDeltaField, "baseline_digest")
		},
		func() error {
			pre, hasPre, err := optionalNestedAuditRecord(event, AuditPreField)
			if err != nil {
				return err
			}
			if eventKind == "provenance_supersede" {
				if !hasPre || !AuditRecordEqual(pre, expectedPre) {
					return errors.New("provenance event pre-state does not match its predecessor")
				}
				return nil
			}
			if hasPre {
				return errors.New("provenance event unexpectedly has a pre-state")
			}
			return nil
		},
	}
	for _, check := range checks {
		if err := check(); err != nil {
			return err
		}
	}
	post, err := AuditNestedField(event, AuditPostField)
	if err != nil || !AuditRecordEqual(post, transition.provenance) {
		return errors.New("provenance event post-state does not match its delta")
	}
	return nil
}

func (replay *AuditedHistoryReplay) applyProvenanceMutationState(
	transition ReplayedProvenanceMutation, mutation audit.Record,
) error {
	key, err := AttachedAuditKey(transition.provenance)
	if err != nil {
		return err
	}
	replay.Attachments[key] = transition.provenance
	if transition.binding.Kind != "" {
		bindingKey, err := AttachedAuditKey(transition.binding)
		if err != nil {
			return err
		}
		replay.Attachments[bindingKey] = transition.binding
	}
	if transition.ingestAdded {
		ingestKey, err := AttachedAuditKey(transition.ingest)
		if err != nil {
			return err
		}
		replay.Attachments[ingestKey] = transition.ingest
	}
	state := replay.States[transition.nodeID]
	revision, err := AuditUnsignedField(state, auditNodeRevisionField)
	if err != nil {
		return err
	}
	current, err := AuditField(state, auditCurrentVersionIDField)
	if err != nil {
		return err
	}
	replay.States[transition.nodeID] = audit.Record{Kind: "member_state", Fields: []audit.Field{
		{Name: vaultrecord.MetadataNodeIDField, Value: audit.Unsigned(transition.nodeID)},
		{Name: auditNodeRevisionField, Value: audit.Unsigned(revision + 1)},
		{Name: auditCurrentVersionIDField, Value: current},
	}}
	index, ok := replay.TopologyIndex[transition.nodeID]
	if !ok {
		return fmt.Errorf("audited node %d is absent from topology replay", transition.nodeID)
	}
	modifiedAt, err := AuditField(mutation, AuditRecordedAtField)
	if err != nil {
		return err
	}
	replay.Topology[index], err = ReplaceAuditRecordField(replay.Topology[index], "modified_at", modifiedAt)
	return err
}

func validateReplayedIngest(record audit.Record) error {
	if record.Kind != vaultrecord.MetadataIngestType {
		return errors.New("provenance mutation ingest has the wrong record kind")
	}
	if _, err := AuditUUIDField(record, "ingest_id"); err != nil {
		return err
	}
	if _, err := AuditTimestampField(record, "started_at"); err != nil {
		return err
	}
	sourceKind, err := AuditTextField(record, "source_kind")
	if err != nil {
		return err
	}
	if !query.IsEmbeddedSourceKind(sourceKind) || len(sourceKind) == len(vaultrecord.CallerSuppliedSourceKindPrefix) {
		return errors.New("provenance mutation ingest requires a non-empty caller-supplied source kind")
	}
	description, err := AuditField(record, "source_desc")
	if err != nil {
		return err
	}
	if value, ok := description.BytesValue(); !ok || len(value) == 0 || !utf8.Valid(value) {
		return errors.New("provenance mutation ingest has invalid source description")
	}
	return nil
}
