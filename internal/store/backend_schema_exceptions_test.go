package store_test

// These exact exceptions describe the current boundary, not permission to omit
// future objects. The comparison fails when an exception is stale or resolved.
var sqliteOnlyBackendTables = map[string]string{
	"content_index":               "rows behind the FTS5 content_fts; PostgreSQL indexes extracted_text.search_vector",
	"photo_timeline_pending":      "SQLite trigger intermediate; PostgreSQL recomputes directly in document_maintenance.go",
	"photo_xmp_unsettled_pending": "SQLite trigger intermediate; PostgreSQL queues directly in document_maintenance.go",
}

// Secondary access paths await their query/workload qualification. Tables also
// used by native operations are not exempt from the shared structural checks.
// Index expressions and predicates still need operation-specific plan checks.
var deferredBackendIndexes = map[string]string{
	"content_versions_photo_media_type": "content_versions",
	"mailbox_containers_owner":          "mailbox_containers",
	"mailbox_transfer_receipts_source":  "mailbox_transfer_receipts",
	"mailbox_transfer_versions":         "mailbox_transfer_receipts",
	"nodes_photo_import":                "nodes",
	"nodes_photo_name":                  "nodes",
	"rendition_attachments_build":       "rendition_attachments",
	"term_report_history_recent":        "term_report_history",
	// This is a write invariant, not a deferred access optimization. The
	// shared writer admission enforces active evacuation uniqueness in Go; copying
	// SQLite's closed state list into the new schema is forbidden.
	"one_active_evacuation_per_store": "storage_operations",
}

// These PostgreSQL indexes support foreign-key cascades. SQLite covers the same
// columns with a unique key or a differently named index. Pin their shape so an
// exception cannot hide their removal or a change to an unrelated access path.
var postgresOnlyBackendIndexes = map[string]struct{ table, column string }{
	"document_event_generations_version": {"document_event_generations", "content_version_id"},
	"mailbox_transfer_receipts_version":  {"mailbox_transfer_receipts", "target_version_id"},
}

// Kit owns the vector-store bookkeeping tables, and its two backends lay them
// out differently: sqlitevec keys rows by generation ordinal and vec0 rowid
// with untyped document keys and keeps one chunk map, while pgvector keys
// them by generation id and creates a halfvec chunk table per generation at
// runtime. PostgreSQL setup adds its tables only when pgvector is installed.
// The schema comparison checks their presence, not their columns; Kit's store
// tests and the PostgreSQL migration-chain catalog check own their shape.
var kitVectorStoreTables = []string{"vector_store_chunks", "vector_store_generations", "vector_store_stamps"}

// kitPostgresVectorStoreTables are the Kit tables PostgreSQL setup installs.
var kitPostgresVectorStoreTables = []string{"vector_store_generations", "vector_store_stamps"}
