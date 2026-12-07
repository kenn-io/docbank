package store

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
	"go.kenn.io/docbank/internal/pgstoretest"
	"go.kenn.io/docbank/internal/pgtest"
	"go.kenn.io/docbank/internal/store/pgschema"
)

func checkImageEmbeddingPublicationPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	s := newPostgresQueryStore(t)
	f := seedImageEmbeddingCatalog(t, s)
	fingerprints, err := document.CurrentPhotoQualityFingerprints()
	require.NoError(t, err)
	preview, err := s.VisualPreviewGenerationByRecipe(t.Context(), f.node.CurrentVersionID, fingerprints.GridRecipe)
	require.NoError(t, err)
	require.Equal(t, f.request.InputGeneration.EvidenceFingerprint, preview.Checksum)
	record, _ := f.publish(t)
	require.Equal(t, record.ID, embeddingHeadSetIDForTest(t, f.s, f.node.CurrentVersionID, f.request.Profile.Fingerprint, f.request.BindingID, document.EmbeddingInputImage))
}

func checkEmbeddingWatchReconciliationBlocksWatchOnlyAndPreservesExplicitRestore(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	_, versionID, profile, attachmentID := seedEmbeddingCatalog(t, s)
	record := embeddingSetFixture(ctx, s, versionID, profile.Fingerprint,
		document.EmbeddingInputRenditionChunk, "chunk", attachmentID)
	record, err := normalizeEmbeddingSetRecord(record)
	require.NoError(t, err)
	binding := workerProfileEmbeddingBinding(t, profile, "chunk")
	watchAuth := ProviderOperationAuthorizationRequest{
		Principal: "operator:watch-reconcile", Scope: "embedding:watch",
		ProfileFingerprint: profile.Fingerprint, DisclosureFingerprint: binding.DisclosureFingerprint,
		InputClasses: []string{WatchRenditionChunkInputClass}, RetainedArtifactClasses: []string{"embedding_vector_set"},
	}
	ordinaryAuth := ProviderOperationAuthorizationRequest{
		Principal: "operator:watch-reconcile", Scope: "embedding:ordinary",
		ProfileFingerprint: profile.Fingerprint, DisclosureFingerprint: binding.DisclosureFingerprint,
		InputClasses: []string{string(document.EmbeddingInputRenditionChunk)}, RetainedArtifactClasses: []string{"embedding_vector_set"},
	}
	_, err = s.GrantConsent(ctx, grantRequestForAuthorization(watchAuth, nil))
	require.NoError(t, err)
	_, err = s.GrantConsent(ctx, grantRequestForAuthorization(ordinaryAuth, nil))
	require.NoError(t, err)
	job, err := s.EnqueueEmbeddingJob(ctx, EmbeddingJobRequest{
		ContentVersionID: versionID, Profile: profile, BindingID: binding.Name,
		Descriptor: record.VectorSpace.Descriptor, InputGeneration: record.InputGeneration, Authorization: watchAuth,
	})
	require.NoError(t, err)
	at := time.Now().UTC()
	claim, work, found, err := s.ClaimEmbeddingWork(ctx, job.ID, "watch-reconcile-worker", at, time.Minute,
		[]string{record.VectorSpace.Descriptor.Fingerprint})
	require.NoError(t, err)
	require.True(t, found)
	_, err = s.RevokeConsent(ctx, ProcessingConsentRevocationRequest{
		Principal: watchAuth.Principal, Scope: watchAuth.Scope,
	})
	require.NoError(t, err)
	require.NoError(t, s.FailEmbeddingWork(ctx, claim, work, EmbeddingFailureAuthorization,
		EmbeddingAttemptReceipt{AttemptID: claim.AttemptID}, at))

	reconcile := func(target *Store, generations map[string]EmbeddingInputGenerationRecord) int {
		t.Helper()
		result, reconcileErr := target.ReconcileEmbeddingJobs(ctx, EmbeddingReconcileRequest{
			Mutate: embeddingTestMutation, At: time.Now().UTC(), Limit: 100,
			DescriptorFingerprints: []string{record.VectorSpace.Descriptor.Fingerprint},
			HydrateGeneration: func(_ context.Context, generation EmbeddingInputGenerationRecord) (EmbeddingInputGenerationRecord, error) {
				full, ok := generations[generation.ID]
				if !ok {
					return EmbeddingInputGenerationRecord{}, ErrNotFound
				}
				return HydrateEmbeddingInputGeneration(generation, full.GenerationJSON, full.EvidenceJSON)
			},
		})
		require.NoError(t, reconcileErr)
		return result.Enqueued
	}
	generations := map[string]EmbeddingInputGenerationRecord{record.InputGeneration.ID: record.InputGeneration}

	require.Zero(t, reconcile(s, generations), "revoked watch work must not recover under active ordinary consent")
	_, err = s.GrantConsent(ctx, grantRequestForAuthorization(watchAuth, nil))
	require.NoError(t, err)
	require.Zero(t, reconcile(s, generations), "watch-only work stays with the watch backfill lane rather than global reconciliation")

	// Seed a second watch-only generation alongside an explicit request on the
	// first watch-origin generation, then verify backup/restore preserves
	// explicit recovery under ordinary consent without leaking watch-only work.
	var secondVersion, buildID string
	require.NoError(t, s.db.QueryRowContext(ctx,
		`SELECT version_id FROM content_versions WHERE version_id<>$1 AND blob_hash=$2 ORDER BY version_id LIMIT 1`,
		versionID, catalogSourceHash).Scan(&secondVersion))
	require.NoError(t, s.db.QueryRowContext(ctx,
		`SELECT build_id FROM rendition_attachments WHERE attachment_id=$1`, attachmentID).Scan(&buildID))
	secondAttachment := testSHA256([]byte("watch-reconcile-second-attachment"))
	require.NoError(t, publishRenditionForTest(t, s, RenditionAttachmentRecord{
		ID: secondAttachment, VaultID: s.VaultID(), ContentVersionID: secondVersion,
		BuildID: buildID, Profile: profile, AttachedAt: embeddingCatalogTime,
	}, embeddingCatalogTime, testSHA256([]byte("watch-reconcile-second-lexical"))))
	watchOnly := embeddingSetFixture(ctx, s, secondVersion, profile.Fingerprint,
		document.EmbeddingInputRenditionChunk, "chunk", secondAttachment)
	watchOnly, err = normalizeEmbeddingSetRecord(watchOnly)
	require.NoError(t, err)
	generations[watchOnly.InputGeneration.ID] = watchOnly.InputGeneration
	_, err = s.EnqueueEmbeddingJob(ctx, EmbeddingJobRequest{
		ContentVersionID: secondVersion, Profile: profile, BindingID: binding.Name,
		Descriptor: watchOnly.VectorSpace.Descriptor, InputGeneration: watchOnly.InputGeneration, Authorization: watchAuth,
	})
	require.NoError(t, err)
	_, err = s.EnqueueEmbeddingJob(ctx, EmbeddingJobRequest{
		ContentVersionID: versionID, Profile: profile, BindingID: binding.Name,
		Descriptor: record.VectorSpace.Descriptor, InputGeneration: record.InputGeneration, Authorization: ordinaryAuth,
	})
	require.NoError(t, err)

	var exported bytes.Buffer
	require.NoError(t, s.ExportMetadata(ctx, &exported))
	var restored *Store
	if s.postgresSchema != "" {
		setup, owner, login := newTemplateDatabase(t)
		cfg := pgschema.Config{Schema: s.postgresSchema, SchemaOwner: owner}
		release := pgtest.ReserveSchemaInstall(t)
		importErr := ImportPostgresMetadata(ctx, setup, cfg, bytes.NewReader(exported.Bytes()))
		release()
		require.NoError(t, importErr)
		restored = openPostgresStore(t, owner, login)
	} else {
		restored = open(t)
		require.NoError(t, restored.ImportMetadata(ctx, bytes.NewReader(exported.Bytes())))
	}
	require.NoError(t, restored.ValidateMetadata(ctx))
	_, err = restored.GrantConsent(ctx, grantRequestForAuthorization(ordinaryAuth, nil))
	require.NoError(t, err)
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
			setup, owner, login := newTemplateDatabase(t)
			s, version, profile, attachment := seedEmbeddingCatalog(t, openPostgresStore(t, owner, login))
			ctx := t.Context()
			binding := workerProfileEmbeddingBinding(t, profile, name)
			if binding.InputKind == document.EmbeddingInputOriginalFile {
				attachment = ""
			}
			record := embeddingSetFixture(ctx, s, version, profile.Fingerprint, binding.InputKind, name, attachment)
			var err error
			record, err = normalizeEmbeddingSetRecord(record)
			require.NoError(t, err)
			consent := ProviderOperationAuthorizationRequest{
				Principal: "operator:publication", Scope: "embedding:" + name,
				ProfileFingerprint: profile.Fingerprint, DisclosureFingerprint: binding.DisclosureFingerprint,
				InputClasses: []string{string(binding.InputKind)}, RetainedArtifactClasses: []string{"embedding_vector_set"},
			}
			_, err = s.GrantConsent(ctx, ProcessingConsentGrantRequest{
				Principal: consent.Principal, Scope: consent.Scope, ProfileFingerprint: consent.ProfileFingerprint,
				DisclosureFingerprint: consent.DisclosureFingerprint, InputClasses: consent.InputClasses,
				RetainedArtifactClasses: consent.RetainedArtifactClasses,
			})
			require.NoError(t, err)
			job, err := s.EnqueueEmbeddingJob(ctx, EmbeddingJobRequest{ContentVersionID: version, Profile: profile,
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
			require.NoError(t, s.db.QueryRowContext(ctx, `SELECT current_user`).Scan(&role))
			role = pgx.Identifier{role}.Sanitize()
			// Fail after inserting the vector set, before its row manifest is complete.
			_, err = setup.ExecContext(ctx, "REVOKE INSERT ON documents.embedding_vector_rows FROM "+role)
			require.NoError(t, err)
			require.ErrorContains(t, s.StageEmbeddingSetWithLease(ctx, record, claim.AttemptID, claim.Epoch, at), "permission denied")
			var sets int
			require.NoError(t, s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM embedding_vector_sets`).Scan(&sets))
			require.Zero(t, sets)
			_, err = setup.ExecContext(ctx, "GRANT INSERT ON documents.embedding_vector_rows TO "+role)
			require.NoError(t, err)
			require.NoError(t, s.StageEmbeddingSetWithLease(ctx, record, claim.AttemptID, claim.Epoch, at))
			head := EmbeddingHeadRecord{Key: EmbeddingHeadKey{version, name, binding.InputKind}, SetID: record.ID,
				VectorSpaceID: work.VectorSpaceID, ProcessingProfileFingerprint: profile.Fingerprint,
				PublishedAt: at.Format(timestampLayout), FencingToken: claim.Epoch}
			// Completion follows head publication; losing its grant must roll back both.
			err = pgstoretest.RevokeColumnUpdates(ctx, setup, role, "embedding_jobs", "state")
			require.NoError(t, err)
			receipt := EmbeddingAttemptReceipt{AttemptID: job.ID}
			require.ErrorContains(t, s.PublishEmbeddingWork(ctx, claim, work, head, prior, receipt, at), "permission denied")
			var heads int
			require.NoError(t, s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM embedding_heads`).Scan(&heads))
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
			require.Equal(t, []EmbeddingJobStatus{status}, statuses)
			var active bool
			require.NoError(t, s.db.QueryRowContext(ctx, `SELECT active FROM current_rendition_roots WHERE root_id=$1`, job.ID).Scan(&active))
			require.False(t, active)
			checkRetentionMetadata(t, s)
		})
	}
}

func checkEmbeddingCoverageSnapshotPostgres(t *testing.T) {
	t.Helper()
	s, version, profile, _ := seedEmbeddingCatalog(t, newPostgresQueryStore(t))
	ctx := t.Context()
	record := embeddingSetFixture(ctx, s, version, profile.Fingerprint, document.EmbeddingInputOriginalFile, "optional", "")
	require.NoError(t, s.StageEmbeddingSet(ctx, record))
	require.NoError(t, s.PublishEmbeddingHead(ctx, EmbeddingHeadRecord{Key: EmbeddingHeadKey{version, record.BindingID, record.InputKind},
		SetID: record.ID, VectorSpaceID: record.VectorSpace.ID, ProcessingProfileFingerprint: profile.Fingerprint, PublishedAt: embeddingCatalogTime, FencingToken: 1}))
	scope := ProcessingCoverageScope{ContentVersionIDs: []string{version}, ProcessingProfileFingerprint: profile.Fingerprint, Bindings: []ProcessingCoverageBinding{{BindingID: "optional"}}}
	before, err := s.ProcessingCoverage(ctx, scope)
	require.NoError(t, err)
	require.Equal(t, 1, before.Embeddings[0].Complete)
	conn, err := s.db.Conn(ctx)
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
	config.Tracer = &afterFirstSelect{run: func() {
		_, purgeErr = s.PurgeDerivatives(ctx, PurgeRequest{All: true})
		purged = true
	}}
	db := stdlib.OpenDB(*config)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	reader := &Store{db: db, rootID: s.rootID, vaultID: s.vaultID, postgresSchema: s.postgresSchema}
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
