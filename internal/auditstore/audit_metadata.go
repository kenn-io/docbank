package auditstore

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"go.kenn.io/docbank/internal/audithistory"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/vaultrecord"
	"math"
)

const (
	auditAgentLabelField = "agent_label"

	AuditEventIdentityKind = "event_identity"
)

func ExportAuditMetadata(ctx context.Context, tx corestore.MetadataQuerier, write corestore.MetadataWrite) error {
	var authority MetadataAuditAuthority
	err := tx.QueryRowContext(ctx, `SELECT lineage_id,operation_sequence_high_water,
		allocation_genesis_digest,allocation_entry_count,allocation_head
		FROM audit_authority WHERE singleton=1`).Scan(
		&authority.LineageID, &authority.OperationSequenceHighWater,
		&authority.AllocationGenesisDigest, &authority.AllocationEntryCount,
		&authority.AllocationHead)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("exporting audit authority: %w", err)
	}
	authority.Type = MetadataAuditAuthorityType
	if err := write(authority); err != nil {
		return err
	}
	if err := auditScopeMetadata.Export(ctx, tx, write); err != nil {
		return err
	}
	if err := auditMembershipMetadata.Export(ctx, tx, write); err != nil {
		return err
	}
	return ExportAuditRecords(ctx, tx, write)
}

var (
	auditScopeMetadata = corestore.NewMetadataTable(corestore.MetadataTable[MetadataAuditScope]{
		Record: MetadataAuditScope{Type: MetadataAuditScopeType}, Table: "audit_scopes",
		Suffix: "ORDER BY scope_id", Validate: validateAuditScopeRecord})
	auditMembershipMetadata = corestore.NewMetadataTable(corestore.MetadataTable[MetadataAuditMembership]{
		Record: MetadataAuditMembership{Type: MetadataAuditMembershipType}, Table: "audit_memberships",
		Suffix: "ORDER BY scope_id,node_id", Validate: validateAuditMembershipRecord})
)

// AuditMetadataTables registers the audit records. exportAuditMetadata keeps the
// export order because the authority row gates the whole group.
var AuditMetadataTables = []corestore.MetadataRecordCodec{
	corestore.NewMetadataTable(corestore.MetadataTable[MetadataAuditAuthority]{
		Record: MetadataAuditAuthority{Type: MetadataAuditAuthorityType, Singleton: 1},
		Table:  "audit_authority", Validate: validateAuditAuthorityRecord}),
	auditScopeMetadata, auditMembershipMetadata,
	corestore.NewMetadataTable(corestore.MetadataTable[audithistory.MetadataAuditRecord]{Record: audithistory.MetadataAuditRecord{Type: vaultrecord.MetadataAuditRecordType},
		Table: "audit_records", Insert: ImportAuditRecord}),
}

func ExportAuditRecords(ctx context.Context, tx corestore.MetadataQuerier, write corestore.MetadataWrite) error {
	rows, err := tx.QueryContext(ctx, `SELECT digest,record_json FROM audit_records
		ORDER BY CASE kind
		  WHEN 'topology_genesis' THEN 1
		  WHEN 'attached_metadata_genesis' THEN 2
		  WHEN 'allocation_genesis' THEN 3
		  WHEN 'enrollment_baseline' THEN 4
		  WHEN 'event' THEN 5
		  WHEN 'canonical_mutation' THEN 6
		  WHEN 'scope_chain_entry' THEN 7
		  WHEN 'allocation_entry' THEN 8
		  ELSE 99 END,
		CASE WHEN kind='event' THEN 0 ELSE COALESCE(operation_sequence,0) END,COALESCE(scope_id,''),
		COALESCE(entry_count,0),COALESCE(event_ordinal,0),digest`)
	if err != nil {
		return fmt.Errorf("exporting audit records: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		value := audithistory.MetadataAuditRecord{Type: vaultrecord.MetadataAuditRecordType}
		var recordJSON string
		if err := rows.Scan(&value.Digest, &recordJSON); err != nil {
			return fmt.Errorf("scanning audit record: %w", err)
		}
		value.Record = jsontext.Value(recordJSON)
		if err := write(value); err != nil {
			return err
		}
	}
	return vaultrecord.RowsError("audit records", rows.Err())
}

func ImportAuditRecord(ctx context.Context, tx *sql.Tx, value audithistory.MetadataAuditRecord, postgres bool) error {
	record, index, canonical, err := audithistory.ValidateAuditRecord(value)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO audit_records(
		digest,kind,operation_id,operation_sequence,scope_id,entry_count,
		event_id,event_ordinal,node_id,record_json) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`,
		value.Digest, record.Kind, index.OperationID, index.OperationSequence,
		index.ScopeID, index.EntryCount, index.EventID, index.EventOrdinal,
		index.NodeID, string(canonical))
	if err != nil || record.Kind != "enrollment_baseline" {
		return err
	}
	scopeID, err := audithistory.AuditUUIDField(record, audithistory.AuditScopeIDField)
	if err != nil {
		return err
	}
	targetNodeID, err := audithistory.AuditUnsignedField(record, "target_node_id")
	if err != nil {
		return err
	}
	operationID, err := audithistory.AuditUUIDField(record, audithistory.AuditOperationIDField)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO audit_baselines(
		digest,scope_id,target_node_id,operation_id) VALUES($1,$2,$3,$4)`,
		value.Digest, scopeID, targetNodeID, operationID)
	return err
}

func validateAuditAuthorityRecord(value MetadataAuditAuthority) error {
	if value.Type != MetadataAuditAuthorityType || value.OperationSequenceHighWater == 0 ||
		value.OperationSequenceHighWater > math.MaxInt64 || value.AllocationEntryCount == 0 ||
		value.AllocationEntryCount > math.MaxInt64 {
		return errors.New("invalid audit authority record")
	}
	if err := corestore.ValidateUUIDv4(value.LineageID); err != nil {
		return fmt.Errorf("invalid audit lineage ID: %w", err)
	}
	if err := audithistory.ValidateAuditDigest("allocation genesis", value.AllocationGenesisDigest); err != nil {
		return err
	}
	return audithistory.ValidateAuditDigest("allocation head", value.AllocationHead)
}

func validateAuditScopeRecord(value MetadataAuditScope) error {
	if value.Type != MetadataAuditScopeType || value.TargetNodeID == 0 ||
		value.TargetNodeID > math.MaxInt64 || value.EntryCount == 0 || value.EntryCount > math.MaxInt64 {
		return errors.New("invalid audit scope record")
	}
	if err := corestore.ValidateUUIDv4(value.ScopeID); err != nil {
		return fmt.Errorf("invalid audit scope ID: %w", err)
	}
	if err := corestore.ValidateUUIDv4(value.EnableOperationID); err != nil {
		return fmt.Errorf("invalid audit enable operation ID: %w", err)
	}
	return audithistory.ValidateAuditDigest("scope chain head", value.ChainHead)
}

func validateAuditMembershipRecord(value MetadataAuditMembership) error {
	if value.Type != MetadataAuditMembershipType || value.NodeID == 0 || value.NodeID > math.MaxInt64 {
		return errors.New("invalid audit membership record")
	}
	if err := corestore.ValidateUUIDv4(value.ScopeID); err != nil {
		return fmt.Errorf("invalid audit membership scope ID: %w", err)
	}
	return audithistory.ValidateAuditDigest("membership baseline", value.BaselineDigest)
}

func StampImportedAuditEventSequencesTx(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `UPDATE audit_records SET operation_sequence=(
		SELECT m.operation_sequence FROM audit_records m
		WHERE m.kind='canonical_mutation' AND m.operation_id=audit_records.operation_id)
		WHERE kind='event'`)
	if err != nil {
		return fmt.Errorf("stamping imported audit event sequences: %w", err)
	}
	return nil
}
