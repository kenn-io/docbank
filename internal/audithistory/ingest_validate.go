package audithistory

import (
	"errors"
	"fmt"

	"go.kenn.io/docbank/internal/audit"
	"go.kenn.io/docbank/internal/vaultrecord"
)

func (replay *AuditedHistoryReplay) validateNodeCreationAttachedMetadata(
	mutation audit.Record, operationID string, creation *replayedNodeCreation,
	deltaRecords map[string]StoredAuditRecord, usedDeltas map[string]bool,
) error {
	count, err := AuditUnsignedField(mutation, AuditAttachedMetadataChangeCountField)
	if err != nil {
		return err
	}
	if count == 0 {
		if err := requireAuditAbsentFields(
			mutation, "grouping_id", "attached_metadata_change_digest",
		); err != nil {
			return err
		}
		if len(creation.baselineAttachments) != 0 {
			return errors.New("direct node creation baseline cannot contain attached metadata")
		}
		return nil
	}
	if creation.version == nil || count > 3 {
		return errors.New("audited ingest has an invalid attached-metadata change count")
	}
	ingestID, err := AuditUUIDField(mutation, "grouping_id")
	if err != nil {
		return fmt.Errorf("reading audited ingest grouping ID: %w", err)
	}
	digest, err := AuditDigestField(mutation, "attached_metadata_change_digest")
	if err != nil {
		return err
	}
	delta, ok := deltaRecords[digest]
	if !ok || usedDeltas[digest] {
		return errors.New("audited ingest lacks one unique attached-metadata delta")
	}
	if err := requireAuditUUID(delta.Record, AuditOperationIDField, operationID); err != nil {
		return err
	}
	changes, err := AuditRecordListField(delta.Record, "changes")
	if err != nil {
		return err
	}
	if uint64(len(changes)) != count {
		return errors.New("audited ingest attachment count does not match its delta")
	}
	var ingestRecord, provenanceRecord, bindingRecord *audit.Record
	for index := range changes {
		post, err := ValidateAuditedIngestAddition(changes[index])
		if err != nil {
			return err
		}
		key, err := AttachedAuditKey(post)
		if err != nil {
			return err
		}
		if _, exists := replay.Attachments[key]; exists {
			return fmt.Errorf("audited ingest reuses attached metadata identity %s", post.Kind)
		}
		switch post.Kind {
		case vaultrecord.MetadataIngestType:
			if ingestRecord != nil {
				return errors.New("audited ingest adds more than one ingest record")
			}
			ingestRecord = &post
		case vaultrecord.MetadataProvenanceType:
			if provenanceRecord != nil {
				return errors.New("audited ingest adds more than one provenance record")
			}
			provenanceRecord = &post
		case vaultrecord.MetadataProvenanceVersionBindingType:
			if bindingRecord != nil {
				return errors.New("audited ingest adds more than one provenance version binding")
			}
			bindingRecord = &post
		default:
			return fmt.Errorf("audited ingest adds unsupported %s metadata", post.Kind)
		}
	}
	if provenanceRecord == nil {
		return errors.New("audited ingest lacks its provenance addition")
	}
	if err := validateAuditedIngestProvenance(*provenanceRecord, creation.childID, ingestID); err != nil {
		return err
	}
	if ingestRecord == nil {
		existing, err := replay.ingestAttachment(ingestID)
		if err != nil {
			return err
		}
		ingestRecord = &existing
	} else if err := requireAuditUUID(*ingestRecord, "ingest_id", ingestID); err != nil {
		return err
	}
	expectedBaseline := []audit.Record{*ingestRecord, *provenanceRecord}
	if bindingRecord != nil {
		provenanceIdentity, err := AuditDigestField(*provenanceRecord, "identity")
		if err != nil {
			return err
		}
		versionID, err := AuditUUIDField(*creation.version, "version_id")
		if err != nil {
			return err
		}
		observedAt, err := AuditTimestampField(*ingestRecord, "started_at")
		if err != nil {
			return err
		}
		if err := validateAuditedProvenanceVersionBinding(
			*bindingRecord, provenanceIdentity, versionID, observedAt,
		); err != nil {
			return err
		}
		expectedBaseline = append(expectedBaseline, *bindingRecord)
	}
	if err := SortAuditRecordsByCanonicalIdentity(expectedBaseline, AttachedAuditIdentity); err != nil {
		return err
	}
	if !equalAuditRecordLists(expectedBaseline, creation.baselineAttachments) {
		return errors.New("audited ingest baseline does not match its attached metadata")
	}
	creation.attachmentChanges = changes
	creation.attachmentDigest = digest
	creation.provenance = provenanceRecord
	creation.ingestID = ingestID
	usedDeltas[digest] = true
	return nil
}

func ValidateAuditedIngestAddition(change audit.Record) (audit.Record, error) {
	if err := requireAuditAbsent(change, "pre"); err != nil {
		return audit.Record{}, errors.New("audited ingest attachment change is not an addition")
	}
	post, err := AuditNestedField(change, "post")
	if err != nil {
		return audit.Record{}, err
	}
	kind, err := AuditTextField(change, "record_kind")
	if err != nil {
		return audit.Record{}, err
	}
	if kind != post.Kind {
		return audit.Record{}, errors.New("audited ingest attachment kind does not match its post record")
	}
	identity, err := AuditNestedField(change, "stable_identity")
	if err != nil {
		return audit.Record{}, err
	}
	wantIdentity, err := AttachedAuditIdentity(post)
	if err != nil {
		return audit.Record{}, err
	}
	if !AuditRecordEqual(identity, wantIdentity) {
		return audit.Record{}, errors.New("audited ingest attachment identity does not match its post record")
	}
	return post, nil
}

func validateAuditedIngestProvenance(record audit.Record, nodeID uint64, ingestID string) error {
	if err := requireAuditUnsigned(record, vaultrecord.MetadataNodeIDField, nodeID); err != nil {
		return err
	}
	if err := requireAuditUUID(record, "ingest_id", ingestID); err != nil {
		return err
	}
	return requireAuditAbsent(record, "supersedes")
}

func (replay *AuditedHistoryReplay) ingestAttachment(ingestID string) (audit.Record, error) {
	for _, record := range replay.Attachments {
		if record.Kind != vaultrecord.MetadataIngestType {
			continue
		}
		id, err := AuditUUIDField(record, "ingest_id")
		if err != nil {
			return audit.Record{}, err
		}
		if id == ingestID {
			return record, nil
		}
	}
	return audit.Record{}, fmt.Errorf("audited ingest references missing run %s", ingestID)
}
