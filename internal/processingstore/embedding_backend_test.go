package processingstore_test

import (
	"bytes"
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/pgstoretest"
	"go.kenn.io/docbank/internal/pgtest"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/store/pgschema"
	"go.kenn.io/docbank/internal/storetest"
)

func checkImageEmbeddingPublicationPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	s := storetest.NewPostgresQueryStore(t)
	f := storetest.SeedImageEmbeddingCatalog(t, s)
	fingerprints, err := document.CurrentPhotoQualityFingerprints()
	require.NoError(t, err)
	preview, err := s.VisualPreviewGenerationByRecipe(t.Context(), f.Node.CurrentVersionID, fingerprints.GridRecipe)
	require.NoError(t, err)
	require.Equal(t, f.Request.InputGeneration.EvidenceFingerprint, preview.Checksum)
	record, _ := f.Publish(t)
	require.Equal(t, record.ID, embeddingHeadSetIDForTest(t, f.S, f.Node.CurrentVersionID, f.Request.Profile.Fingerprint, f.Request.BindingID, document.EmbeddingInputImage))
}

func checkEmbeddingWatchReconciliationBlocksWatchOnlyAndPreservesExplicitRestore(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	_, versionID, profile, attachmentID := storetest.SeedEmbeddingCatalog(t, s)
	record := storetest.EmbeddingSetFixture(ctx, s, versionID, profile.Fingerprint,
		document.EmbeddingInputRenditionChunk, "chunk", attachmentID)
	record, err := processingstore.NormalizeEmbeddingSetRecord(record)
	require.NoError(t, err)
	binding := storetest.WorkerProfileEmbeddingBinding(t, profile, "chunk")
	watchAuth := processingstore.ProviderOperationAuthorizationRequest{
		Principal: "operator:watch-reconcile", Scope: "embedding:watch",
		ProfileFingerprint: profile.Fingerprint, DisclosureFingerprint: binding.DisclosureFingerprint,
		InputClasses: []string{processingstore.WatchRenditionChunkInputClass}, RetainedArtifactClasses: []string{"embedding_vector_set"},
	}
	ordinaryAuth := processingstore.ProviderOperationAuthorizationRequest{
		Principal: "operator:watch-reconcile", Scope: "embedding:ordinary",
		ProfileFingerprint: profile.Fingerprint, DisclosureFingerprint: binding.DisclosureFingerprint,
		InputClasses: []string{string(document.EmbeddingInputRenditionChunk)}, RetainedArtifactClasses: []string{"embedding_vector_set"},
	}
	storetest.GrantConsentFor(t, s, watchAuth)
	storetest.GrantConsentFor(t, s, ordinaryAuth)
	job, err := s.EnqueueEmbeddingJob(ctx, processingstore.EmbeddingJobRequest{
		ContentVersionID: versionID, Profile: profile, BindingID: binding.Name,
		Descriptor: record.VectorSpace.Descriptor, InputGeneration: record.InputGeneration, Authorization: watchAuth,
	})
	require.NoError(t, err)
	at := time.Now().UTC()
	claim, work, found, err := s.ClaimEmbeddingWork(ctx, job.ID, "watch-reconcile-worker", at, time.Minute,
		[]string{record.VectorSpace.Descriptor.Fingerprint})
	require.NoError(t, err)
	require.True(t, found)
	storetest.RevokeConsentFor(t, s, watchAuth)
	require.NoError(t, s.FailEmbeddingWork(ctx, claim, work, processingstore.EmbeddingFailureAuthorization,
		processingstore.EmbeddingAttemptReceipt{AttemptID: claim.AttemptID}, at))

	reconcile := func(target *store.Store, generations map[string]processingstore.EmbeddingInputGenerationRecord) int {
		t.Helper()
		result, reconcileErr := target.ReconcileEmbeddingJobs(ctx, processingstore.EmbeddingReconcileRequest{
			Mutate: storetest.EmbeddingTestMutation, At: time.Now().UTC(), Limit: 100,
			DescriptorFingerprints: []string{record.VectorSpace.Descriptor.Fingerprint},
			HydrateGeneration: func(_ context.Context, generation processingstore.EmbeddingInputGenerationRecord) (processingstore.EmbeddingInputGenerationRecord, error) {
				full, ok := generations[generation.ID]
				if !ok {
					return processingstore.EmbeddingInputGenerationRecord{}, corestore.ErrNotFound
				}
				return processingstore.HydrateEmbeddingInputGeneration(generation, full.GenerationJSON, full.EvidenceJSON)
			},
		})
		require.NoError(t, reconcileErr)
		return result.Enqueued
	}
	generations := map[string]processingstore.EmbeddingInputGenerationRecord{record.InputGeneration.ID: record.InputGeneration}

	require.Zero(t, reconcile(s, generations), "revoked watch work must not recover under active ordinary consent")
	storetest.GrantConsentFor(t, s, watchAuth)
	require.Zero(t, reconcile(s, generations), "watch-only work stays with the watch backfill lane rather than global reconciliation")

	// Seed a second watch-only generation alongside an explicit request on the
	// first watch-origin generation, then verify backup/restore preserves
	// explicit recovery under ordinary consent without leaking watch-only work.
	var secondVersion, buildID string
	require.NoError(t, s.DB.QueryRowContext(ctx,
		`SELECT version_id FROM content_versions WHERE version_id<>$1 AND blob_hash=$2 ORDER BY version_id LIMIT 1`,
		versionID, storetest.CatalogSourceHash).Scan(&secondVersion))
	require.NoError(t, s.DB.QueryRowContext(ctx,
		`SELECT build_id FROM rendition_attachments WHERE attachment_id=$1`, attachmentID).Scan(&buildID))
	secondAttachment := storetest.TestSHA256([]byte("watch-reconcile-second-attachment"))
	require.NoError(t, storetest.PublishRenditionForTest(t, s, processingstore.RenditionAttachmentRecord{
		ID: secondAttachment, VaultID: s.VaultID(), ContentVersionID: secondVersion,
		BuildID: buildID, Profile: profile, AttachedAt: storetest.EmbeddingCatalogTime,
	}, storetest.EmbeddingCatalogTime, storetest.TestSHA256([]byte("watch-reconcile-second-lexical"))))
	watchOnly := storetest.EmbeddingSetFixture(ctx, s, secondVersion, profile.Fingerprint,
		document.EmbeddingInputRenditionChunk, "chunk", secondAttachment)
	watchOnly, err = processingstore.NormalizeEmbeddingSetRecord(watchOnly)
	require.NoError(t, err)
	generations[watchOnly.InputGeneration.ID] = watchOnly.InputGeneration
	_, err = s.EnqueueEmbeddingJob(ctx, processingstore.EmbeddingJobRequest{
		ContentVersionID: secondVersion, Profile: profile, BindingID: binding.Name,
		Descriptor: watchOnly.VectorSpace.Descriptor, InputGeneration: watchOnly.InputGeneration, Authorization: watchAuth,
	})
	require.NoError(t, err)
	_, err = s.EnqueueEmbeddingJob(ctx, processingstore.EmbeddingJobRequest{
		ContentVersionID: versionID, Profile: profile, BindingID: binding.Name,
		Descriptor: record.VectorSpace.Descriptor, InputGeneration: record.InputGeneration, Authorization: ordinaryAuth,
	})
	require.NoError(t, err)

	exported := storetest.ExportMetadata(t, s)
	var restored *store.Store
	if s.PostgresSchema != "" {
		setup, owner, login := storetest.NewTemplateDatabase(t)
		cfg := pgschema.Config{Schema: s.PostgresSchema, SchemaOwner: owner}
		release := pgtest.ReserveSchemaInstall(t)
		importErr := store.ImportPostgresMetadata(ctx, setup, cfg, bytes.NewReader(exported))
		release()
		require.NoError(t, importErr)
		restored = storetest.OpenPostgresStore(t, owner, login)
	} else {
		restored = open(t)
		require.NoError(t, restored.ImportMetadata(ctx, bytes.NewReader(exported)))
	}
	require.NoError(t, restored.ValidateMetadata(ctx))
	storetest.GrantConsentFor(t, restored, ordinaryAuth)
	require.Equal(t, 1, reconcile(restored, generations),
		"restored explicit request on a watch-origin generation must recover under ordinary consent without recovering watch-only work")
	explicitJobs, err := restored.EmbeddingJobsForVersionProfile(ctx, versionID, profile.Fingerprint)
	require.NoError(t, err)
	require.Len(t, explicitJobs, 1)
	watchOnlyJobs, err := restored.EmbeddingJobsForVersionProfile(ctx, secondVersion, profile.Fingerprint)
	require.NoError(t, err)
	require.Empty(t, watchOnlyJobs, "watch-only generation must stay blocked from ordinary consent recovery after restore")
}

func checkEmbeddingPublicationPostgres(t *testing.T) {
	t.Helper()
	for _, name := range []string{"optional", "chunk"} {
		t.Run(name, func(t *testing.T) {
			setup, owner, login := storetest.NewTemplateDatabase(t)
			s, version, profile, attachment := storetest.SeedEmbeddingCatalog(t, storetest.OpenPostgresStore(t, owner, login))
			ctx := t.Context()
			binding := storetest.WorkerProfileEmbeddingBinding(t, profile, name)
			if binding.InputKind == document.EmbeddingInputOriginalFile {
				attachment = ""
			}
			record := storetest.EmbeddingSetFixture(ctx, s, version, profile.Fingerprint, binding.InputKind, name, attachment)
			var err error
			record, err = processingstore.NormalizeEmbeddingSetRecord(record)
			require.NoError(t, err)
			consent := grantEmbeddingConsent(t, s, profile, binding, "operator:publication")
			job, err := s.EnqueueEmbeddingJob(ctx, processingstore.EmbeddingJobRequest{ContentVersionID: version, Profile: profile,
				BindingID: name, Descriptor: record.VectorSpace.Descriptor, InputGeneration: record.InputGeneration, Authorization: consent})
			require.NoError(t, err)
			at := time.Now().UTC()
			claim, work, found, err := s.ClaimEmbeddingWork(ctx, job.ID, "publication-worker", at, time.Minute, []string{record.VectorSpace.Descriptor.Fingerprint})
			require.NoError(t, err)
			require.True(t, found)
			prior, fence, err := s.BeginEmbeddingProviderEgress(ctx, claim, work, nil, at)
			require.NoError(t, err)
			fence.Close()
			var role string
			require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT current_user`).Scan(&role))
			role = pgx.Identifier{role}.Sanitize()
			// Fail after inserting the vector set, before its row manifest is complete.
			_, err = setup.ExecContext(ctx, "REVOKE INSERT ON documents.embedding_vector_rows FROM "+role)
			require.NoError(t, err)
			require.ErrorContains(t, s.StageEmbeddingSetWithLease(ctx, record, claim.AttemptID, claim.Epoch, at), "permission denied")
			var sets int
			require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM embedding_vector_sets`).Scan(&sets))
			require.Zero(t, sets)
			_, err = setup.ExecContext(ctx, "GRANT INSERT ON documents.embedding_vector_rows TO "+role)
			require.NoError(t, err)
			require.NoError(t, s.StageEmbeddingSetWithLease(ctx, record, claim.AttemptID, claim.Epoch, at))
			head := processingstore.EmbeddingHeadRecord{Key: processingstore.EmbeddingHeadKey{ContentVersionID: version, BindingID: name, InputKind: binding.InputKind}, SetID: record.ID,
				VectorSpaceID: work.VectorSpaceID, ProcessingProfileFingerprint: profile.Fingerprint,
				PublishedAt: at.Format(corestore.TimestampLayout), FencingToken: claim.Epoch}
			// Completion follows head publication; losing its grant must roll back both.
			err = pgstoretest.RevokeColumnUpdates(ctx, setup, role, "embedding_jobs", "state")
			require.NoError(t, err)
			receipt := processingstore.EmbeddingAttemptReceipt{AttemptID: job.ID}
			require.ErrorContains(t, s.PublishEmbeddingWork(ctx, claim, work, head, prior, receipt, at), "permission denied")
			var heads int
			require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM embedding_heads`).Scan(&heads))
			require.Zero(t, heads)
			status, err := s.EmbeddingJobByID(ctx, job.ID)
			require.NoError(t, err)
			require.Equal(t, "running", status.State)
			_, err = setup.ExecContext(ctx, "GRANT UPDATE ON documents.embedding_jobs TO "+role)
			require.NoError(t, err)
			require.NoError(t, s.PublishEmbeddingWork(ctx, claim, work, head, prior, receipt, at))
			status, err = s.EmbeddingJobByID(ctx, job.ID)
			require.NoError(t, err)
			require.Equal(t, "completed", status.State)
			require.Equal(t, record.ID, embeddingHeadSetIDForTest(t, s, version, profile.Fingerprint, name, binding.InputKind))
			statuses, err := s.EmbeddingJobsForVersionProfileConsentSet(ctx, version, profile.Fingerprint, prior.GrantID)
			require.NoError(t, err)
			require.Equal(t, []processingstore.EmbeddingJobStatus{status}, statuses)
			var active bool
			require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT active FROM current_rendition_roots WHERE root_id=$1`, job.ID).Scan(&active))
			require.False(t, active)
			storetest.CheckRetentionMetadata(t, s)
		})
	}
}

func checkEmbeddingCoverageSnapshotPostgres(t *testing.T) {
	t.Helper()
	s, version, profile, _ := storetest.SeedEmbeddingCatalog(t, storetest.NewPostgresQueryStore(t))
	ctx := t.Context()
	record := storetest.EmbeddingSetFixture(ctx, s, version, profile.Fingerprint, document.EmbeddingInputOriginalFile, "optional", "")
	require.NoError(t, s.StageEmbeddingSet(ctx, record))
	require.NoError(t, s.PublishEmbeddingHead(ctx, processingstore.EmbeddingHeadRecord{Key: processingstore.EmbeddingHeadKey{ContentVersionID: version, BindingID: record.BindingID, InputKind: record.InputKind},
		SetID: record.ID, VectorSpaceID: record.VectorSpace.ID, ProcessingProfileFingerprint: profile.Fingerprint, PublishedAt: storetest.EmbeddingCatalogTime, FencingToken: 1}))
	scope := processingstore.ProcessingCoverageScope{ContentVersionIDs: []string{version}, ProcessingProfileFingerprint: profile.Fingerprint, Bindings: []processingstore.ProcessingCoverageBinding{{BindingID: "optional"}}}
	before, err := s.ProcessingCoverage(ctx, scope)
	require.NoError(t, err)
	require.Equal(t, 1, before.Embeddings[0].Complete)
	conn, err := s.DB.Conn(ctx)
	require.NoError(t, err)
	var config *pgx.ConnConfig
	err = conn.Raw(func(raw any) error {
		pg, ok := raw.(interface{ Conn() *pgx.Conn })
		if !ok {
			return fmt.Errorf("unexpected PostgreSQL connection %T", raw)
		}
		config = pg.Conn().Config().Copy()
		return nil
	})
	require.NoError(t, conn.Close())
	require.NoError(t, err)
	var purged bool
	var purgeErr error
	config.Tracer = &storetest.AfterFirstSelect{Run: func() {
		_, purgeErr = s.PurgeDerivatives(ctx, processingstore.PurgeRequest{All: true})
		purged = true
	}}
	db := stdlib.OpenDB(*config)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	reader := store.New(&corestore.Core{DB: db, Root: s.Root, Vault: s.Vault, PostgresSchema: s.PostgresSchema})
	during, err := reader.ProcessingCoverage(ctx, scope)
	require.NoError(t, purgeErr)
	require.True(t, purged)
	require.NoError(t, err)
	require.Equal(t, before, during)
	after, err := s.ProcessingCoverage(ctx, scope)
	require.NoError(t, err)
	require.Equal(t, 0, after.Embeddings[0].Complete)
	require.Equal(t, 1, after.Embeddings[0].Unavailable)
}
