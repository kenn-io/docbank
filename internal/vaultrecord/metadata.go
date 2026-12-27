// Package vaultrecord holds the record types, name rules, and schema versions that the
// catalog and its audit history both read and write.
package vaultrecord

import "fmt"

const MetadataCreatedAtField = "created_at"

type MetadataIngest struct {
	Type       string `json:"type"`
	ID         string `json:"ingest_id" db:"id"`
	StartedAt  string `json:"started_at" db:"started_at"`
	SourceKind string `json:"source_kind" db:"source_kind,bytes"`
	SourceDesc string `json:"source_desc" db:"source_desc,bytes"`
}

// MetadataSourceLayout names the released storage schema that a metadata
// export reads from. Export and validation select record kinds by this
// version; they never inspect sqlite_schema to guess which tables exist.
type MetadataSourceLayout struct {
	SchemaVersion          int
	BackupScoped           bool
	Postgres               bool // SQL dialect; schemaVersion selects the logical record shape.
	PhotoFaceMaxRejections int
	MaxAuditEvidenceScopes int
}

func CurrentMetadataLayout() MetadataSourceLayout {
	return MetadataSourceLayout{SchemaVersion: CurrentStorageSchemaVersion}
}

// LegacyV090 reports the one layout recognized by structure rather than by a
// recorded schema version.
func (layout MetadataSourceLayout) LegacyV090() bool {
	return layout.SchemaVersion == 1
}

// HasPostV3Metadata separates the new metadata from the released layouts used
// through v0.14.0. Intermediate development layouts have no source readers.
func (layout MetadataSourceLayout) HasPostV3Metadata() bool {
	return layout.SchemaVersion > 3
}

func (layout MetadataSourceLayout) HasPersons() bool {
	return layout.SchemaVersion >= peopleStorageSchemaVersion
}

func (layout MetadataSourceLayout) HasPushSources() bool {
	return layout.SchemaVersion >= pushSourcesStorageSchemaVersion
}

func (layout MetadataSourceLayout) HasSupersessions() bool {
	return layout.SchemaVersion >= supersessionStorageSchemaVersion
}

// RowsError wraps the error that ended a row iteration, if there was one.
func RowsError(kind string, err error) error {
	if err != nil {
		return fmt.Errorf("iterating %s metadata: %w", kind, err)
	}
	return nil
}

const MetadataNodeIDField = "node_id"

const MetadataSizeField = "size"

const MetadataIngestType = "ingest"

const MetadataProvenanceType = "provenance"

const MetadataProvenanceVersionBindingType = "provenance_version_binding"

const MetadataAuditRecordType = "audit_record"
