package processing

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/media"
	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/jobs"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/sqlite"
	"go.kenn.io/docbank/sqlite/modernc"
)

func TestRenditionWorkerPublishesNormalizedBuildAndAllAuthorizedWaiters(t *testing.T) {
	t.Parallel()
	checkRenditionWorkerPublishesNormalizedBuildAndAllAuthorizedWaiters(t, newPublicationFixture)
}

func checkRenditionWorkerPublishesNormalizedBuildAndAllAuthorizedWaiters(t *testing.T, newFixture publicationFixtureFactory) {
	t.Helper()
	fixture := newFixture(t)
	provider := newWorkerProvider(t)
	profile := workerProcessingProfile(t, provider.Descriptor())
	fixture.profile = profile
	request := workerJobRequest(fixture.versionID, profile, provider.Descriptor())
	grantWorkerConsent(t, fixture.catalog, request)
	job, _, err := fixture.catalog.EnqueueRenditionJob(t.Context(), request)
	require.NoError(t, err)
	second, err := fixture.catalog.CreateFile(t.Context(), fixture.catalog.RootID(),
		"same-source.pdf", fixture.mustSourceHash(), int64(len(workerSourceBytes)), "application/pdf")
	require.NoError(t, err)
	request.ContentVersionID = second.CurrentVersionID
	_, _, err = fixture.catalog.EnqueueRenditionJob(t.Context(), request)
	require.NoError(t, err)

	now := time.Now().UTC()
	worker, err := NewRenditionWorker(RenditionWorkerConfig{
		Catalog: fixture.catalog, Blobs: fixture.blobs,
		Runtime: workerRuntime{provider: provider}, Gate: newTestOperationGate(),
		Owner:         "rendition-worker-test",
		LeaseDuration: time.Minute, IdleDelay: time.Millisecond,
		Clock: func() time.Time { return now },
	})
	require.NoError(t, err)
	processed, err := worker.RunOne(t.Context())
	require.NoError(t, err)
	assert.True(t, processed)
	assert.Equal(t, 1, provider.calls)

	current, err := fixture.catalog.RenditionJobByID(t.Context(), job.ID)
	require.NoError(t, err)
	assert.Equal(t, store.RenditionJobCompleted, current.State)
	assert.Equal(t, 2, current.PublishedWaiterCount)
	firstView, err := fixture.catalog.ActiveRendition(
		t.Context(), fixture.versionID, profile.Fingerprint)
	require.NoError(t, err)
	secondView, err := fixture.catalog.ActiveRendition(
		t.Context(), second.CurrentVersionID, profile.Fingerprint)
	require.NoError(t, err)
	assert.Equal(t, job.ID, firstView.Build.ID)
	assert.Equal(t, job.ID, secondView.Build.ID)
	assert.Equal(t, firstView.Build.Artifacts, secondView.Build.Artifacts,
		"version-scoped attachment identity must not enter shared artifact records")
	assert.Equal(t, document.EvidenceDegradedProvenance, firstView.Build.Completeness)

	late, err := fixture.catalog.CreateFile(t.Context(), fixture.catalog.RootID(),
		"late-same-source.pdf", fixture.mustSourceHash(), int64(len(workerSourceBytes)), "application/pdf")
	require.NoError(t, err)
	request.ContentVersionID = late.CurrentVersionID
	reopened, _, err := fixture.catalog.EnqueueRenditionJob(t.Context(), request)
	require.NoError(t, err)
	assert.Equal(t, store.RenditionJobQueued, reopened.State)
	assert.Equal(t, store.RenditionPhaseBuildStaged, reopened.Phase)
	now = time.Now().UTC().Add(time.Second)
	processed, err = worker.RunOne(t.Context())
	require.NoError(t, err)
	assert.True(t, processed)
	assert.Equal(t, 1, provider.calls, "a late waiter must reuse the completed shared build")
	lateView, err := fixture.catalog.ActiveRendition(
		t.Context(), late.CurrentVersionID, profile.Fingerprint)
	require.NoError(t, err)
	assert.Equal(t, job.ID, lateView.Build.ID)

	request.Authorization.Principal = "operator:already-active"
	grantWorkerConsent(t, fixture.catalog, request)
	alreadyActive, waiter, err := fixture.catalog.EnqueueRenditionJob(t.Context(), request)
	require.NoError(t, err)
	assert.Equal(t, store.RenditionJobCompleted, alreadyActive.State)
	assert.Equal(t, "published", waiter.State)
	processed, err = worker.RunOne(t.Context())
	require.NoError(t, err)
	assert.False(t, processed)
	assert.Equal(t, 1, provider.calls)
}

func TestRenditionWorkerHonorsDaemonOperationGateAndCancellation(t *testing.T) {
	t.Parallel()
	for _, cancelWhileHeld := range []bool{false, true} {
		name := "release"
		if cancelWhileHeld {
			name = "cancel"
		}
		t.Run(name, func(t *testing.T) {
			fixture := newPublicationFixture(t)
			provider := newWorkerProvider(t)
			profile := workerProcessingProfile(t, provider.Descriptor())
			fixture.profile = profile
			request := workerJobRequest(fixture.versionID, profile, provider.Descriptor())
			grantWorkerConsent(t, fixture.catalog, request)
			job, _, err := fixture.catalog.EnqueueRenditionJob(t.Context(), request)
			require.NoError(t, err)
			now := time.Now()
			synctest.Test(t, func(t *testing.T) {
				// Queued work keeps the timestamps assigned by the real fixture.
				time.Sleep(time.Until(now))
				synctest.Wait()
				gate := newTestOperationGate()
				held := make(chan struct{})
				release := make(chan struct{})
				maintenanceDone := make(chan error, 1)
				go func() {
					maintenanceDone <- gate.MaintainContext(t.Context(), func() error {
						close(held)
						<-release
						return nil
					})
				}()
				<-held
				ctx, cancel := context.WithCancel(t.Context())
				worker, err := NewRenditionWorker(RenditionWorkerConfig{
					Catalog: fixture.catalog, Blobs: fixture.blobs,
					Runtime: workerRuntime{provider: provider}, Gate: gate,
					Owner: "rendition-worker-gate-test", LeaseDuration: time.Minute,
					IdleDelay: time.Millisecond,
				})
				require.NoError(t, err)
				result := make(chan error, 1)
				go func() {
					_, runErr := worker.RunOne(ctx)
					result <- runErr
				}()
				synctest.Wait()
				require.Zero(t, provider.calls)
				current, err := fixture.catalog.RenditionJobByID(t.Context(), job.ID)
				require.NoError(t, err)
				assert.Equal(t, store.RenditionJobQueued, current.State)
				assert.Zero(t, current.ClaimEpoch,
					"claim and every later physical/catalog mutation stay behind the daemon gate")

				if cancelWhileHeld {
					cancel()
					require.ErrorIs(t, <-result, context.Canceled)
					close(release)
				} else {
					close(release)
					require.NoError(t, <-result)
					cancel()
					assert.Equal(t, 1, provider.calls)
				}
				require.NoError(t, <-maintenanceDone)
			})
		})
	}
}

func TestRenditionWorkerReleasesDaemonGateDuringProviderEgress(t *testing.T) {
	t.Parallel()
	fixture := newPublicationFixture(t)
	provider := newWorkerProvider(t)
	profile := workerProcessingProfile(t, provider.Descriptor())
	fixture.profile = profile
	request := workerJobRequest(fixture.versionID, profile, provider.Descriptor())
	grantWorkerConsent(t, fixture.catalog, request)
	_, _, err := fixture.catalog.EnqueueRenditionJob(t.Context(), request)
	require.NoError(t, err)
	now := time.Now()
	synctest.Test(t, func(t *testing.T) {
		// Queued work keeps the timestamps assigned by the real fixture.
		time.Sleep(time.Until(now))
		synctest.Wait()
		provider.renderStarted = make(chan struct{})
		provider.renderRelease = make(chan struct{}, 1)
		t.Cleanup(func() {
			select {
			case provider.renderRelease <- struct{}{}:
			default:
			}
		})
		gate := newTestOperationGate()
		worker, err := NewRenditionWorker(RenditionWorkerConfig{
			Catalog: fixture.catalog, Blobs: fixture.blobs,
			Runtime: workerRuntime{provider: provider}, Gate: gate,
			Owner: "rendition-worker-provider-gate-test", LeaseDuration: time.Minute,
			IdleDelay: time.Millisecond,
		})
		require.NoError(t, err)

		workerDone := make(chan error, 1)
		go func() {
			_, runErr := worker.RunOne(t.Context())
			workerDone <- runErr
		}()
		synctest.Wait()
		select {
		case <-provider.renderStarted:
		default:
			require.FailNow(t, "provider call did not start")
		}

		maintenanceDone := make(chan error, 1)
		go func() {
			maintenanceDone <- gate.MaintainContext(t.Context(), func() error { return nil })
		}()
		synctest.Wait()
		select {
		case err := <-maintenanceDone:
			require.NoError(t, err)
		default:
			require.FailNow(t, "maintenance remained blocked by provider egress")
		}
		provider.renderRelease <- struct{}{}
		require.NoError(t, <-workerDone)
	})
}

func TestRenditionWorkerFencesConsentRevocationThroughProviderExecution(t *testing.T) {
	t.Parallel()
	for _, resumable := range []bool{false, true} {
		name := "render"
		if resumable {
			name = "render resumable"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			// The fence's waiters block on channels, so synctest.Wait
			// returns while a revocation waits for the provider call.
			synctest.Test(t, func(t *testing.T) {
				testRenditionWorkerFencesConsentRevocationThroughProviderExecution(t, resumable)
			})
		})
	}
}

func testRenditionWorkerFencesConsentRevocationThroughProviderExecution(
	t *testing.T, resumable bool,
) {
	t.Helper()
	fixture := newPublicationFixture(t)
	provider := newWorkerProvider(t)
	provider.renderStarted = make(chan struct{})
	provider.renderRelease = make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-provider.renderRelease:
		default:
			close(provider.renderRelease)
		}
	})
	profile := workerProcessingProfile(t, provider.Descriptor())
	fixture.profile = profile
	request := workerJobRequest(fixture.versionID, profile, provider.Descriptor())
	grantWorkerConsent(t, fixture.catalog, request)
	_, _, err := fixture.catalog.EnqueueRenditionJob(t.Context(), request)
	require.NoError(t, err)

	beginCommitted := make(chan struct{})
	allowProvider := make(chan struct{})
	var allowOnce sync.Once
	allow := func() { allowOnce.Do(func() { close(allowProvider) }) }
	// A failed check must still let the worker leave the bubble.
	t.Cleanup(allow)
	catalog := &transientRenditionCatalog{Store: fixture.catalog}
	catalog.afterBegin = func() {
		close(beginCommitted)
		<-allowProvider
	}
	var runtime RenditionRuntime = workerRuntime{provider: provider}
	if resumable {
		runtime = resumableWorkerRuntime{
			provider: &resumableWorkerProvider{workerProvider: provider},
		}
	}
	worker, err := NewRenditionWorker(RenditionWorkerConfig{
		Catalog: catalog, Blobs: fixture.blobs,
		Runtime: runtime, Gate: newTestOperationGate(),
		Owner: "rendition-worker-revocation-fence", LeaseDuration: time.Minute,
		IdleDelay: time.Millisecond,
	})
	require.NoError(t, err)

	workerDone := make(chan error, 1)
	go func() {
		_, runErr := worker.RunOne(t.Context())
		workerDone <- runErr
	}()
	select {
	case <-beginCommitted:
	case runErr := <-workerDone:
		require.FailNow(t, "provider authority did not commit", "worker returned: %v", runErr)
	}
	revoked := make(chan error, 1)
	go func() {
		_, revokeErr := fixture.catalog.RevokeConsent(
			t.Context(), store.ProcessingConsentRevocationRequest{
				Principal: request.Authorization.Principal,
				Scope:     request.Authorization.Scope,
			})
		revoked <- revokeErr
	}()
	synctest.Wait()
	requireStillWaiting(t, revoked, "consent revocation crossed an unstarted provider fence")

	allow()
	select {
	case <-provider.renderStarted:
	case runErr := <-workerDone:
		require.FailNow(t, "provider invocation did not start", "worker returned: %v", runErr)
	}
	synctest.Wait()
	requireStillWaiting(t, revoked, "consent revocation crossed an active provider fence")
	close(provider.renderRelease)
	require.NoError(t, <-revoked)
	require.NoError(t, <-workerDone)
}

// requireStillWaiting fails if done has delivered. Call it after
// synctest.Wait, when every goroutine in the bubble is blocked.
func requireStillWaiting(t *testing.T, done <-chan error, crossed string) {
	t.Helper()
	select {
	case err := <-done:
		require.FailNow(t, crossed, "returned: %v", err)
	default:
	}
}

func TestRenditionWorkerRetriesTransientCatalogFailuresWithinClaim(t *testing.T) {
	t.Parallel()
	for _, point := range []string{"claim", "work", "record", "stage"} {
		t.Run(point, func(t *testing.T) {
			fixture := newPublicationFixture(t)
			provider := newWorkerProvider(t)
			profile := workerProcessingProfile(t, provider.Descriptor())
			fixture.profile = profile
			request := workerJobRequest(fixture.versionID, profile, provider.Descriptor())
			grantWorkerConsent(t, fixture.catalog, request)
			now := time.Now()
			synctest.Test(t, func(t *testing.T) {
				time.Sleep(time.Until(now))
				job, _, err := fixture.catalog.EnqueueRenditionJob(t.Context(), request)
				require.NoError(t, err)
				catalog := &transientRenditionCatalog{Store: fixture.catalog}
				var failures *atomic.Int32
				switch point {
				case "claim":
					failures = &catalog.claimFailures
				case "work":
					catalog.workError = errSyntheticTransientCatalog
					failures = &catalog.workFailures
				case "record":
					failures = &catalog.recordFailures
				case "stage":
					failures = &catalog.stageFailures
				}
				failures.Store(5)
				gate := newTestOperationGate()
				worker, err := NewRenditionWorker(RenditionWorkerConfig{
					Catalog: catalog, Blobs: fixture.blobs, Runtime: workerRuntime{provider: provider},
					Gate: gate, Owner: "rendition-retry-gate", LeaseDuration: time.Minute, IdleDelay: time.Second,
				})
				require.NoError(t, err)
				if point == "claim" {
					for range 5 {
						processed, runErr := worker.RunOne(t.Context())
						assert.False(t, processed)
						require.True(t, isRenditionWorkerRetryable(runErr))
					}
				}
				ctx, cancel := context.WithCancel(t.Context())
				workerDone := make(chan error, 1)
				go func() { _, err := worker.RunOne(ctx); workerDone <- err }()
				defer cancel()
				synctest.Wait()
				if point != "claim" {
					require.Less(t, failures.Load(), int32(5))
					maintenanceDone := make(chan error, 1)
					go func() {
						maintenanceDone <- gate.MaintainContext(ctx, func() error {
							return fixture.blobs.WithMaintenance(ctx, func() error { return nil })
						})
					}()
					synctest.Wait()
					select {
					case err := <-maintenanceDone:
						require.NoError(t, err)
					default:
						t.Fatal("maintenance remained blocked while the catalog retry waited")
					}
					time.Sleep(7750 * time.Millisecond)
				}
				require.NoError(t, <-workerDone)
				assert.Equal(t, 1, provider.calls, "retrying a catalog mutation must not repeat provider egress")
				current, err := fixture.catalog.RenditionJobByID(t.Context(), job.ID)
				require.NoError(t, err)
				assert.Equal(t, store.RenditionJobCompleted, current.State)
			})
		})
	}
}

func TestRenditionWorkerTransientCatalogRetryCancelsCleanly(t *testing.T) {
	t.Parallel()
	fixture := newPublicationFixture(t)
	synctest.Test(t, func(t *testing.T) {
		catalog := &transientRenditionCatalog{Store: fixture.catalog, failClaimsForever: true}
		worker, err := NewRenditionWorker(RenditionWorkerConfig{
			Catalog: catalog, Blobs: fixture.blobs,
			Runtime: workerRuntime{provider: newWorkerProvider(t)}, Gate: newTestOperationGate(),
			Owner: "rendition-worker-transient-cancel", LeaseDuration: time.Minute,
			IdleDelay: time.Millisecond,
		})
		require.NoError(t, err)
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- worker.Run(ctx) }()
		synctest.Wait()
		time.Sleep(worker.idleDelay)
		synctest.Wait()
		require.GreaterOrEqual(t, catalog.claimAttempts.Load(), int32(2))
		cancel()
		require.ErrorIs(t, <-done, context.Canceled)
	})
}

func TestRenditionWorkerRecoversFromClaimErrors(t *testing.T) {
	t.Parallel()
	for _, point := range []string{"claim", "claimed work"} {
		t.Run(point, func(t *testing.T) {
			fixture := newPublicationFixture(t)
			provider := newWorkerProvider(t)
			profile := workerProcessingProfile(t, provider.Descriptor())
			fixture.profile = profile
			request := workerJobRequest(fixture.versionID, profile, provider.Descriptor())
			grantWorkerConsent(t, fixture.catalog, request)
			now := time.Now().UTC()
			synctest.Test(t, func(t *testing.T) {
				time.Sleep(time.Until(now))
				job, _, err := fixture.catalog.EnqueueRenditionJob(t.Context(), request)
				require.NoError(t, err)
				catalogErr := errors.New("database or disk is full")
				catalog := &transientRenditionCatalog{Store: fixture.catalog, claimError: catalogErr, workError: catalogErr}
				if point == "claim" {
					catalog.claimFailures.Store(1)
				} else {
					catalogErr = errSyntheticTransientCatalog
					catalog.workError = catalogErr
					catalog.workFailures.Store(1)
				}
				worker, err := NewRenditionWorker(RenditionWorkerConfig{
					Catalog: catalog, Blobs: fixture.blobs, Runtime: workerRuntime{provider: provider},
					Gate: newTestOperationGate(), Owner: "rendition-recovery", LeaseDuration: time.Minute, IdleDelay: time.Second,
				})
				require.NoError(t, err)
				supervisor := jobs.New(t.Context(), nil)
				require.NoError(t, supervisor.StartWorker("process:renditions", worker.Run))
				defer func() { require.NoError(t, supervisor.Shutdown(t.Context())) }()
				synctest.Wait()
				state := supervisor.Snapshot()[0]
				assert.Equal(t, jobs.StatusRunning, state.Status)
				assert.Contains(t, state.Error, catalogErr.Error())
				assert.Equal(t, "Last attempt failed; retrying automatically.", state.ErrorSummary)
				time.Sleep(worker.leaseDuration + 2*worker.idleDelay)
				synctest.Wait()
				current, err := fixture.catalog.RenditionJobByID(t.Context(), job.ID)
				require.NoError(t, err)
				require.Equal(t, store.RenditionJobCompleted, current.State)
				assert.Equal(t, 1, provider.calls)
				assert.Empty(t, supervisor.Snapshot()[0].Error)
			})
		})
	}
}

func TestRenditionWorkerRecoversFromFullCatalogDuringClaimedRead(t *testing.T) {
	t.Parallel()
	db, err := (modernc.Driver{}).Open(filepath.Join(t.TempDir(), "full.db"), sqlite.OpenOptions{Access: sqlite.Create})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	_, err = db.ExecContext(t.Context(), "CREATE TABLE data (value BLOB)")
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), "PRAGMA max_page_count = 2")
	require.NoError(t, err)
	_, fullErr := db.ExecContext(t.Context(), "INSERT INTO data VALUES (zeroblob(1048576))")
	require.Error(t, fullErr)

	fixture := newPublicationFixture(t)
	provider := newWorkerProvider(t)
	profile := workerProcessingProfile(t, provider.Descriptor())
	fixture.profile = profile
	request := workerJobRequest(fixture.versionID, profile, provider.Descriptor())
	grantWorkerConsent(t, fixture.catalog, request)
	var alternate document.ProcessingProfileV1
	require.NoError(t, json.Unmarshal(profile.CanonicalProfile, &alternate))
	alternate.Rendition.UploadOptionsFingerprint = processingHash("alternate-upload")
	canonical, fingerprints, err := document.CanonicalProfile(alternate)
	require.NoError(t, err)
	secondProfile := profile
	secondProfile.CanonicalProfile = canonical
	secondProfile.Fingerprint = fingerprints.Profile
	secondProfile.RenditionRequestFingerprint = fingerprints.RenditionRequest
	secondRequest := workerJobRequest(fixture.versionID, secondProfile, provider.Descriptor())
	grantWorkerConsent(t, fixture.catalog, secondRequest)
	now := time.Now().UTC()
	synctest.Test(t, func(t *testing.T) {
		time.Sleep(time.Until(now))
		first, _, err := fixture.catalog.EnqueueRenditionJob(t.Context(), request)
		require.NoError(t, err)
		second, _, err := fixture.catalog.EnqueueRenditionJob(t.Context(), secondRequest)
		require.NoError(t, err)
		require.NotEqual(t, first.ID, second.ID)
		catalog := &transientRenditionCatalog{Store: fixture.catalog, workError: fullErr}
		catalog.workFailures.Store(1)
		worker, err := NewRenditionWorker(RenditionWorkerConfig{
			Catalog: catalog, Blobs: fixture.blobs, Runtime: workerRuntime{provider: provider},
			Gate: newTestOperationGate(), Owner: "rendition-full", LeaseDuration: time.Minute, IdleDelay: time.Second,
		})
		require.NoError(t, err)
		supervisor := jobs.New(t.Context(), nil)
		require.NoError(t, supervisor.StartWorker("process:renditions", worker.Run))
		defer func() { require.NoError(t, supervisor.Shutdown(t.Context())) }()
		synctest.Wait()
		state := supervisor.Snapshot()[0]
		require.Equal(t, jobs.StatusRunning, state.Status)
		require.Contains(t, state.Error, fullErr.Error())
		firstState, err := fixture.catalog.RenditionJobByID(t.Context(), first.ID)
		require.NoError(t, err)
		secondState, err := fixture.catalog.RenditionJobByID(t.Context(), second.ID)
		require.NoError(t, err)
		require.ElementsMatch(t, []store.RenditionJobState{store.RenditionJobRunning, store.RenditionJobQueued},
			[]store.RenditionJobState{firstState.State, secondState.State})
		time.Sleep(2 * worker.idleDelay)
		synctest.Wait()
		for _, job := range []store.RenditionJob{first, second} {
			current, err := fixture.catalog.RenditionJobByID(t.Context(), job.ID)
			require.NoError(t, err)
			require.Equal(t, store.RenditionJobCompleted, current.State)
		}
		require.Equal(t, 2, provider.calls)
		require.Empty(t, supervisor.Snapshot()[0].Error)
	})
}

func TestRenditionWorkerStopsOnFatalClaimedWorkError(t *testing.T) {
	t.Parallel()
	fixture := newPublicationFixture(t)
	provider := newWorkerProvider(t)
	profile := workerProcessingProfile(t, provider.Descriptor())
	fixture.profile = profile
	request := workerJobRequest(fixture.versionID, profile, provider.Descriptor())
	grantWorkerConsent(t, fixture.catalog, request)
	now := time.Now().UTC()
	synctest.Test(t, func(t *testing.T) {
		time.Sleep(time.Until(now))
		queued, _, err := fixture.catalog.EnqueueRenditionJob(t.Context(), request)
		require.NoError(t, err)
		fatalErr := errors.New("synthetic fatal catalog failure")
		catalog := &transientRenditionCatalog{Store: fixture.catalog, workError: fatalErr}
		catalog.workFailures.Store(1)
		worker, err := NewRenditionWorker(RenditionWorkerConfig{
			Catalog: catalog, Blobs: fixture.blobs, Runtime: workerRuntime{provider: provider},
			Gate: newTestOperationGate(), Owner: "rendition-fatal", LeaseDuration: time.Minute, IdleDelay: time.Second,
		})
		require.NoError(t, err)
		supervisor := jobs.New(t.Context(), nil)
		require.NoError(t, supervisor.StartWorker("process:renditions", worker.Run))
		defer func() { require.NoError(t, supervisor.Shutdown(t.Context())) }()
		synctest.Wait()
		current, err := fixture.catalog.RenditionJobByID(t.Context(), queued.ID)
		require.NoError(t, err)
		require.Equal(t, store.RenditionJobRunning, current.State)
		state := supervisor.Snapshot()[0]
		assert.Equal(t, jobs.StatusFailed, state.Status)
		assert.Contains(t, state.Error, fatalErr.Error())
	})
}

func TestRenditionWorkerPreservesWorkErrorAcrossLeaseRetry(t *testing.T) {
	t.Parallel()
	fixture := newPublicationFixture(t)
	provider := newWorkerProvider(t)
	profile := workerProcessingProfile(t, provider.Descriptor())
	fixture.profile = profile
	request := workerJobRequest(fixture.versionID, profile, provider.Descriptor())
	grantWorkerConsent(t, fixture.catalog, request)
	now := time.Now().UTC()
	synctest.Test(t, func(t *testing.T) {
		time.Sleep(time.Until(now))
		job, _, err := fixture.catalog.EnqueueRenditionJob(t.Context(), request)
		require.NoError(t, err)
		catalog := &transientRenditionCatalog{Store: fixture.catalog}
		catalog.recordFailures.Store(1000)
		catalog.renewalFailures.Store(1)
		worker, err := NewRenditionWorker(RenditionWorkerConfig{
			Catalog: catalog, Blobs: fixture.blobs, Runtime: workerRuntime{provider: provider},
			Gate: newTestOperationGate(), Owner: "rendition-recovery", LeaseDuration: time.Minute, IdleDelay: time.Second,
		})
		require.NoError(t, err)
		supervisor := jobs.New(t.Context(), nil)
		require.NoError(t, supervisor.StartWorker("process:renditions", worker.Run))
		defer func() { require.NoError(t, supervisor.Shutdown(t.Context())) }()
		synctest.Wait()
		assert.Contains(t, supervisor.Snapshot()[0].Error, errSyntheticTransientCatalog.Error())
		time.Sleep(worker.leaseDuration / 3)
		synctest.Wait()
		require.Equal(t, int32(1), catalog.renewalAttempts.Load())
		assert.Contains(t, supervisor.Snapshot()[0].Error, errSyntheticTransientCatalog.Error())
		assert.NotContains(t, supervisor.Snapshot()[0].Error, errSyntheticTransientRenewal.Error())
		time.Sleep(250 * time.Millisecond)
		synctest.Wait()
		require.Equal(t, int32(1), catalog.renewalSuccesses.Load())
		assert.Contains(t, supervisor.Snapshot()[0].Error, errSyntheticTransientCatalog.Error())
		assert.NotContains(t, supervisor.Snapshot()[0].Error, errSyntheticTransientRenewal.Error())
		catalog.recordFailures.Store(0)
		// The record retry schedule reaches its next attempt at 31.75 seconds.
		time.Sleep(11500 * time.Millisecond)
		synctest.Wait()
		current, err := fixture.catalog.RenditionJobByID(t.Context(), job.ID)
		require.NoError(t, err)
		require.Equal(t, store.RenditionJobCompleted, current.State)
		assert.Empty(t, supervisor.Snapshot()[0].Error)
	})
}

func TestRenditionWorkerBacksOffClaimedCatalogErrors(t *testing.T) {
	t.Parallel()
	fixture := newPublicationFixture(t)
	provider := newWorkerProvider(t)
	profile := workerProcessingProfile(t, provider.Descriptor())
	fixture.profile = profile
	request := workerJobRequest(fixture.versionID, profile, provider.Descriptor())
	grantWorkerConsent(t, fixture.catalog, request)
	now := time.Now().UTC()
	synctest.Test(t, func(t *testing.T) {
		time.Sleep(time.Until(now))
		job, _, err := fixture.catalog.EnqueueRenditionJob(t.Context(), request)
		require.NoError(t, err)
		catalog := &transientRenditionCatalog{Store: fixture.catalog}
		catalog.recordFailures.Store(4)
		worker, err := NewRenditionWorker(RenditionWorkerConfig{
			Catalog: catalog, Blobs: fixture.blobs, Runtime: workerRuntime{provider: provider},
			Gate: newTestOperationGate(), Owner: "rendition-backoff", LeaseDuration: 3 * time.Second,
			IdleDelay: time.Second,
		})
		require.NoError(t, err)
		done := make(chan error, 1)
		go func() { _, err := worker.RunOne(t.Context()); done <- err }()
		synctest.Wait()
		for _, delay := range []time.Duration{250 * time.Millisecond, 500 * time.Millisecond, time.Second, time.Second} {
			time.Sleep(delay)
			synctest.Wait()
		}
		require.NoError(t, <-done)
		require.GreaterOrEqual(t, len(catalog.recordTimes), 5)
		for i, delay := range []time.Duration{250 * time.Millisecond, 500 * time.Millisecond, time.Second, time.Second} {
			assert.Equal(t, delay, catalog.recordTimes[i+1].Sub(catalog.recordTimes[i]))
		}
		current, err := fixture.catalog.RenditionJobByID(t.Context(), job.ID)
		require.NoError(t, err)
		require.Equal(t, store.RenditionJobCompleted, current.State)
		assert.Equal(t, 1, provider.calls)
	})
}

func TestRenditionWorkerStopsLeaseWhileRenewalRetries(t *testing.T) {
	t.Parallel()
	fixture := newPublicationFixture(t)
	synctest.Test(t, func(t *testing.T) {
		catalog := &transientRenditionCatalog{
			Store: fixture.catalog, failRenewalsForever: true,
		}
		worker, err := NewRenditionWorker(RenditionWorkerConfig{
			Catalog: catalog, Blobs: fixture.blobs,
			Runtime: workerRuntime{provider: newWorkerProvider(t)}, Gate: newTestOperationGate(),
			Owner: "rendition-worker-lease-stop", LeaseDuration: 3 * time.Second,
			IdleDelay: time.Millisecond,
		})
		require.NoError(t, err)
		leaseCtx, stopLease := worker.keepLease(t.Context(), store.RenditionJobClaim{})
		synctest.Wait()
		time.Sleep(worker.leaseDuration / 3)
		synctest.Wait()
		require.GreaterOrEqual(t, catalog.renewalAttempts.Load(), int32(1))

		done := make(chan error, 1)
		go func() { done <- stopLease() }()
		synctest.Wait()
		select {
		case err := <-done:
			require.NoError(t, err)
		default:
			t.Fatal("lease shutdown waited for a retry that only its own cancellation could stop")
		}
		require.ErrorIs(t, context.Cause(leaseCtx), errRenditionLeaseStopped)
	})
}

func TestRenditionWorkerPostEgressCatalogRetryCancelsWithoutTombstone(t *testing.T) {
	t.Parallel()
	fixture := newPublicationFixture(t)
	provider := newWorkerProvider(t)
	profile := workerProcessingProfile(t, provider.Descriptor())
	fixture.profile = profile
	request := workerJobRequest(fixture.versionID, profile, provider.Descriptor())
	grantWorkerConsent(t, fixture.catalog, request)
	job, _, err := fixture.catalog.EnqueueRenditionJob(t.Context(), request)
	require.NoError(t, err)
	now := time.Now()
	synctest.Test(t, func(t *testing.T) {
		// Queued work keeps the timestamps assigned by the real fixture.
		time.Sleep(time.Until(now))
		synctest.Wait()
		catalog := &transientRenditionCatalog{
			Store: fixture.catalog, failRecordsForever: true,
		}
		worker, err := NewRenditionWorker(RenditionWorkerConfig{
			Catalog: catalog, Blobs: fixture.blobs,
			Runtime: workerRuntime{provider: provider}, Gate: newTestOperationGate(),
			Owner: "rendition-worker-post-egress-cancel", LeaseDuration: time.Minute,
			IdleDelay: time.Millisecond,
		})
		require.NoError(t, err)
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() {
			_, runErr := worker.RunOne(ctx)
			done <- runErr
		}()
		synctest.Wait()
		time.Sleep(7 * worker.idleDelay)
		synctest.Wait()
		require.Greater(t, catalog.recordAttempts.Load(), int32(3))
		cancel()
		require.ErrorIs(t, <-done, context.Canceled)
	})
	assert.Equal(t, 1, provider.calls)
	current, err := fixture.catalog.RenditionJobByID(t.Context(), job.ID)
	require.NoError(t, err)
	assert.Equal(t, store.RenditionJobRunning, current.State)
	assert.NotEqual(t, store.RenditionJobOperatorRequired, current.State)
}

func TestRenditionWorkerPersistsAmbiguousOutcomeWithoutResubmission(t *testing.T) {
	t.Parallel()
	checkRenditionWorkerPersistsAmbiguousOutcomeWithoutResubmission(t, newPublicationFixture)
}

func checkRenditionWorkerPersistsAmbiguousOutcomeWithoutResubmission(t *testing.T, newFixture publicationFixtureFactory) {
	t.Helper()
	fixture := newFixture(t)
	provider := newWorkerProvider(t)
	provider.renderErr = workerProviderError(t, document.RenditionErrorAmbiguousSubmission)
	profile := workerProcessingProfile(t, provider.Descriptor())
	fixture.profile = profile
	request := workerJobRequest(fixture.versionID, profile, provider.Descriptor())
	grantWorkerConsent(t, fixture.catalog, request)
	job, _, err := fixture.catalog.EnqueueRenditionJob(t.Context(), request)
	require.NoError(t, err)
	now := time.Now().UTC()
	worker, err := NewRenditionWorker(RenditionWorkerConfig{
		Catalog: fixture.catalog, Blobs: fixture.blobs,
		Runtime: workerRuntime{provider: provider}, Gate: newTestOperationGate(),
		Owner:         "rendition-worker-test",
		LeaseDuration: time.Minute, IdleDelay: time.Millisecond,
		Clock: func() time.Time { return now },
	})
	require.NoError(t, err)

	processed, err := worker.RunOne(t.Context())
	require.NoError(t, err)
	assert.True(t, processed)
	current, err := fixture.catalog.RenditionJobByID(t.Context(), job.ID)
	require.NoError(t, err)
	assert.Equal(t, store.RenditionJobOperatorRequired, current.State)
	assert.Equal(t, store.RenditionFailureAmbiguous, current.FailureCode)

	processed, err = worker.RunOne(t.Context())
	require.NoError(t, err)
	assert.False(t, processed)
	assert.Equal(t, 1, provider.calls, "operator-required work must never be resubmitted")
}

func TestRenditionWorkerRetriesUnclassifiedResumeFailure(t *testing.T) {
	t.Parallel()
	fixture := newPublicationFixture(t)
	provider := newWorkerProvider(t)
	profile := workerProcessingProfile(t, provider.Descriptor())
	fixture.profile = profile
	request := workerJobRequest(fixture.versionID, profile, provider.Descriptor())
	grantWorkerConsent(t, fixture.catalog, request)
	job, _, err := fixture.catalog.EnqueueRenditionJob(t.Context(), request)
	require.NoError(t, err)
	now := time.Now().UTC()
	claim, err := fixture.catalog.ClaimRenditionJob(
		t.Context(), job.ID, "rendition-worker-resume-failure", now, time.Minute)
	require.NoError(t, err)
	worker, err := NewRenditionWorker(RenditionWorkerConfig{
		Catalog: fixture.catalog, Blobs: fixture.blobs,
		Runtime: workerRuntime{provider: provider}, Gate: newTestOperationGate(),
		Owner: "rendition-worker-resume-failure", LeaseDuration: time.Minute,
		IdleDelay: time.Millisecond, Clock: func() time.Time { return now },
	})
	require.NoError(t, err)

	require.NoError(t, worker.classifyProviderError(
		t.Context(), claim, store.RenditionJobWork{}, errors.New("synthetic resume adapter failure"), true, 1))
	current, err := fixture.catalog.RenditionJobByID(t.Context(), job.ID)
	require.NoError(t, err)
	assert.Equal(t, store.RenditionJobRetryWait, current.State)
	assert.Equal(t, store.RenditionFailureTransient, current.FailureCode)
}

func TestRenditionWorkerResubmitsDefinitiveTransientWithFreshSealedAuthority(t *testing.T) {
	t.Parallel()
	synctest.Test(t, resubmitsDefinitiveTransientWithFreshSealedAuthority)
}

func resubmitsDefinitiveTransientWithFreshSealedAuthority(t *testing.T) {
	fixture := newPublicationFixture(t)
	provider := newWorkerProvider(t)
	providerErr, err := document.NewRenditionProviderError(
		document.RenditionErrorTransient, time.Nanosecond,
		errors.New("private cause"),
	)
	require.NoError(t, err)
	provider.renderErr = providerErr
	profile := workerProcessingProfile(t, provider.Descriptor())
	fixture.profile = profile
	request := workerJobRequest(fixture.versionID, profile, provider.Descriptor())
	grantWorkerConsent(t, fixture.catalog, request)
	job, _, err := fixture.catalog.EnqueueRenditionJob(t.Context(), request)
	require.NoError(t, err)
	prepareCalls := 0
	var uploadCloseCalls atomic.Int32
	runtime := &countingWorkerRuntime{
		provider: provider, prepareCalls: &prepareCalls, uploadCloseCalls: &uploadCloseCalls,
	}
	worker, err := NewRenditionWorker(RenditionWorkerConfig{
		Catalog: fixture.catalog, Blobs: fixture.blobs,
		Runtime: runtime, Gate: newTestOperationGate(),
		Owner: "rendition-worker-definitive-retry", LeaseDuration: time.Minute,
		IdleDelay: time.Millisecond,
	})
	require.NoError(t, err)

	processed, err := worker.RunOne(t.Context())
	require.NoError(t, err)
	assert.True(t, processed)
	current, err := fixture.catalog.RenditionJobByID(t.Context(), job.ID)
	require.NoError(t, err)
	assert.Equal(t, store.RenditionJobRetryWait, current.State)
	assert.Equal(t, 1, current.ProviderAttempts)
	assert.Equal(t, int32(1), uploadCloseCalls.Load())

	provider.renderErr = nil
	time.Sleep(time.Nanosecond)
	processed, err = worker.RunOne(t.Context())
	require.NoError(t, err)
	assert.True(t, processed)
	assert.Equal(t, 2, provider.calls)
	assert.Equal(t, 2, prepareCalls,
		"a definitive no-handle retry is a new sealed submission, not a resume")
	assert.Equal(t, int32(2), uploadCloseCalls.Load(),
		"each fresh upload transfers to the renderer and is closed exactly once")
	current, err = fixture.catalog.RenditionJobByID(t.Context(), job.ID)
	require.NoError(t, err)
	assert.Equal(t, store.RenditionJobCompleted, current.State)
	assert.Equal(t, 2, current.ProviderAttempts)
}

func TestRenditionWorkerTreatsSealTimeExpiryAsTransient(t *testing.T) {
	t.Parallel()
	fixture := newPublicationFixture(t)
	provider := newWorkerProvider(t)
	profile := workerProcessingProfile(t, provider.Descriptor())
	fixture.profile = profile
	request := workerJobRequest(fixture.versionID, profile, provider.Descriptor())
	grantWorkerConsent(t, fixture.catalog, request)
	job, _, err := fixture.catalog.EnqueueRenditionJob(t.Context(), request)
	require.NoError(t, err)
	base := time.Now().UTC()
	var clockStep atomic.Int64
	worker, err := NewRenditionWorker(RenditionWorkerConfig{
		Catalog: fixture.catalog, Blobs: fixture.blobs,
		Runtime: expiringWorkerRuntime{provider: provider}, Gate: newTestOperationGate(),
		Owner: "rendition-worker-seal-expiry", LeaseDuration: time.Minute,
		IdleDelay: time.Millisecond,
		Clock: func() time.Time {
			return base.Add(time.Duration(clockStep.Add(1)) * time.Second)
		},
	})
	require.NoError(t, err)

	processed, err := worker.RunOne(t.Context())
	require.NoError(t, err)
	assert.True(t, processed)
	assert.Zero(t, provider.calls)
	current, err := fixture.catalog.RenditionJobByID(t.Context(), job.ID)
	require.NoError(t, err)
	assert.Equal(t, store.RenditionJobRetryWait, current.State)
	assert.Equal(t, store.RenditionFailureTransient, current.FailureCode)
}

func TestRenditionWorkerQuarantinesSealTimePolicyMismatch(t *testing.T) {
	t.Parallel()
	fixture := newPublicationFixture(t)
	provider := newWorkerProvider(t)
	profile := workerProcessingProfile(t, provider.Descriptor())
	fixture.profile = profile
	request := workerJobRequest(fixture.versionID, profile, provider.Descriptor())
	grantWorkerConsent(t, fixture.catalog, request)
	job, _, err := fixture.catalog.EnqueueRenditionJob(t.Context(), request)
	require.NoError(t, err)
	now := time.Now().UTC()
	worker, err := NewRenditionWorker(RenditionWorkerConfig{
		Catalog: fixture.catalog, Blobs: fixture.blobs,
		Runtime: driftedWorkerRuntime{provider: provider, policyMismatch: true},
		Gate:    newTestOperationGate(),
		Owner:   "rendition-worker-seal-policy-mismatch", LeaseDuration: time.Minute,
		IdleDelay: time.Millisecond, Clock: func() time.Time { return now },
	})
	require.NoError(t, err)

	processed, err := worker.RunOne(t.Context())
	require.NoError(t, err)
	assert.True(t, processed)
	assert.Zero(t, provider.calls)
	current, err := fixture.catalog.RenditionJobByID(t.Context(), job.ID)
	require.NoError(t, err)
	assert.Equal(t, store.RenditionJobFailed, current.State)
	assert.Equal(t, store.RenditionFailureTerminal, current.FailureCode)
	var exported bytes.Buffer
	require.NoError(t, fixture.catalog.ExportMetadata(t.Context(), &exported))
	restored, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "restored.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, restored.Close()) })
	require.NoError(t, restored.ImportMetadata(
		t.Context(), bytes.NewReader(exported.Bytes())))
	restoredJob, err := restored.RenditionJobByID(t.Context(), job.ID)
	require.NoError(t, err)
	assert.Equal(t, store.RenditionJobFailed, restoredJob.State)
	assert.Equal(t, store.RenditionFailureTerminal, restoredJob.FailureCode)
}

func TestRenditionWorkerFailsSourceRefusedAtRuntime(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		err  error
		code store.RenditionFailureCode
	}{
		{"source", fmt.Errorf("%w: %s", ErrSourceIneligible, media.CapabilityReasonSourceBytes), store.RenditionFailureStaleAuthority},
		{"password removed after admission and restored unchanged", ErrPDFPasswordRequired, store.RenditionFailurePDFPasswordRequired},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newPublicationFixture(t)
			provider := newWorkerProvider(t)
			fixture.profile = workerProcessingProfile(t, provider.Descriptor())
			request := workerJobRequest(fixture.versionID, fixture.profile, provider.Descriptor())
			grantWorkerConsent(t, fixture.catalog, request)
			job, _, err := fixture.catalog.EnqueueRenditionJob(t.Context(), request)
			require.NoError(t, err)
			now, prepareCalls := time.Now().UTC(), 0
			worker, err := NewRenditionWorker(RenditionWorkerConfig{
				Catalog: fixture.catalog, Blobs: fixture.blobs, Runtime: ineligibleWorkerRuntime{prepareCalls: &prepareCalls, err: tc.err}, Gate: newTestOperationGate(),
				Owner: "rendition-worker-source-refused", LeaseDuration: time.Minute, IdleDelay: time.Millisecond, Clock: func() time.Time { return now },
			})
			require.NoError(t, err)
			_, err = worker.RunOne(t.Context())
			require.NoError(t, err)
			assert.Equal(t, 1, prepareCalls)
			current, err := fixture.catalog.RenditionJobByID(t.Context(), job.ID)
			require.NoError(t, err)
			assert.Equal(t, store.RenditionJobFailed, current.State)
			assert.Equal(t, tc.code, current.FailureCode)
			processed, err := worker.RunOne(t.Context())
			require.NoError(t, err)
			assert.False(t, processed, "a refused source must not retry on its own")
			// Restoring the same password yields the original capability checksum and job ID.
			readmitted, _, err := fixture.catalog.EnqueueRenditionJob(t.Context(), request)
			require.NoError(t, err)
			require.Equal(t, job.ID, readmitted.ID)
			readmittedAt := time.Now().UTC()
			eligible, err := NewRenditionWorker(RenditionWorkerConfig{
				Catalog: fixture.catalog, Blobs: fixture.blobs, Runtime: workerRuntime{provider: provider}, Gate: newTestOperationGate(),
				Owner: "rendition-worker-source-readmitted", LeaseDuration: time.Minute, IdleDelay: time.Millisecond, Clock: func() time.Time { return readmittedAt },
			})
			require.NoError(t, err)
			_, err = eligible.RunOne(t.Context())
			require.NoError(t, err)
			assert.Equal(t, 1, provider.calls)
			current, err = fixture.catalog.RenditionJobByID(t.Context(), job.ID)
			require.NoError(t, err)
			assert.Equal(t, store.RenditionJobCompleted, current.State)
		})
	}
}

func TestRenditionWorkerQuarantinesSealTimeInvalidUpload(t *testing.T) {
	t.Parallel()
	fixture := newPublicationFixture(t)
	provider := newWorkerProvider(t)
	profile := workerProcessingProfile(t, provider.Descriptor())
	fixture.profile = profile
	request := workerJobRequest(fixture.versionID, profile, provider.Descriptor())
	grantWorkerConsent(t, fixture.catalog, request)
	job, _, err := fixture.catalog.EnqueueRenditionJob(t.Context(), request)
	require.NoError(t, err)
	now := time.Now().UTC()
	worker, err := NewRenditionWorker(RenditionWorkerConfig{
		Catalog: fixture.catalog, Blobs: fixture.blobs,
		Runtime: driftedWorkerRuntime{provider: provider, unsafeFilename: true},
		Gate:    newTestOperationGate(),
		Owner:   "rendition-worker-seal-invalid-upload", LeaseDuration: time.Minute,
		IdleDelay: time.Millisecond, Clock: func() time.Time { return now },
	})
	require.NoError(t, err)

	processed, err := worker.RunOne(t.Context())
	require.NoError(t, err)
	assert.True(t, processed)
	assert.Zero(t, provider.calls)
	current, err := fixture.catalog.RenditionJobByID(t.Context(), job.ID)
	require.NoError(t, err)
	assert.Equal(t, store.RenditionJobFailed, current.State)
	assert.Equal(t, store.RenditionFailureTerminal, current.FailureCode)
}

func TestRenditionWorkerRetainsProviderCheckpointAcrossLocalStagingFailure(t *testing.T) {
	t.Parallel()
	checkRenditionWorkerRetainsProviderCheckpointAcrossLocalStagingFailure(t, newPublicationFixture)
}

func TestRenditionWorkerSettlesJobAfterBlobLeaseFailure(t *testing.T) {
	t.Parallel()
	for _, afterMutation := range []bool{false, true} {
		t.Run(fmt.Sprintf("afterMutation=%t", afterMutation), func(t *testing.T) {
			fixture := newPublicationFixture(t)
			provider := &resumableWorkerProvider{workerProvider: newWorkerProvider(t)}
			profile := workerProcessingProfile(t, provider.Descriptor())
			fixture.profile = profile
			request := workerJobRequest(fixture.versionID, profile, provider.Descriptor())
			grantWorkerConsent(t, fixture.catalog, request)
			job, _, err := fixture.catalog.EnqueueRenditionJob(t.Context(), request)
			require.NoError(t, err)
			worker, err := NewRenditionWorker(RenditionWorkerConfig{
				Catalog: fixture.catalog, Blobs: &leaseFailureRenditionBlobWriter{Store: fixture.blobs, afterMutation: afterMutation},
				Runtime: resumableWorkerRuntime{provider: provider}, Gate: newTestOperationGate(),
				Owner: "rendition-lease-failure", LeaseDuration: time.Minute, IdleDelay: time.Millisecond,
			})
			require.NoError(t, err)
			processed, err := worker.RunOne(t.Context())
			require.NoError(t, err)
			require.True(t, processed)
			current, err := fixture.catalog.RenditionJobByID(t.Context(), job.ID)
			require.NoError(t, err)
			require.Equal(t, store.RenditionJobRetryWait, current.State)
		})
	}
}

func TestRenditionWorkerRetainsStagedBlobAfterRecordRetry(t *testing.T) {
	t.Parallel()
	fixture := newPublicationFixture(t)
	db, err := store.DefaultSQLiteDriver().Open(fixture.databasePath, sqlite.OpenOptions{Access: sqlite.ReadWriteExisting})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	provider := newWorkerProvider(t)
	profile := workerProcessingProfile(t, provider.Descriptor())
	fixture.profile = profile
	request := workerJobRequest(fixture.versionID, profile, provider.Descriptor())
	grantWorkerConsent(t, fixture.catalog, request)
	now := time.Now().UTC()
	synctest.Test(t, func(t *testing.T) {
		time.Sleep(time.Until(now))
		_, _, err := fixture.catalog.EnqueueRenditionJob(t.Context(), request)
		require.NoError(t, err)
		catalog := &transientRenditionCatalog{Store: fixture.catalog}
		catalog.recordFailures.Store(1)
		catalog.stageFailures.Store(1000)
		worker, err := NewRenditionWorker(RenditionWorkerConfig{
			Catalog: catalog, Blobs: fixture.blobs, Runtime: workerRuntime{provider: provider},
			Gate: newTestOperationGate(), Owner: "rendition-staged-retry", LeaseDuration: time.Minute, IdleDelay: time.Second,
		})
		require.NoError(t, err)
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { _, err := worker.RunOne(ctx); done <- err }()
		defer cancel()
		synctest.Wait()
		time.Sleep(time.Second)
		synctest.Wait()
		var staged int
		require.NoError(t, db.QueryRowContext(t.Context(), "SELECT count(*) FROM rendition_blob_staging").Scan(&staged))
		require.Equal(t, 2, staged)
		cancel()
		require.ErrorIs(t, <-done, context.Canceled)
	})
}

func checkRenditionWorkerRetainsProviderCheckpointAcrossLocalStagingFailure(t *testing.T, newFixture publicationFixtureFactory) {
	t.Helper()
	fixture := newFixture(t)
	baseProvider := newWorkerProvider(t)
	provider := &resumableWorkerProvider{workerProvider: baseProvider}
	profile := workerProcessingProfile(t, provider.Descriptor())
	fixture.profile = profile
	request := workerJobRequest(fixture.versionID, profile, provider.Descriptor())
	grantWorkerConsent(t, fixture.catalog, request)
	job, _, err := fixture.catalog.EnqueueRenditionJob(t.Context(), request)
	require.NoError(t, err)
	now := time.Now().UTC()
	worker, err := NewRenditionWorker(RenditionWorkerConfig{
		Catalog: fixture.catalog,
		Blobs:   &failOnceRenditionBlobWriter{delegate: fixture.blobs},
		Runtime: workerRuntime{provider: baseProvider}, Gate: newTestOperationGate(),
		Owner:         "rendition-worker-test",
		LeaseDuration: time.Minute, IdleDelay: time.Millisecond,
		Clock: func() time.Time { return now },
	})
	require.NoError(t, err)
	worker.runtime = resumableWorkerRuntime{provider: provider}

	processed, err := worker.RunOne(t.Context())
	require.NoError(t, err)
	assert.True(t, processed)
	assert.Equal(t, 1, baseProvider.calls)
	current, err := fixture.catalog.RenditionJobByID(t.Context(), job.ID)
	require.NoError(t, err)
	assert.Equal(t, store.RenditionJobRetryWait, current.State)
	assert.Equal(t, store.RenditionFailureTransient, current.FailureCode)
}

func TestRenditionWorkerResumesAmbiguousProviderOutcomeWithDurableHandle(t *testing.T) {
	t.Parallel()
	checkRenditionWorkerResumesAmbiguousProviderOutcomeWithDurableHandle(t, newPublicationFixture)
}

func checkRenditionWorkerResumesAmbiguousProviderOutcomeWithDurableHandle(t *testing.T, newFixture publicationFixtureFactory) {
	t.Helper()
	fixture := newFixture(t)
	baseProvider := newWorkerProvider(t)
	providerErr, err := document.NewRenditionProviderError(
		document.RenditionErrorAmbiguousSubmission, time.Nanosecond,
		errors.New("private cause"),
	)
	require.NoError(t, err)
	baseProvider.renderErr = providerErr
	provider := &resumableWorkerProvider{workerProvider: baseProvider}
	profile := workerProcessingProfile(t, provider.Descriptor())
	fixture.profile = profile
	request := workerJobRequest(fixture.versionID, profile, provider.Descriptor())
	grantWorkerConsent(t, fixture.catalog, request)
	job, _, err := fixture.catalog.EnqueueRenditionJob(t.Context(), request)
	require.NoError(t, err)
	now := time.Now().UTC()
	prepareCalls := 0
	prepareWorkFilename := "not observed"
	resumeRuntimeCalls := 0
	resumeWorkFilename := "not observed"
	resumeSnapshotFilename := "not observed"
	runtime := &resumableWorkerRuntime{
		provider: provider, prepareCalls: &prepareCalls, resumeCalls: &resumeRuntimeCalls,
		prepareWorkFilename:    &prepareWorkFilename,
		resumeWorkFilename:     &resumeWorkFilename,
		resumeSnapshotFilename: &resumeSnapshotFilename,
	}
	worker, err := NewRenditionWorker(RenditionWorkerConfig{
		Catalog: fixture.catalog, Blobs: fixture.blobs,
		Runtime: runtime, Gate: newTestOperationGate(),
		Owner:         "rendition-worker-test",
		LeaseDuration: time.Minute, IdleDelay: time.Millisecond,
		Clock: func() time.Time { return now },
	})
	require.NoError(t, err)

	processed, err := worker.RunOne(t.Context())
	require.NoError(t, err)
	assert.True(t, processed)
	current, err := fixture.catalog.RenditionJobByID(t.Context(), job.ID)
	require.NoError(t, err)
	assert.Equal(t, store.RenditionJobRetryWait, current.State)
	assert.Equal(t, store.RenditionFailureTransient, current.FailureCode)

	baseProvider.renderErr = nil
	now = now.Add(20 * time.Minute)
	processed, err = worker.RunOne(t.Context())
	require.NoError(t, err)
	assert.True(t, processed)
	assert.Equal(t, []string{"remote-job-1"}, provider.resumes)
	assert.Equal(t, 2, baseProvider.calls)
	assert.Equal(t, 1, prepareCalls,
		"durable resume must not reopen or reseal the original source")
	assert.Empty(t, prepareWorkFilename)
	assert.Equal(t, 1, resumeRuntimeCalls)
	assert.Equal(t, 1, provider.sourceUploads)
	assert.Empty(t, resumeWorkFilename)
	assert.Empty(t, resumeSnapshotFilename)
	require.Len(t, baseProvider.authorizations, 2)
	assert.Equal(t, baseProvider.authorizations[0], baseProvider.authorizations[1],
		"resume must validate the receipt against the original sealed authorization interval")
	current, err = fixture.catalog.RenditionJobByID(t.Context(), job.ID)
	require.NoError(t, err)
	assert.Equal(t, store.RenditionJobCompleted, current.State)
}

func TestRenditionWorkerQuarantinesResumePolicyMismatch(t *testing.T) {
	t.Parallel()
	fixture := newPublicationFixture(t)
	baseProvider := newWorkerProvider(t)
	providerErr, err := document.NewRenditionProviderError(
		document.RenditionErrorAmbiguousSubmission, time.Nanosecond,
		errors.New("private cause"),
	)
	require.NoError(t, err)
	baseProvider.renderErr = providerErr
	provider := &resumableWorkerProvider{workerProvider: baseProvider}
	profile := workerProcessingProfile(t, provider.Descriptor())
	fixture.profile = profile
	request := workerJobRequest(fixture.versionID, profile, provider.Descriptor())
	grantWorkerConsent(t, fixture.catalog, request)
	job, _, err := fixture.catalog.EnqueueRenditionJob(t.Context(), request)
	require.NoError(t, err)
	now := time.Now().UTC()
	catalog := &transientRenditionCatalog{Store: fixture.catalog}
	catalog.mutateWork = func(work *store.RenditionJobWork) {
		if work.ExecutionSnapshot == nil {
			return
		}
		mismatch := processingHash("restored-policy-mismatch")
		work.ExecutionIdentity.Authorization.PolicyFingerprint = mismatch
		work.ExecutionSnapshot.Identity.Authorization.PolicyFingerprint = mismatch
		work.ExecutionSnapshot.Authorization.PolicyFingerprint = mismatch
		_, fingerprint, fingerprintErr := document.CanonicalRenditionExecutionIdentityV1(
			work.ExecutionIdentity)
		require.NoError(t, fingerprintErr)
		work.Job.ExecutionIdentityFingerprint = fingerprint
	}
	worker, err := NewRenditionWorker(RenditionWorkerConfig{
		Catalog: catalog, Blobs: fixture.blobs,
		Runtime: resumableWorkerRuntime{provider: provider}, Gate: newTestOperationGate(),
		Owner:         "rendition-worker-policy-mismatch",
		LeaseDuration: time.Minute, IdleDelay: time.Millisecond,
		Clock: func() time.Time { return now },
	})
	require.NoError(t, err)

	processed, err := worker.RunOne(t.Context())
	require.NoError(t, err)
	assert.True(t, processed)
	current, err := fixture.catalog.RenditionJobByID(t.Context(), job.ID)
	require.NoError(t, err)
	assert.Equal(t, store.RenditionJobRetryWait, current.State)

	baseProvider.renderErr = nil
	now = now.Add(20 * time.Minute)
	processed, err = worker.RunOne(t.Context())
	require.NoError(t, err)
	assert.True(t, processed)
	current, err = fixture.catalog.RenditionJobByID(t.Context(), job.ID)
	require.NoError(t, err)
	assert.Equal(t, store.RenditionJobOperatorRequired, current.State)
	assert.Equal(t, store.RenditionFailureAmbiguous, current.FailureCode)
	assert.Equal(t, 1, baseProvider.calls)
	assert.Empty(t, provider.resumes)
}

func TestRenditionWorkerQuarantinesMalformedDurableSnapshot(t *testing.T) {
	t.Parallel()
	fixture := newPublicationFixture(t)
	baseProvider := newWorkerProvider(t)
	providerErr, err := document.NewRenditionProviderError(
		document.RenditionErrorAmbiguousSubmission, time.Nanosecond,
		errors.New("private cause"),
	)
	require.NoError(t, err)
	baseProvider.renderErr = providerErr
	provider := &resumableWorkerProvider{workerProvider: baseProvider}
	profile := workerProcessingProfile(t, provider.Descriptor())
	fixture.profile = profile
	request := workerJobRequest(fixture.versionID, profile, provider.Descriptor())
	grantWorkerConsent(t, fixture.catalog, request)
	job, _, err := fixture.catalog.EnqueueRenditionJob(t.Context(), request)
	require.NoError(t, err)
	now := time.Now().UTC()
	catalog := &transientRenditionCatalog{Store: fixture.catalog}
	catalog.mutateWork = func(work *store.RenditionJobWork) {
		if work.ExecutionSnapshot == nil {
			return
		}
		work.ExecutionSnapshot.Identity.ContractVersion = "malformed-contract"
	}
	resumeCalls := 0
	worker, err := NewRenditionWorker(RenditionWorkerConfig{
		Catalog: catalog, Blobs: fixture.blobs,
		Runtime: resumableWorkerRuntime{provider: provider, resumeCalls: &resumeCalls},
		Gate:    newTestOperationGate(), Owner: "rendition-worker-malformed-snapshot",
		LeaseDuration: time.Minute, IdleDelay: time.Millisecond,
		Clock: func() time.Time { return now },
	})
	require.NoError(t, err)

	processed, err := worker.RunOne(t.Context())
	require.NoError(t, err)
	assert.True(t, processed)
	current, err := fixture.catalog.RenditionJobByID(t.Context(), job.ID)
	require.NoError(t, err)
	assert.Equal(t, store.RenditionJobRetryWait, current.State)

	baseProvider.renderErr = nil
	now = now.Add(20 * time.Minute)
	processed, err = worker.RunOne(t.Context())
	require.NoError(t, err)
	assert.True(t, processed)
	current, err = fixture.catalog.RenditionJobByID(t.Context(), job.ID)
	require.NoError(t, err)
	assert.Equal(t, store.RenditionJobOperatorRequired, current.State)
	assert.Equal(t, store.RenditionFailureAmbiguous, current.FailureCode)
	assert.Zero(t, resumeCalls)
	assert.Equal(t, 1, baseProvider.calls)
}

func TestRenditionWorkerReselectsAuthorizedWaiterWhenBeginConsentChanges(t *testing.T) {
	t.Parallel()
	checkRenditionWorkerReselectsAuthorizedWaiterWhenBeginConsentChanges(t, newPublicationFixture)
}

func checkRenditionWorkerReselectsAuthorizedWaiterWhenBeginConsentChanges(t *testing.T, newFixture publicationFixtureFactory) {
	t.Helper()
	fixture := newFixture(t)
	provider := newWorkerProvider(t)
	profile := workerProcessingProfile(t, provider.Descriptor())
	fixture.profile = profile
	firstRequest := workerJobRequest(fixture.versionID, profile, provider.Descriptor())
	firstRequest.Authorization.Principal = "operator:first-waiter"
	grantWorkerConsent(t, fixture.catalog, firstRequest)
	job, firstWaiter, err := fixture.catalog.EnqueueRenditionJob(t.Context(), firstRequest)
	require.NoError(t, err)
	second, err := fixture.catalog.CreateFile(t.Context(), fixture.catalog.RootID(),
		"shared-authority.pdf", fixture.mustSourceHash(), int64(len(workerSourceBytes)),
		"application/pdf")
	require.NoError(t, err)
	secondRequest := firstRequest
	secondRequest.ContentVersionID = second.CurrentVersionID
	secondRequest.Authorization.Principal = "operator:second-waiter"
	grantWorkerConsent(t, fixture.catalog, secondRequest)
	_, secondWaiter, err := fixture.catalog.EnqueueRenditionJob(t.Context(), secondRequest)
	require.NoError(t, err)

	revokedRequest, survivingVersion := firstRequest, second.CurrentVersionID
	if secondWaiter.ID < firstWaiter.ID {
		revokedRequest, survivingVersion = secondRequest, fixture.versionID
	}
	catalog := &transientRenditionCatalog{Store: fixture.catalog}
	catalog.beforeBegin = func(ctx context.Context) error {
		_, revokeErr := fixture.catalog.RevokeConsent(
			ctx, store.ProcessingConsentRevocationRequest{
				Principal: revokedRequest.Authorization.Principal,
				Scope:     revokedRequest.Authorization.Scope,
			})
		return revokeErr
	}
	now := time.Now().UTC()
	worker, err := NewRenditionWorker(RenditionWorkerConfig{
		Catalog: catalog, Blobs: fixture.blobs,
		Runtime: workerRuntime{provider: provider}, Gate: newTestOperationGate(),
		Owner: "rendition-worker-reselection", LeaseDuration: time.Minute,
		IdleDelay: time.Millisecond, Clock: func() time.Time { return now },
	})
	require.NoError(t, err)

	processed, err := worker.RunOne(t.Context())
	require.NoError(t, err)
	assert.True(t, processed)
	assert.Zero(t, provider.calls)
	current, err := fixture.catalog.RenditionJobByID(t.Context(), job.ID)
	require.NoError(t, err)
	assert.Equal(t, store.RenditionJobQueued, current.State)

	processed, err = worker.RunOne(t.Context())
	require.NoError(t, err)
	assert.True(t, processed)
	assert.Equal(t, 1, provider.calls)
	current, err = fixture.catalog.RenditionJobByID(t.Context(), job.ID)
	require.NoError(t, err)
	assert.Equal(t, store.RenditionJobCompleted, current.State)
	assert.Equal(t, 1, current.PublishedWaiterCount)
	_, err = fixture.catalog.ActiveRendition(t.Context(), survivingVersion, profile.Fingerprint)
	require.NoError(t, err)
}

func TestRenditionWorkerFailsClosedWhenConsentIsRevokedBeforeEgress(t *testing.T) {
	t.Parallel()
	checkRenditionWorkerFailsClosedWhenConsentIsRevokedBeforeEgress(t, newPublicationFixture)
}

func checkRenditionWorkerFailsClosedWhenConsentIsRevokedBeforeEgress(t *testing.T, newFixture publicationFixtureFactory) {
	t.Helper()
	fixture := newFixture(t)
	provider := newWorkerProvider(t)
	profile := workerProcessingProfile(t, provider.Descriptor())
	fixture.profile = profile
	request := workerJobRequest(fixture.versionID, profile, provider.Descriptor())
	grantWorkerConsent(t, fixture.catalog, request)
	job, _, err := fixture.catalog.EnqueueRenditionJob(t.Context(), request)
	require.NoError(t, err)
	_, err = fixture.catalog.RevokeConsent(t.Context(), store.ProcessingConsentRevocationRequest{
		Principal: request.Authorization.Principal,
		Scope:     request.Authorization.Scope,
	})
	require.NoError(t, err)
	now := time.Now().UTC()
	worker, err := NewRenditionWorker(RenditionWorkerConfig{
		Catalog: fixture.catalog, Blobs: fixture.blobs,
		Runtime: workerRuntime{provider: provider}, Gate: newTestOperationGate(),
		Owner:         "rendition-worker-test",
		LeaseDuration: time.Minute, IdleDelay: time.Millisecond,
		Clock: func() time.Time { return now },
	})
	require.NoError(t, err)

	processed, err := worker.RunOne(t.Context())
	require.NoError(t, err)
	assert.True(t, processed)
	assert.Zero(t, provider.calls)
	current, err := fixture.catalog.RenditionJobByID(t.Context(), job.ID)
	require.NoError(t, err)
	assert.Equal(t, store.RenditionJobFailed, current.State)
	assert.Equal(t, store.RenditionFailureConsent, current.FailureCode)

	grantWorkerConsent(t, fixture.catalog, request)
	requeued, waiter, err := fixture.catalog.EnqueueRenditionJob(t.Context(), request)
	require.NoError(t, err)
	assert.Equal(t, store.RenditionJobQueued, requeued.State)
	assert.Equal(t, "waiting", waiter.State)
	now = time.Now().UTC()
	processed, err = worker.RunOne(t.Context())
	require.NoError(t, err)
	assert.True(t, processed)
	assert.Equal(t, 1, provider.calls)
	current, err = fixture.catalog.RenditionJobByID(t.Context(), job.ID)
	require.NoError(t, err)
	assert.Equal(t, store.RenditionJobCompleted, current.State)
}

func TestRenditionWorkerRejectsPreparedExecutionIdentityDriftBeforeEgress(t *testing.T) {
	t.Parallel()
	fixture := newPublicationFixture(t)
	provider := newWorkerProvider(t)
	profile := workerProcessingProfile(t, provider.Descriptor())
	fixture.profile = profile
	request := workerJobRequest(fixture.versionID, profile, provider.Descriptor())
	grantWorkerConsent(t, fixture.catalog, request)
	job, _, err := fixture.catalog.EnqueueRenditionJob(t.Context(), request)
	require.NoError(t, err)
	now := time.Now().UTC()
	worker, err := NewRenditionWorker(RenditionWorkerConfig{
		Catalog: fixture.catalog, Blobs: fixture.blobs,
		Runtime: driftedWorkerRuntime{provider: provider}, Gate: newTestOperationGate(),
		Owner: "rendition-worker-drift-test", LeaseDuration: time.Minute,
		IdleDelay: time.Millisecond, Clock: func() time.Time { return now },
	})
	require.NoError(t, err)
	processed, err := worker.RunOne(t.Context())
	require.NoError(t, err)
	assert.True(t, processed)
	assert.Zero(t, provider.calls)
	current, err := fixture.catalog.RenditionJobByID(t.Context(), job.ID)
	require.NoError(t, err)
	assert.Equal(t, store.RenditionJobFailed, current.State)
	assert.Equal(t, store.RenditionFailureTerminal, current.FailureCode)
}

func TestRenditionWorkerReclaimsStagedBuildWithoutCallingProviderAgain(t *testing.T) {
	t.Parallel()
	checkRenditionWorkerReclaimsStagedBuildWithoutCallingProviderAgain(t, newPublicationFixture)
}

func checkRenditionWorkerReclaimsStagedBuildWithoutCallingProviderAgain(t *testing.T, newFixture publicationFixtureFactory) {
	t.Helper()
	fixture := newFixture(t)
	provider := newWorkerProvider(t)
	profile := workerProcessingProfile(t, provider.Descriptor())
	fixture.profile = profile
	request := workerJobRequest(fixture.versionID, profile, provider.Descriptor())
	grantWorkerConsent(t, fixture.catalog, request)
	job, waiter, err := fixture.catalog.EnqueueRenditionJob(t.Context(), request)
	require.NoError(t, err)
	started := time.Now().UTC()
	claim, err := fixture.catalog.ClaimRenditionJob(
		t.Context(), job.ID, "crashed-worker", started, time.Second)
	require.NoError(t, err)
	work, err := fixture.catalog.RenditionJobWorkByClaim(t.Context(), claim, started)
	require.NoError(t, err)
	runtime := workerRuntime{provider: provider}
	execution, err := runtime.Prepare(t.Context(), work, started)
	require.NoError(t, err)
	defer func() { require.NoError(t, execution.Upload.Close()) }()
	snapshot, err := document.SealRenditionExecutionAt(
		started, execution.Provider, execution.Upload, execution.Authorization,
		execution.EvidencePolicy, execution.RenditionPolicy)
	require.NoError(t, err)
	_, err = fixture.catalog.BeginRenditionProvider(
		t.Context(), claim, waiter.ID, started, snapshot)
	require.NoError(t, err)
	result, err := document.RenderRenditionWithResume(
		t.Context(), provider, execution.Upload, execution.Authorization, nil, nil)
	require.NoError(t, err)
	staged, err := buildRenditionJobCandidate(work, execution, result, started)
	require.NoError(t, err)
	crashedWorker, err := NewRenditionWorker(RenditionWorkerConfig{
		Catalog: fixture.catalog, Blobs: fixture.blobs, Runtime: runtime,
		Gate:  newTestOperationGate(),
		Owner: "crashed-worker", LeaseDuration: time.Minute, IdleDelay: time.Millisecond,
		Clock: func() time.Time { return started },
	})
	require.NoError(t, err)
	require.NoError(t, crashedWorker.stageArtifactsAndBuild(t.Context(), claim, staged))
	assert.Equal(t, 1, provider.calls)

	reclaimedAt := started.Add(2 * time.Minute)
	recoveredWorker, err := NewRenditionWorker(RenditionWorkerConfig{
		Catalog: fixture.catalog, Blobs: fixture.blobs, Runtime: runtime,
		Gate:  newTestOperationGate(),
		Owner: "recovered-worker", LeaseDuration: time.Minute, IdleDelay: time.Millisecond,
		Clock: func() time.Time { return reclaimedAt },
	})
	require.NoError(t, err)
	processed, err := recoveredWorker.RunOne(t.Context())
	require.NoError(t, err)
	assert.True(t, processed)
	assert.Equal(t, 1, provider.calls, "a staged immutable build resumes after provider egress")
	current, err := fixture.catalog.RenditionJobByID(t.Context(), job.ID)
	require.NoError(t, err)
	assert.Equal(t, store.RenditionJobCompleted, current.State)
}

var workerSourceBytes = []byte("synthetic private-free source")

type workerUpload struct {
	*bytes.Reader

	metadata   document.AuthorizedUploadMetadata
	closeCalls *atomic.Int32
}

func (upload *workerUpload) Close() error {
	if upload.closeCalls != nil {
		upload.closeCalls.Add(1)
	}
	return nil
}
func (upload *workerUpload) Metadata() document.AuthorizedUploadMetadata { return upload.metadata }

type workerRuntime struct{ provider *workerProvider }

type countingWorkerRuntime struct {
	provider         *workerProvider
	prepareCalls     *int
	uploadCloseCalls *atomic.Int32
}

func (runtime countingWorkerRuntime) Prepare(
	ctx context.Context, work store.RenditionJobWork, now time.Time,
) (RenditionExecution, error) {
	*runtime.prepareCalls++
	execution, err := (workerRuntime{provider: runtime.provider}).Prepare(ctx, work, now)
	if err != nil {
		return RenditionExecution{}, err
	}
	upload, ok := execution.Upload.(*workerUpload)
	if !ok {
		return RenditionExecution{}, errors.New("synthetic runtime returned unexpected upload type")
	}
	upload.closeCalls = runtime.uploadCloseCalls
	return execution, nil
}

type driftedWorkerRuntime struct {
	provider       *workerProvider
	policyMismatch bool
	unsafeFilename bool
}

func (runtime driftedWorkerRuntime) Prepare(
	ctx context.Context, work store.RenditionJobWork, now time.Time,
) (RenditionExecution, error) {
	execution, err := (workerRuntime{provider: runtime.provider}).Prepare(ctx, work, now)
	if err != nil {
		return RenditionExecution{}, err
	}
	if runtime.policyMismatch {
		execution.Authorization.PolicyFingerprint = processingHash("seal-policy-mismatch")
		return execution, nil
	}
	upload, ok := execution.Upload.(*workerUpload)
	if !ok {
		return RenditionExecution{}, errors.New("synthetic runtime returned unexpected upload type")
	}
	if runtime.unsafeFilename {
		upload.metadata.Filename = "../escaped.pdf"
		execution.Authorization.DiscloseFilename = true
		return execution, nil
	}
	upload.metadata.CapabilityRecordChecksum = processingHash("runtime-drift")
	execution.Authorization.CapabilityRecordChecksum = upload.metadata.CapabilityRecordChecksum
	return execution, nil
}

type ineligibleWorkerRuntime struct {
	prepareCalls *int
	err          error
}

func (runtime ineligibleWorkerRuntime) Prepare(
	context.Context, store.RenditionJobWork, time.Time,
) (RenditionExecution, error) {
	*runtime.prepareCalls++
	return RenditionExecution{}, runtime.err
}

type expiringWorkerRuntime struct{ provider *workerProvider }

func (runtime expiringWorkerRuntime) Prepare(
	ctx context.Context, work store.RenditionJobWork, now time.Time,
) (RenditionExecution, error) {
	execution, err := (workerRuntime(runtime)).Prepare(ctx, work, now)
	if err != nil {
		return RenditionExecution{}, err
	}
	execution.Authorization.ExpiresAt = now.Add(time.Nanosecond).
		Format("2006-01-02T15:04:05.000000000Z")
	return execution, nil
}

func (runtime workerRuntime) Prepare(
	_ context.Context, work store.RenditionJobWork, now time.Time,
) (RenditionExecution, error) {
	metadata := work.ExecutionIdentity.Upload
	authorization := document.RenditionAuthorization{
		ProviderID:                  runtime.provider.descriptor.ID,
		DescriptorFingerprint:       runtime.provider.descriptor.Fingerprint,
		PolicyFingerprint:           runtime.provider.descriptor.PolicyFingerprint,
		RenditionRequestFingerprint: work.Profile.RenditionRequestFingerprint,
		SourceSHA256:                work.Job.SourceSHA256, SourceBytes: metadata.ByteLength,
		CapabilityRecordChecksum: metadata.CapabilityRecordChecksum,
		ProviderMetadataChecksum: metadata.ProviderMetadataChecksum,
		MediaFamily:              metadata.MediaFamily, MediaType: metadata.MediaType,
		InputKind: metadata.InputKind,
		AllowedArtifactRoles: []document.EvidenceArtifactRole{
			document.EvidenceArtifactStructured,
		}, MaxArtifacts: 1,
		MaxProviderMarkdownBytes: 0, MaxArtifactBytes: 1 << 20, MaxTotalResultBytes: 1 << 20,
		AuthorizedAt: now.Format("2006-01-02T15:04:05.000000000Z"),
		ExpiresAt:    now.Add(10 * time.Minute).Format("2006-01-02T15:04:05.000000000Z"),
	}
	evidence, err := document.NewEvidencePolicy(100_000)
	if err != nil {
		return RenditionExecution{}, err
	}
	rendition, err := document.NewRenditionPolicy(document.RenditionLimits{
		MaxDocumentChars: 100_000, MaxUnitRunes: 1000, MaxSegmentRunes: 100,
	})
	if err != nil {
		return RenditionExecution{}, err
	}
	return RenditionExecution{
		Provider:      runtime.provider,
		Upload:        &workerUpload{Reader: bytes.NewReader(workerSourceBytes), metadata: metadata},
		Authorization: authorization, EvidencePolicy: evidence, RenditionPolicy: rendition,
	}, nil
}

type resumableWorkerRuntime struct {
	provider               *resumableWorkerProvider
	prepareCalls           *int
	resumeCalls            *int
	prepareWorkFilename    *string
	resumeWorkFilename     *string
	resumeSnapshotFilename *string
}

func (runtime resumableWorkerRuntime) Prepare(
	ctx context.Context, work store.RenditionJobWork, now time.Time,
) (RenditionExecution, error) {
	if runtime.prepareCalls != nil {
		*runtime.prepareCalls++
	}
	if runtime.prepareWorkFilename != nil {
		*runtime.prepareWorkFilename = work.ExecutionIdentity.Upload.Filename
	}
	execution, err := (workerRuntime{provider: runtime.provider.workerProvider}).Prepare(ctx, work, now)
	execution.Provider = runtime.provider
	return execution, err
}

func (runtime resumableWorkerRuntime) ResumeProvider(
	_ context.Context, work store.RenditionJobWork, snapshot document.RenditionExecutionSnapshotV1,
) (document.RenditionProvider, error) {
	if runtime.resumeCalls != nil {
		*runtime.resumeCalls++
	}
	if runtime.resumeWorkFilename != nil {
		*runtime.resumeWorkFilename = work.ExecutionIdentity.Upload.Filename
	}
	if runtime.resumeSnapshotFilename != nil {
		*runtime.resumeSnapshotFilename = snapshot.Identity.Upload.Filename
	}
	return runtime.provider, nil
}

type workerProvider struct {
	textForSource  bool
	descriptor     document.RenditionDescriptor
	renderErr      error
	calls          int
	authorizations []document.RenditionAuthorization
	renderStarted  chan struct{}
	renderRelease  chan struct{}
}

type resumableWorkerProvider struct {
	*workerProvider

	resumes       []string
	sourceUploads int
}

func (provider *resumableWorkerProvider) RenderResumable(
	ctx context.Context, upload document.AuthorizedUpload,
	authorization document.RenditionAuthorization, resume *document.RenditionResumeHandle,
	checkpoint document.RenditionResumeCheckpoint,
) (document.RenditionResult, error) {
	if resume == nil {
		if _, err := io.Copy(io.Discard, upload); err != nil {
			return document.RenditionResult{}, err
		}
		provider.sourceUploads++
		if err := checkpoint(document.RenditionResumeHandle{Value: "remote-job-1"}); err != nil {
			return document.RenditionResult{}, err
		}
	} else {
		provider.resumes = append(provider.resumes, resume.Value)
	}
	return provider.Render(ctx, upload, authorization)
}

type failOnceRenditionBlobWriter struct {
	delegate *blob.Store
	failed   bool
}

type leaseFailureRenditionBlobWriter struct {
	*blob.Store
	afterMutation bool
}

func (writer *leaseFailureRenditionBlobWriter) WithMutation(ctx context.Context, fn func() error) error {
	if writer.afterMutation {
		return errors.Join(writer.Store.WithMutation(ctx, fn), errors.New("synthetic blob lease failure"))
	}
	return errors.New("synthetic blob lease failure")
}

var errSyntheticTransientCatalog = errors.New("synthetic transient catalog failure")
var errSyntheticTransientRenewal = errors.New("synthetic transient renewal failure")

type transientRenditionCatalog struct {
	*store.Store

	claimFailures       atomic.Int32
	workFailures        atomic.Int32
	recordFailures      atomic.Int32
	stageFailures       atomic.Int32
	renewalFailures     atomic.Int32
	claimAttempts       atomic.Int32
	recordAttempts      atomic.Int32
	recordTimes         []time.Time
	renewalAttempts     atomic.Int32
	renewalSuccesses    atomic.Int32
	beforeBeginOnce     sync.Once
	beforeBegin         func(context.Context) error
	afterBeginOnce      sync.Once
	afterBegin          func()
	mutateWork          func(*store.RenditionJobWork)
	failClaimsForever   bool
	failRecordsForever  bool
	failRenewalsForever bool
	claimError          error
	workError           error
}

func (catalog *transientRenditionCatalog) RenditionJobWorkByClaim(
	ctx context.Context, claim store.RenditionJobClaim, at time.Time,
) (store.RenditionJobWork, error) {
	if catalog.workError != nil && catalog.workFailures.Add(-1) >= 0 {
		return store.RenditionJobWork{}, catalog.workError
	}
	work, err := catalog.Store.RenditionJobWorkByClaim(ctx, claim, at)
	if err == nil && catalog.mutateWork != nil {
		catalog.mutateWork(&work)
	}
	return work, err
}

func (catalog *transientRenditionCatalog) BeginRenditionProviderEgress(
	ctx context.Context, claim store.RenditionJobClaim, waiterID string, at time.Time,
	snapshots ...document.RenditionExecutionSnapshotV1,
) (store.ProviderOperationAuthorization, *store.ProviderEgressFence, error) {
	var hookErr error
	catalog.beforeBeginOnce.Do(func() {
		if catalog.beforeBegin != nil {
			hookErr = catalog.beforeBegin(ctx)
		}
	})
	if hookErr != nil {
		return store.ProviderOperationAuthorization{}, nil, hookErr
	}
	authorization, fence, err := catalog.Store.BeginRenditionProviderEgress(
		ctx, claim, waiterID, at, snapshots...)
	if err == nil {
		catalog.afterBeginOnce.Do(func() {
			if catalog.afterBegin != nil {
				catalog.afterBegin()
			}
		})
	}
	return authorization, fence, err
}

func (catalog *transientRenditionCatalog) ClaimNextRenditionJob(
	ctx context.Context, owner string, at time.Time, lease time.Duration,
) (store.RenditionJobClaim, bool, error) {
	catalog.claimAttempts.Add(1)
	if catalog.failClaimsForever || catalog.claimFailures.Add(-1) >= 0 {
		if catalog.claimError != nil {
			return store.RenditionJobClaim{}, false, catalog.claimError
		}
		return store.RenditionJobClaim{}, false, errSyntheticTransientCatalog
	}
	return catalog.Store.ClaimNextRenditionJob(ctx, owner, at, lease)
}

func (catalog *transientRenditionCatalog) RecordRenditionBlob(
	ctx context.Context, hash string, size int64, physical store.BlobPhysical,
) error {
	catalog.recordAttempts.Add(1)
	catalog.recordTimes = append(catalog.recordTimes, time.Now())
	if catalog.failRecordsForever || catalog.recordFailures.Add(-1) >= 0 {
		return errSyntheticTransientCatalog
	}
	return catalog.Store.RecordRenditionBlob(ctx, hash, size, physical)
}

func (catalog *transientRenditionCatalog) StageRenditionJobBuild(
	ctx context.Context, claim store.RenditionJobClaim, build store.RenditionBuildRecord, at time.Time,
) error {
	if catalog.stageFailures.Add(-1) >= 0 {
		return errSyntheticTransientCatalog
	}
	return catalog.Store.StageRenditionJobBuild(ctx, claim, build, at)
}

func (catalog *transientRenditionCatalog) RenewRenditionJobClaim(
	ctx context.Context, claim store.RenditionJobClaim, at time.Time, lease time.Duration,
) (store.RenditionJobClaim, error) {
	catalog.renewalAttempts.Add(1)
	if catalog.failRenewalsForever {
		return store.RenditionJobClaim{}, errSyntheticTransientCatalog
	}
	if catalog.renewalFailures.Add(-1) >= 0 {
		return store.RenditionJobClaim{}, errSyntheticTransientRenewal
	}
	renewed, err := catalog.Store.RenewRenditionJobClaim(ctx, claim, at, lease)
	if err == nil {
		catalog.renewalSuccesses.Add(1)
	}
	return renewed, err
}

func (catalog *transientRenditionCatalog) RenditionJobErrorRetryable(err error) bool {
	return errors.Is(err, errSyntheticTransientCatalog) || errors.Is(err, errSyntheticTransientRenewal) ||
		catalog.Store.RenditionJobErrorRetryable(err)
}

func (writer *failOnceRenditionBlobWriter) WriteDetailedContext(
	ctx context.Context, reader io.Reader,
) (blob.WriteReceipt, error) {
	if !writer.failed {
		writer.failed = true
		return blob.WriteReceipt{}, errors.New("synthetic local staging failure")
	}
	return writer.delegate.WriteDetailedContext(ctx, reader)
}

func (writer *failOnceRenditionBlobWriter) WithMutation(
	ctx context.Context, fn func() error,
) error {
	return writer.delegate.WithMutation(ctx, fn)
}

func newWorkerProvider(tb testing.TB) *workerProvider {
	tb.Helper()
	descriptor, err := document.NewRenditionDescriptor(document.RenditionDescriptor{
		ID: "synthetic.worker-v1", ContractVersion: document.RenditionProviderContractVersion,
		PolicyFingerprint: processingHash("worker-policy"),
		TrustBoundary:     document.RenditionTrustLocalProcess,
		SupportedFormats: []document.RenditionFormatCapability{{
			MediaFamily: "pdf", MediaType: "application/pdf", InputKind: document.RenditionInputOriginalFile,
		}},
		ReturnsStructured: true,
		ArtifactRoles:     []document.EvidenceArtifactRole{document.EvidenceArtifactStructured},
	})
	require.NoError(tb, err)
	return &workerProvider{descriptor: descriptor}
}

func (provider *workerProvider) Descriptor() document.RenditionDescriptor {
	return provider.descriptor
}

func (provider *workerProvider) Render(
	_ context.Context, _ document.AuthorizedUpload, authorization document.RenditionAuthorization,
) (document.RenditionResult, error) {
	provider.calls++
	provider.authorizations = append(provider.authorizations, authorization)
	if provider.renderStarted != nil {
		close(provider.renderStarted)
	}
	if provider.renderRelease != nil {
		<-provider.renderRelease
	}
	if provider.renderErr != nil {
		return document.RenditionResult{}, provider.renderErr
	}
	authorizationFingerprint, err := authorization.Fingerprint()
	if err != nil {
		return document.RenditionResult{}, err
	}
	text := "Synthetic worker output"
	if provider.textForSource {
		text += " " + authorization.SourceSHA256
	}
	now := time.Now().UTC()
	return document.RenditionResult{
		Evidence: document.SourceEvidenceV1{
			ContractVersion: document.SourceEvidenceContractV1,
			Completeness:    document.EvidenceDegradedProvenance,
			Family:          "pdf", UnitKind: document.EvidenceUnitGeneric,
			Omissions: []document.SourceEvidenceOmissionV1{{
				Kind: document.EvidenceOmissionField, Field: "natural_provenance",
				Reason: "synthetic provider exposes generic provenance",
			}},
			Units: []document.SourceEvidenceUnitV1{{
				Order: 0, Text: text,
				Locator: document.SourceEvidenceLocatorV1{
					Kind:        document.EvidenceLocatorGeneric,
					IndexOrigin: document.EvidenceIndexOriginNone,
				},
			}},
		},
		Receipt: document.RenditionReceipt{
			ProviderID:                  provider.descriptor.ID,
			DescriptorFingerprint:       provider.descriptor.Fingerprint,
			PolicyFingerprint:           provider.descriptor.PolicyFingerprint,
			RenditionRequestFingerprint: authorization.RenditionRequestFingerprint,
			AuthorizationFingerprint:    authorizationFingerprint,
			SourceSHA256:                authorization.SourceSHA256, OperationID: "synthetic-operation",
			StartedAt:   now.Format("2006-01-02T15:04:05.000000000Z"),
			CompletedAt: now.Format("2006-01-02T15:04:05.000000000Z"),
			Usage:       document.RenditionUsage{Requests: 1, InputBytes: authorization.SourceBytes},
		},
	}, nil
}

func workerProcessingProfile(
	tb testing.TB, descriptor document.RenditionDescriptor,
) store.ProcessingProfileRecord {
	tb.Helper()
	profile := document.ProcessingProfileV1{
		ContractVersion: document.ProcessingProfileContractV1,
		Rendition: &document.RenditionBindingV1{
			AdapterContract:          "rendition-adapter/v1",
			AuthorizationFingerprint: processingHash("worker-authorization"),
			CredentialBinding:        "credential:synthetic",
			DeploymentFingerprint:    processingHash("worker-deployment"),
			Descriptor: document.ProviderDescriptorV1{
				ID: descriptor.ID, Fingerprint: descriptor.Fingerprint,
			},
			DisclosureFingerprint: processingHash("worker-disclosure"),
			MaxDocumentBytes:      1 << 20, MaxResponseBytes: 1 << 20, MaxUnits: 100,
			Name: "primary", RequestedArtifacts: []document.EvidenceArtifactRole{
				document.EvidenceArtifactStructured,
			}, TrustBoundary: "synthetic-vault",
			UploadOptionsFingerprint: processingHash("worker-upload"),
		},
		EvidenceLexical: document.EvidenceLexicalPolicyV1{
			CompletenessFingerprint:     processingHash("worker-completeness"),
			LexicalSegmenterFingerprint: processingHash("worker-segmenter"),
			MaxDocumentChars:            100_000,
			MaxSegmentRunes:             100, MaxUnitRunes: 1000,
			NormalizedEvidenceContract: document.NormalizedEvidenceContractV1,
			NormalizerFingerprint:      processingHash("worker-normalizer"),
			RenditionContract:          document.RenditionContractV1,
			SanitizerFingerprint:       processingHash("worker-sanitizer"),
			SourceEvidenceContract:     document.SourceEvidenceContractV1,
		},
		Retrieval: document.RetrievalPolicyV1{LexicalLimit: 100, VectorLimit: 100},
		RetentionDisclosure: document.RetentionDisclosurePolicyV1{
			AttachmentPolicyFingerprint: processingHash("worker-attachment-policy"),
			ConsentFingerprint:          processingHash("worker-consent"),
			RetainSanitizedMarkdown:     true, TrustBoundary: "synthetic-vault",
		},
	}
	canonical, fingerprints, err := document.CanonicalProfile(profile)
	require.NoError(tb, err)
	return store.ProcessingProfileRecord{
		Fingerprint: fingerprints.Profile, CanonicalProfile: jsontext.Value(canonical),
		RenditionRequestFingerprint:    fingerprints.RenditionRequest,
		EvidenceLexicalFingerprint:     fingerprints.EvidenceLexical,
		RetentionDisclosureFingerprint: fingerprints.RetentionDisclosure,
		AttachmentPolicyFingerprint:    profile.RetentionDisclosure.AttachmentPolicyFingerprint,
		ConsentFingerprint:             profile.RetentionDisclosure.ConsentFingerprint,
		RenditionDisclosureFingerprint: profile.Rendition.DisclosureFingerprint,
		TrustBoundary:                  profile.RetentionDisclosure.TrustBoundary,
	}
}

func workerJobRequest(
	versionID string, profile store.ProcessingProfileRecord, descriptor document.RenditionDescriptor,
) store.RenditionJobRequest {
	digest := sha256.Sum256(workerSourceBytes)
	metadata := document.AuthorizedUploadMetadata{
		Filename: "source.pdf", MediaFamily: "pdf", MediaType: "application/pdf",
		ByteLength: int64(len(workerSourceBytes)), SHA256: hex.EncodeToString(digest[:]),
		CapabilityRecordChecksum: processingHash("worker-capability"),
		ProviderMetadataChecksum: processingHash("worker-provider-metadata"),
		InputKind:                document.RenditionInputOriginalFile,
	}
	authorization := document.RenditionAuthorization{
		ProviderID: descriptor.ID, DescriptorFingerprint: descriptor.Fingerprint,
		PolicyFingerprint:           descriptor.PolicyFingerprint,
		RenditionRequestFingerprint: profile.RenditionRequestFingerprint,
		SourceSHA256:                metadata.SHA256, SourceBytes: metadata.ByteLength,
		CapabilityRecordChecksum: metadata.CapabilityRecordChecksum,
		ProviderMetadataChecksum: metadata.ProviderMetadataChecksum,
		MediaFamily:              metadata.MediaFamily, MediaType: metadata.MediaType,
		InputKind:            metadata.InputKind,
		AllowedArtifactRoles: []document.EvidenceArtifactRole{document.EvidenceArtifactStructured},
		MaxArtifacts:         1, MaxArtifactBytes: 1 << 20, MaxTotalResultBytes: 1 << 20,
		AuthorizedAt: "2026-08-25T00:00:00.000000000Z",
		ExpiresAt:    "2026-08-25T00:10:00.000000000Z",
	}
	evidence, err := document.NewEvidencePolicy(100_000)
	if err != nil {
		panic(err)
	}
	rendition, err := document.NewRenditionPolicy(document.RenditionLimits{
		MaxDocumentChars: 100_000, MaxUnitRunes: 1000, MaxSegmentRunes: 100,
	})
	if err != nil {
		panic(err)
	}
	executionIdentity, err := document.NewRenditionExecutionIdentityV1(
		metadata, authorization, evidence, rendition)
	if err != nil {
		panic(err)
	}
	return store.RenditionJobRequest{
		ContentVersionID: versionID, Profile: profile,
		ExecutionIdentity: executionIdentity,
		CapturedArtifactPolicy: jsontext.Value(
			`{"roles":[{"max_count":1,"min_count":1,"role":"normalized_evidence"},{"max_count":1,"min_count":1,"role":"sanitized_markdown"}],"version":1}`),
		Authorization: store.ProviderOperationAuthorizationRequest{
			Principal: "operator:synthetic", Scope: "document-processing",
			ProfileFingerprint:      profile.Fingerprint,
			DisclosureFingerprint:   profile.RenditionDisclosureFingerprint,
			InputClasses:            []string{"original_file"},
			RetainedArtifactClasses: []string{"normalized_evidence", "sanitized_markdown"},
		},
	}
}

func grantWorkerConsent(t *testing.T, catalog *store.Store, request store.RenditionJobRequest) {
	t.Helper()
	_, err := catalog.GrantConsent(t.Context(), store.ProcessingConsentGrantRequest{
		Principal: request.Authorization.Principal, Scope: request.Authorization.Scope,
		ProfileFingerprint:      request.Authorization.ProfileFingerprint,
		DisclosureFingerprint:   request.Authorization.DisclosureFingerprint,
		InputClasses:            request.Authorization.InputClasses,
		RetainedArtifactClasses: request.Authorization.RetainedArtifactClasses,
	})
	require.NoError(t, err)
}

func workerProviderError(t *testing.T, code document.RenditionErrorCode) error {
	t.Helper()
	err, makeErr := document.NewRenditionProviderError(code, 0, errors.New("private cause"))
	require.NoError(t, makeErr)
	return err
}

var _ io.ReadCloser = (*workerUpload)(nil)

func TestRenditionWorkerRejectsTypedNilRuntime(t *testing.T) {
	t.Parallel()
	fixture := newPublicationFixture(t)
	var runtime *RenditionRuntimeRegistry

	assert.NotPanics(t, func() {
		_, err := NewRenditionWorker(RenditionWorkerConfig{
			Catalog: fixture.catalog, Blobs: fixture.blobs, Runtime: runtime,
			Gate:  newTestOperationGate(),
			Owner: "rendition-worker-test", LeaseDuration: time.Minute,
			IdleDelay: time.Millisecond,
		})
		require.ErrorContains(t, err, "requires catalog, blob store, runtime, and operation gate")
	})
}

func TestRenditionRuntimeRegistryStartsWorkerOnlyAfterRegistration(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		registry := NewRenditionRuntimeRegistry()
		assert.False(t, registry.Ready(),
			"a restored queue must remain dormant until a provider adapter is available")
		ready := make(chan error, 1)
		go func() { ready <- registry.WaitReady(t.Context()) }()
		synctest.Wait()
		select {
		case err := <-ready:
			require.FailNowf(t, "registry became ready before registration", "error: %v", err)
		default:
		}

		provider := newWorkerProvider(t)
		require.NoError(t, registry.Register(
			provider.Descriptor().Fingerprint, workerRuntime{provider: provider}))
		assert.True(t, registry.Ready())
		require.NoError(t, <-ready)
	})
}

func TestRenditionRuntimeRegistryMissingDescriptorAfterRegistration(t *testing.T) {
	t.Parallel()
	provider := newWorkerProvider(t)
	work := store.RenditionJobWork{Profile: workerProcessingProfile(t, provider.Descriptor())}
	var snapshot document.RenditionExecutionSnapshotV1
	snapshot.Identity.Authorization.DescriptorFingerprint = provider.Descriptor().Fingerprint
	registry := NewRenditionRuntimeRegistry()

	_, err := registry.Prepare(t.Context(), work, time.Now())
	require.ErrorIs(t, err, ErrRenditionRuntimeUnavailable)
	_, err = registry.ResumeProvider(t.Context(), work, snapshot)
	require.ErrorIs(t, err, ErrRenditionRuntimeUnavailable)

	registry.Seal()
	_, err = registry.Prepare(t.Context(), work, time.Now())
	require.ErrorIs(t, err, ErrRenditionRuntimeStale)
	_, err = registry.ResumeProvider(t.Context(), work, snapshot)
	require.ErrorIs(t, err, ErrRenditionRuntimeStale)
	require.ErrorContains(t, registry.Register(provider.Descriptor().Fingerprint,
		workerRuntime{provider: provider}), "registration is sealed")
}

func TestRenditionProviderRetryDelayEscalatesAndCaps(t *testing.T) {
	t.Parallel()
	assert.Equal(t, time.Second, renditionProviderRetryDelay(1))
	assert.Equal(t, 2*time.Second, renditionProviderRetryDelay(2))
	assert.Equal(t, 512*time.Second, renditionProviderRetryDelay(10))
	assert.Equal(t, 10*time.Minute, renditionProviderRetryDelay(11))
	assert.Equal(t, 10*time.Minute, renditionProviderRetryDelay(100))
}

func TestRenditionWorkerRejectsChangedSourcesBeforeEgress(t *testing.T) {
	t.Parallel()
	checkRenditionWorkerRejectsChangedSourcesBeforeEgress(t, newPublicationFixture)
}

func checkRenditionWorkerRejectsChangedSourcesBeforeEgress(t *testing.T, newFixture publicationFixtureFactory) {
	t.Helper()
	for _, mutation := range []string{"unchanged", "replace", "trash", "revoke"} {
		t.Run(mutation, func(t *testing.T) {
			fixture := newFixture(t)
			provider := newWorkerProvider(t)
			descriptor := provider.descriptor
			descriptor.Fingerprint = ""
			descriptor.TrustBoundary = document.RenditionTrustHostedProvider
			var err error
			provider.descriptor, err = document.NewRenditionDescriptor(descriptor)
			require.NoError(t, err)
			profile := workerProcessingProfile(t, provider.Descriptor())
			fixture.profile = profile
			request := workerJobRequest(fixture.versionID, profile, provider.Descriptor())
			grantWorkerConsent(t, fixture.catalog, request)
			job, _, err := fixture.catalog.EnqueueRenditionJob(t.Context(), request)
			require.NoError(t, err)
			version, err := fixture.catalog.ContentVersionByID(t.Context(), fixture.versionID)
			require.NoError(t, err)
			catalog := &transientRenditionCatalog{Store: fixture.catalog}
			catalog.beforeBegin = func(ctx context.Context) error {
				switch mutation {
				case "replace":
					replacement, err := fixture.blobs.WriteDetailedContext(ctx, bytes.NewReader([]byte("synthetic replacement")))
					if err != nil {
						return err
					}
					_, _, err = fixture.catalog.ReplaceContent(ctx, version.NodeID, store.UnconditionalRev, replacement.Hash, replacement.Size, "application/pdf", processingBlobPhysical(t, replacement))
					return err
				case "trash":
					_, _, err := fixture.catalog.Trash(ctx, version.NodeID, store.UnconditionalRev)
					return err
				case "revoke":
					_, err := fixture.catalog.RevokeConsent(ctx, store.ProcessingConsentRevocationRequest{Principal: request.Authorization.Principal, Scope: request.Authorization.Scope})
					return err
				}
				return nil
			}
			worker, err := NewRenditionWorker(RenditionWorkerConfig{Catalog: catalog, Blobs: fixture.blobs, Runtime: workerRuntime{provider: provider}, Gate: newTestOperationGate(), Owner: "consent-probe", LeaseDuration: time.Minute, IdleDelay: time.Millisecond})
			require.NoError(t, err)
			processed, runErr := worker.RunOne(t.Context())
			current, err := fixture.catalog.NodeByID(t.Context(), version.NodeID)
			require.NoError(t, err)
			state, err := fixture.catalog.RenditionJobByID(t.Context(), job.ID)
			require.NoError(t, err)
			require.NoError(t, runErr)
			require.True(t, processed)
			if mutation == "unchanged" {
				require.Equal(t, 1, provider.calls)
				require.Equal(t, store.RenditionJobCompleted, state.State)
			} else {
				require.Zero(t, provider.calls)
				require.Equal(t, store.RenditionJobFailed, state.State)
				if mutation != "revoke" {
					require.Equal(t, store.RenditionFailureStaleAuthority, state.FailureCode)
				}
			}
			if mutation == "replace" {
				require.NotEqual(t, version.ID, current.CurrentVersionID)
			}
			if mutation == "trash" {
				require.NotNil(t, current.TrashedAt)
			}
		})
	}
}

func TestRenditionWorkerRejectsResumeAfterSourceChanges(t *testing.T) {
	t.Parallel()
	checkRenditionWorkerRejectsResumeAfterSourceChanges(t, newPublicationFixture)
}

func checkRenditionWorkerRejectsResumeAfterSourceChanges(t *testing.T, newFixture publicationFixtureFactory) {
	t.Helper()
	for _, scenario := range []struct {
		mutation string
		shared   bool
	}{
		{"replace", false}, {"trash", false}, {"replace", true}, {"trash", true},
	} {
		name := scenario.mutation
		if scenario.shared {
			name += "/shared"
		}
		t.Run(name, func(t *testing.T) {
			fixture := newFixture(t)
			base := newWorkerProvider(t)
			descriptor := base.descriptor
			descriptor.Fingerprint = ""
			descriptor.TrustBoundary = document.RenditionTrustHostedProvider
			var err error
			base.descriptor, err = document.NewRenditionDescriptor(descriptor)
			require.NoError(t, err)
			provider := &resumableWorkerProvider{workerProvider: base}
			profile := workerProcessingProfile(t, provider.Descriptor())
			fixture.profile = profile
			request := workerJobRequest(fixture.versionID, profile, provider.Descriptor())
			grantWorkerConsent(t, fixture.catalog, request)
			job, waiter, err := fixture.catalog.EnqueueRenditionJob(t.Context(), request)
			require.NoError(t, err)
			version, err := fixture.catalog.ContentVersionByID(t.Context(), fixture.versionID)
			require.NoError(t, err)
			var survivor store.RenditionJobWaiter
			if scenario.shared {
				second, err := fixture.catalog.CreateFile(t.Context(), fixture.catalog.RootID(), "shared-source.pdf", version.BlobHash, version.Size, version.MimeType)
				require.NoError(t, err)
				secondRequest := request
				secondRequest.ContentVersionID = second.CurrentVersionID
				_, secondWaiter, err := fixture.catalog.EnqueueRenditionJob(t.Context(), secondRequest)
				require.NoError(t, err)
				survivor = secondWaiter
				if secondWaiter.ID < waiter.ID {
					survivor, waiter = waiter, secondWaiter
					version, err = fixture.catalog.ContentVersionByID(t.Context(), second.CurrentVersionID)
					require.NoError(t, err)
				}
			}
			now := time.Now().UTC()
			worker, err := NewRenditionWorker(RenditionWorkerConfig{Catalog: fixture.catalog, Blobs: &failOnceRenditionBlobWriter{delegate: fixture.blobs}, Runtime: resumableWorkerRuntime{provider: provider}, Gate: newTestOperationGate(), Owner: "consent-resume-probe", LeaseDuration: time.Minute, IdleDelay: time.Millisecond, Clock: func() time.Time { return now }})
			require.NoError(t, err)
			_, err = worker.RunOne(t.Context())
			require.NoError(t, err)
			current, err := fixture.catalog.RenditionJobByID(t.Context(), job.ID)
			require.NoError(t, err)
			require.Equal(t, store.RenditionJobRetryWait, current.State)
			if scenario.mutation == "trash" {
				_, _, err = fixture.catalog.Trash(t.Context(), version.NodeID, store.UnconditionalRev)
				require.NoError(t, err)
			} else {
				replacement, err := fixture.blobs.WriteDetailedContext(t.Context(), bytes.NewReader([]byte("synthetic resume replacement")))
				require.NoError(t, err)
				_, _, err = fixture.catalog.ReplaceContent(t.Context(), version.NodeID, store.UnconditionalRev, replacement.Hash, replacement.Size, "application/pdf", processingBlobPhysical(t, replacement))
				require.NoError(t, err)
			}
			now = now.Add(20 * time.Minute)
			_, runErr := worker.RunOne(t.Context())
			current, err = fixture.catalog.RenditionJobByID(t.Context(), job.ID)
			require.NoError(t, err)
			require.NoError(t, runErr)
			require.Equal(t, 1, provider.sourceUploads)
			if scenario.shared {
				require.Equal(t, []string{"remote-job-1"}, provider.resumes)
				require.Equal(t, store.RenditionJobCompleted, current.State)
				published, err := fixture.catalog.RenditionJobWaiterByID(t.Context(), survivor.ID)
				require.NoError(t, err)
				require.Equal(t, "published", published.State)
			} else {
				require.Empty(t, provider.resumes)
				require.Equal(t, store.RenditionJobFailed, current.State)
				require.Equal(t, store.RenditionFailureStaleAuthority, current.FailureCode)
			}
			rejected, err := fixture.catalog.RenditionJobWaiterByID(t.Context(), waiter.ID)
			require.NoError(t, err)
			require.Equal(t, "rejected", rejected.State)
		})
	}
}
