package processing

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
)

var ErrMediaProcessingUnsupported = errors.New("media processing is unsupported")

// Aggregate job states that decide a media operation's outcome.
const statusFailed, statusAbandoned, statusCompleted, statusPartial, statusQueued = "failed", "abandoned", "completed", "partial", "queued"

func (service *Service) mediaProcessingProfile(name string) (configuredProfile, error) {
	profile, ok := service.profiles[name]
	if !ok {
		return configuredProfile{}, ErrProfileNotConfigured
	}
	if profile.portable.Rendition == nil {
		return configuredProfile{}, fmt.Errorf("%w: a rendition profile is required", ErrMediaProcessingUnsupported)
	}
	return profile, nil
}

func mediaProcessingRequested(processing *MediaProcessingRequest) bool {
	return processing != nil && processing.Profile != ""
}

// RenditionRuntimes exposes the service-owned registry to the daemon's
// supervised worker. The service and worker must execute the same admitted
// provider profiles.
func (service *Service) RenditionRuntimes() *RenditionRuntimeRegistry {
	if service == nil {
		return nil
	}
	return service.renditions
}

// EmbeddingRuntimes exposes the service-owned registry to an embedded vault's
// supervised worker. Admission and restart execution use the same profiles.
func (service *Service) EmbeddingRuntimes() *EmbeddingRuntimeRegistry {
	if service == nil {
		return nil
	}
	return service.embeddings
}

func validateMediaProcessing(processing *MediaProcessingRequest) error {
	if processing == nil {
		return nil
	}
	if processing.Profile == "" {
		return errors.New("processing profile is required for an explicit request")
	}
	if len(processing.Profile) > 128 || len(processing.SuppliedInputID) > 128 {
		return errors.New("processing selection exceeds bounds")
	}
	return nil
}

type mediaSourceBinding struct {
	sourceID, sourceVersionID string
}

// EnqueueAuthorized validates one exact current plan and an existing consent
// grant, then durably admits rendition work without running a provider or
// waiting for worker completion.
func (service *Service) EnqueueAuthorized(
	ctx context.Context,
	selector Selector,
	source mediaSourceBinding,
	planFingerprint string,
	authorization processingstore.ProviderOperationAuthorizationRequest,
	suppliedInputID string,
) (Job, error) {
	node, version, _, err := service.resolve(ctx, selector)
	if err != nil {
		return Job{}, err
	}
	profile, err := service.mediaProcessingProfile(selector.Profile)
	if err != nil {
		return Job{}, err
	}
	plan, err := service.planForSource(ctx, selector, node, version, profile)
	if err != nil {
		return Job{}, err
	}
	if planFingerprint == "" || planFingerprint != plan.Fingerprint {
		return Job{}, ErrPlanChanged
	}
	want := service.renditionConsentRequest(profile)
	if !sameMediaAuthorization(authorization, want) {
		return Job{}, ErrPlanChanged
	}
	if authorization.PriorAuthorization == nil {
		if _, err := service.catalog.AuthorizeProviderOperation(ctx, authorization); err != nil {
			return Job{}, processingConsentBoundaryError(err)
		}
	}
	inputBinding, err := service.resolveMediaInputBinding(ctx, selector.Profile, version.BlobHash,
		source, suppliedInputID)
	if err != nil {
		return Job{}, err
	}
	job, waiter, err := service.enqueuePreparedRendition(ctx, node, version, profile, authorization, inputBinding,
		authorization.PriorAuthorization != nil, false, nil)
	if err != nil {
		return Job{}, processingConsentBoundaryError(err)
	}
	return Job{ID: waiter.ID, RenditionJobID: job.ID, AttachmentID: waiter.AttachmentID,
		EmbeddingJobIDs: []string{}, ProfileFingerprint: profile.record.Fingerprint,
		ContentVersionID: version.ID}, nil
}

func (service *Service) enqueueRendition(
	ctx context.Context,
	node corestore.Node,
	version corestore.ContentVersion,
	profile configuredProfile,
	authorization processingstore.ProviderOperationAuthorizationRequest,
	inputBinding string,
) (processingstore.RenditionJob, processingstore.RenditionJobWaiter, error) {
	return service.enqueuePreparedRendition(ctx, node, version, profile, authorization, inputBinding, false, false, nil)
}

func (service *Service) enqueuePreparedRendition(
	ctx context.Context,
	node corestore.Node,
	version corestore.ContentVersion,
	profile configuredProfile,
	authorization processingstore.ProviderOperationAuthorizationRequest,
	inputBinding string,
	explicitStart, retryUnknown bool,
	prior *preparedRendition,
) (processingstore.RenditionJob, processingstore.RenditionJobWaiter, error) {
	prepared, err := service.prepareExecutableRendition(ctx, node, version, profile, inputBinding, prior)
	if err != nil {
		return processingstore.RenditionJob{}, processingstore.RenditionJobWaiter{}, err
	}
	if explicitStart && profile.portable.Rendition.AdapterContract == document.PDFPagesAdapterContract {
		builds, err := service.catalog.PDFTextCandidates(ctx, []string{version.ID}, profile.record.Fingerprint)
		var pages []int
		if id := builds[version.ID]; err == nil && id != "" {
			pages, err = service.pdfOmittedPages(ctx, id, "page_unreadable")
		}
		if err != nil {
			return processingstore.RenditionJob{}, processingstore.RenditionJobWaiter{}, err
		}
		if len(pages) > 0 {
			prepared.identity.Upload.Rereads = builds[version.ID]
		}
	}
	var job processingstore.RenditionJob
	var waiter processingstore.RenditionJobWaiter
	err = service.gate.MutateContext(ctx, func() error {
		var enqueueErr error
		job, waiter, enqueueErr = service.catalog.EnqueueRenditionJob(ctx, processingstore.RenditionJobRequest{
			ContentVersionID: version.ID, Profile: profile.record,
			CapturedArtifactPolicy: prepared.capturedPolicy, ExecutionIdentity: prepared.identity,
			Authorization: authorization, ExplicitStart: explicitStart, RetryUnknownOutcome: retryUnknown,
		})
		return enqueueErr
	})
	return job, waiter, stillConverting(err)
}

// stillConverting reports another profile's unfinished conversion as the
// provider not being ready, which callers retry.
func stillConverting(err error) error {
	if errors.Is(err, processingstore.ErrRenditionJobUnfinished) {
		return runtimeUnavailable(processingstore.ErrRenditionJobUnfinished)
	}
	return err
}

func (service *Service) resolveMediaInputBinding(
	ctx context.Context, profile, sourceSHA256 string, source mediaSourceBinding, inputID string,
) (string, error) {
	kind, supplied := suppliedInputKind(profile)
	if !supplied {
		if inputID != "" {
			return "", ErrPlanChanged
		}
		return "", nil
	}
	if source.sourceID == "" {
		return "", corestore.ErrNotFound
	}
	var input processingstore.SuppliedTranscriptInput
	var err error
	if source.sourceVersionID != "" {
		input, err = service.catalog.SuppliedTranscriptForSourceVersion(
			ctx, service.principal, kind, source.sourceID, source.sourceVersionID, inputID)
	} else {
		input, err = service.catalog.SuppliedTranscriptForSourceID(
			ctx, service.principal, kind, source.sourceID, sourceSHA256, inputID)
	}
	if err != nil {
		return "", err
	}
	return input.InputID, nil
}

// completeMediaAdmission binds the rendition job for a processing receipt
// whose admission committed without one. Other receipts return unchanged.
func (service *Service) completeMediaAdmission(
	ctx context.Context, stored processingstore.MediaPublicationReceipt,
) (processingstore.MediaPublicationReceipt, error) {
	if stored.ProcessingProfile == "" || stored.JobID != "" || stored.OperationState != "queued" {
		return stored, nil
	}
	selector := Selector{NodeID: stored.ProcessingNodeID, ContentVersionID: stored.ContentVersionID,
		Profile: stored.ProcessingProfile}
	source := mediaSourceBinding{sourceID: stored.SourceID, sourceVersionID: stored.SourceVersionID}
	plan, err := service.Plan(ctx, selector)
	if err != nil {
		return processingstore.MediaPublicationReceipt{}, errors.Join(err, service.failMediaProcessing(ctx, stored, err))
	}
	job, err := service.EnqueueAuthorized(ctx, selector, source, plan.Fingerprint,
		stored.ProcessingAuthorization, stored.SuppliedInputID)
	if err != nil {
		return processingstore.MediaPublicationReceipt{}, errors.Join(err, service.failMediaProcessing(ctx, stored, err))
	}
	return service.recordMediaProcessingJob(ctx, stored, job.ID)
}

// mediaOperationState derives a queued processing receipt's state from the
// rendition waiter it binds: queued until the provider phase starts, running
// until the outcome, and failed once the job is given up. Terminal outcomes are
// recorded once by the backfill, and a receipt without a job reports what
// admission stored.
func (service *Service) mediaOperationState(
	ctx context.Context, stored processingstore.MediaPublicationReceipt,
) (processingstore.MediaPublicationReceipt, error) {
	if stored.ProcessingProfile == "" || stored.JobID == "" || stored.OperationState != "queued" {
		return stored, nil
	}
	derived := stored
	derived.OperationState, derived.CoverageState = processingstore.MediaOperationFailed, "unavailable"
	status, err := service.Status(ctx, stored.JobID)
	switch {
	case errors.Is(err, corestore.ErrNotFound):
		// Purge and version delete remove waiters; in-flight work then fails.
		return derived, nil
	case err != nil:
		return processingstore.MediaPublicationReceipt{}, err
	}
	switch {
	case status.State == statusCompleted || status.State == statusPartial || (service.meaningOff && status.Phase == phaseEmbedding):
		// The backfill fails a receipt whose profile changed after admission.
		profile, ok := service.profiles[stored.ProcessingProfile]
		if !ok || profile.record.Fingerprint != stored.ProcessingProfileFingerprint {
			return derived, nil
		}
		// While search is off, report the transcript without finishing the stored receipt.
		if len(profile.portable.Embeddings) == 0 || service.meaningOff {
			derived.OperationState, derived.CoverageState = "succeeded", "transcribed"
			return derived, nil
		}
		derived.OperationState, derived.CoverageState = "running", "pending"
		return derived, nil
	case status.State == statusFailed || status.State == statusAbandoned || status.State == string(processingstore.RenditionJobOperatorRequired):
		// Backfill records embedding outcomes because it can reopen abandoned or authorization-failed jobs.
		if status.Phase == phaseEmbedding {
			derived.OperationState, derived.CoverageState = "running", "pending"
		}
		return derived, nil
	}
	current, err := service.admittedByCurrentIncarnation(ctx, stored.JobID)
	if err != nil {
		return processingstore.MediaPublicationReceipt{}, err
	}
	if current {
		derived.OperationState, derived.CoverageState = "running", "pending"
		if status.Phase == string(processingstore.RenditionPhaseQueued) {
			derived.OperationState = "queued"
		}
	}
	return derived, nil
}

// admittedByCurrentIncarnation reports whether the job's waiter holds authority
// from the current processing incarnation. Restore grants no provider
// authority, so unfinished work admitted by an earlier incarnation cannot finish.
func (service *Service) admittedByCurrentIncarnation(ctx context.Context, jobID string) (bool, error) {
	waiter, err := service.catalog.RenditionJobWaiterByID(ctx, jobID)
	if err != nil {
		return false, err
	}
	incarnation, err := service.catalog.CurrentProcessingIncarnation(ctx)
	if err != nil {
		return false, err
	}
	return waiter.AuthorizationIncarnationID == incarnation.ID, nil
}

// MediaProcessingTargets lists this principal's queued processing receipts.
func (service *Service) MediaProcessingTargets(
	ctx context.Context, after string, limit int,
) ([]processingstore.MediaPublicationReceipt, error) {
	for {
		page, err := service.catalog.MediaProcessingContinuations(ctx, service.principal, after, limit)
		if err != nil || !service.meaningOff || len(page) == 0 {
			return page, err
		}
		after = page[len(page)-1].OperationID
		// Leave transcribed recordings queued for Turn on, even across a full page.
		page = slices.DeleteFunc(page, func(receipt processingstore.MediaPublicationReceipt) bool {
			if receipt.JobID == "" || len(service.profiles[receipt.ProcessingProfile].portable.Embeddings) == 0 {
				return false
			}
			state, err := service.mediaOperationState(ctx, receipt)
			return err == nil && state.OperationState == "succeeded"
		})
		if len(page) != 0 {
			return page, nil
		}
	}
}

// ContinueMediaProcessing finishes interrupted admission, runs the embeddings a
// completed media rendition needs, and records the terminal outcome.
func (service *Service) ContinueMediaProcessing(ctx context.Context, continuation processingstore.MediaPublicationReceipt) error {
	profile, err := service.mediaProcessingProfile(continuation.ProcessingProfile)
	if err != nil {
		return service.failMediaProcessing(ctx, continuation, err)
	}
	want := service.renditionConsentRequest(profile)
	if continuation.ProcessingPrincipal != service.principal ||
		continuation.ProcessingScope != service.scope ||
		continuation.ProcessingProfileFingerprint != profile.record.Fingerprint ||
		!sameMediaAuthorization(continuation.ProcessingAuthorization, want) ||
		continuation.ProcessingAuthorization.PriorAuthorization == nil {
		return service.failMediaProcessing(ctx, continuation, ErrPlanChanged)
	}
	version, err := service.catalog.ContentVersionByID(ctx, continuation.ContentVersionID)
	if err != nil {
		return service.failMediaProcessing(ctx, continuation, err)
	}
	// Admission and embedding work need available input; the worker owns other rendition outcomes.
	if continuation.JobID == "" || len(profile.portable.Embeddings) != 0 {
		source := mediaSourceBinding{sourceID: continuation.SourceID, sourceVersionID: continuation.SourceVersionID}
		if _, err := service.resolveMediaInputBinding(ctx, continuation.ProcessingProfile,
			version.BlobHash, source, continuation.SuppliedInputID); err != nil {
			return service.failMediaProcessing(ctx, continuation, err)
		}
	}
	if continuation.JobID == "" {
		_, err = service.completeMediaAdmission(ctx, continuation)
		return err
	}
	status, err := service.Status(ctx, continuation.JobID)
	if err != nil {
		return service.failMediaProcessing(ctx, continuation, err)
	}
	switch {
	case status.State == "retry_wait" && status.FailureCode == string(processingstore.EmbeddingFailureProviderUnavailable):
		if _, err := service.runEmbeddings(ctx, version, profile, continuation.ProcessingPrincipal,
			continuation.ProcessingScope, continuation.ProcessingAuthorization.PriorAuthorization.GrantID,
			nil, processingRunOptions{missingOnly: true}); err != nil {
			if ctx.Err() != nil && !isEmbeddingConsentFailure(err) {
				return err
			}
			return service.failMediaProcessing(ctx, continuation, err)
		}
		return errEmbeddingProviderWaiting
	case status.State == statusCompleted || status.Phase == phaseEmbedding:
		if len(profile.portable.Embeddings) != 0 {
			if service.meaningOff {
				return errEmbeddingProviderWaiting
			}
			if _, runErr := service.runEmbeddings(ctx, version, profile,
				continuation.ProcessingPrincipal, continuation.ProcessingScope,
				continuation.ProcessingAuthorization.PriorAuthorization.GrantID, nil, processingRunOptions{}); runErr != nil {
				// Consent denial is a job outcome; other errors during shutdown are not.
				if ctx.Err() != nil && !isEmbeddingConsentFailure(runErr) {
					return runErr
				}
				return service.failMediaProcessing(ctx, continuation, runErr)
			}
			status, err = service.Status(ctx, continuation.JobID)
			if err != nil {
				return service.failMediaProcessing(ctx, continuation, err)
			}
			switch status.State {
			case statusFailed, statusAbandoned:
				return service.failMediaProcessing(ctx, continuation, ErrRenditionFailed)
			case statusCompleted, statusPartial:
			default:
				return nil
			}
		}
		return service.mediaMutation(context.WithoutCancel(ctx), func() error {
			_, updateErr := service.catalog.FinishMediaProcessing(context.WithoutCancel(ctx),
				continuation.OperationID, continuation.ProcessingPrincipal, true)
			return updateErr
		})
	case status.State == statusFailed || status.State == statusAbandoned ||
		status.State == string(processingstore.RenditionJobOperatorRequired):
		return service.failMediaProcessing(ctx, continuation, ErrRenditionFailed)
	default:
		current, err := service.admittedByCurrentIncarnation(ctx, continuation.JobID)
		if err != nil {
			return service.failMediaProcessing(ctx, continuation, err)
		}
		if !current {
			return service.failMediaProcessing(ctx, continuation, ErrRenditionFailed)
		}
		return nil
	}
}

func sameMediaAuthorization(got, want processingstore.ProviderOperationAuthorizationRequest) bool {
	return got.Principal == want.Principal && got.Scope == want.Scope &&
		got.ProfileFingerprint == want.ProfileFingerprint &&
		got.DisclosureFingerprint == want.DisclosureFingerprint &&
		slices.Equal(got.InputClasses, want.InputClasses) &&
		slices.Equal(got.RetainedArtifactClasses, want.RetainedArtifactClasses)
}

func (service *Service) recordMediaProcessingJob(
	ctx context.Context, receipt processingstore.MediaPublicationReceipt, jobID string,
) (processingstore.MediaPublicationReceipt, error) {
	ctx = context.WithoutCancel(ctx)
	var stored processingstore.MediaPublicationReceipt
	err := service.mediaMutation(ctx, func() error {
		var err error
		stored, err = service.catalog.SetMediaProcessingJob(ctx, receipt.OperationID, receipt.ProcessingPrincipal, jobID)
		return err
	})
	return stored, err
}

func (service *Service) mediaProcessingRetryable(err error) bool {
	return service.catalog.RenditionJobErrorRetryable(err) || errors.Is(err, processingstore.ErrRenditionJobUnfinished) ||
		errors.Is(err, ErrEmbeddingPersistence) || errors.Is(err, ErrEmbeddingAuthorizationHeld)
}

func (service *Service) failMediaProcessing(
	ctx context.Context, continuation processingstore.MediaPublicationReceipt, cause error,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if service.mediaProcessingRetryable(cause) {
		return cause
	}
	return service.mediaMutation(context.WithoutCancel(ctx), func() error {
		_, updateErr := service.catalog.FailMediaProcessing(context.WithoutCancel(ctx),
			continuation.OperationID, continuation.ProcessingPrincipal)
		return updateErr
	})
}
