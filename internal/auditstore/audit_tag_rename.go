package auditstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"

	"go.kenn.io/docbank/internal/audit"
	"go.kenn.io/docbank/internal/audithistory"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/vaultrecord"
)

func (s *Audit) renameAuditedTagTx(
	ctx context.Context, tx *sql.Tx, current vaultrecord.Tag, name string,
) (vaultrecord.Tag, error) {
	priorNodes, candidates, scopes, err := auditedTaggedNodesTx(ctx, tx, current.ID)
	if err != nil {
		return vaultrecord.Tag{}, err
	}
	authority, nodeSequence, err := s.loadAuditAuthorityTx(ctx, tx)
	if err != nil {
		return vaultrecord.Tag{}, err
	}
	operationID, err := corestore.NewUUIDv4()
	if err != nil {
		return vaultrecord.Tag{}, fmt.Errorf("allocating audited tag-rename operation: %w", err)
	}
	recordedAt := corestore.CatalogTimestamp()
	renamed, err := s.RenameTagDefinitionTx(ctx, tx, current, name)
	if err != nil {
		return vaultrecord.Tag{}, err
	}
	if err := s.touchAuditedTagDefinitionNodesTx(ctx, tx, current.ID, priorNodes, recordedAt); err != nil {
		return vaultrecord.Tag{}, err
	}
	resultingNodes := make([]corestore.Node, len(priorNodes))
	for index, prior := range priorNodes {
		resultingNodes[index], err = corestore.NodeByIDTx(ctx, tx, prior.ID)
		if err != nil {
			return vaultrecord.Tag{}, err
		}
	}
	if err := persistAuditedTagRename(
		ctx, tx, s.Vault, operationID, recordedAt, nodeSequence,
		authority, scopes, candidates, current, renamed, priorNodes, resultingNodes,
	); err != nil {
		return vaultrecord.Tag{}, err
	}
	return renamed, nil
}

type auditedTagCandidate struct {
	nodeID  int64
	scopeID string
}

func (s *Audit) touchAuditedTagDefinitionNodesTx(
	ctx context.Context,
	tx *sql.Tx, tagID string, audited []corestore.Node, recordedAt string,
) error {
	// Revisions cover every assigned node. modified_at is changed only where the
	// scoped mutation commits the operation timestamp; the allocation-only form
	// deliberately has no timestamp from which replay could derive that field.
	ids, err := corestore.TagAssignmentNodeIDsTx(ctx, tx, tagID)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE nodes SET revision=revision+1
		WHERE id IN (SELECT node_id FROM node_tags WHERE tag_id=$1)`, tagID); err != nil {
		return fmt.Errorf("advancing nodes assigned tag %s: %w", tagID, err)
	}
	for _, node := range audited {
		if _, err := tx.ExecContext(ctx,
			`UPDATE nodes SET modified_at=$1 WHERE id=$2`, recordedAt, node.ID,
		); err != nil {
			return fmt.Errorf("recording audited tag rename on node %d: %w", node.ID, err)
		}
	}
	if err := corestore.RecordVaultChangesTx(ctx, tx, "tagged", ids...); err != nil {
		return err
	}
	return s.RefreshTagPhotoWorkTx(ctx, tx, `node_id IN (SELECT node_id FROM node_tags WHERE tag_id=$1)`, tagID)
}

func auditedTaggedNodesTx(
	ctx context.Context, tx *sql.Tx, tagID string,
) ([]corestore.Node, []auditedTagCandidate, []AuditScopeState, error) {
	rows, err := tx.QueryContext(ctx, `SELECT membership.node_id,scope.scope_id,
		scope.entry_count,scope.chain_head
		FROM node_tags assignment
		JOIN audit_memberships membership ON membership.node_id=assignment.node_id
		JOIN audit_scopes scope ON scope.scope_id=membership.scope_id
		WHERE assignment.tag_id=$1 ORDER BY membership.node_id,scope.scope_id`, tagID)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("listing audited nodes assigned tag %s: %w", tagID, err)
	}
	defer func() { _ = rows.Close() }()
	var (
		nodeIDs    []int64
		candidates []auditedTagCandidate
		scopeByID  = make(map[string]AuditScopeState)
	)
	for rows.Next() {
		var nodeID int64
		var current AuditScopeState
		if err := rows.Scan(
			&nodeID, &current.scopeID, &current.entryCount, &current.chainHead,
		); err != nil {
			_ = rows.Close()
			return nil, nil, nil, fmt.Errorf("scanning audited tag assignment: %w", err)
		}
		candidates = append(candidates, auditedTagCandidate{nodeID: nodeID, scopeID: current.scopeID})
		scopeByID[current.scopeID] = current
		if len(nodeIDs) == 0 || nodeIDs[len(nodeIDs)-1] != nodeID {
			nodeIDs = append(nodeIDs, nodeID)
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, nil, nil, fmt.Errorf("listing audited nodes assigned tag %s: %w", tagID, err)
	}
	if err := rows.Close(); err != nil {
		return nil, nil, nil, fmt.Errorf("closing audited tag assignment rows: %w", err)
	}
	// The query is node-first for canonical event ordering, so collect scope
	// authority independently and sort it before advancing the scope chains.
	scopes := make([]AuditScopeState, 0, len(scopeByID))
	for _, scope := range scopeByID {
		scopes = append(scopes, scope)
	}
	slices.SortFunc(scopes, func(left, right AuditScopeState) int {
		return strings.Compare(left.scopeID, right.scopeID)
	})
	nodes := make([]corestore.Node, len(nodeIDs))
	for index, nodeID := range nodeIDs {
		nodes[index], err = corestore.NodeByIDTx(ctx, tx, nodeID)
		if err != nil {
			return nil, nil, nil, err
		}
	}
	return nodes, candidates, scopes, nil
}

func persistAuditedTagRename(
	ctx context.Context, tx *sql.Tx, vaultID, operationID, recordedAt string,
	nodeSequence int64, authority AuditAuthorityState, scopes []AuditScopeState,
	candidates []auditedTagCandidate,
	priorTag, resultingTag vaultrecord.Tag, priorNodes, resultingNodes []corestore.Node,
) error {
	if len(priorNodes) != len(resultingNodes) ||
		(len(candidates) != 0) != (len(scopes) != 0) {
		return errors.New("audited tag rename has inconsistent affected-node authority")
	}
	sequence, err := nextAuditInteger("operation sequence", authority.sequence)
	if err != nil {
		return err
	}
	values, err := MakeAuditedMutationValues(vaultID, authority.LineageID, operationID, recordedAt)
	if err != nil {
		return err
	}
	priorDefinition, err := audithistory.TagDefinitionAuditRecord(priorTag)
	if err != nil {
		return err
	}
	resultingDefinition, err := audithistory.TagDefinitionAuditRecord(resultingTag)
	if err != nil {
		return err
	}
	change, err := MakeAttachedMetadataChange(priorDefinition, resultingDefinition)
	if err != nil {
		return err
	}
	delta, deltaDigest, err := MakeAttachedMetadataDelta(values.OperationID, []audit.Record{change})
	if err != nil {
		return err
	}
	if err := InsertAuditRecord(ctx, tx, delta); err != nil {
		return err
	}
	mutationHash := audit.Absent()
	if len(candidates) != 0 {
		priorByID := nodesByID(priorNodes)
		resultingByID := nodesByID(resultingNodes)
		events := make([]audit.Record, len(candidates))
		stateChanges := make([]audit.Record, len(priorNodes))
		for index, candidate := range candidates {
			events[index], err = makeAuditedTagRenameEvent(
				values, candidate.scopeID, uint64(index), priorByID[candidate.nodeID],
				resultingByID[candidate.nodeID],
				priorDefinition, resultingDefinition,
			)
			if err != nil {
				return err
			}
		}
		for index := range priorNodes {
			stateChanges[index], err = makeAuditMemberStateChange(
				priorNodes[index], resultingNodes[index],
			)
			if err != nil {
				return err
			}
		}
		mutation, err := makeAuditedMemberStatesMutation(values, sequence, events, stateChanges)
		if err != nil {
			return err
		}
		mutation, err = audithistory.ReplaceAuditRecordField(
			mutation, audithistory.AuditAttachedMetadataChangeCountField, audit.Unsigned(1),
		)
		if err != nil {
			return err
		}
		mutation, err = audithistory.ReplaceAuditRecordField(
			mutation, "attached_metadata_change_digest", deltaDigest.Value,
		)
		if err != nil {
			return err
		}
		mutationDigest, err := audithistory.HashAuditRecord(mutation)
		if err != nil {
			return err
		}
		if err := InsertAuditRecord(ctx, tx, mutation); err != nil {
			return err
		}
		if err := AdvanceAuditedMutationScopes(
			ctx, tx, values, scopes, mutationDigest.Value,
		); err != nil {
			return err
		}
		mutationHash = mutationDigest.Value
	}
	allocation, err := makeAuditAllocationEntry(
		values, sequence, nodeSequence, authority.allocationHead, mutationHash,
	)
	if err != nil {
		return err
	}
	allocation, err = addAttachedMetadataToAllocation(allocation, 1, deltaDigest.Value)
	if err != nil {
		return err
	}
	return AdvanceAuditAuthority(ctx, tx, authority, sequence, allocation)
}

func nodesByID(nodes []corestore.Node) map[int64]corestore.Node {
	result := make(map[int64]corestore.Node, len(nodes))
	for _, node := range nodes {
		result[node.ID] = node
	}
	return result
}

func makeAuditedTagRenameEvent(
	values AuditedMutationValues, scopeID string, ordinal uint64,
	priorNode, resultingNode corestore.Node, priorDefinition, resultingDefinition audit.Record,
) (audit.Record, error) {
	if priorNode.ID != resultingNode.ID {
		return audit.Record{}, errors.New("audited tag rename changes node identity")
	}
	nodeID, err := audithistory.PositiveAuditNodeID(priorNode.ID)
	if err != nil {
		return audit.Record{}, err
	}
	priorRevision, err := audithistory.PositiveAuditRevision(priorNode.Revision)
	if err != nil {
		return audit.Record{}, err
	}
	resultingRevision, err := audithistory.PositiveAuditRevision(resultingNode.Revision)
	if err != nil || resultingRevision != priorRevision+1 {
		return audit.Record{}, errors.New("audited tag rename has an invalid revision transition")
	}
	scopeValue, err := audit.UUID(scopeID)
	if err != nil {
		return audit.Record{}, err
	}
	identity, err := audithistory.AttachedAuditIdentity(priorDefinition)
	if err != nil {
		return audit.Record{}, err
	}
	eventIdentity, err := audithistory.HashAuditRecord(audit.Record{Kind: "event_identity", Fields: []audit.Field{
		{Name: audithistory.AuditOperationIDField, Value: values.OperationID},
		{Name: audithistory.AuditEventOrdinalField, Value: audit.Unsigned(ordinal)},
	}})
	if err != nil {
		return audit.Record{}, err
	}
	kind, err := audit.Text("tag_rename")
	if err != nil {
		return audit.Record{}, err
	}
	attachmentKind, err := audit.Text(audithistory.AuditTagDefinitionKind)
	if err != nil {
		return audit.Record{}, err
	}
	priorVersion, err := auditNodeCurrentVersion(priorNode)
	if err != nil {
		return audit.Record{}, err
	}
	resultingVersion, err := auditNodeCurrentVersion(resultingNode)
	if err != nil {
		return audit.Record{}, err
	}
	return audit.Record{Kind: "audit_event", Fields: []audit.Field{
		{Name: "event_id", Value: eventIdentity.Value},
		{Name: audithistory.AuditOperationIDField, Value: values.OperationID},
		{Name: vaultrecord.MetadataNodeIDField, Value: audit.Unsigned(nodeID)},
		{Name: "event_kind", Value: kind},
		{Name: audithistory.AuditScopeIDField, Value: scopeValue},
		{Name: audithistory.AuditTargetNodeIDField, Value: audit.Absent()},
		{Name: "attachment_kind", Value: attachmentKind},
		{Name: "attachment_identity", Value: audit.Nested(identity)},
		{Name: "source_version_id", Value: audit.Absent()},
		{Name: audithistory.AuditEventOrdinalField, Value: audit.Unsigned(ordinal)},
		{Name: audithistory.AuditRecordedAtField, Value: values.recordedAt},
		{Name: "prior_node_revision", Value: audit.Unsigned(priorRevision)},
		{Name: "resulting_node_revision", Value: audit.Unsigned(resultingRevision)},
		{Name: "prior_current_version_id", Value: priorVersion},
		{Name: "resulting_current_version_id", Value: resultingVersion},
		{Name: audithistory.AuditOriginField, Value: values.origin},
		{Name: auditAgentLabelField, Value: audit.Absent()},
		{Name: audithistory.AuditPreField, Value: audit.Nested(priorDefinition)},
		{Name: audithistory.AuditPostField, Value: audit.Nested(resultingDefinition)},
		{Name: audithistory.AuditTopologyDeltaField, Value: audit.Absent()},
		{Name: "baseline_digest", Value: audit.Absent()},
	}}, nil
}
