package store

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/document"
	docsqlite "go.kenn.io/docbank/sqlite"
)

func TestSplitSchemaSQLMatchesFullSchemaCatalog(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	fullPath := filepath.Join(t.TempDir(), "full.db")
	splitPath := filepath.Join(t.TempDir(), "split.db")

	fullDB, err := DefaultSQLiteDriver().Open(fullPath, docsqlite.OpenOptions{
		Access: docsqlite.Create, TransactionMode: docsqlite.Immediate,
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, fullDB.Close()) })
	tx, err := fullDB.BeginTx(ctx, nil)
	require.NoError(t, err)
	require.NoError(t, applySchema(ctx, tx))
	require.NoError(t, tx.Commit())

	splitDB, err := DefaultSQLiteDriver().Open(splitPath, docsqlite.OpenOptions{
		Access: docsqlite.Create, TransactionMode: docsqlite.Immediate,
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, splitDB.Close()) })
	tx, err = splitDB.BeginTx(ctx, nil)
	require.NoError(t, err)
	require.NoError(t, applyCriticalSchema(ctx, tx))
	for _, idx := range currentParsedSchema().nonUniqueIndexes {
		_, err := tx.ExecContext(ctx, idx.sql)
		require.NoError(t, err, "creating deferred index %s", idx.name)
	}
	require.NoError(t, tx.Commit())

	queryMaster := func(path string) []string {
		db, err := DefaultSQLiteDriver().Open(path, docsqlite.OpenOptions{
			Access: docsqlite.ReadWriteExisting, TransactionMode: docsqlite.Deferred,
		})
		require.NoError(t, err)
		defer func() { require.NoError(t, db.Close()) }()
		rows, err := db.QueryContext(ctx, `SELECT type, name, tbl_name FROM sqlite_master WHERE sql IS NOT NULL ORDER BY type, name`)
		require.NoError(t, err)
		defer func() { require.NoError(t, rows.Close()) }()
		var entries []string
		for rows.Next() {
			var typ, name, tbl string
			require.NoError(t, rows.Scan(&typ, &name, &tbl))
			entries = append(entries, typ+":"+name+":"+tbl)
		}
		require.NoError(t, rows.Err())
		return entries
	}
	assert.Equal(t, queryMaster(fullPath), queryMaster(splitPath))
}

func TestNoIndexedByHintTargetsDeferrableIndex(t *testing.T) {
	t.Parallel()
	indexedByPattern := regexp.MustCompile(`INDEXED BY\s+([A-Za-z0-9_]+)`)
	photoHintPattern := regexp.MustCompile(`photoIndexHint\("([A-Za-z0-9_]+)"`)

	entries, err := os.ReadDir(".")
	require.NoError(t, err)
	hinted := map[string]bool{}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || strings.HasSuffix(name, "_test.go") {
			continue
		}
		if !strings.HasSuffix(name, ".go") && name != "schema.sql" {
			continue
		}
		data, err := os.ReadFile(name)
		require.NoError(t, err)
		for _, match := range indexedByPattern.FindAllSubmatch(data, -1) {
			hinted[string(match[1])] = true
		}
		for _, match := range photoHintPattern.FindAllSubmatch(data, -1) {
			hinted[string(match[1])] = true
		}
	}
	require.NotEmpty(t, hinted)

	deferred := map[string]bool{}
	for _, idx := range currentParsedSchema().nonUniqueIndexes {
		deferred[idx.name] = true
	}
	for indexName := range hinted {
		assert.False(t, deferred[indexName], "INDEXED BY index %q must not be deferred", indexName)
	}
	assert.False(t, deferred["node_tags_tag_node"], "replacement for synchronously dropped node_tags_tag must not be deferred")

	// Simulate a v0.17.0/v0.18.0 v48 vault missing nodes_live_oversized_file_names:
	// deferred open must rebuild the hinted index synchronously so ListDocuments works.
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "docbank.db")
	s, err := Open(ctx, dbPath)
	require.NoError(t, err)
	_, err = s.CreateFile(ctx, s.RootID(), "doc.txt", fakeHash("e1"), 4, "text/plain")
	require.NoError(t, err)
	_, err = s.db.ExecContext(ctx, `DROP INDEX nodes_live_oversized_file_names`)
	require.NoError(t, err)
	require.NoError(t, s.Close())

	reopened, err := OpenWithOptions(ctx, dbPath, OpenOptions{DeferBackgroundMaintenance: true})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	page, err := reopened.ListDocuments(ctx, DocumentCatalogQuery{
		PathPrefix: "/", PageSize: 10,
	}, nil, DocumentCatalogTraversalNext)
	require.NoError(t, err)
	assert.Len(t, page.Items, 1)
}

func TestOpenWithDeferredMaintenanceDefersNonUniqueIndexesAndKeepsUniqueIndexes(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "docbank.db")

	s, err := Open(ctx, dbPath)
	require.NoError(t, err)
	_, err = s.CreateFile(ctx, s.RootID(), "alpha.txt", fakeHash("a1"), 5, "text/plain")
	require.NoError(t, err)
	// Drop one deferrable non-unique index and one unique index to verify that
	// deferred open skips the non-unique index while still enforcing unique indexes.
	_, err = s.db.ExecContext(ctx, `DROP INDEX nodes_parent`)
	require.NoError(t, err)
	_, err = s.db.ExecContext(ctx, `DROP INDEX one_root`)
	require.NoError(t, err)
	require.NoError(t, s.Close())

	reopened, err := OpenWithOptions(ctx, dbPath, OpenOptions{DeferBackgroundMaintenance: true})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })

	var hasOneRoot bool
	require.NoError(t, reopened.db.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='index' AND name='one_root')`,
	).Scan(&hasOneRoot))
	assert.True(t, hasOneRoot, "unique indexes must be restored synchronously on open")

	missing, err := reopened.MissingNonUniqueIndexes(ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{"nodes_parent"}, missing)

	var mutateCalls atomic.Int32
	created, err := reopened.EnsureNonUniqueIndexes(ctx, func(_ context.Context, fn func() error) error {
		mutateCalls.Add(1)
		return fn()
	})
	require.NoError(t, err)
	assert.Equal(t, 1, created)
	assert.Equal(t, int32(1), mutateCalls.Load())

	missing, err = reopened.MissingNonUniqueIndexes(ctx)
	require.NoError(t, err)
	assert.Empty(t, missing)

	// Second call must be a read-only no-op without invoking mutate.
	created, err = reopened.EnsureNonUniqueIndexes(ctx, func(_ context.Context, fn func() error) error {
		mutateCalls.Add(1)
		return fn()
	})
	require.NoError(t, err)
	assert.Zero(t, created)
	assert.Equal(t, int32(1), mutateCalls.Load())
}

func TestOpenWithDeferredMaintenanceDefersPhotoProjectionAndRefreshesInBatches(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "docbank.db")

	s, err := Open(ctx, dbPath)
	require.NoError(t, err)
	stale, err := s.CreateFile(ctx, s.RootID(), "stale.jpg", fakeHash("b2"), 1, "image/jpeg")
	require.NoError(t, err)
	_, err = s.PublishSourceMetadata(ctx, stale.BlobHash, fakeHash("e2"), photoCanonical(t,
		photoMetadataField("created", "image.exif", "DateTimeOriginal",
			photoTimestamp("2024-06-02T00:30:00+02:00", "2024-06-02T00:30:00+02:00",
				document.SourceMetadataPrecisionSecond, document.SourceMetadataTimezoneOffset, "+02:00")),
		photoMetadataField("image.exif.camera_model", "image.exif", "Model", photoString("Current")),
	))
	require.NoError(t, err)
	_, err = s.db.ExecContext(ctx, `UPDATE photo_technical_metadata SET camera_model='Stale', camera_model_folded='stale'`)
	require.NoError(t, err)
	_, err = s.db.ExecContext(ctx, `UPDATE photo_technical_metadata_state SET projection_recipe='photo-technical/v0'`)
	require.NoError(t, err)
	require.NoError(t, s.Close())

	reopened, err := OpenWithOptions(ctx, dbPath, OpenOptions{DeferBackgroundMaintenance: true})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })

	needed, err := reopened.PhotoTechnicalMetadataNeedsRefresh(ctx)
	require.NoError(t, err)
	assert.True(t, needed, "deferred open must not re-project synchronously")
	before, err := reopened.ContentVersionPhotoMetadata(ctx, stale.CurrentVersionID)
	require.NoError(t, err)
	assert.Equal(t, "Stale", *before.Fields.CameraModel)

	var mutateCalls atomic.Int32
	require.NoError(t, reopened.RefreshPhotoTechnicalMetadata(ctx, func(_ context.Context, fn func() error) error {
		mutateCalls.Add(1)
		return fn()
	}))
	assert.GreaterOrEqual(t, mutateCalls.Load(), int32(2))

	after, err := reopened.ContentVersionPhotoMetadata(ctx, stale.CurrentVersionID)
	require.NoError(t, err)
	assert.Equal(t, "Current", *after.Fields.CameraModel)
	needed, err = reopened.PhotoTechnicalMetadataNeedsRefresh(ctx)
	require.NoError(t, err)
	assert.False(t, needed)

	// Already current: second refresh must not take the mutation gate.
	callsBefore := mutateCalls.Load()
	require.NoError(t, reopened.RefreshPhotoTechnicalMetadata(ctx, func(_ context.Context, fn func() error) error {
		mutateCalls.Add(1)
		return fn()
	}))
	assert.Equal(t, callsBefore, mutateCalls.Load())
}

func TestOpenWithDeferredMaintenanceDefersLegacyPlainTextMigration(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "docbank.db")

	s, err := Open(ctx, dbPath)
	require.NoError(t, err)
	hash := fakeHash("c1")
	_, err = s.CreateFile(ctx, s.RootID(), "legacy.txt", hash, 11, "text/plain")
	require.NoError(t, err)
	_, err = s.db.ExecContext(ctx, `INSERT INTO extracted_text(
		blob_hash,extractor,extractor_version,status,error,attempts,text,extracted_at
	) VALUES(?, 'plain-text', 1, 'ok', NULL, 1, 'legacy body', ?)`, hash, legacyMigrationTimestamp)
	require.NoError(t, err)
	_, err = s.db.ExecContext(ctx, `DELETE FROM rendition_lexical_heads`)
	require.NoError(t, err)
	require.NoError(t, s.Close())

	reopened, err := OpenWithOptions(ctx, dbPath, OpenOptions{DeferBackgroundMaintenance: true})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })

	pending, err := reopened.LegacyPlainTextPending(ctx)
	require.NoError(t, err)
	assert.True(t, pending, "deferred open must not run MigrateLegacyPlainText synchronously")

	report, err := reopened.MigrateLegacyPlainText(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, report.MigratedBuilds)
	pending, err = reopened.LegacyPlainTextPending(ctx)
	require.NoError(t, err)
	assert.False(t, pending)
}

func TestInspectReleasedSchemaUpgradeDetectsOldSchemaWithoutMutating(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "docbank.db")
	createV090Fixture(t, dbPath, DefaultSQLiteDriver())

	status, err := InspectReleasedSchemaUpgrade(ctx, dbPath)
	require.NoError(t, err)
	assert.True(t, status.Needed)
	assert.False(t, status.Interrupted)
	assert.Equal(t, 1, status.SourceVersion)
	assert.Equal(t, "v0.9.0", status.SourceRelease)

	_, err = os.Stat(dbPath + v090BackupSuffix)
	require.ErrorIs(t, err, os.ErrNotExist, "inspection must not start or complete the cutover")

	require.NoError(t, PrepareReleasedSchemaUpgrade(ctx, dbPath))
	status, err = InspectReleasedSchemaUpgrade(ctx, dbPath)
	require.NoError(t, err)
	assert.False(t, status.Needed)
	_, err = os.Stat(dbPath + v090BackupSuffix)
	require.NoError(t, err)
}

func TestInspectReleasedSchemaUpgradeDetectsInterruptedStage(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "docbank.db")

	// Missing main DB with both backup and stage reports interrupted recovery needed.
	require.NoError(t, os.WriteFile(dbPath+v090BackupSuffix, []byte("backup"), 0o600))
	require.NoError(t, os.WriteFile(upgradeStagePath(dbPath, 1), []byte("stage"), 0o600))
	status, err := InspectReleasedSchemaUpgrade(ctx, dbPath)
	require.NoError(t, err)
	assert.True(t, status.Needed)
	assert.True(t, status.Interrupted)

	// Backup without stage must fail synchronously to refuse resurrecting an old vault.
	require.NoError(t, os.Remove(upgradeStagePath(dbPath, 1)))
	_, err = InspectReleasedSchemaUpgrade(ctx, dbPath)
	require.ErrorContains(t, err, "refusing to resurrect")
}

func TestSeedTextExtractionQueueBatchedSplitsMutationGateAndAvoidsTempBTree(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := newTestStore(t)

	// Confirm SQLite drives paged discovery from content_versions' primary key
	// without scanning nodes or sorting in a temp B-tree.
	rows, err := s.db.QueryContext(ctx, `EXPLAIN QUERY PLAN
		SELECT v.version_id, v.blob_hash, COALESCE(v.mime_type, ''),
		       CASE WHEN e.blob_hash IS NULL OR e.extractor_version < $1 THEN 1 ELSE 0 END
		FROM content_versions v
		CROSS JOIN nodes n ON n.id = v.node_id AND n.current_version_id = v.version_id
		LEFT JOIN extracted_text e
		  ON e.blob_hash=v.blob_hash AND e.extractor=$2
		WHERE v.version_id > $3
		  AND (NOT EXISTS (SELECT 1 FROM text_searchable_versions sv WHERE sv.version_id=v.version_id)
		       OR e.blob_hash IS NULL OR e.extractor_version < $1)
		ORDER BY v.version_id
		LIMIT $4`, int64(1), "plain-text", "", 256)
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()
	var details []string
	for rows.Next() {
		var id, parent, notUsed int
		var detail string
		require.NoError(t, rows.Scan(&id, &parent, &notUsed, &detail))
		details = append(details, detail)
	}
	require.NoError(t, rows.Err())
	assert.False(t, slices.ContainsFunc(details, func(d string) bool {
		return strings.Contains(d, "TEMP B-TREE") || strings.Contains(d, "SCAN n")
	}), "paged seed query plan must not scan nodes or build a temp B-tree: %v", details)

	for i := range 5 {
		hash := fakeHash(fmt.Sprintf("d%d", i+1))
		_, err := s.CreateFile(ctx, s.RootID(), fmt.Sprintf("note-%d.txt", i), hash, 4, "text/plain")
		require.NoError(t, err)
	}
	_, err = s.db.ExecContext(ctx, `DELETE FROM text_searchable_versions`)
	require.NoError(t, err)
	_, err = s.db.ExecContext(ctx, `DELETE FROM text_extraction_queue`)
	require.NoError(t, err)

	var mutateCalls atomic.Int32
	require.NoError(t, s.SeedTextExtractionQueueBatched(ctx, "plain-text", 1, 2, func(_ context.Context, fn func() error) error {
		mutateCalls.Add(1)
		return fn()
	}))
	assert.Equal(t, int32(3), mutateCalls.Load(), "5 versions with batch size 2 must commit in 3 bounded batches")

	pending, err := s.PendingTextExtractions(ctx, 10)
	require.NoError(t, err)
	assert.Len(t, pending, 5)

	// Already seeded and extracted versions must not take the mutation gate again.
	for _, item := range pending {
		require.NoError(t, s.RecordExtraction(ctx, ExtractionResult{
			BlobHash: item.BlobHash, Extractor: "plain-text", ExtractorVersion: 1,
			Status: ExtractionOK, Text: "ok",
		}))
	}
	callsBefore := mutateCalls.Load()
	require.NoError(t, s.SeedTextExtractionQueueBatched(ctx, "plain-text", 1, 2, func(_ context.Context, fn func() error) error {
		mutateCalls.Add(1)
		return fn()
	}))
	assert.Equal(t, callsBefore, mutateCalls.Load())
}
