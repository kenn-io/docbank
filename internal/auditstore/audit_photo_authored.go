package auditstore

import (
	"context"
	"database/sql"
	"go.kenn.io/docbank/internal/audithistory"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/vaultrecord"
)

func (s *Audit) PersistPhotoAuthoredAuditTx(ctx context.Context, tx *sql.Tx, prior corestore.Node, before, after vaultrecord.PhotoAuthoredSnapshot, now string) error {
	authority, scopes, sequence, err := s.LoadAuditedNodeAuthority(ctx, tx, prior.ID)
	if err != nil {
		return err
	}
	operationID, err := corestore.NewUUIDv4()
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
	return persistAuditedAttachmentChange(ctx, tx, s.Vault, operationID, now, sequence, authority, scopes, prior, result, pre, post, "photo_authored")
}
