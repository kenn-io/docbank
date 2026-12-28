package photostore

import (
	"context"
	"database/sql"

	"go.kenn.io/docbank/internal/audit"
	"go.kenn.io/docbank/internal/auditstore"
	"go.kenn.io/docbank/internal/corestore"
)

func (s *Photos) restoreAuditedTx(
	ctx context.Context, tx *sql.Tx, node corestore.Node, ifRev int64,
) (corestore.Node, error) {
	snapshot, err := s.PrepareAuditedRestore(ctx, tx, node, ifRev)
	if err != nil {
		return corestore.Node{}, err
	}
	restored, err := s.restoreNodeTx(ctx, tx, node, snapshot.Target, snapshot.RecordedAt)
	if err != nil {
		return corestore.Node{}, err
	}
	resultingNodes := make(map[int64]corestore.Node, len(snapshot.PriorNodes))
	resultingTopology := make(map[int64]audit.Record, len(snapshot.PriorNodes))
	for nodeID := range snapshot.PriorNodes {
		resulting, err := corestore.NodeByIDTx(ctx, tx, nodeID)
		if err != nil {
			return corestore.Node{}, err
		}
		topology, err := auditstore.AuditTopologyForNodeTx(ctx, tx, nodeID)
		if err != nil {
			return corestore.Node{}, err
		}
		resultingNodes[nodeID], resultingTopology[nodeID] = resulting, topology
	}
	resultingSubtree := make(map[int64]corestore.Node, len(snapshot.SubtreeIDs))
	resultingPaths := make(map[int64]string, len(snapshot.SubtreeIDs))
	for _, nodeID := range snapshot.SubtreeIDs {
		path, err := corestore.PathOf(ctx, tx, nodeID)
		if err != nil {
			return corestore.Node{}, err
		}
		resultingSubtree[nodeID], resultingPaths[nodeID] = resultingNodes[nodeID], path
	}
	values, err := auditstore.MakeAuditedMutationValues(
		s.Vault, snapshot.Authority.LineageID, snapshot.OperationID, snapshot.RecordedAt,
	)
	if err != nil {
		return corestore.Node{}, err
	}
	topology, err := auditstore.MakeAuditedTopologyRecordDelta(
		values.OperationID, snapshot.PriorTopology, resultingTopology,
	)
	if err != nil {
		return corestore.Node{}, err
	}
	effects, err := auditstore.MakeAuditedRestorePathEffects(snapshot, resultingPaths)
	if err != nil {
		return corestore.Node{}, err
	}
	if err := auditstore.PersistAuditedTopologyMutation(
		ctx, tx, values, snapshot.Authority, snapshot.Scope, snapshot.NodeSequence,
		topology, effects, snapshot.PriorNodes, resultingNodes,
		snapshot.PriorSubtree, resultingSubtree,
	); err != nil {
		return corestore.Node{}, err
	}
	return restored, nil
}
