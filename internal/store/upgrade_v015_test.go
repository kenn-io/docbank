package store_test

import (
	"bytes"
	"database/sql"
	_ "embed"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/bundle"
	"go.kenn.io/docbank/internal/auditstore"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/productionstore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
	"go.kenn.io/docbank/internal/vaultrecord"
	docsqlite "go.kenn.io/docbank/sqlite"
)

//go:embed testdata/schema-v0.15.0.sql
var schemaV0150SQL string

//go:embed testdata/schema-v0.15.1.sql
var schemaV0151SQL string

//go:embed testdata/schema-v0.16.0.sql
var schemaV0160SQL string

//go:embed testdata/schema-v0.17.0.sql
var schemaV0170SQL string

//go:embed testdata/schema-v0.20.0.sql
var schemaV0200SQL string

//go:embed testdata/schema-nightly-v51.sql
var schemaNightlyV51SQL string

//go:embed testdata/schema-v0.22.0.sql
var schemaV0220SQL string

//go:embed testdata/schema-nightly-v53.sql
var schemaNightlyV53SQL string

//go:embed testdata/schema-nightly-v54.sql
var schemaNightlyV54SQL string

// releasedSchemaFixtures holds exact schemas for releases from v0.15.0 on and
// supported nightly schemas, keyed by storage schema version.
var releasedSchemaFixtures = map[int]string{
	28: schemaV0150SQL,
	29: schemaV0151SQL,
	41: schemaV0160SQL,
	48: schemaV0170SQL,
	50: schemaV0200SQL,
	51: schemaNightlyV51SQL,
	52: schemaV0220SQL,
	53: schemaNightlyV53SQL,
	54: schemaNightlyV54SQL,
}

// firstFixtureStorageSchemaVersion is the oldest schema in
// releasedSchemaFixtures. Older releases have their own upgrade tests.
const firstFixtureStorageSchemaVersion = 28

const releasedFixtureVaultID = "10000000-0000-4000-8000-000000000028"

// newReleasedFixtureStore creates a vault with an exact released schema and
// returns a Store bound to it. Seeding through current code is limited to
// tables whose layout matches the released one.
func newReleasedFixtureStore(t *testing.T, path string, driver docsqlite.Driver, schema string, version int) (*sql.DB, *store.Store) {
	t.Helper()
	db, err := driver.Open(path, docsqlite.OpenOptions{Access: docsqlite.Create, TransactionMode: docsqlite.Immediate})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	db.SetMaxOpenConns(1)
	_, err = db.ExecContext(t.Context(), schema)
	require.NoError(t, err)
	// Current writers need a feed table, which releases before v0.17.0 lack.
	// Keep it connection-local so closing the builder leaves only the exact
	// released schema on disk.
	var feedTables int
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM sqlite_schema WHERE name='vault_changes'`).Scan(&feedTables))
	if feedTables == 0 {
		_, err = db.ExecContext(t.Context(), `CREATE TEMP TABLE vault_changes(seq INTEGER PRIMARY KEY,kind TEXT,node_id INTEGER,node_revision INTEGER)`)
		require.NoError(t, err)
	} else {
		_, err = db.ExecContext(t.Context(), `INSERT INTO vault_change_head(singleton,epoch) VALUES(1,'20000000-0000-4000-8000-000000000048')`)
		require.NoError(t, err)
	}
	_, err = db.ExecContext(t.Context(), `INSERT INTO vault_metadata(singleton,vault_uid,schema_version) VALUES(1,?,?)`, releasedFixtureVaultID, version)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `INSERT INTO nodes(id,parent_id,name,kind,revision,created_at,modified_at)
		VALUES(1,NULL,'','dir',1,'2026-08-16T12:00:00.000000000Z','2026-08-16T12:00:00.000000000Z')`)
	require.NoError(t, err)
	tx, err := db.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	primary, err := corestore.EnsurePrimaryBlobStoreTx(t.Context(), tx)
	require.NoError(t, err)
	require.NoError(t, store.InitializeDocumentPeopleState(t.Context(), tx))
	require.NoError(t, processingstore.EnsureProcessingIncarnationTx(t.Context(), tx, nil))
	require.NoError(t, tx.Commit())
	return db, store.New(&corestore.Core{DB: db, WriteDB: db, Root: 1, Vault: releasedFixtureVaultID, PrimaryStoreID: primary.ID, Driver: driver})
}

func dumpReleasedOperationalTables(t *testing.T, q corestore.MetadataQuerier) string {
	t.Helper()
	var out strings.Builder
	for _, table := range slices.Concat(store.ReleasedStorageOperationTables, store.ReleasedPendingDeletionTables) {
		dumpReleasedTable(t, q, table, &out)
	}
	return out.String()
}

func dumpReleasedTable(t *testing.T, q corestore.MetadataQuerier, table string, out *strings.Builder) {
	t.Helper()
	columns, err := store.QueryTableColumns(t.Context(), q, table)
	require.NoError(t, err)
	// Order by content: WITHOUT ROWID tables have no rowid.
	rows, err := q.QueryContext(t.Context(), `SELECT `+strings.Join(columns, ",")+` FROM `+table+` ORDER BY `+strings.Join(columns, ","))
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()
	values := make([]any, len(columns))
	pointers := make([]any, len(values))
	for i := range values {
		pointers[i] = &values[i]
	}
	for rows.Next() {
		require.NoError(t, rows.Scan(pointers...))
		fmt.Fprintf(out, "%s %q\n", table, values)
	}
	require.NoError(t, rows.Err())
}

func TestUpgradeReleasedV0160KeepsPhotoCheckoutState(t *testing.T) {
	t.Parallel()
	for _, driver := range storetest.V090UpgradeDrivers() {
		t.Run(driver.Name, func(t *testing.T) {
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), "docbank.db")
			db, legacy := newReleasedFixtureStore(t, path, driver.Driver, schemaV0160SQL, 41)
			node := createReleasedFixtureFile(t, legacy, "photo.jpg", storetest.FakeHash("a1"), 8, "image/jpeg")
			seedReleasedPhotoAsset(t, db, node.ID)
			checkout, operation, _, err := legacy.CreatePhotoCheckout(ctx,
				photostore.PhotoCheckoutSelection{AssetIDs: []string{"40000000-0000-4000-8000-000000000001"}}, "checkout", "directory-identity", 100)
			require.NoError(t, err)
			entries, err := legacy.PhotoCheckoutEntries(ctx, checkout.ID)
			require.NoError(t, err)
			require.Len(t, entries, 1)
			require.NoError(t, legacy.PublishPhotoCheckoutEntry(ctx, entries[0], func() (bool, error) { return true, nil }))
			require.NoError(t, legacy.ObservePhotoCheckoutEntries(ctx, checkout.ID, "directory-identity", []photostore.PhotoCheckoutObservation{{
				FileID: entries[0].FileID, Identity: "file-identity", Hash: entries[0].Hash, Size: entries[0].Size,
				Mtime: "2026-10-05T12:00:00.000000000Z", Since: "2026-10-05T12:01:00.000000000Z", State: "clean",
			}}))
			_, err = legacy.ClaimStorageOperation(ctx, operation.ID)
			require.NoError(t, err)
			require.NoError(t, legacy.ClaimPhotoCheckout(ctx, checkout.ID, operation.ID))
			require.NoError(t, legacy.DeferStorageOperation(ctx, operation.ID, errors.New("waiting for checkout destination")))
			_, err = legacy.RetirePhotoCheckout(ctx, checkout.ID)
			require.NoError(t, err)
			var released strings.Builder
			for _, table := range []string{"photo_checkouts", "photo_checkout_entries", "storage_operations"} {
				dumpReleasedTable(t, db, table, &released)
			}
			require.NoError(t, db.Close())

			s, err := store.Open(t.Context(), path, driver.Driver)
			require.NoError(t, err)
			defer func() { require.NoError(t, s.Close()) }()

			var upgraded strings.Builder
			for _, table := range []string{"photo_checkouts", "photo_checkout_entries", "storage_operations"} {
				dumpReleasedTable(t, s.DB, table, &upgraded)
			}
			assert.Equal(t, released.String(), upgraded.String(), "checkout bindings, observations, and pending work survive the upgrade")
			require.NoError(t, s.ValidateMetadata(ctx))
		})
	}
}

// A v0.17.0 vault keeps the state that metadata JSONL leaves out: watch
// absence marks, pending description text, face scan markers, description jobs
// with their explicit start, and the change feed position.
func TestUpgradeReleasedV0170KeepsLocalState(t *testing.T) {
	t.Parallel()
	tables := []string{"watch_source_absences", "photo_suggestions", "photo_face_scans",
		"rendition_jobs", "rendition_job_waiters", "photo_description_explicit_waiters",
		"vault_change_head", "vault_changes"}
	for _, driver := range storetest.V090UpgradeDrivers() {
		t.Run(driver.Name, func(t *testing.T) {
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), "docbank.db")
			db, legacy := newReleasedFixtureStore(t, path, driver.Driver, schemaV0170SQL, 48)
			run, err := legacy.BeginIngestRun(ctx, "watch", "archive", false)
			require.NoError(t, err)
			note, err := legacy.IngestFileExact(ctx, run, legacy.RootID(), "note.txt", storetest.FakeHash("c1"), 4, "text/plain", "note.txt", "")
			require.NoError(t, err)
			_, err = db.ExecContext(ctx, `INSERT INTO watch_sources(watch_name,source_ref,node_id,blob_hash,size) VALUES('archive','note.txt',?,?,?)`, note.ID, note.BlobHash, note.Size)
			require.NoError(t, err)
			gone := store.WatchPresenceScan{ListedDirs: []string{""}}
			require.NoError(t, legacy.ReconcileWatchSourcePresence(ctx, "archive", gone, time.Date(2026, 10, 30, 9, 0, 0, 0, time.UTC)))

			pending := storetest.AlbumAsset(t, legacy, "pending.jpg")
			storetest.PutPhotoSuggestion(t, legacy, pending, document.PhotoDescription{Caption: "A harbor at dusk."})

			described := storetest.AlbumAsset(t, legacy, "described.jpg")
			node, err := legacy.NodeByID(ctx, described.Files[0].NodeID)
			require.NoError(t, err)
			_, err = db.ExecContext(ctx, `INSERT INTO photo_face_scans(content_version_id,detector_fingerprint) VALUES(?,?)`, node.CurrentVersionID, storetest.FakeHash("d4"))
			require.NoError(t, err)
			request := storetest.PhotoDescriptionJobRequest(t, legacy, node.CurrentVersionID, storetest.ProducerB, true)
			storetest.GrantRenditionJobConsent(t, legacy, request)
			storetest.StartPhotoDescription(t, legacy, request, time.Now().UTC().Add(time.Minute))

			var released strings.Builder
			for _, table := range tables {
				dumpReleasedTable(t, db, table, &released)
			}
			for _, kept := range tables {
				require.Containsf(t, released.String(), kept+" ", "the released vault has %s rows", kept)
			}
			require.NoError(t, db.Close())

			s, err := store.Open(t.Context(), path, driver.Driver)
			require.NoError(t, err)
			defer func() { require.NoError(t, s.Close()) }()

			var upgraded strings.Builder
			for _, table := range tables {
				dumpReleasedTable(t, s.DB, table, &upgraded)
			}
			assert.Equal(t, released.String(), upgraded.String(), "local state survives the upgrade unchanged")
			require.NoError(t, s.ValidateMetadata(ctx))
		})
	}
}

// A v0.20.0 vault keeps schema 50 state across the cutover to schema 51:
// document supersessions, effective windows, embedding admission origins, and
// explicit embedding requests.
func TestUpgradeReleasedV0200KeepsSchema50State(t *testing.T) {
	t.Parallel()
	tables := []string{"node_supersessions", "node_effective_windows",
		"embedding_input_generations", "embedding_explicit_requests"}
	for _, driver := range storetest.V090UpgradeDrivers() {
		t.Run(driver.Name, func(t *testing.T) {
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), "docbank.db")
			db, legacy := newReleasedFixtureStore(t, path, driver.Driver, schemaV0200SQL, 50)
			predecessor := createReleasedFixtureFile(t, legacy, "lease-2024.txt", storetest.FakeHash("a1"), 4, "text/plain")
			successor := createReleasedFixtureFile(t, legacy, "lease-2025.txt", storetest.FakeHash("b2"), 4, "text/plain")
			note := "renewed for 2025"
			_, err := legacy.PutSupersession(ctx, successor.ID, predecessor.ID, predecessor.Revision, &note)
			require.NoError(t, err)
			_, err = legacy.PutEffectiveWindow(ctx, successor.ID, successor.Revision, "2025-01-01", "2025-12-31")
			require.NoError(t, err)

			_, versionID, profile, attachmentID := storetest.SeedEmbeddingCatalog(t, legacy)
			record := storetest.EmbeddingSetFixture(ctx, legacy, versionID, profile.Fingerprint,
				document.EmbeddingInputRenditionChunk, "chunk", attachmentID)
			record, err = processingstore.NormalizeEmbeddingSetRecord(record)
			require.NoError(t, err)
			record.InputGeneration.AdmissionOrigin = processingstore.EmbeddingAdmissionOriginExplicit
			binding := storetest.WorkerProfileEmbeddingBinding(t, profile, "chunk")
			consent := processingstore.ProviderOperationAuthorizationRequest{
				Principal: "operator:v50", Scope: "embedding:chunk",
				ProfileFingerprint: profile.Fingerprint, DisclosureFingerprint: binding.DisclosureFingerprint,
				InputClasses: []string{string(binding.InputKind)}, RetainedArtifactClasses: []string{"embedding_vector_set"},
			}
			_, err = legacy.GrantConsent(ctx, processingstore.ProcessingConsentGrantRequest{
				Principal: consent.Principal, Scope: consent.Scope, ProfileFingerprint: consent.ProfileFingerprint,
				DisclosureFingerprint: consent.DisclosureFingerprint, InputClasses: consent.InputClasses,
				RetainedArtifactClasses: consent.RetainedArtifactClasses,
			})
			require.NoError(t, err)
			_, err = legacy.EnqueueEmbeddingJob(ctx, processingstore.EmbeddingJobRequest{
				ContentVersionID: versionID, Profile: profile, BindingID: "chunk",
				Descriptor: record.VectorSpace.Descriptor, InputGeneration: record.InputGeneration,
				Authorization: consent,
			})
			require.NoError(t, err)

			var released strings.Builder
			for _, table := range tables {
				dumpReleasedTable(t, db, table, &released)
			}
			for _, kept := range tables {
				require.Containsf(t, released.String(), kept+" ", "the released vault has %s rows", kept)
			}
			require.NoError(t, db.Close())

			s, err := store.Open(t.Context(), path, driver.Driver)
			require.NoError(t, err)
			defer func() { require.NoError(t, s.Close()) }()

			var upgraded strings.Builder
			for _, table := range tables {
				dumpReleasedTable(t, s.DB, table, &upgraded)
			}
			assert.Equal(t, released.String(), upgraded.String(), "schema 50 state survives the upgrade unchanged")
			require.NoError(t, s.ValidateMetadata(ctx))
		})
	}
}

func TestUpgradeNightlyV51WithVectorIndex(t *testing.T) {
	t.Parallel()
	for _, driver := range storetest.V090UpgradeDrivers() {
		t.Run(driver.Name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "docbank.db")
			db, legacy := newReleasedFixtureStore(t, path, driver.Driver, schemaNightlyV51SQL, 51)
			docs := storetest.NewVectorIndexDocuments(t, func(*testing.T) *store.Store { return legacy }, 1)
			vectors := docs.Vectors([2]float32{1, 0})
			published := storetest.PublishVectorIndexForTest(t, legacy, docs.Space, time.Now().UTC(), storetest.VectorIndexPublish{Vectors: vectors})
			require.Equal(t, 1, published.RowCount)
			var indexedRows int
			require.NoError(t, db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM vector_store_chunks`).Scan(&indexedRows))
			require.Equal(t, 1, indexedRows)
			view, err := legacy.OpenVectorIndexView(t.Context(), published)
			require.NoError(t, err)
			neighbors, err := view.Search(t.Context(), storetest.VectorIndexQuery(1, 0), 1)
			require.NoError(t, err)
			require.Equal(t, docs.Rows, storetest.NeighborRows(neighbors))
			require.NoError(t, db.Close())

			s, err := store.Open(t.Context(), path, driver.Driver)
			require.NoError(t, err)
			defer func() { require.NoError(t, s.Close()) }()
			require.FileExists(t, path+".schema-v51.bak")
			source, err := s.CaptureVectorIndexSource(t.Context(), docs.Space)
			require.NoError(t, err)
			require.Len(t, source.Members, 1)
			published = storetest.PublishVectorIndexForTest(t, s, docs.Space, time.Now().UTC(), storetest.VectorIndexPublish{Vectors: vectors})
			view, err = s.OpenVectorIndexView(t.Context(), published)
			require.NoError(t, err)
			neighbors, err = view.Search(t.Context(), storetest.VectorIndexQuery(1, 0), 1)
			require.NoError(t, err)
			assert.Equal(t, docs.Rows, storetest.NeighborRows(neighbors))
		})
	}
}

// seedV0150PendingWork records a photo, consent with a retrying rendition
// job, a queued photo import, its cleanup record, and every pending deletion.
func seedV0150PendingWork(t *testing.T, db *sql.DB, legacy *store.Store) (photoNodeID int64, jobID, operationID string) {
	t.Helper()
	ctx := t.Context()
	node := createReleasedFixtureFile(t, legacy, "released-photo.raw", storetest.FakeHash("a1"), 4, "application/octet-stream")
	seedReleasedPhotoAsset(t, db, node.ID)
	const at = "2026-10-05T12:00:00.000000000Z"

	versions := storetest.SeedRenditionCatalogVersions(t, legacy)
	request := storetest.RenditionJobTestRequest(versions[0], storetest.CatalogProcessingProfile(t, false))
	storetest.GrantRenditionJobConsent(t, legacy, request)
	job, waiter, err := legacy.EnqueueRenditionJob(ctx, request)
	require.NoError(t, err)
	now := time.Now().UTC()
	claim, err := legacy.ClaimRenditionJob(ctx, job.ID, "worker:released", now, time.Minute, nil)
	require.NoError(t, err)
	_, err = legacy.BeginRenditionProvider(ctx, claim, waiter.ID, now.Add(time.Second), storetest.RenditionJobTestSnapshot(request))
	require.NoError(t, err)
	require.NoError(t, legacy.CheckpointRenditionProvider(ctx, claim, "released-provider-handle", now.Add(2*time.Second)))
	require.NoError(t, legacy.MarkRenditionJobRetry(ctx, claim, processingstore.RenditionFailureTransient, now.Add(3*time.Second), now.Add(4*time.Second)))

	// Current operation seeding needs checkout retention tables. Temporary
	// tables keep the released on-disk schema exact for the upgrade.
	_, err = db.ExecContext(t.Context(), `CREATE TEMP TABLE photo_checkouts (checkout_id TEXT, operation_id TEXT, retired_at TEXT);
		CREATE TEMP TABLE photo_checkout_entries (checkout_id TEXT, file_id TEXT, published INTEGER)`)
	require.NoError(t, err)
	operation, err := legacy.CreateLocalOperation(ctx, processingstore.StorageOperationKindPhotoImport, `{}`)
	require.NoError(t, err)
	purged := storetest.FakeHash("b2")
	require.NoError(t, legacy.WithStorageTx(ctx, func(tx *sql.Tx) error { return legacy.EnsureBlobTx(t.Context(), tx, purged, 9) }))
	for _, statement := range []struct {
		query string
		args  []any
	}{
		{`INSERT INTO storage_operation_stores(operation_id,store_id,role) VALUES(?,?,'destination')`,
			[]any{operation.ID, legacy.PrimaryStoreID}},
		{`INSERT INTO storage_operation_cleanup(operation_id,store_id,loose_hash) VALUES(?,?,?)`,
			[]any{operation.ID, legacy.PrimaryStoreID, storetest.FakeHash("c3")}},
		{`INSERT INTO gc_loose_retirements(store_id,blob_hash,loose_encoding) VALUES(?,?,0)`,
			[]any{legacy.PrimaryStoreID, storetest.FakeHash("d4")}},
		{`INSERT INTO derivative_blob_purge_pending(blob_hash) VALUES(?)`, []any{purged}},
		{`INSERT INTO blob_packs(store_id,pack_id,entry_count,stored_bytes,created_at) VALUES(?,'purged-pack',0,0,?)`,
			[]any{legacy.PrimaryStoreID, at}},
		{`INSERT INTO derivative_pack_purge_pending(store_id,pack_id) VALUES(?,'purged-pack')`,
			[]any{legacy.PrimaryStoreID}},
	} {
		_, err := db.ExecContext(t.Context(), statement.query, statement.args...)
		require.NoError(t, err)
	}
	return node.ID, job.ID, operation.ID
}

func TestUpgradeReleasedV0150PreservesAuthorityAndPendingWork(t *testing.T) {
	t.Parallel()
	for _, driver := range storetest.V090UpgradeDrivers() {
		t.Run(driver.Name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "docbank.db")
			db, legacy := newReleasedFixtureStore(t, path, driver.Driver, schemaV0150SQL, 28)
			photoNodeID, jobID, operationID := seedV0150PendingWork(t, db, legacy)
			incarnation, err := legacy.CurrentProcessingIncarnation(t.Context())
			require.NoError(t, err)
			snapshot, err := db.BeginTx(t.Context(), &sql.TxOptions{ReadOnly: true})
			require.NoError(t, err)
			var released bytes.Buffer
			require.NoError(t, store.ExportReleasedMetadataSnapshot(t.Context(), snapshot, &released, 28))
			pending := dumpReleasedOperationalTables(t, snapshot)
			require.NoError(t, snapshot.Rollback())
			require.NoError(t, db.Close())
			require.Equal(t, len(store.ReleasedStorageOperationTables)+len(store.ReleasedPendingDeletionTables),
				strings.Count(pending, "\n"), "the fixture seeds one row in every copied table")

			s, err := store.Open(t.Context(), path, driver.Driver)
			require.NoError(t, err)
			defer func() { require.NoError(t, s.Close()) }()

			var version int
			require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT schema_version FROM vault_metadata`).Scan(&version))
			assert.Equal(t, vaultrecord.CurrentStorageSchemaVersion, version)
			var upgraded bytes.Buffer
			require.NoError(t, s.ExportMetadata(t.Context(), &upgraded))
			assert.Equal(t, normalizeReleasedUpgradeSnapshot(t, released.Bytes()), normalizeReleasedUpgradeSnapshot(t, upgraded.Bytes()))
			assert.Equal(t, pending, dumpReleasedOperationalTables(t, s.DB))

			current, err := s.CurrentProcessingIncarnation(t.Context())
			require.NoError(t, err)
			assert.Equal(t, incarnation, current, "processing consent survives the upgrade")
			resumedAt := time.Now().UTC().Add(10 * time.Second)
			claim, err := s.ClaimRenditionJob(t.Context(), jobID, "worker:upgraded", resumedAt, time.Minute, nil)
			require.NoError(t, err)
			_, err = s.RenditionJobWorkByClaim(t.Context(), claim, resumedAt)
			require.NoError(t, err, "a pending rendition job keeps its authorization")

			resumable, err := s.ResumableStorageOperations(t.Context())
			require.NoError(t, err)
			require.Len(t, resumable, 1)
			assert.Equal(t, operationID, resumable[0].ID)

			asset, err := s.PhotoAssetForNode(t.Context(), photoNodeID)
			require.NoError(t, err)
			assert.Equal(t, "40000000-0000-4000-8000-000000000001", asset.ID)
			require.FileExists(t, path+store.V28BackupSuffix)
		})
	}
}

// Coverage guard: each released schema still upgrades to the current one.
// When the current schema moves past a fixture's version, this test fails
// until that version has a cutover adapter.
func TestEveryReleasedSchemaFixtureUpgrades(t *testing.T) {
	t.Parallel()
	for version, schema := range releasedSchemaFixtures {
		for _, driver := range storetest.V090UpgradeDrivers() {
			t.Run(fmt.Sprintf("v%d/%s", version, driver.Name), func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "docbank.db")
				db, legacy := newReleasedFixtureStore(t, path, driver.Driver, schema, version)
				node := createReleasedFixtureFile(t, legacy, "released.jpg", storetest.FakeHash("e5"), 8, "image/jpeg")
				seedReleasedPhotoAsset(t, db, node.ID)
				seedReleasedMtime(t, db, node.ID, "2024-03-05T10:00:00Z")
				definition, err := legacy.CreateSavedQuery(t.Context(), "Released", "", querystore.SavedQueryKindQuery, []byte(`{}`))
				require.NoError(t, err)
				first := uuid.New().String()
				second := uuid.New().String()
				at := corestore.NowRFC3339()
				_, err = db.ExecContext(t.Context(), `INSERT INTO saved_query_runs(run_id,saved_query_id,saved_query_revision,query_fingerprint,snapshot_id,member_hash,total,total_bytes,ran_at,expires_at) VALUES(?,?,1,?,?,?,0,0,?,?)`, first, definition.ID, definition.Fingerprint, strings.Repeat("a", 32), strings.Repeat("b", 64), at, at)
				require.NoError(t, err)
				_, err = db.ExecContext(t.Context(), `INSERT INTO saved_query_runs(run_id,saved_query_id,saved_query_revision,query_fingerprint,snapshot_id,member_hash,total,total_bytes,ran_at,expires_at,previous_run_id,previous_member_hash,previous_total,previous_query_fingerprint) VALUES(?,?,1,?,?,?,0,0,?,?,?,?,0,?)`, second, definition.ID, definition.Fingerprint, strings.Repeat("c", 32), strings.Repeat("b", 64), at, at, first, strings.Repeat("b", 64), definition.Fingerprint)
				require.NoError(t, err)
				// Backup repository ownership and consent name the installation's
				// processing incarnation, so an upgrade must keep it.
				var incarnationTables int
				require.NoError(t, db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM sqlite_master WHERE name='current_processing_incarnation'`).Scan(&incarnationTables))
				var incarnation processingstore.ProcessingIncarnation
				if incarnationTables == 1 {
					incarnation, err = legacy.CurrentProcessingIncarnation(t.Context())
					require.NoError(t, err)
				}
				require.NoError(t, db.Close())
				for _, source := range store.ReleasedStorageSchemas {
					if source.Version != version || source.InPlaceStatements() == nil {
						continue
					}
					// Check the copy before Open can recreate missing indexes or triggers.
					require.NoError(t, store.PrepareReleasedSchemaUpgradeWith(t.Context(), path, driver.Driver))
					upgraded, err := driver.Driver.Open(path, docsqlite.OpenOptions{Access: docsqlite.ReadWriteExisting, TransactionMode: docsqlite.Deferred})
					require.NoError(t, err)
					fresh := schemaContractDB(t, driver.Driver, store.SchemaSQL)
					assert.Equal(t, schemaCatalogDigest(t, fresh), schemaCatalogDigest(t, upgraded))
					assert.Equal(t, schemaIndexDigests(t, fresh), schemaIndexDigests(t, upgraded))
					require.NoError(t, upgraded.Close())
				}
				s, err := store.Open(t.Context(), path, driver.Driver)
				require.NoError(t, err)
				defer func() { require.NoError(t, s.Close()) }()
				if incarnationTables == 1 {
					current, err := s.CurrentProcessingIncarnation(t.Context())
					require.NoError(t, err)
					assert.Equal(t, incarnation, current, "an in-place upgrade keeps the installation identity")
				}
				firstRun := storetest.PersistedSavedQueryRun(t, s, first)
				secondRun := storetest.PersistedSavedQueryRun(t, s, second)
				assert.Equal(t, first, secondRun.PreviousRunID)
				assert.Empty(t, firstRun.PreviousRunID)
				assert.False(t, firstRun.Photos)
				assert.False(t, secondRun.Photos)
				var current int
				require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT schema_version FROM vault_metadata`).Scan(&current))
				assert.Equal(t, vaultrecord.CurrentStorageSchemaVersion, current)
				asset, err := s.PhotoAssetForNode(t.Context(), node.ID)
				require.NoError(t, err)
				require.Nil(t, asset.HiddenAt)
				require.Equal(t, node.ID, asset.Files[0].NodeID)

				person, err := s.CreatePerson(t.Context(), "Ada", "operator")
				require.NoError(t, err)
				currentNode, err := s.NodeByID(t.Context(), node.ID)
				var absenceCount int
				require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM watch_source_absences`).Scan(&absenceCount))
				require.Zero(t, absenceCount)
				require.NoError(t, err)
				face, _, err := s.CreatePhotoFace(t.Context(), currentNode.CurrentVersionID, uuid.New().String(), document.FaceBox{Width: 0.2, Height: 0.2}, person.PersonID)
				require.NoError(t, err)
				faces, _, _, err := storetest.PhotoFacePersonNames(t.Context(), s, currentNode.CurrentVersionID)
				require.NoError(t, err)
				require.Equal(t, []processingstore.PhotoFace{face}, faces)
				page, err := s.ListPhotoAssets(t.Context(), photostore.PhotoBrowseRequest{Query: storetest.SnapshotTestQuery(t, `{"sort":{"field":"capture_time","direction":"desc"}}`)}, nil)
				require.NoError(t, err)
				require.Len(t, page.Items, 1)
				require.Equal(t, "2024-03-05T10:00:00Z", *page.Items[0].FileModifiedTime, "an EXIF-less photo is placed by its released mtime")
			})
		}
	}
}

// Released tables, triggers, and views are frozen. Startup may add non-unique
// indexes in place.
func TestReleasedSchemaFixturesMatchVersions(t *testing.T) {
	t.Parallel()
	for _, version := range store.ReleasedStorageSchemaVersions {
		if version < firstFixtureStorageSchemaVersion {
			continue
		}
		fixture, ok := releasedSchemaFixtures[version]
		require.Truef(t, ok, "released storage schema %d needs an exact fixture in releasedSchemaFixtures", version)
		if version == vaultrecord.CurrentStorageSchemaVersion {
			for _, driver := range storetest.V090UpgradeDrivers() {
				t.Run(driver.Name, func(t *testing.T) {
					path := t.TempDir()
					released, _ := newReleasedFixtureStore(t, filepath.Join(path, "released.db"), driver.Driver, fixture, version)
					current, _ := newReleasedFixtureStore(t, filepath.Join(path, "current.db"), driver.Driver, store.SchemaSQL, version)
					message := fmt.Sprintf("schema.sql differs from released schema %d; bump vaultrecord.CurrentStorageSchemaVersion and add a cutover adapter", version)
					changes, after := releasedSchemaChanges(t, released, current)
					assert.Empty(t, changes)
					beforeOpen, err := os.Stat(filepath.Join(path, "released.db"))
					require.NoError(t, err)
					require.NoError(t, released.Close())
					opened, err := store.Open(t.Context(), filepath.Join(path, "released.db"), driver.Driver)
					require.NoError(t, err, message)
					t.Cleanup(func() { require.NoError(t, opened.Close()) })
					afterOpen, err := os.Stat(filepath.Join(path, "released.db"))
					require.NoError(t, err)
					assert.True(t, os.SameFile(beforeOpen, afterOpen), "compatible index additions keep the released database in place")
					assert.Equal(t, after, releasedSchemaCatalog(t, opened.DB), message)
				})
			}
		}
	}
	for version := range releasedSchemaFixtures {
		assert.Contains(t, store.ReleasedStorageSchemaVersions, version)
	}
}

func releasedSchemaChanges(t *testing.T, released, candidate *sql.DB) ([]string, map[[2]string][3]string) {
	t.Helper()
	before := releasedSchemaCatalog(t, released)
	after := releasedSchemaCatalog(t, candidate)
	var changes []string
	for key, object := range before {
		if after[key] != object {
			changes = append(changes, fmt.Sprintf("changed or missing %s %s", key[0], key[1]))
		}
	}
	for key, object := range after {
		if _, existed := before[key]; existed {
			continue
		}
		if key[0] != "index" {
			changes = append(changes, fmt.Sprintf("added %s %s", key[0], key[1]))
			continue
		}
		var unique bool
		require.NoError(t, candidate.QueryRowContext(t.Context(), `SELECT "unique" FROM pragma_index_list(?) WHERE name=?`, object[1], key[1]).Scan(&unique))
		if unique {
			changes = append(changes, "added unique index "+key[1])
		}
	}
	slices.Sort(changes)
	return changes, after
}

func TestReleasedSchemaChanges(t *testing.T) {
	t.Parallel()
	const base = "CREATE TABLE item (id INTEGER); CREATE TRIGGER trig AFTER INSERT ON item BEGIN SELECT 1; END;"
	const index = " CREATE INDEX idx ON item(id);"
	cases := []struct {
		name                string
		before, after, want string
	}{
		{"unique", base, base + " CREATE UNIQUE INDEX idx ON item(id);", "added unique index idx"},
		{"changed table", base, strings.Replace(base, "id INTEGER", "id TEXT", 1), "changed or missing table item"},
		{"removed trigger", base, "CREATE TABLE item (id INTEGER);", "changed or missing trigger trig"},
		{"added table", base, base + " CREATE TABLE extra (id INTEGER);", "added table extra"},
		{"removed index", base + index, base, "changed or missing index idx"},
		{"added index", base, base + index, ""},
		{"shared name", base + " CREATE INDEX trig ON item(id);", base + " CREATE INDEX trig ON item(id DESC);", "changed or missing index trig"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, driver := range storetest.V090UpgradeDrivers() {
				t.Run(driver.Name, func(t *testing.T) {
					before := schemaContractDB(t, driver.Driver, tc.before)
					after := schemaContractDB(t, driver.Driver, tc.after)
					changes, _ := releasedSchemaChanges(t, before, after)
					if tc.want == "" {
						assert.Empty(t, changes)
					} else {
						assert.Contains(t, changes, tc.want)
					}
				})
			}
		})
	}
}

func releasedSchemaCatalog(t *testing.T, db *sql.DB) map[[2]string][3]string {
	t.Helper()
	catalog := make(map[[2]string][3]string)
	for _, row := range releasedSchemaCatalogRows(t, db, true) {
		catalog[[2]string{row[0], row[1]}] = [3]string{row[0], row[2], row[3]}
	}
	return catalog
}

func releasedSchemaCatalogRows(t *testing.T, db *sql.DB, indexes bool) [][4]string {
	t.Helper()
	rows, err := db.QueryContext(t.Context(), `SELECT type,name,tbl_name,sql FROM sqlite_schema WHERE name NOT GLOB 'sqlite_*' AND (? OR type<>'index') ORDER BY type,name`, indexes)
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()
	var catalog [][4]string
	for rows.Next() {
		var object [4]string
		require.NoError(t, rows.Scan(&object[0], &object[1], &object[2], &object[3]))
		catalog = append(catalog, object)
	}
	require.NoError(t, rows.Err())
	return catalog
}

func TestReleasedStorageSchemasRequireAdapters(t *testing.T) { //nolint:paralleltest // swaps the package-level ReleasedStorageSchemaVersions
	require.NoError(t, store.ValidateReleasedStorageSchemas())
	original := store.ReleasedStorageSchemaVersions
	t.Cleanup(func() { store.ReleasedStorageSchemaVersions = original })

	store.ReleasedStorageSchemaVersions = append(append([]int(nil), original...), 27)
	require.ErrorContains(t, store.ValidateReleasedStorageSchemas(), "released storage schema version 27 adapter is missing")

	store.ReleasedStorageSchemaVersions = slices.DeleteFunc(slices.Clone(original), func(version int) bool { return version == 28 })
	require.ErrorContains(t, store.ValidateReleasedStorageSchemas(), "storage schema version 28 has an adapter but no release")
}

func TestOpenRejectsChangedReleasedV0150Layout(t *testing.T) {
	t.Parallel()
	for _, driver := range storetest.V090UpgradeDrivers() {
		t.Run(driver.Name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "docbank.db")
			db, _ := newReleasedFixtureStore(t, path, driver.Driver, schemaV0150SQL, 28)
			_, err := db.ExecContext(t.Context(), `ALTER TABLE storage_operations ADD COLUMN unexpected TEXT`)
			require.NoError(t, err)
			require.NoError(t, db.Close())
			before, err := os.ReadFile(path)
			require.NoError(t, err)
			s, err := store.Open(t.Context(), path, driver.Driver)
			if s != nil {
				require.NoError(t, s.Close())
			}
			require.ErrorContains(t, err, "not a released v0.15.0 database: unexpected storage_operations columns")
			after, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, before, after, "a refused upgrade leaves the vault unchanged")
		})
	}
}

func TestImportMetadataProcessingIncarnationAcceptsOnlyIdenticalExistingRow(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	current := processingstore.MetadataProcessingIncarnation{Type: processingstore.MetadataProcessingIncarnationType}
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT incarnation_id,created_at FROM processing_incarnations`).
		Scan(&current.ID, &current.CreatedAt))
	tx, err := s.DB.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	defer func() { require.NoError(t, tx.Rollback()) }()

	require.NoError(t, processingstore.ImportMetadataProcessingIncarnation(t.Context(), tx, current, false))
	changed := current
	changed.CreatedAt = "2026-01-01T00:00:00.000000000Z"
	require.ErrorContains(t, processingstore.ImportMetadataProcessingIncarnation(t.Context(), tx, changed, false),
		"processing incarnation "+current.ID+" already exists with created_at")
	older := processingstore.MetadataProcessingIncarnation{Type: processingstore.MetadataProcessingIncarnationType,
		ID: "60000000-0000-4000-8000-000000000001", CreatedAt: "2026-01-01T00:00:00.000000000Z"}
	require.NoError(t, processingstore.ImportMetadataProcessingIncarnation(t.Context(), tx, older, false))

	var count int
	require.NoError(t, tx.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM processing_incarnations`).Scan(&count))
	assert.Equal(t, 2, count)
}

func TestUpgradeReleasedV0150KeepsExportState(t *testing.T) {
	t.Parallel()
	for _, driver := range storetest.V090UpgradeDrivers() {
		t.Run(driver.Name, func(t *testing.T) {
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), "docbank.db")
			db, legacy := newReleasedFixtureStore(t, path, driver.Driver, schemaV0150SQL, 28)
			node, err := legacy.CreateFile(ctx, legacy.RootID(), "exported.txt", storetest.FakeHash("f6"), 12, "text/plain")
			require.NoError(t, err)
			source, err := legacy.CreateExportSource(ctx, "master", bundle.SourceRequest{
				OperationID: uuid.New().String(), Kind: "explicit",
				Members: []bundle.Member{{NodeID: node.ID, VersionID: node.CurrentVersionID, SHA256: node.BlobHash, Size: node.Size}},
			}, nil)
			require.NoError(t, err)
			plan, err := legacy.CreateExportPlan(ctx, "master", bundle.PlanRequest{
				OperationID: uuid.New().String(), SourceID: source.ID, MemberHash: source.MemberHash,
				Roles: []bundle.RolePolicy{{Role: "original"}},
			})
			require.NoError(t, err)
			job := bundle.JobRequest{PlanID: plan.ID, Fingerprint: plan.Fingerprint}
			job.OperationID = uuid.New().String()
			completed, err := legacy.QueueExportJob(ctx, "master", job)
			require.NoError(t, err)
			_, err = db.ExecContext(t.Context(), `UPDATE export_jobs SET state='completed',archive_name=? WHERE id=?`,
				completed.ID+".zip", completed.ID)
			require.NoError(t, err)
			job.OperationID = uuid.New().String()
			interrupted, err := legacy.QueueExportJob(ctx, "master", job)
			require.NoError(t, err)
			_, err = legacy.ClaimExportJob(ctx)
			require.NoError(t, err)
			snapshot, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
			require.NoError(t, err)
			var released strings.Builder
			for _, table := range store.ReleasedExportTables {
				dumpReleasedTable(t, snapshot, table, &released)
			}
			require.NoError(t, snapshot.Rollback())
			require.NoError(t, db.Close())

			s, err := store.Open(t.Context(), path, driver.Driver)
			require.NoError(t, err)
			defer func() { require.NoError(t, s.Close()) }()

			var upgraded strings.Builder
			for _, table := range store.ReleasedExportTables {
				dumpReleasedTable(t, s.DB, table, &upgraded)
			}
			assert.Equal(t, released.String(), upgraded.String())
			retained, err := s.ExportArchiveRetained(ctx, completed.ID)
			require.NoError(t, err)
			assert.True(t, retained, "exporter startup keeps the completed archive")
			_, err = s.ExportSource(ctx, "master", source.ID)
			require.NoError(t, err)
			_, err = s.ExportPlan(ctx, "master", plan.ID)
			require.NoError(t, err)
			_, err = s.ExportJob(ctx, "master", interrupted.ID)
			require.NoError(t, err)
			require.NoError(t, s.RequeueExportJobs(ctx))
			resumed, err := s.ClaimExportJob(ctx)
			require.NoError(t, err)
			assert.Equal(t, interrupted.ID, resumed.Job.ID)
			assert.Equal(t, "master", resumed.Owner)
		})
	}
}

func TestUpgradeReleasedV0150KeepsAdmittedMediaQueued(t *testing.T) {
	t.Parallel()
	for _, driver := range storetest.V090UpgradeDrivers() {
		t.Run(driver.Name, func(t *testing.T) {
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), "docbank.db")
			db, legacy := newReleasedFixtureStore(t, path, driver.Driver, schemaV0150SQL, 28)
			request := storetest.SuppliedMediaPublicationFixture(t, legacy)
			consent := storetest.TestProviderAuthorizationRequest()
			consent.Principal = request.Operation.Principal
			_, err := legacy.GrantConsent(ctx, storetest.GrantRequestForAuthorization(consent, nil))
			require.NoError(t, err)
			authorization, err := legacy.AuthorizeProviderOperation(ctx, consent)
			require.NoError(t, err)
			consent.PriorAuthorization = &authorization
			request.ProcessingProfile, request.ProcessingPrincipal = "speech", consent.Principal
			request.ProcessingScope, request.ProcessingProfileFingerprint = consent.Scope, consent.ProfileFingerprint
			request.ProcessingAuthorization = consent
			admitted, err := legacy.RetainSuppliedMedia(ctx, request)
			require.NoError(t, err)
			require.Equal(t, "queued", admitted.OperationState)
			require.Empty(t, admitted.JobID, "admission committed before a rendition job was bound")
			require.NoError(t, db.Close())

			s, err := store.Open(t.Context(), path, driver.Driver)
			require.NoError(t, err)
			defer func() { require.NoError(t, s.Close()) }()

			continuations, err := s.MediaProcessingContinuations(ctx, consent.Principal, "", 10)
			require.NoError(t, err)
			require.Len(t, continuations, 1, "startup finishes the admission after the upgrade")
			assert.Equal(t, admitted.OperationID, continuations[0].OperationID)
		})
	}
}

func TestUpgradeReleasedV0150KeepsFailedEmbeddingJobs(t *testing.T) {
	t.Parallel()
	for _, driver := range storetest.V090UpgradeDrivers() {
		t.Run(driver.Name, func(t *testing.T) {
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), "docbank.db")
			db, legacy := newReleasedFixtureStore(t, path, driver.Driver, schemaV0150SQL, 28)
			versions := storetest.SeedRenditionCatalogVersions(t, legacy)
			profile := storetest.EmbeddingCatalogProfile(t)
			require.NoError(t, legacy.WithStorageTx(ctx, func(tx *sql.Tx) error {
				return processingstore.EnsureProcessingProfileTx(ctx, tx, profile, legacy.PostgresSchema != "")
			}))
			request := storetest.EmbeddingJobTestRequest(t, legacy, versions[0], profile, "upgrade-failed")
			job, err := legacy.EnqueueEmbeddingJob(ctx, request)
			require.NoError(t, err)
			at := time.Now().UTC()
			fingerprints := []string{request.Descriptor.Fingerprint}
			claim, work, found, err := legacy.ClaimEmbeddingWork(ctx, job.ID, "worker:released", at, time.Minute, fingerprints)
			require.NoError(t, err)
			require.True(t, found)
			require.NoError(t, legacy.FailEmbeddingWork(ctx, claim, work, processingstore.EmbeddingFailureInputRejected,
				processingstore.EmbeddingAttemptReceipt{AttemptID: claim.AttemptID}, at.Add(time.Second)))
			reconcile := func(s *store.Store) processingstore.EmbeddingReconcileResult {
				result, err := s.ReconcileEmbeddingJobs(ctx, processingstore.EmbeddingReconcileRequest{Mutate: storetest.EmbeddingTestMutation,
					At: time.Now().UTC(), Limit: 100, DescriptorFingerprints: fingerprints})
				require.NoError(t, err)
				return result
			}
			reconcile(legacy)
			var legacyMetadata bytes.Buffer
			tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
			require.NoError(t, err)
			err = processingstore.ExportEmbeddingGenerations(ctx, tx, auditstore.NewMetadataJSONWriter(&legacyMetadata))
			require.NoError(t, errors.Join(err, tx.Rollback()),
				"released SQLite metadata without admission_origin remains exportable")
			assert.NotContains(t, legacyMetadata.String(), `"admission_origin"`,
				"old layouts omit the field so current import defaults its origin")
			var released strings.Builder
			dumpReleasedTable(t, db, "embedding_jobs", &released)
			require.NoError(t, db.Close())

			s, err := store.Open(t.Context(), path, driver.Driver)
			require.NoError(t, err)
			defer func() { require.NoError(t, s.Close()) }()

			var upgraded strings.Builder
			dumpReleasedTable(t, s.DB, "embedding_jobs", &upgraded)
			assert.Equal(t, released.String(), upgraded.String())
			assert.Zero(t, reconcile(s).Enqueued, "reconciliation does not reopen released jobs")
			_, _, ok, err := s.ClaimEmbeddingWork(ctx, claim.AttemptID, "worker:upgraded",
				time.Now().UTC().Add(time.Second), time.Minute, fingerprints)
			require.NoError(t, err)
			assert.False(t, ok, "a permanently failed job stays failed")
		})
	}
}

func TestUpgradeReleasedV0150KeepsPackagePreflight(t *testing.T) {
	t.Parallel()
	for _, driver := range storetest.V090UpgradeDrivers() {
		t.Run(driver.Name, func(t *testing.T) {
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), "docbank.db")
			db, legacy := newReleasedFixtureStore(t, path, driver.Driver, schemaV0150SQL, 28)
			pkg, run, _ := storetest.PrepareReceivedPackage(t, legacy, "leased")
			request := storetest.PackageImportJobRequest(t, legacy, pkg)
			released, err := legacy.PackagePreflight(ctx, request.Owner, request.PreflightID)
			require.NoError(t, err)
			require.NoError(t, db.Close())

			s, err := store.Open(t.Context(), path, driver.Driver)
			require.NoError(t, err)
			defer func() { require.NoError(t, s.Close()) }()

			upgraded, err := s.PackagePreflight(ctx, request.Owner, request.PreflightID)
			require.NoError(t, err)
			assert.Equal(t, released, upgraded)
			job, err := s.AdmitPackageImport(ctx, run, pkg, request)
			require.NoError(t, err, "the preview admits its import without being rerun")
			assert.Equal(t, request.PreflightID, job.PreflightID)
		})
	}
}

func TestUpgradeReleasedV0150KeepsMailboxUpload(t *testing.T) {
	t.Parallel()
	for _, driver := range storetest.V090UpgradeDrivers() {
		t.Run(driver.Name, func(t *testing.T) {
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), "docbank.db")
			db, legacy := newReleasedFixtureStore(t, path, driver.Driver, schemaV0150SQL, 28)
			first, last := productionstore.MailboxChunk{Index: 0, SHA256: storetest.FakeHash("ab0"), Size: productionstore.MailboxChunkBytes},
				productionstore.MailboxChunk{Index: 1, SHA256: storetest.FakeHash("ab1"), Size: 1}
			require.NoError(t, legacy.WithStorageTx(ctx, func(tx *sql.Tx) error {
				if err := legacy.EnsureBlobTx(t.Context(), tx, first.SHA256, first.Size); err != nil {
					return err
				}
				return legacy.EnsureBlobTx(t.Context(), tx, last.SHA256, last.Size)
			}))
			upload := productionstore.MailboxContainerRequest{ID: "upload", Owner: "one", SHA256: storetest.FakeHash("abc"),
				Size: productionstore.MailboxChunkBytes + 1, Format: "mbox"}
			_, err := legacy.BeginMailboxContainer(ctx, upload)
			require.NoError(t, err)
			require.NoError(t, legacy.PutMailboxChunk(ctx, upload.Owner, upload.ID, first))
			released, err := legacy.MailboxContainer(ctx, upload.Owner, upload.ID)
			require.NoError(t, err)
			require.NoError(t, db.Close())

			s, err := store.Open(t.Context(), path, driver.Driver)
			require.NoError(t, err)
			defer func() { require.NoError(t, s.Close()) }()

			upgraded, err := s.MailboxContainer(ctx, upload.Owner, upload.ID)
			require.NoError(t, err)
			assert.Equal(t, released, upgraded)
			require.NoError(t, s.PutMailboxChunk(ctx, upload.Owner, upload.ID, first), "accepted chunks stay accepted")
			require.NoError(t, s.PutMailboxChunk(ctx, upload.Owner, upload.ID, last), "the upload resumes")
		})
	}
}

func createReleasedFixtureFile(t *testing.T, legacy *store.Store, name, hash string, size int64, mime string) corestore.Node {
	t.Helper()
	var node corestore.Node
	require.NoError(t, legacy.WithStorageTx(t.Context(), func(tx *sql.Tx) error {
		var err error
		node, _, err = legacy.CreateFileTx(t.Context(), tx, legacy.RootID(), name, hash, size, mime)
		return err
	}))
	return node
}

func normalizeReleasedUpgradeSnapshot(t *testing.T, data []byte) []map[string]any {
	t.Helper()
	var records []map[string]any
	for line := range bytes.SplitSeq(bytes.TrimSpace(data), []byte{'\n'}) {
		var record map[string]any
		require.NoError(t, json.Unmarshal(line, &record))
		if record["type"] == "photo_file" {
			defaults := map[string]any{"revision": float64(1), "rating": float64(0), "flag": "", "label": "", "caption": "", "creator": "", "copyright": "", "rotation": float64(0), "confirmed_fields": float64(0), "flag_owner": ""}
			for key, value := range defaults {
				if _, ok := record[key]; !ok {
					record[key] = value
				}
			}
		}
		records = append(records, record)
	}
	return records
}

// A released photo with a sidecar is queued for XMP sync without a new mutation.
func TestUpgradeReleasedSchemasQueueSidecarPhotos(t *testing.T) {
	t.Parallel()
	for _, version := range []int{29, 41} {
		for _, driver := range storetest.V090UpgradeDrivers() {
			t.Run(fmt.Sprintf("v%d/%s", version, driver.Name), func(t *testing.T) {
				ctx := t.Context()
				path := filepath.Join(t.TempDir(), "docbank.db")
				db, legacy := newReleasedFixtureStore(t, path, driver.Driver, releasedSchemaFixtures[version], version)
				raw := createReleasedFixtureFile(t, legacy, "capture.ARW", storetest.FakeHash("a1"), 4, "application/octet-stream")
				jpeg := createReleasedFixtureFile(t, legacy, "capture.JPG", storetest.FakeHash("b2"), 4, "image/jpeg")
				sidecar := createReleasedFixtureFile(t, legacy, "capture.xmp", storetest.FakeHash("c3"), 4, "application/rdf+xml")
				seedReleasedPhotoAsset(t, db, jpeg.ID)
				const assetID = "40000000-0000-4000-8000-000000000001"
				rawID, sidecarID := uuid.New().String(), uuid.New().String()
				_, err := db.ExecContext(t.Context(), `INSERT INTO photo_files(file_id,asset_id,node_id,role,sidecar_of_file_id,created_at)
				VALUES(?,?,?,'raw',NULL,?), (?,?,?,'sidecar',?,?)`, rawID, assetID, raw.ID, raw.CreatedAt, sidecarID, assetID, sidecar.ID, rawID, sidecar.CreatedAt)
				require.NoError(t, err)
				_, err = db.ExecContext(t.Context(), `UPDATE photo_assets SET revision=2,display_file_id=? WHERE asset_id=?`, rawID, assetID)
				require.NoError(t, err)
				seedReleasedXMPOrientation(t, db, raw)
				require.NoError(t, db.Close())
				s, err := store.Open(t.Context(), path, driver.Driver)
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, s.Close()) })
				targets, err := s.PhotoXMPTargetsAfter(ctx, "", 10)
				require.NoError(t, err)
				require.Contains(t, targets, photostore.PhotoSidecarTarget{FileID: rawID, NodeID: raw.ID, AssetID: assetID}, "released photos must be queued without a new mutation")
			})
		}
	}
}

// seedReleasedXMPOrientation writes evidence without today's technical projection,
// whose columns differ from the released layout.
func seedReleasedXMPOrientation(t *testing.T, db *sql.DB, raw corestore.Node) {
	t.Helper()
	canonical := storetest.PhotoCanonical(t, storetest.PhotoMetadataField("image.exif.orientation", "image.exif", "Orientation", storetest.PhotoInteger(1)))
	metadata, checksum, err := document.DecodeSourceMetadataV1(canonical)
	require.NoError(t, err)
	generationID := peoplestore.SourceMetadataGenerationID(raw.BlobHash, metadata.ContractVersion, storetest.FakeHash("ee"), checksum)
	_, err = db.ExecContext(t.Context(), `INSERT INTO source_metadata_generations(generation_id,source_sha256,contract_version,extractor_fingerprint,canonical_json,checksum,created_at) VALUES(?,?,?,?,?,?,?)`, generationID, raw.BlobHash, metadata.ContractVersion, storetest.FakeHash("ee"), canonical, checksum, raw.CreatedAt)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `INSERT INTO source_metadata_heads(source_sha256,generation_id,published_at) VALUES(?,?,?)`, raw.BlobHash, generationID, raw.CreatedAt)
	require.NoError(t, err)
}

func seedReleasedPhotoAsset(t *testing.T, db *sql.DB, nodeID int64) {
	t.Helper()
	const assetID, fileID, receiptID = "40000000-0000-4000-8000-000000000001",
		"40000000-0000-4000-8000-000000000002", "40000000-0000-4000-8000-000000000003"
	const at = "2026-10-05T12:00:00.000000000Z"
	tx, err := db.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	_, err = tx.ExecContext(t.Context(), `PRAGMA defer_foreign_keys=ON`)
	require.NoError(t, err)
	for _, statement := range []struct {
		query string
		args  []any
	}{
		{`INSERT INTO photo_assets(asset_id,kind,revision,display_file_id,created_at,updated_at) VALUES(?,'photo',1,?,?,?)`,
			[]any{assetID, fileID, at, at}},
		{`INSERT INTO photo_files(file_id,asset_id,node_id,role,created_at) VALUES(?,?,?,'image',?)`,
			[]any{fileID, assetID, nodeID, at}},
		{`INSERT INTO photo_change_receipts(receipt_id,operation,asset_id,before_revision,after_revision,before_json,after_json,created_at)
			VALUES(?,'create',?,0,1,'{}','{}',?)`, []any{receiptID, assetID, at}},
	} {
		_, err := tx.ExecContext(t.Context(), statement.query, statement.args...)
		require.NoError(t, err)
	}
	require.NoError(t, tx.Commit())
}

func TestJSONLOmittedPhotoMarkSurvivesFaceRetraction(t *testing.T) {
	t.Parallel()
	for _, driver := range storetest.V090UpgradeDrivers() {
		t.Run(driver.Name, func(t *testing.T) {
			source := storetest.NewTestStoreWithDriver(t, driver.Driver)
			ctx := t.Context()
			person, err := source.CreatePerson(ctx, "Ada", "operator")
			require.NoError(t, err)
			node, face := storetest.FaceForDecisionTest(t, source, person.PersonID)
			_, err = source.MarkPersonInPhoto(ctx, node.CurrentVersionID, person.PersonID, "")
			require.NoError(t, err)

			var backup bytes.Buffer
			require.NoError(t, source.ExportMetadata(ctx, &backup))
			lines := bytes.Split(backup.Bytes(), []byte{'\n'})
			omitted := 0
			for i, line := range lines {
				if len(line) == 0 {
					continue
				}
				var record map[string]any
				require.NoError(t, json.Unmarshal(line, &record))
				kind, ok := record["type"].(string)
				require.True(t, ok)
				if kind != peoplestore.MetadataPersonAssertionType {
					continue
				}
				photoMark, ok := record["photo_mark"].(bool)
				require.True(t, ok)
				require.True(t, photoMark)
				delete(record, "photo_mark")
				lines[i], err = json.Marshal(record)
				require.NoError(t, err)
				omitted++
			}
			require.Equal(t, 1, omitted)

			restored := storetest.NewTestStoreWithDriver(t, driver.Driver)
			require.NoError(t, restored.ImportMetadata(ctx, bytes.NewReader(bytes.Join(lines, []byte{'\n'}))))
			storetest.DecideFaceForTest(t, restored, node, face.FaceID, "", "retract")
			assertions, err := restored.DocumentPersonAssertions(ctx, node.CurrentVersionID)
			require.NoError(t, err)
			require.Len(t, assertions, 1)
			require.True(t, assertions[0].PhotoMark)
			require.Equal(t, photostore.PersonAssertionActionAssert, assertions[0].Action)
			require.NoError(t, restored.ValidateMetadata(ctx))
		})
	}
}

// seedReleasedMtime records an operational ingest observation of the node's current bytes.
func seedReleasedMtime(t *testing.T, db *sql.DB, nodeID int64, mtime string) {
	t.Helper()
	const at = "2026-10-05T12:00:00.000000000Z"
	var versionID, ingestID string
	require.NoError(t, db.QueryRowContext(t.Context(), "SELECT current_version_id FROM nodes WHERE id=?", nodeID).Scan(&versionID))
	ingestID = "40000000-0000-4000-8000-000000000010"
	fact := corestore.MetadataProvenance{Type: vaultrecord.MetadataProvenanceType, NodeID: nodeID, IngestID: ingestID, OriginalPath: "/shots/released.jpg", OriginalMTime: &mtime}
	identity, err := corestore.ProvenanceIdentity(fact)
	require.NoError(t, err)
	for _, statement := range []struct {
		query string
		args  []any
	}{
		{"INSERT INTO ingests(id,started_at,source_kind,source_desc) VALUES(?,?,?,?)", []any{ingestID, at, "cli", "released"}},
		{"INSERT INTO provenance(identity,node_id,ingest_id,original_path,original_mtime) VALUES(?,?,?,?,?)", []any{identity, nodeID, ingestID, "/shots/released.jpg", mtime}},
		{"INSERT INTO provenance_version_bindings(provenance_identity,content_version_id,observed_at,basis_ref) VALUES(?,?,?,?)", []any{identity, versionID, at, vaultrecord.ProvenanceVersionBindingBasis}},
	} {
		_, err := db.ExecContext(t.Context(), statement.query, statement.args...)
		require.NoError(t, err)
	}
}

func TestUpgradePhotoPreviewDisplay(t *testing.T) {
	t.Parallel()
	for _, driver := range storetest.V090UpgradeDrivers() {
		t.Run(driver.Name, func(t *testing.T) {
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), "docbank.db")
			db, legacy := newReleasedFixtureStore(t, path, driver.Driver, schemaV0220SQL, 52)
			raw := createReleasedFixtureFile(t, legacy, "capture.CR3", storetest.FakeHash("a1"), 4, "image/x-canon-cr3")
			jpeg := createReleasedFixtureFile(t, legacy, "capture.jpg", storetest.FakeHash("b2"), 4, "image/jpeg")
			seedReleasedPhotoAsset(t, db, jpeg.ID)
			rawID := uuid.New().String()
			_, err := db.ExecContext(ctx, `INSERT INTO photo_files(file_id,asset_id,node_id,role,created_at) SELECT ?,asset_id,?,'raw',? FROM photo_files WHERE node_id=?`, rawID, raw.ID, raw.CreatedAt, jpeg.ID)
			require.NoError(t, err)
			_, err = db.ExecContext(ctx, `UPDATE photo_assets SET display_file_id=?`, rawID)
			require.NoError(t, err)
			require.NoError(t, db.Close())
			s, err := store.Open(ctx, path, driver.Driver)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, s.Close()) })
			asset := storetest.MustAssetOf(t, s, raw.ID)
			require.Equal(t, jpeg.ID, storetest.FileByID(asset.Files, *asset.DisplayFileID).NodeID)
		})
	}
}

func TestUpgradeNightlyV54KeepsVectorIndex(t *testing.T) {
	t.Parallel()
	for _, driver := range storetest.V090UpgradeDrivers() {
		t.Run(driver.Name, func(t *testing.T) {
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), "docbank.db")
			db, legacy := newReleasedFixtureStore(t, path, driver.Driver, schemaNightlyV54SQL, 54)
			docs := storetest.NewVectorIndexDocuments(t, func(*testing.T) *store.Store { return legacy }, 1)
			vectors := docs.Vectors([2]float32{1, 0})
			published := storetest.PublishVectorIndexForTest(t, legacy, docs.Space, time.Now().UTC(), storetest.VectorIndexPublish{Vectors: vectors})
			require.NoError(t, db.Close())

			upgraded, err := store.Open(ctx, path, driver.Driver)
			require.NoError(t, err)
			defer func() { require.NoError(t, upgraded.Close()) }()
			backup, err := driver.Driver.Open(path+".schema-v54.bak", docsqlite.OpenOptions{Access: docsqlite.ReadWriteExisting, TransactionMode: docsqlite.Deferred})
			require.NoError(t, err)
			defer func() { require.NoError(t, backup.Close()) }()
			var version int
			require.NoError(t, backup.QueryRowContext(ctx, `SELECT schema_version FROM vault_metadata`).Scan(&version))
			require.Equal(t, 54, version)
			var indexedRows int
			require.NoError(t, backup.QueryRowContext(ctx, `SELECT COUNT(*) FROM vector_store_chunks`).Scan(&indexedRows))
			require.Equal(t, 1, indexedRows)

			view, err := upgraded.OpenVectorIndexView(ctx, published)
			require.NoError(t, err)
			neighbors, err := view.Search(ctx, storetest.VectorIndexQuery(1, 0), 1)
			require.NoError(t, err)
			assert.Equal(t, docs.Rows, storetest.NeighborRows(neighbors))
		})
	}
}

func TestUpgradeV52PreservesAuditAndQueuedImport(t *testing.T) {
	t.Parallel()
	for _, driver := range storetest.V090UpgradeDrivers() {
		t.Run(driver.Name, func(t *testing.T) {
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), "docbank.db")
			db, legacy := newReleasedFixtureStore(t, path, driver.Driver, schemaV0220SQL, 52)
			folder := storetest.MustDir(t, legacy, legacy.RootID(), "Projects")
			// Current audit enrollment validates sidecar dates, added after v52.
			storetest.MustExec(t, db, `CREATE TEMP TABLE photo_sidecar_dates(blob_sha256 TEXT, capture_time TEXT)`)
			storetest.SeedInitialAuditAuthority(t, legacy, folder.ID)
			_, err := legacy.CreateLocalOperation(ctx, processingstore.StorageOperationKindPhotoImport, "{}")
			require.NoError(t, err)
			snapshot := func(q corestore.MetadataQuerier) string {
				var rows strings.Builder
				for _, table := range []string{"audit_records", "audit_authority", "audit_scopes", "audit_baselines", "audit_memberships", "storage_operations"} {
					dumpReleasedTable(t, q, table, &rows)
				}
				return rows.String()
			}
			before := snapshot(db)
			require.NoError(t, db.Close())
			s, err := store.Open(ctx, path, driver.Driver)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, s.Close()) })
			assert.Equal(t, before, snapshot(s.DB))
			require.NoError(t, s.ValidateMetadata(ctx))
		})
	}
}

func TestUpgradeDatabaseCopyRetriesFailedStatement(t *testing.T) {
	t.Parallel()
	for _, version := range []int{52, 54} {
		for _, driver := range storetest.V090UpgradeDrivers() {
			t.Run(fmt.Sprintf("v%d/%s", version, driver.Name), func(t *testing.T) {
				ctx := t.Context()
				dir := t.TempDir()
				path := filepath.Join(dir, "docbank.db")
				db, _ := newReleasedFixtureStore(t, path, driver.Driver, releasedSchemaFixtures[version], version)
				kind, err := store.ClassifyDatabaseSchema(ctx, driver.Driver, db, "")
				require.NoError(t, err)
				require.NoError(t, db.Close())
				source := *kind.Source
				source.InPlace = []string{"DROP TRIGGER photo_timeline_refresh", "DROP TABLE missing_table"}
				require.ErrorContains(t, store.CutoverReleasedDatabase(ctx, path, driver.Driver, source), "missing_table")
				require.NoFileExists(t, path+source.BackupSuffix)
				require.NoFileExists(t, store.UpgradeStagePath(path, source.Version))

				db, err = driver.Driver.Open(path, docsqlite.OpenOptions{Access: docsqlite.ReadWriteExisting, TransactionMode: docsqlite.Deferred})
				require.NoError(t, err)
				var trigger string
				require.NoError(t, db.QueryRowContext(ctx, "SELECT name FROM sqlite_master WHERE name='photo_timeline_refresh'").Scan(&trigger))
				require.NoError(t, db.Close())

				require.NoError(t, os.WriteFile(store.UpgradeStagePath(path, source.Version), []byte("partial copy"), 0o600))
				upgraded, err := store.Open(ctx, path, driver.Driver)
				require.NoError(t, err)
				require.NoError(t, upgraded.Close())
				files, err := filepath.Glob(filepath.Join(dir, "*docbank.db*"))
				require.NoError(t, err)
				require.ElementsMatch(t, []string{path, path + source.BackupSuffix}, files)
			})
		}
	}
}
