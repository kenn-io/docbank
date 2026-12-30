package auditstore

import (
	"context"
	"database/sql"
	"fmt"

	"go.kenn.io/docbank/internal/audit"
	"go.kenn.io/docbank/internal/audithistory"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/vaultrecord"
)

func MakeAuditedTopologyRecordDelta(
	operationID audit.Value, prior, resulting map[int64]audit.Record,
) (audit.Record, error) {
	if len(prior) != len(resulting) {
		return audit.Record{}, fmt.Errorf(
			"audited topology transition has %d prior nodes and %d resulting nodes",
			len(prior), len(resulting),
		)
	}
	changes := make([]audit.Record, 0, len(prior))
	for nodeID, pre := range prior {
		auditNodeID, err := audithistory.PositiveAuditNodeID(nodeID)
		if err != nil {
			return audit.Record{}, err
		}
		post, ok := resulting[nodeID]
		if !ok {
			return audit.Record{}, fmt.Errorf(
				"audited topology transition lacks resulting node %d", nodeID,
			)
		}
		changes = append(changes, audit.Record{Kind: "topology_change", Fields: []audit.Field{
			{Name: vaultrecord.MetadataNodeIDField, Value: audit.Unsigned(auditNodeID)},
			{Name: "pre", Value: audit.Nested(pre)},
			{Name: "post", Value: audit.Nested(post)},
		}})
	}
	if err := audithistory.SortAuditTopologyRecords(changes); err != nil {
		return audit.Record{}, err
	}
	return makeAuditedTopologyDelta(operationID, changes), nil
}

// PersistAuditedTopologyMutation commits the record envelope shared by
// topology changes that affect one existing audit scope. Callers remain
// responsible for deriving the operation-specific topology and path effects.
func PersistAuditedTopologyMutation(
	ctx context.Context,
	tx *sql.Tx,
	values AuditedMutationValues,
	authority AuditAuthorityState,
	scope AuditScopeState,
	nodeSequence int64,
	topology audit.Record,
	effects []audit.Record,
	priorNodes, resultingNodes, priorEventNodes, resultingEventNodes map[int64]corestore.Node,
) error {
	topologyDigest, err := audithistory.HashAuditRecord(topology)
	if err != nil {
		return err
	}
	effectList := audit.Record{Kind: "path_effect_list", Fields: []audit.Field{
		{Name: audithistory.AuditOperationIDField, Value: values.OperationID},
		{Name: audithistory.AuditTopologyDeltaField, Value: topologyDigest.Value},
		{Name: "effects", Value: audit.List(AuditNestedValues(effects)...)},
	}}
	effectDigest, err := audithistory.HashAuditRecord(effectList)
	if err != nil {
		return err
	}
	stateChanges, err := makeAuditedTopologyStateChanges(priorNodes, resultingNodes)
	if err != nil {
		return err
	}
	events, err := makeAuditedPathEvents(
		values, scope.scopeID, priorEventNodes, resultingEventNodes, effects, topologyDigest,
	)
	if err != nil {
		return err
	}
	mutation, err := makeAuditedTopologyMutation(
		values, authority.sequence+1, events, stateChanges,
		topologyDigest, uint64(len(effects)), effectDigest,
	)
	if err != nil {
		return err
	}
	mutationDigest, err := audithistory.HashAuditRecord(mutation)
	if err != nil {
		return err
	}
	for _, record := range []audit.Record{topology, effectList} {
		if err := InsertAuditRecord(ctx, tx, record); err != nil {
			return err
		}
	}
	if err := InsertAuditRecord(ctx, tx, mutation); err != nil {
		return err
	}
	entryCount, err := nextAuditInteger("scope entry count", scope.entryCount)
	if err != nil {
		return err
	}
	entry, err := makeAuditScopeChainEntry(
		values, scope.scopeID, entryCount, scope.chainHead, mutationDigest.Value,
	)
	if err != nil {
		return err
	}
	scopeHead, err := audithistory.HashAuditRecord(entry)
	if err != nil {
		return err
	}
	if err := InsertAuditRecord(ctx, tx, entry); err != nil {
		return err
	}
	if err := updateAuditScopeHead(ctx, tx, scope.scopeID, entryCount, scopeHead.Text); err != nil {
		return err
	}
	allocation, err := makeAuditedTopologyAllocationEntry(
		values, authority.sequence+1, nodeSequence,
		authority.allocationHead, mutationDigest.Value, topologyDigest.Value,
	)
	if err != nil {
		return err
	}
	allocationHead, err := audithistory.HashAuditRecord(allocation)
	if err != nil {
		return err
	}
	if err := InsertAuditRecord(ctx, tx, allocation); err != nil {
		return err
	}
	allocationCount, err := nextAuditInteger(
		"allocation entry count", authority.allocationCount,
	)
	if err != nil {
		return err
	}
	return updateAuditAuthorityHead(ctx, tx, authority.sequence+1, allocationCount, allocationHead.Text)
}
