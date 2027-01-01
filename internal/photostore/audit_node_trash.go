package photostore

import (
	"context"
	"database/sql"

	"go.kenn.io/docbank/internal/audit"
	"go.kenn.io/docbank/internal/auditstore"
	"go.kenn.io/docbank/internal/corestore"
)

// TrashAuditedTx is TrashNodeTx for an audited vault. The imported text of each
// recording is trashed as its own audited operation.
func (s *Photos) TrashAuditedTx(
	ctx context.Context, tx *sql.Tx, node corestore.Node, ifRev int64, wholePhoto bool,
) (corestore.Node, string, error) {
	trashed, path, err := s.trashSubtreeAuditedTx(ctx, tx, node, ifRev, wholePhoto)
	if err != nil {
		return corestore.Node{}, "", err
	}
	if err := s.trashRecordingTextTx(ctx, tx, `recording.trashed_at=$1`, *trashed.TrashedAt); err != nil {
		return corestore.Node{}, "", err
	}
	return trashed, path, nil
}

func (s *Photos) trashSubtreeAuditedTx(
	ctx context.Context, tx *sql.Tx, node corestore.Node, ifRev int64, wholePhoto bool,
) (corestore.Node, string, error) {
	snapshot, err := s.PrepareAuditedTrash(ctx, tx, node, ifRev)
	if err != nil {
		return corestore.Node{}, "", err
	}
	if err := s.TrashSubtreeTx(ctx, tx, node, snapshot.RecordedAt, wholePhoto); err != nil {
		return corestore.Node{}, "", err
	}
	resultingNodes := make(map[int64]corestore.Node, len(snapshot.PriorNodes))
	resultingTopology := make(map[int64]audit.Record, len(snapshot.PriorNodes))
	for nodeID := range snapshot.PriorNodes {
		resulting, err := corestore.NodeByIDTx(ctx, tx, nodeID)
		if err != nil {
			return corestore.Node{}, "", err
		}
		topology, err := auditstore.AuditTopologyForNodeTx(ctx, tx, nodeID)
		if err != nil {
			return corestore.Node{}, "", err
		}
		resultingNodes[nodeID], resultingTopology[nodeID] = resulting, topology
	}
	resultingSubtree := make(map[int64]corestore.Node, len(snapshot.SubtreeIDs))
	for _, nodeID := range snapshot.SubtreeIDs {
		resultingSubtree[nodeID] = resultingNodes[nodeID]
	}
	values, err := auditstore.MakeAuditedMutationValues(
		s.Vault, snapshot.Authority.LineageID, snapshot.OperationID, snapshot.RecordedAt,
	)
	if err != nil {
		return corestore.Node{}, "", err
	}
	topology, err := auditstore.MakeAuditedTrashTopologyDelta(
		values.OperationID, snapshot.PriorNodes, resultingTopology,
	)
	if err != nil {
		return corestore.Node{}, "", err
	}
	effects, err := auditstore.MakeAuditedTrashPathEffects(snapshot)
	if err != nil {
		return corestore.Node{}, "", err
	}
	if err := auditstore.PersistAuditedTopologyMutation(
		ctx, tx, values, snapshot.Authority, snapshot.Scope, snapshot.NodeSequence,
		topology, effects, snapshot.PriorNodes, resultingNodes,
		snapshot.PriorSubtree, resultingSubtree,
	); err != nil {
		return corestore.Node{}, "", err
	}
	return resultingSubtree[node.ID], snapshot.PriorPaths[node.ID], nil
}
