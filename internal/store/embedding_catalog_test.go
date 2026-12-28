package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
	docsqlite "go.kenn.io/docbank/sqlite"
	"go.kenn.io/docbank/sqlite/modernc"
)

func TestEmbeddingExecutableSpacesSecondQueryCancellation(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ready := make(chan struct{})
	close(ready)
	called := false
	reader := New(&corestore.Core{DB: sql.OpenDB(photoSearchBeginConnector{db: s.DB, start: func() {}, release: ready, query: func(query string) {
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

func checkEmbeddingCatalogDeduplicatesExactSetsButFencesAttachmentContext(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s, versionID, profile, attachmentID := seedEmbeddingCatalog(t, open(t))
	record := embeddingSetFixture(t.Context(), s, versionID, profile.Fingerprint, document.EmbeddingInputRenditionChunk, "chunk", attachmentID)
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
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT version_id FROM content_versions WHERE version_id<>$1 AND blob_hash=$2 ORDER BY version_id LIMIT 1`, versionID, catalogSourceHash).Scan(&secondVersion))
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT build_id FROM rendition_attachments WHERE attachment_id=$1`, attachmentID).Scan(&buildID))
	secondAttachment := testSHA256([]byte("second-embedding-attachment"))
	secondAttachmentRecord := processingstore.RenditionAttachmentRecord{
		ID: secondAttachment, VaultID: s.VaultID(), ContentVersionID: secondVersion,
		BuildID: buildID, Profile: profile, AttachedAt: embeddingCatalogTime,
	}
	require.NoError(t, publishRenditionForTest(
		t, s, secondAttachmentRecord, embeddingCatalogTime, testSHA256([]byte("second-embedding-lexical-generation")),
	))
	second := embeddingSetFixture(t.Context(), s, secondVersion, profile.Fingerprint, document.EmbeddingInputRenditionChunk, "chunk", secondAttachment)
	require.NoError(t, s.StageEmbeddingSet(t.Context(), second))
	assert.NotEqual(t, record.InputGeneration.ID, second.InputGeneration.ID)
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM embedding_input_generations`).Scan(&generations))
	assert.Equal(t, 2, generations, "attachment identities must not share catalog generation authority")
}

func TestEmbeddingGenerationOriginCanBeReusedAcrossConsentLanes(t *testing.T) {
	t.Parallel()
	s, versionID, profile, attachmentID := newEmbeddingCatalogFixture(t)

	automatic := embeddingSetFixture(t.Context(), s, versionID, profile.Fingerprint,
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
	s, versionID, profile, attachmentID := newEmbeddingCatalogFixture(t)
	record := embeddingSetFixture(t.Context(), s, versionID, profile.Fingerprint,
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

func checkEmbeddingCatalogLeasedStageAndPublishAreAtomicallyFenced(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s, versionID, profile, _ := seedEmbeddingCatalog(t, open(t))
	record := embeddingSetFixture(t.Context(), s, versionID, profile.Fingerprint,
		document.EmbeddingInputOriginalFile, "optional", "")
	require.NoError(t, s.StageEmbeddingSet(t.Context(), record))

	root := processingstore.CurrentRenditionRoot{
		ID: "embedding-worker-attempt", Kind: processingstore.RenditionRootWorkerLease,
		TargetKind: processingstore.RenditionRootEmbeddingGeneration, TargetID: record.InputGeneration.ID,
		FencingToken: 1, RecordedAt: embeddingCatalogTime,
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
		DisclosureFingerprint:   workerOptionalEmbeddingBinding(t, profile).DisclosureFingerprint,
		InputClasses:            []string{string(document.EmbeddingInputOriginalFile)},
		RetainedArtifactClasses: []string{"embedding_vector_set"},
	}
	grantConsentFor(t, s, consent)
	prior, err := s.AuthorizeProviderOperation(t.Context(), consent)
	require.NoError(t, err)
	head := processingstore.EmbeddingHeadRecord{
		FencingToken: 1,
		Key:          processingstore.EmbeddingHeadKey{ContentVersionID: versionID, BindingID: record.BindingID, InputKind: record.InputKind},
		SetID:        record.ID, VectorSpaceID: record.VectorSpace.ID,
		ProcessingProfileFingerprint: profile.Fingerprint, PublishedAt: embeddingCatalogTime,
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

	revokeConsentFor(t, s, consent)
	_, err = s.PublishEmbeddingHeadWithLease(t.Context(), head, consent, prior,
		root.ID, root.FencingToken, at.Add(time.Second))
	require.ErrorIs(t, err, processingstore.ErrProcessingConsentRevoked)
	assert.Equal(t, record.ID, embeddingHeadSetIDForTest(t, s, versionID, profile.Fingerprint, record.BindingID, record.InputKind))
}

func TestEmbeddingJobCatalogClaimsRetriesAndResumesDurably(t *testing.T) {
	t.Parallel()
	s, versionID, profile, _ := newEmbeddingCatalogFixture(t)
	record := embeddingSetFixture(t.Context(), s, versionID, profile.Fingerprint,
		document.EmbeddingInputOriginalFile, "optional", "")
	binding := workerOptionalEmbeddingBinding(t, profile)
	consent := grantEmbeddingConsent(t, s, profile, binding, "operator:embedding-worker")
	job, err := s.EnqueueEmbeddingJob(t.Context(), processingstore.EmbeddingJobRequest{
		ContentVersionID: versionID, Profile: profile, BindingID: binding.Name,
		Descriptor: record.VectorSpace.Descriptor, InputGeneration: record.InputGeneration,
		Authorization: consent,
	})
	require.NoError(t, err)

	at := time.Now().UTC()
	_, _, found, err := s.ClaimNextEmbeddingWork(t.Context(), "unconfigured-worker", at, 5*time.Minute, []string{fakeHash("different-runtime")})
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

	restored, err := Open(t.Context(), s.path, s.Driver)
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

func checkEmbeddingJobCatalogClaimsExactRequestedJob(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s, versionID, profile, _ := seedEmbeddingCatalog(t, open(t))
	firstRequest := embeddingJobTestRequest(t, s, versionID, profile, "target-first")
	secondRequest := embeddingJobTestRequest(t, s, versionID, profile, "target-second")
	first := mustEnqueueEmbedding(t, s, firstRequest)
	second := mustEnqueueEmbedding(t, s, secondRequest)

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
	source, versionID, profile, _ := newEmbeddingCatalogFixture(t)
	record := embeddingSetFixture(t.Context(), source, versionID, profile.Fingerprint,
		document.EmbeddingInputOriginalFile, "optional", "")
	binding := workerOptionalEmbeddingBinding(t, profile)
	consent := grantEmbeddingConsent(t, source, profile, binding, "operator:embedding-rebuild")
	request := processingstore.EmbeddingJobRequest{ContentVersionID: versionID, Profile: profile, BindingID: binding.Name,
		Descriptor: record.VectorSpace.Descriptor, InputGeneration: record.InputGeneration, Authorization: consent}
	mustEnqueueEmbedding(t, source, request)
	at := time.Now().UTC()
	_, _, found, err := source.ClaimNextEmbeddingWork(t.Context(), "worker-before-backup", at, 5*time.Minute, []string{request.Descriptor.Fingerprint})
	require.NoError(t, err)
	require.True(t, found)

	metadata := exportMetadata(t, source)
	assert.NotContains(t, string(metadata), `"type":"embedding_job"`,
		"jobs are rebuildable operational state, not portable authority")
	target := newTestStore(t)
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
	reconciled, err := target.ReconcileEmbeddingJobs(t.Context(), processingstore.EmbeddingReconcileRequest{Mutate: embeddingTestMutation,
		At: time.Now().UTC(), Limit: 100,
		DescriptorFingerprints: []string{request.Descriptor.Fingerprint},
	})
	require.NoError(t, err)
	assert.Positive(t, reconciled.Enqueued)
	require.NoError(t, target.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM embedding_jobs`).Scan(&jobs))
	assert.Equal(t, reconciled.Enqueued, jobs, "reconciliation deterministically rebuilds operational jobs")
	resumed, _ := claimEmbeddingWork(t, target, "worker-after-restore", at.Add(6*time.Minute), 5*time.Minute, request.Descriptor.Fingerprint)
	assert.Positive(t, resumed.Epoch,
		"restore rebuilds both the operational job and its vault-local lease sequence")
}

func checkEmbeddingJobReconciliationRequiresCurrentAuthorityAndFreshConsent(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s, versionID, profile, _ := seedEmbeddingCatalog(t, open(t))
	request := embeddingJobTestRequest(t, s, versionID, profile, "reconcile")
	job := mustEnqueueEmbedding(t, s, request)
	mustExec(t, s.DB, `DELETE FROM embedding_jobs WHERE job_id=$1`, job.ID)

	result, err := s.ReconcileEmbeddingJobs(t.Context(), processingstore.EmbeddingReconcileRequest{Mutate: embeddingTestMutation,
		At: time.Now().UTC(), Limit: 1,
		DescriptorFingerprints: []string{request.Descriptor.Fingerprint},
	})
	require.NoError(t, err)
	assert.Equal(t, 1, result.Examined)
	assert.Equal(t, 2, result.Enqueued)

	mustExec(t, s.DB, `DELETE FROM embedding_jobs`)
	revokeConsentFor(t, s, request.Authorization)
	result, err = s.ReconcileEmbeddingJobs(t.Context(), processingstore.EmbeddingReconcileRequest{Mutate: embeddingTestMutation,
		At: time.Now().UTC(), Limit: 1,
		DescriptorFingerprints: []string{request.Descriptor.Fingerprint},
	})
	require.NoError(t, err)
	assert.Zero(t, result.Enqueued)
}

func checkEmbeddingJobReconciliationRequiresExactChunkBindingPolicy(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s, versionID, profile, attachmentID := seedEmbeddingCatalog(t, open(t))
	record := embeddingSetFixture(t.Context(), s, versionID, profile.Fingerprint,
		document.EmbeddingInputRenditionChunk, "chunk", attachmentID)
	var err error
	record, err = processingstore.NormalizeEmbeddingSetRecord(record)
	require.NoError(t, err)
	binding := workerProfileEmbeddingBinding(t, profile, "chunk")
	consent := grantEmbeddingConsent(t, s, profile, binding, "operator:chunk-reconcile")
	_, err = s.EnqueueEmbeddingJob(t.Context(), processingstore.EmbeddingJobRequest{ContentVersionID: versionID,
		Profile: profile, BindingID: binding.Name, Descriptor: record.VectorSpace.Descriptor,
		InputGeneration: record.InputGeneration, Authorization: consent})
	require.NoError(t, err)
	mustExec(t, s.DB, `DELETE FROM embedding_jobs`)

	result, err := s.ReconcileEmbeddingJobs(t.Context(), processingstore.EmbeddingReconcileRequest{Mutate: embeddingTestMutation,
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
	mustExec(t, s.DB, `DELETE FROM embedding_jobs`)
	hydrated := false
	result, err = s.ReconcileEmbeddingJobs(t.Context(), processingstore.EmbeddingReconcileRequest{Mutate: embeddingTestMutation,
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

func checkEmbeddingJobLeaseCannotRenewAfterExpiry(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s, versionID, profile, _ := seedEmbeddingCatalog(t, open(t))
	request := embeddingJobTestRequest(t, s, versionID, profile, "lease-expiry")
	mustEnqueueEmbedding(t, s, request)
	at := time.Now().UTC()
	claim, work, found, err := s.ClaimNextEmbeddingWork(t.Context(), "worker-expiry", at, time.Minute, []string{request.Descriptor.Fingerprint})
	require.NoError(t, err)
	require.True(t, found)

	_, err = s.RenewEmbeddingWork(t.Context(), claim, at.Add(time.Minute), time.Minute)
	require.ErrorIs(t, err, processingstore.ErrEmbeddingJobFenced)
	err = s.FailEmbeddingWork(t.Context(), claim, work, processingstore.EmbeddingFailureInputRejected,
		processingstore.EmbeddingAttemptReceipt{AttemptID: claim.AttemptID}, at.Add(time.Minute))
	require.ErrorIs(t, err, processingstore.ErrEmbeddingJobFenced)
	resumed, _ := claimEmbeddingWork(t, s, "worker-resume", at.Add(time.Minute), time.Minute, request.Descriptor.Fingerprint)
	assert.Greater(t, resumed.Epoch, claim.Epoch)
}

func checkEmbeddingRetryLookupSkipsStaleVectorSpaces(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	s, version, profile, _ := seedEmbeddingCatalog(t, open(t))
	request := embeddingJobTestRequest(t, s, version, profile, "stale-retry-lookup")
	job := mustEnqueueEmbedding(t, s, request)
	idExpression := "printf('%064x',i)"
	if s.PostgresSchema != "" {
		idExpression = "lpad(to_hex(i),64,'0')"
	}
	mustExec(t, s.DB, `WITH RECURSIVE seq(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM seq WHERE i<10)
		INSERT INTO embedding_jobs (job_id,vault_uid,content_version_id,profile_fingerprint,binding_id,input_kind,generation_id,
			vector_space_id,principal,scope,authorization_grant_id,authorization_incarnation_id,authorization_revocation_fence,
			state,available_at,failure_code,created_at,updated_at)
		SELECT `+idExpression+`,vault_uid,content_version_id,profile_fingerprint,binding_id,input_kind,generation_id,
			vector_space_id,principal,scope,authorization_grant_id,authorization_incarnation_id,authorization_revocation_fence+i,
			'failed',available_at,'provider_unavailable',created_at,updated_at
		FROM seq CROSS JOIN embedding_jobs WHERE job_id=$1`, job.ID)
	mustExec(t, s.DB, `UPDATE embedding_jobs SET failure_code='input_rejected'`)
	current := []string{request.Descriptor.Fingerprint}
	pending, err := s.EmbeddingProviderRetryPending(t.Context(), current)
	require.NoError(t, err)
	require.False(t, pending)
	mustExec(t, s.DB, `UPDATE embedding_jobs SET state='retry_wait',failure_code='provider_unavailable' WHERE job_id=$1`, job.ID)
	pending, err = s.EmbeddingProviderRetryPending(t.Context(), current)
	require.NoError(t, err)
	require.True(t, pending)
	mustExec(t, s.DB, `UPDATE embedding_jobs SET state='failed',failure_code='provider_unavailable'`)
	fingerprints := []string{testSHA256([]byte("different runtime"))}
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

func checkEmbeddingJobProviderUnavailableRetryBudgetIsDurable(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s, versionID, profile, _ := seedEmbeddingCatalog(t, open(t))
	request := embeddingJobTestRequest(t, s, versionID, profile, "durable-retry-budget")
	job := mustEnqueueEmbedding(t, s, request)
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
	mustExec(t, s.DB, `UPDATE embedding_jobs SET state='failed',available_at=$1 WHERE job_id=$2`, at.Format(corestore.TimestampLayout), job.ID)
	require.True(t, pending())
	_, _, found, err := s.ClaimNextEmbeddingWork(t.Context(), "recovered-worker", at, time.Minute, fingerprints)
	require.NoError(t, err)
	require.True(t, found)
	assert.True(t, pending(), "the warning stays while the retry runs")
	mustExec(t, s.DB, `UPDATE nodes SET trashed_at=$1 WHERE id=(SELECT node_id FROM content_versions WHERE version_id=$2)`, time.Now().UTC().Format(corestore.TimestampLayout), versionID)
	assert.False(t, pending(), "trashed work must not keep the daemon running")
	mustExec(t, s.DB, `UPDATE nodes SET trashed_at=NULL WHERE id=(SELECT node_id FROM content_versions WHERE version_id=$1)`, versionID)
	waiting, err := s.EmbeddingProviderRetryPending(t.Context(), []string{testSHA256([]byte("another descriptor"))})
	require.NoError(t, err)
	assert.False(t, waiting, "a worker without the descriptor cannot run this job")
	record := embeddingSetFixture(t.Context(), s, versionID, profile.Fingerprint, document.EmbeddingInputOriginalFile, request.BindingID, "")
	record.InputGeneration = request.InputGeneration
	require.NoError(t, s.StageEmbeddingSet(t.Context(), record))
	require.NoError(t, s.PublishEmbeddingHead(t.Context(), processingstore.EmbeddingHeadRecord{
		FencingToken: 10, Key: processingstore.EmbeddingHeadKey{ContentVersionID: versionID, BindingID: request.BindingID, InputKind: document.EmbeddingInputOriginalFile},
		SetID: record.ID, VectorSpaceID: record.VectorSpace.ID, ProcessingProfileFingerprint: profile.Fingerprint, PublishedAt: embeddingCatalogTime,
	}))
	assert.False(t, pending(), "a published matching head satisfies the job")
}

func checkEmbeddingJobExistingStaleHeadDoesNotSuppressReplacement(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s, versionID, profile, _ := seedEmbeddingCatalog(t, open(t))
	old := embeddingSetFixture(t.Context(), s, versionID, profile.Fingerprint,
		document.EmbeddingInputOriginalFile, "optional", "")
	require.NoError(t, s.StageEmbeddingSet(t.Context(), old))
	require.NoError(t, s.PublishEmbeddingHead(t.Context(), processingstore.EmbeddingHeadRecord{
		FencingToken: 1,
		Key:          processingstore.EmbeddingHeadKey{ContentVersionID: versionID, BindingID: old.BindingID, InputKind: old.InputKind},
		SetID:        old.ID, VectorSpaceID: old.VectorSpace.ID,
		ProcessingProfileFingerprint: profile.Fingerprint, PublishedAt: embeddingCatalogTime,
	}))
	request := embeddingJobTestRequest(t, s, versionID, profile, "replacement-generation")
	mustEnqueueEmbedding(t, s, request)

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
	s, firstVersion, profile, _ := newEmbeddingCatalogFixture(t)
	request := embeddingJobTestRequest(t, s, firstVersion, profile, "queued-prune")
	job := mustEnqueueEmbedding(t, s, request)
	_, _, found, err := s.ClaimNextEmbeddingWork(t.Context(), "worker-prune",
		time.Now().UTC(), time.Hour, []string{request.Descriptor.Fingerprint})
	require.NoError(t, err)
	require.True(t, found)
	var nodeID, revision int64
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT id,revision FROM nodes WHERE current_version_id=?`, firstVersion).Scan(&nodeID, &revision))
	replacementHash := fakeHash("embedding-job-prune-replacement")
	require.NoError(t, s.WithStorageTx(t.Context(), func(tx *sql.Tx) error {
		return s.EnsureBlobTx(t.Context(), tx, replacementHash, 24)
	}))
	updated, _ := mustReplace(t, s, nodeID, revision, replacementHash, 24, "application/pdf")
	_, err = s.PruneContentVersions(t.Context(), nodeID, updated.Revision,
		VersionPruneSelector{VersionIDs: []string{firstVersion}}, true)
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

func embeddingJobTestRequest(tb testing.TB, s *Store, versionID string,
	profile processingstore.ProcessingProfileRecord, generationSeed string,
) processingstore.EmbeddingJobRequest {
	tb.Helper()
	const bindingID = "optional"
	record := embeddingSetFixture(tb.Context(), s, versionID, profile.Fingerprint,
		document.EmbeddingInputOriginalFile, bindingID, "")
	record.InputGeneration.ID = testSHA256([]byte(generationSeed))
	binding := workerOptionalEmbeddingBinding(tb, profile)
	consent := processingstore.ProviderOperationAuthorizationRequest{
		Principal: "operator:" + generationSeed, Scope: "embedding:" + bindingID,
		ProfileFingerprint: profile.Fingerprint, DisclosureFingerprint: binding.DisclosureFingerprint,
		InputClasses: []string{string(binding.InputKind)}, RetainedArtifactClasses: []string{"embedding_vector_set"},
	}
	grantConsentFor(tb, s, consent)
	return processingstore.EmbeddingJobRequest{ContentVersionID: versionID, Profile: profile, BindingID: bindingID,
		Descriptor: record.VectorSpace.Descriptor, InputGeneration: record.InputGeneration, Authorization: consent}
}

// grantEmbeddingConsent consents to one configured embedding binding.
func grantEmbeddingConsent(
	tb testing.TB, s *Store, profile processingstore.ProcessingProfileRecord,
	binding document.EmbeddingBindingV1, principal string,
) processingstore.ProviderOperationAuthorizationRequest {
	tb.Helper()
	consent := processingstore.ProviderOperationAuthorizationRequest{
		Principal: principal, Scope: "embedding:" + binding.Name,
		ProfileFingerprint: profile.Fingerprint, DisclosureFingerprint: binding.DisclosureFingerprint,
		InputClasses: []string{string(binding.InputKind)}, RetainedArtifactClasses: []string{"embedding_vector_set"},
	}
	grantConsentFor(tb, s, consent)
	return consent
}

func mustEnqueueEmbedding(tb testing.TB, s *Store, request processingstore.EmbeddingJobRequest) processingstore.EmbeddingJob {
	tb.Helper()
	job, err := s.EnqueueEmbeddingJob(tb.Context(), request)
	require.NoError(tb, err)
	return job
}

// claimEmbeddingWork claims the next queued job of one runtime, which must exist.
func claimEmbeddingWork(
	tb testing.TB, s *Store, owner string, at time.Time, lease time.Duration, fingerprint string,
) (processingstore.EmbeddingJobClaim, processingstore.EmbeddingJobWork) {
	tb.Helper()
	claim, work, found, err := s.ClaimNextEmbeddingWork(tb.Context(), owner, at, lease, []string{fingerprint})
	require.NoError(tb, err)
	require.True(tb, found)
	return claim, work
}

func workerOptionalEmbeddingBinding(tb testing.TB, profile processingstore.ProcessingProfileRecord) document.EmbeddingBindingV1 {
	tb.Helper()
	return workerProfileEmbeddingBinding(tb, profile, "optional")
}

func workerProfileEmbeddingBinding(tb testing.TB, profile processingstore.ProcessingProfileRecord, name string) document.EmbeddingBindingV1 {
	tb.Helper()
	var canonical document.ProcessingProfileV1
	require.NoError(tb, json.Unmarshal(profile.CanonicalProfile, &canonical))
	for _, binding := range canonical.Embeddings {
		if binding.Name == name {
			return binding
		}
	}
	tb.Fatalf("embedding binding %q not found", name)
	return document.EmbeddingBindingV1{}
}

func TestEmbeddingCatalogRejectsInvalidRowsAndPublicationFences(t *testing.T) {
	t.Parallel()
	s, versionID, profile, _ := newEmbeddingCatalogFixture(t)
	base := embeddingSetFixture(t.Context(), s, versionID, profile.Fingerprint, document.EmbeddingInputOriginalFile, "optional", "")

	for _, testCase := range []struct {
		name   string
		mutate func(*processingstore.EmbeddingSetRecord)
	}{
		{"corrupt payload", func(value *processingstore.EmbeddingSetRecord) {
			value.VectorSet.Payload[len(value.VectorSet.Payload)-1] ^= 1
		}},
		{"wrong vector space", func(value *processingstore.EmbeddingSetRecord) {
			value.VectorSet.VectorSpaceID = fakeHash("wrong-space")
		}},
		{"checksum mismatch", func(value *processingstore.EmbeddingSetRecord) { value.VectorSet.PayloadChecksum = fakeHash("wrong") }},
		{"identity mismatch", func(value *processingstore.EmbeddingSetRecord) { value.VectorSet.ID = fakeHash("wrong-id") }},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			record := cloneEmbeddingSetRecord(base)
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
			value.ProcessingProfileFingerprint = fakeHash("missing-profile")
		}, "profile fingerprint"},
		{"space", func(value *processingstore.EmbeddingHeadRecord) { value.VectorSpaceID = fakeHash("missing-space") }, "vector-space ID"},
		{"unfenced", func(value *processingstore.EmbeddingHeadRecord) { value.FencingToken = 0 }, "fencing token"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			head := processingstore.EmbeddingHeadRecord{
				FencingToken: 1,
				Key:          processingstore.EmbeddingHeadKey{ContentVersionID: versionID, BindingID: "optional", InputKind: document.EmbeddingInputOriginalFile},
				SetID:        base.ID, VectorSpaceID: base.VectorSpace.ID,
				ProcessingProfileFingerprint: profile.Fingerprint, PublishedAt: embeddingCatalogTime,
			}
			testCase.mutate(&head)
			err := s.PublishEmbeddingHead(t.Context(), head)
			require.ErrorContains(t, err, testCase.want)
		})
	}
}

func TestEmbeddingCatalogRejectsLegacyGenerationShapeAsPolicyAuthority(t *testing.T) {
	t.Parallel()
	s, versionID, profile, attachmentID := newEmbeddingCatalogFixture(t)
	record := embeddingSetFixture(t.Context(), s, versionID, profile.Fingerprint, document.EmbeddingInputRenditionChunk, "chunk", attachmentID)
	legacy := append([]byte(nil), record.InputGeneration.GenerationJSON[:len(record.InputGeneration.GenerationJSON)-1]...)
	legacy = append(legacy, []byte(`,"tokenizer_identity":{"name":"catalog-runes","revision":"v1"}}`)...)
	record.InputGeneration.GenerationJSON = legacy
	err := s.StageEmbeddingSet(t.Context(), record)
	require.ErrorContains(t, err, "decode embedding input generation")
}

func TestEmbeddingCatalogMetadataRoundTripsDeterministically(t *testing.T) {
	t.Parallel()
	s, versionID, profile, attachmentID := newEmbeddingCatalogFixture(t)
	record := embeddingSetFixture(t.Context(), s, versionID, profile.Fingerprint, document.EmbeddingInputOriginalFile, "optional", "")
	require.NoError(t, s.StageEmbeddingSet(t.Context(), record))
	require.NoError(t, s.PublishEmbeddingHead(t.Context(), processingstore.EmbeddingHeadRecord{
		FencingToken: 1,
		Key:          processingstore.EmbeddingHeadKey{ContentVersionID: versionID, BindingID: "optional", InputKind: document.EmbeddingInputOriginalFile},
		SetID:        record.ID, VectorSpaceID: record.VectorSpace.ID,
		ProcessingProfileFingerprint: profile.Fingerprint, PublishedAt: embeddingCatalogTime,
	}))
	chunk := embeddingSetFixture(t.Context(), s, versionID, profile.Fingerprint, document.EmbeddingInputRenditionChunk, "chunk", attachmentID)
	require.NoError(t, s.StageEmbeddingSet(t.Context(), chunk))
	require.NoError(t, s.PublishEmbeddingHead(t.Context(), processingstore.EmbeddingHeadRecord{
		FencingToken: 1,
		Key:          processingstore.EmbeddingHeadKey{ContentVersionID: versionID, BindingID: "chunk", InputKind: document.EmbeddingInputRenditionChunk},
		SetID:        chunk.ID, VectorSpaceID: chunk.VectorSpace.ID,
		ProcessingProfileFingerprint: profile.Fingerprint, PublishedAt: embeddingCatalogTime,
	}))
	for _, root := range []processingstore.CurrentRenditionRoot{
		{ID: "embedding-roundtrip-set", Kind: processingstore.RenditionRootRetention,
			TargetKind: processingstore.RenditionRootEmbeddingSet, TargetID: chunk.ID,
			FencingToken: 1, RecordedAt: embeddingCatalogTime},
		{ID: "embedding-roundtrip-generation", Kind: processingstore.RenditionRootRetention,
			TargetKind: processingstore.RenditionRootEmbeddingGeneration, TargetID: chunk.InputGeneration.ID,
			FencingToken: 1, RecordedAt: embeddingCatalogTime},
		{ID: "embedding-roundtrip-vector-set", Kind: processingstore.RenditionRootRetention,
			TargetKind: processingstore.RenditionRootEmbeddingVectorSet, TargetID: chunk.VectorSet.ID,
			FencingToken: 1, RecordedAt: embeddingCatalogTime},
		{ID: "embedding-roundtrip-payload", Kind: processingstore.RenditionRootRetention,
			TargetKind: processingstore.RenditionRootEmbeddingPayload, TargetID: chunk.VectorSet.PayloadBlobHash,
			FencingToken: 1, RecordedAt: embeddingCatalogTime},
	} {
		require.NoError(t, s.PutCurrentRenditionRoot(t.Context(), root))
	}

	var first, second bytes.Buffer
	require.NoError(t, s.ExportMetadata(t.Context(), &first))
	require.NoError(t, s.ExportMetadata(t.Context(), &second))
	assert.Equal(t, first.Bytes(), second.Bytes())
	assert.NotContains(t, first.String(), "synthetic source pdf")
	assert.NotContains(t, first.String(), "input text")

	restored := newTestStoreWithDriver(t, modernc.Driver{})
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
	roundTrip := exportMetadata(t, restored)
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
	s, versionID, profile, _ := newEmbeddingCatalogFixture(t)
	record := embeddingSetFixture(t.Context(), s, versionID, profile.Fingerprint, document.EmbeddingInputOriginalFile, "optional", "")
	require.NoError(t, s.StageEmbeddingSet(t.Context(), record))
	require.NoError(t, s.PublishEmbeddingHead(t.Context(), processingstore.EmbeddingHeadRecord{
		FencingToken: 1,
		Key:          processingstore.EmbeddingHeadKey{ContentVersionID: versionID, BindingID: "optional", InputKind: document.EmbeddingInputOriginalFile},
		SetID:        record.ID, VectorSpaceID: record.VectorSpace.ID,
		ProcessingProfileFingerprint: profile.Fingerprint, PublishedAt: embeddingCatalogTime,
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
	mustTrash(t, s, nodeID, revision)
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
			s, versionID, profile, _ := newEmbeddingCatalogFixture(t)
			record := embeddingSetFixture(t.Context(), s, versionID, profile.Fingerprint, document.EmbeddingInputOriginalFile, "optional", "")
			require.NoError(t, s.StageEmbeddingSet(t.Context(), record))
			var nodeID, revision int64
			require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT id,revision FROM nodes WHERE current_version_id=?`, versionID).Scan(&nodeID, &revision))
			mustTrash(t, s, nodeID, revision)
			root := processingstore.CurrentRenditionRoot{
				ID: "embedding-root-" + strings.ReplaceAll(testCase.name, " ", "-"), Kind: testCase.kind,
				TargetKind: testCase.targetKind, TargetID: testCase.target(record), FencingToken: 1,
				RecordedAt: embeddingCatalogTime,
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
		s, versionID, profile, _ := newEmbeddingCatalogFixture(t)
		record := embeddingSetFixture(t.Context(), s, versionID, profile.Fingerprint, document.EmbeddingInputOriginalFile, "optional", "")
		require.NoError(t, s.StageEmbeddingSet(t.Context(), record))
		var nodeID, revision int64
		require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT id,revision FROM nodes WHERE current_version_id=?`, versionID).Scan(&nodeID, &revision))
		mustTrash(t, s, nodeID, revision)
		root := processingstore.CurrentRenditionRoot{
			ID: "expired-embedding-reader", Kind: processingstore.RenditionRootReaderLease,
			TargetKind: processingstore.RenditionRootEmbeddingSet, TargetID: record.ID, FencingToken: 1,
			RecordedAt: embeddingCatalogTime, ExpiresAt: "2020-08-25T10:00:00.000000000Z",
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
	s, firstVersion, profile, firstAttachment := newEmbeddingCatalogFixture(t)
	var versionID, buildID string
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT version_id FROM content_versions WHERE version_id<>? AND blob_hash=? ORDER BY version_id LIMIT 1`, firstVersion, catalogSourceHash).Scan(&versionID))
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT build_id FROM rendition_attachments WHERE attachment_id=?`, firstAttachment).Scan(&buildID))
	attachmentID := testSHA256([]byte("pruned-embedding-attachment"))
	attachment := processingstore.RenditionAttachmentRecord{
		ID: attachmentID, VaultID: s.VaultID(), ContentVersionID: versionID, BuildID: buildID,
		Profile: profile, AttachedAt: embeddingCatalogTime,
	}
	require.NoError(t, publishRenditionForTest(
		t, s, attachment, embeddingCatalogTime, testSHA256([]byte("pruned-embedding-lexical-generation")),
	))
	records := []processingstore.EmbeddingSetRecord{
		embeddingSetFixture(t.Context(), s, versionID, profile.Fingerprint, document.EmbeddingInputOriginalFile, "optional", ""),
		embeddingSetFixture(t.Context(), s, versionID, profile.Fingerprint, document.EmbeddingInputRenditionChunk, "chunk", attachmentID),
	}
	for _, record := range records {
		require.NoError(t, s.StageEmbeddingSet(t.Context(), record))
		require.NoError(t, s.PublishEmbeddingHead(t.Context(), processingstore.EmbeddingHeadRecord{
			FencingToken: 1,
			Key:          processingstore.EmbeddingHeadKey{ContentVersionID: versionID, BindingID: record.BindingID, InputKind: record.InputKind},
			SetID:        record.ID, VectorSpaceID: record.VectorSpace.ID,
			ProcessingProfileFingerprint: profile.Fingerprint, PublishedAt: embeddingCatalogTime,
		}))
	}
	var nodeID, revision int64
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT id,revision FROM nodes WHERE current_version_id=?`, versionID).Scan(&nodeID, &revision))
	replacementHash := fakeHash("e3")
	require.NoError(t, s.WithStorageTx(t.Context(), func(tx *sql.Tx) error { return s.EnsureBlobTx(t.Context(), tx, replacementHash, 24) }))
	updated, _ := mustReplace(t, s, nodeID, revision, replacementHash, 24, "application/pdf")
	result, err := s.PruneContentVersions(t.Context(), nodeID, updated.Revision, VersionPruneSelector{VersionIDs: []string{versionID}}, true)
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
	evidenceHash := testSHA256(records[1].InputGeneration.EvidenceJSON)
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
	s, sourceVersion, profile, _ := newEmbeddingCatalogFixture(t)
	var deletedVersion string
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT version_id FROM content_versions WHERE version_id<>? AND blob_hash=? ORDER BY version_id LIMIT 1`, sourceVersion, catalogSourceHash).Scan(&deletedVersion))
	third := mustFile(t, s, s.RootID(), "shared-embedding-consumer.pdf", catalogSourceHash, int64(len(catalogBlobContents[catalogSourceHash])), "application/pdf")
	record := embeddingSetFixture(t.Context(), s, sourceVersion, profile.Fingerprint, document.EmbeddingInputOriginalFile, "optional", "")
	require.NoError(t, s.StageEmbeddingSet(t.Context(), record))
	deletedSetID := fakeHash("deleted-shared-version-embedding-set")
	survivingSetID := fakeHash("surviving-shared-version-embedding-set")
	for setID, versionID := range map[string]string{deletedSetID: deletedVersion, survivingSetID: third.CurrentVersionID} {
		mustExec(t, s.DB, `INSERT INTO embedding_sets(
		embedding_set_id,vault_uid,binding_id,input_kind,content_version_id,
		profile_fingerprint,embedding_input_fingerprint,vector_space_id,
		input_generation_id,vector_set_id,created_at)
		SELECT ?,vault_uid,binding_id,input_kind,?,profile_fingerprint,
		embedding_input_fingerprint,vector_space_id,input_generation_id,vector_set_id,created_at
		FROM embedding_sets WHERE embedding_set_id=?`, setID, versionID, record.ID)
	}

	roots := []processingstore.CurrentRenditionRoot{
		{ID: "deleted-set-pin", Kind: processingstore.RenditionRootBackupPin, TargetKind: processingstore.RenditionRootEmbeddingSet, TargetID: deletedSetID, FencingToken: 1, RecordedAt: embeddingCatalogTime},
		{ID: "shared-generation-lease", Kind: processingstore.RenditionRootReaderLease, TargetKind: processingstore.RenditionRootEmbeddingGeneration, TargetID: record.InputGeneration.ID, FencingToken: 1, RecordedAt: embeddingCatalogTime, ExpiresAt: "2099-08-25T10:00:00.000000000Z"},
		{ID: "shared-vector-pin", Kind: processingstore.RenditionRootBackupPin, TargetKind: processingstore.RenditionRootEmbeddingVectorSet, TargetID: record.VectorSet.ID, FencingToken: 1, RecordedAt: embeddingCatalogTime},
		{ID: "shared-payload-pin", Kind: processingstore.RenditionRootRetention, TargetKind: processingstore.RenditionRootEmbeddingPayload, TargetID: record.VectorSet.PayloadBlobHash, FencingToken: 1, RecordedAt: embeddingCatalogTime},
	}
	for _, root := range roots {
		require.NoError(t, s.PutCurrentRenditionRoot(t.Context(), root))
	}

	var deletedNodeID, deletedRevision int64
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT id,revision FROM nodes WHERE current_version_id=?`, deletedVersion).Scan(&deletedNodeID, &deletedRevision))
	replacementHash := fakeHash("shared-authority-replacement")
	require.NoError(t, s.WithStorageTx(t.Context(), func(tx *sql.Tx) error { return s.EnsureBlobTx(t.Context(), tx, replacementHash, 24) }))
	updated, _ := mustReplace(t, s, deletedNodeID, deletedRevision, replacementHash, 24, "application/pdf")
	_, err := s.PruneContentVersions(t.Context(), deletedNodeID, updated.Revision, VersionPruneSelector{VersionIDs: []string{deletedVersion}}, true)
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
		mustTrash(t, s, nodeID, revision)
	}
	plan, err := s.DerivativeGCPlan(t.Context())
	require.NoError(t, err)
	assert.Empty(t, plan.EmbeddingSets, "shared generation/vector/payload roots must retain their surviving consumer")
}

func TestEmbeddingCatalogMetadataRejectsCorruptionAndOversizedCounts(t *testing.T) {
	t.Parallel()
	s, versionID, profile, _ := newEmbeddingCatalogFixture(t)
	record := embeddingSetFixture(t.Context(), s, versionID, profile.Fingerprint, document.EmbeddingInputOriginalFile, "optional", "")
	require.NoError(t, s.StageEmbeddingSet(t.Context(), record))
	exported := exportMetadata(t, s)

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
			target := newTestStore(t)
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
	s, err := Open(t.Context(), path)
	require.NoError(t, err)
	require.NoError(t, s.Close())
	driver := corestore.DefaultSQLiteDriver()
	db, err := driver.Open(path, docsqlite.OpenOptions{
		Access: docsqlite.ReadWriteExisting, TransactionMode: docsqlite.Immediate,
	})
	require.NoError(t, err)
	mustExec(t, db, `ALTER TABLE embedding_sets ADD COLUMN unexpected TEXT`)
	require.NoError(t, db.Close())

	_, err = Open(t.Context(), path, driver)
	require.ErrorContains(t, err, "embedding catalog schema")
}

const embeddingCatalogTime = "2026-08-25T10:00:00.000000000Z"

func embeddingHeadSetIDForTest(
	t *testing.T, s *Store, versionID, profileFingerprint, bindingID string, kind processingstore.EmbeddingInputKind,
) string {
	t.Helper()
	var setID string
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT embedding_set_id FROM embedding_heads
		WHERE content_version_id=$1 AND profile_fingerprint=$2 AND binding_id=$3 AND input_kind=$4`,
		versionID, profileFingerprint, bindingID, kind).Scan(&setID))
	return setID
}

func newEmbeddingCatalogFixture(tb testing.TB) (*Store, string, processingstore.ProcessingProfileRecord, string) {
	tb.Helper()
	return seedEmbeddingCatalog(tb, newTestStore(tb))
}

func seedEmbeddingCatalog(tb testing.TB, s *Store) (*Store, string, processingstore.ProcessingProfileRecord, string) {
	tb.Helper()
	versions := seedRenditionCatalogVersions(tb, s)
	profile := embeddingCatalogProfile(tb)
	build := catalogRenditionBuild(s, profile)
	build.EvidenceChecksum = embeddingCatalogEvidence(tb).Checksum
	require.NoError(tb, s.StageRenditionBuild(tb.Context(), build))
	attachment := processingstore.RenditionAttachmentRecord{
		ID: catalogAttachmentFirst, VaultID: s.VaultID(), ContentVersionID: versions[0],
		BuildID: build.ID, Profile: profile, AttachedAt: embeddingCatalogTime,
	}
	require.NoError(tb, publishRenditionForTest(
		tb, s, attachment, embeddingCatalogTime, testSHA256([]byte("embedding-catalog-lexical-generation")),
	))
	return s, versions[0], profile, attachment.ID
}

func embeddingSetFixture(
	ctx context.Context,
	s *Store, versionID, profileFingerprint string, kind processingstore.EmbeddingInputKind, bindingID, attachmentID string,
) processingstore.EmbeddingSetRecord {
	seed := bindingID + string(kind) + versionID + attachmentID
	var canonicalProfile string
	if err := s.DB.QueryRowContext(ctx, `SELECT canonical_profile FROM processing_profiles WHERE profile_fingerprint=$1`, profileFingerprint).Scan(&canonicalProfile); err != nil {
		panic(err)
	}
	var profile document.ProcessingProfileV1
	if err := json.Unmarshal([]byte(canonicalProfile), &profile); err != nil {
		panic(err)
	}
	var sourceChecksum string
	if err := s.DB.QueryRowContext(ctx, `SELECT blob_hash FROM content_versions WHERE version_id=$1`, versionID).Scan(&sourceChecksum); err != nil {
		panic(err)
	}
	_, fingerprints, err := document.CanonicalProfile(profile)
	if err != nil {
		panic(err)
	}
	var binding document.EmbeddingBindingV1
	for _, candidate := range profile.Embeddings {
		if candidate.Name == bindingID {
			binding = candidate
			break
		}
	}
	descriptor := embeddingCatalogDescriptor()
	space := processingstore.EmbeddingVectorSpaceRecord{
		ID: fingerprints.VectorSpace[bindingID], ContractVersion: processingstore.EmbeddingVectorSpaceContractV1,
		Descriptor: descriptor,
	}
	generation := processingstore.EmbeddingInputGenerationRecord{
		ID:              testSHA256([]byte(seed + "generation")),
		SourceVersionID: versionID, ProcessingProfileFingerprint: profileFingerprint,
		EvidenceFingerprint: testSHA256([]byte(seed + "evidence")), TokenizerFingerprint: testSHA256([]byte(seed + "tokenizer")),
		ChunkPolicyFingerprint: testSHA256([]byte(seed + "chunk-policy")), FormatterFingerprint: testSHA256([]byte(seed + "formatter")),
		AttachmentID: attachmentID, GenerationChecksum: sourceChecksum,
		CreatedAt: embeddingCatalogTime,
	}
	if kind == document.EmbeddingInputRenditionChunk {
		generated, evidence := embeddingCatalogGeneration(profile, fingerprints.EvidenceLexical, attachmentID)
		generation.EvidenceJSON, _, err = document.MarshalNormalizedEvidenceV1(evidence)
		if err != nil {
			panic(err)
		}
		generation.ID = testSHA256([]byte("embedding-generation-attachment/v1\x00" + generated.Checksum + "\x00" + attachmentID))
		generation.GenerationJSON, err = document.MarshalEmbeddingInputGeneration(generated)
		if err != nil {
			panic(err)
		}
		generation.GenerationBlobHash = testSHA256(generation.GenerationJSON)
		generation.GenerationEncodedSize = int64(len(generation.GenerationJSON))
		generation.GenerationChecksum = generated.Checksum
		if err := s.WithStorageTx(ctx, func(tx *sql.Tx) error {
			if err := s.EnsureBlobTx(ctx, tx, testSHA256(generation.EvidenceJSON), int64(len(generation.EvidenceJSON))); err != nil {
				return err
			}
			return s.EnsureBlobTx(ctx, tx, generation.GenerationBlobHash, generation.GenerationEncodedSize)
		}); err != nil {
			panic(err)
		}
		generation.Inputs = make([]processingstore.EmbeddingInputReference, len(generated.Inputs))
		for index, input := range generated.Inputs {
			generation.Inputs[index] = processingstore.EmbeddingInputReference{ID: input.Key, RenderedChecksum: input.Checksum}
		}
	} else {
		generation.Inputs = []processingstore.EmbeddingInputReference{{ID: versionID, RenderedChecksum: sourceChecksum}}
	}
	expectedKeys := make([]string, len(generation.Inputs))
	expectedChecksums := make([]string, len(generation.Inputs))
	if kind == document.EmbeddingInputRenditionChunk {
		generated, err := document.DecodeEmbeddingInputGeneration(generation.GenerationJSON, document.EmbeddingInputGenerationDecodeBounds{
			MaxEncodedBytes: int64(len(generation.GenerationJSON)), MaxInputs: len(generation.Inputs),
		})
		if err != nil {
			panic(err)
		}
		for index, input := range generated.Inputs {
			expectedKeys[index], expectedChecksums[index] = input.Key, input.Checksum
		}
	} else {
		expectedKeys[0], expectedChecksums[0] = versionID, sourceChecksum
	}
	values := make([][]float64, len(expectedKeys))
	for index := range values {
		values[index] = []float64{float64(index + 1), 2, 3, 4, 5, 6, 7, 8}
	}
	canonicalVectors, err := document.NewVectorSetV1(document.VectorSetV1Input{
		VectorSpaceFingerprint: space.ID, Metric: binding.Metric, Normalization: binding.Normalization,
		Dimension: binding.Dimensions, InputKeys: expectedKeys, InputChecksums: expectedChecksums, Values: values,
	})
	if err != nil {
		panic(err)
	}
	payload, payloadChecksum, err := document.EncodeVectorSetV1(canonicalVectors)
	if err != nil {
		panic(err)
	}
	payloadHash := testSHA256(payload)
	if err := s.WithStorageTx(ctx, func(tx *sql.Tx) error { return s.EnsureBlobTx(ctx, tx, payloadHash, int64(len(payload))) }); err != nil {
		panic(err)
	}
	vectorSet := processingstore.EmbeddingVectorSetRecord{
		ID: payloadChecksum, ContractVersion: processingstore.EmbeddingVectorSetContractV1, VectorSpaceID: space.ID,
		PayloadBlobHash: payloadHash, PayloadChecksum: payloadChecksum, Payload: payload,
	}
	return processingstore.EmbeddingSetRecord{
		ID: testSHA256([]byte(seed + "set")), VaultID: s.VaultID(), BindingID: bindingID, InputKind: kind,
		ContentVersionID: versionID, ProcessingProfileFingerprint: profileFingerprint,
		EmbeddingInputFingerprint: fingerprints.EmbeddingInput[bindingID],
		VectorSpace:               space, InputGeneration: generation, VectorSet: vectorSet, CreatedAt: embeddingCatalogTime,
	}
}

type embeddingCatalogTokenizer struct{}

func (embeddingCatalogTokenizer) Identity() document.TokenizerIdentity {
	return document.TokenizerIdentity{Name: "catalog-runes", Revision: "v1"}
}

func (embeddingCatalogTokenizer) PrefixTokenCountsMonotonic() bool { return true }

func (embeddingCatalogTokenizer) Tokenize(text string, limit int) ([]document.TokenBoundary, error) {
	runes := []rune(text)
	if len(runes) > limit {
		return nil, document.ErrTokenizerLimit
	}
	result := make([]document.TokenBoundary, len(runes))
	for index := range runes {
		result[index] = document.TokenBoundary{Start: index, End: index + 1}
	}
	return result, nil
}

func embeddingCatalogEvidence(tb testing.TB) document.NormalizedEvidenceV1 {
	tb.Helper()
	policy, err := document.NewEvidencePolicy(4096)
	require.NoError(tb, err)
	evidence, err := document.NormalizeEvidenceV1(document.SourceEvidenceV1{
		ContractVersion: document.SourceEvidenceContractV1, Completeness: document.EvidenceComplete,
		Family: "pdf", UnitKind: document.EvidenceUnitPage,
		Units: []document.SourceEvidenceUnitV1{
			{Order: 0, Text: "Synthetic evidence", Locator: document.SourceEvidenceLocatorV1{Kind: document.EvidenceLocatorPage, IndexOrigin: document.EvidenceIndexOriginOne, Start: 1, End: 1}},
			{Order: 1, Text: "Second evidence", Locator: document.SourceEvidenceLocatorV1{Kind: document.EvidenceLocatorPage, IndexOrigin: document.EvidenceIndexOriginOne, Start: 2, End: 2}},
		},
	}, policy)
	require.NoError(tb, err)
	return evidence
}

func embeddingCatalogDescriptor() document.EmbeddingDescriptor {
	contract, err := document.NewModelInputContract(document.ModelInputContractConfig{
		Profile: document.ModelInputProfileCustom, CompatibilityID: "synthetic-space",
		Document: document.ModelInputEncoder{Mode: document.ModelInputModeText, Template: "document: {{content}}"},
		Query:    document.ModelInputEncoder{Mode: document.ModelInputModeText, Template: "query: {{content}}"},
	})
	if err != nil {
		panic(err)
	}
	descriptor, err := document.NewEmbeddingDescriptor(document.EmbeddingDescriptor{
		ID: "synthetic-embedding", ContractVersion: document.EmbeddingProviderContractVersion,
		PolicyFingerprint: fakeHash("e1"), TrustBoundary: document.EmbeddingTrustLocalProcess,
		Model: "synthetic-v1", ModelRevision: "2026-08-25", Dimension: 8,
		Metric: document.VectorMetricCosine, Normalization: document.VectorNormalizationNone,
		ScalarEncoding: "float32", DocumentFormatter: "document/v1", QueryFormatter: "query/v1",
		InputKinds:      []document.EmbeddingInputKind{document.EmbeddingInputOriginalFile, document.EmbeddingInputRenditionChunk},
		CompatibilityID: "synthetic-space", SupportsTextQuery: true, ModelInput: contract,
		SupportedRequestModes: []document.ModelInputMode{document.ModelInputModeText},
	})
	if err != nil {
		panic(err)
	}
	return descriptor
}

func embeddingCatalogProfile(tb testing.TB) processingstore.ProcessingProfileRecord {
	tb.Helper()
	descriptor := embeddingCatalogDescriptor()
	base := catalogProcessingProfile(tb, false)
	var profile document.ProcessingProfileV1
	require.NoError(tb, json.Unmarshal(base.CanonicalProfile, &profile))
	makeBinding := func(name string, activation document.EmbeddingActivation, kind document.EmbeddingInputKind) document.EmbeddingBindingV1 {
		binding := document.EmbeddingBindingV1{
			Activation: activation, AuthorizationFingerprint: fakeHash("d1"), CompatibilityID: descriptor.CompatibilityID,
			CredentialBinding: "credential:catalog-embedding", Descriptor: document.ProviderDescriptorV1{ID: descriptor.ID, Fingerprint: descriptor.Fingerprint},
			Dimensions: descriptor.Dimension, DisclosureFingerprint: fakeHash("d3"), DocumentFormatter: descriptor.DocumentFormatter,
			InputKind: kind, MaxBatchItems: 128, MaxInputBytes: 1 << 20, MaxResponseBytes: 1 << 20,
			Metric: descriptor.Metric, Model: descriptor.Model, ModelInput: descriptor.ModelInput, Name: name,
			Normalization: descriptor.Normalization, QueryFormatter: descriptor.QueryFormatter,
			ScalarEncoding: descriptor.ScalarEncoding, TrustBoundary: string(descriptor.TrustBoundary),
		}
		if kind == document.EmbeddingInputRenditionChunk {
			binding.MaxInputTokens = 512
			binding.Chunk = &document.EmbeddingChunkPolicyV1{ContextFingerprint: fakeHash("d4"), Formatter: "evidence-text/v1", MaxTokens: 128, OverlapTokens: 0, Tokenizer: "catalog-runes", TokenizerRevision: "v1", TruncationPolicy: document.TruncationPolicyReject}
		}
		return binding
	}
	profile.Embeddings = []document.EmbeddingBindingV1{
		makeBinding("optional", document.EmbeddingOptional, document.EmbeddingInputOriginalFile),
		makeBinding("required", document.EmbeddingRequired, document.EmbeddingInputOriginalFile),
		makeBinding("chunk", document.EmbeddingOptional, document.EmbeddingInputRenditionChunk),
		makeBinding("chunk-alt", document.EmbeddingOptional, document.EmbeddingInputRenditionChunk),
	}
	profile.Embeddings[3].Chunk.MaxTokens = 64
	canonical, fingerprints, err := document.CanonicalProfile(profile)
	require.NoError(tb, err)
	return processingstore.ProcessingProfileRecord{
		Fingerprint: fingerprints.Profile, CanonicalProfile: canonical,
		RenditionRequestFingerprint: fingerprints.RenditionRequest, EvidenceLexicalFingerprint: fingerprints.EvidenceLexical,
		RetentionDisclosureFingerprint: fingerprints.RetentionDisclosure,
		AttachmentPolicyFingerprint:    profile.RetentionDisclosure.AttachmentPolicyFingerprint,
		ConsentFingerprint:             profile.RetentionDisclosure.ConsentFingerprint,
		RenditionDisclosureFingerprint: profile.Rendition.DisclosureFingerprint,
		TrustBoundary:                  profile.RetentionDisclosure.TrustBoundary,
	}
}

func embeddingCatalogGeneration(profile document.ProcessingProfileV1, lexicalFingerprint, attachmentID string) (document.EmbeddingInputGeneration, document.NormalizedEvidenceV1) {
	policy, err := document.NewEvidencePolicy(4096)
	if err != nil {
		panic(err)
	}
	evidence, err := document.NormalizeEvidenceV1(document.SourceEvidenceV1{
		ContractVersion: document.SourceEvidenceContractV1, Completeness: document.EvidenceComplete,
		Family: "pdf", UnitKind: document.EvidenceUnitPage,
		Units: []document.SourceEvidenceUnitV1{
			{Order: 0, Text: "Synthetic evidence", Locator: document.SourceEvidenceLocatorV1{Kind: document.EvidenceLocatorPage, IndexOrigin: document.EvidenceIndexOriginOne, Start: 1, End: 1}},
			{Order: 1, Text: "Second evidence", Locator: document.SourceEvidenceLocatorV1{Kind: document.EvidenceLocatorPage, IndexOrigin: document.EvidenceIndexOriginOne, Start: 2, End: 2}},
		},
	}, policy)
	if err != nil {
		panic(err)
	}
	binding := profile.Embeddings[0]
	for _, candidate := range profile.Embeddings {
		if candidate.Name == "chunk" {
			binding = candidate
		}
	}
	var attachment *document.AttachmentContextSnapshot
	if attachmentID != "" {
		context, contextErr := document.NewAttachmentContextSnapshot("Synthetic <title> &", "Synthetic context\u2028\u2029")
		if contextErr != nil {
			panic(contextErr)
		}
		attachment = &context
	}
	inputPolicy, err := document.NewInputPolicy(binding, embeddingCatalogTokenizer{}, lexicalFingerprint, attachment)
	if err != nil {
		panic(err)
	}
	generation, err := document.BuildEmbeddingInputs(evidence, inputPolicy, document.GenerationLimits{
		MaxInputs: 128, MaxTotalContentTokens: 4096, MaxTotalRenderedTokens: 8192,
		MaxTotalContentBytes: 1 << 20, MaxTotalRenderedBytes: 2 << 20,
		MaxFittingWorkTokens: 1 << 20, MaxFittingWorkBytes: 8 << 20,
	})
	if err != nil {
		panic(err)
	}
	return generation, evidence
}

func cloneEmbeddingSetRecord(value processingstore.EmbeddingSetRecord) processingstore.EmbeddingSetRecord {
	clone := value
	clone.InputGeneration.GenerationJSON = append([]byte(nil), value.InputGeneration.GenerationJSON...)
	clone.InputGeneration.EvidenceJSON = append([]byte(nil), value.InputGeneration.EvidenceJSON...)
	clone.InputGeneration.Inputs = append([]processingstore.EmbeddingInputReference(nil), value.InputGeneration.Inputs...)
	clone.VectorSet.Payload = append([]byte(nil), value.VectorSet.Payload...)
	clone.VectorSet.Rows = append([]processingstore.EmbeddingVectorRowRecord(nil), value.VectorSet.Rows...)
	return clone
}

func checkEmbeddingJobsRetainQueuedInputsUntilExplicitPurge(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s, versionID, profile, _ := seedEmbeddingCatalog(t, open(t))
	request := embeddingJobTestRequest(t, s, versionID, profile, "queued-retention")
	job := mustEnqueueEmbedding(t, s, request)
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

func checkEmbeddingJobReleaseSemantics(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s, versionID, profile, _ := seedEmbeddingCatalog(t, open(t))
	request := embeddingJobTestRequest(t, s, versionID, profile, "release")
	mustEnqueueEmbedding(t, s, request)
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
	last, _ := claimEmbeddingWork(t, s, "worker", at, time.Minute, request.Descriptor.Fingerprint)
	require.Equal(t, 1, claimCount())
	require.NoError(t, s.AbandonEmbeddingWork(t.Context(), last, at))
	require.NoError(t, s.ReleaseEmbeddingWork(t.Context(), last, at))
	job, err := s.EmbeddingJobByID(t.Context(), last.AttemptID)
	require.NoError(t, err)
	require.Equal(t, 1, claimCount())
	require.Equal(t, "abandoned", job.State, "late cleanup must not reopen terminal work")
}

func checkEmbeddingJobAbandonmentPreservesSuccessorClaim(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s, versionID, profile, _ := seedEmbeddingCatalog(t, open(t))
	request := embeddingJobTestRequest(t, s, versionID, profile, "abandonment")
	mustEnqueueEmbedding(t, s, request)
	at := time.Now().UTC()
	first, _, found, err := s.ClaimNextEmbeddingWork(t.Context(), "first-worker", at, time.Minute, []string{request.Descriptor.Fingerprint})
	require.NoError(t, err)
	require.True(t, found)
	at = at.Add(2 * time.Minute)
	require.NoError(t, s.AbandonEmbeddingWork(t.Context(), first, at))
	successor, work := claimEmbeddingWork(t, s, "successor-worker", at, time.Minute, request.Descriptor.Fingerprint)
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

func checkEmbeddingEgressKeepsOriginalConsentAcrossBatches(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s, versionID, profile, _ := seedEmbeddingCatalog(t, open(t))
	request := embeddingJobTestRequest(t, s, versionID, profile, "egress-consent")
	mustEnqueueEmbedding(t, s, request)
	at := time.Now().UTC()
	claim, work := claimEmbeddingWork(t, s, "embedding-worker", at, time.Minute, request.Descriptor.Fingerprint)
	first, fence, err := s.BeginEmbeddingProviderEgress(t.Context(), claim, work, nil, at)
	require.NoError(t, err)
	fence.Close()
	second, fence, err := s.BeginEmbeddingProviderEgress(t.Context(), claim, work, &first, at)
	require.NoError(t, err)
	fence.Close()
	require.Equal(t, first.GrantID, second.GrantID)
	consent := request.Authorization
	revokeConsentFor(t, s, consent)
	grantConsentFor(t, s, consent)
	_, fence, err = s.BeginEmbeddingProviderEgress(t.Context(), claim, work, &second, at)
	require.ErrorIs(t, err, processingstore.ErrProcessingConsentRevoked)
	require.Nil(t, fence)
	// Omitting a caller-held receipt cannot discard the job's admitted grant.
	_, fence, err = s.BeginEmbeddingProviderEgress(t.Context(), claim, work, nil, at)
	require.ErrorIs(t, err, processingstore.ErrProcessingConsentRevoked)
	require.Nil(t, fence)
}

func checkEmbeddingJobReplacementConsentCannotRebindAdmittedWork(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	for _, state := range []string{"queued", "running", "retry_wait", "authorization_failed"} {
		t.Run(state, func(t *testing.T) {
			s, version, profile, _ := seedEmbeddingCatalog(t, open(t))
			request := embeddingJobTestRequest(t, s, version, profile, "replacement-consent")
			job := mustEnqueueEmbedding(t, s, request)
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
			revokeConsentFor(t, s, request.Authorization)
			replacement := request
			replacement.Authorization.Principal = "operator:replacement"
			replacement.Authorization.Scope = "embedding:replacement"
			consent := replacement.Authorization
			grantConsentFor(t, s, consent)
			successor := mustEnqueueEmbedding(t, s, replacement)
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

func checkEmbeddingJobReconciliationCreatesSuccessorForFreshGrant(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s, version, profile, _ := seedEmbeddingCatalog(t, open(t))
	request := embeddingJobTestRequest(t, s, version, profile, "fresh-grant")
	job := mustEnqueueEmbedding(t, s, request)
	at := time.Now().UTC()
	claim, work, found, err := s.ClaimNextEmbeddingWork(t.Context(), "worker", at, time.Minute, []string{request.Descriptor.Fingerprint})
	require.NoError(t, err)
	require.True(t, found)
	consent := request.Authorization
	revokeConsentFor(t, s, consent)
	require.NoError(t, s.FailEmbeddingWork(t.Context(), claim, work, processingstore.EmbeddingFailureAuthorization, processingstore.EmbeddingAttemptReceipt{AttemptID: claim.AttemptID}, at))
	grantConsentFor(t, s, consent)
	_, err = s.ReconcileEmbeddingJobs(t.Context(), processingstore.EmbeddingReconcileRequest{Mutate: embeddingTestMutation, At: time.Now().UTC(), Limit: 100, DescriptorFingerprints: []string{request.Descriptor.Fingerprint}})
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

func checkEmbeddingAuthorizationRequeueResetsClaimCount(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s, version, profile, _ := seedEmbeddingCatalog(t, open(t))
	request := embeddingJobTestRequest(t, s, version, profile, "authorization-retry")
	job := mustEnqueueEmbedding(t, s, request)
	at := time.Now().UTC()
	claim, work, found, err := s.ClaimEmbeddingWork(t.Context(), job.ID, "worker", at, time.Minute, []string{request.Descriptor.Fingerprint})
	require.NoError(t, err)
	require.True(t, found)
	require.NoError(t, s.FailEmbeddingWork(t.Context(), claim, work, processingstore.EmbeddingFailureAuthorization, processingstore.EmbeddingAttemptReceipt{AttemptID: job.ID}, at))
	mustEnqueueEmbedding(t, s, request)
	var count int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT claim_count FROM embedding_jobs WHERE job_id=$1`, job.ID).Scan(&count))
	require.Zero(t, count)
}

func TestEmbeddingValidationPreservesReadErrors(t *testing.T) {
	t.Parallel()
	s, versionID, profile, _ := newEmbeddingCatalogFixture(t)
	request := embeddingJobTestRequest(t, s, versionID, profile, "validation-read-error")
	mustEnqueueEmbedding(t, s, request)
	at := time.Now().UTC()
	claim, work := claimEmbeddingWork(t, s, "worker-read-error", at, time.Minute, request.Descriptor.Fingerprint)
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

func checkEmbeddingGCReleasesTerminalJobArtifacts(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	for _, state := range []string{"completed", "failed", "abandoned", "queued", "retry_wait", "running", "failed_without_set", "abandoned_without_set"} {
		t.Run(state, func(t *testing.T) {
			hasSet := !strings.HasSuffix(state, "_without_set")
			state = strings.TrimSuffix(state, "_without_set")
			s, versionID, profile, attachmentID := seedEmbeddingCatalog(t, open(t))
			record := embeddingSetFixture(t.Context(), s, versionID, profile.Fingerprint, document.EmbeddingInputRenditionChunk, "chunk", attachmentID)
			normalized, normalizeErr := processingstore.NormalizeEmbeddingSetRecord(record)
			require.NoError(t, normalizeErr)
			record = normalized
			binding := workerProfileEmbeddingBinding(t, profile, "chunk")
			consent := grantEmbeddingConsent(t, s, profile, binding, "operator:gc-probe")
			job := mustEnqueueEmbedding(t, s, processingstore.EmbeddingJobRequest{ContentVersionID: versionID, Profile: profile, BindingID: binding.Name, Descriptor: record.VectorSpace.Descriptor, InputGeneration: record.InputGeneration, Authorization: consent})
			at := time.Now().UTC()
			claim, work := claimEmbeddingWork(t, s, "gc-worker", at, time.Minute, record.VectorSpace.Descriptor.Fingerprint)
			if hasSet {
				require.NoError(t, s.StageEmbeddingSetWithLease(t.Context(), record, claim.AttemptID, claim.Epoch, at))
			}
			switch state {
			case "completed":
				auth, err := s.AuthorizeProviderOperation(t.Context(), consent)
				require.NoError(t, err)
				require.NoError(t, s.PublishEmbeddingWork(t.Context(), claim, work,
					processingstore.EmbeddingHeadRecord{Key: processingstore.EmbeddingHeadKey{ContentVersionID: versionID, BindingID: binding.Name, InputKind: binding.InputKind}, SetID: record.ID, VectorSpaceID: record.VectorSpace.ID, ProcessingProfileFingerprint: profile.Fingerprint, PublishedAt: embeddingCatalogTime, FencingToken: claim.Epoch},
					auth, processingstore.EmbeddingAttemptReceipt{AttemptID: job.ID}, at))
			case "failed":
				require.NoError(t, s.FailEmbeddingWork(t.Context(), claim, work, processingstore.EmbeddingFailureInputRejected, processingstore.EmbeddingAttemptReceipt{AttemptID: job.ID}, at))
			case "abandoned":
				require.NoError(t, s.AbandonEmbeddingWork(t.Context(), claim, at))
			case "retry_wait":
				require.NoError(t, s.FailEmbeddingWork(t.Context(), claim, work, processingstore.EmbeddingFailureProviderUnavailable, processingstore.EmbeddingAttemptReceipt{AttemptID: job.ID}, at))
			case "queued":
				require.NoError(t, s.FailEmbeddingWork(t.Context(), claim, work, processingstore.EmbeddingFailureAuthorization, processingstore.EmbeddingAttemptReceipt{AttemptID: job.ID}, at))
				mustEnqueueEmbedding(t, s, processingstore.EmbeddingJobRequest{ContentVersionID: versionID, Profile: profile, BindingID: binding.Name, Descriptor: record.VectorSpace.Descriptor, InputGeneration: record.InputGeneration, Authorization: consent})
			}
			if !hasSet {
				_, err := s.PurgeDerivatives(t.Context(), processingstore.PurgeRequest{})
				require.NoError(t, err)
				var retained int
				require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM embedding_jobs WHERE job_id=$1`, job.ID).Scan(&retained))
				require.Equal(t, 1, retained, "current source must retain its terminal work")
			}
			build := catalogRenditionBuild(s, profile)
			build.ID = testSHA256([]byte("gc-probe-replacement-build"))
			build.CapturedArtifactPolicy = []byte(`{"roles":[{"max_count":1,"min_count":1,"role":"normalized_evidence"},{"max_count":1,"min_count":0,"role":"provider_markdown"},{"max_count":1,"min_count":1,"role":"sanitized_markdown"}],"version":1}`)
			build.CapturedArtifactPolicyFingerprint = testSHA256(build.CapturedArtifactPolicy)
			require.NoError(t, s.StageRenditionBuild(t.Context(), build))
			buildID := build.ID
			replacement := processingstore.RenditionAttachmentRecord{ID: testSHA256([]byte("gc-probe-replacement-attachment")), VaultID: s.VaultID(), ContentVersionID: versionID, BuildID: buildID, Profile: profile, AttachedAt: embeddingCatalogTime}
			require.NoError(t, publishRenditionForTest(t, s, replacement, embeddingCatalogTime, testSHA256([]byte("gc-probe-replacement-lexical"))))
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

func checkEmbeddingJobEnqueueRejectsStaleSource(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	for _, mutation := range []string{"replace", "trash"} {
		t.Run(mutation, func(t *testing.T) {
			s, versionID, profile, _ := seedEmbeddingCatalog(t, open(t))
			request := embeddingJobTestRequest(t, s, versionID, profile, "stale-enqueue")
			var nodeID, revision int64
			require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT id,revision FROM nodes WHERE current_version_id=$1`, versionID).Scan(&nodeID, &revision))
			var err error
			if mutation == "trash" {
				_, _, err = s.Trash(t.Context(), nodeID, revision)
			} else {
				_, _, err = s.ReplaceContent(t.Context(), nodeID, revision, fakeHash("b2"), 4, "text/plain")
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

func checkEmbeddingJobsResumeAfterSourceRestoration(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s, versionID, profile, _ := seedEmbeddingCatalog(t, open(t))
	request := embeddingJobTestRequest(t, s, versionID, profile, "restore-abandoned")
	original := mustEnqueueEmbedding(t, s, request)
	at := time.Now().UTC()
	claim, work := claimEmbeddingWork(t, s, "first-worker", at, time.Minute, request.Descriptor.Fingerprint)
	var nodeID, revision int64
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT id,revision FROM nodes WHERE current_version_id=$1`, versionID).Scan(&nodeID, &revision))
	trashed := mustTrash(t, s, nodeID, revision)
	require.ErrorIs(t, s.ValidateEmbeddingWork(t.Context(), claim, work, at), processingstore.ErrEmbeddingJobFenced)
	require.NoError(t, s.AbandonEmbeddingWork(t.Context(), claim, at))
	_, err := s.EnqueueEmbeddingJob(t.Context(), request)
	require.ErrorIs(t, err, processingstore.ErrEmbeddingJobFenced)
	reconciled, err := s.ReconcileEmbeddingJobs(t.Context(), processingstore.EmbeddingReconcileRequest{Mutate: embeddingTestMutation, At: time.Now().UTC(), Limit: 100, DescriptorFingerprints: []string{request.Descriptor.Fingerprint}})
	require.NoError(t, err)
	require.Zero(t, reconciled.Enqueued, "trashed sources must not reopen jobs")
	_, _, err = s.Restore(t.Context(), trashed.ID, trashed.Revision)
	require.NoError(t, err)
	revokeConsentFor(t, s, request.Authorization)
	reconciled, err = s.ReconcileEmbeddingJobs(t.Context(), processingstore.EmbeddingReconcileRequest{Mutate: embeddingTestMutation, At: time.Now().UTC(), Limit: 100, DescriptorFingerprints: []string{request.Descriptor.Fingerprint}})
	require.NoError(t, err)
	require.Zero(t, reconciled.Enqueued, "restoration alone must not replace consent")
	request = embeddingJobTestRequest(t, s, versionID, profile, "restore-abandoned")
	reconciled, err = s.ReconcileEmbeddingJobs(t.Context(), processingstore.EmbeddingReconcileRequest{Mutate: embeddingTestMutation, At: time.Now().UTC(), Limit: 100, DescriptorFingerprints: []string{request.Descriptor.Fingerprint}})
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

func checkEmbeddingReconciliationSkipsSuppressedRetainedGeneration(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s, versionID, profile, _ := seedEmbeddingCatalog(t, open(t))
	request := embeddingJobTestRequest(t, s, versionID, profile, "suppressed-retained")
	mustEnqueueEmbedding(t, s, request)
	require.NoError(t, s.PutCurrentRenditionRoot(t.Context(), processingstore.CurrentRenditionRoot{
		ID: "retained-input", Kind: processingstore.RenditionRootRetention, TargetKind: processingstore.RenditionRootEmbeddingGeneration,
		TargetID: request.InputGeneration.ID, FencingToken: 1, RecordedAt: embeddingCatalogTime,
	}))
	var siblingVersion string
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT version_id FROM content_versions WHERE version_id<>$1 LIMIT 1`, versionID).Scan(&siblingVersion))
	sibling := embeddingJobTestRequest(t, s, siblingVersion, profile, "other-source")
	mustEnqueueEmbedding(t, s, sibling)
	_, err := s.PurgeDerivatives(t.Context(), processingstore.PurgeRequest{ContentVersionIDs: []string{versionID}})
	require.NoError(t, err)
	for pass := range 3 {
		result, err := s.ReconcileEmbeddingJobs(t.Context(), processingstore.EmbeddingReconcileRequest{Mutate: embeddingTestMutation, At: time.Now().UTC(), Limit: 100, DescriptorFingerprints: []string{request.Descriptor.Fingerprint}})
		require.NoError(t, err)
		if pass > 0 {
			require.Zero(t, result.Enqueued, "existing sibling jobs do not need enqueueing again")
		}
	}
	_, work := claimEmbeddingWork(t, s, "sibling-worker", time.Now().UTC(), time.Minute, request.Descriptor.Fingerprint)
	require.Equal(t, siblingVersion, work.ContentVersionID)
}

func TestEmbeddingPublicationAndJobCompletionAreAtomic(t *testing.T) {
	t.Parallel()
	s, versionID, profile, _ := newEmbeddingCatalogFixture(t)
	request := embeddingJobTestRequest(t, s, versionID, profile, "atomic-completion")
	job := mustEnqueueEmbedding(t, s, request)
	at := time.Now().UTC()
	claim, work := claimEmbeddingWork(t, s, "atomic-worker", at, time.Minute, request.Descriptor.Fingerprint)
	record := embeddingSetFixture(t.Context(), s, versionID, profile.Fingerprint, document.EmbeddingInputOriginalFile, request.BindingID, "")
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

func embeddingTestMutation(_ context.Context, fn func() error) error { return fn() }

func TestEmbeddingSatisfiedHeadDoesNotMutateQueuedWork(t *testing.T) {
	t.Parallel()
	s, versionID, profile, attachmentID := newEmbeddingCatalogFixture(t)
	record := embeddingSetFixture(t.Context(), s, versionID, profile.Fingerprint,
		document.EmbeddingInputRenditionChunk, "chunk", attachmentID)
	var err error
	record, err = processingstore.NormalizeEmbeddingSetRecord(record)
	require.NoError(t, err)
	require.NoError(t, s.StageEmbeddingSet(t.Context(), record))
	binding := workerProfileEmbeddingBinding(t, profile, "chunk")
	consent := grantEmbeddingConsent(t, s, profile, binding, "operator:satisfied-head")
	request := processingstore.EmbeddingReconcileRequest{
		At: time.Now().UTC(), Limit: 100, DescriptorFingerprints: []string{record.VectorSpace.Descriptor.Fingerprint},
		Mutate: embeddingTestMutation,
		HydrateGeneration: func(_ context.Context, g processingstore.EmbeddingInputGenerationRecord) (processingstore.EmbeddingInputGenerationRecord, error) {
			return processingstore.HydrateEmbeddingInputGeneration(g, record.InputGeneration.GenerationJSON, record.InputGeneration.EvidenceJSON)
		},
	}
	result, err := s.ReconcileEmbeddingJobs(t.Context(), request)
	require.NoError(t, err)
	require.Equal(t, 1, result.Enqueued)
	secondConsent := consent
	secondConsent.Principal = "operator:satisfied-head-duplicate"
	grantConsentFor(t, s, secondConsent)
	_, err = s.EnqueueEmbeddingJob(t.Context(), processingstore.EmbeddingJobRequest{
		ContentVersionID: versionID, Profile: profile, BindingID: binding.Name,
		Descriptor: record.VectorSpace.Descriptor, InputGeneration: record.InputGeneration, Authorization: secondConsent,
	})
	require.NoError(t, err)
	require.NoError(t, s.PublishEmbeddingHead(t.Context(), processingstore.EmbeddingHeadRecord{
		FencingToken: 1,
		Key:          processingstore.EmbeddingHeadKey{ContentVersionID: versionID, BindingID: record.BindingID, InputKind: record.InputKind},
		SetID:        record.ID, VectorSpaceID: record.VectorSpace.ID,
		ProcessingProfileFingerprint: profile.Fingerprint, PublishedAt: embeddingCatalogTime,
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

func checkEmbeddingReconciliationSkipsExistingTerminalJob(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s, versionID, profile, attachmentID := seedEmbeddingCatalog(t, open(t))
	record := embeddingSetFixture(t.Context(), s, versionID, profile.Fingerprint,
		document.EmbeddingInputRenditionChunk, "chunk", attachmentID)
	var err error
	record, err = processingstore.NormalizeEmbeddingSetRecord(record)
	require.NoError(t, err)
	binding := workerProfileEmbeddingBinding(t, profile, "chunk")
	consent := grantEmbeddingConsent(t, s, profile, binding, "operator:chunk-reconcile")
	_, err = s.EnqueueEmbeddingJob(t.Context(), processingstore.EmbeddingJobRequest{ContentVersionID: versionID,
		Profile: profile, BindingID: binding.Name, Descriptor: record.VectorSpace.Descriptor,
		InputGeneration: record.InputGeneration, Authorization: consent})
	require.NoError(t, err)
	at := time.Now().UTC()
	claim, work := claimEmbeddingWork(t, s, "failed-worker", at, time.Minute, record.VectorSpace.Descriptor.Fingerprint)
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

func checkEmbeddingReconciliationAdvancesPastUnreadableGeneration(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s, versionID, profile, attachmentID := seedEmbeddingCatalog(t, open(t))
	record := embeddingSetFixture(t.Context(), s, versionID, profile.Fingerprint,
		document.EmbeddingInputRenditionChunk, "chunk", attachmentID)
	var err error
	record, err = processingstore.NormalizeEmbeddingSetRecord(record)
	require.NoError(t, err)
	binding := workerProfileEmbeddingBinding(t, profile, "chunk")
	consent := grantEmbeddingConsent(t, s, profile, binding, "operator:chunk-reconcile")
	_, err = s.EnqueueEmbeddingJob(t.Context(), processingstore.EmbeddingJobRequest{ContentVersionID: versionID,
		Profile: profile, BindingID: binding.Name, Descriptor: record.VectorSpace.Descriptor,
		InputGeneration: record.InputGeneration, Authorization: consent})
	require.NoError(t, err)
	sibling := embeddingJobTestRequest(t, s, versionID, profile, "after-unreadable")
	sibling.InputGeneration.ID = strings.Repeat("f", 64)
	mustEnqueueEmbedding(t, s, sibling)
	mustExec(t, s.DB, `DELETE FROM embedding_jobs`)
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

func checkEmbeddingJobExpiredClaimsPastBudgetAreReclaimed(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s, version, profile, _ := seedEmbeddingCatalog(t, open(t))
	request := embeddingJobTestRequest(t, s, version, profile, "expired-budget")
	mustEnqueueEmbedding(t, s, request)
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
	claimEmbeddingWork(t, s, "fourth-worker", at.Add(4*time.Minute), time.Minute, request.Descriptor.Fingerprint)
	_, err = s.RenewEmbeddingWork(t.Context(), last, at, time.Minute)
	require.ErrorIs(t, err, processingstore.ErrEmbeddingJobFenced)
}

func TestEmbeddingJobRetryUnavailableByFailure(t *testing.T) {
	t.Parallel()
	for _, failure := range []processingstore.EmbeddingFailureCode{processingstore.EmbeddingFailureProviderUnavailable, processingstore.EmbeddingFailureInputRejected} {
		t.Run(string(failure), func(t *testing.T) {
			s, version, profile, _ := newEmbeddingCatalogFixture(t)
			request := embeddingJobTestRequest(t, s, version, profile, "local-retry")
			job := mustEnqueueEmbedding(t, s, request)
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
			mustEnqueueEmbedding(t, s, request)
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
			mustEnqueueEmbedding(t, s, request)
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

type imageEmbeddingCatalogFixture struct {
	s       *Store
	node    corestore.Node
	request processingstore.EmbeddingJobRequest
	binding document.EmbeddingBindingV1
}

func newImageEmbeddingCatalogFixture(t *testing.T, inputKinds ...document.EmbeddingInputKind) imageEmbeddingCatalogFixture {
	t.Helper()
	return seedImageEmbeddingCatalog(t, newTestStore(t), inputKinds...)
}

func seedImageEmbeddingCatalog(t *testing.T, s *Store, inputKinds ...document.EmbeddingInputKind) imageEmbeddingCatalogFixture {
	t.Helper()
	s, _, profile, _ := seedEmbeddingCatalog(t, s)
	bindingID := "optional"
	node := mustFile(t, s, s.RootID(), "coverage.jpg", testSHA256([]byte("image-coverage")), 20, "image/jpeg")
	version := node.CurrentVersionID
	recipe, err := document.BuiltInVisualPreviewRecipe("grid")
	require.NoError(t, err)
	preview, err := s.PublishVisualPreview(t.Context(), version, readyVisualPreviewWithRecipe(t, node.BlobHash, testSHA256([]byte("grid-coverage")), 9, recipe), &corestore.BlobPhysical{Encoding: corestore.LooseEncodingRaw, StoredBytes: 9})
	require.NoError(t, err)
	record := embeddingSetFixture(t.Context(), s, version, profile.Fingerprint, document.EmbeddingInputOriginalFile, bindingID, "")
	descriptor := record.VectorSpace.Descriptor
	if len(inputKinds) == 0 {
		inputKinds = []document.EmbeddingInputKind{document.EmbeddingInputImage}
	}
	descriptor.InputKinds = inputKinds
	descriptor, err = document.NewEmbeddingDescriptor(descriptor)
	require.NoError(t, err)
	var portable document.ProcessingProfileV1
	require.NoError(t, json.Unmarshal(profile.CanonicalProfile, &portable))
	for i := range portable.Embeddings {
		if portable.Embeddings[i].Name == bindingID || slices.Contains(inputKinds, portable.Embeddings[i].InputKind) {
			portable.Embeddings[i].Descriptor.Fingerprint = descriptor.Fingerprint
		}
		if portable.Embeddings[i].Name == bindingID {
			portable.Embeddings[i].InputKind = document.EmbeddingInputImage
		}
	}
	// Two image bindings must retain separate generation authority.
	for _, candidate := range portable.Embeddings {
		if candidate.Name == bindingID {
			other := candidate
			other.Name = "other-image"
			portable.Embeddings = append(portable.Embeddings, other)
			break
		}
	}
	canonical, fingerprints, err := document.CanonicalProfile(portable)
	require.NoError(t, err)
	profile.CanonicalProfile, profile.Fingerprint = canonical, fingerprints.Profile
	profile.RenditionRequestFingerprint = fingerprints.RenditionRequest
	profile.EvidenceLexicalFingerprint = fingerprints.EvidenceLexical
	profile.RetentionDisclosureFingerprint = fingerprints.RetentionDisclosure
	record.VectorSpace.Descriptor = descriptor
	record.InputGeneration.ProcessingProfileFingerprint = profile.Fingerprint
	record.InputGeneration.EvidenceFingerprint = preview.Checksum
	record.InputGeneration.ID = processingstore.ImageEmbeddingGenerationID(record.InputGeneration.SourceVersionID, record.InputGeneration.ProcessingProfileFingerprint, bindingID, record.InputGeneration.EvidenceFingerprint)
	record.InputGeneration.ChunkPolicyFingerprint = processingstore.ImageEmbeddingPolicyFingerprint()
	var binding document.EmbeddingBindingV1
	for _, candidate := range portable.Embeddings {
		if candidate.Name == bindingID {
			binding = candidate
		}
	}
	consent := processingstore.ProviderOperationAuthorizationRequest{Principal: "operator:coverage", Scope: "embedding:coverage", ProfileFingerprint: profile.Fingerprint, DisclosureFingerprint: binding.DisclosureFingerprint, InputClasses: []string{string(document.EmbeddingInputImage)}, RetainedArtifactClasses: []string{"embedding_vector_set"}}
	grantConsentFor(t, s, consent)
	request := processingstore.EmbeddingJobRequest{ContentVersionID: version, Profile: profile, BindingID: bindingID, Descriptor: record.VectorSpace.Descriptor, InputGeneration: record.InputGeneration, Authorization: consent}

	return imageEmbeddingCatalogFixture{s, node, request, binding}
}

func (f imageEmbeddingCatalogFixture) publish(t *testing.T, values ...[]float64) (processingstore.EmbeddingSetRecord, document.VectorSetV1) {
	t.Helper()
	s, version, profile, bindingID, descriptor, consent, binding := f.s, f.node.CurrentVersionID, f.request.Profile, f.request.BindingID, f.request.Descriptor, f.request.Authorization, f.binding
	job := mustEnqueueEmbedding(t, s, f.request)
	claim, work, found, err := s.ClaimEmbeddingWork(t.Context(), job.ID, "photo-vectors", time.Now(), time.Minute, []string{descriptor.Fingerprint})
	require.NoError(t, err)
	require.True(t, found)
	if len(values) == 0 {
		values = [][]float64{{1, 2, 3, 4, 5, 6, 7, 8}}
	}
	vector, err := document.NewVectorSetV1(document.VectorSetV1Input{VectorSpaceFingerprint: work.VectorSpaceID, Metric: binding.Metric, Normalization: binding.Normalization, Dimension: binding.Dimensions, InputKeys: []string{work.InputGeneration.Inputs[0].ID}, InputChecksums: []string{work.InputGeneration.Inputs[0].RenderedChecksum}, Values: values})
	require.NoError(t, err)
	payload, checksum, err := document.EncodeVectorSetV1(vector)
	require.NoError(t, err)
	payloadHash := testSHA256(payload)
	require.NoError(t, s.WithStorageTx(t.Context(), func(tx *sql.Tx) error { return s.EnsureBlobTx(t.Context(), tx, payloadHash, int64(len(payload))) }))
	record := processingstore.EmbeddingSetRecord{ID: testSHA256([]byte("image-vector-set" + version + bindingID)), VaultID: s.VaultID(), BindingID: bindingID, InputKind: document.EmbeddingInputImage, ContentVersionID: version, ProcessingProfileFingerprint: profile.Fingerprint, EmbeddingInputFingerprint: work.EmbeddingInputFingerprint, VectorSpace: processingstore.EmbeddingVectorSpaceRecord{ID: work.VectorSpaceID, ContractVersion: processingstore.EmbeddingVectorSpaceContractV1, Descriptor: descriptor}, InputGeneration: work.InputGeneration, VectorSet: processingstore.EmbeddingVectorSetRecord{ID: checksum, ContractVersion: processingstore.EmbeddingVectorSetContractV1, VectorSpaceID: work.VectorSpaceID, PayloadBlobHash: payloadHash, PayloadChecksum: checksum, Payload: payload}, CreatedAt: embeddingCatalogTime}
	require.NoError(t, s.StageEmbeddingSetWithLease(t.Context(), record, claim.AttemptID, claim.Epoch, time.Now()))
	prior, err := s.AuthorizeProviderOperation(t.Context(), consent)
	require.NoError(t, err)
	head := processingstore.EmbeddingHeadRecord{Key: processingstore.EmbeddingHeadKey{ContentVersionID: version, BindingID: bindingID, InputKind: document.EmbeddingInputImage}, SetID: record.ID, VectorSpaceID: work.VectorSpaceID, ProcessingProfileFingerprint: profile.Fingerprint, PublishedAt: embeddingCatalogTime, FencingToken: claim.Epoch}
	err = s.PublishEmbeddingWork(t.Context(), claim, work, head, prior, processingstore.EmbeddingAttemptReceipt{}, time.Now())
	require.NoError(t, err)

	return record, vector
}

func TestEnqueueEmbeddingJobRejectsInvalidImageGeneration(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, message string
		mutate        func(*processingstore.EmbeddingJobRequest)
	}{
		{"unknown policy", "unknown image embedding producer policy", func(r *processingstore.EmbeddingJobRequest) {
			r.InputGeneration.ChunkPolicyFingerprint = testSHA256([]byte("15:image/grid/v999"))
		}},
		{"another binding", "image generation does not match exact processing profile binding identity", func(r *processingstore.EmbeddingJobRequest) { r.BindingID = "other-image" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newImageEmbeddingCatalogFixture(t)
			invalid := f.request
			tc.mutate(&invalid)
			_, err := f.s.EnqueueEmbeddingJob(t.Context(), invalid)
			require.ErrorContains(t, err, tc.message)
		})
	}
}

func TestEmbeddingJobUnavailableRequeuePostgres(t *testing.T) {
	t.Parallel()
	source, version, profile, _ := newEmbeddingCatalogFixture(t)
	request := embeddingJobTestRequest(t, source, version, profile, "postgres-retry")
	job := mustEnqueueEmbedding(t, source, request)
	at := time.Now().UTC()
	for range 3 {
		claim, work, found, err := source.ClaimEmbeddingWork(t.Context(), job.ID, "retry-test", at, time.Minute, []string{request.Descriptor.Fingerprint})
		require.NoError(t, err)
		require.True(t, found)
		require.NoError(t, source.FailEmbeddingWork(t.Context(), claim, work, processingstore.EmbeddingFailureProviderUnavailable, processingstore.EmbeddingAttemptReceipt{AttemptID: job.ID}, at))
		at = at.Add(2 * time.Minute)
	}
	target, setup := copyRetentionStore(t, source)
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
	f := newImageEmbeddingCatalogFixture(t)
	mustExec(t, f.s.DB, `DELETE FROM visual_preview_generations WHERE content_version_id=?`, f.node.CurrentVersionID)
	_, err := f.s.EnqueueEmbeddingJob(t.Context(), f.request)
	require.ErrorIs(t, err, corestore.ErrNotFound)
}

func TestEnqueueEmbeddingJobRejectsNewerPreview(t *testing.T) {
	t.Parallel()
	f := newImageEmbeddingCatalogFixture(t)
	fingerprints, err := document.CurrentPhotoQualityFingerprints()
	require.NoError(t, err)
	preview, err := f.s.VisualPreviewGenerationByRecipe(t.Context(), f.node.CurrentVersionID, fingerprints.GridRecipe)
	require.NoError(t, err)
	canonical := bytes.ReplaceAll(preview.CanonicalResult, []byte("visual-preview/v1"), []byte("visual-preview/v999"))
	checksum := testSHA256(canonical)
	mustExec(t, f.s.DB, `DROP TRIGGER visual_preview_generations_immutable_update`)
	mustExec(t, f.s.DB, `DELETE FROM visual_preview_heads WHERE content_version_id=?`, f.node.CurrentVersionID)
	mustExec(t, f.s.DB, `UPDATE visual_preview_generations SET canonical_result=?,checksum=?,generation_id=?,contract_version=? WHERE content_version_id=?`, canonical, checksum, processingstore.VisualPreviewGenerationID(f.node.CurrentVersionID, preview.RecipeFingerprint, checksum), "visual-preview/v999", f.node.CurrentVersionID)
	f.request.InputGeneration.EvidenceFingerprint = checksum
	f.request.InputGeneration.ID = processingstore.ImageEmbeddingGenerationID(f.node.CurrentVersionID, f.request.Profile.Fingerprint, f.request.BindingID, checksum)
	_, err = f.s.VisualPreviewGenerationByRecipe(t.Context(), f.node.CurrentVersionID, preview.RecipeFingerprint)
	require.ErrorContains(t, err, "canonical identity validation")
	_, err = f.s.EnqueueEmbeddingJob(t.Context(), f.request)
	require.ErrorContains(t, err, "canonical identity validation")
}

func checkEmbeddingReconciliationRestoresPendingImageGenerationInMixedProfile(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	f := seedImageEmbeddingCatalog(t, open(t))
	require.NoError(t, f.s.WithStorageTx(t.Context(), func(tx *sql.Tx) error {
		return processingstore.EnsureProcessingProfileTx(t.Context(), tx, f.request.Profile, f.s.PostgresSchema != "")
	}))
	var secondVersion string
	require.NoError(t, f.s.DB.QueryRowContext(t.Context(), `SELECT version_id FROM content_versions WHERE blob_hash=$1 ORDER BY version_id LIMIT 1`, catalogSourceHash).Scan(&secondVersion))
	record := embeddingSetFixture(t.Context(), f.s, secondVersion, f.request.Profile.Fingerprint, document.EmbeddingInputOriginalFile, "required", "")
	require.NoError(t, f.s.StageEmbeddingSet(t.Context(), record))
	require.NoError(t, f.s.PublishEmbeddingHead(t.Context(), processingstore.EmbeddingHeadRecord{
		FencingToken: 1,
		Key:          processingstore.EmbeddingHeadKey{ContentVersionID: secondVersion, BindingID: "required", InputKind: document.EmbeddingInputOriginalFile},
		SetID:        record.ID, VectorSpaceID: record.VectorSpace.ID,
		ProcessingProfileFingerprint: f.request.Profile.Fingerprint, PublishedAt: embeddingCatalogTime,
	}))
	binding := workerProfileEmbeddingBinding(t, f.request.Profile, "required")
	_, err := f.s.GrantConsent(t.Context(), processingstore.ProcessingConsentGrantRequest{
		Principal: "operator:original-reconcile", Scope: "embedding:required",
		ProfileFingerprint: f.request.Profile.Fingerprint, DisclosureFingerprint: binding.DisclosureFingerprint,
		InputClasses: []string{string(document.EmbeddingInputOriginalFile)}, RetainedArtifactClasses: []string{"embedding_vector_set"},
	})
	require.NoError(t, err)
	_, err = f.s.EnqueueEmbeddingJob(t.Context(), f.request)
	require.NoError(t, err)
	// Restore retains pending generations but omits job rows.
	mustExec(t, f.s.DB, `DELETE FROM embedding_jobs`)
	_, err = f.s.ReconcileEmbeddingJobs(t.Context(), processingstore.EmbeddingReconcileRequest{
		ImageProfiles: []processingstore.ProcessingProfileRecord{f.request.Profile},
		ImageAfter:    processingstore.ImageReconcilePosition{ProfileFingerprint: f.request.Profile.Fingerprint, ContentVersionID: f.node.CurrentVersionID},
		Limit:         100, At: time.Now(), Mutate: embeddingTestMutation,
		DescriptorFingerprints: []string{f.request.Descriptor.Fingerprint, record.VectorSpace.Descriptor.Fingerprint},
		PrepareImageGeneration: func(_ context.Context, _ processingstore.ProcessingProfileRecord, _ document.EmbeddingBindingV1, _ string) (processingstore.EmbeddingInputGenerationRecord, document.EmbeddingDescriptor, error) {
			t.Fatal("discovery must start past the restored photo")
			return processingstore.EmbeddingInputGenerationRecord{}, document.EmbeddingDescriptor{}, nil
		},
	})
	require.NoError(t, err)
	var imageJobs, originalJobs int
	require.NoError(t, f.s.DB.QueryRowContext(t.Context(), `SELECT
		(SELECT COUNT(*) FROM embedding_jobs WHERE content_version_id=$1 AND binding_id='optional' AND input_kind='image'),
		(SELECT COUNT(*) FROM embedding_jobs WHERE content_version_id=$2 AND binding_id='required')`,
		f.node.CurrentVersionID, f.node.CurrentVersionID).Scan(&imageJobs, &originalJobs))
	require.Equal(t, 1, imageJobs)
	require.Zero(t, originalJobs)
}

func checkEmbeddingReconciliationPreparesEachImageOnce(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	for _, name := range []string{"paged discovery", "published heads not reopened", "purge-suppressed"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := seedImageEmbeddingCatalog(t, open(t))
			if name == "paged discovery" {
				// Eight photos span two full pages and one partial page. Only the
				// fixture photo has a preview; the others still consume discovery slots.
				for i := range 7 {
					mustFile(t, f.s, f.s.RootID(), fmt.Sprintf("scope-%04d.jpg", i), testSHA256([]byte(fmt.Sprintf("scope-%04d", i))), 20, "image/jpeg")
				}
			} else {
				for _, binding := range []string{"optional", "other-image"} {
					bound := f
					bound.binding.Name, bound.request.BindingID = binding, binding
					bound.request.InputGeneration.ID = processingstore.ImageEmbeddingGenerationID(f.node.CurrentVersionID, f.request.Profile.Fingerprint, binding, f.request.InputGeneration.EvidenceFingerprint)
					bound.publish(t)
				}
				if name == "purge-suppressed" {
					_, err := f.s.PurgeDerivatives(t.Context(), processingstore.PurgeRequest{ContentVersionIDs: []string{f.node.CurrentVersionID}})
					require.NoError(t, err)
				} else {
					// Job rows would also suppress reopening; only the published heads may.
					mustExec(t, f.s.DB, `DELETE FROM embedding_jobs`)
				}
			}
			calls := 0
			request := processingstore.EmbeddingReconcileRequest{ImageProfiles: []processingstore.ProcessingProfileRecord{f.request.Profile}, Limit: 3, At: time.Now(), DescriptorFingerprints: []string{f.request.Descriptor.Fingerprint}, Mutate: embeddingTestMutation, PrepareImageGeneration: func(_ context.Context, _ processingstore.ProcessingProfileRecord, binding document.EmbeddingBindingV1, version string) (processingstore.EmbeddingInputGenerationRecord, document.EmbeddingDescriptor, error) {
				require.Equal(t, f.node.CurrentVersionID, version)
				calls++
				generation := f.request.InputGeneration
				generation.ID = processingstore.ImageEmbeddingGenerationID(version, f.request.Profile.Fingerprint, binding.Name, generation.EvidenceFingerprint)
				return generation, f.request.Descriptor, nil
			}}
			for range 2 {
				pages := 0
				for {
					result, err := f.s.ReconcileEmbeddingJobs(t.Context(), request)
					require.NoError(t, err)
					pages++
					request.After, request.ImageAfter = result.Next, result.ImageNext
					if request.ImageAfter == (processingstore.ImageReconcilePosition{}) {
						break
					}
					require.Less(t, pages, 3, "discovery cursor must advance")
				}
				if name == "paged discovery" {
					require.Equal(t, 3, pages, "discover all eight photos, including those without previews")
				}
			}
			if name == "paged discovery" {
				require.Equal(t, 2, calls, "each binding prepares its own generation once")
			} else {
				require.Zero(t, calls, "published or purge-suppressed photos must not reopen their previews")
			}
		})
	}
}

func (f imageEmbeddingCatalogFixture) forNode(t *testing.T, node corestore.Node) imageEmbeddingCatalogFixture {
	t.Helper()
	recipe, err := document.BuiltInVisualPreviewRecipe("grid")
	require.NoError(t, err)
	preview, err := f.s.PublishVisualPreview(t.Context(), node.CurrentVersionID, readyVisualPreviewWithRecipe(t, node.BlobHash, testSHA256([]byte("grid-"+node.CurrentVersionID)), 9, recipe), &corestore.BlobPhysical{Encoding: corestore.LooseEncodingRaw, StoredBytes: 9})
	require.NoError(t, err)
	f.node = node
	f.request.ContentVersionID = node.CurrentVersionID
	f.request.InputGeneration.SourceVersionID = node.CurrentVersionID
	f.request.InputGeneration.Inputs = []processingstore.EmbeddingInputReference{{ID: node.CurrentVersionID, RenderedChecksum: f.request.InputGeneration.GenerationChecksum}}
	f.request.InputGeneration.EvidenceFingerprint = preview.Checksum
	f.request.InputGeneration.ID = processingstore.ImageEmbeddingGenerationID(node.CurrentVersionID, f.request.Profile.Fingerprint, f.binding.Name, preview.Checksum)
	return f
}
