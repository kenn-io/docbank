package processing

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"path/filepath"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/media/mediatest"
	"go.kenn.io/docbank/internal/store"
	docsqlite "go.kenn.io/docbank/sqlite"
)

type countedReconcileCatalog struct {
	*store.Store

	examined           int
	enqueued           int
	pauseClaims        bool
	beforePrepareImage func()
	afterValidation    func(EmbeddingWorkClaim)
}

func (c *countedReconcileCatalog) ReconcileEmbeddingJobs(ctx context.Context, request store.EmbeddingReconcileRequest) (store.EmbeddingReconcileResult, error) {
	if c.beforePrepareImage != nil {
		prepare := request.PrepareImageGeneration
		request.PrepareImageGeneration = func(ctx context.Context, profile store.ProcessingProfileRecord, binding document.EmbeddingBindingV1, version string) (store.EmbeddingInputGenerationRecord, document.EmbeddingDescriptor, error) {
			c.beforePrepareImage()
			return prepare(ctx, profile, binding, version)
		}
	}
	result, err := c.Store.ReconcileEmbeddingJobs(ctx, request)
	c.examined += result.Examined
	c.enqueued += result.Enqueued
	return result, err
}

func (c *countedReconcileCatalog) ClaimNextEmbeddingWorkExcluding(ctx context.Context, owner string, at time.Time, lease time.Duration, fingerprints, excluded []string) (EmbeddingWorkClaim, EmbeddingWork, bool, error) {
	if c.pauseClaims {
		return EmbeddingWorkClaim{}, EmbeddingWork{}, false, nil
	}
	return c.Store.ClaimNextEmbeddingWorkExcluding(ctx, owner, at, lease, fingerprints, excluded)
}

func (c *countedReconcileCatalog) ValidateEmbeddingWork(ctx context.Context, claim EmbeddingWorkClaim, work EmbeddingWork, at time.Time) error {
	err := c.Store.ValidateEmbeddingWork(ctx, claim, work, at)
	if err == nil && c.afterValidation != nil {
		hook := c.afterValidation
		c.afterValidation = nil
		hook(claim)
	}
	return err
}

func TestEmbeddingWorkerWakesForConsentAndExpiry(t *testing.T) {
	t.Parallel()
	checkEmbeddingWorkerWakesForConsentAndExpiry(t, newPublicationFixture)
}

func TestWatchEmbeddingJobCannotResumeWithBuildConsent(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	descriptor := embeddingWorkerDescriptor(t)
	fixture, fake, worker, ordinary, _ := embeddingWorkerWithDescriptorFixture(t, newPublicationFixture,
		document.EmbeddingInputRenditionChunk, &descriptor)
	watch := ordinary
	watch.Authorization.InputClasses = []string{store.WatchRenditionChunkInputClass}
	_, err := fixture.catalog.EnqueueEmbeddingJob(ctx, watch)
	require.ErrorIs(t, err, store.ErrProcessingConsentRequired)
	auth := watch.Authorization
	_, err = fixture.catalog.GrantConsent(ctx, store.ProcessingConsentGrantRequest{
		Principal: auth.Principal, Scope: auth.Scope, ProfileFingerprint: auth.ProfileFingerprint,
		DisclosureFingerprint: auth.DisclosureFingerprint, InputClasses: auth.InputClasses,
		RetainedArtifactClasses: auth.RetainedArtifactClasses,
	})
	require.NoError(t, err)
	job, err := fixture.catalog.EnqueueEmbeddingJob(ctx, watch)
	require.NoError(t, err)
	_, err = fixture.catalog.RevokeConsent(ctx, store.ProcessingConsentRevocationRequest{Principal: auth.Principal, Scope: auth.Scope})
	require.NoError(t, err)
	_, err = fixture.catalog.GrantConsent(ctx, store.ProcessingConsentGrantRequest{
		Principal: auth.Principal, Scope: auth.Scope, ProfileFingerprint: auth.ProfileFingerprint,
		DisclosureFingerprint: auth.DisclosureFingerprint, InputClasses: ordinary.Authorization.InputClasses,
		RetainedArtifactClasses: auth.RetainedArtifactClasses,
	})
	require.NoError(t, err)

	_, err = worker.RunJob(ctx, job.ID)
	require.NoError(t, err)
	require.Zero(t, fake.runtime.calls(), "a worker must not submit a revoked watch job")
	status, err := fixture.catalog.EmbeddingJobByID(ctx, job.ID)
	require.NoError(t, err)
	require.Equal(t, store.EmbeddingFailureAuthorization, status.FailureCode)

	catalog := &countedReconcileCatalog{Store: fixture.catalog, pauseClaims: true}
	worker.catalog = catalog
	_, err = worker.ScanOnce(ctx)
	require.NoError(t, err)
	require.Positive(t, catalog.examined)
	require.Zero(t, catalog.enqueued, "the reconciler cannot replace watch authority with build consent")
	manual, err := fixture.catalog.EnqueueEmbeddingJob(ctx, ordinary)
	require.NoError(t, err)
	require.NotEqual(t, job.ID, manual.ID, "explicit processing still works")
}

func checkEmbeddingWorkerWakesForConsentAndExpiry(t *testing.T, makeFixture publicationFixtureFactory) {
	t.Helper()
	f, _, worker, request, config := embeddingWorkerWithDescriptorFixture(t, makeFixture, document.EmbeddingInputOriginalFile, nil)
	catalog := &countedReconcileCatalog{Store: f.catalog, pauseClaims: true}
	worker.catalog = catalog
	now := time.Now().UTC()
	worker.clock = func() time.Time { return now }
	scan := func() {
		t.Helper()
		catalog.examined, catalog.enqueued = 0, 0
		_, err := worker.ScanOnce(t.Context())
		require.NoError(t, err)
		now = now.Add(time.Minute)
	}
	scan()
	scan()
	require.Zero(t, catalog.examined)
	old, err := f.catalog.EnqueueEmbeddingJob(t.Context(), request)
	require.NoError(t, err)
	claim, _, found, err := f.catalog.ClaimEmbeddingWork(t.Context(), old.ID, "old-worker", now, time.Minute, worker.descriptorFingerprints)
	require.NoError(t, err)
	require.True(t, found)
	require.NoError(t, f.catalog.AbandonEmbeddingWork(t.Context(), claim, now))
	expires := now.Add(5 * time.Minute)
	consent := request.Authorization
	_, err = f.catalog.GrantConsent(t.Context(), store.ProcessingConsentGrantRequest{
		Principal: consent.Principal, Scope: consent.Scope, ProfileFingerprint: consent.ProfileFingerprint,
		DisclosureFingerprint: consent.DisclosureFingerprint, InputClasses: consent.InputClasses,
		RetainedArtifactClasses: consent.RetainedArtifactClasses, ExpiresAt: &expires,
	})
	require.NoError(t, err)
	scan()
	require.Positive(t, catalog.enqueued, "a fresh grant creates its own authorized job")
	newer, err := f.catalog.EnqueueEmbeddingJob(t.Context(), request)
	require.NoError(t, err)
	require.NotEqual(t, old.ID, newer.ID)
	claim, work, found, err := f.catalog.ClaimEmbeddingWork(t.Context(), newer.ID, "new-worker", now, time.Minute, worker.descriptorFingerprints)
	require.NoError(t, err)
	require.True(t, found)
	require.NoError(t, f.catalog.FailEmbeddingWork(t.Context(), claim, work, store.EmbeddingFailureInputRejected, store.EmbeddingAttemptReceipt{}, now))
	scan() // Observe the terminal job write before settling.
	scan()
	require.Zero(t, catalog.examined)
	now = expires
	scan()
	require.Positive(t, catalog.enqueued, "expiry returns to the older grant and resumes its abandoned job")
	scan() // Observe the resumed job write.
	scan()
	require.Zero(t, catalog.examined)
	restarted, err := NewEmbeddingWorker(config)
	require.NoError(t, err)
	restarted.catalog = catalog
	restarted.clock = worker.clock
	catalog.examined = 0
	_, err = restarted.ScanOnce(t.Context())
	require.NoError(t, err)
	require.Positive(t, catalog.examined, "restart always recovers durable authority")

	expires = now.Add(5 * time.Minute)
	grantRequest := store.ProcessingConsentGrantRequest{
		Principal: consent.Principal, Scope: consent.Scope, ProfileFingerprint: consent.ProfileFingerprint,
		DisclosureFingerprint: consent.DisclosureFingerprint, InputClasses: consent.InputClasses,
		RetainedArtifactClasses: consent.RetainedArtifactClasses, ExpiresAt: &expires,
	}
	_, err = f.catalog.GrantConsent(t.Context(), grantRequest)
	require.NoError(t, err)
	grantRequest.ExpiresAt = nil
	_, err = f.catalog.GrantConsent(t.Context(), grantRequest)
	require.NoError(t, err)
	permanent, err := f.catalog.EnqueueEmbeddingJob(t.Context(), request)
	require.NoError(t, err)
	claim, work, found, err = f.catalog.ClaimEmbeddingWork(t.Context(), permanent.ID, "permanent-worker", now, time.Minute, worker.descriptorFingerprints)
	require.NoError(t, err)
	require.True(t, found)
	require.NoError(t, f.catalog.FailEmbeddingWork(t.Context(), claim, work, store.EmbeddingFailureInputRejected, store.EmbeddingAttemptReceipt{}, now))
	scan()
	require.Positive(t, catalog.examined, "the permanent grant write wakes discovery")
	scan()
	require.Zero(t, catalog.examined)
	revision := f.catalog.WriteRevision()
	now = expires
	scan()
	require.Equal(t, revision, f.catalog.WriteRevision())
	require.Zero(t, catalog.enqueued)
	require.Zero(t, catalog.examined, "an unused older grant's expiry keeps discovery idle")
}

func TestEmbeddingWorkerSettlesOnlyPermanentInputFailures(t *testing.T) {
	t.Parallel()
	t.Run("photo preview blob recovers", func(t *testing.T) {
		t.Parallel()
		f := newPhotoDescriptionFixture(t)
		x := newImageEmbeddingService(t, f)
		f.grant(t, x.service, "images")
		view, reason, err := photoDescriptionPreview(t.Context(), f.catalog, f.node.CurrentVersionID)
		require.NoError(t, err)
		require.Empty(t, reason)
		hash := view.Generation.Preview.Output.BlobSHA256
		source, err := f.blobs.OpenContext(t.Context(), hash)
		require.NoError(t, err)
		raw, err := io.ReadAll(source)
		require.NoError(t, err)
		require.NoError(t, source.Close())
		require.NoError(t, f.blobs.Remove(hash))
		_, _, err = x.service.EmbeddingRuntimes().ImageGeneration(t.Context(), x.service.profiles["images"].record, x.binding, f.node.CurrentVersionID)
		require.ErrorIs(t, err, errPhotoDescriptionInput)
		catalog := &countedReconcileCatalog{Store: f.catalog, pauseClaims: true}
		preparations := 0
		catalog.beforePrepareImage = func() { preparations++ }
		worker, err := NewEmbeddingWorker(EmbeddingWorkerConfig{Catalog: catalog, Authority: f.catalog, Blobs: f.blobs, GenerationBlobs: f.blobs, Runtime: x.service.EmbeddingRuntimes(), Gate: newTestOperationGate(), Owner: "synthetic-images", RetryLimit: 3, RetryBaseDelay: time.Millisecond, MaxRetryDelay: time.Second, AttemptLifetime: 10 * time.Minute, MaxRows: 100, MaxDimensions: 100, MaxVectorBlobBytes: 1 << 20, LeaseDuration: time.Minute, IdleDelay: time.Millisecond, DescriptorFingerprints: []string{x.descriptor.Fingerprint}})
		require.NoError(t, err)
		now := time.Now().UTC()
		worker.clock = func() time.Time { return now }
		_, err = worker.ScanOnce(t.Context())
		require.NoError(t, err)
		require.Equal(t, 1, preparations)
		require.Zero(t, catalog.enqueued)

		revision := f.catalog.WriteRevision()
		_, err = f.blobs.WriteDetailedContext(t.Context(), bytes.NewReader(raw))
		require.NoError(t, err)
		require.Equal(t, revision, f.catalog.WriteRevision(), "blob recovery needs no catalog write")
		now = now.Add(time.Minute)
		catalog.pauseClaims = false
		processed, err := worker.ScanOnce(t.Context())
		require.NoError(t, err)
		require.Equal(t, 1, processed, "retry image preparation after the preview blob recovers")
	})
	for _, tc := range []struct {
		name   string
		column string
		value  func(*testing.T, publicationFixture) string
	}{
		{"checksum mismatch", "generation_checksum", func(_ *testing.T, _ publicationFixture) string {
			return workerHash("damaged generation checksum")
		}},
		{"evidence over limit", "evidence_fingerprint", func(t *testing.T, f publicationFixture) string {
			t.Helper()
			receipt, err := f.blobs.WriteDetailedContext(t.Context(), bytes.NewReader(make([]byte, (64<<20)+1)))
			require.NoError(t, err)
			require.NoError(t, f.catalog.RecordRenditionBlob(t.Context(), receipt.Hash, receipt.Size, processingBlobPhysical(t, receipt)))
			return receipt.Hash
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f, _, worker, request := newRealEmbeddingWorker(t, document.EmbeddingInputRenditionChunk)
			job, err := f.catalog.EnqueueEmbeddingJob(t.Context(), request)
			require.NoError(t, err)
			claim, _, found, err := f.catalog.ClaimEmbeddingWork(t.Context(), job.ID, "abandoned-worker", time.Now(), time.Minute, worker.descriptorFingerprints)
			require.NoError(t, err)
			require.True(t, found)
			require.NoError(t, f.catalog.AbandonEmbeddingWork(t.Context(), claim, time.Now()))
			// Damage catalog authority while retaining hash-valid physical blobs.
			value := tc.value(t, f)
			db, err := store.DefaultSQLiteDriver().Open(f.databasePath, docsqlite.OpenOptions{Access: docsqlite.ReadWriteExisting, TransactionMode: docsqlite.Immediate})
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, db.Close()) })
			_, err = db.ExecContext(t.Context(), `DROP TRIGGER embedding_input_generations_immutable_update`)
			require.NoError(t, err)
			_, err = db.ExecContext(t.Context(), `UPDATE embedding_input_generations SET `+tc.column+`=? WHERE generation_id=?`, value, request.InputGeneration.ID)
			require.NoError(t, err)
			generation := request.InputGeneration
			if tc.column == "generation_checksum" {
				generation.GenerationChecksum = value
			} else {
				generation.EvidenceFingerprint = value
			}
			_, err = hydrateEmbeddingGeneration(t.Context(), f.blobs, generation)
			require.ErrorIs(t, err, ErrEmbeddingInputRejected)
			catalog := &countedReconcileCatalog{Store: f.catalog, pauseClaims: true}
			worker.catalog = catalog
			now := time.Now().UTC()
			worker.clock = func() time.Time { return now }
			_, err = worker.ScanOnce(t.Context())
			require.NoError(t, err)
			require.Positive(t, catalog.examined)
			require.Zero(t, catalog.enqueued)
			now = now.Add(time.Minute)
			catalog.examined = 0
			_, err = worker.ScanOnce(t.Context())
			require.NoError(t, err)
			require.Zero(t, catalog.examined, "permanently rejected input lets the vault settle")
		})
	}
}

func TestEmbeddingWorkerRecoversBlobOperationContextErrors(t *testing.T) {
	t.Parallel()
	checkEmbeddingWorkerRecoversBlobOperationContextErrors(t, newPublicationFixture)
}

func checkEmbeddingWorkerRecoversBlobOperationContextErrors(t *testing.T, makeFixture publicationFixtureFactory) {
	t.Helper()
	for _, inputErr := range []error{context.DeadlineExceeded, errors.New("synthetic blob temporarily unavailable")} {
		t.Run(inputErr.Error(), func(t *testing.T) {
			t.Parallel()
			f, _, worker, request := embeddingWorkerWithFixture(t, makeFixture, document.EmbeddingInputRenditionChunk)
			job, err := f.catalog.EnqueueEmbeddingJob(t.Context(), request)
			require.NoError(t, err)
			now := time.Now().UTC()
			claim, _, found, err := f.catalog.ClaimEmbeddingWork(t.Context(), job.ID, "abandoned-worker", now, time.Minute, worker.descriptorFingerprints)
			require.NoError(t, err)
			require.True(t, found)
			require.NoError(t, f.catalog.AbandonEmbeddingWork(t.Context(), claim, now))
			catalog := &countedReconcileCatalog{Store: f.catalog}
			worker.catalog = catalog
			worker.clock = func() time.Time { return now }
			worker.generationBlobs = &embeddingRuntimeTestBlobs{openErr: inputErr}
			processed, err := worker.ScanOnce(t.Context())
			require.NoError(t, err)
			require.Zero(t, processed)
			require.Positive(t, catalog.examined)
			require.Zero(t, catalog.enqueued)

			revision := f.catalog.WriteRevision()
			worker.generationBlobs = f.blobs
			now = now.Add(time.Minute)
			require.Equal(t, revision, f.catalog.WriteRevision(), "blob recovery needs no catalog write")
			processed, err = worker.ScanOnce(t.Context())
			require.NoError(t, err)
			require.Equal(t, 1, catalog.enqueued, "retry discovery after the blob operation recovers")
			require.Equal(t, 1, processed)
			completed, err := f.catalog.EmbeddingJobByID(t.Context(), job.ID)
			require.NoError(t, err)
			require.Equal(t, "completed", completed.State)
		})
	}
}

type watchedMP4Fixture struct {
	publication      publicationFixture
	provider         *embeddingWorkerFixture
	config           ServiceConfig
	service          *Service
	worker           *EmbeddingWorker
	profile          configuredProfile
	binding          document.EmbeddingBindingV1
	inputFingerprint string
	now              time.Time
}

func newWatchedMP4Fixture(t *testing.T) *watchedMP4Fixture {
	t.Helper()
	f := &watchedMP4Fixture{
		publication: newPublicationFixture(t),
		provider:    newEmbeddingWorkerFixture(t),
		now:         time.Now().UTC().Add(time.Minute),
	}
	provider := &embeddingWorkerProvider{runtime: f.provider.runtime, binding: "direct", descriptor: f.provider.descriptor}
	var portable document.ProcessingProfileV1
	require.NoError(t, json.Unmarshal(f.provider.profile.CanonicalProfile, &portable))
	portable.Rendition = nil
	portable.RetentionDisclosure.RetainSanitizedMarkdown = false
	portable.Embeddings = portable.Embeddings[1:]
	portable.Embeddings[0].MaxInputBytes = 64 << 10
	f.config = ServiceConfig{Catalog: f.publication.catalog, Blobs: f.publication.blobs,
		Gate: newTestOperationGate(), SpoolDirectory: t.TempDir(),
		Profiles: map[string]ProfileConfig{"video": {Profile: portable,
			EmbeddingProviders:     map[string]document.EmbeddingProvider{"direct": provider},
			AutomaticVideoBindings: map[string]struct{}{"direct": {}},
		}},
	}
	f.open(t)
	return f
}

func (f *watchedMP4Fixture) open(t *testing.T) {
	t.Helper()
	var err error
	f.service, err = NewService(t.Context(), f.config)
	require.NoError(t, err)
	f.profile = f.service.profiles["video"]
	f.binding = f.profile.portable.Embeddings[0]
	_, fingerprints, err := document.CanonicalProfile(f.profile.portable)
	require.NoError(t, err)
	f.inputFingerprint = fingerprints.EmbeddingInput[f.binding.Name]
	f.worker, err = NewEmbeddingWorker(EmbeddingWorkerConfig{
		Clock:   func() time.Time { return f.now },
		Catalog: f.config.Catalog, Authority: f.config.Catalog, Blobs: f.config.Blobs, GenerationBlobs: f.config.Blobs,
		Runtime: f.service.embeddings, Gate: f.config.Gate, Owner: "watched-video-worker",
		LeaseDuration: time.Minute, IdleDelay: time.Millisecond, RetryLimit: 3, MaxRetryDelay: time.Second,
		AttemptLifetime: time.Minute, MaxRows: 100, MaxDimensions: 8, MaxVectorBlobBytes: 1 << 20,
		DescriptorFingerprints: f.service.embeddings.Fingerprints(),
	})
	require.NoError(t, err)
}

func (f *watchedMP4Fixture) add(t *testing.T, name string, data []byte) Selector {
	t.Helper()
	ctx := t.Context()
	receipt, err := f.config.Blobs.WriteDetailedContext(ctx, bytes.NewReader(data))
	require.NoError(t, err)
	run, err := f.config.Catalog.BeginIngest(ctx, "watch", "synthetic-watch")
	require.NoError(t, err)
	node, err := f.config.Catalog.IngestFileExact(ctx, run, f.config.Catalog.RootID(), name, receipt.Hash, receipt.Size,
		"video/mp4", name, "", processingBlobPhysical(t, receipt))
	require.NoError(t, err)
	return Selector{NodeID: node.ID, ContentVersionID: node.CurrentVersionID, Profile: "video"}
}

func (f *watchedMP4Fixture) enqueue(t *testing.T, selector Selector, automatic bool) string {
	t.Helper()
	ctx := t.Context()
	version, err := f.config.Catalog.ContentVersionByID(ctx, selector.ContentVersionID)
	require.NoError(t, err)
	requests := f.service.profileConsentRequests(f.profile)
	consent := requests[0]
	if automatic {
		consent = requests[1]
	}
	generation := store.DirectEmbeddingGeneration(version, f.profile.record.Fingerprint, f.inputFingerprint, f.binding)
	job, err := f.config.Catalog.EnqueueEmbeddingJob(ctx, store.EmbeddingJobRequest{
		ContentVersionID: version.ID, Profile: f.profile.record, BindingID: f.binding.Name,
		VectorSpaceID: f.profile.vectorSpaces[f.binding.Name], Descriptor: f.provider.descriptor,
		InputGeneration: generation, Authorization: consent,
	})
	require.NoError(t, err)
	return job.ID
}

func TestEmbeddingWorkerDiscoversWatchedMP4s(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newWatchedMP4Fixture(t)
	var uploaded []string
	f.provider.runtime.inspectInputs = func(inputs []document.EmbeddingInput) {
		require.Len(t, inputs, 1)
		require.Equal(t, document.EmbeddingInputOriginalFile, inputs[0].Kind)
		data, err := io.ReadAll(inputs[0].Source)
		require.NoError(t, err)
		uploaded = append(uploaded, workerHashBytes(data))
	}

	firstBytes, secondBytes := mediatest.H265MP4(), mediatest.VP9MP4()
	first := f.add(t, "first.mp4", firstBytes)
	plan, err := f.service.Plan(ctx, first)
	require.NoError(t, err)
	require.Equal(t, automaticVideoScope, plan.Estimate.Scope)
	require.Contains(t, plan.DisclosedClasses, store.AutomaticOriginalFileConsentClass)

	// Explicit-only consent must not start automatic discovery.
	manualGrant := f.service.profileConsentRequests(f.profile)[0]
	_, err = f.config.Catalog.GrantConsent(ctx, store.ProcessingConsentGrantRequest{
		Principal: manualGrant.Principal, Scope: manualGrant.Scope, ProfileFingerprint: manualGrant.ProfileFingerprint,
		DisclosureFingerprint: manualGrant.DisclosureFingerprint, InputClasses: manualGrant.InputClasses,
		RetainedArtifactClasses: manualGrant.RetainedArtifactClasses,
	})
	require.NoError(t, err)
	plan, err = f.service.Plan(ctx, first)
	require.NoError(t, err)
	require.True(t, plan.ConsentRequired)
	_, err = f.worker.ScanOnce(ctx)
	require.NoError(t, err)
	require.Empty(t, uploaded)

	// Approving the full plan embeds existing MP4s, new watch imports, and replacements,
	// while skipping oversized files and rejecting malformed MP4 bytes.
	_, err = f.service.GrantConsent(ctx, ConsentGrantRequest{Selector: first, PlanFingerprint: plan.Fingerprint})
	require.NoError(t, err)
	f.now = f.now.Add(time.Minute)
	_, err = f.worker.ScanOnce(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{workerHashBytes(firstBytes)}, uploaded)

	second := f.add(t, "second.mp4", secondBytes)
	f.add(t, "invalid.mp4", mediatest.MP4(16, 16, 1_000))
	oversized := make([]byte, f.binding.MaxInputBytes+1)
	copy(oversized, firstBytes)
	oversizedSel := f.add(t, "oversized.mp4", oversized)
	replacement := mediatest.H264AACMP4()
	receipt, err := f.config.Blobs.WriteDetailedContext(ctx, bytes.NewReader(replacement))
	require.NoError(t, err)
	_, current, changed, err := f.config.Catalog.SyncWatchedContent(ctx, "synthetic-watch", "first.mp4",
		receipt.Hash, receipt.Size, "video/mp4", false, processingBlobPhysical(t, receipt))
	require.NoError(t, err)
	require.True(t, changed)
	f.now = f.now.Add(time.Minute)
	for range 2 {
		_, err = f.worker.ScanOnce(ctx)
		require.NoError(t, err)
	}
	require.ElementsMatch(t, []string{workerHashBytes(firstBytes), workerHashBytes(secondBytes), workerHashBytes(replacement)}, uploaded)
	oversizedJobs, err := f.config.Catalog.EmbeddingJobsForVersionProfile(ctx, oversizedSel.ContentVersionID, f.profile.record.Fingerprint)
	require.NoError(t, err)
	require.Empty(t, oversizedJobs)

	// Opt-out abandons queued automatic work and stops new discovery, while keeping vectors searchable.
	index, err := NewIndexWorker(IndexWorkerConfig{Catalog: f.config.Catalog, Mutate: f.config.Gate.MutateContext,
		Owner: "video-index", BuildLease: time.Minute, ReaderLease: time.Minute, IdleDelay: time.Second,
		ReadVectorSet: func(ctx context.Context, member store.VectorIndexMember) ([]byte, error) {
			return f.config.Catalog.ReadVectorIndexVectorSet(ctx, f.config.Blobs, member)
		}})
	require.NoError(t, err)
	_, err = index.Rebuild(ctx, f.profile.vectorSpaces["direct"])
	require.NoError(t, err)

	queuedSel := f.add(t, "queued.mp4", mediatest.H265MP4())
	queuedID := f.enqueue(t, queuedSel, true)
	videoConfig := f.config.Profiles["video"]
	videoConfig.AutomaticVideoBindings = nil
	f.config.Profiles["video"] = videoConfig
	f.open(t)
	unadmitted := f.add(t, "after-opt-out.mp4", mediatest.VP9MP4())
	f.now = f.now.Add(time.Minute)
	for range 2 {
		_, err = f.worker.ScanOnce(ctx)
		require.NoError(t, err)
	}
	queuedStatus, err := f.config.Catalog.EmbeddingJobByID(ctx, queuedID)
	require.NoError(t, err)
	require.Equal(t, "abandoned", queuedStatus.State)
	unadmittedJobs, err := f.config.Catalog.EmbeddingJobsForVersionProfile(ctx, unadmitted.ContentVersionID, f.profile.record.Fingerprint)
	require.NoError(t, err)
	require.Empty(t, unadmittedJobs)

	first.ContentVersionID = current.ID
	report, err := f.service.FindSimilar(ctx, SimilarRequest{Selector: first, BindingID: "direct",
		Fence: SourceFence{VaultUID: f.config.Catalog.VaultID(), ContentVersionIDs: []string{
			current.ID, second.ContentVersionID,
		}}})
	require.NoError(t, err)
	require.Len(t, report.Results, 1)
	require.Equal(t, second.ContentVersionID, report.Results[0].Document.ContentVersionID)
	require.Len(t, uploaded, 3)
}

func TestWatchedMP4ManualAndAutomaticShareGeneration(t *testing.T) {
	t.Parallel()
	// Discovery skips when manual work is already queued or published.
	for _, publishFirst := range []bool{false, true} {
		t.Run("manual_first_published_"+strconv.FormatBool(publishFirst), func(t *testing.T) {
			t.Parallel()
			f := newWatchedMP4Fixture(t)
			sel := f.add(t, "clip.mp4", mediatest.H265MP4())
			require.NoError(t, f.service.grantProfileConsent(t.Context(), f.profile, nil))
			manual := f.enqueue(t, sel, false)
			if publishFirst {
				_, err := f.worker.RunJob(t.Context(), manual)
				require.NoError(t, err)
			}
			_, err := f.worker.ScanOnce(t.Context())
			require.NoError(t, err)
			require.Equal(t, 1, f.provider.runtime.calls())
			jobs, err := f.config.Catalog.EmbeddingJobsForVersionProfile(t.Context(), sel.ContentVersionID, f.profile.record.Fingerprint)
			require.NoError(t, err)
			require.Len(t, jobs, 1)
			require.Equal(t, "completed", jobs[0].State)
		})
	}

	// Publishing either job satisfies a queued/retry-waiting peer sharing the same generation ID.
	t.Run("peer_satisfied_on_publish", func(t *testing.T) {
		t.Parallel()
		f := newWatchedMP4Fixture(t)
		sel := f.add(t, "shared.mp4", mediatest.VP9MP4())
		require.NoError(t, f.service.grantProfileConsent(t.Context(), f.profile, nil))
		manual := f.enqueue(t, sel, false)
		automatic := f.enqueue(t, sel, true)
		processed, err := f.worker.RunJob(t.Context(), automatic)
		require.NoError(t, err)
		require.True(t, processed)
		require.Equal(t, 1, f.provider.runtime.calls())
		manualStatus, err := f.config.Catalog.EmbeddingJobByID(t.Context(), manual)
		require.NoError(t, err)
		require.True(t, manualStatus.Satisfied)
		_, err = f.worker.ScanOnce(t.Context())
		require.NoError(t, err)
		require.Equal(t, 1, f.provider.runtime.calls(), "satisfied peer must not upload again")
	})

	// An overlapping explicit build waits for an in-flight automatic upload and reuses its published head.
	t.Run("automatic_running_blocks_overlapping_explicit_build", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			ctx := t.Context()
			f := newWatchedMP4Fixture(t)
			sel := f.add(t, "overlap.mp4", mediatest.H265MP4())
			plan, err := f.service.Plan(ctx, sel)
			require.NoError(t, err)
			_, err = f.service.GrantConsent(ctx, ConsentGrantRequest{Selector: sel, PlanFingerprint: plan.Fingerprint})
			require.NoError(t, err)

			entered, release := make(chan struct{}), make(chan struct{})
			f.provider.runtime.inspectInputs = func([]document.EmbeddingInput) {
				close(entered)
				<-release
			}
			autoErr := make(chan error, 1)
			go func() {
				_, err := f.worker.ScanOnce(ctx)
				autoErr <- err
			}()
			<-entered

			enqueued := make(chan Job, 1)
			type startResult struct {
				job Job
				err error
			}
			startDone := make(chan startResult, 1)
			go func() {
				job, err := f.service.StartWithProgress(ctx, StartRequest{Selector: sel, PlanFingerprint: plan.Fingerprint},
					func(job Job) { enqueued <- job })
				startDone <- startResult{job, err}
			}()
			queuedJob := <-enqueued
			require.Len(t, queuedJob.EmbeddingJobIDs, 1)
			time.Sleep(150 * time.Millisecond)
			require.Equal(t, 1, f.provider.runtime.calls(), "overlapping explicit build must not upload in parallel")
			select {
			case result := <-startDone:
				t.Fatalf("explicit build finished before automatic upload completed: %+v", result)
			default:
			}

			close(release)
			require.NoError(t, <-autoErr)
			result := <-startDone
			require.NoError(t, result.err)
			status, err := f.service.Status(ctx, result.job.ID)
			require.NoError(t, err)
			require.Equal(t, "completed", status.State)
			require.Equal(t, 1, status.CompletedBindings)
			require.Equal(t, 1, f.provider.runtime.calls(), "waiting explicit build reuses the automatic upload")
			jobs, err := f.config.Catalog.EmbeddingJobsForVersionProfile(ctx, sel.ContentVersionID, f.profile.record.Fingerprint)
			require.NoError(t, err)
			require.Len(t, jobs, 2)
			manualStatus, err := f.config.Catalog.EmbeddingJobByID(ctx, queuedJob.EmbeddingJobIDs[0])
			require.NoError(t, err)
			require.True(t, manualStatus.Satisfied)
		})
	})
}

func TestWatchedMP4RestoreAfterOptOutSendsNothing(t *testing.T) {
	t.Parallel()
	f := newWatchedMP4Fixture(t)
	autoOnly := f.add(t, "auto-only.mp4", mediatest.H265MP4())
	manual := f.add(t, "manual.mp4", mediatest.VP9MP4())
	require.NoError(t, f.service.grantProfileConsent(t.Context(), f.profile, nil))
	f.enqueue(t, autoOnly, true)
	f.enqueue(t, manual, false)

	var metadata bytes.Buffer
	require.NoError(t, f.config.Catalog.ExportMetadata(t.Context(), &metadata))
	restored, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "restored.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, restored.Close()) })
	require.NoError(t, restored.ImportMetadata(t.Context(), &metadata))
	f.config.Catalog = restored
	videoConfig := f.config.Profiles["video"]
	videoConfig.AutomaticVideoBindings = nil
	f.config.Profiles["video"] = videoConfig
	f.open(t)
	require.NoError(t, f.service.grantProfileConsent(t.Context(), f.profile, nil))

	_, err = f.worker.ScanOnce(t.Context())
	require.NoError(t, err)
	require.Equal(t, 1, f.provider.runtime.calls(), "only the explicit request recovers after restore")
	autoJobs, err := restored.EmbeddingJobsForVersionProfile(t.Context(), autoOnly.ContentVersionID, f.profile.record.Fingerprint)
	require.NoError(t, err)
	require.Empty(t, autoJobs)
	manualJobs, err := restored.EmbeddingJobsForVersionProfile(t.Context(), manual.ContentVersionID, f.profile.record.Fingerprint)
	require.NoError(t, err)
	require.Len(t, manualJobs, 1)
	require.Equal(t, "completed", manualJobs[0].State)
}

func TestWatchedMP4ConsentScopedPerBindingAndFitsMaxProfile(t *testing.T) {
	t.Parallel()
	// Automatic scope stays within the 256-character schema limit even after the longest face scope.
	require.LessOrEqual(t, len("Turning on face suggestions queues all eligible photos throughout this vault, including faces in Hidden photos. "+automaticVideoScope), 256)

	// Opting a second binding with the same portable disclosure into automatic discovery requires fresh consent.
	f := newWatchedMP4Fixture(t)
	video := f.config.Profiles["video"]
	sibling := video.Profile.Embeddings[0]
	sibling.Name = "second-binding"
	video.Profile.Embeddings = append(video.Profile.Embeddings, sibling)
	video.EmbeddingProviders[sibling.Name] = video.EmbeddingProviders["direct"]
	f.config.Profiles["video"] = video
	f.open(t)
	sel := f.add(t, "shared-disclosure.mp4", mediatest.H265MP4())
	require.NoError(t, f.service.grantProfileConsent(t.Context(), f.profile, nil))

	video.AutomaticVideoBindings = map[string]struct{}{sibling.Name: {}}
	f.config.Profiles["video"] = video
	f.open(t)
	plan, err := f.service.Plan(t.Context(), sel)
	require.NoError(t, err)
	require.True(t, plan.ConsentRequired)
	_, err = f.worker.ScanOnce(t.Context())
	require.NoError(t, err)
	require.Zero(t, f.provider.runtime.calls())

	// The maximum 64-binding automatic profile fits in one consent set.
	base := video.Profile.Embeddings[0]
	provider := video.EmbeddingProviders["direct"]
	video.Profile.Embeddings = make([]document.EmbeddingBindingV1, document.MaxProcessingEmbeddings)
	video.EmbeddingProviders = make(map[string]document.EmbeddingProvider, document.MaxProcessingEmbeddings)
	video.AutomaticVideoBindings = make(map[string]struct{}, document.MaxProcessingEmbeddings)
	for index := range video.Profile.Embeddings {
		binding := base
		binding.Name = "direct-" + strconv.Itoa(100+index)
		video.Profile.Embeddings[index] = binding
		video.EmbeddingProviders[binding.Name] = provider
		video.AutomaticVideoBindings[binding.Name] = struct{}{}
	}
	f.config.Profiles["video"] = video
	f.open(t)
	plan, err = f.service.Plan(t.Context(), sel)
	require.NoError(t, err)
	require.LessOrEqual(t, len(plan.Flow), store.MaxProcessingConsentGrants)
	_, err = f.service.GrantConsent(t.Context(), ConsentGrantRequest{Selector: sel, PlanFingerprint: plan.Fingerprint})
	require.NoError(t, err)
	plan, err = f.service.Plan(t.Context(), sel)
	require.NoError(t, err)
	require.False(t, plan.ConsentRequired)
}
