// Package audithistory builds canonical audit records from catalog rows and replays them to
// prove that a vault's permanent history and its current state agree.
package audithistory

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"go.kenn.io/docbank/internal/audit"
	"go.kenn.io/docbank/internal/vaultrecord"
)

type replayAuditTopologyNode struct {
	record       audit.Record
	parentID     *uint64
	originParent *uint64
	kind         string
	state        string
}

func deriveInitialAuditMembersFromRecords(
	topology []audit.Record, targetNodeID uint64,
) ([]uint64, error) {
	nodes, err := replayAuditTopology(topology)
	if err != nil {
		return nil, err
	}
	target, ok := nodes[targetNodeID]
	if !ok || target.kind != vaultrecord.NodeKindDir || target.state != AuditNodeStateLive {
		return nil, fmt.Errorf("audit enrollment target %d must be a live directory", targetNodeID)
	}
	children := make(map[uint64][]uint64)
	for nodeID, node := range nodes {
		if node.parentID != nil {
			children[*node.parentID] = append(children[*node.parentID], nodeID)
		}
	}
	members := map[uint64]bool{targetNodeID: true}
	addReplayAuditDescendants(targetNodeID, nodes, children, members, true)
	for changed := true; changed; {
		changed = false
		for nodeID, node := range nodes {
			if node.state != AuditNodeStateTrash || members[nodeID] {
				continue
			}
			adopt := node.originParent != nil && members[*node.originParent]
			if node.originParent == nil && target.parentID == nil {
				adopt = true
			}
			if adopt {
				members[nodeID] = true
				addReplayAuditDescendants(nodeID, nodes, children, members, false)
				changed = true
			}
		}
	}
	if target.parentID == nil && len(members) != len(nodes) {
		return nil, fmt.Errorf("root audit enrollment covers %d extant nodes, want %d",
			len(members), len(nodes))
	}
	return SortedAuditMembers(members), nil
}

func replayAuditTopology(topology []audit.Record) (map[uint64]replayAuditTopologyNode, error) {
	result := make(map[uint64]replayAuditTopologyNode, len(topology))
	for _, record := range topology {
		nodeID, err := AuditUnsignedField(record, vaultrecord.MetadataNodeIDField)
		if err != nil || nodeID == 0 {
			return nil, fmt.Errorf("reading audit topology node ID: %w", err)
		}
		if _, exists := result[nodeID]; exists {
			return nil, fmt.Errorf("audit topology repeats node %d", nodeID)
		}
		parentID, err := auditOptionalParentIDField(record)
		if err != nil {
			return nil, err
		}
		kind, err := AuditTextField(record, "node_kind")
		if err != nil {
			return nil, err
		}
		state, err := AuditTextField(record, AuditStateField)
		if err != nil {
			return nil, err
		}
		originValue, err := AuditField(record, AuditOriginField)
		if err != nil {
			return nil, err
		}
		var originParent *uint64
		if !originValue.IsAbsent() {
			origin, ok := originValue.RecordValue()
			if !ok {
				return nil, fmt.Errorf("audit topology node %d has invalid origin", nodeID)
			}
			if origin.Kind == "known_origin" {
				originParent, err = auditOptionalParentIDField(origin)
				if err != nil || originParent == nil {
					return nil, fmt.Errorf("audit topology node %d has invalid known origin", nodeID)
				}
			}
		}
		result[nodeID] = replayAuditTopologyNode{
			record: record, parentID: parentID, originParent: originParent,
			kind: kind, state: state,
		}
	}
	return result, nil
}

func ValidateReplayedAuditTopology(topology []audit.Record) error {
	nodes, err := replayAuditTopology(topology)
	if err != nil {
		return err
	}
	type liveSibling struct {
		parentID uint64
		name     string
	}
	liveNames := make(map[liveSibling]uint64)
	var rootID uint64
	for nodeID, node := range nodes {
		nameBytes, err := auditNameBytesField(node.record)
		if err != nil {
			return err
		}
		if node.parentID == nil {
			if rootID != 0 || len(nameBytes) != 0 || node.kind != vaultrecord.NodeKindDir ||
				node.state != AuditNodeStateLive {
				return errors.New("audit topology has an invalid vault root")
			}
			rootID = nodeID
			continue
		}
		name := string(nameBytes)
		normalized, err := vaultrecord.NormalizeName(name)
		if err != nil || normalized != name {
			return fmt.Errorf("audit topology node %d has invalid canonical name", nodeID)
		}
		if node.state != AuditNodeStateLive {
			continue
		}
		parent, ok := nodes[*node.parentID]
		if !ok || parent.state != AuditNodeStateLive || parent.kind != vaultrecord.NodeKindDir {
			return fmt.Errorf("live audit topology node %d has an invalid parent", nodeID)
		}
		key := liveSibling{parentID: *node.parentID, name: name}
		if siblingID, exists := liveNames[key]; exists {
			return fmt.Errorf(
				"live audit topology nodes %d and %d have the same parent and name",
				siblingID, nodeID,
			)
		}
		liveNames[key] = nodeID
	}
	if rootID == 0 {
		return errors.New("audit topology lacks a vault root")
	}
	return nil
}

func addReplayAuditDescendants(
	root uint64, nodes map[uint64]replayAuditTopologyNode,
	children map[uint64][]uint64, members map[uint64]bool, liveOnly bool,
) {
	for _, child := range children[root] {
		if members[child] || (liveOnly && nodes[child].state != AuditNodeStateLive) {
			continue
		}
		members[child] = true
		addReplayAuditDescendants(child, nodes, children, members, liveOnly)
	}
}

func validateInitialAuditMemberProjection(
	members []uint64, topology, states, versions []audit.Record,
) error {
	nodes, err := replayAuditTopology(topology)
	if err != nil {
		return err
	}
	if len(states) != len(members) {
		return errors.New("audit enrollment member-state count does not match membership")
	}
	versionByID := make(map[string]audit.Record, len(versions))
	versionNode := make(map[string]uint64, len(versions))
	latestRevision := make(map[uint64]uint64)
	for _, version := range versions {
		versionID, err := AuditUUIDField(version, "version_id")
		if err != nil {
			return err
		}
		nodeID, err := AuditUnsignedField(version, vaultrecord.MetadataNodeIDField)
		if err != nil {
			return err
		}
		revision, err := AuditUnsignedField(version, "node_revision")
		if err != nil || revision == 0 {
			return fmt.Errorf("audit content version %s has invalid revision", versionID)
		}
		if _, exists := versionByID[versionID]; exists {
			return fmt.Errorf("audit enrollment repeats content version %s", versionID)
		}
		versionByID[versionID], versionNode[versionID] = version, nodeID
		latestRevision[nodeID] = max(latestRevision[nodeID], revision)
	}
	for index, state := range states {
		nodeID, err := AuditUnsignedField(state, vaultrecord.MetadataNodeIDField)
		if err != nil {
			return err
		}
		if nodeID != members[index] {
			return errors.New("audit enrollment member states do not follow membership order")
		}
		revision, err := AuditUnsignedField(state, "node_revision")
		if err != nil || revision == 0 {
			return fmt.Errorf("audit member %d has invalid baseline revision", nodeID)
		}
		current, err := AuditOptionalUUIDField(state, "current_version_id")
		if err != nil {
			return err
		}
		node, exists := nodes[nodeID]
		if !exists {
			return fmt.Errorf("audit member %d is absent from topology genesis", nodeID)
		}
		if node.kind == vaultrecord.NodeKindDir {
			if current != nil || latestRevision[nodeID] != 0 {
				return fmt.Errorf("audited directory %d carries content authority", nodeID)
			}
			continue
		}
		if current == nil || versionNode[*current] != nodeID {
			return fmt.Errorf("audited file %d lacks its baseline content version", nodeID)
		}
		currentRevision, err := AuditUnsignedField(versionByID[*current], "node_revision")
		if err != nil {
			return err
		}
		if currentRevision != latestRevision[nodeID] || currentRevision > revision {
			return fmt.Errorf("audited file %d baseline head is not its latest version", nodeID)
		}
	}
	return nil
}

type AuditedHistoryReplay struct {
	scopeID          string
	lineageID        string
	members          []uint64
	memberSet        map[uint64]bool
	States           map[uint64]audit.Record
	Versions         map[string]audit.Record
	Attachments      map[string]audit.Record
	tagDefinitionIDs map[string]bool
	Topology         []audit.Record
	TopologyIndex    map[uint64]int
	ScopeHead        string
	ScopeEntryCount  int64
	AllocationHead   string
	AllocationCount  int64
	nodeHighWater    uint64
	baselines        map[string]auditBaselineProjection
	memberBaselines  map[uint64]string
	scopes           map[string]*auditScopeReplay
}

type auditScopeReplay struct {
	projection      InitialAuditScope
	members         []uint64
	memberSet       map[uint64]bool
	memberBaselines map[uint64]string
	head            string
	entryCount      int64
}

type auditBaselineProjection struct {
	scopeID, operationID string
	targetNodeID         uint64
}

func validateAuditedHistory(
	ctx context.Context, tx metadataQuerier, vaultID string, nodeSequence int64,
	authority InitialAuditAuthority, scopes []InitialAuditScope, scope InitialAuditScope,
	records, initial map[string][]StoredAuditRecord, layout vaultrecord.MetadataSourceLayout,
) error {
	if err := validateStoredAuditRecordSchemas(records); err != nil {
		return err
	}
	replay, err := NewAuditedHistoryReplay(authority, scope, initial)
	if err != nil {
		return err
	}
	mutations, err := AuditRecordsByOptionalSequence(
		records["canonical_mutation"], authority.Sequence,
	)
	if err != nil {
		return err
	}
	allocations, err := AuditRecordsBySequence(records["allocation_entry"], authority.Sequence)
	if err != nil {
		return err
	}
	entries, err := AuditScopeRecordsByScope(records["scope_chain_entry"], scopes)
	if err != nil {
		return err
	}
	events, err := AuditEventRecordsByID(records[AuditEventField])
	if err != nil {
		return err
	}
	usedEvents := map[string]bool{}
	baselines := AuditRecordsByDigest(records["enrollment_baseline"])
	topologyDeltas := AuditRecordsByDigest(records[AuditTopologyDeltaField])
	pathEffectLists := AuditRecordsByDigest(records["path_effect_list"])
	attachmentDeltas := AuditRecordsByDigest(records["attached_metadata_delta"])
	usedBaselines := map[string]bool{initial["enrollment_baseline"][0].Digest: true}
	usedTopologyDeltas := map[string]bool{}
	usedPathEffectLists := map[string]bool{}
	usedAttachmentDeltas := map[string]bool{}
	for sequence := int64(2); sequence <= authority.Sequence; sequence++ {
		allocation := allocations[sequence]
		mutation, hasMutation := mutations[sequence]
		if !hasMutation {
			err = replay.ApplyUnscopedTagDefinitionChange(
				vaultID, allocation, attachmentDeltas, usedAttachmentDeltas,
			)
			if err != nil {
				return fmt.Errorf("validating audit operation %d: %w", sequence, err)
			}
			continue
		}
		bindings, bindingErr := AuditRecordListField(mutation.Record, "baselines")
		if bindingErr != nil {
			return fmt.Errorf("validating audit operation %d: %w", sequence, bindingErr)
		}
		topologyValue, topologyErr := AuditField(mutation.Record, AuditTopologyDeltaField)
		if topologyErr != nil {
			return fmt.Errorf("validating audit operation %d: %w", sequence, topologyErr)
		}
		mutationScopeIDs, scopeErr := auditMutationScopeIDs(mutation.Record)
		if scopeErr != nil {
			return fmt.Errorf("validating audit operation %d: %w", sequence, scopeErr)
		}
		if len(bindings) != 0 && topologyValue.IsAbsent() && len(mutationScopeIDs) == 1 &&
			replay.scopes[mutationScopeIDs[0]] == nil {
			err = replay.applyAdditionalScopeEnrollment(
				vaultID, mutation, allocation, scopes, entries, baselines, events,
				usedBaselines, usedEvents,
			)
			if err != nil {
				return fmt.Errorf("validating audit operation %d: %w", sequence, err)
			}
			continue
		}
		if len(mutationScopeIDs) > 1 && (len(bindings) != 0 || !topologyValue.IsAbsent()) {
			return fmt.Errorf(
				"validating audit operation %d: cross-scope mutation has unsupported topology or baselines",
				sequence,
			)
		}
		scopeEntries := make(map[string]StoredAuditRecord, len(mutationScopeIDs))
		for _, scopeID := range mutationScopeIDs {
			if err := replay.activateScope(scopeID); err != nil {
				return fmt.Errorf("validating audit operation %d: %w", sequence, err)
			}
			scopeEntry, ok := entries[scopeID][replay.ScopeEntryCount+1]
			if !ok {
				return fmt.Errorf("validating audit operation %d: audit scope chain is incomplete", sequence)
			}
			scopeEntries[scopeID] = scopeEntry
		}
		scopeEntry := scopeEntries[mutationScopeIDs[0]]
		if len(bindings) == 0 && topologyValue.IsAbsent() {
			attachedCount, attachedErr := AuditUnsignedField(
				mutation.Record, AuditAttachedMetadataChangeCountField,
			)
			if attachedErr != nil {
				err = attachedErr
			} else if attachedCount != 0 {
				kind, kindErr := attachedMutationKind(mutation.Record, attachmentDeltas)
				if kindErr != nil {
					err = kindErr
				} else if kind == "tag_rename" {
					err = replay.ApplyTagDefinitionRename(
						vaultID, mutation, allocation, mutationScopeIDs, scopeEntries,
						attachmentDeltas, events, usedAttachmentDeltas, usedEvents,
					)
				} else if kind == "tag_delete" {
					err = replay.ApplyTagDefinitionDelete(
						vaultID, mutation, allocation, mutationScopeIDs, scopeEntries,
						attachmentDeltas, events, usedAttachmentDeltas, usedEvents,
					)
				} else if kind == "photo_authored" {
					err = replay.applyPhotoAuthored(vaultID, mutation, allocation, mutationScopeIDs, scopeEntries, attachmentDeltas, events, usedAttachmentDeltas, usedEvents)
				} else if kind == vaultrecord.MetadataProvenanceType {
					if len(mutationScopeIDs) != 1 {
						err = errors.New("cross-scope provenance mutation is unsupported")
					} else {
						err = replay.ApplyProvenanceMutation(
							vaultID, mutation, allocation, scopeEntry,
							attachmentDeltas, events, usedAttachmentDeltas, usedEvents,
						)
					}
				} else if len(mutationScopeIDs) != 1 {
					err = errors.New("cross-scope attached-metadata mutation is unsupported")
				} else {
					err = replay.ApplyTagAssignment(
						vaultID, mutation, allocation, scopeEntry,
						attachmentDeltas, events, usedAttachmentDeltas, usedEvents,
					)
				}
			} else {
				if len(mutationScopeIDs) != 1 {
					return fmt.Errorf(
						"validating audit operation %d: cross-scope content mutation is unsupported",
						sequence,
					)
				}
				err = replay.applyContentTransition(
					vaultID, mutation, allocation, scopeEntry, events, usedEvents,
				)
			}
		} else if len(bindings) != 0 {
			if len(mutationScopeIDs) != 1 {
				return fmt.Errorf(
					"validating audit operation %d: cross-scope enrollment is unsupported", sequence,
				)
			}
			err = replay.applyNodeCreation(
				vaultID, mutation, allocation, scopeEntry,
				baselines, topologyDeltas, attachmentDeltas, events, usedBaselines,
				usedTopologyDeltas, usedAttachmentDeltas, usedEvents,
			)
		} else {
			if len(mutationScopeIDs) != 1 {
				return fmt.Errorf(
					"validating audit operation %d: cross-scope topology mutation is unsupported",
					sequence,
				)
			}
			kind, kindErr := classifyAuditedTopologyMutation(mutation.Record, topologyDeltas)
			if kindErr != nil {
				err = kindErr
			} else if kind == auditedTopologyTrash {
				err = replay.ApplyNodeTrash(
					vaultID, mutation, allocation, scopeEntry,
					topologyDeltas, pathEffectLists, events,
					usedTopologyDeltas, usedPathEffectLists, usedEvents,
				)
			} else if kind == auditedTopologyRestore {
				err = replay.applyNodeRestore(
					vaultID, mutation, allocation, scopeEntry,
					topologyDeltas, pathEffectLists, events,
					usedTopologyDeltas, usedPathEffectLists, usedEvents,
				)
			} else {
				err = replay.applyNodeMove(
					vaultID, mutation, allocation, scopeEntry,
					topologyDeltas, pathEffectLists, events,
					usedTopologyDeltas, usedPathEffectLists, usedEvents,
				)
			}
		}
		if err != nil {
			return fmt.Errorf("validating audit operation %d: %w", sequence, err)
		}
	}
	initialEventID := *initial[AuditEventField][0].Index.EventID
	usedEvents[initialEventID] = true
	if len(usedEvents) != len(events) {
		return errors.New("audit history contains an unbound event record")
	}
	if len(usedBaselines) != len(baselines) {
		return errors.New("audit history contains an unbound enrollment baseline")
	}
	if len(usedTopologyDeltas) != len(topologyDeltas) {
		return errors.New("audit history contains an unbound topology delta")
	}
	if len(usedPathEffectLists) != len(pathEffectLists) {
		return errors.New("audit history contains an unbound path-effect list")
	}
	if len(usedAttachmentDeltas) != len(attachmentDeltas) {
		return errors.New("audit history contains an unbound attached-metadata delta")
	}
	if authority.Sequence != replay.AllocationCount || authority.allocationHead != replay.AllocationHead {
		return errors.New("audit allocation authority does not match replayed history")
	}
	replay.saveActiveScope()
	for _, projection := range scopes {
		replayed := replay.scopes[projection.ScopeID]
		if replayed == nil || projection.EntryCount != replayed.entryCount ||
			projection.chainHead != replayed.head {
			return errors.New("audit scope authority does not match replayed history")
		}
	}
	finalNodeHighWater, err := PositiveAuditNodeID(nodeSequence)
	if err != nil {
		return err
	}
	if finalNodeHighWater != replay.nodeHighWater {
		return errors.New("audit node allocation high-water mark does not match replayed history")
	}
	return replay.reconcileCurrentState(ctx, tx, layout)
}

func (replay *AuditedHistoryReplay) applyAdditionalScopeEnrollment(
	vaultID string, mutation, allocation StoredAuditRecord,
	projections []InitialAuditScope,
	entries map[string]map[int64]StoredAuditRecord,
	baselines map[string]StoredAuditRecord,
	events map[string]StoredAuditRecord,
	usedBaselines, usedEvents map[string]bool,
) error {
	bindings, err := AuditRecordListField(mutation.Record, "baselines")
	if err != nil || len(bindings) != 1 {
		return errors.New("additional audit enrollment must bind one baseline")
	}
	scopeID, err := AuditUUIDField(bindings[0], AuditScopeIDField)
	if err != nil {
		return err
	}
	var scope InitialAuditScope
	for _, candidate := range projections {
		if candidate.ScopeID == scopeID {
			scope = candidate
			break
		}
	}
	if scope.ScopeID == "" || replay.scopes[scopeID] != nil {
		return errors.New("additional audit enrollment has an invalid scope projection")
	}
	baselineDigest, err := AuditDigestField(bindings[0], "baseline_digest")
	if err != nil {
		return err
	}
	baseline, ok := baselines[baselineDigest]
	if !ok || usedBaselines[baselineDigest] {
		return errors.New("additional audit enrollment lacks one unique baseline")
	}
	if err := validateAuditEnrollmentBaseline(
		vaultID, scope, baseline, replay.Topology, replay.Attachments,
	); err != nil {
		return err
	}
	members, err := auditUnsignedListField(baseline.Record, "members")
	if err != nil {
		return err
	}
	for _, member := range members {
		for existingScopeID, existing := range replay.scopes {
			if existing.memberSet[member] {
				return fmt.Errorf("additional audit scope overlaps scope %s at node %d", existingScopeID, member)
			}
		}
	}
	eventList, err := AuditRecordListField(mutation.Record, "events")
	if err != nil || len(eventList) != 1 {
		return errors.New("additional audit enrollment must contain one event")
	}
	eventID, err := AuditDigestField(eventList[0], "event_id")
	if err != nil {
		return err
	}
	eventWrapper, ok := events[eventID]
	if !ok || usedEvents[eventID] {
		return errors.New("additional audit enrollment lacks one unique event wrapper")
	}
	wrapped, err := AuditNestedField(eventWrapper.Record, AuditEventField)
	if err != nil || !AuditRecordEqual(wrapped, eventList[0]) {
		return errors.New("additional audit event wrapper does not match its mutation")
	}
	sequence, err := PositiveAuditInteger("operation sequence", *mutation.Index.OperationSequence)
	if err != nil {
		return err
	}
	if err := validateAuditEnrollmentMutation(
		vaultID, scope, baseline, eventWrapper, mutation, sequence,
	); err != nil {
		return err
	}
	scopeEntry, ok := entries[scopeID][1]
	if !ok {
		return errors.New("additional audit scope lacks its initial chain entry")
	}
	if err := validateInitialScopeChain(vaultID, scope, mutation, scopeEntry); err != nil {
		return err
	}
	operationID, err := AuditUUIDField(mutation.Record, AuditOperationIDField)
	if err != nil {
		return err
	}
	if operationID != scope.operationID {
		return errors.New("additional audit scope operation does not match its projection")
	}
	if err := replay.advanceAllocation(vaultID, operationID, mutation, allocation, "", 0); err != nil {
		return err
	}
	states, err := AuditRecordListField(baseline.Record, "member_states")
	if err != nil {
		return err
	}
	versions, err := AuditRecordListField(baseline.Record, "versions")
	if err != nil {
		return err
	}
	memberBaselines := make(map[uint64]string, len(members))
	for _, member := range members {
		memberBaselines[member] = baselineDigest
	}
	for _, state := range states {
		nodeID, err := AuditUnsignedField(state, vaultrecord.MetadataNodeIDField)
		if err != nil {
			return err
		}
		if _, exists := replay.States[nodeID]; exists {
			return fmt.Errorf("additional audit enrollment repeats protected node %d", nodeID)
		}
		replay.States[nodeID] = state
	}
	for _, version := range versions {
		versionID, err := AuditUUIDField(version, "version_id")
		if err != nil {
			return err
		}
		if _, exists := replay.Versions[versionID]; exists {
			return fmt.Errorf("additional audit enrollment repeats protected version %s", versionID)
		}
		replay.Versions[versionID] = version
	}
	replay.baselines[baselineDigest] = auditBaselineProjection{
		scopeID: scopeID, operationID: operationID, targetNodeID: scope.targetNodeID,
	}
	replay.scopes[scopeID] = &auditScopeReplay{
		projection: scope, members: slices.Clone(members), memberSet: AuditMemberSet(members),
		memberBaselines: memberBaselines, head: scopeEntry.Digest, entryCount: 1,
	}
	usedBaselines[baselineDigest] = true
	usedEvents[eventID] = true
	return replay.activateScope(scopeID)
}

func validateAuditEnrollmentBaseline(
	vaultID string, scope InitialAuditScope, baseline StoredAuditRecord,
	topology []audit.Record, attachments map[string]audit.Record,
) error {
	checks := []func() error{
		func() error { return requireAuditUUID(baseline.Record, AuditVaultIDField, vaultID) },
		func() error { return requireAuditUUID(baseline.Record, AuditScopeIDField, scope.ScopeID) },
		func() error { return requireAuditUnsigned(baseline.Record, "target_node_id", scope.targetNodeID) },
		func() error { return requireAuditUUID(baseline.Record, AuditOperationIDField, scope.operationID) },
		func() error { return RequireAuditText(baseline.Record, "cause", "explicit") },
	}
	for _, check := range checks {
		if err := check(); err != nil {
			return err
		}
	}
	members, err := auditUnsignedListField(baseline.Record, "members")
	if err != nil {
		return err
	}
	expectedMembers, err := deriveInitialAuditMembersFromRecords(topology, scope.targetNodeID)
	if err != nil {
		return err
	}
	if !slices.Equal(members, expectedMembers) {
		return errors.New("additional audit enrollment members do not match the protected closure")
	}
	states, err := AuditRecordListField(baseline.Record, "member_states")
	if err != nil {
		return err
	}
	versions, err := AuditRecordListField(baseline.Record, "versions")
	if err != nil {
		return err
	}
	if err := validateInitialAuditMemberProjection(members, topology, states, versions); err != nil {
		return err
	}
	allAttachments := make([]audit.Record, 0, len(attachments))
	for _, record := range attachments {
		allAttachments = append(allAttachments, record)
	}
	expectedAttachments, err := AuditRecordsForNodes(allAttachments, AuditMemberSet(members))
	if err != nil {
		return err
	}
	storedAttachments, err := AuditRecordListField(baseline.Record, "attachments")
	if err != nil {
		return err
	}
	storedAttachments, err = withoutImplicitPhotoDefaults(storedAttachments, attachments)
	if err != nil {
		return err
	}
	if !equalAuditRecordLists(storedAttachments, expectedAttachments) {
		return errors.New("additional audit enrollment attachments do not match replayed metadata")
	}
	return validateInitialBaselineTopology(
		baseline.Record, members, scope.operationID, topology,
	)
}

const (
	auditedTopologyMove    = "move"
	auditedTopologyTrash   = "trash"
	auditedTopologyRestore = "restore"
)

func classifyAuditedTopologyMutation(
	mutation audit.Record, topologyRecords map[string]StoredAuditRecord,
) (string, error) {
	digest, err := AuditDigestField(mutation, AuditTopologyDeltaField)
	if err != nil {
		return "", err
	}
	delta, ok := topologyRecords[digest]
	if !ok {
		return "", errors.New("topology mutation lacks its topology delta")
	}
	changes, err := AuditRecordListField(delta.Record, "changes")
	if err != nil {
		return "", err
	}
	var sawTrash, sawRestore bool
	for _, change := range changes {
		pre, preErr := AuditNestedField(change, "pre")
		post, postErr := AuditNestedField(change, "post")
		if preErr != nil || postErr != nil {
			return "", errors.New("topology mutation requires complete pre/post states")
		}
		preState, err := AuditTextField(pre, AuditStateField)
		if err != nil {
			return "", err
		}
		postState, err := AuditTextField(post, AuditStateField)
		if err != nil {
			return "", err
		}
		switch {
		case preState == AuditNodeStateLive && postState == AuditNodeStateLive:
		case preState == AuditNodeStateLive && postState == AuditNodeStateTrash:
			sawTrash = true
		case preState == AuditNodeStateTrash && postState == AuditNodeStateLive:
			sawRestore = true
		default:
			return "", fmt.Errorf(
				"unsupported audited topology state transition %s to %s", preState, postState,
			)
		}
	}
	if sawTrash && sawRestore {
		return "", errors.New("audited topology mutation mixes trash and restore transitions")
	}
	if sawTrash {
		return auditedTopologyTrash, nil
	}
	if sawRestore {
		return auditedTopologyRestore, nil
	}
	return auditedTopologyMove, nil
}

func AuditRecordsByDigest(records []StoredAuditRecord) map[string]StoredAuditRecord {
	result := make(map[string]StoredAuditRecord, len(records))
	for _, record := range records {
		result[record.Digest] = record
	}
	return result
}

func validateStoredAuditRecordSchemas(records map[string][]StoredAuditRecord) error {
	kinds := make([]string, 0, len(records))
	for kind := range records {
		kinds = append(kinds, kind)
	}
	slices.Sort(kinds)
	for _, kind := range kinds {
		stored := records[kind]
		for _, record := range stored {
			if err := audit.Validate(record.Record); err != nil {
				return fmt.Errorf("validating stored %s audit record: %w", kind, err)
			}
		}
	}
	return nil
}

func NewAuditedHistoryReplay(
	authority InitialAuditAuthority, scope InitialAuditScope,
	initial map[string][]StoredAuditRecord,
) (*AuditedHistoryReplay, error) {
	baseline := initial["enrollment_baseline"][0].Record
	members, err := auditUnsignedListField(baseline, "members")
	if err != nil {
		return nil, err
	}
	states, err := AuditRecordListField(baseline, "member_states")
	if err != nil {
		return nil, err
	}
	versions, err := AuditRecordListField(baseline, "versions")
	if err != nil {
		return nil, err
	}
	attachments, err := AuditRecordListField(
		initial["attached_metadata_genesis"][0].Record, "records",
	)
	if err != nil {
		return nil, err
	}
	if err := validateGenesisProvenanceIngests(attachments); err != nil {
		return nil, err
	}
	topology, err := AuditRecordListField(initial["topology_genesis"][0].Record, "nodes")
	if err != nil {
		return nil, err
	}
	nodeHighWater, err := AuditUnsignedField(initial["allocation_genesis"][0].Record, "node_id_high_water")
	if err != nil {
		return nil, err
	}
	initialBaseline := initial["enrollment_baseline"][0]
	replay := &AuditedHistoryReplay{
		scopeID:          scope.ScopeID,
		lineageID:        authority.lineageID,
		members:          members,
		memberSet:        AuditMemberSet(members),
		States:           make(map[uint64]audit.Record, len(states)),
		Versions:         make(map[string]audit.Record, len(versions)),
		Attachments:      make(map[string]audit.Record, len(attachments)),
		tagDefinitionIDs: make(map[string]bool),
		Topology:         slices.Clone(topology),
		TopologyIndex:    make(map[uint64]int, len(topology)),
		ScopeHead:        initial["scope_chain_entry"][0].Digest,
		ScopeEntryCount:  1,
		AllocationHead:   initial["allocation_entry"][0].Digest,
		AllocationCount:  1,
		nodeHighWater:    nodeHighWater,
		baselines: map[string]auditBaselineProjection{
			initialBaseline.Digest: {
				scopeID: scope.ScopeID, operationID: scope.operationID,
				targetNodeID: scope.targetNodeID,
			},
		},
		memberBaselines: make(map[uint64]string, len(members)),
		scopes:          make(map[string]*auditScopeReplay),
	}
	for _, member := range members {
		replay.memberBaselines[member] = initialBaseline.Digest
	}
	for _, state := range states {
		nodeID, err := AuditUnsignedField(state, vaultrecord.MetadataNodeIDField)
		if err != nil {
			return nil, err
		}
		replay.States[nodeID] = state
	}
	for _, version := range versions {
		versionID, err := AuditUUIDField(version, "version_id")
		if err != nil {
			return nil, err
		}
		replay.Versions[versionID] = version
	}
	if err := validatePhotoBurstGenesis(attachments); err != nil {
		return nil, err
	}
	for _, attachment := range attachments {
		key, err := AttachedAuditKey(attachment)
		if err != nil {
			return nil, err
		}
		if _, exists := replay.Attachments[key]; exists {
			return nil, errors.New("audit attachment genesis repeats an identity")
		}
		replay.Attachments[key] = attachment
		if attachment.Kind == AuditTagDefinitionKind {
			tagID, err := AuditUUIDField(attachment, "tag_id")
			if err != nil {
				return nil, err
			}
			replay.tagDefinitionIDs[tagID] = true
		}
	}
	for index, node := range topology {
		nodeID, err := AuditUnsignedField(node, vaultrecord.MetadataNodeIDField)
		if err != nil {
			return nil, err
		}
		replay.TopologyIndex[nodeID] = index
	}
	replay.saveActiveScope()
	replay.scopes[scope.ScopeID].projection = scope
	return replay, nil
}

func (replay *AuditedHistoryReplay) saveActiveScope() {
	if replay.scopeID == "" {
		return
	}
	current := replay.scopes[replay.scopeID]
	if current == nil {
		current = &auditScopeReplay{projection: InitialAuditScope{ScopeID: replay.scopeID}}
		replay.scopes[replay.scopeID] = current
	}
	current.members = slices.Clone(replay.members)
	current.memberSet = replay.memberSet
	current.memberBaselines = replay.memberBaselines
	current.head = replay.ScopeHead
	current.entryCount = replay.ScopeEntryCount
}

func (replay *AuditedHistoryReplay) activateScope(scopeID string) error {
	if replay.scopeID == scopeID {
		return nil
	}
	replay.saveActiveScope()
	next := replay.scopes[scopeID]
	if next == nil {
		return fmt.Errorf("audit mutation references unknown scope %s", scopeID)
	}
	replay.scopeID = scopeID
	replay.members = slices.Clone(next.members)
	replay.memberSet = next.memberSet
	replay.memberBaselines = next.memberBaselines
	replay.ScopeHead = next.head
	replay.ScopeEntryCount = next.entryCount
	return nil
}

func validateGenesisProvenanceIngests(attachments []audit.Record) error {
	ingests := make(map[string]bool)
	provenance := make(map[string]bool)
	for _, record := range attachments {
		if record.Kind != vaultrecord.MetadataIngestType {
			continue
		}
		ingestID, err := AuditUUIDField(record, "ingest_id")
		if err != nil {
			return fmt.Errorf("reading genesis ingest identity: %w", err)
		}
		ingests[ingestID] = true
	}
	for _, record := range attachments {
		if record.Kind != vaultrecord.MetadataProvenanceType {
			continue
		}
		ingestID, err := AuditUUIDField(record, "ingest_id")
		if err != nil {
			return fmt.Errorf("reading genesis provenance ingest: %w", err)
		}
		if !ingests[ingestID] {
			return fmt.Errorf("audit attachment genesis provenance references missing ingest %s", ingestID)
		}
		identity, err := AuditDigestField(record, "identity")
		if err != nil {
			return fmt.Errorf("reading genesis provenance identity: %w", err)
		}
		provenance[identity] = true
	}
	for _, record := range attachments {
		if record.Kind != vaultrecord.MetadataProvenanceVersionBindingType {
			continue
		}
		identity, err := AuditDigestField(record, "provenance_identity")
		if err != nil {
			return fmt.Errorf("reading genesis provenance binding identity: %w", err)
		}
		if !provenance[identity] {
			return fmt.Errorf("audit attachment genesis binding references missing provenance %s", identity)
		}
		if _, err := AuditUUIDField(record, "content_version_id"); err != nil {
			return fmt.Errorf("reading genesis provenance binding version: %w", err)
		}
		if _, err := AuditTimestampField(record, "observed_at"); err != nil {
			return fmt.Errorf("reading genesis provenance binding time: %w", err)
		}
		if err := RequireAuditText(record, "basis_ref", vaultrecord.ProvenanceVersionBindingBasis); err != nil {
			return fmt.Errorf("reading genesis provenance binding basis: %w", err)
		}
	}
	return nil
}

func AuditRecordsBySequence(
	records []StoredAuditRecord, highWater int64,
) (map[int64]StoredAuditRecord, error) {
	result, err := AuditRecordsByOptionalSequence(records, highWater)
	if err != nil {
		return nil, err
	}
	if int64(len(result)) != highWater {
		kind := "record"
		if len(records) != 0 {
			kind = records[0].Record.Kind
		}
		return nil, fmt.Errorf("audit %s sequence is incomplete", kind)
	}
	return result, nil
}

func AuditRecordsByOptionalSequence(
	records []StoredAuditRecord, highWater int64,
) (map[int64]StoredAuditRecord, error) {
	result := make(map[int64]StoredAuditRecord, len(records))
	for _, record := range records {
		if record.Index.OperationSequence == nil {
			return nil, fmt.Errorf("audit %s record lacks an operation sequence", record.Record.Kind)
		}
		sequence := *record.Index.OperationSequence
		if sequence < 1 || sequence > highWater || result[sequence].Record.Kind != "" {
			return nil, fmt.Errorf("audit %s has invalid or duplicate operation sequence %d",
				record.Record.Kind, sequence)
		}
		result[sequence] = record
	}
	return result, nil
}

func AuditScopeRecordsByScope(
	records []StoredAuditRecord, scopes []InitialAuditScope,
) (map[string]map[int64]StoredAuditRecord, error) {
	projections := make(map[string]InitialAuditScope, len(scopes))
	result := make(map[string]map[int64]StoredAuditRecord, len(scopes))
	for _, scope := range scopes {
		if scope.ScopeID == "" || scope.EntryCount < 1 {
			return nil, errors.New("audit scope projection has invalid identity or entry count")
		}
		if _, exists := projections[scope.ScopeID]; exists {
			return nil, errors.New("audit scope projection repeats an identity")
		}
		projections[scope.ScopeID] = scope
		// entryCount comes from imported metadata and is not trusted until the
		// observed chain records below prove it. Let the map grow only with
		// records that actually exist instead of allocating from that claim.
		result[scope.ScopeID] = make(map[int64]StoredAuditRecord)
	}
	for _, record := range records {
		if record.Index.ScopeID == nil || record.Index.EntryCount == nil {
			return nil, errors.New("audit scope-chain record lacks relational identity")
		}
		scopeID, count := *record.Index.ScopeID, *record.Index.EntryCount
		projection, ok := projections[scopeID]
		if !ok || count < 1 || count > projection.EntryCount ||
			result[scopeID][count].Record.Kind != "" {
			return nil, errors.New("audit scope-chain record has invalid or duplicate identity")
		}
		result[scopeID][count] = record
	}
	for scopeID, projection := range projections {
		if int64(len(result[scopeID])) != projection.EntryCount {
			return nil, fmt.Errorf("audit scope chain %s is incomplete", scopeID)
		}
	}
	return result, nil
}

func auditMutationScopeIDs(mutation audit.Record) ([]string, error) {
	scopeSet := make(map[string]bool)
	consider := func(record audit.Record) error {
		candidate, err := AuditUUIDField(record, AuditScopeIDField)
		if err != nil {
			return err
		}
		scopeSet[candidate] = true
		return nil
	}
	bindings, err := AuditRecordListField(mutation, "baselines")
	if err != nil {
		return nil, err
	}
	for _, binding := range bindings {
		if err := consider(binding); err != nil {
			return nil, err
		}
	}
	events, err := AuditRecordListField(mutation, "events")
	if err != nil {
		return nil, err
	}
	for _, event := range events {
		if err := consider(event); err != nil {
			return nil, err
		}
	}
	if len(scopeSet) == 0 {
		return nil, errors.New("audited mutation has no scope identity")
	}
	scopeIDs := make([]string, 0, len(scopeSet))
	for scopeID := range scopeSet {
		scopeIDs = append(scopeIDs, scopeID)
	}
	slices.Sort(scopeIDs)
	return scopeIDs, nil
}

func AuditEventRecordsByID(records []StoredAuditRecord) (map[string]StoredAuditRecord, error) {
	result := make(map[string]StoredAuditRecord, len(records))
	for _, record := range records {
		if record.Index.EventID == nil || result[*record.Index.EventID].Record.Kind != "" {
			return nil, errors.New("audit event records contain an invalid or duplicate identity")
		}
		result[*record.Index.EventID] = record
	}
	return result, nil
}

func (replay *AuditedHistoryReplay) applyContentTransition(
	vaultID string, mutation, allocation, scopeEntry StoredAuditRecord,
	eventRecords map[string]StoredAuditRecord, usedEvents map[string]bool,
) error {
	sequence := *mutation.Index.OperationSequence
	auditSequence, err := PositiveAuditInteger("operation sequence", sequence)
	if err != nil {
		return err
	}
	operationID, err := AuditUUIDField(mutation.Record, AuditOperationIDField)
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
	events, err := AuditRecordListField(mutation.Record, "events")
	if err != nil {
		return err
	}
	if len(events) != 1 {
		return errors.New("content mutation must contain one scope event")
	}
	nodeID, postVersion, err := replay.validateContentTransitionEvent(
		operationID, mutation.Record, events[0], eventRecords, usedEvents,
	)
	if err != nil {
		return err
	}
	if err := replay.validateContentTransitionStateChange(mutation.Record, nodeID, postVersion); err != nil {
		return err
	}
	baselines, err := AuditRecordListField(mutation.Record, "baselines")
	if err != nil {
		return err
	}
	if len(baselines) != 0 {
		return errors.New("content mutation cannot bind an enrollment baseline")
	}
	if err := requireNoChangeMutationFields(mutation.Record); err != nil {
		return err
	}
	if err := replay.advanceScope(vaultID, mutation, scopeEntry); err != nil {
		return err
	}
	if err := replay.advanceAllocation(
		vaultID, operationID, mutation, allocation, "", 0,
	); err != nil {
		return err
	}
	return replay.applyContentTransitionState(nodeID, postVersion, mutation.Record)
}

func (replay *AuditedHistoryReplay) validateContentTransitionEvent(
	operationID string, mutation, event audit.Record,
	eventRecords map[string]StoredAuditRecord, usedEvents map[string]bool,
) (uint64, audit.Record, error) {
	eventID, err := AuditDigestField(event, "event_id")
	if err != nil {
		return 0, audit.Record{}, err
	}
	wrapper, ok := eventRecords[eventID]
	if !ok || usedEvents[eventID] {
		return 0, audit.Record{}, errors.New("content mutation lacks one unique event wrapper")
	}
	wrapped, err := AuditNestedField(wrapper.Record, AuditEventField)
	if err != nil || !AuditRecordEqual(wrapped, event) {
		return 0, audit.Record{}, errors.New("content event wrapper does not match mutation")
	}
	usedEvents[eventID] = true
	identityOperation, err := audit.UUID(operationID)
	if err != nil {
		return 0, audit.Record{}, err
	}
	identity, err := HashAuditRecord(audit.Record{Kind: "event_identity", Fields: []audit.Field{
		{Name: AuditOperationIDField, Value: identityOperation},
		{Name: AuditEventOrdinalField, Value: audit.Unsigned(0)},
	}})
	if err != nil {
		return 0, audit.Record{}, err
	}
	if eventID != identity.Text {
		return 0, audit.Record{}, errors.New("content event identity does not match its operation")
	}
	nodeID, err := AuditUnsignedField(event, vaultrecord.MetadataNodeIDField)
	if err != nil || !replay.memberSet[nodeID] {
		return 0, audit.Record{}, fmt.Errorf("content mutation targets unaudited node %d", nodeID)
	}
	eventKind, err := AuditTextField(event, "event_kind")
	if err != nil {
		return 0, audit.Record{}, err
	}
	if eventKind != "content_replace" && eventKind != "content_revert" {
		return 0, audit.Record{}, fmt.Errorf("unsupported audited content event %q", eventKind)
	}
	checks := []func() error{
		func() error { return requireAuditUUID(event, AuditOperationIDField, operationID) },
		func() error { return requireAuditUUID(event, AuditScopeIDField, replay.scopeID) },
		func() error { return requireAuditUnsigned(event, AuditEventOrdinalField, 0) },
	}
	for _, check := range checks {
		if err := check(); err != nil {
			return 0, audit.Record{}, err
		}
	}
	if err := requireAuditAbsentFields(event, "target_node_id", "attachment_kind",
		"attachment_identity", AuditTopologyDeltaField, "baseline_digest"); err != nil {
		return 0, audit.Record{}, err
	}
	if err := requireMatchingEventEnvelope(mutation, event); err != nil {
		return 0, audit.Record{}, err
	}
	state := replay.States[nodeID]
	priorRevision, err := AuditUnsignedField(state, "node_revision")
	if err != nil {
		return 0, audit.Record{}, err
	}
	priorVersionID, err := AuditOptionalUUIDField(state, "current_version_id")
	if err != nil || priorVersionID == nil {
		return 0, audit.Record{}, fmt.Errorf("audited file %d lacks a prior content head", nodeID)
	}
	if err := requireAuditUnsigned(event, "prior_node_revision", priorRevision); err != nil {
		return 0, audit.Record{}, err
	}
	if err := requireAuditUnsigned(event, "resulting_node_revision", priorRevision+1); err != nil {
		return 0, audit.Record{}, err
	}
	if err := requireAuditOptionalUUID(event, "prior_current_version_id", priorVersionID); err != nil {
		return 0, audit.Record{}, err
	}
	pre, err := AuditNestedField(event, "pre")
	if err != nil || !AuditRecordEqual(pre, replay.Versions[*priorVersionID]) {
		return 0, audit.Record{}, errors.New("content pre-version does not match replayed head")
	}
	post, err := AuditNestedField(event, "post")
	if err != nil {
		return 0, audit.Record{}, err
	}
	postVersionID, err := AuditUUIDField(post, "version_id")
	if err != nil {
		return 0, audit.Record{}, err
	}
	if _, exists := replay.Versions[postVersionID]; exists {
		return 0, audit.Record{}, errors.New("content mutation reuses a version identity")
	}
	if err := requireAuditUnsigned(post, vaultrecord.MetadataNodeIDField, nodeID); err != nil {
		return 0, audit.Record{}, err
	}
	if err := requireAuditUnsigned(post, "node_revision", priorRevision+1); err != nil {
		return 0, audit.Record{}, err
	}
	if err := requireAuditUUID(post, "introduced_operation_id", operationID); err != nil {
		return 0, audit.Record{}, err
	}
	if err := RequireAuditText(post, "transition_kind", eventKind); err != nil {
		return 0, audit.Record{}, err
	}
	if err := replay.ValidateContentTransitionSource(
		event, post, eventKind, nodeID, *priorVersionID, priorRevision,
	); err != nil {
		return 0, audit.Record{}, err
	}
	postTime, err := AuditField(post, AuditRecordedAtField)
	if err != nil {
		return 0, audit.Record{}, err
	}
	mutationTime, err := AuditField(mutation, AuditRecordedAtField)
	if err != nil || !equalAuditEnvelopeValue(postTime, mutationTime) {
		return 0, audit.Record{}, errors.New("content version time does not match its mutation")
	}
	if err := requireAuditOptionalUUID(event, "resulting_current_version_id", &postVersionID); err != nil {
		return 0, audit.Record{}, err
	}
	return nodeID, post, nil
}

func (replay *AuditedHistoryReplay) ValidateContentTransitionSource(
	event, post audit.Record, eventKind string,
	nodeID uint64, priorVersionID string, priorRevision uint64,
) error {
	eventSourceID, err := AuditOptionalUUIDField(event, "source_version_id")
	if err != nil {
		return err
	}
	postSourceID, err := AuditOptionalUUIDField(post, "source_version_id")
	if err != nil {
		return err
	}
	if eventKind == "content_replace" {
		if eventSourceID != nil || postSourceID != nil {
			return errors.New("content replacement carries a revert source")
		}
		return nil
	}
	if eventSourceID == nil || postSourceID == nil || *eventSourceID != *postSourceID {
		return errors.New("content revert event and version do not share one source")
	}
	if *eventSourceID == priorVersionID {
		return errors.New("content revert source is already the current head")
	}
	source, ok := replay.Versions[*eventSourceID]
	if !ok {
		return fmt.Errorf("content revert references missing source version %s", *eventSourceID)
	}
	if err := requireAuditUnsigned(source, vaultrecord.MetadataNodeIDField, nodeID); err != nil {
		return errors.New("content revert source belongs to another node")
	}
	sourceRevision, err := AuditUnsignedField(source, "node_revision")
	if err != nil {
		return err
	}
	if sourceRevision >= priorRevision+1 {
		return errors.New("content revert source is not older than the resulting revision")
	}
	sourceHash, err := AuditDigestField(source, vaultrecord.ColumnBlobHash)
	if err != nil {
		return err
	}
	if err := requireAuditDigest(post, vaultrecord.ColumnBlobHash, sourceHash); err != nil {
		return errors.New("content revert bytes do not match its source")
	}
	sourceSize, err := AuditUnsignedField(source, vaultrecord.MetadataSizeField)
	if err != nil {
		return err
	}
	if err := requireAuditUnsigned(post, vaultrecord.MetadataSizeField, sourceSize); err != nil {
		return errors.New("content revert size does not match its source")
	}
	sourceMIME, err := AuditField(source, "media_type")
	if err != nil {
		return err
	}
	postMIME, err := AuditField(post, "media_type")
	if err != nil {
		return err
	}
	if !equalAuditEnvelopeValue(sourceMIME, postMIME) {
		return errors.New("content revert MIME type does not match its source")
	}
	return nil
}

func (replay *AuditedHistoryReplay) validateContentTransitionStateChange(
	mutation audit.Record, nodeID uint64, postVersion audit.Record,
) error {
	changes, err := AuditRecordListField(mutation, "member_state_changes")
	if err != nil {
		return err
	}
	if len(changes) != 1 {
		return errors.New("content mutation must contain one member-state change")
	}
	state := replay.States[nodeID]
	priorRevision, err := AuditUnsignedField(state, "node_revision")
	if err != nil {
		return err
	}
	priorVersionID, err := AuditOptionalUUIDField(state, "current_version_id")
	if err != nil {
		return err
	}
	postVersionID, err := AuditUUIDField(postVersion, "version_id")
	if err != nil {
		return err
	}
	change := changes[0]
	if err := requireAuditUnsigned(change, vaultrecord.MetadataNodeIDField, nodeID); err != nil {
		return err
	}
	if err := requireAuditUnsigned(change, "prior_revision", priorRevision); err != nil {
		return err
	}
	if err := requireAuditUnsigned(change, "resulting_revision", priorRevision+1); err != nil {
		return err
	}
	if err := requireAuditOptionalUUID(change, "prior_current_version_id", priorVersionID); err != nil {
		return err
	}
	return requireAuditOptionalUUID(change, "resulting_current_version_id", &postVersionID)
}

func (replay *AuditedHistoryReplay) advanceScope(
	vaultID string, mutation, entry StoredAuditRecord,
) error {
	nextCount := replay.ScopeEntryCount + 1
	if entry.Index.EntryCount == nil || *entry.Index.EntryCount != nextCount {
		return errors.New("audited mutation scope entry is out of order")
	}
	if err := requireAuditUUID(entry.Record, AuditVaultIDField, vaultID); err != nil {
		return err
	}
	if err := requireAuditUUID(entry.Record, AuditScopeIDField, replay.scopeID); err != nil {
		return err
	}
	if err := requireAuditDigest(entry.Record, "previous_head", replay.ScopeHead); err != nil {
		return err
	}
	mutationDigest, err := HashAuditRecord(mutation.Record)
	if err != nil {
		return err
	}
	if err := requireAuditDigest(entry.Record, "mutation_hash", mutationDigest.Text); err != nil {
		return err
	}
	replay.ScopeEntryCount, replay.ScopeHead = nextCount, entry.Digest
	return nil
}

func (replay *AuditedHistoryReplay) advanceScopes(
	vaultID string, mutation StoredAuditRecord, scopeIDs []string,
	entries map[string]StoredAuditRecord,
) error {
	if len(scopeIDs) == 0 || len(scopeIDs) != len(entries) {
		return errors.New("audited mutation has inconsistent scope-chain authority")
	}
	for _, scopeID := range scopeIDs {
		if err := replay.activateScope(scopeID); err != nil {
			return err
		}
		entry, ok := entries[scopeID]
		if !ok {
			return fmt.Errorf("audited mutation lacks scope-chain entry for %s", scopeID)
		}
		if err := replay.advanceScope(vaultID, mutation, entry); err != nil {
			return err
		}
	}
	return nil
}

func (replay *AuditedHistoryReplay) advanceAllocation(
	vaultID string, operationID string,
	mutation, entry StoredAuditRecord, attachedDigest string, attachedCount uint64,
) error {
	nextCount, err := replay.validateAllocationBase(vaultID, operationID, entry)
	if err != nil {
		return err
	}
	if err := requireAuditBool(entry.Record, "has_audited_mutation", true); err != nil {
		return err
	}
	mutationDigest, err := HashAuditRecord(mutation.Record)
	if err != nil {
		return err
	}
	if err := requireAuditDigest(entry.Record, "mutation_hash", mutationDigest.Text); err != nil {
		return err
	}
	if attachedDigest == "" {
		if err := requireAuditBool(entry.Record, "has_attached_metadata_change", false); err != nil {
			return err
		}
		if err := requireAuditUnsigned(
			entry.Record, AuditAttachedMetadataChangeCountField, 0,
		); err != nil {
			return err
		}
		if err := requireAuditAbsent(entry.Record, "attached_metadata_change_digest"); err != nil {
			return err
		}
	} else {
		if attachedCount == 0 {
			return errors.New("audit allocation has a digest without attached-metadata changes")
		}
		if err := requireAuditBool(entry.Record, "has_attached_metadata_change", true); err != nil {
			return err
		}
		if err := requireAuditUnsigned(
			entry.Record, AuditAttachedMetadataChangeCountField, attachedCount,
		); err != nil {
			return err
		}
		if err := requireAuditDigest(
			entry.Record, "attached_metadata_change_digest", attachedDigest,
		); err != nil {
			return err
		}
	}
	replay.AllocationCount, replay.AllocationHead = nextCount, entry.Digest
	return nil
}

func (replay *AuditedHistoryReplay) validateAllocationBase(
	vaultID, operationID string, entry StoredAuditRecord,
) (int64, error) {
	nextCount := replay.AllocationCount + 1
	auditCount, err := PositiveAuditInteger("allocation entry count", nextCount)
	if err != nil {
		return 0, err
	}
	if entry.Index.OperationSequence == nil || *entry.Index.OperationSequence != nextCount {
		return 0, errors.New("audit allocation entry is out of order")
	}
	checks := []func() error{
		func() error { return requireAuditUUID(entry.Record, AuditVaultIDField, vaultID) },
		func() error { return requireAuditUUID(entry.Record, "lineage_id", replay.lineageID) },
		func() error { return requireAuditUUID(entry.Record, AuditOperationIDField, operationID) },
		func() error { return requireAuditDigest(entry.Record, "previous_head", replay.AllocationHead) },
		func() error { return requireAuditUnsigned(entry.Record, "operation_sequence", auditCount) },
		func() error {
			return requireAuditUnsigned(entry.Record, "operation_sequence_high_water", auditCount)
		},
		func() error { return requireAuditUnsigned(entry.Record, "node_id_high_water", replay.nodeHighWater) },
		func() error { return requireAuditBool(entry.Record, "has_topology_change", false) },
		func() error { return requireAuditBool(entry.Record, "has_witness_change", false) },
		func() error { return requireAuditUnsigned(entry.Record, AuditWitnessChangeCountField, 0) },
		func() error {
			return requireAuditAbsentFields(
				entry.Record, AuditTopologyDeltaField, "witness_change_digest",
			)
		},
	}
	for _, check := range checks {
		if err := check(); err != nil {
			return 0, err
		}
	}
	allocated, err := auditUnsignedListField(entry.Record, "allocated_node_ids")
	if err != nil {
		return 0, err
	}
	if len(allocated) != 0 {
		return 0, errors.New("audit allocation cannot allocate node IDs")
	}
	return nextCount, nil
}

func (replay *AuditedHistoryReplay) applyContentTransitionState(
	nodeID uint64, postVersion, mutation audit.Record,
) error {
	state := replay.States[nodeID]
	priorRevision, err := AuditUnsignedField(state, "node_revision")
	if err != nil {
		return err
	}
	postVersionID, err := AuditUUIDField(postVersion, "version_id")
	if err != nil {
		return err
	}
	postVersionValue, err := audit.UUID(postVersionID)
	if err != nil {
		return err
	}
	replay.States[nodeID] = audit.Record{Kind: "member_state", Fields: []audit.Field{
		{Name: vaultrecord.MetadataNodeIDField, Value: audit.Unsigned(nodeID)},
		{Name: "node_revision", Value: audit.Unsigned(priorRevision + 1)},
		{Name: "current_version_id", Value: postVersionValue},
	}}
	replay.Versions[postVersionID] = postVersion
	index, ok := replay.TopologyIndex[nodeID]
	if !ok {
		return fmt.Errorf("audited node %d is absent from topology replay", nodeID)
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

func ReplaceAuditRecordField(record audit.Record, name string, value audit.Value) (audit.Record, error) {
	result := audit.Record{Kind: record.Kind, Fields: slices.Clone(record.Fields)}
	for index := range result.Fields {
		if result.Fields[index].Name == name {
			result.Fields[index].Value = value
			return result, nil
		}
	}
	return audit.Record{}, fmt.Errorf("audit record %s lacks field %s", record.Kind, name)
}

func (replay *AuditedHistoryReplay) reconcileCurrentState(
	ctx context.Context, tx metadataQuerier, layout vaultrecord.MetadataSourceLayout,
) error {
	replay.saveActiveScope()
	if err := replay.reconcileMembershipProjection(ctx, tx); err != nil {
		return err
	}
	memberSet := make(map[uint64]bool)
	for _, scope := range replay.scopes {
		for _, member := range scope.members {
			memberSet[member] = true
		}
	}
	allMembers := SortedAuditMembers(memberSet)
	currentStates, err := CurrentAuditMemberStates(ctx, tx, allMembers)
	if err != nil {
		return err
	}
	expectedStates := make([]audit.Record, len(allMembers))
	for index, member := range allMembers {
		expectedStates[index] = replay.States[member]
	}
	if !equalAuditRecordLists(expectedStates, currentStates) {
		return errors.New("replayed audit member states do not match current nodes")
	}
	currentVersions, err := CurrentAuditVersions(ctx, tx, allMembers)
	if err != nil {
		return err
	}
	expectedVersions := make([]audit.Record, 0, len(replay.Versions))
	for _, version := range replay.Versions {
		expectedVersions = append(expectedVersions, version)
	}
	if !equalAuditRecordSets(expectedVersions, currentVersions) {
		return errors.New("replayed audit versions do not match retained content")
	}
	currentTopology, err := CurrentAuditTopology(ctx, tx)
	if err != nil {
		return err
	}
	if !equalAuditRecordLists(replay.Topology, currentTopology) {
		return errors.New("replayed audit topology does not match current nodes")
	}
	currentAttachments, err := CurrentAuditAttachmentsForLayout(ctx, tx, layout)
	if err != nil {
		return err
	}
	if layout.SchemaVersion >= vaultrecord.PhotoAuthoredStorageSchemaVersion {
		currentAttachments, err = withoutImplicitPhotoDefaults(currentAttachments, replay.Attachments)
		if err != nil {
			return err
		}
	}
	expectedAttachments := make([]audit.Record, 0, len(replay.Attachments))
	for _, record := range replay.Attachments {
		expectedAttachments = append(expectedAttachments, record)
	}
	if !equalAuditRecordSets(expectedAttachments, currentAttachments) {
		return errors.New("replayed audit attachments do not match current metadata")
	}
	return nil
}

func withoutImplicitPhotoDefaults(records []audit.Record, known map[string]audit.Record) ([]audit.Record, error) {
	filtered := records[:0]
	for _, record := range records {
		if record.Kind == "photo_authored" {
			snapshot, err := PhotoAuthoredFromAudit(record)
			if err != nil {
				return nil, err
			}
			key, err := AttachedAuditKey(record)
			if err != nil {
				return nil, err
			}
			if _, exists := known[key]; !exists && snapshot.Revision == 1 && snapshot.Values == (vaultrecord.PhotoAuthored{}) {
				continue
			}
		}
		filtered = append(filtered, record)
	}
	return filtered, nil
}

func (replay *AuditedHistoryReplay) reconcileMembershipProjection(
	ctx context.Context, tx metadataQuerier,
) error {
	rows, err := tx.QueryContext(ctx, `SELECT scope_id,node_id,baseline_digest
		FROM audit_memberships ORDER BY scope_id,node_id`)
	if err != nil {
		return fmt.Errorf("reading replayed audit memberships: %w", err)
	}
	defer func() { _ = rows.Close() }()
	members := make(map[string][]uint64, len(replay.scopes))
	for rows.Next() {
		var scopeID string
		var nodeID uint64
		var baseline string
		if err := rows.Scan(&scopeID, &nodeID, &baseline); err != nil {
			return fmt.Errorf("scanning replayed audit membership: %w", err)
		}
		scope := replay.scopes[scopeID]
		if scope == nil || scope.memberBaselines[nodeID] != baseline {
			return fmt.Errorf("audit membership for node %d does not match replayed baseline", nodeID)
		}
		members[scopeID] = append(members[scopeID], nodeID)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("reading replayed audit memberships: %w", err)
	}
	for scopeID, scope := range replay.scopes {
		if !slices.Equal(members[scopeID], scope.members) {
			return errors.New("audit membership projection does not match replayed history")
		}
	}
	baselineRows, err := tx.QueryContext(ctx, `SELECT digest,scope_id,target_node_id,operation_id
		FROM audit_baselines ORDER BY digest`)
	if err != nil {
		return fmt.Errorf("reading replayed audit baselines: %w", err)
	}
	defer func() { _ = baselineRows.Close() }()
	seen := make(map[string]bool, len(replay.baselines))
	for baselineRows.Next() {
		var digest, scopeID, operationID string
		var targetNodeID uint64
		if err := baselineRows.Scan(&digest, &scopeID, &targetNodeID, &operationID); err != nil {
			return fmt.Errorf("scanning replayed audit baseline: %w", err)
		}
		want, ok := replay.baselines[digest]
		if !ok || seen[digest] || want.scopeID != scopeID ||
			want.targetNodeID != targetNodeID || want.operationID != operationID {
			return errors.New("audit baseline projection does not match replayed history")
		}
		seen[digest] = true
	}
	if err := baselineRows.Err(); err != nil {
		return fmt.Errorf("reading replayed audit baselines: %w", err)
	}
	if len(seen) != len(replay.baselines) {
		return errors.New("audit baseline projection is incomplete")
	}
	return nil
}

func equalAuditRecordSets(left, right []audit.Record) bool {
	if len(left) != len(right) {
		return false
	}
	counts := make(map[string]int, len(left))
	for _, record := range left {
		encoded, err := audit.Encode(record)
		if err != nil {
			return false
		}
		counts[string(encoded)]++
	}
	for _, record := range right {
		encoded, err := audit.Encode(record)
		if err != nil || counts[string(encoded)] == 0 {
			return false
		}
		counts[string(encoded)]--
	}
	return true
}
