package audithistory

import (
	"bytes"
	"errors"
	"fmt"
	"slices"

	"go.kenn.io/docbank/internal/audit"
	"go.kenn.io/docbank/internal/vaultrecord"
)

func (replay *AuditedHistoryReplay) applyNodeRestore(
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
		return errors.New("in-scope restore cannot bind an enrollment baseline")
	}
	transition, restoredIDs, err := replay.ValidateNodeRestoreTopology(
		mutation.Record, operationID, topologyRecords, usedTopology,
	)
	if err != nil {
		return err
	}
	expectedEffects, err := replay.deriveNodeRestorePathEffects(
		transition.postTopology, restoredIDs,
	)
	if err != nil {
		return err
	}
	if err := replay.validateTopologyPathEffects(
		mutation.Record, operationID, &transition, expectedEffects,
		pathEffectRecords, usedPathEffects,
	); err != nil {
		return err
	}
	if err := replay.validateMemberStateChanges(
		mutation.Record, transition.changedIDs,
	); err != nil {
		return err
	}
	if err := replay.validateTopologyEvents(
		mutation.Record, operationID, transition, eventRecords, usedEvents,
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
	if err := requireAuditUnsigned(
		mutation.Record, AuditAttachedMetadataChangeCountField, 0,
	); err != nil {
		return err
	}
	if err := replay.advanceScope(vaultID, mutation, scopeEntry); err != nil {
		return err
	}
	if err := replay.advanceTopologyAllocation(
		vaultID, operationID, mutation, allocation, transition,
	); err != nil {
		return err
	}
	return replay.applyTopologyState(transition)
}

func (replay *AuditedHistoryReplay) ValidateNodeRestoreTopology(
	mutation audit.Record, operationID string,
	topologyRecords map[string]StoredAuditRecord, usedTopology map[string]bool,
) (ReplayedTopologyMutation, []uint64, error) {
	digest, err := AuditDigestField(mutation, AuditTopologyDeltaField)
	if err != nil {
		return ReplayedTopologyMutation{}, nil, err
	}
	delta, ok := topologyRecords[digest]
	if !ok || usedTopology[digest] {
		return ReplayedTopologyMutation{}, nil, errors.New(
			"node restore lacks one unique topology delta",
		)
	}
	if err := requireAuditUUID(delta.Record, AuditOperationIDField, operationID); err != nil {
		return ReplayedTopologyMutation{}, nil, err
	}
	changes, err := AuditRecordListField(delta.Record, "changes")
	if err != nil {
		return ReplayedTopologyMutation{}, nil, err
	}
	if len(changes) < 2 {
		return ReplayedTopologyMutation{}, nil, errors.New(
			"in-scope restore topology must change a subtree and its destination parent",
		)
	}
	changeByID := make(map[uint64]audit.Record, len(changes))
	restoredSet := make(map[uint64]bool, len(changes)-1)
	storedIDs := make([]uint64, 0, len(changes))
	for _, change := range changes {
		nodeID, err := AuditUnsignedField(change, vaultrecord.MetadataNodeIDField)
		if err != nil {
			return ReplayedTopologyMutation{}, nil, err
		}
		if _, exists := changeByID[nodeID]; exists {
			return ReplayedTopologyMutation{}, nil, fmt.Errorf(
				"node restore repeats topology change for %d", nodeID,
			)
		}
		pre, preErr := AuditNestedField(change, "pre")
		post, postErr := AuditNestedField(change, "post")
		if preErr != nil || postErr != nil {
			return ReplayedTopologyMutation{}, nil, errors.New(
				"in-scope restore requires complete topology sides",
			)
		}
		preState, err := AuditTextField(pre, AuditStateField)
		if err != nil {
			return ReplayedTopologyMutation{}, nil, err
		}
		postState, err := AuditTextField(post, AuditStateField)
		if err != nil {
			return ReplayedTopologyMutation{}, nil, err
		}
		if preState == AuditNodeStateTrash && postState == AuditNodeStateLive {
			restoredSet[nodeID] = true
		} else if preState != AuditNodeStateLive || postState != AuditNodeStateLive {
			return ReplayedTopologyMutation{}, nil, errors.New(
				"node restore contains an unsupported topology state transition",
			)
		}
		changeByID[nodeID] = change
		storedIDs = append(storedIDs, nodeID)
	}
	if !slices.IsSorted(storedIDs) {
		return ReplayedTopologyMutation{}, nil, errors.New(
			"node restore topology changes are not in canonical node order",
		)
	}
	restoreRoot, originParent, originName, err := replay.deriveNodeRestoreRoot(restoredSet)
	if err != nil {
		return ReplayedTopologyMutation{}, nil, err
	}
	restoredIDs, err := replay.TrashedTopologySubtree(restoreRoot)
	if err != nil {
		return ReplayedTopologyMutation{}, nil, err
	}
	if len(restoredIDs) != len(restoredSet) {
		return ReplayedTopologyMutation{}, nil, errors.New(
			"node restore transition does not cover its complete trash subtree",
		)
	}
	for _, nodeID := range restoredIDs {
		if !restoredSet[nodeID] {
			return ReplayedTopologyMutation{}, nil, fmt.Errorf(
				"node restore omits trash subtree node %d", nodeID,
			)
		}
	}
	if restoredSet[originParent] || len(changeByID) != len(restoredIDs)+1 {
		return ReplayedTopologyMutation{}, nil, errors.New(
			"node restore changed-node set does not match its subtree and destination parent",
		)
	}
	if _, ok := changeByID[originParent]; !ok {
		return ReplayedTopologyMutation{}, nil, errors.New(
			"node restore lacks its destination-parent topology change",
		)
	}
	if err := requireLiveDirectoryTopology(replay.Topology, originParent); err != nil {
		return ReplayedTopologyMutation{}, nil, err
	}
	finalName, err := replay.nextFreeTopologyName(originParent, originName)
	if err != nil {
		return ReplayedTopologyMutation{}, nil, err
	}
	if !bytes.Equal(finalName, originName) {
		affectsTrashOrigin, err := AuditMoveAffectsTrashOrigin(
			replay.Topology, replay.memberSet, map[uint64]bool{restoreRoot: true},
		)
		if err != nil {
			return ReplayedTopologyMutation{}, nil, err
		}
		if affectsTrashOrigin != 0 {
			return ReplayedTopologyMutation{}, nil, errors.New(
				"node restore changes a retained trash-origin path without recording trash effects",
			)
		}
	}
	changedIDs := make([]uint64, 0, len(changeByID))
	for nodeID := range changeByID {
		if !replay.memberSet[nodeID] {
			return ReplayedTopologyMutation{}, nil, fmt.Errorf(
				"in-scope restore changes unaudited node %d", nodeID,
			)
		}
		changedIDs = append(changedIDs, nodeID)
	}
	slices.Sort(changedIDs)
	recordedAt, err := AuditField(mutation, AuditRecordedAtField)
	if err != nil {
		return ReplayedTopologyMutation{}, nil, err
	}
	postTopology := slices.Clone(replay.Topology)
	for _, nodeID := range changedIDs {
		change := changeByID[nodeID]
		pre, err := AuditNestedField(change, "pre")
		if err != nil {
			return ReplayedTopologyMutation{}, nil, err
		}
		post, err := AuditNestedField(change, "post")
		if err != nil {
			return ReplayedTopologyMutation{}, nil, err
		}
		index, ok := replay.TopologyIndex[nodeID]
		if !ok || !AuditRecordEqual(replay.Topology[index], pre) {
			return ReplayedTopologyMutation{}, nil, fmt.Errorf(
				"node restore pre-state for %d does not match replay", nodeID,
			)
		}
		expected, err := expectedNodeRestorePost(
			pre, nodeID, restoreRoot, originParent, finalName,
			restoredSet[nodeID], recordedAt,
		)
		if err != nil {
			return ReplayedTopologyMutation{}, nil, err
		}
		if !AuditRecordEqual(expected, post) {
			return ReplayedTopologyMutation{}, nil, fmt.Errorf(
				"node restore post-state for %d does not match its transition", nodeID,
			)
		}
		postTopology[index] = post
	}
	if err := ValidateReplayedAuditTopology(postTopology); err != nil {
		return ReplayedTopologyMutation{}, nil, fmt.Errorf(
			"validating node restore topology: %w", err,
		)
	}
	usedTopology[digest] = true
	return ReplayedTopologyMutation{
		topologyDigest: digest, postTopology: postTopology, changedIDs: changedIDs,
	}, restoredIDs, nil
}

func (replay *AuditedHistoryReplay) deriveNodeRestoreRoot(
	restoredSet map[uint64]bool,
) (uint64, uint64, []byte, error) {
	var root, originParent uint64
	var originName []byte
	for nodeID := range restoredSet {
		index, ok := replay.TopologyIndex[nodeID]
		if !ok {
			return 0, 0, nil, fmt.Errorf(
				"node restore references missing topology node %d", nodeID,
			)
		}
		originValue, err := AuditField(replay.Topology[index], AuditOriginField)
		if err != nil {
			return 0, 0, nil, err
		}
		if originValue.IsAbsent() {
			continue
		}
		if root != 0 {
			return 0, 0, nil, errors.New("node restore transition has multiple trash roots")
		}
		origin, ok := originValue.RecordValue()
		if !ok || origin.Kind != "known_origin" {
			return 0, 0, nil, errors.New(
				"in-scope restore requires one known trash origin",
			)
		}
		if err := requireAuditUnsigned(origin, vaultrecord.MetadataNodeIDField, nodeID); err != nil {
			return 0, 0, nil, err
		}
		originParent, err = AuditUnsignedField(origin, "parent_id")
		if err != nil {
			return 0, 0, nil, err
		}
		originName, err = auditNameBytesField(origin)
		if err != nil {
			return 0, 0, nil, err
		}
		root = nodeID
	}
	if root == 0 {
		return 0, 0, nil, errors.New("node restore transition lacks one trash root")
	}
	return root, originParent, originName, nil
}

func (replay *AuditedHistoryReplay) TrashedTopologySubtree(root uint64) ([]uint64, error) {
	rootIndex, ok := replay.TopologyIndex[root]
	if !ok {
		return nil, fmt.Errorf("audit topology lacks trash root %d", root)
	}
	rootStamp, err := AuditField(replay.Topology[rootIndex], "trashed_at")
	if err != nil {
		return nil, err
	}
	rootTime, ok := rootStamp.TimestampValue()
	if !ok {
		return nil, errors.New("audit trash root lacks its trash timestamp")
	}
	children := make(map[uint64][]uint64)
	for _, node := range replay.Topology {
		nodeID, err := AuditUnsignedField(node, vaultrecord.MetadataNodeIDField)
		if err != nil {
			return nil, err
		}
		state, err := AuditTextField(node, AuditStateField)
		if err != nil {
			return nil, err
		}
		parentID, err := auditOptionalParentIDField(node)
		if err != nil {
			return nil, err
		}
		stamp, err := AuditField(node, "trashed_at")
		if err != nil {
			return nil, err
		}
		stampTime, hasStamp := stamp.TimestampValue()
		if state == AuditNodeStateTrash && hasStamp && stampTime == rootTime && parentID != nil {
			children[*parentID] = append(children[*parentID], nodeID)
		}
	}
	var result []uint64
	visited := make(map[uint64]bool)
	pending := []uint64{root}
	for len(pending) != 0 {
		nodeID := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		if visited[nodeID] {
			return nil, fmt.Errorf("audit trash subtree contains a cycle at node %d", nodeID)
		}
		visited[nodeID] = true
		result = append(result, nodeID)
		slices.Sort(children[nodeID])
		for _, child := range slices.Backward(children[nodeID]) {
			pending = append(pending, child)
		}
	}
	slices.Sort(result)
	return result, nil
}

func (replay *AuditedHistoryReplay) nextFreeTopologyName(
	parentID uint64, name []byte,
) ([]byte, error) {
	base, ext := vaultrecord.SplitSuffix(string(name))
	occupied := make(map[string]bool)
	for _, node := range replay.Topology {
		state, err := AuditTextField(node, AuditStateField)
		if err != nil {
			return nil, err
		}
		if state != AuditNodeStateLive {
			continue
		}
		candidateParent, err := auditOptionalParentIDField(node)
		if err != nil {
			return nil, err
		}
		if candidateParent == nil || *candidateParent != parentID {
			continue
		}
		candidateName, err := auditNameBytesField(node)
		if err != nil {
			return nil, err
		}
		occupied[string(candidateName)] = true
	}
	for suffix := 1; ; suffix++ {
		candidate := vaultrecord.SuffixedName(base, ext, suffix)
		if !occupied[candidate] {
			return []byte(candidate), nil
		}
	}
}

func expectedNodeRestorePost(
	pre audit.Record, nodeID, restoreRoot, originParent uint64, finalName []byte,
	restored bool, recordedAt audit.Value,
) (audit.Record, error) {
	expected, err := ReplaceAuditRecordField(pre, "modified_at", recordedAt)
	if err != nil || !restored {
		return expected, err
	}
	liveState, err := audit.Text(AuditNodeStateLive)
	if err != nil {
		return audit.Record{}, err
	}
	expected, err = ReplaceAuditRecordField(expected, AuditStateField, liveState)
	if err != nil {
		return audit.Record{}, err
	}
	expected, err = ReplaceAuditRecordField(expected, "trashed_at", audit.Absent())
	if err != nil {
		return audit.Record{}, err
	}
	expected, err = ReplaceAuditRecordField(expected, AuditOriginField, audit.Absent())
	if err != nil || nodeID != restoreRoot {
		return expected, err
	}
	expected, err = ReplaceAuditRecordField(expected, "parent_id", audit.Unsigned(originParent))
	if err != nil {
		return audit.Record{}, err
	}
	return ReplaceAuditRecordField(expected, "name", audit.Bytes(finalName))
}

func (replay *AuditedHistoryReplay) deriveNodeRestorePathEffects(
	postTopology []audit.Record, restoredIDs []uint64,
) ([]audit.Record, error) {
	scopeID, err := audit.UUID(replay.scopeID)
	if err != nil {
		return nil, err
	}
	trash, err := audit.Text(AuditNodeStateTrash)
	if err != nil {
		return nil, err
	}
	live, err := audit.Text(AuditNodeStateLive)
	if err != nil {
		return nil, err
	}
	effects := make([]audit.Record, 0, len(restoredIDs))
	for _, nodeID := range restoredIDs {
		priorPath, err := auditKnownTrashPath(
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
		if !postLive {
			return nil, fmt.Errorf("node restore result %d is not live", nodeID)
		}
		effects = append(effects, audit.Record{Kind: "path_effect", Fields: []audit.Field{
			{Name: AuditScopeIDField, Value: scopeID},
			{Name: "member_node_id", Value: audit.Unsigned(nodeID)},
			{Name: "old", Value: audit.Nested(audit.Record{Kind: AuditPathStateKind, Fields: []audit.Field{
				{Name: AuditPathField, Value: audit.Bytes(priorPath)}, {Name: AuditStateField, Value: trash},
			}})},
			{Name: "new", Value: audit.Nested(audit.Record{Kind: AuditPathStateKind, Fields: []audit.Field{
				{Name: AuditPathField, Value: audit.Bytes(postPath)}, {Name: AuditStateField, Value: live},
			}})},
		}})
	}
	return effects, nil
}
