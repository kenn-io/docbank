package store

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/document"
)

func TestOpenWithDeferredMaintenanceDefersNonUniqueIndexesAndKeepsUniqueIndexes(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "docbank.db")

	s, err := Open(ctx, dbPath)
	require.NoError(t, err)
	_, err = s.CreateFile(ctx, s.RootID(), "alpha.txt", fakeHash("a1"), 5, "text/plain")
	require.NoError(t, err)
	// Drop one non-unique index and one unique index to verify that deferred
	// open skips the non-unique index while still enforcing unique indexes.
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

func TestSeedTextExtractionQueueBatchedSplitsMutationGateAcrossPages(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := newTestStore(t)

	for i := range 5 {
		hash := fakeHash(fmt.Sprintf("d%d", i+1))
		_, err := s.CreateFile(ctx, s.RootID(), fmt.Sprintf("note-%d.txt", i), hash, 4, "text/plain")
		require.NoError(t, err)
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM text_searchable_versions`)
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
