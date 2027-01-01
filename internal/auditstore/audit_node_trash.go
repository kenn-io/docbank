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

type AuditedTrashSnapshot struct {
	Authority                AuditAuthorityState
	Scope                    AuditScopeState
	NodeSequence             int64
	OperationID, RecordedAt  string
	PriorNodes, PriorSubtree map[int64]corestore.Node
	PriorPaths               map[int64]string
	SubtreeIDs               []int64
}

func (s *Audit) PrepareAuditedTrash(
	ctx context.Context, tx *sql.Tx, node corestore.Node, ifRev int64,
) (AuditedTrashSnapshot, error) {
	var snapshot AuditedTrashSnapshot
	if node.ID == s.Root {
		return snapshot, corestore.ErrIsRoot
	}
	if node.TrashedAt != nil {
		return snapshot, fmt.Errorf("node %d already trashed: %w", node.ID, corestore.ErrNotFound)
	}
	if ifRev != corestore.UnconditionalRev && node.Revision != ifRev {
		return snapshot, fmt.Errorf(
			"node %d at revision %d, expected %d: %w",
			node.ID, node.Revision, ifRev, corestore.ErrStaleRevision,
		)
	}
	if node.ParentID == nil {
		return snapshot, corestore.ErrIsRoot
	}
	authority, scopes, nodeSequence, err := s.LoadAuditedNodeAuthority(ctx, tx, node.ID)
	if err != nil {
		return snapshot, err
	}
	if len(scopes) != 1 {
		return snapshot, corestore.UnsupportedAuditedNodeMutation(node.ID)
	}
	scope := scopes[0]
	parentMember, err := nodeInAuditScopeTx(ctx, tx, *node.ParentID, scope.scopeID)
	if err != nil {
		return snapshot, err
	}
	if !parentMember {
		return snapshot, corestore.UnsupportedAuditedNodeMutation(*node.ParentID)
	}
	subtreeIDs, err := liveSubtreeIDsTx(ctx, tx, node.ID)
	if err != nil {
		return snapshot, err
	}
	priorSubtree := make(map[int64]corestore.Node, len(subtreeIDs))
	priorPaths := make(map[int64]string, len(subtreeIDs))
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
		path, err := corestore.PathOf(ctx, tx, nodeID)
		if err != nil {
			return snapshot, err
		}
		priorSubtree[nodeID], priorPaths[nodeID] = prior, path
	}
	changedIDs := append(slices.Clone(subtreeIDs), *node.ParentID)
	slices.Sort(changedIDs)
	priorNodes := make(map[int64]corestore.Node, len(changedIDs))
	for _, nodeID := range changedIDs {
		prior, err := corestore.NodeByIDTx(ctx, tx, nodeID)
		if err != nil {
			return snapshot, err
		}
		priorNodes[nodeID] = prior
	}
	operationID, err := corestore.NewUUIDv4()
	if err != nil {
		return snapshot, err
	}
	recordedAt, err := corestore.NextTrashTimestampTx(ctx, tx, corestore.NowRFC3339())
	if err != nil {
		return snapshot, err
	}
	snapshot = AuditedTrashSnapshot{
		Authority: authority, Scope: scope, NodeSequence: nodeSequence,
		OperationID: operationID, RecordedAt: recordedAt,
		PriorNodes: priorNodes, PriorSubtree: priorSubtree,
		PriorPaths: priorPaths, SubtreeIDs: subtreeIDs,
	}
	return snapshot, nil
}

func MakeAuditedTrashTopologyDelta(
	operationID audit.Value, prior map[int64]corestore.Node, resulting map[int64]audit.Record,
) (audit.Record, error) {
	priorRecords := make(map[int64]audit.Record, len(prior))
	for nodeID, priorNode := range prior {
		pre, err := auditTopologyForLiveNode(priorNode)
		if err != nil {
			return audit.Record{}, err
		}
		priorRecords[nodeID] = pre
	}
	return MakeAuditedTopologyRecordDelta(operationID, priorRecords, resulting)
}

func MakeAuditedTrashPathEffects(snapshot AuditedTrashSnapshot) ([]audit.Record, error) {
	scopeID, err := audit.UUID(snapshot.Scope.scopeID)
	if err != nil {
		return nil, err
	}
	live, err := audit.Text(audithistory.AuditNodeStateLive)
	if err != nil {
		return nil, err
	}
	trash, err := audit.Text(audithistory.AuditNodeStateTrash)
	if err != nil {
		return nil, err
	}
	effects := make([]audit.Record, 0, len(snapshot.SubtreeIDs))
	for _, nodeID := range snapshot.SubtreeIDs {
		auditNodeID, err := audithistory.PositiveAuditNodeID(nodeID)
		if err != nil {
			return nil, err
		}
		priorPath := snapshot.PriorPaths[nodeID]
		if len(priorPath) == 0 || priorPath[0] != '/' {
			return nil, errors.New("audited trash lacks a canonical prior path")
		}
		trashPath := append([]byte("@trash/known"), []byte(priorPath)...)
		effects = append(effects, audit.Record{Kind: "path_effect", Fields: []audit.Field{
			{Name: audithistory.AuditScopeIDField, Value: scopeID},
			{Name: "member_node_id", Value: audit.Unsigned(auditNodeID)},
			{Name: "old", Value: audit.Nested(audit.Record{Kind: audithistory.AuditPathStateKind, Fields: []audit.Field{
				{Name: audithistory.AuditPathField, Value: audit.Bytes([]byte(priorPath))}, {Name: audithistory.AuditStateField, Value: live},
			}})},
			{Name: "new", Value: audit.Nested(audit.Record{Kind: audithistory.AuditPathStateKind, Fields: []audit.Field{
				{Name: audithistory.AuditPathField, Value: audit.Bytes(trashPath)}, {Name: audithistory.AuditStateField, Value: trash},
			}})},
		}})
	}
	return effects, nil
}
