package audithistory

import (
	"context"
	"errors"
	"fmt"

	"go.kenn.io/docbank/internal/audit"
	"go.kenn.io/docbank/internal/vaultrecord"
)

const auditDerivativePurgeSuppressionKind = "derivative_purge_suppression"

type DerivativePurgeSuppression struct {
	SourceSHA256, ProfileFingerprint, BuildID, PurgedAt string
	Active                                              bool
	SupersededAt, SupersedingBuildID                    string
}

func DerivativeSuppressionAuditRecord(
	record DerivativePurgeSuppression,
) (audit.Record, error) {
	digests := make([]audit.Value, 3)
	for index, value := range []string{record.SourceSHA256, record.ProfileFingerprint, record.BuildID} {
		digest, err := audit.DigestHex(value)
		if err != nil {
			return audit.Record{}, err
		}
		digests[index] = digest
	}
	purgedAt, err := audit.Timestamp(record.PurgedAt)
	if err != nil {
		return audit.Record{}, err
	}
	supersededAt, supersedingBuildID := audit.Absent(), audit.Absent()
	if record.SupersededAt != "" {
		supersededAt, err = audit.Timestamp(record.SupersededAt)
		if err != nil {
			return audit.Record{}, err
		}
	}
	if record.SupersedingBuildID != "" {
		supersedingBuildID, err = audit.DigestHex(record.SupersedingBuildID)
		if err != nil {
			return audit.Record{}, err
		}
	}
	return audit.Record{Kind: auditDerivativePurgeSuppressionKind, Fields: []audit.Field{
		{Name: vaultrecord.ColumnSourceSHA256, Value: digests[0]},
		{Name: "profile_fingerprint", Value: digests[1]},
		{Name: "build_id", Value: digests[2]},
		{Name: "purged_at", Value: purgedAt},
		{Name: "active", Value: audit.Bool(record.Active)},
		{Name: "superseded_at", Value: supersededAt},
		{Name: "superseding_build_id", Value: supersedingBuildID},
	}}, nil
}

func appendAuditDerivativePurgeSuppressions(
	ctx context.Context, tx metadataQuerier, records *[]audit.Record,
) error {
	rows, err := tx.QueryContext(ctx, `
		SELECT source_sha256,profile_fingerprint,build_id,purged_at,active,
		       COALESCE(superseded_at,''),COALESCE(superseding_build_id,'')
		FROM derivative_purge_suppressions
		ORDER BY source_sha256,profile_fingerprint,build_id`)
	if err != nil {
		return fmt.Errorf("reading audit derivative purge suppressions: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var suppression DerivativePurgeSuppression
		if err := rows.Scan(&suppression.SourceSHA256, &suppression.ProfileFingerprint,
			&suppression.BuildID, &suppression.PurgedAt, &suppression.Active,
			&suppression.SupersededAt, &suppression.SupersedingBuildID); err != nil {
			return fmt.Errorf("scanning audit derivative purge suppression: %w", err)
		}
		record, err := DerivativeSuppressionAuditRecord(suppression)
		if err != nil {
			return err
		}
		*records = append(*records, record)
	}
	return vaultrecord.RowsError("audit derivative purge suppressions", rows.Err())
}

func (replay *AuditedHistoryReplay) applyUnscopedDerivativeSuppressionChanges(
	operationID, digest string, allocation StoredAuditRecord, nextCount int64,
	deltaRecords map[string]StoredAuditRecord, usedDeltas map[string]bool,
) (bool, error) {
	delta, ok := deltaRecords[digest]
	if !ok || usedDeltas[digest] {
		return false, nil
	}
	changes, err := AuditRecordListField(delta.Record, "changes")
	if err != nil || len(changes) == 0 {
		return false, err
	}
	kind, err := AuditTextField(changes[0], "record_kind")
	if err != nil || kind != auditDerivativePurgeSuppressionKind {
		return false, err
	}
	if err := requireAuditUUID(delta.Record, AuditOperationIDField, operationID); err != nil {
		return true, err
	}
	if err := requireAuditUnsigned(allocation.Record,
		AuditAttachedMetadataChangeCountField, uint64(len(changes))); err != nil {
		return true, err
	}
	for _, change := range changes {
		if err := RequireAuditText(change, "record_kind", auditDerivativePurgeSuppressionKind); err != nil {
			return true, err
		}
		pre, hasPre, err := optionalNestedAuditRecord(change, AuditPreField)
		if err != nil {
			return true, err
		}
		post, hasPost, err := optionalNestedAuditRecord(change, AuditPostField)
		if err != nil || !hasPost {
			return true, errors.New("derivative purge suppression change lacks post-state")
		}
		if err := validateReplayedDerivativeSuppression(post); err != nil {
			return true, err
		}
		identity, err := AttachedAuditIdentity(post)
		if err != nil {
			return true, err
		}
		storedIdentity, err := AuditNestedField(change, "stable_identity")
		if err != nil || !AuditRecordEqual(storedIdentity, identity) {
			return true, errors.New("derivative purge suppression identity does not match its record")
		}
		key, err := AttachedAuditKey(post)
		if err != nil {
			return true, err
		}
		current, exists := replay.Attachments[key]
		if hasPre {
			if err := validateReplayedDerivativeSuppression(pre); err != nil {
				return true, err
			}
			if !exists || !AuditRecordEqual(current, pre) {
				return true, errors.New("derivative purge suppression pre-state does not match replay")
			}
		} else if exists {
			return true, errors.New("derivative purge suppression addition reuses authority")
		}
		if hasPre && AuditRecordEqual(pre, post) {
			return true, errors.New("derivative purge suppression transition changes no authority")
		}
		replay.Attachments[key] = post
	}
	usedDeltas[digest] = true
	replay.AllocationCount, replay.AllocationHead = nextCount, allocation.Digest
	return true, nil
}

func validateReplayedDerivativeSuppression(record audit.Record) error {
	if record.Kind != auditDerivativePurgeSuppressionKind {
		return errors.New("invalid derivative purge suppression kind")
	}
	for _, name := range []string{vaultrecord.ColumnSourceSHA256, "profile_fingerprint", "build_id"} {
		if _, err := AuditDigestField(record, name); err != nil {
			return err
		}
	}
	if _, err := AuditTimestampField(record, "purged_at"); err != nil {
		return err
	}
	active, err := auditBoolField(record, "active")
	if err != nil {
		return err
	}
	supersededAt, err := AuditOptionalTimestampField(record, "superseded_at")
	if err != nil {
		return err
	}
	superseding, err := AuditOptionalDigestField(record, "superseding_build_id")
	if err != nil {
		return err
	}
	if active == (supersededAt != nil || superseding != nil) ||
		(supersededAt == nil) != (superseding == nil) {
		return errors.New("derivative purge suppression active state is inconsistent")
	}
	return nil
}
