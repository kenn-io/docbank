package auditstore

import (
	"context"
	"database/sql"

	"go.kenn.io/docbank/internal/audit"
	"go.kenn.io/docbank/internal/audithistory"
	"go.kenn.io/docbank/internal/corestore"
)

func (s *Audit) AuditPhotoBurstTx(ctx context.Context, tx *sql.Tx, prior audithistory.PhotoBurstSettings, representatives []PhotoRepresentativeChange) error {
	active, err := corestore.AuditAuthorityActiveTx(ctx, tx)
	if err != nil || !active {
		return err
	}
	current, err := audithistory.PhotoBurstSettingsTx(ctx, tx)
	if err != nil {
		return err
	}
	var changes []audit.Record
	appendChange := func(pre, post audit.Record) error {
		if pre.Kind == "" && post.Kind == "" || audithistory.AuditRecordEqual(pre, post) {
			return nil
		}
		change, err := MakeAttachedMetadataChange(pre, post)
		if err == nil {
			changes = append(changes, change)
		}
		return err
	}
	if err := appendChange(audithistory.PhotoBurstSettingsRecord(prior), audithistory.PhotoBurstSettingsRecord(current)); err != nil {
		return err
	}
	for _, representative := range representatives {
		pre, err := audithistory.PhotoRepresentativeRecord(representative.AssetID, representative.Before)
		if err != nil {
			return err
		}
		post, err := audithistory.PhotoRepresentativeRecord(representative.AssetID, representative.After)
		if err != nil {
			return err
		}
		if err := appendChange(pre, post); err != nil {
			return err
		}
	}
	if len(changes) == 0 {
		return nil
	}
	return s.PersistAuditedGlobalMetadataChanges(ctx, tx, changes)
}
