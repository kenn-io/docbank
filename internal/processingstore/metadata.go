package processingstore

import (
	"bytes"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
)

const metadataGenerationIDField = "generation_id"

const metadataContentVersionIDField = "content_version_id"

type MetadataContentVersion struct {
	Type                  string  `json:"type"`
	VersionID             string  `json:"version_id" db:"version_id"`
	NodeID                int64   `json:"node_id" db:"node_id"`
	BlobHash              string  `json:"blob_hash" db:"blob_hash"`
	Size                  int64   `json:"size" db:"size"`
	MIMEType              *string `json:"mime_type" db:"mime_type,bytes"`
	RecordedAt            string  `json:"recorded_at" db:"recorded_at"`
	NodeRevision          int64   `json:"node_revision" db:"node_revision"`
	IntroducedOperationID string  `json:"introduced_operation_id" db:"introduced_operation_id"`
	TransitionKind        string  `json:"transition_kind" db:"transition_kind"`
	SourceVersionID       *string `json:"source_version_id" db:"source_version_id"`
}

func int64Ptr(v sql.NullInt64) *int64 {
	if !v.Valid {
		return nil
	}
	return &v.Int64
}

const MetadataTypeField = "type"

func RequireMetadataFields(raw jsontext.Value, required []string, nullable map[string]bool) error {
	fields, err := DecodeMetadataFields(raw)
	if err != nil {
		return err
	}
	allowed := make(map[string]bool, len(required))
	for _, field := range required {
		allowed[field] = true
		value, ok := fields[field]
		if !ok {
			return fmt.Errorf("metadata record lacks required field %q", field)
		}
		if bytes.Equal(bytes.TrimSpace(value), []byte("null")) && !nullable[field] {
			return fmt.Errorf("metadata field %q cannot be null", field)
		}
	}
	// Nullable keys outside required come only from omitempty pointer fields, which may be absent.
	for field := range fields {
		if !allowed[field] && !nullable[field] {
			return fmt.Errorf("metadata record contains unknown or non-canonical field %q", field)
		}
	}
	return nil
}

func DecodeMetadataFields(raw jsontext.Value) (map[string]jsontext.Value, error) {
	if raw.Kind() != jsontext.KindBeginObject {
		return nil, errors.New("metadata record must be a JSON object")
	}
	fields := make(map[string]jsontext.Value)
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, fmt.Errorf("decoding metadata fields: %w", err)
	}
	return fields, nil
}
