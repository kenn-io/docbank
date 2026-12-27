package audithistory

import (
	"bytes"
	"encoding/hex"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"math"
	"slices"

	"go.kenn.io/docbank/internal/audit"
	"go.kenn.io/docbank/internal/vaultrecord"
)

const AuditBaselineDigestField = "baseline_digest"

const AuditEventOrdinalField = "event_ordinal"

const AuditParentIDField = "parent_id"

const AuditPostField = "post"

const AuditPreField = "pre"

const AuditRecordedAtField = "recorded_at"

const AuditSourceVersionIDField = "source_version_id"

const AuditTagAssignmentKind = "tag_assignment"

const AuditTagDefinitionKind = "tag_definition"

const AuditTargetNodeIDField = "target_node_id"

var auditRecordKinds = map[string]bool{
	"enrollment_baseline":       true,
	"topology_genesis":          true,
	"attached_metadata_genesis": true,
	AuditEventField:             true,
	"canonical_mutation":        true,
	"scope_chain_entry":         true,
	"allocation_genesis":        true,
	"allocation_entry":          true,
	AuditTopologyDeltaField:     true,
	"path_effect_list":          true,
	"attached_metadata_delta":   true,
}

type AuditRecordIndex struct {
	OperationID       *string
	OperationSequence *int64
	ScopeID           *string
	EntryCount        *int64
	EventID           *string
	EventOrdinal      *int64
	NodeID            *int64
}

type StoredAuditRecord struct {
	Digest string
	Record audit.Record
	Index  AuditRecordIndex
}

func ValidateAuditRecord(value MetadataAuditRecord) (audit.Record, AuditRecordIndex, []byte, error) {
	if value.Type != vaultrecord.MetadataAuditRecordType {
		return audit.Record{}, AuditRecordIndex{}, nil, errors.New("invalid audit record wrapper")
	}
	if err := ValidateAuditDigest("record", value.Digest); err != nil {
		return audit.Record{}, AuditRecordIndex{}, nil, err
	}
	record, err := audit.UnmarshalJSONRecord(value.Record)
	if err != nil {
		return audit.Record{}, AuditRecordIndex{}, nil,
			fmt.Errorf("decoding canonical audit record: %w", err)
	}
	if !auditRecordKinds[record.Kind] {
		return audit.Record{}, AuditRecordIndex{}, nil,
			fmt.Errorf("audit record kind %q is not valid in metadata-v1 audit authority", record.Kind)
	}
	digest, err := audit.Hash(record)
	if err != nil {
		return audit.Record{}, AuditRecordIndex{}, nil, err
	}
	if hex.EncodeToString(digest[:]) != value.Digest {
		return audit.Record{}, AuditRecordIndex{}, nil,
			errors.New("audit record digest does not match its canonical fields")
	}
	canonical, err := audit.MarshalJSONRecord(record)
	if err != nil {
		return audit.Record{}, AuditRecordIndex{}, nil, err
	}
	index, err := IndexAuditRecord(record)
	if err != nil {
		return audit.Record{}, AuditRecordIndex{}, nil, err
	}
	return record, index, canonical, nil
}

func IndexAuditRecord(record audit.Record) (AuditRecordIndex, error) {
	var index AuditRecordIndex
	switch record.Kind {
	case "enrollment_baseline":
		operationID, err := AuditUUIDField(record, AuditOperationIDField)
		if err != nil {
			return index, err
		}
		scopeID, err := AuditUUIDField(record, AuditScopeIDField)
		if err != nil {
			return index, err
		}
		index.OperationID, index.ScopeID = &operationID, &scopeID
	case AuditEventField:
		event, err := AuditNestedField(record, AuditEventField)
		if err != nil {
			return index, err
		}
		operationID, err := AuditUUIDField(event, AuditOperationIDField)
		if err != nil {
			return index, err
		}
		scopeID, err := AuditUUIDField(event, AuditScopeIDField)
		if err != nil {
			return index, err
		}
		eventID, err := AuditDigestField(event, "event_id")
		if err != nil {
			return index, err
		}
		ordinal, err := AuditInt64UnsignedField(event, AuditEventOrdinalField)
		if err != nil {
			return index, err
		}
		nodeID, err := auditInt64PositiveField(event, vaultrecord.MetadataNodeIDField)
		if err != nil {
			return index, err
		}
		index.OperationID, index.ScopeID = &operationID, &scopeID
		index.EventID, index.EventOrdinal, index.NodeID = &eventID, &ordinal, &nodeID
	case "canonical_mutation", "allocation_entry":
		operationID, err := AuditUUIDField(record, AuditOperationIDField)
		if err != nil {
			return index, err
		}
		sequence, err := auditInt64PositiveField(record, "operation_sequence")
		if err != nil {
			return index, err
		}
		index.OperationID, index.OperationSequence = &operationID, &sequence
	case "scope_chain_entry":
		scopeID, err := AuditUUIDField(record, AuditScopeIDField)
		if err != nil {
			return index, err
		}
		entryCount, err := auditInt64PositiveField(record, "entry_count")
		if err != nil {
			return index, err
		}
		index.ScopeID, index.EntryCount = &scopeID, &entryCount
	case "topology_genesis", "attached_metadata_genesis", "allocation_genesis",
		AuditTopologyDeltaField, "path_effect_list", "attached_metadata_delta":
	default:
		return index, fmt.Errorf("unsupported initial audit record kind %q", record.Kind)
	}
	return index, nil
}

func ValidateAuditDigest(subject, value string) error {
	if _, err := audit.DigestHex(value); err != nil {
		return fmt.Errorf("invalid audit %s digest: %w", subject, err)
	}
	return nil
}

func AuditField(record audit.Record, name string) (audit.Value, error) {
	value, ok := audit.FieldValue(record, name)
	if !ok {
		return audit.Value{}, fmt.Errorf("audit record %s lacks field %q", record.Kind, name)
	}
	return value, nil
}

func AuditUUIDField(record audit.Record, name string) (string, error) {
	value, err := AuditField(record, name)
	if err != nil {
		return "", err
	}
	result, ok := value.UUIDValue()
	if !ok {
		return "", fmt.Errorf("audit field %s.%s is not a UUID", record.Kind, name)
	}
	return result, nil
}

func AuditDigestField(record audit.Record, name string) (string, error) {
	value, err := AuditField(record, name)
	if err != nil {
		return "", err
	}
	result, ok := value.DigestValue()
	if !ok {
		return "", fmt.Errorf("audit field %s.%s is not a digest", record.Kind, name)
	}
	return result, nil
}

func AuditTextField(record audit.Record, name string) (string, error) {
	value, err := AuditField(record, name)
	if err != nil {
		return "", err
	}
	result, ok := value.TextValue()
	if !ok {
		return "", fmt.Errorf("audit field %s.%s is not text", record.Kind, name)
	}
	return result, nil
}

func auditBoolField(record audit.Record, name string) (bool, error) {
	value, err := AuditField(record, name)
	if err != nil {
		return false, err
	}
	result, ok := value.BoolValue()
	if !ok {
		return false, fmt.Errorf("audit field %s.%s is not boolean", record.Kind, name)
	}
	return result, nil
}

func AuditOptionalUUIDField(record audit.Record, name string) (*string, error) {
	value, err := AuditField(record, name)
	if err != nil {
		return nil, err
	}
	if value.IsAbsent() {
		return nil, nil //nolint:nilnil // A nil pointer is the canonical absent optional UUID.
	}
	result, ok := value.UUIDValue()
	if !ok {
		return nil, fmt.Errorf("audit field %s.%s is not an optional UUID", record.Kind, name)
	}
	return &result, nil
}

func AuditUnsignedField(record audit.Record, name string) (uint64, error) {
	value, err := AuditField(record, name)
	if err != nil {
		return 0, err
	}
	result, ok := value.UnsignedValue()
	if !ok {
		return 0, fmt.Errorf("audit field %s.%s is not unsigned", record.Kind, name)
	}
	return result, nil
}

func AuditInt64UnsignedField(record audit.Record, name string) (int64, error) {
	value, err := AuditUnsignedField(record, name)
	if err != nil {
		return 0, err
	}
	if value > math.MaxInt64 {
		return 0, fmt.Errorf("audit field %s.%s exceeds storage integer range", record.Kind, name)
	}
	return int64(value), nil
}

func auditInt64PositiveField(record audit.Record, name string) (int64, error) {
	value, err := AuditInt64UnsignedField(record, name)
	if err != nil {
		return 0, err
	}
	if value == 0 {
		return 0, fmt.Errorf("audit field %s.%s must be positive", record.Kind, name)
	}
	return value, nil
}

func AuditNestedField(record audit.Record, name string) (audit.Record, error) {
	value, err := AuditField(record, name)
	if err != nil {
		return audit.Record{}, err
	}
	result, ok := value.RecordValue()
	if !ok {
		return audit.Record{}, fmt.Errorf("audit field %s.%s is not a nested record", record.Kind, name)
	}
	return result, nil
}

func auditListField(record audit.Record, name string) ([]audit.Value, error) {
	value, err := AuditField(record, name)
	if err != nil {
		return nil, err
	}
	result, ok := value.ListValue()
	if !ok {
		return nil, fmt.Errorf("audit field %s.%s is not a list", record.Kind, name)
	}
	return result, nil
}

func auditRecordList(values []audit.Value) ([]audit.Record, error) {
	result := make([]audit.Record, len(values))
	for index, value := range values {
		record, ok := value.RecordValue()
		if !ok {
			return nil, fmt.Errorf("audit list item %d is not a nested record", index)
		}
		result[index] = record
	}
	return result, nil
}

func auditUnsignedList(values []audit.Value) ([]uint64, error) {
	result := make([]uint64, len(values))
	for index, value := range values {
		item, ok := value.UnsignedValue()
		if !ok {
			return nil, fmt.Errorf("audit list item %d is not unsigned", index)
		}
		result[index] = item
	}
	return result, nil
}

func AuditRecordEqual(left, right audit.Record) bool {
	leftBytes, leftErr := audit.Encode(left)
	rightBytes, rightErr := audit.Encode(right)
	return leftErr == nil && rightErr == nil && bytes.Equal(leftBytes, rightBytes)
}

func SortAuditRecordsByCanonicalIdentity(
	records []audit.Record, identity func(audit.Record) (audit.Record, error),
) error {
	type keyed struct {
		record audit.Record
		kind   string
		key    []byte
	}
	items := make([]keyed, len(records))
	for index, record := range records {
		identityRecord, err := identity(record)
		if err != nil {
			return err
		}
		key, err := audit.Encode(identityRecord)
		if err != nil {
			return err
		}
		items[index] = keyed{record: record, kind: record.Kind, key: key}
	}
	slices.SortFunc(items, func(left, right keyed) int {
		if left.kind < right.kind {
			return -1
		}
		if left.kind > right.kind {
			return 1
		}
		return bytes.Compare(left.key, right.key)
	})
	for index := range items {
		records[index] = items[index].record
	}
	return nil
}

type MetadataAuditRecord struct {
	Type   string         `json:"type"`
	Digest string         `json:"digest"`
	Record jsontext.Value `json:"record"`
}

const AuditVaultIDField = "vault_id"

const AuditOperationIDField = "operation_id"

const AuditScopeIDField = "scope_id"

const AuditOriginField = "origin"

const AuditTopologyDeltaField = "topology_delta"

const AuditWitnessChangeCountField = "witness_change_count"

const AuditAttachedMetadataChangeCountField = "attached_metadata_change_count"

const AuditEventField = "event"
