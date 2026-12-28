package processing

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"image/color"
	"math"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/media"
	"go.kenn.io/docbank/document/media/mediatest"
	"go.kenn.io/docbank/document/plaintext"
	"go.kenn.io/docbank/document/vision"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
)

func TestRenditionReadinessPreservesMalformedJSONForPlaintext(t *testing.T) {
	t.Parallel()
	fixture := newPublicationFixture(t)
	provider, err := plaintext.New(plaintext.Profile{MaxDocumentBytes: 1 << 20})
	require.NoError(t, err)
	stored := workerProcessingProfile(t, provider.Descriptor())
	var portable document.ProcessingProfileV1
	require.NoError(t, json.Unmarshal(stored.CanonicalProfile, &portable))
	profile := configuredProfile{portable: portable, record: stored, provider: provider}
	node := storeFile(t, fixture.catalog, fixture.blobs, "broken.json", []byte("{broken"), "application/json")
	version := mustVersion(t, fixture.catalog, node.CurrentVersionID)
	capability, err := inspectRenditionSource(t.Context(), fixture.blobs, node, version, profile, false)
	require.NoError(t, err)
	require.False(t, capability.Eligible)
	require.Equal(t, media.CapabilityReasonMalformed, capability.Reason)
}

func TestOfficeReferenceApprovalOnlyAppliesToReviewedRun(t *testing.T) {
	t.Parallel()
	t.Run("linked image", func(t *testing.T) { testOfficeReferenceApproval(t, true) })
	t.Run("unnecessary approval", func(t *testing.T) { testOfficeReferenceApproval(t, false) })
}

func testOfficeReferenceApproval(t *testing.T, linked bool) {
	t.Helper()
	const mime = "application/vnd.openxmlformats-officedocument.presentationml.presentation"
	var source bytes.Buffer
	writer := zip.NewWriter(&source)
	entries := map[string]string{
		"[Content_Types].xml":              `<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types"><Override PartName="/ppt/presentation.xml" ContentType="application/vnd.openxmlformats-officedocument.presentationml.presentation.main+xml"/></Types>`,
		"ppt/presentation.xml":             `<p:presentation xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main"/>`,
		"ppt/slides/slide1.xml":            `<a:blip xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships" r:link="rId1"/>`,
		"ppt/slides/_rels/slide1.xml.rels": `<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"><Relationship Id="rId1" Target="https://example.invalid/logo.png" TargetMode="External" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/image"/></Relationships>`,
	}
	if !linked {
		delete(entries, "ppt/slides/_rels/slide1.xml.rels")
		entries["ppt/slides/slide1.xml"] = `<p:sld xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main"/>`
	}
	for name, body := range entries {
		entry, err := writer.Create(name)
		require.NoError(t, err)
		_, err = entry.Write([]byte(body))
		require.NoError(t, err)
	}
	require.NoError(t, writer.Close())
	fixture := newPublicationFixture(t)
	provider := newWorkerProvider(t)
	desc := provider.Descriptor()
	desc.Fingerprint = ""
	desc.SupportedFormats = []document.RenditionFormatCapability{{
		MediaFamily: "presentation", MediaType: mime, InputKind: document.RenditionInputOriginalFile,
	}}
	provider.descriptor = mustRenditionDescriptor(t, desc)
	stored := workerProcessingProfile(t, provider.Descriptor())
	var profile document.ProcessingProfileV1
	require.NoError(t, json.Unmarshal(stored.CanonicalProfile, &profile))
	profile.Rendition.TrustBoundary = string(provider.Descriptor().TrustBoundary)
	service := mustService(t, ServiceConfig{Catalog: fixture.catalog, Blobs: fixture.blobs,
		Gate: newWorkerTestGate(), SpoolDirectory: t.TempDir(),
		Profiles: map[string]ProfileConfig{"office": {Profile: profile, RenditionProvider: provider}},
	})
	node := storeFile(t, fixture.catalog, fixture.blobs, "slides.pptx", source.Bytes(), mime)
	selector := Selector{NodeID: node.ID, ContentVersionID: node.CurrentVersionID, Profile: "office"}
	plan := mustPlan(t, service, selector)
	request := StartRequest{Selector: selector, PlanFingerprint: plan.Fingerprint, Consent: true}
	if linked {
		require.Equal(t, "office_external_reference", plan.RenditionIneligibleReason)
		_, err := service.Start(t.Context(), request)
		require.ErrorIs(t, err, ErrSourceIneligible)
		require.Zero(t, provider.calls)
		version := mustVersion(t, fixture.catalog, node.CurrentVersionID)
		_, err = prepareProviderExecution(t.Context(), fixture.catalog, fixture.blobs, t.TempDir(), node, version,
			service.profiles["office"], service.clock, &document.AuthorizedUploadMetadata{CapabilityRecordChecksum: strings.Repeat("0", 64)})
		require.ErrorIs(t, err, ErrSourceIneligible)

		// Reproduce the approval queued before chart support.
		policy := renditionInspectionPolicy(node, version, service.profiles["office"])
		policy.MaxCharacters = 1_000_000_000
		policy.AllowOfficeExternalReferences = true
		approved, err := media.InspectCapability(t.Context(), bytes.NewReader(source.Bytes()), policy)
		require.NoError(t, err)
		require.True(t, approved.Eligible)
		execution, err := prepareProviderExecution(t.Context(), fixture.catalog, fixture.blobs, t.TempDir(), node, version,
			service.profiles["office"], service.clock, &document.AuthorizedUploadMetadata{CapabilityRecordChecksum: approved.Checksum})
		require.NoError(t, err)
		require.NoError(t, execution.Upload.Close())
	} else {
		require.Empty(t, plan.RenditionIneligibleReason)
	}
	request.AllowOfficeExternalReferences = true
	// A daemon worker may claim the job before the initiating request does.
	worker := fixture.worker(t, RenditionWorkerConfig{Runtime: service.renditions, Gate: service.gate, Clock: service.clock})
	_, err := service.StartWithProgress(t.Context(), request, func(job Job) {
		processed, err := worker.RunJob(t.Context(), job.RenditionJobID)
		require.NoError(t, err)
		require.True(t, processed)
		require.Equal(t, 1, provider.calls)
	})
	require.NoError(t, err)
	require.Equal(t, 1, provider.calls)
	if !linked {
		return
	}
	require.Equal(t, "office_external_reference", mustPlan(t, service, selector).RenditionIneligibleReason)
	request.AllowOfficeExternalReferences = false
	_, err = service.Start(t.Context(), request)
	require.ErrorIs(t, err, ErrSourceIneligible)
	require.Equal(t, 1, provider.calls)
}

func TestProcessingServiceRefusesUnsupportedFormatBeforeEnqueue(t *testing.T) {
	t.Parallel()
	fixture := newPublicationFixture(t)
	provider := newWorkerProvider(t)
	stored := workerProcessingProfile(t, provider.Descriptor())
	var profile document.ProcessingProfileV1
	require.NoError(t, json.Unmarshal(stored.CanonicalProfile, &profile))
	profile.Rendition.TrustBoundary = string(provider.Descriptor().TrustBoundary)
	service := mustService(t, ServiceConfig{Catalog: fixture.catalog, Blobs: fixture.blobs,
		Gate: newWorkerTestGate(), SpoolDirectory: t.TempDir(),
		Profiles: map[string]ProfileConfig{"pdf": {Profile: profile, RenditionProvider: provider}},
	})
	node := storeFile(t, fixture.catalog, fixture.blobs, "notes.txt", []byte("synthetic text"), "text/plain")
	selector := Selector{NodeID: node.ID, ContentVersionID: node.CurrentVersionID, Profile: "pdf"}
	plan := mustPlan(t, service, selector)
	require.Equal(t, string(media.CapabilityReasonUnsupported), plan.RenditionIneligibleReason)
	job, err := service.Start(t.Context(), StartRequest{Selector: selector, PlanFingerprint: plan.Fingerprint, Consent: true})
	require.ErrorIs(t, err, ErrSourceIneligible)
	require.Empty(t, job.ID)
	_, queued, err := fixture.catalog.ClaimNextRenditionJob(t.Context(), "synthetic-worker", time.Now(), time.Minute, nil, "")
	require.NoError(t, err)
	require.False(t, queued)
}

func TestProcessingServiceSourceFenceIsBoundedCanonicalAuthority(t *testing.T) {
	t.Parallel()
	ids := []string{"00000000-0000-4000-8000-000000000002", "00000000-0000-4000-8000-000000000001"}
	normalized, err := normalizeFenceIDs(ids)
	require.NoError(t, err)
	require.Equal(t, []string{"00000000-0000-4000-8000-000000000001", "00000000-0000-4000-8000-000000000002"}, normalized)
	require.Equal(t, []string{"00000000-0000-4000-8000-000000000002", "00000000-0000-4000-8000-000000000001"}, ids)

	_, err = normalizeFenceIDs(nil)
	require.ErrorContains(t, err, "between 1")
	_, err = normalizeFenceIDs([]string{ids[0], ids[0]})
	require.ErrorContains(t, err, "duplicate")
	_, err = normalizeFenceIDs(make([]string, MaxSourceFenceIDs+1))
	require.ErrorContains(t, err, strconv.Itoa(MaxSourceFenceIDs))
}

func TestDerivativePurgeRequiresCanonicalContentVersionIDs(t *testing.T) {
	t.Parallel()
	const canonical = "abcdefab-1234-4abc-8def-123456789abc"
	for _, id := range []string{
		canonical,
		"ABCDEFAB-1234-4ABC-8DEF-123456789ABC",
		"abcdefab12344abc8def123456789abc",
		"urn:uuid:" + canonical,
		"abcdefab-1234-1abc-8def-123456789abc",
		"abcdefab-1234-4abc-cdef-123456789abc",
	} {
		t.Run(id, func(t *testing.T) {
			got, err := normalizeDerivativePurgeRequest(DerivativePurgeRequest{ContentVersionIDs: []string{id}})
			if id == canonical {
				require.NoError(t, err)
				require.Equal(t, []string{canonical}, got.ContentVersionIDs)
			} else {
				require.ErrorIs(t, err, ErrInvalidPurgeRequest)
			}
		})
	}
}

func TestProcessingServicePlanFingerprintSealsDisclosure(t *testing.T) {
	t.Parallel()
	plan := Plan{VaultUID: "00000000-0000-4000-8000-000000000001",
		Selector:           Selector{NodeID: 1, ContentVersionID: "00000000-0000-4000-8000-000000000002", Profile: "private"},
		ProfileFingerprint: frontmatterHashForService("profile"),
		Flow: []FlowHop{{Capability: "rendition", ProviderID: "local", TrustBoundary: "local_process",
			InputClasses: []string{"original_file"}}}, RetainedClasses: []string{"sanitized_markdown"},
		ConsentRequired: true}
	first, err := planFingerprint(plan)
	require.NoError(t, err)
	second, err := planFingerprint(plan)
	require.NoError(t, err)
	require.Equal(t, first, second)
	plan.ConsentRequired = false
	plan.ConsentState = "active"
	granted, err := planFingerprint(plan)
	require.NoError(t, err)
	require.Equal(t, first, granted)
	plan.Flow[0].TrustBoundary = "hosted_provider"
	changed, err := planFingerprint(plan)
	require.NoError(t, err)
	require.NotEqual(t, first, changed)
}

func TestAggregateStatusNeverReportsUnfinishedEmbeddingsAsCompleted(t *testing.T) {
	t.Parallel()
	embeddings := []processingstore.EmbeddingJobStatus{{ID: "a", State: "completed", ReusedRows: 2}, {ID: "b", State: "abandoned", ProviderCalls: 3}}
	status := aggregateStatus("a", nil, embeddings)
	require.Equal(t, "abandoned", status.State)
	require.Equal(t, 1, status.CompletedBindings)
	require.Equal(t, 2, status.ReusedRows)
	require.Equal(t, 3, status.ProviderCalls)

	embeddings[1].State = "completed"
	require.Equal(t, "completed", aggregateStatus("a", nil, embeddings).State)

	embeddings[1].State = "unexpected"
	require.Equal(t, "unexpected", aggregateStatus("a", nil, embeddings).State)
}

func TestInspectionPolicyCanonicalizesDeclaredMediaTypeForDurableReplay(t *testing.T) {
	t.Parallel()
	profile := configuredProfile{
		portable: document.ProcessingProfileV1{Rendition: &document.RenditionBindingV1{
			MaxDocumentBytes: 1024, DisclosureFingerprint: strings.Repeat("1", 64),
		}},
		record: processingstore.ProcessingProfileRecord{Fingerprint: strings.Repeat("2", 64)},
		provider: inertRenditionProvider{descriptor: document.RenditionDescriptor{
			Fingerprint: strings.Repeat("3", 64),
		}},
	}
	policy := inspectionPolicy("document.txt", corestore.ContentVersion{
		ID: "00000000-0000-4000-8000-000000000001", BlobHash: strings.Repeat("4", 64),
		Size: 12, MimeType: "text/plain; charset=utf-8",
	}, profile)
	require.Equal(t, "text/plain", policy.DeclaredMediaType)
}

type inertRenditionProvider struct{ descriptor document.RenditionDescriptor }

func (provider inertRenditionProvider) Descriptor() document.RenditionDescriptor {
	return provider.descriptor
}
func (inertRenditionProvider) Render(context.Context, document.AuthorizedUpload,
	document.RenditionAuthorization,
) (document.RenditionResult, error) {
	return document.RenditionResult{}, nil
}

func BenchmarkProcessingServiceSourceFence4096(b *testing.B) {
	ids := make([]string, MaxSourceFenceIDs)
	for index := range ids {
		ids[index] = fmt.Sprintf("00000000-0000-4000-8000-%012d", index)
	}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := normalizeFenceIDs(ids); err != nil {
			b.Fatal(err)
		}
	}
}

func frontmatterHashForService(value string) string {
	return fmt.Sprintf("%064s", value)
}

func embeddingServiceFixture(t *testing.T, fixture publicationFixture, fake *embeddingWorkerFixture, request processingstore.EmbeddingJobRequest, classify func(error) (EmbeddingProviderFailure, time.Duration)) (configuredProfile, *Service) {
	t.Helper()
	provider := &embeddingWorkerProvider{runtime: fake.runtime, binding: request.BindingID, descriptor: request.Descriptor}
	runtime, err := NewProviderEmbeddingRuntime(provider, fixture.blobs, t.TempDir(), classify)
	require.NoError(t, err)
	var portable document.ProcessingProfileV1
	require.NoError(t, json.Unmarshal(request.Profile.CanonicalProfile, &portable))
	_, fingerprints := mustCanonicalProfile(t, portable)
	profile := configuredProfile{vectorSpaces: fingerprints.VectorSpace, portable: portable, record: request.Profile,
		embedders:         map[string]document.EmbeddingProvider{request.BindingID: provider},
		embeddingRuntimes: map[string]*ProviderEmbeddingRuntime{request.BindingID: runtime}}
	service := &Service{catalog: fixture.catalog, blobs: fixture.blobs, gate: fake.gate,
		clock: func() time.Time { return time.Now().UTC().Add(time.Second) }, embeddings: NewEmbeddingRuntimeRegistry()}
	return profile, service
}

func TestProcessingServiceHoldBlocksRerun(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		fixture, fake, _, original := newRealEmbeddingWorker(t, document.EmbeddingInputOriginalFile)
		var profile document.ProcessingProfileV1
		require.NoError(t, json.Unmarshal(original.Profile.CanonicalProfile, &profile))
		profile.Rendition = nil
		profile.Embeddings[0].Activation = document.EmbeddingRequired
		profile.RetentionDisclosure.RetainSanitizedMarkdown = false
		profile.RetentionDisclosure.RetainProviderMarkdown = false
		provider := &embeddingWorkerProvider{runtime: fake.runtime, binding: original.BindingID, descriptor: original.Descriptor}
		config := ServiceConfig{Catalog: fixture.catalog, Blobs: fixture.blobs, Gate: newWorkerTestGate(), SpoolDirectory: t.TempDir(),
			Principal: original.Authorization.Principal, Scope: original.Authorization.Scope,
			Profiles: map[string]ProfileConfig{"direct": {Profile: profile, EmbeddingProviders: map[string]document.EmbeddingProvider{original.BindingID: provider}, EmbeddingClassifiers: map[string]func(error) (EmbeddingProviderFailure, time.Duration){original.BindingID: func(error) (EmbeddingProviderFailure, time.Duration) { return EmbeddingProviderAuthorization, 0 }}}}}
		service := mustService(t, config)
		version := mustVersion(t, fixture.catalog, original.ContentVersionID)
		selector := Selector{NodeID: version.NodeID, ContentVersionID: version.ID, Profile: "direct"}
		plan := mustPlan(t, service, selector)
		completedJob := mustStart(t, service, StartRequest{Selector: selector, PlanFingerprint: plan.Fingerprint, Consent: true})
		status := mustEmbeddingJob(t, fixture.catalog, completedJob.EmbeddingJobIDs[0])
		require.Equal(t, "completed", status.State)
		fake.runtime.failures[original.BindingID] = []error{nil, errors.New("synthetic credential denied")}
		completedSelector, completedPlan := selector, plan
		receipt := mustWriteBlob(t, fixture.blobs, bytes.NewReader(mediatest.PNG(3, 3, color.Black)))
		node := mustFile(t, fixture.catalog, fixture.catalog.RootID(), "refused.png", receipt.Hash, receipt.Size, "image/png", processingBlobPhysical(t, receipt))
		selector = Selector{NodeID: node.ID, ContentVersionID: node.CurrentVersionID, Profile: "direct"}
		plan = mustPlan(t, service, selector)
		_, err := service.Start(t.Context(), StartRequest{Selector: selector, PlanFingerprint: plan.Fingerprint, Consent: true})
		require.ErrorIs(t, err, ErrEmbeddingAuthorizationHeld)
		require.Equal(t, 2, fake.runtime.calls())
		config.EmbeddingHoldsFrom = service
		candidate := mustService(t, config)
		receipt = mustWriteBlob(t, fixture.blobs, bytes.NewReader(mediatest.PNG(3, 3, color.Black)))
		node = mustFile(t, fixture.catalog, fixture.catalog.RootID(), "candidate.png", receipt.Hash, receipt.Size, "image/png", processingBlobPhysical(t, receipt))
		selector = Selector{NodeID: node.ID, ContentVersionID: node.CurrentVersionID, Profile: "direct"}
		plan = mustPlan(t, candidate, selector)
		announced := false
		_, err = candidate.StartWithProgress(t.Context(), StartRequest{Selector: selector, PlanFingerprint: plan.Fingerprint, Consent: true}, func(Job) { announced = true })
		require.ErrorIs(t, err, ErrEmbeddingAuthorizationHeld)
		require.False(t, announced, "held required work must fail before announcing a stream")
		require.Equal(t, 2, fake.runtime.calls())
		announced = false
		_, err = candidate.StartWithProgress(t.Context(), StartRequest{Selector: completedSelector, PlanFingerprint: completedPlan.Fingerprint, Consent: true}, func(Job) { announced = true })
		require.NoError(t, err)
		require.True(t, announced, "completed work must still be announced while the key is held")
		require.Equal(t, 2, fake.runtime.calls(), "completed work should not call the provider again")
	})
}

func TestProcessingServiceWaitsForEmbeddingRetryAndHonorsCancellation(t *testing.T) {
	t.Parallel()
	// Retry delays and the service poll run on the bubble's clock.
	synctest.Test(t, func(t *testing.T) {
		fixture, fake, _, request := newRealEmbeddingWorker(t, document.EmbeddingInputOriginalFile)
		fake.runtime.failures[request.BindingID] = []error{embeddingTransientError{}, embeddingTransientError{}, embeddingTransientError{}}
		exhausted := make(chan struct{})
		fake.runtime.inspectInputs = func([]document.EmbeddingInput) {
			if fake.runtime.callCount(request.BindingID) == 3 {
				close(exhausted)
			}
		}
		profile, service := embeddingServiceFixture(t, fixture, fake, request, fake.runtime.Classify)
		var clockOffset atomic.Int64
		clockOffset.Store(int64(time.Second))
		service.clock = func() time.Time { return time.Now().UTC().Add(time.Duration(clockOffset.Load())) }
		version := mustVersion(t, fixture.catalog, request.ContentVersionID)
		ctx, cancel := context.WithCancel(t.Context())
		var jobs []string
		var runErr error
		finished := make(chan struct{})
		go func() {
			jobs, runErr = service.runEmbeddings(ctx, version, profile, request.Authorization.Principal, request.Authorization.Scope, "", nil, processingRunOptions{})
			close(finished)
		}()
		t.Cleanup(func() { cancel(); <-finished })
		<-exhausted
		// The service now polls the job through its retry backoff.
		synctest.Wait()
		statuses := mustEmbeddingJobs(t, fixture.catalog, version.ID, profile.record.Fingerprint)
		var pendingID string
		for _, status := range statuses {
			if status.State == "retry_wait" {
				pendingID = status.ID
			}
		}
		require.NotEmpty(t, pendingID, "the exhausted job waits out its retry backoff")
		cancel()
		<-finished
		require.ErrorIs(t, runErr, context.Canceled)
		require.Equal(t, []string{pendingID}, jobs)
		require.Equal(t, 3, fake.runtime.callCount(request.BindingID), "waiting must not call the provider before backoff expires")
		clockOffset.Store(int64(2 * time.Minute))
		retried, err := service.runEmbeddings(t.Context(), version, profile, request.Authorization.Principal, request.Authorization.Scope, "", nil, processingRunOptions{})
		require.NoError(t, err)
		require.Equal(t, jobs, retried)
		status := mustEmbeddingJob(t, fixture.catalog, jobs[0])
		require.Equal(t, "completed", status.State)
	})
}

func TestProcessingServiceReturnsAfterEmbeddingRetryBudget(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		fixture, fake, _, request := newRealEmbeddingWorker(t, document.EmbeddingInputOriginalFile)
		fake.runtime.failures[request.BindingID] = []error{
			embeddingTransientError{}, embeddingTransientError{}, embeddingTransientError{},
			embeddingTransientError{}, embeddingTransientError{}, embeddingTransientError{},
			embeddingTransientError{}, embeddingTransientError{}, embeddingTransientError{},
		}
		profile, service := embeddingServiceFixture(t, fixture, fake, request, fake.runtime.Classify)
		version := mustVersion(t, fixture.catalog, request.ContentVersionID)
		jobIDs, err := service.runEmbeddings(t.Context(), version, profile, request.Authorization.Principal, request.Authorization.Scope, "", nil, processingRunOptions{})
		require.NoError(t, err)
		require.Len(t, jobIDs, 1)
		status := mustEmbeddingJob(t, fixture.catalog, jobIDs[0])
		require.Equal(t, "retry_wait", status.State)
		require.Equal(t, processingstore.EmbeddingJobMaxClaims, status.ClaimCount)
		require.Equal(t, processingstore.EmbeddingFailureProviderUnavailable, status.FailureCode)
	})
}

func TestProcessingServiceCompletesEmbeddingAfterWorkerStops(t *testing.T) {
	t.Parallel()
	checkProcessingServiceCompletesEmbeddingAfterWorkerStops(t, newPublicationFixture)
}

func checkProcessingServiceCompletesEmbeddingAfterWorkerStops(t *testing.T, makeFixture publicationFixtureFactory) {
	t.Helper()
	fixture, fake, worker, original := embeddingWorkerWithFixture(t, makeFixture, document.EmbeddingInputOriginalFile)
	workerContext, stopWorker := context.WithCancel(t.Context())
	stopWorker()
	require.ErrorIs(t, worker.Run(workerContext), context.Canceled)
	var profile document.ProcessingProfileV1
	require.NoError(t, json.Unmarshal(original.Profile.CanonicalProfile, &profile))
	profile.Rendition = nil
	profile.RetentionDisclosure.RetainSanitizedMarkdown = false
	profile.RetentionDisclosure.RetainProviderMarkdown = false
	provider := &embeddingWorkerProvider{runtime: fake.runtime, binding: original.BindingID, descriptor: original.Descriptor}
	service := mustService(t, ServiceConfig{Catalog: fixture.catalog, Blobs: fixture.blobs,
		Gate: newWorkerTestGate(), SpoolDirectory: t.TempDir(), Lifecycle: t.Context(),
		Principal: original.Authorization.Principal, Scope: original.Authorization.Scope,
		Profiles: map[string]ProfileConfig{"direct": {Profile: profile,
			EmbeddingProviders: map[string]document.EmbeddingProvider{original.BindingID: provider}}}})
	version := mustVersion(t, fixture.catalog, original.ContentVersionID)
	selector := Selector{NodeID: version.NodeID, ContentVersionID: version.ID, Profile: "direct"}
	plan := mustPlan(t, service, selector)
	job, err := service.Start(t.Context(), StartRequest{Selector: selector, PlanFingerprint: plan.Fingerprint, Consent: true})
	require.NoError(t, err, "foreground processing must progress without a background worker")
	status := mustStatus(t, service, job.ID)
	require.Equal(t, "completed", status.State)
	require.Equal(t, 1, status.CompletedBindings)
	space := service.profiles["direct"].vectorSpaces[original.BindingID]
	generation, err := fixture.catalog.ActiveVectorIndexGeneration(t.Context(), space)
	require.NoError(t, err)
	require.Positive(t, generation.RowCount, "interactive processing publishes before returning")
}

func TestProcessingServiceAnnouncesFirstEmbeddingBeforeLaterEnqueues(t *testing.T) {
	t.Parallel()
	for _, stop := range []string{"request-canceled", "later-consent-missing"} {
		t.Run(stop, func(t *testing.T) {
			fixture, fake, worker, original := newRealEmbeddingWorker(t, document.EmbeddingInputOriginalFile)
			var profile document.ProcessingProfileV1
			require.NoError(t, json.Unmarshal(original.Profile.CanonicalProfile, &profile))
			profile.Rendition = nil
			profile.RetentionDisclosure.RetainSanitizedMarkdown = false
			profile.RetentionDisclosure.RetainProviderMarkdown = false
			binding := profile.Embeddings[0]
			profile.Embeddings = nil
			provider := &embeddingWorkerProvider{runtime: fake.runtime, binding: original.BindingID, descriptor: original.Descriptor}
			providers := map[string]document.EmbeddingProvider{}
			for _, name := range []string{"first", "second", "third"} {
				binding.Name = name
				if name == "third" {
					binding.DisclosureFingerprint = workerHash("third-binding-disclosure")
				}
				profile.Embeddings = append(profile.Embeddings, binding)
				providers[name] = provider
			}
			service := mustService(t, ServiceConfig{Catalog: fixture.catalog, Blobs: fixture.blobs,
				Gate: newWorkerTestGate(), SpoolDirectory: t.TempDir(), Lifecycle: t.Context(),
				Principal: original.Authorization.Principal, Scope: original.Authorization.Scope,
				Profiles: map[string]ProfileConfig{"direct": {Profile: profile, EmbeddingProviders: providers}}})
			version := mustVersion(t, fixture.catalog, original.ContentVersionID)
			selector := Selector{NodeID: version.NodeID, ContentVersionID: version.ID, Profile: "direct"}
			plan := mustPlan(t, service, selector)
			var grants []processingstore.ProcessingConsentGrantRequest
			for _, binding := range profile.Embeddings {
				if stop == "later-consent-missing" && binding.Name == "third" {
					continue
				}
				grants = append(grants, processingstore.ProcessingConsentGrantRequest{
					Principal: original.Authorization.Principal, Scope: original.Authorization.Scope,
					ProfileFingerprint: plan.ProfileFingerprint, DisclosureFingerprint: binding.DisclosureFingerprint,
					InputClasses: []string{string(binding.InputKind)}, RetainedArtifactClasses: []string{"embedding_vector_set"},
				})
			}
			_, err := fixture.catalog.GrantConsentSet(t.Context(), grants)
			require.NoError(t, err)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var announced []Job
			job, err := service.StartWithProgress(ctx, StartRequest{Selector: selector, PlanFingerprint: plan.Fingerprint}, func(job Job) {
				announced = append(announced, job)
				jobs := mustEmbeddingJobs(t, fixture.catalog, version.ID, plan.ProfileFingerprint)
				require.Len(t, jobs, 1, "the first durable binding must be announced before later enqueues")
				if stop == "request-canceled" {
					cancel()
				}
			})
			jobs, readErr := fixture.catalog.EmbeddingJobsForVersionProfile(t.Context(), version.ID, plan.ProfileFingerprint)
			require.NoError(t, readErr)
			if stop == "later-consent-missing" {
				require.ErrorIs(t, err, ErrConsentRequired)
				require.ErrorIs(t, err, processingstore.ErrProcessingConsentRequired)
				require.Len(t, jobs, 2)
				processed, workerErr := worker.RunJob(t.Context(), jobs[0].ID)
				require.NoError(t, workerErr)
				require.True(t, processed, "independent workers can process the already committed binding")
				status, statusErr := fixture.catalog.EmbeddingJobByID(t.Context(), jobs[0].ID)
				require.NoError(t, statusErr)
				require.Equal(t, "completed", status.State)
			} else {
				require.NoError(t, err)
				require.Len(t, jobs, 3)
				for _, job := range jobs {
					require.Equal(t, "completed", job.State)
				}
			}
			require.Len(t, announced, 1)
			require.Equal(t, announced[0].ID, job.ID)
			require.Equal(t, []string{job.ID}, announced[0].EmbeddingJobIDs)
			for _, durable := range jobs {
				require.Contains(t, job.EmbeddingJobIDs, durable.ID, "partial results must retain every durable binding identity")
			}
		})
	}
}

func TestProcessingServiceCoverageBeforeProfileRegistration(t *testing.T) {
	t.Parallel()
	fixture := newPublicationFixture(t)
	record := embeddingWorkerProfile(t, embeddingWorkerDescriptor(t))
	var profile document.ProcessingProfileV1
	require.NoError(t, json.Unmarshal(record.CanonicalProfile, &profile))
	service := &Service{catalog: fixture.catalog, profiles: map[string]configuredProfile{
		"private": {portable: profile, record: record},
	}}
	version := mustVersion(t, fixture.catalog, fixture.versionID)
	trashed := mustFile(t, fixture.catalog, fixture.catalog.RootID(), "trashed.pdf",
		version.BlobHash, version.Size, version.MimeType)
	mustTrash(t, fixture.catalog, trashed.ID, -1)
	fence := SourceFence{VaultUID: fixture.catalog.VaultID(), ContentVersionIDs: []string{
		version.ID, trashed.CurrentVersionID, "00000000-0000-4000-8000-000000000001",
	}}
	coverage, err := service.Coverage(t.Context(), "private", fence)
	require.NoError(t, err)
	require.Equal(t, "partial", coverage.State)
	require.Len(t, coverage.Embeddings, 2)
	for _, binding := range coverage.Embeddings {
		require.Equal(t, "unavailable", binding.State)
		require.Equal(t, 3, binding.Total)
		require.Equal(t, 2, binding.Stale)
		require.Equal(t, 1, binding.Unavailable)
		require.Zero(t, binding.Complete)
	}
	mustTrash(t, fixture.catalog, version.NodeID, -1)
	coverage, err = service.Coverage(t.Context(), "private", fence)
	require.NoError(t, err)
	for _, binding := range coverage.Embeddings {
		require.Equal(t, "stale", binding.State)
		require.Equal(t, 3, binding.Stale)
		require.Zero(t, binding.Unavailable)
	}
}

func TestProcessingServiceCoverageMissingClassesTakePrecedenceOverRebuilding(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name               string
		renditionRequired  bool
		rebuildingRequired bool
		missingRequired    bool
		want               string
	}{
		{"missing rendition with optional rebuilding", true, false, false, "partial"},
		{"missing rendition with required rebuilding", true, true, false, "partial"},
		{"missing required embedding", false, true, true, "partial"},
		{"missing optional embedding", false, true, false, "rebuilding"},
		{"missing optional embedding without required bindings", false, false, false, "partial"},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture, _, _, request := newRealEmbeddingWorker(t, document.EmbeddingInputOriginalFile, "missing")
			var portable document.ProcessingProfileV1
			require.NoError(t, json.Unmarshal(request.Profile.CanonicalProfile, &portable))
			if test.renditionRequired {
				portable.Embeddings = portable.Embeddings[:1]
			}
			if !test.renditionRequired {
				portable.Rendition = nil
				portable.RetentionDisclosure.RetainSanitizedMarkdown = false
				portable.RetentionDisclosure.RetainProviderMarkdown = false
			}
			for i := range portable.Embeddings {
				if (portable.Embeddings[i].Name == request.BindingID && test.rebuildingRequired) ||
					(portable.Embeddings[i].Name == "missing" && test.missingRequired) {
					portable.Embeddings[i].Activation = document.EmbeddingRequired
				}
			}
			canonical, fingerprints := mustCanonicalProfile(t, portable)
			request.Profile = processingstore.ProcessingProfileRecord{
				Fingerprint: fingerprints.Profile, CanonicalProfile: canonical,
				RenditionRequestFingerprint:    fingerprints.RenditionRequest,
				EvidenceLexicalFingerprint:     fingerprints.EvidenceLexical,
				RetentionDisclosureFingerprint: fingerprints.RetentionDisclosure,
				AttachmentPolicyFingerprint:    portable.RetentionDisclosure.AttachmentPolicyFingerprint,
				ConsentFingerprint:             portable.RetentionDisclosure.ConsentFingerprint,
				TrustBoundary:                  portable.RetentionDisclosure.TrustBoundary,
			}
			if portable.Rendition != nil {
				request.Profile.RenditionDisclosureFingerprint = portable.Rendition.DisclosureFingerprint
			}
			request.InputGeneration.ID = workerHash(test.name)
			request.InputGeneration.ProcessingProfileFingerprint = fingerprints.Profile
			request.Authorization.ProfileFingerprint = fingerprints.Profile
			// Enqueue registers the new profile before its consent check.
			_, err := fixture.catalog.EnqueueEmbeddingJob(t.Context(), request)
			require.ErrorIs(t, err, processingstore.ErrProcessingConsentRequired)
			mustConsent(t, fixture.catalog, processingstore.ProcessingConsentGrantRequest{
				Principal: request.Authorization.Principal, Scope: request.Authorization.Scope,
				ProfileFingerprint: fingerprints.Profile, DisclosureFingerprint: request.Authorization.DisclosureFingerprint,
				InputClasses: request.Authorization.InputClasses, RetainedArtifactClasses: request.Authorization.RetainedArtifactClasses,
			})
			mustEnqueueEmbedding(t, fixture.catalog, request)
			service := &Service{catalog: fixture.catalog, profiles: map[string]configuredProfile{
				"private": {portable: portable, record: request.Profile},
			}}
			coverage, err := service.Coverage(t.Context(), "private", SourceFence{
				VaultUID: fixture.catalog.VaultID(), ContentVersionIDs: []string{request.ContentVersionID},
			})
			require.NoError(t, err)
			assert.Equal(t, test.want, coverage.State)
			for _, binding := range coverage.Embeddings {
				if binding.Name == request.BindingID {
					assert.Equal(t, "rebuilding", binding.State)
					assert.Equal(t, 1, binding.Rebuilding)
				} else {
					assert.Equal(t, "unavailable", binding.State)
				}
			}
		})
	}
}

func TestAggregateStatusUsesBindingActivation(t *testing.T) {
	t.Parallel()
	for _, activation := range []document.EmbeddingActivation{document.EmbeddingRequired, document.EmbeddingOptional} {
		for _, state := range []string{"failed", "abandoned"} {
			t.Run(string(activation)+"/"+state, func(t *testing.T) {
				embeddings := []processingstore.EmbeddingJobStatus{{ID: "a", State: "completed", Activation: document.EmbeddingRequired}, {ID: "b", State: state, Activation: activation}}
				status := aggregateStatus("a", nil, embeddings)
				want := state
				if activation == document.EmbeddingOptional {
					want = "partial"
				}
				require.Equal(t, want, status.State)
				require.Equal(t, 1, status.CompletedBindings)
				embeddings = append(embeddings, processingstore.EmbeddingJobStatus{ID: "c", State: "failed", Activation: document.EmbeddingRequired})
				require.Equal(t, "failed", aggregateStatus("a", nil, embeddings).State, "required failure must take precedence")
			})
		}
	}
}

func TestProcessingServiceRejectsRevokedRenditionWaiter(t *testing.T) {
	t.Parallel()
	fixture := newPublicationFixture(t)
	provider := newWorkerProvider(t)
	profile := workerProcessingProfile(t, provider.Descriptor())
	request := workerJobRequest(fixture.versionID, profile, provider.Descriptor())
	grantWorkerConsent(t, fixture.catalog, request)
	job, published := mustEnqueueRendition(t, fixture.catalog, request)
	request.Authorization.Principal = "operator:revoked"
	grantWorkerConsent(t, fixture.catalog, request)
	_, rejected := mustEnqueueRendition(t, fixture.catalog, request)
	_, err := fixture.catalog.RevokeConsent(t.Context(), processingstore.ProcessingConsentRevocationRequest{
		Principal: request.Authorization.Principal, Scope: request.Authorization.Scope,
	})
	require.NoError(t, err)
	worker := mustRenditionWorker(t, RenditionWorkerConfig{
		Catalog: fixture.catalog, Blobs: fixture.blobs, Runtime: workerRuntime{provider: provider},
		Gate: newTestOperationGate(), Owner: "rendition-waiter-test",
		LeaseDuration: time.Minute, IdleDelay: time.Millisecond,
	})
	processed, err := worker.RunJob(t.Context(), job.ID)
	require.NoError(t, err)
	require.True(t, processed)
	current := mustRenditionJob(t, fixture.catalog, job.ID)
	require.Equal(t, processingstore.RenditionJobCompleted, current.State)
	service := &Service{catalog: fixture.catalog}
	result, err := service.renditionResult(t.Context(), published.ID)
	require.NoError(t, err)
	require.Equal(t, renditionRun{jobID: job.ID, waiterID: published.ID,
		attachmentID: published.AttachmentID, authorizationGrantID: published.AuthorizationGrantID}, result)
	_, err = service.renditionResult(t.Context(), rejected.ID)
	require.ErrorIs(t, err, ErrConsentRequired)
}

func TestEmbeddingOnlyConsentPreconditions(t *testing.T) {
	t.Parallel()
	for _, phase := range []string{"off", "missing", "revoked", "expired-before", "expired-during", "allowed", "provider-authorization", "optional-provider-authorization"} {
		t.Run(phase, func(t *testing.T) {
			t.Parallel()
			// Consent expiry is measured on the bubble's clock.
			synctest.Test(t, func(t *testing.T) {
				fixture, fake, _, original := newRealEmbeddingWorker(t, document.EmbeddingInputOriginalFile)
				var profile document.ProcessingProfileV1
				require.NoError(t, json.Unmarshal(original.Profile.CanonicalProfile, &profile))
				profile.Rendition = nil
				if phase == "provider-authorization" {
					profile.Embeddings[0].Activation = document.EmbeddingRequired
				}
				profile.RetentionDisclosure.RetainSanitizedMarkdown = false
				profile.RetentionDisclosure.RetainProviderMarkdown = false
				provider := &embeddingWorkerProvider{runtime: fake.runtime, binding: original.BindingID, descriptor: original.Descriptor}
				config := ServiceConfig{Catalog: fixture.catalog, Blobs: fixture.blobs, Gate: newWorkerTestGate(), SpoolDirectory: t.TempDir(),
					Principal: original.Authorization.Principal, Scope: original.Authorization.Scope,
					Profiles: map[string]ProfileConfig{"direct": {Profile: profile, EmbeddingProviders: map[string]document.EmbeddingProvider{original.BindingID: provider}}}}
				if phase == "provider-authorization" || phase == "optional-provider-authorization" {
					fake.runtime.failures[original.BindingID] = []error{errors.New("synthetic credential denied")}
					configured := config.Profiles["direct"]
					configured.EmbeddingClassifiers = map[string]func(error) (EmbeddingProviderFailure, time.Duration){original.BindingID: func(error) (EmbeddingProviderFailure, time.Duration) { return EmbeddingProviderAuthorization, 0 }}
					config.Profiles["direct"] = configured
				}
				config.MeaningOff = phase == "off"
				service := mustService(t, config)
				version := mustVersion(t, fixture.catalog, original.ContentVersionID)
				selector := Selector{NodeID: version.NodeID, ContentVersionID: version.ID, Profile: "direct"}
				plan := mustPlan(t, service, selector)
				if phase == "off" {
					mustServiceConsent(t, service, ConsentGrantRequest{Selector: selector, PlanFingerprint: plan.Fingerprint})
					node := storeFile(t, fixture.catalog, fixture.blobs, "new.png", mediatest.PNG(2, 2, color.White), "image/png")
					lane := &LocalTextSetup{Service: service, Selected: selector.Profile}
					pending, err := lane.Pending(t.Context())
					require.NoError(t, err)
					require.False(t, pending)
					_, err = service.Start(t.Context(), StartRequest{Selector: selector, PlanFingerprint: plan.Fingerprint, Consent: true})
					require.ErrorIs(t, err, ErrSemanticUnavailable)
					service.Stop()
					config.MeaningOff = false
					lane = &LocalTextSetup{Service: mustService(t, config), Selected: selector.Profile}
					require.Contains(t, mustTargets(t, lane, 10), processingstore.DocumentSummary{NodeID: node.ID, ContentVersionID: node.CurrentVersionID, Name: node.Name})
					return
				}
				if phase != "missing" {
					var expiry *time.Time
					if phase == "expired-before" || phase == "expired-during" {
						expiry = new(time.Now().Add(2 * time.Second))
					}
					mustServiceConsent(t, service, ConsentGrantRequest{Selector: selector, PlanFingerprint: plan.Fingerprint, ExpiresAt: expiry})
					if phase == "revoked" {
						mustServiceRevoke(t, service)
					}
					if phase == "expired-before" {
						time.Sleep(time.Until(*expiry) + time.Second)
					}
					if phase == "expired-during" {
						fake.runtime.inspectInputs = func([]document.EmbeddingInput) { time.Sleep(time.Until(*expiry) + time.Second) }
					}
				}
				job, err := service.Start(t.Context(), StartRequest{Selector: selector, PlanFingerprint: plan.Fingerprint, Consent: false})
				jobs, readErr := fixture.catalog.EmbeddingJobsForVersionProfile(t.Context(), version.ID, plan.ProfileFingerprint)
				if phase == "missing" || phase == "revoked" || phase == "expired-before" {
					require.ErrorIs(t, readErr, corestore.ErrNotFound)
				} else {
					require.NoError(t, readErr)
				}
				switch phase {
				case "missing":
					require.ErrorIs(t, err, ErrConsentRequired)
					require.ErrorIs(t, err, processingstore.ErrProcessingConsentRequired)
				case "revoked":
					require.ErrorIs(t, err, processingstore.ErrProcessingConsentRevoked)
				case "expired-before", "expired-during":
					require.ErrorIs(t, err, processingstore.ErrProcessingConsentExpired)
				default:
					if phase == "provider-authorization" {
						require.ErrorIs(t, err, ErrEmbeddingAuthorizationHeld)
					} else {
						require.NoError(t, err)
					}
					status, statusErr := service.Status(t.Context(), job.ID)
					require.NoError(t, statusErr)
					if phase == "allowed" {
						require.Equal(t, "completed", status.State)
					} else {
						require.Equal(t, "authorization", status.FailureCode)
						if phase == "optional-provider-authorization" {
							require.Equal(t, "partial", status.State)
						}
					}
				}
				if phase == "missing" || phase == "revoked" || phase == "expired-before" {
					require.Empty(t, jobs)
					require.Zero(t, fake.runtime.calls())
				}
			})
		})
	}
}

func TestDocumentSourceFenceFingerprintIsStableAndBindsExactAuthority(t *testing.T) {
	t.Parallel()
	fence := SourceFence{VaultUID: "11111111-1111-4111-8111-111111111111", ContentVersionIDs: []string{
		"33333333-3333-4333-8333-333333333333",
		"22222222-2222-4222-8222-222222222222",
	}}
	canonical, err := sourceFenceCanonicalBytes(fence)
	require.NoError(t, err)
	wantCanonical := []byte("docbank-document-source-fence/v1" +
		"\x00\x00\x00\x24" + "11111111-1111-4111-8111-111111111111" +
		"\x00\x00\x00\x02" +
		"\x00\x00\x00\x24" + "22222222-2222-4222-8222-222222222222" +
		"\x00\x00\x00\x24" + "33333333-3333-4333-8333-333333333333")
	assert.Equal(t, hex.EncodeToString(wantCanonical), hex.EncodeToString(canonical))

	fingerprint, err := SourceFenceFingerprint(fence)
	require.NoError(t, err)
	assert.Equal(t, "sha256:3c2a6756783fd03230bb89fe15de79ba10b3a6c1511d56be4042994e66d707cc", fingerprint)
	assert.NotContains(t, fingerprint, fence.VaultUID)

	reordered := SourceFence{VaultUID: fence.VaultUID, ContentVersionIDs: []string{
		"22222222-2222-4222-8222-222222222222",
		"33333333-3333-4333-8333-333333333333",
	}}
	reorderedFingerprint, err := SourceFenceFingerprint(reordered)
	require.NoError(t, err)
	assert.Equal(t, fingerprint, reorderedFingerprint)

	changed := reordered
	changed.VaultUID = "44444444-4444-4444-8444-444444444444"
	changedFingerprint, err := SourceFenceFingerprint(changed)
	require.NoError(t, err)
	assert.NotEqual(t, fingerprint, changedFingerprint)
}

func TestDocumentSourceFenceFingerprintRejectsUint32LengthOverflow(t *testing.T) {
	t.Parallel()
	var encoded []byte
	require.ErrorContains(t, appendSourceFenceUint32(&encoded, uint64(math.MaxUint32)+1), "uint32")
}

func TestProcessingServicePlanFingerprintSealsCompleteRuntimeDisclosure(t *testing.T) {
	t.Parallel()
	plan := Plan{VaultUID: "00000000-0000-4000-8000-000000000001",
		Selector:           Selector{NodeID: 1, ContentVersionID: "00000000-0000-4000-8000-000000000002", Profile: "private"},
		ProfileFingerprint: frontmatterHashForService("profile"),
		Flow: []FlowHop{{Capability: "rendition", ProviderID: "local", TrustBoundary: "local_process",
			InputClasses: []string{"original_file"}}}, RetainedClasses: []string{"sanitized_markdown"},
		ConsentRequired: true}
	encoded, err := json.Marshal(plan)
	require.NoError(t, err)
	var wire map[string]any
	require.NoError(t, json.Unmarshal(encoded, &wire))
	flow, ok := wire["Flow"].([]any)
	require.True(t, ok)
	require.NotEmpty(t, flow)
	hop, ok := flow[0].(map[string]any)
	require.True(t, ok)
	hop["RuntimeDisclosure"] = map[string]any{
		"ImmediateProcessor": "docbank plaintext adapter",
		"UltimateProcessor":  "docbank process",
		"Endpoint":           "in-process",
		"Deployment":         frontmatterHashForService("deployment"),
		"Model":              "plain-text",
		"ModelRevision":      "builtin-1",
		"VectorSpace":        "not-applicable",
		"MetadataClasses":    []any{"byte_length", "content_hash", "detected_media_type", "synthetic_filename"},
		"RetainedArtifactRoles": []any{
			"normalized_evidence", "sanitized_markdown",
		},
	}
	decode := func(value map[string]any) Plan {
		t.Helper()
		body, marshalErr := json.Marshal(value)
		require.NoError(t, marshalErr)
		var result Plan
		require.NoError(t, json.Unmarshal(body, &result, json.RejectUnknownMembers(true)))
		return result
	}
	baseline, err := planFingerprint(decode(wire))
	require.NoError(t, err)

	for _, testCase := range []struct {
		name  string
		field string
		value any
	}{
		{name: "endpoint", field: "Endpoint", value: "https://processor.example/v2"},
		{name: "deployment", field: "Deployment", value: frontmatterHashForService("new-deployment")},
		{name: "model revision", field: "ModelRevision", value: "builtin-2"},
		{name: "metadata class", field: "MetadataClasses", value: []any{"byte_length", "content_hash"}},
		{name: "retention", field: "RetainedArtifactRoles", value: []any{"normalized_evidence"}},
		{name: "vector space", field: "VectorSpace", value: frontmatterHashForService("vector-space")},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			body, marshalErr := json.Marshal(wire)
			require.NoError(t, marshalErr)
			var changedWire map[string]any
			require.NoError(t, json.Unmarshal(body, &changedWire))
			changedFlow, flowOK := changedWire["Flow"].([]any)
			require.True(t, flowOK)
			require.NotEmpty(t, changedFlow)
			changedHop, hopOK := changedFlow[0].(map[string]any)
			require.True(t, hopOK)
			changedDisclosure, disclosureOK := changedHop["RuntimeDisclosure"].(map[string]any)
			require.True(t, disclosureOK)
			changedDisclosure[testCase.field] = testCase.value
			changed, fingerprintErr := planFingerprint(decode(changedWire))
			require.NoError(t, fingerprintErr)
			require.NotEqual(t, baseline, changed)
		})
	}
}

func TestProcessingServiceCoverageReportsRebuildWhilePreviousGenerationServes(t *testing.T) {
	t.Parallel()
	fixture := newPublicationFixture(t)
	provider := newWorkerProvider(t)
	profile := workerProcessingProfile(t, provider.Descriptor())
	var portable document.ProcessingProfileV1
	require.NoError(t, json.Unmarshal(profile.CanonicalProfile, &portable, json.RejectUnknownMembers(true)))
	portable.Rendition.TrustBoundary = string(provider.Descriptor().TrustBoundary)
	gate := newWorkerTestGate()
	service := mustService(t, ServiceConfig{
		Catalog: fixture.catalog, Blobs: fixture.blobs, Gate: gate,
		SpoolDirectory: filepath.Join(t.TempDir(), "spool"),
		Profiles: map[string]ProfileConfig{"private": {
			Profile: portable, RenditionProvider: provider,
		}},
	})
	profile = service.profiles["private"].record
	fixture.profile = profile
	publisher := mustPublisher(t, fixture.catalog, fixture.blobs)
	mustPublishRendition(t, publisher, fixture.stage(t,
		publicationIDs{"coverage-old-build", "coverage-old-attachment"},
		"old searchable evidence", "old markdown",
	))

	request := workerJobRequest(fixture.versionID, profile, provider.Descriptor())
	grantWorkerConsent(t, fixture.catalog, request)
	job, _ := mustEnqueueRendition(t, fixture.catalog, request)

	coverage, err := service.Coverage(t.Context(), "private", SourceFence{
		VaultUID: fixture.catalog.VaultID(), ContentVersionIDs: []string{fixture.versionID},
	})
	require.NoError(t, err)
	assert.Equal(t, "rebuilding", coverage.Renditions.State)
	assert.Equal(t, 1, coverage.Renditions.Rebuilding)
	assert.Equal(t, 1, coverage.Renditions.PreviousServing)
	assert.Zero(t, coverage.Renditions.Complete)
	assert.Equal(t, "rebuilding", coverage.State)

	coverage, err = service.Coverage(t.Context(), "private", SourceFence{
		VaultUID: fixture.catalog.VaultID(), ContentVersionIDs: []string{
			fixture.versionID, "00000000-0000-4000-8000-000000000001",
		},
	})
	require.NoError(t, err)
	assert.Equal(t, "partial", coverage.State)
	assert.Equal(t, "rebuilding", coverage.Renditions.State)
	assert.Equal(t, 1, coverage.Renditions.Stale)
	assert.Equal(t, 1, coverage.Renditions.PreviousServing)

	now := time.Now().UTC()
	claim, err := fixture.catalog.ClaimRenditionJob(
		t.Context(), job.ID, "coverage-service-test", now, 5*time.Minute, nil,
	)
	require.NoError(t, err)
	require.NoError(t, fixture.catalog.MarkRenditionJobFailed(
		t.Context(), claim, processingstore.RenditionFailureTerminal, now.Add(time.Second),
	))
	coverage, err = service.Coverage(t.Context(), "private", SourceFence{
		VaultUID: fixture.catalog.VaultID(), ContentVersionIDs: []string{fixture.versionID},
	})
	require.NoError(t, err)
	assert.Equal(t, "complete", coverage.Renditions.State)
	assert.Equal(t, 1, coverage.Renditions.Complete)
	assert.Zero(t, coverage.Renditions.Rebuilding)
	assert.Zero(t, coverage.Renditions.PreviousServing)
	assert.Equal(t, "complete", coverage.State)
}

func TestProcessingMissingImageBindingCompletesOptionalAndKeepsRequiredPartial(t *testing.T) {
	t.Parallel()
	for _, activation := range []document.EmbeddingActivation{document.EmbeddingOptional, document.EmbeddingRequired} {
		t.Run(string(activation), func(t *testing.T) {
			f := newPhotoDescriptionFixture(t)
			x := newImageEmbeddingService(t, f)
			x.binding.Activation = activation
			service, original, image := newMixedImageTextProfileService(t, f, x)
			f.grant(t, service, "mixed")
			node := mustFile(t, f.catalog, f.catalog.RootID(), "without-preview.jpg", f.written.Hash, f.written.Size, "image/jpeg", processingBlobPhysical(t, f.written))
			selector := Selector{NodeID: node.ID, ContentVersionID: node.CurrentVersionID, Profile: "mixed"}
			plan := mustPlan(t, service, selector)
			job := mustStart(t, service, StartRequest{Selector: selector, PlanFingerprint: plan.Fingerprint})
			require.Len(t, job.EmbeddingJobIDs, 1)
			sibling := mustEmbeddingJob(t, f.catalog, job.EmbeddingJobIDs[0])
			require.Equal(t, original, sibling.BindingID)
			require.Equal(t, "completed", sibling.State)
			require.Zero(t, x.fake.runtime.callCount(image))
			require.Positive(t, x.fake.runtime.callCount(original))
			expectedState := "completed"
			if activation == document.EmbeddingRequired {
				expectedState = "partial"
			}
			status := mustStatus(t, service, job.ID)
			require.Equal(t, expectedState, status.State)

			restarted := mustService(t, ServiceConfig{Catalog: f.catalog, Blobs: f.blobs,
				Gate: newTestOperationGate(), SpoolDirectory: t.TempDir(), Lifecycle: t.Context(),
				Principal: "synthetic-operator", Scope: "document-processing"})
			status = mustStatus(t, restarted, job.ID)
			require.Equal(t, expectedState, status.State)

			_, err := EnsureVisualPreview(t.Context(), f.catalog, f.blobs, node.CurrentVersionID, f.recipe)
			require.NoError(t, err)
			plan = mustPlan(t, service, selector)
			recovered := mustStart(t, service, StartRequest{Selector: selector, PlanFingerprint: plan.Fingerprint})
			require.Len(t, recovered.EmbeddingJobIDs, 2)
			for _, id := range []string{job.ID, recovered.ID} {
				status = mustStatus(t, service, id)
				require.Equal(t, "completed", status.State)
				require.Equal(t, 2, status.CompletedBindings)
			}
		})
	}
}

func TestImageOnlyStartRefusesMissingPreviewBeforeSavingConsent(t *testing.T) {
	t.Parallel()
	f := newPhotoDescriptionFixture(t)
	x := newImageEmbeddingService(t, f)
	node := mustFile(t, f.catalog, f.catalog.RootID(), "without-preview.jpg", f.written.Hash, f.written.Size, "image/jpeg", processingBlobPhysical(t, f.written))
	selector := Selector{NodeID: node.ID, ContentVersionID: node.CurrentVersionID, Profile: "images"}
	plan := mustPlan(t, x.service, selector)
	require.Equal(t, "Granting consent automatically queues eligible photos throughout this vault.", plan.Estimate.Scope)
	require.Equal(t, []string{"byte_length", "content_hash", "detected_media_type"}, plan.Flow[0].RuntimeDisclosure.MetadataClasses)
	require.True(t, plan.ConsentRequired)
	job, err := x.service.Start(t.Context(), StartRequest{Selector: selector, PlanFingerprint: plan.Fingerprint, Consent: true})
	require.ErrorIs(t, err, ErrSourceIneligible)
	require.ErrorContains(t, err, "preview_missing")
	_, imageSource := errors.AsType[*ImageSourceIneligibleError](err)
	require.True(t, imageSource)
	require.NotErrorIs(t, err, ErrConsentSaved)
	require.Empty(t, job.ID)
	plan = mustPlan(t, x.service, selector)
	require.True(t, plan.ConsentRequired, "an ineligible image must be refused before saving vault-wide consent")
	require.Zero(t, x.fake.runtime.callCount(x.binding.Name))
}

func TestProcessingServiceCompletesImageEmbedding(t *testing.T) {
	t.Parallel()
	checkProcessingServiceCompletesImageEmbedding(t, newPhotoDescriptionFixture)
}

func checkProcessingServiceCompletesImageEmbedding(t *testing.T, makeFixture photoDescriptionFixtureFactory) {
	t.Helper()
	f := makeFixture(t)
	x := newImageEmbeddingService(t, f)
	selector := Selector{NodeID: f.node.ID, ContentVersionID: f.node.CurrentVersionID, Profile: "images"}
	plan := mustPlan(t, x.service, selector)
	job := mustStart(t, x.service, StartRequest{Selector: selector, PlanFingerprint: plan.Fingerprint, Consent: true})
	status := mustStatus(t, x.service, job.ID)
	require.Equal(t, "completed", status.State)
	require.Equal(t, 1, status.CompletedBindings)
	require.Equal(t, 1, x.fake.runtime.calls())
	space := x.service.profiles["images"].vectorSpaces[x.binding.Name]
	generation, err := f.catalog.ActiveVectorIndexGeneration(t.Context(), space)
	require.NoError(t, err)
	require.Equal(t, 1, generation.RowCount)
}

func TestProcessingServiceContinuesAfterHeldBinding(t *testing.T) {
	t.Parallel()
	fixture, fake, _, request := newRealEmbeddingWorker(t, document.EmbeddingInputOriginalFile, "later")
	var portable document.ProcessingProfileV1
	require.NoError(t, json.Unmarshal(request.Profile.CanonicalProfile, &portable))
	_, fingerprints := mustCanonicalProfile(t, portable)
	profile := configuredProfile{vectorSpaces: fingerprints.VectorSpace, portable: portable, record: request.Profile,
		embedders: make(map[string]document.EmbeddingProvider), embeddingRuntimes: make(map[string]*ProviderEmbeddingRuntime)}
	for _, binding := range portable.Embeddings {
		provider := &embeddingWorkerProvider{runtime: fake.runtime, binding: binding.Name, descriptor: request.Descriptor}
		runtime, runtimeErr := NewProviderEmbeddingRuntime(provider, fixture.blobs, t.TempDir(), func(error) (EmbeddingProviderFailure, time.Duration) { return EmbeddingProviderAuthorization, 0 })
		require.NoError(t, runtimeErr)
		profile.embedders[binding.Name] = provider
		profile.embeddingRuntimes[binding.Name] = runtime
	}
	service := &Service{catalog: fixture.catalog, blobs: fixture.blobs, gate: fake.gate,
		clock: func() time.Time { return time.Now().UTC().Add(time.Second) }, embeddings: NewEmbeddingRuntimeRegistry()}
	version := mustVersion(t, fixture.catalog, request.ContentVersionID)
	fake.runtime.failures[request.BindingID] = []error{errors.New("synthetic refusal")}
	_, err := service.runEmbeddings(t.Context(), version, profile, request.Authorization.Principal, request.Authorization.Scope, "", nil, processingRunOptions{})
	require.NoError(t, err)
	require.Equal(t, 1, fake.runtime.callCount("later"))
	_, err = fixture.catalog.ActiveVectorIndexGeneration(t.Context(), profile.vectorSpaces["later"])
	require.NoError(t, err)
}

func TestProviderAuthorizationLifetime(t *testing.T) {
	t.Parallel()
	start := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	for id, lifetime := range map[string]time.Duration{document.PDFPagesProviderID: 200 * time.Minute, vision.ProviderID: 10 * time.Minute} {
		var execution providerExecution
		execution.Authorization.ProviderID = id
		execution.openAuthorization(func() time.Time { return start })
		assert.Equal(t, start.Format(timestampForm), execution.Authorization.AuthorizedAt)
		assert.Equal(t, start.Add(lifetime).Format(timestampForm), execution.Authorization.ExpiresAt)
	}
}
