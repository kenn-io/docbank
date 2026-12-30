package auditstore

import (
	"context"
	"database/sql"
	"fmt"

	"go.kenn.io/docbank/internal/audit"
	"go.kenn.io/docbank/internal/audithistory"
	"go.kenn.io/docbank/internal/corestore"
)

type AuditedBatchMoveSnapshot struct {
	authority       AuditAuthorityState
	scope           AuditScopeState
	nodeSequence    int64
	operationID     string
	RecordedAt      string
	priorNodes      map[int64]corestore.Node
	priorEventNodes map[int64]corestore.Node
	eventNodeIDs    []int64
}

func (s *Audit) PrepareAuditedBatchMove(
	ctx context.Context, tx *sql.Tx, plan *BatchMovePlan,
) (*AuditedBatchMoveSnapshot, error) {
	authority, scopes, nodeSequence, err := s.LoadAuditedNodeAuthority(ctx, tx, plan.MovedIDs[0])
	if err != nil {
		return nil, err
	}
	if len(scopes) != 1 {
		return nil, corestore.UnsupportedAuditedNodeMutation(plan.MovedIDs[0])
	}
	members, err := AuditScopeMemberSetTx(ctx, tx, scopes[0].scopeID)
	if err != nil {
		return nil, err
	}
	for _, nodeID := range plan.ChangedIDs {
		auditNodeID, err := audithistory.PositiveAuditNodeID(nodeID)
		if err != nil {
			return nil, err
		}
		if !members[auditNodeID] {
			return nil, corestore.UnsupportedAuditedNodeMutation(nodeID)
		}
	}
	for _, nodeID := range plan.MovedIDs {
		affectsTrashOrigin, err := AuditMoveAffectsTrashOriginTx(ctx, tx, scopes[0].scopeID, nodeID)
		if err != nil {
			return nil, err
		}
		if affectsTrashOrigin {
			return nil, fmt.Errorf(
				"moving node %d would change retained trash-origin paths: %w",
				nodeID, corestore.ErrAuditMutationUnsupported,
			)
		}
	}
	operationID, err := corestore.NewUUIDv4()
	if err != nil {
		return nil, err
	}
	snapshot := &AuditedBatchMoveSnapshot{
		authority: authority, scope: scopes[0], nodeSequence: nodeSequence,
		operationID: operationID, RecordedAt: plan.RecordedAt,
		priorNodes: make(map[int64]corestore.Node, len(plan.ChangedIDs)),
	}
	for _, nodeID := range plan.ChangedIDs {
		node, err := corestore.NodeByIDTx(ctx, tx, nodeID)
		if err != nil {
			return nil, err
		}
		snapshot.priorNodes[nodeID] = node
	}
	if err := s.addBatchMoveSubtreePaths(ctx, tx, plan); err != nil {
		return nil, err
	}
	snapshot.eventNodeIDs, err = batchMoveChangedPathIDs(*plan, members)
	if err != nil {
		return nil, err
	}
	if len(snapshot.eventNodeIDs) == 0 {
		return nil, fmt.Errorf("audited batch move changes no protected path: %w", corestore.ErrInvalidBatchMove)
	}
	snapshot.priorEventNodes = make(map[int64]corestore.Node, len(snapshot.eventNodeIDs))
	for _, nodeID := range snapshot.eventNodeIDs {
		node, err := corestore.NodeByIDTx(ctx, tx, nodeID)
		if err != nil {
			return nil, err
		}
		snapshot.priorEventNodes[nodeID] = node
	}
	return snapshot, nil
}

func (s *Audit) PersistAuditedBatchMove(
	ctx context.Context, tx *sql.Tx, snapshot AuditedBatchMoveSnapshot, plan BatchMovePlan,
) error {
	resultingNodes := make(map[int64]corestore.Node, len(snapshot.priorNodes))
	for nodeID := range snapshot.priorNodes {
		node, err := corestore.NodeByIDTx(ctx, tx, nodeID)
		if err != nil {
			return err
		}
		resultingNodes[nodeID] = node
	}
	resultingEventNodes := make(map[int64]corestore.Node, len(snapshot.eventNodeIDs))
	for _, nodeID := range snapshot.eventNodeIDs {
		node, err := corestore.NodeByIDTx(ctx, tx, nodeID)
		if err != nil {
			return err
		}
		resultingEventNodes[nodeID] = node
	}
	values, err := MakeAuditedMutationValues(
		s.Vault, snapshot.authority.LineageID, snapshot.operationID, snapshot.RecordedAt,
	)
	if err != nil {
		return err
	}
	topology, err := makeAuditedMoveTopologyDelta(values.OperationID, snapshot.priorNodes, resultingNodes)
	if err != nil {
		return err
	}
	effects, err := makeAuditedBatchMovePathEffects(
		snapshot.scope.scopeID, snapshot.eventNodeIDs, plan.PriorPaths, plan.FinalPaths,
	)
	if err != nil {
		return err
	}
	return PersistAuditedTopologyMutation(
		ctx, tx, values, snapshot.authority, snapshot.scope, snapshot.nodeSequence,
		topology, effects, snapshot.priorNodes, resultingNodes,
		snapshot.priorEventNodes, resultingEventNodes,
	)
}

func makeAuditedBatchMovePathEffects(
	scopeID string, nodeIDs []int64, priorPaths, resultingPaths map[int64]string,
) ([]audit.Record, error) {
	scopeValue, err := audit.UUID(scopeID)
	if err != nil {
		return nil, err
	}
	live, err := audit.Text(audithistory.AuditNodeStateLive)
	if err != nil {
		return nil, err
	}
	effects := make([]audit.Record, 0, len(nodeIDs))
	for _, nodeID := range nodeIDs {
		auditNodeID, err := audithistory.PositiveAuditNodeID(nodeID)
		if err != nil {
			return nil, err
		}
		priorPath, resultingPath := priorPaths[nodeID], resultingPaths[nodeID]
		if priorPath == "" || resultingPath == "" || priorPath == resultingPath {
			return nil, fmt.Errorf("audited batch move has invalid path effect for node %d", nodeID)
		}
		effects = append(effects, audit.Record{Kind: "path_effect", Fields: []audit.Field{
			{Name: audithistory.AuditScopeIDField, Value: scopeValue},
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
