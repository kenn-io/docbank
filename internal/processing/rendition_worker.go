package processing

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cenkalti/backoff/v7"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/vision"
	"go.kenn.io/docbank/internal/canonical"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/jobs"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
)

// RenditionRuntime prepares the local sealed upload and exact provider
// authorization for a claimed immutable work item. Prepare must not perform
// provider egress; the worker's consent fence is deliberately later.
type RenditionRuntime interface {
	Prepare(
		ctx context.Context, work processingstore.RenditionJobWork, now time.Time,
	) (RenditionExecution, error)
}

// RenditionResumeRuntime reconstructs only a provider client for an already
// sealed durable operation. It must not reopen or read source bytes.
type RenditionResumeRuntime interface {
	ResumeProvider(
		ctx context.Context, work processingstore.RenditionJobWork,
		snapshot document.RenditionExecutionSnapshotV1,
	) (document.RenditionProvider, error)
}

// ErrRenditionRuntimeUnavailable means no process-local adapter is registered
// for the immutable descriptor. It is safe to retry because Prepare performs
// no provider egress.
var ErrRenditionRuntimeUnavailable = errors.New("rendition runtime is unavailable")

// ErrRenditionRuntimeStale means registration is complete and the immutable
// descriptor no longer has a configured runtime.
var ErrRenditionRuntimeStale = errors.New("rendition runtime is no longer configured")

// RenditionRuntimeRegistry resolves immutable descriptor fingerprints without
// adding provider enumerations or provider-specific state to SQLite.
type RenditionRuntimeRegistry struct {
	ScanReader string // Descriptor fingerprint set at startup for a dedicated PDF reader.
	mu         sync.RWMutex
	runtimes   map[string]RenditionRuntime
	ready      chan struct{}
	sealed     bool
	others     processingstore.RenditionServers // descriptors of the service this one runs beside
}

// NewRenditionRuntimeRegistry returns an empty process-local registry.
func NewRenditionRuntimeRegistry() *RenditionRuntimeRegistry {
	return &RenditionRuntimeRegistry{
		runtimes: make(map[string]RenditionRuntime), ready: make(chan struct{}), others: processingstore.RenditionServers{},
	}
}

// Ready reports whether at least one executable provider adapter is bound.
// A daemon must not claim restored work while the registry is empty.
func (registry *RenditionRuntimeRegistry) Ready() bool {
	if registry == nil {
		return false
	}
	registry.mu.RLock()
	defer registry.mu.RUnlock()
	return len(registry.runtimes) != 0
}

// WaitReady blocks worker admission until at least one executable provider is
// registered. The channel stays closed after first registration, so adapters
// may be wired before or after the worker starts without a one-shot race.
func (registry *RenditionRuntimeRegistry) WaitReady(ctx context.Context) error {
	if registry == nil {
		return ErrRenditionRuntimeUnavailable
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-registry.ready:
		return nil
	}
}

// Register binds one descriptor fingerprint once for this daemon lifecycle.
func (registry *RenditionRuntimeRegistry) Register(
	descriptorFingerprint string, runtime RenditionRuntime,
) error {
	if registry == nil || renditionInterfaceNil(runtime) {
		return errors.New("rendition runtime registration is invalid")
	}
	if !canonical.IsSHA256Hex(descriptorFingerprint) {
		return errors.New("rendition runtime descriptor fingerprint is invalid")
	}
	registry.mu.Lock()
	defer registry.mu.Unlock()
	if registry.sealed {
		return errors.New("rendition runtime registration is sealed")
	}
	if _, exists := registry.runtimes[descriptorFingerprint]; exists {
		return errors.New("rendition runtime descriptor is already registered")
	}
	first := len(registry.runtimes) == 0
	registry.runtimes[descriptorFingerprint] = runtime
	if first {
		close(registry.ready)
	}
	return nil
}

// Seal ends registration for a fixed configuration. Missing descriptors are
// stale after this point, rather than awaiting a later registration.
func (registry *RenditionRuntimeRegistry) Seal() {
	registry.mu.Lock()
	defer registry.mu.Unlock()
	registry.sealed = true
}

func (registry *RenditionRuntimeRegistry) lookup(fingerprint string) (RenditionRuntime, error) {
	if registry == nil {
		return nil, ErrRenditionRuntimeUnavailable
	}
	registry.mu.RLock()
	defer registry.mu.RUnlock()
	if runtime := registry.runtimes[fingerprint]; runtime != nil {
		return runtime, nil
	}
	if registry.sealed {
		return nil, ErrRenditionRuntimeStale
	}
	return nil, ErrRenditionRuntimeUnavailable
}

// renditionRegistryBeside returns an empty registry that also knows live's
// descriptors, so a service with its own profiles waits for live's recordings.
func renditionRegistryBeside(live *Service) *RenditionRuntimeRegistry {
	registry := NewRenditionRuntimeRegistry()
	if live != nil {
		registry.others = live.renditions.servers()
	}
	return registry
}

// servers lists the descriptors configured profiles use.
func (registry *RenditionRuntimeRegistry) servers() processingstore.RenditionServers {
	registry.mu.RLock()
	defer registry.mu.RUnlock()
	servers := maps.Clone(registry.others)
	for fingerprint := range registry.runtimes {
		servers[fingerprint] = true
	}
	return servers
}

// Prepare dispatches to the exact registered descriptor runtime.
func (registry *RenditionRuntimeRegistry) Prepare(
	ctx context.Context, work processingstore.RenditionJobWork, now time.Time,
) (RenditionExecution, error) {
	if registry == nil {
		return RenditionExecution{}, ErrRenditionRuntimeUnavailable
	}
	var profile document.ProcessingProfileV1
	if err := json.Unmarshal(
		work.Profile.CanonicalProfile, &profile, json.RejectUnknownMembers(true)); err != nil ||
		profile.Rendition == nil {
		return RenditionExecution{}, errors.New("rendition runtime profile is invalid")
	}
	runtime, err := registry.lookup(profile.Rendition.Descriptor.Fingerprint)
	if err != nil {
		return RenditionExecution{}, err
	}
	return runtime.Prepare(ctx, work, now)
}

// ResumeProvider dispatches without calling Prepare or reopening the source.
func (registry *RenditionRuntimeRegistry) ResumeProvider(
	ctx context.Context, work processingstore.RenditionJobWork,
	snapshot document.RenditionExecutionSnapshotV1,
) (document.RenditionProvider, error) {
	runtime, err := registry.lookup(snapshot.Identity.Authorization.DescriptorFingerprint)
	if err != nil {
		return nil, err
	}
	resumable, ok := runtime.(RenditionResumeRuntime)
	if !ok || renditionInterfaceNil(resumable) {
		return nil, ErrRenditionRuntimeUnavailable
	}
	return resumable.ResumeProvider(ctx, work, snapshot)
}

// RenditionExecution contains transient provider inputs plus the executable
// normalization policy pinned by the processing profile.
type RenditionExecution struct {
	Provider        document.RenditionProvider
	Upload          document.AuthorizedUpload
	Authorization   document.RenditionAuthorization
	EvidencePolicy  document.EvidencePolicy
	RenditionPolicy document.RenditionPolicy
	providerFailed  func()
}

// RenditionMutationGate is the daemon-wide admission boundary shared by HTTP
// mutations, backup/restore, maintenance, and background processing.
type RenditionMutationGate interface {
	MutateContext(ctx context.Context, fn func() error) error
}

type renditionWorkerCatalog interface {
	BeginPDFPageEgress(ctx context.Context, prior processingstore.ProviderOperationAuthorization) (*processingstore.ProviderEgressFence, error)
	ClaimNextRenditionJob(ctx context.Context, owner string, at time.Time, lease time.Duration,
		servers processingstore.RenditionServers, skipDescriptor string) (
		processingstore.RenditionJobClaim, bool, error)
	RenditionJobWorkByClaim(ctx context.Context, claim processingstore.RenditionJobClaim, at time.Time) (
		processingstore.RenditionJobWork, error)
	RenewRenditionJobClaim(ctx context.Context, claim processingstore.RenditionJobClaim,
		at time.Time, lease time.Duration) (
		processingstore.RenditionJobClaim, error)
	BeginRenditionProviderEgress(ctx context.Context, claim processingstore.RenditionJobClaim, waiterID string,
		at time.Time, snapshots ...document.RenditionExecutionSnapshotV1) (
		processingstore.ProviderOperationAuthorization, *processingstore.ProviderEgressFence, error)
	CheckpointRenditionProvider(ctx context.Context, claim processingstore.RenditionJobClaim,
		handle string, at time.Time) error
	RequeueRenditionJob(ctx context.Context, claim processingstore.RenditionJobClaim, at time.Time) error
	MarkRenditionJobRetry(ctx context.Context, claim processingstore.RenditionJobClaim,
		failure processingstore.RenditionFailureCode, at, availableAt time.Time) error
	MarkRenditionJobOperatorRequired(ctx context.Context, claim processingstore.RenditionJobClaim,
		at time.Time) error
	MarkRenditionJobFailed(ctx context.Context, claim processingstore.RenditionJobClaim,
		failure processingstore.RenditionFailureCode, at time.Time) error
	MarkRenditionJobTooLong(ctx context.Context, claim processingstore.RenditionJobClaim,
		characters, limit int, at time.Time) error
	RecordRenditionBlob(ctx context.Context, hash string, size int64,
		physical corestore.BlobPhysical) error
	StageRenditionJobBuild(ctx context.Context, claim processingstore.RenditionJobClaim,
		build processingstore.RenditionBuildRecord, at time.Time) error
	PublishRenditionJob(ctx context.Context, claim processingstore.RenditionJobClaim, at time.Time) (
		processingstore.RenditionJobPublication, error)
	PublishPhotoDescription(ctx context.Context, claim processingstore.RenditionJobClaim,
		result *document.RenditionResult, at time.Time) (processingstore.RenditionJobPublication, error)
	RenditionJobErrorRetryable(err error) bool
}

type targetedRenditionWorkerCatalog interface {
	ClaimRenditionJob(ctx context.Context, jobID, owner string, at time.Time,
		lease time.Duration, servers processingstore.RenditionServers) (processingstore.RenditionJobClaim, error)
}

// RenditionWorkerConfig binds the provider-neutral state machine to one vault.
type RenditionWorkerConfig struct {
	Catalog        renditionWorkerCatalog
	Blobs          renditionBlobWriter
	Runtime        RenditionRuntime
	Gate           RenditionMutationGate
	Owner          string
	SkipDescriptor string
	LeaseDuration  time.Duration
	IdleDelay      time.Duration
	Wake           <-chan struct{}
	Clock          func() time.Time
	// Logger receives one warning for each conversion that fails for good.
	Logger *slog.Logger
}

// RenditionWorker claims, resumes, validates, stages, and publishes shared
// rendition builds without exposing provider data through status or logs.
type RenditionWorker struct {
	catalog        renditionWorkerCatalog
	blobs          renditionBlobWriter
	runtime        RenditionRuntime
	gate           RenditionMutationGate
	owner          string
	skipDescriptor string
	leaseDuration  time.Duration
	idleDelay      time.Duration
	wake           <-chan struct{}
	clock          func() time.Time
	logger         *slog.Logger
}

type renditionWorkerFatalError struct{ cause error }
type renditionWorkerRetryableError struct{ cause error }
type renditionArtifactCatalogError struct{ error }

var errRenditionLeaseStopped = errors.New("rendition lease heartbeat stopped")

func (err *renditionWorkerFatalError) Error() string     { return err.cause.Error() }
func (err *renditionWorkerFatalError) Unwrap() error     { return err.cause }
func (err *renditionWorkerRetryableError) Error() string { return err.cause.Error() }
func (err *renditionWorkerRetryableError) Unwrap() error { return err.cause }
func (err *renditionArtifactCatalogError) Unwrap() error { return err.error }

func renditionWorkerFatal(err error) error {
	if err == nil {
		return nil
	}
	if _, ok := errors.AsType[*renditionWorkerFatalError](err); ok {
		return err
	}
	return &renditionWorkerFatalError{cause: err}
}

func isRenditionWorkerFatal(err error) bool {
	var fatal *renditionWorkerFatalError
	return errors.As(err, &fatal)
}

func isRenditionWorkerRetryable(err error) bool {
	var retryable *renditionWorkerRetryableError
	return errors.As(err, &retryable)
}

// NewRenditionWorker validates the complete durable worker boundary.
func NewRenditionWorker(config RenditionWorkerConfig) (*RenditionWorker, error) {
	if renditionInterfaceNil(config.Catalog) || renditionInterfaceNil(config.Blobs) ||
		renditionInterfaceNil(config.Runtime) || renditionInterfaceNil(config.Gate) {
		return nil, errors.New("rendition worker requires catalog, blob store, runtime, and operation gate")
	}
	if config.Owner == "" || len(config.Owner) > 128 {
		return nil, errors.New("rendition worker owner is invalid")
	}
	if config.LeaseDuration < 3*time.Second || config.LeaseDuration > time.Hour {
		return nil, errors.New("rendition worker lease must be between three seconds and one hour")
	}
	if config.IdleDelay <= 0 || config.IdleDelay > time.Minute {
		return nil, errors.New("rendition worker idle delay must be positive and at most one minute")
	}
	if config.Clock == nil {
		config.Clock = func() time.Time { return corestore.Now().UTC() }
	}
	return &RenditionWorker{
		catalog: config.Catalog, blobs: config.Blobs, runtime: config.Runtime,
		gate:  config.Gate,
		owner: config.Owner, skipDescriptor: config.SkipDescriptor, leaseDuration: config.LeaseDuration,
		wake: config.Wake, idleDelay: config.IdleDelay, clock: config.Clock, logger: config.Logger,
	}, nil
}

// Run processes durable jobs until cancellation. A quiet queue is expected,
// so the supervisor entry remains running rather than completing spuriously.
func (worker *RenditionWorker) Run(ctx context.Context) error {
	jobs.ReportBusy(ctx, false)
	if worker == nil {
		return errors.New("rendition worker is nil")
	}
	if admission, ok := worker.runtime.(interface {
		WaitReady(ctx context.Context) error
	}); ok {
		if err := admission.WaitReady(ctx); err != nil {
			return err
		}
	}
	// found records whether any build since the last idle wait ran.
	found := false
	initialDelay := min(worker.idleDelay, 250*time.Millisecond)
	delay := initialDelay
	claimFailed := false
	for {
		processed, err := worker.RunOne(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if errors.Is(err, processingstore.ErrRenditionJobFenced) {
				continue
			}
			if isRenditionWorkerFatal(err) {
				return err
			}
			claimFailed = claimFailed || processed
			if err := waitRetry(ctx, err, &delay); err != nil {
				return err
			}
			continue
		}
		if processed || !claimFailed {
			jobs.ReportError(ctx, nil)
			delay = initialDelay
		}
		if processed {
			claimFailed = false
			found = true
			continue
		}
		if err := jobs.IdleUntil(ctx, worker.idleDelay, found, worker.wake).Err; err != nil {
			return err
		}
		found = false
	}
}

// RunOne processes at most one ready shared build.
func (worker *RenditionWorker) RunOne(ctx context.Context) (
	processed bool, retErr error,
) {
	if worker == nil {
		return false, errors.New("rendition worker is nil")
	}
	processed, err := worker.runOne(ctx)
	if err != nil && ctx.Err() == nil && !errors.Is(err, processingstore.ErrRenditionJobFenced) &&
		!isRenditionWorkerFatal(err) && !isRenditionWorkerRetryable(err) {
		err = renditionWorkerFatal(err)
	}
	return processed, err
}

// RunJob claims and processes one exact ready shared build. It is used by
// request/response surfaces that must not consume unrelated queued work.
// A job with a held lease is not ready and returns processed=false, with
// store.ErrRenditionJobTranscriptionOverdue when it waits behind an overdue
// transcription.
func (worker *RenditionWorker) RunJob(ctx context.Context, jobID string) (
	processed bool, retErr error,
) {
	if worker == nil {
		return false, errors.New("rendition worker is nil")
	}
	target, ok := worker.catalog.(targetedRenditionWorkerCatalog)
	if !ok {
		return false, errors.New("rendition catalog does not support targeted claims")
	}
	var claim processingstore.RenditionJobClaim
	err := worker.mutate(ctx, func() error {
		return worker.catalogOnce(ctx, func() error {
			var claimErr error
			claim, claimErr = target.ClaimRenditionJob(ctx, jobID, worker.owner,
				worker.clock().UTC(), worker.leaseDuration, worker.servers())
			if errors.Is(claimErr, processingstore.ErrRenditionJobLeaseHeld) &&
				!errors.Is(claimErr, processingstore.ErrRenditionJobTranscriptionOverdue) {
				return nil
			}
			return claimErr
		})
	})
	if err == nil && claim.JobID != "" {
		reportProcessingRunBusy(ctx, true)
		processed, err = worker.runClaim(ctx, claim)
		reportProcessingRunBusy(ctx, false)
	}
	if err != nil && ctx.Err() == nil && !errors.Is(err, processingstore.ErrRenditionJobFenced) &&
		!isRenditionWorkerFatal(err) && !isRenditionWorkerRetryable(err) {
		err = renditionWorkerFatal(err)
	}
	return processed, err
}

// servers is empty for a runtime other than the registry, and then no
// recording waits for another.
func (worker *RenditionWorker) servers() processingstore.RenditionServers {
	if registry, ok := worker.runtime.(*RenditionRuntimeRegistry); ok {
		return registry.servers()
	}
	return nil
}

// runOne gates each catalog or physical mutation independently. Provider
// execution remains outside the daemon-wide gate so queued maintenance does
// not reject unrelated HTTP mutations for the duration of remote processing.
func (worker *RenditionWorker) runOne(ctx context.Context) (
	processed bool, retErr error,
) {
	now := worker.clock().UTC()
	var claim processingstore.RenditionJobClaim
	var found bool
	err := worker.mutate(ctx, func() error {
		return worker.catalogOnce(ctx, func() error {
			var claimErr error
			claim, found, claimErr = worker.catalog.ClaimNextRenditionJob(
				ctx, worker.owner, now, worker.leaseDuration, worker.servers(), worker.skipDescriptor)
			return claimErr
		})
	})
	if err != nil || !found {
		return found, err
	}
	jobs.ReportBusy(ctx, true)
	defer jobs.ReportBusy(ctx, false)
	return worker.runClaim(ctx, claim)
}

func (worker *RenditionWorker) runClaim(ctx context.Context,
	claim processingstore.RenditionJobClaim,
) (processed bool, retErr error) {
	leaseCtx, stopLease := worker.keepLease(ctx, claim)
	defer func() {
		leaseErr := stopLease()
		if retErr == nil && errors.Is(leaseErr, processingstore.ErrRenditionJobFenced) {
			return
		}
		retErr = errors.Join(retErr, leaseErr)
	}()
	ctx = leaseCtx
	var work processingstore.RenditionJobWork
	err := worker.mutate(ctx, func() error {
		return worker.retryCatalog(ctx, func() error {
			var workErr error
			work, workErr = worker.catalog.RenditionJobWorkByClaim(
				ctx, claim, worker.clock().UTC())
			return workErr
		})
	})
	if err != nil {
		return true, worker.classifyAuthorityError(ctx, claim, err)
	}
	claim.Phase = work.Job.Phase

	switch work.Job.Phase {
	case processingstore.RenditionPhaseBuildStaged:
		return true, worker.stageGenerationAndPublish(ctx, claim)
	case processingstore.RenditionPhaseGenerationStaged:
		return true, worker.stageGenerationAndPublish(ctx, claim)
	case processingstore.RenditionPhaseQueued, processingstore.RenditionPhaseProvider:
	default:
		return true, renditionWorkerFatal(fmt.Errorf(
			"rendition worker claimed unsupported phase %q", work.Job.Phase))
	}

	var execution RenditionExecution
	var snapshot document.RenditionExecutionSnapshotV1
	var egressFence *processingstore.ProviderEgressFence
	var snapshots []document.RenditionExecutionSnapshotV1
	var durableResume atomic.Bool
	// A photo description has no side effects, so asking again is always safe and
	// an unclear outcome retries instead of waiting for an operator.
	durableResume.Store(work.ExecutionIdentity.Upload.InputKind == document.RenditionInputDerivedUpload)
	workerOwnsUpload := false
	resuming := claim.ResumeHandle != ""
	if resuming {
		if work.ExecutionSnapshot == nil {
			return true, worker.markOperatorRequired(
				ctx, claim, worker.clock().UTC())
		}
		snapshot = *work.ExecutionSnapshot
		if err := validateRenditionExecutionSnapshot(work, snapshot); err != nil {
			return true, worker.markOperatorRequired(
				ctx, claim, worker.clock().UTC())
		}
		resumeRuntime, ok := worker.runtime.(RenditionResumeRuntime)
		if !ok || renditionInterfaceNil(resumeRuntime) {
			return true, worker.markSafeTransient(ctx, claim)
		}
		resumeWork, resumeSnapshot := renditionResumeRuntimeInputs(work, snapshot)
		provider, err := resumeRuntime.ResumeProvider(ctx, resumeWork, resumeSnapshot)
		if err != nil || renditionInterfaceNil(provider) {
			return true, worker.classifyRuntimeError(ctx, claim, err)
		}
		evidencePolicy, renditionPolicy, err := snapshot.Policies()
		if err != nil {
			return true, worker.markFailed(
				ctx, claim, processingstore.RenditionFailureTerminal, worker.clock().UTC())
		}
		execution = RenditionExecution{
			Provider: provider, Authorization: snapshot.Authorization,
			EvidencePolicy: evidencePolicy, RenditionPolicy: renditionPolicy,
		}
		durableResume.Store(true)
	} else {
		var err error
		prepareWork := renditionProviderRuntimeWork(work)
		execution, err = worker.runtime.Prepare(ctx, prepareWork, worker.clock().UTC())
		if err != nil {
			return true, worker.classifyRuntimeError(ctx, claim, err)
		}
		if renditionInterfaceNil(execution.Upload) || renditionInterfaceNil(execution.Provider) {
			if !renditionInterfaceNil(execution.Upload) {
				_ = execution.Upload.Close()
			}
			return true, worker.markSafeTransient(ctx, claim)
		}
		workerOwnsUpload = true
		defer func() {
			if workerOwnsUpload {
				_ = execution.Upload.Close()
			}
		}()
		if err := validateRenditionExecution(work, execution); err != nil {
			return true, worker.markFailed(
				ctx, claim, processingstore.RenditionFailureTerminal, worker.clock().UTC())
		}
		sealedSnapshot, sealErr := document.SealRenditionExecutionAt(
			worker.clock().UTC(), execution.Provider, execution.Upload, execution.Authorization,
			execution.EvidencePolicy, execution.RenditionPolicy)
		if sealErr != nil {
			// An invalid authorization or upload cannot be fixed by retrying
			// the same sealed inputs. An expired interval can: a new attempt
			// prepares a fresh one.
			if errors.Is(sealErr, document.ErrRenditionAuthorizationInvalid) ||
				errors.Is(sealErr, document.ErrRenditionUploadInvalid) {
				return true, worker.markFailed(
					ctx, claim, processingstore.RenditionFailureTerminal, worker.clock().UTC())
			}
			return true, worker.markSafeTransient(ctx, claim)
		}
		snapshot, err = renditionExecutionSnapshotForWork(work, sealedSnapshot)
		if err != nil {
			return true, worker.markFailed(
				ctx, claim, processingstore.RenditionFailureTerminal, worker.clock().UTC())
		}
		if validateRenditionExecutionSnapshot(work, snapshot) != nil {
			return true, worker.markFailed(
				ctx, claim, processingstore.RenditionFailureTerminal, worker.clock().UTC())
		}
		// The sealed canonical copy is the sole authorization used for both
		// the first provider call and any later durable resume.
		execution.Authorization = snapshot.Authorization
		snapshots = append(snapshots, snapshot)
	}
	ctx, egressFence, err = worker.beginEgress(ctx, claim, work, snapshots...)
	if err != nil {
		return true, worker.classifyAuthorityError(ctx, claim, err)
	}
	defer egressFence.Close()
	execution.Provider = renditionProviderWithEgressFence(execution.Provider, egressFence)
	checkpoint := func(handle document.RenditionResumeHandle) error {
		err := worker.mutate(ctx, func() error {
			return worker.retryCatalog(ctx, func() error {
				return worker.catalog.CheckpointRenditionProvider(
					ctx, claim, handle.Value, worker.clock().UTC())
			})
		})
		if err == nil {
			durableResume.Store(true)
		}
		return err
	}
	var result document.RenditionResult
	providerAttempt := claim.ProviderAttempts
	if !resuming {
		providerAttempt++
	}
	if resuming {
		result, err = document.ResumeRendition(
			ctx, execution.Provider, snapshot,
			document.RenditionResumeHandle{Value: claim.ResumeHandle}, checkpoint)
	} else {
		workerOwnsUpload = false
		result, err = document.RenderRenditionWithResume(
			ctx, execution.Provider, execution.Upload, execution.Authorization, nil, checkpoint)
	}
	if err != nil {
		if errors.Is(err, processingstore.ErrProcessingConsentRequired) || errors.Is(err, processingstore.ErrProcessingConsentExpired) || errors.Is(err, processingstore.ErrProcessingConsentRevoked) {
			return true, worker.classifyAuthorityError(ctx, claim, err)
		}
		if execution.providerFailed != nil {
			execution.providerFailed()
		}
		return true, worker.classifyProviderError(ctx, claim, work, err, durableResume.Load(), providerAttempt)
	}
	if execution.Authorization.InputKind == document.RenditionInputDerivedUpload {
		// A description is a suggestion, so nothing is staged or attached.
		err := worker.mutate(ctx, func() error {
			return worker.retryCatalog(ctx, func() error {
				_, err := worker.catalog.PublishPhotoDescription(ctx, claim, &result, worker.clock().UTC())
				return err
			})
		})
		return true, worker.classifyPublicationError(ctx, claim, err)
	}
	delay := min(worker.idleDelay, 250*time.Millisecond)
	for {
		staged, err := buildRenditionJobCandidate(work, execution, result, worker.clock().UTC())
		if err != nil {
			code := renditionFailureCode(err)
			worker.logFailure(claim, work, string(processingstore.RenditionJobFailed), string(code), err)
			return true, worker.markConversionFailed(ctx, claim, err)
		}
		err = worker.stageArtifactsAndBuild(ctx, claim, staged)
		if err == nil {
			break
		}
		if errors.Is(err, processingstore.ErrRenditionJobFenced) {
			return true, err
		}
		if _, ok := errors.AsType[*renditionArtifactCatalogError](err); ok {
			if err := waitRetry(ctx, err, &delay); err != nil {
				return true, err
			}
			continue
		}
		if isRenditionWorkerFatal(err) || isRenditionWorkerRetryable(err) {
			return true, err
		}
		if !durableResume.Load() {
			worker.logFailure(claim, work, string(processingstore.RenditionJobOperatorRequired), string(processingstore.RenditionFailureAmbiguous), err)
			return true, worker.markOperatorRequired(ctx, claim, worker.clock().UTC())
		}
		return true, worker.markSafeTransient(ctx, claim)
	}
	return true, worker.stageGenerationAndPublish(ctx, claim)
}

func (worker *RenditionWorker) keepLease(
	ctx context.Context, claim processingstore.RenditionJobClaim,
) (context.Context, func() error) {
	leaseCtx, cancel := context.WithCancelCause(ctx)
	stop := make(chan struct{})
	done := make(chan error, 1)
	interval := max(worker.leaseDuration/3, time.Second)
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				done <- nil
				return
			case <-leaseCtx.Done():
				done <- nil
				return
			case <-ticker.C:
				err := worker.mutate(leaseCtx, func() error {
					return worker.retryCatalog(leaseCtx, func() error {
						_, renewErr := worker.catalog.RenewRenditionJobClaim(
							leaseCtx, claim, worker.clock().UTC(), worker.leaseDuration)
						return renewErr
					})
				})
				if err != nil {
					if errors.Is(context.Cause(leaseCtx), errRenditionLeaseStopped) {
						done <- nil
						return
					}
					cancel(err)
					done <- err
					return
				}
			}
		}
	}()
	var once sync.Once
	var leaseErr error
	return leaseCtx, func() error {
		once.Do(func() {
			cancel(errRenditionLeaseStopped)
			close(stop)
			leaseErr = <-done
		})
		return leaseErr
	}
}

func (worker *RenditionWorker) beginEgress(ctx context.Context, claim processingstore.RenditionJobClaim, work processingstore.RenditionJobWork, snapshots ...document.RenditionExecutionSnapshotV1) (context.Context, *processingstore.ProviderEgressFence, error) {
	var grant processingstore.ProviderOperationAuthorization
	var fence *processingstore.ProviderEgressFence
	err := worker.mutate(ctx, func() error {
		return worker.retryCatalog(ctx, func() error {
			var beginErr error
			grant, fence, beginErr = worker.catalog.BeginRenditionProviderEgress(ctx, claim, work.Waiter.ID, worker.clock().UTC(), snapshots...)
			return beginErr
		})
	})
	if err != nil || work.ExecutionIdentity.Authorization.ProviderID != document.PDFPagesProviderID {
		return ctx, fence, err
	}
	fence.Close()
	return vision.WithPDFPageEgress(ctx, worker.pageEgress(grant)), nil, nil
}

func (worker *RenditionWorker) pageEgress(grant processingstore.ProviderOperationAuthorization) func(context.Context) (func(), error) {
	return func(ctx context.Context) (func(), error) {
		var page *processingstore.ProviderEgressFence
		err := worker.retryCatalog(ctx, func() error {
			var err error
			page, err = worker.catalog.BeginPDFPageEgress(ctx, grant)
			return err
		})
		if err != nil {
			return nil, err
		}
		return page.Close, nil
	}
}

func (worker *RenditionWorker) mutate(ctx context.Context, operation func() error) error {
	return worker.gate.MutateContext(ctx, operation)
}

func (worker *RenditionWorker) retryCatalog(ctx context.Context, operation func() error) error {
	delay := min(worker.idleDelay, 250*time.Millisecond)
	_, err := backoff.Retry(ctx, func() (struct{}, error) {
		err := operation()
		if err == nil {
			return struct{}{}, nil
		}
		if ctx.Err() != nil {
			return struct{}{}, backoff.Permanent(ctx.Err())
		}
		if !worker.catalog.RenditionJobErrorRetryable(err) {
			return struct{}{}, backoff.Permanent(&renditionWorkerRetryableError{cause: err})
		}
		return struct{}{}, err
	}, backoff.WithBackOff(backoff.NewConstantBackOff(delay)), backoff.WithMaxTries(0), backoff.WithMaxElapsedTime(0))
	if err != nil {
		retryErr := backoff.AsRetryError(err)
		if !errors.Is(retryErr.Cause, backoff.ErrPermanent) && ctx.Err() != nil {
			return ctx.Err()
		}
		return retryErr.LastErr
	}
	return nil
}

func (worker *RenditionWorker) catalogOnce(ctx context.Context, operation func() error) error {
	err := operation()
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return &renditionWorkerRetryableError{cause: err}
}

func (worker *RenditionWorker) stageArtifactsAndBuild(
	ctx context.Context, claim processingstore.RenditionJobClaim, staged StagedRendition,
) error {
	if err := validateStagedRendition(staged); err != nil {
		return err
	}
	return worker.mutate(ctx, func() error {
		return worker.blobs.WithMutation(ctx, func() error {
			payloads := make(map[string]StagedArtifact, len(staged.Artifacts))
			for _, artifact := range staged.Artifacts {
				payloads[artifact.ID] = artifact
			}
			for index, record := range staged.Build.Artifacts {
				candidate := payloads[record.ID]
				receipt, writeErr := worker.blobs.WriteDetailedContext(
					ctx, io.LimitReader(candidate.Payload, record.Size+1))
				if receipt.Hash != "" {
					encoding, encodingErr := receipt.EncodingName()
					if encodingErr != nil {
						return errors.Join(writeErr, encodingErr)
					}
					physical := corestore.BlobPhysical{
						Encoding: encoding, StoredBytes: receipt.StoredSize,
						PackEligible: receipt.PackEligible, Created: receipt.Created,
					}
					if record.Role == "sanitized_markdown" {
						physical.MD5 = receipt.MD5
						staged.Build.Artifacts[index].MD5 = receipt.MD5
					}
					if err := worker.catalogOnce(ctx, func() error {
						return worker.catalog.RecordRenditionBlob(
							ctx, receipt.Hash, receipt.Size, physical)
					}); err != nil {
						return &renditionArtifactCatalogError{errors.Join(writeErr, err)}
					}
				}
				if writeErr != nil {
					return writeErr
				}
				if receipt.Hash != record.BlobHash || receipt.Size != record.Size {
					return errors.New("verified rendition artifact receipt does not match its catalog identity")
				}
			}
			if err := processingstore.ValidateRenditionBuildRecord(staged.Build); err != nil {
				return err
			}
			err := worker.catalogOnce(ctx, func() error {
				return worker.catalog.StageRenditionJobBuild(
					ctx, claim, staged.Build, worker.clock().UTC())
			})
			if err != nil {
				return &renditionArtifactCatalogError{err}
			}
			return nil
		})
	})
}

func (worker *RenditionWorker) stageGenerationAndPublish(
	ctx context.Context, claim processingstore.RenditionJobClaim,
) error {
	err := worker.mutate(ctx, func() error {
		return worker.retryCatalog(ctx, func() error {
			_, publishErr := worker.catalog.PublishRenditionJob(ctx, claim, worker.clock().UTC())
			return publishErr
		})
	})
	return worker.classifyPublicationError(ctx, claim, err)
}

// renditionResumeRuntimeInputs removes provider-withheld filename metadata
// from the provider-specific client-construction hook. The worker retains the
// original snapshot for durable identity validation and the actual resume.
func renditionResumeRuntimeInputs(
	work processingstore.RenditionJobWork, snapshot document.RenditionExecutionSnapshotV1,
) (processingstore.RenditionJobWork, document.RenditionExecutionSnapshotV1) {
	work = renditionProviderRuntimeWork(work)
	if !snapshot.Authorization.DiscloseFilename {
		snapshot.Identity.Upload.Filename = ""
	}
	work.ExecutionSnapshot = &snapshot
	return work, snapshot
}

func renditionProviderRuntimeWork(work processingstore.RenditionJobWork) processingstore.RenditionJobWork {
	if !work.ExecutionIdentity.Authorization.DiscloseFilename {
		work.ExecutionIdentity.Upload.Filename = ""
	}
	return work
}

func renditionExecutionSnapshotForWork(
	work processingstore.RenditionJobWork, sealed document.RenditionExecutionSnapshotV1,
) (document.RenditionExecutionSnapshotV1, error) {
	expected := renditionProviderRuntimeWork(work).ExecutionIdentity
	expectedJSON, _, err := document.CanonicalRenditionExecutionIdentityV1(expected)
	if err != nil {
		return document.RenditionExecutionSnapshotV1{}, err
	}
	sealedJSON, _, err := document.CanonicalRenditionExecutionIdentityV1(sealed.Identity)
	if err != nil {
		return document.RenditionExecutionSnapshotV1{}, err
	}
	if !bytes.Equal(expectedJSON, sealedJSON) {
		return document.RenditionExecutionSnapshotV1{}, errors.New(
			"sealed rendition execution does not match provider-visible work")
	}
	return document.NewRenditionExecutionSnapshotV1(
		work.ExecutionIdentity, sealed.Authorization)
}

func (worker *RenditionWorker) classifyProviderError(
	ctx context.Context, claim processingstore.RenditionJobClaim, work processingstore.RenditionJobWork, err error,
	durableResume bool, providerAttempt int,
) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if isRenditionWorkerFatal(err) || isRenditionWorkerRetryable(err) {
		return err
	}
	if work.ExecutionIdentity.Authorization.ProviderID == document.WorkerProviderID && errors.Is(err, document.ErrWorkerRetainedTaskFailed) {
		return worker.markFailed(ctx, claim, processingstore.RenditionFailureProviderTaskFailed, worker.clock().UTC())
	}
	// Expiry can precede the first issued-handle checkpoint. Only this exact
	// durable protocol may reprepare current authority and reconcile its key.
	if errors.Is(err, document.ErrRenditionAuthorizationExpired) && work.ExecutionIdentity.Authorization.ProviderID == document.WorkerProviderID {
		return worker.markSafeTransient(ctx, claim)
	}
	// A scan that outlasts its authorization ends failed, so building again retries it.
	if errors.Is(err, document.ErrRenditionAuthorizationExpired) && work.ExecutionIdentity.Authorization.ProviderID == document.PDFPagesProviderID {
		return worker.endProvider(ctx, claim, work, err, false)
	}
	if document.IsRenditionAuthorizationPolicyMismatch(err) {
		return worker.endProvider(ctx, claim, work, err, true)
	}
	providerError, classified := err.(*document.RenditionProviderError) //nolint:errorlint
	if !classified {
		// A saved Docling task is checked again only when the upload
		// authorization expired; its other unclassified errors end the job.
		if durableResume && work.ExecutionIdentity.Authorization.ProviderID != document.DoclingProviderID {
			return worker.markSafeTransient(ctx, claim)
		}
		if durableResume && errors.Is(err, document.ErrRenditionAuthorizationExpired) {
			now := worker.clock().UTC()
			return worker.markRetry(ctx, claim, processingstore.RenditionFailureAmbiguous, now, now.Add(30*time.Second))
		}
		return worker.endProvider(ctx, claim, work, err, true)
	}
	if work.ExecutionIdentity.Authorization.ProviderID == document.DoclingProviderID &&
		providerError.Code() == document.RenditionErrorUnknownJob && providerAttempt < processingstore.RenditionProviderAttemptLimit {
		return worker.mutate(ctx, func() error {
			return worker.retryCatalog(ctx, func() error {
				return worker.catalog.RequeueRenditionJob(ctx, claim, worker.clock().UTC())
			})
		})
	}
	if providerError.Code() == document.RenditionErrorAmbiguousSubmission {
		if durableResume {
			now := worker.clock().UTC()
			delay := providerError.RetryAfter()
			if delay <= 0 {
				delay = 30 * time.Second
				if work.ExecutionIdentity.Upload.InputKind == document.RenditionInputDerivedUpload {
					delay = renditionProviderRetryDelay(providerAttempt)
				}
			}
			// Ambiguous marks an unfinished saved Docling task, which local
			// text setup does not wait for.
			code := processingstore.RenditionFailureTransient
			if work.ExecutionIdentity.Authorization.ProviderID == document.DoclingProviderID {
				code = processingstore.RenditionFailureAmbiguous
			}
			return worker.markRetry(ctx, claim, code, now, now.Add(delay))
		}
		return worker.endProvider(ctx, claim, work, err, true)
	}
	if document.IsRenditionProviderErrorRetryable(err) {
		if (work.ExecutionIdentity.Authorization.ProviderID == document.PDFPagesProviderID || work.ExecutionIdentity.Authorization.ProviderID == vision.UnderstandingProviderID ||
			work.ExecutionIdentity.Authorization.ProviderID == vision.ProviderID || work.ExecutionIdentity.Authorization.ProviderID == document.FaceDetectionProviderID) &&
			providerError.Code() == document.RenditionErrorTransient && providerAttempt >= processingstore.RenditionProviderAttemptLimit {
			return worker.endProvider(ctx, claim, work, err, false)
		}
		now := worker.clock().UTC()
		delay := providerError.RetryAfter()
		if delay <= 0 {
			delay = renditionProviderRetryDelay(providerAttempt)
		}
		return worker.markRetry(
			ctx, claim, processingstore.RenditionFailureTransient, now, now.Add(delay))
	}
	return worker.endProvider(ctx, claim, work, err, false)
}

// endProvider ends a job whose provider call cannot be retried. The job keeps
// only a code, so the cause is logged.
func (worker *RenditionWorker) endProvider(
	ctx context.Context, claim processingstore.RenditionJobClaim, work processingstore.RenditionJobWork,
	cause error, operatorRequired bool,
) error {
	class := string(processingstore.RenditionJobFailed)
	if operatorRequired {
		class = string(processingstore.RenditionJobOperatorRequired)
	}
	if operatorRequired {
		worker.logFailure(claim, work, class, string(processingstore.RenditionFailureAmbiguous), cause)
		return worker.markOperatorRequired(ctx, claim, worker.clock().UTC())
	}
	code := renditionFailureCode(cause)
	worker.logFailure(claim, work, class, string(code), cause)
	return worker.markConversionFailed(ctx, claim, cause)
}

// markConversionFailed stores the cause's code, and both sizes when the text
// was too long.
func (worker *RenditionWorker) markConversionFailed(
	ctx context.Context, claim processingstore.RenditionJobClaim, cause error,
) error {
	at := worker.clock().UTC()
	tooLong, ok := errors.AsType[*document.EvidenceTooLongError](cause)
	if !ok {
		return worker.markFailed(ctx, claim, renditionFailureCode(cause), at)
	}
	return worker.mutate(ctx, func() error {
		return worker.retryCatalog(ctx, func() error {
			return worker.catalog.MarkRenditionJobTooLong(ctx, claim, tooLong.Characters, tooLong.Limit, at)
		})
	})
}

// providerFailureCodes names the provider refusals a user can act on.
var providerFailureCodes = map[document.RenditionErrorCode]processingstore.RenditionFailureCode{
	document.RenditionErrorAuthentication:   processingstore.RenditionFailureProviderAuthentication,
	document.RenditionErrorUnsupportedInput: processingstore.RenditionFailureUnsupportedInput,
}

// renditionFailureCode names the causes a user can fix; all others are terminal.
func renditionFailureCode(cause error) processingstore.RenditionFailureCode {
	if errors.Is(cause, document.ErrEvidenceDocumentTooLong) {
		return processingstore.RenditionFailureDocumentCharsExceeded
	}
	if errors.Is(cause, document.ErrRenditionRequestRefused) {
		return processingstore.RenditionFailureProviderRejected
	}
	if providerError, ok := errors.AsType[*document.RenditionProviderError](cause); ok {
		return cmp.Or(providerFailureCodes[providerError.Code()], processingstore.RenditionFailureTerminal)
	}
	return processingstore.RenditionFailureTerminal
}

func (worker *RenditionWorker) logFailure(
	claim processingstore.RenditionJobClaim, work processingstore.RenditionJobWork, class, code string, cause error,
) {
	logger := cmp.Or(worker.logger, slog.Default())
	message := "document conversion failed"
	args := []any{"job", claim.JobID, "version", work.Waiter.ContentVersionID, "class", class, "code", code, "error", cause}
	if work.ExecutionIdentity.Upload.InputKind == document.RenditionInputDerivedUpload {
		message = "photo vision task ended without a result"
		args = append(args, "task", photoVisionTaskName(work.ExecutionIdentity.Authorization.ProviderID))
	}
	logger.Warn(message, args...)
}

func renditionProviderRetryDelay(attempt int) time.Duration {
	const maximum = 10 * time.Minute
	if attempt < 1 {
		attempt = 1
	}
	delay := time.Second
	for current := 1; current < attempt && delay < maximum; current++ {
		delay = min(delay*2, maximum)
	}
	return delay
}

func (worker *RenditionWorker) classifyPublicationError(
	ctx context.Context, claim processingstore.RenditionJobClaim, err error,
) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, photostore.ErrLexicalGenerationStale) {
		return worker.markSafeTransient(ctx, claim)
	}
	if errors.Is(err, photostore.ErrInvalidPhotoDescriptionResult) || errors.Is(err, photostore.ErrPhotoFaceLimit) || errors.Is(err, corestore.ErrAuditMutationUnsupported) {
		return worker.markFailed(ctx, claim, processingstore.RenditionFailureTerminal, worker.clock().UTC())
	}
	if errors.Is(err, processingstore.ErrProcessingConsentRequired) ||
		errors.Is(err, processingstore.ErrProcessingConsentExpired) ||
		errors.Is(err, processingstore.ErrProcessingConsentRevoked) {
		return worker.markFailed(
			ctx, claim, processingstore.RenditionFailureConsent, worker.clock().UTC())
	}
	if errors.Is(err, processingstore.ErrRenditionJobStaleAuthority) {
		return worker.markFailed(
			ctx, claim, processingstore.RenditionFailureStaleAuthority, worker.clock().UTC())
	}
	return err
}

func (worker *RenditionWorker) classifyAuthorityError(
	ctx context.Context, claim processingstore.RenditionJobClaim, err error,
) error {
	if errors.Is(err, corestore.ErrAuditMutationUnsupported) {
		return worker.markFailed(ctx, claim, processingstore.RenditionFailureTerminal, worker.clock().UTC())
	}
	if errors.Is(err, processingstore.ErrRenditionJobWaiterReselected) {
		return nil
	}
	if errors.Is(err, processingstore.ErrRenditionJobStaleAuthority) || errors.Is(err, corestore.ErrNotFound) {
		return worker.markFailed(
			ctx, claim, processingstore.RenditionFailureStaleAuthority, worker.clock().UTC())
	}
	if errors.Is(err, processingstore.ErrProcessingConsentRequired) ||
		errors.Is(err, processingstore.ErrProcessingConsentExpired) ||
		errors.Is(err, processingstore.ErrProcessingConsentRevoked) {
		return worker.markFailed(
			ctx, claim, processingstore.RenditionFailureConsent, worker.clock().UTC())
	}
	return err
}

func (worker *RenditionWorker) classifyRuntimeError(ctx context.Context, claim processingstore.RenditionJobClaim, err error) error {
	// Stale authority and a missing PDF password stop retries, yet a new plan
	// re-admits the same job once the limits or password file allow the source again.
	if errors.Is(err, corestore.ErrAuditMutationUnsupported) {
		return worker.classifyAuthorityError(ctx, claim, err)
	}
	if errors.Is(err, ErrPDFPasswordRequired) {
		return worker.markFailed(ctx, claim, processingstore.RenditionFailurePDFPasswordRequired, worker.clock().UTC())
	}
	if errors.Is(err, ErrRenditionRuntimeStale) || errors.Is(err, ErrSourceIneligible) {
		return worker.markFailed(ctx, claim, processingstore.RenditionFailureStaleAuthority, worker.clock().UTC())
	}
	if errors.Is(err, processingstore.ErrProcessingConsentRequired) || errors.Is(err, processingstore.ErrProcessingConsentExpired) ||
		errors.Is(err, processingstore.ErrProcessingConsentRevoked) {
		return worker.classifyAuthorityError(ctx, claim, err)
	}
	return worker.markSafeTransient(ctx, claim)
}

func (worker *RenditionWorker) markSafeTransient(
	ctx context.Context, claim processingstore.RenditionJobClaim,
) error {
	now := worker.clock().UTC()
	return worker.markRetry(
		ctx, claim, processingstore.RenditionFailureTransient, now, now.Add(30*time.Second))
}

func (worker *RenditionWorker) markRetry(
	ctx context.Context, claim processingstore.RenditionJobClaim, code processingstore.RenditionFailureCode,
	at, availableAt time.Time,
) error {
	return worker.mutate(ctx, func() error {
		return worker.retryCatalog(ctx, func() error {
			return worker.catalog.MarkRenditionJobRetry(ctx, claim, code, at, availableAt)
		})
	})
}

func (worker *RenditionWorker) markOperatorRequired(
	ctx context.Context, claim processingstore.RenditionJobClaim, at time.Time,
) error {
	return worker.mutate(ctx, func() error {
		return worker.retryCatalog(ctx, func() error {
			return worker.catalog.MarkRenditionJobOperatorRequired(ctx, claim, at)
		})
	})
}

func (worker *RenditionWorker) markFailed(
	ctx context.Context, claim processingstore.RenditionJobClaim,
	code processingstore.RenditionFailureCode, at time.Time,
) error {
	return worker.mutate(ctx, func() error {
		return worker.retryCatalog(ctx, func() error {
			return worker.catalog.MarkRenditionJobFailed(ctx, claim, code, at)
		})
	})
}

func validateRenditionExecution(
	work processingstore.RenditionJobWork, execution RenditionExecution,
) error {
	var profile document.ProcessingProfileV1
	if err := json.Unmarshal(
		work.Profile.CanonicalProfile, &profile, json.RejectUnknownMembers(true)); err != nil {
		return fmt.Errorf("decoding rendition job profile: %w", err)
	}
	if profile.Rendition == nil {
		return errors.New("rendition job profile has no rendition binding")
	}
	descriptor := execution.Provider.Descriptor()
	if descriptor.ID != profile.Rendition.Descriptor.ID ||
		descriptor.Fingerprint != profile.Rendition.Descriptor.Fingerprint {
		return errors.New("rendition runtime provider does not match the immutable profile")
	}
	if execution.Authorization.RenditionRequestFingerprint !=
		work.Profile.RenditionRequestFingerprint ||
		execution.Authorization.SourceSHA256 != work.Job.SourceSHA256 {
		return errors.New("rendition runtime authorization does not match immutable work")
	}
	expectedEvidence, expectedRendition, err := document.RenditionExecutionPoliciesForProfileV1(profile)
	if err != nil {
		return err
	}
	if execution.EvidencePolicy.Identity() != expectedEvidence.Identity() ||
		execution.RenditionPolicy.Identity() != expectedRendition.Identity() {
		return errors.New("rendition runtime policies do not match immutable profile")
	}
	return nil
}

func validateRenditionExecutionSnapshot(
	work processingstore.RenditionJobWork, snapshot document.RenditionExecutionSnapshotV1,
) error {
	var profile document.ProcessingProfileV1
	if err := json.Unmarshal(
		work.Profile.CanonicalProfile, &profile, json.RejectUnknownMembers(true)); err != nil {
		return fmt.Errorf("decoding rendition job profile: %w", err)
	}
	if err := document.ValidateRenditionExecutionProfileV1(snapshot.Identity, profile); err != nil {
		return err
	}
	canonical, fingerprint, err := document.CanonicalRenditionExecutionIdentityV1(snapshot.Identity)
	if err != nil {
		return err
	}
	want, wantFingerprint, err := document.CanonicalRenditionExecutionIdentityV1(
		work.ExecutionIdentity)
	if err != nil {
		return err
	}
	if fingerprint != work.Job.ExecutionIdentityFingerprint ||
		wantFingerprint != fingerprint || !bytes.Equal(want, canonical) {
		return errors.New("rendition runtime execution identity does not match immutable work")
	}
	return nil
}

func buildRenditionJobCandidate(
	work processingstore.RenditionJobWork, execution RenditionExecution,
	result document.RenditionResult, at time.Time,
) (StagedRendition, error) {
	normalized, err := document.NormalizeEvidenceV1(result.Evidence, execution.EvidencePolicy)
	if err != nil {
		return StagedRendition{}, fmt.Errorf("normalizing rendition evidence: %w", err)
	}
	evidenceBytes, evidenceChecksum, err := document.MarshalNormalizedEvidenceV1(normalized)
	if err != nil {
		return StagedRendition{}, fmt.Errorf("encoding normalized rendition evidence: %w", err)
	}
	rendition, err := document.BuildRenditionV1(normalized, execution.RenditionPolicy)
	if err != nil {
		return StagedRendition{}, fmt.Errorf("building normalized rendition: %w", err)
	}
	var profile document.ProcessingProfileV1
	if err := json.Unmarshal(
		work.Profile.CanonicalProfile, &profile, json.RejectUnknownMembers(true)); err != nil {
		return StagedRendition{}, fmt.Errorf("decoding rendition profile: %w", err)
	}
	metadata := work.ExecutionIdentity.Upload
	rendition, _, err = document.EnvelopeRenditionV1(rendition, document.RenditionEnvelopeV1{
		BuildID: work.Job.ID, SourceSHA256: work.Job.SourceSHA256,
		SourceFormat:                sourceFormat(metadata.Filename, metadata.MediaFamily, metadata.MediaType),
		SourceMediaType:             metadata.MediaType,
		RenditionRequestFingerprint: work.Job.RenditionRequestFingerprint,
		EvidenceLexicalFingerprint:  work.Job.EvidenceLexicalFingerprint,
		NormalizedEvidenceContract:  profile.EvidenceLexical.NormalizedEvidenceContract,
		UnitKind:                    result.Evidence.UnitKind,
	})
	if err != nil {
		return StagedRendition{}, fmt.Errorf("enveloping normalized rendition: %w", err)
	}
	type retained struct {
		role    string
		payload []byte
	}
	retainedArtifacts := []retained{{role: "normalized_evidence", payload: evidenceBytes}}
	if profile.RetentionDisclosure.RetainSanitizedMarkdown {
		retainedArtifacts = append(retainedArtifacts,
			retained{role: "sanitized_markdown", payload: rendition.Markdown})
	}
	if profile.RetentionDisclosure.RetainProviderMarkdown && len(result.ProviderMarkdown) != 0 {
		retainedArtifacts = append(retainedArtifacts,
			retained{role: string(document.EvidenceArtifactMarkdown), payload: result.ProviderMarkdown})
	}
	if profile.RetentionDisclosure.RetainTypedArtifacts {
		for _, artifact := range result.Artifacts {
			retainedArtifacts = append(retainedArtifacts,
				retained{role: string(artifact.Role), payload: artifact.Payload})
		}
	}
	records := make([]processingstore.RenditionArtifactRecord, len(retainedArtifacts))
	payloads := make([]StagedArtifact, len(retainedArtifacts))
	roleCounts := make(map[string]int)
	for index, artifact := range retainedArtifacts {
		digest := sha256.Sum256(artifact.payload)
		hash := hex.EncodeToString(digest[:])
		ordinal := roleCounts[artifact.role]
		roleCounts[artifact.role]++
		id := renditionArtifactID(work.Job.ID, artifact.role, ordinal, hash)
		records[index] = processingstore.RenditionArtifactRecord{
			ID: id, Role: artifact.role, BlobHash: hash, Size: int64(len(artifact.payload)),
			Checksum: hash, State: processingstore.RenditionArtifactVerified,
		}
		payloads[index] = StagedArtifact{ID: id, Payload: bytes.NewReader(artifact.payload)}
	}
	units := make([]processingstore.RenditionUnitRecord, len(rendition.Units))
	for index, unit := range rendition.Units {
		units[index] = processingstore.RenditionUnitRecord{
			ID: unit.ID, EvidenceUnitID: unit.EvidenceUnitID, Order: unit.Order,
			Checksum: unit.Checksum, HeadingPath: append([]string(nil), unit.HeadingPath...),
			Locator: unit.Locator,
		}
	}
	segments := make([]processingstore.RenditionLexicalSegmentRecord, len(rendition.LexicalSegments))
	for index, segment := range rendition.LexicalSegments {
		segments[index] = processingstore.RenditionLexicalSegmentRecord{
			ID: segment.ID, UnitID: segment.UnitID, Order: segment.Order,
			CharStart: segment.CharStart, CharEnd: segment.CharEnd,
			Checksum: segment.Checksum, Text: segment.Text,
		}
	}
	warnings := make([]string, len(rendition.Warnings))
	for index, warning := range rendition.Warnings {
		warnings[index] = warning.Code
	}
	authorizationBytes, err := json.Marshal(execution.Authorization, json.Deterministic(true))
	if err != nil {
		return StagedRendition{}, fmt.Errorf("encoding rendition authorization receipt: %w", err)
	}
	receiptBytes, err := json.Marshal(result.Receipt, json.Deterministic(true))
	if err != nil {
		return StagedRendition{}, fmt.Errorf("encoding rendition provider receipt: %w", err)
	}
	build := processingstore.RenditionBuildRecord{
		ID: work.Job.ID, VaultID: work.VaultID, SourceSHA256: work.Job.SourceSHA256,
		RenditionRequestFingerprint:       work.Job.RenditionRequestFingerprint,
		EvidenceLexicalFingerprint:        work.Job.EvidenceLexicalFingerprint,
		CapturedArtifactPolicyFingerprint: work.Job.CapturedArtifactPolicyFingerprint,
		CapturedArtifactPolicy:            append(jsontext.Value(nil), work.CapturedArtifactPolicy...),
		AuthorizationChecksum:             renditionBytesSHA256(authorizationBytes),
		ProviderOperationID:               result.Receipt.OperationID,
		ProviderReceipt:                   append(jsontext.Value(nil), receiptBytes...),
		EvidenceChecksum:                  evidenceChecksum, RenditionChecksum: rendition.Checksum,
		MarkdownChecksum: rendition.MarkdownChecksum, Completeness: rendition.Completeness,
		PartialSuccess: slices.Contains(result.Receipt.Warnings, "partial_success"),
		Warnings:       warnings, CompletedAt: result.Receipt.CompletedAt,
		DeclaredArtifactCount: len(records), Artifacts: records,
		Units: units, LexicalSegments: segments,
	}
	attachment := processingstore.RenditionAttachmentRecord{
		ID: work.Waiter.AttachmentID, VaultID: build.VaultID,
		ContentVersionID: work.Waiter.ContentVersionID, BuildID: build.ID,
		Profile: work.Profile, AttachedAt: at.Format("2006-01-02T15:04:05.000000000Z"),
	}
	return StagedRendition{
		Rendition: rendition, RenditionPolicy: execution.RenditionPolicy,
		Build: build, Attachment: attachment,
		Head: corestore.RenditionHeadRecord{
			ContentVersionID:             attachment.ContentVersionID,
			ProcessingProfileFingerprint: work.Profile.Fingerprint,
			AttachmentID:                 attachment.ID, PublishedAt: attachment.AttachedAt,
		},
		Artifacts: payloads,
	}, nil
}

func renditionArtifactID(buildID, role string, ordinal int, checksum string) string {
	digest := sha256.Sum256([]byte("docbank:rendition-artifact:v1\x00" + buildID + "\x00" +
		role + "\x00" + strconv.Itoa(ordinal) + "\x00" + checksum))
	return hex.EncodeToString(digest[:])
}

func renditionBytesSHA256(value []byte) string {
	digest := sha256.Sum256(value)
	return hex.EncodeToString(digest[:])
}

type renditionEgressFencedProvider struct {
	provider document.RenditionProvider
	fence    *processingstore.ProviderEgressFence
}

func renditionProviderWithEgressFence(
	provider document.RenditionProvider, fence *processingstore.ProviderEgressFence,
) document.RenditionProvider {
	if resumable, ok := provider.(document.ResumableRenditionProvider); ok {
		return &renditionEgressFencedResumableProvider{
			provider: provider, fence: fence,
			resumable: resumable,
		}
	}
	return &renditionEgressFencedProvider{provider: provider, fence: fence}
}

func (provider *renditionEgressFencedProvider) Descriptor() document.RenditionDescriptor {
	return provider.provider.Descriptor()
}

func (provider *renditionEgressFencedProvider) Render(
	ctx context.Context, upload document.AuthorizedUpload,
	authorization document.RenditionAuthorization,
) (document.RenditionResult, error) {
	defer provider.fence.Close()
	return provider.provider.Render(ctx, upload, authorization)
}

type renditionEgressFencedResumableProvider struct {
	renditionEgressFencedProvider

	resumable document.ResumableRenditionProvider
}

func (provider *renditionEgressFencedResumableProvider) RenderResumable(
	ctx context.Context, upload document.AuthorizedUpload,
	authorization document.RenditionAuthorization,
	resume *document.RenditionResumeHandle, checkpoint document.RenditionResumeCheckpoint,
) (document.RenditionResult, error) {
	defer provider.fence.Close()
	return provider.resumable.RenderResumable(ctx, upload, authorization, resume, checkpoint)
}

func renditionInterfaceNil(value any) bool {
	if value == nil {
		return true
	}
	reflection := reflect.ValueOf(value)
	switch reflection.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return reflection.IsNil()
	default:
		return false
	}
}
