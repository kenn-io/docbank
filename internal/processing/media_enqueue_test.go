package processing

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/docling"
	"go.kenn.io/docbank/document/media"
	"go.kenn.io/docbank/document/media/mediatest"
	"go.kenn.io/docbank/document/mediatranscript"

	"go.kenn.io/docbank/internal/store"
)

// TestMediaProcessingRequiresExplicitSelection catches an input artifact or
// empty object silently selecting provider work.
func TestMediaProcessingRequiresExplicitSelection(t *testing.T) {
	t.Parallel()
	require.False(t, mediaProcessingRequested(nil))
	require.False(t, mediaProcessingRequested(&MediaProcessingRequest{}))
	require.True(t, mediaProcessingRequested(&MediaProcessingRequest{Profile: "speech"}))
	require.Error(t, validateMediaProcessing(&MediaProcessingRequest{SuppliedInputID: "input"}))
}

// TestSuppliedMediaProfileAdmitsWAVAndMP3 catches the daemon advertising a
// built-in transcript profile without executable codec bindings.
func TestSuppliedMediaProfileAdmitsWAVAndMP3(t *testing.T) {
	t.Parallel()
	fixture := newPublicationFixture(t)
	name, profile := mustSuppliedMediaProfile(t, fixture.catalog, fixture.blobs, "daemon:operator")
	require.Equal(t, "supplied-transcript", name)
	require.NotNil(t, profile.RenditionProvider)
	formats := profile.RenditionProvider.Descriptor().SupportedFormats
	require.Contains(t, formats, document.RenditionFormatCapability{
		MediaFamily: "audio", MediaType: "audio/wav", InputKind: document.RenditionInputOriginalFile,
	})
	require.Contains(t, formats, document.RenditionFormatCapability{
		MediaFamily: "audio", MediaType: "audio/mpeg", InputKind: document.RenditionInputOriginalFile,
	})
}

func TestSuppliedMediaEmbeddingComposition(t *testing.T) {
	t.Parallel()
	fixture := newPublicationFixture(t)
	_, profile := mustSuppliedMediaProfile(t, fixture.catalog, fixture.blobs, "daemon:operator")
	_, setup := newLocalTextBackfillFixture(t, newWorkerProvider(t))
	configured := setup.Service.profiles["pdf"]
	donor := ProfileConfig{
		Profile:            configured.portable,
		EmbeddingProviders: configured.embedders,
		EmbeddingServers:   map[string]bool{configured.portable.Embeddings[0].Name: true},
		Tokenizers:         configured.tokenizers,
	}
	composed, err := WithSuppliedMediaEmbeddings(profile, donor)
	require.NoError(t, err)
	require.Equal(t, profile.Profile.Rendition, composed.Profile.Rendition)
	require.Equal(t, profile.Profile.EvidenceLexical, composed.Profile.EvidenceLexical)
	require.Equal(t, profile.Profile.RetentionDisclosure, composed.Profile.RetentionDisclosure)
	require.Equal(t, profile.RenditionProvider.Descriptor(), composed.RenditionProvider.Descriptor())
	require.NotEmpty(t, composed.Profile.Embeddings)
	require.Equal(t, donor.EmbeddingServers, composed.EmbeddingServers)
	empty := donor
	empty.Profile.Embeddings = nil
	_, err = WithSuppliedMediaEmbeddings(profile, empty)
	require.ErrorContains(t, err, "no bindings")
	original := donor
	original.Profile.Embeddings = slices.Clone(donor.Profile.Embeddings)
	original.Profile.Embeddings[0].InputKind = document.EmbeddingInputOriginalFile
	_, err = WithSuppliedMediaEmbeddings(profile, original)
	require.ErrorContains(t, err, "requires rendition_chunk")
	_, err = ComposeSuppliedMediaEmbeddings(profile, map[string]ProfileConfig{"donor": donor}, " donor ")
	require.ErrorContains(t, err, "whitespace")
}

// TestMediaEnqueueAuthorizedReturnsBeforeProvider catches request-owned
// provider execution and implicit consent creation during media submission.
func TestMediaEnqueueAuthorizedReturnsBeforeProvider(t *testing.T) {
	t.Parallel()
	checkMediaEnqueueAuthorizedReturnsBeforeProvider(t, newPublicationFixture)
}

func checkMediaEnqueueAuthorizedReturnsBeforeProvider(t *testing.T, newFixture publicationFixtureFactory) {
	t.Helper()
	fixture := newFixture(t)
	descriptor := mustRenditionDescriptor(t, document.RenditionDescriptor{
		ID: "synthetic.media-worker-v1", ContractVersion: document.RenditionProviderContractVersion,
		PolicyFingerprint: processingHash("media-worker-policy"),
		TrustBoundary:     document.RenditionTrustLocalProcess,
		SupportedFormats: []document.RenditionFormatCapability{{
			MediaFamily: "audio", MediaType: "audio/wav", InputKind: document.RenditionInputOriginalFile,
		}},
		ReturnsStructured: true,
		ArtifactRoles:     []document.EvidenceArtifactRole{document.EvidenceArtifactStructured},
	})
	provider := &mediaWorkerProvider{workerProvider: &workerProvider{descriptor: descriptor}}
	provider.renderStarted = make(chan struct{})
	provider.renderRelease = make(chan struct{})
	raw := mediatest.WAV()
	node := storeFile(t, fixture.catalog, fixture.blobs, "source.wav", raw, "audio/wav")
	record := workerProcessingProfile(t, provider.Descriptor())
	var portable document.ProcessingProfileV1
	require.NoError(t, json.Unmarshal(record.CanonicalProfile, &portable))
	portable.Rendition.TrustBoundary = string(provider.Descriptor().TrustBoundary)
	service := mustService(t, ServiceConfig{
		Catalog: fixture.catalog, Blobs: fixture.blobs, Gate: newWorkerTestGate(),
		SpoolDirectory: t.TempDir(), Principal: "operator:synthetic", Scope: "document-processing",
		Profiles: map[string]ProfileConfig{"speech": {Profile: portable, RenditionProvider: provider}},
	})
	version := mustVersion(t, fixture.catalog, node.CurrentVersionID)
	selector := Selector{NodeID: version.NodeID, ContentVersionID: version.ID, Profile: "speech"}
	plan := mustPlan(t, service, selector)
	authorization := service.renditionConsentRequest(service.profiles["speech"])

	_, err := service.EnqueueAuthorized(t.Context(), selector, mediaSourceBinding{}, plan.Fingerprint, authorization, "", false)
	require.ErrorIs(t, err, ErrConsentRequired)
	require.Zero(t, provider.calls)
	mustConsent(t, fixture.catalog, store.ProcessingConsentGrantRequest{
		Principal: authorization.Principal, Scope: authorization.Scope,
		ProfileFingerprint:    authorization.ProfileFingerprint,
		DisclosureFingerprint: authorization.DisclosureFingerprint,
		InputClasses:          authorization.InputClasses, RetainedArtifactClasses: authorization.RetainedArtifactClasses,
	})
	var grantsBefore bytes.Buffer
	require.NoError(t, fixture.catalog.ExportMetadata(t.Context(), &grantsBefore))
	grantCount := bytes.Count(grantsBefore.Bytes(), []byte(`"type":"processing_consent_grant"`))
	require.Equal(t, 1, grantCount)
	sourceDigest := sha256.Sum256(raw)
	submit := SuppliedMediaRequest{
		OperationID: "00000000-0000-4000-8000-000000000101",
		Filename:    "source.wav", MediaType: "audio/wav", SHA256: hex.EncodeToString(sourceDigest[:]),
		ByteLength: int64(len(raw)), ExistingContentVersionID: version.ID,
		Occurrence: MediaOccurrenceInput{Ref: "message-1", Revision: "1", Filename: "source.wav"},
		Processing: &MediaProcessingRequest{Profile: "speech"},
	}
	mediaReceipt := mustSubmitSuppliedMedia(t, service, submit)
	require.Equal(t, "queued", mediaReceipt.OperationState)
	require.Equal(t, "pending", mediaReceipt.CoverageState)
	require.NotEmpty(t, mediaReceipt.JobID)
	require.Zero(t, provider.calls, "media submission must not invoke the provider")
	var grantsAfter bytes.Buffer
	require.NoError(t, fixture.catalog.ExportMetadata(t.Context(), &grantsAfter))
	require.Equal(t, grantCount,
		bytes.Count(grantsAfter.Bytes(), []byte(`"type":"processing_consent_grant"`)),
		"media admission must not create processing consent")

	// A plan obtained before media admission must remain valid with source binding.
	source := mediaSourceBinding{sourceID: mediaReceipt.SourceID, sourceVersionID: mediaReceipt.SourceVersionID}
	job, err := service.EnqueueAuthorized(t.Context(), selector, source, plan.Fingerprint, authorization, "", false)
	require.NoError(t, err)
	require.NotEmpty(t, job.ID)
	require.Zero(t, provider.calls, "enqueue must not invoke the provider")

	worker := mustRenditionWorker(t, RenditionWorkerConfig{
		Catalog: fixture.catalog, Blobs: fixture.blobs, Runtime: service.renditions,
		Gate: newWorkerTestGate(), Owner: "media-test-worker", LeaseDuration: time.Minute,
		IdleDelay: time.Millisecond,
	})
	done := make(chan error, 1)
	go func() {
		_, runErr := worker.RunJob(t.Context(), job.RenditionJobID)
		done <- runErr
	}()
	select {
	case <-provider.renderStarted:
	case runErr := <-done:
		t.Fatalf("supervised worker did not reach provider: %v", runErr)
	}
	close(provider.renderRelease)
	require.NoError(t, <-done)
	terminal := mustStatus(t, service, mediaReceipt.JobID)
	require.Equal(t, "completed", terminal.State)
	replayed := mustSubmitSuppliedMedia(t, service, submit)
	require.Equal(t, mediaReceipt.JobID, replayed.JobID)
	require.Equal(t, []string{"succeeded", "transcribed"}, []string{replayed.OperationState, replayed.CoverageState},
		"replay derives state from the completed job")
	badReceipt := store.MediaPublicationReceipt{VaultUID: fixture.catalog.VaultID(),
		SourceID: mediaReceipt.SourceID, SourceVersionID: mediaReceipt.SourceVersionID,
		ContentVersionID: mediaReceipt.ContentVersionID, OccurrenceID: mediaReceipt.OccurrenceID,
		OperationID: "00000000-0000-4000-8000-000000000102", OperationState: "queued",
		CoverageState: "pending", ProcessingNodeID: version.NodeID, ProcessingProfile: "removed-profile",
		ProcessingPrincipal: service.principal, ProcessingScope: service.scope,
		ProcessingProfileFingerprint: processingHash("removed-profile")}
	_, err = fixture.catalog.QueueMediaRetry(t.Context(), store.MediaOperation{
		ID: badReceipt.OperationID, Principal: service.principal, Verb: "retry_media",
		RequestSHA256: processingHash("bad-continuation"), SourceID: mediaReceipt.SourceID,
	}, badReceipt)
	require.NoError(t, err)
	require.NoError(t, service.ContinueMediaProcessing(t.Context(), badReceipt))
	failed, err := fixture.catalog.MediaOperationReceipt(t.Context(), store.MediaOperation{
		ID: badReceipt.OperationID, Principal: service.principal, Verb: "retry_media",
		RequestSHA256: processingHash("bad-continuation"), SourceID: mediaReceipt.SourceID})
	require.NoError(t, err)
	require.Contains(t, failed, `"operation_state":"failed"`)
	pending := mustMediaTargets(t, service)
	require.Len(t, pending, 1, "only the completed submission awaits its recorded outcome")
	require.NoError(t, service.ContinueMediaProcessing(t.Context(), pending[0]))
	pending = mustMediaTargets(t, service)
	require.Empty(t, pending)
}

// TestMediaContinuationCancellationBeforeEmbeddingResumesAfterReopen catches
// an interrupted or abandoned embedding job ending its media operation instead
// of resuming.
func TestMediaContinuationCancellationBeforeEmbeddingResumesAfterReopen(t *testing.T) {
	t.Parallel()
	// Embedding retry delays and the continuation's poll run on the bubble's clock.
	synctest.Test(t, func(t *testing.T) {
		root := t.TempDir()
		catalog := mustOpenStore(t, filepath.Join(root, "docbank.db"))
		blobs := mustBlobs(t, store.NewPackCatalog(catalog), filepath.Join(root, "blobs"))
		t.Cleanup(func() {
			if blobs != nil {
				require.NoError(t, blobs.Close())
			}
			if catalog != nil {
				require.NoError(t, catalog.Close())
			}
		})

		descriptor := mustRenditionDescriptor(t, document.RenditionDescriptor{
			ID: "synthetic.media-cancel-v1", ContractVersion: document.RenditionProviderContractVersion,
			PolicyFingerprint: processingHash("media-cancel-policy"),
			TrustBoundary:     document.RenditionTrustLocalProcess,
			SupportedFormats: []document.RenditionFormatCapability{{
				MediaFamily: "audio", MediaType: "audio/wav", InputKind: document.RenditionInputOriginalFile,
			}},
			ReturnsStructured: true,
			ArtifactRoles:     []document.EvidenceArtifactRole{document.EvidenceArtifactStructured},
		})
		renderer := &mediaWorkerProvider{workerProvider: &workerProvider{descriptor: descriptor}, text: "synthetic transcript"}
		embeddingFixture := newEmbeddingWorkerFixture(t)
		var embeddingProfile document.ProcessingProfileV1
		require.NoError(t, json.Unmarshal(embeddingFixture.profile.CanonicalProfile, &embeddingProfile))
		var direct, chunk document.EmbeddingBindingV1
		for _, binding := range embeddingProfile.Embeddings {
			switch binding.InputKind {
			case document.EmbeddingInputOriginalFile:
				direct = binding
			case document.EmbeddingInputRenditionChunk:
				chunk = binding
			default:
			}
		}
		require.NotEmpty(t, direct.Name)
		record := workerProcessingProfile(t, renderer.Descriptor())
		var portable document.ProcessingProfileV1
		require.NoError(t, json.Unmarshal(record.CanonicalProfile, &portable))
		portable.Rendition.TrustBoundary = string(renderer.Descriptor().TrustBoundary)
		portable.Embeddings = []document.EmbeddingBindingV1{direct, chunk}
		// Required, so an abandoned job is not reported as an optional partial result.
		portable.Embeddings[0].Activation = document.EmbeddingRequired
		embedder := &embeddingWorkerProvider{runtime: embeddingFixture.runtime,
			binding: direct.Name, descriptor: embeddingFixture.descriptor}
		spool := filepath.Join(root, "spool")
		require.NoError(t, os.MkdirAll(spool, 0o700))
		newService := func() *Service {
			service, serviceErr := NewService(t.Context(), ServiceConfig{
				Catalog: catalog, Blobs: blobs, Gate: newWorkerTestGate(), SpoolDirectory: spool,
				Principal: "operator:cancel-restart", Scope: "document-processing",
				Profiles: map[string]ProfileConfig{"speech": {
					Profile: portable, RenditionProvider: renderer,
					EmbeddingProviders: map[string]document.EmbeddingProvider{direct.Name: embedder, chunk.Name: embedder},
					Tokenizers:         map[string]document.Tokenizer{chunk.Name: embeddingIntegrationTokenizer{}},
					EmbeddingClassifiers: map[string]func(error) (EmbeddingProviderFailure, time.Duration){
						direct.Name: embeddingFixture.runtime.Classify,
						chunk.Name:  embeddingFixture.runtime.Classify,
					},
				}},
			})
			require.NoError(t, serviceErr)
			return service
		}
		service := newService()
		raw := mediatest.WAV()
		node := storeFile(t, catalog, blobs, "cancel.wav", raw, "audio/wav")
		version := mustVersion(t, catalog, node.CurrentVersionID)
		selector := Selector{NodeID: node.ID, ContentVersionID: version.ID, Profile: "speech"}
		plan := mustPlan(t, service, selector)
		mustServiceConsent(t, service, ConsentGrantRequest{Selector: selector, PlanFingerprint: plan.Fingerprint})
		receipt := mustSubmitSuppliedMedia(t, service, SuppliedMediaRequest{
			OperationID: "00000000-0000-4000-8000-000000000171",
			Filename:    "cancel.wav", MediaType: "audio/wav", SHA256: node.BlobHash,
			ByteLength: node.Size, ExistingContentVersionID: version.ID,
			Occurrence: MediaOccurrenceInput{Ref: "cancelled-continuation", Revision: "1"},
			Processing: &MediaProcessingRequest{Profile: "speech"},
		})
		waiter, err := catalog.RenditionJobWaiterByID(t.Context(), receipt.JobID)
		require.NoError(t, err)
		renditionWorker := mustRenditionWorker(t, RenditionWorkerConfig{
			Catalog: catalog, Blobs: blobs, Runtime: service.renditions, Gate: newWorkerTestGate(),
			Owner: "cancel-rendition-worker", LeaseDuration: time.Minute, IdleDelay: time.Millisecond,
		})
		_, err = renditionWorker.RunJob(t.Context(), waiter.JobID)
		require.NoError(t, err)
		targets := mustMediaTargets(t, service)
		require.Len(t, targets, 1)
		target := targets[0]
		derived, err := service.mediaOperationState(t.Context(), target)
		require.NoError(t, err)
		require.Equal(t, "running", derived.OperationState, "a published rendition still awaits its embeddings")
		cancelled, cancel := context.WithCancel(t.Context())
		cancel()
		require.ErrorIs(t, service.ContinueMediaProcessing(cancelled, target), context.Canceled)
		require.Zero(t, embeddingFixture.runtime.calls(), "cancellation must stop before embedding egress")
		pending := mustMediaTargets(t, service)
		require.Len(t, pending, 1, "cancellation must preserve resumable media intent")

		require.NoError(t, blobs.Close())
		blobs = nil
		require.NoError(t, catalog.Close())
		catalog = nil
		catalog = mustOpenStore(t, filepath.Join(root, "docbank.db"))
		blobs = mustBlobs(t, store.NewPackCatalog(catalog), filepath.Join(root, "blobs"))
		service = newService()
		embeddingFixture.runtime.failures[direct.Name] = []error{
			embeddingTransientError{}, embeddingTransientError{}, embeddingTransientError{},
		}
		exhausted := make(chan struct{})
		embeddingFixture.runtime.inspectInputs = func([]document.EmbeddingInput) {
			if embeddingFixture.runtime.callCount(direct.Name) == 3 {
				close(exhausted)
			}
		}
		var clockOffset atomic.Int64
		service.clock = func() time.Time { return time.Now().Add(time.Duration(clockOffset.Load())) }
		runContext, stopRun := context.WithTimeout(t.Context(), 10*time.Second)
		finished := make(chan struct{})
		go func() {
			_, err = service.runEmbeddings(runContext, version, service.profiles["speech"], target.ProcessingPrincipal, target.ProcessingScope, target.ProcessingAuthorization.PriorAuthorization.GrantID, nil, processingRunOptions{directOnly: true})
			close(finished)
		}()
		t.Cleanup(func() { stopRun(); <-finished })
		<-exhausted
		// The continuation now polls the embedding job through its retry backoff.
		synctest.Wait()
		retrying, statusErr := service.Status(t.Context(), receipt.JobID)
		require.NoError(t, statusErr)
		require.Equal(t, "retry_wait", retrying.State)
		revision := catalog.WriteRevision()
		probe, cancelProbe := context.WithTimeout(t.Context(), time.Second)
		defer cancelProbe()
		require.ErrorIs(t, service.ContinueMediaProcessing(probe, target), errEmbeddingProviderWaiting)
		require.Greater(t, catalog.WriteRevision(), revision, "missing chunk job must be saved")
		revision = catalog.WriteRevision()
		require.ErrorIs(t, service.ContinueMediaProcessing(probe, target), errEmbeddingProviderWaiting)
		require.Equal(t, revision, catalog.WriteRevision(), "waiting must not rewrite saved jobs")
		pending, readErr := service.MediaProcessingTargets(t.Context(), "", 10)
		require.NoError(t, readErr)
		require.Len(t, pending, 1, "retrying embeddings must not finish the media intent")
		stopRun()
		<-finished
		require.ErrorIs(t, err, context.Canceled)
		clockOffset.Store(int64(2 * time.Minute))
		// A fenced attempt abandons the embedding job. Re-running embeddings reopens it.
		waiting := mustStatus(t, service, receipt.JobID)
		require.Len(t, waiting.EmbeddingJobIDs, 2)
		at := service.clock()
		jobs, err := catalog.EmbeddingJobsForVersionProfileConsentSet(t.Context(), version.ID, service.profiles["speech"].record.Fingerprint, target.ProcessingAuthorization.PriorAuthorization.GrantID)
		require.NoError(t, err)
		var directJob string
		for _, job := range jobs {
			if job.BindingID == direct.Name {
				directJob = job.ID
			}
		}
		claim, _, claimed := mustClaimEmbedding(t, catalog, directJob, "fenced-worker",
			at, []string{embeddingFixture.descriptor.Fingerprint})
		require.True(t, claimed)
		require.NoError(t, catalog.AbandonEmbeddingWork(t.Context(), claim, at))
		abandoned := mustMediaStatus(t, service, receipt.SourceID)
		require.Equal(t, "running", abandoned.OperationState, "an abandoned embedding job can still finish")
		resumeContext, stopResume := context.WithTimeout(t.Context(), 10*time.Second)
		defer stopResume()
		require.NoError(t, service.ContinueMediaProcessing(resumeContext, target))
		require.Positive(t, embeddingFixture.runtime.calls())
		status := mustStatus(t, service, receipt.JobID)
		require.Equal(t, "completed", status.State)
		require.Equal(t, 2, status.CompletedBindings)
		pending = mustMediaTargets(t, service)
		require.Empty(t, pending)
		recorded := mustMediaStatus(t, service, receipt.SourceID)
		require.Equal(t, []string{"succeeded", "transcribed"}, []string{recorded.OperationState, recorded.CoverageState})
	})
}

type mediaWorkerProvider struct {
	*workerProvider

	text                 string
	timedWithoutArtifact bool
}

func (provider *mediaWorkerProvider) Render(
	ctx context.Context,
	upload document.AuthorizedUpload,
	authorization document.RenditionAuthorization,
) (document.RenditionResult, error) {
	result, err := provider.workerProvider.Render(ctx, upload, authorization)
	if err == nil && provider.timedWithoutArtifact {
		policy, policyErr := document.NewEvidencePolicy(1 << 20)
		if policyErr != nil {
			return document.RenditionResult{}, policyErr
		}
		result.Evidence, _, err = mediatranscript.Build(mediatranscript.ArtifactV1{
			ContractVersion: "media-transcript/v1", Origin: "generated", Provider: "synthetic",
			Segments: []mediatranscript.Segment{{Text: "generated speech", EndMS: 1000}},
		}, "audio", policy)
		result.Evidence.Artifacts = nil
	}
	result.Evidence.Family = "audio"
	if err == nil && provider.text != "" {
		result.Evidence.Units[0].Text = provider.text
	}
	return result, err
}

// mediaStateFixture is one WAV original and a consented rendition profile
// whose synthetic provider runs only when a test drives the worker.
type mediaStateFixture struct {
	publicationFixture

	service  *Service
	provider *mediaWorkerProvider
	version  store.ContentVersion
	selector Selector
}

func newMediaStateFixture(tb testing.TB) mediaStateFixture {
	tb.Helper()
	return mediaStateFixtureWithPublication(tb, newPublicationFixture(tb))
}

func mediaStateFixtureWithPublication(tb testing.TB, fixture publicationFixture) mediaStateFixture {
	tb.Helper()
	f := mediaStateFixtureWithoutConsentWithPublication(tb, fixture)
	plan := mustPlan(tb, f.service, f.selector)
	mustServiceConsent(tb, f.service, ConsentGrantRequest{Selector: f.selector, PlanFingerprint: plan.Fingerprint})
	return f
}

func newMediaStateFixtureWithoutConsent(tb testing.TB, contracts ...string) mediaStateFixture {
	tb.Helper()
	return mediaStateFixtureWithoutConsentWithPublication(tb, newPublicationFixture(tb), contracts...)
}

func mediaStateFixtureWithoutConsentWithPublication(tb testing.TB, fixture publicationFixture, contracts ...string) mediaStateFixture {
	tb.Helper()
	descriptor := mustRenditionDescriptor(tb, document.RenditionDescriptor{
		ID: "synthetic.media-worker-v1", ContractVersion: document.RenditionProviderContractVersion,
		PolicyFingerprint: processingHash("media-worker-policy"),
		TrustBoundary:     document.RenditionTrustLocalProcess,
		SupportedFormats: []document.RenditionFormatCapability{
			{MediaFamily: "audio", MediaType: "audio/wav", InputKind: document.RenditionInputOriginalFile},
			{MediaFamily: "audio", MediaType: "audio/mp4", InputKind: document.RenditionInputOriginalFile},
		},
		ReturnsStructured: true,
		ArtifactRoles:     []document.EvidenceArtifactRole{document.EvidenceArtifactStructured},
	})
	if len(contracts) > 0 {
		descriptor.SupportedFormats = []document.RenditionFormatCapability{{MediaFamily: "video", MediaType: "video/mp4", InputKind: document.RenditionInputOriginalFile}}
		if contracts[0] == docling.ASRQuickTimeAdapterContract {
			descriptor.SupportedFormats = append(descriptor.SupportedFormats, document.RenditionFormatCapability{
				MediaFamily: "video", MediaType: "video/quicktime", InputKind: document.RenditionInputOriginalFile,
			})
		}
		descriptor.ArtifactRoles = []document.EvidenceArtifactRole{document.EvidenceArtifactTranscript}
		descriptor.Fingerprint = ""
		descriptor = mustRenditionDescriptor(tb, descriptor)
	}
	provider := &mediaWorkerProvider{workerProvider: &workerProvider{descriptor: descriptor}}
	record := workerProcessingProfile(tb, provider.Descriptor())
	var portable document.ProcessingProfileV1
	require.NoError(tb, json.Unmarshal(record.CanonicalProfile, &portable))
	if len(contracts) > 0 {
		portable.Rendition.AdapterContract = contracts[0]
		portable.Rendition.RequestedArtifacts = descriptor.ArtifactRoles
	}
	portable.Rendition.TrustBoundary = string(provider.Descriptor().TrustBoundary)
	service := mustService(tb, ServiceConfig{
		Catalog: fixture.catalog, Blobs: fixture.blobs, Gate: newWorkerTestGate(),
		SpoolDirectory: tb.TempDir(), Principal: "operator:synthetic", Scope: "document-processing",
		Profiles: map[string]ProfileConfig{"speech": {Profile: portable, RenditionProvider: provider}},
	})
	f := mediaStateFixture{publicationFixture: fixture, service: service, provider: provider}
	f.version, f.selector = f.addWAV(tb, "source.wav", mediatest.WAV())
	return f
}

func (f mediaStateFixture) addWAV(tb testing.TB, name string, raw []byte) (store.ContentVersion, Selector) {
	tb.Helper()
	written := mustWriteBlob(tb, f.blobs, bytes.NewReader(raw))
	node := mustFile(tb, f.catalog, f.catalog.RootID(), name,
		written.Hash, written.Size, "audio/wav", processingBlobPhysical(tb, written))
	version := mustVersion(tb, f.catalog, node.CurrentVersionID)
	return version, Selector{NodeID: version.NodeID, ContentVersionID: version.ID, Profile: "speech"}
}

func (f mediaStateFixture) suppliedRequest(operationID string, processing *MediaProcessingRequest) SuppliedMediaRequest {
	return SuppliedMediaRequest{OperationID: operationID, Filename: "source.wav", MediaType: "audio/wav",
		SHA256: f.version.BlobHash, ByteLength: f.version.Size, ExistingContentVersionID: f.version.ID,
		Occurrence: MediaOccurrenceInput{Ref: "message", Revision: "1"}, Processing: processing}
}

func (f mediaStateFixture) enqueue(t *testing.T, selector Selector) Job {
	t.Helper()
	plan := mustPlan(t, f.service, selector)
	job, err := f.service.EnqueueAuthorized(t.Context(), selector, mediaSourceBinding{}, plan.Fingerprint,
		f.service.renditionConsentRequest(f.service.profiles["speech"]), "", false)
	require.NoError(t, err)
	return job
}

func (f mediaStateFixture) run(tb testing.TB, jobID string) error {
	tb.Helper()
	waiter, err := f.catalog.RenditionJobWaiterByID(tb.Context(), jobID)
	require.NoError(tb, err)
	_, err = f.worker(tb).RunJob(tb.Context(), waiter.JobID)
	return err
}

func (f mediaStateFixture) worker(tb testing.TB) *RenditionWorker {
	tb.Helper()
	return mustRenditionWorker(tb, RenditionWorkerConfig{
		Catalog: f.catalog, Blobs: f.blobs, Runtime: f.service.renditions, Gate: newWorkerTestGate(),
		Owner: "media-state-worker", LeaseDuration: time.Minute, IdleDelay: time.Millisecond,
	})
}

func TestMediaBackfillPreservesCompletedRevokedInput(t *testing.T) {
	t.Parallel()
	checkMediaBackfillPreservesCompletedRevokedInput(t, newPublicationFixture)
}

func checkMediaBackfillPreservesCompletedRevokedInput(t *testing.T, newFixture publicationFixtureFactory) {
	t.Helper()
	for _, completed := range []bool{false, true} {
		t.Run(fmt.Sprintf("completed=%t", completed), func(t *testing.T) {
			f := mediaStateFixtureWithPublication(t, newFixture(t))
			name, profile := mustSuppliedMediaProfile(t, f.catalog, f.blobs, f.service.principal)
			f.service = mustService(t, ServiceConfig{
				Catalog: f.catalog, Blobs: f.blobs, Gate: newWorkerTestGate(),
				SpoolDirectory: t.TempDir(), Principal: f.service.principal, Scope: f.service.scope,
				Profiles: map[string]ProfileConfig{name: profile},
			})
			f.selector.Profile = name
			retained := mustSubmitSuppliedMedia(t, f.service, f.suppliedRequest("00000000-0000-4000-8000-000000000721", nil))
			_, err := f.service.DeclareMediaOccurrence(t.Context(), "00000000-0000-4000-8000-000000000725", retained.SourceID,
				MediaOccurrenceInput{Ref: "second", Revision: "1"})
			require.NoError(t, err)
			text := "synthetic transcript\n"
			input := mustImportRecordingArtifact(t, f.service, MediaArtifactRequest{
				OperationID: "00000000-0000-4000-8000-000000000722", SourceID: retained.SourceID, OccurrenceID: retained.OccurrenceID,
				Kind: "transcript", Filename: "source.txt", MediaType: "text/plain",
				SHA256: processingHash(text), ByteLength: int64(len(text)), Content: bytes.NewBufferString(text),
			})
			plan := mustPlan(t, f.service, f.selector)
			mustServiceConsent(t, f.service, ConsentGrantRequest{Selector: f.selector, PlanFingerprint: plan.Fingerprint})
			queued, err := f.service.RetryMedia(t.Context(), "00000000-0000-4000-8000-000000000723", retained.SourceID,
				MediaProcessingRequest{Profile: name, SuppliedInputID: input.SuppliedInputID})
			require.NoError(t, err)
			if completed {
				require.NoError(t, f.run(t, queued.JobID))
			}
			targets := mustMediaTargets(t, f.service)
			require.Len(t, targets, 1)
			_, err = f.service.RevokeMediaOccurrence(t.Context(), "00000000-0000-4000-8000-000000000724", retained.OccurrenceID, "1")
			require.NoError(t, err)
			for _, phase := range []string{"before backfill", "after backfill"} {
				t.Run(phase, func(t *testing.T) {
					status := mustMediaStatus(t, f.service, retained.SourceID)
					require.Equal(t, map[bool]string{true: "succeeded", false: "queued"}[completed], status.OperationState)
					require.Equal(t, "stale", status.CoverageState)
				})
				require.NoError(t, f.service.ContinueMediaProcessing(t.Context(), targets[0]))
			}
			targets = mustMediaTargets(t, f.service)
			if completed {
				require.Empty(t, targets)
			} else {
				require.Len(t, targets, 1)
				require.NoError(t, f.run(t, queued.JobID))
				require.NoError(t, f.service.ContinueMediaProcessing(t.Context(), targets[0]))
				status := mustMediaStatus(t, f.service, retained.SourceID)
				require.Equal(t, "failed", status.OperationState)
			}
		})
	}
}

// A recording that failed converts after `media retry`. The background pass
// leaves an interrupted admission failed, and its refusal to resend must not
// fail a retry that records its job first.
func TestMediaRetryReopensFailedRecording(t *testing.T) {
	t.Parallel()
	f := newMediaStateFixture(t)
	service := f.service
	f.provider.renderErr = workerProviderError(t, document.RenditionErrorAuthentication)
	request := f.suppliedRequest("00000000-0000-4000-8000-000000000731", &MediaProcessingRequest{Profile: "speech"})
	failed := mustSubmitSuppliedMedia(t, service, request)
	require.NoError(t, f.run(t, failed.JobID))
	require.Equal(t, "failed", mustStatus(t, service, failed.JobID).State)
	require.Equal(t, 1, f.provider.calls)
	f.provider.renderErr = nil

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	gate := service.gate
	service.gate = &cancelMediaAfterCommitGate{processingOperationGate: gate, cancel: cancel}
	_, err := service.RetryMedia(ctx, "00000000-0000-4000-8000-000000000732", failed.SourceID,
		MediaProcessingRequest{Profile: "speech"})
	service.gate = gate
	require.ErrorIs(t, err, context.Canceled)
	interrupted := 0
	for _, target := range mustMediaTargets(t, service) {
		if target.JobID == "" {
			interrupted++
			require.ErrorIs(t, service.ContinueMediaProcessing(t.Context(), target), ErrRenditionFailed)
		}
	}
	require.Equal(t, 1, interrupted)
	require.Equal(t, "failed", mustStatus(t, service, failed.JobID).State)

	const operationID = "00000000-0000-4000-8000-000000000733"
	// The recording's first receipt is also still listed; take this retry's.
	listed := func() store.MediaPublicationReceipt {
		targets := mustMediaTargets(t, service)
		at := slices.IndexFunc(targets, func(receipt store.MediaPublicationReceipt) bool {
			return receipt.OperationID == operationID
		})
		require.GreaterOrEqual(t, at, 0, "the retried receipt stays queued")
		return targets[at]
	}
	// The background pass takes the receipt once it commits, and writes its
	// refusal only after the retry has recorded its job.
	refused, release, background := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	race := &retryRaceGate{processingOperationGate: gate, refused: refused, release: release}
	race.committed = func() {
		stale := listed()
		require.Empty(t, stale.JobID)
		go func() { background <- service.ContinueMediaProcessing(t.Context(), stale) }()
		<-refused
	}
	service.gate = race
	retried, err := service.RetryMedia(t.Context(), operationID, failed.SourceID,
		MediaProcessingRequest{Profile: "speech"})
	close(release)
	require.ErrorIs(t, <-background, ErrRenditionFailed)
	service.gate = gate
	require.NoError(t, err)
	require.Equal(t, "queued", retried.OperationState)
	require.NotEmpty(t, listed().JobID)
	require.NoError(t, f.run(t, retried.JobID))
	require.Equal(t, 2, f.provider.calls)
}

// retryRaceGate runs committed after the first write, and holds the writer
// refused a failed job until release closes.
type retryRaceGate struct {
	processingOperationGate

	once             sync.Once
	committed        func()
	refused, release chan struct{}
}

func (gate *retryRaceGate) MutateContext(ctx context.Context, fn func() error) error {
	err := gate.processingOperationGate.MutateContext(ctx, fn)
	first := false
	if err == nil {
		gate.once.Do(func() { first = true })
	}
	if first {
		gate.committed()
	}
	if errors.Is(err, store.ErrRenditionJobTerminal) {
		close(gate.refused)
		<-gate.release
	}
	return err
}

// TestMediaAdmissionInterruptedBeforeJobResumesThroughBackfill catches a
// receipt committed without its job staying unbound after an interruption.
func TestMediaAdmissionInterruptedBeforeJobResumesThroughBackfill(t *testing.T) {
	t.Parallel()
	for _, retry := range []bool{false, true} {
		t.Run(fmt.Sprintf("retry=%t", retry), func(t *testing.T) {
			f := newMediaStateFixture(t)
			service := f.service
			request := f.suppliedRequest("00000000-0000-4000-8000-000000000711", nil)
			admit := func(ctx context.Context) (MediaReceipt, error) {
				request.Processing = &MediaProcessingRequest{Profile: "speech"}
				return service.SubmitSuppliedMedia(ctx, request)
			}
			operationID := request.OperationID
			if retry {
				retained := mustSubmitSuppliedMedia(t, service, request)
				operationID = "00000000-0000-4000-8000-000000000712"
				admit = func(ctx context.Context) (MediaReceipt, error) {
					return service.RetryMedia(ctx, operationID, retained.SourceID, MediaProcessingRequest{Profile: "speech"})
				}
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			gate := service.gate
			service.gate = &cancelMediaAfterCommitGate{processingOperationGate: gate, cancel: cancel}
			_, err := admit(ctx)
			service.gate = gate
			require.ErrorIs(t, err, context.Canceled)
			// A restarted process keeps only the catalog; the job-less receipt is its sole record.
			service = mustService(t, ServiceConfig{Catalog: f.catalog, Blobs: f.blobs, Gate: newWorkerTestGate(),
				SpoolDirectory: t.TempDir(), Principal: "operator:synthetic", Scope: "document-processing",
				Profiles: map[string]ProfileConfig{"speech": {Profile: service.profiles["speech"].portable,
					RenditionProvider: f.provider}}})
			targets := mustMediaTargets(t, service)
			require.Len(t, targets, 1, "a committed admission must survive caller cancellation")
			require.Equal(t, operationID, targets[0].OperationID)
			require.Empty(t, targets[0].JobID)

			require.NoError(t, service.ContinueMediaProcessing(t.Context(), targets[0]))
			replayed, err := admit(t.Context())
			require.NoError(t, err)
			require.NotEmpty(t, replayed.JobID, "the backfill binds the job the replay reports")
			require.Equal(t, "queued", replayed.OperationState)
			status := mustStatus(t, service, replayed.JobID)
			require.Equal(t, "queued", status.State)
			require.Zero(t, f.provider.calls)
			require.NoError(t, f.run(t, replayed.JobID))
			targets = mustMediaTargets(t, service)
			require.Len(t, targets, 1, "a queued receipt stays listed until its outcome is recorded")
			require.NoError(t, service.ContinueMediaProcessing(t.Context(), targets[0]))
			targets = mustMediaTargets(t, service)
			require.Empty(t, targets)
		})
	}
}

// TestMediaOperationStateFollowsJob catches a receipt reporting a state its
// bound rendition job does not have.
func TestMediaOperationStateFollowsJob(t *testing.T) {
	t.Parallel()
	checkMediaOperationStateFollowsJob(t, newPublicationFixture)
}

func checkMediaOperationStateFollowsJob(t *testing.T, newFixture publicationFixtureFactory) {
	t.Helper()
	f := mediaStateFixtureWithPublication(t, newFixture(t))
	ctx := t.Context()
	job := f.enqueue(t, f.selector)
	failingRaw := mediatest.WAV()
	failingRaw[len(failingRaw)-1]++
	_, failingSelector := f.addWAV(t, "failing.wav", failingRaw)
	failingJob := f.enqueue(t, failingSelector)
	wav := func(delta byte) []byte {
		raw := mediatest.WAV()
		raw[len(raw)-1] += delta
		return raw
	}
	_, savedTaskSelector := f.addWAV(t, "saved-task.wav", wav(2))
	savedTaskJob := f.enqueue(t, savedTaskSelector)
	_, unreachableSelector := f.addWAV(t, "unreachable.wav", wav(3))
	unreachableJob := f.enqueue(t, unreachableSelector)
	coverage := map[string]string{"queued": "pending", "succeeded": "transcribed", "failed": "unavailable"}
	receipt := func(jobID, state string) store.MediaPublicationReceipt {
		return store.MediaPublicationReceipt{OperationID: "00000000-0000-4000-8000-000000000901", JobID: jobID,
			ProcessingProfile: "speech", ProcessingProfileFingerprint: f.service.profiles["speech"].record.Fingerprint,
			OperationState: state, CoverageState: coverage[state]}
	}
	derive := func(service *Service, stored store.MediaPublicationReceipt) string {
		t.Helper()
		derived, err := service.mediaOperationState(ctx, stored)
		require.NoError(t, err)
		return derived.OperationState + "/" + derived.CoverageState
	}
	// A restore starts a new processing incarnation while both jobs are queued.
	var archive bytes.Buffer
	require.NoError(t, f.catalog.ExportMetadata(ctx, &archive))
	restored := mustOpenStore(t, filepath.Join(t.TempDir(), "restored.db"))
	t.Cleanup(func() { require.NoError(t, restored.Close()) })
	require.NoError(t, restored.ImportMetadata(ctx, &archive))

	unprocessed := receipt(job.ID, "succeeded")
	unprocessed.ProcessingProfile, unprocessed.CoverageState = "", "unprocessed"
	for _, check := range []struct {
		name, want string
		service    *Service
		stored     store.MediaPublicationReceipt
	}{
		{"rendition queued", "queued/pending", f.service, receipt(job.ID, "queued")},
		{"older processing incarnation", "failed/unavailable", &Service{catalog: restored}, receipt(job.ID, "queued")},
		{"unknown job while queued", "failed/unavailable", f.service, receipt(processingHash("missing"), "queued")},
		{"unknown job after success", "succeeded/transcribed", f.service, receipt(processingHash("missing"), "succeeded")},
		{"admission without a job", "queued/pending", f.service, receipt("", "queued")},
		{"no processing profile", "succeeded/unprocessed", f.service, unprocessed},
	} {
		require.Equal(t, check.want, derive(check.service, check.stored), check.name)
	}
	require.NoError(t, f.run(t, job.ID))
	require.Equal(t, "succeeded/transcribed", derive(f.service, receipt(job.ID, "queued")), "rendition completed")
	changedProfile := receipt(job.ID, "queued")
	changedProfile.ProcessingProfileFingerprint = processingHash("earlier-speech-profile")
	require.Equal(t, "failed/unavailable", derive(f.service, changedProfile),
		"the backfill fails a receipt whose profile changed after admission")
	require.Equal(t, "failed/unavailable", derive(f.service, receipt(job.ID, "failed")), "stored failure wins")
	f.provider.renderErr = workerProviderError(t, document.RenditionErrorUnsupportedInput)
	_ = f.run(t, failingJob.ID)
	require.Equal(t, "failed/unavailable", derive(f.service, receipt(failingJob.ID, "queued")), "rendition failed")

	f.provider.renderErr = workerProviderError(t, document.RenditionErrorAmbiguousSubmission)
	waiter, err := f.catalog.RenditionJobWaiterByID(ctx, savedTaskJob.ID)
	require.NoError(t, err)
	resumable := f.worker(t)
	resumable.runtime = resumableWorkerRuntime{provider: &resumableWorkerProvider{workerProvider: f.provider.workerProvider}}
	started, release := make(chan struct{}), make(chan struct{})
	f.provider.renderStarted, f.provider.renderRelease = started, release
	done := make(chan error, 1)
	go func() {
		_, runErr := resumable.RunJob(ctx, waiter.JobID)
		done <- runErr
	}()
	select {
	case <-started:
	case runErr := <-done:
		t.Fatalf("worker did not reach provider: %v", runErr)
	}
	require.Equal(t, "running/pending", derive(f.service, receipt(savedTaskJob.ID, "queued")), "provider is working")
	close(release)
	require.NoError(t, <-done)
	f.provider.renderStarted, f.provider.renderRelease = nil, nil
	require.Equal(t, "running/pending", derive(f.service, receipt(savedTaskJob.ID, "queued")), "waiting to check the provider again")

	f.provider.renderErr = workerProviderError(t, document.RenditionErrorTransient)
	_ = f.run(t, unreachableJob.ID)
	require.Equal(t, "queued/pending", derive(f.service, receipt(unreachableJob.ID, "queued")), "provider never took the recording")

	f.version, _ = f.addWAV(t, "given-up.wav", wav(4))
	request := f.suppliedRequest("00000000-0000-4000-8000-000000000902", &MediaProcessingRequest{Profile: "speech"})
	request.Filename = "given-up.wav"
	submitted := mustSubmitSuppliedMedia(t, f.service, request)
	f.provider.renderErr = workerProviderError(t, document.RenditionErrorAmbiguousSubmission)
	_ = f.run(t, submitted.JobID)
	status := mustMediaStatus(t, f.service, submitted.SourceID)
	require.Equal(t, "failed/unavailable", status.OperationState+"/"+status.CoverageState, "given up")
	targets := mustMediaTargets(t, f.service)
	require.Len(t, targets, 1)
	require.NoError(t, f.service.ContinueMediaProcessing(ctx, targets[0]))
	require.Empty(t, mustMediaTargets(t, f.service), "a given-up job ends its receipt")
	require.Equal(t, "failed", mustSubmitSuppliedMedia(t, f.service, request).OperationState)
}

// Cancel after the actual store commit, before request-owned planning/enqueue.
type cancelMediaAfterCommitGate struct {
	processingOperationGate

	cancel context.CancelFunc
}

func (gate *cancelMediaAfterCommitGate) MutateContext(ctx context.Context, fn func() error) error {
	err := gate.processingOperationGate.MutateContext(ctx, fn)
	if err == nil {
		gate.cancel()
	}
	return err
}

func TestMediaProcessingRetryableErrorKeepsReceiptQueued(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		err  error
	}{
		{name: "transient storage", err: fmt.Errorf("reading processing status: %w", sql.ErrConnDone)},
		{name: "embedding credential hold", err: ErrEmbeddingAuthorizationHeld},
		{name: "unfinished conversion", err: stillConverting(store.ErrRenditionJobUnfinished)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newMediaStateFixture(t)
			mustSubmitSuppliedMedia(t, f.service, f.suppliedRequest("00000000-0000-4000-8000-000000000921",
				&MediaProcessingRequest{Profile: "speech"}))
			targets := mustMediaTargets(t, f.service)
			require.Len(t, targets, 1)
			require.ErrorIs(t, f.service.failMediaProcessing(t.Context(), targets[0], tc.err), tc.err)
			targets = mustMediaTargets(t, f.service)
			require.Len(t, targets, 1, "the backfill retries the receipt")
		})
	}
}

func TestWatchImportAdmission(t *testing.T) {
	t.Parallel()
	for _, state := range []string{"required", "active", "revoked", "expired", "stale version", "unsupported source"} {
		t.Run(state, func(t *testing.T) {
			f := newMediaStateFixtureWithoutConsent(t)
			node := mustNode(t, f.catalog, f.selector.NodeID)
			if state != "required" {
				plan := mustPlan(t, f.service, f.selector)
				mustServiceConsent(t, f.service, ConsentGrantRequest{Selector: f.selector, PlanFingerprint: plan.Fingerprint})
			}
			switch state {
			case "active", "stale version":
				raw := mediatest.WAV()
				raw[len(raw)-1] = 129
				written := mustWriteBlob(t, f.blobs, bytes.NewReader(raw))
				updated, _ := mustReplace(t, f.catalog, node.ID, node.Revision, written.Hash, written.Size, "audio/wav", processingBlobPhysical(t, written))
				require.NotEqual(t, node.CurrentVersionID, updated.CurrentVersionID)
				if state == "active" {
					node = updated
				}
			case "unsupported source":
				node = storeFile(t, f.catalog, f.blobs, "notes.txt", []byte("synthetic text"), "text/plain")
			case "revoked":
				mustServiceRevoke(t, f.service)
			case "expired":
				mustServiceRevoke(t, f.service)
				authorization := f.service.renditionConsentRequest(f.service.profiles["speech"])
				mustConsent(t, f.catalog, store.ProcessingConsentGrantRequest{
					Principal: authorization.Principal, Scope: authorization.Scope,
					ProfileFingerprint: authorization.ProfileFingerprint, DisclosureFingerprint: authorization.DisclosureFingerprint,
					InputClasses: authorization.InputClasses, RetainedArtifactClasses: authorization.RetainedArtifactClasses,
					ExpiresAt: new(time.Now().Add(-time.Minute)),
				})
				got, err := f.service.RenditionConsentState(t.Context(), "speech")
				require.NoError(t, err)
				require.Equal(t, "expired", got)
			}
			require.NoError(t, f.service.AdmitImportedRendition(t.Context(), node, "speech"))
			claim, queued, err := f.catalog.ClaimNextRenditionJob(t.Context(), "synthetic-worker", time.Now(), time.Minute, nil)
			require.NoError(t, err)
			require.Equal(t, state == "active", queued)
			if queued {
				work, err := f.catalog.RenditionJobWorkByClaim(t.Context(), claim, time.Now())
				require.NoError(t, err)
				require.Equal(t, node.CurrentVersionID, work.Waiter.ContentVersionID)
			}
		})
	}
}

func TestWatchImportMediaAdmission(t *testing.T) {
	t.Parallel()
	video := []string{docling.ASRVideoAdapterContract}
	for _, tc := range []struct {
		name, mime string
		raw        []byte
		contracts  []string
		consent    string
	}{
		{"memo.m4a", "audio/x-m4a", mediatest.M4A("mp4a"), nil, "active"},
		{"memo.wav", "audio/x-wav", mediatest.WAV(), nil, "active"},
		{"phone.mp4", "video/mp4", mediatest.H264AACMP4(), video, "missing"},
		{"phone.mp4", "video/mp4", mediatest.H264AACMP4(), video, "active"},
		{"phone.mp4", "video/mp4", mediatest.H264AACMP4(), video, "revoked"},
	} {
		t.Run(tc.name+"/"+tc.consent, func(t *testing.T) {
			t.Parallel()
			f := newMediaStateFixtureWithoutConsent(t, tc.contracts...)
			node := storeFile(t, f.catalog, f.blobs, tc.name, tc.raw, tc.mime)
			selector := Selector{NodeID: node.ID, ContentVersionID: node.CurrentVersionID, Profile: "speech"}
			plan := mustPlan(t, f.service, selector)
			if tc.consent != "missing" {
				mustServiceConsent(t, f.service, ConsentGrantRequest{Selector: selector, PlanFingerprint: plan.Fingerprint})
			}
			if tc.consent == "revoked" {
				mustServiceRevoke(t, f.service)
			}
			require.NoError(t, f.service.AdmitImportedRendition(t.Context(), node, "speech"))
			claim, queued, err := f.catalog.ClaimNextRenditionJob(t.Context(), "media-state-worker", time.Now(), time.Minute, nil)
			require.NoError(t, err)
			require.Equal(t, tc.consent == "active", queued)
			if !queued {
				return
			}
			work, err := f.catalog.RenditionJobWorkByClaim(t.Context(), claim, time.Now())
			require.NoError(t, err)
			require.Equal(t, node.CurrentVersionID, work.Waiter.ContentVersionID)
			if tc.contracts == nil {
				_, err = f.worker(t).runClaim(t.Context(), claim)
				require.NoError(t, err)
				result, err := f.service.Status(t.Context(), work.Waiter.ID)
				require.NoError(t, err)
				require.Equal(t, "completed", result.State)
			}
		})
	}
}

func TestMP4InspectionContractSelection(t *testing.T) {
	t.Parallel()
	data, err := io.ReadAll(mediatest.SizedMP4Video(64 << 10))
	require.NoError(t, err)
	for _, contract := range []string{docling.ASRVideoAdapterContract, docling.ASRM4AAdapterContract, "rendition-adapter/v1"} {
		t.Run(contract, func(t *testing.T) {
			f := newMediaStateFixtureWithoutConsent(t, contract)
			profile := f.service.profiles["speech"]
			version := store.ContentVersion{Size: int64(len(data)), MimeType: "video/mp4", BlobHash: processingSHA256(data)}
			policy := inspectionPolicy("phone.mp4", version, profile)
			wantVideoAudio := contract == docling.ASRVideoAdapterContract
			require.Equal(t, wantVideoAudio, policy.VideoAudioTrack)
			encoded, err := json.Marshal(policy)
			require.NoError(t, err)
			if wantVideoAudio {
				require.Contains(t, string(encoded), `"video_audio_track":true`)
			} else {
				require.NotContains(t, string(encoded), "video_audio_track")
			}
			// SizedMP4Video carries 10,001 video samples, which exceeds visual
			// inspection's 10,000-sample proof limit but qualifies under v3's
			// streaming sound-track inspection.
			record, err := media.InspectCapability(t.Context(), bytes.NewReader(data), policy)
			require.NoError(t, err)
			require.Equal(t, wantVideoAudio, record.Eligible, record.Reason)
			if wantVideoAudio {
				facts, local := record.UploadCapability().Facts()
				require.True(t, local && facts.VideoAudioTrack)
			}
		})
	}
}

func TestSuppliedCaptionsMP4InspectionIdentity(t *testing.T) {
	t.Parallel()
	f := newPublicationFixture(t)
	name, supplied, err := NewSuppliedCaptionProfile(f.catalog, f.blobs, "operator:synthetic")
	require.NoError(t, err)
	service := mustService(t, ServiceConfig{Catalog: f.catalog, Blobs: f.blobs,
		Gate: newWorkerTestGate(), SpoolDirectory: t.TempDir(), Principal: "operator:synthetic",
		Profiles: map[string]ProfileConfig{name: supplied}})
	data := mediatest.H264AACMP4()
	version := store.ContentVersion{Size: int64(len(data)), MimeType: "video/mp4", BlobHash: processingSHA256(data)}
	policy := inspectionPolicy("phone.mp4", version, service.profiles[name])
	require.False(t, policy.VideoAudioTrack)
	encoded, err := json.Marshal(policy)
	require.NoError(t, err)
	require.NotContains(t, string(encoded), "video_audio_track", "legacy policy bytes must omit the new flag")
	record, err := media.InspectCapability(t.Context(), bytes.NewReader(data), policy)
	require.NoError(t, err)
	require.True(t, record.Eligible, record.Reason)
	require.Positive(t, record.Measurements.Frames, "supplied captions must keep visual inspection")
	facts, local := record.UploadCapability().Facts()
	require.True(t, local)
	require.False(t, facts.VideoAudioTrack)
}

func TestWatchQuickTimeImportAdmission(t *testing.T) {
	t.Parallel()
	for _, disclose := range []bool{false, true} {
		t.Run(fmt.Sprintf("disclose=%t", disclose), func(t *testing.T) {
			f := newMediaStateFixtureWithoutConsent(t, docling.ASRQuickTimeAdapterContract)
			legacy := newMediaStateFixtureWithoutConsent(t, docling.ASRVideoAdapterContract)
			v4 := f.service.profiles["speech"].portable
			v4.Rendition.DiscloseFilename = disclose
			v3 := legacy.service.profiles["speech"].portable
			service := mustService(t, ServiceConfig{
				Catalog: f.catalog, Blobs: f.blobs, Gate: newWorkerTestGate(), SpoolDirectory: t.TempDir(),
				Principal: "operator:synthetic", Scope: "document-processing",
				Profiles: map[string]ProfileConfig{
					"v3": {Profile: v3, RenditionProvider: legacy.provider},
					"v4": {Profile: v4, RenditionProvider: f.provider},
				},
			})
			importFile := func(name, mime string, data []byte) store.Node {
				node := storeFile(t, f.catalog, f.blobs, name, data, mime)
				return node
			}
			grant := func(node store.Node, profile string) {
				selector := Selector{NodeID: node.ID, ContentVersionID: node.CurrentVersionID, Profile: profile}
				plan := mustPlan(t, service, selector)
				require.Empty(t, plan.RenditionIneligibleReason)
				mustServiceConsent(t, service, ConsentGrantRequest{Selector: selector, PlanFingerprint: plan.Fingerprint})
			}

			mp4 := importFile("phone.mp4", "video/mp4", mediatest.H264AACMP4())
			grant(mp4, "v3")
			mov := importFile("phone.mov", "video/quicktime", mediatest.H264AACMOV())
			require.NoError(t, service.AdmitImportedRendition(t.Context(), mov, "v3"))
			require.NoError(t, service.AdmitImportedRendition(t.Context(), mov, "v4"))
			_, queued, err := f.catalog.ClaimNextRenditionJob(t.Context(), "synthetic-worker", time.Now(), time.Minute, nil)
			require.NoError(t, err)
			require.False(t, queued, "the v3 grant cannot authorize MOV under either contract")

			grant(mov, "v4")
			// A trailing free box keeps these bytes, and so the job, distinct from phone.mov.
			wrong := importFile("wrong.mp4", "video/quicktime", append(mediatest.H264AACMOV(), 0, 0, 0, 8, 'f', 'r', 'e', 'e'))
			plan := mustPlan(t, service, Selector{NodeID: wrong.ID, ContentVersionID: wrong.CurrentVersionID, Profile: "v4"})
			if disclose {
				// The provider would see the .mp4 name, so the suffix check refuses it as MP4's does.
				require.Equal(t, string(media.CapabilityReasonMalformed), plan.RenditionIneligibleReason)
			} else {
				// The provider sees only document.mov and the QuickTime bytes.
				require.Empty(t, plan.RenditionIneligibleReason)
			}
			require.NoError(t, service.AdmitImportedRendition(t.Context(), wrong, "v4"))
			claim, queued, err := f.catalog.ClaimNextRenditionJob(t.Context(), "synthetic-worker", time.Now(), time.Minute, nil)
			require.NoError(t, err)
			require.Equal(t, !disclose, queued, "the v4 grant covers the profile, so only the suffix check refuses")
			if queued {
				work, err := f.catalog.RenditionJobWorkByClaim(t.Context(), claim, time.Now())
				require.NoError(t, err)
				require.Equal(t, wrong.CurrentVersionID, work.Waiter.ContentVersionID)
			}

			require.NoError(t, service.AdmitImportedRendition(t.Context(), mov, "v4"))
			claim, queued, err = f.catalog.ClaimNextRenditionJob(t.Context(), "synthetic-worker", time.Now(), time.Minute, nil)
			require.NoError(t, err)
			require.True(t, queued)
			work, err := f.catalog.RenditionJobWorkByClaim(t.Context(), claim, time.Now())
			require.NoError(t, err)
			require.Equal(t, mov.CurrentVersionID, work.Waiter.ContentVersionID)
		})
	}
}

func TestV3InspectionPolicyFingerprints(t *testing.T) {
	t.Parallel()
	data := []byte("synthetic policy identity source")
	profile := configuredProfile{
		portable: document.ProcessingProfileV1{Rendition: &document.RenditionBindingV1{
			AdapterContract: docling.ASRVideoAdapterContract, DisclosureFingerprint: strings.Repeat("3", 64),
			MaxDocumentBytes: 1 << 20, MaxUnits: 100,
		}},
		record:   store.ProcessingProfileRecord{Fingerprint: strings.Repeat("2", 64)},
		provider: &workerProvider{descriptor: document.RenditionDescriptor{Fingerprint: strings.Repeat("1", 64)}},
	}
	for _, tc := range []struct{ name, mime, fingerprint string }{
		{"phone.wav", "audio/wav", "09fe4b44b4a0d47b1246b5c328b3423ddceb9ca1ba2f5ff09b60bc35f9483219"},
		{"phone.mp3", "audio/mpeg", "8e174c16775e142ed798526e60765c1c682edb5f652e9653b13a6dc1bc402693"},
		{"phone.m4a", "audio/mp4", "97b6cb5f29f3fad7caf1b930a8f8437a0116eec339550ac6154f85edd899e9a3"},
		{"phone.mp4", "video/mp4", "910e30e4a37650af43d0bd6c0385fe6f1385ba2979f235e2af73b3c38e01645e"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			version := store.ContentVersion{MimeType: tc.mime, BlobHash: processingSHA256(data), Size: int64(len(data))}
			policy := inspectionPolicy(tc.name, version, profile)
			record, err := media.InspectCapability(t.Context(), bytes.NewReader(data), policy)
			require.NoError(t, err)
			require.Equal(t, tc.fingerprint, record.PolicyFingerprint)
		})
	}
}
