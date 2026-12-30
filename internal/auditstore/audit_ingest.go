package auditstore

import (
	"bytes"
	"database/sql"
	"errors"
	"fmt"
	"slices"

	"go.kenn.io/docbank/internal/audit"
	"go.kenn.io/docbank/internal/audithistory"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/vaultrecord"
)

// AuditedCreationMetadata is the attached authority introduced by an audited
// file creation. A filesystem ingest adds one provenance fact and may also
// publish the ingest run that fact references.
type AuditedCreationMetadata struct {
	GroupingID      audit.Value
	BaselineRecords []audit.Record
	Changes         []audit.Record
	Delta           audit.Record
	DeltaDigest     audithistory.AuditRecordHash
	Provenance      audit.Record
}

func auditedCreationBaselineAttachments(metadata *AuditedCreationMetadata) []audit.Record {
	if metadata == nil {
		return nil
	}
	return metadata.BaselineRecords
}

func MakeAuditedIngestCreationMetadata(
	ingest vaultrecord.MetadataIngest, provenance corestore.MetadataProvenance, ingestAdded bool,
	binding vaultrecord.ProvenanceVersionBinding, operationID string,
) (AuditedCreationMetadata, error) {
	ingestRecord, err := audithistory.IngestAuditRecord(ingest)
	if err != nil {
		return AuditedCreationMetadata{}, err
	}
	provenanceRecord, err := audithistory.ProvenanceAuditRecord(
		provenance.Identity, provenance.NodeID, provenance.IngestID,
		provenance.OriginalPath,
		NullString(provenance.OriginalMTime), NullString(provenance.Supersedes),
	)
	if err != nil {
		return AuditedCreationMetadata{}, err
	}
	bindingRecord, err := audithistory.ProvenanceVersionBindingAuditRecord(binding)
	if err != nil {
		return AuditedCreationMetadata{}, err
	}
	baseline := []audit.Record{ingestRecord, provenanceRecord, bindingRecord}
	if err := audithistory.SortAuditRecordsByCanonicalIdentity(baseline, audithistory.AttachedAuditIdentity); err != nil {
		return AuditedCreationMetadata{}, fmt.Errorf("sorting audited ingest baseline metadata: %w", err)
	}
	changes := make([]audit.Record, 0, 3)
	if ingestAdded {
		change, err := MakeAttachedMetadataAddition(ingestRecord)
		if err != nil {
			return AuditedCreationMetadata{}, err
		}
		changes = append(changes, change)
	}
	provenanceChange, err := MakeAttachedMetadataAddition(provenanceRecord)
	if err != nil {
		return AuditedCreationMetadata{}, err
	}
	changes = append(changes, provenanceChange)
	bindingChange, err := MakeAttachedMetadataAddition(bindingRecord)
	if err != nil {
		return AuditedCreationMetadata{}, err
	}
	changes = append(changes, bindingChange)
	operationValue, err := audit.UUID(operationID)
	if err != nil {
		return AuditedCreationMetadata{}, err
	}
	delta, digest, err := MakeAttachedMetadataDelta(operationValue, changes)
	if err != nil {
		return AuditedCreationMetadata{}, err
	}
	groupingID, err := audit.UUID(ingest.ID)
	if err != nil {
		return AuditedCreationMetadata{}, err
	}
	return AuditedCreationMetadata{
		GroupingID: groupingID, BaselineRecords: baseline, Changes: changes,
		Delta: delta, DeltaDigest: digest, Provenance: provenanceRecord,
	}, nil
}

func MakeAttachedMetadataDelta(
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
		{Name: "changes", Value: audit.List(AuditNestedValues(changes)...)},
	}}
	digest, err := audithistory.HashAuditRecord(delta)
	return delta, digest, err
}

func MakeAttachedMetadataAddition(record audit.Record) (audit.Record, error) {
	return MakeAttachedMetadataPresenceChange(record, true)
}

func MakeAttachedMetadataPresenceChange(
	record audit.Record, add bool,
) (audit.Record, error) {
	pre, post := audit.Record{}, record
	if !add {
		pre, post = post, pre
	}
	return MakeAttachedMetadataChange(pre, post)
}

func MakeAttachedMetadataChange(pre, post audit.Record) (audit.Record, error) {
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

func NullString(value *string) sql.NullString {
	if value == nil {
		return sql.NullString{}
	}
	return sql.NullString{String: *value, Valid: true}
}
