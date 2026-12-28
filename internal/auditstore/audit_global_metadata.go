package auditstore

import (
	"context"
	"database/sql"
	"fmt"

	"go.kenn.io/docbank/internal/audit"
	"go.kenn.io/docbank/internal/corestore"
)

// PersistAuditedGlobalMetadataChanges records catalog authority without node events.
func (s *Audit) PersistAuditedGlobalMetadataChanges(
	ctx context.Context, tx *sql.Tx, changes []audit.Record,
) error {
	authority, nodeSequence, err := s.loadAuditAuthorityTx(ctx, tx)
	if err != nil {
		return err
	}
	operationID, err := corestore.NewUUIDv4()
	if err != nil {
		return fmt.Errorf("allocating audited global metadata operation: %w", err)
	}
	values, err := MakeAuditedMutationValues(
		s.Vault, authority.LineageID, operationID, corestore.NowRFC3339())
	if err != nil {
		return err
	}
	delta, digest, err := MakeAttachedMetadataDelta(values.OperationID, changes)
	if err != nil {
		return err
	}
	sequence, err := nextAuditInteger("operation sequence", authority.sequence)
	if err != nil {
		return err
	}
	allocation, err := makeAuditAllocationEntry(
		values, sequence, nodeSequence, authority.allocationHead, audit.Absent())
	if err != nil {
		return err
	}
	allocation, err = addAttachedMetadataToAllocation(
		allocation, uint64(len(changes)), digest.Value)
	if err != nil {
		return err
	}
	if err := InsertAuditRecord(ctx, tx, delta); err != nil {
		return err
	}
	return AdvanceAuditAuthority(ctx, tx, authority, sequence, allocation)
}
