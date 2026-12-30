package processingstore_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
	docsqlite "go.kenn.io/docbank/sqlite"
	"go.kenn.io/docbank/sqlite/modernc"
)

func TestEmbeddingExecutableSpacesSecondQueryCancellation(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ready := make(chan struct{})
	close(ready)
	called := false
	reader := store.New(&corestore.Core{DB: sql.OpenDB(storetest.PhotoSearchBeginConnector{Db: s.DB, Start: func() {}, Release: ready, Query: func(_ context.Context, query string) {
		if strings.Contains(query, "FROM embedding_vector_spaces") {
			called = true
			cancel()
		}
	}}), PostgresSchema: s.PostgresSchema})
	t.Cleanup(func() { require.NoError(t, reader.DB.Close()) })
	tx, err := reader.DB.BeginTx(t.Context(), &sql.TxOptions{ReadOnly: true})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, tx.Rollback()) })

	_, err = processingstore.EmbeddingExecutableSpaces(ctx, tx, nil)
	require.True(t, called)
	require.ErrorIs(t, err, context.Canceled)
}

func checkEmbeddingCatalogDeduplicatesExactSetsButFencesAttachmentContext(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s, versionID, profile, attachmentID := storetest.SeedEmbeddingCatalog(t, open(t))
	record := storetest.EmbeddingSetFixture(t.Context(), s, versionID, profile.Fingerprint, document.EmbeddingInputRenditionChunk, "chunk", attachmentID)
	require.NoError(t, s.StageEmbeddingSet(t.Context(), record))
	require.NoError(t, s.StageEmbeddingSet(t.Context(), record))

	var sets, generations, vectorSets int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT
		(SELECT COUNT(*) FROM embedding_sets),
		(SELECT COUNT(*) FROM embedding_input_generations),
		(SELECT COUNT(*) FROM embedding_vector_sets)`).Scan(&sets, &generations, &vectorSets))
	assert.Equal(t, 1, sets)
	assert.Equal(t, 1, generations)
	assert.Equal(t, 1, vectorSets)

	var secondVersion, buildID string
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT version_id FROM content_versions WHERE version_id<>$1 AND blob_hash=$2 ORDER BY version_id LIMIT 1`, versionID, storetest.CatalogSourceHash).Scan(&secondVersion))
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT build_id FROM rendition_attachments WHERE attachment_id=$1`, attachmentID).Scan(&buildID))
	secondAttachment := storetest.TestSHA256([]byte("second-embedding-attachment"))
	secondAttachmentRecord := processingstore.RenditionAttachmentRecord{
		ID: secondAttachment, VaultID: s.VaultID(), ContentVersionID: secondVersion,
		BuildID: buildID, Profile: profile, AttachedAt: storetest.EmbeddingCatalogTime,
	}
	require.NoError(t, storetest.PublishRenditionForTest(
		t, s, secondAttachmentRecord, storetest.EmbeddingCatalogTime, storetest.TestSHA256([]byte("second-embedding-lexical-generation")),
	))
	second := storetest.EmbeddingSetFixture(t.Context(), s, secondVersion, profile.Fingerprint, document.EmbeddingInputRenditionChunk, "chunk", secondAttachment)
	require.NoError(t, s.StageEmbeddingSet(t.Context(), second))
	assert.NotEqual(t, record.InputGeneration.ID, second.InputGeneration.ID)
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM embedding_input_generations`).Scan(&generations))
	assert.Equal(t, 2, generations, "attachment identities must not share catalog generation authority")
}

func TestEmbeddingGenerationOriginCanBeReusedAcrossConsentLanes(t *testing.T) {
	t.Parallel()
	s, versionID, profile, attachmentID := storetest.NewEmbeddingCatalogFixture(t)

	automatic := storetest.EmbeddingSetFixture(t.Context(), s, versionID, profile.Fingerprint,
		document.EmbeddingInputRenditionChunk, "chunk", attachmentID)
	automatic.InputGeneration.AdmissionOrigin = processingstore.EmbeddingAdmissionOriginAutomaticWatch
	require.NoError(t, s.StageEmbeddingSet(t.Context(), automatic))

	explicit := automatic
	explicit.InputGeneration.AdmissionOrigin = processingstore.EmbeddingAdmissionOriginExplicit
	require.NoError(t, s.StageEmbeddingSet(t.Context(), explicit),
		"explicit processing must reuse watch-admitted generation bytes")

	var origin string
	require.NoError(t, s.DB.QueryRowContext(t.Context(),
		`SELECT admission_origin FROM embedding_input_generations WHERE generation_id=$1`,
		automatic.InputGeneration.ID).Scan(&origin))
	assert.Equal(t, processingstore.EmbeddingAdmissionOriginAutomaticWatch, origin,
		"reusing a generation must preserve its recorded admission origin")
}

func TestHydrateEmbeddingInputGenerationRequiresExactCanonicalArtifact(t *testing.T) {
	t.Parallel()
	s, versionID, profile, attachmentID := storetest.NewEmbeddingCatalogFixture(t)
	record := storetest.EmbeddingSetFixture(t.Context(), s, versionID, profile.Fingerprint,
		document.EmbeddingInputRenditionChunk, "chunk", attachmentID)
	record, err := processingstore.NormalizeEmbeddingSetRecord(record)
	require.NoError(t, err)
	projection := record.InputGeneration
	artifact := append([]byte(nil), projection.GenerationJSON...)
	projection.GenerationJSON = nil
	var legacyGeneration document.EmbeddingInputGeneration
	require.NoError(t, json.Unmarshal(artifact, &legacyGeneration))
	legacyContext, err := json.Marshal(legacyGeneration.AttachmentContext)
	require.NoError(t, err)
	projection.AttachmentContextFingerprint = processingstore.HashCatalogText(string(legacyContext))

	hydrated, err := processingstore.HydrateEmbeddingInputGeneration(projection, artifact, record.InputGeneration.EvidenceJSON)
	require.NoError(t, err)
	assert.Equal(t, record.InputGeneration, hydrated)

	corrupt := append([]byte(nil), artifact...)
	corrupt[len(corrupt)-1] ^= 1
	_, err = processingstore.HydrateEmbeddingInputGeneration(projection, corrupt, record.InputGeneration.EvidenceJSON)
	require.ErrorContains(t, err, "exact artifact")
}

func checkEmbeddingCatalogLeasedStageAndPublishAreAtomicallyFenced(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s, versionID, profile, _ := storetest.SeedEmbeddingCatalog(t, open(t))
	record := storetest.EmbeddingSetFixture(t.Context(), s, versionID, profile.Fingerprint,
		document.EmbeddingInputOriginalFile, "optional", "")
	require.NoError(t, s.StageEmbeddingSet(t.Context(), record))

	root := processingstore.CurrentRenditionRoot{
		ID: "embedding-worker-attempt", Kind: processingstore.RenditionRootWorkerLease,
		TargetKind: processingstore.RenditionRootEmbeddingGeneration, TargetID: record.InputGeneration.ID,
		FencingToken: 1, RecordedAt: storetest.EmbeddingCatalogTime,
		ExpiresAt: "2099-08-25T10:00:00.000000000Z",
	}
	require.NoError(t, s.PutCurrentRenditionRoot(t.Context(), root))
	at := time.Now().UTC()
	require.ErrorIs(t, s.StageEmbeddingSetWithLease(
		t.Context(), record, root.ID, root.FencingToken+1, at),
		processingstore.ErrCurrentRenditionRootFenced)
	require.NoError(t, s.StageEmbeddingSetWithLease(
		t.Context(), record, root.ID, root.FencingToken, at))

	consent := processingstore.ProviderOperationAuthorizationRequest{
		Principal: "operator:embedding-worker", Scope: "embedding:optional",
		ProfileFingerprint:      profile.Fingerprint,
		DisclosureFingerprint:   storetest.WorkerOptionalEmbeddingBinding(t, profile).DisclosureFingerprint,
		InputClasses:            []string{string(document.EmbeddingInputOriginalFile)},
		RetainedArtifactClasses: []string{"embedding_vector_set"},
	}
	storetest.GrantConsentFor(t, s, consent)
	prior, err := s.AuthorizeProviderOperation(t.Context(), consent)
	require.NoError(t, err)
	head := processingstore.EmbeddingHeadRecord{
		FencingToken: 1,
		Key:          processingstore.EmbeddingHeadKey{ContentVersionID: versionID, BindingID: record.BindingID, InputKind: record.InputKind},
		SetID:        record.ID, VectorSpaceID: record.VectorSpace.ID,
		ProcessingProfileFingerprint: profile.Fingerprint, PublishedAt: storetest.EmbeddingCatalogTime,
	}
	_, err = s.PublishEmbeddingHeadWithLease(t.Context(), head, consent, prior,
		root.ID, root.FencingToken+1, at)
	require.ErrorIs(t, err, processingstore.ErrCurrentRenditionRootFenced)
	var count int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM embedding_heads`).Scan(&count))
	require.Zero(t, count)

	_, err = s.PublishEmbeddingHeadWithLease(t.Context(), head, consent, prior,
		root.ID, root.FencingToken, at)
	require.NoError(t, err)
	assert.Equal(t, record.ID, embeddingHeadSetIDForTest(t, s, versionID, profile.Fingerprint, record.BindingID, record.InputKind))

	storetest.RevokeConsentFor(t, s, consent)
	_, err = s.PublishEmbeddingHeadWithLease(t.Context(), head, consent, prior,
		root.ID, root.FencingToken, at.Add(time.Second))
	require.ErrorIs(t, err, processingstore.ErrProcessingConsentRevoked)
	assert.Equal(t, record.ID, embeddingHeadSetIDForTest(t, s, versionID, profile.Fingerprint, record.BindingID, record.InputKind))
}

func TestEmbeddingJobCatalogClaimsRetriesAndResumesDurably(t *testing.T) {
	t.Parallel()
	s, versionID, profile, _ := storetest.NewEmbeddingCatalogFixture(t)
	record := storetest.EmbeddingSetFixture(t.Context(), s, versionID, profile.Fingerprint,
		document.EmbeddingInputOriginalFile, "optional", "")
	binding := storetest.WorkerOptionalEmbeddingBinding(t, profile)
	consent := grantEmbeddingConsent(t, s, profile, binding, "operator:embedding-worker")
	job, err := s.EnqueueEmbeddingJob(t.Context(), processingstore.EmbeddingJobRequest{
		ContentVersionID: versionID, Profile: profile, BindingID: binding.Name,
		Descriptor: record.VectorSpace.Descriptor, InputGeneration: record.InputGeneration,
		Authorization: consent,
	})
	require.NoError(t, err)

	at := time.Now().UTC()
	_, _, found, err := s.ClaimNextEmbeddingWork(t.Context(), "unconfigured-worker", at, 5*time.Minute, []string{storetest.FakeHash("different-runtime")})
	require.NoError(t, err)
	require.False(t, found, "unconfigured runtimes must leave queued jobs untouched")
	claim, work, found, err := s.ClaimNextEmbeddingWork(t.Context(), "worker-a", at, 5*time.Minute, []string{record.VectorSpace.Descriptor.Fingerprint})
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, job.ID, claim.AttemptID)
	assert.Equal(t, record.InputGeneration.ID, work.InputGeneration.ID)
	_, _, found, err = s.ClaimNextEmbeddingWork(t.Context(), "worker-b", at, 5*time.Minute, []string{record.VectorSpace.Descriptor.Fingerprint})
	require.NoError(t, err)
	assert.False(t, found, "a live lease must exclude a concurrent worker")

	_, err = s.RenewEmbeddingWork(t.Context(), processingstore.EmbeddingJobClaim{
		AttemptID: claim.AttemptID, Owner: claim.Owner, Epoch: claim.Epoch + 1,
	}, at.Add(time.Minute), 5*time.Minute)
	require.ErrorIs(t, err, processingstore.ErrEmbeddingJobFenced)
	require.NoError(t, s.FailEmbeddingWork(t.Context(), claim, work,
		processingstore.EmbeddingFailureProviderUnavailable, processingstore.EmbeddingAttemptReceipt{AttemptID: claim.AttemptID,
			ProviderFingerprint: work.Descriptor.Fingerprint, ProfileFingerprint: profile.Fingerprint,
			BindingID: binding.Name, InputKind: binding.InputKind, Rows: 1, Dimensions: binding.Dimensions,
			ProviderCalls: 3, ReusedRows: 1, Retries: 2, Elapsed: time.Second, FailureCode: string(processingstore.EmbeddingFailureProviderUnavailable)}, at.Add(time.Minute)))
	status, err := s.EmbeddingJobByID(t.Context(), job.ID)
	require.NoError(t, err)
	assert.Zero(t, status.ReusedRows, "failed attempts did not publish reused rows")
	assert.Equal(t, 3, status.ProviderCalls)

	_, _, found, err = s.ClaimNextEmbeddingWork(t.Context(), "worker-b", at.Add(time.Minute), 5*time.Minute, []string{record.VectorSpace.Descriptor.Fingerprint})
	require.NoError(t, err)
	assert.False(t, found, "durable retry delay must prevent a hot loop")
	resumed, _, found, err := s.ClaimNextEmbeddingWork(t.Context(), "worker-b", at.Add(2*time.Minute), 5*time.Minute, []string{record.VectorSpace.Descriptor.Fingerprint})
	require.NoError(t, err)
	require.True(t, found)
	assert.Greater(t, resumed.Epoch, claim.Epoch)

	restored, err := store.Open(t.Context(), s.DBPath, s.Driver)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, restored.Close()) })
	_, _, found, err = restored.ClaimNextEmbeddingWork(t.Context(), "worker-c", at.Add(6*time.Minute), 5*time.Minute, []string{record.VectorSpace.Descriptor.Fingerprint})
	require.NoError(t, err)
	assert.False(t, found, "the unexpired resumed lease must survive daemon restart")
	require.NoError(t, restored.FailEmbeddingWork(t.Context(), resumed, work, processingstore.EmbeddingFailureProviderUnavailable,
		processingstore.EmbeddingAttemptReceipt{AttemptID: resumed.AttemptID, ReusedRows: 2}, at.Add(3*time.Minute)))
	status, err = restored.EmbeddingJobByID(t.Context(), job.ID)
	require.NoError(t, err)
	assert.Equal(t, 3, status.ProviderCalls)
	assert.Zero(t, status.ReusedRows, "failed attempts did not publish reused rows")
}

func checkEmbeddingJobCatalogClaimsExactRequestedJob(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s, versionID, profile, _ := storetest.SeedEmbeddingCatalog(t, open(t))
	firstRequest := storetest.EmbeddingJobTestRequest(t, s, versionID, profile, "target-first")
	secondRequest := storetest.EmbeddingJobTestRequest(t, s, versionID, profile, "target-second")
	first := storetest.MustEnqueueEmbedding(t, s, firstRequest)
	second := storetest.MustEnqueueEmbedding(t, s, secondRequest)

	claim, work, found, err := s.ClaimEmbeddingWork(t.Context(), second.ID,
		"target-worker", time.Now().UTC(), 5*time.Minute, []string{secondRequest.Descriptor.Fingerprint})
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, second.ID, claim.AttemptID)
	require.Equal(t, secondRequest.InputGeneration.ID, work.InputGeneration.ID)
	firstStatus, err := s.EmbeddingJobByID(t.Context(), first.ID)
	require.NoError(t, err)
	require.Equal(t, "queued", firstStatus.State)
}

func TestEmbeddingJobsRebuildFromPortableAuthorityAfterMetadataRestore(t *testing.T) {
	t.Parallel()
	source, versionID, profile, _ := storetest.NewEmbeddingCatalogFixture(t)
	record := storetest.EmbeddingSetFixture(t.Context(), source, versionID, profile.Fingerprint,
		document.EmbeddingInputOriginalFile, "optional", "")
	binding := storetest.WorkerOptionalEmbeddingBinding(t, profile)
	consent := grantEmbeddingConsent(t, source, profile, binding, "operator:embedding-rebuild")
	request := processingstore.EmbeddingJobRequest{ContentVersionID: versionID, Profile: profile, BindingID: binding.Name,
		Descriptor: record.VectorSpace.Descriptor, InputGeneration: record.InputGeneration, Authorization: consent}
	storetest.MustEnqueueEmbedding(t, source, request)
	at := time.Now().UTC()
	_, _, found, err := source.ClaimNextEmbeddingWork(t.Context(), "worker-before-backup", at, 5*time.Minute, []string{request.Descriptor.Fingerprint})
	require.NoError(t, err)
	require.True(t, found)

	metadata := storetest.ExportMetadata(t, source)
	assert.NotContains(t, string(metadata), `"type":"embedding_job"`,
		"jobs are rebuildable operational state, not portable authority")
	target := storetest.New(t)
	require.NoError(t, target.ImportMetadata(t.Context(), bytes.NewReader(metadata)))
	var jobs int
	require.NoError(t, target.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM embedding_jobs`).Scan(&jobs))
	assert.Zero(t, jobs)
	_, err = target.GrantConsent(t.Context(), processingstore.ProcessingConsentGrantRequest{
		Principal: consent.Principal, Scope: consent.Scope, ProfileFingerprint: consent.ProfileFingerprint,
		DisclosureFingerprint: consent.DisclosureFingerprint, InputClasses: consent.InputClasses,
		RetainedArtifactClasses: consent.RetainedArtifactClasses,
	})
	require.NoError(t, err, "restore starts a new consent incarnation before jobs may rebuild")
	reconciled, err := target.ReconcileEmbeddingJobs(t.Context(), processingstore.EmbeddingReconcileRequest{Mutate: storetest.EmbeddingTestMutation,
		At: time.Now().UTC(), Limit: 100,
		DescriptorFingerprints: []string{request.Descriptor.Fingerprint},
	})
	require.NoError(t, err)
	assert.Positive(t, reconciled.Enqueued)
	require.NoError(t, target.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM embedding_jobs`).Scan(&jobs))
	assert.Equal(t, reconciled.Enqueued, jobs, "reconciliation deterministically rebuilds operational jobs")
	resumed, _ := storetest.ClaimEmbeddingWork(t, target, "worker-after-restore", at.Add(6*time.Minute), 5*time.Minute, request.Descriptor.Fingerprint)
	assert.Positive(t, resumed.Epoch,
		"restore rebuilds both the operational job and its vault-local lease sequence")
}

func checkEmbeddingJobReconciliationRequiresCurrentAuthorityAndFreshConsent(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s, versionID, profile, _ := storetest.SeedEmbeddingCatalog(t, open(t))
	request := storetest.EmbeddingJobTestRequest(t, s, versionID, profile, "reconcile")
	job := storetest.MustEnqueueEmbedding(t, s, request)
	storetest.MustExec(t, s.DB, `DELETE FROM embedding_jobs WHERE job_id=$1`, job.ID)

	result, err := s.ReconcileEmbeddingJobs(t.Context(), processingstore.EmbeddingReconcileRequest{Mutate: storetest.EmbeddingTestMutation,
		At: time.Now().UTC(), Limit: 1,
		DescriptorFingerprints: []string{request.Descriptor.Fingerprint},
	})
	require.NoError(t, err)
	assert.Equal(t, 1, result.Examined)
	assert.Equal(t, 2, result.Enqueued)

	storetest.MustExec(t, s.DB, `DELETE FROM embedding_jobs`)
	storetest.RevokeConsentFor(t, s, request.Authorization)
	result, err = s.ReconcileEmbeddingJobs(t.Context(), processingstore.EmbeddingReconcileRequest{Mutate: storetest.EmbeddingTestMutation,
		At: time.Now().UTC(), Limit: 1,
		DescriptorFingerprints: []string{request.Descriptor.Fingerprint},
	})
	require.NoError(t, err)
	assert.Zero(t, result.Enqueued)
}

func checkEmbeddingJobReconciliationRequiresExactChunkBindingPolicy(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s, versionID, profile, attachmentID := storetest.SeedEmbeddingCatalog(t, open(t))
	record := storetest.EmbeddingSetFixture(t.Context(), s, versionID, profile.Fingerprint,
		document.EmbeddingInputRenditionChunk, "chunk", attachmentID)
	var err error
	record, err = processingstore.NormalizeEmbeddingSetRecord(record)
	require.NoError(t, err)
	binding := storetest.WorkerProfileEmbeddingBinding(t, profile, "chunk")
	consent := grantEmbeddingConsent(t, s, profile, binding, "operator:chunk-reconcile")
	_, err = s.EnqueueEmbeddingJob(t.Context(), processingstore.EmbeddingJobRequest{ContentVersionID: versionID,
		Profile: profile, BindingID: binding.Name, Descriptor: record.VectorSpace.Descriptor,
		InputGeneration: record.InputGeneration, Authorization: consent})
	require.NoError(t, err)
	storetest.MustExec(t, s.DB, `DELETE FROM embedding_jobs`)

	result, err := s.ReconcileEmbeddingJobs(t.Context(), processingstore.EmbeddingReconcileRequest{Mutate: storetest.EmbeddingTestMutation,
		At: time.Now().UTC(), Limit: 100,
		DescriptorFingerprints: []string{record.VectorSpace.Descriptor.Fingerprint},
		HydrateGeneration: func(_ context.Context, generation processingstore.EmbeddingInputGenerationRecord) (processingstore.EmbeddingInputGenerationRecord, error) {
			return processingstore.HydrateEmbeddingInputGeneration(generation, record.InputGeneration.GenerationJSON, record.InputGeneration.EvidenceJSON)
		},
	})
	require.NoError(t, err)
	assert.Equal(t, 1, result.Enqueued)
	var bindingID string
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT binding_id FROM embedding_jobs`).Scan(&bindingID))
	assert.Equal(t, "chunk", bindingID)

	// Purge can also win after discovery, while the caller hydrates E2 bytes.
	storetest.MustExec(t, s.DB, `DELETE FROM embedding_jobs`)
	hydrated := false
	result, err = s.ReconcileEmbeddingJobs(t.Context(), processingstore.EmbeddingReconcileRequest{Mutate: storetest.EmbeddingTestMutation,
		At: time.Now().UTC(), Limit: 100, DescriptorFingerprints: []string{record.VectorSpace.Descriptor.Fingerprint},
		HydrateGeneration: func(ctx context.Context, generation processingstore.EmbeddingInputGenerationRecord) (processingstore.EmbeddingInputGenerationRecord, error) {
			hydrated = true
			_, err := s.PurgeDerivatives(ctx, processingstore.PurgeRequest{ContentVersionIDs: []string{versionID}})
			if err != nil {
				return processingstore.EmbeddingInputGenerationRecord{}, err
			}
			return processingstore.HydrateEmbeddingInputGeneration(generation, record.InputGeneration.GenerationJSON, record.InputGeneration.EvidenceJSON)
		},
	})
	require.NoError(t, err)
	require.True(t, hydrated)
	require.Zero(t, result.Enqueued)
}

func checkEmbeddingJobLeaseCannotRenewAfterExpiry(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s, versionID, profile, _ := storetest.SeedEmbeddingCatalog(t, open(t))
	request := storetest.EmbeddingJobTestRequest(t, s, versionID, profile, "lease-expiry")
	storetest.MustEnqueueEmbedding(t, s, request)
	at := time.Now().UTC()
	claim, work, found, err := s.ClaimNextEmbeddingWork(t.Context(), "worker-expiry", at, time.Minute, []string{request.Descriptor.Fingerprint})
	require.NoError(t, err)
	require.True(t, found)

	_, err = s.RenewEmbeddingWork(t.Context(), claim, at.Add(time.Minute), time.Minute)
	require.ErrorIs(t, err, processingstore.ErrEmbeddingJobFenced)
	err = s.FailEmbeddingWork(t.Context(), claim, work, processingstore.EmbeddingFailureInputRejected,
		processingstore.EmbeddingAttemptReceipt{AttemptID: claim.AttemptID}, at.Add(time.Minute))
	require.ErrorIs(t, err, processingstore.ErrEmbeddingJobFenced)
	resumed, _ := storetest.ClaimEmbeddingWork(t, s, "worker-resume", at.Add(time.Minute), time.Minute, request.Descriptor.Fingerprint)
	assert.Greater(t, resumed.Epoch, claim.Epoch)
}

func checkEmbeddingRetryLookupSkipsStaleVectorSpaces(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s, version, profile, _ := storetest.SeedEmbeddingCatalog(t, open(t))
	request := storetest.EmbeddingJobTestRequest(t, s, version, profile, "stale-retry-lookup")
	job := storetest.MustEnqueueEmbedding(t, s, request)
	idExpression := "printf('%064x',i)"
	if s.PostgresSchema != "" {
		idExpression = "lpad(to_hex(i),64,'0')"
	}
	storetest.MustExec(t, s.DB, `WITH RECURSIVE seq(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM seq WHERE i<10)
		INSERT INTO embedding_jobs (job_id,vault_uid,content_version_id,profile_fingerprint,binding_id,input_kind,generation_id,
			vector_space_id,principal,scope,authorization_grant_id,authorization_incarnation_id,authorization_revocation_fence,
			state,available_at,failure_code,created_at,updated_at)
		SELECT `+idExpression+`,vault_uid,content_version_id,profile_fingerprint,binding_id,input_kind,generation_id,
			vector_space_id,principal,scope,authorization_grant_id,authorization_incarnation_id,authorization_revocation_fence+i,
			'failed',available_at,'provider_unavailable',created_at,updated_at
		FROM seq CROSS JOIN embedding_jobs WHERE job_id=$1`, job.ID)
	storetest.MustExec(t, s.DB, `UPDATE embedding_jobs SET failure_code='input_rejected'`)
	current := []string{request.Descriptor.Fingerprint}
	pending, err := s.EmbeddingProviderRetryPending(t.Context(), current)
	require.NoError(t, err)
	require.False(t, pending)
	storetest.MustExec(t, s.DB, `UPDATE embedding_jobs SET state='retry_wait',failure_code='provider_unavailable' WHERE job_id=$1`, job.ID)
	pending, err = s.EmbeddingProviderRetryPending(t.Context(), current)
	require.NoError(t, err)
	require.True(t, pending)
	storetest.MustExec(t, s.DB, `UPDATE embedding_jobs SET state='failed',failure_code='provider_unavailable'`)
	fingerprints := []string{storetest.TestSHA256([]byte("different runtime"))}
	pending, err = s.EmbeddingProviderRetryPending(t.Context(), fingerprints)
	require.NoError(t, err)
	require.False(t, pending)
	_, _, found, err := s.ClaimNextEmbeddingWork(t.Context(), "stale-probe", time.Now().UTC(), time.Minute, fingerprints)
	require.NoError(t, err)
	require.False(t, found)
	err = s.WithReadTx(t.Context(), func(tx *sql.Tx) error {
		prefix := "EXPLAIN QUERY PLAN "
		if s.PostgresSchema != "" {
			if _, err := tx.ExecContext(t.Context(), "SET LOCAL enable_seqscan=off; SET LOCAL enable_bitmapscan=off"); err != nil {
				return err
			}
			prefix = "EXPLAIN (COSTS OFF) "
		}
		executable := `["` + fingerprints[0] + `"]`
		now := time.Now().UTC().Format(corestore.TimestampLayout)
		for _, query := range []struct {
			name string
			sql  string
			args []any
		}{
			{"status", s.EmbeddingProviderRetryPendingSQL(), []any{`[]`, executable}},
			{"claim", s.EmbeddingClaimSQL(false), []any{"", "", now, now, now, `[]`, executable, `[]`}},
		} {
			rows, err := tx.QueryContext(t.Context(), prefix+query.sql, query.args...)
			if err != nil {
				return err
			}
			defer func() { _ = rows.Close() }()
			var lines []string
			for rows.Next() {
				var line string
				if s.PostgresSchema != "" {
					err = rows.Scan(&line)
				} else {
					var id, parent, unused int
					err = rows.Scan(&id, &parent, &unused, &line)
				}
				if err != nil {
					return err
				}
				lines = append(lines, line)
			}
			err = rows.Err()
			_ = rows.Close()
			if err != nil {
				return err
			}
			index := "embedding_jobs_failure_state"
			if query.name == "claim" && s.PostgresSchema == "" {
				index = "embedding_jobs_vector_state_ready"
			}
			plan := strings.Join(lines, "\n")
			if s.PostgresSchema != "" {
				assert.Regexp(t, `Index Cond:.*vector_space_id`, plan)
			} else {
				assert.Contains(t, plan, index, "%s must narrow jobs by executable vector space", query.name)
				assert.Contains(t, plan, "vector_space_id=?")
			}
		}
		return nil
	})
	require.NoError(t, err)
}

func checkEmbeddingJobProviderUnavailableRetryBudgetIsDurable(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s, versionID, profile, _ := storetest.SeedEmbeddingCatalog(t, open(t))
	request := storetest.EmbeddingJobTestRequest(t, s, versionID, profile, "durable-retry-budget")
	job := storetest.MustEnqueueEmbedding(t, s, request)
	fingerprints := []string{request.Descriptor.Fingerprint}
	unavailable := func(claim processingstore.EmbeddingJobClaim, work processingstore.EmbeddingJobWork, at time.Time) {
		t.Helper()
		require.NoError(t, s.FailEmbeddingWork(t.Context(), claim, work,
			processingstore.EmbeddingFailureProviderUnavailable, processingstore.EmbeddingAttemptReceipt{
				AttemptID: claim.AttemptID, ProviderFingerprint: work.Descriptor.Fingerprint,
				ProfileFingerprint: profile.Fingerprint, BindingID: work.Binding.Name,
				InputKind: work.Binding.InputKind, ProviderCalls: 3, Retries: 2,
				FailureCode: string(processingstore.EmbeddingFailureProviderUnavailable),
			}, at))
	}
	pending := func() bool {
		t.Helper()
		waiting, err := s.EmbeddingProviderRetryPending(t.Context(), fingerprints)
		require.NoError(t, err)
		return waiting
	}
	at := time.Now().UTC()
	for attempt, delay := range []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 10 * time.Minute, 10 * time.Minute} {
		claim, work, found, err := s.ClaimNextEmbeddingWork(t.Context(), "worker-budget", at, time.Minute, fingerprints)
		require.NoError(t, err)
		require.True(t, found)
		require.Equal(t, int64(attempt+1), claim.Epoch)
		unavailable(claim, work, at)
		assert.True(t, pending())
		_, _, found, err = s.ClaimNextEmbeddingWork(t.Context(), "worker-budget", at.Add(delay-time.Second), time.Minute, fingerprints)
		require.NoError(t, err)
		require.False(t, found)
		at = at.Add(delay)
	}
	storetest.MustExec(t, s.DB, `UPDATE embedding_jobs SET state='failed',available_at=$1 WHERE job_id=$2`, at.Format(corestore.TimestampLayout), job.ID)
	require.True(t, pending())
	_, _, found, err := s.ClaimNextEmbeddingWork(t.Context(), "recovered-worker", at, time.Minute, fingerprints)
	require.NoError(t, err)
	require.True(t, found)
	assert.True(t, pending(), "the warning stays while the retry runs")
	storetest.MustExec(t, s.DB, `UPDATE nodes SET trashed_at=$1 WHERE id=(SELECT node_id FROM content_versions WHERE version_id=$2)`, time.Now().UTC().Format(corestore.TimestampLayout), versionID)
	assert.False(t, pending(), "trashed work must not keep the daemon running")
	storetest.MustExec(t, s.DB, `UPDATE nodes SET trashed_at=NULL WHERE id=(SELECT node_id FROM content_versions WHERE version_id=$1)`, versionID)
	waiting, err := s.EmbeddingProviderRetryPending(t.Context(), []string{storetest.TestSHA256([]byte("another descriptor"))})
	require.NoError(t, err)
	assert.False(t, waiting, "a worker without the descriptor cannot run this job")
	record := storetest.EmbeddingSetFixture(t.Context(), s, versionID, profile.Fingerprint, document.EmbeddingInputOriginalFile, request.BindingID, "")
	record.InputGeneration = request.InputGeneration
	require.NoError(t, s.StageEmbeddingSet(t.Context(), record))
	require.NoError(t, s.PublishEmbeddingHead(t.Context(), processingstore.EmbeddingHeadRecord{
		FencingToken: 10, Key: processingstore.EmbeddingHeadKey{ContentVersionID: versionID, BindingID: request.BindingID, InputKind: document.EmbeddingInputOriginalFile},
		SetID: record.ID, VectorSpaceID: record.VectorSpace.ID, ProcessingProfileFingerprint: profile.Fingerprint, PublishedAt: storetest.EmbeddingCatalogTime,
	}))
	assert.False(t, pending(), "a published matching head satisfies the job")
}

func checkEmbeddingJobExistingStaleHeadDoesNotSuppressReplacement(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s, versionID, profile, _ := storetest.SeedEmbeddingCatalog(t, open(t))
	old := storetest.EmbeddingSetFixture(t.Context(), s, versionID, profile.Fingerprint,
		document.EmbeddingInputOriginalFile, "optional", "")
	require.NoError(t, s.StageEmbeddingSet(t.Context(), old))
	require.NoError(t, s.PublishEmbeddingHead(t.Context(), processingstore.EmbeddingHeadRecord{
		FencingToken: 1,
		Key:          processingstore.EmbeddingHeadKey{ContentVersionID: versionID, BindingID: old.BindingID, InputKind: old.InputKind},
		SetID:        old.ID, VectorSpaceID: old.VectorSpace.ID,
		ProcessingProfileFingerprint: profile.Fingerprint, PublishedAt: storetest.EmbeddingCatalogTime,
	}))
	request := storetest.EmbeddingJobTestRequest(t, s, versionID, profile, "replacement-generation")
	storetest.MustEnqueueEmbedding(t, s, request)

	claim, work, found, err := s.ClaimNextEmbeddingWork(t.Context(), "worker-replacement",
		time.Now().UTC(), time.Minute, []string{request.Descriptor.Fingerprint})
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, request.InputGeneration.ID, work.InputGeneration.ID)
	require.Greater(t, claim.Epoch, int64(1))
	require.NoError(t, s.FailEmbeddingWork(t.Context(), claim, work, processingstore.EmbeddingFailureProviderUnavailable,
		processingstore.EmbeddingAttemptReceipt{AttemptID: claim.AttemptID}, time.Now().UTC()))
	assert.Equal(t, old.ID, embeddingHeadSetIDForTest(t, s, versionID, profile.Fingerprint, old.BindingID, old.InputKind))
}

func TestVersionPruneRemovesQueuedEmbeddingJobGenerationAndRoot(t *testing.T) {
	t.Parallel()
	s, firstVersion, profile, _ := storetest.NewEmbeddingCatalogFixture(t)
	request := storetest.EmbeddingJobTestRequest(t, s, firstVersion, profile, "queued-prune")
	job := storetest.MustEnqueueEmbedding(t, s, request)
	_, _, found, err := s.ClaimNextEmbeddingWork(t.Context(), "worker-prune",
		time.Now().UTC(), time.Hour, []string{request.Descriptor.Fingerprint})
	require.NoError(t, err)
	require.True(t, found)
	var nodeID, revision int64
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT id,revision FROM nodes WHERE current_version_id=?`, firstVersion).Scan(&nodeID, &revision))
	replacementHash := storetest.FakeHash("embedding-job-prune-replacement")
	require.NoError(t, s.WithStorageTx(t.Context(), func(tx *sql.Tx) error {
		return s.EnsureBlobTx(t.Context(), tx, replacementHash, 24)
	}))
	updated, _ := storetest.MustReplace(t, s, nodeID, revision, replacementHash, 24, "application/pdf")
	_, err = s.PruneContentVersions(t.Context(), nodeID, updated.Revision,
		store.VersionPruneSelector{VersionIDs: []string{firstVersion}}, true)
	require.NoError(t, err)
	_, err = s.PurgeDerivatives(t.Context(), processingstore.PurgeRequest{})
	require.NoError(t, err)
	var remaining int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT
		(SELECT COUNT(*) FROM embedding_jobs WHERE job_id=?) +
		(SELECT COUNT(*) FROM embedding_input_generations WHERE generation_id=?) +
		(SELECT COUNT(*) FROM current_rendition_roots WHERE root_id=?)`,
		job.ID, request.InputGeneration.ID, job.ID).Scan(&remaining))
	assert.Zero(t, remaining)
}

// grantEmbeddingConsent consents to one configured embedding binding.
func grantEmbeddingConsent(
	tb testing.TB, s *store.Store, profile processingstore.ProcessingProfileRecord,
	binding document.EmbeddingBindingV1, principal string,
) processingstore.ProviderOperationAuthorizationRequest {
	tb.Helper()
	consent := processingstore.ProviderOperationAuthorizationRequest{
		Principal: principal, Scope: "embedding:" + binding.Name,
		ProfileFingerprint: profile.Fingerprint, DisclosureFingerprint: binding.DisclosureFingerprint,
		InputClasses: []string{string(binding.InputKind)}, RetainedArtifactClasses: []string{"embedding_vector_set"},
	}
	storetest.GrantConsentFor(tb, s, consent)
	return consent
}

func TestEmbeddingCatalogRejectsInvalidRowsAndPublicationFences(t *testing.T) {
	t.Parallel()
	s, versionID, profile, _ := storetest.NewEmbeddingCatalogFixture(t)
	base := storetest.EmbeddingSetFixture(t.Context(), s, versionID, profile.Fingerprint, document.EmbeddingInputOriginalFile, "optional", "")

	for _, testCase := range []struct {
		name   string
		mutate func(*processingstore.EmbeddingSetRecord)
	}{
		{"corrupt payload", func(value *processingstore.EmbeddingSetRecord) {
			value.VectorSet.Payload[len(value.VectorSet.Payload)-1] ^= 1
		}},
		{"wrong vector space", func(value *processingstore.EmbeddingSetRecord) {
			value.VectorSet.VectorSpaceID = storetest.FakeHash("wrong-space")
		}},
		{"checksum mismatch", func(value *processingstore.EmbeddingSetRecord) {
			value.VectorSet.PayloadChecksum = storetest.FakeHash("wrong")
		}},
		{"identity mismatch", func(value *processingstore.EmbeddingSetRecord) { value.VectorSet.ID = storetest.FakeHash("wrong-id") }},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			record := storetest.CloneEmbeddingSetRecord(base)
			testCase.mutate(&record)
			err := s.StageEmbeddingSet(t.Context(), record)
			require.Error(t, err)
		})
	}

	require.NoError(t, s.StageEmbeddingSet(t.Context(), base))
	for _, testCase := range []struct {
		name   string
		mutate func(*processingstore.EmbeddingHeadRecord)
		want   string
	}{
		{"source", func(value *processingstore.EmbeddingHeadRecord) {
			value.Key.ContentVersionID = "00000000-0000-4000-8000-000000000176"
		}, "stale source"},
		{"profile", func(value *processingstore.EmbeddingHeadRecord) {
			value.ProcessingProfileFingerprint = storetest.FakeHash("missing-profile")
		}, "profile fingerprint"},
		{"space", func(value *processingstore.EmbeddingHeadRecord) {
			value.VectorSpaceID = storetest.FakeHash("missing-space")
		}, "vector-space ID"},
		{"unfenced", func(value *processingstore.EmbeddingHeadRecord) { value.FencingToken = 0 }, "fencing token"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			head := processingstore.EmbeddingHeadRecord{
				FencingToken: 1,
				Key:          processingstore.EmbeddingHeadKey{ContentVersionID: versionID, BindingID: "optional", InputKind: document.EmbeddingInputOriginalFile},
				SetID:        base.ID, VectorSpaceID: base.VectorSpace.ID,
				ProcessingProfileFingerprint: profile.Fingerprint, PublishedAt: storetest.EmbeddingCatalogTime,
			}
			testCase.mutate(&head)
			err := s.PublishEmbeddingHead(t.Context(), head)
			require.ErrorContains(t, err, testCase.want)
		})
	}
}

func TestEmbeddingCatalogRejectsLegacyGenerationShapeAsPolicyAuthority(t *testing.T) {
	t.Parallel()
	s, versionID, profile, attachmentID := storetest.NewEmbeddingCatalogFixture(t)
	record := storetest.EmbeddingSetFixture(t.Context(), s, versionID, profile.Fingerprint, document.EmbeddingInputRenditionChunk, "chunk", attachmentID)
	legacy := append([]byte(nil), record.InputGeneration.GenerationJSON[:len(record.InputGeneration.GenerationJSON)-1]...)
	legacy = append(legacy, []byte(`,"tokenizer_identity":{"name":"catalog-runes","revision":"v1"}}`)...)
	record.InputGeneration.GenerationJSON = legacy
	err := s.StageEmbeddingSet(t.Context(), record)
	require.ErrorContains(t, err, "decode embedding input generation")
}

func TestEmbeddingCatalogMetadataRoundTripsDeterministically(t *testing.T) {
	t.Parallel()
	s, versionID, profile, attachmentID := storetest.NewEmbeddingCatalogFixture(t)
	record := storetest.EmbeddingSetFixture(t.Context(), s, versionID, profile.Fingerprint, document.EmbeddingInputOriginalFile, "optional", "")
	require.NoError(t, s.StageEmbeddingSet(t.Context(), record))
	require.NoError(t, s.PublishEmbeddingHead(t.Context(), processingstore.EmbeddingHeadRecord{
		FencingToken: 1,
		Key:          processingstore.EmbeddingHeadKey{ContentVersionID: versionID, BindingID: "optional", InputKind: document.EmbeddingInputOriginalFile},
		SetID:        record.ID, VectorSpaceID: record.VectorSpace.ID,
		ProcessingProfileFingerprint: profile.Fingerprint, PublishedAt: storetest.EmbeddingCatalogTime,
	}))
	chunk := storetest.EmbeddingSetFixture(t.Context(), s, versionID, profile.Fingerprint, document.EmbeddingInputRenditionChunk, "chunk", attachmentID)
	require.NoError(t, s.StageEmbeddingSet(t.Context(), chunk))
	require.NoError(t, s.PublishEmbeddingHead(t.Context(), processingstore.EmbeddingHeadRecord{
		FencingToken: 1,
		Key:          processingstore.EmbeddingHeadKey{ContentVersionID: versionID, BindingID: "chunk", InputKind: document.EmbeddingInputRenditionChunk},
		SetID:        chunk.ID, VectorSpaceID: chunk.VectorSpace.ID,
		ProcessingProfileFingerprint: profile.Fingerprint, PublishedAt: storetest.EmbeddingCatalogTime,
	}))
	for _, root := range []processingstore.CurrentRenditionRoot{
		{ID: "embedding-roundtrip-set", Kind: processingstore.RenditionRootRetention,
			TargetKind: processingstore.RenditionRootEmbeddingSet, TargetID: chunk.ID,
			FencingToken: 1, RecordedAt: storetest.EmbeddingCatalogTime},
		{ID: "embedding-roundtrip-generation", Kind: processingstore.RenditionRootRetention,
			TargetKind: processingstore.RenditionRootEmbeddingGeneration, TargetID: chunk.InputGeneration.ID,
			FencingToken: 1, RecordedAt: storetest.EmbeddingCatalogTime},
		{ID: "embedding-roundtrip-vector-set", Kind: processingstore.RenditionRootRetention,
			TargetKind: processingstore.RenditionRootEmbeddingVectorSet, TargetID: chunk.VectorSet.ID,
			FencingToken: 1, RecordedAt: storetest.EmbeddingCatalogTime},
		{ID: "embedding-roundtrip-payload", Kind: processingstore.RenditionRootRetention,
			TargetKind: processingstore.RenditionRootEmbeddingPayload, TargetID: chunk.VectorSet.PayloadBlobHash,
			FencingToken: 1, RecordedAt: storetest.EmbeddingCatalogTime},
	} {
		require.NoError(t, s.PutCurrentRenditionRoot(t.Context(), root))
	}

	var first, second bytes.Buffer
	require.NoError(t, s.ExportMetadata(t.Context(), &first))
	require.NoError(t, s.ExportMetadata(t.Context(), &second))
	assert.Equal(t, first.Bytes(), second.Bytes())
	assert.NotContains(t, first.String(), "synthetic source pdf")
	assert.NotContains(t, first.String(), "input text")

	restored := storetest.NewTestStoreWithDriver(t, modernc.Driver{})
	require.NoError(t, restored.ImportMetadata(t.Context(), bytes.NewReader(first.Bytes())))
	t.Run("batched loader preserves restored authority", func(t *testing.T) {
		loaded, err := processingstore.LoadEmbeddingSetsTx(t.Context(), restored.DB, []string{record.ID, chunk.ID})
		require.NoError(t, err)
		for _, want := range []processingstore.EmbeddingSetRecord{record, chunk} {
			got, ok := loaded[want.ID]
			require.True(t, ok)
			require.Equal(t, want.BindingID, got.BindingID)
			require.Equal(t, want.InputKind, got.InputKind)
			require.Equal(t, want.InputGeneration.GenerationBlobHash, got.InputGeneration.GenerationBlobHash)
			require.Equal(t, want.InputGeneration.GenerationEncodedSize, got.InputGeneration.GenerationEncodedSize)
			require.Equal(t, want.InputGeneration.GenerationChecksum, got.InputGeneration.GenerationChecksum)
			require.Equal(t, want.InputGeneration.AttachmentID, got.InputGeneration.AttachmentID)
			require.Equal(t, want.InputGeneration.Inputs, got.InputGeneration.Inputs)
			require.Equal(t, want.VectorSet.ID, got.VectorSet.ID)
			require.Equal(t, want.VectorSpace.ID, got.VectorSpace.ID)
		}
	})
	roundTrip := storetest.ExportMetadata(t, restored)
	assert.Equal(t, first.Bytes(), roundTrip)
	assert.Equal(t, record.ID, embeddingHeadSetIDForTest(t, restored, versionID, profile.Fingerprint,
		"optional", document.EmbeddingInputOriginalFile))
	assert.Equal(t, chunk.ID, embeddingHeadSetIDForTest(t, restored, versionID, profile.Fingerprint,
		"chunk", document.EmbeddingInputRenditionChunk))
	var restoredRoots int
	require.NoError(t, restored.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM current_rendition_roots
		WHERE root_id LIKE 'embedding-roundtrip-%' AND active=1`).Scan(&restoredRoots))
	assert.Equal(t, 4, restoredRoots)
}

func TestEmbeddingCatalogDerivativePurgeAndGCLeaveOriginalAuthority(t *testing.T) {
	t.Parallel()
	s, versionID, profile, _ := storetest.NewEmbeddingCatalogFixture(t)
	record := storetest.EmbeddingSetFixture(t.Context(), s, versionID, profile.Fingerprint, document.EmbeddingInputOriginalFile, "optional", "")
	require.NoError(t, s.StageEmbeddingSet(t.Context(), record))
	require.NoError(t, s.PublishEmbeddingHead(t.Context(), processingstore.EmbeddingHeadRecord{
		FencingToken: 1,
		Key:          processingstore.EmbeddingHeadKey{ContentVersionID: versionID, BindingID: "optional", InputKind: document.EmbeddingInputOriginalFile},
		SetID:        record.ID, VectorSpaceID: record.VectorSpace.ID,
		ProcessingProfileFingerprint: profile.Fingerprint, PublishedAt: storetest.EmbeddingCatalogTime,
	}))

	plan, err := s.DerivativeGCPlan(t.Context())
	require.NoError(t, err)
	assert.Empty(t, plan.EmbeddingSets, "an active embedding head must retain its complete set")

	require.NoError(t, s.WithStorageTx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `DELETE FROM embedding_heads WHERE embedding_set_id=?`, record.ID)
		return err
	}))
	var nodeID, revision int64
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT id,revision FROM nodes WHERE current_version_id=?`, versionID).Scan(&nodeID, &revision))
	storetest.MustTrash(t, s, nodeID, revision)
	plan, err = s.DerivativeGCPlan(t.Context())
	require.NoError(t, err)
	require.Len(t, plan.EmbeddingSets, 1)
	assert.Equal(t, record.ID, plan.EmbeddingSets[0].SetID)
	assert.Equal(t, record.VectorSet.PayloadBlobHash, plan.EmbeddingSets[0].PayloadBlobHash)

	report, err := s.PurgeDerivatives(t.Context(), processingstore.PurgeRequest{})
	require.NoError(t, err)
	assert.Equal(t, 1, report.RemovedEmbeddingSets)
	assert.Equal(t, 1, report.RemovedEmbeddingInputGenerations)
	assert.Equal(t, 1, report.RemovedEmbeddingVectorSets)
	assert.Contains(t, report.PhysicalDerivativeBlobsPendingGC, record.VectorSet.PayloadBlobHash)
	var versions, vectorRows int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT
		(SELECT COUNT(*) FROM content_versions WHERE version_id=?),
		(SELECT COUNT(*) FROM embedding_vector_rows WHERE vector_set_id=?)`,
		versionID, record.VectorSet.ID).Scan(&versions, &vectorRows))
	assert.Equal(t, 1, versions, "derivative collection must not remove original content authority")
	assert.Zero(t, vectorRows)
}

func TestEmbeddingCatalogRootsRetainEveryAuthorityTransitively(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		name       string
		kind       processingstore.CurrentRenditionRootKind
		targetKind processingstore.CurrentRenditionTargetKind
		target     func(processingstore.EmbeddingSetRecord) string
		lease      bool
	}{
		{"reader lease set", processingstore.RenditionRootReaderLease, processingstore.RenditionRootEmbeddingSet, func(value processingstore.EmbeddingSetRecord) string { return value.ID }, true},
		{"worker lease generation", processingstore.RenditionRootWorkerLease, processingstore.RenditionRootEmbeddingGeneration, func(value processingstore.EmbeddingSetRecord) string { return value.InputGeneration.ID }, true},
		{"backup set", processingstore.RenditionRootBackupPin, processingstore.RenditionRootEmbeddingSet, func(value processingstore.EmbeddingSetRecord) string { return value.ID }, false},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			s, versionID, profile, _ := storetest.NewEmbeddingCatalogFixture(t)
			record := storetest.EmbeddingSetFixture(t.Context(), s, versionID, profile.Fingerprint, document.EmbeddingInputOriginalFile, "optional", "")
			require.NoError(t, s.StageEmbeddingSet(t.Context(), record))
			var nodeID, revision int64
			require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT id,revision FROM nodes WHERE current_version_id=?`, versionID).Scan(&nodeID, &revision))
			storetest.MustTrash(t, s, nodeID, revision)
			root := processingstore.CurrentRenditionRoot{
				ID: "embedding-root-" + strings.ReplaceAll(testCase.name, " ", "-"), Kind: testCase.kind,
				TargetKind: testCase.targetKind, TargetID: testCase.target(record), FencingToken: 1,
				RecordedAt: storetest.EmbeddingCatalogTime,
			}
			if testCase.lease {
				root.ExpiresAt = "2099-08-25T10:00:00.000000000Z"
			}
			require.NoError(t, s.PutCurrentRenditionRoot(t.Context(), root))
			plan, err := s.DerivativeGCPlan(t.Context())
			require.NoError(t, err)
			assert.Empty(t, plan.EmbeddingSets)
			report, err := s.PurgeDerivatives(t.Context(), processingstore.PurgeRequest{})
			require.NoError(t, err)
			assert.Zero(t, report.RemovedEmbeddingSets)
			released, err := s.ReleaseCurrentRenditionRoot(t.Context(), root.ID, root.FencingToken)
			require.NoError(t, err)
			assert.True(t, released)
			plan, err = s.DerivativeGCPlan(t.Context())
			require.NoError(t, err)
			require.Len(t, plan.EmbeddingSets, 1)
			assert.Equal(t, record.ID, plan.EmbeddingSets[0].SetID)
		})
	}
	t.Run("expired lease", func(t *testing.T) {
		s, versionID, profile, _ := storetest.NewEmbeddingCatalogFixture(t)
		record := storetest.EmbeddingSetFixture(t.Context(), s, versionID, profile.Fingerprint, document.EmbeddingInputOriginalFile, "optional", "")
		require.NoError(t, s.StageEmbeddingSet(t.Context(), record))
		var nodeID, revision int64
		require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT id,revision FROM nodes WHERE current_version_id=?`, versionID).Scan(&nodeID, &revision))
		storetest.MustTrash(t, s, nodeID, revision)
		root := processingstore.CurrentRenditionRoot{
			ID: "expired-embedding-reader", Kind: processingstore.RenditionRootReaderLease,
			TargetKind: processingstore.RenditionRootEmbeddingSet, TargetID: record.ID, FencingToken: 1,
			RecordedAt: storetest.EmbeddingCatalogTime, ExpiresAt: "2020-08-25T10:00:00.000000000Z",
		}
		require.NoError(t, s.PutCurrentRenditionRoot(t.Context(), root))
		plan, err := s.DerivativeGCPlan(t.Context())
		require.NoError(t, err)
		require.Len(t, plan.EmbeddingSets, 1)
		assert.Contains(t, plan.ExpiredRootIDs, root.ID)
	})
}

func TestEmbeddingCatalogVersionPruneDeletesDirectAndChunkAuthority(t *testing.T) {
	t.Parallel()
	s, firstVersion, profile, firstAttachment := storetest.NewEmbeddingCatalogFixture(t)
	var versionID, buildID string
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT version_id FROM content_versions WHERE version_id<>? AND blob_hash=? ORDER BY version_id LIMIT 1`, firstVersion, storetest.CatalogSourceHash).Scan(&versionID))
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT build_id FROM rendition_attachments WHERE attachment_id=?`, firstAttachment).Scan(&buildID))
	attachmentID := storetest.TestSHA256([]byte("pruned-embedding-attachment"))
	attachment := processingstore.RenditionAttachmentRecord{
		ID: attachmentID, VaultID: s.VaultID(), ContentVersionID: versionID, BuildID: buildID,
		Profile: profile, AttachedAt: storetest.EmbeddingCatalogTime,
	}
	require.NoError(t, storetest.PublishRenditionForTest(
		t, s, attachment, storetest.EmbeddingCatalogTime, storetest.TestSHA256([]byte("pruned-embedding-lexical-generation")),
	))
	records := []processingstore.EmbeddingSetRecord{
		storetest.EmbeddingSetFixture(t.Context(), s, versionID, profile.Fingerprint, document.EmbeddingInputOriginalFile, "optional", ""),
		storetest.EmbeddingSetFixture(t.Context(), s, versionID, profile.Fingerprint, document.EmbeddingInputRenditionChunk, "chunk", attachmentID),
	}
	for _, record := range records {
		require.NoError(t, s.StageEmbeddingSet(t.Context(), record))
		require.NoError(t, s.PublishEmbeddingHead(t.Context(), processingstore.EmbeddingHeadRecord{
			FencingToken: 1,
			Key:          processingstore.EmbeddingHeadKey{ContentVersionID: versionID, BindingID: record.BindingID, InputKind: record.InputKind},
			SetID:        record.ID, VectorSpaceID: record.VectorSpace.ID,
			ProcessingProfileFingerprint: profile.Fingerprint, PublishedAt: storetest.EmbeddingCatalogTime,
		}))
	}
	var nodeID, revision int64
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT id,revision FROM nodes WHERE current_version_id=?`, versionID).Scan(&nodeID, &revision))
	replacementHash := storetest.FakeHash("e3")
	require.NoError(t, s.WithStorageTx(t.Context(), func(tx *sql.Tx) error { return s.EnsureBlobTx(t.Context(), tx, replacementHash, 24) }))
	updated, _ := storetest.MustReplace(t, s, nodeID, revision, replacementHash, 24, "application/pdf")
	result, err := s.PruneContentVersions(t.Context(), nodeID, updated.Revision, store.VersionPruneSelector{VersionIDs: []string{versionID}}, true)
	require.NoError(t, err)
	assert.Equal(t, 1, result.DeletedVersions)
	var remaining int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT
		(SELECT COUNT(*) FROM content_versions WHERE version_id=?) +
		(SELECT COUNT(*) FROM embedding_sets WHERE content_version_id=?) +
		(SELECT COUNT(*) FROM rendition_attachments WHERE attachment_id=?)`,
		versionID, versionID, attachmentID).Scan(&remaining))
	assert.Zero(t, remaining)

	var generations, vectorSets int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT
		(SELECT COUNT(*) FROM embedding_input_generations WHERE generation_id IN (?,?)),
		(SELECT COUNT(*) FROM embedding_vector_sets WHERE vector_set_id IN (?,?))`,
		records[0].InputGeneration.ID, records[1].InputGeneration.ID,
		records[0].VectorSet.ID, records[1].VectorSet.ID).Scan(&generations, &vectorSets))
	assert.Equal(t, 2, generations)
	assert.Equal(t, 2, vectorSets)
	evidenceHash := storetest.TestSHA256(records[1].InputGeneration.EvidenceJSON)
	unreachable, err := s.UnreachableBlobs(t.Context())
	require.NoError(t, err)
	for _, blob := range unreachable {
		assert.NotEqual(t, evidenceHash, blob.Hash, "orphan generation still needs evidence for restore verification")
	}

	report, err := s.PurgeDerivatives(t.Context(), processingstore.PurgeRequest{})
	require.NoError(t, err)
	assert.Equal(t, 2, report.RemovedEmbeddingInputGenerations)
	assert.Equal(t, 2, report.RemovedEmbeddingVectorSets)
	assert.Contains(t, report.PhysicalDerivativeBlobsPendingGC, evidenceHash)
}

func TestEmbeddingCatalogVersionPrunePreservesSharedAuthorityRoots(t *testing.T) {
	t.Parallel()
	s, sourceVersion, profile, _ := storetest.NewEmbeddingCatalogFixture(t)
	var deletedVersion string
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT version_id FROM content_versions WHERE version_id<>? AND blob_hash=? ORDER BY version_id LIMIT 1`, sourceVersion, storetest.CatalogSourceHash).Scan(&deletedVersion))
	third := storetest.MustFile(t, s, s.RootID(), "shared-embedding-consumer.pdf", storetest.CatalogSourceHash, int64(len(storetest.CatalogBlobContents[storetest.CatalogSourceHash])), "application/pdf")
	record := storetest.EmbeddingSetFixture(t.Context(), s, sourceVersion, profile.Fingerprint, document.EmbeddingInputOriginalFile, "optional", "")
	require.NoError(t, s.StageEmbeddingSet(t.Context(), record))
	deletedSetID := storetest.FakeHash("deleted-shared-version-embedding-set")
	survivingSetID := storetest.FakeHash("surviving-shared-version-embedding-set")
	for setID, versionID := range map[string]string{deletedSetID: deletedVersion, survivingSetID: third.CurrentVersionID} {
		storetest.MustExec(t, s.DB, `INSERT INTO embedding_sets(
		embedding_set_id,vault_uid,binding_id,input_kind,content_version_id,
		profile_fingerprint,embedding_input_fingerprint,vector_space_id,
		input_generation_id,vector_set_id,created_at)
		SELECT ?,vault_uid,binding_id,input_kind,?,profile_fingerprint,
		embedding_input_fingerprint,vector_space_id,input_generation_id,vector_set_id,created_at
		FROM embedding_sets WHERE embedding_set_id=?`, setID, versionID, record.ID)
	}

	roots := []processingstore.CurrentRenditionRoot{
		{ID: "deleted-set-pin", Kind: processingstore.RenditionRootBackupPin, TargetKind: processingstore.RenditionRootEmbeddingSet, TargetID: deletedSetID, FencingToken: 1, RecordedAt: storetest.EmbeddingCatalogTime},
		{ID: "shared-generation-lease", Kind: processingstore.RenditionRootReaderLease, TargetKind: processingstore.RenditionRootEmbeddingGeneration, TargetID: record.InputGeneration.ID, FencingToken: 1, RecordedAt: storetest.EmbeddingCatalogTime, ExpiresAt: "2099-08-25T10:00:00.000000000Z"},
		{ID: "shared-vector-pin", Kind: processingstore.RenditionRootBackupPin, TargetKind: processingstore.RenditionRootEmbeddingVectorSet, TargetID: record.VectorSet.ID, FencingToken: 1, RecordedAt: storetest.EmbeddingCatalogTime},
		{ID: "shared-payload-pin", Kind: processingstore.RenditionRootRetention, TargetKind: processingstore.RenditionRootEmbeddingPayload, TargetID: record.VectorSet.PayloadBlobHash, FencingToken: 1, RecordedAt: storetest.EmbeddingCatalogTime},
	}
	for _, root := range roots {
		require.NoError(t, s.PutCurrentRenditionRoot(t.Context(), root))
	}

	var deletedNodeID, deletedRevision int64
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT id,revision FROM nodes WHERE current_version_id=?`, deletedVersion).Scan(&deletedNodeID, &deletedRevision))
	replacementHash := storetest.FakeHash("shared-authority-replacement")
	require.NoError(t, s.WithStorageTx(t.Context(), func(tx *sql.Tx) error { return s.EnsureBlobTx(t.Context(), tx, replacementHash, 24) }))
	updated, _ := storetest.MustReplace(t, s, deletedNodeID, deletedRevision, replacementHash, 24, "application/pdf")
	_, err := s.PruneContentVersions(t.Context(), deletedNodeID, updated.Revision, store.VersionPruneSelector{VersionIDs: []string{deletedVersion}}, true)
	require.NoError(t, err)

	var survivingAuthorities, survivingRoots, deletedSetRoots int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT
		(SELECT COUNT(*) FROM embedding_sets WHERE embedding_set_id=?) +
		(SELECT COUNT(*) FROM embedding_input_generations WHERE generation_id=?) +
		(SELECT COUNT(*) FROM embedding_vector_sets WHERE vector_set_id=?)`,
		survivingSetID, record.InputGeneration.ID, record.VectorSet.ID).Scan(&survivingAuthorities))
	require.Equal(t, 3, survivingAuthorities)
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM current_rendition_roots WHERE root_id IN (?,?,?)`,
		roots[1].ID, roots[2].ID, roots[3].ID).Scan(&survivingRoots))
	require.Equal(t, 3, survivingRoots)
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM current_rendition_roots WHERE root_id=?`, roots[0].ID).Scan(&deletedSetRoots))
	assert.Zero(t, deletedSetRoots)

	for _, versionID := range []string{sourceVersion, third.CurrentVersionID} {
		var nodeID, revision int64
		require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT id,revision FROM nodes WHERE current_version_id=?`, versionID).Scan(&nodeID, &revision))
		storetest.MustTrash(t, s, nodeID, revision)
	}
	plan, err := s.DerivativeGCPlan(t.Context())
	require.NoError(t, err)
	assert.Empty(t, plan.EmbeddingSets, "shared generation/vector/payload roots must retain their surviving consumer")
}

func TestEmbeddingCatalogMetadataRejectsCorruptionAndOversizedCounts(t *testing.T) {
	t.Parallel()
	s, versionID, profile, _ := storetest.NewEmbeddingCatalogFixture(t)
	record := storetest.EmbeddingSetFixture(t.Context(), s, versionID, profile.Fingerprint, document.EmbeddingInputOriginalFile, "optional", "")
	require.NoError(t, s.StageEmbeddingSet(t.Context(), record))
	exported := storetest.ExportMetadata(t, s)

	for _, testCase := range []struct {
		name   string
		mutate func(string) string
		want   string
	}{
		{"unknown contract", func(value string) string {
			return strings.Replace(value, processingstore.EmbeddingVectorSpaceContractV1, "embedding-vector-space/v999", 1)
		}, "unsupported"},
		{"oversized count", func(value string) string {
			return strings.Replace(value, `"input_count":1`, `"input_count":100001`, 1)
		}, "exceeds bounds"},
		{"missing input row", func(value string) string {
			lines := strings.Split(value, "\n")
			for index, line := range lines {
				if strings.Contains(line, `"type":"embedding_generation_input"`) {
					return strings.Join(append(lines[:index], lines[index+1:]...), "\n")
				}
			}
			return value
		}, "count"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			target := storetest.New(t)
			err := target.ImportMetadata(t.Context(), strings.NewReader(testCase.mutate(string(exported))))
			require.ErrorContains(t, err, testCase.want)
			var sets int
			require.NoError(t, target.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM embedding_sets`).Scan(&sets))
			assert.Zero(t, sets, "corrupt import must roll back atomically")
		})
	}
}

func TestEmbeddingCatalogSchemaCorruptionFailsClosedOnOpen(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "catalog.db")
	s, err := store.Open(t.Context(), path)
	require.NoError(t, err)
	require.NoError(t, s.Close())
	driver := corestore.DefaultSQLiteDriver()
	db, err := driver.Open(path, docsqlite.OpenOptions{
		Access: docsqlite.ReadWriteExisting, TransactionMode: docsqlite.Immediate,
	})
	require.NoError(t, err)
	storetest.MustExec(t, db, `ALTER TABLE embedding_sets ADD COLUMN unexpected TEXT`)
	require.NoError(t, db.Close())

	_, err = store.Open(t.Context(), path, driver)
	require.ErrorContains(t, err, "embedding catalog schema")
}

func embeddingHeadSetIDForTest(
	t *testing.T, s *store.Store, versionID, profileFingerprint, bindingID string, kind processingstore.EmbeddingInputKind,
) string {
	t.Helper()
	var setID string
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT embedding_set_id FROM embedding_heads
		WHERE content_version_id=$1 AND profile_fingerprint=$2 AND binding_id=$3 AND input_kind=$4`,
		versionID, profileFingerprint, bindingID, kind).Scan(&setID))
	return setID
}

func checkEmbeddingJobsRetainQueuedInputsUntilExplicitPurge(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s, versionID, profile, _ := storetest.SeedEmbeddingCatalog(t, open(t))
	request := storetest.EmbeddingJobTestRequest(t, s, versionID, profile, "queued-retention")
	job := storetest.MustEnqueueEmbedding(t, s, request)
	_, err := s.PurgeDerivatives(t.Context(), processingstore.PurgeRequest{})
	require.NoError(t, err)
	claim, work, found, err := s.ClaimNextEmbeddingWork(t.Context(), "retention-worker", time.Now().UTC(), time.Minute, []string{request.Descriptor.Fingerprint})
	require.NoError(t, err)
	require.True(t, found, "ordinary collection must retain queued work and its vector space")
	_, err = s.PurgeDerivatives(t.Context(), processingstore.PurgeRequest{ContentVersionIDs: []string{versionID}})
	require.NoError(t, err)
	var remaining int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT
  (SELECT COUNT(*) FROM embedding_jobs WHERE job_id=$1) +
  (SELECT COUNT(*) FROM current_rendition_roots WHERE root_id=$2) +
  (SELECT COUNT(*) FROM embedding_input_generations WHERE generation_id=$3)`, job.ID, claim.AttemptID, request.InputGeneration.ID).Scan(&remaining))
	require.Zero(t, remaining)
	require.ErrorIs(t, s.FailEmbeddingWork(t.Context(), claim, work, processingstore.EmbeddingFailureProviderUnavailable,
		processingstore.EmbeddingAttemptReceipt{AttemptID: claim.AttemptID}, time.Now().UTC()), processingstore.ErrEmbeddingJobFenced)
	require.NoError(t, s.AbandonEmbeddingWork(t.Context(), claim, time.Now().UTC()))
	_, err = s.EnqueueEmbeddingJob(t.Context(), request)
	require.ErrorIs(t, err, processingstore.ErrEmbeddingJobFenced, "purged intent must not be resubmitted to a provider")
}

func checkEmbeddingJobReleaseSemantics(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s, versionID, profile, _ := storetest.SeedEmbeddingCatalog(t, open(t))
	request := storetest.EmbeddingJobTestRequest(t, s, versionID, profile, "release")
	storetest.MustEnqueueEmbedding(t, s, request)
	at := time.Now().UTC()
	first, work, found, err := s.ClaimNextEmbeddingWork(t.Context(), "worker", at, time.Minute, []string{request.Descriptor.Fingerprint})
	require.NoError(t, err)
	require.True(t, found)
	claimCount := func() int {
		var count int
		require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT claim_count FROM embedding_jobs WHERE job_id=$1`, first.AttemptID).Scan(&count))
		return count
	}
	require.Equal(t, 1, claimCount())
	wrongOwner := first
	wrongOwner.Owner = "other-worker"
	require.NoError(t, s.ReleaseEmbeddingWork(t.Context(), wrongOwner, at))
	require.NoError(t, s.ValidateEmbeddingWork(t.Context(), first, work, at))
	require.Equal(t, 1, claimCount())
	require.NoError(t, s.ReleaseEmbeddingWork(t.Context(), first, at))
	require.Equal(t, 0, claimCount())
	require.NoError(t, s.ReleaseEmbeddingWork(t.Context(), first, at))
	require.Equal(t, 0, claimCount())
	_, _, found, err = s.ClaimNextEmbeddingWorkExcluding(t.Context(), "worker", at, time.Minute, []string{request.Descriptor.Fingerprint}, []string{first.AttemptID})
	require.NoError(t, err)
	require.False(t, found, "excluded work must remain unclaimed")
	successor, work, found, err := s.ClaimNextEmbeddingWork(t.Context(), "worker", at, time.Minute, []string{request.Descriptor.Fingerprint})
	require.NoError(t, err)
	require.True(t, found, "released work must be claimable before lease expiry")
	require.NoError(t, s.ReleaseEmbeddingWork(t.Context(), first, at))
	require.NoError(t, s.ValidateEmbeddingWork(t.Context(), successor, work, at))
	require.Equal(t, 1, claimCount())
	at = at.Add(2 * time.Minute)
	require.NoError(t, s.ReleaseEmbeddingWork(t.Context(), successor, at))
	require.Equal(t, 0, claimCount())
	last, _ := storetest.ClaimEmbeddingWork(t, s, "worker", at, time.Minute, request.Descriptor.Fingerprint)
	require.Equal(t, 1, claimCount())
	require.NoError(t, s.AbandonEmbeddingWork(t.Context(), last, at))
	require.NoError(t, s.ReleaseEmbeddingWork(t.Context(), last, at))
	job, err := s.EmbeddingJobByID(t.Context(), last.AttemptID)
	require.NoError(t, err)
	require.Equal(t, 1, claimCount())
	require.Equal(t, "abandoned", job.State, "late cleanup must not reopen terminal work")
}

func checkEmbeddingJobAbandonmentPreservesSuccessorClaim(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s, versionID, profile, _ := storetest.SeedEmbeddingCatalog(t, open(t))
	request := storetest.EmbeddingJobTestRequest(t, s, versionID, profile, "abandonment")
	storetest.MustEnqueueEmbedding(t, s, request)
	at := time.Now().UTC()
	first, _, found, err := s.ClaimNextEmbeddingWork(t.Context(), "first-worker", at, time.Minute, []string{request.Descriptor.Fingerprint})
	require.NoError(t, err)
	require.True(t, found)
	at = at.Add(2 * time.Minute)
	require.NoError(t, s.AbandonEmbeddingWork(t.Context(), first, at))
	successor, work := storetest.ClaimEmbeddingWork(t, s, "successor-worker", at, time.Minute, request.Descriptor.Fingerprint)
	require.NoError(t, s.AbandonEmbeddingWork(t.Context(), first, at))
	require.NoError(t, s.ValidateEmbeddingWork(t.Context(), successor, work, at))
	require.NoError(t, s.AbandonEmbeddingWork(t.Context(), successor, at))
	require.ErrorIs(t, s.ValidateEmbeddingWork(t.Context(), successor, work, at), processingstore.ErrEmbeddingJobFenced)
	var state string
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT state FROM embedding_jobs WHERE job_id=$1`, successor.AttemptID).Scan(&state))
	require.Equal(t, "abandoned", state)
	var failures int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM embedding_failures`).Scan(&failures))
	require.Zero(t, failures)
}

func checkEmbeddingEgressKeepsOriginalConsentAcrossBatches(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s, versionID, profile, _ := storetest.SeedEmbeddingCatalog(t, open(t))
	request := storetest.EmbeddingJobTestRequest(t, s, versionID, profile, "egress-consent")
	storetest.MustEnqueueEmbedding(t, s, request)
	at := time.Now().UTC()
	claim, work := storetest.ClaimEmbeddingWork(t, s, "embedding-worker", at, time.Minute, request.Descriptor.Fingerprint)
	first, fence, err := s.BeginEmbeddingProviderEgress(t.Context(), claim, work, nil, at)
	require.NoError(t, err)
	fence.Close()
	second, fence, err := s.BeginEmbeddingProviderEgress(t.Context(), claim, work, &first, at)
	require.NoError(t, err)
	fence.Close()
	require.Equal(t, first.GrantID, second.GrantID)
	consent := request.Authorization
	storetest.RevokeConsentFor(t, s, consent)
	storetest.GrantConsentFor(t, s, consent)
	_, fence, err = s.BeginEmbeddingProviderEgress(t.Context(), claim, work, &second, at)
	require.ErrorIs(t, err, processingstore.ErrProcessingConsentRevoked)
	require.Nil(t, fence)
	// Omitting a caller-held receipt cannot discard the job's admitted grant.
	_, fence, err = s.BeginEmbeddingProviderEgress(t.Context(), claim, work, nil, at)
	require.ErrorIs(t, err, processingstore.ErrProcessingConsentRevoked)
	require.Nil(t, fence)
}

func checkEmbeddingJobReplacementConsentCannotRebindAdmittedWork(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	for _, state := range []string{"queued", "running", "retry_wait", "authorization_failed"} {
		t.Run(state, func(t *testing.T) {
			s, version, profile, _ := storetest.SeedEmbeddingCatalog(t, open(t))
			request := storetest.EmbeddingJobTestRequest(t, s, version, profile, "replacement-consent")
			job := storetest.MustEnqueueEmbedding(t, s, request)
			at := time.Now().UTC()
			var claim processingstore.EmbeddingJobClaim
			var work processingstore.EmbeddingJobWork
			count := 0
			if state != "queued" {
				var found bool
				var err error
				claim, work, found, err = s.ClaimNextEmbeddingWork(t.Context(), "worker", at, time.Minute, []string{request.Descriptor.Fingerprint})
				require.NoError(t, err)
				require.True(t, found)
				count++
				if state != "running" {
					code := processingstore.EmbeddingFailureProviderUnavailable
					if state == "authorization_failed" {
						code = processingstore.EmbeddingFailureAuthorization
					}
					require.NoError(t, s.FailEmbeddingWork(t.Context(), claim, work, code, processingstore.EmbeddingAttemptReceipt{AttemptID: claim.AttemptID}, at))
				}
			}
			storetest.RevokeConsentFor(t, s, request.Authorization)
			replacement := request
			replacement.Authorization.Principal = "operator:replacement"
			replacement.Authorization.Scope = "embedding:replacement"
			consent := replacement.Authorization
			storetest.GrantConsentFor(t, s, consent)
			successor := storetest.MustEnqueueEmbedding(t, s, replacement)
			require.NotEqual(t, job.ID, successor.ID)
			var claims int
			require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT claim_count FROM embedding_jobs WHERE job_id=$1`, job.ID).Scan(&claims))
			require.Equal(t, count, claims)
			if state == "running" {
				require.NoError(t, s.ValidateEmbeddingWork(t.Context(), claim, work, at))
				_, fence, err := s.BeginEmbeddingProviderEgress(t.Context(), claim, work, nil, at)
				require.ErrorIs(t, err, processingstore.ErrProcessingConsentRevoked)
				require.Nil(t, fence)
				require.NoError(t, s.FailEmbeddingWork(t.Context(), claim, work, processingstore.EmbeddingFailureAuthorization, processingstore.EmbeddingAttemptReceipt{AttemptID: claim.AttemptID}, at))
			}
			if state == "retry_wait" {
				_, _, found, err := s.ClaimEmbeddingWork(t.Context(), job.ID, "early-worker", at,
					time.Minute, []string{request.Descriptor.Fingerprint})
				require.NoError(t, err)
				require.False(t, found, "replacement consent must preserve retry delay")
			}
			at = at.Add(2 * time.Minute)
			next, rebound, found, err := s.ClaimEmbeddingWork(t.Context(), job.ID, "old-worker",
				at, time.Minute, []string{request.Descriptor.Fingerprint})
			require.NoError(t, err)
			if state == "running" || state == "authorization_failed" {
				require.False(t, found, "replacement consent must not restart terminal admitted work")
			} else {
				require.True(t, found)
				require.Equal(t, request.Authorization.Principal, rebound.Consent.Principal)
				require.Equal(t, request.Authorization.Scope, rebound.Consent.Scope)
				require.NotNil(t, rebound.Consent.PriorAuthorization)
				_, fence, err := s.BeginEmbeddingProviderEgress(t.Context(), next, rebound, nil, at)
				require.ErrorIs(t, err, processingstore.ErrProcessingConsentRevoked)
				require.Nil(t, fence)
			}
			freshClaim, fresh, found, err := s.ClaimEmbeddingWork(t.Context(), successor.ID, "fresh-worker",
				at, time.Minute, []string{request.Descriptor.Fingerprint})
			require.NoError(t, err)
			require.True(t, found)
			require.Equal(t, replacement.Authorization.Principal, fresh.Consent.Principal)
			_, fence, err := s.BeginEmbeddingProviderEgress(t.Context(), freshClaim, fresh, nil, at)
			require.NoError(t, err)
			fence.Close()
		})
	}
}

func checkEmbeddingJobReconciliationCreatesSuccessorForFreshGrant(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s, version, profile, _ := storetest.SeedEmbeddingCatalog(t, open(t))
	request := storetest.EmbeddingJobTestRequest(t, s, version, profile, "fresh-grant")
	job := storetest.MustEnqueueEmbedding(t, s, request)
	at := time.Now().UTC()
	claim, work, found, err := s.ClaimNextEmbeddingWork(t.Context(), "worker", at, time.Minute, []string{request.Descriptor.Fingerprint})
	require.NoError(t, err)
	require.True(t, found)
	consent := request.Authorization
	storetest.RevokeConsentFor(t, s, consent)
	require.NoError(t, s.FailEmbeddingWork(t.Context(), claim, work, processingstore.EmbeddingFailureAuthorization, processingstore.EmbeddingAttemptReceipt{AttemptID: claim.AttemptID}, at))
	storetest.GrantConsentFor(t, s, consent)
	_, err = s.ReconcileEmbeddingJobs(t.Context(), processingstore.EmbeddingReconcileRequest{Mutate: storetest.EmbeddingTestMutation, At: time.Now().UTC(), Limit: 100, DescriptorFingerprints: []string{request.Descriptor.Fingerprint}})
	require.NoError(t, err)
	_, _, found, err = s.ClaimEmbeddingWork(t.Context(), job.ID, "next-worker",
		time.Now().UTC(), time.Minute, []string{request.Descriptor.Fingerprint})
	require.NoError(t, err)
	require.False(t, found, "reconciliation must preserve the original authorization failure")
	statuses, err := s.EmbeddingJobsForVersionProfile(t.Context(), version, profile.Fingerprint)
	require.NoError(t, err)
	var successor processingstore.EmbeddingJobStatus
	for _, status := range statuses {
		if status.BindingID == request.BindingID && status.ID != job.ID {
			successor = status
		}
	}
	require.NotEmpty(t, successor.ID, "fresh consent must replace the exact failed binding")
	require.Equal(t, "queued", successor.State)
	claim, work, found, err = s.ClaimEmbeddingWork(t.Context(), successor.ID, "successor-worker",
		time.Now().UTC(), time.Minute, []string{request.Descriptor.Fingerprint})
	require.NoError(t, err)
	require.True(t, found)
	_, fence, err := s.BeginEmbeddingProviderEgress(t.Context(), claim, work, nil, time.Now().UTC())
	require.NoError(t, err)
	fence.Close()
}

func checkEmbeddingAuthorizationRequeueResetsClaimCount(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s, version, profile, _ := storetest.SeedEmbeddingCatalog(t, open(t))
	request := storetest.EmbeddingJobTestRequest(t, s, version, profile, "authorization-retry")
	job := storetest.MustEnqueueEmbedding(t, s, request)
	at := time.Now().UTC()
	claim, work, found, err := s.ClaimEmbeddingWork(t.Context(), job.ID, "worker", at, time.Minute, []string{request.Descriptor.Fingerprint})
	require.NoError(t, err)
	require.True(t, found)
	require.NoError(t, s.FailEmbeddingWork(t.Context(), claim, work, processingstore.EmbeddingFailureAuthorization, processingstore.EmbeddingAttemptReceipt{AttemptID: job.ID}, at))
	storetest.MustEnqueueEmbedding(t, s, request)
	var count int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT claim_count FROM embedding_jobs WHERE job_id=$1`, job.ID).Scan(&count))
	require.Zero(t, count)
}

func TestEmbeddingValidationPreservesReadErrors(t *testing.T) {
	t.Parallel()
	s, versionID, profile, _ := storetest.NewEmbeddingCatalogFixture(t)
	request := storetest.EmbeddingJobTestRequest(t, s, versionID, profile, "validation-read-error")
	storetest.MustEnqueueEmbedding(t, s, request)
	at := time.Now().UTC()
	claim, work := storetest.ClaimEmbeddingWork(t, s, "worker-read-error", at, time.Minute, request.Descriptor.Fingerprint)
	err := s.WithStorageTx(t.Context(), func(tx *sql.Tx) error {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		readErr := processingstore.RequireEmbeddingWorkerLeaseTx(ctx, tx, claim.AttemptID, claim.Epoch, work.InputGeneration.ID, at, s.PostgresSchema != "")
		require.ErrorIs(t, readErr, context.Canceled)
		classified := processingstore.ValidateEmbeddingWorkTx(ctx, tx, s.Vault, claim, work, at, s.PostgresSchema != "")
		require.NotErrorIs(t, classified, processingstore.ErrEmbeddingJobFenced)
		require.ErrorIs(t, classified, context.Canceled)
		require.NoError(t, processingstore.ValidateEmbeddingWorkTx(t.Context(), tx, s.Vault, claim, work, at, s.PostgresSchema != ""))
		return nil
	})
	require.NoError(t, err)
}

func checkEmbeddingGCReleasesTerminalJobArtifacts(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	for _, state := range []string{"completed", "failed", "abandoned", "queued", "retry_wait", "running", "failed_without_set", "abandoned_without_set"} {
		t.Run(state, func(t *testing.T) {
			hasSet := !strings.HasSuffix(state, "_without_set")
			state = strings.TrimSuffix(state, "_without_set")
			s, versionID, profile, attachmentID := storetest.SeedEmbeddingCatalog(t, open(t))
			record := storetest.EmbeddingSetFixture(t.Context(), s, versionID, profile.Fingerprint, document.EmbeddingInputRenditionChunk, "chunk", attachmentID)
			normalized, normalizeErr := processingstore.NormalizeEmbeddingSetRecord(record)
			require.NoError(t, normalizeErr)
			record = normalized
			binding := storetest.WorkerProfileEmbeddingBinding(t, profile, "chunk")
			consent := grantEmbeddingConsent(t, s, profile, binding, "operator:gc-probe")
			job := storetest.MustEnqueueEmbedding(t, s, processingstore.EmbeddingJobRequest{ContentVersionID: versionID, Profile: profile, BindingID: binding.Name, Descriptor: record.VectorSpace.Descriptor, InputGeneration: record.InputGeneration, Authorization: consent})
			at := time.Now().UTC()
			claim, work := storetest.ClaimEmbeddingWork(t, s, "gc-worker", at, time.Minute, record.VectorSpace.Descriptor.Fingerprint)
			if hasSet {
				require.NoError(t, s.StageEmbeddingSetWithLease(t.Context(), record, claim.AttemptID, claim.Epoch, at))
			}
			switch state {
			case "completed":
				auth, err := s.AuthorizeProviderOperation(t.Context(), consent)
				require.NoError(t, err)
				require.NoError(t, s.PublishEmbeddingWork(t.Context(), claim, work,
					processingstore.EmbeddingHeadRecord{Key: processingstore.EmbeddingHeadKey{ContentVersionID: versionID, BindingID: binding.Name, InputKind: binding.InputKind}, SetID: record.ID, VectorSpaceID: record.VectorSpace.ID, ProcessingProfileFingerprint: profile.Fingerprint, PublishedAt: storetest.EmbeddingCatalogTime, FencingToken: claim.Epoch},
					auth, processingstore.EmbeddingAttemptReceipt{AttemptID: job.ID}, at))
			case "failed":
				require.NoError(t, s.FailEmbeddingWork(t.Context(), claim, work, processingstore.EmbeddingFailureInputRejected, processingstore.EmbeddingAttemptReceipt{AttemptID: job.ID}, at))
			case "abandoned":
				require.NoError(t, s.AbandonEmbeddingWork(t.Context(), claim, at))
			case "retry_wait":
				require.NoError(t, s.FailEmbeddingWork(t.Context(), claim, work, processingstore.EmbeddingFailureProviderUnavailable, processingstore.EmbeddingAttemptReceipt{AttemptID: job.ID}, at))
			case "queued":
				require.NoError(t, s.FailEmbeddingWork(t.Context(), claim, work, processingstore.EmbeddingFailureAuthorization, processingstore.EmbeddingAttemptReceipt{AttemptID: job.ID}, at))
				storetest.MustEnqueueEmbedding(t, s, processingstore.EmbeddingJobRequest{ContentVersionID: versionID, Profile: profile, BindingID: binding.Name, Descriptor: record.VectorSpace.Descriptor, InputGeneration: record.InputGeneration, Authorization: consent})
			}
			if !hasSet {
				_, err := s.PurgeDerivatives(t.Context(), processingstore.PurgeRequest{})
				require.NoError(t, err)
				var retained int
				require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM embedding_jobs WHERE job_id=$1`, job.ID).Scan(&retained))
				require.Equal(t, 1, retained, "current source must retain its terminal work")
			}
			build := storetest.CatalogRenditionBuild(s, profile)
			build.ID = storetest.TestSHA256([]byte("gc-probe-replacement-build"))
			build.CapturedArtifactPolicy = []byte(`{"roles":[{"max_count":1,"min_count":1,"role":"normalized_evidence"},{"max_count":1,"min_count":0,"role":"provider_markdown"},{"max_count":1,"min_count":1,"role":"sanitized_markdown"}],"version":1}`)
			build.CapturedArtifactPolicyFingerprint = storetest.TestSHA256(build.CapturedArtifactPolicy)
			require.NoError(t, s.StageRenditionBuild(t.Context(), build))
			buildID := build.ID
			replacement := processingstore.RenditionAttachmentRecord{ID: storetest.TestSHA256([]byte("gc-probe-replacement-attachment")), VaultID: s.VaultID(), ContentVersionID: versionID, BuildID: buildID, Profile: profile, AttachedAt: storetest.EmbeddingCatalogTime}
			require.NoError(t, storetest.PublishRenditionForTest(t, s, replacement, storetest.EmbeddingCatalogTime, storetest.TestSHA256([]byte("gc-probe-replacement-lexical"))))
			report, err := s.PurgeDerivatives(t.Context(), processingstore.PurgeRequest{})
			require.NoError(t, err)
			if state == "running" || !hasSet {
				require.Zero(t, report.RemovedEmbeddingSets)
			} else {
				require.Equal(t, 1, report.RemovedEmbeddingSets)
			}
			var jobs, generations, spaces int
			require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT (SELECT COUNT(*) FROM embedding_jobs WHERE job_id=$1),(SELECT COUNT(*) FROM embedding_input_generations WHERE generation_id=$2),(SELECT COUNT(*) FROM embedding_vector_spaces WHERE vector_space_id=$3)`, job.ID, record.InputGeneration.ID, record.VectorSpace.ID).Scan(&jobs, &generations, &spaces))
			if state == "queued" || state == "retry_wait" || state == "running" {
				require.Equal(t, 1, jobs)
				require.Equal(t, 1, generations)
				require.Equal(t, 1, spaces)
			} else {
				require.Zero(t, jobs)
				require.Zero(t, generations)
				require.Zero(t, spaces)
			}
		})
	}
}

func checkEmbeddingJobEnqueueRejectsStaleSource(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	for _, mutation := range []string{"replace", "trash"} {
		t.Run(mutation, func(t *testing.T) {
			s, versionID, profile, _ := storetest.SeedEmbeddingCatalog(t, open(t))
			request := storetest.EmbeddingJobTestRequest(t, s, versionID, profile, "stale-enqueue")
			var nodeID, revision int64
			require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT id,revision FROM nodes WHERE current_version_id=$1`, versionID).Scan(&nodeID, &revision))
			var err error
			if mutation == "trash" {
				_, _, err = s.Trash(t.Context(), nodeID, revision)
			} else {
				_, _, err = s.ReplaceContent(t.Context(), nodeID, revision, storetest.FakeHash("b2"), 4, "text/plain")
			}
			require.NoError(t, err)
			_, err = s.EnqueueEmbeddingJob(t.Context(), request)
			require.ErrorIs(t, err, processingstore.ErrEmbeddingJobFenced)
			var count int
			require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM embedding_jobs WHERE content_version_id=$1`, versionID).Scan(&count))
			require.Zero(t, count)
		})
	}
}

func checkEmbeddingJobsResumeAfterSourceRestoration(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s, versionID, profile, _ := storetest.SeedEmbeddingCatalog(t, open(t))
	request := storetest.EmbeddingJobTestRequest(t, s, versionID, profile, "restore-abandoned")
	original := storetest.MustEnqueueEmbedding(t, s, request)
	at := time.Now().UTC()
	claim, work := storetest.ClaimEmbeddingWork(t, s, "first-worker", at, time.Minute, request.Descriptor.Fingerprint)
	var nodeID, revision int64
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT id,revision FROM nodes WHERE current_version_id=$1`, versionID).Scan(&nodeID, &revision))
	trashed := storetest.MustTrash(t, s, nodeID, revision)
	require.ErrorIs(t, s.ValidateEmbeddingWork(t.Context(), claim, work, at), processingstore.ErrEmbeddingJobFenced)
	require.NoError(t, s.AbandonEmbeddingWork(t.Context(), claim, at))
	_, err := s.EnqueueEmbeddingJob(t.Context(), request)
	require.ErrorIs(t, err, processingstore.ErrEmbeddingJobFenced)
	reconciled, err := s.ReconcileEmbeddingJobs(t.Context(), processingstore.EmbeddingReconcileRequest{Mutate: storetest.EmbeddingTestMutation, At: time.Now().UTC(), Limit: 100, DescriptorFingerprints: []string{request.Descriptor.Fingerprint}})
	require.NoError(t, err)
	require.Zero(t, reconciled.Enqueued, "trashed sources must not reopen jobs")
	_, _, err = s.Restore(t.Context(), trashed.ID, trashed.Revision)
	require.NoError(t, err)
	storetest.RevokeConsentFor(t, s, request.Authorization)
	reconciled, err = s.ReconcileEmbeddingJobs(t.Context(), processingstore.EmbeddingReconcileRequest{Mutate: storetest.EmbeddingTestMutation, At: time.Now().UTC(), Limit: 100, DescriptorFingerprints: []string{request.Descriptor.Fingerprint}})
	require.NoError(t, err)
	require.Zero(t, reconciled.Enqueued, "restoration alone must not replace consent")
	request = storetest.EmbeddingJobTestRequest(t, s, versionID, profile, "restore-abandoned")
	reconciled, err = s.ReconcileEmbeddingJobs(t.Context(), processingstore.EmbeddingReconcileRequest{Mutate: storetest.EmbeddingTestMutation, At: time.Now().UTC(), Limit: 100, DescriptorFingerprints: []string{request.Descriptor.Fingerprint}})
	require.NoError(t, err)
	require.Positive(t, reconciled.Enqueued)
	statuses, err := s.EmbeddingJobsForVersionProfile(t.Context(), versionID, profile.Fingerprint)
	require.NoError(t, err)
	var successor processingstore.EmbeddingJobStatus
	for _, status := range statuses {
		if status.BindingID != request.BindingID {
			continue
		}
		if status.ID == original.ID {
			require.Equal(t, "abandoned", status.State)
			require.Equal(t, int64(0), status.AuthorizationRevocationFence)
			continue
		}
		successor = status
	}
	require.NotEmpty(t, successor.ID)
	require.Equal(t, "queued", successor.State)
	require.Positive(t, successor.AuthorizationRevocationFence)
	next, _, available, err := s.ClaimEmbeddingWork(t.Context(), successor.ID, "restored-worker",
		time.Now().UTC(), time.Minute, []string{request.Descriptor.Fingerprint})
	require.NoError(t, err)
	require.True(t, available)
	require.Equal(t, successor.ID, next.AttemptID,
		"restored source with fresh consent must run a fenced successor")
	_, _, available, err = s.ClaimEmbeddingWork(t.Context(), original.ID, "restored-worker-2",
		time.Now().UTC(), time.Minute, []string{request.Descriptor.Fingerprint})
	require.NoError(t, err)
	require.False(t, available, "the abandoned original must remain unavailable")
	require.ErrorIs(t, s.ValidateEmbeddingWork(t.Context(), claim, work, time.Now().UTC()), processingstore.ErrEmbeddingJobFenced)
}

func checkEmbeddingReconciliationSkipsSuppressedRetainedGeneration(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s, versionID, profile, _ := storetest.SeedEmbeddingCatalog(t, open(t))
	request := storetest.EmbeddingJobTestRequest(t, s, versionID, profile, "suppressed-retained")
	storetest.MustEnqueueEmbedding(t, s, request)
	require.NoError(t, s.PutCurrentRenditionRoot(t.Context(), processingstore.CurrentRenditionRoot{
		ID: "retained-input", Kind: processingstore.RenditionRootRetention, TargetKind: processingstore.RenditionRootEmbeddingGeneration,
		TargetID: request.InputGeneration.ID, FencingToken: 1, RecordedAt: storetest.EmbeddingCatalogTime,
	}))
	var siblingVersion string
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT version_id FROM content_versions WHERE version_id<>$1 LIMIT 1`, versionID).Scan(&siblingVersion))
	sibling := storetest.EmbeddingJobTestRequest(t, s, siblingVersion, profile, "other-source")
	storetest.MustEnqueueEmbedding(t, s, sibling)
	_, err := s.PurgeDerivatives(t.Context(), processingstore.PurgeRequest{ContentVersionIDs: []string{versionID}})
	require.NoError(t, err)
	for pass := range 3 {
		result, err := s.ReconcileEmbeddingJobs(t.Context(), processingstore.EmbeddingReconcileRequest{Mutate: storetest.EmbeddingTestMutation, At: time.Now().UTC(), Limit: 100, DescriptorFingerprints: []string{request.Descriptor.Fingerprint}})
		require.NoError(t, err)
		if pass > 0 {
			require.Zero(t, result.Enqueued, "existing sibling jobs do not need enqueueing again")
		}
	}
	_, work := storetest.ClaimEmbeddingWork(t, s, "sibling-worker", time.Now().UTC(), time.Minute, request.Descriptor.Fingerprint)
	require.Equal(t, siblingVersion, work.ContentVersionID)
}

func TestEmbeddingPublicationAndJobCompletionAreAtomic(t *testing.T) {
	t.Parallel()
	s, versionID, profile, _ := storetest.NewEmbeddingCatalogFixture(t)
	request := storetest.EmbeddingJobTestRequest(t, s, versionID, profile, "atomic-completion")
	job := storetest.MustEnqueueEmbedding(t, s, request)
	at := time.Now().UTC()
	claim, work := storetest.ClaimEmbeddingWork(t, s, "atomic-worker", at, time.Minute, request.Descriptor.Fingerprint)
	record := storetest.EmbeddingSetFixture(t.Context(), s, versionID, profile.Fingerprint, document.EmbeddingInputOriginalFile, request.BindingID, "")
	record.InputGeneration = request.InputGeneration
	require.NoError(t, s.StageEmbeddingSetWithLease(t.Context(), record, claim.AttemptID, claim.Epoch, at))
	prior, err := s.AuthorizeProviderOperation(t.Context(), request.Authorization)
	require.NoError(t, err)
	head := processingstore.EmbeddingHeadRecord{Key: processingstore.EmbeddingHeadKey{ContentVersionID: versionID, BindingID: request.BindingID, InputKind: document.EmbeddingInputOriginalFile}, SetID: record.ID,
		VectorSpaceID: work.VectorSpaceID, ProcessingProfileFingerprint: profile.Fingerprint, PublishedAt: at.Format(corestore.TimestampLayout), FencingToken: claim.Epoch}
	receipt := processingstore.EmbeddingAttemptReceipt{AttemptID: job.ID}
	_, err = s.WriteDB.ExecContext(t.Context(), `CREATE TEMP TRIGGER reject_embedding_completion BEFORE UPDATE OF state ON embedding_jobs
  WHEN NEW.state='completed' BEGIN SELECT RAISE(ABORT,'synthetic completion failure'); END`)
	require.NoError(t, err)
	require.Error(t, s.PublishEmbeddingWork(t.Context(), claim, work, head, prior, receipt, at))
	var heads int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM embedding_heads WHERE content_version_id=?`, versionID).Scan(&heads))
	require.Zero(t, heads, "completion failure must roll back publication")
	var state string
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT state FROM embedding_jobs WHERE job_id=?`, job.ID).Scan(&state))
	require.Equal(t, "running", state)
	_, err = s.WriteDB.ExecContext(t.Context(), `DROP TRIGGER reject_embedding_completion`)
	require.NoError(t, err)
	require.NoError(t, s.PublishEmbeddingWork(t.Context(), claim, work, head, prior, receipt, at))
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT state FROM embedding_jobs WHERE job_id=?`, job.ID).Scan(&state))
	require.Equal(t, "completed", state)
	require.Equal(t, record.ID, embeddingHeadSetIDForTest(t, s, versionID, profile.Fingerprint, request.BindingID, document.EmbeddingInputOriginalFile))
	var active bool
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT active FROM current_rendition_roots WHERE root_id=?`, claim.AttemptID).Scan(&active))
	require.False(t, active)
}

func TestEmbeddingSatisfiedHeadDoesNotMutateQueuedWork(t *testing.T) {
	t.Parallel()
	s, versionID, profile, attachmentID := storetest.NewEmbeddingCatalogFixture(t)
	record := storetest.EmbeddingSetFixture(t.Context(), s, versionID, profile.Fingerprint,
		document.EmbeddingInputRenditionChunk, "chunk", attachmentID)
	var err error
	record, err = processingstore.NormalizeEmbeddingSetRecord(record)
	require.NoError(t, err)
	require.NoError(t, s.StageEmbeddingSet(t.Context(), record))
	binding := storetest.WorkerProfileEmbeddingBinding(t, profile, "chunk")
	consent := grantEmbeddingConsent(t, s, profile, binding, "operator:satisfied-head")
	request := processingstore.EmbeddingReconcileRequest{
		At: time.Now().UTC(), Limit: 100, DescriptorFingerprints: []string{record.VectorSpace.Descriptor.Fingerprint},
		Mutate: storetest.EmbeddingTestMutation,
		HydrateGeneration: func(_ context.Context, g processingstore.EmbeddingInputGenerationRecord) (processingstore.EmbeddingInputGenerationRecord, error) {
			return processingstore.HydrateEmbeddingInputGeneration(g, record.InputGeneration.GenerationJSON, record.InputGeneration.EvidenceJSON)
		},
	}
	result, err := s.ReconcileEmbeddingJobs(t.Context(), request)
	require.NoError(t, err)
	require.Equal(t, 1, result.Enqueued)
	secondConsent := consent
	secondConsent.Principal = "operator:satisfied-head-duplicate"
	storetest.GrantConsentFor(t, s, secondConsent)
	_, err = s.EnqueueEmbeddingJob(t.Context(), processingstore.EmbeddingJobRequest{
		ContentVersionID: versionID, Profile: profile, BindingID: binding.Name,
		Descriptor: record.VectorSpace.Descriptor, InputGeneration: record.InputGeneration, Authorization: secondConsent,
	})
	require.NoError(t, err)
	require.NoError(t, s.PublishEmbeddingHead(t.Context(), processingstore.EmbeddingHeadRecord{
		FencingToken: 1,
		Key:          processingstore.EmbeddingHeadKey{ContentVersionID: versionID, BindingID: record.BindingID, InputKind: record.InputKind},
		SetID:        record.ID, VectorSpaceID: record.VectorSpace.ID,
		ProcessingProfileFingerprint: profile.Fingerprint, PublishedAt: storetest.EmbeddingCatalogTime,
	}))
	_, _, found, err := s.ClaimNextEmbeddingWork(t.Context(), "queued-duplicate-worker", time.Now().UTC(), time.Minute, []string{record.VectorSpace.Descriptor.Fingerprint})
	require.NoError(t, err)
	require.False(t, found)
	jobs, err := s.EmbeddingJobsForVersionProfile(t.Context(), versionID, profile.Fingerprint)
	require.NoError(t, err)
	require.Len(t, jobs, 2)
	require.NotEqual(t, jobs[0].AuthorizationGrantID, jobs[1].AuthorizationGrantID)
	for _, job := range jobs {
		require.Equal(t, "queued", job.State,
			"claiming must not mutate a queued duplicate merely because its exact head exists")
	}
	t.Run("reconcile", func(t *testing.T) {
		result, err := s.ReconcileEmbeddingJobs(t.Context(), request)
		require.NoError(t, err)
		require.Positive(t, result.Examined)
		require.Zero(t, result.Enqueued)
	})
	t.Run("enqueue", func(t *testing.T) {
		job, err := s.EnqueueEmbeddingJob(t.Context(), processingstore.EmbeddingJobRequest{
			ContentVersionID: versionID, Profile: profile, BindingID: binding.Name,
			Descriptor: record.VectorSpace.Descriptor, InputGeneration: record.InputGeneration, Authorization: consent,
		})
		require.NoError(t, err)
		status, err := s.EmbeddingJobByID(t.Context(), job.ID)
		require.NoError(t, err)
		require.Equal(t, "queued", status.State,
			"a queued duplicate remains queued until its own work is explicitly completed")
	})
}

func checkEmbeddingReconciliationSkipsExistingTerminalJob(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s, versionID, profile, attachmentID := storetest.SeedEmbeddingCatalog(t, open(t))
	record := storetest.EmbeddingSetFixture(t.Context(), s, versionID, profile.Fingerprint,
		document.EmbeddingInputRenditionChunk, "chunk", attachmentID)
	var err error
	record, err = processingstore.NormalizeEmbeddingSetRecord(record)
	require.NoError(t, err)
	binding := storetest.WorkerProfileEmbeddingBinding(t, profile, "chunk")
	consent := grantEmbeddingConsent(t, s, profile, binding, "operator:chunk-reconcile")
	_, err = s.EnqueueEmbeddingJob(t.Context(), processingstore.EmbeddingJobRequest{ContentVersionID: versionID,
		Profile: profile, BindingID: binding.Name, Descriptor: record.VectorSpace.Descriptor,
		InputGeneration: record.InputGeneration, Authorization: consent})
	require.NoError(t, err)
	at := time.Now().UTC()
	claim, work := storetest.ClaimEmbeddingWork(t, s, "failed-worker", at, time.Minute, record.VectorSpace.Descriptor.Fingerprint)
	require.NoError(t, s.FailEmbeddingWork(t.Context(), claim, work, processingstore.EmbeddingFailureInputRejected, processingstore.EmbeddingAttemptReceipt{AttemptID: claim.AttemptID}, at))
	for range 2 {
		mutations := 0
		var observed []string
		result, err := s.ReconcileEmbeddingJobs(t.Context(), processingstore.EmbeddingReconcileRequest{
			At: at, Limit: 100, DescriptorFingerprints: []string{record.VectorSpace.Descriptor.Fingerprint},
			ObserveEligibleBinding: func(binding document.EmbeddingBindingV1) { observed = append(observed, binding.Name) },
			Mutate:                 func(_ context.Context, fn func() error) error { mutations++; return fn() },
			HydrateGeneration: func(_ context.Context, g processingstore.EmbeddingInputGenerationRecord) (processingstore.EmbeddingInputGenerationRecord, error) {
				return processingstore.HydrateEmbeddingInputGeneration(g, record.InputGeneration.GenerationJSON, record.InputGeneration.EvidenceJSON)
			},
		})
		require.NoError(t, err)
		require.Zero(t, result.Enqueued)
		require.Zero(t, mutations)
		require.NotContains(t, observed, "chunk", "the terminal binding must not be observed")
	}
}

func checkEmbeddingReconciliationAdvancesPastUnreadableGeneration(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s, versionID, profile, attachmentID := storetest.SeedEmbeddingCatalog(t, open(t))
	record := storetest.EmbeddingSetFixture(t.Context(), s, versionID, profile.Fingerprint,
		document.EmbeddingInputRenditionChunk, "chunk", attachmentID)
	var err error
	record, err = processingstore.NormalizeEmbeddingSetRecord(record)
	require.NoError(t, err)
	binding := storetest.WorkerProfileEmbeddingBinding(t, profile, "chunk")
	consent := grantEmbeddingConsent(t, s, profile, binding, "operator:chunk-reconcile")
	_, err = s.EnqueueEmbeddingJob(t.Context(), processingstore.EmbeddingJobRequest{ContentVersionID: versionID,
		Profile: profile, BindingID: binding.Name, Descriptor: record.VectorSpace.Descriptor,
		InputGeneration: record.InputGeneration, Authorization: consent})
	require.NoError(t, err)
	sibling := storetest.EmbeddingJobTestRequest(t, s, versionID, profile, "after-unreadable")
	sibling.InputGeneration.ID = strings.Repeat("f", 64)
	storetest.MustEnqueueEmbedding(t, s, sibling)
	storetest.MustExec(t, s.DB, `DELETE FROM embedding_jobs`)
	inMutation := false
	request := processingstore.EmbeddingReconcileRequest{At: time.Now().UTC(), Limit: 1, DescriptorFingerprints: []string{record.VectorSpace.Descriptor.Fingerprint},
		Mutate: func(_ context.Context, fn func() error) error {
			inMutation = true
			defer func() { inMutation = false }()
			return fn()
		},
		HydrateGeneration: func(_ context.Context, g processingstore.EmbeddingInputGenerationRecord) (processingstore.EmbeddingInputGenerationRecord, error) {
			require.False(t, inMutation, "blob reads must not hold the mutation gate")
			// An exact-size mismatch is a durable generation error from real validation.
			return processingstore.HydrateEmbeddingInputGeneration(g, []byte("synthetic invalid generation"), record.InputGeneration.EvidenceJSON)
		},
	}
	first, err := s.ReconcileEmbeddingJobs(t.Context(), request)
	require.NoError(t, err)
	require.Positive(t, first.Skipped)
	require.NotEmpty(t, first.Next)
	request.After = first.Next
	second, err := s.ReconcileEmbeddingJobs(t.Context(), request)
	require.NoError(t, err)
	require.Positive(t, second.Enqueued)
	require.Empty(t, second.Next)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	request.After = ""
	request.HydrateGeneration = func(context.Context, processingstore.EmbeddingInputGenerationRecord) (processingstore.EmbeddingInputGenerationRecord, error) {
		cancel()
		return processingstore.EmbeddingInputGenerationRecord{}, context.Canceled
	}
	_, err = s.ReconcileEmbeddingJobs(ctx, request)
	require.ErrorIs(t, err, context.Canceled)
}

func checkEmbeddingJobExpiredClaimsPastBudgetAreReclaimed(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s, version, profile, _ := storetest.SeedEmbeddingCatalog(t, open(t))
	request := storetest.EmbeddingJobTestRequest(t, s, version, profile, "expired-budget")
	storetest.MustEnqueueEmbedding(t, s, request)
	at := time.Now().UTC()
	var last processingstore.EmbeddingJobClaim
	for range 3 {
		claim, _, found, err := s.ClaimNextEmbeddingWork(t.Context(), "crashed-worker", at, time.Minute, []string{request.Descriptor.Fingerprint})
		require.NoError(t, err)
		require.True(t, found)
		last = claim
		// A live claim must not be retired, even on its last allowed attempt.
		_, _, found, err = s.ClaimNextEmbeddingWork(t.Context(), "other-worker", at.Add(time.Second), time.Minute, []string{request.Descriptor.Fingerprint})
		require.NoError(t, err)
		require.False(t, found)
		at = at.Add(time.Minute)
	}
	_, _, found, err := s.ClaimNextEmbeddingWork(t.Context(), "fourth-worker", at, time.Minute, []string{request.Descriptor.Fingerprint})
	require.NoError(t, err)
	require.False(t, found, "expired work waits before retrying")
	status, err := s.EmbeddingJobByID(t.Context(), last.AttemptID)
	require.NoError(t, err)
	require.Equal(t, "retry_wait", status.State)
	require.Equal(t, processingstore.EmbeddingFailureProviderUnavailable, status.FailureCode)
	require.Equal(t, processingstore.EmbeddingJobMaxClaims, status.ClaimCount)
	var active int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT active FROM current_rendition_roots WHERE root_id=$1`, corestore.StoredString(s.PostgresSchema != "", last.AttemptID)).Scan(&active))
	require.Zero(t, active)
	_, _, found, err = s.ClaimNextEmbeddingWork(t.Context(), "fourth-worker", at.Add(4*time.Minute-time.Second), time.Minute, []string{request.Descriptor.Fingerprint})
	require.NoError(t, err)
	require.False(t, found)
	storetest.ClaimEmbeddingWork(t, s, "fourth-worker", at.Add(4*time.Minute), time.Minute, request.Descriptor.Fingerprint)
	_, err = s.RenewEmbeddingWork(t.Context(), last, at, time.Minute)
	require.ErrorIs(t, err, processingstore.ErrEmbeddingJobFenced)
}

func TestEmbeddingJobRetryUnavailableByFailure(t *testing.T) {
	t.Parallel()
	for _, failure := range []processingstore.EmbeddingFailureCode{processingstore.EmbeddingFailureProviderUnavailable, processingstore.EmbeddingFailureInputRejected} {
		t.Run(string(failure), func(t *testing.T) {
			s, version, profile, _ := storetest.NewEmbeddingCatalogFixture(t)
			request := storetest.EmbeddingJobTestRequest(t, s, version, profile, "local-retry")
			job := storetest.MustEnqueueEmbedding(t, s, request)
			at := time.Now().UTC()
			claims := 1
			if failure == processingstore.EmbeddingFailureProviderUnavailable {
				claims = 3
			}
			for range claims {
				claim, work, found, err := s.ClaimEmbeddingWork(t.Context(), job.ID, "retry-test", at, time.Minute, []string{request.Descriptor.Fingerprint})
				require.NoError(t, err)
				require.True(t, found)
				require.NoError(t, s.FailEmbeddingWork(t.Context(), claim, work, failure, processingstore.EmbeddingAttemptReceipt{AttemptID: job.ID}, at))
				at = at.Add(2 * time.Minute)
			}
			storetest.MustEnqueueEmbedding(t, s, request)
			status, err := s.EmbeddingJobByID(t.Context(), job.ID)
			require.NoError(t, err)
			if failure == processingstore.EmbeddingFailureInputRejected {
				require.Equal(t, "failed", status.State)
			}
			if failure == processingstore.EmbeddingFailureProviderUnavailable {
				_, _, found, err := s.ClaimEmbeddingWork(t.Context(), job.ID, "retry-test", at, time.Minute, []string{request.Descriptor.Fingerprint})
				require.NoError(t, err)
				require.False(t, found)
			}
			request.RetryUnavailable = true
			storetest.MustEnqueueEmbedding(t, s, request)
			status, err = s.EmbeddingJobByID(t.Context(), job.ID)
			require.NoError(t, err)
			if failure == processingstore.EmbeddingFailureInputRejected {
				require.Equal(t, "failed", status.State)
				return
			}
			require.Equal(t, "retry_wait", status.State)
			claim, work, found, err := s.ClaimEmbeddingWork(t.Context(), job.ID, "retry-test", at, time.Minute, []string{request.Descriptor.Fingerprint})
			require.NoError(t, err)
			require.True(t, found)
			require.Equal(t, int64(4), claim.Epoch)
			require.NoError(t, s.FailEmbeddingWork(t.Context(), claim, work, failure, processingstore.EmbeddingAttemptReceipt{AttemptID: job.ID}, at))
			status, err = s.EmbeddingJobByID(t.Context(), job.ID)
			require.NoError(t, err)
			require.Equal(t, "retry_wait", status.State)
		})
	}
}

func TestEnqueueEmbeddingJobRejectsInvalidImageGeneration(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, message string
		mutate        func(*processingstore.EmbeddingJobRequest)
	}{
		{"unknown policy", "unknown image embedding producer policy", func(r *processingstore.EmbeddingJobRequest) {
			r.InputGeneration.ChunkPolicyFingerprint = storetest.TestSHA256([]byte("15:image/grid/v999"))
		}},
		{"another binding", "image generation does not match exact processing profile binding identity", func(r *processingstore.EmbeddingJobRequest) { r.BindingID = "other-image" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := storetest.NewImageEmbeddingCatalogFixture(t)
			invalid := f.Request
			tc.mutate(&invalid)
			_, err := f.S.EnqueueEmbeddingJob(t.Context(), invalid)
			require.ErrorContains(t, err, tc.message)
		})
	}
}

func TestEmbeddingJobUnavailableRequeuePostgres(t *testing.T) {
	t.Parallel()
	source, version, profile, _ := storetest.NewEmbeddingCatalogFixture(t)
	request := storetest.EmbeddingJobTestRequest(t, source, version, profile, "postgres-retry")
	job := storetest.MustEnqueueEmbedding(t, source, request)
	at := time.Now().UTC()
	for range 3 {
		claim, work, found, err := source.ClaimEmbeddingWork(t.Context(), job.ID, "retry-test", at, time.Minute, []string{request.Descriptor.Fingerprint})
		require.NoError(t, err)
		require.True(t, found)
		require.NoError(t, source.FailEmbeddingWork(t.Context(), claim, work, processingstore.EmbeddingFailureProviderUnavailable, processingstore.EmbeddingAttemptReceipt{AttemptID: job.ID}, at))
		at = at.Add(2 * time.Minute)
	}
	target, setup := storetest.CopyRetentionStore(t, source)
	var role string
	require.NoError(t, target.DB.QueryRowContext(t.Context(), `SELECT current_user`).Scan(&role))
	_, err := setup.ExecContext(t.Context(), `GRANT UPDATE(state,claim_owner,lease_expires_at,available_at,failure_code,updated_at) ON documents.embedding_jobs TO "`+role+`"`)
	require.NoError(t, err)
	now := at.Format(corestore.TimestampLayout)
	require.NoError(t, target.WithStorageTx(t.Context(), func(tx *sql.Tx) error {
		return target.RequeueUnavailableEmbeddingJob(t.Context(), tx, job.ID, now)
	}))
	var state string
	var count, epoch int
	var owner, lease, code sql.NullString
	require.NoError(t, target.DB.QueryRowContext(t.Context(), `SELECT state,claim_count,claim_epoch,claim_owner,lease_expires_at,failure_code FROM embedding_jobs WHERE job_id=$1`, job.ID).Scan(&state, &count, &epoch, &owner, &lease, &code))
	require.Equal(t, 3, count)
	require.Equal(t, 3, epoch)
	require.Equal(t, "retry_wait", state)
	require.False(t, owner.Valid || lease.Valid)
	require.Equal(t, string(processingstore.EmbeddingFailureProviderUnavailable), code.String)
	_, _, found, err := target.ClaimEmbeddingWork(t.Context(), job.ID, "recovered-worker", at, time.Minute, []string{request.Descriptor.Fingerprint})
	require.NoError(t, err)
	require.True(t, found)
}

func TestEnqueueEmbeddingJobMissingImagePreview(t *testing.T) {
	t.Parallel()
	f := storetest.NewImageEmbeddingCatalogFixture(t)
	storetest.MustExec(t, f.S.DB, `DELETE FROM visual_preview_generations WHERE content_version_id=?`, f.Node.CurrentVersionID)
	_, err := f.S.EnqueueEmbeddingJob(t.Context(), f.Request)
	require.ErrorIs(t, err, corestore.ErrNotFound)
}

func TestEnqueueEmbeddingJobRejectsNewerPreview(t *testing.T) {
	t.Parallel()
	f := storetest.NewImageEmbeddingCatalogFixture(t)
	fingerprints, err := document.CurrentPhotoQualityFingerprints()
	require.NoError(t, err)
	preview, err := f.S.VisualPreviewGenerationByRecipe(t.Context(), f.Node.CurrentVersionID, fingerprints.GridRecipe)
	require.NoError(t, err)
	canonical := bytes.ReplaceAll(preview.CanonicalResult, []byte("visual-preview/v1"), []byte("visual-preview/v999"))
	checksum := storetest.TestSHA256(canonical)
	storetest.MustExec(t, f.S.DB, `DROP TRIGGER visual_preview_generations_immutable_update`)
	storetest.MustExec(t, f.S.DB, `DELETE FROM visual_preview_heads WHERE content_version_id=?`, f.Node.CurrentVersionID)
	storetest.MustExec(t, f.S.DB, `UPDATE visual_preview_generations SET canonical_result=?,checksum=?,generation_id=?,contract_version=? WHERE content_version_id=?`, canonical, checksum, processingstore.VisualPreviewGenerationID(f.Node.CurrentVersionID, preview.RecipeFingerprint, checksum), "visual-preview/v999", f.Node.CurrentVersionID)
	f.Request.InputGeneration.EvidenceFingerprint = checksum
	f.Request.InputGeneration.ID = processingstore.ImageEmbeddingGenerationID(f.Node.CurrentVersionID, f.Request.Profile.Fingerprint, f.Request.BindingID, checksum)
	_, err = f.S.VisualPreviewGenerationByRecipe(t.Context(), f.Node.CurrentVersionID, preview.RecipeFingerprint)
	require.ErrorContains(t, err, "canonical identity validation")
	_, err = f.S.EnqueueEmbeddingJob(t.Context(), f.Request)
	require.ErrorContains(t, err, "canonical identity validation")
}
