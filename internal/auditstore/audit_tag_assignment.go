package auditstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"go.kenn.io/docbank/internal/audit"
	"go.kenn.io/docbank/internal/audithistory"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/vaultrecord"
)

func (s *Audit) ChangeAuditedTagAssignmentTx(
	ctx context.Context, tx *sql.Tx, tagID string, prior corestore.Node, ifRev int64, assign bool,
) (corestore.TagAssignmentChange, error) {
	operationID, err := corestore.NewUUIDv4()
	if err != nil {
		return corestore.TagAssignmentChange{}, fmt.Errorf("allocating audited tag operation: %w", err)
	}
	recordedAt := corestore.CatalogTimestamp()
	result, err := s.ChangeTagAssignmentTx(
		ctx, tx, tagID, prior, ifRev, assign, recordedAt,
	)
	if err != nil || !result.Changed {
		return result, err
	}
	authority, scopes, nodeSequence, err := s.LoadAuditedNodeAuthority(ctx, tx, prior.ID)
	if err != nil {
		return corestore.TagAssignmentChange{}, err
	}
	if err := persistAuditedTagAssignment(
		ctx, tx, s.Vault, operationID, recordedAt, nodeSequence,
		authority, scopes, prior, result.Node, tagID, assign,
	); err != nil {
		return corestore.TagAssignmentChange{}, err
	}
	return result, nil
}

func persistAuditedTagAssignment(
	ctx context.Context, tx *sql.Tx, vaultID, operationID, recordedAt string,
	nodeSequence int64, authority AuditAuthorityState, scopes []AuditScopeState,
	priorNode, resultingNode corestore.Node, tagID string, assign bool,
) error {
	assignment, err := AuditTagAssignmentRecord(tagID, priorNode.ID)
	if err != nil {
		return err
	}
	pre, post := audit.Record{}, assignment
	kind := "tag_assign"
	if !assign {
		pre, post = post, pre
		kind = "tag_unassign"
	}
	return persistAuditedAttachmentChange(ctx, tx, vaultID, operationID, recordedAt, nodeSequence, authority, scopes, priorNode, resultingNode, pre, post, kind)
}

func persistAuditedAttachmentChange(ctx context.Context, tx *sql.Tx, vaultID, operationID, recordedAt string, nodeSequence int64, authority AuditAuthorityState, scopes []AuditScopeState, priorNode, resultingNode corestore.Node, pre, post audit.Record, kind string) error {
	sequence, err := nextAuditInteger("operation sequence", authority.sequence)
	if err != nil {
		return err
	}
	values, err := MakeAuditedMutationValues(
		vaultID, authority.LineageID, operationID, recordedAt,
	)
	if err != nil {
		return err
	}
	change, err := MakeAttachedMetadataChange(pre, post)
	if err != nil {
		return err
	}
	delta, deltaDigest, err := MakeAttachedMetadataDelta(
		values.OperationID, []audit.Record{change},
	)
	if err != nil {
		return err
	}
	events := make([]audit.Record, len(scopes))
	for index, scope := range scopes {
		events[index], err = makeAuditedAttachmentEvent(
			values, scope.scopeID, uint64(index), priorNode, resultingNode,
			pre, post, kind,
		)
		if err != nil {
			return err
		}
	}
	stateChange, err := makeAuditMemberStateChange(priorNode, resultingNode)
	if err != nil {
		return err
	}
	mutation, err := makeAuditedMemberStateMutation(
		values, sequence, events, stateChange,
	)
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
	if err := InsertAuditRecord(ctx, tx, delta); err != nil {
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
	allocation, err := makeAuditAllocationEntry(
		values, sequence, nodeSequence, authority.allocationHead, mutationDigest.Value,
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

func AuditTagAssignmentRecord(tagID string, nodeID int64) (audit.Record, error) {
	tagValue, err := audit.UUID(tagID)
	if err != nil {
		return audit.Record{}, err
	}
	auditNodeID, err := audithistory.PositiveAuditNodeID(nodeID)
	if err != nil {
		return audit.Record{}, err
	}
	return audit.Record{Kind: audithistory.AuditTagAssignmentKind, Fields: []audit.Field{
		{Name: "tag_id", Value: tagValue},
		{Name: vaultrecord.MetadataNodeIDField, Value: audit.Unsigned(auditNodeID)},
	}}, nil
}

func makeAuditedTagAssignmentEvent(
	values AuditedMutationValues, scopeID string, ordinal uint64,
	priorNode, resultingNode corestore.Node, assignment audit.Record, assign bool,
) (audit.Record, error) {
	pre, post := audit.Record{}, assignment
	kind := "tag_assign"
	if !assign {
		pre, post = post, pre
		kind = "tag_unassign"
	}
	return makeAuditedAttachmentEvent(values, scopeID, ordinal, priorNode, resultingNode, pre, post, kind)
}

func makeAuditedAttachmentEvent(values AuditedMutationValues, scopeID string, ordinal uint64, priorNode, resultingNode corestore.Node, preRecord, postRecord audit.Record, eventKind string) (audit.Record, error) {
	assignment := postRecord
	if assignment.Kind == "" {
		assignment = preRecord
	}
	if priorNode.ID != resultingNode.ID {
		return audit.Record{}, errors.New("audited tag assignment changes node identity")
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
		return audit.Record{}, errors.New("audited tag assignment has an invalid revision transition")
	}
	scopeValue, err := audit.UUID(scopeID)
	if err != nil {
		return audit.Record{}, err
	}
	identity, err := audithistory.AttachedAuditIdentity(assignment)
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
	pre, post := audit.Absent(), audit.Absent()
	if preRecord.Kind != "" {
		pre = audit.Nested(preRecord)
	}
	if postRecord.Kind != "" {
		post = audit.Nested(postRecord)
	}
	eventKindValue, err := audit.Text(eventKind)
	if err != nil {
		return audit.Record{}, err
	}
	attachmentKind, err := audit.Text(assignment.Kind)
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
		{Name: "event_kind", Value: eventKindValue},
		{Name: audithistory.AuditScopeIDField, Value: scopeValue},
		{Name: "target_node_id", Value: audit.Absent()},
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
		{Name: audithistory.AuditPreField, Value: pre},
		{Name: audithistory.AuditPostField, Value: post},
		{Name: audithistory.AuditTopologyDeltaField, Value: audit.Absent()},
		{Name: "baseline_digest", Value: audit.Absent()},
	}}, nil
}
