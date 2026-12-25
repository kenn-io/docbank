-- docbank core schema. Idempotent: applied on every Open.
-- Blank lines separate executable groups; keep each SQL statement within one group.

CREATE TABLE IF NOT EXISTS export_sources (
    id TEXT PRIMARY KEY,
    owner TEXT NOT NULL,
    request_sha256 TEXT NOT NULL,
    request_json BLOB NOT NULL,
    canonical_json BLOB NOT NULL,
    state TEXT NOT NULL,
    expires_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS export_chunks (
    source_id TEXT NOT NULL REFERENCES export_sources(id) ON DELETE CASCADE,
    chunk_index INTEGER NOT NULL,
    canonical_json BLOB NOT NULL,
    PRIMARY KEY(source_id,chunk_index)
);
CREATE TABLE IF NOT EXISTS export_members (
    source_id TEXT NOT NULL REFERENCES export_sources(id) ON DELETE CASCADE,
    node_id INTEGER NOT NULL,
    version_id TEXT NOT NULL REFERENCES content_versions(version_id),
    blob_hash TEXT NOT NULL REFERENCES blobs(hash),
    canonical_json BLOB NOT NULL,
    PRIMARY KEY(source_id,node_id,version_id)
);
-- Deleting a blob checks every referencing table; lead each index with its blob column.
CREATE INDEX IF NOT EXISTS export_members_blob ON export_members(blob_hash);
CREATE INDEX IF NOT EXISTS export_members_version ON export_members(version_id);
CREATE TABLE IF NOT EXISTS export_plans (
    id TEXT PRIMARY KEY,
    owner TEXT NOT NULL,
    source_id TEXT NOT NULL REFERENCES export_sources(id),
    request_sha256 TEXT NOT NULL,
    canonical_json BLOB NOT NULL,
    expires_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS export_documents (
    plan_id TEXT NOT NULL REFERENCES export_plans(id) ON DELETE CASCADE,
    ordinal INTEGER NOT NULL,
    canonical_json BLOB NOT NULL,
    PRIMARY KEY(plan_id,ordinal)
);
CREATE TABLE IF NOT EXISTS export_role_roots (
    plan_id TEXT NOT NULL REFERENCES export_plans(id) ON DELETE CASCADE,
    blob_hash TEXT NOT NULL REFERENCES blobs(hash),
    PRIMARY KEY(plan_id,blob_hash)
);
CREATE INDEX IF NOT EXISTS export_role_roots_blob ON export_role_roots(blob_hash);
CREATE TABLE IF NOT EXISTS export_jobs (
    id TEXT PRIMARY KEY,
    owner TEXT NOT NULL,
    plan_id TEXT NOT NULL REFERENCES export_plans(id) ON DELETE CASCADE,
    request_sha256 TEXT NOT NULL,
    canonical_json BLOB NOT NULL,
    state TEXT NOT NULL,
    epoch INTEGER NOT NULL,
    token TEXT NOT NULL,
    archive_name TEXT NOT NULL,
    expires_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS export_jobs_pending ON export_jobs(state,id);

-- Package snapshots retain exact source versions independently of the
-- short-lived query snapshots and export jobs.
CREATE TABLE IF NOT EXISTS collection_snapshots (
    snapshot_id TEXT PRIMARY KEY,
    vault_uid TEXT NOT NULL REFERENCES vault_metadata(vault_uid),
    predecessor_id TEXT REFERENCES collection_snapshots(snapshot_id),
    source_collection_ids_json BLOB NOT NULL DEFAULT '[]',
    member_count INTEGER NOT NULL CHECK (member_count >= 0),
    page_count INTEGER NOT NULL CHECK (page_count >= 0),
    member_hash TEXT NOT NULL,
    manifest_sha256 TEXT NOT NULL,
    canonical_json BLOB NOT NULL,
    checksum TEXT NOT NULL,
    sealed_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS collection_snapshot_members (
    snapshot_id TEXT NOT NULL REFERENCES collection_snapshots(snapshot_id) ON DELETE CASCADE,
    ordinal INTEGER NOT NULL CHECK (ordinal >= 1),
    occurrence_id TEXT NOT NULL,
    node_id INTEGER NOT NULL,
    content_version_id TEXT NOT NULL REFERENCES content_versions(version_id),
    blob_sha256 TEXT NOT NULL,
    size INTEGER NOT NULL CHECK (size >= 0),
    family_id TEXT NOT NULL,
    parent_occurrence_id TEXT,
    family_order INTEGER NOT NULL,
    display_name TEXT NOT NULL,
    frozen_fields_json BLOB NOT NULL,
    document_kind TEXT NOT NULL,
    selected_source_pages_json BLOB,
    selected_pdf_sha256 TEXT,
    source_page_count INTEGER NOT NULL DEFAULT 0,
    canonical_json BLOB NOT NULL,
    checksum TEXT NOT NULL,
    PRIMARY KEY (snapshot_id, ordinal),
    UNIQUE (snapshot_id, occurrence_id)
);
CREATE INDEX IF NOT EXISTS collection_snapshot_members_version
    ON collection_snapshot_members(content_version_id);
CREATE TABLE IF NOT EXISTS collection_snapshot_representations (
    snapshot_id TEXT NOT NULL,
    occurrence_id TEXT NOT NULL,
    role TEXT NOT NULL,
    ordinal INTEGER NOT NULL CHECK (ordinal >= 0),
    status TEXT NOT NULL,
    text_authority TEXT NOT NULL DEFAULT 'none',
    content_version_id TEXT,
    blob_sha256 TEXT,
    size INTEGER,
    media_type TEXT NOT NULL,
    page_number INTEGER,
    verified_page_count INTEGER,
    rendition_build_id TEXT,
    lexical_generation_id TEXT,
    recipe_sha256 TEXT,
    canonical_json BLOB NOT NULL,
    checksum TEXT NOT NULL,
    PRIMARY KEY (snapshot_id, occurrence_id, role, ordinal),
    FOREIGN KEY (snapshot_id, occurrence_id)
        REFERENCES collection_snapshot_members(snapshot_id, occurrence_id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS collection_snapshot_representations_version
    ON collection_snapshot_representations(content_version_id);
CREATE TABLE IF NOT EXISTS packages (
    package_id TEXT PRIMARY KEY,
    snapshot_id TEXT REFERENCES collection_snapshots(snapshot_id),
    direction TEXT NOT NULL,
    package_name TEXT NOT NULL,
    party_label TEXT NOT NULL,
    profile_sha256 TEXT NOT NULL,
    profile_json BLOB NOT NULL,
    mapping_sha256 TEXT NOT NULL,
    mapping_json BLOB NOT NULL,
    manifest_sha256 TEXT NOT NULL,
    manifest_blob_sha256 TEXT NOT NULL,
    predecessor_package_id TEXT REFERENCES packages(package_id),
    relation TEXT NOT NULL,
    ingest_id TEXT REFERENCES ingests(id),
    export_plan_id TEXT,
    state TEXT NOT NULL,
    produced_on TEXT,
    created_at TEXT NOT NULL,
    completed_at TEXT
);
CREATE INDEX IF NOT EXISTS packages_history
    ON packages(predecessor_package_id, created_at, package_id);
CREATE TABLE IF NOT EXISTS package_volumes (
    package_id TEXT NOT NULL REFERENCES packages(package_id) ON DELETE CASCADE,
    ordinal INTEGER NOT NULL,
    volume_name TEXT NOT NULL,
    declared_root TEXT NOT NULL,
    mapped_root TEXT NOT NULL,
    resolved_root_sha256 TEXT NOT NULL,
    PRIMARY KEY (package_id, volume_name)
);
CREATE TRIGGER IF NOT EXISTS collection_snapshots_immutable_update
BEFORE UPDATE ON collection_snapshots BEGIN
    SELECT RAISE(ABORT, 'collection snapshots are immutable');
END;
CREATE TRIGGER IF NOT EXISTS collection_snapshot_members_immutable_update
BEFORE UPDATE ON collection_snapshot_members BEGIN
    SELECT RAISE(ABORT, 'collection snapshot members are immutable');
END;
CREATE TRIGGER IF NOT EXISTS collection_snapshot_representations_immutable_update
BEFORE UPDATE ON collection_snapshot_representations BEGIN
    SELECT RAISE(ABORT, 'collection snapshot representations are immutable');
END;
-- Bates labels are globally unique even when namespace profiles differ.
CREATE TABLE IF NOT EXISTS bates_namespaces (
    namespace_id TEXT PRIMARY KEY,
    prefix TEXT NOT NULL,
    suffix TEXT NOT NULL,
    padding INTEGER NOT NULL,
    created_at TEXT NOT NULL,
    UNIQUE(prefix,suffix)
);
CREATE TABLE IF NOT EXISTS bates_namespace_cursors (
    namespace_id TEXT PRIMARY KEY REFERENCES bates_namespaces(namespace_id),
    next_sequence INTEGER NOT NULL CHECK (next_sequence >= 1)
);
CREATE TABLE IF NOT EXISTS bates_allocations (
    allocation_id TEXT PRIMARY KEY,
    operation_id TEXT NOT NULL UNIQUE,
    namespace_id TEXT NOT NULL REFERENCES bates_namespaces(namespace_id),
    snapshot_id TEXT NOT NULL REFERENCES collection_snapshots(snapshot_id),
    request_sha256 TEXT NOT NULL,
    recipe_sha256 TEXT NOT NULL,
    start_sequence INTEGER NOT NULL CHECK (start_sequence >= 1),
    end_sequence INTEGER NOT NULL CHECK (end_sequence >= start_sequence),
    state TEXT NOT NULL,
    created_at TEXT NOT NULL,
    committed_at TEXT
);
CREATE INDEX IF NOT EXISTS bates_allocations_namespace ON bates_allocations(namespace_id,start_sequence);
CREATE TABLE IF NOT EXISTS bates_page_labels (
    allocation_id TEXT NOT NULL REFERENCES bates_allocations(allocation_id),
    ordinal INTEGER NOT NULL CHECK (ordinal >= 1),
    namespace_id TEXT NOT NULL REFERENCES bates_namespaces(namespace_id),
    sequence INTEGER NOT NULL CHECK (sequence >= 1),
    occurrence_id TEXT NOT NULL,
    source_page INTEGER NOT NULL CHECK (source_page >= 1),
    output_page INTEGER NOT NULL CHECK (output_page >= 1),
    label TEXT NOT NULL UNIQUE,
    PRIMARY KEY(allocation_id,ordinal),
    UNIQUE(namespace_id,sequence)
);
-- A verified Bates export is permanent evidence. It is intentionally rooted
-- independently of short-lived export jobs and browser download tickets.
CREATE TABLE IF NOT EXISTS bates_artifacts (
    artifact_id TEXT PRIMARY KEY,
    allocation_id TEXT NOT NULL UNIQUE REFERENCES bates_allocations(allocation_id),
    blob_hash TEXT NOT NULL REFERENCES blobs(hash),
    size INTEGER NOT NULL CHECK (size > 0),
    media_type TEXT NOT NULL,
    page_count INTEGER NOT NULL CHECK (page_count > 0),
    recipe_json BLOB NOT NULL,
    manifest_sha256 TEXT NOT NULL,
    state TEXT NOT NULL,
    created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS bates_artifacts_blob ON bates_artifacts(blob_hash);
CREATE INDEX IF NOT EXISTS bates_artifacts_history ON bates_artifacts(created_at,artifact_id);
CREATE TABLE IF NOT EXISTS bates_artifact_pages (
    artifact_id TEXT NOT NULL REFERENCES bates_artifacts(artifact_id) ON DELETE CASCADE,
    ordinal INTEGER NOT NULL CHECK (ordinal >= 1),
    occurrence_id TEXT NOT NULL,
    source_blob_sha256 TEXT NOT NULL,
    source_page INTEGER NOT NULL CHECK (source_page >= 1),
    output_page INTEGER NOT NULL CHECK (output_page >= 1),
    label TEXT NOT NULL,
    PRIMARY KEY(artifact_id,ordinal)
);
CREATE INDEX IF NOT EXISTS bates_artifact_pages_label ON bates_artifact_pages(label);
CREATE TRIGGER IF NOT EXISTS bates_artifacts_immutable_update
BEFORE UPDATE ON bates_artifacts BEGIN
    SELECT RAISE(ABORT, 'Bates artifacts are immutable');
END;
CREATE TRIGGER IF NOT EXISTS bates_artifact_pages_immutable_update
BEFORE UPDATE ON bates_artifact_pages BEGIN
    SELECT RAISE(ABORT, 'Bates artifact pages are immutable');
END;
CREATE TRIGGER IF NOT EXISTS bates_namespaces_immutable_update
BEFORE UPDATE ON bates_namespaces BEGIN
    SELECT RAISE(ABORT, 'Bates namespace identity is immutable');
END;
CREATE TRIGGER IF NOT EXISTS bates_namespace_cursors_monotone
BEFORE UPDATE ON bates_namespace_cursors
WHEN NEW.namespace_id<>OLD.namespace_id OR NEW.next_sequence<OLD.next_sequence
BEGIN SELECT RAISE(ABORT, 'Bates cursor cannot rewind'); END;
CREATE TRIGGER IF NOT EXISTS bates_allocations_transition_guard
BEFORE UPDATE ON bates_allocations
WHEN NEW.allocation_id<>OLD.allocation_id OR NEW.operation_id<>OLD.operation_id
 OR NEW.namespace_id<>OLD.namespace_id OR NEW.snapshot_id<>OLD.snapshot_id
 OR NEW.request_sha256<>OLD.request_sha256 OR NEW.recipe_sha256<>OLD.recipe_sha256
 OR NEW.start_sequence<>OLD.start_sequence OR NEW.end_sequence<>OLD.end_sequence
 OR NEW.created_at<>OLD.created_at OR OLD.committed_at IS NOT NULL
BEGIN SELECT RAISE(ABORT, 'Bates allocation identity or commit is immutable'); END;
CREATE TRIGGER IF NOT EXISTS bates_page_labels_immutable_update
BEFORE UPDATE ON bates_page_labels BEGIN
    SELECT RAISE(ABORT, 'Bates page labels are immutable');
END;
CREATE TRIGGER IF NOT EXISTS package_volumes_immutable_update
BEFORE UPDATE ON package_volumes BEGIN
    SELECT RAISE(ABORT, 'package volumes are immutable');
END;
CREATE TRIGGER IF NOT EXISTS packages_transition_guard
BEFORE UPDATE ON packages
WHEN NEW.package_id<>OLD.package_id OR NEW.direction<>OLD.direction
    OR NEW.package_name<>OLD.package_name OR NEW.party_label<>OLD.party_label
    OR NEW.profile_sha256<>OLD.profile_sha256 OR NEW.profile_json<>OLD.profile_json
    OR NEW.mapping_sha256<>OLD.mapping_sha256 OR NEW.mapping_json<>OLD.mapping_json
    OR NEW.manifest_sha256<>OLD.manifest_sha256
    OR NEW.manifest_blob_sha256<>OLD.manifest_blob_sha256
    OR NEW.relation<>OLD.relation OR NEW.created_at<>OLD.created_at
    OR NEW.snapshot_id IS NOT OLD.snapshot_id AND OLD.snapshot_id IS NOT NULL
    OR NEW.completed_at IS NOT OLD.completed_at AND OLD.completed_at IS NOT NULL
    OR NEW.export_plan_id IS NOT OLD.export_plan_id AND OLD.export_plan_id IS NOT NULL
    OR NEW.predecessor_package_id IS NOT OLD.predecessor_package_id
    OR NEW.ingest_id IS NOT OLD.ingest_id OR NEW.produced_on IS NOT OLD.produced_on
BEGIN
    SELECT RAISE(ABORT, 'package identity is immutable');
END;

-- Received load-file rows and their scoped sender labels are immutable. The
-- head records which publication won an idempotent record key.
CREATE TABLE IF NOT EXISTS package_records (
    package_id TEXT NOT NULL REFERENCES packages(package_id) ON DELETE CASCADE,
    row_id TEXT NOT NULL,
    load_file TEXT NOT NULL,
    row_ordinal INTEGER NOT NULL CHECK (row_ordinal >= 1),
    occurrence_id TEXT NOT NULL,
    raw_json BLOB NOT NULL,
    raw_sha256 TEXT NOT NULL,
    sensitive INTEGER NOT NULL CHECK (sensitive IN (0,1)),
    PRIMARY KEY (package_id, row_id),
    UNIQUE (package_id, occurrence_id)
);
CREATE TRIGGER IF NOT EXISTS package_records_immutable_update
BEFORE UPDATE ON package_records BEGIN
    SELECT RAISE(ABORT, 'package records are immutable');
END;
CREATE TABLE IF NOT EXISTS package_labels (
    package_id TEXT NOT NULL REFERENCES packages(package_id) ON DELETE CASCADE,
    provenance TEXT NOT NULL,
    label_set TEXT NOT NULL,
    label TEXT NOT NULL,
    occurrence_id TEXT NOT NULL,
    content_version_id TEXT NOT NULL REFERENCES content_versions(version_id),
    artifact_id TEXT,
    page_number INTEGER NOT NULL DEFAULT 0,
    page_state TEXT NOT NULL,
    endpoint TEXT NOT NULL,
    PRIMARY KEY (package_id, provenance, label_set, label, endpoint, occurrence_id, page_number)
);
CREATE INDEX IF NOT EXISTS package_labels_lookup ON package_labels(label, provenance, package_id);
CREATE INDEX IF NOT EXISTS package_labels_version ON package_labels(content_version_id);
CREATE TRIGGER IF NOT EXISTS package_labels_immutable_update
BEFORE UPDATE ON package_labels BEGIN
    SELECT RAISE(ABORT, 'package labels are immutable');
END;
CREATE TABLE IF NOT EXISTS package_import_jobs (
    id TEXT PRIMARY KEY,
    owner TEXT NOT NULL,
    operation_id TEXT NOT NULL,
    request_sha256 TEXT NOT NULL,
    preflight_id TEXT NOT NULL,
    package_id TEXT NOT NULL REFERENCES packages(package_id),
    claim_owner TEXT,
    lease_expires_at TEXT,
    state TEXT NOT NULL,
    epoch INTEGER NOT NULL,
    token TEXT NOT NULL,
    failure_code TEXT NOT NULL DEFAULT '',
    job_json BLOB NOT NULL,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    UNIQUE(owner, operation_id),
    UNIQUE(package_id)
);
CREATE INDEX IF NOT EXISTS package_import_jobs_pending ON package_import_jobs(state,id);
CREATE TABLE IF NOT EXISTS package_import_receipts (
    receipt_id TEXT PRIMARY KEY,
    package_id TEXT NOT NULL REFERENCES packages(package_id),
    record_key TEXT NOT NULL,
    occurrence_id TEXT NOT NULL,
    content_version_id TEXT REFERENCES content_versions(version_id),
    state TEXT NOT NULL,
    receipt_json BLOB NOT NULL,
    recorded_at TEXT NOT NULL
);
CREATE TRIGGER IF NOT EXISTS package_import_receipts_immutable_update
BEFORE UPDATE ON package_import_receipts BEGIN
    SELECT RAISE(ABORT, 'package import receipts are immutable');
END;
CREATE UNIQUE INDEX IF NOT EXISTS package_import_receipts_record ON package_import_receipts(package_id, record_key);
CREATE INDEX IF NOT EXISTS package_import_receipts_version ON package_import_receipts(content_version_id);

-- Physical page frames are independent of optional renderer recipes.
CREATE TABLE IF NOT EXISTS page_documents (
    version_id TEXT PRIMARY KEY REFERENCES content_versions(version_id) ON DELETE CASCADE,
    canonical_json BLOB NOT NULL,
    checksum TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS page_frames (
    version_id TEXT NOT NULL REFERENCES page_documents(version_id) ON DELETE CASCADE,
    page INTEGER NOT NULL,
    canonical_json BLOB NOT NULL,
    checksum TEXT NOT NULL,
    PRIMARY KEY(version_id,page)
);
CREATE TABLE IF NOT EXISTS page_recipes (
    checksum TEXT PRIMARY KEY,
    canonical_json BLOB NOT NULL
);
CREATE TABLE IF NOT EXISTS page_images (
    version_id TEXT NOT NULL,
    page INTEGER NOT NULL,
    recipe_sha256 TEXT NOT NULL REFERENCES page_recipes(checksum),
    canonical_json BLOB NOT NULL,
    checksum TEXT NOT NULL,
    blob_hash TEXT NOT NULL REFERENCES blobs(hash),
    PRIMARY KEY(version_id,recipe_sha256,page),
    FOREIGN KEY(version_id,page) REFERENCES page_frames(version_id,page) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS page_images_blob ON page_images(blob_hash);
CREATE TABLE IF NOT EXISTS page_render_jobs (
    id TEXT PRIMARY KEY,
    node_id INTEGER NOT NULL REFERENCES nodes(id) ON DELETE CASCADE,
    version_id TEXT NOT NULL REFERENCES content_versions(version_id) ON DELETE CASCADE,
    request_sha256 TEXT NOT NULL,
    request_json BLOB NOT NULL,
    state TEXT NOT NULL,
    results_json BLOB NOT NULL,
    failure_code TEXT NOT NULL,
    epoch INTEGER NOT NULL,
    token TEXT NOT NULL,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS page_render_jobs_pending ON page_render_jobs(state,created_at,id);
CREATE INDEX IF NOT EXISTS page_render_jobs_request ON page_render_jobs(request_sha256);
CREATE INDEX IF NOT EXISTS page_render_jobs_node ON page_render_jobs(node_id);
CREATE INDEX IF NOT EXISTS page_render_jobs_version ON page_render_jobs(version_id);

-- One stable logical identity follows the vault through JSONL backup and
-- restore. Filesystem location is deliberately not identity.
CREATE TABLE IF NOT EXISTS vault_metadata (
    singleton      INTEGER PRIMARY KEY CHECK (singleton = 1),
    vault_uid      TEXT NOT NULL UNIQUE,
    schema_version INTEGER NOT NULL CHECK (schema_version >= 1)
);

-- AUTOINCREMENT: node ids are stored as origins (trash_parent) and will be
-- handed to agents over the HTTP API; a reused rowid would silently retarget
-- those references at an unrelated node.
CREATE TABLE IF NOT EXISTS nodes (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    parent_id     INTEGER REFERENCES nodes(id) ON DELETE CASCADE,
    name          TEXT NOT NULL,
    kind          TEXT NOT NULL CHECK (kind IN ('dir', 'file')),
    current_version_id TEXT,
    revision      INTEGER NOT NULL DEFAULT 1,
    created_at    TEXT NOT NULL,
    modified_at   TEXT NOT NULL,
    trashed_at    TEXT,
    trash_parent  INTEGER REFERENCES nodes(id) ON DELETE SET NULL,
    trash_name    TEXT,
    CHECK ((kind = 'file') = (current_version_id IS NOT NULL)),
    FOREIGN KEY (id, current_version_id)
        REFERENCES content_versions(node_id, version_id)
        DEFERRABLE INITIALLY DEFERRED
);

-- Exactly one root. SQLite treats NULLs as distinct in unique indexes, so
-- uniqueness of the NULL parent needs a constant-expression partial index.
CREATE UNIQUE INDEX IF NOT EXISTS one_root ON nodes((1)) WHERE parent_id IS NULL;

-- Sibling names are unique among LIVE nodes only; trashed nodes never block
-- reuse of a name.
CREATE UNIQUE INDEX IF NOT EXISTS live_sibling_names
    ON nodes(parent_id, name) WHERE trashed_at IS NULL;

CREATE INDEX IF NOT EXISTS nodes_parent ON nodes(parent_id);
CREATE INDEX IF NOT EXISTS nodes_trash_parent ON nodes(trash_parent);
CREATE INDEX IF NOT EXISTS nodes_parent_name_id ON nodes(parent_id, name, id);
-- Cover dirs-first pages and counts; trashed_at covers SQLite, id covers PostgreSQL.
CREATE INDEX IF NOT EXISTS nodes_live_children ON nodes(parent_id, kind, name, trashed_at, id)
    WHERE trashed_at IS NULL;
CREATE INDEX IF NOT EXISTS nodes_live_modified ON nodes(modified_at DESC, name, id)
    WHERE trashed_at IS NULL;
CREATE INDEX IF NOT EXISTS nodes_photo_import ON nodes(created_at)
    WHERE trashed_at IS NULL AND kind='file';
CREATE INDEX IF NOT EXISTS nodes_photo_name ON nodes(substr(name,1,1024))
    WHERE trashed_at IS NULL AND kind='file';
-- Lets a flat root's first catalog page prove the name bound without a scan.
CREATE INDEX IF NOT EXISTS nodes_live_oversized_file_names ON nodes(parent_id)
    WHERE trashed_at IS NULL AND kind='file' AND length(name)>255;
CREATE INDEX IF NOT EXISTS nodes_trashed ON nodes(trashed_at) WHERE trashed_at IS NOT NULL;

CREATE TABLE IF NOT EXISTS blobs (
    hash       TEXT PRIMARY KEY,
    size       INTEGER NOT NULL CHECK (size >= 0),
    created_at TEXT NOT NULL
);

-- Package previews are expiring control state. Full normalized manifests and
-- diagnostics live in staged blobs held only for the lifetime of this row.
CREATE TABLE IF NOT EXISTS package_preflights (
    preflight_id TEXT PRIMARY KEY,
    owner TEXT NOT NULL,
    source_kind TEXT NOT NULL,
    source_ref TEXT NOT NULL,
    source_locator TEXT NOT NULL DEFAULT '',
    profile_sha256 TEXT NOT NULL,
    profile_json TEXT NOT NULL DEFAULT '',
    mapping_sha256 TEXT NOT NULL,
    mapping_json TEXT NOT NULL DEFAULT '',
    manifest_sha256 TEXT NOT NULL,
    manifest_blob_sha256 TEXT NOT NULL,
    diagnostics_blob_sha256 TEXT,
    canonical_json BLOB NOT NULL,
    diagnostics_json BLOB NOT NULL,
    blocking INTEGER NOT NULL CHECK (blocking IN (0,1)),
    created_at TEXT NOT NULL,
    expires_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS package_preflights_expiry ON package_preflights(expires_at);

-- MD5 is auxiliary interoperability metadata over the same exact logical
-- bytes. SHA-256 remains the sole content identity and authority.
CREATE TABLE IF NOT EXISTS blob_checksums (
    blob_sha256 TEXT PRIMARY KEY REFERENCES blobs(hash) ON DELETE CASCADE,
    md5         TEXT NOT NULL
        CHECK (length(md5) = 32 AND md5 NOT GLOB '*[^0-9a-f]*')
);

CREATE TRIGGER IF NOT EXISTS blob_checksums_immutable_update
BEFORE UPDATE ON blob_checksums BEGIN
    SELECT RAISE(ABORT, 'blob checksum records are immutable');
END;

-- Source metadata is immutable evidence derived only from verified original
-- bytes. New extractor behavior creates a new generation; it never rewrites
-- an older observation. The small head table selects the active generation.
CREATE TABLE IF NOT EXISTS source_metadata_generations (
    generation_id        TEXT PRIMARY KEY,
    source_sha256        TEXT NOT NULL REFERENCES blobs(hash) ON DELETE CASCADE,
    contract_version     TEXT NOT NULL,
    extractor_fingerprint TEXT NOT NULL,
    canonical_json       BLOB NOT NULL,
    checksum             TEXT NOT NULL,
    created_at           TEXT NOT NULL,
    UNIQUE (source_sha256, contract_version, extractor_fingerprint),
    UNIQUE (source_sha256, generation_id)
);

CREATE TABLE IF NOT EXISTS source_metadata_heads (
    source_sha256 TEXT PRIMARY KEY REFERENCES blobs(hash) ON DELETE CASCADE,
    generation_id TEXT NOT NULL UNIQUE
        REFERENCES source_metadata_generations(generation_id) ON DELETE CASCADE,
    published_at TEXT NOT NULL,
    FOREIGN KEY (source_sha256, generation_id)
        REFERENCES source_metadata_generations(source_sha256, generation_id) ON DELETE CASCADE
);

CREATE TRIGGER IF NOT EXISTS source_metadata_generations_immutable_update
BEFORE UPDATE ON source_metadata_generations BEGIN
    SELECT RAISE(ABORT, 'source metadata generations are immutable');
END;

-- A derived technical projection exists for each immutable source generation
-- that has at least one photo fact. Content versions bind to it through their
-- blob and source head. Rows and the recipe marker below are absent from
-- metadata-v1 export/import: restore rebuilds them from source generations.
CREATE TABLE IF NOT EXISTS photo_technical_metadata (
    generation_id          TEXT PRIMARY KEY
        REFERENCES source_metadata_generations(generation_id) ON DELETE CASCADE,
    camera_make            TEXT,
    camera_model           TEXT,
    body_serial_number     TEXT,
    lens_make              TEXT,
    lens_model             TEXT,
    camera_make_folded     TEXT NOT NULL DEFAULT '',
    camera_model_folded    TEXT NOT NULL DEFAULT '',
    lens_make_folded       TEXT NOT NULL DEFAULT '',
    lens_model_folded      TEXT NOT NULL DEFAULT '',
    iso                    INTEGER,
    exposure_time_seconds  REAL,
    f_number               REAL,
    exposure_bias_ev       REAL,
    focal_length_mm        REAL,
    width_px               INTEGER,
    height_px              INTEGER,
    capture_time           TEXT,
    capture_time_raw       TEXT,
    capture_time_precision TEXT,
    capture_time_timezone  TEXT,
    capture_time_offset    TEXT,
    capture_sort_key       TEXT NOT NULL DEFAULT '',
    capture_date           TEXT NOT NULL DEFAULT '',
    orientation            INTEGER,
    latitude               REAL,
    longitude              REAL,
    location_label         TEXT
);

CREATE INDEX IF NOT EXISTS photo_technical_metadata_camera
    ON photo_technical_metadata(camera_make_folded, camera_model_folded);
CREATE INDEX IF NOT EXISTS photo_technical_metadata_lens
    ON photo_technical_metadata(lens_make_folded, lens_model_folded);
CREATE INDEX IF NOT EXISTS photo_technical_metadata_iso
    ON photo_technical_metadata(iso);
CREATE INDEX IF NOT EXISTS photo_technical_metadata_location
    ON photo_technical_metadata(latitude, longitude);

-- Generation terms give delete triggers an indexed lookup.
CREATE VIRTUAL TABLE IF NOT EXISTS photo_metadata_fts USING fts5(
    generation_id, text,
    tokenize="unicode61 remove_diacritics 0 categories 'L* N* Co M*'"
);
CREATE TRIGGER IF NOT EXISTS photo_metadata_fts_insert AFTER INSERT ON photo_technical_metadata BEGIN
    INSERT INTO photo_metadata_fts(generation_id,text) VALUES(new.generation_id,
        docbank_match_text_v1(trim(COALESCE(new.camera_make,'') || ' ' || COALESCE(new.camera_model,'') || ' ' || COALESCE(new.lens_make,'') || ' ' || COALESCE(new.lens_model,'') || ' ' || COALESCE(new.location_label,''))));
END;
CREATE TRIGGER IF NOT EXISTS photo_metadata_fts_delete AFTER DELETE ON photo_technical_metadata BEGIN
    DELETE FROM photo_metadata_fts WHERE photo_metadata_fts MATCH ('generation_id : "' || old.generation_id || '"');
END;

-- The projection recipe last applied to every source generation, including
-- generations that yielded no row. A different recipe re-projects on open.
CREATE TABLE IF NOT EXISTS photo_technical_metadata_state (
    singleton         INTEGER PRIMARY KEY CHECK (singleton = 1),
    projection_recipe TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS document_event_state (
    singleton INTEGER PRIMARY KEY CHECK (singleton = 1), contract_version TEXT NOT NULL,
    deriver_fingerprint TEXT NOT NULL, input_epoch INTEGER NOT NULL CHECK (input_epoch > 0),
    publication_epoch INTEGER NOT NULL CHECK (publication_epoch > 0), updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS document_event_generations (
    generation_id TEXT PRIMARY KEY,
    content_version_id TEXT NOT NULL REFERENCES content_versions(version_id) ON DELETE CASCADE,
    contract_version TEXT NOT NULL, deriver_fingerprint TEXT NOT NULL, inputs_sha256 TEXT NOT NULL,
    document_kind TEXT NOT NULL,
    canonical_json BLOB NOT NULL,
    checksum TEXT NOT NULL, event_count INTEGER NOT NULL CHECK (event_count >= 0), created_at TEXT NOT NULL,
    UNIQUE (content_version_id, generation_id)
);

CREATE TABLE IF NOT EXISTS document_event_heads (
    content_version_id TEXT PRIMARY KEY REFERENCES content_versions(version_id) ON DELETE CASCADE,
    generation_id TEXT NOT NULL UNIQUE REFERENCES document_event_generations(generation_id) ON DELETE CASCADE,
    input_epoch INTEGER NOT NULL, published_at TEXT NOT NULL,
    FOREIGN KEY (content_version_id, generation_id)
        REFERENCES document_event_generations(content_version_id, generation_id) ON DELETE CASCADE
);

CREATE TABLE IF NOT EXISTS document_events (
    generation_id TEXT NOT NULL REFERENCES document_event_generations(generation_id) ON DELETE CASCADE,
    event_id TEXT NOT NULL, source_key TEXT NOT NULL, date_kind TEXT NOT NULL,
    source_kind_raw TEXT NOT NULL, date_value TEXT NOT NULL, raw_value TEXT NOT NULL,
    precision TEXT NOT NULL, fraction_digits INTEGER NOT NULL CHECK (fraction_digits BETWEEN 0 AND 9),
    timezone_kind TEXT NOT NULL, zone_text TEXT NOT NULL, offset_seconds INTEGER,
    axis_key TEXT NOT NULL, utc_key TEXT, claim_basis TEXT NOT NULL, parse_confidence TEXT NOT NULL,
    evidence_kind TEXT NOT NULL, evidence_id TEXT NOT NULL, evidence_sha256 TEXT NOT NULL,
    evidence_locator BLOB NOT NULL, sensitive INTEGER NOT NULL CHECK (sensitive IN (0, 1)),
    PRIMARY KEY (generation_id, event_id),
    UNIQUE (generation_id, source_key, date_kind)
);

CREATE TABLE IF NOT EXISTS document_event_actors (
    generation_id TEXT NOT NULL, event_id TEXT NOT NULL, role TEXT NOT NULL,
    ordinal INTEGER NOT NULL CHECK (ordinal >= 0), actor_key TEXT NOT NULL,
    display_name TEXT NOT NULL, address TEXT NOT NULL, claim_json BLOB NOT NULL,
    evidence_kind TEXT NOT NULL, evidence_id TEXT NOT NULL,
    sensitive INTEGER NOT NULL CHECK (sensitive IN (0, 1)),
    PRIMARY KEY (generation_id, event_id, role, ordinal),
    FOREIGN KEY (generation_id, event_id)
        REFERENCES document_events(generation_id, event_id) ON DELETE CASCADE
);

CREATE TABLE IF NOT EXISTS document_event_primaries (
    generation_id TEXT NOT NULL, scope_class TEXT NOT NULL, disclosure TEXT NOT NULL,
    event_id TEXT NOT NULL, rule_id TEXT NOT NULL, reason TEXT NOT NULL,
    PRIMARY KEY (generation_id, scope_class, disclosure),
    FOREIGN KEY (generation_id, event_id)
        REFERENCES document_events(generation_id, event_id) ON DELETE CASCADE
);

CREATE TABLE IF NOT EXISTS document_event_builds (
    operation_id TEXT PRIMARY KEY, request_sha256 TEXT NOT NULL, deriver_fingerprint TEXT NOT NULL,
    state TEXT NOT NULL, target_epoch INTEGER NOT NULL,
    scanned INTEGER NOT NULL, published INTEGER NOT NULL, unavailable INTEGER NOT NULL,
    failed INTEGER NOT NULL, started_at TEXT NOT NULL, updated_at TEXT NOT NULL, finished_at TEXT
);

CREATE TABLE IF NOT EXISTS provenance_version_bindings (
    provenance_identity TEXT NOT NULL REFERENCES provenance(identity) ON DELETE CASCADE,
    content_version_id TEXT NOT NULL REFERENCES content_versions(version_id) ON DELETE CASCADE,
    observed_at TEXT NOT NULL, basis_ref TEXT NOT NULL,
    PRIMARY KEY (provenance_identity, content_version_id)
);

CREATE TABLE IF NOT EXISTS document_event_dirty (
    content_version_id TEXT PRIMARY KEY REFERENCES content_versions(version_id) ON DELETE CASCADE,
    revision INTEGER NOT NULL, reason TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS document_event_attempts (
    content_version_id TEXT PRIMARY KEY REFERENCES content_versions(version_id) ON DELETE CASCADE,
    input_epoch INTEGER NOT NULL, input_revision INTEGER NOT NULL, inputs_sha256 TEXT NOT NULL,
    state TEXT NOT NULL, diagnostic_json BLOB NOT NULL, attempted_at TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS provenance_version_bindings_version
    ON provenance_version_bindings(content_version_id);

CREATE TRIGGER IF NOT EXISTS document_event_generations_immutable_update
BEFORE UPDATE ON document_event_generations BEGIN
    SELECT RAISE(ABORT, 'document event generations are immutable');
END;

CREATE TRIGGER IF NOT EXISTS document_events_immutable_update
BEFORE UPDATE ON document_events BEGIN
    SELECT RAISE(ABORT, 'document events are immutable');
END;

CREATE TRIGGER IF NOT EXISTS document_event_actors_immutable_update
BEFORE UPDATE ON document_event_actors BEGIN
    SELECT RAISE(ABORT, 'document event actors are immutable');
END;

CREATE TRIGGER IF NOT EXISTS document_event_primaries_immutable_update
BEFORE UPDATE ON document_event_primaries BEGIN
    SELECT RAISE(ABORT, 'document event primaries are immutable');
END;

CREATE TRIGGER IF NOT EXISTS document_event_heads_deleted
AFTER DELETE ON document_event_heads BEGIN
    UPDATE document_event_state SET publication_epoch=publication_epoch+1,
        updated_at=strftime('%Y-%m-%dT%H:%M:%fZ','now') WHERE singleton=1;
END;

CREATE TRIGGER IF NOT EXISTS provenance_version_bindings_immutable_update
BEFORE UPDATE ON provenance_version_bindings BEGIN
    SELECT RAISE(ABORT, 'provenance version bindings are immutable');
END;

-- Physical placement authority is store-scoped. The logical blobs table says
-- which content Docbank retains; these rows say where verified bytes live.
-- Lifecycle and placement policy stay in Go.
CREATE TABLE IF NOT EXISTS blob_stores (
    store_id        TEXT PRIMARY KEY,
    name            TEXT NOT NULL UNIQUE,
    kind            TEXT NOT NULL,
    role            TEXT NOT NULL,
    lifecycle       TEXT NOT NULL,
    binding         TEXT NOT NULL,
    ownership_epoch TEXT NOT NULL,
    created_at      TEXT NOT NULL
);

CREATE UNIQUE INDEX IF NOT EXISTS one_primary_blob_store
    ON blob_stores((1)) WHERE role = 'primary';

CREATE TABLE IF NOT EXISTS blob_locations (
    blob_hash    TEXT NOT NULL REFERENCES blobs(hash) ON DELETE CASCADE,
    store_id     TEXT NOT NULL REFERENCES blob_stores(store_id),
    generation   TEXT NOT NULL,
    kind         TEXT NOT NULL,
    encoding     TEXT,
    stored_size  INTEGER NOT NULL CHECK (stored_size >= 0),
    pack_eligible INTEGER NOT NULL CHECK (pack_eligible IN (0, 1)),
    PRIMARY KEY (blob_hash, store_id)
);

CREATE INDEX IF NOT EXISTS blob_locations_store
    ON blob_locations(store_id, blob_hash);

CREATE TABLE IF NOT EXISTS blob_packs (
    store_id     TEXT NOT NULL REFERENCES blob_stores(store_id),
    pack_id      TEXT NOT NULL,
    entry_count  INTEGER NOT NULL CHECK (entry_count >= 0),
    stored_bytes INTEGER NOT NULL CHECK (stored_bytes >= 0),
    created_at   TEXT NOT NULL,
    scan_hash             TEXT NOT NULL DEFAULT '',
    live_entries          INTEGER NOT NULL DEFAULT 0 CHECK (live_entries >= 0),
    live_stored_bytes     INTEGER NOT NULL DEFAULT 0 CHECK (live_stored_bytes >= 0),
    live_raw_bytes        INTEGER NOT NULL DEFAULT 0 CHECK (live_raw_bytes >= 0),
    max_live_stored_len   INTEGER NOT NULL DEFAULT 0 CHECK (max_live_stored_len >= 0),
    max_live_raw_len      INTEGER NOT NULL DEFAULT 0 CHECK (max_live_raw_len >= 0),
    PRIMARY KEY (store_id, pack_id)
);

CREATE TABLE IF NOT EXISTS blob_pack_entries (
    blob_hash   TEXT NOT NULL,
    store_id    TEXT NOT NULL,
    pack_id     TEXT NOT NULL,
    pack_offset INTEGER NOT NULL CHECK (pack_offset >= 0),
    stored_len  INTEGER NOT NULL CHECK (stored_len >= 0),
    raw_len     INTEGER NOT NULL CHECK (raw_len >= 0),
    flags       INTEGER NOT NULL CHECK (flags BETWEEN 0 AND 255),
    crc32c      INTEGER NOT NULL CHECK (crc32c BETWEEN 0 AND 4294967295),
    PRIMARY KEY (blob_hash, store_id),
    FOREIGN KEY (store_id, pack_id)
        REFERENCES blob_packs(store_id, pack_id) ON DELETE CASCADE
);

CREATE INDEX IF NOT EXISTS blob_pack_entries_pack
    ON blob_pack_entries(store_id, pack_id, blob_hash);
CREATE INDEX IF NOT EXISTS blob_pack_entries_store_hash
    ON blob_pack_entries(store_id, blob_hash);

-- Durable storage work is resumable deployment state. Request and receipt
-- shapes are versioned and validated in Go; SQLite owns only atomic progress
-- and bounded lifecycle bookkeeping.
CREATE TABLE IF NOT EXISTS storage_operations (
    operation_id      TEXT PRIMARY KEY,
    kind              TEXT NOT NULL,
    source_store_id   TEXT REFERENCES blob_stores(store_id) ON DELETE SET NULL,
    request_version   INTEGER NOT NULL CHECK (request_version > 0),
    request_digest    TEXT NOT NULL,
    request_json      TEXT NOT NULL,
    plan_json         TEXT NOT NULL,
    state             TEXT NOT NULL,
    cursor            TEXT NOT NULL DEFAULT '',
    total_objects     INTEGER NOT NULL DEFAULT 0 CHECK (total_objects >= 0),
    completed_objects INTEGER NOT NULL DEFAULT 0 CHECK (completed_objects >= 0),
    copied_objects    INTEGER NOT NULL DEFAULT 0 CHECK (copied_objects >= 0),
    copied_bytes      INTEGER NOT NULL DEFAULT 0 CHECK (copied_bytes >= 0),
    cancel_requested  INTEGER NOT NULL DEFAULT 0 CHECK (cancel_requested IN (0, 1)),
    error             TEXT NOT NULL DEFAULT '',
    receipt_json      TEXT NOT NULL DEFAULT '',
    created_at        TEXT NOT NULL,
    updated_at        TEXT NOT NULL,
    finished_at       TEXT,
    retention_until   TEXT
);

CREATE INDEX IF NOT EXISTS storage_operations_state
    ON storage_operations(state, created_at, operation_id);
CREATE INDEX IF NOT EXISTS storage_operations_retention
    ON storage_operations(retention_until)
    WHERE retention_until IS NOT NULL;
CREATE UNIQUE INDEX IF NOT EXISTS one_active_evacuation_per_store
    ON storage_operations(source_store_id)
    WHERE kind = 'evacuate' AND state IN ('queued', 'running');

CREATE TABLE IF NOT EXISTS storage_operation_stores (
    operation_id TEXT NOT NULL REFERENCES storage_operations(operation_id) ON DELETE CASCADE,
    store_id     TEXT NOT NULL REFERENCES blob_stores(store_id) ON DELETE CASCADE,
    role         TEXT NOT NULL CHECK (role IN ('source', 'destination')),
    PRIMARY KEY (operation_id, store_id)
);

CREATE INDEX IF NOT EXISTS storage_operation_stores_store
    ON storage_operation_stores(store_id, operation_id);

CREATE TABLE IF NOT EXISTS storage_operation_cleanup (
    operation_id  TEXT NOT NULL REFERENCES storage_operations(operation_id) ON DELETE CASCADE,
    store_id      TEXT NOT NULL REFERENCES blob_stores(store_id),
    loose_hash    TEXT NOT NULL DEFAULT '',
    loose_encoding INTEGER NOT NULL DEFAULT 0,
    pack_id       TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (operation_id, store_id, loose_hash, loose_encoding, pack_id)
);

-- GC removes logical membership and records exact loose objects atomically.
-- Physical retirement consumes these rows only after the backend confirms
-- removal, so a transient failure remains retryable after process restart.
CREATE TABLE IF NOT EXISTS gc_loose_retirements (
    store_id       TEXT NOT NULL REFERENCES blob_stores(store_id),
    blob_hash      TEXT NOT NULL,
    loose_encoding INTEGER NOT NULL,
    PRIMARY KEY (store_id, blob_hash, loose_encoding)
);

-- Bounded maintenance reads pack summaries instead of rescanning every mapping.
-- These triggers maintain physical catalog projections only; document liveness
-- remains Go-owned and is expressed by inserting or deleting blobs rows.
CREATE TRIGGER IF NOT EXISTS blob_pack_summary_mapping_insert
AFTER INSERT ON blob_pack_entries
WHEN EXISTS (SELECT 1 FROM blobs WHERE hash=NEW.blob_hash)
BEGIN
    UPDATE blob_packs SET
        scan_hash=CASE WHEN scan_hash='' THEN NEW.blob_hash ELSE scan_hash END,
        live_entries=live_entries+1,
        live_stored_bytes=live_stored_bytes+NEW.stored_len,
        live_raw_bytes=live_raw_bytes+NEW.raw_len,
        max_live_stored_len=MAX(max_live_stored_len, NEW.stored_len),
        max_live_raw_len=MAX(max_live_raw_len, NEW.raw_len)
    WHERE store_id=NEW.store_id AND pack_id=NEW.pack_id;
END;

CREATE TRIGGER IF NOT EXISTS blob_pack_summary_mapping_delete
AFTER DELETE ON blob_pack_entries
WHEN EXISTS (SELECT 1 FROM blobs WHERE hash=OLD.blob_hash)
BEGIN
    UPDATE blob_packs SET
        live_entries=live_entries-1,
        live_stored_bytes=live_stored_bytes-OLD.stored_len,
        live_raw_bytes=live_raw_bytes-OLD.raw_len,
        max_live_stored_len=CASE WHEN max_live_stored_len=OLD.stored_len
            THEN COALESCE((SELECT MAX(i.stored_len) FROM blob_pack_entries i
                JOIN blobs b ON b.hash=i.blob_hash
                WHERE i.store_id=OLD.store_id AND i.pack_id=OLD.pack_id),0)
            ELSE max_live_stored_len END,
        max_live_raw_len=CASE WHEN max_live_raw_len=OLD.raw_len
            THEN COALESCE((SELECT MAX(i.raw_len) FROM blob_pack_entries i
                JOIN blobs b ON b.hash=i.blob_hash
                WHERE i.store_id=OLD.store_id AND i.pack_id=OLD.pack_id),0)
            ELSE max_live_raw_len END
    WHERE store_id=OLD.store_id AND pack_id=OLD.pack_id;
END;

CREATE TRIGGER IF NOT EXISTS blob_pack_summary_mapping_update
AFTER UPDATE ON blob_pack_entries
WHEN EXISTS (SELECT 1 FROM blobs WHERE hash=OLD.blob_hash)
BEGIN
    UPDATE blob_packs SET
        live_entries=live_entries-1,
        live_stored_bytes=live_stored_bytes-OLD.stored_len,
        live_raw_bytes=live_raw_bytes-OLD.raw_len,
        max_live_stored_len=COALESCE((SELECT MAX(i.stored_len) FROM blob_pack_entries i
            JOIN blobs b ON b.hash=i.blob_hash
            WHERE i.store_id=OLD.store_id AND i.pack_id=OLD.pack_id),0),
        max_live_raw_len=COALESCE((SELECT MAX(i.raw_len) FROM blob_pack_entries i
            JOIN blobs b ON b.hash=i.blob_hash
            WHERE i.store_id=OLD.store_id AND i.pack_id=OLD.pack_id),0)
    WHERE store_id=OLD.store_id AND pack_id=OLD.pack_id;
    UPDATE blob_packs SET
        scan_hash=CASE WHEN scan_hash='' THEN NEW.blob_hash ELSE scan_hash END,
        live_entries=live_entries+1,
        live_stored_bytes=live_stored_bytes+NEW.stored_len,
        live_raw_bytes=live_raw_bytes+NEW.raw_len,
        max_live_stored_len=MAX(max_live_stored_len, NEW.stored_len),
        max_live_raw_len=MAX(max_live_raw_len, NEW.raw_len)
    WHERE store_id=NEW.store_id AND pack_id=NEW.pack_id;
END;

CREATE TRIGGER IF NOT EXISTS blob_pack_summary_blob_delete
AFTER DELETE ON blobs
WHEN EXISTS (SELECT 1 FROM blob_pack_entries WHERE blob_hash=OLD.hash)
BEGIN
    UPDATE blob_packs SET
        live_entries=live_entries-1,
        live_stored_bytes=live_stored_bytes-(
            SELECT stored_len FROM blob_pack_entries
            WHERE blob_hash=OLD.hash AND store_id=blob_packs.store_id
        ),
        live_raw_bytes=live_raw_bytes-(
            SELECT raw_len FROM blob_pack_entries
            WHERE blob_hash=OLD.hash AND store_id=blob_packs.store_id
        ),
        max_live_stored_len=COALESCE((SELECT MAX(i.stored_len) FROM blob_pack_entries i
            JOIN blobs b ON b.hash=i.blob_hash
            WHERE i.store_id=blob_packs.store_id AND i.pack_id=blob_packs.pack_id),0),
        max_live_raw_len=COALESCE((SELECT MAX(i.raw_len) FROM blob_pack_entries i
            JOIN blobs b ON b.hash=i.blob_hash
            WHERE i.store_id=blob_packs.store_id AND i.pack_id=blob_packs.pack_id),0)
    WHERE EXISTS (
        SELECT 1 FROM blob_pack_entries i
        WHERE i.blob_hash=OLD.hash
          AND i.store_id=blob_packs.store_id
          AND i.pack_id=blob_packs.pack_id
    );
END;

CREATE TRIGGER IF NOT EXISTS blob_pack_summary_blob_insert
AFTER INSERT ON blobs
WHEN EXISTS (SELECT 1 FROM blob_pack_entries WHERE blob_hash=NEW.hash)
BEGIN
    UPDATE blob_packs SET
        live_entries=live_entries+1,
        live_stored_bytes=live_stored_bytes+(
            SELECT stored_len FROM blob_pack_entries
            WHERE blob_hash=NEW.hash AND store_id=blob_packs.store_id
        ),
        live_raw_bytes=live_raw_bytes+(
            SELECT raw_len FROM blob_pack_entries
            WHERE blob_hash=NEW.hash AND store_id=blob_packs.store_id
        ),
        max_live_stored_len=MAX(max_live_stored_len,
            (SELECT stored_len FROM blob_pack_entries
             WHERE blob_hash=NEW.hash AND store_id=blob_packs.store_id)),
        max_live_raw_len=MAX(max_live_raw_len,
            (SELECT raw_len FROM blob_pack_entries
             WHERE blob_hash=NEW.hash AND store_id=blob_packs.store_id))
    WHERE EXISTS (
        SELECT 1 FROM blob_pack_entries i
        WHERE i.blob_hash=NEW.hash
          AND i.store_id=blob_packs.store_id
          AND i.pack_id=blob_packs.pack_id
    );
END;

CREATE INDEX IF NOT EXISTS blob_packs_dead_scan
ON blob_packs(store_id, scan_hash, pack_id) WHERE live_entries=0;
CREATE INDEX IF NOT EXISTS blob_packs_live_scan
ON blob_packs(store_id, scan_hash, pack_id) WHERE live_entries>0;

-- A file node is stable document identity; immutable content-version rows are
-- its byte history. Random UUIDv4 identities remain safe across JSONL
-- round-trips and pruning because they are never allocator-derived or reused.
CREATE TABLE IF NOT EXISTS content_versions (
    version_id              TEXT PRIMARY KEY,
    node_id                 INTEGER NOT NULL REFERENCES nodes(id) ON DELETE CASCADE,
    blob_hash               TEXT NOT NULL REFERENCES blobs(hash),
    size                    INTEGER NOT NULL CHECK (size >= 0),
    mime_type               TEXT,
    recorded_at             TEXT NOT NULL,
    node_revision           INTEGER NOT NULL CHECK (node_revision > 0),
    introduced_operation_id TEXT NOT NULL,
    transition_kind         TEXT NOT NULL
        CHECK (transition_kind IN ('content_create', 'content_replace', 'content_revert')),
    source_version_id       TEXT REFERENCES content_versions(version_id)
        DEFERRABLE INITIALLY DEFERRED,
    UNIQUE (node_id, node_revision),
    UNIQUE (node_id, introduced_operation_id),
    UNIQUE (node_id, version_id),
    CHECK ((transition_kind = 'content_create') = (node_revision = 1)),
    CHECK ((transition_kind = 'content_revert') = (source_version_id IS NOT NULL))
);

CREATE INDEX IF NOT EXISTS content_versions_node
    ON content_versions(node_id, node_revision DESC);
CREATE INDEX IF NOT EXISTS content_versions_blob ON content_versions(blob_hash);
-- Avoid scanning version history when resolving deferred references on insert.
CREATE INDEX IF NOT EXISTS content_versions_source ON content_versions(source_version_id)
    WHERE source_version_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS content_versions_photo_size ON content_versions(printf('%020d',size));
CREATE INDEX IF NOT EXISTS content_versions_photo_media_type ON content_versions(substr(COALESCE(mime_type,''),1,1024));

-- Media source authority separates an immutable recording identity and its
-- exact revisions from each caller's independently revocable occurrence.
CREATE TABLE IF NOT EXISTS media_sources (
    source_id       TEXT PRIMARY KEY,
    kind            TEXT NOT NULL,
    provider        TEXT NOT NULL,
    origin_scope    TEXT NOT NULL,
    identity_sha256 TEXT NOT NULL UNIQUE,
    created_at      TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS media_source_versions (
    source_version_id  TEXT PRIMARY KEY,
    source_id          TEXT NOT NULL REFERENCES media_sources(source_id),
    revision           INTEGER NOT NULL,
    content_version_id TEXT NOT NULL REFERENCES content_versions(version_id),
    capture_json       TEXT NOT NULL,
    created_at         TEXT NOT NULL,
    UNIQUE (source_id, revision)
);

CREATE TABLE IF NOT EXISTS media_occurrences (
    occurrence_id         TEXT PRIMARY KEY,
    source_id             TEXT NOT NULL REFERENCES media_sources(source_id),
    source_version_id     TEXT REFERENCES media_source_versions(source_version_id),
    caller_principal      TEXT NOT NULL,
    caller_occurrence_ref TEXT NOT NULL,
    caller_revision       TEXT NOT NULL,
    caller_filename       TEXT NOT NULL,
    caller_person_ref     TEXT NOT NULL,
    speaker_label         TEXT NOT NULL,
    message_json          TEXT NOT NULL,
    visible               INTEGER NOT NULL,
    first_seen_at         TEXT NOT NULL,
    revoked_at            TEXT,
    UNIQUE (caller_principal, caller_occurrence_ref, caller_revision)
);

CREATE TABLE IF NOT EXISTS media_input_artifacts (
    input_id           TEXT PRIMARY KEY,
    occurrence_id      TEXT NOT NULL REFERENCES media_occurrences(occurrence_id),
    source_id          TEXT NOT NULL REFERENCES media_sources(source_id),
    source_version_id  TEXT REFERENCES media_source_versions(source_version_id),
    content_version_id TEXT NOT NULL REFERENCES content_versions(version_id),
    kind               TEXT NOT NULL,
    origin             TEXT NOT NULL,
    provider           TEXT NOT NULL,
    language           TEXT NOT NULL,
    input_sha256       TEXT NOT NULL,
    created_at         TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS media_operations (
    operation_id  TEXT PRIMARY KEY,
    principal     TEXT NOT NULL,
    verb          TEXT NOT NULL,
    request_sha256 TEXT NOT NULL,
    source_id     TEXT REFERENCES media_sources(source_id),
    receipt_json  TEXT NOT NULL,
    created_at    TEXT NOT NULL,
    updated_at    TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS media_versions_content
    ON media_source_versions(content_version_id, source_id);
CREATE INDEX IF NOT EXISTS media_occurrences_principal
    ON media_occurrences(caller_principal, visible, source_id, occurrence_id);
CREATE INDEX IF NOT EXISTS media_occurrences_source
    ON media_occurrences(source_id, visible, caller_principal, occurrence_id);
CREATE INDEX IF NOT EXISTS media_operations_source_admission
    ON media_operations(principal, source_id, created_at);
CREATE INDEX IF NOT EXISTS media_input_artifacts_version
    ON media_input_artifacts(content_version_id);

CREATE TRIGGER IF NOT EXISTS media_sources_immutable_update
BEFORE UPDATE ON media_sources BEGIN
    SELECT RAISE(ABORT, 'media source records are immutable');
END;

CREATE TRIGGER IF NOT EXISTS media_source_versions_immutable_update
BEFORE UPDATE ON media_source_versions BEGIN
    SELECT RAISE(ABORT, 'media source version records are immutable');
END;

CREATE TRIGGER IF NOT EXISTS media_input_artifacts_immutable_update
BEFORE UPDATE ON media_input_artifacts BEGIN
    SELECT RAISE(ABORT, 'media input artifact records are immutable');
END;

-- Visual previews are immutable exact-version derivatives selected by a small
-- mutable head. The content version owns their lifecycle; deleting the version
-- removes its preview catalog, after which ordinary blob GC may reclaim bytes
-- no other version or derivative retains.
CREATE TABLE IF NOT EXISTS visual_preview_generations (
    generation_id         TEXT PRIMARY KEY,
    vault_uid             TEXT NOT NULL REFERENCES vault_metadata(vault_uid),
    content_version_id    TEXT NOT NULL REFERENCES content_versions(version_id) ON DELETE CASCADE,
    source_sha256         TEXT NOT NULL REFERENCES blobs(hash),
    contract_version      TEXT NOT NULL,
    recipe_fingerprint    TEXT NOT NULL,
    canonical_result      BLOB NOT NULL
        CHECK (length(canonical_result) BETWEEN 2 AND 65536),
    checksum              TEXT NOT NULL,
    state                 TEXT NOT NULL,
    output_blob_hash      TEXT REFERENCES blobs(hash),
    output_size           INTEGER,
    output_media_type     TEXT,
    output_width          INTEGER,
    output_height         INTEGER,
    failure_code          TEXT,
    failure_detail        TEXT,
    created_at            TEXT NOT NULL,
    UNIQUE (content_version_id, recipe_fingerprint),
    UNIQUE (content_version_id, generation_id)
);
CREATE INDEX IF NOT EXISTS visual_preview_generations_source ON visual_preview_generations(source_sha256);

CREATE INDEX IF NOT EXISTS visual_preview_generations_output
    ON visual_preview_generations(output_blob_hash, generation_id)
    WHERE output_blob_hash IS NOT NULL;

-- Photo description backfill walks the ready previews of one recipe in version order.
CREATE INDEX IF NOT EXISTS visual_preview_generations_ready
    ON visual_preview_generations(recipe_fingerprint, content_version_id) WHERE state='ready';

CREATE TABLE IF NOT EXISTS visual_preview_heads (
    content_version_id TEXT PRIMARY KEY REFERENCES content_versions(version_id) ON DELETE CASCADE,
    generation_id      TEXT NOT NULL UNIQUE,
    published_at       TEXT NOT NULL,
    FOREIGN KEY (content_version_id, generation_id)
        REFERENCES visual_preview_generations(content_version_id, generation_id) ON DELETE CASCADE
);

CREATE TRIGGER IF NOT EXISTS visual_preview_generations_immutable_update
BEFORE UPDATE ON visual_preview_generations BEGIN
    SELECT RAISE(ABORT, 'visual preview generation records are immutable');
END;

CREATE TABLE IF NOT EXISTS ingests (
    id          TEXT PRIMARY KEY NOT NULL,
    started_at  TEXT NOT NULL,
    source_kind TEXT NOT NULL,
    source_desc TEXT NOT NULL
);

-- Mutable collection labels are separate from immutable ingest identity.
-- A cleared label retains its row so optimistic-concurrency fences never reset.
CREATE TABLE IF NOT EXISTS collection_labels (
    ingest_id  TEXT PRIMARY KEY REFERENCES ingests(id),
    label      TEXT UNIQUE,
    revision   INTEGER NOT NULL CHECK (revision >= 1),
    updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS provenance (
    identity       TEXT PRIMARY KEY NOT NULL,
    node_id        INTEGER NOT NULL REFERENCES nodes(id) ON DELETE CASCADE,
    ingest_id      TEXT NOT NULL REFERENCES ingests(id),
    original_path  TEXT NOT NULL,
    original_mtime TEXT,
    supersedes     TEXT REFERENCES provenance(identity)
        DEFERRABLE INITIALLY DEFERRED
);

CREATE INDEX IF NOT EXISTS provenance_ingest ON provenance(ingest_id, node_id);
CREATE INDEX IF NOT EXISTS provenance_node ON provenance(node_id);
CREATE INDEX IF NOT EXISTS provenance_source_path ON provenance(original_path);
CREATE UNIQUE INDEX IF NOT EXISTS provenance_direct_successor
    ON provenance(supersedes) WHERE supersedes IS NOT NULL;

-- A watched source has two independent identities: the stable document node
-- and the last source bytes the watcher accepted. Keeping this small cursor
-- separate from provenance prevents an unchanged source from overwriting a
-- later manual edit after daemon restart. The primary key is the hot restart
-- lookup; policy decisions remain in Go.
CREATE TABLE IF NOT EXISTS watch_sources (
    watch_name TEXT NOT NULL,
    source_ref TEXT NOT NULL,
    node_id    INTEGER NOT NULL UNIQUE REFERENCES nodes(id) ON DELETE CASCADE,
    blob_hash  TEXT NOT NULL,
    size       INTEGER NOT NULL CHECK (size >= 0),
    pending_version_id TEXT,
    PRIMARY KEY (watch_name, source_ref)
) WITHOUT ROWID;

-- Operational presence observations are intentionally absent from metadata-v1.
CREATE TABLE IF NOT EXISTS watch_source_absences (
    watch_name   TEXT NOT NULL,
    source_ref   TEXT NOT NULL,
    absent_since TEXT NOT NULL,
    PRIMARY KEY (watch_name, source_ref),
    FOREIGN KEY (watch_name, source_ref) REFERENCES watch_sources(watch_name, source_ref)
        ON UPDATE CASCADE ON DELETE CASCADE
) WITHOUT ROWID;

-- A pushed source remembers its last accepted digest independently of its
-- prunable content-version history. Each source owns its node. The digest is
-- identity evidence, not a physical-byte reference; pruning can release the
-- old source bytes.
CREATE TABLE IF NOT EXISTS push_sources (
    push_name          TEXT NOT NULL,
    source_ref         TEXT NOT NULL,
    node_id            INTEGER NOT NULL UNIQUE REFERENCES nodes(id) ON DELETE CASCADE,
    provenance_identity TEXT NOT NULL UNIQUE REFERENCES provenance(identity) ON DELETE CASCADE,
    blob_hash          TEXT NOT NULL,
    size               INTEGER NOT NULL CHECK (size >= 0),
    accepted_at        TEXT NOT NULL,
    PRIMARY KEY (push_name, source_ref)
) WITHOUT ROWID;

-- Ingest and provenance facts are append-only authority. Corrections add a
-- new provenance fact linked through supersedes; they never rewrite history.
CREATE TRIGGER IF NOT EXISTS ingests_immutable_update
BEFORE UPDATE ON ingests BEGIN
    SELECT RAISE(ABORT, 'ingest records are immutable');
END;

CREATE TRIGGER IF NOT EXISTS provenance_immutable_update
BEFORE UPDATE ON provenance BEGIN
    SELECT RAISE(ABORT, 'provenance records are immutable');
END;

CREATE TRIGGER IF NOT EXISTS provenance_same_node_insert
BEFORE INSERT ON provenance
WHEN NEW.supersedes IS NOT NULL AND EXISTS (
    SELECT 1 FROM provenance prior
    WHERE prior.identity = NEW.supersedes AND prior.node_id != NEW.node_id
) BEGIN
    SELECT RAISE(ABORT, 'provenance supersession must stay on one node');
END;

-- Processing consent is scoped to a random local incarnation. The pointer is
-- deliberately not backup authority: a restored database keeps the imported
-- grant history while the fresh restore target retains its own incarnation.
CREATE TABLE IF NOT EXISTS processing_incarnations (
    incarnation_id TEXT PRIMARY KEY,
    created_at     TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS current_processing_incarnation (
    singleton      INTEGER PRIMARY KEY CHECK (singleton = 1),
    incarnation_id TEXT NOT NULL UNIQUE REFERENCES processing_incarnations(incarnation_id)
);

CREATE TRIGGER IF NOT EXISTS current_processing_incarnation_immutable_update
BEFORE UPDATE ON current_processing_incarnation BEGIN
    SELECT RAISE(ABORT, 'current processing incarnation is immutable');
END;

CREATE TRIGGER IF NOT EXISTS current_processing_incarnation_immutable_delete
BEFORE DELETE ON current_processing_incarnation BEGIN
    SELECT RAISE(ABORT, 'current processing incarnation is immutable');
END;

CREATE TABLE IF NOT EXISTS processing_consent_grants (
    grant_id                  TEXT PRIMARY KEY,
    consent_set_id            TEXT NOT NULL,
    vault_uid                 TEXT NOT NULL REFERENCES vault_metadata(vault_uid),
    incarnation_id            TEXT NOT NULL REFERENCES processing_incarnations(incarnation_id),
    principal                 TEXT NOT NULL,
    scope                     TEXT NOT NULL,
    profile_fingerprint       TEXT NOT NULL,
    disclosure_fingerprint    TEXT NOT NULL,
    input_classes_json        TEXT NOT NULL,
    retained_classes_json     TEXT NOT NULL,
    revocation_fence          INTEGER NOT NULL CHECK (revocation_fence >= 0),
    issued_at                 TEXT NOT NULL,
    expires_at                TEXT
);

CREATE INDEX IF NOT EXISTS processing_consent_grants_authority
    ON processing_consent_grants(
        vault_uid, incarnation_id, principal, scope, profile_fingerprint,
        disclosure_fingerprint, input_classes_json, retained_classes_json,
        issued_at, grant_id
    );

CREATE INDEX IF NOT EXISTS processing_consent_grants_set
    ON processing_consent_grants(consent_set_id, grant_id);

CREATE TABLE IF NOT EXISTS processing_consent_revocations (
    revocation_id  TEXT PRIMARY KEY,
    vault_uid      TEXT NOT NULL REFERENCES vault_metadata(vault_uid),
    incarnation_id TEXT NOT NULL REFERENCES processing_incarnations(incarnation_id),
    principal      TEXT NOT NULL,
    scope          TEXT NOT NULL,
    fence          INTEGER NOT NULL CHECK (fence > 0),
    revoked_at     TEXT NOT NULL,
    UNIQUE (vault_uid, incarnation_id, principal, scope, fence)
);

CREATE INDEX IF NOT EXISTS processing_consent_revocations_scope
    ON processing_consent_revocations(
        vault_uid, incarnation_id, principal, scope, fence
    );

CREATE TRIGGER IF NOT EXISTS processing_incarnations_immutable_update
BEFORE UPDATE ON processing_incarnations BEGIN
    SELECT RAISE(ABORT, 'processing incarnation records are immutable');
END;

CREATE TRIGGER IF NOT EXISTS processing_incarnations_immutable_delete
BEFORE DELETE ON processing_incarnations BEGIN
    SELECT RAISE(ABORT, 'processing incarnation records are immutable');
END;

CREATE TRIGGER IF NOT EXISTS processing_consent_grants_immutable_update
BEFORE UPDATE ON processing_consent_grants BEGIN
    SELECT RAISE(ABORT, 'processing consent grant records are immutable');
END;

CREATE TRIGGER IF NOT EXISTS processing_consent_grants_immutable_delete
BEFORE DELETE ON processing_consent_grants BEGIN
    SELECT RAISE(ABORT, 'processing consent grant records are immutable');
END;

CREATE TRIGGER IF NOT EXISTS processing_consent_revocations_immutable_update
BEFORE UPDATE ON processing_consent_revocations BEGIN
    SELECT RAISE(ABORT, 'processing consent revocation records are immutable');
END;

CREATE TRIGGER IF NOT EXISTS processing_consent_revocations_immutable_delete
BEFORE DELETE ON processing_consent_revocations BEGIN
    SELECT RAISE(ABORT, 'processing consent revocation records are immutable');
END;

-- Processing profiles are immutable canonical policy snapshots. Rendition
-- builds deliberately reference only their rendition/evidence components;
-- embedding-only profile fields never enter build identity.
CREATE TABLE IF NOT EXISTS processing_profiles (
    profile_fingerprint               TEXT PRIMARY KEY,
    canonical_profile                 TEXT NOT NULL,
    rendition_request_fingerprint     TEXT NOT NULL,
    evidence_lexical_fingerprint      TEXT NOT NULL,
    retention_disclosure_fingerprint  TEXT NOT NULL,
    attachment_policy_fingerprint     TEXT NOT NULL,
    consent_fingerprint               TEXT NOT NULL,
    rendition_disclosure_fingerprint  TEXT NOT NULL,
    trust_boundary                    TEXT NOT NULL
);

-- A completed rendition build is vault-local immutable authority. Shared build
-- IDs cover source bytes, policies, and the exact rendition execution identity;
-- attachments carry the full profile.
CREATE TABLE IF NOT EXISTS rendition_builds (
    build_id                             TEXT PRIMARY KEY,
    vault_uid                            TEXT NOT NULL REFERENCES vault_metadata(vault_uid),
    source_sha256                        TEXT NOT NULL REFERENCES blobs(hash),
    rendition_request_fingerprint        TEXT NOT NULL,
    evidence_lexical_fingerprint         TEXT NOT NULL,
    captured_artifact_policy_fingerprint TEXT NOT NULL,
    captured_artifact_policy_json        TEXT NOT NULL,
    authorization_checksum               TEXT NOT NULL,
    provider_operation_id                TEXT NOT NULL,
    provider_receipt_json                 TEXT NOT NULL,
    evidence_checksum                    TEXT NOT NULL,
    rendition_checksum                   TEXT NOT NULL,
    markdown_checksum                    TEXT NOT NULL,
    completeness                         TEXT NOT NULL,
    partial_success                      INTEGER NOT NULL CHECK (partial_success IN (0, 1)),
    truncated                            INTEGER NOT NULL CHECK (truncated IN (0, 1)),
    warnings_json                        TEXT NOT NULL,
    completed_at                         TEXT NOT NULL,
    declared_artifact_count              INTEGER NOT NULL
        CHECK (declared_artifact_count >= 0),
    unit_count                           INTEGER NOT NULL
        CHECK (unit_count >= 0),
    lexical_segment_count                INTEGER NOT NULL
        CHECK (lexical_segment_count >= 0),
    UNIQUE (vault_uid, build_id)
);

CREATE INDEX IF NOT EXISTS rendition_builds_source
    ON rendition_builds(source_sha256, build_id);

CREATE TABLE IF NOT EXISTS rendition_artifacts (
    build_id    TEXT NOT NULL REFERENCES rendition_builds(build_id),
    artifact_id TEXT NOT NULL,
    role        TEXT NOT NULL,
    blob_hash   TEXT NOT NULL REFERENCES blobs(hash),
    size        INTEGER NOT NULL CHECK (size >= 0),
    checksum    TEXT NOT NULL,
    PRIMARY KEY (build_id, artifact_id)
);

CREATE INDEX IF NOT EXISTS rendition_artifacts_blob
    ON rendition_artifacts(blob_hash, build_id);

CREATE TABLE IF NOT EXISTS rendition_units (
    build_id          TEXT NOT NULL REFERENCES rendition_builds(build_id),
    unit_id           TEXT NOT NULL,
    evidence_unit_id  TEXT NOT NULL,
    unit_order        INTEGER NOT NULL CHECK (unit_order >= 0),
    checksum          TEXT NOT NULL,
    heading_path_json TEXT NOT NULL,
    locator_json      TEXT NOT NULL,
    PRIMARY KEY (build_id, unit_id),
    UNIQUE (build_id, unit_order)
);

CREATE TABLE IF NOT EXISTS rendition_lexical_segments (
    build_id     TEXT NOT NULL,
    segment_id   TEXT NOT NULL,
    unit_id      TEXT NOT NULL,
    segment_order INTEGER NOT NULL CHECK (segment_order >= 0),
    char_start   INTEGER NOT NULL CHECK (char_start >= 0),
    char_end     INTEGER NOT NULL CHECK (char_end >= char_start),
    checksum     TEXT NOT NULL,
    text         TEXT NOT NULL,
    PRIMARY KEY (build_id, segment_id),
    UNIQUE (build_id, segment_order),
    FOREIGN KEY (build_id, unit_id)
        REFERENCES rendition_units(build_id, unit_id)
);

-- Attachments own version-specific visibility, profile, retention,
-- disclosure, and consent identity. Reusing a build creates a new attachment;
-- it never grants authority inherited from another content version.
CREATE TABLE IF NOT EXISTS rendition_attachments (
    attachment_id                    TEXT PRIMARY KEY,
    vault_uid                        TEXT NOT NULL,
    content_version_id               TEXT NOT NULL REFERENCES content_versions(version_id) ON DELETE CASCADE,
    build_id                          TEXT NOT NULL,
    profile_fingerprint               TEXT NOT NULL REFERENCES processing_profiles(profile_fingerprint),
    retention_disclosure_fingerprint  TEXT NOT NULL,
    attachment_policy_fingerprint     TEXT NOT NULL,
    consent_fingerprint               TEXT NOT NULL,
    rendition_disclosure_fingerprint  TEXT NOT NULL,
    trust_boundary                    TEXT NOT NULL,
    attached_at                       TEXT NOT NULL,
    FOREIGN KEY (vault_uid, build_id)
        REFERENCES rendition_builds(vault_uid, build_id),
    UNIQUE (content_version_id, profile_fingerprint, attachment_id),
    UNIQUE (content_version_id, profile_fingerprint, build_id)
);

CREATE INDEX IF NOT EXISTS rendition_attachments_build ON rendition_attachments(build_id, content_version_id);

-- A head can resolve only through the exact attachment at its version/profile
-- key. Updating this small pointer is the sole rendition activation mutation.
CREATE TABLE IF NOT EXISTS rendition_heads (
    content_version_id          TEXT NOT NULL,
    profile_fingerprint         TEXT NOT NULL,
    attachment_id               TEXT NOT NULL,
    published_at                TEXT NOT NULL,
    PRIMARY KEY (content_version_id, profile_fingerprint),
    FOREIGN KEY (content_version_id, profile_fingerprint, attachment_id)
        REFERENCES rendition_attachments(
            content_version_id, profile_fingerprint, attachment_id
        ) ON DELETE CASCADE
);

-- Embedding authority is normalized into immutable identities. Rendered text
-- and vector bytes remain in bounded derivative payloads; SQLite retains only
-- checksums, membership, activation pointers, and provider-neutral failures.
CREATE TABLE IF NOT EXISTS embedding_vector_spaces (
    vector_space_id          TEXT PRIMARY KEY,
    contract_version         TEXT NOT NULL,
    descriptor_json          BLOB NOT NULL CHECK (length(descriptor_json) > 0),
    provider_descriptor      TEXT NOT NULL CHECK (length(CAST(provider_descriptor AS BLOB)) > 0),
    provider_revision        TEXT NOT NULL CHECK (length(CAST(provider_revision AS BLOB)) > 0),
    descriptor_fingerprint   TEXT NOT NULL,
    compatibility_id         TEXT NOT NULL CHECK (length(CAST(compatibility_id AS BLOB)) > 0),
    dimensions               INTEGER NOT NULL CHECK (dimensions > 0),
    metric                   TEXT NOT NULL CHECK (length(CAST(metric AS BLOB)) > 0),
    normalization            TEXT NOT NULL CHECK (length(CAST(normalization AS BLOB)) > 0),
    scalar_encoding          TEXT NOT NULL CHECK (length(CAST(scalar_encoding AS BLOB)) > 0),
    document_formatter       TEXT NOT NULL CHECK (length(CAST(document_formatter AS BLOB)) > 0),
    query_formatter          TEXT NOT NULL CHECK (length(CAST(query_formatter AS BLOB)) > 0),
    model_input_fingerprint  TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS embedding_input_generations (
    generation_id                  TEXT PRIMARY KEY,
    generation_blob_hash           TEXT REFERENCES blobs(hash),
    generation_encoded_size        INTEGER NOT NULL,
    generation_checksum            TEXT NOT NULL,
    source_version_id              TEXT NOT NULL,
    profile_fingerprint            TEXT NOT NULL REFERENCES processing_profiles(profile_fingerprint),
    evidence_fingerprint           TEXT NOT NULL,
    tokenizer_fingerprint          TEXT NOT NULL,
    chunk_policy_fingerprint       TEXT NOT NULL,
    formatter_fingerprint          TEXT NOT NULL,
    attachment_context_fingerprint TEXT NOT NULL,
    attachment_id                  TEXT,
    input_count                    INTEGER NOT NULL CHECK (input_count > 0),
    created_at                     TEXT NOT NULL,
    admission_origin               TEXT NOT NULL DEFAULT '',
    CHECK (attachment_context_fingerprint = '' OR attachment_id IS NOT NULL),
    CHECK ((generation_blob_hash IS NULL AND generation_encoded_size = 0)
        OR (generation_blob_hash IS NOT NULL AND generation_encoded_size > 0))
);
CREATE INDEX IF NOT EXISTS embedding_input_generations_blob ON embedding_input_generations(generation_blob_hash);

-- Embedding jobs are rebuildable operational state. Immutable input
-- generations, vector spaces, consent grants, failures, and published heads
-- remain the portable authority; this table only resumes bounded execution.
CREATE TABLE IF NOT EXISTS embedding_jobs (
    job_id              TEXT PRIMARY KEY,
    vault_uid           TEXT NOT NULL,
    content_version_id  TEXT NOT NULL REFERENCES content_versions(version_id) ON DELETE CASCADE,
    profile_fingerprint TEXT NOT NULL REFERENCES processing_profiles(profile_fingerprint),
    binding_id          TEXT NOT NULL,
    input_kind          TEXT NOT NULL,
    generation_id       TEXT NOT NULL REFERENCES embedding_input_generations(generation_id) ON DELETE CASCADE,
    vector_space_id     TEXT NOT NULL REFERENCES embedding_vector_spaces(vector_space_id) ON DELETE CASCADE,
    principal           TEXT NOT NULL,
    scope               TEXT NOT NULL,
    authorization_grant_id TEXT NOT NULL,
    authorization_incarnation_id TEXT NOT NULL,
    authorization_revocation_fence INTEGER NOT NULL,
    state               TEXT NOT NULL,
    claim_owner         TEXT,
    claim_epoch         INTEGER NOT NULL DEFAULT 0 CHECK (claim_epoch >= 0),
    claim_count         INTEGER NOT NULL DEFAULT 0,
    lease_expires_at    TEXT,
    available_at        TEXT NOT NULL,
    failure_code        TEXT,
    receipt_json        TEXT,
    created_at          TEXT NOT NULL,
    updated_at          TEXT NOT NULL,
    UNIQUE (content_version_id,profile_fingerprint,binding_id,input_kind,generation_id,
            authorization_grant_id,authorization_incarnation_id,authorization_revocation_fence)
);

CREATE INDEX IF NOT EXISTS embedding_jobs_ready
    ON embedding_jobs(state,available_at,job_id);

CREATE INDEX IF NOT EXISTS embedding_jobs_failure_state
    ON embedding_jobs(vector_space_id,failure_code,state,available_at,job_id);

CREATE INDEX IF NOT EXISTS embedding_jobs_vector_state_ready
    ON embedding_jobs(vector_space_id,state,available_at,job_id);

CREATE INDEX IF NOT EXISTS embedding_jobs_generation
    ON embedding_jobs(generation_id);

CREATE INDEX IF NOT EXISTS embedding_jobs_vector_space
    ON embedding_jobs(vector_space_id);

CREATE TABLE IF NOT EXISTS embedding_generation_inputs (
    generation_id     TEXT NOT NULL REFERENCES embedding_input_generations(generation_id) ON DELETE CASCADE,
    input_id          TEXT NOT NULL CHECK (length(CAST(input_id AS BLOB)) > 0),
    input_order       INTEGER NOT NULL CHECK (input_order >= 0),
    rendered_checksum TEXT NOT NULL,
    PRIMARY KEY (generation_id, input_id),
    UNIQUE (generation_id, input_order)
);

CREATE INDEX IF NOT EXISTS embedding_generation_inputs_checksum ON embedding_generation_inputs(rendered_checksum, input_order, generation_id);

CREATE TABLE IF NOT EXISTS embedding_explicit_requests (
    generation_id TEXT NOT NULL REFERENCES embedding_input_generations(generation_id) ON DELETE CASCADE,
    binding_id    TEXT NOT NULL,
    PRIMARY KEY (generation_id, binding_id)
);

CREATE TABLE IF NOT EXISTS embedding_vector_sets (
    vector_set_id      TEXT PRIMARY KEY,
    contract_version   TEXT NOT NULL,
    vector_space_id    TEXT NOT NULL REFERENCES embedding_vector_spaces(vector_space_id),
    payload_blob_hash  TEXT NOT NULL REFERENCES blobs(hash),
    payload_size       INTEGER NOT NULL CHECK (payload_size > 0),
    payload_checksum   TEXT NOT NULL,
    manifest_checksum  TEXT NOT NULL,
    row_count          INTEGER NOT NULL CHECK (row_count > 0),
    dimensions         INTEGER NOT NULL CHECK (dimensions > 0)
);

CREATE TABLE IF NOT EXISTS embedding_vector_rows (
    vector_set_id  TEXT NOT NULL REFERENCES embedding_vector_sets(vector_set_id) ON DELETE CASCADE,
    row_id         TEXT NOT NULL CHECK (length(CAST(row_id AS BLOB)) > 0),
    row_order      INTEGER NOT NULL CHECK (row_order >= 0),
    input_id       TEXT NOT NULL CHECK (length(CAST(input_id AS BLOB)) > 0),
    dimensions     INTEGER NOT NULL CHECK (dimensions > 0),
    checksum       TEXT NOT NULL,
    PRIMARY KEY (vector_set_id, row_id),
    UNIQUE (vector_set_id, row_order),
    UNIQUE (vector_set_id, input_id)
);

CREATE INDEX IF NOT EXISTS embedding_vector_sets_payload
    ON embedding_vector_sets(payload_blob_hash, vector_set_id);

CREATE TABLE IF NOT EXISTS embedding_sets (
    embedding_set_id             TEXT PRIMARY KEY,
    vault_uid                    TEXT NOT NULL REFERENCES vault_metadata(vault_uid),
    binding_id                   TEXT NOT NULL CHECK (length(CAST(binding_id AS BLOB)) > 0),
    input_kind                   TEXT NOT NULL,
    content_version_id           TEXT NOT NULL REFERENCES content_versions(version_id),
    profile_fingerprint          TEXT NOT NULL REFERENCES processing_profiles(profile_fingerprint),
    embedding_input_fingerprint  TEXT NOT NULL,
    vector_space_id              TEXT NOT NULL REFERENCES embedding_vector_spaces(vector_space_id),
    input_generation_id          TEXT NOT NULL REFERENCES embedding_input_generations(generation_id),
    vector_set_id                TEXT NOT NULL REFERENCES embedding_vector_sets(vector_set_id),
    created_at                   TEXT NOT NULL,
    UNIQUE (vault_uid, content_version_id, binding_id, input_kind,
            vector_space_id, input_generation_id, vector_set_id)
);

CREATE INDEX IF NOT EXISTS embedding_sets_content_version
    ON embedding_sets(content_version_id, embedding_set_id);
CREATE INDEX IF NOT EXISTS embedding_sets_input_generation
    ON embedding_sets(input_generation_id, embedding_set_id);
CREATE INDEX IF NOT EXISTS embedding_sets_vector_set
    ON embedding_sets(vector_set_id, embedding_set_id);
CREATE INDEX IF NOT EXISTS embedding_sets_vector_space
    ON embedding_sets(vector_space_id, embedding_set_id);

CREATE TABLE IF NOT EXISTS embedding_heads (
    content_version_id   TEXT NOT NULL,
    binding_id           TEXT NOT NULL,
    input_kind           TEXT NOT NULL,
    embedding_set_id     TEXT NOT NULL REFERENCES embedding_sets(embedding_set_id),
    vector_space_id      TEXT NOT NULL REFERENCES embedding_vector_spaces(vector_space_id),
    profile_fingerprint  TEXT NOT NULL REFERENCES processing_profiles(profile_fingerprint),
    published_at         TEXT NOT NULL,
    fencing_token        INTEGER NOT NULL,
    PRIMARY KEY (content_version_id, profile_fingerprint, binding_id, input_kind)
);

CREATE INDEX IF NOT EXISTS embedding_heads_set
    ON embedding_heads(embedding_set_id);

CREATE TABLE IF NOT EXISTS embedding_failures (
    content_version_id   TEXT NOT NULL REFERENCES content_versions(version_id) ON DELETE CASCADE,
    profile_fingerprint  TEXT NOT NULL REFERENCES processing_profiles(profile_fingerprint),
    binding_id           TEXT NOT NULL CHECK (length(CAST(binding_id AS BLOB)) > 0),
    input_kind           TEXT NOT NULL,
    failure_code         TEXT NOT NULL,
    failed_at            TEXT NOT NULL,
    fencing_token        INTEGER NOT NULL,
    attachment_id        TEXT NOT NULL,
    PRIMARY KEY (content_version_id, profile_fingerprint, binding_id, input_kind)
);

CREATE TRIGGER IF NOT EXISTS embedding_vector_spaces_immutable_update
BEFORE UPDATE ON embedding_vector_spaces BEGIN
    SELECT RAISE(ABORT, 'embedding vector space records are immutable');
END;
CREATE TRIGGER IF NOT EXISTS embedding_input_generations_immutable_update
BEFORE UPDATE ON embedding_input_generations BEGIN
    SELECT RAISE(ABORT, 'embedding input generation records are immutable');
END;
CREATE TRIGGER IF NOT EXISTS embedding_generation_inputs_immutable_update
BEFORE UPDATE ON embedding_generation_inputs BEGIN
    SELECT RAISE(ABORT, 'embedding input records are immutable');
END;
CREATE TRIGGER IF NOT EXISTS embedding_vector_sets_immutable_update
BEFORE UPDATE ON embedding_vector_sets BEGIN
    SELECT RAISE(ABORT, 'embedding vector set records are immutable');
END;
CREATE TRIGGER IF NOT EXISTS embedding_vector_rows_immutable_update
BEFORE UPDATE ON embedding_vector_rows BEGIN
    SELECT RAISE(ABORT, 'embedding vector row records are immutable');
END;
CREATE TRIGGER IF NOT EXISTS embedding_sets_immutable_update
BEFORE UPDATE ON embedding_sets BEGIN
    SELECT RAISE(ABORT, 'embedding set records are immutable');
END;
-- The lexical projection is rebuildable search state over immutable rendition
-- builds. Segment text is indexed once per build in rendition_lexical_index;
-- the FTS table is an external-content index over it. A generation names one
-- exact set of builds, and the head selects the generation that search reads,
-- so publishing a new generation never copies text an earlier one indexed.
-- Membership shares an append-only stream with a fixed cutoff per generation.
CREATE TABLE IF NOT EXISTS rendition_lexical_index (
    row_id     INTEGER PRIMARY KEY,
    build_id   TEXT NOT NULL REFERENCES rendition_builds(build_id),
    segment_id TEXT NOT NULL,
    text       TEXT NOT NULL,
    UNIQUE (build_id, segment_id)
);

CREATE VIRTUAL TABLE IF NOT EXISTS rendition_lexical_fts USING fts5(
    build_id      UNINDEXED,
    segment_id    UNINDEXED,
    text,
    content='rendition_lexical_index',
    content_rowid='row_id',
    tokenize="unicode61 remove_diacritics 0 categories 'L* N* Co M*'"
);

CREATE TRIGGER IF NOT EXISTS rendition_lexical_index_insert
AFTER INSERT ON rendition_lexical_index BEGIN
    INSERT INTO rendition_lexical_fts(rowid, build_id, segment_id, text)
    VALUES (NEW.row_id, NEW.build_id, NEW.segment_id, docbank_match_text_v1(NEW.text));
END;

CREATE TRIGGER IF NOT EXISTS rendition_lexical_index_delete
AFTER DELETE ON rendition_lexical_index BEGIN
    INSERT INTO rendition_lexical_fts(rendition_lexical_fts, rowid, build_id, segment_id, text)
    VALUES ('delete', OLD.row_id, OLD.build_id, OLD.segment_id, docbank_match_text_v1(OLD.text));
END;

CREATE TABLE IF NOT EXISTS rendition_lexical_generations (
    generation_id TEXT PRIMARY KEY,
    stream_id     TEXT NOT NULL,
    segment_count INTEGER NOT NULL CHECK (segment_count >= 0),
    build_count   INTEGER NOT NULL CHECK (build_count >= 0),
    built_at      TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS rendition_lexical_generation_manifests (
    generation_id  TEXT PRIMARY KEY REFERENCES rendition_lexical_generations(generation_id),
    manifest_digest TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS rendition_lexical_generations_stream
    ON rendition_lexical_generations(stream_id);

CREATE TABLE IF NOT EXISTS rendition_lexical_stream_builds (
    stream_id      TEXT NOT NULL,
    ordinal        INTEGER NOT NULL,
    build_id       TEXT NOT NULL REFERENCES rendition_builds(build_id),
    PRIMARY KEY (stream_id, ordinal),
    UNIQUE (stream_id, build_id)
);

CREATE INDEX IF NOT EXISTS rendition_lexical_stream_builds_build
    ON rendition_lexical_stream_builds(build_id);

CREATE VIEW IF NOT EXISTS rendition_lexical_generation_builds(generation_id, build_id) AS
    SELECT g.generation_id, b.build_id
    FROM rendition_lexical_generations g
    JOIN rendition_lexical_stream_builds b
      ON b.stream_id=g.stream_id AND b.ordinal<=g.build_count;

CREATE TABLE IF NOT EXISTS rendition_lexical_heads (
    singleton     INTEGER PRIMARY KEY CHECK (singleton = 1),
    generation_id TEXT NOT NULL REFERENCES rendition_lexical_generations(generation_id)
);

-- Generations the head has moved away from. A superseded generation is
-- collected by the next head flip once no root, reader lease, or job still
-- names it; generations staged for a future publication are never touched.
CREATE TABLE IF NOT EXISTS rendition_lexical_superseded (
    generation_id TEXT PRIMARY KEY
        REFERENCES rendition_lexical_generations(generation_id) ON DELETE CASCADE
);

-- Vector indexes are disposable, vault-local projection state. These rows are
-- deliberately absent from metadata-v1 export/import: restore reconstructs
-- them from current logical embedding authority and retained vector-set blobs.
--
-- One generation indexes one vector space through Kit's sqlitevec store.
-- Its generation_id is also the Kit generation key. revision increments before
-- each in-place mutation so active readers can detect overlapping changes;
-- reclaiming=1 atomically reserves an abandoned generation for reclamation so
-- no builder can resume or publish it while its vectors are dropped.
CREATE TABLE IF NOT EXISTS vector_index_generations (
    generation_id    TEXT PRIMARY KEY,
    vector_space_id  TEXT NOT NULL,
    created_at       TEXT NOT NULL,
    revision         INTEGER NOT NULL DEFAULT 1,
    reclaiming       INTEGER NOT NULL DEFAULT 0
);

CREATE INDEX IF NOT EXISTS vector_index_generations_space
    ON vector_index_generations(vector_space_id, generation_id);

-- A head names the generation searches read and the source membership it
-- covers. An incremental update clears source_manifest_checksum first, so
-- readers refuse a generation while it changes.
CREATE TABLE IF NOT EXISTS vector_index_heads (
    vector_space_id          TEXT PRIMARY KEY,
    generation_id           TEXT NOT NULL REFERENCES vector_index_generations(generation_id),
    source_manifest_checksum TEXT NOT NULL,
    row_count                INTEGER NOT NULL
);

-- Kit's documents table: one row per (generation_id, vector_set_id). Scoping
-- rows per generation keeps rebuilds and deletions isolated from any active or
-- leased generation, and AUTOINCREMENT prevents deleted set_keys from ever
-- being reused across concurrent snapshots. content stays empty because
-- vectors come from retained vector sets, never from an encoder; revision
-- never changes because vector sets are immutable. embed_gen is the newest
-- generation the set was saved to.
CREATE TABLE IF NOT EXISTS vector_index_sets (
    set_key          INTEGER PRIMARY KEY AUTOINCREMENT,
    generation_id    TEXT NOT NULL REFERENCES vector_index_generations(generation_id) ON DELETE CASCADE,
    vector_set_id    TEXT NOT NULL,
    vector_space_id  TEXT NOT NULL,
    content          TEXT NOT NULL DEFAULT '',
    revision         INTEGER NOT NULL DEFAULT 1,
    embed_gen        TEXT,
    UNIQUE (generation_id, vector_set_id)
);

CREATE INDEX IF NOT EXISTS vector_index_sets_generation
    ON vector_index_sets(generation_id, set_key);

-- Kit sqlitevec bookkeeping for the vector_store prefix. Kit creates the same
-- tables and indexes when absent. Each generation also owns a vec0 virtual
-- table named vector_store_v<ordinal>, created at runtime with its shadow
-- tables, so those tables are not part of this canonical schema.
CREATE TABLE IF NOT EXISTS vector_store_generations (
    ordinal     INTEGER PRIMARY KEY,
    gen_key     UNIQUE,
    fingerprint TEXT NOT NULL,
    dimension   INTEGER NOT NULL,
    state       TEXT NOT NULL,
    metric      TEXT
);

CREATE TABLE IF NOT EXISTS vector_store_chunks (
    ordinal     INTEGER NOT NULL,
    doc_key     NOT NULL,
    chunk_index INTEGER NOT NULL,
    vec_rowid   INTEGER NOT NULL,
    PRIMARY KEY (ordinal, doc_key, chunk_index)
);

CREATE TABLE IF NOT EXISTS vector_store_stamps (
    ordinal  INTEGER NOT NULL,
    doc_key  NOT NULL,
    revision,
    PRIMARY KEY (ordinal, doc_key)
);

CREATE INDEX IF NOT EXISTS vector_store_chunks_by_vector ON vector_store_chunks (ordinal, vec_rowid);

CREATE INDEX IF NOT EXISTS vector_store_chunks_by_doc ON vector_store_chunks (doc_key, ordinal, vec_rowid);

CREATE INDEX IF NOT EXISTS vector_store_stamps_by_doc_revision ON vector_store_stamps (doc_key, revision);

CREATE INDEX IF NOT EXISTS vector_store_stamps_by_doc_numeric ON vector_store_stamps (ordinal, CASE WHEN typeof(doc_key)='text' AND CAST(doc_key AS NUMERIC)=doc_key THEN CAST(doc_key AS NUMERIC) ELSE doc_key END, doc_key);

CREATE INDEX IF NOT EXISTS vector_store_chunks_by_doc_numeric ON vector_store_chunks (ordinal, CASE WHEN typeof(doc_key)='text' AND CAST(doc_key AS NUMERIC)=doc_key THEN CAST(doc_key AS NUMERIC) ELSE doc_key END, doc_key);

CREATE TABLE IF NOT EXISTS vector_index_build_jobs (
    vector_space_id          TEXT PRIMARY KEY,
    source_manifest_checksum TEXT NOT NULL,
    owner                    TEXT NOT NULL,
    fencing_token            INTEGER NOT NULL CHECK (fencing_token > 0),
    lease_expires_at         TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS vector_index_reader_leases (
    lease_id          TEXT PRIMARY KEY,
    generation_id     TEXT NOT NULL REFERENCES vector_index_generations(generation_id) ON DELETE CASCADE,
    owner             TEXT NOT NULL,
    fencing_token     INTEGER NOT NULL CHECK (fencing_token > 0),
    lease_expires_at  TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS vector_index_reader_leases_generation
    ON vector_index_reader_leases(generation_id, lease_expires_at);

CREATE TABLE IF NOT EXISTS vector_index_unavailable_coverage (
    vector_space_id           TEXT NOT NULL,
    source_manifest_checksum  TEXT NOT NULL,
    embedding_set_id          TEXT NOT NULL,
    vector_set_id             TEXT NOT NULL,
    payload_blob_hash         TEXT NOT NULL,
    external_reembedding_required INTEGER NOT NULL,
    PRIMARY KEY (vector_space_id, source_manifest_checksum, embedding_set_id)
);

CREATE TABLE IF NOT EXISTS vector_index_unsupported_spaces (
    vector_space_id           TEXT PRIMARY KEY,
    source_manifest_checksum  TEXT NOT NULL,
    reason                    TEXT NOT NULL,
    recorded_at               TEXT NOT NULL
);

-- Rendition jobs are restart authority, not immutable artifact authority.
-- Provider-specific payloads never enter these tables. Continuation authority
-- is only the provider-neutral sealed execution snapshot plus an optional
-- opaque provider-issued handle.
CREATE TABLE IF NOT EXISTS rendition_jobs (
    job_id                               TEXT PRIMARY KEY,
    vault_uid                            TEXT NOT NULL REFERENCES vault_metadata(vault_uid),
    source_sha256                        TEXT NOT NULL REFERENCES blobs(hash),
    rendition_request_fingerprint        TEXT NOT NULL,
    evidence_lexical_fingerprint         TEXT NOT NULL,
    captured_artifact_policy_fingerprint TEXT NOT NULL,
    execution_identity_fingerprint        TEXT NOT NULL,
    execution_identity_json               TEXT NOT NULL,
    execution_snapshot_json               TEXT,
    captured_artifact_policy_json        TEXT NOT NULL,
    state                                TEXT NOT NULL,
    phase                                TEXT NOT NULL,
    claim_owner                          TEXT,
    claim_epoch                          INTEGER NOT NULL DEFAULT 0 CHECK (claim_epoch >= 0),
    lease_expires_at                     TEXT,
    available_at                         TEXT NOT NULL,
    provider_started                     INTEGER NOT NULL DEFAULT 0
        CHECK (provider_started IN (0, 1)),
    provider_attempts                    INTEGER NOT NULL DEFAULT 0
        CHECK (provider_attempts >= 0),
    provider_resume_handle               TEXT,
    selected_waiter_id                   TEXT,
    authorization_grant_id               TEXT,
    authorization_incarnation_id         TEXT,
    authorization_revocation_fence       INTEGER,
    lexical_generation_id                TEXT,
    failure_code                         TEXT,
    created_at                           TEXT NOT NULL,
    updated_at                           TEXT NOT NULL,
    failure_characters                   INTEGER,
    failure_character_limit              INTEGER,
    CHECK ((authorization_grant_id IS NULL) =
           (authorization_incarnation_id IS NULL AND authorization_revocation_fence IS NULL))
);
CREATE INDEX IF NOT EXISTS rendition_jobs_source ON rendition_jobs(source_sha256);

CREATE INDEX IF NOT EXISTS rendition_jobs_claimable
    ON rendition_jobs(state, available_at, lease_expires_at, job_id);

-- Lexical collection checks each superseded generation against the jobs that
-- name it; without this every check scans the whole job table.
CREATE INDEX IF NOT EXISTS rendition_jobs_lexical_generation
    ON rendition_jobs(lexical_generation_id);

CREATE TABLE IF NOT EXISTS rendition_job_waiters (
    waiter_id                TEXT PRIMARY KEY,
    job_id                   TEXT NOT NULL REFERENCES rendition_jobs(job_id) ON DELETE CASCADE,
    content_version_id       TEXT NOT NULL REFERENCES content_versions(version_id),
    profile_fingerprint      TEXT NOT NULL REFERENCES processing_profiles(profile_fingerprint),
    principal                TEXT NOT NULL,
    scope                    TEXT NOT NULL,
    disclosure_fingerprint   TEXT NOT NULL,
    input_classes_json       TEXT NOT NULL,
    retained_classes_json    TEXT NOT NULL,
    authorization_grant_id   TEXT NOT NULL,
    authorization_incarnation_id TEXT NOT NULL,
    authorization_revocation_fence INTEGER NOT NULL,
    state                    TEXT NOT NULL,
    failure_code             TEXT,
    attachment_id            TEXT NOT NULL,
    created_at               TEXT NOT NULL,
    updated_at               TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS rendition_job_waiters_job
    ON rendition_job_waiters(job_id, state, waiter_id);

CREATE INDEX IF NOT EXISTS rendition_job_waiters_content_version
    ON rendition_job_waiters(content_version_id, job_id);

-- Photo description waiters that an explicit start asked for. A description job
-- is shared by automatic and explicit requests, and an explicit one may replace
-- another profile's dismissed suggestion. This records in-flight intent only, so
-- it is not backed up. Description jobs and waiters rebuild after restore.
CREATE TABLE IF NOT EXISTS photo_description_explicit_waiters (
    waiter_id TEXT PRIMARY KEY REFERENCES rendition_job_waiters(waiter_id) ON DELETE CASCADE
);

-- Root producers outside the immutable rendition catalog retain one exact
-- build or lexical generation. Lease expiry uses canonical fixed-width UTC
-- timestamps; monotonic fencing prevents a stale worker from releasing a
-- renewed root. Attachments and heads remain normalized in their own tables.
CREATE TABLE IF NOT EXISTS current_rendition_roots (
    root_id       TEXT PRIMARY KEY,
    root_kind     TEXT NOT NULL,
    target_kind   TEXT NOT NULL,
    target_id     TEXT NOT NULL,
    fencing_token INTEGER NOT NULL CHECK (fencing_token > 0),
    recorded_at   TEXT NOT NULL,
    expires_at    TEXT,
    active        INTEGER NOT NULL CHECK (active IN (0, 1)),
    released_at   TEXT,
    CHECK ((active = 1) = (released_at IS NULL))
);

CREATE INDEX IF NOT EXISTS current_rendition_roots_target
    ON current_rendition_roots(target_kind, target_id, root_kind);
CREATE INDEX IF NOT EXISTS current_rendition_roots_expiry
    ON current_rendition_roots(expires_at)
    WHERE expires_at IS NOT NULL;

-- Purge suppression is durable logical authority. It prevents startup legacy
-- convergence from silently recreating an exact purged derivative. A later
-- explicit authorization supersedes, rather than deletes, that history.
CREATE TABLE IF NOT EXISTS derivative_purge_suppressions (
    source_sha256        TEXT NOT NULL,
    profile_fingerprint  TEXT NOT NULL,
    build_id             TEXT NOT NULL,
    purged_at            TEXT NOT NULL,
    active               INTEGER NOT NULL CHECK (active IN (0, 1)),
    superseded_at        TEXT,
    superseding_build_id TEXT,
    PRIMARY KEY (source_sha256, profile_fingerprint, build_id),
    CHECK ((active = 1) = (superseded_at IS NULL AND superseding_build_id IS NULL))
);

CREATE TABLE IF NOT EXISTS rendition_blob_staging (
    blob_hash TEXT PRIMARY KEY REFERENCES blobs(hash) ON DELETE CASCADE
);

-- Logical purge and physical erasure are separate crash boundaries. Pending
-- hashes remain durable until location-aware collection deletes the blob row.
CREATE TABLE IF NOT EXISTS derivative_blob_purge_pending (
    blob_hash TEXT PRIMARY KEY REFERENCES blobs(hash) ON DELETE CASCADE
);

-- Packed erasure targets outlive the blob rows whose dead bytes they contain.
-- Repack deletes each receipt through the source pack's cascading retirement
-- only after the old immutable pack file is absent.
CREATE TABLE IF NOT EXISTS derivative_pack_purge_pending (
    store_id TEXT NOT NULL,
    pack_id  TEXT NOT NULL,
    PRIMARY KEY (store_id, pack_id),
    FOREIGN KEY (store_id, pack_id) REFERENCES blob_packs(store_id, pack_id) ON DELETE CASCADE
);

CREATE TRIGGER IF NOT EXISTS content_versions_promote_rendition_staging
AFTER INSERT ON content_versions BEGIN
    DELETE FROM rendition_blob_staging WHERE blob_hash=NEW.blob_hash;
END;

CREATE TRIGGER IF NOT EXISTS content_versions_revoke_derivative_purge
AFTER INSERT ON content_versions BEGIN
    DELETE FROM derivative_blob_purge_pending WHERE blob_hash=NEW.blob_hash;
END;

CREATE INDEX IF NOT EXISTS derivative_purge_suppressions_active_source
    ON derivative_purge_suppressions(source_sha256, profile_fingerprint)
    WHERE active = 1;

CREATE TRIGGER IF NOT EXISTS processing_profiles_immutable_update
BEFORE UPDATE ON processing_profiles BEGIN
    SELECT RAISE(ABORT, 'processing profile records are immutable');
END;

CREATE TRIGGER IF NOT EXISTS rendition_builds_immutable_update
BEFORE UPDATE ON rendition_builds BEGIN
    SELECT RAISE(ABORT, 'rendition build records are immutable');
END;

CREATE TRIGGER IF NOT EXISTS rendition_artifacts_immutable_update
BEFORE UPDATE ON rendition_artifacts BEGIN
    SELECT RAISE(ABORT, 'rendition artifact records are immutable');
END;

CREATE TRIGGER IF NOT EXISTS rendition_units_immutable_update
BEFORE UPDATE ON rendition_units BEGIN
    SELECT RAISE(ABORT, 'rendition unit records are immutable');
END;

CREATE TRIGGER IF NOT EXISTS rendition_lexical_segments_immutable_update
BEFORE UPDATE ON rendition_lexical_segments BEGIN
    SELECT RAISE(ABORT, 'rendition lexical segment records are immutable');
END;

CREATE TRIGGER IF NOT EXISTS rendition_attachments_immutable_update
BEFORE UPDATE ON rendition_attachments BEGIN
    SELECT RAISE(ABORT, 'rendition attachment records are immutable');
END;

CREATE TABLE IF NOT EXISTS tags (
    id       TEXT PRIMARY KEY NOT NULL,
    name     TEXT NOT NULL UNIQUE,
    revision INTEGER NOT NULL DEFAULT 1 CHECK (revision >= 1),
    assignment_count INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS node_tags (
    node_id INTEGER NOT NULL REFERENCES nodes(id) ON DELETE CASCADE,
    tag_id  TEXT NOT NULL REFERENCES tags(id) ON DELETE CASCADE,
    PRIMARY KEY (node_id, tag_id)
);

CREATE INDEX IF NOT EXISTS node_tags_tag_node ON node_tags(tag_id, node_id);
DROP INDEX IF EXISTS node_tags_tag;

-- Immutable protocol replay authority deliberately has no tag or node foreign
-- keys: a committed operation identity survives later deletion and purge.
CREATE TABLE IF NOT EXISTS batch_tag_receipts (
    operation_id  TEXT PRIMARY KEY,
    request_digest TEXT NOT NULL,
    receipt_json  BLOB NOT NULL
);

CREATE TRIGGER IF NOT EXISTS batch_tag_receipts_immutable_update
BEFORE UPDATE ON batch_tag_receipts BEGIN
    SELECT RAISE(ABORT, 'batch tag receipts are immutable');
END;

CREATE TRIGGER IF NOT EXISTS batch_tag_receipts_immutable_delete
BEFORE DELETE ON batch_tag_receipts BEGIN
    SELECT RAISE(ABORT, 'batch tag receipts are immutable');
END;

-- Saved definitions are mutable intent, fenced by revision. Their canonical
-- payload and fingerprint are validated in Go before they enter authority.
CREATE TABLE IF NOT EXISTS saved_queries (
    id          TEXT PRIMARY KEY NOT NULL,
    name        TEXT NOT NULL UNIQUE,
    description TEXT NOT NULL,
    kind        TEXT NOT NULL,
    payload     BLOB NOT NULL,
    fingerprint TEXT NOT NULL,
    revision    INTEGER NOT NULL DEFAULT 1 CHECK (revision >= 1),
    created_at  TEXT NOT NULL,
    updated_at  TEXT NOT NULL
);

-- Saved run receipts retain comparison evidence while snapshot rows remain
-- daemon-local. Evolving receipt policy is validated in Go, not SQL checks.
CREATE TABLE IF NOT EXISTS saved_query_runs (
    run_id                     TEXT PRIMARY KEY NOT NULL,
    saved_query_id             TEXT NOT NULL REFERENCES saved_queries(id) ON DELETE CASCADE,
    saved_query_revision       INTEGER NOT NULL,
    query_fingerprint          TEXT NOT NULL,
    snapshot_id                TEXT NOT NULL,
    member_hash                TEXT NOT NULL,
    total                      INTEGER NOT NULL,
    total_bytes                INTEGER NOT NULL,
    ran_at                     TEXT NOT NULL,
    expires_at                 TEXT NOT NULL,
    previous_run_id            TEXT,
    previous_member_hash       TEXT,
    previous_total             INTEGER,
    previous_query_fingerprint TEXT,
    photos                     INTEGER NOT NULL DEFAULT 0 CHECK(photos IN (0,1))
);

CREATE INDEX IF NOT EXISTS saved_query_runs_definition
    ON saved_query_runs(saved_query_id, ran_at DESC);

-- Report history stores the reusable request and a small receipt. The frozen
-- observation and downloadable evidence remain daemon-local and expire.
CREATE TABLE IF NOT EXISTS term_report_history (
    id           TEXT PRIMARY KEY NOT NULL,
    parent_id    TEXT NOT NULL,
    observed_at  TEXT NOT NULL,
    request_json BLOB NOT NULL,
    summary_json BLOB NOT NULL
);

CREATE INDEX IF NOT EXISTS term_report_history_recent
    ON term_report_history(observed_at DESC, id DESC);

-- Canonical full-audit records are immutable content-addressed authority. The
-- digest is over Docbank's typed canonical audit encoding, never the JSON
-- spelling retained here for deterministic metadata-v1 transport.
CREATE TABLE IF NOT EXISTS audit_records (
    digest             TEXT PRIMARY KEY NOT NULL,
    kind               TEXT NOT NULL CHECK (kind IN (
        'enrollment_baseline', 'topology_genesis',
        'attached_metadata_genesis', 'event', 'canonical_mutation',
        'scope_chain_entry', 'allocation_genesis', 'allocation_entry',
        'topology_delta', 'path_effect_list', 'attached_metadata_delta'
    )),
    operation_id       TEXT,
    operation_sequence INTEGER CHECK (operation_sequence IS NULL OR operation_sequence > 0),
    scope_id           TEXT,
    entry_count        INTEGER CHECK (entry_count IS NULL OR entry_count > 0),
    event_id           TEXT,
    event_ordinal      INTEGER CHECK (event_ordinal IS NULL OR event_ordinal >= 0),
    node_id            INTEGER CHECK (node_id IS NULL OR node_id > 0),
    record_json        TEXT NOT NULL
);

CREATE UNIQUE INDEX IF NOT EXISTS audit_record_event
    ON audit_records(event_id) WHERE event_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS audit_record_event_node
    ON audit_records(node_id, operation_sequence, event_ordinal, event_id) WHERE kind = 'event';
CREATE INDEX IF NOT EXISTS audit_record_event_scope
    ON audit_records(scope_id, operation_sequence, event_ordinal, event_id) WHERE kind = 'event';
CREATE UNIQUE INDEX IF NOT EXISTS audit_record_mutation_operation
    ON audit_records(operation_id) WHERE kind = 'canonical_mutation';
CREATE UNIQUE INDEX IF NOT EXISTS audit_record_mutation_sequence
    ON audit_records(operation_sequence) WHERE kind = 'canonical_mutation';
CREATE UNIQUE INDEX IF NOT EXISTS audit_record_scope_entry
    ON audit_records(scope_id, entry_count) WHERE kind = 'scope_chain_entry';
CREATE UNIQUE INDEX IF NOT EXISTS audit_record_allocation_operation
    ON audit_records(operation_id) WHERE kind = 'allocation_entry';
CREATE UNIQUE INDEX IF NOT EXISTS audit_record_allocation_sequence
    ON audit_records(operation_sequence) WHERE kind = 'allocation_entry';
CREATE UNIQUE INDEX IF NOT EXISTS audit_record_single_genesis
    ON audit_records(kind) WHERE kind IN (
        'topology_genesis', 'attached_metadata_genesis', 'allocation_genesis'
    );

CREATE TABLE IF NOT EXISTS audit_authority (
    singleton                       INTEGER PRIMARY KEY CHECK (singleton = 1),
    lineage_id                      TEXT NOT NULL UNIQUE,
    operation_sequence_high_water   INTEGER NOT NULL CHECK (operation_sequence_high_water > 0),
    allocation_genesis_digest       TEXT NOT NULL UNIQUE REFERENCES audit_records(digest)
        DEFERRABLE INITIALLY DEFERRED,
    allocation_entry_count          INTEGER NOT NULL CHECK (allocation_entry_count > 0),
    allocation_head                 TEXT NOT NULL REFERENCES audit_records(digest)
        DEFERRABLE INITIALLY DEFERRED
);

CREATE TABLE IF NOT EXISTS audit_scopes (
    scope_id             TEXT PRIMARY KEY NOT NULL,
    target_node_id       INTEGER NOT NULL REFERENCES nodes(id),
    enable_operation_id  TEXT NOT NULL UNIQUE,
    entry_count          INTEGER NOT NULL CHECK (entry_count > 0),
    chain_head           TEXT NOT NULL REFERENCES audit_records(digest)
        DEFERRABLE INITIALLY DEFERRED
);

CREATE TABLE IF NOT EXISTS audit_baselines (
    digest          TEXT PRIMARY KEY NOT NULL REFERENCES audit_records(digest)
        DEFERRABLE INITIALLY DEFERRED,
    scope_id        TEXT NOT NULL REFERENCES audit_scopes(scope_id)
        DEFERRABLE INITIALLY DEFERRED,
    target_node_id  INTEGER NOT NULL REFERENCES nodes(id),
    operation_id    TEXT NOT NULL,
    UNIQUE (scope_id, target_node_id, operation_id)
);

CREATE TABLE IF NOT EXISTS audit_memberships (
    scope_id         TEXT NOT NULL REFERENCES audit_scopes(scope_id)
        DEFERRABLE INITIALLY DEFERRED,
    node_id          INTEGER NOT NULL REFERENCES nodes(id),
    baseline_digest  TEXT NOT NULL REFERENCES audit_baselines(digest)
        DEFERRABLE INITIALLY DEFERRED,
    PRIMARY KEY (scope_id, node_id)
);

CREATE INDEX IF NOT EXISTS audit_membership_node ON audit_memberships(node_id);

CREATE TABLE IF NOT EXISTS extracted_text (
    id                INTEGER PRIMARY KEY,
    blob_hash         TEXT NOT NULL,
    extractor         TEXT NOT NULL,
    extractor_version INTEGER NOT NULL,
    status            TEXT NOT NULL CHECK (status IN ('ok', 'failed')),
    error             TEXT,
    attempts          INTEGER NOT NULL DEFAULT 0,
    text              TEXT,
    extracted_at      TEXT NOT NULL,
    UNIQUE (blob_hash, extractor)
);

-- Derived work queue. Logical writes enqueue supported text in Go; the daemon
-- drains it after terminally verified reads. It is not portable authority.
CREATE TABLE IF NOT EXISTS text_extraction_queue (
    blob_hash       TEXT PRIMARY KEY REFERENCES blobs(hash) ON DELETE CASCADE,
    next_attempt_at TEXT NOT NULL
);

-- Per-version search eligibility is derived from MIME policy in Go. Keeping
-- this projection separate lets existing vaults adopt it without altering the
-- authoritative content-version table.
CREATE TABLE IF NOT EXISTS text_searchable_versions (
    version_id TEXT PRIMARY KEY REFERENCES content_versions(version_id) ON DELETE CASCADE
);

-- Derived full-text cache. These rows are rebuilt from extracted_text during
-- portable import and are never part of document or audit authority.
CREATE TABLE IF NOT EXISTS content_index (
    row_id    INTEGER PRIMARY KEY,
    blob_hash TEXT NOT NULL,
    extractor TEXT NOT NULL,
    text      TEXT NOT NULL
);

CREATE VIRTUAL TABLE IF NOT EXISTS content_fts USING fts5(
    blob_hash UNINDEXED,
    extractor UNINDEXED,
    text,
    content='content_index',
    content_rowid='row_id',
    tokenize="unicode61 remove_diacritics 0 categories 'L* N* Co M*'"
);

-- Full-text triggers index docbank_match_text_v1 of the text, so case and
-- accents don't matter; external-content tables keep the original for excerpts.
-- Every full-text table counts marks as letters and leaves dropping them to the
-- rule: snippet() must split the original text into the words the index holds.
CREATE TRIGGER IF NOT EXISTS content_index_insert
AFTER INSERT ON content_index BEGIN
    INSERT INTO content_fts(rowid, blob_hash, extractor, text)
    VALUES (NEW.row_id, NEW.blob_hash, NEW.extractor, docbank_match_text_v1(NEW.text));
END;

CREATE TRIGGER IF NOT EXISTS content_index_delete
AFTER DELETE ON content_index BEGIN
    INSERT INTO content_fts(content_fts, rowid, blob_hash, extractor, text)
    VALUES ('delete', OLD.row_id, OLD.blob_hash, OLD.extractor, docbank_match_text_v1(OLD.text));
END;

-- FTS over live node names. External-content table kept in sync by triggers;
-- trashed nodes are filtered at query time (the row stays indexed).
CREATE VIRTUAL TABLE IF NOT EXISTS nodes_fts USING fts5(
    name,
    content='nodes',
    content_rowid='id',
    tokenize="unicode61 remove_diacritics 0 categories 'L* N* Co M*'"
);

CREATE TRIGGER IF NOT EXISTS nodes_fts_insert AFTER INSERT ON nodes BEGIN
    INSERT INTO nodes_fts(rowid, name) VALUES (new.id, docbank_match_text_v1(new.name));
END;

CREATE TRIGGER IF NOT EXISTS nodes_fts_delete AFTER DELETE ON nodes BEGIN
    INSERT INTO nodes_fts(nodes_fts, rowid, name) VALUES ('delete', old.id, docbank_match_text_v1(old.name));
END;

CREATE TRIGGER IF NOT EXISTS nodes_fts_update AFTER UPDATE OF name ON nodes BEGIN
    INSERT INTO nodes_fts(nodes_fts, rowid, name) VALUES ('delete', old.id, docbank_match_text_v1(old.name));
    INSERT INTO nodes_fts(rowid, name) VALUES (new.id, docbank_match_text_v1(new.name));
END;

CREATE TABLE IF NOT EXISTS email_generations (
    generation_id TEXT PRIMARY KEY,
    source_sha256 TEXT NOT NULL,
    source_size INTEGER NOT NULL CHECK (source_size >= 0),
    recipe_fingerprint TEXT NOT NULL,
    canonical_json BLOB NOT NULL,
    checksum TEXT NOT NULL,
    created_at TEXT NOT NULL,
    UNIQUE (source_sha256, source_size, recipe_fingerprint)
);
CREATE INDEX IF NOT EXISTS content_versions_email_mime
ON content_versions(version_id)
WHERE instr(lower(COALESCE(mime_type,'')),'message/rfc822')>0;
CREATE TABLE IF NOT EXISTS email_part_artifacts (
    generation_id TEXT NOT NULL REFERENCES email_generations(generation_id) ON DELETE CASCADE,
    part_path TEXT NOT NULL,
    role TEXT NOT NULL,
    blob_hash TEXT NOT NULL REFERENCES blobs(hash),
    size INTEGER NOT NULL CHECK (size >= 0),
    PRIMARY KEY (generation_id, part_path, role)
);
CREATE INDEX IF NOT EXISTS email_part_artifacts_blob ON email_part_artifacts(blob_hash);
CREATE TABLE IF NOT EXISTS email_attachments (
    attachment_id TEXT PRIMARY KEY,
    content_version_id TEXT NOT NULL REFERENCES content_versions(version_id) ON DELETE CASCADE,
    generation_id TEXT NOT NULL REFERENCES email_generations(generation_id),
    attached_at TEXT NOT NULL,
    UNIQUE (content_version_id, generation_id),
    UNIQUE (content_version_id, attachment_id)
);
CREATE INDEX IF NOT EXISTS email_attachments_generation ON email_attachments(generation_id);
CREATE TABLE IF NOT EXISTS email_heads (
    content_version_id TEXT PRIMARY KEY REFERENCES content_versions(version_id) ON DELETE CASCADE,
    attachment_id TEXT NOT NULL,
    published_at TEXT NOT NULL,
    FOREIGN KEY (content_version_id, attachment_id)
        REFERENCES email_attachments(content_version_id, attachment_id) ON DELETE CASCADE
);
CREATE TABLE IF NOT EXISTS email_body_results (
    email_attachment_id TEXT PRIMARY KEY REFERENCES email_attachments(attachment_id) ON DELETE CASCADE,
    body_recipe_fingerprint TEXT NOT NULL,
    state TEXT NOT NULL,
    part_path TEXT,
    rendition_attachment_id TEXT REFERENCES rendition_attachments(attachment_id),
    reason TEXT
);
CREATE INDEX IF NOT EXISTS email_body_results_rendition ON email_body_results(rendition_attachment_id);

-- Operational receipts retain exact MIME and ordinary document authority.
CREATE TABLE IF NOT EXISTS email_document_publications (
    operation_id TEXT PRIMARY KEY,
    request_digest TEXT NOT NULL,
    parent_version_id TEXT NOT NULL REFERENCES content_versions(version_id),
    email_attachment_id TEXT NOT NULL REFERENCES email_attachments(attachment_id),
    request_json TEXT NOT NULL,
    receipt_json TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS email_document_publications_parent ON email_document_publications(parent_version_id);
CREATE INDEX IF NOT EXISTS email_document_publications_attachment ON email_document_publications(email_attachment_id);
CREATE TABLE IF NOT EXISTS email_document_relations (
    operation_id TEXT NOT NULL REFERENCES email_document_publications(operation_id) ON DELETE CASCADE,
    occurrence_order INTEGER NOT NULL,
    child_version_id TEXT REFERENCES content_versions(version_id),
    PRIMARY KEY(operation_id, occurrence_order)
);
CREATE INDEX IF NOT EXISTS email_document_relations_child ON email_document_relations(child_version_id);

-- Photo grouping is an index over ordinary file nodes. Nodes and content
-- versions remain the only byte and document identities.
CREATE TABLE IF NOT EXISTS photo_assets (
    asset_id                  TEXT PRIMARY KEY,
    kind                      TEXT NOT NULL,
    revision                  INTEGER NOT NULL DEFAULT 1,
    hidden_at                 TEXT,
    excluded_at               TEXT,
    display_file_id           TEXT,
    display_override_file_id  TEXT,
    created_at                TEXT NOT NULL,
    updated_at                TEXT NOT NULL,
    -- The most recent explicit burst representative choice has the highest rank.
    representative_rank       INTEGER,
    FOREIGN KEY (display_file_id) REFERENCES photo_files(file_id)
        ON DELETE SET NULL DEFERRABLE INITIALLY DEFERRED,
    FOREIGN KEY (display_override_file_id) REFERENCES photo_files(file_id)
        ON DELETE SET NULL DEFERRABLE INITIALLY DEFERRED
);

CREATE TABLE IF NOT EXISTS photo_files (
    source_provenance_identity TEXT REFERENCES provenance(identity) DEFERRABLE INITIALLY DEFERRED,
    file_id              TEXT PRIMARY KEY,
    asset_id             TEXT REFERENCES photo_assets(asset_id)
        ON DELETE CASCADE DEFERRABLE INITIALLY DEFERRED,
    node_id              INTEGER NOT NULL UNIQUE REFERENCES nodes(id)
        ON DELETE CASCADE,
    role                 TEXT NOT NULL,
    sidecar_of_file_id   TEXT,
    revision             INTEGER NOT NULL DEFAULT 1,
    rating               INTEGER NOT NULL DEFAULT 0,
    flag                 TEXT NOT NULL DEFAULT '',
    label                TEXT NOT NULL DEFAULT '',
    caption              TEXT NOT NULL DEFAULT '',
    creator              TEXT NOT NULL DEFAULT '',
    copyright            TEXT NOT NULL DEFAULT '',
    rotation             INTEGER NOT NULL DEFAULT 0,
    confirmed_fields     INTEGER NOT NULL DEFAULT 0,
    flag_owner           TEXT NOT NULL DEFAULT '',
    created_at           TEXT NOT NULL,
    FOREIGN KEY (sidecar_of_file_id) REFERENCES photo_files(file_id)
        ON DELETE SET NULL DEFERRABLE INITIALLY DEFERRED
);

CREATE INDEX IF NOT EXISTS photo_assets_display_file ON photo_assets(display_file_id);
CREATE INDEX IF NOT EXISTS photo_assets_display_override_file ON photo_assets(display_override_file_id);
CREATE INDEX IF NOT EXISTS photo_files_asset ON photo_files(asset_id, role, file_id);
CREATE INDEX IF NOT EXISTS photo_assets_representative ON photo_assets(representative_rank) WHERE representative_rank IS NOT NULL;
CREATE INDEX IF NOT EXISTS photo_files_sidecar ON photo_files(sidecar_of_file_id);
CREATE INDEX IF NOT EXISTS photo_files_sidecar_nodes ON photo_files(node_id) WHERE role='sidecar';

-- The date a Google Takeout .json file gave for a picture. It's keyed by the
-- picture's bytes so it follows them through replacement and revert.
CREATE TABLE IF NOT EXISTS photo_sidecar_dates (
    blob_sha256  TEXT PRIMARY KEY REFERENCES blobs(hash) ON DELETE CASCADE,
    capture_time TEXT NOT NULL
);

-- Where each non-sidecar photo file sits on the timeline: the displayed
-- version's EXIF capture key and day when it has them, else the recorded
-- modified time of the same bytes, so sort, grouping, counts, and date filters
-- read one indexed column. modified_time is set only when the mtime placed the
-- photo. The mtime is the earliest observed unsuperseded claim bound to
-- any version of the node with the displayed blob, so a revert regains the
-- original date; finding it below walks provenance.supersedes the same way
-- loadBoundDocumentEventEvidence does (document_events_evidence.go).
-- The mtime key pads the canonical UTC RFC3339Nano fraction to the fixed
-- nine digits query.CaptureTimeKey produces, so EXIF and mtime keys sort together.
-- folder_key bounds burst stacks. It is set only for an EXIF capture time with
-- second or fraction precision, and takes the import folder (docbank_photo_folder_v1)
-- of the earliest observed unsuperseded provenance claim for the same bytes that
-- has one. Its first character separates zoned (UTC or offset) keys from floating
-- local keys, which never share a clock.
-- Derived like photo_technical_metadata: absent from export, refilled by the
-- triggers below when restore inserts the facts they watch. These triggers have
-- no recipe marker, so changing them or the key format needs a schema bump.
CREATE TABLE IF NOT EXISTS photo_timeline (
    file_id       TEXT PRIMARY KEY REFERENCES photo_files(file_id) ON DELETE CASCADE,
    sort_key      TEXT NOT NULL,
    day           TEXT NOT NULL,
    modified_time TEXT,
    folder_key    TEXT
);
CREATE INDEX IF NOT EXISTS photo_timeline_sort_key ON photo_timeline(sort_key);
CREATE INDEX IF NOT EXISTS photo_timeline_folder ON photo_timeline(folder_key, sort_key) WHERE folder_key IS NOT NULL;

-- Current displayed-byte provenance, including files without a timeline date.
-- Folder fields share one earliest eligible live claim; mtime retains its own
-- eligibility rule over the same node-scoped claim set.
CREATE TABLE IF NOT EXISTS photo_source_claims (
    file_id TEXT PRIMARY KEY REFERENCES photo_files(file_id) ON DELETE CASCADE,
    original_path TEXT,
    original_mtime TEXT,
    folder_key TEXT
);

-- Writers queue a node here; the trigger below recomputes its row once and
-- empties the queue, so the recomputation is written in one place.
CREATE TABLE IF NOT EXISTS photo_timeline_pending (node_id INTEGER PRIMARY KEY);

CREATE TRIGGER IF NOT EXISTS photo_timeline_refresh AFTER INSERT ON photo_timeline_pending BEGIN
    DELETE FROM photo_timeline WHERE file_id IN (SELECT file_id FROM photo_files WHERE node_id = NEW.node_id);
    DELETE FROM photo_source_claims WHERE file_id IN (SELECT file_id FROM photo_files WHERE node_id = NEW.node_id);
    INSERT INTO photo_source_claims(file_id, original_path, original_mtime, folder_key)
    WITH RECURSIVE displayed AS (
        SELECT f.file_id, f.node_id, v.blob_hash
        FROM photo_files f JOIN nodes n ON n.id = f.node_id
        JOIN content_versions v ON v.version_id = n.current_version_id
        WHERE f.node_id = NEW.node_id
    ), chain(file_id, observed_at, identity) AS (
        -- The supersedes walk mirrors loadBoundDocumentEventEvidence (document_events_evidence.go).
        SELECT x.file_id, b.observed_at, b.provenance_identity FROM displayed x
        JOIN content_versions cv ON cv.node_id = x.node_id AND cv.blob_hash = x.blob_hash
        JOIN provenance_version_bindings b ON b.content_version_id = cv.version_id
        UNION SELECT chain.file_id, chain.observed_at, p.identity FROM chain JOIN provenance p ON p.supersedes = chain.identity
    ), claims AS MATERIALIZED (
        SELECT chain.file_id, chain.observed_at, c.identity, c.original_mtime, c.original_path,
            docbank_photo_folder_v1(i.source_kind, i.source_desc, c.original_path) AS folder
        FROM chain JOIN provenance c ON c.identity = chain.identity JOIN ingests i ON i.id = c.ingest_id
        WHERE NOT EXISTS (SELECT 1 FROM provenance successor WHERE successor.supersedes = c.identity)
    ), folders AS (
        SELECT *, ROW_NUMBER() OVER (PARTITION BY file_id ORDER BY observed_at, identity) AS position
        FROM claims WHERE folder IS NOT NULL
    )
    SELECT x.file_id, f.original_path,
        (SELECT original_mtime FROM claims WHERE claims.file_id = x.file_id
            AND original_mtime IS NOT NULL AND substr(original_mtime, 1, 4) <> '0000'
         ORDER BY observed_at, identity LIMIT 1), f.folder
    FROM displayed x LEFT JOIN folders f ON f.file_id = x.file_id AND f.position = 1;
    INSERT INTO photo_timeline(file_id, sort_key, day, modified_time, folder_key)
    SELECT f.file_id,
        COALESCE(NULLIF(t.capture_sort_key, ''),
            -- strftime converts the stored offset to UTC.
            strftime('%Y-%m-%dT%H:%M:%S', d.capture_time) || '.000000000',
            substr(c.original_mtime, 1, 19) || '.' || substr(
            CASE WHEN substr(c.original_mtime, 20, 1) = '.' THEN substr(c.original_mtime, 21, length(c.original_mtime) - 21) ELSE '' END
            || '000000000', 1, 9)),
        COALESCE(NULLIF(t.capture_date, ''), substr(d.capture_time, 1, 10), substr(c.original_mtime, 1, 10)),
        CASE WHEN NULLIF(t.capture_sort_key, '') IS NULL AND d.capture_time IS NULL THEN c.original_mtime END,
        CASE WHEN NULLIF(t.capture_sort_key, '') IS NOT NULL AND t.capture_time_precision IN ('second', 'fraction')
            THEN CASE WHEN t.capture_time_timezone IN ('utc', 'offset') THEN 'z' ELSE 'f' END || c.folder_key END
    FROM photo_files f JOIN nodes n ON n.id = f.node_id
    JOIN content_versions v ON v.version_id = n.current_version_id
    JOIN photo_source_claims c ON c.file_id = f.file_id
    LEFT JOIN source_metadata_heads h ON h.source_sha256 = v.blob_hash
    LEFT JOIN photo_technical_metadata t ON t.generation_id = h.generation_id
    LEFT JOIN photo_sidecar_dates d ON d.blob_sha256 = v.blob_hash
    WHERE f.node_id = NEW.node_id AND f.role <> 'sidecar'
        AND (NULLIF(t.capture_sort_key, '') IS NOT NULL OR d.capture_time IS NOT NULL
            OR c.original_mtime IS NOT NULL);
    DELETE FROM photo_timeline_pending WHERE node_id = NEW.node_id;
END;

CREATE TRIGGER IF NOT EXISTS photo_timeline_file_insert AFTER INSERT ON photo_files BEGIN
    INSERT OR REPLACE INTO photo_timeline_pending(node_id) VALUES(NEW.node_id);
END;

CREATE TRIGGER IF NOT EXISTS photo_timeline_role_change AFTER UPDATE OF role ON photo_files BEGIN
    INSERT OR REPLACE INTO photo_timeline_pending(node_id) VALUES(NEW.node_id);
END;

CREATE TRIGGER IF NOT EXISTS photo_timeline_sidecar_date_insert AFTER INSERT ON photo_sidecar_dates BEGIN
    INSERT OR REPLACE INTO photo_timeline_pending(node_id)
    SELECT DISTINCT f.node_id FROM content_versions v JOIN photo_files f ON f.node_id = v.node_id
    WHERE v.blob_hash = NEW.blob_sha256;
END;

CREATE TRIGGER IF NOT EXISTS photo_timeline_version_delete AFTER DELETE ON content_versions BEGIN
    INSERT OR REPLACE INTO photo_timeline_pending(node_id)
    SELECT node_id FROM photo_files WHERE node_id = OLD.node_id;
END;

CREATE TRIGGER IF NOT EXISTS photo_timeline_version_change
AFTER UPDATE OF current_version_id ON nodes
WHEN NEW.current_version_id IS NOT OLD.current_version_id
    AND EXISTS (SELECT 1 FROM photo_files WHERE node_id = NEW.id) BEGIN
    INSERT OR REPLACE INTO photo_timeline_pending(node_id) VALUES(NEW.id);
END;

CREATE TRIGGER IF NOT EXISTS photo_timeline_binding_insert AFTER INSERT ON provenance_version_bindings BEGIN
    INSERT OR REPLACE INTO photo_timeline_pending(node_id)
    SELECT f.node_id FROM content_versions v JOIN photo_files f ON f.node_id = v.node_id
    WHERE v.version_id = NEW.content_version_id;
END;

CREATE TRIGGER IF NOT EXISTS photo_timeline_correction_insert AFTER INSERT ON provenance
WHEN NEW.supersedes IS NOT NULL BEGIN
    INSERT OR REPLACE INTO photo_timeline_pending(node_id)
    SELECT node_id FROM photo_files WHERE node_id = NEW.node_id;
END;

CREATE TRIGGER IF NOT EXISTS photo_timeline_technical_insert AFTER INSERT ON photo_technical_metadata BEGIN
    -- DISTINCT: several content_versions rows can share a blob_hash after a revert.
    INSERT OR REPLACE INTO photo_timeline_pending(node_id)
    SELECT DISTINCT f.node_id FROM source_metadata_heads h
    JOIN content_versions v ON v.blob_hash = h.source_sha256
    JOIN photo_files f ON f.node_id = v.node_id WHERE h.generation_id = NEW.generation_id;
END;

CREATE TRIGGER IF NOT EXISTS photo_timeline_technical_delete AFTER DELETE ON photo_technical_metadata BEGIN
    -- DISTINCT: several content_versions rows can share a blob_hash after a revert.
    INSERT OR REPLACE INTO photo_timeline_pending(node_id)
    SELECT DISTINCT f.node_id FROM source_metadata_heads h
    JOIN content_versions v ON v.blob_hash = h.source_sha256
    JOIN photo_files f ON f.node_id = v.node_id WHERE h.generation_id = OLD.generation_id;
END;

CREATE TRIGGER IF NOT EXISTS photo_timeline_head_insert AFTER INSERT ON source_metadata_heads BEGIN
    -- DISTINCT: several content_versions rows can share a blob_hash after a revert.
    INSERT OR REPLACE INTO photo_timeline_pending(node_id)
    SELECT DISTINCT f.node_id FROM content_versions v JOIN photo_files f ON f.node_id = v.node_id
    WHERE v.blob_hash = NEW.source_sha256;
END;

CREATE TRIGGER IF NOT EXISTS photo_timeline_head_update AFTER UPDATE ON source_metadata_heads BEGIN
    -- DISTINCT: several content_versions rows can share a blob_hash after a revert.
    INSERT OR REPLACE INTO photo_timeline_pending(node_id)
    SELECT DISTINCT f.node_id FROM content_versions v JOIN photo_files f ON f.node_id = v.node_id
    WHERE v.blob_hash = NEW.source_sha256;
END;

CREATE VIRTUAL TABLE IF NOT EXISTS photo_authored_fts USING fts5(caption, creator, copyright, tokenize="unicode61 remove_diacritics 0 categories 'L* N* Co M*'");
CREATE TRIGGER IF NOT EXISTS photo_authored_fts_insert AFTER INSERT ON photo_files
WHEN new.role<>'sidecar' AND (new.caption<>'' OR new.creator<>'' OR new.copyright<>'') BEGIN
    INSERT INTO photo_authored_fts(rowid,caption,creator,copyright) VALUES(new.node_id,docbank_match_text_v1(new.caption),docbank_match_text_v1(new.creator),docbank_match_text_v1(new.copyright));
END;
CREATE TRIGGER IF NOT EXISTS photo_authored_fts_update AFTER UPDATE OF caption,creator,copyright,node_id,role ON photo_files
WHEN old.caption IS NOT new.caption OR old.creator IS NOT new.creator OR old.copyright IS NOT new.copyright OR old.node_id IS NOT new.node_id OR old.role IS NOT new.role BEGIN
    DELETE FROM photo_authored_fts WHERE rowid=old.node_id;
    INSERT INTO photo_authored_fts(rowid,caption,creator,copyright) SELECT new.node_id,docbank_match_text_v1(new.caption),docbank_match_text_v1(new.creator),docbank_match_text_v1(new.copyright) WHERE new.role<>'sidecar' AND (new.caption<>'' OR new.creator<>'' OR new.copyright<>'');
END;
CREATE TRIGGER IF NOT EXISTS photo_authored_fts_delete AFTER DELETE ON photo_files BEGIN
    DELETE FROM photo_authored_fts WHERE rowid=old.node_id;
END;

-- A NULL burst gap is the 2-second default, including restored settings that predate it.
CREATE TABLE IF NOT EXISTS photo_library_settings (
    singleton    INTEGER PRIMARY KEY,
    preference   TEXT,
    revision     INTEGER NOT NULL DEFAULT 1,
    updated_at   TEXT NOT NULL,
    burst_gap_seconds INTEGER,
    backup_interval_seconds INTEGER,
    backup_keep_last INTEGER,
    hidden_unlock_lifetime_seconds INTEGER,
    representative_sequence INTEGER
);

CREATE TABLE IF NOT EXISTS photo_sets (
    set_id TEXT PRIMARY KEY,
    name TEXT NOT NULL,
    starred INTEGER NOT NULL DEFAULT 0,
    revision INTEGER NOT NULL DEFAULT 1,
    cover_asset_id TEXT REFERENCES photo_assets(asset_id),
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    deleted_at TEXT
);

CREATE TABLE IF NOT EXISTS photo_set_members (
    set_id TEXT NOT NULL REFERENCES photo_sets(set_id),
    asset_id TEXT NOT NULL REFERENCES photo_assets(asset_id),
    added_at TEXT NOT NULL,
    PRIMARY KEY (set_id,asset_id)
);
CREATE INDEX IF NOT EXISTS photo_set_members_asset ON photo_set_members(asset_id,set_id);
CREATE INDEX IF NOT EXISTS photo_set_members_added ON photo_set_members(set_id,added_at DESC,asset_id);

CREATE TABLE IF NOT EXISTS photo_change_receipts (
    receipt_id     TEXT PRIMARY KEY,
    operation      TEXT NOT NULL,
    asset_id       TEXT,
    settings_key   TEXT,
    set_id         TEXT REFERENCES photo_sets(set_id),
    before_revision INTEGER NOT NULL,
    after_revision INTEGER NOT NULL,
    before_json    TEXT NOT NULL,
    after_json     TEXT NOT NULL,
    created_at     TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS photo_change_receipts_asset
    ON photo_change_receipts(asset_id, receipt_id);
CREATE INDEX IF NOT EXISTS photo_change_receipts_set ON photo_change_receipts(set_id,receipt_id);
CREATE INDEX IF NOT EXISTS photo_change_receipts_operation ON photo_change_receipts(operation);
CREATE INDEX IF NOT EXISTS photo_change_receipts_xmp_file
    ON photo_change_receipts(CAST(json_extract(after_json,'$.file_id') AS TEXT)) WHERE operation='xmp_sync';
CREATE INDEX IF NOT EXISTS photo_change_receipts_xmp_sidecar
    ON photo_change_receipts(CAST(json_extract(after_json,'$.sync.sidecar.file_id') AS TEXT)) WHERE operation='xmp_sync';
CREATE INDEX IF NOT EXISTS photo_change_receipts_face_version
    ON photo_change_receipts(json_extract(before_json,'$.content_version_id'),receipt_id)
    WHERE operation='face_decision';

-- Assets with an original whose XMP sync token may differ from its receipt or
-- whose receipt retains a conflict. Discovery and filters use these candidates.
-- Derived like photo_timeline: absent from export and refilled by the triggers
-- below, which queue an asset whenever any token or eligibility input changes.
-- This flattenable view owns eligibility, extraction, and token comparisons for
-- queue maintenance, discovery, status, filters, and publication fences.
CREATE VIEW IF NOT EXISTS photo_xmp_inputs AS
SELECT inputs.*, token<>COALESCE(saved_token,'') AS pending FROM (
 SELECT facts.*, token_base || occupied || '|' || audit_active AS token FROM (
 SELECT f.file_id,f.node_id,f.asset_id,xr.receipt_id,
 COALESCE(json_extract(xr.after_json,'$.conflicts'),0) AS conflicts,
 json_extract(xr.after_json,'$.token') AS saved_token,
 (f.role IN ('raw','image') AND n.trashed_at IS NULL AND (xr.receipt_id IS NOT NULL OR f.confirmed_fields<>0 OR EXISTS(SELECT 1 FROM node_tags WHERE node_id=f.node_id) OR EXISTS(SELECT 1 FROM photo_files sf WHERE sf.sidecar_of_file_id=f.file_id))) AS eligible,
 h.generation_id IS NOT NULL AS extracted,
 COALESCE(t.orientation,1) AS orientation,
 (SELECT count(*) FROM photo_files WHERE asset_id=f.asset_id) AS members,
 EXISTS(SELECT 1 FROM nodes o WHERE o.parent_id=n.parent_id AND o.name=n.name || '.xmp' AND o.trashed_at IS NULL) AS occupied,
 EXISTS(SELECT 1 FROM audit_authority) AS audit_active,
 EXISTS(SELECT 1 FROM audit_memberships WHERE node_id=f.node_id) AS audited,
 f.revision || '|' || f.role || '|' || a.asset_id || '|' || a.revision || '|' || n.revision || '|' || n.current_version_id || '|' ||
 (h.generation_id IS NOT NULL) || ':' ||
 COALESCE(t.orientation,1) || '|' || (SELECT group_concat(member_revision, ',') FROM
 (SELECT n.id || ':' || n.revision || ':' || f.revision || ':' || COALESCE(f.sidecar_of_file_id,'') ||
 CASE WHEN EXISTS (SELECT 1 FROM audit_memberships m WHERE m.node_id=n.id) THEN ':audited' ELSE '' END AS member_revision
 FROM photo_files f JOIN nodes n ON n.id=f.node_id
 WHERE f.asset_id=a.asset_id ORDER BY n.id)) || '|' AS token_base
 FROM photo_files f JOIN photo_assets a ON a.asset_id=f.asset_id JOIN nodes n ON n.id=f.node_id
 LEFT JOIN content_versions xv ON xv.version_id=n.current_version_id
 LEFT JOIN source_metadata_heads h ON h.source_sha256=xv.blob_hash
 LEFT JOIN photo_technical_metadata t ON t.generation_id=h.generation_id
 LEFT JOIN photo_change_receipts xr INDEXED BY photo_change_receipts_xmp_file ON xr.operation='xmp_sync' AND CAST(json_extract(xr.after_json,'$.file_id') AS TEXT)=f.file_id
) facts
) inputs;

CREATE TABLE IF NOT EXISTS photo_xmp_unsettled (asset_id TEXT PRIMARY KEY) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS photo_xmp_unsettled_pending (asset_id TEXT PRIMARY KEY) WITHOUT ROWID;

CREATE TRIGGER IF NOT EXISTS photo_xmp_unsettled_refresh AFTER INSERT ON photo_xmp_unsettled_pending BEGIN
 DELETE FROM photo_xmp_unsettled WHERE asset_id=NEW.asset_id;
 INSERT INTO photo_xmp_unsettled(asset_id) SELECT NEW.asset_id WHERE EXISTS (
 SELECT 1 FROM photo_xmp_inputs WHERE asset_id=NEW.asset_id AND eligible AND (pending OR conflicts<>0));
 DELETE FROM photo_xmp_unsettled_pending WHERE asset_id=NEW.asset_id;
END;

CREATE TRIGGER IF NOT EXISTS photo_xmp_unsettled_file_insert AFTER INSERT ON photo_files BEGIN
    INSERT OR REPLACE INTO photo_xmp_unsettled_pending(asset_id)
    SELECT NEW.asset_id WHERE NEW.asset_id IS NOT NULL
    UNION SELECT asset_id FROM photo_files WHERE file_id = NEW.sidecar_of_file_id AND asset_id IS NOT NULL;
END;

CREATE TRIGGER IF NOT EXISTS photo_xmp_unsettled_file_update AFTER UPDATE ON photo_files BEGIN
    INSERT OR REPLACE INTO photo_xmp_unsettled_pending(asset_id)
    SELECT asset_id FROM photo_files WHERE file_id IN (NEW.file_id, NEW.sidecar_of_file_id, OLD.sidecar_of_file_id) AND asset_id IS NOT NULL
    UNION SELECT OLD.asset_id WHERE OLD.asset_id IS NOT NULL;
END;

CREATE TRIGGER IF NOT EXISTS photo_xmp_unsettled_file_delete AFTER DELETE ON photo_files BEGIN
    INSERT OR REPLACE INTO photo_xmp_unsettled_pending(asset_id)
    SELECT OLD.asset_id WHERE OLD.asset_id IS NOT NULL
    UNION SELECT asset_id FROM photo_files WHERE file_id = OLD.sidecar_of_file_id AND asset_id IS NOT NULL;
END;

CREATE TRIGGER IF NOT EXISTS photo_xmp_unsettled_asset_insert AFTER INSERT ON photo_assets BEGIN
    INSERT OR REPLACE INTO photo_xmp_unsettled_pending(asset_id) VALUES(NEW.asset_id);
END;

CREATE TRIGGER IF NOT EXISTS photo_xmp_unsettled_asset_update AFTER UPDATE OF revision ON photo_assets BEGIN
    INSERT OR REPLACE INTO photo_xmp_unsettled_pending(asset_id) VALUES(NEW.asset_id);
END;

-- A node is a member, or a sidecar whose name pairs with a sibling original.
-- Trashing an original removes its asset's work; later sidecar updates only
-- matter while another original in that asset or a paired sibling stays live.
CREATE TRIGGER IF NOT EXISTS photo_xmp_unsettled_node_update
AFTER UPDATE OF revision, current_version_id, trashed_at, name, parent_id ON nodes
WHEN EXISTS (SELECT 1 FROM photo_files p WHERE p.node_id=NEW.id AND (NEW.trashed_at IS NULL OR p.role IN ('raw','image')
 OR EXISTS (SELECT 1 FROM photo_files f JOIN nodes n ON n.id=f.node_id WHERE f.asset_id=p.asset_id AND f.role IN ('raw','image') AND n.trashed_at IS NULL)))
 OR substr(OLD.name,-4)='.xmp' AND EXISTS (SELECT 1 FROM nodes o JOIN photo_files f ON f.node_id=o.id
 WHERE o.parent_id=OLD.parent_id AND o.name=substr(OLD.name,1,length(OLD.name)-4) AND o.trashed_at IS NULL)
 OR substr(NEW.name,-4)='.xmp' AND EXISTS (SELECT 1 FROM nodes o JOIN photo_files f ON f.node_id=o.id
 WHERE o.parent_id=NEW.parent_id AND o.name=substr(NEW.name,1,length(NEW.name)-4) AND o.trashed_at IS NULL) BEGIN
    INSERT OR REPLACE INTO photo_xmp_unsettled_pending(asset_id)
    SELECT asset_id FROM photo_files WHERE node_id = NEW.id AND asset_id IS NOT NULL
    UNION SELECT f.asset_id FROM nodes o JOIN photo_files f ON f.node_id = o.id
    WHERE substr(NEW.name, -4) = '.xmp' AND o.parent_id = NEW.parent_id AND o.name = substr(NEW.name, 1, length(NEW.name) - 4) AND f.asset_id IS NOT NULL
    UNION SELECT f.asset_id FROM nodes o JOIN photo_files f ON f.node_id = o.id
    WHERE substr(OLD.name, -4) = '.xmp' AND o.parent_id = OLD.parent_id AND o.name = substr(OLD.name, 1, length(OLD.name) - 4) AND f.asset_id IS NOT NULL;
END;

CREATE TRIGGER IF NOT EXISTS photo_xmp_unsettled_node_insert AFTER INSERT ON nodes
WHEN substr(NEW.name, -4) = '.xmp' BEGIN
    INSERT OR REPLACE INTO photo_xmp_unsettled_pending(asset_id)
    SELECT f.asset_id FROM nodes o JOIN photo_files f ON f.node_id = o.id
    WHERE o.parent_id = NEW.parent_id AND o.name = substr(NEW.name, 1, length(NEW.name) - 4) AND f.asset_id IS NOT NULL;
END;

CREATE TRIGGER IF NOT EXISTS photo_xmp_unsettled_node_delete AFTER DELETE ON nodes
WHEN substr(OLD.name, -4) = '.xmp' BEGIN
    INSERT OR REPLACE INTO photo_xmp_unsettled_pending(asset_id)
    SELECT f.asset_id FROM nodes o JOIN photo_files f ON f.node_id = o.id
    WHERE o.parent_id = OLD.parent_id AND o.name = substr(OLD.name, 1, length(OLD.name) - 4) AND f.asset_id IS NOT NULL;
END;

CREATE TRIGGER IF NOT EXISTS photo_xmp_unsettled_membership_insert AFTER INSERT ON audit_memberships BEGIN
    INSERT OR IGNORE INTO photo_xmp_unsettled(asset_id)
    SELECT asset_id FROM photo_xmp_inputs WHERE eligible AND asset_id IN (SELECT asset_id FROM photo_files WHERE node_id = NEW.node_id);
END;

CREATE TRIGGER IF NOT EXISTS photo_xmp_unsettled_membership_delete AFTER DELETE ON audit_memberships BEGIN
    INSERT OR IGNORE INTO photo_xmp_unsettled(asset_id)
    SELECT asset_id FROM photo_xmp_inputs WHERE eligible AND asset_id IN (SELECT asset_id FROM photo_files WHERE node_id = OLD.node_id);
END;

CREATE TRIGGER IF NOT EXISTS photo_xmp_unsettled_authority_insert AFTER INSERT ON audit_authority BEGIN
    INSERT OR IGNORE INTO photo_xmp_unsettled(asset_id)
    SELECT asset_id FROM photo_xmp_inputs WHERE eligible;
END;

CREATE TRIGGER IF NOT EXISTS photo_xmp_unsettled_authority_delete AFTER DELETE ON audit_authority BEGIN
    INSERT OR IGNORE INTO photo_xmp_unsettled(asset_id)
    SELECT asset_id FROM photo_xmp_inputs WHERE eligible;
END;

CREATE TRIGGER IF NOT EXISTS photo_xmp_unsettled_technical_insert AFTER INSERT ON photo_technical_metadata BEGIN
    INSERT OR REPLACE INTO photo_xmp_unsettled_pending(asset_id)
    SELECT DISTINCT f.asset_id FROM source_metadata_heads h
    JOIN content_versions v ON v.blob_hash = h.source_sha256
    JOIN photo_files f ON f.node_id = v.node_id
    WHERE h.generation_id = NEW.generation_id AND f.asset_id IS NOT NULL;
END;

CREATE TRIGGER IF NOT EXISTS photo_xmp_unsettled_technical_delete AFTER DELETE ON photo_technical_metadata BEGIN
    INSERT OR REPLACE INTO photo_xmp_unsettled_pending(asset_id)
    SELECT DISTINCT f.asset_id FROM source_metadata_heads h
    JOIN content_versions v ON v.blob_hash = h.source_sha256
    JOIN photo_files f ON f.node_id = v.node_id
    WHERE h.generation_id = OLD.generation_id AND f.asset_id IS NOT NULL;
END;

CREATE TRIGGER IF NOT EXISTS photo_xmp_unsettled_head_insert AFTER INSERT ON source_metadata_heads BEGIN
    INSERT OR REPLACE INTO photo_xmp_unsettled_pending(asset_id)
    SELECT DISTINCT f.asset_id FROM content_versions v JOIN photo_files f ON f.node_id = v.node_id
    WHERE v.blob_hash = NEW.source_sha256 AND f.asset_id IS NOT NULL;
END;

CREATE TRIGGER IF NOT EXISTS photo_xmp_unsettled_head_update AFTER UPDATE ON source_metadata_heads BEGIN
    INSERT OR REPLACE INTO photo_xmp_unsettled_pending(asset_id)
    SELECT DISTINCT f.asset_id FROM content_versions v JOIN photo_files f ON f.node_id = v.node_id
    WHERE v.blob_hash IN (NEW.source_sha256, OLD.source_sha256) AND f.asset_id IS NOT NULL;
END;

CREATE TRIGGER IF NOT EXISTS photo_xmp_unsettled_head_delete AFTER DELETE ON source_metadata_heads BEGIN
    INSERT OR REPLACE INTO photo_xmp_unsettled_pending(asset_id)
    SELECT DISTINCT f.asset_id FROM content_versions v JOIN photo_files f ON f.node_id = v.node_id
    WHERE v.blob_hash = OLD.source_sha256 AND f.asset_id IS NOT NULL;
END;

CREATE TRIGGER IF NOT EXISTS photo_xmp_unsettled_receipt_insert AFTER INSERT ON photo_change_receipts
WHEN NEW.operation = 'xmp_sync' BEGIN
    INSERT OR REPLACE INTO photo_xmp_unsettled_pending(asset_id)
    SELECT asset_id FROM photo_files WHERE file_id = CAST(json_extract(NEW.after_json, '$.file_id') AS TEXT) AND asset_id IS NOT NULL;
END;

CREATE TRIGGER IF NOT EXISTS photo_xmp_unsettled_receipt_update AFTER UPDATE ON photo_change_receipts
WHEN OLD.operation = 'xmp_sync' OR NEW.operation = 'xmp_sync' BEGIN
    INSERT OR REPLACE INTO photo_xmp_unsettled_pending(asset_id)
    SELECT asset_id FROM photo_files WHERE file_id IN (CAST(json_extract(NEW.after_json, '$.file_id') AS TEXT),
        CAST(json_extract(OLD.after_json, '$.file_id') AS TEXT)) AND asset_id IS NOT NULL;
END;

CREATE TRIGGER IF NOT EXISTS photo_xmp_unsettled_receipt_delete AFTER DELETE ON photo_change_receipts
WHEN OLD.operation = 'xmp_sync' BEGIN
    INSERT OR REPLACE INTO photo_xmp_unsettled_pending(asset_id)
    SELECT asset_id FROM photo_files WHERE file_id = CAST(json_extract(OLD.after_json, '$.file_id') AS TEXT) AND asset_id IS NOT NULL;
END;

CREATE TABLE IF NOT EXISTS persons (
    key_face_id TEXT REFERENCES photo_faces(face_id) ON DELETE SET NULL DEFERRABLE INITIALLY DEFERRED,
    person_id TEXT PRIMARY KEY NOT NULL,
    display_name TEXT NOT NULL,
    display_name_folded TEXT NOT NULL,
    origin TEXT NOT NULL,
    state TEXT NOT NULL,
    revision INTEGER NOT NULL DEFAULT 1 CHECK (revision >= 1),
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS person_identities (
    identity_id TEXT PRIMARY KEY NOT NULL,
    person_id TEXT NOT NULL REFERENCES persons(person_id) ON DELETE CASCADE,
    kind TEXT NOT NULL,
    value_normalized TEXT NOT NULL,
    value_display TEXT NOT NULL,
    scope_kind TEXT NOT NULL,
    scope_value TEXT NOT NULL,
    normalization TEXT NOT NULL,
    origin TEXT NOT NULL,
    evidence_kind TEXT NOT NULL,
    evidence_id TEXT NOT NULL,
    confidence TEXT NOT NULL,
    recorded_at TEXT NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS person_identities_identifier
    ON person_identities(person_id, kind, scope_kind, scope_value, value_normalized) WHERE kind <> 'name_alias';
CREATE UNIQUE INDEX IF NOT EXISTS person_identities_alias
    ON person_identities(person_id, value_normalized) WHERE kind = 'name_alias';
CREATE INDEX IF NOT EXISTS person_identities_value
    ON person_identities(value_normalized, kind, scope_kind, scope_value, person_id);

CREATE TABLE IF NOT EXISTS person_external_identities (
    person_id TEXT NOT NULL REFERENCES persons(person_id) ON DELETE CASCADE,
    system TEXT NOT NULL,
    archive_id TEXT NOT NULL,
    uid TEXT NOT NULL,
    uid_kind TEXT NOT NULL,
    uid_state TEXT NOT NULL,
    last_seen_revision INTEGER,
    display_name_snapshot TEXT NOT NULL,
    linked_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    PRIMARY KEY (system, archive_id, uid)
);
CREATE UNIQUE INDEX IF NOT EXISTS person_external_current
    ON person_external_identities(person_id, system, archive_id) WHERE uid_state = 'current';

CREATE TABLE IF NOT EXISTS person_external_uid_aliases (
    system TEXT NOT NULL,
    archive_id TEXT NOT NULL,
    retired_uid TEXT NOT NULL,
    surviving_uid TEXT NOT NULL,
    observed_at TEXT NOT NULL,
    PRIMARY KEY (system, archive_id, retired_uid)
);
CREATE INDEX IF NOT EXISTS person_external_alias_target
    ON person_external_uid_aliases(system, archive_id, surviving_uid);

CREATE TABLE IF NOT EXISTS person_aliases (
    retired_person_id TEXT PRIMARY KEY NOT NULL,
    surviving_person_id TEXT,
    reason TEXT NOT NULL,
    retired_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS person_merges (
    merge_id TEXT PRIMARY KEY NOT NULL,
    operation_id TEXT NOT NULL UNIQUE,
    request_sha256 TEXT NOT NULL,
    survivor_person_id TEXT NOT NULL,
    absorbed_person_id TEXT NOT NULL,
    absorbed_display_name TEXT NOT NULL,
    moved_json BLOB NOT NULL,
    survivor_revision_before INTEGER NOT NULL,
    survivor_revision_after INTEGER NOT NULL,
    created_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS custodian_assignments (
    assignment_id TEXT PRIMARY KEY NOT NULL,
    scope_kind TEXT NOT NULL,
    ingest_id TEXT REFERENCES ingests(id) ON DELETE CASCADE,
    package_id TEXT,
    package_record_id TEXT,
    node_id INTEGER REFERENCES nodes(id) ON DELETE CASCADE,
    content_version_id TEXT REFERENCES content_versions(version_id) ON DELETE CASCADE,
    person_id TEXT REFERENCES persons(person_id) ON DELETE SET NULL,
    raw_label TEXT NOT NULL,
    raw_label_folded TEXT NOT NULL,
    rank TEXT NOT NULL,
    basis TEXT NOT NULL,
    source_ref TEXT NOT NULL,
    revision INTEGER NOT NULL DEFAULT 1 CHECK (revision >= 1),
    recorded_at TEXT NOT NULL,
    retired_at TEXT
);
CREATE UNIQUE INDEX IF NOT EXISTS custodian_primary_collection
    ON custodian_assignments(ingest_id) WHERE scope_kind='collection' AND rank='primary' AND retired_at IS NULL;
CREATE UNIQUE INDEX IF NOT EXISTS custodian_primary_package
    ON custodian_assignments(package_id, package_record_id) WHERE scope_kind='package' AND rank='primary' AND retired_at IS NULL;
CREATE UNIQUE INDEX IF NOT EXISTS custodian_primary_document
    ON custodian_assignments(content_version_id) WHERE scope_kind='document' AND rank='primary' AND retired_at IS NULL;

CREATE TABLE IF NOT EXISTS person_document_assertions (
	photo_mark INTEGER NOT NULL DEFAULT 0 CHECK (photo_mark IN (0,1)),
    assertion_id TEXT PRIMARY KEY NOT NULL,
    content_version_id TEXT NOT NULL REFERENCES content_versions(version_id) ON DELETE CASCADE,
    person_id TEXT NOT NULL REFERENCES persons(person_id) ON DELETE CASCADE,
    role TEXT NOT NULL,
    action TEXT NOT NULL,
    note TEXT NOT NULL,
    recorded_at TEXT NOT NULL,
    revision INTEGER NOT NULL DEFAULT 1 CHECK (revision >= 1),
    UNIQUE (content_version_id, person_id, role)
);

CREATE TABLE IF NOT EXISTS photo_face_scans (
 content_version_id TEXT NOT NULL REFERENCES content_versions(version_id) ON DELETE CASCADE,
 detector_fingerprint TEXT NOT NULL,
 PRIMARY KEY(content_version_id,detector_fingerprint)
);

CREATE TABLE IF NOT EXISTS photo_faces (
    roll REAL,
    facing REAL,
    eyes_open INTEGER,
    smile INTEGER,
    detector_fingerprint TEXT,
    face_id TEXT PRIMARY KEY NOT NULL,
    content_version_id TEXT NOT NULL REFERENCES content_versions(version_id) ON DELETE CASCADE,
    x REAL NOT NULL,
    y REAL NOT NULL,
    width REAL NOT NULL,
    height REAL NOT NULL,
    revision INTEGER NOT NULL DEFAULT 1 CHECK (revision >= 1),
    assertion_id TEXT REFERENCES person_document_assertions(assertion_id),
    created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS photo_faces_version ON photo_faces(content_version_id,face_id);
CREATE INDEX IF NOT EXISTS photo_faces_assertion ON photo_faces(assertion_id,content_version_id);

CREATE TABLE IF NOT EXISTS person_match_candidates (
    candidate_id TEXT PRIMARY KEY NOT NULL,
    actor_key TEXT NOT NULL,
    display_name TEXT NOT NULL,
    suggested_person_id TEXT,
    reason TEXT NOT NULL,
    evidence_json BLOB NOT NULL,
    evidence_sha256 TEXT NOT NULL,
    occurrence_count INTEGER NOT NULL CHECK (occurrence_count >= 1),
    revision INTEGER NOT NULL DEFAULT 1 CHECK (revision >= 1),
    state TEXT NOT NULL,
    decided_person_id TEXT,
    created_at TEXT NOT NULL,
    decided_at TEXT
);
CREATE INDEX IF NOT EXISTS person_candidate_state
    ON person_match_candidates(state, created_at, candidate_id);
CREATE UNIQUE INDEX IF NOT EXISTS person_candidate_identity
    ON person_match_candidates(actor_key, suggested_person_id, reason, evidence_sha256) WHERE suggested_person_id IS NOT NULL;
CREATE UNIQUE INDEX IF NOT EXISTS person_candidate_identity_unsuggested
    ON person_match_candidates(actor_key, reason, evidence_sha256) WHERE suggested_person_id IS NULL;

CREATE TABLE IF NOT EXISTS document_people_state (
    singleton INTEGER PRIMARY KEY CHECK (singleton = 1),
    binding_epoch INTEGER NOT NULL CHECK (binding_epoch > 0),
    publication_epoch INTEGER NOT NULL DEFAULT 1 CHECK (publication_epoch > 0),
    resolver_fingerprint TEXT NOT NULL DEFAULT '',
    updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS document_people_builds (
    operation_id TEXT PRIMARY KEY NOT NULL,
    request_sha256 TEXT NOT NULL, resolver_fingerprint TEXT NOT NULL,
    target_epoch INTEGER NOT NULL, state TEXT NOT NULL,
    scanned INTEGER NOT NULL DEFAULT 0, published INTEGER NOT NULL DEFAULT 0,
    failed INTEGER NOT NULL DEFAULT 0, started_at TEXT NOT NULL,
    updated_at TEXT NOT NULL, finished_at TEXT NOT NULL DEFAULT ''
);

CREATE TABLE IF NOT EXISTS document_people_generations (
    generation_id TEXT PRIMARY KEY NOT NULL,
    content_version_id TEXT NOT NULL REFERENCES content_versions(version_id) ON DELETE CASCADE,
    inputs_sha256 TEXT NOT NULL, resolver_fingerprint TEXT NOT NULL,
    canonical_json BLOB NOT NULL, checksum TEXT NOT NULL, created_at TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS document_people_generations_version ON document_people_generations(content_version_id);

CREATE TRIGGER IF NOT EXISTS document_people_generations_immutable_update
BEFORE UPDATE ON document_people_generations BEGIN
    SELECT RAISE(ABORT, 'document people generations are immutable');
END;

CREATE TABLE IF NOT EXISTS document_people_heads (
    content_version_id TEXT PRIMARY KEY REFERENCES content_versions(version_id) ON DELETE CASCADE,
    event_generation_id TEXT NOT NULL, inputs_sha256 TEXT NOT NULL, generation_id TEXT NOT NULL,
    unresolved_actors INTEGER NOT NULL, suppressed_actors INTEGER NOT NULL, candidate_overflow INTEGER NOT NULL,
    resolver_fingerprint TEXT NOT NULL, binding_epoch INTEGER NOT NULL, node_revision INTEGER NOT NULL,
    edge_count INTEGER NOT NULL CHECK (edge_count >= 0),
    state TEXT NOT NULL, failure_reason TEXT NOT NULL, published_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS document_people (
    content_version_id TEXT NOT NULL REFERENCES content_versions(version_id) ON DELETE CASCADE,
    node_id INTEGER NOT NULL REFERENCES nodes(id) ON DELETE CASCADE,
    person_id TEXT NOT NULL REFERENCES persons(person_id) ON DELETE CASCADE,
    generation_id TEXT NOT NULL, role TEXT NOT NULL, actor_key TEXT NOT NULL,
    evidence_kind TEXT NOT NULL, evidence_id TEXT NOT NULL, confidence TEXT NOT NULL, basis TEXT NOT NULL,
    raw_label TEXT NOT NULL, claim_count INTEGER NOT NULL CHECK (claim_count >= 1),
    first_axis_key TEXT, last_axis_key TEXT,
    sensitive INTEGER NOT NULL CHECK (sensitive IN (0, 1)),
    PRIMARY KEY (content_version_id, person_id, role, actor_key, evidence_kind, evidence_id)
);
CREATE INDEX IF NOT EXISTS document_people_person ON document_people(person_id, content_version_id);
CREATE INDEX IF NOT EXISTS document_people_node ON document_people(node_id);

-- Invalidate before version or node deletion cascades remove assertions.
CREATE TRIGGER IF NOT EXISTS content_versions_invalidate_person_bindings
BEFORE DELETE ON content_versions
WHEN EXISTS (SELECT 1 FROM person_document_assertions WHERE content_version_id=OLD.version_id)
BEGIN
    UPDATE document_people_state SET binding_epoch=binding_epoch+1,
        updated_at=strftime('%Y-%m-%dT%H:%M:%fZ','now') WHERE singleton=1;
END;

CREATE TABLE IF NOT EXISTS person_splits (
    operation_id TEXT PRIMARY KEY NOT NULL,
    request_sha256 TEXT NOT NULL,
    receipt_json BLOB NOT NULL,
    created_at TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS persons_name_folded ON persons(display_name_folded, person_id);
CREATE INDEX IF NOT EXISTS person_document_assertions_person ON person_document_assertions(person_id, role, action, recorded_at);
CREATE INDEX IF NOT EXISTS person_identities_person ON person_identities(person_id, kind);
CREATE INDEX IF NOT EXISTS person_external_person ON person_external_identities(person_id);
CREATE INDEX IF NOT EXISTS custodian_assignments_person ON custodian_assignments(person_id, scope_kind);
CREATE INDEX IF NOT EXISTS custodian_assignments_node ON custodian_assignments(node_id);
CREATE INDEX IF NOT EXISTS custodian_assignments_version ON custodian_assignments(content_version_id);

-- Mailbox containers retain ordered ordinary blobs without changing pack v1.
CREATE TABLE IF NOT EXISTS mailbox_containers (
    id TEXT PRIMARY KEY,
    owner TEXT NOT NULL,
    sha256 TEXT NOT NULL,
    size INTEGER NOT NULL CHECK(size > 0),
    format TEXT NOT NULL,
    state TEXT NOT NULL,
    created_at TEXT NOT NULL,
    manifest_sha256 TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS mailbox_containers_owner ON mailbox_containers(owner,state);
CREATE TABLE IF NOT EXISTS mailbox_chunks (
    container_id TEXT NOT NULL REFERENCES mailbox_containers(id) ON DELETE CASCADE,
    chunk_index INTEGER NOT NULL CHECK(chunk_index >= 0),
    blob_hash TEXT NOT NULL REFERENCES blobs(hash),
    size INTEGER NOT NULL CHECK(size > 0),
    PRIMARY KEY(container_id,chunk_index)
);
CREATE INDEX IF NOT EXISTS mailbox_chunks_blob ON mailbox_chunks(blob_hash);
CREATE TABLE IF NOT EXISTS mailbox_archives (
    id TEXT PRIMARY KEY,
    owner TEXT NOT NULL,
    description TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS mailbox_transfer_receipts (
    id TEXT PRIMARY KEY,
    archive_id TEXT NOT NULL REFERENCES mailbox_archives(id),
    source_ref TEXT NOT NULL,
    target_version_id TEXT NOT NULL REFERENCES content_versions(version_id),
    document_publication_id TEXT NOT NULL REFERENCES email_document_publications(operation_id),
    receipt_json TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS mailbox_transfer_versions ON mailbox_transfer_receipts(target_version_id);
CREATE INDEX IF NOT EXISTS mailbox_transfer_receipts_source ON mailbox_transfer_receipts(archive_id, source_ref);
CREATE TABLE IF NOT EXISTS mailbox_jobs (
    id TEXT PRIMARY KEY,
    owner TEXT NOT NULL,
    container_id TEXT NOT NULL REFERENCES mailbox_containers(id),
    state TEXT NOT NULL,
    claim TEXT NOT NULL,
    job_json TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS mailbox_jobs_state ON mailbox_jobs(state,owner,id);
CREATE TABLE IF NOT EXISTS mailbox_occurrences (
    job_id TEXT NOT NULL REFERENCES mailbox_jobs(id),
    ordinal INTEGER NOT NULL CHECK(ordinal > 0),
    receipt_id TEXT REFERENCES mailbox_transfer_receipts(id),
    occurrence_json TEXT NOT NULL,
    PRIMARY KEY(job_id,ordinal)
);

-- Derived pixels rebuild locally and are omitted from metadata backups.
-- Unavailable rows record previews whose verified bytes cannot be measured.
-- Go validates state and score presence on every write and read.
CREATE TABLE IF NOT EXISTS photo_quality_signals (
 content_version_id TEXT NOT NULL REFERENCES content_versions(version_id) ON DELETE CASCADE,
 evaluator_fingerprint TEXT NOT NULL,
 state TEXT NOT NULL,
 focus REAL, blur REAL, brightness REAL,
 color_red REAL, color_green REAL, color_blue REAL,
 framing REAL, aesthetics REAL,
 face_reports_json TEXT,
 face_inputs TEXT NOT NULL DEFAULT '',
 PRIMARY KEY(content_version_id,evaluator_fingerprint)
);
CREATE TABLE IF NOT EXISTS photo_hidden_credentials (
    singleton INTEGER PRIMARY KEY,
    passcode_hash TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS photo_hidden_lockout (
    singleton INTEGER PRIMARY KEY,
    locked_until TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS photo_hidden_failures (
    failure_id INTEGER PRIMARY KEY,
    occurred_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS person_candidate_faces (
    candidate_id TEXT NOT NULL REFERENCES person_match_candidates(candidate_id) ON DELETE CASCADE,
    face_id TEXT NOT NULL,
    content_version_id TEXT NOT NULL,
    PRIMARY KEY(candidate_id,face_id,content_version_id)
);
CREATE INDEX IF NOT EXISTS person_candidate_faces_face ON person_candidate_faces(face_id,candidate_id);
CREATE INDEX IF NOT EXISTS person_candidate_faces_version ON person_candidate_faces(content_version_id,candidate_id);
CREATE TRIGGER IF NOT EXISTS person_candidate_faces_insert AFTER INSERT ON person_match_candidates WHEN NEW.reason='face_match' BEGIN
 INSERT OR IGNORE INTO person_candidate_faces SELECT NEW.candidate_id,json_extract(e.value,'$.evidence_id'),json_extract(e.value,'$.content_version_id') FROM json_each(CAST(NEW.evidence_json AS TEXT)) e WHERE json_extract(e.value,'$.evidence_kind')='face';
END;
CREATE TRIGGER IF NOT EXISTS person_candidate_faces_update AFTER UPDATE OF evidence_json ON person_match_candidates WHEN NEW.reason='face_match' BEGIN
 DELETE FROM person_candidate_faces WHERE candidate_id=NEW.candidate_id;
 INSERT OR IGNORE INTO person_candidate_faces SELECT NEW.candidate_id,json_extract(e.value,'$.evidence_id'),json_extract(e.value,'$.content_version_id') FROM json_each(CAST(NEW.evidence_json AS TEXT)) e WHERE json_extract(e.value,'$.evidence_kind')='face';
END;

CREATE TABLE IF NOT EXISTS photo_checkouts (
    checkout_id TEXT PRIMARY KEY,
    selection_json TEXT NOT NULL,
    skipped_photos_json TEXT NOT NULL DEFAULT '[]',
    skipped_photo_count INTEGER NOT NULL DEFAULT 0,
    byte_limit INTEGER NOT NULL,
    created_at TEXT NOT NULL,
    destination TEXT,
    operation_id TEXT,
    last_operation_id TEXT,
    destination_identity TEXT NOT NULL DEFAULT '',
    destination_reserved INTEGER NOT NULL DEFAULT 0,
    retirement_requested INTEGER NOT NULL DEFAULT 0,
    state TEXT NOT NULL DEFAULT 'unbound',
    error TEXT NOT NULL DEFAULT '',
    retention_released INTEGER NOT NULL DEFAULT 0,
    retired_at TEXT
);
CREATE TABLE IF NOT EXISTS photo_checkout_entries (
    checkout_id TEXT NOT NULL REFERENCES photo_checkouts(checkout_id),
    file_id TEXT NOT NULL,
    asset_id TEXT NOT NULL,
    version_id TEXT NOT NULL,
    blob_hash TEXT NOT NULL,
    sidecar_of_file_id TEXT,
    size INTEGER NOT NULL,
    relative_path TEXT NOT NULL,
    published INTEGER NOT NULL DEFAULT 0,
    base_held INTEGER NOT NULL DEFAULT 0,
    observed_identity TEXT NOT NULL DEFAULT '',
    observed_hash TEXT NOT NULL DEFAULT '',
    observed_size INTEGER NOT NULL DEFAULT 0,
    observed_mtime TEXT NOT NULL DEFAULT '',
    observed_since TEXT NOT NULL DEFAULT '',
    working_state TEXT NOT NULL DEFAULT 'unobserved',
    PRIMARY KEY (checkout_id,file_id)
);
CREATE INDEX IF NOT EXISTS photo_checkout_entries_version ON photo_checkout_entries(version_id);
CREATE INDEX IF NOT EXISTS photo_change_receipts_checkout_commit ON photo_change_receipts(
    json_extract(after_json,'$.operation_id'), json_extract(after_json,'$.file_id')
) WHERE operation='checkout_commit';

-- Machine-written photo descriptions awaiting an owner decision, one row per
-- source version and producer. Accepting a field moves it to the authored
-- fields and clears it here. The resolved columns remember what the owner has
-- already decided, so a description regenerated after restore (awaiting=1)
-- offers only what is still open. text_settled marks a restored row whose text
-- had nothing left to decide, so it regenerates only its rotation.
CREATE TABLE IF NOT EXISTS photo_suggestions (
    id                   INTEGER PRIMARY KEY,
    suggestion_id        TEXT NOT NULL UNIQUE,
    content_version_id   TEXT NOT NULL REFERENCES content_versions(version_id) ON DELETE CASCADE,
    producer_fingerprint TEXT NOT NULL,
    rotation             INTEGER,
    caption              TEXT NOT NULL DEFAULT '',
    tags_json            TEXT NOT NULL DEFAULT '[]',
    visible_text         TEXT NOT NULL DEFAULT '',
    dismissed            INTEGER NOT NULL DEFAULT 0 CHECK (dismissed IN (0,1)),
    caption_resolved     INTEGER NOT NULL DEFAULT 0 CHECK (caption_resolved IN (0,1)),
    resolved_tags_json   TEXT NOT NULL DEFAULT '[]',
    awaiting             INTEGER NOT NULL DEFAULT 0 CHECK (awaiting IN (0,1)),
    text_settled         INTEGER NOT NULL DEFAULT 0 CHECK (text_settled IN (0,1)),
    created_at           TEXT NOT NULL,
    UNIQUE (content_version_id, producer_fingerprint)
);

-- Pending text only. Tags join with a private-use token (char(57344)) so a
-- phrase cannot span two tags.
CREATE VIRTUAL TABLE IF NOT EXISTS photo_suggestion_fts USING fts5(caption, tags, visible_text, tokenize="unicode61 remove_diacritics 0 categories 'L* N* Co M*'");
CREATE TRIGGER IF NOT EXISTS photo_suggestion_fts_insert AFTER INSERT ON photo_suggestions
WHEN new.caption<>'' OR new.tags_json<>'[]' OR new.visible_text<>'' BEGIN
    INSERT INTO photo_suggestion_fts(rowid,caption,tags,visible_text)
    VALUES(new.id,docbank_match_text_v1(new.caption),docbank_match_text_v1((SELECT group_concat(value,' '||char(57344)||' ') FROM json_each(new.tags_json))),docbank_match_text_v1(new.visible_text));
END;
CREATE TRIGGER IF NOT EXISTS photo_suggestion_fts_update AFTER UPDATE OF caption,tags_json,visible_text ON photo_suggestions BEGIN
    DELETE FROM photo_suggestion_fts WHERE rowid=old.id;
    INSERT INTO photo_suggestion_fts(rowid,caption,tags,visible_text)
    SELECT new.id,docbank_match_text_v1(new.caption),docbank_match_text_v1((SELECT group_concat(value,' '||char(57344)||' ') FROM json_each(new.tags_json))),docbank_match_text_v1(new.visible_text)
    WHERE new.caption<>'' OR new.tags_json<>'[]' OR new.visible_text<>'';
END;
CREATE TRIGGER IF NOT EXISTS photo_suggestion_fts_delete AFTER DELETE ON photo_suggestions BEGIN
    DELETE FROM photo_suggestion_fts WHERE rowid=old.id;
END;

-- Tag names, so a photo matches text search by any tag assigned to it. Rows
-- key on the tag ID because SQLite does not guarantee the implicit rowid of tags
-- stays stable across VACUUM.
CREATE VIRTUAL TABLE IF NOT EXISTS tag_fts USING fts5(name, tag_id UNINDEXED, tokenize="unicode61 remove_diacritics 0 categories 'L* N* Co M*'");
CREATE TRIGGER IF NOT EXISTS tag_fts_insert AFTER INSERT ON tags BEGIN
    INSERT INTO tag_fts(name,tag_id) VALUES(docbank_match_text_v1(new.name),new.id);
END;
CREATE TRIGGER IF NOT EXISTS tag_fts_update AFTER UPDATE OF name ON tags BEGIN
    DELETE FROM tag_fts WHERE tag_id=old.id;
    INSERT INTO tag_fts(name,tag_id) VALUES(docbank_match_text_v1(new.name),new.id);
END;
CREATE TRIGGER IF NOT EXISTS tag_fts_delete AFTER DELETE ON tags BEGIN
    DELETE FROM tag_fts WHERE tag_id=old.id;
END;

CREATE TABLE IF NOT EXISTS vault_change_head (
    singleton INTEGER PRIMARY KEY,
    epoch TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS vault_changes (
    seq INTEGER PRIMARY KEY,
    kind TEXT NOT NULL,
    node_id INTEGER NOT NULL,
    node_revision INTEGER NOT NULL
);

-- Membership epochs are local derived state, rebuilt from retained authority.
CREATE TABLE IF NOT EXISTS vector_membership_epochs (
    vector_space_id TEXT PRIMARY KEY,
    revision INTEGER NOT NULL
);

CREATE TRIGGER IF NOT EXISTS vector_source_embedding_heads_insert
AFTER INSERT ON embedding_heads
BEGIN
    INSERT INTO vector_membership_epochs(vector_space_id,revision)
    SELECT DISTINCT vector_space_id,1 FROM (SELECT NEW.vector_space_id AS vector_space_id) WHERE 1
    ON CONFLICT(vector_space_id) DO UPDATE SET revision=revision+1;
END;

CREATE TRIGGER IF NOT EXISTS vector_source_embedding_heads_update
AFTER UPDATE OF content_version_id,binding_id,input_kind,embedding_set_id,vector_space_id,profile_fingerprint ON embedding_heads
WHEN OLD.content_version_id IS NOT NEW.content_version_id OR OLD.binding_id IS NOT NEW.binding_id OR OLD.input_kind IS NOT NEW.input_kind OR OLD.embedding_set_id IS NOT NEW.embedding_set_id OR OLD.vector_space_id IS NOT NEW.vector_space_id OR OLD.profile_fingerprint IS NOT NEW.profile_fingerprint
BEGIN
    INSERT INTO vector_membership_epochs(vector_space_id,revision)
    SELECT DISTINCT vector_space_id,1 FROM (SELECT OLD.vector_space_id AS vector_space_id UNION SELECT NEW.vector_space_id AS vector_space_id) WHERE 1
    ON CONFLICT(vector_space_id) DO UPDATE SET revision=revision+1;
END;

CREATE TRIGGER IF NOT EXISTS vector_source_embedding_heads_delete
AFTER DELETE ON embedding_heads
BEGIN
    INSERT INTO vector_membership_epochs(vector_space_id,revision)
    SELECT DISTINCT vector_space_id,1 FROM (SELECT OLD.vector_space_id AS vector_space_id) WHERE 1
    ON CONFLICT(vector_space_id) DO UPDATE SET revision=revision+1;
END;

CREATE TRIGGER IF NOT EXISTS vector_source_rendition_heads_insert
AFTER INSERT ON rendition_heads
BEGIN
    INSERT INTO vector_membership_epochs(vector_space_id,revision)
    SELECT DISTINCT h.vector_space_id,1 FROM embedding_heads h
    JOIN embedding_sets es ON es.embedding_set_id=h.embedding_set_id
    JOIN embedding_input_generations g ON g.generation_id=es.input_generation_id
    WHERE es.input_kind<>'image' AND ((h.content_version_id=NEW.content_version_id AND es.profile_fingerprint=NEW.profile_fingerprint AND g.attachment_id=NEW.attachment_id))
    ON CONFLICT(vector_space_id) DO UPDATE SET revision=revision+1;
END;

CREATE TRIGGER IF NOT EXISTS vector_source_rendition_heads_update
AFTER UPDATE OF content_version_id,profile_fingerprint,attachment_id ON rendition_heads
WHEN OLD.content_version_id IS NOT NEW.content_version_id OR OLD.profile_fingerprint IS NOT NEW.profile_fingerprint OR OLD.attachment_id IS NOT NEW.attachment_id
BEGIN
    INSERT INTO vector_membership_epochs(vector_space_id,revision)
    SELECT DISTINCT h.vector_space_id,1 FROM embedding_heads h
    JOIN embedding_sets es ON es.embedding_set_id=h.embedding_set_id
    JOIN embedding_input_generations g ON g.generation_id=es.input_generation_id
    WHERE es.input_kind<>'image' AND ((h.content_version_id=OLD.content_version_id AND es.profile_fingerprint=OLD.profile_fingerprint AND g.attachment_id=OLD.attachment_id) OR (h.content_version_id=NEW.content_version_id AND es.profile_fingerprint=NEW.profile_fingerprint AND g.attachment_id=NEW.attachment_id))
    ON CONFLICT(vector_space_id) DO UPDATE SET revision=revision+1;
END;

CREATE TRIGGER IF NOT EXISTS vector_source_rendition_heads_delete
AFTER DELETE ON rendition_heads
BEGIN
    INSERT INTO vector_membership_epochs(vector_space_id,revision)
    SELECT DISTINCT h.vector_space_id,1 FROM embedding_heads h
    JOIN embedding_sets es ON es.embedding_set_id=h.embedding_set_id
    JOIN embedding_input_generations g ON g.generation_id=es.input_generation_id
    WHERE es.input_kind<>'image' AND ((h.content_version_id=OLD.content_version_id AND es.profile_fingerprint=OLD.profile_fingerprint AND g.attachment_id=OLD.attachment_id))
    ON CONFLICT(vector_space_id) DO UPDATE SET revision=revision+1;
END;

CREATE TRIGGER IF NOT EXISTS vector_source_visual_preview_generations_insert
AFTER INSERT ON visual_preview_generations
BEGIN
    INSERT INTO vector_membership_epochs(vector_space_id,revision)
    SELECT DISTINCT h.vector_space_id,1 FROM embedding_heads h
    JOIN embedding_sets es ON es.embedding_set_id=h.embedding_set_id
    JOIN embedding_input_generations g ON g.generation_id=es.input_generation_id
    WHERE es.input_kind='image' AND es.content_version_id=NEW.content_version_id
      AND g.evidence_fingerprint=NEW.checksum AND NEW.state='ready'
    ON CONFLICT(vector_space_id) DO UPDATE SET revision=revision+1;
END;

CREATE TRIGGER IF NOT EXISTS vector_source_visual_preview_generations_delete
AFTER DELETE ON visual_preview_generations
BEGIN
    INSERT INTO vector_membership_epochs(vector_space_id,revision)
    SELECT DISTINCT h.vector_space_id,1 FROM embedding_heads h
    JOIN embedding_sets es ON es.embedding_set_id=h.embedding_set_id
    JOIN embedding_input_generations g ON g.generation_id=es.input_generation_id
    WHERE es.input_kind='image' AND es.content_version_id=OLD.content_version_id
      AND g.evidence_fingerprint=OLD.checksum AND OLD.state='ready'
    ON CONFLICT(vector_space_id) DO UPDATE SET revision=revision+1;
END;

CREATE TRIGGER IF NOT EXISTS vector_source_photo_files_insert
AFTER INSERT ON photo_files
BEGIN
    INSERT INTO vector_membership_epochs(vector_space_id,revision)
    SELECT DISTINCT vector_space_id,1 FROM embedding_heads WHERE input_kind='image' AND content_version_id IN (SELECT version_id FROM content_versions WHERE (node_id=NEW.node_id AND (EXISTS(SELECT 1 FROM photo_assets a WHERE a.asset_id=NEW.asset_id AND a.display_file_id=NEW.file_id))))
    ON CONFLICT(vector_space_id) DO UPDATE SET revision=revision+1;
END;

CREATE TRIGGER IF NOT EXISTS vector_source_photo_files_update
AFTER UPDATE OF asset_id,node_id,file_id ON photo_files
WHEN OLD.asset_id IS NOT NEW.asset_id OR OLD.node_id IS NOT NEW.node_id OR OLD.file_id IS NOT NEW.file_id
BEGIN
    INSERT INTO vector_membership_epochs(vector_space_id,revision)
    SELECT DISTINCT vector_space_id,1 FROM embedding_heads WHERE input_kind='image' AND content_version_id IN (SELECT version_id FROM content_versions WHERE (node_id=OLD.node_id AND (EXISTS(SELECT 1 FROM photo_assets a WHERE a.asset_id=OLD.asset_id AND a.display_file_id=OLD.file_id))) OR (node_id=NEW.node_id AND (EXISTS(SELECT 1 FROM photo_assets a WHERE a.asset_id=NEW.asset_id AND a.display_file_id=NEW.file_id))))
    ON CONFLICT(vector_space_id) DO UPDATE SET revision=revision+1;
END;

CREATE TRIGGER IF NOT EXISTS vector_source_photo_files_delete
AFTER DELETE ON photo_files
BEGIN
    -- Foreign-key actions may already have cleared the asset's display link.
    INSERT INTO vector_membership_epochs(vector_space_id,revision)
    SELECT DISTINCT vector_space_id,1 FROM embedding_heads WHERE input_kind='image' AND content_version_id IN (SELECT version_id FROM content_versions WHERE node_id=OLD.node_id)
    ON CONFLICT(vector_space_id) DO UPDATE SET revision=revision+1;
END;

CREATE TRIGGER IF NOT EXISTS vector_source_photo_assets_update
AFTER UPDATE OF kind,display_file_id,hidden_at,excluded_at ON photo_assets
WHEN OLD.kind IS NOT NEW.kind OR OLD.display_file_id IS NOT NEW.display_file_id OR OLD.hidden_at IS NOT NEW.hidden_at OR OLD.excluded_at IS NOT NEW.excluded_at
BEGIN
    INSERT INTO vector_membership_epochs(vector_space_id,revision)
    SELECT DISTINCT vector_space_id,1 FROM embedding_heads WHERE input_kind='image' AND content_version_id IN (SELECT v.version_id FROM content_versions v JOIN photo_files f ON f.node_id=v.node_id WHERE (f.asset_id=OLD.asset_id AND f.file_id=OLD.display_file_id) OR (f.asset_id=NEW.asset_id AND f.file_id=NEW.display_file_id))
    ON CONFLICT(vector_space_id) DO UPDATE SET revision=revision+1;
END;

CREATE TRIGGER IF NOT EXISTS vector_source_nodes_update
AFTER UPDATE OF current_version_id,trashed_at ON nodes
WHEN OLD.current_version_id IS NOT NEW.current_version_id OR OLD.trashed_at IS NOT NEW.trashed_at
BEGIN
    INSERT INTO vector_membership_epochs(vector_space_id,revision)
    SELECT DISTINCT vector_space_id,1 FROM embedding_heads WHERE content_version_id IN (OLD.current_version_id,NEW.current_version_id)
    ON CONFLICT(vector_space_id) DO UPDATE SET revision=revision+1;
END;
CREATE TABLE IF NOT EXISTS node_supersessions (
    successor_node_id INTEGER NOT NULL REFERENCES nodes(id) ON DELETE CASCADE,
    predecessor_node_id INTEGER NOT NULL REFERENCES nodes(id) ON DELETE CASCADE,
    note TEXT NOT NULL DEFAULT '',
    recorded_at TEXT NOT NULL,
    PRIMARY KEY (successor_node_id, predecessor_node_id)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS node_supersessions_predecessor
    ON node_supersessions(predecessor_node_id, successor_node_id);
CREATE TABLE IF NOT EXISTS node_effective_windows (
    node_id INTEGER PRIMARY KEY REFERENCES nodes(id) ON DELETE CASCADE,
    effective_from TEXT,
    effective_to TEXT
);
