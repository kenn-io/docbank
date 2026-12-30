package auditstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"

	"go.kenn.io/docbank/internal/audit"
	"go.kenn.io/docbank/internal/audithistory"
	"go.kenn.io/docbank/internal/corestore"
)

type AuditedRestoreSnapshot struct {
	Authority                AuditAuthorityState
	Scope                    AuditScopeState
	NodeSequence             int64
	OperationID, RecordedAt  string
	Target                   RestoreTarget
	PriorNodes, PriorSubtree map[int64]corestore.Node
	PriorTopology            map[int64]audit.Record
	priorPaths               map[int64]string
	SubtreeIDs               []int64
}

func (s *Audit) PrepareAuditedRestore(
	ctx context.Context, tx *sql.Tx, node corestore.Node, ifRev int64,
) (AuditedRestoreSnapshot, error) {
	var snapshot AuditedRestoreSnapshot
	if node.TrashedAt == nil {
		return snapshot, fmt.Errorf("node %d: %w", node.ID, corestore.ErrNotTrashed)
	}
	if ifRev != corestore.UnconditionalRev && node.Revision != ifRev {
		return snapshot, fmt.Errorf(
			"node %d at revision %d, expected %d: %w",
			node.ID, node.Revision, ifRev, corestore.ErrStaleRevision,
		)
	}
	target, err := s.RestoreTargetTx(ctx, tx, node)
	if err != nil {
		return snapshot, err
	}
	if target.originParentID == nil || target.DestID != *target.originParentID {
		return snapshot, fmt.Errorf(
			"restoring node %d requires a scope-boundary fallback: %w",
			node.ID, corestore.ErrAuditMutationUnsupported,
		)
	}
	authority, scopes, nodeSequence, err := s.LoadAuditedNodeAuthority(ctx, tx, node.ID)
	if err != nil {
		return snapshot, err
	}
	if len(scopes) != 1 {
		return snapshot, corestore.UnsupportedAuditedNodeMutation(node.ID)
	}
	scope := scopes[0]
	if target.FinalName != target.originalName {
		affectsTrashOrigin, err := AuditMoveAffectsTrashOriginTx(ctx, tx, scope.scopeID, node.ID)
		if err != nil {
			return snapshot, err
		}
		if affectsTrashOrigin {
			return snapshot, fmt.Errorf(
				"restoring node %d under a conflict suffix would change retained trash-origin paths: %w",
				node.ID, corestore.ErrAuditMutationUnsupported,
			)
		}
	}
	destinationMember, err := nodeInAuditScopeTx(ctx, tx, target.DestID, scope.scopeID)
	if err != nil {
		return snapshot, err
	}
	if !destinationMember {
		return snapshot, corestore.UnsupportedAuditedNodeMutation(target.DestID)
	}
	subtreeIDs, err := TrashedSubtreeIDsTx(ctx, tx, node.ID, *node.TrashedAt)
	if err != nil {
		return snapshot, err
	}
	priorSubtree := make(map[int64]corestore.Node, len(subtreeIDs))
	for _, nodeID := range subtreeIDs {
		member, err := nodeInAuditScopeTx(ctx, tx, nodeID, scope.scopeID)
		if err != nil {
			return snapshot, err
		}
		if !member {
			return snapshot, corestore.UnsupportedAuditedNodeMutation(nodeID)
		}
		prior, err := corestore.NodeByIDTx(ctx, tx, nodeID)
		if err != nil {
			return snapshot, err
		}
		priorSubtree[nodeID] = prior
	}
	originParentPath, err := corestore.PathOf(ctx, tx, target.DestID)
	if err != nil {
		return snapshot, err
	}
	rootTrashPath := append([]byte("@trash/known"), []byte(originParentPath)...)
	if rootTrashPath[len(rootTrashPath)-1] != '/' {
		rootTrashPath = append(rootTrashPath, '/')
	}
	rootTrashPath = append(rootTrashPath, []byte(target.originalName)...)
	priorPaths := make(map[int64]string, len(subtreeIDs))
	for _, nodeID := range subtreeIDs {
		path, err := auditedTrashSubtreePath(
			priorSubtree, node.ID, nodeID, string(rootTrashPath),
		)
		if err != nil {
			return snapshot, err
		}
		priorPaths[nodeID] = path
	}
	changedIDs := append(slices.Clone(subtreeIDs), target.DestID)
	slices.Sort(changedIDs)
	priorNodes := make(map[int64]corestore.Node, len(changedIDs))
	priorTopology := make(map[int64]audit.Record, len(changedIDs))
	for _, nodeID := range changedIDs {
		prior, err := corestore.NodeByIDTx(ctx, tx, nodeID)
		if err != nil {
			return snapshot, err
		}
		topology, err := AuditTopologyForNodeTx(ctx, tx, nodeID)
		if err != nil {
			return snapshot, err
		}
		priorNodes[nodeID], priorTopology[nodeID] = prior, topology
	}
	operationID, err := corestore.NewUUIDv4()
	if err != nil {
		return snapshot, err
	}
	return AuditedRestoreSnapshot{
		Authority: authority, Scope: scope, NodeSequence: nodeSequence,
		OperationID: operationID, RecordedAt: corestore.NowRFC3339(), Target: target,
		PriorNodes: priorNodes, PriorSubtree: priorSubtree, PriorTopology: priorTopology,
		priorPaths: priorPaths, SubtreeIDs: subtreeIDs,
	}, nil
}

func TrashedSubtreeIDsTx(
	ctx context.Context, tx *sql.Tx, rootID int64, trashedAt string,
) ([]int64, error) {
	rows, err := tx.QueryContext(
		ctx, `SELECT id,parent_id FROM nodes WHERE trashed_at=$1 ORDER BY id`, trashedAt,
	)
	if err != nil {
		return nil, fmt.Errorf("listing trashed subtree of node %d: %w", rootID, err)
	}
	defer func() { _ = rows.Close() }()
	children := make(map[int64][]int64)
	foundRoot := false
	for rows.Next() {
		var id int64
		var parentID sql.NullInt64
		if err := rows.Scan(&id, &parentID); err != nil {
			return nil, fmt.Errorf("scanning trashed subtree of node %d: %w", rootID, err)
		}
		foundRoot = foundRoot || id == rootID
		if parentID.Valid {
			children[parentID.Int64] = append(children[parentID.Int64], id)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("listing trashed subtree of node %d: %w", rootID, err)
	}
	if !foundRoot {
		return nil, fmt.Errorf("node %d is not a restorable trash root: %w", rootID, corestore.ErrNotTrashed)
	}
	visited := make(map[int64]bool)
	var result []int64
	var visit func(int64) error
	visit = func(nodeID int64) error {
		if visited[nodeID] {
			return errors.New("trashed subtree contains a parent cycle")
		}
		visited[nodeID] = true
		result = append(result, nodeID)
		for _, childID := range children[nodeID] {
			if err := visit(childID); err != nil {
				return err
			}
		}
		return nil
	}
	if err := visit(rootID); err != nil {
		return nil, err
	}
	slices.Sort(result)
	return result, nil
}

func auditedTrashSubtreePath(
	nodes map[int64]corestore.Node, rootID, nodeID int64, rootPath string,
) (string, error) {
	if nodeID == rootID {
		return rootPath, nil
	}
	visited := make(map[int64]bool)
	var names []string
	currentID := nodeID
	for currentID != rootID {
		if visited[currentID] {
			return "", errors.New("audited trash subtree contains a parent cycle")
		}
		visited[currentID] = true
		current, ok := nodes[currentID]
		if !ok || current.ParentID == nil {
			return "", fmt.Errorf("audited trash subtree node %d lacks its parent", currentID)
		}
		names = append(names, current.Name)
		currentID = *current.ParentID
	}
	result := []byte(rootPath)
	for _, name := range slices.Backward(names) {
		result = append(result, '/')
		result = append(result, name...)
	}
	return string(result), nil
}

func MakeAuditedRestorePathEffects(
	snapshot AuditedRestoreSnapshot, resultingPaths map[int64]string,
) ([]audit.Record, error) {
	scopeID, err := audit.UUID(snapshot.Scope.scopeID)
	if err != nil {
		return nil, err
	}
	trash, err := audit.Text(audithistory.AuditNodeStateTrash)
	if err != nil {
		return nil, err
	}
	live, err := audit.Text(audithistory.AuditNodeStateLive)
	if err != nil {
		return nil, err
	}
	effects := make([]audit.Record, 0, len(snapshot.SubtreeIDs))
	for _, nodeID := range snapshot.SubtreeIDs {
		auditNodeID, err := audithistory.PositiveAuditNodeID(nodeID)
		if err != nil {
			return nil, err
		}
		priorPath, resultingPath := snapshot.priorPaths[nodeID], resultingPaths[nodeID]
		if priorPath == "" || resultingPath == "" {
			return nil, fmt.Errorf("audited restore lacks a path for node %d", nodeID)
		}
		effects = append(effects, audit.Record{Kind: "path_effect", Fields: []audit.Field{
			{Name: audithistory.AuditScopeIDField, Value: scopeID},
			{Name: "member_node_id", Value: audit.Unsigned(auditNodeID)},
			{Name: "old", Value: audit.Nested(audit.Record{Kind: audithistory.AuditPathStateKind, Fields: []audit.Field{
				{Name: audithistory.AuditPathField, Value: audit.Bytes([]byte(priorPath))}, {Name: audithistory.AuditStateField, Value: trash},
			}})},
			{Name: "new", Value: audit.Nested(audit.Record{Kind: audithistory.AuditPathStateKind, Fields: []audit.Field{
				{Name: audithistory.AuditPathField, Value: audit.Bytes([]byte(resultingPath))}, {Name: audithistory.AuditStateField, Value: live},
			}})},
		}})
	}
	return effects, nil
}
