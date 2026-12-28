package store_test

import (
	"testing"

	"uuid"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/bundle"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

func checkDerivativeCleanupPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	t.Run("complete manifest", func(t *testing.T) {
		t.Parallel()
		checkPurgeDerivativesRemovesCompleteLiveManifestButNeverOriginal(t, true)
	})
	t.Run("worker fencing", func(t *testing.T) {
		t.Parallel()
		checkPurgeDerivativesRetainsActiveWorkerThenCollectsExpiredFence(t, true)
	})
}

func checkDerivativeSharedLegacyPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	source := storetest.New(t)
	ctx := t.Context()
	const text = "shared retained text"
	hash := storetest.FakeHash("1c")
	first := storetest.MustFile(t, source, source.RootID(), "first.txt", hash, int64(len(text)), "text/plain")
	second := storetest.MustFile(t, source, source.RootID(), "second.txt", hash, int64(len(text)), "text/plain")
	require.NoError(t, source.RecordExtraction(ctx, peoplestore.ExtractionResult{BlobHash: hash, Extractor: processingstore.LegacyPlainTextExtractor, ExtractorVersion: processingstore.LegacyPlainTextExtractorVersion, Status: processingstore.ExtractionOK, Text: text}))
	target, _ := storetest.CopyRetentionStore(t, source)
	for _, s := range []*store.Store{source, target} {
		report, err := s.PurgeDerivatives(ctx, processingstore.PurgeRequest{ContentVersionIDs: []string{first.CurrentVersionID}})
		require.NoError(t, err)
		require.Zero(t, report.RemovedLegacyCacheRows)
		var version string
		require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT version_id FROM text_searchable_versions`).Scan(&version))
		require.Equal(t, second.CurrentVersionID, version)
		report, err = s.PurgeDerivatives(ctx, processingstore.PurgeRequest{ContentVersionIDs: []string{second.CurrentVersionID}})
		require.NoError(t, err)
		require.Equal(t, 1, report.RemovedLegacyCacheRows)
		var cache, eligibility, originals int
		require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM extracted_text),(SELECT COUNT(*) FROM text_searchable_versions),(SELECT COUNT(*) FROM content_versions)`).Scan(&cache, &eligibility, &originals))
		require.Equal(t, []int{0, 0, 2}, []int{cache, eligibility, originals})
		storetest.CheckRetentionMetadata(t, s)
	}
}

func checkDerivativeEmbeddingRootsPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	source, version, profile, attachment := storetest.NewEmbeddingCatalogFixture(t)
	ctx := t.Context()
	chunk := storetest.EmbeddingSetFixture(t.Context(), source, version, profile.Fingerprint, document.EmbeddingInputRenditionChunk, "chunk", attachment)
	direct := storetest.EmbeddingSetFixture(t.Context(), source, version, profile.Fingerprint, document.EmbeddingInputOriginalFile, "optional", "")
	for _, record := range []processingstore.EmbeddingSetRecord{chunk, direct} {
		require.NoError(t, source.StageEmbeddingSet(ctx, record))
		require.NoError(t, source.PublishEmbeddingHead(ctx, processingstore.EmbeddingHeadRecord{FencingToken: 1, Key: processingstore.EmbeddingHeadKey{ContentVersionID: version, BindingID: record.BindingID, InputKind: record.InputKind}, SetID: record.ID, VectorSpaceID: record.VectorSpace.ID, ProcessingProfileFingerprint: profile.Fingerprint, PublishedAt: storetest.EmbeddingCatalogTime}))
	}
	root := processingstore.CurrentRenditionRoot{ID: "reader", Kind: processingstore.RenditionRootReaderLease, TargetKind: processingstore.RenditionRootEmbeddingSet, TargetID: chunk.ID, FencingToken: 1, RecordedAt: storetest.EmbeddingCatalogTime, ExpiresAt: "2099-08-25T10:00:00.000000000Z"}
	require.NoError(t, source.PutCurrentRenditionRoot(ctx, root))
	target, _ := storetest.CopyRetentionStore(t, source)
	before, err := source.DerivativePurgeFingerprint(ctx, processingstore.PurgeRequest{All: true})
	require.NoError(t, err)
	for _, s := range []*store.Store{source, target} {
		fingerprint, err := s.DerivativePurgeFingerprint(ctx, processingstore.PurgeRequest{All: true})
		require.NoError(t, err)
		require.Equal(t, before, fingerprint)
		report, err := s.PurgeDerivatives(ctx, processingstore.PurgeRequest{AttachmentIDs: []string{attachment}})
		require.NoError(t, err)
		require.Equal(t, 1, report.RemovedEmbeddingHeads)
		require.Zero(t, report.RemovedEmbeddingSets)
		require.Zero(t, report.RemovedAttachments)
		var sets, heads int
		require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM embedding_sets),(SELECT COUNT(*) FROM embedding_heads)`).Scan(&sets, &heads))
		require.Equal(t, []int{2, 1}, []int{sets, heads})
		storetest.CheckRetentionMetadata(t, s)
		released, err := s.ReleaseCurrentRenditionRoot(ctx, root.ID, root.FencingToken)
		require.NoError(t, err)
		require.True(t, released)
		plan, err := s.DerivativeGCPlan(ctx)
		require.NoError(t, err)
		require.Len(t, plan.EmbeddingSets, 1)
		require.Equal(t, chunk.ID, plan.EmbeddingSets[0].SetID)
		report, err = s.PurgeDerivatives(ctx, processingstore.PurgeRequest{AttachmentIDs: []string{attachment}})
		require.NoError(t, err)
		require.Equal(t, 1, report.RemovedEmbeddingSets)
		require.Equal(t, 1, report.RemovedEmbeddingInputGenerations)
		require.Equal(t, 1, report.RemovedEmbeddingVectorSets)
		require.Contains(t, report.PhysicalDerivativeBlobsPendingGC, chunk.VectorSet.PayloadBlobHash)
		require.NotContains(t, report.PhysicalDerivativeBlobsPendingGC, direct.VectorSet.PayloadBlobHash)
		require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM embedding_sets),(SELECT COUNT(*) FROM embedding_heads)`).Scan(&sets, &heads))
		require.Equal(t, []int{1, 1}, []int{sets, heads})
		require.NoError(t, s.AuthorizeEmbeddingRebuild(ctx, processingstore.EmbeddingRebuildAuthorization{
			Key:                          processingstore.EmbeddingHeadKey{ContentVersionID: version, BindingID: chunk.BindingID, InputKind: chunk.InputKind},
			ProcessingProfileFingerprint: profile.Fingerprint, SetID: storetest.FakeHash("f3"), AuthorizedAt: "2099-08-25T10:00:00.000000000Z",
		}))
		var authorized int
		require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM derivative_purge_suppressions WHERE active=0 AND superseding_build_id=$1`, storetest.FakeHash("f3")).Scan(&authorized))
		require.Equal(t, 1, authorized)
		storetest.CheckRetentionMetadata(t, s)
	}
}

func checkDerivativeLexicalReplacementPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	source, versions := storetest.NewRenditionCatalogFixture(t)
	ctx := t.Context()
	profile := storetest.CatalogProcessingProfile(t, false)
	first := storetest.LexicalSearchBuild(source, profile, storetest.CatalogBuildID, "removed text")
	require.NoError(t, source.StageRenditionBuild(ctx, first))
	initial, err := source.StageLexicalGeneration(ctx, storetest.FakeHash("bd"))
	require.NoError(t, err)
	require.NoError(t, source.PublishRenditionAndLexicalHeads(ctx, processingstore.RenditionAttachmentRecord{ID: storetest.CatalogAttachmentFirst, VaultID: source.VaultID(), ContentVersionID: versions[0], BuildID: first.ID, Profile: profile, AttachedAt: "2026-08-23T13:20:00.000000000Z"}, corestore.RenditionHeadRecord{ContentVersionID: versions[0], ProcessingProfileFingerprint: profile.Fingerprint, AttachmentID: storetest.CatalogAttachmentFirst, PublishedAt: "2026-08-23T13:21:00.000000000Z"}, initial.ID))
	// This staged build has no index rows yet. Replacement must index it as well as preserve its manifest.
	second, _ := storetest.LexicalSearchReplacementBuild(t, source, profile, storetest.FakeHash("bc"), "retained text")
	require.NoError(t, source.StageRenditionBuild(ctx, second))
	target, _ := storetest.CopyRetentionStore(t, source)
	request := processingstore.PurgeRequest{BuildIDs: []string{first.ID}}
	before, err := source.DerivativePurgeFingerprint(ctx, request)
	require.NoError(t, err)
	for _, s := range []*store.Store{source, target} {
		fingerprint, err := s.DerivativePurgeFingerprint(ctx, request)
		require.NoError(t, err)
		require.Equal(t, before, fingerprint)
		report, err := s.PurgeDerivatives(ctx, processingstore.PurgeRequest{BuildIDs: []string{first.ID}})
		require.NoError(t, err)
		require.Equal(t, 1, report.RemovedBuilds)
		active, err := s.ActiveLexicalGeneration(ctx)
		require.NoError(t, err)
		require.NotEqual(t, initial.ID, active.ID)
		require.Equal(t, 1, active.BuildCount)
		var build, text string
		require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT gb.build_id,i.text FROM rendition_lexical_generation_builds gb JOIN rendition_lexical_index i ON i.build_id=gb.build_id WHERE gb.generation_id=$1`, active.ID).Scan(&build, &text))
		require.Equal(t, second.ID, build)
		require.Equal(t, "retained text", text)
		after, err := s.DerivativePurgeFingerprint(ctx, request)
		require.NoError(t, err)
		require.NotEqual(t, before, after)
		storetest.CheckRetentionMetadata(t, s)
	}
}

func checkDerivativeAuditRollbackPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	source, versions := storetest.NewRenditionCatalogFixture(t)
	ctx := t.Context()
	profile := storetest.CatalogProcessingProfile(t, false)
	build := storetest.CatalogRenditionBuild(source, profile)
	require.NoError(t, source.StageRenditionBuild(ctx, build))
	require.NoError(t, storetest.PublishAttachmentForTest(t, source, processingstore.RenditionAttachmentRecord{ID: storetest.CatalogAttachmentFirst, VaultID: source.VaultID(), ContentVersionID: versions[0], BuildID: build.ID, Profile: profile, AttachedAt: build.CompletedAt}))
	storetest.SeedInitialAuditAuthority(t, source, source.RootID())
	s, setup := storetest.CopyRetentionStore(t, source)
	var role string
	require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT current_user`).Scan(&role))
	quotedRole := pgx.Identifier{role}.Sanitize()
	before, err := s.AuditStatus(ctx, nil)
	require.NoError(t, err)
	_, err = setup.ExecContext(ctx, `REVOKE INSERT ON documents.derivative_blob_purge_pending FROM `+quotedRole)
	require.NoError(t, err)
	report, err := s.PurgeDerivatives(ctx, processingstore.PurgeRequest{All: true})
	require.ErrorContains(t, err, "persisting derivative blob purge target")
	require.Empty(t, report)
	var heads, builds, suppressions int
	require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM rendition_heads),(SELECT COUNT(*) FROM rendition_builds),(SELECT COUNT(*) FROM derivative_purge_suppressions)`).Scan(&heads, &builds, &suppressions))
	require.Equal(t, []int{1, 1, 0}, []int{heads, builds, suppressions})
	after, err := s.AuditStatus(ctx, nil)
	require.NoError(t, err)
	require.Equal(t, before, after)
	_, err = setup.ExecContext(ctx, `GRANT INSERT ON documents.derivative_blob_purge_pending TO `+quotedRole)
	require.NoError(t, err)
	report, err = s.PurgeDerivatives(ctx, processingstore.PurgeRequest{All: true})
	require.NoError(t, err)
	require.Equal(t, 1, report.RemovedBuilds)
	storetest.CheckRetentionMetadata(t, s)
	after, err = s.AuditStatus(ctx, nil)
	require.NoError(t, err)
	require.NotEqual(t, before, after)
	_, err = s.PurgeDerivatives(ctx, processingstore.PurgeRequest{All: true})
	require.NoError(t, err)
	replay, err := s.AuditStatus(ctx, nil)
	require.NoError(t, err)
	require.Equal(t, after, replay)
	authorization := processingstore.DerivativeRebuildAuthorization{SourceSHA256: build.SourceSHA256, PurgedBuildID: build.ID, SupersedingBuildID: storetest.FakeHash("8e"), AuthorizedAt: "2026-08-23T16:20:00.000000000Z"}
	require.NoError(t, s.AuthorizeDerivativeRebuild(ctx, authorization))
	require.NoError(t, s.AuthorizeDerivativeRebuild(ctx, authorization))
	storetest.CheckRetentionMetadata(t, s)
}

func checkDerivativeEmailRetentionPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	source := storetest.New(t)
	ctx := t.Context()
	retained := storetest.NewEmailFixture(t, source, "retained.eml")
	view, err := source.PublishEmailGeneration(ctx, retained.Publication)
	require.NoError(t, err)
	receipt, err := source.PublishEmailDocuments(ctx, storetest.AttachmentRequest(t, source, view, "retain-inventory"))
	require.NoError(t, err)
	other := storetest.NewEmailSourceFixture(t, source, "other.eml", "Subject: Other\r\n\r\nOther body")
	otherView, err := source.PublishEmailGeneration(ctx, other.Publication)
	require.NoError(t, err)
	pending := storetest.MustFile(t, source, source.RootID(), "pending.eml", otherView.Version.BlobHash, otherView.Version.Size, "message/rfc822")
	target, _ := storetest.CopyRetentionStore(t, source)
	for _, s := range []*store.Store{source, target} {
		_, err := s.PurgeDerivatives(ctx, processingstore.PurgeRequest{ContentVersionIDs: []string{view.Version.ID}})
		require.ErrorIs(t, err, processingstore.ErrEmailDocumentConflict)
		require.ErrorContains(t, err, receipt.OperationID)
		report, err := s.PurgeDerivatives(ctx, processingstore.PurgeRequest{ContentVersionIDs: []string{pending.CurrentVersionID}})
		require.NoError(t, err)
		require.Zero(t, report.RemovedEmailGenerations, "a pending sibling must not remove the shared inventory")
		report, err = s.PurgeDerivatives(ctx, processingstore.PurgeRequest{All: true})
		require.NoError(t, err)
		require.Equal(t, 1, report.RemovedEmailAttachments)
		require.Equal(t, 1, report.RemovedEmailGenerations)
		require.Equal(t, len(other.Publication.Artifacts), report.RemovedEmailPartArtifacts)
		var retainedGeneration string
		require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT generation_id FROM email_generations`).Scan(&retainedGeneration))
		require.Equal(t, view.Generation.ID, retainedGeneration)
		for _, version := range []corestore.ContentVersion{view.Version, otherView.Version, {ID: pending.CurrentVersionID, BlobHash: pending.BlobHash}} {
			suppressed, err := photostore.EmailInventorySuppressed(ctx, s.DB, version)
			require.NoError(t, err)
			require.Equal(t, version.ID != view.Version.ID, suppressed)
			_, err = s.ContentVersionByID(ctx, version.ID)
			require.NoError(t, err, "purging derived email data preserves the original")
		}
		storetest.CheckRetentionMetadata(t, s)
	}
}

func checkDerivativeExportRetentionPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	source, versions := storetest.NewRenditionCatalogFixture(t)
	ctx := t.Context()
	profile := storetest.CatalogProcessingProfile(t, false)
	build := storetest.CatalogRenditionBuild(source, profile)
	require.NoError(t, source.StageRenditionBuild(ctx, build))
	require.NoError(t, storetest.PublishRenditionForTest(t, source, processingstore.RenditionAttachmentRecord{ID: storetest.CatalogAttachmentFirst, VaultID: source.VaultID(), ContentVersionID: versions[0], BuildID: build.ID, Profile: profile, AttachedAt: corestore.NowRFC3339()}, corestore.NowRFC3339(), storetest.FakeHash("d4")))
	node := storetest.MustNodeAt(t, source, "/synthetic-source-a.pdf")
	frozen, err := source.CreateExportSource(ctx, "owner", bundle.SourceRequest{OperationID: uuid.New().String(), Kind: "nodes", NodeIDs: []int64{node.ID}}, nil)
	require.NoError(t, err)
	_, err = source.CreateExportPlan(ctx, "owner", bundle.PlanRequest{OperationID: uuid.New().String(), SourceID: frozen.ID, MemberHash: frozen.MemberHash, Roles: []bundle.RolePolicy{{Role: "text"}}})
	require.NoError(t, err)
	s, _ := storetest.CopyRetentionStore(t, source)
	for _, request := range []processingstore.PurgeRequest{{All: true}, {ContentVersionIDs: []string{versions[0]}}, {AttachmentIDs: []string{storetest.CatalogAttachmentFirst}}, {BuildIDs: []string{build.ID}}} {
		report, err := s.PurgeDerivatives(ctx, request)
		require.ErrorIs(t, err, bundle.ErrRetained)
		require.Empty(t, report)
	}
	var heads, builds int
	require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM rendition_heads),(SELECT COUNT(*) FROM rendition_builds)`).Scan(&heads, &builds))
	require.Equal(t, []int{1, 1}, []int{heads, builds})
	storetest.CheckRetentionMetadata(t, s)
}

func checkDerivativePlanSnapshotPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	source, _ := storetest.NewRenditionCatalogFixture(t)
	ctx := t.Context()
	build := storetest.CatalogRenditionBuild(source, storetest.CatalogProcessingProfile(t, false))
	require.NoError(t, source.StageRenditionBuild(ctx, build))
	generation, err := source.StageLexicalGeneration(ctx, storetest.FakeHash("e3"))
	require.NoError(t, err)
	root := processingstore.CurrentRenditionRoot{ID: "snapshot-reader", Kind: processingstore.RenditionRootReaderLease, TargetKind: processingstore.RenditionRootLexicalGeneration, TargetID: generation.ID, FencingToken: 1, RecordedAt: storetest.EmbeddingCatalogTime, ExpiresAt: "2099-08-25T10:00:00.000000000Z"}
	require.NoError(t, source.PutCurrentRenditionRoot(ctx, root))
	s, _ := storetest.CopyRetentionStore(t, source)
	conn, err := s.DB.Conn(ctx)
	require.NoError(t, err)
	var config *pgx.ConnConfig
	err = conn.Raw(func(c any) error {
		pgConn, ok := c.(interface{ Conn() *pgx.Conn })
		require.True(t, ok)
		config = pgConn.Conn().Config().Copy()
		return nil
	})
	require.NoError(t, err)
	require.NoError(t, conn.Close())
	// Commit a real root release between the plan's build and generation reads.
	var released bool
	var releaseErr error
	config.Tracer = &storetest.AfterFirstSelect{Run: func() {
		released, releaseErr = s.ReleaseCurrentRenditionRoot(ctx, root.ID, root.FencingToken)
	}}
	readDB := stdlib.OpenDB(*config)
	t.Cleanup(func() { require.NoError(t, readDB.Close()) })
	reader := store.New(&corestore.Core{DB: readDB, PostgresSchema: s.PostgresSchema})
	plan, err := reader.DerivativeGCPlan(ctx)
	require.NoError(t, err)
	require.NoError(t, releaseErr)
	require.True(t, released)
	require.Empty(t, plan.Builds)
	require.Empty(t, plan.LexicalGenerations)
	plan, err = s.DerivativeGCPlan(ctx)
	require.NoError(t, err)
	require.Len(t, plan.Builds, 1)
	require.Equal(t, build.ID, plan.Builds[0].BuildID)
	require.Equal(t, []string{generation.ID}, plan.LexicalGenerations)
}
