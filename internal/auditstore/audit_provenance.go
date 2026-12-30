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

func PersistAuditedProvenanceAppend(
	ctx context.Context, tx *sql.Tx, vaultID, operationID, recordedAt string,
	nodeSequence int64, authority AuditAuthorityState, scopes []AuditScopeState,
	priorNode, resultingNode corestore.Node, ingest vaultrecord.MetadataIngest, provenance corestore.MetadataProvenance,
) error {
	eventKind := "provenance_add"
	if provenance.Supersedes != nil {
		eventKind = "provenance_supersede"
	}
	return persistAuditedProvenanceMutation(
		ctx, tx, vaultID, operationID, recordedAt, nodeSequence, authority, scopes,
		priorNode, resultingNode, ingest, provenance, nil, eventKind, true,
	)
}

func persistAuditedProvenanceMutation(
	ctx context.Context, tx *sql.Tx, vaultID, operationID, recordedAt string,
	nodeSequence int64, authority AuditAuthorityState, scopes []AuditScopeState,
	priorNode, resultingNode corestore.Node, ingest vaultrecord.MetadataIngest, provenance corestore.MetadataProvenance,
	binding *vaultrecord.ProvenanceVersionBinding, eventKind string, ingestAdded bool,
) error {
	sequence, err := nextAuditInteger("operation sequence", authority.sequence)
	if err != nil {
		return err
	}
	values, err := MakeAuditedMutationValues(vaultID, authority.LineageID, operationID, recordedAt)
	if err != nil {
		return err
	}
	provenanceRecord, err := audithistory.ProvenanceAuditRecord(
		provenance.Identity, provenance.NodeID, provenance.IngestID,
		provenance.OriginalPath, NullString(provenance.OriginalMTime), NullString(provenance.Supersedes),
	)
	if err != nil {
		return err
	}
	var priorProvenance *audit.Record
	if provenance.Supersedes != nil {
		prior, err := provenanceAuditRecordByIdentity(ctx, tx, *provenance.Supersedes)
		if err != nil {
			return err
		}
		priorProvenance = &prior
	}
	ingestRecord, err := audithistory.IngestAuditRecord(ingest)
	if err != nil {
		return err
	}
	provenanceChange, err := MakeAttachedMetadataAddition(provenanceRecord)
	if err != nil {
		return err
	}
	changes := make([]audit.Record, 0, 3)
	if ingestAdded {
		ingestChange, err := MakeAttachedMetadataAddition(ingestRecord)
		if err != nil {
			return err
		}
		changes = append(changes, ingestChange)
	}
	changes = append(changes, provenanceChange)
	if binding != nil {
		bindingRecord, err := audithistory.ProvenanceVersionBindingAuditRecord(*binding)
		if err != nil {
			return err
		}
		bindingChange, err := MakeAttachedMetadataAddition(bindingRecord)
		if err != nil {
			return err
		}
		changes = append(changes, bindingChange)
	}
	delta, deltaDigest, err := MakeAttachedMetadataDelta(values.OperationID, changes)
	if err != nil {
		return err
	}
	events := make([]audit.Record, len(scopes))
	for index, scope := range scopes {
		events[index], err = makeAuditedProvenanceEvent(
			values, scope.scopeID, uint64(index), priorNode, resultingNode,
			priorProvenance, provenanceRecord, eventKind,
		)
		if err != nil {
			return err
		}
	}
	stateChange, err := makeAuditMemberStateChange(priorNode, resultingNode)
	if err != nil {
		return err
	}
	mutation, err := makeAuditedMemberStateMutation(values, sequence, events, stateChange)
	if err != nil {
		return err
	}
	mutation, err = audithistory.ReplaceAuditRecordField(
		mutation, audithistory.AuditAttachedMetadataChangeCountField, audit.Unsigned(uint64(len(changes))),
	)
	if err != nil {
		return err
	}
	mutation, err = audithistory.ReplaceAuditRecordField(mutation, "attached_metadata_change_digest", deltaDigest.Value)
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
	if err := AdvanceAuditedMutationScopes(ctx, tx, values, scopes, mutationDigest.Value); err != nil {
		return err
	}
	allocation, err := makeAuditAllocationEntry(
		values, sequence, nodeSequence, authority.allocationHead, mutationDigest.Value,
	)
	if err != nil {
		return err
	}
	allocation, err = addAttachedMetadataToAllocation(allocation, uint64(len(changes)), deltaDigest.Value)
	if err != nil {
		return err
	}
	return AdvanceAuditAuthority(ctx, tx, authority, sequence, allocation)
}

func provenanceAuditRecordByIdentity(
	ctx context.Context, tx *sql.Tx, identity string,
) (audit.Record, error) {
	var nodeID int64
	var ingestID, originalPath string
	var originalMTime, supersedes sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT node_id,ingest_id,original_path,
		original_mtime,supersedes FROM provenance WHERE identity=$1`, identity).Scan(
		&nodeID, &ingestID, &originalPath, &originalMTime, &supersedes,
	); err != nil {
		return audit.Record{}, fmt.Errorf("reading superseded provenance %s: %w", identity, err)
	}
	return audithistory.ProvenanceAuditRecord(identity, nodeID, ingestID, originalPath, originalMTime, supersedes)
}

func makeAuditedProvenanceEvent(
	values AuditedMutationValues, scopeID string, ordinal uint64,
	priorNode, resultingNode corestore.Node, priorProvenance *audit.Record,
	provenance audit.Record, eventKind string,
) (audit.Record, error) {
	if priorNode.ID != resultingNode.ID {
		return audit.Record{}, errors.New("audited provenance changes node identity")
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
		return audit.Record{}, errors.New("audited provenance has an invalid revision transition")
	}
	scopeValue, err := audit.UUID(scopeID)
	if err != nil {
		return audit.Record{}, err
	}
	identity, err := audithistory.AttachedAuditIdentity(provenance)
	if err != nil {
		return audit.Record{}, err
	}
	eventID, err := audithistory.HashAuditRecord(audit.Record{Kind: AuditEventIdentityKind, Fields: []audit.Field{
		{Name: audithistory.AuditOperationIDField, Value: values.OperationID},
		{Name: audithistory.AuditEventOrdinalField, Value: audit.Unsigned(ordinal)},
	}})
	if err != nil {
		return audit.Record{}, err
	}
	eventKindValue, err := audit.Text(eventKind)
	if err != nil {
		return audit.Record{}, err
	}
	attachmentKind, err := audit.Text(vaultrecord.MetadataProvenanceType)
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
	pre := audit.Absent()
	if priorProvenance != nil {
		pre = audit.Nested(*priorProvenance)
	}
	return audit.Record{Kind: "audit_event", Fields: []audit.Field{
		{Name: "event_id", Value: eventID.Value},
		{Name: audithistory.AuditOperationIDField, Value: values.OperationID},
		{Name: vaultrecord.MetadataNodeIDField, Value: audit.Unsigned(nodeID)},
		{Name: "event_kind", Value: eventKindValue},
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
		{Name: audithistory.AuditPreField, Value: pre},
		{Name: audithistory.AuditPostField, Value: audit.Nested(provenance)},
		{Name: audithistory.AuditTopologyDeltaField, Value: audit.Absent()},
		{Name: audithistory.AuditBaselineDigestField, Value: audit.Absent()},
	}}, nil
}
