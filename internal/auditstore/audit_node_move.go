package auditstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"slices"

	"go.kenn.io/docbank/internal/audit"
	"go.kenn.io/docbank/internal/audithistory"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/vaultrecord"
)

type auditedMoveSnapshot struct {
	authority                AuditAuthorityState
	scope                    AuditScopeState
	nodeSequence             int64
	operationID, recordedAt  string
	priorNodes, priorSubtree map[int64]corestore.Node
	priorPaths               map[int64]string
	subtreeIDs               []int64
}

func (s *Audit) moveAuditedTx(
	ctx context.Context, tx *sql.Tx, id, newParentID int64, newName string, ifRev int64,
) (corestore.Node, error) {
	snapshot, normalizedName, noChange, err := s.prepareAuditedMove(
		ctx, tx, id, newParentID, newName, ifRev,
	)
	if err != nil {
		return corestore.Node{}, err
	}
	if noChange {
		return snapshot.priorSubtree[id], nil
	}
	moved, err := s.MoveAtTx(
		ctx, tx, id, newParentID, normalizedName, ifRev, snapshot.recordedAt,
	)
	if err != nil {
		return corestore.Node{}, err
	}
	resultingNodes := make(map[int64]corestore.Node, len(snapshot.priorNodes))
	for nodeID := range snapshot.priorNodes {
		node, err := corestore.NodeByIDTx(ctx, tx, nodeID)
		if err != nil {
			return corestore.Node{}, err
		}
		resultingNodes[nodeID] = node
	}
	resultingSubtree := make(map[int64]corestore.Node, len(snapshot.subtreeIDs))
	resultingPaths := make(map[int64]string, len(snapshot.subtreeIDs))
	for _, nodeID := range snapshot.subtreeIDs {
		node, err := corestore.NodeByIDTx(ctx, tx, nodeID)
		if err != nil {
			return corestore.Node{}, err
		}
		path, err := corestore.PathOf(ctx, tx, nodeID)
		if err != nil {
			return corestore.Node{}, err
		}
		resultingSubtree[nodeID], resultingPaths[nodeID] = node, path
	}
	if err := persistAuditedMove(
		ctx, tx, s.Vault, snapshot, resultingNodes, resultingSubtree, resultingPaths,
	); err != nil {
		return corestore.Node{}, err
	}
	return moved, nil
}

func (s *Audit) prepareAuditedMove(
	ctx context.Context, tx *sql.Tx, id, newParentID int64, newName string, ifRev int64,
) (auditedMoveSnapshot, string, bool, error) {
	var snapshot auditedMoveSnapshot
	if id == s.Root {
		return snapshot, "", false, corestore.ErrIsRoot
	}
	normalizedName, err := vaultrecord.NormalizeName(newName)
	if err != nil {
		return snapshot, "", false, err
	}
	moved, err := corestore.NodeByIDTx(ctx, tx, id)
	if err != nil {
		return snapshot, "", false, err
	}
	if moved.TrashedAt != nil {
		return snapshot, "", false, fmt.Errorf("node %d is trashed: %w", id, corestore.ErrNotFound)
	}
	if ifRev != corestore.UnconditionalRev && moved.Revision != ifRev {
		return snapshot, "", false, fmt.Errorf(
			"node %d at revision %d, expected %d: %w", id, moved.Revision, ifRev, corestore.ErrStaleRevision,
		)
	}
	if _, err := corestore.LiveDirTx(ctx, tx, newParentID); err != nil {
		return snapshot, "", false, err
	}
	inCycle, err := corestore.IsAncestorTx(ctx, tx, id, newParentID)
	if err != nil {
		return snapshot, "", false, err
	}
	if inCycle {
		return snapshot, "", false, fmt.Errorf("moving node %d under %d: %w", id, newParentID, corestore.ErrCycle)
	}
	authority, scopes, nodeSequence, err := s.LoadAuditedNodeAuthority(ctx, tx, id)
	if err != nil {
		return snapshot, "", false, err
	}
	if len(scopes) != 1 {
		return snapshot, "", false, corestore.UnsupportedAuditedNodeMutation(id)
	}
	oldParentID := *moved.ParentID
	if oldParentID == newParentID && moved.Name == normalizedName {
		snapshot.priorSubtree = map[int64]corestore.Node{id: moved}
		return snapshot, normalizedName, true, nil
	}
	affectsTrashOrigin, err := AuditMoveAffectsTrashOriginTx(ctx, tx, scopes[0].scopeID, id)
	if err != nil {
		return snapshot, "", false, err
	}
	if affectsTrashOrigin {
		return snapshot, "", false, fmt.Errorf(
			"moving node %d would change retained trash-origin paths: %w",
			id, corestore.ErrAuditMutationUnsupported,
		)
	}
	for _, parentID := range []int64{oldParentID, newParentID} {
		member, err := nodeInAuditScopeTx(ctx, tx, parentID, scopes[0].scopeID)
		if err != nil {
			return snapshot, "", false, err
		}
		if !member {
			return snapshot, "", false, corestore.UnsupportedAuditedNodeMutation(parentID)
		}
	}
	subtreeIDs, err := liveSubtreeIDsTx(ctx, tx, id)
	if err != nil {
		return snapshot, "", false, err
	}
	priorSubtree := make(map[int64]corestore.Node, len(subtreeIDs))
	priorPaths := make(map[int64]string, len(subtreeIDs))
	for _, nodeID := range subtreeIDs {
		member, err := nodeInAuditScopeTx(ctx, tx, nodeID, scopes[0].scopeID)
		if err != nil {
			return snapshot, "", false, err
		}
		if !member {
			return snapshot, "", false, corestore.UnsupportedAuditedNodeMutation(nodeID)
		}
		node, err := corestore.NodeByIDTx(ctx, tx, nodeID)
		if err != nil {
			return snapshot, "", false, err
		}
		path, err := corestore.PathOf(ctx, tx, nodeID)
		if err != nil {
			return snapshot, "", false, err
		}
		priorSubtree[nodeID], priorPaths[nodeID] = node, path
	}
	directIDs := []int64{id, oldParentID}
	if newParentID != oldParentID {
		directIDs = append(directIDs, newParentID)
	}
	slices.Sort(directIDs)
	priorNodes := make(map[int64]corestore.Node, len(directIDs))
	for _, nodeID := range directIDs {
		node, err := corestore.NodeByIDTx(ctx, tx, nodeID)
		if err != nil {
			return snapshot, "", false, err
		}
		priorNodes[nodeID] = node
	}
	operationID, err := corestore.NewUUIDv4()
	if err != nil {
		return snapshot, "", false, err
	}
	snapshot = auditedMoveSnapshot{
		authority: authority, scope: scopes[0], nodeSequence: nodeSequence,
		operationID: operationID, recordedAt: corestore.CatalogTimestamp(),
		priorNodes: priorNodes, priorSubtree: priorSubtree,
		priorPaths: priorPaths, subtreeIDs: subtreeIDs,
	}
	return snapshot, normalizedName, false, nil
}

func nodeInAuditScopeTx(
	ctx context.Context, tx *sql.Tx, nodeID int64, scopeID string,
) (bool, error) {
	var member bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(
		SELECT 1 FROM audit_memberships WHERE scope_id=$1 AND node_id=$2
	)`, scopeID, nodeID).Scan(&member); err != nil {
		return false, fmt.Errorf("checking audit membership for node %d: %w", nodeID, err)
	}
	return member, nil
}

func AuditScopeMemberSetTx(
	ctx context.Context, tx *sql.Tx, scopeID string,
) (map[uint64]bool, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT node_id FROM audit_memberships WHERE scope_id=$1 ORDER BY node_id`, scopeID)
	if err != nil {
		return nil, fmt.Errorf("listing audit scope %s members: %w", scopeID, err)
	}
	defer func() { _ = rows.Close() }()
	result := make(map[uint64]bool)
	for rows.Next() {
		var rawID int64
		if err := rows.Scan(&rawID); err != nil {
			return nil, fmt.Errorf("scanning audit scope %s member: %w", scopeID, err)
		}
		nodeID, err := audithistory.PositiveAuditNodeID(rawID)
		if err != nil {
			return nil, err
		}
		result[nodeID] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("listing audit scope %s members: %w", scopeID, err)
	}
	return result, nil
}

func liveSubtreeIDsTx(ctx context.Context, tx *sql.Tx, rootID int64) ([]int64, error) {
	rows, err := tx.QueryContext(ctx, `WITH RECURSIVE subtree(id) AS (
		SELECT id FROM nodes WHERE id=$1 AND trashed_at IS NULL
		UNION ALL
		SELECT node.id FROM nodes node JOIN subtree ON node.parent_id=subtree.id
		WHERE node.trashed_at IS NULL
	) SELECT id FROM subtree ORDER BY id`, rootID)
	if err != nil {
		return nil, fmt.Errorf("listing live subtree of node %d: %w", rootID, err)
	}
	defer func() { _ = rows.Close() }()
	var result []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scanning live subtree of node %d: %w", rootID, err)
		}
		result = append(result, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("listing live subtree of node %d: %w", rootID, err)
	}
	if len(result) == 0 {
		return nil, fmt.Errorf("node %d: %w", rootID, corestore.ErrNotFound)
	}
	return result, nil
}

func persistAuditedMove(
	ctx context.Context, tx *sql.Tx, vaultID string, snapshot auditedMoveSnapshot,
	resultingNodes, resultingSubtree map[int64]corestore.Node, resultingPaths map[int64]string,
) error {
	values, err := MakeAuditedMutationValues(
		vaultID, snapshot.authority.LineageID, snapshot.operationID, snapshot.recordedAt,
	)
	if err != nil {
		return err
	}
	topology, err := makeAuditedMoveTopologyDelta(
		values.OperationID, snapshot.priorNodes, resultingNodes,
	)
	if err != nil {
		return err
	}
	effects, err := makeAuditedMovePathEffects(snapshot, resultingPaths)
	if err != nil {
		return err
	}
	return PersistAuditedTopologyMutation(
		ctx, tx, values, snapshot.authority, snapshot.scope, snapshot.nodeSequence,
		topology, effects, snapshot.priorNodes, resultingNodes,
		snapshot.priorSubtree, resultingSubtree,
	)
}

func makeAuditedMoveTopologyDelta(
	operationID audit.Value, prior, resulting map[int64]corestore.Node,
) (audit.Record, error) {
	priorRecords := make(map[int64]audit.Record, len(prior))
	resultingRecords := make(map[int64]audit.Record, len(resulting))
	for nodeID, priorNode := range prior {
		resultingNode, ok := resulting[nodeID]
		if !ok {
			return audit.Record{}, fmt.Errorf("audited move lacks resulting node %d", nodeID)
		}
		pre, err := auditTopologyForLiveNode(priorNode)
		if err != nil {
			return audit.Record{}, err
		}
		post, err := auditTopologyForLiveNode(resultingNode)
		if err != nil {
			return audit.Record{}, err
		}
		priorRecords[nodeID], resultingRecords[nodeID] = pre, post
	}
	return MakeAuditedTopologyRecordDelta(operationID, priorRecords, resultingRecords)
}

func makeAuditedTopologyDelta(operationID audit.Value, changes []audit.Record) audit.Record {
	return audit.Record{Kind: audithistory.AuditTopologyDeltaField, Fields: []audit.Field{
		{Name: audithistory.AuditOperationIDField, Value: operationID},
		{Name: "changes", Value: audit.List(AuditNestedValues(changes)...)},
	}}
}

func makeAuditedMovePathEffects(
	snapshot auditedMoveSnapshot, resultingPaths map[int64]string,
) ([]audit.Record, error) {
	scopeID, err := audit.UUID(snapshot.scope.scopeID)
	if err != nil {
		return nil, err
	}
	live, err := audit.Text(audithistory.AuditNodeStateLive)
	if err != nil {
		return nil, err
	}
	effects := make([]audit.Record, 0, len(snapshot.subtreeIDs))
	for _, nodeID := range snapshot.subtreeIDs {
		auditNodeID, err := audithistory.PositiveAuditNodeID(nodeID)
		if err != nil {
			return nil, err
		}
		priorPath, resultingPath := snapshot.priorPaths[nodeID], resultingPaths[nodeID]
		if priorPath == resultingPath {
			return nil, fmt.Errorf(
				"audited move did not change path of subtree node %d", nodeID,
			)
		}
		effects = append(effects, audit.Record{Kind: "path_effect", Fields: []audit.Field{
			{Name: audithistory.AuditScopeIDField, Value: scopeID},
			{Name: "member_node_id", Value: audit.Unsigned(auditNodeID)},
			{Name: "old", Value: audit.Nested(audit.Record{Kind: audithistory.AuditPathStateKind, Fields: []audit.Field{
				{Name: audithistory.AuditPathField, Value: audit.Bytes([]byte(priorPath))},
				{Name: audithistory.AuditStateField, Value: live},
			}})},
			{Name: "new", Value: audit.Nested(audit.Record{Kind: audithistory.AuditPathStateKind, Fields: []audit.Field{
				{Name: audithistory.AuditPathField, Value: audit.Bytes([]byte(resultingPath))},
				{Name: audithistory.AuditStateField, Value: live},
			}})},
		}})
	}
	return effects, nil
}

func makeAuditedTopologyStateChanges(
	prior, resulting map[int64]corestore.Node,
) ([]audit.Record, error) {
	changes := make([]audit.Record, 0, len(prior))
	for nodeID, priorNode := range prior {
		resultingNode, ok := resulting[nodeID]
		if !ok {
			return nil, fmt.Errorf("audited move lacks resulting member %d", nodeID)
		}
		change, err := makeAuditMemberStateChange(priorNode, resultingNode)
		if err != nil {
			return nil, err
		}
		changes = append(changes, change)
	}
	if err := audithistory.SortAuditTopologyRecords(changes); err != nil {
		return nil, err
	}
	return changes, nil
}

func makeAuditedPathEvents(
	values AuditedMutationValues, scopeID string, prior, resulting map[int64]corestore.Node,
	effects []audit.Record, topologyDigest audithistory.AuditRecordHash,
) ([]audit.Record, error) {
	events := make([]audit.Record, len(effects))
	ordinal := uint64(0)
	for index, effect := range effects {
		auditNodeID, err := audithistory.AuditUnsignedField(effect, "member_node_id")
		if err != nil {
			return nil, err
		}
		if auditNodeID > math.MaxInt64 {
			return nil, fmt.Errorf("audited path effect node %d exceeds signed node range", auditNodeID)
		}
		nodeID := int64(auditNodeID)
		priorNode, priorOK := prior[nodeID]
		resultingNode, resultingOK := resulting[nodeID]
		if !priorOK || !resultingOK {
			return nil, fmt.Errorf("audited path effect lacks node state for %d", nodeID)
		}
		events[index], err = makeAuditedPathEvent(
			values, scopeID, ordinal, priorNode, resultingNode, effect, topologyDigest,
		)
		if err != nil {
			return nil, err
		}
		ordinal++
	}
	return events, nil
}

func makeAuditedPathEvent(
	values AuditedMutationValues, scopeID string, ordinal uint64,
	prior, resulting corestore.Node, effect audit.Record, topologyDigest audithistory.AuditRecordHash,
) (audit.Record, error) {
	nodeID, err := audithistory.PositiveAuditNodeID(prior.ID)
	if err != nil || resulting.ID != prior.ID {
		return audit.Record{}, errors.New("audited move changes affected node identity")
	}
	scopeValue, err := audit.UUID(scopeID)
	if err != nil {
		return audit.Record{}, err
	}
	kind, err := audit.Text("node_path")
	if err != nil {
		return audit.Record{}, err
	}
	identity, err := audithistory.HashAuditRecord(audit.Record{Kind: "event_identity", Fields: []audit.Field{
		{Name: audithistory.AuditOperationIDField, Value: values.OperationID},
		{Name: audithistory.AuditEventOrdinalField, Value: audit.Unsigned(ordinal)},
	}})
	if err != nil {
		return audit.Record{}, err
	}
	pre, err := audithistory.AuditNestedField(effect, "old")
	if err != nil {
		return audit.Record{}, err
	}
	post, err := audithistory.AuditNestedField(effect, "new")
	if err != nil {
		return audit.Record{}, err
	}
	priorVersion, err := auditNodeCurrentVersion(prior)
	if err != nil {
		return audit.Record{}, err
	}
	resultingVersion, err := auditNodeCurrentVersion(resulting)
	if err != nil {
		return audit.Record{}, err
	}
	priorRevision, err := audithistory.PositiveAuditRevision(prior.Revision)
	if err != nil {
		return audit.Record{}, err
	}
	resultingRevision, err := audithistory.PositiveAuditRevision(resulting.Revision)
	if err != nil {
		return audit.Record{}, err
	}
	return audit.Record{Kind: "audit_event", Fields: []audit.Field{
		{Name: "event_id", Value: identity.Value},
		{Name: audithistory.AuditOperationIDField, Value: values.OperationID},
		{Name: vaultrecord.MetadataNodeIDField, Value: audit.Unsigned(nodeID)},
		{Name: "event_kind", Value: kind},
		{Name: audithistory.AuditScopeIDField, Value: scopeValue},
		{Name: "target_node_id", Value: audit.Absent()},
		{Name: "attachment_kind", Value: audit.Absent()},
		{Name: "attachment_identity", Value: audit.Absent()},
		{Name: "source_version_id", Value: audit.Absent()},
		{Name: audithistory.AuditEventOrdinalField, Value: audit.Unsigned(ordinal)},
		{Name: audithistory.AuditRecordedAtField, Value: values.recordedAt},
		{Name: "prior_node_revision", Value: audit.Unsigned(priorRevision)},
		{Name: "resulting_node_revision", Value: audit.Unsigned(resultingRevision)},
		{Name: "prior_current_version_id", Value: priorVersion},
		{Name: "resulting_current_version_id", Value: resultingVersion},
		{Name: audithistory.AuditOriginField, Value: values.origin},
		{Name: "agent_label", Value: audit.Absent()},
		{Name: "pre", Value: audit.Nested(pre)},
		{Name: "post", Value: audit.Nested(post)},
		{Name: audithistory.AuditTopologyDeltaField, Value: topologyDigest.Value},
		{Name: "baseline_digest", Value: audit.Absent()},
	}}, nil
}

func makeAuditedTopologyMutation(
	values AuditedMutationValues, sequence int64, events, changes []audit.Record,
	topologyDigest audithistory.AuditRecordHash, effectCount uint64, effectDigest audithistory.AuditRecordHash,
) (audit.Record, error) {
	auditSequence, err := audithistory.PositiveAuditInteger("operation sequence", sequence)
	if err != nil {
		return audit.Record{}, err
	}
	return audit.Record{Kind: "canonical_mutation", Fields: []audit.Field{
		{Name: audithistory.AuditVaultIDField, Value: values.vaultID},
		{Name: "operation_sequence", Value: audit.Unsigned(auditSequence)},
		{Name: audithistory.AuditOperationIDField, Value: values.OperationID},
		{Name: "grouping_id", Value: audit.Absent()},
		{Name: audithistory.AuditRecordedAtField, Value: values.recordedAt},
		{Name: audithistory.AuditOriginField, Value: values.origin},
		{Name: "agent_label", Value: audit.Absent()},
		{Name: "events", Value: audit.List(AuditNestedValues(events)...)},
		{Name: "member_state_changes", Value: audit.List(AuditNestedValues(changes)...)},
		{Name: "baselines", Value: audit.List()},
		{Name: audithistory.AuditTopologyDeltaField, Value: topologyDigest.Value},
		{Name: "path_effect_count", Value: audit.Unsigned(effectCount)},
		{Name: "path_effect_digest", Value: effectDigest.Value},
		{Name: audithistory.AuditWitnessChangeCountField, Value: audit.Unsigned(0)},
		{Name: "witness_change_digest", Value: audit.Absent()},
		{Name: audithistory.AuditAttachedMetadataChangeCountField, Value: audit.Unsigned(0)},
		{Name: "attached_metadata_change_digest", Value: audit.Absent()},
	}}, nil
}

func makeAuditedTopologyAllocationEntry(
	values AuditedMutationValues, sequence, nodeSequence int64,
	previousHead string, mutationHash, topologyDigest audit.Value,
) (audit.Record, error) {
	entry, err := makeAuditAllocationEntry(
		values, sequence, nodeSequence, previousHead, mutationHash,
	)
	if err != nil {
		return audit.Record{}, err
	}
	entry, err = audithistory.ReplaceAuditRecordField(entry, "has_topology_change", audit.Bool(true))
	if err != nil {
		return audit.Record{}, err
	}
	return audithistory.ReplaceAuditRecordField(entry, audithistory.AuditTopologyDeltaField, topologyDigest)
}
