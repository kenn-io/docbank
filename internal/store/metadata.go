package store

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"

	"go.kenn.io/kit/packstore"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/audithistory"
	"go.kenn.io/docbank/internal/auditstore"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/productionstore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/vaultrecord"
	docsqlite "go.kenn.io/docbank/sqlite"
)

const metadataFormatVersion = 2

const ()

// MetadataSnapshot owns a pinned read transaction. SQLite uses a dedicated
// deferred pool to avoid taking the writer lock; PostgreSQL borrows its runtime
// pool and holds a read-only repeatable-read transaction.
type MetadataSnapshot struct {
	db     *sql.DB // Owned only for SQLite's dedicated deferred pool.
	tx     *sql.Tx
	layout vaultrecord.MetadataSourceLayout
}

// IsPostgres identifies the catalog dialect of this pinned snapshot.
func (s *MetadataSnapshot) IsPostgres() bool { return s.layout.Postgres }

func (s *MetadataSnapshot) QueryContext(
	ctx context.Context, query string, args ...any,
) (*sql.Rows, error) {
	return s.tx.QueryContext(ctx, query, args...)
}

func (s *MetadataSnapshot) QueryRowContext(
	ctx context.Context, query string, args ...any,
) *sql.Row {
	return s.tx.QueryRowContext(ctx, query, args...)
}

func (s *MetadataSnapshot) Close() error {
	rollbackErr := s.tx.Rollback()
	if errors.Is(rollbackErr, sql.ErrTxDone) {
		rollbackErr = nil
	}
	if s.db != nil {
		return errors.Join(rollbackErr, s.db.Close())
	}
	return rollbackErr
}

// Export writes the deterministic logical metadata held by this snapshot.
func (s *MetadataSnapshot) Export(ctx context.Context, w io.Writer) error {
	return exportMetadataSnapshotWithVaultIdentity(ctx, s.tx, w, s.layout)
}

// ExportBackup writes the deterministic logical authority carried by a backup
// snapshot. It omits blob and extraction-cache rows outside retained document
// or rendition authority, including uncommitted provider staging.
func (s *MetadataSnapshot) ExportBackup(ctx context.Context, w io.Writer) error {
	layout := s.layout
	layout.BackupScoped = true
	return exportMetadataSnapshotWithVaultIdentity(ctx, s.tx, w, layout)
}

// BeginMetadataSnapshot establishes a pinned read transaction for logical
// backup capture. The initial read is required: BeginTx alone is lazy in
// SQLite and would not pin a snapshot before Kit releases the mutation gate.
func (s *Store) BeginMetadataSnapshot(ctx context.Context) (*MetadataSnapshot, error) {
	if s.PostgresSchema != "" {
		tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
		if err != nil {
			return nil, fmt.Errorf("beginning metadata snapshot: %w", err)
		}
		// Establish the snapshot before returning to the capture owner. BEGIN
		// alone does not pin PostgreSQL's view either.
		if _, err := readVaultIdentity(ctx, tx, false); err != nil {
			return nil, errors.Join(fmt.Errorf("pinning metadata snapshot: %w", err), tx.Rollback())
		}
		layout := vaultrecord.CurrentMetadataLayout()
		layout.Postgres = true
		return &MetadataSnapshot{tx: tx, layout: layout}, nil
	}
	db, err := s.Driver.Open(s.path, docsqlite.OpenOptions{
		Access: docsqlite.ReadWriteExisting, TransactionMode: docsqlite.Deferred,
	})
	if err != nil {
		return nil, fmt.Errorf("beginning metadata snapshot: %w", err)
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("beginning metadata snapshot: %w", err)
	}
	var schemaVersion int64
	if err := tx.QueryRowContext(ctx, `PRAGMA schema_version`).Scan(&schemaVersion); err != nil {
		_ = tx.Rollback()
		_ = db.Close()
		return nil, fmt.Errorf("pinning metadata snapshot: %w", err)
	}
	return &MetadataSnapshot{db: db, tx: tx, layout: vaultrecord.CurrentMetadataLayout()}, nil
}

type metadataHeader struct {
	Type         string `json:"type"`
	Format       string `json:"format"`
	Version      int    `json:"version"`
	VaultID      string `json:"vault_id"`
	NodeSequence int64  `json:"node_sequence"`
}

type metadataBlob struct {
	Type      string `json:"type"`
	Hash      string `json:"hash" db:"hash"`
	Size      int64  `json:"size" db:"size"`
	CreatedAt string `json:"created_at" db:"created_at"`
}

type metadataBlobChecksum struct {
	Type       string `json:"type"`
	BlobSHA256 string `json:"blob_sha256" db:"blob_sha256"`
	MD5        string `json:"md5" db:"md5"`
}

type metadataSourceMetadataGeneration struct {
	Type                 string `json:"type"`
	GenerationID         string `json:"generation_id" db:"generation_id"`
	SourceSHA256         string `json:"source_sha256" db:"source_sha256"`
	ContractVersion      string `json:"contract_version" db:"contract_version"`
	ExtractorFingerprint string `json:"extractor_fingerprint" db:"extractor_fingerprint"`
	CanonicalJSON        []byte `json:"canonical_json" format:"byte" db:"canonical_json"`
	Checksum             string `json:"checksum" db:"checksum"`
	CreatedAt            string `json:"created_at" db:"created_at"`
}

type metadataSourceMetadataHead struct {
	Type         string `json:"type"`
	SourceSHA256 string `json:"source_sha256" db:"source_sha256"`
	GenerationID string `json:"generation_id" db:"generation_id"`
	PublishedAt  string `json:"published_at" db:"published_at"`
}

type metadataVisualPreviewGeneration struct {
	Type              string `json:"type"`
	GenerationID      string `json:"generation_id"`
	VaultID           string `json:"vault_id"`
	ContentVersionID  string `json:"content_version_id"`
	SourceSHA256      string `json:"source_sha256"`
	ContractVersion   string `json:"contract_version"`
	RecipeFingerprint string `json:"recipe_fingerprint"`
	CanonicalResult   []byte `json:"canonical_result" format:"byte"`
	Checksum          string `json:"checksum"`
	CreatedAt         string `json:"created_at"`
}

type metadataVisualPreviewHead struct {
	Type             string `json:"type"`
	ContentVersionID string `json:"content_version_id" db:"content_version_id"`
	GenerationID     string `json:"generation_id" db:"generation_id"`
	PublishedAt      string `json:"published_at" db:"published_at"`
}

type metadataNode struct {
	Type             string  `json:"type"`
	ID               int64   `json:"id" db:"id"`
	ParentID         *int64  `json:"parent_id" db:"parent_id"`
	Name             string  `json:"name" db:"name"`
	Kind             string  `json:"kind" db:"kind"`
	CurrentVersionID *string `json:"current_version_id" db:"current_version_id"`
	Revision         int64   `json:"revision" db:"revision"`
	CreatedAt        string  `json:"created_at" db:"created_at"`
	ModifiedAt       string  `json:"modified_at" db:"modified_at"`
	TrashedAt        *string `json:"trashed_at" db:"trashed_at"`
	TrashParent      *int64  `json:"trash_parent" db:"trash_parent"`
	TrashName        *string `json:"trash_name" db:"trash_name"`
}

type metadataTag struct {
	Type     string `json:"type"`
	ID       string `json:"tag_id" db:"id"`
	Name     string `json:"name" db:"name"`
	Revision int64  `json:"revision" db:"revision"`
}

type metadataNodeTag struct {
	Type   string `json:"type"`
	NodeID int64  `json:"node_id" db:"node_id"`
	TagID  string `json:"tag_id" db:"tag_id"`
}

var (
	nodeMetadata = corestore.NewMetadataTable(corestore.MetadataTable[metadataNode]{Record: metadataNode{Type: "node"},
		Table: "nodes", Suffix: "ORDER BY id", Validate: validateNodeRecord, CheckExport: true})
	contentVersionMetadata = corestore.NewMetadataTable(corestore.MetadataTable[processingstore.MetadataContentVersion]{
		Record: processingstore.MetadataContentVersion{Type: "content_version"}, Table: "content_versions",
		Suffix: "ORDER BY node_id, node_revision, version_id", Validate: validateContentVersionRecord,
		Insert: processingstore.InsertContentVersionTx, CheckExport: true})
	ingestMetadata = corestore.NewMetadataTable(corestore.MetadataTable[vaultrecord.MetadataIngest]{Record: vaultrecord.MetadataIngest{Type: vaultrecord.MetadataIngestType},
		Table: "ingests", Suffix: "ORDER BY id", Validate: photostore.ValidateIngestRecord, CheckExport: true})
	provenanceMetadata = corestore.NewMetadataTable(corestore.MetadataTable[corestore.MetadataProvenance]{Record: corestore.MetadataProvenance{Type: vaultrecord.MetadataProvenanceType},
		Table: "provenance", Suffix: "ORDER BY identity", Validate: photostore.ValidateProvenanceRecord, CheckExport: true})
	watchSourceMetadata = corestore.NewMetadataTable(corestore.MetadataTable[photostore.MetadataWatchSource]{Record: photostore.MetadataWatchSource{Type: photostore.MetadataWatchSourceType},
		Table: "watch_sources", Suffix: "ORDER BY watch_name, source_ref", Validate: photostore.ValidateWatchSourceRecord, CheckExport: true})
	pushSourceMetadata = corestore.NewMetadataTable(corestore.MetadataTable[photostore.MetadataPushSource]{Record: photostore.MetadataPushSource{Type: photostore.MetadataPushSourceType},
		Table: "push_sources", Suffix: "ORDER BY push_name, source_ref", Validate: photostore.ValidatePushSourceRecord, CheckExport: true})
	tagMetadata = corestore.NewMetadataTable(corestore.MetadataTable[metadataTag]{Record: metadataTag{Type: "tag"},
		Table: "tags", Suffix: "ORDER BY id", Validate: validateTagRecord, CheckExport: true})
	nodeTagMetadata = corestore.NewMetadataTable(corestore.MetadataTable[metadataNodeTag]{Record: metadataNodeTag{Type: "node_tag"},
		Table: "node_tags", Suffix: "ORDER BY node_id, tag_id", Validate: validateNodeTagRecord, CheckExport: true})
	visualPreviewHeadMetadata = corestore.NewMetadataTable(corestore.MetadataTable[metadataVisualPreviewHead]{
		Record: metadataVisualPreviewHead{Type: metadataVisualPreviewHeadType}, Table: "visual_preview_heads",
		Suffix: "ORDER BY content_version_id", Validate: validateVisualPreviewHeadRecord})
)

// coreMetadataTables registers the records of metadata.go and the one-record
// files. Blobs, checksums, source metadata, visual preview generations and
// extracted text keep their backup-scoped exporters.
var coreMetadataTables = []corestore.MetadataRecordCodec{
	nodeMetadata, contentVersionMetadata, ingestMetadata, provenanceMetadata, watchSourceMetadata, pushSourceMetadata,
	tagMetadata, nodeTagMetadata, supersessionMetadata, effectiveWindowMetadata, visualPreviewHeadMetadata, querystore.CollectionLabelMetadata,
	provenanceVersionBindingMetadata, querystore.SavedQueryMetadata, querystore.SavedQueryRunImportMetadata,
	querystore.TermReportHistoryImportMetadata, corestore.BatchTagReceiptMetadata,
	corestore.NewMetadataTable(corestore.MetadataTable[metadataBlob]{Record: metadataBlob{Type: "blob"}, Table: "blobs",
		Validate: validateBlobRecord, Insert: importBlobRecord}),
	corestore.NewMetadataTable(corestore.MetadataTable[metadataBlobChecksum]{
		Record: metadataBlobChecksum{Type: metadataBlobChecksumType}, Table: "blob_checksums",
		Validate: func(v metadataBlobChecksum) error {
			return corestore.ValidateBlobChecksumRecord(corestore.BlobChecksumRecord{BlobSHA256: v.BlobSHA256, MD5: v.MD5})
		},
		Insert: func(ctx context.Context, tx *sql.Tx, v metadataBlobChecksum, postgres bool) error {
			return corestore.EnsureBlobChecksumTx(ctx, tx, corestore.BlobChecksumRecord{BlobSHA256: v.BlobSHA256, MD5: v.MD5})
		}}),
	corestore.NewMetadataTable(corestore.MetadataTable[metadataSourceMetadataGeneration]{
		Record: metadataSourceMetadataGeneration{Type: metadataSourceMetadataGenerationType},
		Table:  "source_metadata_generations",
		Insert: importSourceMetadataGeneration}),
	corestore.NewMetadataTable(corestore.MetadataTable[metadataSourceMetadataHead]{
		Record: metadataSourceMetadataHead{Type: metadataSourceMetadataHeadType}, Table: "source_metadata_heads"}),
	corestore.NewMetadataTable(corestore.MetadataTable[metadataVisualPreviewGeneration]{
		Record: metadataVisualPreviewGeneration{Type: metadataVisualPreviewGenerationType},
		Table:  "visual_preview_generations", Validate: validateVisualPreviewGenerationRecord,
		Insert: importVisualPreviewGeneration}),
	corestore.NewMetadataTable(corestore.MetadataTable[querystore.MetadataExtractedText]{Record: querystore.MetadataExtractedText{Type: "extracted_text"},
		Table: "extracted_text", Validate: validateExtractedTextRecord, Insert: querystore.InsertExtractedTextMetadata}),
}

func importBlobRecord(ctx context.Context, tx *sql.Tx, v metadataBlob, postgres bool) error {
	if err := corestore.InsertMetadataRecord(ctx, tx, "blobs", v, postgres); err != nil {
		return err
	}
	generation, err := corestore.BlobLocationGeneration()
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO blob_locations(
			blob_hash, store_id, generation, kind, encoding, stored_size, pack_eligible
		)
		SELECT $1, store_id, $2, $3, $4, CAST($5 AS BIGINT), CASE WHEN $5 <= $6 THEN 1 ELSE 0 END
		FROM blob_stores WHERE role = $7`,
		v.Hash, generation, corestore.BlobLocationKindLoose, corestore.LooseEncodingRaw, v.Size,
		corestore.MaxPackEligibleBytes, corestore.BlobStoreRolePrimary,
	)
	return err
}

func importVisualPreviewGeneration(ctx context.Context, tx *sql.Tx, v metadataVisualPreviewGeneration, postgres bool) error {
	preview, _, err := document.DecodeVisualPreviewV1(v.CanonicalResult)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO visual_preview_generations(
		generation_id,vault_uid,content_version_id,source_sha256,contract_version,
		recipe_fingerprint,canonical_result,checksum,state,output_blob_hash,output_size,
		output_media_type,output_width,output_height,failure_code,failure_detail,created_at
	) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17)`, v.GenerationID, v.VaultID,
		v.ContentVersionID, v.SourceSHA256, v.ContractVersion, v.RecipeFingerprint,
		v.CanonicalResult, v.Checksum, preview.State, photostore.PreviewOutputHash(preview),
		photostore.PreviewOutputSize(preview), photostore.PreviewOutputMediaType(preview), photostore.PreviewOutputWidth(preview),
		photostore.PreviewOutputHeight(preview), photostore.PreviewFailureCode(preview), photostore.PreviewFailureDetail(preview, postgres),
		v.CreatedAt)
	return err
}

// ExportMetadata writes a deterministic JSONL description of Docbank's
// logical state. Rebuildable FTS data and physical pack authority are omitted.
func (s *Store) ExportMetadata(ctx context.Context, w io.Writer) error {
	tx, err := s.BeginMetadataSnapshot(ctx)
	if err != nil {
		return err
	}
	if err := tx.Export(ctx, w); err != nil {
		_ = tx.Close()
		return err
	}
	if err := tx.Close(); err != nil {
		return fmt.Errorf("closing metadata snapshot: %w", err)
	}
	return nil
}

// ValidateMetadata verifies the current relational metadata and, when audit
// authority exists, independently replays its canonical history against the
// current projection. It exercises the same deterministic stream boundary as
// backup without publishing that stream or mutating the vault.
func (s *Store) ValidateMetadata(ctx context.Context) (err error) {
	snapshot, err := s.BeginMetadataSnapshot(ctx)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, snapshot.Close()) }()
	if err := snapshot.Export(ctx, io.Discard); err != nil {
		return fmt.Errorf("validating metadata: %w", err)
	}
	return nil
}

func exportMetadataSnapshot(ctx context.Context, tx corestore.MetadataQuerier, w io.Writer) error {
	return exportMetadataSnapshotWithVaultIdentity(ctx, tx, w, vaultrecord.CurrentMetadataLayout())
}

// exportReleasedMetadataSnapshot exports the logical authority of a database
// that still uses an earlier released storage schema.
func exportReleasedMetadataSnapshot(
	ctx context.Context, tx corestore.MetadataQuerier, w io.Writer, schemaVersion int,
) error {
	return exportMetadataSnapshotWithVaultIdentity(ctx, tx, w,
		vaultrecord.MetadataSourceLayout{SchemaVersion: schemaVersion})
}

func exportMetadataSnapshotWithVaultIdentity(
	ctx context.Context, tx corestore.MetadataQuerier, w io.Writer, layout vaultrecord.MetadataSourceLayout,
) error {
	if tx == nil {
		return errors.New("exporting metadata: nil transaction")
	}
	vaultID, err := readVaultIdentity(ctx, tx, layout.LegacyV090())
	if err != nil {
		return fmt.Errorf("reading vault identity: %w", err)
	}
	var nodeSequence int64
	sequenceQuery := `SELECT seq FROM sqlite_sequence WHERE name = 'nodes'`
	if layout.Postgres {
		sequenceQuery = `SELECT high_water FROM node_allocation WHERE singleton=1`
	}
	if err := tx.QueryRowContext(ctx, sequenceQuery).Scan(&nodeSequence); err != nil {
		return fmt.Errorf("reading node ID high-water mark: %w", err)
	}
	if err := validateMetadataStateWithVaultIdentity(ctx, tx, nodeSequence, layout); err != nil {
		return fmt.Errorf("validating metadata snapshot: %w", err)
	}
	backupScoped := layout.BackupScoped
	write := auditstore.NewMetadataJSONWriter(w)
	if err := write(metadataHeader{
		Type: "meta", Format: "docbank-metadata", Version: metadataFormatVersion,
		VaultID: vaultID, NodeSequence: nodeSequence,
	}); err != nil {
		return err
	}
	if err := exportBlobs(ctx, tx, write, backupScoped); err != nil {
		return err
	}
	if layout.HasPostV3Metadata() {
		if err := exportBlobChecksums(ctx, tx, write, backupScoped); err != nil {
			return err
		}
		if err := exportSourceMetadata(ctx, tx, write, backupScoped); err != nil {
			return err
		}
	}
	if err := exportNodes(ctx, tx, write); err != nil {
		return err
	}
	if err := exportIngests(ctx, tx, write); err != nil {
		return err
	}
	if layout.HasPostV3Metadata() {
		if err := querystore.CollectionLabelMetadata.Export(ctx, tx, write); err != nil {
			return err
		}
	}
	if err := exportContentVersions(ctx, tx, write); err != nil {
		return err
	}
	if layout.HasPersons() {
		if err := corestore.ExportMetadataTables(ctx, tx, write, peoplestore.PersonMetadataTablesForSchema(layout.SchemaVersion)); err != nil {
			return err
		}
	}
	if layout.SchemaVersion >= corestore.PhotoFacesStorageSchemaVersion {
		var codec corestore.MetadataRecordCodec = photostore.PhotoFaceMetadata
		if layout.SchemaVersion < corestore.PhotoFaceDetectionStorageSchemaVersion {
			codec = photostore.PhotoFaceMetadataBeforeDetection
		}
		if err := codec.Export(ctx, tx, write); err != nil {
			return err
		}
	}
	if layout.HasPostV3Metadata() {
		if err := processingstore.ExportMediaMetadata(ctx, tx, write); err != nil {
			return err
		}
		if err := exportVisualPreviews(ctx, tx, write); err != nil {
			return err
		}
	}
	if err := exportProvenance(ctx, tx, write); err != nil {
		return err
	}
	if layout.HasPostV3Metadata() {
		if err := provenanceVersionBindingMetadata.Export(ctx, tx, write); err != nil {
			return err
		}
	}
	if layout.SchemaVersion >= 17 {
		if err := processingstore.ExportPageMetadata(ctx, tx, write); err != nil {
			return err
		}
	}
	if layout.SchemaVersion >= 18 {
		if err := productionstore.ExportBundleMetadata(ctx, tx, write); err != nil {
			return err
		}
	}
	if layout.SchemaVersion >= 22 {
		if err := productionstore.ExportPackageMetadata(ctx, tx, write, layout.Postgres); err != nil {
			return err
		}
		if err := productionstore.ExportPackageImportMetadata(ctx, tx, write, layout.SchemaVersion); err != nil {
			return err
		}
	}
	if layout.SchemaVersion >= 26 {
		if err := productionstore.ExportBatesMetadata(ctx, tx, write); err != nil {
			return err
		}
		if err := productionstore.ExportBatesArtifactMetadata(ctx, tx, write); err != nil {
			return err
		}
	}
	if err := exportWatchSources(ctx, tx, write, layout.SchemaVersion); err != nil {
		return err
	}
	if layout.HasPushSources() {
		if err := exportPushSources(ctx, tx, write); err != nil {
			return err
		}
	}
	if err := tagMetadata.Export(ctx, tx, write); err != nil {
		return err
	}
	if layout.HasPostV3Metadata() {
		if err := querystore.SavedQueryMetadata.Export(ctx, tx, write); err != nil {
			return err
		}
		if err := querystore.ExportSavedQueryRuns(ctx, tx, write, layout); err != nil {
			return err
		}
	}
	if layout.SchemaVersion >= 21 {
		if err := querystore.ExportTermReportHistory(ctx, tx, write); err != nil {
			return err
		}
	}
	if err := nodeTagMetadata.Export(ctx, tx, write); err != nil {
		return err
	}
	if layout.HasSupersessions() {
		if err := corestore.ExportMetadataTables(ctx, tx, write, []corestore.MetadataRecordCodec{supersessionMetadata, effectiveWindowMetadata}); err != nil {
			return err
		}
	}
	if layout.HasPostV3Metadata() {
		if err := corestore.BatchTagReceiptMetadata.Export(ctx, tx, write); err != nil {
			return err
		}
	}
	if err := exportExtractedText(ctx, tx, write, backupScoped); err != nil {
		return err
	}
	if err := auditstore.ExportAuditMetadata(ctx, tx, write); err != nil {
		return err
	}
	if !layout.HasPostV3Metadata() {
		return nil
	}
	processingTables := querystore.ProcessingMetadataTables
	if layout.Postgres {
		processingTables = querystore.PostgresProcessingMetadataTables
	}
	if err := corestore.ExportMetadataTables(ctx, tx, write, processingTables); err != nil {
		return err
	}
	if err := corestore.ExportMetadataTables(ctx, tx, write, processingstore.EmbeddingMetadataTables); err != nil {
		return err
	}
	if err := processingstore.CurrentRenditionRootMetadata.Export(ctx, tx, write); err != nil {
		return err
	}
	if err := corestore.ExportMetadataTables(ctx, tx, write, peoplestore.EmailMetadataTables); err != nil {
		return err
	}
	if layout.SchemaVersion >= 13 {
		if err := peoplestore.ExportEmailDocumentMetadata(ctx, tx, write); err != nil {
			return err
		}
	}
	if layout.SchemaVersion >= 19 {
		if err := productionstore.ExportMailboxMetadata(ctx, tx, write, layout.Postgres); err != nil {
			return err
		}
	}
	if layout.SchemaVersion >= 25 {
		if err := corestore.ExportMetadataTables(ctx, tx, write, photostore.PhotoMetadataTablesForSchema(layout.SchemaVersion)); err != nil {
			return err
		}
	}
	return processingstore.DerivativePurgeSuppressionMetadata.Export(ctx, tx, write)
}

func exportBlobs(
	ctx context.Context, tx corestore.MetadataQuerier, write corestore.MetadataWrite, backupScoped bool,
) error {
	query := `SELECT hash, size, created_at FROM blobs ORDER BY hash`
	if backupScoped {
		query = corestore.BackupBlobAuthorityCTE() + `
SELECT b.hash, b.size, b.created_at
FROM blobs b JOIN backup_authorized_blobs a ON a.hash = b.hash
ORDER BY b.hash`
	}
	rows, err := tx.QueryContext(ctx, query)
	if err != nil {
		return fmt.Errorf("exporting blobs: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		r := metadataBlob{Type: "blob"}
		if err := rows.Scan(&r.Hash, &r.Size, &r.CreatedAt); err != nil {
			return fmt.Errorf("scanning blob metadata: %w", err)
		}
		if err := validateBlobRecord(r); err != nil {
			return fmt.Errorf("validating blob metadata for export: %w", err)
		}
		if err := write(r); err != nil {
			return err
		}
	}
	return vaultrecord.RowsError("blob", rows.Err())
}

func exportBlobChecksums(
	ctx context.Context, tx corestore.MetadataQuerier, write corestore.MetadataWrite, backupScoped bool,
) error {
	query := `SELECT blob_sha256,md5 FROM blob_checksums ORDER BY blob_sha256`
	if backupScoped {
		query = corestore.BackupBlobAuthorityCTE() + `
SELECT c.blob_sha256,c.md5 FROM blob_checksums c
JOIN backup_authorized_blobs a ON a.hash=c.blob_sha256
ORDER BY c.blob_sha256`
	}
	rows, err := tx.QueryContext(ctx, query)
	if err != nil {
		return fmt.Errorf("exporting blob checksums: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		record := metadataBlobChecksum{Type: metadataBlobChecksumType}
		if err := rows.Scan(&record.BlobSHA256, &record.MD5); err != nil {
			return fmt.Errorf("scanning blob checksum metadata: %w", err)
		}
		if err := corestore.ValidateBlobChecksumRecord(corestore.BlobChecksumRecord{
			BlobSHA256: record.BlobSHA256, MD5: record.MD5,
		}); err != nil {
			return fmt.Errorf("validating blob checksum metadata for export: %w", err)
		}
		if err := write(record); err != nil {
			return err
		}
	}
	return vaultrecord.RowsError("blob checksum", rows.Err())
}

func exportSourceMetadata(ctx context.Context, tx corestore.MetadataQuerier, write corestore.MetadataWrite, backupScoped bool) error {
	query := `SELECT generation_id,source_sha256,contract_version,extractor_fingerprint,
		canonical_json,checksum,created_at FROM source_metadata_generations ORDER BY generation_id`
	if backupScoped {
		query = corestore.BackupBlobAuthorityCTE() + `
SELECT g.generation_id,g.source_sha256,g.contract_version,g.extractor_fingerprint,
g.canonical_json,g.checksum,g.created_at FROM source_metadata_generations g
JOIN backup_authorized_blobs a ON a.hash=g.source_sha256 ORDER BY g.generation_id`
	}
	rows, err := tx.QueryContext(ctx, query)
	if err != nil {
		return fmt.Errorf("exporting source metadata: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		record := metadataSourceMetadataGeneration{Type: metadataSourceMetadataGenerationType}
		if err := rows.Scan(&record.GenerationID, &record.SourceSHA256, &record.ContractVersion,
			&record.ExtractorFingerprint, &record.CanonicalJSON, &record.Checksum, &record.CreatedAt); err != nil {
			return err
		}
		if _, err := validateSourceMetadataGenerationRecord(record); err != nil {
			return fmt.Errorf("validating source metadata for export: %w", err)
		}
		if err := write(record); err != nil {
			return err
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	headQuery := `SELECT source_sha256,generation_id,published_at FROM source_metadata_heads ORDER BY source_sha256`
	if backupScoped {
		headQuery = corestore.BackupBlobAuthorityCTE() + `
SELECT h.source_sha256,h.generation_id,h.published_at FROM source_metadata_heads h
JOIN backup_authorized_blobs a ON a.hash=h.source_sha256 ORDER BY h.source_sha256`
	}
	heads, err := tx.QueryContext(ctx, headQuery)
	if err != nil {
		return err
	}
	defer func() { _ = heads.Close() }()
	for heads.Next() {
		record := metadataSourceMetadataHead{Type: metadataSourceMetadataHeadType}
		if err := heads.Scan(&record.SourceSHA256, &record.GenerationID, &record.PublishedAt); err != nil {
			return err
		}
		if err := write(record); err != nil {
			return err
		}
	}
	return heads.Err()
}

func importSourceMetadataGeneration(ctx context.Context, tx *sql.Tx, record metadataSourceMetadataGeneration, postgres bool) error {
	metadata, err := validateSourceMetadataGenerationRecord(record)
	if err != nil {
		return err
	}
	if !postgres {
		return corestore.InsertMetadataRecord(ctx, tx, "source_metadata_generations", record, false)
	}
	facts, err := querystore.EncodePDFQueryFacts(metadata)
	if err != nil {
		return err
	}
	generation := photostore.SourceMetadataGeneration{
		GenerationID: record.GenerationID, SourceSHA256: record.SourceSHA256, ContractVersion: record.ContractVersion,
		ExtractorFingerprint: record.ExtractorFingerprint, CanonicalJSON: record.CanonicalJSON,
		Checksum: record.Checksum, CreatedAt: record.CreatedAt,
	}
	return peoplestore.InsertSourceMetadataGenerationTx(ctx, tx, generation, facts, false)
}

func validateSourceMetadataGenerationRecord(record metadataSourceMetadataGeneration) (document.SourceMetadataV1, error) {
	if record.Type != metadataSourceMetadataGenerationType || record.ContractVersion != document.SourceMetadataContractV1 {
		return document.SourceMetadataV1{}, errors.New("invalid source metadata generation record")
	}
	metadata, checksum, err := document.DecodeSourceMetadataV1(record.CanonicalJSON)
	if err != nil {
		return document.SourceMetadataV1{}, err
	}
	if parsed, parseErr := packstore.ParseHash(record.ExtractorFingerprint); parseErr != nil || parsed.String() != record.ExtractorFingerprint {
		return document.SourceMetadataV1{}, errors.New("source metadata extractor fingerprint is invalid")
	}
	if metadata.ContractVersion != record.ContractVersion || checksum != record.Checksum ||
		peoplestore.SourceMetadataGenerationID(record.SourceSHA256, record.ContractVersion, record.ExtractorFingerprint, record.Checksum) != record.GenerationID {
		return document.SourceMetadataV1{}, errors.New("source metadata generation identity or checksum does not match canonical evidence")
	}
	return metadata, nil
}

func exportVisualPreviews(ctx context.Context, tx corestore.MetadataQuerier, write corestore.MetadataWrite) error {
	rows, err := tx.QueryContext(ctx, `SELECT generation_id,vault_uid,content_version_id,
		source_sha256,contract_version,recipe_fingerprint,canonical_result,checksum,created_at,
		state,output_blob_hash,output_size,output_media_type,output_width,output_height,
		failure_code,failure_detail
		FROM visual_preview_generations ORDER BY generation_id`)
	if err != nil {
		return fmt.Errorf("exporting visual preview generations: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		record := metadataVisualPreviewGeneration{Type: metadataVisualPreviewGenerationType}
		var state string
		var outputHash, outputMediaType, failureCode, failureDetail sql.NullString
		var outputSize, outputWidth, outputHeight sql.NullInt64
		if err := rows.Scan(&record.GenerationID, &record.VaultID, &record.ContentVersionID,
			&record.SourceSHA256, &record.ContractVersion, &record.RecipeFingerprint,
			&record.CanonicalResult, &record.Checksum, &record.CreatedAt, &state,
			&outputHash, &outputSize, &outputMediaType, &outputWidth, &outputHeight,
			&failureCode, &failureDetail); err != nil {
			return fmt.Errorf("scanning visual preview generation: %w", err)
		}
		if err := validateVisualPreviewGenerationRecord(record); err != nil {
			return fmt.Errorf("validating visual preview generation for export: %w", err)
		}
		preview, _, err := document.DecodeVisualPreviewV1(record.CanonicalResult)
		if err != nil {
			return fmt.Errorf("validating visual preview generation for export: %w", err)
		}
		if err := processingstore.ValidateVisualPreviewStorage(preview, record.SourceSHA256,
			record.ContractVersion, state, outputHash, outputSize, outputMediaType,
			outputWidth, outputHeight, failureCode, failureDetail); err != nil {
			return fmt.Errorf("validating visual preview generation for export: %w", err)
		}
		if err := write(record); err != nil {
			return err
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("exporting visual preview generations: %w", err)
	}
	return visualPreviewHeadMetadata.Export(ctx, tx, write)
}

func validateVisualPreviewHeadRecord(v metadataVisualPreviewHead) error {
	if err := corestore.ValidateUUIDv4(v.ContentVersionID); err != nil {
		return fmt.Errorf("invalid visual preview head content version: %w", err)
	}
	if err := processingstore.ValidateCatalogSHA256(v.GenerationID, "visual preview head generation ID"); err != nil {
		return err
	}
	return corestore.CheckMetadataTime("visual preview head published_at", v.PublishedAt)
}

func validateVisualPreviewGenerationRecord(record metadataVisualPreviewGeneration) error {
	if record.Type != metadataVisualPreviewGenerationType ||
		record.ContractVersion != document.VisualPreviewContractV1 {
		return errors.New("invalid visual preview generation record")
	}
	if err := corestore.ValidateUUIDv4(record.VaultID); err != nil {
		return fmt.Errorf("invalid visual preview vault identity: %w", err)
	}
	if err := corestore.ValidateUUIDv4(record.ContentVersionID); err != nil {
		return fmt.Errorf("invalid visual preview content version: %w", err)
	}
	if err := corestore.CheckMetadataTime("visual preview created_at", record.CreatedAt); err != nil {
		return err
	}
	preview, checksum, err := document.DecodeVisualPreviewV1(record.CanonicalResult)
	if err != nil {
		return err
	}
	_, recipeFingerprint, err := document.MarshalVisualPreviewRecipeV1(preview.Recipe)
	if err != nil {
		return err
	}
	if preview.SourceSHA256 != record.SourceSHA256 || checksum != record.Checksum ||
		recipeFingerprint != record.RecipeFingerprint ||
		processingstore.VisualPreviewGenerationID(record.ContentVersionID, recipeFingerprint, checksum) != record.GenerationID {
		return errors.New("visual preview generation identity does not match canonical result")
	}
	return nil
}

func exportNodes(ctx context.Context, tx corestore.MetadataQuerier, write corestore.MetadataWrite) error {
	return nodeMetadata.Export(ctx, tx, write)
}

func exportContentVersions(ctx context.Context, tx corestore.MetadataQuerier, write corestore.MetadataWrite) error {
	return contentVersionMetadata.Export(ctx, tx, write)
}

func exportIngests(ctx context.Context, tx corestore.MetadataQuerier, write corestore.MetadataWrite) error {
	return ingestMetadata.Export(ctx, tx, write)
}

func exportProvenance(ctx context.Context, tx corestore.MetadataQuerier, write corestore.MetadataWrite) error {
	return provenanceMetadata.Export(ctx, tx, write)
}

func exportWatchSources(ctx context.Context, tx corestore.MetadataQuerier, write corestore.MetadataWrite, schemaVersion int) error {
	table := *watchSourceMetadata
	if schemaVersion < 53 {
		table.Table = "(SELECT *, NULL AS pending_version_id FROM watch_sources)"
	}
	return table.Export(ctx, tx, write)
}

func exportPushSources(ctx context.Context, tx corestore.MetadataQuerier, write corestore.MetadataWrite) error {
	return pushSourceMetadata.Export(ctx, tx, write)
}

func exportExtractedText(
	ctx context.Context, tx corestore.MetadataQuerier, write corestore.MetadataWrite, backupScoped bool,
) error {
	query := `
		SELECT blob_hash, extractor, extractor_version, status, error, attempts, text, extracted_at
		FROM extracted_text ORDER BY blob_hash, extractor`
	if backupScoped {
		query = corestore.BackupBlobAuthorityCTE() + `
		SELECT e.blob_hash, e.extractor, e.extractor_version, e.status,
		       e.error, e.attempts, e.text, e.extracted_at
		FROM extracted_text e
		JOIN backup_authorized_blobs a ON a.hash = e.blob_hash
		ORDER BY e.blob_hash, e.extractor`
	}
	rows, err := tx.QueryContext(ctx, query)
	if err != nil {
		return fmt.Errorf("exporting extracted text: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		r := querystore.MetadataExtractedText{Type: "extracted_text"}
		var extractErr, text sql.NullString
		if err := rows.Scan(&r.BlobHash, &r.Extractor, &r.ExtractorVersion, &r.Status,
			&extractErr, &r.Attempts, &text, &r.ExtractedAt); err != nil {
			return fmt.Errorf("scanning extracted text metadata: %w", err)
		}
		r.Error, r.Text = corestore.StringPtr(extractErr), corestore.StringPtr(text)
		if err := validateExtractedTextRecord(r); err != nil {
			return fmt.Errorf("validating extracted text metadata for export: %w", err)
		}
		if err := write(r); err != nil {
			return err
		}
	}
	return vaultrecord.RowsError("extracted text", rows.Err())
}

// ImportMetadata imports one deterministic logical metadata snapshot into a
// pristine target. It proves relationships and identities, not physical
// bytes: a restore must call VerifyRenditionBlobBytes after every loose or
// packed blob is available and before publishing the target.
func (s *Store) ImportMetadata(ctx context.Context, r io.Reader) error {
	return s.importMetadata(ctx, r, nil)
}

func (s *Store) importMetadata(ctx context.Context, r io.Reader, beforeCommit func(*sql.Tx, string) error) error {
	rootID := int64(0)
	vaultID := ""
	err := s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		postgres := s.PostgresSchema != ""
		if postgres {
			if err := corestore.SelectPostgresStorageSchema(ctx, tx, s.PostgresSchema); err != nil {
				return err
			}
		}
		if err := requirePristineMetadataTarget(ctx, tx, postgres); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM nodes`); err != nil {
			return fmt.Errorf("removing bootstrap root: %w", err)
		}
		deferForeignKeys := `PRAGMA defer_foreign_keys = ON`
		if postgres {
			deferForeignKeys = `SET CONSTRAINTS ALL DEFERRED`
		}
		if _, err := tx.ExecContext(ctx, deferForeignKeys); err != nil {
			return fmt.Errorf("deferring metadata foreign keys: %w", err)
		}
		header, err := s.importMetadataLines(ctx, tx, r)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE tags SET assignment_count=(SELECT COUNT(*) FROM node_tags WHERE tag_id=tags.id)`); err != nil {
			return fmt.Errorf("restoring tag assignment counts: %w", err)
		}
		if err := auditstore.StampImportedAuditEventSequencesTx(ctx, tx); err != nil {
			return err
		}
		if err := s.BackfillPhotoSourcesTx(ctx, tx); err != nil {
			return err
		}
		if err := s.RefreshPhotoTechnicalMetadataTx(ctx, tx); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE vault_metadata SET vault_uid = $1 WHERE singleton = 1`, header.VaultID,
		); err != nil {
			return fmt.Errorf("restoring vault identity: %w", err)
		}
		ids, err := photostore.StalePhotoDisplays(ctx, tx)
		if err != nil {
			return err
		}
		if err := s.RefreshPhotoDisplaysTx(ctx, tx, ids, false); err != nil {
			return err
		}
		if err := s.validateMetadataState(ctx, tx, header.NodeSequence); err != nil {
			return err
		}
		if err := peoplestore.RebuildImportedTextExtractionStateTx(ctx, tx); err != nil {
			return err
		}
		if err := markImportedSupersededLexicalGenerationsTx(ctx, tx); err != nil {
			return err
		}
		allocationQuery := `UPDATE sqlite_sequence SET seq=$1 WHERE name='nodes'`
		if postgres {
			allocationQuery = `UPDATE node_allocation SET high_water=$1 WHERE singleton=1`
			if err := s.refreshImportedCatalogsTx(ctx, tx); err != nil {
				return err
			}
		} else if _, err := tx.ExecContext(ctx, `INSERT INTO content_index(row_id,blob_hash,extractor,text)
			SELECT rowid,blob_hash,extractor,text FROM extracted_text WHERE status=$1 AND text IS NOT NULL`, processingstore.ExtractionOK); err != nil {
			return fmt.Errorf("restoring extracted-text search projection: %w", err)
		}
		if _, err := tx.ExecContext(ctx, allocationQuery, header.NodeSequence); err != nil {
			return fmt.Errorf("restoring node ID high-water mark: %w", err)
		}
		if postgres {
			if _, err := tx.ExecContext(ctx, `SELECT setval(pg_get_serial_sequence('photo_hidden_failures','failure_id'),
                COALESCE(MAX(failure_id),1),COUNT(*)>0) FROM photo_hidden_failures`); err != nil {
				return fmt.Errorf("restoring hidden failure insertion order: %w", err)
			}
		}
		if err := tx.QueryRowContext(ctx, `SELECT id FROM nodes WHERE parent_id IS NULL`).Scan(&rootID); err != nil {
			return fmt.Errorf("finding imported root: %w", err)
		}
		vaultID = header.VaultID
		if beforeCommit != nil {
			return beforeCommit(tx, vaultID)
		}
		return nil
	})
	if err != nil {
		return err
	}
	s.Root = rootID
	s.Vault = vaultID
	return nil
}

var pristineMetadataTables = corestore.PristineMetadataTableSum(metadataCodecs, false)
var pristinePostgresMetadataTables = corestore.PristineMetadataTableSum(metadataCodecs, true)

func requirePristineMetadataTarget(ctx context.Context, tx *sql.Tx, postgres bool) error {
	tables := pristineMetadataTables
	if postgres {
		var bound bool
		if err := tx.QueryRowContext(ctx, `SELECT primary_storage_bound FROM vault_metadata WHERE singleton=1`).Scan(&bound); err != nil {
			return fmt.Errorf("checking postgres primary storage binding: %w", err)
		}
		if bound {
			return corestore.ErrPostgresPrimaryBound
		}
		tables = pristinePostgresMetadataTables
	}
	var nodes, other, packs int64
	if err := tx.QueryRowContext(ctx, `
		SELECT
		  (SELECT COUNT(*) FROM nodes),
		  `+tables+`
		    + ABS((SELECT COUNT(*) FROM document_people_state) - 1)
		    + (SELECT COUNT(*) FROM document_people_state
		       WHERE singleton != 1 OR binding_epoch != 1 OR publication_epoch != 1 OR resolver_fingerprint != '')
		    + (SELECT COUNT(*) FROM processing_incarnations
		       WHERE incarnation_id != (SELECT incarnation_id
		         FROM current_processing_incarnation WHERE singleton=1)),
		  (SELECT COUNT(*) FROM blob_locations)
		    + (SELECT COUNT(*) FROM blob_packs)
		    + (SELECT COUNT(*) FROM blob_pack_entries)
		    + (SELECT COUNT(*) FROM gc_loose_retirements)
	`).Scan(&nodes, &other, &packs); err != nil {
		return fmt.Errorf("checking metadata import target: %w", err)
	}
	if nodes != 1 || other != 0 || packs != 0 {
		return fmt.Errorf("metadata import target is not pristine: nodes=%d logical_rows=%d pack_rows=%d",
			nodes, other, packs)
	}
	optionalTables := []string{
		"rendition_lexical_generations",
		"rendition_lexical_generation_manifests",
		"rendition_lexical_stream_builds",
		"rendition_lexical_index",
		"rendition_lexical_heads",
	}
	if postgres {
		optionalTables = append(optionalTables, "vector_store_generations", "vector_store_stamps")
	}
	for _, name := range optionalTables {
		var exists bool
		existsQuery := `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name=$1)`
		if postgres {
			existsQuery = `SELECT to_regclass($1) IS NOT NULL`
		}
		if err := tx.QueryRowContext(ctx, existsQuery, name).Scan(&exists); err != nil {
			return fmt.Errorf("checking metadata import target for %s: %w", name, err)
		}
		if !exists {
			continue
		}
		var rows int64
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+name).Scan(&rows); err != nil {
			return fmt.Errorf("counting metadata import target table %s: %w", name, err)
		}
		if rows != 0 {
			return fmt.Errorf("metadata import target is not pristine: %s_rows=%d", name, rows)
		}
	}
	return nil
}

func (s *Store) importMetadataLines(
	ctx context.Context, tx *sql.Tx, r io.Reader,
) (metadataHeader, error) {
	dec := jsontext.NewDecoder(bufio.NewReader(r))
	rawHeader, err := dec.ReadValue()
	if err != nil {
		return metadataHeader{}, fmt.Errorf("decoding metadata header: %w", err)
	}
	if err := processingstore.RequireMetadataFields(rawHeader, metadataHeaderFields, nil); err != nil {
		return metadataHeader{}, fmt.Errorf("decoding metadata header: %w", err)
	}
	var header metadataHeader
	if err := corestore.DecodeMetadataRecord(rawHeader, &header); err != nil {
		return metadataHeader{}, fmt.Errorf("decoding metadata header: %w", err)
	}
	if header.Type != "meta" || header.Format != "docbank-metadata" ||
		header.Version < 1 || header.Version > metadataFormatVersion || header.NodeSequence <= 0 {
		return metadataHeader{}, fmt.Errorf("unsupported metadata header: type=%q format=%q version=%d node_sequence=%d",
			header.Type, header.Format, header.Version, header.NodeSequence)
	}
	if err := corestore.ValidateUUIDv4(header.VaultID); err != nil {
		return metadataHeader{}, fmt.Errorf("invalid metadata vault_id: %w", err)
	}
	for record := 2; ; record++ {
		raw, err := dec.ReadValue()
		if errors.Is(err, io.EOF) {
			return header, nil
		}
		if err != nil {
			return metadataHeader{}, fmt.Errorf("decoding metadata record %d: %w", record, err)
		}
		var kind struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(raw, &kind); err != nil {
			return metadataHeader{}, fmt.Errorf("decoding metadata record %d type: %w", record, err)
		}
		err = s.importMetadataRecord(ctx, tx, header.Version, kind.Type, raw)
		if err != nil {
			return metadataHeader{}, fmt.Errorf("importing metadata record %d (%s): %w", record, kind.Type, err)
		}
	}
}

func (s *Store) importMetadataRecord(
	ctx context.Context, tx *sql.Tx, version int, kind string, raw jsontext.Value,
) error {
	// Version 1 predates the burst fields; they restore as their defaults.
	if version < 2 && kind == photostore.MetadataPhotoSettingsType {
		return photostore.ImportPhotoSettingsWithoutSequence(ctx, tx, raw, s.PostgresSchema != "")
	}
	if kind == querystore.MetadataSavedQueryRunType {
		var err error
		raw, err = querystore.NormalizeSavedQueryRunMetadata(raw)
		if err != nil {
			return err
		}
	}
	if kind == photostore.MetadataPhotoFileType {
		var err error
		raw, err = photostore.NormalizePhotoFileMetadata(raw)
		if err != nil {
			return err
		}
		if version < 2 {
			var fields map[string]jsontext.Value
			if err := json.Unmarshal(raw, &fields); err != nil {
				return err
			}
			fields["flag_owner"] = jsontext.Value(`""`)
			raw, err = json.Marshal(fields, json.Deterministic(true))
			if err != nil {
				return err
			}
		}
	}
	required, ok := metadataRequiredFields[kind]
	if !ok {
		return fmt.Errorf("unknown record type %q", kind)
	}
	if err := processingstore.RequireMetadataFields(raw, required, metadataNullableFields[kind]); err != nil {
		return err
	}
	if s.PostgresSchema != "" && kind == "photo_hidden_failure" {
		// Preserve recorded order without relaxing the runtime identity column.
		codec := *photostore.PhotoHiddenFailureMetadata
		codec.Insert = insertPostgresHiddenFailure
		return codec.ImportRecord(ctx, tx, raw, s.PostgresSchema != "")
	}
	if codec, ok := metadataCodecs[kind]; ok {
		return codec.ImportRecord(ctx, tx, raw, s.PostgresSchema != "")
	}
	if processingstore.IsMediaMetadataType(kind) {
		return s.ImportMediaMetadataRecord(ctx, tx, kind, raw)
	}
	return fmt.Errorf("unknown record type %q", kind)
}

const (
	metadataTagRecordType = "tag"

	metadataBlobChecksumType             = "blob_checksum"
	metadataSourceMetadataGenerationType = "source_metadata_generation"
	metadataSourceMetadataHeadType       = "source_metadata_head"
	metadataVisualPreviewGenerationType  = "visual_preview_generation"
	metadataVisualPreviewHeadType        = "visual_preview_head"
)

var metadataHeaderFields = []string{processingstore.MetadataTypeField, "format", "version", audithistory.AuditVaultIDField, "node_sequence"}

func validateBlobRecord(v metadataBlob) error {
	if v.Type != "blob" || v.Size < 0 {
		return errors.New("invalid blob record")
	}
	if _, err := packstore.ParseHash(v.Hash); err != nil {
		return fmt.Errorf("invalid blob hash: %w", err)
	}
	return corestore.CheckMetadataTime("blob created_at", v.CreatedAt)
}

func validateNodeRecord(v metadataNode) error {
	if v.Type != "node" || v.ID <= 0 || v.Revision <= 0 {
		return errors.New("invalid node record")
	}
	if err := corestore.ValidateUTF8Field("node name", v.Name); err != nil {
		return err
	}
	if err := corestore.CheckMetadataTime("node created_at", v.CreatedAt); err != nil {
		return err
	}
	if err := corestore.CheckMetadataTime("node modified_at", v.ModifiedAt); err != nil {
		return err
	}
	if v.TrashedAt != nil {
		if err := corestore.CheckMetadataTime("node trashed_at", *v.TrashedAt); err != nil {
			return err
		}
	}
	if v.ParentID == nil {
		if v.Name != "" || v.Kind != vaultrecord.NodeKindDir || v.CurrentVersionID != nil || v.TrashedAt != nil ||
			v.TrashParent != nil || v.TrashName != nil {
			return errors.New("invalid root node record")
		}
		return nil
	}
	if *v.ParentID <= 0 {
		return errors.New("invalid node parent_id")
	}
	normalized, err := vaultrecord.NormalizeName(v.Name)
	if err != nil || normalized != v.Name {
		return fmt.Errorf("invalid node name %q", v.Name)
	}
	switch v.Kind {
	case vaultrecord.NodeKindDir:
		if v.CurrentVersionID != nil {
			return errors.New("directory record carries file content")
		}
	case "file":
		if v.CurrentVersionID == nil {
			return errors.New("file record lacks valid content identity")
		}
		if err := corestore.ValidateUUIDv4(*v.CurrentVersionID); err != nil {
			return fmt.Errorf("invalid node current_version_id: %w", err)
		}
	default:
		return fmt.Errorf("invalid node kind %q", v.Kind)
	}
	if v.TrashParent != nil && v.TrashName == nil {
		return errors.New("incomplete node trash coordinates")
	}
	if (v.TrashParent != nil || v.TrashName != nil) && v.TrashedAt == nil {
		return errors.New("incomplete node trash coordinates")
	}
	if v.TrashName != nil {
		if err := corestore.ValidateUTF8Field("node trash_name", *v.TrashName); err != nil {
			return err
		}
		normalizedTrashName, err := vaultrecord.NormalizeName(*v.TrashName)
		if err != nil || normalizedTrashName != *v.TrashName {
			return fmt.Errorf("invalid node trash_name %q", *v.TrashName)
		}
	}
	return nil
}

func validateContentVersionRecord(v processingstore.MetadataContentVersion) error {
	if v.Type != "content_version" || v.NodeID <= 0 || v.Size < 0 || v.NodeRevision <= 0 {
		return errors.New("invalid content version record")
	}
	if err := corestore.ValidateUUIDv4(v.VersionID); err != nil {
		return fmt.Errorf("invalid content version ID: %w", err)
	}
	if err := corestore.ValidateUUIDv4(v.IntroducedOperationID); err != nil {
		return fmt.Errorf("invalid content version operation ID: %w", err)
	}
	if _, err := packstore.ParseHash(v.BlobHash); err != nil {
		return fmt.Errorf("invalid content version blob hash: %w", err)
	}
	if v.MIMEType != nil {
		if *v.MIMEType == "" {
			return errors.New("content version mime_type must be null or non-empty")
		}
		if err := corestore.ValidateUTF8Field("content version mime_type", *v.MIMEType); err != nil {
			return err
		}
	}
	switch v.TransitionKind {
	case "content_create", "content_replace":
		if v.SourceVersionID != nil {
			return fmt.Errorf("%s content version has a source version", v.TransitionKind)
		}
	case "content_revert":
		if v.SourceVersionID == nil {
			return errors.New("content_revert version lacks a source version")
		}
		if err := corestore.ValidateUUIDv4(*v.SourceVersionID); err != nil {
			return fmt.Errorf("invalid source content version ID: %w", err)
		}
	default:
		return fmt.Errorf("invalid content transition kind %q", v.TransitionKind)
	}
	if (v.TransitionKind == "content_create") != (v.NodeRevision == 1) {
		return errors.New("content_create is required exactly at node revision one")
	}
	return corestore.CheckMetadataTime("content version recorded_at", v.RecordedAt)
}

func validateTagRecord(v metadataTag) error {
	if v.Type != "tag" || v.Name == "" || v.Revision < 1 {
		return errors.New("invalid tag record")
	}
	if err := corestore.ValidateUUIDv4(v.ID); err != nil {
		return fmt.Errorf("invalid tag ID: %w", err)
	}
	normalized, err := vaultrecord.NormalizeTagName(v.Name)
	if err != nil {
		return err
	}
	if normalized != v.Name {
		return errors.New("tag name is not canonical NFC")
	}
	return nil
}

func validateNodeTagRecord(v metadataNodeTag) error {
	if v.Type != "node_tag" || v.NodeID <= 0 {
		return errors.New("invalid node tag record")
	}
	if err := corestore.ValidateUUIDv4(v.TagID); err != nil {
		return fmt.Errorf("invalid node tag tag ID: %w", err)
	}
	return nil
}

func validateExtractedTextRecord(v querystore.MetadataExtractedText) error {
	if v.Type != "extracted_text" || v.Extractor == "" || v.ExtractorVersion < 0 || v.Attempts < 0 {
		return errors.New("invalid extracted text record")
	}
	if v.Status != "ok" && v.Status != "failed" {
		return fmt.Errorf("invalid extraction status %q", v.Status)
	}
	if v.Status == processingstore.ExtractionOK && (v.Text == nil || v.Error != nil) {
		return errors.New("successful extraction requires text and no error")
	}
	if v.Status == processingstore.ExtractionFailed && (v.Error == nil || v.Text != nil) {
		return errors.New("failed extraction requires an error and no text")
	}
	if _, err := packstore.ParseHash(v.BlobHash); err != nil {
		return fmt.Errorf("invalid extracted text blob hash: %w", err)
	}
	if err := corestore.ValidateUTF8Field("extracted text extractor", v.Extractor); err != nil {
		return err
	}
	if v.Error != nil {
		if err := corestore.ValidateUTF8Field("extracted text error", *v.Error); err != nil {
			return err
		}
	}
	if v.Text != nil {
		if err := corestore.ValidateUTF8Field("extracted text value", *v.Text); err != nil {
			return err
		}
	}
	return corestore.CheckMetadataTime("extracted text extracted_at", v.ExtractedAt)
}

// validateMetadataState checks a storage mutation before its transaction commits.
// Call it after the final mutation: PostgreSQL leaves deferred references immediate.
func (s *Store) validateMetadataState(ctx context.Context, tx *sql.Tx, nodeSequence int64) error {
	layout := vaultrecord.CurrentMetadataLayout()
	layout.Postgres = s.PostgresSchema != ""
	layout.PhotoFaceMaxRejections = s.PhotoFaceRejectionLimit()
	layout.MaxAuditEvidenceScopes = s.maxAuditEvidenceScopes
	return validateMetadataStateWithVaultIdentity(ctx, tx, nodeSequence, layout)
}

func validateMetadataStateWithVaultIdentity(
	ctx context.Context, tx corestore.MetadataQuerier, nodeSequence int64, layout vaultrecord.MetadataSourceLayout,
) error {
	vaultID, err := readVaultIdentity(ctx, tx, layout.LegacyV090())
	if err != nil {
		return fmt.Errorf("reading vault identity: %w", err)
	}
	if err := corestore.ValidateUUIDv4(vaultID); err != nil {
		return fmt.Errorf("invalid vault identity: %w", err)
	}
	if layout.HasSupersessions() {
		if err := validateSupersessionMetadata(ctx, tx); err != nil {
			return err
		}
		active, err := corestore.AuditAuthorityActiveTx(ctx, tx)
		if err != nil {
			return err
		}
		if active {
			if err := auditstore.RequireNoValidityDeclarations(ctx, tx); err != nil {
				return err
			}
		}
	}
	if err := validateMetadataRelations(ctx, tx); err != nil {
		return err
	}
	if layout.HasPostV3Metadata() {
		if err := validateProvenanceVersionBindingRelations(ctx, tx); err != nil {
			return err
		}
	}
	if layout.HasPushSources() {
		if err := validatePushSourceRelations(ctx, tx); err != nil {
			return err
		}
	}
	if err := validateWatchSourceRelations(ctx, tx); err != nil {
		return err
	}
	if layout.HasPostV3Metadata() {
		if err := querystore.ValidateCollectionLabelMetadataState(ctx, tx, layout.Postgres); err != nil {
			return err
		}
		if err := querystore.ValidateSavedQueryRunMetadataState(ctx, tx, layout); err != nil {
			return err
		}
		if layout.SchemaVersion >= 21 {
			if err := querystore.ExportTermReportHistory(ctx, tx, func(any) error { return nil }); err != nil {
				return err
			}
		}
		if err := corestore.ValidateBatchTagReceiptMetadataState(ctx, tx); err != nil {
			return err
		}
		if err := processingstore.ValidateMediaMetadataState(ctx, tx); err != nil {
			return err
		}
		if err := photostore.ValidateProcessingMetadataState(ctx, tx, layout.Postgres); err != nil {
			return err
		}
		if err := processingstore.ValidateEmbeddingMetadataState(ctx, tx); err != nil {
			return err
		}
		if err := peoplestore.ValidateEmailMetadataState(ctx, tx); err != nil {
			return err
		}
		if err := validateVisualPreviewMetadataState(ctx, tx, vaultID); err != nil {
			return err
		}
		if layout.HasPersons() {
			if err := peoplestore.ValidatePersonMetadataState(ctx, tx, layout.SchemaVersion); err != nil {
				return err
			}
		}
		if layout.SchemaVersion >= corestore.PhotoFacesStorageSchemaVersion {
			if err := photostore.ValidatePhotoFaceMetadataState(ctx, tx, layout.SchemaVersion); err != nil {
				return err
			}
		}
		if layout.SchemaVersion >= corestore.PhotoFaceDecisionsStorageSchemaVersion {
			if err := photostore.ValidatePhotoFaceDecisionReferences(ctx, tx, layout.PhotoFaceMaxRejections); err != nil {
				return err
			}
		}

		if layout.SchemaVersion >= 13 {
			if err := peoplestore.ExportEmailDocumentMetadata(ctx, tx, func(any) error { return nil }); err != nil {
				return err
			}
		}
		if layout.SchemaVersion >= 19 {
			if err := productionstore.ExportMailboxMetadata(ctx, tx, func(any) error { return nil }, layout.Postgres); err != nil {
				return err
			}
		}
		if layout.SchemaVersion >= 25 {
			if err := photostore.ValidatePhotoMetadataState(ctx, tx, layout.SchemaVersion, layout.Postgres); err != nil {
				return err
			}
		}
	}
	if layout.SchemaVersion >= 17 {
		if err := processingstore.ExportPageMetadata(ctx, tx, func(any) error { return nil }); err != nil {
			return err
		}
	}
	if layout.SchemaVersion >= 18 {
		if err := productionstore.ExportBundleMetadata(ctx, tx, func(any) error { return nil }); err != nil {
			return err
		}
	}
	if layout.SchemaVersion >= 22 {
		if err := productionstore.ValidatePackageMetadataState(ctx, tx, vaultID, layout.Postgres); err != nil {
			return err
		}
		if err := productionstore.ValidatePackageImportMetadataState(ctx, tx, layout.SchemaVersion); err != nil {
			return err
		}
	}
	if layout.SchemaVersion >= 26 {
		if err := productionstore.ValidateBatesMetadataState(ctx, tx); err != nil {
			return err
		}
		if err := productionstore.ValidateBatesArtifactState(ctx, tx); err != nil {
			return err
		}
	}
	topology, err := auditstore.LoadAuditTopologyRows(ctx, tx)
	if err != nil {
		return err
	}
	if err := auditstore.ValidateAuditTrashOrigins(topology); err != nil {
		return err
	}
	if err := audithistory.ValidateAuditAuthorityForLayout(ctx, tx, vaultID, nodeSequence, layout); err != nil {
		return err
	}
	var maxNodeID int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(id), 0) FROM nodes`).Scan(&maxNodeID); err != nil {
		return fmt.Errorf("reading maximum node ID: %w", err)
	}
	if nodeSequence < maxNodeID {
		return fmt.Errorf("node ID high-water mark %d is below maximum node ID %d", nodeSequence, maxNodeID)
	}
	if layout.Postgres {
		transaction, ok := tx.(*sql.Tx)
		if !ok {
			return errors.New("PostgreSQL metadata validation requires a transaction")
		}
		// Check pending deferred references before returning success. Keep them
		// immediate for the rest of this transaction; commit still enforces them.
		if _, err := transaction.ExecContext(ctx, `SET CONSTRAINTS ALL IMMEDIATE`); err != nil {
			return fmt.Errorf("checking metadata foreign keys: %w", err)
		}
		return nil
	}
	rows, err := tx.QueryContext(ctx, `PRAGMA foreign_key_check`)
	if err != nil {
		return fmt.Errorf("checking metadata foreign keys: %w", err)
	}
	defer func() { _ = rows.Close() }()
	if rows.Next() {
		var table string
		var rowID, parent any
		var fk int64
		if err := rows.Scan(&table, &rowID, &parent, &fk); err != nil {
			return fmt.Errorf("reading metadata foreign-key failure: %w", err)
		}
		return fmt.Errorf("metadata violates foreign key %s[%v] constraint %d", table, rowID, fk)
	}
	return rows.Err()
}

func validateVisualPreviewMetadataState(
	ctx context.Context, tx corestore.MetadataQuerier, vaultID string,
) error {
	var mismatch bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(
		SELECT 1 FROM visual_preview_generations g
		JOIN content_versions v ON v.version_id=g.content_version_id
		WHERE g.vault_uid<>$1 OR g.source_sha256<>v.blob_hash
	)`, vaultID).Scan(&mismatch); err != nil {
		return fmt.Errorf("validating visual preview attachment: %w", err)
	}
	if mismatch {
		return errors.New("visual preview generation does not match its vault or content version")
	}
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(
		SELECT 1 FROM visual_preview_generations g
		LEFT JOIN blobs b ON b.hash=g.output_blob_hash
		WHERE g.state='ready' AND (b.hash IS NULL OR b.size<>g.output_size)
	)`).Scan(&mismatch); err != nil {
		return fmt.Errorf("validating visual preview output blob: %w", err)
	}
	if mismatch {
		return errors.New("visual preview output size does not match its cataloged blob")
	}
	if err := exportVisualPreviews(ctx, tx, func(any) error { return nil }); err != nil {
		return fmt.Errorf("validating visual preview metadata: %w", err)
	}
	return nil
}

func readVaultIdentity(ctx context.Context, tx corestore.MetadataQuerier, legacyV090 bool) (string, error) {
	query := `SELECT vault_uid FROM vault_metadata WHERE singleton = 1`
	if legacyV090 {
		query = `SELECT vault_id FROM vault_metadata WHERE singleton = 1`
	}
	var vaultID string
	if err := tx.QueryRowContext(ctx, query).Scan(&vaultID); err != nil {
		return "", err
	}
	return vaultID, nil
}

func validateMetadataRelations(ctx context.Context, tx corestore.MetadataQuerier) error {
	checks := []struct {
		name  string
		query string
	}{
		{"tree does not have exactly one root", `
			SELECT (SELECT COUNT(*) FROM nodes WHERE parent_id IS NULL) != 1`},
		{"tree contains unreachable nodes", `
			WITH RECURSIVE reachable(id) AS (
			  SELECT id FROM nodes WHERE parent_id IS NULL
			  UNION SELECT n.id FROM nodes n JOIN reachable r ON n.parent_id = r.id
			)
			SELECT (SELECT COUNT(*) FROM reachable) != (SELECT COUNT(*) FROM nodes)`},
		{"node parent is not a directory", `
			SELECT EXISTS(SELECT 1 FROM nodes n JOIN nodes p ON p.id=n.parent_id WHERE p.kind != 'dir')`},
		{"trash parent is not a directory", `
			SELECT EXISTS(SELECT 1 FROM nodes n JOIN nodes p ON p.id=n.trash_parent WHERE p.kind != 'dir')`},
		{"trash root is not detached beneath the tree root", `
			SELECT EXISTS(
			  SELECT 1 FROM nodes n
			  WHERE n.trash_name IS NOT NULL
			    AND n.parent_id != (SELECT id FROM nodes WHERE parent_id IS NULL)
			)`},
		{"trash parent points inside its subtree", `
			WITH RECURSIVE trash_subtree(trash_root, id) AS (
			  SELECT id, id FROM nodes WHERE trash_name IS NOT NULL
			  UNION
			  SELECT s.trash_root, n.id
			  FROM trash_subtree s JOIN nodes n ON n.parent_id = s.id
			)
			SELECT EXISTS(
			  SELECT 1 FROM nodes root
			  JOIN trash_subtree s
			    ON s.trash_root = root.id AND s.id = root.trash_parent
			  WHERE root.trash_parent IS NOT NULL
			)`},
		{"trashed node does not belong to exactly one trash root", `
			WITH RECURSIVE trash_subtree(trash_root, id) AS (
			  SELECT id, id FROM nodes WHERE trash_name IS NOT NULL
			  UNION ALL
			  SELECT s.trash_root, n.id
			  FROM trash_subtree s JOIN nodes n ON n.parent_id = s.id
			)
			SELECT EXISTS(
			  SELECT 1 FROM nodes n
			  LEFT JOIN trash_subtree s ON s.id = n.id
			  WHERE n.trashed_at IS NOT NULL
			  GROUP BY n.id
			  HAVING COUNT(s.trash_root) != 1
			)`},
		{"trash subtree contains live node or mismatched timestamp", `
			WITH RECURSIVE trash_subtree(trash_root, root_stamp, id) AS (
			  SELECT id, trashed_at, id FROM nodes WHERE trash_name IS NOT NULL
			  UNION ALL
			  SELECT s.trash_root, s.root_stamp, n.id
			  FROM trash_subtree s JOIN nodes n ON n.parent_id = s.id
			)
			SELECT EXISTS(
			  SELECT 1 FROM trash_subtree s JOIN nodes n ON n.id = s.id
			  WHERE n.trashed_at IS NULL OR n.trashed_at != s.root_stamp
			)`},
		{"content version belongs to a directory", `
			SELECT EXISTS(SELECT 1 FROM content_versions v JOIN nodes n ON n.id=v.node_id WHERE n.kind != 'file')`},
		{"node current version does not belong to that node", `
			SELECT EXISTS(
			  SELECT 1 FROM nodes n LEFT JOIN content_versions v ON v.version_id=n.current_version_id
			  WHERE n.kind='file' AND (v.version_id IS NULL OR v.node_id != n.id)
			)`},
		{"content version revision exceeds its node revision", `
			SELECT EXISTS(SELECT 1 FROM content_versions v JOIN nodes n ON n.id=v.node_id
			 WHERE v.node_revision > n.revision)`},
		{"source content version belongs to another node", `
			SELECT EXISTS(
			  SELECT 1 FROM content_versions v JOIN content_versions source ON source.version_id=v.source_version_id
			  WHERE source.node_id != v.node_id
			)`},
		{"source content version is not older than its revert", `
			SELECT EXISTS(
			  SELECT 1 FROM content_versions v JOIN content_versions source ON source.version_id=v.source_version_id
			  WHERE source.node_revision >= v.node_revision
			)`},
		{"revert source content differs from new version", `
			SELECT EXISTS(
			  SELECT 1 FROM content_versions v JOIN content_versions source ON source.version_id=v.source_version_id
			  WHERE v.transition_kind='content_revert'
			    AND (source.blob_hash != v.blob_hash OR source.size != v.size
			         OR source.mime_type IS DISTINCT FROM v.mime_type)
			)`},
		{"content version size differs from blob authority", `
			SELECT EXISTS(SELECT 1 FROM content_versions v JOIN blobs b ON b.hash=v.blob_hash WHERE v.size != b.size)`},
		// Explicit version pruning may remove the revision-one create. UUID
		// identities are never reused and the node allocator/revision remain at
		// their high-water marks, so retained history may begin at any revision.
		{"content_create time differs from node creation", `
			SELECT EXISTS(
			  SELECT 1 FROM content_versions v JOIN nodes n ON n.id=v.node_id
			  WHERE v.transition_kind='content_create' AND v.recorded_at != n.created_at
			)`},
		{"node current version is not its newest content version", `
			SELECT EXISTS(
			  SELECT 1 FROM nodes n JOIN content_versions current ON current.version_id=n.current_version_id
			  WHERE EXISTS(SELECT 1 FROM content_versions newer
			    WHERE newer.node_id=n.id AND newer.node_revision > current.node_revision)
			)`},
		{"extracted text references missing blob authority", `
			SELECT EXISTS(SELECT 1 FROM extracted_text e LEFT JOIN blobs b ON b.hash=e.blob_hash WHERE b.hash IS NULL)`},
		{"provenance supersedes a missing fact", `
			SELECT EXISTS(
			  SELECT 1 FROM provenance p LEFT JOIN provenance prior ON prior.identity=p.supersedes
			  WHERE p.supersedes IS NOT NULL AND prior.identity IS NULL
			)`},
		{"provenance supersedes a fact on another node", `
			SELECT EXISTS(
			  SELECT 1 FROM provenance p JOIN provenance prior ON prior.identity=p.supersedes
			  WHERE prior.node_id != p.node_id
			)`},
		{"provenance supersession graph contains a cycle", `
			WITH RECURSIVE reachable(identity) AS (
			  SELECT identity FROM provenance WHERE supersedes IS NULL
			  UNION ALL
			  SELECT p.identity FROM provenance p JOIN reachable r ON p.supersedes=r.identity
			)
			SELECT (SELECT COUNT(*) FROM reachable) != (SELECT COUNT(*) FROM provenance)`},
	}
	for _, check := range checks {
		var failed bool
		if err := tx.QueryRowContext(ctx, check.query).Scan(&failed); err != nil {
			return fmt.Errorf("validating metadata (%s): %w", check.name, err)
		}
		if failed {
			return errors.New(check.name)
		}
	}
	return nil
}

type watchSourceKey struct {
	watchName string
	sourceRef string
}

func validateWatchSourceRelations(ctx context.Context, tx corestore.MetadataQuerier) error {
	nodeKinds, err := loadMetadataNodeKinds(ctx, tx)
	if err != nil {
		return err
	}
	cursors, err := loadWatchSourceNodes(ctx, tx, "cursor", `
		SELECT watch_name, source_ref, node_id FROM watch_sources`)
	if err != nil {
		return err
	}
	if err := requireWatchSourceFiles("cursor", cursors, nodeKinds); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT i.source_desc, p.original_path, p.node_id
        FROM provenance p JOIN ingests i ON i.id = p.ingest_id
        WHERE i.source_kind = 'watch'`)
	if err != nil {
		return fmt.Errorf("reading watched provenance: %w", err)
	}
	defer func() { _ = rows.Close() }()
	originals := make(map[int64]watchSourceKey)
	for rows.Next() {
		var key watchSourceKey
		var nodeID int64
		if err := rows.Scan(&key.watchName, &key.sourceRef, &nodeID); err != nil {
			return err
		}
		if nodeKinds[nodeID] != vaultrecord.NodeKindFile {
			return fmt.Errorf("watched provenance references non-file node %d", nodeID)
		}
		if prior, exists := originals[nodeID]; exists && prior != key {
			return fmt.Errorf("watched node %d has conflicting original paths", nodeID)
		}
		originals[nodeID] = key
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(cursors) != len(originals) {
		return errors.New("watched source cursors do not match provenance")
	}
	for key, nodeID := range cursors {
		if original, exists := originals[nodeID]; !exists || original.watchName != key.watchName {
			return fmt.Errorf("watched source cursor %q/%q does not match provenance owner", key.watchName, key.sourceRef)
		}
	}
	return nil
}

func loadMetadataNodeKinds(ctx context.Context, tx corestore.MetadataQuerier) (map[int64]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id, kind FROM nodes`)
	if err != nil {
		return nil, fmt.Errorf("reading metadata node kinds: %w", err)
	}
	defer func() { _ = rows.Close() }()
	kinds := make(map[int64]string)
	for rows.Next() {
		var id int64
		var kind string
		if err := rows.Scan(&id, &kind); err != nil {
			return nil, fmt.Errorf("scanning metadata node kind: %w", err)
		}
		kinds[id] = kind
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating metadata node kinds: %w", err)
	}
	return kinds, nil
}

func requireWatchSourceFiles(
	kind string, sources map[watchSourceKey]int64, nodeKinds map[int64]string,
) error {
	claimed := make(map[int64]watchSourceKey, len(sources))
	for key, nodeID := range sources {
		if nodeKinds[nodeID] != vaultrecord.NodeKindFile {
			return fmt.Errorf("watched source %s %q/%q references non-file node %d",
				kind, key.watchName, key.sourceRef, nodeID)
		}
		if prior, exists := claimed[nodeID]; exists {
			return fmt.Errorf(
				"watched source %s %q/%q and %q/%q reference the same node %d",
				kind, prior.watchName, prior.sourceRef, key.watchName, key.sourceRef, nodeID,
			)
		}
		claimed[nodeID] = key
	}
	return nil
}

func loadWatchSourceNodes(
	ctx context.Context, tx corestore.MetadataQuerier, kind, query string,
) (map[watchSourceKey]int64, error) {
	rows, err := tx.QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("reading watched source %s: %w", kind, err)
	}
	defer func() { _ = rows.Close() }()
	result := make(map[watchSourceKey]int64)
	for rows.Next() {
		var key watchSourceKey
		var nodeID int64
		if err := rows.Scan(&key.watchName, &key.sourceRef, &nodeID); err != nil {
			return nil, fmt.Errorf("scanning watched source %s: %w", kind, err)
		}
		if priorNode, exists := result[key]; exists && priorNode != nodeID {
			return nil, fmt.Errorf("watched source %q/%q identifies multiple nodes",
				key.watchName, key.sourceRef)
		}
		result[key] = nodeID
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating watched source %s: %w", kind, err)
	}
	return result, nil
}

// markImportedSupersededLexicalGenerationsTx restores the collection markers
// that metadata JSONL does not carry. Export keeps a lexical generation only
// while the head, a rendition job, or a durable root needs it. Every imported
// generation other than the head is therefore superseded, and collection still
// skips it while a job or an active root holds it.
func markImportedSupersededLexicalGenerationsTx(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, `INSERT INTO rendition_lexical_superseded(generation_id)
		SELECT g.generation_id FROM rendition_lexical_generations g
		WHERE NOT EXISTS (SELECT 1 FROM rendition_lexical_heads h WHERE h.generation_id=g.generation_id)
		ON CONFLICT(generation_id) DO NOTHING`); err != nil {
		return fmt.Errorf("marking imported superseded lexical generations: %w", err)
	}
	return nil
}
