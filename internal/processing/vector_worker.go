package processing

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/jobs"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/vectorindex"
	docsqlite "go.kenn.io/docbank/sqlite"
	"go.kenn.io/kit/packstore"
)

// VectorIndexTransientError reports temporary storage failures (such as a busy
// SQLite database or transient packstore unavailability) that a later scan can
// retry in place instead of replacing a live vector index generation. Physical
// corruption and lost ownership remain non-transient.
func VectorIndexTransientError(isBusy func(error) bool) func(error) bool {
	return func(err error) bool {
		if errors.Is(err, packstore.ErrPhysicalCorrupt) || errors.Is(err, packstore.ErrStoreFenced) {
			return false
		}
		if isBusy != nil && isBusy(err) {
			return true
		}
		return errors.Is(err, packstore.ErrStoreUnavailable)
	}
}

var ErrVectorIndexCandidateInvalid = errors.New("vector index candidate is invalid")

type UnavailableVectorSet = processingstore.VectorIndexUnavailableSet
type UnavailableVectorCoverage = processingstore.VectorIndexUnavailableCoverage

type UnsupportedVectorSpace struct {
	VectorSpaceID string
	Reason        string
}

type IndexRestoreReport struct {
	Rebuilt     []processingstore.VectorIndexGenerationRecord
	Unavailable []UnavailableVectorCoverage
	Unsupported []UnsupportedVectorSpace
}

type VectorIndexCatalog interface {
	VectorIndexAvailable(ctx context.Context) (bool, error)
	RetireEmptyVectorIndexHead(ctx context.Context, vectorSpaceID string, at time.Time) error
	AbandonVectorIndexBuild(ctx context.Context, claim processingstore.VectorIndexBuildClaim, at time.Time) error
	CaptureVectorIndexSource(ctx context.Context, vectorSpaceID string) (processingstore.VectorIndexSource, error)
	CaptureVectorIndexSourceChecksum(ctx context.Context, vectorSpaceID string) (string, error)
	ListVectorIndexSpaces(ctx context.Context) ([]string, error)
	ClaimVectorIndexBuild(ctx context.Context, vectorSpaceID, sourceChecksum, owner string, at time.Time, lease time.Duration) (processingstore.VectorIndexBuildClaim, bool, error)
	RenewVectorIndexBuild(ctx context.Context, claim processingstore.VectorIndexBuildClaim, at time.Time, lease time.Duration) (processingstore.VectorIndexBuildClaim, error)
	PrepareVectorIndexUpdate(ctx context.Context, claim processingstore.VectorIndexBuildClaim, source processingstore.VectorIndexSource, rebuild bool, at time.Time) (processingstore.VectorIndexUpdate, error)
	RemoveVectorIndexSets(ctx context.Context, claim processingstore.VectorIndexBuildClaim, generationID string, setIDs []string, at time.Time) error
	SaveVectorIndexSets(ctx context.Context, claim processingstore.VectorIndexBuildClaim, generationID string, sets []processingstore.IndexedVectorSet, at time.Time) error
	PublishVectorIndexGeneration(ctx context.Context, claim processingstore.VectorIndexBuildClaim, generationID string, at time.Time) (processingstore.VectorIndexGenerationRecord, error)
	ActiveVectorIndexHead(ctx context.Context, vectorSpaceID string) (processingstore.VectorIndexHead, error)
	ActiveVectorIndexGeneration(ctx context.Context, vectorSpaceID string) (processingstore.VectorIndexGenerationRecord, error)
	VectorIndexGenerationIntact(ctx context.Context, generationID string) (bool, error)
	AcquireVectorIndexGeneration(ctx context.Context, vectorSpaceID, owner string, at time.Time, lease time.Duration) (processingstore.VectorIndexReaderLease, error)
	OpenVectorIndexView(ctx context.Context, generation processingstore.VectorIndexGenerationRecord) (*processingstore.VectorIndexView, error)
	ReleaseVectorIndexGeneration(ctx context.Context, leaseID string, fencingToken int64, at time.Time) error
	ReclaimVectorIndexGenerations(ctx context.Context, at time.Time) (int, error)
	ReplaceVectorIndexUnavailableCoverage(ctx context.Context, coverage []processingstore.VectorIndexUnavailableCoverage) error
	RecordVectorIndexUnsupportedSpace(ctx context.Context, claim processingstore.VectorIndexBuildClaim, reason string, at time.Time) error
}

type IndexWorkerConfig struct {
	// Mutate admits short-lived work through the owner's maintenance gate.
	// An exclusively owned restore target may execute the callback directly.
	Mutate func(context.Context, func() error) error
	// Retryable reports errors after which Run scans again after a backoff;
	// nil makes errors terminal.
	Retryable func(error) bool
	// Transient reports errors that a later attempt fixes, such as a busy or
	// unavailable store. Such an error stops a scan instead of being reported
	// for one space, and does not replace a generation an in-place update
	// failed on. When nil, NewIndexWorker defaults to VectorIndexTransientError
	// using Catalog's SQLite driver busy check when available.
	Transient     func(error) bool
	ReadVectorSet func(context.Context, processingstore.VectorIndexMember) ([]byte, error)
	Catalog       VectorIndexCatalog
	Owner         string
	BuildLease    time.Duration
	ReaderLease   time.Duration
	IdleDelay     time.Duration
	Clock         func() time.Time
}

type indexBuildCall struct {
	done     chan struct{}
	verified bool
	record   processingstore.VectorIndexGenerationRecord
	err      error
}

type IndexWorker struct {
	mutate        func(context.Context, func() error) error
	retryable     func(error) bool
	transient     func(error) bool
	readVectorSet func(context.Context, processingstore.VectorIndexMember) ([]byte, error)
	catalog       VectorIndexCatalog
	owner         string
	buildLease    time.Duration
	readerLease   time.Duration
	idleDelay     time.Duration
	clock         func() time.Time

	mu                sync.Mutex
	inflight          map[string]*indexBuildCall
	pendingAbandons   []processingstore.VectorIndexBuildClaim
	unsupportedSpaces map[string]unsupportedSpaceMemo
	// rebuilt records that a scan started an index rebuild since Run last
	// waited between scans.
	rebuilt atomic.Bool
}

type unsupportedSpaceMemo struct {
	checksum string
	err      error
}

type sqliteDriverCatalog interface {
	SQLiteDriver() docsqlite.Driver
}

func NewIndexWorker(config IndexWorkerConfig) (*IndexWorker, error) {
	if config.Mutate == nil {
		return nil, errors.New("vector index mutation admission is required")
	}
	if config.Catalog == nil {
		return nil, errors.New("vector index catalog is required")
	}
	if config.ReadVectorSet == nil {
		return nil, errors.New("vector index payload reader is required")
	}
	if config.Owner == "" {
		return nil, errors.New("vector index worker owner is required")
	}
	if config.BuildLease <= 0 || config.ReaderLease <= 0 || config.IdleDelay <= 0 {
		return nil, errors.New("vector index worker durations must be positive")
	}
	if config.Clock == nil {
		config.Clock = corestore.Now
	}
	if config.Transient == nil {
		var isBusy func(error) bool
		if provider, ok := config.Catalog.(sqliteDriverCatalog); ok {
			if driver := provider.SQLiteDriver(); driver != nil {
				isBusy = driver.IsBusy
			}
		}
		config.Transient = VectorIndexTransientError(isBusy)
	}
	return &IndexWorker{mutate: config.Mutate, retryable: config.Retryable, transient: config.Transient, readVectorSet: config.ReadVectorSet, catalog: config.Catalog, owner: config.Owner,
		buildLease: config.BuildLease, readerLease: config.ReaderLease,
		idleDelay: config.IdleDelay, clock: config.Clock,
		inflight: make(map[string]*indexBuildCall), unsupportedSpaces: make(map[string]unsupportedSpaceMemo)}, nil
}

// Rebuild explicitly reconciles vectorSpaceID and verifies stored vector
// coverage before trusting an existing published generation, recovering from
// lost or damaged vector storage even when source membership is unchanged.
func (worker *IndexWorker) Rebuild(ctx context.Context, vectorSpaceID string) (processingstore.VectorIndexGenerationRecord, error) {
	return worker.runBuild(ctx, vectorSpaceID, true)
}

// sync performs a routine incremental update for vectorSpaceID without
// scanning every existing indexed vector set up front. If an in-place update
// encounters damaged storage, rebuildAfter still recovers by building a
// replacement generation.
func (worker *IndexWorker) sync(ctx context.Context, vectorSpaceID string) (processingstore.VectorIndexGenerationRecord, error) {
	return worker.runBuild(ctx, vectorSpaceID, false)
}

func (worker *IndexWorker) runBuild(ctx context.Context, vectorSpaceID string, verifyIntact bool) (processingstore.VectorIndexGenerationRecord, error) {
	for {
		worker.mu.Lock()
		if call := worker.inflight[vectorSpaceID]; call != nil {
			worker.mu.Unlock()
			select {
			case <-ctx.Done():
				return processingstore.VectorIndexGenerationRecord{}, ctx.Err()
			case <-call.done:
				if !verifyIntact || call.verified {
					return call.record, call.err
				}
				continue
			}
		}
		call := &indexBuildCall{done: make(chan struct{}), verified: verifyIntact}
		worker.inflight[vectorSpaceID] = call
		worker.mu.Unlock()

		call.record, call.err = worker.rebuild(ctx, vectorSpaceID, verifyIntact)
		worker.mu.Lock()
		delete(worker.inflight, vectorSpaceID)
		close(call.done)
		worker.mu.Unlock()
		return call.record, call.err
	}
}

type unavailableVectorSourceError struct{ coverage UnavailableVectorCoverage }

func (err *unavailableVectorSourceError) Error() string {
	return fmt.Sprintf("vector space %s has %d unavailable canonical vector sets",
		err.coverage.VectorSpaceID, len(err.coverage.Missing))
}

type abandonFailedError struct{ cause, cleanup error }

func (err *abandonFailedError) Error() string {
	return fmt.Sprintf("abandoning failed vector index build (%v): %v", err.cause, err.cleanup)
}

// The supervised worker must still report and retry failed cleanup.
func (err *abandonFailedError) Unwrap() error { return err.cleanup }

func lostBuildRace(err error) bool {
	if failed, ok := errors.AsType[*abandonFailedError](err); ok {
		err = failed.cause
	}
	return errors.Is(err, processingstore.ErrVectorIndexBuildInProgress) ||
		errors.Is(err, processingstore.ErrVectorIndexBuildFenced) ||
		errors.Is(err, processingstore.ErrVectorIndexSourceStale)
}

func (worker *IndexWorker) rebuild(ctx context.Context, vectorSpaceID string, verifyIntact bool) (_ processingstore.VectorIndexGenerationRecord, retErr error) {
	source, err := worker.catalog.CaptureVectorIndexSource(ctx, vectorSpaceID)
	if errors.Is(err, corestore.ErrNotFound) {
		if err := worker.mutate(ctx, func() error {
			if err := worker.catalog.RetireEmptyVectorIndexHead(ctx, vectorSpaceID, worker.clock().UTC()); err != nil {
				return err
			}
			_, err := worker.catalog.ReclaimVectorIndexGenerations(ctx, worker.clock().UTC())
			return err
		}); err != nil {
			return processingstore.VectorIndexGenerationRecord{}, err
		}
		return processingstore.VectorIndexGenerationRecord{}, corestore.ErrNotFound
	}
	if err != nil {
		return processingstore.VectorIndexGenerationRecord{}, err
	}
	forceRebuild := false
	if active, activeErr := worker.catalog.ActiveVectorIndexGeneration(ctx, vectorSpaceID); activeErr == nil &&
		active.SourceManifestChecksum != "" {
		if verifyIntact {
			intact, checkErr := worker.catalog.VectorIndexGenerationIntact(ctx, active.ID)
			if checkErr != nil {
				return processingstore.VectorIndexGenerationRecord{}, checkErr
			}
			if intact {
				if active.SourceManifestChecksum == source.ManifestChecksum {
					return active, nil
				}
			} else {
				forceRebuild = true
			}
		} else if active.SourceManifestChecksum == source.ManifestChecksum {
			return active, nil
		}
	}
	var claim processingstore.VectorIndexBuildClaim
	var claimed bool
	err = worker.mutate(ctx, func() error {
		var err error
		claim, claimed, err = worker.catalog.ClaimVectorIndexBuild(ctx, vectorSpaceID,
			source.ManifestChecksum, worker.owner, worker.clock().UTC(), worker.buildLease)
		return err
	})
	if err != nil {
		return processingstore.VectorIndexGenerationRecord{}, err
	}
	if !claimed {
		return processingstore.VectorIndexGenerationRecord{}, processingstore.ErrVectorIndexBuildInProgress
	}
	defer func() {
		if retErr != nil {
			// Live work waits for maintenance with its own context. Start the
			// cleanup timeout only after admission; a long repack is not a
			// failed catalog write. Cancelled work gets bounded best effort.
			admissionCtx := ctx
			if ctx.Err() != nil {
				var cancel context.CancelFunc
				admissionCtx, cancel = context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
				defer cancel()
			}
			if cleanupErr := worker.mutate(admissionCtx, func() error {
				cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
				defer cancel()
				return worker.catalog.AbandonVectorIndexBuild(cleanupCtx, claim, worker.clock().UTC())
			}); cleanupErr != nil {
				worker.mu.Lock()
				worker.pendingAbandons = append(worker.pendingAbandons, claim)
				worker.mu.Unlock()
				retErr = &abandonFailedError{cause: retErr, cleanup: cleanupErr}
			}
		}
	}()
	record, inPlace, err := worker.update(ctx, &claim, source, forceRebuild)
	if err != nil && inPlace && worker.rebuildAfter(ctx, err) {
		// The published generation could not be brought up to date in place.
		// Build a replacement; searches keep the old head until it publishes.
		record, _, err = worker.update(ctx, &claim, source, true)
	}
	if errors.Is(err, processingstore.ErrVectorIndexSpaceUnsupported) {
		// Record the unsupported outcome against this exact source manifest
		// while the build claim is still held, so pending-work checks allow
		// idle shutdown until authoritative membership changes.
		if recordErr := worker.mutate(ctx, func() error {
			return worker.catalog.RecordVectorIndexUnsupportedSpace(ctx, claim, err.Error(), worker.clock().UTC())
		}); recordErr != nil && !errors.Is(recordErr, processingstore.ErrVectorIndexBuildFenced) {
			return processingstore.VectorIndexGenerationRecord{}, recordErr
		}
	}
	return record, err
}

// rebuildAfter reports whether an in-place update failed because the stored
// generation is unusable, rather than because of the source, the claim, or a
// transient condition a retry fixes.
func (worker *IndexWorker) rebuildAfter(ctx context.Context, err error) bool {
	if ctx.Err() != nil || worker.transient != nil && worker.transient(err) {
		return false
	}
	if _, missing := errors.AsType[*unavailableVectorSourceError](err); missing {
		return false
	}
	// A payload that is not its canonical vector set, or a space whose shape
	// the backend cannot index, fails a rebuild the same way.
	for _, target := range []error{processingstore.ErrVectorIndexBuildFenced, processingstore.ErrVectorIndexSourceStale,
		processingstore.ErrVectorIndexBuildInProgress, processingstore.ErrVectorIndexBackendUnavailable,
		processingstore.ErrVectorIndexSpaceUnsupported, ErrVectorIndexCandidateInvalid} {
		if errors.Is(err, target) {
			return false
		}
	}
	return true
}

// vectorIndexSaveBatchRows bounds the rows read and saved per batch, which
// bounds the update's memory and the time each batch holds mutation admission.
const vectorIndexSaveBatchRows = 8192

// update brings one generation to the claimed source membership and
// publishes it. inPlace reports that it changed the published generation.
func (worker *IndexWorker) update(ctx context.Context, claim *processingstore.VectorIndexBuildClaim, source processingstore.VectorIndexSource,
	rebuild bool,
) (_ processingstore.VectorIndexGenerationRecord, inPlace bool, _ error) {
	var plan processingstore.VectorIndexUpdate
	err := worker.mutate(ctx, func() error {
		var err error
		plan, err = worker.catalog.PrepareVectorIndexUpdate(ctx, *claim, source, rebuild, worker.clock().UTC())
		return err
	})
	inPlace = err == nil && !plan.Created
	if err != nil {
		return processingstore.VectorIndexGenerationRecord{}, inPlace, err
	}
	if err := worker.mutate(ctx, func() error {
		return worker.catalog.RemoveVectorIndexSets(ctx, *claim, plan.GenerationID, plan.Remove, worker.clock().UTC())
	}); err != nil {
		return processingstore.VectorIndexGenerationRecord{}, inPlace, err
	}
	coverage := UnavailableVectorCoverage{VectorSpaceID: source.VectorSpaceID,
		SourceManifestChecksum: source.ManifestChecksum, ExternalReembeddingRequired: true}
	var batch []processingstore.IndexedVectorSet
	rows := 0
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		err := worker.mutate(ctx, func() error {
			// Renew once a third of the lease has passed, counting the time
			// since the claim, so slow planning or removal cannot let it lapse.
			if now := worker.clock().UTC(); claim.ExpiresAt.Sub(now) < worker.buildLease*2/3 {
				next, err := worker.catalog.RenewVectorIndexBuild(ctx, *claim, now, worker.buildLease)
				if err != nil {
					return err
				}
				*claim = next
			}
			return worker.catalog.SaveVectorIndexSets(ctx, *claim, plan.GenerationID, batch, worker.clock().UTC())
		})
		batch, rows = batch[:0], 0
		return err
	}
	for _, member := range plan.Add {
		set, err := worker.loadVectorSet(ctx, source, member)
		if errors.Is(err, processingstore.ErrVectorSetUnavailable) {
			for _, logical := range source.Members {
				if logical.VectorSetID == member.VectorSetID {
					coverage.Missing = append(coverage.Missing, UnavailableVectorSet{
						EmbeddingSetID: logical.EmbeddingSetID, VectorSetID: member.VectorSetID,
						PayloadBlobHash: logical.PayloadBlobHash})
				}
			}
			continue
		}
		if err != nil {
			return processingstore.VectorIndexGenerationRecord{}, inPlace, err
		}
		batch = append(batch, processingstore.IndexedVectorSet{VectorSetID: member.VectorSetID, Set: set})
		if rows += len(set.Vectors); rows >= vectorIndexSaveBatchRows {
			if err := flush(); err != nil {
				return processingstore.VectorIndexGenerationRecord{}, inPlace, err
			}
		}
	}
	if err := flush(); err != nil {
		return processingstore.VectorIndexGenerationRecord{}, inPlace, err
	}
	if len(coverage.Missing) != 0 {
		return processingstore.VectorIndexGenerationRecord{}, inPlace, &unavailableVectorSourceError{coverage: coverage}
	}
	var record processingstore.VectorIndexGenerationRecord
	err = worker.mutate(ctx, func() error {
		var err error
		record, err = worker.catalog.PublishVectorIndexGeneration(ctx, *claim, plan.GenerationID, worker.clock().UTC())
		if err != nil {
			return err
		}
		if _, err := worker.catalog.ReclaimVectorIndexGenerations(ctx, worker.clock().UTC()); err != nil {
			return fmt.Errorf("reclaiming vector index generations: %w", err)
		}
		return nil
	})
	return record, inPlace, err
}

// loadVectorSet reads one canonical vector set and checks that it is the exact
// payload the source names.
func (worker *IndexWorker) loadVectorSet(ctx context.Context, source processingstore.VectorIndexSource, member processingstore.VectorIndexMember) (document.VectorSetV1, error) {
	payload, err := worker.readVectorSet(ctx, member)
	if err != nil {
		return document.VectorSetV1{}, err
	}
	set, _, err := document.DecodeVectorSetV1(payload, document.VectorBounds{
		MaxRows: 100_000, MaxDimension: 1_048_576, MaxBytes: len(payload)})
	if err != nil {
		return document.VectorSetV1{}, fmt.Errorf("%w: decoding canonical vector set %s: %w", ErrVectorIndexCandidateInvalid, member.VectorSetID, err)
	}
	canonical, checksum, err := document.EncodeVectorSetV1(set)
	if err != nil || checksum != member.VectorSetID || !bytes.Equal(canonical, payload) ||
		set.VectorSpaceFingerprint != source.VectorSpaceID {
		return document.VectorSetV1{}, errors.Join(ErrVectorIndexCandidateInvalid,
			errors.New("vector index source payload is not exact canonical authority"))
	}
	return set, nil
}

// Restore rebuilds every vector space's index from retained vector sets,
// without an embedding provider, and reports the sets whose payloads are
// missing. A vault that cannot hold an index restores none.
func (worker *IndexWorker) Restore(ctx context.Context) (IndexRestoreReport, error) {
	if available, err := worker.catalog.VectorIndexAvailable(ctx); err != nil || !available {
		return IndexRestoreReport{}, err
	}
	spaces, err := worker.catalog.ListVectorIndexSpaces(ctx)
	if err != nil {
		return IndexRestoreReport{}, err
	}
	slices.Sort(spaces)
	report := IndexRestoreReport{}
	for _, space := range spaces {
		record, err := worker.Rebuild(ctx, space)
		if errors.Is(err, corestore.ErrNotFound) {
			continue
		}
		if unavailable, ok := errors.AsType[*unavailableVectorSourceError](err); ok {
			report.Unavailable = append(report.Unavailable, unavailable.coverage)
			continue
		}
		if errors.Is(err, processingstore.ErrVectorIndexSpaceUnsupported) {
			// Retained vectors remain valid even when a space exceeds this
			// backend's index dimension ceiling. Skip only the disposable
			// index so restore finishes and rebuilds supported spaces.
			report.Unsupported = append(report.Unsupported, UnsupportedVectorSpace{
				VectorSpaceID: space, Reason: err.Error(),
			})
			continue
		}
		if err != nil {
			return report, err
		}
		report.Rebuilt = append(report.Rebuilt, record)
	}
	if err := worker.mutate(ctx, func() error {
		return worker.catalog.ReplaceVectorIndexUnavailableCoverage(ctx, report.Unavailable)
	}); err != nil {
		return report, err
	}
	return report, nil
}

type IndexLease struct {
	mutate     func(context.Context, func() error) error
	catalog    VectorIndexCatalog
	lease      processingstore.VectorIndexReaderLease
	opened     *processingstore.VectorIndexView
	clock      func() time.Time
	once       sync.Once
	releaseErr error
}

func (worker *IndexWorker) Acquire(ctx context.Context, vectorSpaceID, owner string) (*IndexLease, error) {
	var lease processingstore.VectorIndexReaderLease
	err := worker.mutate(ctx, func() error {
		var err error
		lease, err = worker.catalog.AcquireVectorIndexGeneration(ctx, vectorSpaceID, owner, worker.clock().UTC(), worker.readerLease)
		return err
	})
	if err != nil {
		return nil, err
	}
	opened, err := worker.catalog.OpenVectorIndexView(ctx, lease.Generation)
	if err != nil {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		cleanupErr := worker.mutate(cleanupCtx, func() error {
			return worker.catalog.ReleaseVectorIndexGeneration(cleanupCtx, lease.ID, lease.FencingToken, worker.clock().UTC())
		})
		return nil, errors.Join(err, cleanupErr)
	}
	return &IndexLease{mutate: worker.mutate, catalog: worker.catalog, lease: lease, opened: opened, clock: worker.clock}, nil
}

// Search returns the k nearest rows of the leased generation.
func (lease *IndexLease) Search(ctx context.Context, query []float32, k int) ([]vectorindex.Neighbor, error) {
	if lease == nil || lease.opened == nil {
		return nil, errors.New("vector index reader lease is not open")
	}
	return lease.opened.Search(ctx, query, k)
}

func (lease *IndexLease) Release(ctx context.Context) error {
	if lease == nil {
		return nil
	}
	lease.once.Do(func() {
		lease.releaseErr = lease.mutate(ctx, func() error {
			if err := lease.catalog.ReleaseVectorIndexGeneration(ctx, lease.lease.ID, lease.lease.FencingToken, lease.clock().UTC()); err != nil {
				return err
			}
			_, err := lease.catalog.ReclaimVectorIndexGenerations(ctx, lease.clock().UTC())
			return err
		})
	})
	return lease.releaseErr
}

const workerRetryMaxDelay = 2 * time.Minute

// waitRetry shows err on the supervised job, waits *delay, then doubles it up
// to workerRetryMaxDelay.
func waitRetry(ctx context.Context, err error, delay *time.Duration) error {
	jobs.ReportErrorSummary(ctx, err, "Last attempt failed; retrying automatically.")
	if err := jobs.Wait(ctx, *delay); err != nil {
		return err
	}
	*delay = min(*delay*2, workerRetryMaxDelay)
	return nil
}

func (worker *IndexWorker) Run(ctx context.Context) error {
	jobs.ReportBusy(ctx, false)
	failures := 0
	for {
		err := worker.scan(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			failures++
			if worker.retryable == nil || !worker.retryable(err) {
				return err
			}
			jobs.ReportErrorSummary(ctx, err, "Last attempt failed; retrying automatically.")
			delay := min(worker.idleDelay*time.Duration(1<<min(failures-1, 15)), 30*time.Second)
			if err := jobs.Wait(ctx, delay); err != nil {
				return err
			}
			continue
		}
		// scan reports broken spaces itself, which also clears a retry error.
		failures = 0
		if err := jobs.Idle(ctx, worker.idleDelay, worker.rebuilt.Swap(false)); err != nil {
			return err
		}
	}
}

func (worker *IndexWorker) scan(ctx context.Context) error {
	worker.mu.Lock()
	pending := append([]processingstore.VectorIndexBuildClaim(nil), worker.pendingAbandons...)
	worker.mu.Unlock()
	for _, claim := range pending {
		if err := worker.mutate(ctx, func() error {
			return worker.catalog.AbandonVectorIndexBuild(ctx, claim, worker.clock().UTC())
		}); err != nil {
			return fmt.Errorf("abandoning failed vector index build: %w", err)
		}
		worker.mu.Lock()
		worker.pendingAbandons = worker.pendingAbandons[1:]
		worker.mu.Unlock()
	}
	available, err := worker.catalog.VectorIndexAvailable(ctx)
	if err != nil {
		return fmt.Errorf("opening vector index storage: %w", err)
	}
	if !available {
		// Without pgvector, semantic search is off and there is nothing to build.
		jobs.ReportError(ctx, nil)
		return nil
	}
	spaces, err := worker.catalog.ListVectorIndexSpaces(ctx)
	if err != nil {
		return fmt.Errorf("listing vector index spaces: %w", err)
	}
	var unavailable []UnavailableVectorCoverage
	var failed []error
	for _, space := range spaces {
		err := worker.refresh(ctx, space)
		if missing, ok := errors.AsType[*unavailableVectorSourceError](err); ok {
			unavailable = append(unavailable, missing.coverage)
			continue
		}
		if err == nil || errors.Is(err, corestore.ErrNotFound) || errors.Is(err, processingstore.ErrVectorIndexBuildInProgress) ||
			errors.Is(err, processingstore.ErrVectorIndexBuildFenced) || errors.Is(err, processingstore.ErrVectorIndexSourceStale) {
			continue
		}
		if ctx.Err() != nil || worker.transient != nil && worker.transient(err) {
			return fmt.Errorf("rebuilding vector index %s: %w", space, err)
		}
		// One broken space must not stop indexing for the others. The next
		// scan retries it; the job reports it until then.
		failed = append(failed, fmt.Errorf("vector space %s: %w", space, err))
	}
	err = worker.mutate(ctx, func() error {
		if err := worker.catalog.ReplaceVectorIndexUnavailableCoverage(ctx, unavailable); err != nil {
			return err
		}
		_, err := worker.catalog.ReclaimVectorIndexGenerations(ctx, worker.clock().UTC())
		return err
	})
	if err != nil {
		return fmt.Errorf("reclaiming vector index generations: %w", err)
	}
	jobs.ReportError(ctx, errors.Join(failed...))
	return nil
}

// refresh updates a space whose published head does not match its current
// membership.
func (worker *IndexWorker) refresh(ctx context.Context, space string) error {
	checksum, err := worker.catalog.CaptureVectorIndexSourceChecksum(ctx, space)
	if err != nil && !errors.Is(err, corestore.ErrNotFound) {
		return err
	}
	head, headErr := worker.catalog.ActiveVectorIndexHead(ctx, space)
	if headErr != nil && !errors.Is(headErr, corestore.ErrNotFound) {
		return headErr
	}
	if err == nil {
		if headErr == nil && head.SourceManifestChecksum == checksum {
			worker.mu.Lock()
			delete(worker.unsupportedSpaces, space)
			worker.mu.Unlock()
			return nil
		}
		worker.mu.Lock()
		memo, skipped := worker.unsupportedSpaces[space]
		worker.mu.Unlock()
		if skipped && memo.checksum == checksum {
			// Avoid churning build claims/abandons every scan tick while the
			// space's unsupported source membership is unchanged.
			return memo.err
		}
	}
	jobs.ReportBusy(ctx, true)
	_, rebuildErr := worker.sync(ctx, space)
	madeProgress := rebuildErr == nil || (headErr == nil && errors.Is(rebuildErr, corestore.ErrNotFound))
	jobs.ReportIdle(ctx, madeProgress)
	if rebuildErr == nil || errors.Is(rebuildErr, corestore.ErrNotFound) {
		worker.mu.Lock()
		delete(worker.unsupportedSpaces, space)
		worker.mu.Unlock()
		// Only a published or retired head is progress. A space that keeps
		// failing must not keep Settle polling.
		worker.rebuilt.Store(true)
	} else if errors.Is(rebuildErr, processingstore.ErrVectorIndexSpaceUnsupported) && err == nil {
		worker.mu.Lock()
		worker.unsupportedSpaces[space] = unsupportedSpaceMemo{checksum: checksum, err: rebuildErr}
		worker.mu.Unlock()
	}
	return rebuildErr
}
