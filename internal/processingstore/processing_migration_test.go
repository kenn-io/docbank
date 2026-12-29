package processingstore_test

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

func TestLegacyPlainTextProfileOwnsCanonicalJSON(t *testing.T) {
	t.Parallel()
	profile, err := processingstore.LegacyPlainTextProfile()
	require.NoError(t, err)
	wantJSON := string(profile.CanonicalProfile)
	wantFingerprint := profile.Fingerprint
	require.NotEmpty(t, wantJSON)

	// A caller modifying its copy must not change the policy used by later
	// imports, migrations, or purge checks, including those in other vaults.
	clear(profile.CanonicalProfile)
	profile.Fingerprint = "caller-modified"
	again, err := processingstore.LegacyPlainTextProfile()
	require.NoError(t, err)
	require.JSONEq(t, wantJSON, string(again.CanonicalProfile))
	require.Equal(t, wantFingerprint, again.Fingerprint)
	_, err = processingstore.NormalizeProcessingProfileRecord(again)
	require.NoError(t, err)
}

func TestLegacyLexicalGenerationIdentityIncludesZeroSegmentBuildMembership(t *testing.T) {
	t.Parallel()
	s, _ := storetest.NewRenditionCatalogFixture(t)
	ctx := t.Context()
	profile := storetest.CatalogProcessingProfile(t, false)
	first := storetest.CatalogRenditionBuild(s, profile)
	first.Units = nil
	first.LexicalSegments = nil
	require.NoError(t, s.StageRenditionBuild(ctx, first))
	var firstGeneration processingstore.LexicalGeneration
	require.NoError(t, s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		var err error
		firstGeneration, err = querystore.StageLegacyLexicalGenerationTx(ctx, tx, false)
		return err
	}))
	secondSource := storetest.FakeHash("7b")
	require.NoError(t, s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		return s.EnsureBlobTx(t.Context(), tx, secondSource, 7)
	}))
	second := storetest.CloneCatalogBuild(first)
	second.ID = storetest.FakeHash("7c")
	second.SourceSHA256 = secondSource
	second.ProviderOperationID = "zero-segment-membership-change"
	require.NoError(t, s.StageRenditionBuild(ctx, second))
	var secondGeneration processingstore.LexicalGeneration
	require.NoError(t, s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		var err error
		secondGeneration, err = querystore.StageLegacyLexicalGenerationTx(ctx, tx, false)
		return err
	}))
	assert.NotEqual(t, firstGeneration.ID, secondGeneration.ID)
}

func TestProviderFreeLexicalRebuildReplacesZeroSegmentMembership(t *testing.T) {
	t.Parallel()
	s, versions := storetest.NewRenditionCatalogFixture(t)
	ctx := t.Context()
	profile := storetest.CatalogProcessingProfile(t, false)
	first := storetest.CatalogRenditionBuild(s, profile)
	first.Units = nil
	first.LexicalSegments = nil
	require.NoError(t, s.StageRenditionBuild(ctx, first))
	attachment := processingstore.RenditionAttachmentRecord{
		ID: storetest.CatalogAttachmentFirst, VaultID: s.VaultID(), ContentVersionID: versions[0],
		BuildID: first.ID, Profile: profile, AttachedAt: "2026-08-23T12:01:00.000000000Z",
	}
	require.NoError(t, storetest.PublishAttachmentForTest(t, s, attachment))
	require.NoError(t, s.RebuildRenditionLexicalProjection(ctx))
	initial, err := s.ActiveLexicalGeneration(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, initial.BuildCount)

	storetest.MustExec(t, s.DB, `DELETE FROM rendition_lexical_heads`)
	secondSource := storetest.FakeHash("7d")
	require.NoError(t, s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		return s.EnsureBlobTx(t.Context(), tx, secondSource, 7)
	}))
	second := storetest.CloneCatalogBuild(first)
	second.ID = storetest.FakeHash("7e")
	second.SourceSHA256 = secondSource
	second.ProviderOperationID = "provider-free-zero-segment-membership-change"
	require.NoError(t, s.StageRenditionBuild(ctx, second))

	require.NoError(t, s.RebuildRenditionLexicalProjection(ctx))
	rebuilt, err := s.ActiveLexicalGeneration(ctx)
	require.NoError(t, err)
	assert.NotEqual(t, initial.ID, rebuilt.ID)
	assert.Equal(t, 2, rebuilt.BuildCount)
	assert.NotEqual(t, initial.ManifestDigest, rebuilt.ManifestDigest)
	members, err := photostore.LexicalGenerationBuildIDsTx(ctx, s.DB, rebuilt.ID)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{first.ID, second.ID}, members)
}

// Mutation caught: hashing normalized text, omitting one legacy identity
// field, or changing the domain separator silently aliases a different build.
func TestLegacyPlainTextBuildFingerprintUsesExactStoredBytes(t *testing.T) {
	t.Parallel()
	text := []byte("Cafe\u0301\r\nline\rtrail")
	assert.Equal(t,
		"10fb8bb322c770ba112a9a5bb5438369705cfccd95b43a301db1b0005d3833b2",
		processingstore.LegacyPlainTextBuildFingerprint(storetest.FakeHash("61"), "plain-text", 1, "ok", text),
	)
}

// Mutations caught: broadening the eligible extractor row, building once per
// version instead of per blob, normalizing stored bytes, leaving legacy FTS
// serving, or failing to queue every repairable selected blob without an eligible row.
func TestMigrateLegacyPlainTextCutsOverExactEligibleRows(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	exactText := "Cafe\u0301\r\nline\rtrail migration-compatible"
	eligibleHash := storetest.FakeHash("61")
	first := storetest.MustFile(t, s, s.RootID(), "report-eligible.txt", eligibleHash, int64(len(exactText)), "text/plain")
	second := storetest.MustFile(t, s, s.RootID(), "shared-eligible.txt", eligibleHash, int64(len(exactText)), "text/plain")
	storetest.SeedCachedPlainText(t, s, eligibleHash, exactText)
	require.NoError(t, s.RecordExtraction(ctx, peoplestore.ExtractionResult{
		BlobHash: eligibleHash, Extractor: "other", ExtractorVersion: 1,
		Status: processingstore.ExtractionOK, Text: "same-blob-competitor",
	}))

	failedHash := storetest.SeedLegacyMigrationRow(t, s, "failed.txt", "62", peoplestore.ExtractionResult{
		Extractor: "plain-text", ExtractorVersion: 1, Status: processingstore.ExtractionFailed, Error: "synthetic failure",
	})
	unknownHash := storetest.SeedLegacyMigrationRow(t, s, "unknown.txt", "63", peoplestore.ExtractionResult{
		Extractor: "other", ExtractorVersion: 1, Status: processingstore.ExtractionOK, Text: "unknown-authority-token",
	})
	invalidHash := storetest.FakeHash("65")
	storetest.MustFile(t, s, s.RootID(), "invalid.txt", invalidHash, 1, "text/plain")
	storetest.MustExec(t, s.DB, `INSERT INTO extracted_text(
		blob_hash,extractor,extractor_version,status,error,attempts,text,extracted_at
	) VALUES(?, 'plain-text', 1, 'ok', NULL, 1, CAST(X'80' AS TEXT), ?)`,
		invalidHash, storetest.LegacyMigrationTimestamp)
	missingRowHash := storetest.FakeHash("66")
	storetest.MustExec(t, s.DB, `INSERT INTO extracted_text(
		blob_hash,extractor,extractor_version,status,error,attempts,text,extracted_at
	) VALUES(?, 'plain-text', 1, 'ok', NULL, 1, 'dangling', ?)`,
		missingRowHash, storetest.LegacyMigrationTimestamp)
	missingExtractionHash := storetest.FakeHash("67")
	storetest.MustFile(t, s, s.RootID(), "missing.txt", missingExtractionHash, 7, "text/plain")

	beforeName, _, err := s.SearchPage(ctx, "report", 20)
	require.NoError(t, err)
	beforeText, _, err := s.SearchPage(ctx, "migration-compatible", 20)
	require.NoError(t, err)
	require.Len(t, beforeName, 1)
	require.Len(t, beforeText, 2)

	report, err := s.MigrateLegacyPlainText(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, report.EligibleRows)
	assert.Equal(t, 1, report.MigratedBuilds)
	assert.Equal(t, 2, report.MigratedAttachments)
	assert.Equal(t, 4, report.QueuedBlobs)
	require.NotEmpty(t, report.ProfileFingerprint)
	require.NotEmpty(t, report.LexicalGenerationID)

	afterName, _, err := s.SearchPage(ctx, "report", 20)
	require.NoError(t, err)
	afterText, _, err := s.SearchPage(ctx, "migration-compatible", 20)
	require.NoError(t, err)
	assert.Equal(t, beforeName, afterName, "name search remains byte-for-byte compatible")
	assert.Equal(t, beforeText, afterText, "eligible text search keeps exact result order")

	hits, _, searchErr := s.SearchPage(ctx, "unknown-authority-token", 20)
	require.NoError(t, searchErr)
	assert.Empty(t, hits, "unknown extractors must not keep serving from the portable cache")

	var builds, units, segments, attachments, heads, legacyFTS int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM rendition_builds`).Scan(&builds))
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM rendition_units`).Scan(&units))
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM rendition_lexical_segments`).Scan(&segments))
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM rendition_attachments`).Scan(&attachments))
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM rendition_heads`).Scan(&heads))
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM content_fts`).Scan(&legacyFTS))
	assert.Equal(t, 1, builds, "a shared blob owns one immutable build")
	assert.Equal(t, 1, units)
	assert.Equal(t, 1, segments)
	assert.Equal(t, 2, attachments)
	assert.Equal(t, 2, heads)
	assert.Zero(t, legacyFTS, "the retained portable cache is non-serving")

	var unitID, evidenceUnitID, storedText string
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `
		SELECT u.unit_id,u.evidence_unit_id,l.text
		FROM rendition_units u JOIN rendition_lexical_segments l USING(build_id)
	`).Scan(&unitID, &evidenceUnitID, &storedText))
	assert.Equal(t, "legacy:0", unitID)
	assert.Equal(t, "legacy:0", evidenceUnitID)
	assert.Equal(t, []byte(exactText), []byte(storedText), "migration must not normalize Unicode or newlines")

	var sourceHash, providerOperation string
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `
		SELECT source_sha256,provider_operation_id FROM rendition_builds
	`).Scan(&sourceHash, &providerOperation))
	assert.Equal(t, eligibleHash, sourceHash)
	assert.Equal(t, "plain-text/legacy-v1", providerOperation)

	var canonicalProfile string
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT canonical_profile FROM processing_profiles`).Scan(&canonicalProfile))
	assert.Contains(t, canonicalProfile, `"adapter_contract":"plain-text/legacy-v1"`)

	queued := queuedLegacyHashes(t, s)
	assert.Equal(t, []string{
		failedHash, unknownHash, invalidHash, missingExtractionHash,
	}, queued)

	for _, versionID := range []string{first.CurrentVersionID, second.CurrentVersionID} {
		view, activeErr := s.ActiveRendition(ctx, versionID, report.ProfileFingerprint)
		require.NoError(t, activeErr)
		assert.Equal(t, report.ProfileFingerprint, view.Head.ProcessingProfileFingerprint)
		assert.Equal(t, eligibleHash, view.Build.SourceSHA256)
	}

	var retainedRows int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM extracted_text`).Scan(&retainedRows))
	assert.Equal(t, 6, retainedRows, "portable legacy rows remain recoverable")
}

// Mutation caught: publishing heads, the lexical generation, cache fencing,
// and queue repair in separate transactions exposes a partial authority epoch.
func TestMigrateLegacyPlainTextRollsBackOneAtomicCutover(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	storetest.MustFile(t, s, s.RootID(), "atomic.txt", storetest.FakeHash("71"), 32, "text/plain")
	storetest.SeedCachedPlainText(t, s, storetest.FakeHash("71"), "atomic legacy text")
	storetest.MustExec(t, s.DB, `
		CREATE TRIGGER reject_legacy_head BEFORE INSERT ON rendition_heads BEGIN
			SELECT RAISE(ABORT, 'synthetic legacy head failure');
		END`)

	_, err := s.MigrateLegacyPlainText(t.Context())
	require.ErrorContains(t, err, "synthetic legacy head failure")

	for _, table := range []string{
		"processing_profiles", "rendition_builds", "rendition_units",
		"rendition_lexical_segments", "rendition_attachments", "rendition_heads",
	} {
		var count int
		require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM `+table).Scan(&count))
		assert.Zero(t, count, table+" must roll back")
	}
	var legacyFTS int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM content_fts`).Scan(&legacyFTS))
	assert.Equal(t, 1, legacyFTS, "legacy serving remains intact when cutover aborts")
}

// Mutation caught: completing a staged generation whose exact FTS projection
// disappeared after manifest recording. The immutable-manifest fence rejects
// the corrupt staged projection before any head can publish on top of it.
func TestMigrateLegacyPlainTextRejectsCorruptStagedProjection(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	storetest.MustFile(t, s, s.RootID(), "projection.txt", storetest.FakeHash("77"), 32, "text/plain")
	storetest.SeedCachedPlainText(t, s, storetest.FakeHash("77"), "staged-projection-authority")
	storetest.MustExec(t, s.DB, `
		CREATE TRIGGER erase_staged_projection
		AFTER INSERT ON rendition_lexical_generation_manifests BEGIN
			DELETE FROM rendition_lexical_index WHERE build_id IN (
				SELECT build_id FROM rendition_lexical_generation_builds
				WHERE generation_id=NEW.generation_id);
		END`)

	_, err := s.MigrateLegacyPlainText(t.Context())
	require.ErrorContains(t, err, "has a different immutable manifest")
	var legacyFTS, lexicalHeads, renditionHeads int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM content_fts`).Scan(&legacyFTS))
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM rendition_lexical_heads`).Scan(&lexicalHeads))
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM rendition_heads`).Scan(&renditionHeads))
	assert.Equal(t, 1, legacyFTS, "the prior authority survives rejected publication")
	assert.Zero(t, lexicalHeads)
	assert.Zero(t, renditionHeads)
}

func rejectLegacyIndexWrites(t *testing.T, s *store.Store) {
	t.Helper()
	storetest.MustExec(t, s.DB, `
		CREATE TRIGGER reject_legacy_index BEFORE INSERT ON content_index BEGIN
			SELECT RAISE(ABORT, 'unexpected legacy index write');
		END
	`)
}

// Mutation caught: recording a queued repair only in the fenced legacy cache
// leaves successful fresh work non-serving until the store is reopened.
func TestPostCutoverExtractionPublishesRenditionAuthority(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	hash := storetest.SeedLegacyMigrationRow(t, s, "repair.txt", "72", peoplestore.ExtractionResult{
		Extractor: "plain-text", ExtractorVersion: 1, Status: processingstore.ExtractionFailed,
		Error: "synthetic pre-cutover failure",
	})
	initial, err := s.MigrateLegacyPlainText(t.Context())
	require.NoError(t, err)
	_, cursor, err := s.VaultChanges(t.Context(), "", 500)
	require.NoError(t, err)
	rejectLegacyIndexWrites(t, s)
	require.NoError(t, s.RecordExtraction(t.Context(), peoplestore.ExtractionResult{
		BlobHash: hash, Extractor: "plain-text", ExtractorVersion: 1,
		Status: processingstore.ExtractionOK, Text: "repaired-legacy-authority",
	}))

	changes, _, err := s.VaultChanges(t.Context(), cursor, 500)
	require.NoError(t, err)
	require.Len(t, changes, 1, "rendition publication emits one change without a duplicate from the cache")

	var cached, builds, heads int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM content_fts`).Scan(&cached))
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM rendition_builds`).Scan(&builds))
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM rendition_heads`).Scan(&heads))
	assert.Zero(t, cached, "the portable cache remains fenced")
	assert.Equal(t, 1, builds)
	assert.Equal(t, 1, heads)
	var generationID string
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `
		SELECT generation_id FROM rendition_lexical_heads WHERE singleton=1
	`).Scan(&generationID))
	assert.NotEqual(t, initial.LexicalGenerationID, generationID)
	hits, _, err := s.SearchPage(t.Context(), "repaired-legacy-authority", 20)
	require.NoError(t, err)
	require.Len(t, hits, 1)
	assert.Equal(t, "/repair.txt", hits[0].Path)
	assert.Equal(t, querystore.SearchMatchContent, hits[0].Match)
}

func TestPostCutoverIdenticalReExtractionPreservesImmutableRecords(t *testing.T) {
	t.Parallel()
	dbPath := filepath.Join(t.TempDir(), "reextract.db")
	s, err := store.Open(t.Context(), dbPath)
	require.NoError(t, err)
	t.Cleanup(func() {
		if s != nil {
			require.NoError(t, s.Close())
		}
	})
	const text = "identical-reextraction-authority"
	hash := storetest.FakeHash("78")
	first := storetest.MustFile(t, s, s.RootID(), "first.txt", hash, int64(len(text)), "text/plain")
	storetest.SeedCachedPlainText(t, s, hash, text)
	_, err = s.MigrateLegacyPlainText(t.Context())
	require.NoError(t, err)

	var buildID, completedAt, firstAttachmentID, firstAttachedAt string
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `
		SELECT build_id,completed_at FROM rendition_builds
		WHERE source_sha256=?`, hash,
	).Scan(&buildID, &completedAt))
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `
		SELECT attachment_id,attached_at FROM rendition_attachments
		WHERE content_version_id=?`, first.CurrentVersionID,
	).Scan(&firstAttachmentID, &firstAttachedAt))
	assert.Equal(t, storetest.LegacyMigrationTimestamp, completedAt)
	assert.Equal(t, storetest.LegacyMigrationTimestamp, firstAttachedAt)
	head, err := s.ActiveLexicalGeneration(t.Context())
	require.NoError(t, err)

	second := storetest.MustFile(t, s, s.RootID(), "second.txt", hash, int64(len(text)), "text/plain")
	require.NoError(t, s.RecordExtraction(t.Context(), peoplestore.ExtractionResult{
		BlobHash: hash, Extractor: "plain-text", ExtractorVersion: 1,
		Status: processingstore.ExtractionOK, Text: text,
	}))

	unchanged, err := s.ActiveLexicalGeneration(t.Context())
	require.NoError(t, err)
	assert.Equal(t, head, unchanged, "identical re-extraction preserves the head")

	var builds, attachments, heads, queued, cached int
	for query, destination := range map[string]*int{
		`SELECT COUNT(*) FROM rendition_builds`:      &builds,
		`SELECT COUNT(*) FROM rendition_attachments`: &attachments,
		`SELECT COUNT(*) FROM rendition_heads`:       &heads,
		`SELECT COUNT(*) FROM text_extraction_queue`: &queued,
		`SELECT COUNT(*) FROM content_fts`:           &cached,
	} {
		require.NoError(t, s.DB.QueryRowContext(t.Context(), query).Scan(destination))
	}
	assert.Equal(t, 1, builds)
	assert.Equal(t, 2, attachments)
	assert.Equal(t, 2, heads)
	assert.Zero(t, queued)
	assert.Zero(t, cached)
	var stableCompletedAt, stableAttachmentID, stableAttachedAt string
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `
		SELECT completed_at FROM rendition_builds WHERE build_id=?`, buildID,
	).Scan(&stableCompletedAt))
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `
		SELECT attachment_id,attached_at FROM rendition_attachments
		WHERE content_version_id=?`, first.CurrentVersionID,
	).Scan(&stableAttachmentID, &stableAttachedAt))
	assert.Equal(t, completedAt, stableCompletedAt)
	assert.Equal(t, firstAttachmentID, stableAttachmentID)
	assert.Equal(t, firstAttachedAt, stableAttachedAt)
	var secondAttachedAt string
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `
		SELECT attached_at FROM rendition_attachments WHERE content_version_id=?`,
		second.CurrentVersionID,
	).Scan(&secondAttachedAt))
	assert.NotEqual(t, storetest.LegacyMigrationTimestamp, secondAttachedAt)

	hits, _, err := s.SearchPage(t.Context(), text, 20)
	require.NoError(t, err)
	require.Len(t, hits, 2)
	assert.ElementsMatch(t, []string{"/first.txt", "/second.txt"},
		[]string{hits[0].Path, hits[1].Path})
	require.NoError(t, s.Close())
	s = nil
	s, err = store.Open(t.Context(), dbPath)
	require.NoError(t, err)
	reopened, _, err := s.SearchPage(t.Context(), text, 20)
	require.NoError(t, err)
	require.Len(t, reopened, 2)
}

func TestFirstPublicationFailureKeepsExtractionQueued(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	const text = "first publication"
	hash := storetest.FakeHash("79")
	storetest.MustFile(t, s, s.RootID(), "first.txt", hash, int64(len(text)), "text/plain")
	storetest.MustExec(t, s.DB, `
		CREATE TRIGGER reject_first_head BEFORE INSERT ON rendition_heads BEGIN
			SELECT RAISE(ABORT, 'synthetic first publication failure');
		END`)

	err := s.RecordExtraction(t.Context(), peoplestore.ExtractionResult{
		BlobHash: hash, Extractor: "plain-text", ExtractorVersion: 1,
		Status: processingstore.ExtractionOK, Text: text,
	})
	require.ErrorContains(t, err, "synthetic first publication failure")
	assert.Equal(t, []string{hash}, queuedLegacyHashes(t, s))
}

// Mutation caught: deleting queued work in the cache transaction loses the
// only automatic retry when the later rendition publication rolls back.
func TestPostCutoverPublicationFailureKeepsExtractionQueued(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	const text = "retry-publication-authority"
	hash := storetest.FakeHash("79")
	storetest.MustFile(t, s, s.RootID(), "published.txt", hash, int64(len(text)), "text/plain")
	storetest.SeedCachedPlainText(t, s, hash, text)
	initial, err := s.MigrateLegacyPlainText(t.Context())
	require.NoError(t, err)
	storetest.MustFile(t, s, s.RootID(), "waiting.txt", hash, int64(len(text)), "text/plain")
	storetest.MustExec(t, s.DB, `
		CREATE TRIGGER reject_reextraction_head BEFORE INSERT ON rendition_heads BEGIN
			SELECT RAISE(ABORT, 'synthetic reextraction publication failure');
		END`)

	err = s.RecordExtraction(t.Context(), peoplestore.ExtractionResult{
		BlobHash: hash, Extractor: "plain-text", ExtractorVersion: 1,
		Status: processingstore.ExtractionOK, Text: text,
	})
	require.ErrorContains(t, err, "synthetic reextraction publication failure")
	var queued int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `
		SELECT COUNT(*) FROM text_extraction_queue WHERE blob_hash=?`, hash,
	).Scan(&queued))
	assert.Equal(t, 1, queued, "failed publication remains retryable")
	var generationID string
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `
		SELECT generation_id FROM rendition_lexical_heads WHERE singleton=1
	`).Scan(&generationID))
	assert.Equal(t, initial.LexicalGenerationID, generationID)
	hits, _, err := s.SearchPage(t.Context(), text, 20)
	require.NoError(t, err)
	require.Len(t, hits, 1, "the prior lexical generation remains sole serving authority")
	assert.Equal(t, "/published.txt", hits[0].Path)

	storetest.MustExec(t, s.DB, `DROP TRIGGER reject_reextraction_head`)
	require.NoError(t, s.RecordExtraction(t.Context(), peoplestore.ExtractionResult{
		BlobHash: hash, Extractor: "plain-text", ExtractorVersion: 1,
		Status: processingstore.ExtractionOK, Text: text,
	}))
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `
		SELECT COUNT(*) FROM text_extraction_queue WHERE blob_hash=?`, hash,
	).Scan(&queued))
	assert.Zero(t, queued)
	hits, _, err = s.SearchPage(t.Context(), text, 20)
	require.NoError(t, err)
	require.Len(t, hits, 2)
}

func TestPurgedLegacyDerivativeStaysSuppressedAcrossRestartUntilExplicitAuthorization(t *testing.T) {
	t.Parallel()
	// Mutations caught: startup migration/seeding recreates purged portable text;
	// silently clearing suppression during startup makes purge non-durable.
	dbPath := filepath.Join(t.TempDir(), "suppressed.db")
	s, err := store.Open(t.Context(), dbPath)
	require.NoError(t, err)
	const text = "durably-purged-legacy-derivative"
	hash := storetest.FakeHash("7a")
	node := storetest.MustFile(t, s, s.RootID(), "sensitive.txt", hash,
		int64(len(text)), "text/plain")
	require.NoError(t, s.RecordExtraction(t.Context(), peoplestore.ExtractionResult{
		BlobHash: hash, Extractor: processingstore.LegacyPlainTextExtractor,
		ExtractorVersion: processingstore.LegacyPlainTextExtractorVersion, Status: processingstore.ExtractionOK, Text: text,
	}))
	_, err = s.MigrateLegacyPlainText(t.Context())
	require.NoError(t, err)
	var buildID string
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `
		SELECT build_id FROM rendition_builds WHERE source_sha256=?`, hash).Scan(&buildID))
	profile, err := processingstore.LegacyPlainTextProfile()
	require.NoError(t, err)
	_, err = s.PurgeDerivatives(t.Context(), processingstore.PurgeRequest{
		ContentVersionIDs: []string{node.CurrentVersionID},
	})
	require.NoError(t, err)
	require.NoError(t, s.Close())

	s, err = store.Open(t.Context(), dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	require.NoError(t, s.SeedTextExtractionQueue(t.Context(),
		processingstore.LegacyPlainTextExtractor, processingstore.LegacyPlainTextExtractorVersion))
	pending, err := s.PendingTextExtractions(t.Context(), 10)
	require.NoError(t, err)
	assert.Empty(t, pending)
	var builds int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM rendition_builds`).Scan(&builds))
	assert.Zero(t, builds)

	require.NoError(t, s.AuthorizeDerivativeRebuild(t.Context(), processingstore.DerivativeRebuildAuthorization{
		SourceSHA256: hash, ProfileFingerprint: profile.Fingerprint,
		ContentVersionID: node.CurrentVersionID,
		PurgedBuildID:    buildID, SupersedingBuildID: buildID,
		AuthorizedAt: "2026-08-23T17:30:00.000000000Z",
	}))
	require.NoError(t, s.SeedTextExtractionQueue(t.Context(),
		processingstore.LegacyPlainTextExtractor, processingstore.LegacyPlainTextExtractorVersion))
	pending, err = s.PendingTextExtractions(t.Context(), 10)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	assert.Equal(t, hash, pending[0].BlobHash)
	second := storetest.MustFile(t, s, s.RootID(), "same-source-new-version.txt", hash,
		int64(len(text)), "text/plain")
	require.NoError(t, s.RecordExtraction(t.Context(), peoplestore.ExtractionResult{
		BlobHash: hash, Extractor: processingstore.LegacyPlainTextExtractor,
		ExtractorVersion: processingstore.LegacyPlainTextExtractorVersion, Status: processingstore.ExtractionOK, Text: text,
	}))
	pending, err = s.PendingTextExtractions(t.Context(), 10)
	require.NoError(t, err)
	assert.Empty(t, pending, "the worker must retire exactly suppressed extraction work")
	_, err = s.MigrateLegacyPlainText(t.Context())
	require.NoError(t, err)
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM rendition_builds`).Scan(&builds))
	assert.Zero(t, builds, "a new version sharing the source cannot recreate an exactly suppressed build")
	_, err = s.ActiveRendition(t.Context(), second.CurrentVersionID, profile.Fingerprint)
	require.ErrorIs(t, err, corestore.ErrNotFound)
}

func TestLegacyMigrationRestartKeepsUnsuppressedVersionSharingPurgedBlob(t *testing.T) {
	t.Parallel()
	dbPath := filepath.Join(t.TempDir(), "shared-suppression.db")
	s, err := store.Open(t.Context(), dbPath)
	require.NoError(t, err)
	const text = "shared-blob-version-specific-suppression"
	hash := storetest.FakeHash("7b")
	first := storetest.MustFile(t, s, s.RootID(), "first.txt", hash,
		int64(len(text)), "text/plain")
	second := storetest.MustFile(t, s, s.RootID(), "second.txt", hash,
		int64(len(text)), "text/plain")
	require.NoError(t, s.RecordExtraction(t.Context(), peoplestore.ExtractionResult{
		BlobHash: hash, Extractor: processingstore.LegacyPlainTextExtractor,
		ExtractorVersion: processingstore.LegacyPlainTextExtractorVersion, Status: processingstore.ExtractionOK, Text: text,
	}))
	_, err = s.MigrateLegacyPlainText(t.Context())
	require.NoError(t, err)
	profile, err := processingstore.LegacyPlainTextProfile()
	require.NoError(t, err)

	_, err = s.PurgeDerivatives(t.Context(), processingstore.PurgeRequest{
		ContentVersionIDs: []string{first.CurrentVersionID},
	})
	require.NoError(t, err)
	require.NoError(t, s.Close())

	s, err = store.Open(t.Context(), dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	_, err = s.MigrateLegacyPlainText(t.Context())
	require.NoError(t, err,
		"a suppressed version must be excluded from compatibility expectations")
	_, err = s.ActiveRendition(t.Context(), first.CurrentVersionID, profile.Fingerprint)
	require.ErrorIs(t, err, corestore.ErrNotFound)
	active, err := s.ActiveRendition(t.Context(), second.CurrentVersionID, profile.Fingerprint)
	require.NoError(t, err)
	assert.Equal(t, hash, active.Build.SourceSHA256)
}

// Mutation caught: indexing one FTS row per bounded rendition segment loses
// legacy whole-document AND matches when terms land in different segments.
func TestLegacyMigrationPreservesSearchAcrossSegmentBoundary(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	text := "left-boundary " + strings.Repeat("x", processingstore.LegacyPlainTextSegmentRunes) +
		" right-boundary"
	hash := storetest.FakeHash("73")
	storetest.MustFile(t, s, s.RootID(), "boundary.txt", hash, int64(len(text)), "text/plain")
	storetest.SeedCachedPlainText(t, s, hash, text)
	requireNoRenditionHeads(t, s)

	before, _, err := s.SearchPage(t.Context(), "left-boundary right-boundary", 20)
	require.NoError(t, err)
	require.Len(t, before, 1, "legacy whole-row FTS proves the compatibility expectation")
	_, err = s.MigrateLegacyPlainText(t.Context())
	require.NoError(t, err)
	after, _, err := s.SearchPage(t.Context(), "left-boundary right-boundary", 20)
	require.NoError(t, err)
	assert.Equal(t, before, after)
}

// Mutation caught: comparing raw legacy catalog segments with their coalesced
// serving row prevents every later rendition head from publishing.
func TestLegacyMigrationAllowsLaterPublicationAfterSegmentCoalescing(t *testing.T) {
	t.Parallel()
	s, _ := storetest.NewRenditionCatalogFixture(t)
	ctx := t.Context()
	text := strings.Repeat("x", processingstore.LegacyPlainTextSegmentRunes) + " later-publication-boundary"
	hash := storetest.FakeHash("7a")
	storetest.MustFile(t, s, s.RootID(), "legacy-long.txt", hash, int64(len(text)), "text/plain")
	require.NoError(t, s.RecordExtraction(ctx, peoplestore.ExtractionResult{
		BlobHash: hash, Extractor: "plain-text", ExtractorVersion: 1,
		Status: processingstore.ExtractionOK, Text: text,
	}))
	_, err := s.MigrateLegacyPlainText(ctx)
	require.NoError(t, err)

	profile := storetest.CatalogProcessingProfile(t, false)
	build, versionID := storetest.LexicalSearchReplacementBuild(
		t, s, profile, storetest.FakeHash("7b"), "later rendition authority",
	)
	require.NoError(t, s.StageRenditionBuild(ctx, build))
	generation, err := s.StageLexicalGeneration(ctx, storetest.FakeHash("7c"))
	require.NoError(t, err)
	attachment := processingstore.RenditionAttachmentRecord{
		ID: storetest.FakeHash("7d"), VaultID: s.VaultID(), ContentVersionID: versionID,
		BuildID: build.ID, Profile: profile, AttachedAt: "2026-08-22T13:00:00.000000000Z",
	}
	require.NoError(t, s.PublishRenditionAndLexicalHeads(ctx, attachment, corestore.RenditionHeadRecord{
		ContentVersionID: versionID, ProcessingProfileFingerprint: profile.Fingerprint,
		AttachmentID: attachment.ID, PublishedAt: "2026-08-22T13:01:00.000000000Z",
	}, generation.ID))
}

// Mutation caught: excluding trashed current versions from migrated heads
// leaves their retained text unreachable after restore.
func TestLegacyMigrationRestoresTrashedContentSearch(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	const text = "restored-heritage-authority"
	hash := storetest.FakeHash("7e")
	node := storetest.MustFile(t, s, s.RootID(), "archived.txt", hash, int64(len(text)), "text/plain")
	storetest.SeedCachedPlainText(t, s, hash, text)
	requireNoRenditionHeads(t, s)
	trashed := storetest.MustTrash(t, s, node.ID, node.Revision)
	_, err := s.MigrateLegacyPlainText(ctx)
	require.NoError(t, err)

	_, _, err = s.Restore(ctx, trashed.ID, trashed.Revision)
	require.NoError(t, err)
	hits, _, err := s.SearchPage(ctx, text, 20)
	require.NoError(t, err)
	require.Len(t, hits, 1)
	assert.Equal(t, "/archived.txt", hits[0].Path)
	assert.Equal(t, querystore.SearchMatchContent, hits[0].Match)
}

// Mutation caught: silently accepting an unsupported newer extractor result
// fences its serving cache without publishing equivalent rendition authority.
func TestLegacyMigrationRejectsUnsupportedNewerExtraction(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	storetest.SeedLegacyMigrationRow(t, s, "newer.txt", "7f", peoplestore.ExtractionResult{
		Extractor: "plain-text", ExtractorVersion: 2,
		Status: processingstore.ExtractionOK, Text: "newer-extractor-authority",
	})
	before, _, err := s.SearchPage(t.Context(), "newer-extractor-authority", 20)
	require.NoError(t, err)
	require.Len(t, before, 1)

	_, err = s.MigrateLegacyPlainText(t.Context())
	require.ErrorContains(t, err, "unsupported newer plain-text extraction")

	after, _, err := s.SearchPage(t.Context(), "newer-extractor-authority", 20)
	require.NoError(t, err)
	assert.Equal(t, before, after, "a rejected cutover must preserve serving authority")
}

func TestFirstExtractionPublicationPreservesSearch(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	storetest.MustFile(t, s, s.RootID(), "older.txt", storetest.FakeHash("71"), 32, "text/plain")
	storetest.SeedCachedPlainText(t, s, storetest.FakeHash("71"), "orchard")
	rejectLegacyIndexWrites(t, s)
	storetest.SeedLegacyMigrationRow(t, s, "new.txt", "72", peoplestore.ExtractionResult{
		Extractor: "plain-text", ExtractorVersion: 1, Status: processingstore.ExtractionOK, Text: "meadow",
	})

	hits, _, err := s.SearchPage(t.Context(), "orchard", 20)
	require.NoError(t, err)
	require.Len(t, hits, 1)
	assert.Equal(t, "/older.txt", hits[0].Path)
	hits, _, err = s.SearchPage(t.Context(), "meadow", 20)
	require.NoError(t, err)
	require.Len(t, hits, 1)
	assert.Equal(t, "/new.txt", hits[0].Path)
}

func TestReplacedTextLeavesSearch(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	first, second := storetest.FakeHash("71"), storetest.FakeHash("72")
	node := storetest.MustFile(t, s, s.RootID(), "notes.txt", first, 7, "text/plain")
	require.NoError(t, s.RecordExtraction(ctx, peoplestore.ExtractionResult{
		BlobHash: first, Extractor: "plain-text", ExtractorVersion: 1,
		Status: processingstore.ExtractionOK, Text: "orchard",
	}))
	hits, _, err := s.SearchPage(ctx, "orchard", 20)
	require.NoError(t, err)
	require.Len(t, hits, 1)
	assert.Equal(t, "/notes.txt", hits[0].Path)

	storetest.MustReplace(t, s, node.ID, node.Revision, second, 6, "text/plain")
	require.NoError(t, s.RecordExtraction(ctx, peoplestore.ExtractionResult{
		BlobHash: second, Extractor: "plain-text", ExtractorVersion: 1,
		Status: processingstore.ExtractionOK, Text: "meadow",
	}))
	hits, _, err = s.SearchPage(ctx, "orchard", 20)
	require.NoError(t, err)
	assert.Empty(t, hits)
	hits, _, err = s.SearchPage(ctx, "meadow", 20)
	require.NoError(t, err)
	require.Len(t, hits, 1)
	assert.Equal(t, "/notes.txt", hits[0].Path)
}

func TestFirstExtractionPublicationRetriesEarlierFailures(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	failed := storetest.SeedLegacyMigrationRow(t, s, "failed.txt", "71", peoplestore.ExtractionResult{
		Extractor: "plain-text", ExtractorVersion: 1, Status: processingstore.ExtractionFailed, Error: "synthetic failure",
	})
	storetest.SeedLegacyMigrationRow(t, s, "new.txt", "72", peoplestore.ExtractionResult{
		Extractor: "plain-text", ExtractorVersion: 1, Status: processingstore.ExtractionOK, Text: "meadow",
	})

	assert.Equal(t, []string{failed}, queuedLegacyHashes(t, s))
}

// Mutation caught: restricting legacy convergence to released-schema staging
// leaves an already-current database serving only its legacy cache forever.
func TestOpenMigratesLegacyPlainTextInCurrentSchema(t *testing.T) {
	t.Parallel()
	dbPath := filepath.Join(t.TempDir(), "current.db")
	s, err := store.Open(t.Context(), dbPath)
	require.NoError(t, err)
	storetest.MustFile(t, s, s.RootID(), "current.txt", storetest.FakeHash("74"), 32, "text/plain")
	storetest.SeedCachedPlainText(t, s, storetest.FakeHash("74"), "current-schema-legacy-text")
	require.NoError(t, s.Close())

	s, err = store.Open(t.Context(), dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	var heads, legacyFTS int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM rendition_heads`).Scan(&heads))
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM content_fts`).Scan(&legacyFTS))
	assert.Equal(t, 1, heads)
	assert.Zero(t, legacyFTS)
	hits, _, err := s.SearchPage(t.Context(), "current-schema-legacy-text", 20)
	require.NoError(t, err)
	require.Len(t, hits, 1)
	assert.Equal(t, "/current.txt", hits[0].Path)
}

func TestLegacyMigrationSettlesSupersededText(t *testing.T) {
	t.Parallel()
	for _, alreadyMigrated := range []bool{false, true} {
		t.Run(fmt.Sprintf("already_migrated=%t", alreadyMigrated), func(t *testing.T) {
			s := storetest.New(t)
			ctx := t.Context()
			const text = "obsolete searchable content"
			hash := storetest.FakeHash("91")
			old := storetest.MustFile(t, s, s.RootID(), "report.txt", hash, int64(len(text)), "text/plain")
			storetest.SeedCachedPlainText(t, s, hash, text)
			requireNoRenditionHeads(t, s)
			if alreadyMigrated {
				_, err := s.MigrateLegacyPlainText(ctx)
				require.NoError(t, err)
			}
			storetest.MustReplace(t, s, old.ID, old.Revision,
				storetest.FakeHash("92"), 1, "application/octet-stream")
			first, err := s.MigrateLegacyPlainText(ctx)
			require.NoError(t, err)
			_, err = s.ActiveRendition(ctx, old.CurrentVersionID, first.ProfileFingerprint)
			require.ErrorIs(t, err, corestore.ErrNotFound)

			report, err := s.MigrateLegacyPlainText(ctx)
			require.NoError(t, err)
			assert.Zero(t, report.MigratedBuilds, "historical versions must not force repeated migration")
			hits, _, err := s.SearchPage(ctx, "obsolete", 10)
			require.NoError(t, err)
			assert.Empty(t, hits)
			var builds int
			require.NoError(t, s.DB.QueryRowContext(t.Context(),
				`SELECT count(*) FROM rendition_builds WHERE source_sha256=?`, hash,
			).Scan(&builds))
			assert.Equal(t, 1, builds, "retained content keeps its immutable build")
		})
	}
}

func TestLegacyMigrationKeepsTerminalFailuresRetired(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "docbank.db")
	s, err := store.Open(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	ctx := t.Context()
	storetest.SeedLegacyMigrationRow(t, s, "stable.txt", "93", peoplestore.ExtractionResult{
		Extractor: "plain-text", ExtractorVersion: 1,
		Status: processingstore.ExtractionOK, Text: "stable searchable content",
	})
	_, err = s.MigrateLegacyPlainText(ctx)
	require.NoError(t, err)
	storetest.SeedLegacyMigrationRow(t, s, "failed.txt", "94", peoplestore.ExtractionResult{
		Extractor: "plain-text", ExtractorVersion: 1,
		Status: processingstore.ExtractionFailed, Error: "synthetic terminal failure",
	})
	report, err := s.MigrateLegacyPlainText(ctx)
	require.NoError(t, err)
	assert.Zero(t, report.MigratedBuilds)
	pending, err := s.PendingTextExtractions(ctx, 10)
	require.NoError(t, err)
	assert.Empty(t, pending, "migration must not revive completed terminal failures")

	storetest.SeedLegacyMigrationRow(t, s, "fresh.txt", "95", peoplestore.ExtractionResult{
		Extractor: "plain-text", ExtractorVersion: 1,
		Status: processingstore.ExtractionOK, Text: "fresh searchable content",
	})
	pending, err = s.PendingTextExtractions(ctx, 10)
	require.NoError(t, err)
	assert.Empty(t, pending, "publishing new text must not revive unrelated terminal failures")

	require.NoError(t, s.Close())
	s, err = store.Open(t.Context(), path)
	require.NoError(t, err)
	require.NoError(t, s.SeedTextExtractionQueue(ctx, "plain-text", 1))
	pending, err = s.PendingTextExtractions(ctx, 10)
	require.NoError(t, err)
	assert.Empty(t, pending, "restart keeps completed extraction work retired")
	hits, _, err := s.SearchPage(ctx, "searchable", 10)
	require.NoError(t, err)
	require.Len(t, hits, 2)
}

func requireNoRenditionHeads(t *testing.T, s *store.Store) {
	t.Helper()
	var heads int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM rendition_heads`).Scan(&heads))
	require.Zero(t, heads)
}

func queuedLegacyHashes(t *testing.T, s *store.Store) []string {
	t.Helper()
	rows, err := s.DB.QueryContext(t.Context(), `SELECT blob_hash FROM text_extraction_queue ORDER BY blob_hash`)
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()
	var hashes []string
	for rows.Next() {
		var hash string
		require.NoError(t, rows.Scan(&hash))
		hashes = append(hashes, hash)
	}
	require.NoError(t, rows.Err())
	sort.Strings(hashes)
	return hashes
}

func TestPostCutoverExtractionLeavesOtherDocumentsToOpen(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "docbank.db")
	s, err := store.Open(ctx, dbPath)
	require.NoError(t, err)
	t.Cleanup(func() {
		if s != nil {
			require.NoError(t, s.Close())
		}
	})
	storetest.SeedLegacyMigrationRow(t, s, "a.txt", "a1", peoplestore.ExtractionResult{
		Extractor: "plain-text", ExtractorVersion: 1, Status: processingstore.ExtractionOK, Text: "firstauthority",
	})
	storetest.SeedLegacyMigrationRow(t, s, "b.txt", "b1", peoplestore.ExtractionResult{
		Extractor: "plain-text", ExtractorVersion: 1, Status: processingstore.ExtractionOK, Text: "preservedauthority",
	})
	first := storetest.MustNodeAt(t, s, "/a.txt")
	report, err := s.MigrateLegacyPlainText(ctx)
	require.NoError(t, err)
	storetest.MustReplace(t, s, first.ID, first.Revision, storetest.FakeHash("a2"), 1, "application/octet-stream")
	fresh := storetest.MustFile(t, s, s.RootID(), "c.txt", storetest.FakeHash("c1"), 14, "text/plain")
	require.NoError(t, s.RecordExtraction(ctx, peoplestore.ExtractionResult{
		BlobHash: fresh.BlobHash, Extractor: "plain-text", ExtractorVersion: 1,
		Status: processingstore.ExtractionOK, Text: "freshauthority",
	}))
	for query, path := range map[string]string{"preservedauthority": "/b.txt"} {
		hits, _, err := s.SearchPage(ctx, query, 20)
		require.NoError(t, err)
		require.Len(t, hits, 1)
		assert.Equal(t, path, hits[0].Path)
		assert.Equal(t, querystore.SearchMatchContent, hits[0].Match)
	}
	_, err = s.ActiveRendition(ctx, first.CurrentVersionID, report.ProfileFingerprint)
	require.NoError(t, err, "publishing another blob leaves this historical head for open to settle")
	require.NoError(t, s.Close())
	s = nil
	s, err = store.Open(ctx, dbPath)
	require.NoError(t, err)
	_, err = s.ActiveRendition(ctx, first.CurrentVersionID, report.ProfileFingerprint)
	require.ErrorIs(t, err, corestore.ErrNotFound)
}

func TestPostCutoverExtractionAppendsSearchSnapshot(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := storetest.New(t)
	for _, name := range []string{"a", "b"} {
		storetest.SeedLegacyMigrationRow(t, s, name+".txt", name+"1", peoplestore.ExtractionResult{
			Extractor: "plain-text", ExtractorVersion: 1, Status: processingstore.ExtractionOK, Text: name + "authority",
		})
	}
	_, err := s.MigrateLegacyPlainText(ctx)
	require.NoError(t, err)
	lease, err := s.AcquireLexicalGeneration(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, lease.Release()) })
	before, err := photostore.LexicalGenerationBuildIDsTx(ctx, s.DB, lease.Generation.ID)
	require.NoError(t, err)
	require.Len(t, before, 2)

	fresh := storetest.MustFile(t, s, s.RootID(), "c.txt", storetest.FakeHash("c1"), 10, "text/plain")
	extraction := peoplestore.ExtractionResult{
		BlobHash: fresh.BlobHash, Extractor: "plain-text", ExtractorVersion: 1,
		Status: processingstore.ExtractionOK, Text: "cauthority",
	}
	require.NoError(t, s.RecordExtraction(ctx, extraction))
	hits, _, err := s.SearchPage(ctx, "cauthority", 20)
	require.NoError(t, err)
	require.Len(t, hits, 1)
	assert.Equal(t, "/c.txt", hits[0].Path)
	assert.Equal(t, querystore.SearchMatchContent, hits[0].Match)
	buildIDs, err := photostore.LexicalBuildIDsTx(ctx, s.DB,
		`SELECT build_id FROM rendition_builds WHERE source_sha256=$1`, []any{fresh.BlobHash})
	require.NoError(t, err)
	require.Len(t, buildIDs, 1)
	want := append(append([]string(nil), before...), buildIDs[0])
	sort.Strings(want)
	head, err := s.ActiveLexicalGeneration(ctx)
	require.NoError(t, err)
	members, err := photostore.LexicalGenerationBuildIDsTx(ctx, s.DB, head.ID)
	require.NoError(t, err)
	assert.Equal(t, want, members)
	var count int
	require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM rendition_lexical_stream_builds`).Scan(&count))
	assert.Equal(t, len(want), count, "generations share one membership row per build")
	members, err = photostore.LexicalGenerationBuildIDsTx(ctx, s.DB, lease.Generation.ID)
	require.NoError(t, err)
	assert.Equal(t, before, members, "the reader keeps exactly its original documents")

	require.NoError(t, lease.Release())
	fresh = storetest.MustFile(t, s, s.RootID(), "d.txt", storetest.FakeHash("d1"), 10, "text/plain")
	require.NoError(t, s.RecordExtraction(ctx, peoplestore.ExtractionResult{
		BlobHash: fresh.BlobHash, Extractor: "plain-text", ExtractorVersion: 1,
		Status: processingstore.ExtractionOK, Text: "dauthority",
	}))
	head, err = s.ActiveLexicalGeneration(ctx)
	require.NoError(t, err)
	assert.Equal(t, 4, head.BuildCount)
	require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM rendition_lexical_stream_builds`).Scan(&count))
	assert.Equal(t, 4, count, "later appends keep sharing the stream")
	require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM rendition_lexical_generations
		WHERE generation_id=?`, lease.Generation.ID).Scan(&count))
	assert.Zero(t, count, "the released snapshot is collected on the next publication")
}
