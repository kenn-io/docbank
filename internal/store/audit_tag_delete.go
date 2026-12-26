package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"go.kenn.io/docbank/internal/audit"
	"go.kenn.io/docbank/internal/audithistory"
	"go.kenn.io/docbank/internal/vaultrecord"
)

func (s *Store) deleteAuditedTagTx(
	ctx context.Context, tx *sql.Tx, current vaultrecord.Tag,
) (vaultrecord.Tag, error) {
	assignmentNodeIDs, err := tagAssignmentNodeIDsTx(ctx, tx, current.ID)
	if err != nil {
		return vaultrecord.Tag{}, err
	}
	priorNodes, candidates, scopes, err := auditedTaggedNodesTx(ctx, tx, current.ID)
	if err != nil {
		return vaultrecord.Tag{}, err
	}
	authority, nodeSequence, err := s.loadAuditAuthorityTx(ctx, tx)
	if err != nil {
		return vaultrecord.Tag{}, err
	}
	operationID, err := newUUIDv4()
	if err != nil {
		return vaultrecord.Tag{}, fmt.Errorf("allocating audited tag-delete operation: %w", err)
	}
	recordedAt := catalogTimestamp()
	if err := s.touchAuditedTagDefinitionNodesTx(
		ctx, tx, current.ID, priorNodes, recordedAt,
	); err != nil {
		return vaultrecord.Tag{}, err
	}
	if err := s.deleteTagDefinitionTx(ctx, tx, current.ID); err != nil {
		return vaultrecord.Tag{}, err
	}
	resultingNodes := make([]Node, len(priorNodes))
	for index, prior := range priorNodes {
		resultingNodes[index], err = nodeByIDTx(ctx, tx, prior.ID)
		if err != nil {
			return vaultrecord.Tag{}, err
		}
	}
	if err := persistAuditedTagDelete(
		ctx, tx, s.vaultID, operationID, recordedAt, nodeSequence,
		authority, scopes, candidates, current, assignmentNodeIDs, priorNodes, resultingNodes,
	); err != nil {
		return vaultrecord.Tag{}, err
	}
	return current, nil
}

func tagAssignmentNodeIDsTx(
	ctx context.Context, tx *sql.Tx, tagID string,
) ([]int64, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT node_id FROM node_tags WHERE tag_id=$1 ORDER BY node_id`, tagID,
	)
	if err != nil {
		return nil, fmt.Errorf("listing assignments for tag %s: %w", tagID, err)
	}
	defer func() { _ = rows.Close() }()
	var nodeIDs []int64
	for rows.Next() {
		var nodeID int64
		if err := rows.Scan(&nodeID); err != nil {
			return nil, fmt.Errorf("scanning tag %s assignment: %w", tagID, err)
		}
		nodeIDs = append(nodeIDs, nodeID)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("listing assignments for tag %s: %w", tagID, err)
	}
	return nodeIDs, nil
}

func persistAuditedTagDelete(
	ctx context.Context, tx *sql.Tx, vaultID, operationID, recordedAt string,
	nodeSequence int64, authority auditAuthorityState, scopes []auditScopeState,
	candidates []auditedTagCandidate,
	deletedTag vaultrecord.Tag, assignmentNodeIDs []int64, priorNodes, resultingNodes []Node,
) error {
	if len(priorNodes) != len(resultingNodes) ||
		(len(candidates) != 0) != (len(scopes) != 0) {
		return errors.New("audited tag delete has inconsistent affected-node authority")
	}
	sequence, err := nextAuditInteger("operation sequence", authority.sequence)
	if err != nil {
		return err
	}
	values, err := makeAuditedMutationValues(vaultID, authority.lineageID, operationID, recordedAt)
	if err != nil {
		return err
	}
	definition, err := audithistory.TagDefinitionAuditRecord(deletedTag)
	if err != nil {
		return err
	}
	definitionChange, err := makeAttachedMetadataPresenceChange(definition, false)
	if err != nil {
		return err
	}
	changes := make([]audit.Record, 0, len(assignmentNodeIDs)+1)
	assignments := make(map[int64]audit.Record, len(assignmentNodeIDs))
	for _, nodeID := range assignmentNodeIDs {
		assignment, err := auditTagAssignmentRecord(deletedTag.ID, nodeID)
		if err != nil {
			return err
		}
		change, err := makeAttachedMetadataPresenceChange(assignment, false)
		if err != nil {
			return err
		}
		assignments[nodeID] = assignment
		changes = append(changes, change)
	}
	changes = append(changes, definitionChange)
	delta, deltaDigest, err := makeAttachedMetadataDelta(values.operationID, changes)
	if err != nil {
		return err
	}
	if err := insertAuditRecord(ctx, tx, delta); err != nil {
		return err
	}
	changeCount := uint64(1)
	for range assignmentNodeIDs {
		changeCount++
	}
	mutationHash := audit.Absent()
	if len(candidates) != 0 {
		priorByID := nodesByID(priorNodes)
		resultingByID := nodesByID(resultingNodes)
		events := make([]audit.Record, 0, len(candidates)*2)
		stateChanges := make([]audit.Record, len(priorNodes))
		ordinal := uint64(0)
		for _, candidate := range candidates {
			definitionEvent, err := makeAuditedTagDeleteEvent(
				values, candidate.scopeID, ordinal, priorByID[candidate.nodeID],
				resultingByID[candidate.nodeID], definition,
			)
			if err != nil {
				return err
			}
			events = append(events, definitionEvent)
			ordinal++
			unassignEvent, err := makeAuditedTagAssignmentEvent(
				values, candidate.scopeID, ordinal, priorByID[candidate.nodeID],
				resultingByID[candidate.nodeID],
				assignments[candidate.nodeID], false,
			)
			if err != nil {
				return err
			}
			events = append(events, unassignEvent)
			ordinal++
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
			mutation, audithistory.AuditAttachedMetadataChangeCountField, audit.Unsigned(changeCount),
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
		if err := insertAuditRecord(ctx, tx, mutation); err != nil {
			return err
		}
		if err := advanceAuditedMutationScopes(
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
	allocation, err = addAttachedMetadataToAllocation(
		allocation, changeCount, deltaDigest.Value,
	)
	if err != nil {
		return err
	}
	return advanceAuditAuthority(ctx, tx, authority, sequence, allocation)
}

func makeAuditedTagDeleteEvent(
	values auditedMutationValues, scopeID string, ordinal uint64,
	priorNode, resultingNode Node, definition audit.Record,
) (audit.Record, error) {
	if priorNode.ID != resultingNode.ID {
		return audit.Record{}, errors.New("audited tag delete changes node identity")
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
		return audit.Record{}, errors.New("audited tag delete has an invalid revision transition")
	}
	scopeValue, err := audit.UUID(scopeID)
	if err != nil {
		return audit.Record{}, err
	}
	identity, err := audithistory.AttachedAuditIdentity(definition)
	if err != nil {
		return audit.Record{}, err
	}
	eventIdentity, err := audithistory.HashAuditRecord(audit.Record{Kind: auditEventIdentityKind, Fields: []audit.Field{
		{Name: audithistory.AuditOperationIDField, Value: values.operationID},
		{Name: audithistory.AuditEventOrdinalField, Value: audit.Unsigned(ordinal)},
	}})
	if err != nil {
		return audit.Record{}, err
	}
	kind, err := audit.Text("tag_delete")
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
		{Name: audithistory.AuditOperationIDField, Value: values.operationID},
		{Name: vaultrecord.MetadataNodeIDField, Value: audit.Unsigned(nodeID)},
		{Name: "event_kind", Value: kind},
		{Name: audithistory.AuditScopeIDField, Value: scopeValue},
		{Name: audithistory.AuditTargetNodeIDField, Value: audit.Absent()},
		{Name: "attachment_kind", Value: attachmentKind},
		{Name: "attachment_identity", Value: audit.Nested(identity)},
		{Name: audithistory.AuditSourceVersionIDField, Value: audit.Absent()},
		{Name: audithistory.AuditEventOrdinalField, Value: audit.Unsigned(ordinal)},
		{Name: audithistory.AuditRecordedAtField, Value: values.recordedAt},
		{Name: "prior_node_revision", Value: audit.Unsigned(priorRevision)},
		{Name: "resulting_node_revision", Value: audit.Unsigned(resultingRevision)},
		{Name: "prior_current_version_id", Value: priorVersion},
		{Name: "resulting_current_version_id", Value: resultingVersion},
		{Name: audithistory.AuditOriginField, Value: values.origin},
		{Name: auditAgentLabelField, Value: audit.Absent()},
		{Name: audithistory.AuditPreField, Value: audit.Nested(definition)},
		{Name: audithistory.AuditPostField, Value: audit.Absent()},
		{Name: audithistory.AuditTopologyDeltaField, Value: audit.Absent()},
		{Name: audithistory.AuditBaselineDigestField, Value: audit.Absent()},
	}}, nil
}
