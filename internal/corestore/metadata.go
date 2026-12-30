package corestore

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"time"
	"unicode/utf8"
)

type MetadataProvenance struct {
	Type          string  `json:"type"`
	Identity      string  `json:"identity" db:"identity"`
	NodeID        int64   `json:"node_id" db:"node_id"`
	IngestID      string  `json:"ingest_id" db:"ingest_id"`
	OriginalPath  string  `json:"original_path" db:"original_path,bytes"`
	OriginalMTime *string `json:"original_mtime" db:"original_mtime"`
	Supersedes    *string `json:"supersedes" db:"supersedes"`
}

type MetadataQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

type MetadataWrite func(any) error

func StringPtr(v sql.NullString) *string {
	if !v.Valid {
		return nil
	}
	return &v.String
}

// metadataPristineStateTables lists the tables a restore target must have empty
// that no backup record restores into: rebuildable projections, process state,
// the side tables custom inserts write, and the media tables until #733. A
// record's own table comes from its registration instead.
var metadataPristineStateTables = []string{
	"export_jobs", "document_event_state", "document_event_generations", "document_event_heads",
	"document_events", "document_event_actors", "document_event_primaries", "document_event_builds",
	"document_event_dirty", "document_event_attempts", "text_extraction_queue", "text_searchable_versions",
	"vector_index_generations", "vector_index_heads", "vector_index_sets", "vector_index_build_jobs",
	"vector_index_reader_leases", "vector_index_unavailable_coverage", "vector_index_unsupported_spaces",
	"vector_store_generations",
	"vector_store_chunks", "vector_store_stamps", "rendition_blob_staging", "derivative_blob_purge_pending",
	"derivative_pack_purge_pending", "document_people_generations", "document_people_heads",
	"document_people_builds", "document_people", "package_preflights", "media_sources",
	"media_source_versions", "media_occurrences", "media_input_artifacts", "media_operations",
	"audit_baselines", "email_document_relations", "mailbox_chunks", "page_frames", "content_index",
	"export_plans",
}

func DecodeMetadataRecord(raw jsontext.Value, dst any) error {
	return json.Unmarshal(raw, dst, json.RejectUnknownMembers(true))
}

func ValidateUTF8Field(field, value string) error {
	if !utf8.ValidString(value) {
		return fmt.Errorf("invalid %s: not valid UTF-8", field)
	}
	return nil
}

// ValidateMetadataTime checks the canonical UTC encoding used by stored metadata.
func ValidateMetadataTime(field, value string) error {
	parsed, err := time.Parse(TimestampLayout, value)
	if err != nil {
		return fmt.Errorf("invalid %s: %w", field, err)
	}
	if value != parsed.UTC().Format(TimestampLayout) {
		return fmt.Errorf("invalid %s: timestamp is not canonical UTC", field)
	}
	return nil
}

func CheckMetadataTime(field, value string) error {
	return ValidateMetadataTime(field, value)
}
