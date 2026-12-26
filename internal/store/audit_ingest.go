package store

import (
	"bytes"
	"database/sql"
	"errors"
	"fmt"
	"slices"

	"go.kenn.io/docbank/internal/audit"
	"go.kenn.io/docbank/internal/audithistory"
	"go.kenn.io/docbank/internal/vaultrecord"
)

// auditedCreationMetadata is the attached authority introduced by an audited
// file creation. A filesystem ingest adds one provenance fact and may also
// publish the ingest run that fact references.
type auditedCreationMetadata struct {
	groupingID      audit.Value
	baselineRecords []audit.Record
	changes         []audit.Record
	delta           audit.Record
	deltaDigest     audithistory.AuditRecordHash
	provenance      audit.Record
}

func auditedCreationBaselineAttachments(metadata *auditedCreationMetadata) []audit.Record {
	if metadata == nil {
		return nil
	}
	return metadata.baselineRecords
}

func makeAuditedIngestCreationMetadata(
	ingest vaultrecord.MetadataIngest, provenance metadataProvenance, ingestAdded bool,
	binding vaultrecord.ProvenanceVersionBinding, operationID string,
) (auditedCreationMetadata, error) {
	ingestRecord, err := audithistory.IngestAuditRecord(ingest)
	if err != nil {
		return auditedCreationMetadata{}, err
	}
	provenanceRecord, err := audithistory.ProvenanceAuditRecord(
		provenance.Identity, provenance.NodeID, provenance.IngestID,
		provenance.OriginalPath,
		nullString(provenance.OriginalMTime), nullString(provenance.Supersedes),
	)
	if err != nil {
		return auditedCreationMetadata{}, err
	}
	bindingRecord, err := audithistory.ProvenanceVersionBindingAuditRecord(binding)
	if err != nil {
		return auditedCreationMetadata{}, err
	}
	baseline := []audit.Record{ingestRecord, provenanceRecord, bindingRecord}
	if err := audithistory.SortAuditRecordsByCanonicalIdentity(baseline, audithistory.AttachedAuditIdentity); err != nil {
		return auditedCreationMetadata{}, fmt.Errorf("sorting audited ingest baseline metadata: %w", err)
	}
	changes := make([]audit.Record, 0, 3)
	if ingestAdded {
		change, err := makeAttachedMetadataAddition(ingestRecord)
		if err != nil {
			return auditedCreationMetadata{}, err
		}
		changes = append(changes, change)
	}
	provenanceChange, err := makeAttachedMetadataAddition(provenanceRecord)
	if err != nil {
		return auditedCreationMetadata{}, err
	}
	changes = append(changes, provenanceChange)
	bindingChange, err := makeAttachedMetadataAddition(bindingRecord)
	if err != nil {
		return auditedCreationMetadata{}, err
	}
	changes = append(changes, bindingChange)
	operationValue, err := audit.UUID(operationID)
	if err != nil {
		return auditedCreationMetadata{}, err
	}
	delta, digest, err := makeAttachedMetadataDelta(operationValue, changes)
	if err != nil {
		return auditedCreationMetadata{}, err
	}
	groupingID, err := audit.UUID(ingest.ID)
	if err != nil {
		return auditedCreationMetadata{}, err
	}
	return auditedCreationMetadata{
		groupingID: groupingID, baselineRecords: baseline, changes: changes,
		delta: delta, deltaDigest: digest, provenance: provenanceRecord,
	}, nil
}

func makeAttachedMetadataDelta(
	operationID audit.Value, changes []audit.Record,
) (audit.Record, audithistory.AuditRecordHash, error) {
	type keyedChange struct {
		record   audit.Record
		kind     string
		identity []byte
	}
	items := make([]keyedChange, len(changes))
	for index, change := range changes {
		kind, err := audithistory.AuditTextField(change, "record_kind")
		if err != nil {
			return audit.Record{}, audithistory.AuditRecordHash{}, err
		}
		identity, err := audithistory.AuditNestedField(change, "stable_identity")
		if err != nil {
			return audit.Record{}, audithistory.AuditRecordHash{}, err
		}
		encoded, err := audit.Encode(identity)
		if err != nil {
			return audit.Record{}, audithistory.AuditRecordHash{}, err
		}
		items[index] = keyedChange{record: change, kind: kind, identity: encoded}
	}
	slices.SortFunc(items, func(left, right keyedChange) int {
		if left.kind < right.kind {
			return -1
		}
		if left.kind > right.kind {
			return 1
		}
		return bytes.Compare(left.identity, right.identity)
	})
	changes = make([]audit.Record, len(items))
	for index := range items {
		changes[index] = items[index].record
	}
	delta := audit.Record{Kind: "attached_metadata_delta", Fields: []audit.Field{
		{Name: audithistory.AuditOperationIDField, Value: operationID},
		{Name: "changes", Value: audit.List(auditNestedValues(changes)...)},
	}}
	digest, err := audithistory.HashAuditRecord(delta)
	return delta, digest, err
}

func makeAttachedMetadataAddition(record audit.Record) (audit.Record, error) {
	return makeAttachedMetadataPresenceChange(record, true)
}

func makeAttachedMetadataPresenceChange(
	record audit.Record, add bool,
) (audit.Record, error) {
	pre, post := audit.Record{}, record
	if !add {
		pre, post = post, pre
	}
	return makeAttachedMetadataChange(pre, post)
}

func makeAttachedMetadataChange(pre, post audit.Record) (audit.Record, error) {
	record := post
	if record.Kind == "" {
		record = pre
	}
	if record.Kind == "" || (pre.Kind != "" && post.Kind != "" && pre.Kind != post.Kind) {
		return audit.Record{}, errors.New("attached metadata change has inconsistent record kinds")
	}
	kind, err := audit.Text(record.Kind)
	if err != nil {
		return audit.Record{}, err
	}
	identity, err := audithistory.AttachedAuditIdentity(record)
	if err != nil {
		return audit.Record{}, err
	}
	preValue, postValue := audit.Absent(), audit.Absent()
	if pre.Kind != "" {
		preIdentity, err := audithistory.AttachedAuditIdentity(pre)
		if err != nil {
			return audit.Record{}, err
		}
		if !audithistory.AuditRecordEqual(preIdentity, identity) {
			return audit.Record{}, errors.New("attached metadata change alters stable identity")
		}
		preValue = audit.Nested(pre)
	}
	if post.Kind != "" {
		postIdentity, err := audithistory.AttachedAuditIdentity(post)
		if err != nil {
			return audit.Record{}, err
		}
		if !audithistory.AuditRecordEqual(postIdentity, identity) {
			return audit.Record{}, errors.New("attached metadata change alters stable identity")
		}
		postValue = audit.Nested(post)
	}
	return audit.Record{Kind: "attached_metadata_change", Fields: []audit.Field{
		{Name: "record_kind", Value: kind},
		{Name: "stable_identity", Value: audit.Nested(identity)},
		{Name: audithistory.AuditPreField, Value: preValue},
		{Name: audithistory.AuditPostField, Value: postValue},
	}}, nil
}

func nullString(value *string) sql.NullString {
	if value == nil {
		return sql.NullString{}
	}
	return sql.NullString{String: *value, Valid: true}
}
