package processing

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"net"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/cohere"
	"go.kenn.io/docbank/document/gemini"
	"go.kenn.io/docbank/document/openai"
	"go.kenn.io/docbank/document/openaicompat"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/jobs"
	"go.kenn.io/docbank/internal/processingstore"
)

var (
	// ErrEmbeddingInputRejected identifies input that cannot satisfy its binding.
	ErrEmbeddingInputRejected = errors.New("embedding input does not satisfy binding")
	// ErrEmbeddingWorkFenced means an expired or superseded attempt lost its
	// lease or an immutable source/profile/input fence.
	ErrEmbeddingWorkFenced = errors.New("embedding work is fenced")
	// ErrEmbeddingPersistence is deliberately body-free: storage errors may
	// contain private paths or provider-derived values and must not escape the
	// worker boundary.
	ErrEmbeddingPersistence = errors.New("embedding persistence failed")
	// ErrEmbeddingRuntimeUnavailable means no executable adapter is registered
	// for the work's exact descriptor fingerprint.
	ErrEmbeddingRuntimeUnavailable = errors.New("embedding runtime is unavailable")

	errEmbeddingProviderWaiting = errors.New("embedding provider is unavailable; jobs are waiting to retry")
)

// EmbeddingWorkClaim is the store-owned durable claim authority.
type EmbeddingWorkClaim = processingstore.EmbeddingJobClaim

// EmbeddingWork is the store-owned durable execution authority.
type EmbeddingWork = processingstore.EmbeddingJobWork

// EmbeddingAttemptReceipt is the store-owned sanitized attempt receipt.
type EmbeddingAttemptReceipt = processingstore.EmbeddingAttemptReceipt

type embeddingWorkerCatalog interface {
	FindReusableEmbeddingSet(ctx context.Context, work processingstore.EmbeddingJobWork, after, semanticID string, matchIDs bool) (processingstore.EmbeddingSetRecord, error)
	WriteRevision() uint64
	ReconcileEmbeddingJobs(ctx context.Context, request processingstore.EmbeddingReconcileRequest) (processingstore.EmbeddingReconcileResult, error)
	ClaimNextEmbeddingWorkExcluding(ctx context.Context, owner string, at time.Time, lease time.Duration, fingerprints, excluded []string) (EmbeddingWorkClaim, EmbeddingWork, bool, error)
	EmbeddingProviderRetryPending(ctx context.Context, fingerprints []string) (bool, error)
	RenewEmbeddingWork(ctx context.Context, claim EmbeddingWorkClaim, at time.Time, lease time.Duration) (EmbeddingWorkClaim, error)
	ReleaseEmbeddingWork(ctx context.Context, claim EmbeddingWorkClaim, at time.Time) error
	ValidateEmbeddingWork(ctx context.Context, claim EmbeddingWorkClaim, work EmbeddingWork, at time.Time) error
	BeginEmbeddingProviderEgress(ctx context.Context, claim EmbeddingWorkClaim, work EmbeddingWork, prior *processingstore.ProviderOperationAuthorization, at time.Time) (processingstore.ProviderOperationAuthorization, *processingstore.ProviderEgressFence, error)
	AbandonEmbeddingWork(ctx context.Context, claim EmbeddingWorkClaim, at time.Time) error
	FailEmbeddingWork(ctx context.Context, claim EmbeddingWorkClaim, work EmbeddingWork, code processingstore.EmbeddingFailureCode, receipt EmbeddingAttemptReceipt, at time.Time) error
}

type targetedEmbeddingWorkerCatalog interface {
	ClaimEmbeddingWork(ctx context.Context, jobID, owner string, at time.Time,
		lease time.Duration, fingerprints []string) (EmbeddingWorkClaim, EmbeddingWork, bool, error)
}

type embeddingWorkerAuthority interface {
	RecordRenditionBlob(ctx context.Context, hash string, size int64, physical corestore.BlobPhysical) error
	StageEmbeddingSetWithLease(ctx context.Context, record processingstore.EmbeddingSetRecord, rootID string, fencingToken int64, at time.Time) error
	PublishEmbeddingWork(ctx context.Context, claim EmbeddingWorkClaim, work EmbeddingWork,
		head processingstore.EmbeddingHeadRecord, prior processingstore.ProviderOperationAuthorization, receipt EmbeddingAttemptReceipt, at time.Time) error
}

// EmbeddingExecution contains only transient provider material.
type EmbeddingExecution struct {
	Provider            document.EmbeddingProvider
	Inputs              []document.EmbeddingInput
	InputGenerationJSON []byte
	EvidenceJSON        []byte
	Classify            func(error) (EmbeddingProviderFailure, time.Duration)
}

// EmbeddingProviderFailure is a provider-neutral retry classification.
type EmbeddingProviderFailure string

const (
	EmbeddingProviderAuthorization   EmbeddingProviderFailure = "authorization"
	EmbeddingProviderTransient       EmbeddingProviderFailure = "transient"
	EmbeddingProviderPermanent       EmbeddingProviderFailure = "permanent"
	EmbeddingProviderCapacity        EmbeddingProviderFailure = "capacity"
	EmbeddingProviderInvalidResponse EmbeddingProviderFailure = "invalid_response"
)

// EmbeddingRuntime reconstructs transient inputs and provider clients from an
// exact work item. Classify must never return or persist a provider body.
type EmbeddingRuntime interface {
	Ready() bool
	Prepare(ctx context.Context, work EmbeddingWork) (EmbeddingExecution, error)
	Classify(err error) (EmbeddingProviderFailure, time.Duration)
}

// EmbeddingRuntimeRegistry resolves provider clients by immutable descriptor
// and execution policy by the admitted profile and binding.
type EmbeddingRuntimeRegistry struct {
	automaticVideoBindings map[string]struct{}
	mu                     sync.RWMutex
	runtimes               map[string]EmbeddingRuntime
	bindings               map[embeddingRuntimeBinding]EmbeddingRuntime
	profiles               map[string]processingstore.ProcessingProfileRecord
	holds                  *embeddingAuthorizationHolds
}

type embeddingRuntimeBinding struct {
	profileFingerprint, bindingID, descriptorFingerprint string
}

func (registry *EmbeddingRuntimeRegistry) Descriptors() []document.EmbeddingDescriptor {
	registry.mu.RLock()
	defer registry.mu.RUnlock()
	var descriptors []document.EmbeddingDescriptor
	for _, runtime := range registry.runtimes {
		if provider, ok := runtime.(interface {
			Descriptors() []document.EmbeddingDescriptor
		}); ok {
			descriptors = append(descriptors, provider.Descriptors()...)
		}
	}
	return descriptors
}

func (registry *EmbeddingRuntimeRegistry) VectorSpaces() map[string]processingstore.EmbeddingVectorSpaceRecord {
	registry.mu.RLock()
	defer registry.mu.RUnlock()
	spaces := make(map[string]processingstore.EmbeddingVectorSpaceRecord)
	for binding, runtime := range registry.bindings {
		if provider, ok := runtime.(*ProviderEmbeddingRuntime); ok && provider.vectorSpaceID != "" {
			spaces[binding.profileFingerprint+"/"+binding.bindingID] = processingstore.EmbeddingVectorSpaceRecord{ID: provider.vectorSpaceID, Descriptor: provider.provider.Descriptor()}
		}
	}
	return spaces
}

func (registry *EmbeddingRuntimeRegistry) AutomaticVideoBindings() map[string]struct{} {
	registry.mu.RLock()
	defer registry.mu.RUnlock()
	return maps.Clone(registry.automaticVideoBindings)
}

func (registry *EmbeddingRuntimeRegistry) hasAutomaticVideo(profileFingerprint, bindingName string) bool {
	if registry == nil {
		return false
	}
	registry.mu.RLock()
	defer registry.mu.RUnlock()
	_, allowed := registry.automaticVideoBindings[profileFingerprint+"/"+bindingName]
	return allowed
}

func (registry *EmbeddingRuntimeRegistry) Fingerprints() []string {
	if registry == nil {
		return nil
	}
	registry.mu.RLock()
	defer registry.mu.RUnlock()
	values := make([]string, 0, len(registry.runtimes))
	for value := range registry.runtimes {
		values = append(values, value)
	}
	slices.Sort(values)
	return values
}

func NewEmbeddingRuntimeRegistry() *EmbeddingRuntimeRegistry {
	return &EmbeddingRuntimeRegistry{
		automaticVideoBindings: make(map[string]struct{}),
		holds:                  newEmbeddingAuthorizationHolds(), profiles: make(map[string]processingstore.ProcessingProfileRecord), runtimes: make(map[string]EmbeddingRuntime), bindings: make(map[embeddingRuntimeBinding]EmbeddingRuntime),
	}
}

func (registry *EmbeddingRuntimeRegistry) Ready() bool {
	if registry == nil {
		return false
	}
	registry.mu.RLock()
	defer registry.mu.RUnlock()
	return len(registry.runtimes) != 0
}

func (registry *EmbeddingRuntimeRegistry) Register(fingerprint string, runtime EmbeddingRuntime) error {
	if registry == nil || !validEmbeddingRuntimeFingerprint(fingerprint) || embeddingInterfaceNil(runtime) || !runtime.Ready() {
		return errors.New("embedding runtime registration is invalid")
	}
	registry.mu.Lock()
	defer registry.mu.Unlock()
	if _, exists := registry.runtimes[fingerprint]; exists {
		return errors.New("embedding runtime descriptor is already registered")
	}
	registry.runtimes[fingerprint] = runtime
	return nil
}

// RegisterBinding pins profile-local execution policy, including error
// classification, without duplicating the provider descriptor registration.
func (registry *EmbeddingRuntimeRegistry) RegisterBinding(profileFingerprint, bindingID,
	descriptorFingerprint string, runtime EmbeddingRuntime,
) error {
	if registry == nil || !validEmbeddingRuntimeFingerprint(profileFingerprint) || bindingID == "" ||
		!validEmbeddingRuntimeFingerprint(descriptorFingerprint) || embeddingInterfaceNil(runtime) || !runtime.Ready() {
		return errors.New("embedding binding runtime registration is invalid")
	}
	key := embeddingRuntimeBinding{profileFingerprint, bindingID, descriptorFingerprint}
	registry.mu.Lock()
	defer registry.mu.Unlock()
	if _, exists := registry.runtimes[descriptorFingerprint]; !exists {
		return errors.New("embedding binding runtime descriptor is not registered")
	}
	if _, exists := registry.bindings[key]; exists {
		return errors.New("embedding binding runtime is already registered")
	}
	registry.bindings[key] = runtime
	return nil
}

func validEmbeddingRuntimeFingerprint(fingerprint string) bool {
	if len(fingerprint) != sha256.Size*2 {
		return false
	}
	_, err := hex.DecodeString(fingerprint)
	return err == nil
}

func (registry *EmbeddingRuntimeRegistry) Prepare(ctx context.Context, work EmbeddingWork) (EmbeddingExecution, error) {
	if registry == nil {
		return EmbeddingExecution{}, ErrEmbeddingRuntimeUnavailable
	}
	registry.mu.RLock()
	runtime := registry.bindings[embeddingRuntimeBinding{
		work.ProcessingProfile.Fingerprint, work.Binding.Name, work.Descriptor.Fingerprint,
	}]
	if embeddingInterfaceNil(runtime) {
		runtime = registry.runtimes[work.Descriptor.Fingerprint]
	}
	registry.mu.RUnlock()
	if embeddingInterfaceNil(runtime) {
		return EmbeddingExecution{}, ErrEmbeddingRuntimeUnavailable
	}
	execution, err := runtime.Prepare(ctx, work)
	if err == nil {
		execution.Classify = runtime.Classify
	}
	return execution, err
}

// ResolveQueryEncoder selects the current runtime pinned by the query profile.
func (registry *EmbeddingRuntimeRegistry) ResolveQueryEncoder(_ context.Context,
	descriptor document.EmbeddingDescriptor,
) (document.EmbeddingProvider, error) {
	if registry == nil {
		return nil, ErrEmbeddingRuntimeUnavailable
	}
	registry.mu.RLock()
	runtime := registry.runtimes[descriptor.Fingerprint]
	registry.mu.RUnlock()
	providerRuntime, ok := runtime.(*ProviderEmbeddingRuntime)
	if !ok {
		return nil, ErrEmbeddingRuntimeUnavailable
	}
	return providerRuntime.QueryProvider(descriptor)
}

func (registry *EmbeddingRuntimeRegistry) Classify(err error) (EmbeddingProviderFailure, time.Duration) {
	// Registry preparation binds classification to the selected execution.
	// There is no safe cross-runtime classification for an unbound error.
	return EmbeddingProviderPermanent, 0
}

// EmbeddingWorkerConfig binds the provider-neutral worker to one vault.
type EmbeddingWorkerConfig struct {
	holds                  *embeddingAuthorizationHolds
	Catalog                embeddingWorkerCatalog
	Authority              embeddingWorkerAuthority
	Blobs                  renditionBlobWriter
	GenerationBlobs        embeddingRuntimeBlobs
	Runtime                EmbeddingRuntime
	Gate                   RenditionMutationGate
	Owner                  string
	LeaseDuration          time.Duration
	IdleDelay              time.Duration
	RetryLimit             int
	RetryBaseDelay         time.Duration
	MaxRetryDelay          time.Duration
	AttemptLifetime        time.Duration
	MaxRows                int
	MaxDimensions          int
	MaxVectorBlobBytes     int64
	Clock                  func() time.Time
	Wait                   func(context.Context, time.Duration) error
	DescriptorFingerprints []string
}

// EmbeddingWorker publishes each binding head independently.
type EmbeddingWorker struct {
	catalog                                        embeddingWorkerCatalog
	authority                                      embeddingWorkerAuthority
	blobs                                          renditionBlobWriter
	generationBlobs                                embeddingRuntimeBlobs
	runtime                                        EmbeddingRuntime
	gate                                           RenditionMutationGate
	owner                                          string
	leaseDuration, idleDelay                       time.Duration
	retryLimit                                     int
	retryBaseDelay, maxRetryDelay, attemptLifetime time.Duration
	maxRows, maxDimensions                         int
	maxVectorBlobBytes                             int64
	clock                                          func() time.Time
	wait                                           func(context.Context, time.Duration) error
	descriptorFingerprints                         []string
	holds                                          *embeddingAuthorizationHolds
	reconcileAfter                                 string
	reconcileTextDone, reconcileImageDone          bool
	imageAfter                                     processingstore.ImageReconcilePosition
	reconcileAt                                    time.Time
	reconcileRequested                             atomic.Bool
	reconcile                                      embeddingReconcileState
	imageRejections                                map[processingstore.ImagePreparationRejectionKey]struct{}
	maxImageRejections                             int
	pendingReleases                                []EmbeddingWorkClaim

	// injectedWait makes wait replace the idle wait between scans too.
	injectedWait bool
}

// RequestReconciliation schedules a fresh discovery pass on the next scan.
func (worker *EmbeddingWorker) RequestReconciliation() {
	worker.reconcileRequested.Store(true)
}

const embeddingRejectedKeyRetry = time.Hour
const embeddingOutageProbeDelay = time.Minute

type embeddingCredential struct {
	Provider string
	Binding  string
	Endpoint string
}

type embeddingAuthorizationHolds struct {
	mu            sync.Mutex
	builds        map[string]chan struct{}
	items         map[embeddingCredential]time.Time
	hidden        map[embeddingCredential]time.Time
	endpoints     map[string]string
	endpointRefs  map[string]int
	outages       map[string]time.Time
	reportChanged func()
	storageErr    error
	providerRetry bool
}

func newEmbeddingAuthorizationHolds() *embeddingAuthorizationHolds {
	return &embeddingAuthorizationHolds{builds: make(map[string]chan struct{}), items: make(map[embeddingCredential]time.Time), hidden: make(map[embeddingCredential]time.Time), endpoints: make(map[string]string), endpointRefs: make(map[string]int)}
}

func (holds *embeddingAuthorizationHolds) lockBuild(ctx context.Context, work EmbeddingWork) (func(), error) {
	parts := []string{work.VaultID, work.Binding.Name, work.VectorSpaceID, work.EmbeddingInputFingerprint, string(work.Binding.InputKind)}
	for _, input := range work.InputGeneration.Inputs {
		parts = append(parts, input.RenderedChecksum)
	}
	key := workerHashBytes([]byte(strings.Join(parts, "\x00")))
	for {
		holds.mu.Lock()
		if wait := holds.builds[key]; wait != nil {
			holds.mu.Unlock()
			select {
			case <-wait:
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		done := make(chan struct{})
		holds.builds[key] = done
		holds.mu.Unlock()
		return func() { holds.mu.Lock(); delete(holds.builds, key); close(done); holds.mu.Unlock() }, nil
	}
}

func (holds *embeddingAuthorizationHolds) credentialForBinding(binding document.EmbeddingBindingV1) embeddingCredential {
	holds.mu.Lock()
	endpoint := holds.endpoints[binding.Descriptor.Fingerprint]
	holds.mu.Unlock()
	return embeddingCredential{Provider: binding.Descriptor.ID, Binding: binding.CredentialBinding, Endpoint: endpoint}
}

func (holds *embeddingAuthorizationHolds) registerEndpoint(descriptor, endpoint string) {
	holds.mu.Lock()
	if holds.endpointRefs[descriptor] == 0 {
		holds.endpoints[descriptor] = endpoint
	}
	holds.endpointRefs[descriptor]++
	holds.mu.Unlock()
}

func (holds *embeddingAuthorizationHolds) releaseEndpoint(descriptor string) {
	holds.mu.Lock()
	defer holds.mu.Unlock()
	holds.endpointRefs[descriptor]--
	if holds.endpointRefs[descriptor] == 0 {
		delete(holds.endpointRefs, descriptor)
		delete(holds.endpoints, descriptor)
	}
}

// PendingEmbeddingRetries reports credential waits with eligible work.
func (service *Service) PendingEmbeddingRetries() bool {
	holds := service.embeddings.holds
	holds.mu.Lock()
	defer holds.mu.Unlock()
	for key, deadline := range holds.items {
		if !holds.hidden[key].Equal(deadline) {
			return true
		}
	}
	return false
}

func (holds *embeddingAuthorizationHolds) held(key embeddingCredential, now time.Time) bool {
	holds.mu.Lock()
	deadline := holds.items[key]
	held := now.Before(deadline)
	changed := false
	if held && holds.hidden[key].Equal(deadline) {
		delete(holds.hidden, key)
		changed = true
	}
	report := holds.reportChanged
	holds.mu.Unlock()
	if changed && report != nil {
		report()
	}
	return held
}

func (holds *embeddingAuthorizationHolds) hold(key embeddingCredential, until time.Time) {
	holds.mu.Lock()
	holds.items[key] = until
	delete(holds.hidden, key)
	report := holds.reportChanged
	holds.mu.Unlock()
	if report != nil {
		report()
	}
}

func (holds *embeddingAuthorizationHolds) deadline(key embeddingCredential) time.Time {
	holds.mu.Lock()
	defer holds.mu.Unlock()
	return holds.items[key]
}

func (holds *embeddingAuthorizationHolds) claim(key embeddingCredential, now time.Time) (time.Time, time.Time, bool) {
	holds.mu.Lock()
	defer holds.mu.Unlock()
	deadline := holds.items[key]
	if now.Before(deadline) {
		return time.Time{}, time.Time{}, false
	}
	if deadline.IsZero() {
		return time.Time{}, time.Time{}, true
	}
	reserved := now.Add(embeddingRejectedKeyRetry)
	holds.items[key] = reserved
	delete(holds.hidden, key)
	return deadline, reserved, true
}

func (holds *embeddingAuthorizationHolds) resolve(key embeddingCredential, deadline, reserved time.Time, success bool) {
	if reserved.IsZero() {
		return
	}
	holds.mu.Lock()
	if holds.items[key].Equal(reserved) {
		if success {
			delete(holds.items, key)
			delete(holds.hidden, key)
		} else {
			holds.items[key] = deadline
		}
	}
	report := holds.reportChanged
	holds.mu.Unlock()
	if report != nil {
		report()
	}
}

// Expired holds still report failures but must not schedule immediate scans.
func (holds *embeddingAuthorizationHolds) nextRetry(now, next time.Time) time.Time {
	holds.mu.Lock()
	defer holds.mu.Unlock()
	for key, deadline := range holds.items {
		if deadline.After(now) && !holds.hidden[key].Equal(deadline) && (next.IsZero() || deadline.Before(next)) {
			next = deadline
		}
	}
	return next
}

func (holds *embeddingAuthorizationHolds) readyDescriptors(fingerprints []string, now time.Time) []string {
	holds.mu.Lock()
	defer holds.mu.Unlock()
	var ready []string
	for _, fingerprint := range fingerprints {
		if !now.Before(holds.outages[fingerprint]) {
			ready = append(ready, fingerprint)
		}
	}
	return ready
}

func (holds *embeddingAuthorizationHolds) holdOutage(fingerprint string, until time.Time) {
	holds.mu.Lock()
	defer holds.mu.Unlock()
	if holds.outages == nil {
		holds.outages = make(map[string]time.Time)
	}
	holds.outages[fingerprint] = until
}

func (holds *embeddingAuthorizationHolds) resolveOutage(fingerprint string) {
	holds.mu.Lock()
	defer holds.mu.Unlock()
	delete(holds.outages, fingerprint)
}

// report shows rejected credentials until a retry resolves them.
func (holds *embeddingAuthorizationHolds) report(ctx context.Context, now time.Time) {
	holds.mu.Lock()
	defer holds.mu.Unlock()
	var details []string
	var summaries []string
	if holds.storageErr != nil {
		details = append(details, holds.storageErr.Error())
		summaries = append(summaries, "Embedding storage unavailable; retrying.")
	}
	if holds.providerRetry {
		details = append(details, errEmbeddingProviderWaiting.Error())
		summaries = append(summaries, "Waiting on the embedding provider; retrying automatically.")
	}
	hasHolds := false
	for key, next := range holds.items {
		if holds.hidden[key].Equal(next) {
			if !now.Before(next) {
				delete(holds.items, key)
				delete(holds.hidden, key)
			}
			continue
		}
		hasHolds = true
		details = append(details, fmt.Sprintf("embedding provider %s (%s) refused access or lacks a key; next try after %s", key.Provider, key.Binding, next.Format(time.RFC3339)))
	}
	if hasHolds {
		summaries = append(summaries, embeddingAuthorizationSummary)
	}
	slices.Sort(details)
	if len(details) == 0 {
		jobs.ReportError(ctx, nil)
		return
	}
	jobs.ReportErrorSummary(ctx, errors.New(strings.Join(details, "; ")), strings.Join(summaries, " "))
}

const embeddingAuthorizationSummary = "An embedding provider refused access or lacks a key. Docbank tries again hourly, or at once after a daemon restart."

// ErrEmbeddingAuthorizationHeld means a refused provider request is waiting to retry.
var ErrEmbeddingAuthorizationHeld = errors.New("embedding provider authorization failed; restart the daemon to retry now")

type embeddingReconcileState struct {
	sweeping, settled, retry bool
	revision                 uint64
	expiry                   time.Time
	holds                    map[embeddingCredential]time.Time
	eligible                 map[embeddingCredential]bool
}

func (state *embeddingReconcileState) observe(key embeddingCredential) {
	if _, ok := state.holds[key]; ok {
		state.eligible[key] = true
	}
}

func (worker *EmbeddingWorker) beginHoldReconciliation() {
	// A partial runtime scan cannot rule out work on another model sharing the key.
	if _, ok := worker.runtime.(*EmbeddingRuntimeRegistry); !ok {
		return
	}
	worker.holds.mu.Lock()
	worker.reconcile.holds = maps.Clone(worker.holds.items)
	worker.holds.mu.Unlock()
	worker.reconcile.eligible = make(map[embeddingCredential]bool)
}

func (worker *EmbeddingWorker) clearUnusedHolds(ctx context.Context) {
	state := &worker.reconcile
	// A write during the paged scan can introduce work on an already scanned page.
	if state.retry || worker.catalog.WriteRevision() != state.revision {
		return
	}
	worker.holds.mu.Lock()
	for key, deadline := range state.holds {
		if !state.eligible[key] && worker.holds.items[key].Equal(deadline) {
			worker.holds.hidden[key] = deadline
		}
	}
	worker.holds.mu.Unlock()
	worker.holds.report(ctx, worker.clock())
}

// Input failures that can recover without a catalog write need another sweep.
func (state *embeddingReconcileState) inputError(err error) {
	if err == nil || errors.Is(err, ErrEmbeddingInputRejected) {
		return
	}
	if _, ok := errors.AsType[*processingstore.ImagePreparationError](err); ok && !errors.Is(err, errPhotoDescriptionInput) {
		return
	}
	state.retry = true
}

func NewEmbeddingWorker(config EmbeddingWorkerConfig) (*EmbeddingWorker, error) {
	if embeddingInterfaceNil(config.Catalog) || embeddingInterfaceNil(config.Authority) || embeddingInterfaceNil(config.Blobs) ||
		embeddingInterfaceNil(config.GenerationBlobs) ||
		embeddingInterfaceNil(config.Runtime) || !config.Runtime.Ready() || embeddingInterfaceNil(config.Gate) {
		return nil, errors.New("embedding worker requires catalog, blob store, ready runtime, and operation gate")
	}
	if config.Owner == "" || len(config.Owner) > 128 {
		return nil, errors.New("embedding worker owner is invalid")
	}
	if config.LeaseDuration < 3*time.Second || config.LeaseDuration > time.Hour ||
		config.IdleDelay <= 0 || config.IdleDelay > time.Minute {
		return nil, errors.New("embedding worker lease or idle delay is invalid")
	}
	if config.RetryLimit < 1 || config.RetryLimit > 10 || config.RetryBaseDelay < 0 ||
		config.MaxRetryDelay <= 0 || config.MaxRetryDelay > time.Minute ||
		config.RetryBaseDelay > config.MaxRetryDelay {
		return nil, errors.New("embedding worker retry policy is invalid")
	}
	if config.AttemptLifetime < config.LeaseDuration || config.AttemptLifetime > 24*time.Hour ||
		config.MaxRows < 1 || config.MaxRows > 100_000 || config.MaxDimensions < 1 ||
		config.MaxDimensions > 1_048_576 || config.MaxVectorBlobBytes < 1 || config.MaxVectorBlobBytes > 64<<20 {
		return nil, errors.New("embedding worker attempt or payload bounds are invalid")
	}
	if len(config.DescriptorFingerprints) == 0 {
		return nil, errors.New("embedding worker requires executable descriptor fingerprints")
	}
	if config.Clock == nil {
		config.Clock = func() time.Time { return corestore.Now().UTC() }
	}
	injectedWait := config.Wait != nil
	if !injectedWait {
		config.Wait = jobs.Wait
	}
	holds := config.holds
	if registry, ok := config.Runtime.(*EmbeddingRuntimeRegistry); holds == nil && ok {
		holds = registry.holds
	}
	if holds == nil {
		holds = newEmbeddingAuthorizationHolds()
	}
	return &EmbeddingWorker{
		holds:           holds,
		imageRejections: make(map[processingstore.ImagePreparationRejectionKey]struct{}),
		catalog:         config.Catalog, authority: config.Authority, blobs: config.Blobs,
		generationBlobs: config.GenerationBlobs, runtime: config.Runtime, gate: config.Gate,
		owner: config.Owner, leaseDuration: config.LeaseDuration, idleDelay: config.IdleDelay,
		retryLimit: config.RetryLimit, retryBaseDelay: config.RetryBaseDelay,
		maxRetryDelay: config.MaxRetryDelay, attemptLifetime: config.AttemptLifetime,
		maxRows: config.MaxRows, maxDimensions: config.MaxDimensions,
		maxVectorBlobBytes: config.MaxVectorBlobBytes, clock: config.Clock, wait: config.Wait, injectedWait: injectedWait,
		descriptorFingerprints: slices.Clone(config.DescriptorFingerprints),
	}, nil
}

// Run retries storage failures with capped backoff until storage recovers.
func (worker *EmbeddingWorker) Run(ctx context.Context) error {
	jobs.ReportBusy(ctx, false)
	if worker == nil {
		return errors.New("embedding worker is nil")
	}
	worker.holds.mu.Lock()
	worker.holds.reportChanged = func() { worker.holds.report(ctx, worker.clock()) }
	worker.holds.mu.Unlock()
	defer func() {
		worker.holds.mu.Lock()
		worker.holds.reportChanged = nil
		worker.holds.storageErr = nil
		worker.holds.mu.Unlock()
	}()
	storageFailures := 0
	// found records whether any scan since the last idle wait processed work.
	found := false
	for {
		processed, err := worker.ScanOnce(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return err
			}
			storageFailures++
			if !errors.Is(err, ErrEmbeddingPersistence) {
				return err
			}
			worker.holds.mu.Lock()
			worker.holds.storageErr = err
			worker.holds.mu.Unlock()
			worker.holds.report(ctx, worker.clock())
			delay := min(max(worker.retryBaseDelay, worker.idleDelay)*(1<<min(storageFailures-1, 15)), worker.maxRetryDelay)
			if err := worker.wait(ctx, delay); err != nil {
				return err
			}
			continue
		}
		storageFailures = 0
		worker.holds.mu.Lock()
		worker.holds.storageErr = nil
		worker.holds.mu.Unlock()
		worker.holds.report(ctx, worker.clock())
		if processed > 0 {
			found = true
			continue
		}
		if err := worker.idle(ctx, found); err != nil {
			return err
		}
		found = false
	}
}

// idle waits for the next scan. found reports whether a scan since the last
// wait processed work.
func (worker *EmbeddingWorker) idle(ctx context.Context, found bool) error {
	delay := worker.idleDelay
	if !worker.reconcileAt.IsZero() {
		delay = min(delay, max(0, worker.reconcileAt.Sub(worker.clock())))
	}
	if worker.injectedWait {
		return worker.wait(ctx, delay)
	}
	return jobs.Idle(ctx, delay, found)
}

// ScanOnce drains the currently eligible queue snapshot. Each claim is a
// separate publication unit; one failed binding cannot roll back a sibling.
func (worker *EmbeddingWorker) ScanOnce(ctx context.Context) (int, error) {
	if worker == nil {
		return 0, errors.New("embedding worker is nil")
	}
	processed := 0
	reconciled := false
	for {
		if err := ctx.Err(); err != nil {
			return processed, err
		}
		worker.retryReleases(ctx)
		var claim EmbeddingWorkClaim
		var work EmbeddingWork
		found := false

		now := worker.clock()
		if !reconciled && worker.reconcileRequested.Swap(false) {
			worker.reconcileAt = time.Time{}
			worker.reconcile.settled = false
		}
		nextRetry := worker.holds.nextRetry(time.Time{}, time.Time{})
		worker.reconcileAt = worker.holds.nextRetry(now, worker.reconcileAt)
		if !reconciled && !now.Before(worker.reconcileAt) && worker.reconcile.settled &&
			worker.catalog.WriteRevision() == worker.reconcile.revision && (worker.reconcile.expiry.IsZero() || now.Before(worker.reconcile.expiry)) &&
			(nextRetry.IsZero() || nextRetry.After(now)) {
			worker.reconcileAt = worker.holds.nextRetry(now, now.Add(time.Minute))
		}
		if !reconciled && !now.Before(worker.reconcileAt) {
			if !worker.reconcile.sweeping {
				worker.reconcile = embeddingReconcileState{sweeping: true, revision: worker.catalog.WriteRevision()}
				worker.beginHoldReconciliation()
			}
			var spaces map[string]processingstore.EmbeddingVectorSpaceRecord
			if runtime, ok := worker.runtime.(interface {
				VectorSpaces() map[string]processingstore.EmbeddingVectorSpaceRecord
			}); ok {
				spaces = runtime.VectorSpaces()
			}
			var automaticVideo map[string]struct{}
			var imageProfiles []processingstore.ProcessingProfileRecord
			if registry, ok := worker.runtime.(*EmbeddingRuntimeRegistry); ok {
				automaticVideo = registry.AutomaticVideoBindings()
				registry.mu.RLock()
				for _, profile := range registry.profiles {
					imageProfiles = append(imageProfiles, profile)
				}
				registry.mu.RUnlock()
			}
			var prepareImage func(context.Context, processingstore.ProcessingProfileRecord, document.EmbeddingBindingV1, string) (processingstore.EmbeddingInputGenerationRecord, document.EmbeddingDescriptor, error)
			if runtime, ok := worker.runtime.(interface {
				ImageGeneration(ctx context.Context, profile processingstore.ProcessingProfileRecord, binding document.EmbeddingBindingV1, versionID string) (processingstore.EmbeddingInputGenerationRecord, document.EmbeddingDescriptor, error)
			}); ok {
				prepareImage = func(ctx context.Context, profile processingstore.ProcessingProfileRecord, binding document.EmbeddingBindingV1, versionID string) (processingstore.EmbeddingInputGenerationRecord, document.EmbeddingDescriptor, error) {
					generation, descriptor, err := runtime.ImageGeneration(ctx, profile, binding, versionID)
					worker.reconcile.inputError(err)
					return generation, descriptor, err
				}
			}
			result, err := worker.catalog.ReconcileEmbeddingJobs(ctx, processingstore.EmbeddingReconcileRequest{
				Mutate: worker.gate.MutateContext, ImageProfiles: imageProfiles, AutomaticVideoBindings: automaticVideo, ImageAfter: worker.imageAfter, PrepareImageGeneration: prepareImage,
				After: worker.reconcileAfter, Limit: 100, At: worker.clock().UTC(),
				SkipGenerations: worker.reconcileTextDone, SkipImages: worker.reconcileImageDone,
				ImageRejections:        worker.imageRejections,
				MaxImageRejections:     worker.maxImageRejections,
				DescriptorFingerprints: worker.descriptorFingerprints, VectorSpaces: spaces,
				ObserveEligibleBinding: func(binding document.EmbeddingBindingV1) {
					worker.reconcile.observe(worker.holds.credentialForBinding(binding))
				},
				HydrateGeneration: func(ctx context.Context, generation processingstore.EmbeddingInputGenerationRecord) (processingstore.EmbeddingInputGenerationRecord, error) {
					hydrated, err := hydrateEmbeddingGeneration(ctx, worker.generationBlobs, generation)
					worker.reconcile.inputError(err)
					return hydrated, err
				},
			})
			if err != nil {
				if ctx.Err() != nil {
					return processed, ctx.Err()
				}
				return processed, ErrEmbeddingPersistence
			}
			if !result.ConsentExpiresAt.IsZero() && (worker.reconcile.expiry.IsZero() || result.ConsentExpiresAt.Before(worker.reconcile.expiry)) {
				worker.reconcile.expiry = result.ConsentExpiresAt
			}
			worker.reconcileAfter = result.Next
			worker.imageAfter = result.ImageNext
			worker.reconcileTextDone = result.Next == ""
			worker.reconcileImageDone = result.ImageNext == (processingstore.ImageReconcilePosition{})
			if worker.reconcileTextDone && worker.reconcileImageDone {
				worker.clearUnusedHolds(ctx)
				worker.reconcileTextDone, worker.reconcileImageDone = false, false
				now := worker.clock()
				worker.reconcileAt = worker.holds.nextRetry(now, now.Add(time.Minute))
				worker.reconcile.sweeping = false
				worker.reconcile.settled = !worker.reconcile.retry
			}
			reconciled = true
		}
		pending, err := worker.catalog.EmbeddingProviderRetryPending(ctx, worker.descriptorFingerprints)
		if err != nil {
			if ctx.Err() != nil {
				return processed, ctx.Err()
			}
			return processed, ErrEmbeddingPersistence
		}
		worker.reportProviderRetry(ctx, pending)
		ready := worker.holds.readyDescriptors(worker.descriptorFingerprints, worker.clock().UTC())
		if len(ready) == 0 {
			if len(worker.pendingReleases) > 0 {
				return processed, ErrEmbeddingPersistence
			}
			return processed, nil
		}
		if err := worker.gate.MutateContext(ctx, func() error {
			var err error
			claim, work, found, err = worker.catalog.ClaimNextEmbeddingWorkExcluding(
				ctx, worker.owner, worker.clock().UTC(), worker.leaseDuration, ready, worker.releaseIDs())
			if err != nil {
				return ErrEmbeddingPersistence
			}
			return nil
		}); err != nil {
			if ctx.Err() != nil {
				return processed, ctx.Err()
			}
			return processed, err
		}
		if !found {
			if len(worker.pendingReleases) > 0 {
				return processed, ErrEmbeddingPersistence
			}
			return processed, nil
		}
		processed++
		jobs.ReportBusy(ctx, true)
		err = worker.processClaim(ctx, claim, work)
		jobs.ReportBusy(ctx, false)
		if err == nil && len(worker.pendingReleases) == 0 {
			worker.holds.mu.Lock()
			worker.holds.storageErr = nil
			worker.holds.mu.Unlock()
			worker.holds.report(ctx, worker.clock())
		}
		if err != nil {
			if ctx.Err() != nil {
				return processed, err
			}
			if errors.Is(err, ErrEmbeddingPersistence) {
				worker.pendingReleases = append(worker.pendingReleases, claim)
				worker.retryReleases(ctx)
				return processed, err
			}
			if !isEmbeddingWorkFence(err) {
				return processed, err
			}
			if err := worker.gate.MutateContext(ctx, func() error {
				return worker.catalog.AbandonEmbeddingWork(ctx, claim, worker.clock().UTC())
			}); err != nil {
				return processed, fmt.Errorf("abandoning embedding work: %w", ErrEmbeddingPersistence)
			}
		}
	}
}

// retryReleases keeps failed publications out of the provider retry budget.
// Other work may proceed even after a pending claim's lease expires.
func (worker *EmbeddingWorker) retryReleases(ctx context.Context) {
	pending := worker.pendingReleases[:0]
	for _, claim := range worker.pendingReleases {
		err := worker.gate.MutateContext(ctx, func() error {
			return worker.catalog.ReleaseEmbeddingWork(ctx, claim, worker.clock().UTC())
		})
		if err != nil {
			pending = append(pending, claim)
		}
	}
	worker.pendingReleases = pending
}

func (worker *EmbeddingWorker) releaseIDs() []string {
	ids := make([]string, 0, len(worker.pendingReleases))
	for _, claim := range worker.pendingReleases {
		ids = append(ids, claim.AttemptID)
	}
	return ids
}

func (worker *EmbeddingWorker) reportProviderRetry(ctx context.Context, pending bool) {
	worker.holds.mu.Lock()
	worker.holds.providerRetry = pending
	worker.holds.mu.Unlock()
	worker.holds.report(ctx, worker.clock())
}

// RunJob processes one exact ready embedding job without consuming unrelated
// provider work from the vault queue. Fenced attempts are abandoned and return
// ErrEmbeddingWorkFenced so the caller cannot mistake them for completed work.
func (worker *EmbeddingWorker) RunJob(ctx context.Context, jobID string) (bool, error) {
	if worker == nil {
		return false, errors.New("embedding worker is nil")
	}
	target, ok := worker.catalog.(targetedEmbeddingWorkerCatalog)
	if !ok {
		return false, errors.New("embedding catalog does not support targeted claims")
	}
	var claim EmbeddingWorkClaim
	var work EmbeddingWork
	var processed bool
	err := worker.gate.MutateContext(ctx, func() error {
		var claimErr error
		claim, work, processed, claimErr = target.ClaimEmbeddingWork(ctx, jobID, worker.owner,
			worker.clock().UTC(), worker.leaseDuration, worker.descriptorFingerprints)
		if claimErr != nil {
			return ErrEmbeddingPersistence
		}
		return nil
	})
	if err != nil && ctx.Err() != nil {
		return processed, ctx.Err()
	}
	if err == nil && processed {
		reportProcessingRunBusy(ctx, true)
		err = worker.processClaim(ctx, claim, work)
		reportProcessingRunBusy(ctx, false)
	}
	if err != nil {
		if ctx.Err() != nil {
			return processed, err
		}
		if isEmbeddingWorkFence(err) {
			err = worker.gate.MutateContext(ctx, func() error {
				return worker.catalog.AbandonEmbeddingWork(ctx, claim, worker.clock().UTC())
			})
			if err != nil {
				return processed, fmt.Errorf("abandoning embedding work: %w", ErrEmbeddingPersistence)
			}
			return processed, ErrEmbeddingWorkFenced
		}
	}
	return processed, err
}

func (worker *EmbeddingWorker) processClaim(ctx context.Context, claim EmbeddingWorkClaim, work EmbeddingWork) (retErr error) {
	var descriptors []document.EmbeddingDescriptor
	if runtime, ok := worker.runtime.(interface {
		Descriptors() []document.EmbeddingDescriptor
	}); ok {
		descriptors = runtime.Descriptors()
	}
	for _, descriptor := range descriptors {
		if descriptor.Fingerprint == work.Binding.Descriptor.Fingerprint {
			work.Descriptor = descriptor
			break
		}
	}
	receipt := EmbeddingAttemptReceipt{AttemptID: claim.AttemptID, ProviderFingerprint: work.Descriptor.Fingerprint,
		ProfileFingerprint: work.ProcessingProfile.Fingerprint, BindingID: work.Binding.Name,
		InputKind: work.Binding.InputKind, Rows: len(work.InputGeneration.Inputs), Dimensions: work.Descriptor.Dimension}
	leaseCtx, stopLease := worker.keepEmbeddingLease(ctx, claim)
	unlock, lockErr := worker.holds.lockBuild(leaseCtx, work)
	if lockErr != nil {
		leaseErr := stopLease()
		releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := worker.gate.MutateContext(releaseCtx, func() error { return worker.catalog.ReleaseEmbeddingWork(releaseCtx, claim, worker.clock().UTC()) }); err != nil {
			return ErrEmbeddingPersistence
		}
		return errors.Join(lockErr, leaseErr)
	}
	defer unlock()
	started := worker.clock().UTC()
	attemptCtx, cancelAttempt := context.WithTimeout(leaseCtx, worker.attemptLifetime)
	defer func() {
		// The provider's time budget must not cancel the context needed to
		// persist its outcome. Keep renewing the claim through that write.
		if retErr != nil && ctx.Err() == nil &&
			errors.Is(context.Cause(attemptCtx), context.DeadlineExceeded) {
			retErr = worker.failClaim(leaseCtx, claim, work, processingstore.EmbeddingFailureProviderUnavailable, &receipt, started)
		}
		cancelAttempt()
		retErr = errors.Join(retErr, stopLease())
		if ctx.Err() != nil {
			retErr = ctx.Err()
			// Work and lease renewal have stopped. Release this claim before
			// shutdown closes storage, so a restart need not await lease expiry.
			releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			if err := worker.gate.MutateContext(releaseCtx, func() error {
				return worker.catalog.ReleaseEmbeddingWork(releaseCtx, claim, worker.clock().UTC())
			}); err != nil {
				// Keep cleanup failure distinct from normal worker cancellation.
				retErr = ErrEmbeddingPersistence
			}
		}
	}()
	if err := validateEmbeddingWork(work, worker.maxRows, worker.maxDimensions); err != nil || int64(len(work.InputGeneration.Inputs))*int64(work.Descriptor.Dimension)*4 > worker.maxVectorBlobBytes {
		return worker.failClaim(attemptCtx, claim, work, processingstore.EmbeddingFailureStaleAuthority, &receipt, started)
	}

	if work.Automatic() {
		registry, ok := worker.runtime.(*EmbeddingRuntimeRegistry)
		if !ok || !registry.hasAutomaticVideo(work.ProcessingProfile.Fingerprint, work.Binding.Name) {
			return ErrEmbeddingWorkFenced
		}
	}

	materializedGeneration := work.InputGeneration
	result, reused, err := worker.reuseVectors(attemptCtx, work, &materializedGeneration)
	var authorization processingstore.ProviderOperationAuthorization
	var code processingstore.EmbeddingFailureCode
	if errors.Is(err, ErrEmbeddingInputRejected) {
		code = processingstore.EmbeddingFailureInputRejected
	} else if err == nil && reused {
		var fence *processingstore.ProviderEgressFence
		authorization, fence, err = worker.catalog.BeginEmbeddingProviderEgress(attemptCtx, claim, work, nil, worker.clock().UTC())
		if err == nil {
			receipt.ReusedRows = len(result.Vectors)
		}
		if fence != nil {
			fence.Close()
		}
		if isEmbeddingConsentFailure(err) {
			code = processingstore.EmbeddingFailureAuthorization
		}
	} else if err == nil && worker.holds.held(worker.holds.credentialForBinding(work.Binding), worker.clock().UTC()) {
		code, err = processingstore.EmbeddingFailureAuthorization, errors.New("embedding provider key retry is delayed")
	} else if err == nil {
		result, authorization, code, err = worker.executeBatches(attemptCtx, claim, work, &materializedGeneration, &receipt, started)
	}
	if err != nil {
		if isEmbeddingWorkFence(err) {
			return ErrEmbeddingWorkFenced
		}
		if attemptCtx.Err() != nil {
			return fmt.Errorf("embedding provider work canceled: %w", context.Cause(attemptCtx))
		}
		if code == "" {
			return ErrEmbeddingPersistence
		}
		if code == processingstore.EmbeddingFailureAuthorization {
			if err := stopLease(); err != nil {
				return err
			}
			writeCtx, cancel := context.WithTimeout(ctx, worker.attemptLifetime)
			defer cancel()
			return worker.failClaim(writeCtx, claim, work, code, &receipt, started)
		}
		cause := err
		err = worker.failClaim(attemptCtx, claim, work, code, &receipt, started)
		if err == nil && errors.Is(cause, errEmbeddingProviderWaiting) {
			worker.holds.holdOutage(work.Descriptor.Fingerprint, worker.clock().UTC().Add(embeddingOutageProbeDelay))
		}
		return err
	}
	if err := worker.catalog.ValidateEmbeddingWork(attemptCtx, claim, work, worker.clock().UTC()); err != nil {
		if isEmbeddingWorkFence(err) {
			return ErrEmbeddingWorkFenced
		}
		return ErrEmbeddingPersistence
	}
	if work.Binding.InputKind == document.EmbeddingInputFace && !slices.ContainsFunc(result.Vectors, func(v document.EmbeddingVector) bool { return v.Values != nil }) {
		completer, ok := worker.catalog.(interface {
			CompleteUnmatchedFaceWork(ctx context.Context, claim processingstore.EmbeddingJobClaim, work processingstore.EmbeddingJobWork, receipt processingstore.EmbeddingAttemptReceipt, now time.Time) error
		})
		if !ok {
			return ErrEmbeddingPersistence
		}
		err := worker.gate.MutateContext(attemptCtx, func() error {
			return completer.CompleteUnmatchedFaceWork(attemptCtx, claim, work, receipt, worker.clock().UTC())
		})
		if err == nil {
			return nil
		}
		if isEmbeddingWorkFence(err) {
			return ErrEmbeddingWorkFenced
		}
		if attemptCtx.Err() != nil {
			return fmt.Errorf("embedding persistence canceled: %w", context.Cause(attemptCtx))
		}
		return ErrEmbeddingPersistence
	}
	materializedWork := work
	materializedWork.InputGeneration = materializedGeneration
	record, payload, err := buildEmbeddingSet(materializedWork, result, worker.clock().UTC())
	if err != nil || int64(len(payload)) > worker.maxVectorBlobBytes {
		return worker.failClaim(attemptCtx, claim, work, processingstore.EmbeddingFailureInvalidResponse, &receipt, started)
	}
	err = worker.gate.MutateContext(attemptCtx, func() error {
		return worker.persistEmbeddingSet(attemptCtx, claim, record, payload)
	})
	if err != nil {
		if isEmbeddingWorkFence(err) {
			return ErrEmbeddingWorkFenced
		}
		if attemptCtx.Err() != nil {
			return fmt.Errorf("embedding persistence canceled: %w", context.Cause(attemptCtx))
		}
		if errors.Is(err, errEmbeddingReceiptMismatch) {
			return worker.failClaim(attemptCtx, claim, work, processingstore.EmbeddingFailureInvalidResponse, &receipt, started)
		}
		return ErrEmbeddingPersistence
	}
	head := processingstore.EmbeddingHeadRecord{Key: processingstore.EmbeddingHeadKey{ContentVersionID: work.ContentVersionID,
		BindingID: work.Binding.Name, InputKind: work.Binding.InputKind}, SetID: record.ID,
		VectorSpaceID: work.VectorSpaceID, ProcessingProfileFingerprint: work.ProcessingProfile.Fingerprint,
		PublishedAt: metadataEmbeddingTime(worker.clock().UTC()), FencingToken: claim.Epoch}
	receipt.Elapsed = worker.clock().UTC().Sub(started)
	if err := worker.gate.MutateContext(attemptCtx, func() error {
		return worker.authority.PublishEmbeddingWork(attemptCtx, claim, work, head, authorization, receipt, worker.clock().UTC())
	}); err != nil {
		if isEmbeddingWorkFence(err) {
			return ErrEmbeddingWorkFenced
		}
		if isEmbeddingConsentFailure(err) {
			return worker.failClaim(attemptCtx, claim, work, processingstore.EmbeddingFailureAuthorization, &receipt, started)
		}
		return ErrEmbeddingPersistence
	}
	return nil
}

func (worker *EmbeddingWorker) executeBatches(ctx context.Context, claim EmbeddingWorkClaim, work EmbeddingWork,
	materializedGeneration *processingstore.EmbeddingInputGenerationRecord, receipt *EmbeddingAttemptReceipt, started time.Time,
) (document.EmbeddingResult, processingstore.ProviderOperationAuthorization, processingstore.EmbeddingFailureCode, error) {
	key := worker.holds.credentialForBinding(work.Binding)
	batchSize := min(work.Binding.MaxBatchItems, worker.maxRows)
	if work.Binding.InputKind == document.EmbeddingInputFace {
		// Match Kit's eight-box face requests without holding a photo's worth of uploads.
		batchSize = min(batchSize, 8)
	}
	result := document.EmbeddingResult{Vectors: make([]document.EmbeddingVector, 0, len(work.InputGeneration.Inputs))}
	var prior processingstore.ProviderOperationAuthorization
	var execution EmbeddingExecution
	for offset := 0; offset < len(work.InputGeneration.Inputs); {
		end := min(offset+batchSize, len(work.InputGeneration.Inputs))
		var batchResult document.EmbeddingResult
		transientAttempts := 0
		for {
			if worker.clock().UTC().Sub(started) > worker.attemptLifetime {
				return document.EmbeddingResult{}, prior, processingstore.EmbeddingFailureProviderUnavailable, errors.New("attempt expired")
			}
			if err := worker.catalog.ValidateEmbeddingWork(ctx, claim, work, worker.clock().UTC()); err != nil {
				return document.EmbeddingResult{}, prior, "", err
			}
			preparedWork, inputOffset := work, offset
			if work.Binding.InputKind == document.EmbeddingInputFace {
				preparedWork.InputGeneration.Inputs = work.InputGeneration.Inputs[offset:end]
				inputOffset = 0
			}
			var err error
			if execution.Provider == nil || work.Binding.InputKind == document.EmbeddingInputOriginalFile || work.Binding.InputKind == document.EmbeddingInputImage || work.Binding.InputKind == document.EmbeddingInputFace {
				execution, err = worker.runtime.Prepare(ctx, preparedWork)
				if err != nil {
					closeEmbeddingInputs(execution.Inputs)
					switch {
					case isEmbeddingWorkFence(err):
						return document.EmbeddingResult{}, prior, "", err
					case isEmbeddingConsentFailure(err):
						return document.EmbeddingResult{}, prior, processingstore.EmbeddingFailureAuthorization, err
					case errors.Is(err, ErrEmbeddingInputRejected):
						return document.EmbeddingResult{}, prior, processingstore.EmbeddingFailureInputRejected, err
					case errors.Is(err, ErrEmbeddingRuntimeUnavailable):
						return document.EmbeddingResult{}, prior, processingstore.EmbeddingFailureProviderUnavailable, err
					default:
						return document.EmbeddingResult{}, prior, "", err
					}
				}
				if embeddingInterfaceNil(execution.Provider) {
					closeEmbeddingInputs(execution.Inputs)
					return document.EmbeddingResult{}, prior, processingstore.EmbeddingFailureProviderUnavailable, ErrEmbeddingRuntimeUnavailable
				}
				hydrated, err := validateEmbeddingExecution(preparedWork, execution)
				if err != nil {
					closeEmbeddingInputs(execution.Inputs)
					return document.EmbeddingResult{}, prior, processingstore.EmbeddingFailureInvalidResponse, err
				}
				if work.Binding.InputKind != document.EmbeddingInputFace {
					*materializedGeneration = hydrated
				}
			}
			inputEnd, err := boundedEmbeddingBatchEnd(execution.Provider, work, execution.Inputs, inputOffset, inputOffset+end-offset)
			if err != nil {
				closeEmbeddingInputs(execution.Inputs)
				return document.EmbeddingResult{}, prior, processingstore.EmbeddingFailureInputRejected, err
			}
			end = offset + inputEnd - inputOffset
			batch := execution.Inputs[inputOffset:inputEnd]
			priorPtr := (*processingstore.ProviderOperationAuthorization)(nil)
			if prior.GrantID != "" {
				priorPtr = &prior
			}
			authorization := document.EmbeddingAuthorization{ProviderID: work.Descriptor.ID,
				DescriptorFingerprint: work.Descriptor.Fingerprint, PolicyFingerprint: work.Descriptor.PolicyFingerprint,
				MaxBatchItems: min(work.Binding.MaxBatchItems, len(batch)), MaxInputBytes: work.Binding.MaxInputBytes,
				MaxResponseBytes: work.Binding.MaxResponseBytes}
			if err := document.ValidateEmbeddingProviderRequest(execution.Provider, batch, authorization); err != nil {
				closeEmbeddingInputs(execution.Inputs)
				return document.EmbeddingResult{}, prior, processingstore.EmbeddingFailureInputRejected, err
			}
			authorized, fence, err := worker.catalog.BeginEmbeddingProviderEgress(ctx, claim, work, priorPtr, worker.clock().UTC())
			if err != nil {
				closeEmbeddingInputs(execution.Inputs)
				if isEmbeddingConsentFailure(err) {
					return document.EmbeddingResult{}, prior, processingstore.EmbeddingFailureAuthorization, err
				}
				return document.EmbeddingResult{}, prior, "", err
			}
			prior = authorized
			deadline, reserved, admitted := worker.holds.claim(key, worker.clock().UTC())
			if !admitted {
				fence.Close()
				closeEmbeddingInputs(execution.Inputs)
				return document.EmbeddingResult{}, prior, processingstore.EmbeddingFailureAuthorization, ErrEmbeddingAuthorizationHeld
			}
			receipt.ProviderCalls++
			providerCtx := fence.ProviderContext(ctx)
			batchResult, err = func() (document.EmbeddingResult, error) {
				defer fence.Close()
				return document.ExecuteEmbedding(providerCtx, execution.Provider, batch, authorization)
			}()
			closeEmbeddingInputs(execution.Inputs)
			var classification EmbeddingProviderFailure
			var retryAfter time.Duration
			if err != nil && ctx.Err() == nil && !errors.Is(err, document.ErrEmbeddingInvalidResult) {
				classification, retryAfter = execution.Classify(err)
			}
			if err != nil && classification == EmbeddingProviderAuthorization {
				worker.holds.hold(key, worker.clock().UTC().Add(embeddingRejectedKeyRetry))
			} else {
				worker.holds.resolve(key, deadline, reserved, err == nil)
			}
			if errors.Is(context.Cause(providerCtx), processingstore.ErrProcessingConsentRevoked) {
				return document.EmbeddingResult{}, prior, processingstore.EmbeddingFailureAuthorization, processingstore.ErrProcessingConsentRevoked
			}
			if err == nil {
				worker.holds.resolveOutage(work.Descriptor.Fingerprint)
				batchResult = normalizeEmbeddingProviderResult(batch, batchResult)
				break
			}
			if ctx.Err() != nil {
				return document.EmbeddingResult{}, prior, processingstore.EmbeddingFailureProviderUnavailable, ctx.Err()
			}
			if errors.Is(err, document.ErrEmbeddingInvalidResult) {
				return document.EmbeddingResult{}, prior, processingstore.EmbeddingFailureInvalidResponse, err
			}
			if classification == EmbeddingProviderInvalidResponse {
				return document.EmbeddingResult{}, prior, processingstore.EmbeddingFailureInvalidResponse, err
			}
			if classification == EmbeddingProviderCapacity {
				if timeout, ok := errors.AsType[net.Error](err); ok && timeout.Timeout() {
					return document.EmbeddingResult{}, prior, processingstore.EmbeddingFailureProviderUnavailable, errors.Join(errEmbeddingProviderWaiting, err)
				}
				if len(batch) > 1 {
					batchSize = max(1, len(batch)/2)
					end = offset + batchSize
					receipt.Retries++
					continue
				}
				return document.EmbeddingResult{}, prior, processingstore.EmbeddingFailureInputRejected, err
			}
			if classification == EmbeddingProviderAuthorization {
				return document.EmbeddingResult{}, prior, processingstore.EmbeddingFailureAuthorization, err
			}
			if classification != EmbeddingProviderTransient {
				return document.EmbeddingResult{}, prior, processingstore.EmbeddingFailureInputRejected, err
			}
			transientAttempts++
			if transientAttempts == worker.retryLimit {
				return document.EmbeddingResult{}, prior, processingstore.EmbeddingFailureProviderUnavailable, errors.Join(errEmbeddingProviderWaiting, err)
			}
			receipt.Retries++
			delay := min(worker.retryBaseDelay*(1<<(transientAttempts-1)), worker.maxRetryDelay)
			if retryAfter > 0 {
				delay = min(retryAfter, worker.maxRetryDelay)
			}
			if err := worker.wait(ctx, delay); err != nil {
				return document.EmbeddingResult{}, prior, processingstore.EmbeddingFailureProviderUnavailable, err
			}
		}
		result.Vectors = append(result.Vectors, batchResult.Vectors...)
		offset = end
	}
	return result, prior, "", nil
}

func boundedEmbeddingBatchEnd(provider document.EmbeddingProvider, work EmbeddingWork,
	inputs []document.EmbeddingInput, offset, upper int,
) (int, error) {
	vectorBytes := int64(work.Descriptor.Dimension) * 4
	if vectorBytes < 1 || work.Binding.MaxResponseBytes < vectorBytes {
		return 0, errors.New("embedding response byte authority cannot hold one vector")
	}
	upper = min(upper, offset+int(work.Binding.MaxResponseBytes/vectorBytes))
	if upper <= offset {
		return 0, errors.New("embedding batch response authority is invalid")
	}
	valid := func(end int) error {
		authorization := document.EmbeddingAuthorization{ProviderID: work.Descriptor.ID,
			DescriptorFingerprint: work.Descriptor.Fingerprint, PolicyFingerprint: work.Descriptor.PolicyFingerprint,
			MaxBatchItems: end - offset, MaxInputBytes: work.Binding.MaxInputBytes,
			MaxResponseBytes: work.Binding.MaxResponseBytes}
		return document.ValidateEmbeddingProviderRequest(provider, inputs[offset:end], authorization)
	}
	if err := valid(offset + 1); err != nil {
		return 0, err
	}
	low := offset + 1
	for high := upper; low < high; {
		middle := low + (high-low+1)/2
		if err := valid(middle); err != nil {
			high = middle - 1
		} else {
			low = middle
		}
	}
	return low, nil
}

func normalizeEmbeddingProviderResult(inputs []document.EmbeddingInput, result document.EmbeddingResult) document.EmbeddingResult {
	if len(result.Vectors) == 0 || result.Vectors[0].Index == nil {
		return result
	}
	ordered := make([]document.EmbeddingVector, len(inputs))
	for _, vector := range result.Vectors {
		ordered[*vector.Index] = vector
	}
	result.Vectors = ordered
	return result
}

var errEmbeddingReceiptMismatch = errors.New("embedding blob receipt mismatch")

func (worker *EmbeddingWorker) persistEmbeddingSet(ctx context.Context, claim EmbeddingWorkClaim,
	record processingstore.EmbeddingSetRecord, payload []byte,
) error {
	return worker.blobs.WithMutation(ctx, func() error {
		receipt, writeErr := worker.blobs.WriteDetailedContext(ctx, bytes.NewReader(payload))
		if writeErr != nil {
			return writeErr
		}
		if receipt.Hash != record.VectorSet.PayloadBlobHash || receipt.Size != int64(len(payload)) {
			return errEmbeddingReceiptMismatch
		}
		encoding, err := receipt.EncodingName()
		if err != nil {
			return err
		}
		physical := corestore.BlobPhysical{Encoding: encoding, StoredBytes: receipt.StoredSize,
			PackEligible: receipt.PackEligible, Created: receipt.Created}
		if err := worker.authority.RecordRenditionBlob(ctx, receipt.Hash, receipt.Size, physical); err != nil {
			return err
		}
		return worker.authority.StageEmbeddingSetWithLease(ctx, record,
			claim.AttemptID, claim.Epoch, worker.clock().UTC())
	})
}

func (worker *EmbeddingWorker) failClaim(ctx context.Context, claim EmbeddingWorkClaim, work EmbeddingWork,
	code processingstore.EmbeddingFailureCode, receipt *EmbeddingAttemptReceipt, started time.Time,
) error {
	receipt.FailureCode = string(code)
	receipt.Elapsed = worker.clock().UTC().Sub(started)
	if err := worker.gate.MutateContext(ctx, func() error {
		return worker.catalog.FailEmbeddingWork(ctx, claim, work, code, *receipt, worker.clock().UTC())
	}); err != nil {
		if isEmbeddingWorkFence(err) {
			return ErrEmbeddingWorkFenced
		}
		if ctx.Err() != nil {
			return fmt.Errorf("embedding failure recording canceled: %w", context.Cause(ctx))
		}
		return ErrEmbeddingPersistence
	}
	return nil
}

func isEmbeddingConsentFailure(err error) bool {
	return errors.Is(err, processingstore.ErrProcessingConsentRequired) ||
		errors.Is(err, processingstore.ErrProcessingConsentRevoked) || errors.Is(err, processingstore.ErrProcessingConsentExpired)
}

func isEmbeddingWorkFence(err error) bool {
	return errors.Is(err, ErrEmbeddingWorkFenced) ||
		errors.Is(err, processingstore.ErrEmbeddingJobFenced) ||
		errors.Is(err, processingstore.ErrEmbeddingAuthorityStale) ||
		errors.Is(err, processingstore.ErrCurrentRenditionRootFenced)
}

func (worker *EmbeddingWorker) keepEmbeddingLease(ctx context.Context, claim EmbeddingWorkClaim) (context.Context, func() error) {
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
				err := worker.gate.MutateContext(leaseCtx, func() error {
					_, err := worker.catalog.RenewEmbeddingWork(leaseCtx, claim, worker.clock().UTC(), worker.leaseDuration)
					return err
				})
				if leaseCtx.Err() != nil {
					done <- nil
					return
				}
				if err != nil {
					cause := ErrEmbeddingPersistence
					if isEmbeddingWorkFence(err) {
						cause = ErrEmbeddingWorkFenced
					}
					cancel(cause)
					done <- cause
					return
				}
			}
		}
	}()
	var once sync.Once
	var result error
	return leaseCtx, func() error {
		once.Do(func() {
			close(stop)
			cancel(nil)
			result = <-done
		})
		return result
	}
}

func validateEmbeddingWork(work EmbeddingWork, maxRows, maxDimensions int) error {
	descriptor, err := document.NewEmbeddingDescriptor(work.Descriptor)
	if err != nil || !reflect.DeepEqual(descriptor, work.Descriptor) {
		return errors.New("embedding descriptor is not canonical")
	}
	if descriptor.Dimension > maxDimensions || len(work.InputGeneration.Inputs) > maxRows ||
		len(work.InputGeneration.Inputs) == 0 || descriptor.Fingerprint != work.Binding.Descriptor.Fingerprint ||
		descriptor.ID != work.Binding.Descriptor.ID || descriptor.Dimension != work.Binding.Dimensions ||
		descriptor.CompatibilityID != work.Binding.CompatibilityID || descriptor.Model != work.Binding.Model ||
		descriptor.Metric != work.Binding.Metric || descriptor.Normalization != work.Binding.Normalization ||
		descriptor.ScalarEncoding != work.Binding.ScalarEncoding || descriptor.ModelInput.Fingerprint != work.Binding.ModelInput.Fingerprint {
		return errors.New("embedding descriptor does not match binding")
	}
	var profile document.ProcessingProfileV1
	if err := json.Unmarshal(work.ProcessingProfile.CanonicalProfile, &profile); err != nil {
		return errors.New("embedding processing profile is invalid")
	}
	canonical, fingerprints, err := document.CanonicalProfile(profile)
	if err != nil || !bytes.Equal(canonical, work.ProcessingProfile.CanonicalProfile) ||
		fingerprints.Profile != work.ProcessingProfile.Fingerprint {
		return errors.New("embedding processing profile authority drifted")
	}
	found := false
	for _, binding := range profile.Embeddings {
		if binding.Name == work.Binding.Name && reflect.DeepEqual(binding, work.Binding) {
			found = true
		}
	}
	if !found || work.InputGeneration.SourceVersionID != work.ContentVersionID ||
		work.InputGeneration.ProcessingProfileFingerprint != work.ProcessingProfile.Fingerprint {
		return errors.New("embedding binding or generation authority drifted")
	}
	return nil
}

func validateEmbeddingExecution(work EmbeddingWork, execution EmbeddingExecution) (processingstore.EmbeddingInputGenerationRecord, error) {
	if len(execution.Inputs) != len(work.InputGeneration.Inputs) ||
		!reflect.DeepEqual(execution.Provider.Descriptor(), work.Descriptor) || execution.Classify == nil {
		return processingstore.EmbeddingInputGenerationRecord{}, errors.New("embedding execution does not match work")
	}
	for index, input := range execution.Inputs {
		reference := work.InputGeneration.Inputs[index]
		if input.Key != reference.ID || input.Kind != work.Binding.InputKind || input.Role != document.EmbeddingRoleDocument {
			return processingstore.EmbeddingInputGenerationRecord{}, errors.New("embedding execution input order or role drifted")
		}
		if input.Kind == document.EmbeddingInputRenditionChunk {
			if workerHashString(work.Binding.ModelInput.EncodeDocument(input.Text)) != reference.RenderedChecksum {
				return processingstore.EmbeddingInputGenerationRecord{}, errors.New("embedding execution text checksum drifted")
			}
		} else if input.Kind == document.EmbeddingInputFace {
			if embeddingInterfaceNil(input.Source) || input.Box == nil || processingstore.FaceEmbeddingChecksum(input.Source.Metadata().SHA256, processingstore.PhotoFace{FaceID: input.Key, Box: *input.Box}) != reference.RenderedChecksum {
				return processingstore.EmbeddingInputGenerationRecord{}, errors.New("face embedding input drifted")
			}
		} else if embeddingInterfaceNil(input.Source) || input.Source.Metadata().SHA256 != reference.RenderedChecksum {
			return processingstore.EmbeddingInputGenerationRecord{}, errors.New("embedding execution original checksum drifted")
		}
	}
	if work.Binding.InputKind != document.EmbeddingInputRenditionChunk || work.InputGeneration.GenerationBlobHash == "" {
		return work.InputGeneration, nil
	}
	hydrated, err := processingstore.HydrateEmbeddingInputGeneration(work.InputGeneration, execution.InputGenerationJSON, execution.EvidenceJSON)
	if err != nil {
		return processingstore.EmbeddingInputGenerationRecord{}, err
	}
	return hydrated, nil
}

func buildEmbeddingSet(work EmbeddingWork, result document.EmbeddingResult, now time.Time) (processingstore.EmbeddingSetRecord, []byte, error) {
	keys := make([]string, 0, len(result.Vectors))
	checksums := make([]string, 0, len(result.Vectors))
	values := make([][]float64, 0, len(result.Vectors))
	for index, input := range work.InputGeneration.Inputs {
		if work.Binding.InputKind == document.EmbeddingInputFace && result.Vectors[index].Values == nil {
			continue
		}
		keys = append(keys, input.ID)
		checksums = append(checksums, input.RenderedChecksum)
		row := make([]float64, len(result.Vectors[index].Values))
		for column, value := range result.Vectors[index].Values {
			row[column] = float64(value)
		}
		values = append(values, row)
	}
	set, err := document.NewVectorSetV1(document.VectorSetV1Input{VectorSpaceFingerprint: work.VectorSpaceID,
		Metric: work.Descriptor.Metric, Normalization: work.Descriptor.Normalization,
		Dimension: work.Descriptor.Dimension, InputKeys: keys, InputChecksums: checksums, Values: values})
	if err != nil {
		return processingstore.EmbeddingSetRecord{}, nil, err
	}
	payload, checksum, err := document.EncodeVectorSetV1(set)
	if err != nil {
		return processingstore.EmbeddingSetRecord{}, nil, err
	}
	space := processingstore.EmbeddingVectorSpaceRecord{ID: work.VectorSpaceID,
		ContractVersion: processingstore.EmbeddingVectorSpaceContractV1, Descriptor: work.Descriptor}
	var profile document.ProcessingProfileV1
	if err := json.Unmarshal(work.ProcessingProfile.CanonicalProfile, &profile); err != nil {
		return processingstore.EmbeddingSetRecord{}, nil, err
	}
	_, fingerprints, err := document.CanonicalProfile(profile)
	if err != nil {
		return processingstore.EmbeddingSetRecord{}, nil, err
	}
	if work.VectorSpaceID != fingerprints.VectorSpace[work.Binding.Name] {
		space.ContractVersion = processingstore.EmbeddingVectorSpaceContractV2
	}
	vectorSet := processingstore.EmbeddingVectorSetRecord{ID: checksum, ContractVersion: processingstore.EmbeddingVectorSetContractV1,
		VectorSpaceID: work.VectorSpaceID, PayloadBlobHash: workerHashBytes(payload), PayloadSize: int64(len(payload)),
		PayloadChecksum: checksum, Payload: payload}
	setID := workerHashString("embedding-set/v1\x00" + work.VaultID + "\x00" + work.ContentVersionID + "\x00" +
		work.ProcessingProfile.Fingerprint + "\x00" + work.Binding.Name + "\x00" + string(work.Binding.InputKind) + "\x00" +
		work.InputGeneration.ID + "\x00" + checksum)
	record := processingstore.EmbeddingSetRecord{ID: setID, VaultID: work.VaultID, BindingID: work.Binding.Name,
		InputKind: work.Binding.InputKind, ContentVersionID: work.ContentVersionID,
		ProcessingProfileFingerprint: work.ProcessingProfile.Fingerprint,
		EmbeddingInputFingerprint:    work.EmbeddingInputFingerprint,
		VectorSpace:                  space, InputGeneration: work.InputGeneration, VectorSet: vectorSet, CreatedAt: metadataEmbeddingTime(now)}
	return record, payload, nil
}

func metadataEmbeddingTime(value time.Time) string {
	return value.UTC().Format("2006-01-02T15:04:05.000000000Z")
}
func workerHashString(value string) string { return workerHashBytes([]byte(value)) }
func workerHashBytes(value []byte) string {
	digest := sha256.Sum256(value)
	return hex.EncodeToString(digest[:])
}

func closeEmbeddingInputs(inputs []document.EmbeddingInput) {
	seen := make(map[document.AuthorizedUpload]struct{})
	for _, input := range inputs {
		if embeddingInterfaceNil(input.Source) {
			continue
		}
		if _, exists := seen[input.Source]; exists {
			continue
		}
		seen[input.Source] = struct{}{}
		_ = input.Source.Close()
	}
}

func embeddingInterfaceNil(value any) bool {
	if value == nil {
		return true
	}
	reflected := reflect.ValueOf(value)
	return reflected.Kind() == reflect.Pointer && reflected.IsNil()
}

func (worker *EmbeddingWorker) reuseVectors(ctx context.Context, work EmbeddingWork, generation *processingstore.EmbeddingInputGenerationRecord) (document.EmbeddingResult, bool, error) {
	for after, semanticID := "", worker.semanticVectorIdentity(work.Descriptor); ; {
		retained, err := worker.catalog.FindReusableEmbeddingSet(ctx, work, after, semanticID, !worker.providerSeesOnlyRenderedInput(work.Descriptor))
		if errors.Is(err, corestore.ErrNotFound) {
			return document.EmbeddingResult{}, false, nil
		}
		if err != nil {
			return document.EmbeddingResult{}, false, err
		}
		after = retained.ID
		if retained.VectorSet.PayloadSize > worker.maxVectorBlobBytes {
			continue
		}
		payload, err := readExactEmbeddingBlob(ctx, worker.generationBlobs, retained.VectorSet.PayloadBlobHash, retained.VectorSet.PayloadSize)
		if err != nil {
			continue
		}
		decoded, err := processingstore.ValidateReusableEmbeddingPayload(retained, payload)
		if err != nil || len(decoded.InputKeys) > worker.maxRows || decoded.Dimension > worker.maxDimensions {
			continue
		}
		if work.Binding.InputKind == document.EmbeddingInputRenditionChunk {
			*generation, err = hydrateEmbeddingGeneration(ctx, worker.generationBlobs, work.InputGeneration)
			if err != nil {
				return document.EmbeddingResult{}, false, err
			}
			if !worker.providerSeesOnlyRenderedInput(work.Descriptor) {
				currentInputs, err := embeddingGenerationInputs(*generation, work.Descriptor.ModelInput)
				if err != nil {
					return document.EmbeddingResult{}, false, err
				}
				retainedGeneration, err := hydrateEmbeddingGeneration(ctx, worker.generationBlobs, retained.InputGeneration)
				if err != nil {
					continue
				}
				if retainedInputs, err := embeddingGenerationInputs(retainedGeneration, work.Descriptor.ModelInput); err != nil || !sameEmbeddingInputMetadata(currentInputs, retainedInputs) {
					continue
				}
			}
		}
		result := document.EmbeddingResult{Vectors: make([]document.EmbeddingVector, len(decoded.InputKeys))}
		for i, key := range decoded.InputKeys {
			result.Vectors[i] = document.EmbeddingVector{Key: key, Values: decoded.Vectors[i]}
		}
		if work.Binding.InputKind == document.EmbeddingInputFace {
			byKey := make(map[string][]float32, len(result.Vectors))
			for _, v := range result.Vectors {
				byKey[v.Key] = v.Values
			}
			result.Vectors = make([]document.EmbeddingVector, len(work.InputGeneration.Inputs))
			for i, input := range work.InputGeneration.Inputs {
				result.Vectors[i] = document.EmbeddingVector{Key: input.ID, Values: byKey[input.ID]}
			}
		}
		return result, true, nil
	}
}

func sameEmbeddingInputMetadata(a, b []document.EmbeddingInput) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !slices.Equal(a[i].HeadingPath, b[i].HeadingPath) || !slices.Equal(a[i].SourceSpans, b[i].SourceSpans) {
			return false
		}
	}
	return true
}

// These adapters keep keys local and send rendered input without them.
func (worker *EmbeddingWorker) providerSeesOnlyRenderedInput(descriptor document.EmbeddingDescriptor) bool {
	runtime := worker.providerRuntime(descriptor)
	if runtime == nil {
		return false
	}
	switch runtime.provider.(type) {
	case *openaicompat.Client, *openai.Client, *document.LocalPhotoProvider, *cohere.Client, *gemini.Client:
		return true
	default:
		return false
	}
}

func (worker *EmbeddingWorker) providerRuntime(descriptor document.EmbeddingDescriptor) *ProviderEmbeddingRuntime {
	runtime, ok := worker.runtime.(*ProviderEmbeddingRuntime)
	if !ok {
		registry, ok := worker.runtime.(*EmbeddingRuntimeRegistry)
		if !ok {
			return nil
		}
		registry.mu.RLock()
		runtime, _ = registry.runtimes[descriptor.Fingerprint].(*ProviderEmbeddingRuntime)
		registry.mu.RUnlock()
	}
	return runtime
}

func (worker *EmbeddingWorker) semanticVectorIdentity(descriptor document.EmbeddingDescriptor) string {
	runtime := worker.providerRuntime(descriptor)
	if runtime == nil || !reflect.DeepEqual(runtime.provider.Descriptor(), descriptor) {
		return ""
	}
	identity, ok := runtime.provider.(document.EmbeddingVectorIdentityProvider)
	if !ok {
		return ""
	}
	id, err := identity.VectorIdentity()
	if err != nil {
		return ""
	}
	return id
}
