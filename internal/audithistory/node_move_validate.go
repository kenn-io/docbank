package audithistory

import (
	"errors"
	"fmt"
	"slices"

	"go.kenn.io/docbank/internal/audit"
	"go.kenn.io/docbank/internal/vaultrecord"
)

type ReplayedTopologyMutation struct {
	topologyDigest, pathEffectDigest string
	postTopology                     []audit.Record
	effects                          []audit.Record
	changedIDs                       []uint64
}

func (replay *AuditedHistoryReplay) applyNodeMove(
	vaultID string, mutation, allocation, scopeEntry StoredAuditRecord,
	topologyRecords, pathEffectRecords, eventRecords map[string]StoredAuditRecord,
	usedTopology, usedPathEffects, usedEvents map[string]bool,
) error {
	operationID, err := AuditUUIDField(mutation.Record, AuditOperationIDField)
	if err != nil {
		return err
	}
	if err := requireAuditUUID(mutation.Record, AuditVaultIDField, vaultID); err != nil {
		return err
	}
	nextSequence, err := PositiveAuditInteger(
		"operation sequence", replay.AllocationCount+1,
	)
	if err != nil {
		return err
	}
	if err := requireAuditUnsigned(
		mutation.Record, "operation_sequence", nextSequence,
	); err != nil {
		return err
	}
	if err := requireAuditAbsent(mutation.Record, "grouping_id"); err != nil {
		return err
	}
	bindings, err := AuditRecordListField(mutation.Record, "baselines")
	if err != nil {
		return err
	}
	if len(bindings) != 0 {
		return errors.New("in-scope move cannot bind an enrollment baseline")
	}
	move, err := replay.validateNodeMoveTopology(
		mutation.Record, operationID, topologyRecords, usedTopology,
	)
	if err != nil {
		return err
	}
	expectedEffects, err := replay.deriveNodeMovePathEffects(move.postTopology)
	if err != nil {
		return err
	}
	if err := replay.validateTopologyPathEffects(
		mutation.Record, operationID, &move, expectedEffects,
		pathEffectRecords, usedPathEffects,
	); err != nil {
		return err
	}
	if err := replay.validateMemberStateChanges(mutation.Record, move.changedIDs); err != nil {
		return err
	}
	if err := replay.validateTopologyEvents(
		mutation.Record, operationID, move, eventRecords, usedEvents,
	); err != nil {
		return err
	}
	if err := requireAuditAbsentFields(
		mutation.Record, "witness_change_digest", "attached_metadata_change_digest",
	); err != nil {
		return err
	}
	if err := requireAuditUnsigned(mutation.Record, AuditWitnessChangeCountField, 0); err != nil {
		return err
	}
	if err := requireAuditUnsigned(mutation.Record, AuditAttachedMetadataChangeCountField, 0); err != nil {
		return err
	}
	if err := replay.advanceScope(vaultID, mutation, scopeEntry); err != nil {
		return err
	}
	if err := replay.advanceTopologyAllocation(
		vaultID, operationID, mutation, allocation, move,
	); err != nil {
		return err
	}
	return replay.applyTopologyState(move)
}

func (replay *AuditedHistoryReplay) validateNodeMoveTopology(
	mutation audit.Record, operationID string,
	topologyRecords map[string]StoredAuditRecord, usedTopology map[string]bool,
) (ReplayedTopologyMutation, error) {
	digest, err := AuditDigestField(mutation, AuditTopologyDeltaField)
	if err != nil {
		return ReplayedTopologyMutation{}, err
	}
	delta, ok := topologyRecords[digest]
	if !ok || usedTopology[digest] {
		return ReplayedTopologyMutation{}, errors.New("node move lacks one unique topology delta")
	}
	if err := requireAuditUUID(delta.Record, AuditOperationIDField, operationID); err != nil {
		return ReplayedTopologyMutation{}, err
	}
	changes, err := AuditRecordListField(delta.Record, "changes")
	if err != nil {
		return ReplayedTopologyMutation{}, err
	}
	if len(changes) < 2 {
		return ReplayedTopologyMutation{}, errors.New("in-scope move topology must change at least two nodes")
	}
	postTopology := slices.Clone(replay.Topology)
	changedIDs := make([]uint64, 0, len(changes))
	movedIDs := make(map[uint64]bool)
	requiredParents := make(map[uint64]bool)
	for _, change := range changes {
		nodeID, err := AuditUnsignedField(change, vaultrecord.MetadataNodeIDField)
		if err != nil {
			return ReplayedTopologyMutation{}, err
		}
		if !replay.memberSet[nodeID] {
			return ReplayedTopologyMutation{}, fmt.Errorf("in-scope move changes unaudited node %d", nodeID)
		}
		pre, preErr := optionalAuditNestedField(change, "pre")
		post, postErr := optionalAuditNestedField(change, "post")
		if preErr != nil || postErr != nil || pre == nil || post == nil {
			return ReplayedTopologyMutation{}, errors.New("in-scope move requires complete topology sides")
		}
		index, ok := replay.TopologyIndex[nodeID]
		if !ok || !AuditRecordEqual(replay.Topology[index], *pre) {
			return ReplayedTopologyMutation{}, fmt.Errorf("node move pre-state for %d does not match replay", nodeID)
		}
		pathChanged, priorParent, resultingParent, err := validateNodeMoveTopologyChange(
			mutation, *pre, *post,
		)
		if err != nil {
			return ReplayedTopologyMutation{}, err
		}
		if pathChanged {
			movedIDs[nodeID] = true
			requiredParents[priorParent], requiredParents[resultingParent] = true, true
		}
		postTopology[index] = *post
		changedIDs = append(changedIDs, nodeID)
	}
	if !slices.IsSorted(changedIDs) {
		return ReplayedTopologyMutation{}, errors.New(
			"node move topology changes are not in canonical node order",
		)
	}
	if len(movedIDs) == 0 {
		return ReplayedTopologyMutation{}, errors.New("node move topology changes no path directly")
	}
	expectedChanges := make(map[uint64]bool, len(movedIDs)+len(requiredParents))
	for nodeID := range movedIDs {
		expectedChanges[nodeID] = true
	}
	for parentID := range requiredParents {
		expectedChanges[parentID] = true
		if !slices.Contains(changedIDs, parentID) {
			return ReplayedTopologyMutation{}, errors.New("node move topology lacks a changed parent state")
		}
		if err := requireLiveDirectoryTopology(postTopology, parentID); err != nil {
			return ReplayedTopologyMutation{}, err
		}
	}
	if len(changes) != len(expectedChanges) {
		return ReplayedTopologyMutation{}, errors.New("node move topology has an unexpected changed-node set")
	}
	affectsTrashOrigin, err := AuditMoveAffectsTrashOrigin(
		replay.Topology, replay.memberSet, movedIDs,
	)
	if err != nil {
		return ReplayedTopologyMutation{}, err
	}
	if affectsTrashOrigin != 0 {
		return ReplayedTopologyMutation{}, errors.New(
			"node move changes a retained trash-origin path without recording trash effects",
		)
	}
	if err := ValidateReplayedAuditTopology(postTopology); err != nil {
		return ReplayedTopologyMutation{}, fmt.Errorf("validating node move topology: %w", err)
	}
	usedTopology[digest] = true
	return ReplayedTopologyMutation{
		topologyDigest: digest, postTopology: postTopology, changedIDs: changedIDs,
	}, nil
}

func AuditMoveAffectsTrashOrigin(
	topology []audit.Record, memberSet map[uint64]bool, movedIDs map[uint64]bool,
) (uint64, error) {
	nodes, err := replayAuditTopology(topology)
	if err != nil {
		return 0, err
	}
	var affected uint64
	for nodeID, node := range nodes {
		if !memberSet[nodeID] || node.originParent == nil {
			continue
		}
		current := *node.originParent
		seen := make(map[uint64]bool)
		for {
			if movedIDs[current] && (affected == 0 || current < affected) {
				affected = current
			}
			if seen[current] {
				return 0, errors.New("audit trash-origin topology contains a cycle")
			}
			seen[current] = true
			parent, ok := nodes[current]
			if !ok {
				return 0, fmt.Errorf("audit trash origin references missing node %d", current)
			}
			next, err := auditHistoricalParent(parent)
			if err != nil {
				return 0, err
			}
			if next == nil {
				break
			}
			current = *next
		}
	}
	return affected, nil
}

// auditHistoricalParent's live SQL counterpart is auditMoveAffectsTrashOriginTx.
func auditHistoricalParent(node replayAuditTopologyNode) (*uint64, error) {
	originValue, err := AuditField(node.record, AuditOriginField)
	if err != nil {
		return nil, err
	}
	if originValue.IsAbsent() {
		return node.parentID, nil
	}
	origin, ok := originValue.RecordValue()
	if !ok {
		return nil, errors.New("audit topology contains an invalid trash origin")
	}
	switch origin.Kind {
	case "unknown_origin":
		return nil, nil //nolint:nilnil // Unknown origin deliberately terminates the historical path.
	case "known_origin":
		parentID, err := AuditUnsignedField(origin, AuditParentIDField)
		if err != nil {
			return nil, err
		}
		return &parentID, nil
	default:
		return nil, fmt.Errorf("audit topology contains unsupported origin %q", origin.Kind)
	}
}

func validateNodeMoveTopologyChange(
	mutation, pre, post audit.Record,
) (bool, uint64, uint64, error) {
	preID, err := AuditUnsignedField(pre, vaultrecord.MetadataNodeIDField)
	if err != nil {
		return false, 0, 0, err
	}
	if err := requireAuditUnsigned(post, vaultrecord.MetadataNodeIDField, preID); err != nil {
		return false, 0, 0, err
	}
	preParent, err := auditOptionalParentIDField(pre)
	if err != nil {
		return false, 0, 0, err
	}
	postParent, err := auditOptionalParentIDField(post)
	if err != nil {
		return false, 0, 0, err
	}
	preName, err := auditNameBytesField(pre)
	if err != nil {
		return false, 0, 0, err
	}
	postName, err := auditNameBytesField(post)
	if err != nil {
		return false, 0, 0, err
	}
	parentsEqual := (preParent == nil) == (postParent == nil) &&
		(preParent == nil || *preParent == *postParent)
	pathChanged := !parentsEqual || !slices.Equal(preName, postName)
	if pathChanged && (preParent == nil || postParent == nil) {
		return false, 0, 0, errors.New("node move cannot add or remove the vault root")
	}
	modifiedAt, err := AuditField(mutation, AuditRecordedAtField)
	if err != nil {
		return false, 0, 0, err
	}
	expected, err := ReplaceAuditRecordField(pre, "modified_at", modifiedAt)
	if err != nil {
		return false, 0, 0, err
	}
	if pathChanged {
		expected, err = ReplaceAuditRecordField(expected, "parent_id", audit.Unsigned(*postParent))
		if err != nil {
			return false, 0, 0, err
		}
		expected, err = ReplaceAuditRecordField(expected, "name", audit.Bytes(postName))
		if err != nil {
			return false, 0, 0, err
		}
	}
	if !AuditRecordEqual(expected, post) {
		return false, 0, 0, fmt.Errorf("node move post-state for %d has unsupported changes", preID)
	}
	if !pathChanged {
		return false, 0, 0, nil
	}
	return true, *preParent, *postParent, nil
}

func auditNameBytesField(record audit.Record) ([]byte, error) {
	value, err := AuditField(record, "name")
	if err != nil {
		return nil, err
	}
	result, ok := value.BytesValue()
	if !ok {
		return nil, fmt.Errorf("audit field %s.name is not bytes", record.Kind)
	}
	return result, nil
}

func requireLiveDirectoryTopology(topology []audit.Record, nodeID uint64) error {
	for _, node := range topology {
		id, err := AuditUnsignedField(node, vaultrecord.MetadataNodeIDField)
		if err != nil {
			return err
		}
		if id != nodeID {
			continue
		}
		if err := RequireAuditText(node, "node_kind", vaultrecord.NodeKindDir); err != nil {
			return err
		}
		return RequireAuditText(node, AuditStateField, AuditNodeStateLive)
	}
	return fmt.Errorf("node move parent %d is absent from topology", nodeID)
}

func (replay *AuditedHistoryReplay) validateTopologyPathEffects(
	mutation audit.Record, operationID string, transition *ReplayedTopologyMutation,
	expected []audit.Record, pathEffectRecords map[string]StoredAuditRecord,
	usedPathEffects map[string]bool,
) error {
	digest, err := AuditDigestField(mutation, "path_effect_digest")
	if err != nil {
		return err
	}
	list, ok := pathEffectRecords[digest]
	if !ok || usedPathEffects[digest] {
		return errors.New("topology mutation lacks one unique path-effect list")
	}
	if err := requireAuditUUID(list.Record, AuditOperationIDField, operationID); err != nil {
		return err
	}
	if err := requireAuditDigest(
		list.Record, AuditTopologyDeltaField, transition.topologyDigest,
	); err != nil {
		return err
	}
	stored, err := AuditRecordListField(list.Record, "effects")
	if err != nil {
		return err
	}
	if len(expected) == 0 || !equalAuditRecordLists(stored, expected) {
		return errors.New("topology path effects do not match replayed topology")
	}
	if err := requireAuditUnsigned(mutation, "path_effect_count", uint64(len(expected))); err != nil {
		return err
	}
	if err := requireAuditDigest(mutation, "path_effect_digest", digest); err != nil {
		return err
	}
	transition.pathEffectDigest, transition.effects = digest, expected
	usedPathEffects[digest] = true
	return nil
}

func (replay *AuditedHistoryReplay) deriveNodeMovePathEffects(
	postTopology []audit.Record,
) ([]audit.Record, error) {
	scopeID, err := audit.UUID(replay.scopeID)
	if err != nil {
		return nil, err
	}
	live, err := audit.Text(AuditNodeStateLive)
	if err != nil {
		return nil, err
	}
	memberIDs := slices.Clone(replay.members)
	slices.Sort(memberIDs)
	var effects []audit.Record
	for _, nodeID := range memberIDs {
		priorPath, priorLive, err := auditLivePath(
			replay.Topology, replay.TopologyIndex, nodeID,
		)
		if err != nil {
			return nil, err
		}
		postPath, postLive, err := auditLivePath(
			postTopology, replay.TopologyIndex, nodeID,
		)
		if err != nil {
			return nil, err
		}
		if !priorLive || !postLive || slices.Equal(priorPath, postPath) {
			continue
		}
		effects = append(effects, audit.Record{Kind: "path_effect", Fields: []audit.Field{
			{Name: AuditScopeIDField, Value: scopeID},
			{Name: "member_node_id", Value: audit.Unsigned(nodeID)},
			{Name: "old", Value: audit.Nested(audit.Record{Kind: AuditPathStateKind, Fields: []audit.Field{
				{Name: AuditPathField, Value: audit.Bytes(priorPath)}, {Name: AuditStateField, Value: live},
			}})},
			{Name: "new", Value: audit.Nested(audit.Record{Kind: AuditPathStateKind, Fields: []audit.Field{
				{Name: AuditPathField, Value: audit.Bytes(postPath)}, {Name: AuditStateField, Value: live},
			}})},
		}})
	}
	return effects, nil
}

func auditLivePath(
	topology []audit.Record, topologyIndex map[uint64]int, nodeID uint64,
) ([]byte, bool, error) {
	index, ok := topologyIndex[nodeID]
	if !ok {
		return nil, false, fmt.Errorf("audit topology lacks node %d", nodeID)
	}
	current := topology[index]
	state, err := AuditTextField(current, AuditStateField)
	if err != nil {
		return nil, false, err
	}
	if state != AuditNodeStateLive {
		return nil, false, nil
	}
	visited := make(map[uint64]bool)
	var components [][]byte
	for {
		id, err := AuditUnsignedField(current, vaultrecord.MetadataNodeIDField)
		if err != nil {
			return nil, false, err
		}
		if visited[id] {
			return nil, false, errors.New("audit topology contains a live-parent cycle")
		}
		visited[id] = true
		parentID, err := auditOptionalParentIDField(current)
		if err != nil {
			return nil, false, err
		}
		if parentID == nil {
			break
		}
		name, err := auditNameBytesField(current)
		if err != nil {
			return nil, false, err
		}
		components = append(components, name)
		parentIndex, exists := topologyIndex[*parentID]
		if !exists {
			return nil, false, fmt.Errorf("audit topology node %d has missing live parent %d", id, *parentID)
		}
		parent := topology[parentIndex]
		if err := RequireAuditText(parent, AuditStateField, AuditNodeStateLive); err != nil {
			return nil, false, err
		}
		current = parent
	}
	result := []byte{'/'}
	for _, v := range slices.Backward(components) {
		if len(result) > 1 {
			result = append(result, '/')
		}
		result = append(result, v...)
	}
	return result, true, nil
}

func (replay *AuditedHistoryReplay) validateMemberStateChanges(
	mutation audit.Record, changedIDs []uint64,
) error {
	changes, err := AuditRecordListField(mutation, "member_state_changes")
	if err != nil {
		return err
	}
	if len(changes) != len(changedIDs) {
		return errors.New("member-state changes do not match changed nodes")
	}
	for index, nodeID := range changedIDs {
		state := replay.States[nodeID]
		priorRevision, err := AuditUnsignedField(state, "node_revision")
		if err != nil {
			return err
		}
		current, err := AuditOptionalUUIDField(state, "current_version_id")
		if err != nil {
			return err
		}
		change := changes[index]
		checks := []func() error{
			func() error { return requireAuditUnsigned(change, vaultrecord.MetadataNodeIDField, nodeID) },
			func() error { return requireAuditUnsigned(change, "prior_revision", priorRevision) },
			func() error { return requireAuditUnsigned(change, "resulting_revision", priorRevision+1) },
			func() error { return requireAuditOptionalUUID(change, "prior_current_version_id", current) },
			func() error { return requireAuditOptionalUUID(change, "resulting_current_version_id", current) },
		}
		for _, check := range checks {
			if err := check(); err != nil {
				return err
			}
		}
	}
	return nil
}

func (replay *AuditedHistoryReplay) validateTopologyEvents(
	mutation audit.Record, operationID string, transition ReplayedTopologyMutation,
	eventRecords map[string]StoredAuditRecord, usedEvents map[string]bool,
) error {
	events, err := AuditRecordListField(mutation, "events")
	if err != nil {
		return err
	}
	if len(events) != len(transition.effects) {
		return errors.New("topology event set does not match its path effects")
	}
	changed := make(map[uint64]bool, len(transition.changedIDs))
	for _, id := range transition.changedIDs {
		changed[id] = true
	}
	ordinal := uint64(0)
	for index, event := range events {
		effect := transition.effects[index]
		nodeID, err := AuditUnsignedField(effect, "member_node_id")
		if err != nil {
			return err
		}
		if err := validateAuditEventWrapper(
			operationID, ordinal, event, eventRecords, usedEvents,
		); err != nil {
			return err
		}
		state := replay.States[nodeID]
		priorRevision, err := AuditUnsignedField(state, "node_revision")
		if err != nil {
			return err
		}
		resultingRevision := priorRevision
		if changed[nodeID] {
			resultingRevision++
		}
		current, err := AuditOptionalUUIDField(state, "current_version_id")
		if err != nil {
			return err
		}
		pre, err := AuditNestedField(effect, "old")
		if err != nil {
			return err
		}
		post, err := AuditNestedField(effect, "new")
		if err != nil {
			return err
		}
		checks := []func() error{
			func() error { return requireAuditUUID(event, AuditOperationIDField, operationID) },
			func() error { return requireAuditUnsigned(event, vaultrecord.MetadataNodeIDField, nodeID) },
			func() error { return RequireAuditText(event, "event_kind", "node_path") },
			func() error { return requireAuditUUID(event, AuditScopeIDField, replay.scopeID) },
			func() error { return requireAuditUnsigned(event, AuditEventOrdinalField, ordinal) },
			func() error { return requireAuditUnsigned(event, "prior_node_revision", priorRevision) },
			func() error { return requireAuditUnsigned(event, "resulting_node_revision", resultingRevision) },
			func() error { return requireAuditOptionalUUID(event, "prior_current_version_id", current) },
			func() error { return requireAuditOptionalUUID(event, "resulting_current_version_id", current) },
			func() error {
				return requireAuditDigest(
					event, AuditTopologyDeltaField, transition.topologyDigest,
				)
			},
		}
		for _, check := range checks {
			if err := check(); err != nil {
				return err
			}
		}
		if err := requireMatchingEventEnvelope(mutation, event); err != nil {
			return err
		}
		ordinal++
		if err := requireAuditAbsentFields(
			event, "target_node_id", "attachment_kind", "attachment_identity",
			"source_version_id", "baseline_digest",
		); err != nil {
			return err
		}
		eventPre, err := AuditNestedField(event, "pre")
		if err != nil || !AuditRecordEqual(eventPre, pre) {
			return errors.New("topology event pre-state does not match its path effect")
		}
		eventPost, err := AuditNestedField(event, "post")
		if err != nil || !AuditRecordEqual(eventPost, post) {
			return errors.New("topology event post-state does not match its path effect")
		}
	}
	return nil
}

func (replay *AuditedHistoryReplay) advanceTopologyAllocation(
	vaultID, operationID string, mutation, entry StoredAuditRecord,
	transition ReplayedTopologyMutation,
) error {
	nextCount := replay.AllocationCount + 1
	auditCount, err := PositiveAuditInteger("allocation entry count", nextCount)
	if err != nil {
		return err
	}
	checks := []func() error{
		func() error { return requireAuditUUID(entry.Record, AuditVaultIDField, vaultID) },
		func() error { return requireAuditUUID(entry.Record, "lineage_id", replay.lineageID) },
		func() error { return requireAuditUUID(entry.Record, AuditOperationIDField, operationID) },
		func() error { return requireAuditDigest(entry.Record, "previous_head", replay.AllocationHead) },
		func() error { return requireAuditUnsigned(entry.Record, "operation_sequence", auditCount) },
		func() error { return requireAuditUnsigned(entry.Record, "operation_sequence_high_water", auditCount) },
		func() error { return requireAuditUnsigned(entry.Record, "node_id_high_water", replay.nodeHighWater) },
		func() error { return requireAuditBool(entry.Record, "has_audited_mutation", true) },
		func() error { return requireAuditBool(entry.Record, "has_topology_change", true) },
		func() error {
			return requireAuditDigest(
				entry.Record, AuditTopologyDeltaField, transition.topologyDigest,
			)
		},
		func() error { return requireAuditBool(entry.Record, "has_witness_change", false) },
		func() error { return requireAuditUnsigned(entry.Record, AuditWitnessChangeCountField, 0) },
		func() error { return requireAuditAbsent(entry.Record, "witness_change_digest") },
		func() error { return requireAuditBool(entry.Record, "has_attached_metadata_change", false) },
		func() error { return requireAuditUnsigned(entry.Record, AuditAttachedMetadataChangeCountField, 0) },
		func() error { return requireAuditAbsent(entry.Record, "attached_metadata_change_digest") },
	}
	for _, check := range checks {
		if err := check(); err != nil {
			return err
		}
	}
	allocated, err := auditUnsignedListField(entry.Record, "allocated_node_ids")
	if err != nil {
		return err
	}
	if len(allocated) != 0 {
		return errors.New("topology mutation allocation cannot allocate node IDs")
	}
	mutationDigest, err := HashAuditRecord(mutation.Record)
	if err != nil {
		return err
	}
	if err := requireAuditDigest(entry.Record, "mutation_hash", mutationDigest.Text); err != nil {
		return err
	}
	replay.AllocationCount, replay.AllocationHead = nextCount, entry.Digest
	return nil
}

func (replay *AuditedHistoryReplay) applyTopologyState(
	transition ReplayedTopologyMutation,
) error {
	for _, nodeID := range transition.changedIDs {
		state := replay.States[nodeID]
		revision, err := AuditUnsignedField(state, "node_revision")
		if err != nil {
			return err
		}
		current, err := AuditField(state, "current_version_id")
		if err != nil {
			return err
		}
		replay.States[nodeID] = audit.Record{Kind: "member_state", Fields: []audit.Field{
			{Name: vaultrecord.MetadataNodeIDField, Value: audit.Unsigned(nodeID)},
			{Name: "node_revision", Value: audit.Unsigned(revision + 1)},
			{Name: "current_version_id", Value: current},
		}}
	}
	replay.Topology = transition.postTopology
	return nil
}
