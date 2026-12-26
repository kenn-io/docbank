package store

import (
	"context"
	"database/sql"

	"go.kenn.io/docbank/internal/audit"
	"go.kenn.io/docbank/internal/audithistory"
	"go.kenn.io/docbank/internal/vaultrecord"
)

func (s *Store) persistAuditedTagCreation(
	ctx context.Context, tx *sql.Tx, tag vaultrecord.Tag,
) error {
	definition, err := audithistory.TagDefinitionAuditRecord(tag)
	if err != nil {
		return err
	}
	change, err := makeAttachedMetadataPresenceChange(definition, true)
	if err != nil {
		return err
	}
	return s.persistAuditedGlobalMetadataChanges(ctx, tx, []audit.Record{change})
}
