package store

import (
	"context"
	"database/sql"
	"go.kenn.io/docbank/internal/audithistory"
	"go.kenn.io/docbank/internal/vaultrecord"
)

func (s *Store) persistPhotoAuthoredAuditTx(ctx context.Context, tx *sql.Tx, prior Node, before, after vaultrecord.PhotoAuthoredSnapshot, now string) error {
	authority, scopes, sequence, err := s.loadAuditedNodeAuthority(ctx, tx, prior.ID)
	if err != nil {
		return err
	}
	operationID, err := newUUIDv4()
	if err != nil {
		return err
	}
	pre, err := audithistory.PhotoAuthoredAuditRecord(before)
	if err != nil {
		return err
	}
	post, err := audithistory.PhotoAuthoredAuditRecord(after)
	if err != nil {
		return err
	}
	result := prior
	result.Revision++
	result.ModifiedAt = now
	return persistAuditedAttachmentChange(ctx, tx, s.vaultID, operationID, now, sequence, authority, scopes, prior, result, pre, post, "photo_authored")
}
