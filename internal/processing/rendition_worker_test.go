package processing

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/docling"
	"go.kenn.io/docbank/document/media"
	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/jobs"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
)

func TestRenditionWorkerPublishesNormalizedBuildAndAllAuthorizedWaiters(t *testing.T) {
	t.Parallel()
	checkRenditionWorkerPublishesNormalizedBuildAndAllAuthorizedWaiters(t, newPublicationFixture)
}

func checkRenditionWorkerPublishesNormalizedBuildAndAllAuthorizedWaiters(t *testing.T, newFixture publicationFixtureFactory) {
	t.Helper()
	fixture := newFixture(t)
	provider := newWorkerProvider(t)
	request := fixture.consentedRequest(t, provider.Descriptor())
	job, _ := mustEnqueueRendition(t, fixture.catalog, request)
	second := mustFile(t, fixture.catalog, fixture.catalog.RootID(),
		"same-source.pdf", fixture.mustSourceHash(), int64(len(workerSourceBytes)), "application/pdf")
	request.ContentVersionID = second.CurrentVersionID
	mustEnqueueRendition(t, fixture.catalog, request)

	now := time.Now().UTC()
	worker := fixture.worker(t, RenditionWorkerConfig{Runtime: workerRuntime{provider: provider}, Clock: func() time.Time { return now }})
	assert.True(t, mustRunRendition(t, worker))
	assert.Equal(t, 1, provider.calls)

	current := mustRenditionJob(t, fixture.catalog, job.ID)
	assert.Equal(t, processingstore.RenditionJobCompleted, current.State)
	assert.Equal(t, 2, current.PublishedWaiterCount)
	firstView := mustActiveRendition(t, fixture.catalog, fixture.versionID, fixture.profile.Fingerprint)
	secondView := mustActiveRendition(t, fixture.catalog, second.CurrentVersionID, fixture.profile.Fingerprint)
	assert.Equal(t, job.ID, firstView.Build.ID)
	assert.Equal(t, job.ID, secondView.Build.ID)
	assert.Equal(t, firstView.Build.Artifacts, secondView.Build.Artifacts,
		"version-scoped attachment identity must not enter shared artifact records")
	assert.Equal(t, document.EvidenceDegradedProvenance, firstView.Build.Completeness)

	late := mustFile(t, fixture.catalog, fixture.catalog.RootID(),
		"late-same-source.pdf", fixture.mustSourceHash(), int64(len(workerSourceBytes)), "application/pdf")
	request.ContentVersionID = late.CurrentVersionID
	reopened, _ := mustEnqueueRendition(t, fixture.catalog, request)
	assert.Equal(t, processingstore.RenditionJobQueued, reopened.State)
	assert.Equal(t, processingstore.RenditionPhaseBuildStaged, reopened.Phase)
	now = time.Now().UTC().Add(time.Second)
	assert.True(t, mustRunRendition(t, worker))
	assert.Equal(t, 1, provider.calls, "a late waiter must reuse the completed shared build")
	lateView := mustActiveRendition(t, fixture.catalog, late.CurrentVersionID, fixture.profile.Fingerprint)
	assert.Equal(t, job.ID, lateView.Build.ID)

	request.Authorization.Principal = "operator:already-active"
	grantWorkerConsent(t, fixture.catalog, request)
	alreadyActive, waiter := mustEnqueueRendition(t, fixture.catalog, request)
	assert.Equal(t, processingstore.RenditionJobCompleted, alreadyActive.State)
	assert.Equal(t, "published", waiter.State)
	assert.False(t, mustRunRendition(t, worker))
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
			job := fixture.queueRendition(t, provider.Descriptor())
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
				worker := fixture.worker(t, RenditionWorkerConfig{Runtime: workerRuntime{provider: provider}, Gate: gate})
				result := make(chan error, 1)
				go func() {
					_, runErr := worker.RunOne(ctx)
					result <- runErr
				}()
				synctest.Wait()
				require.Zero(t, provider.calls)
				current := mustRenditionJob(t, fixture.catalog, job.ID)
				assert.Equal(t, processingstore.RenditionJobQueued, current.State)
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
	request := fixture.consentedRequest(t, provider.Descriptor())
	mustEnqueueRendition(t, fixture.catalog, request)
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
		worker := fixture.worker(t, RenditionWorkerConfig{Runtime: workerRuntime{provider: provider}, Gate: gate})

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
			for _, inFlight := range []bool{false, true} {
				synctest.Test(t, func(t *testing.T) {
					testRenditionWorkerFencesConsentRevocationThroughProviderExecution(t, resumable, inFlight)
				})
			}
		})
	}
}

func testRenditionWorkerFencesConsentRevocationThroughProviderExecution(
	t *testing.T, resumable, inFlight bool,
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
	request := fixture.consentedRequest(t, provider.Descriptor())
	mustEnqueueRendition(t, fixture.catalog, request)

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
	worker := fixture.worker(t, RenditionWorkerConfig{Catalog: catalog, Runtime: runtime})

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
	if inFlight {
		allow()
		<-provider.renderStarted
	}
	revoked := make(chan error, 1)
	go func() {
		_, revokeErr := fixture.catalog.RevokeConsent(
			t.Context(), processingstore.ProcessingConsentRevocationRequest{
				Principal: request.Authorization.Principal,
				Scope:     request.Authorization.Scope,
			})
		revoked <- revokeErr
	}()
	synctest.Wait()
	assert.Len(t, revoked, 1)
	allow()
	synctest.Wait()
	assert.Len(t, workerDone, 1, "withdrawal should interrupt the provider")
	close(provider.renderRelease)
	require.NoError(t, <-revoked)
	require.NoError(t, <-workerDone)
	if inFlight {
		require.Equal(t, 1, provider.calls)
	} else {
		require.Zero(t, provider.calls)
	}
	if inFlight && !resumable {
		// A canceled upload may have reached the provider. Require a fresh
		// grant and explicit confirmation before sending it again.
		request.ExplicitStart, request.RetryUnknownOutcome = true, true
		_, _, err := fixture.catalog.EnqueueRenditionJob(t.Context(), request)
		require.ErrorIs(t, err, processingstore.ErrProcessingConsentRevoked)
		grantWorkerConsent(t, fixture.catalog, request)
		request.RetryUnknownOutcome = false
		_, _, err = fixture.catalog.EnqueueRenditionJob(t.Context(), request)
		require.ErrorIs(t, err, processingstore.ErrRenditionJobTerminal)
		request.RetryUnknownOutcome = true
		job, _ := mustEnqueueRendition(t, fixture.catalog, request)
		provider.renderStarted = nil
		require.True(t, mustRunRendition(t, worker))
		require.Equal(t, 2, provider.calls)
		assertRenditionOutcome(t, fixture.catalog, job.ID, processingstore.RenditionJobCompleted, "")
	}
}

func TestRenditionWorkerRetriesTransientCatalogFailuresWithinClaim(t *testing.T) {
	t.Parallel()
	for _, failurePoint := range []string{"claim", "post-egress record"} {
		t.Run(failurePoint, func(t *testing.T) {
			fixture := newPublicationFixture(t)
			provider := newWorkerProvider(t)
			job := fixture.queueRendition(t, provider.Descriptor())
			catalog := &transientRenditionCatalog{Store: fixture.catalog}
			if failurePoint == "claim" {
				catalog.claimFailures.Store(1)
			} else {
				catalog.recordFailures.Store(5)
			}
			worker := fixture.worker(t, RenditionWorkerConfig{Catalog: catalog, Runtime: workerRuntime{provider: provider}})

			if failurePoint == "claim" {
				processed, runErr := worker.RunOne(t.Context())
				assert.False(t, processed)
				require.True(t, isRenditionWorkerRetryable(runErr),
					"claim contention must unwind the daemon operation gate")
			}
			processed, runErr := worker.RunOne(t.Context())
			require.NoError(t, runErr)
			assert.True(t, processed)
			assert.Equal(t, 1, provider.calls,
				"retrying a catalog mutation must not repeat provider egress")
			current := mustRenditionJob(t, fixture.catalog, job.ID)
			assert.Equal(t, processingstore.RenditionJobCompleted, current.State)
		})
	}
}

func TestRenditionWorkerReleasesMaintenanceDuringRetry(t *testing.T) {
	t.Parallel()
	for _, stage := range []string{"artifact catalog", "build save"} {
		t.Run(stage, func(t *testing.T) {
			t.Parallel()
			fixture := newPublicationFixture(t)
			provider := newWorkerProvider(t)
			job := fixture.queueRendition(t, provider.Descriptor())
			now := time.Now()
			synctest.Test(t, func(t *testing.T) {
				time.Sleep(time.Until(now))
				catalog := &transientRenditionCatalog{Store: fixture.catalog}
				gate := newTestOperationGate()
				cfg := RenditionWorkerConfig{Catalog: catalog, Runtime: workerRuntime{provider: provider}, Gate: gate, IdleDelay: time.Second}
				failures, attempts := &catalog.recordFailures, &catalog.recordAttempts
				if stage == "build save" {
					catalog.stageError = errors.New("catalog full")
					failures, attempts = &catalog.stageFailures, &catalog.stageAttempts
					cfg.LeaseDuration = 3 * time.Second
				} else {
					catalog.catalogError = errors.New("catalog full")
				}
				failures.Store(100)
				worker := fixture.worker(t, cfg)
				ctx, cancel := context.WithCancel(t.Context())
				done := make(chan error, 1)
				go func() { _, runErr := worker.RunOne(ctx); done <- runErr }()
				defer func() {
					cancel()
					if err := <-done; err != nil {
						assert.ErrorIs(t, err, context.Canceled)
					}
				}()
				synctest.Wait()
				require.Positive(t, attempts.Load())
				maintenance := make(chan error, 1)
				go func() {
					maintenance <- gate.MaintainContext(ctx, func() error {
						return fixture.blobs.WithMaintenance(ctx, func() error { return nil })
					})
				}()
				synctest.Wait()
				select {
				case err := <-maintenance:
					require.NoError(t, err)
				default:
					t.Fatal("maintenance blocked during retry")
				}
				if stage == "build save" {
					time.Sleep(time.Second)
					synctest.Wait()
					require.Positive(t, catalog.renewalAttempts.Load())
				}
				failures.Store(0)
				time.Sleep(worker.idleDelay)
				synctest.Wait()
				current := mustRenditionJob(t, fixture.catalog, job.ID)
				require.Equal(t, processingstore.RenditionJobCompleted, current.State)
				require.Equal(t, 1, provider.calls)
			})
		})
	}
}

func TestRenditionWorkerBuildSaveStopsOnFencedClaim(t *testing.T) {
	t.Parallel()
	fixture := newPublicationFixture(t)
	provider := newWorkerProvider(t)
	request := fixture.consentedRequest(t, provider.Descriptor())
	mustEnqueueRendition(t, fixture.catalog, request)
	catalog := &transientRenditionCatalog{Store: fixture.catalog, stageError: processingstore.ErrRenditionJobFenced}
	catalog.stageFailures.Store(1)
	worker := fixture.worker(t, RenditionWorkerConfig{Catalog: catalog, Runtime: workerRuntime{provider: provider}})
	processed, err := worker.RunOne(t.Context())
	require.True(t, processed)
	require.Equal(t, int32(1), catalog.stageAttempts.Load())
	require.ErrorIs(t, err, processingstore.ErrRenditionJobFenced)
	require.Equal(t, 1, provider.calls)
}

func TestRenditionWorkerWakesOnEnqueue(t *testing.T) {
	t.Parallel()
	fixture := newPublicationFixture(t)
	provider := newWorkerProvider(t)
	request := fixture.consentedRequest(t, provider.Descriptor())
	synctest.Test(t, func(t *testing.T) {
		worker := fixture.worker(t, RenditionWorkerConfig{
			Runtime: workerRuntime{provider: provider}, IdleDelay: time.Second, Wake: fixture.catalog.RenditionQueued(),
		})
		supervisor := jobs.New(t.Context(), nil)
		require.NoError(t, supervisor.StartWorker("process:renditions", worker.Run))
		defer func() { require.NoError(t, supervisor.Shutdown(t.Context())) }()
		synctest.Wait()
		job, _ := mustEnqueueRendition(t, fixture.catalog, request)
		synctest.Wait()
		current := mustRenditionJob(t, fixture.catalog, job.ID)
		require.Equal(t, processingstore.RenditionJobCompleted, current.State)
	})
}

func TestRenditionWorkerTransientCatalogRetryCancelsCleanly(t *testing.T) {
	t.Parallel()
	fixture := newPublicationFixture(t)
	synctest.Test(t, func(t *testing.T) {
		catalog := &transientRenditionCatalog{Store: fixture.catalog, failClaimsForever: true}
		worker := fixture.worker(t, RenditionWorkerConfig{Catalog: catalog, Runtime: workerRuntime{provider: newWorkerProvider(t)}})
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
	for _, point := range []string{"lost claim commit response", "claimed read"} {
		t.Run(point, func(t *testing.T) {
			fixture := newPublicationFixture(t)
			provider := newWorkerProvider(t)
			request := fixture.consentedRequest(t, provider.Descriptor())
			now := time.Now().UTC()
			synctest.Test(t, func(t *testing.T) {
				time.Sleep(time.Until(now))
				job, _ := mustEnqueueRendition(t, fixture.catalog, request)
				catalogErr := errors.New("synthetic catalog failure")
				catalog := &transientRenditionCatalog{Store: fixture.catalog, catalogError: catalogErr}
				switch point {
				case "lost claim commit response":
					catalog.claimFailures.Store(1)
					catalog.commitFailedClaim = true
				case "claimed read":
					catalog.workFailures.Store(1)
				}
				worker := fixture.worker(t, RenditionWorkerConfig{Catalog: catalog, Runtime: workerRuntime{provider: provider}, IdleDelay: time.Second})
				supervisor := jobs.New(t.Context(), nil)
				require.NoError(t, supervisor.StartWorker("process:renditions", worker.Run))
				defer func() { require.NoError(t, supervisor.Shutdown(t.Context())) }()
				synctest.Wait()
				state := supervisor.Snapshot()[0]
				require.Contains(t, state.Error, catalogErr.Error())
				require.Equal(t, jobs.StatusRunning, state.Status)
				if point == "claimed read" {
					time.Sleep(worker.idleDelay)
					synctest.Wait()
					require.Contains(t, supervisor.Snapshot()[0].Error, catalogErr.Error())
					catalog.claimFailures.Store(1)
					time.Sleep(250 * time.Millisecond)
					synctest.Wait()
					attempts := catalog.claimAttempts.Load()
					time.Sleep(250 * time.Millisecond)
					synctest.Wait()
					require.Equal(t, attempts, catalog.claimAttempts.Load())
					time.Sleep(250 * time.Millisecond)
					synctest.Wait()
					require.Equal(t, attempts+1, catalog.claimAttempts.Load())
					time.Sleep(worker.leaseDuration)
				} else {
					time.Sleep(worker.leaseDuration + worker.idleDelay)
				}
				synctest.Wait()
				current := mustRenditionJob(t, fixture.catalog, job.ID)
				require.Equal(t, processingstore.RenditionJobCompleted, current.State)
				require.Equal(t, 1, provider.calls)
				require.Empty(t, supervisor.Snapshot()[0].Error)
			})
		})
	}
}

func TestRenditionWorkerClearsClaimErrorAfterEmptyScan(t *testing.T) {
	t.Parallel()
	fixture := newPublicationFixture(t)
	synctest.Test(t, func(t *testing.T) {
		catalog := &transientRenditionCatalog{Store: fixture.catalog}
		catalog.claimFailures.Store(2)
		worker := fixture.worker(t, RenditionWorkerConfig{Catalog: catalog, Runtime: workerRuntime{provider: newWorkerProvider(t)}, IdleDelay: time.Second})
		supervisor := jobs.New(t.Context(), nil)
		require.NoError(t, supervisor.StartWorker("process:renditions", worker.Run))
		defer func() { require.NoError(t, supervisor.Shutdown(t.Context())) }()
		synctest.Wait()
		require.NotEmpty(t, supervisor.Snapshot()[0].Error)
		time.Sleep(750 * time.Millisecond)
		synctest.Wait()
		require.Empty(t, supervisor.Snapshot()[0].Error)
		catalog.claimFailures.Store(1)
		time.Sleep(time.Second)
		synctest.Wait()
		require.Equal(t, int32(4), catalog.claimAttempts.Load())
		time.Sleep(250 * time.Millisecond)
		synctest.Wait()
		require.Equal(t, int32(5), catalog.claimAttempts.Load())
	})
}

func TestRenditionWorkerStopsLeaseWhileRenewalRetries(t *testing.T) {
	t.Parallel()
	fixture := newPublicationFixture(t)
	synctest.Test(t, func(t *testing.T) {
		catalog := &transientRenditionCatalog{
			Store: fixture.catalog, failRenewalsForever: true,
		}
		worker := fixture.worker(t, RenditionWorkerConfig{
			Catalog: catalog, Runtime: workerRuntime{provider: newWorkerProvider(t)}, LeaseDuration: 3 * time.Second,
		})
		leaseCtx, stopLease := worker.keepLease(t.Context(), processingstore.RenditionJobClaim{})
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
	job := fixture.queueRendition(t, provider.Descriptor())
	now := time.Now()
	synctest.Test(t, func(t *testing.T) {
		// Queued work keeps the timestamps assigned by the real fixture.
		time.Sleep(time.Until(now))
		synctest.Wait()
		catalog := &transientRenditionCatalog{
			Store: fixture.catalog, failRecordsForever: true,
		}
		worker := fixture.worker(t, RenditionWorkerConfig{Catalog: catalog, Runtime: workerRuntime{provider: provider}})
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
	current := mustRenditionJob(t, fixture.catalog, job.ID)
	assert.Equal(t, processingstore.RenditionJobRunning, current.State)
	assert.NotEqual(t, processingstore.RenditionJobOperatorRequired, current.State)
}

func TestRenditionWorkerPersistsAmbiguousOutcomeWithoutResubmission(t *testing.T) {
	t.Parallel()
	checkRenditionWorkerPersistsAmbiguousOutcomeWithoutResubmission(t, newPublicationFixture)
}

func TestRenditionWorkerClassifiesRetainedTaskFailure(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name   string
		worker bool
		cause  error
		want   processingstore.RenditionFailureCode
	}{
		{"recoverable worker", true, document.ErrWorkerRetainedTaskFailed, processingstore.RenditionFailureProviderTaskFailed},
		{"other provider", false, document.ErrWorkerRetainedTaskFailed, processingstore.RenditionFailureTerminal},
		{"terminal worker", true, errors.New("terminal"), processingstore.RenditionFailureTerminal},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newPublicationFixture(t)
			provider := newWorkerProvider(t)
			if test.worker {
				descriptor, err := docling.WorkerDocumentDescriptor()
				require.NoError(t, err)
				provider.descriptor = descriptor
			}
			profile := workerProcessingProfile(t, provider.Descriptor(), func(p *document.ProcessingProfileV1) {
				if test.worker {
					p.Rendition.AdapterContract = document.WorkerDocumentAdapter
					p.Rendition.TrustBoundary = string(document.RenditionTrustOperatorNetwork)
					p.RetentionDisclosure.TrustBoundary = string(document.RenditionTrustOperatorNetwork)
				}
			})
			request := workerJobRequest(fixture.versionID, profile, provider.Descriptor())
			grantWorkerConsent(t, fixture.catalog, request)
			job, waiter := mustEnqueueRendition(t, fixture.catalog, request)
			now := time.Now().UTC()
			claim, err := fixture.catalog.ClaimRenditionJob(t.Context(), job.ID, "worker", now, time.Minute, nil)
			require.NoError(t, err)
			worker := fixture.worker(t, RenditionWorkerConfig{Runtime: workerRuntime{provider: provider}, Owner: "worker", Clock: func() time.Time { return now }})
			work, err := fixture.catalog.RenditionJobWorkByClaim(t.Context(), claim, now)
			require.NoError(t, err)
			execution, err := (workerRuntime{provider: provider}).Prepare(t.Context(), work, now)
			require.NoError(t, err)
			defer func() { require.NoError(t, execution.Upload.Close()) }()
			snapshot, err := document.SealRenditionExecutionAt(now, execution.Provider, execution.Upload, execution.Authorization, execution.EvidencePolicy, execution.RenditionPolicy)
			require.NoError(t, err)
			_, err = fixture.catalog.BeginRenditionProvider(t.Context(), claim, waiter.ID, now, snapshot)
			require.NoError(t, err)
			require.NoError(t, fixture.catalog.CheckpointRenditionProvider(t.Context(), claim, "retained-handle", now))
			work, err = fixture.catalog.RenditionJobWorkByClaim(t.Context(), claim, now)
			require.NoError(t, err)
			providerErr, err := document.NewRenditionProviderError(document.RenditionErrorMalformedEvidence, 0, test.cause)
			require.NoError(t, err)
			require.NoError(t, worker.classifyProviderError(t.Context(), claim, work, provider.Descriptor(), providerErr, true, 1))
			current := mustRenditionJob(t, fixture.catalog, job.ID)
			require.Equal(t, test.want, current.FailureCode)
		})
	}
}

// A returned result that can't be saved waits for an operator, and the log
// says why.
func TestRenditionWorkerLogsWhyAResultWasNotSaved(t *testing.T) {
	t.Parallel()
	fixture := newPublicationFixture(t)
	provider := newWorkerProvider(t)
	job := fixture.queueRendition(t, provider.Descriptor())
	var logs bytes.Buffer
	now := time.Now().UTC()
	worker := fixture.worker(t, RenditionWorkerConfig{
		Blobs: &failOnceRenditionBlobWriter{delegate: fixture.blobs}, Runtime: workerRuntime{provider: provider},
		Clock: func() time.Time { return now }, Logger: slog.New(slog.NewTextHandler(&logs, nil))})

	mustRunRendition(t, worker)
	assertRenditionOutcome(t, fixture.catalog, job.ID, processingstore.RenditionJobOperatorRequired, processingstore.RenditionFailureAmbiguous)
	assert.Contains(t, logs.String(), "synthetic local staging failure")
}

func checkRenditionWorkerPersistsAmbiguousOutcomeWithoutResubmission(t *testing.T, newFixture publicationFixtureFactory) {
	t.Helper()
	fixture := newFixture(t)
	provider := newWorkerProvider(t)
	provider.renderErr = workerProviderError(t, document.RenditionErrorAmbiguousSubmission)
	request := fixture.consentedRequest(t, provider.Descriptor())
	job, _ := mustEnqueueRendition(t, fixture.catalog, request)
	worker := fixture.worker(t, RenditionWorkerConfig{Runtime: workerRuntime{provider: provider}})

	require.True(t, mustRunRendition(t, worker))
	assertRenditionOutcome(t, fixture.catalog, job.ID, processingstore.RenditionJobOperatorRequired, processingstore.RenditionFailureAmbiguous)
	assert.False(t, mustRunRendition(t, worker))
	_, _, err := fixture.catalog.EnqueueRenditionJob(t.Context(), request)
	require.ErrorIs(t, err, processingstore.ErrRenditionJobOperatorRequired)
	assert.Equal(t, 1, provider.calls)

	provider.renderErr = nil
	request.ExplicitStart, request.RetryUnknownOutcome = true, true
	mustEnqueueRendition(t, fixture.catalog, request)
	require.True(t, mustRunRendition(t, worker))
	assert.Equal(t, 2, provider.calls)
	assertRenditionOutcome(t, fixture.catalog, job.ID, processingstore.RenditionJobCompleted, "")
}

func TestRenditionWorkerRetriesUnclassifiedResumeFailure(t *testing.T) {
	t.Parallel()
	fixture := newPublicationFixture(t)
	provider := newWorkerProvider(t)
	job := fixture.queueRendition(t, provider.Descriptor())
	now := time.Now().UTC()
	claim, err := fixture.catalog.ClaimRenditionJob(
		t.Context(), job.ID, "rendition-worker-resume-failure", now, time.Minute, nil)
	require.NoError(t, err)
	worker := fixture.worker(t, RenditionWorkerConfig{
		Runtime: workerRuntime{provider: provider}, Owner: "rendition-worker-resume-failure", Clock: func() time.Time { return now },
	})

	require.NoError(t, worker.classifyProviderError(
		t.Context(), claim, processingstore.RenditionJobWork{}, provider.Descriptor(), errors.New("synthetic resume adapter failure"), true, 1))
	assertRenditionOutcome(t, fixture.catalog, job.ID, processingstore.RenditionJobRetryWait, processingstore.RenditionFailureTransient)
}

func TestRenditionWorkerResubmitsDefinitiveTransientWithFreshSealedAuthority(t *testing.T) {
	t.Parallel()
	synctest.Test(t, resubmitsDefinitiveTransientWithFreshSealedAuthority)
}

func resubmitsDefinitiveTransientWithFreshSealedAuthority(t *testing.T) {
	fixture := newPublicationFixture(t)
	provider := newWorkerProvider(t)
	provider.descriptor.TrustBoundary = document.RenditionTrustHostedProvider
	provider.descriptor = mustRenditionDescriptor(t, provider.descriptor)
	providerErr, err := document.NewRenditionProviderError(
		document.RenditionErrorTransient, time.Nanosecond,
		errors.New("private cause"),
	)
	require.NoError(t, err)
	provider.renderErr = providerErr
	job := fixture.queueRendition(t, provider.Descriptor())
	prepareCalls := 0
	var uploadCloseCalls atomic.Int32
	runtime := &countingWorkerRuntime{
		provider: provider, prepareCalls: &prepareCalls, uploadCloseCalls: &uploadCloseCalls,
	}
	var logs bytes.Buffer
	worker := fixture.worker(t, RenditionWorkerConfig{Runtime: runtime, Logger: slog.New(slog.NewTextHandler(&logs, nil))})

	assert.True(t, mustRunRendition(t, worker))
	assert.Contains(t, logs.String(), "rendition provider failed temporarily")
	assert.NotContains(t, logs.String(), "private cause")
	current := mustRenditionJob(t, fixture.catalog, job.ID)
	assert.Equal(t, processingstore.RenditionJobRetryWait, current.State)
	assert.Equal(t, 1, current.ProviderAttempts)
	assert.Equal(t, int32(1), uploadCloseCalls.Load())

	provider.renderErr = nil
	time.Sleep(time.Nanosecond)
	assert.True(t, mustRunRendition(t, worker))
	assert.Equal(t, 2, provider.calls)
	assert.Equal(t, 2, prepareCalls,
		"a definitive no-handle retry is a new sealed submission, not a resume")
	assert.Equal(t, int32(2), uploadCloseCalls.Load(),
		"each fresh upload transfers to the renderer and is closed exactly once")
	current = mustRenditionJob(t, fixture.catalog, job.ID)
	assert.Equal(t, processingstore.RenditionJobCompleted, current.State)
	assert.Equal(t, 2, current.ProviderAttempts)
}

func TestRenditionWorkerFailsScanOutlastingItsAuthorization(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		fixture := newPublicationFixture(t)
		provider := newWorkerProvider(t)
		descriptor := provider.descriptor
		descriptor.ID = document.PDFPagesProviderID
		provider.descriptor = mustRenditionDescriptor(t, descriptor)
		// Keep the provider blocked until its authorization deadline cancels the call.
		provider.renderRelease = make(chan struct{})
		profile := workerProcessingProfile(t, provider.Descriptor(), func(p *document.ProcessingProfileV1) {
			p.Rendition.AdapterContract = document.PDFPagesAdapterContract
		})
		request := workerJobRequest(fixture.versionID, profile, provider.Descriptor())
		grantWorkerConsent(t, fixture.catalog, request)
		job, _ := mustEnqueueRendition(t, fixture.catalog, request)
		worker := fixture.worker(t, RenditionWorkerConfig{Runtime: workerRuntime{provider: provider}})
		require.True(t, mustRunRendition(t, worker))
		require.Equal(t, 1, provider.calls)
		assertRenditionOutcome(t, fixture.catalog, job.ID, processingstore.RenditionJobFailed, processingstore.RenditionFailureTerminal)
	})
}

// Each runtime below hands the worker an execution that must never reach the provider.
func TestRenditionWorkerRefusesUnsealableExecutionBeforeEgress(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name    string
		runtime func(*workerProvider) RenditionRuntime
		state   processingstore.RenditionJobState
		failure processingstore.RenditionFailureCode
		restore bool // the outcome must also survive a metadata export and import
	}{
		{name: "authorization expired at seal time", state: processingstore.RenditionJobRetryWait, failure: processingstore.RenditionFailureTransient,
			runtime: func(provider *workerProvider) RenditionRuntime { return expiringWorkerRuntime{provider: provider} }},
		{name: "policy mismatch at seal time", state: processingstore.RenditionJobFailed, failure: processingstore.RenditionFailureTerminal, restore: true,
			runtime: func(provider *workerProvider) RenditionRuntime {
				return driftedWorkerRuntime{provider: provider, policyMismatch: true}
			}},
		{name: "unsafe upload filename", state: processingstore.RenditionJobFailed, failure: processingstore.RenditionFailureTerminal,
			runtime: func(provider *workerProvider) RenditionRuntime {
				return driftedWorkerRuntime{provider: provider, unsafeFilename: true}
			}},
		{name: "prepared identity drift", state: processingstore.RenditionJobFailed, failure: processingstore.RenditionFailureTerminal,
			runtime: func(provider *workerProvider) RenditionRuntime { return driftedWorkerRuntime{provider: provider} }},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			fixture := newPublicationFixture(t)
			provider := newWorkerProvider(t)
			job := fixture.queueRendition(t, provider.Descriptor())
			base := time.Now().UTC()
			var clockStep atomic.Int64
			worker := fixture.worker(t, RenditionWorkerConfig{
				Runtime: test.runtime(provider),
				Clock:   func() time.Time { return base.Add(time.Duration(clockStep.Add(1)) * time.Second) },
			})

			assert.True(t, mustRunRendition(t, worker))
			assert.Zero(t, provider.calls)
			assertRenditionOutcome(t, fixture.catalog, job.ID, test.state, test.failure)
			if !test.restore {
				return
			}
			var exported bytes.Buffer
			require.NoError(t, fixture.catalog.ExportMetadata(t.Context(), &exported))
			restored := mustOpenStore(t, filepath.Join(t.TempDir(), "restored.db"))
			t.Cleanup(func() { require.NoError(t, restored.Close()) })
			require.NoError(t, restored.ImportMetadata(t.Context(), bytes.NewReader(exported.Bytes())))
			assertRenditionOutcome(t, restored, job.ID, test.state, test.failure)
		})
	}
}

func TestRenditionWorkerFailsSourceRefusedAtRuntime(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		err  error
		code processingstore.RenditionFailureCode
	}{
		{"source", fmt.Errorf("%w: %s", ErrSourceIneligible, media.CapabilityReasonSourceBytes), processingstore.RenditionFailureStaleAuthority},
		{"password removed after admission and restored unchanged", ErrPDFPasswordRequired, processingstore.RenditionFailurePDFPasswordRequired},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newPublicationFixture(t)
			provider := newWorkerProvider(t)
			request := fixture.consentedRequest(t, provider.Descriptor())
			job, _ := mustEnqueueRendition(t, fixture.catalog, request)
			now, prepareCalls := time.Now().UTC(), 0
			worker := fixture.worker(t, RenditionWorkerConfig{
				Runtime: ineligibleWorkerRuntime{prepareCalls: &prepareCalls, err: tc.err}, Clock: func() time.Time { return now },
			})
			mustRunRendition(t, worker)
			assert.Equal(t, 1, prepareCalls)
			current := mustRenditionJob(t, fixture.catalog, job.ID)
			assert.Equal(t, processingstore.RenditionJobFailed, current.State)
			assert.Equal(t, tc.code, current.FailureCode)
			assert.False(t, mustRunRendition(t, worker), "a refused source must not retry on its own")
			// Restoring the same password yields the original capability checksum and job ID.
			readmitted, _ := mustEnqueueRendition(t, fixture.catalog, request)
			require.Equal(t, job.ID, readmitted.ID)
			readmittedAt := time.Now().UTC()
			eligible := fixture.worker(t, RenditionWorkerConfig{Runtime: workerRuntime{provider: provider}, Clock: func() time.Time { return readmittedAt }})
			mustRunRendition(t, eligible)
			assert.Equal(t, 1, provider.calls)
			current = mustRenditionJob(t, fixture.catalog, job.ID)
			assert.Equal(t, processingstore.RenditionJobCompleted, current.State)
		})
	}
}

// A cause the user can fix is stored as its own code, and every failure is logged.
func TestRenditionWorkerNamesCausesTheUserCanFix(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		cause document.RenditionErrorCode
		text  string
		// refused marks an error the provider returned for the file.
		refused bool
		want    processingstore.RenditionFailureCode
	}{
		{name: "rejected key", cause: document.RenditionErrorAuthentication, want: processingstore.RenditionFailureProviderAuthentication},
		{name: "unsupported type", cause: document.RenditionErrorUnsupportedInput, want: processingstore.RenditionFailureUnsupportedInput},
		{name: "over the character limit", text: strings.Repeat("x", 100_001), want: processingstore.RenditionFailureDocumentCharsExceeded},
		{name: "refused request", cause: document.RenditionErrorPolicyRejected, refused: true, want: processingstore.RenditionFailureProviderRejected},
		{name: "local policy check", cause: document.RenditionErrorPolicyRejected, want: processingstore.RenditionFailureTerminal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newPublicationFixture(t)
			provider := newWorkerProvider(t)
			provider.text = tc.text
			if tc.cause != "" {
				provider.renderErr = workerProviderError(t, tc.cause)
			}
			if tc.refused {
				refused, err := document.NewRenditionProviderError(tc.cause, 0, document.ErrRenditionRequestRefused)
				require.NoError(t, err)
				provider.renderErr = refused
			}
			job := fixture.queueRendition(t, provider.Descriptor())
			var logs bytes.Buffer
			now := time.Now().UTC()
			worker := fixture.worker(t, RenditionWorkerConfig{Runtime: workerRuntime{provider: provider},
				Clock: func() time.Time { return now }, Logger: slog.New(slog.NewTextHandler(&logs, nil))})
			mustRunRendition(t, worker)
			assertRenditionOutcome(t, fixture.catalog, job.ID, processingstore.RenditionJobFailed, tc.want)
			failed, err := fixture.catalog.RenditionJobByID(t.Context(), job.ID)
			require.NoError(t, err)
			if tc.text != "" {
				assert.Equal(t, 100_001, failed.FailureCharacters)
				assert.Equal(t, 100_000, failed.FailureCharacterLimit)
			}
			assert.Contains(t, logs.String(), "code="+string(tc.want))
			assert.Contains(t, logs.String(), "version="+fixture.versionID)
		})
	}
}

func TestRenditionWorkerRetainsProviderCheckpointAcrossLocalStagingFailure(t *testing.T) {
	t.Parallel()
	checkRenditionWorkerRetainsProviderCheckpointAcrossLocalStagingFailure(t, newPublicationFixture)
}

func checkRenditionWorkerRetainsProviderCheckpointAcrossLocalStagingFailure(t *testing.T, newFixture publicationFixtureFactory) {
	t.Helper()
	fixture := newFixture(t)
	baseProvider := newWorkerProvider(t)
	provider := &resumableWorkerProvider{workerProvider: baseProvider}
	job := fixture.queueRendition(t, provider.Descriptor())
	now := time.Now().UTC()
	worker := fixture.worker(t, RenditionWorkerConfig{
		Blobs: &failOnceRenditionBlobWriter{delegate: fixture.blobs}, Runtime: workerRuntime{provider: baseProvider}, Clock: func() time.Time { return now },
	})
	worker.runtime = resumableWorkerRuntime{provider: provider}

	assert.True(t, mustRunRendition(t, worker))
	assert.Equal(t, 1, baseProvider.calls)
	assertRenditionOutcome(t, fixture.catalog, job.ID, processingstore.RenditionJobRetryWait, processingstore.RenditionFailureTransient)
}

func TestRenditionWorkerWithdrawalBeforeDurableResume(t *testing.T) {
	t.Parallel()
	fixture := newPublicationFixture(t)
	provider := &resumableWorkerProvider{workerProvider: newWorkerProvider(t)}
	request := fixture.consentedRequest(t, provider.Descriptor())
	job, _ := mustEnqueueRendition(t, fixture.catalog, request)
	now := time.Now().UTC()
	provider.renderErr = workerProviderError(t, document.RenditionErrorAmbiguousSubmission)
	worker := fixture.worker(t, RenditionWorkerConfig{Runtime: resumableWorkerRuntime{provider: provider}, Clock: func() time.Time { return now }})
	require.True(t, mustRunRendition(t, worker))
	assertRenditionOutcome(t, fixture.catalog, job.ID, processingstore.RenditionJobRetryWait, processingstore.RenditionFailureTransient)
	provider.renderErr = nil
	now = now.Add(20 * time.Minute)
	worker.catalog = &transientRenditionCatalog{Store: fixture.catalog, afterBegin: func() {
		_, err := fixture.catalog.RevokeConsent(t.Context(), processingstore.ProcessingConsentRevocationRequest{Principal: request.Authorization.Principal, Scope: request.Authorization.Scope})
		require.NoError(t, err)
	}}
	require.True(t, mustRunRendition(t, worker))
	assertRenditionOutcome(t, fixture.catalog, job.ID, processingstore.RenditionJobFailed, processingstore.RenditionFailureConsent)
	require.Empty(t, provider.resumes)
	require.Equal(t, 1, provider.sourceUploads)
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
	job := fixture.queueRendition(t, provider.Descriptor())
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
	worker := fixture.worker(t, RenditionWorkerConfig{Runtime: runtime, Clock: func() time.Time { return now }})

	assert.True(t, mustRunRendition(t, worker))
	assertRenditionOutcome(t, fixture.catalog, job.ID, processingstore.RenditionJobRetryWait, processingstore.RenditionFailureTransient)

	baseProvider.renderErr = nil
	now = now.Add(20 * time.Minute)
	assert.True(t, mustRunRendition(t, worker))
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
	current := mustRenditionJob(t, fixture.catalog, job.ID)
	assert.Equal(t, processingstore.RenditionJobCompleted, current.State)
}

// A resumable job whose durable authority no longer verifies goes to an operator
// without another provider call.
func TestRenditionWorkerQuarantinesUnverifiableResume(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name        string
		resumeCalls int // the runtime sees a policy mismatch, but never a malformed snapshot
		mutate      func(*testing.T, *processingstore.RenditionJobWork)
	}{
		{name: "policy mismatch", resumeCalls: 1, mutate: func(t *testing.T, work *processingstore.RenditionJobWork) {
			t.Helper()
			mismatch := processingHash("restored-policy-mismatch")
			work.ExecutionIdentity.Authorization.PolicyFingerprint = mismatch
			work.ExecutionSnapshot.Identity.Authorization.PolicyFingerprint = mismatch
			work.ExecutionSnapshot.Authorization.PolicyFingerprint = mismatch
			_, fingerprint, err := document.CanonicalRenditionExecutionIdentityV1(work.ExecutionIdentity)
			require.NoError(t, err)
			work.Job.ExecutionIdentityFingerprint = fingerprint
		}},
		{name: "malformed durable snapshot", mutate: func(_ *testing.T, work *processingstore.RenditionJobWork) {
			work.ExecutionSnapshot.Identity.ContractVersion = "malformed-contract"
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			fixture := newPublicationFixture(t)
			baseProvider := newWorkerProvider(t)
			providerErr, err := document.NewRenditionProviderError(
				document.RenditionErrorAmbiguousSubmission, time.Nanosecond, errors.New("private cause"))
			require.NoError(t, err)
			baseProvider.renderErr = providerErr
			provider := &resumableWorkerProvider{workerProvider: baseProvider}
			job := fixture.queueRendition(t, provider.Descriptor())
			now := time.Now().UTC()
			catalog := &transientRenditionCatalog{Store: fixture.catalog}
			catalog.mutateWork = func(work *processingstore.RenditionJobWork) {
				if work.ExecutionSnapshot != nil {
					test.mutate(t, work)
				}
			}
			resumeCalls := 0
			worker := fixture.worker(t, RenditionWorkerConfig{
				Catalog: catalog, Runtime: resumableWorkerRuntime{provider: provider, resumeCalls: &resumeCalls},
				Clock: func() time.Time { return now },
			})

			assert.True(t, mustRunRendition(t, worker))
			current := mustRenditionJob(t, fixture.catalog, job.ID)
			assert.Equal(t, processingstore.RenditionJobRetryWait, current.State)

			baseProvider.renderErr = nil
			now = now.Add(20 * time.Minute)
			assert.True(t, mustRunRendition(t, worker))
			assertRenditionOutcome(t, fixture.catalog, job.ID, processingstore.RenditionJobOperatorRequired, processingstore.RenditionFailureAmbiguous)
			assert.Equal(t, test.resumeCalls, resumeCalls)
			assert.Empty(t, provider.resumes)
			assert.Equal(t, 1, baseProvider.calls)
		})
	}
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
	job, firstWaiter := mustEnqueueRendition(t, fixture.catalog, firstRequest)
	second := mustFile(t, fixture.catalog, fixture.catalog.RootID(),
		"shared-authority.pdf", fixture.mustSourceHash(), int64(len(workerSourceBytes)),
		"application/pdf")
	secondRequest := firstRequest
	secondRequest.ContentVersionID = second.CurrentVersionID
	secondRequest.Authorization.Principal = "operator:second-waiter"
	grantWorkerConsent(t, fixture.catalog, secondRequest)
	_, secondWaiter := mustEnqueueRendition(t, fixture.catalog, secondRequest)

	revokedRequest, survivingVersion := firstRequest, second.CurrentVersionID
	if secondWaiter.ID < firstWaiter.ID {
		revokedRequest, survivingVersion = secondRequest, fixture.versionID
	}
	catalog := &transientRenditionCatalog{Store: fixture.catalog}
	catalog.beforeBegin = func(ctx context.Context) error {
		_, revokeErr := fixture.catalog.RevokeConsent(
			ctx, processingstore.ProcessingConsentRevocationRequest{
				Principal: revokedRequest.Authorization.Principal,
				Scope:     revokedRequest.Authorization.Scope,
			})
		return revokeErr
	}
	now := time.Now().UTC()
	worker := fixture.worker(t, RenditionWorkerConfig{
		Catalog: catalog, Runtime: workerRuntime{provider: provider}, Clock: func() time.Time { return now },
	})

	assert.True(t, mustRunRendition(t, worker))
	assert.Zero(t, provider.calls)
	current := mustRenditionJob(t, fixture.catalog, job.ID)
	assert.Equal(t, processingstore.RenditionJobQueued, current.State)

	assert.True(t, mustRunRendition(t, worker))
	assert.Equal(t, 1, provider.calls)
	current = mustRenditionJob(t, fixture.catalog, job.ID)
	assert.Equal(t, processingstore.RenditionJobCompleted, current.State)
	assert.Equal(t, 1, current.PublishedWaiterCount)
	mustActiveRendition(t, fixture.catalog, survivingVersion, profile.Fingerprint)
}

func TestRenditionWorkerFailsClosedWhenConsentIsRevokedBeforeEgress(t *testing.T) {
	t.Parallel()
	checkRenditionWorkerFailsClosedWhenConsentIsRevokedBeforeEgress(t, newPublicationFixture)
}

func checkRenditionWorkerFailsClosedWhenConsentIsRevokedBeforeEgress(t *testing.T, newFixture publicationFixtureFactory) {
	t.Helper()
	fixture := newFixture(t)
	provider := newWorkerProvider(t)
	request := fixture.consentedRequest(t, provider.Descriptor())
	job, _ := mustEnqueueRendition(t, fixture.catalog, request)
	_, err := fixture.catalog.RevokeConsent(t.Context(), processingstore.ProcessingConsentRevocationRequest{
		Principal: request.Authorization.Principal,
		Scope:     request.Authorization.Scope,
	})
	require.NoError(t, err)
	now := time.Now().UTC()
	worker := fixture.worker(t, RenditionWorkerConfig{Runtime: workerRuntime{provider: provider}, Clock: func() time.Time { return now }})

	assert.True(t, mustRunRendition(t, worker))
	assert.Zero(t, provider.calls)
	assertRenditionOutcome(t, fixture.catalog, job.ID, processingstore.RenditionJobFailed, processingstore.RenditionFailureConsent)

	grantWorkerConsent(t, fixture.catalog, request)
	requeued, waiter := mustEnqueueRendition(t, fixture.catalog, request)
	assert.Equal(t, processingstore.RenditionJobQueued, requeued.State)
	assert.Equal(t, "waiting", waiter.State)
	now = time.Now().UTC()
	assert.True(t, mustRunRendition(t, worker))
	assert.Equal(t, 1, provider.calls)
	current := mustRenditionJob(t, fixture.catalog, job.ID)
	assert.Equal(t, processingstore.RenditionJobCompleted, current.State)
}

func TestRenditionWorkerReclaimsStagedBuildWithoutCallingProviderAgain(t *testing.T) {
	t.Parallel()
	checkRenditionWorkerReclaimsStagedBuildWithoutCallingProviderAgain(t, newPublicationFixture)
}

func checkRenditionWorkerReclaimsStagedBuildWithoutCallingProviderAgain(t *testing.T, newFixture publicationFixtureFactory) {
	t.Helper()
	fixture := newFixture(t)
	provider := newWorkerProvider(t)
	request := fixture.consentedRequest(t, provider.Descriptor())
	job, waiter := mustEnqueueRendition(t, fixture.catalog, request)
	started := time.Now().UTC()
	claim, err := fixture.catalog.ClaimRenditionJob(
		t.Context(), job.ID, "crashed-worker", started, time.Second, nil)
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
	crashedWorker := fixture.worker(t, RenditionWorkerConfig{Runtime: runtime, Owner: "crashed-worker", Clock: func() time.Time { return started }})
	require.NoError(t, crashedWorker.stageArtifactsAndBuild(t.Context(), claim, staged))
	assert.Equal(t, 1, provider.calls)

	reclaimedAt := started.Add(2 * time.Minute)
	recoveredWorker := fixture.worker(t, RenditionWorkerConfig{Runtime: runtime, Clock: func() time.Time { return reclaimedAt }})
	assert.True(t, mustRunRendition(t, recoveredWorker))
	assert.Equal(t, 1, provider.calls, "a staged immutable build resumes after provider egress")
	current := mustRenditionJob(t, fixture.catalog, job.ID)
	assert.Equal(t, processingstore.RenditionJobCompleted, current.State)
}

// consentedRequest selects a processing profile for the provider and returns a
// consented request to render the fixture's source with it.
func (fixture *publicationFixture) consentedRequest(
	t *testing.T, descriptor document.RenditionDescriptor,
) processingstore.RenditionJobRequest {
	t.Helper()
	fixture.profile = workerProcessingProfile(t, descriptor)
	request := workerJobRequest(fixture.versionID, fixture.profile, descriptor)
	grantWorkerConsent(t, fixture.catalog, request)
	return request
}

// queueRendition enqueues a consented request and returns the job.
func (fixture *publicationFixture) queueRendition(t *testing.T, descriptor document.RenditionDescriptor) processingstore.RenditionJob {
	t.Helper()
	job, _ := mustEnqueueRendition(t, fixture.catalog, fixture.consentedRequest(t, descriptor))
	return job
}

func assertRenditionOutcome(t *testing.T, catalog *store.Store, jobID string, state processingstore.RenditionJobState, failure processingstore.RenditionFailureCode) {
	t.Helper()
	job := mustRenditionJob(t, catalog, jobID)
	assert.Equal(t, state, job.State)
	assert.Equal(t, failure, job.FailureCode)
}

// worker builds a rendition worker over the fixture. Catalog, Blobs, Gate,
// Owner, LeaseDuration and IdleDelay get test defaults when left unset.
func (fixture *publicationFixture) worker(t *testing.T, config RenditionWorkerConfig) *RenditionWorker {
	t.Helper()
	if config.Catalog == nil {
		config.Catalog = fixture.catalog
	}
	if config.Blobs == nil {
		config.Blobs = fixture.blobs
	}
	if config.Gate == nil {
		config.Gate = newTestOperationGate()
	}
	config.Owner = cmp.Or(config.Owner, "rendition-worker-test")
	config.LeaseDuration = cmp.Or(config.LeaseDuration, time.Minute)
	config.IdleDelay = cmp.Or(config.IdleDelay, time.Millisecond)
	return mustRenditionWorker(t, config)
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
	ctx context.Context, work processingstore.RenditionJobWork, now time.Time,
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
	ctx context.Context, work processingstore.RenditionJobWork, now time.Time,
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
	context.Context, processingstore.RenditionJobWork, time.Time,
) (RenditionExecution, error) {
	*runtime.prepareCalls++
	return RenditionExecution{}, runtime.err
}

type expiringWorkerRuntime struct{ provider *workerProvider }

func (runtime expiringWorkerRuntime) Prepare(
	ctx context.Context, work processingstore.RenditionJobWork, now time.Time,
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
	_ context.Context, work processingstore.RenditionJobWork, now time.Time,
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
	ctx context.Context, work processingstore.RenditionJobWork, now time.Time,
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
	_ context.Context, work processingstore.RenditionJobWork, snapshot document.RenditionExecutionSnapshotV1,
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
	text           string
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

var errSyntheticTransientCatalog = errors.New("synthetic transient catalog failure")

type transientRenditionCatalog struct {
	*store.Store

	workFailures        atomic.Int32
	claimFailures       atomic.Int32
	recordFailures      atomic.Int32
	stageFailures       atomic.Int32
	stageAttempts       atomic.Int32
	stageError          error
	claimAttempts       atomic.Int32
	recordAttempts      atomic.Int32
	renewalAttempts     atomic.Int32
	beforeBeginOnce     sync.Once
	beforeBegin         func(context.Context) error
	afterBeginOnce      sync.Once
	afterBegin          func()
	mutateWork          func(*processingstore.RenditionJobWork)
	failClaimsForever   bool
	commitFailedClaim   bool
	failRecordsForever  bool
	failRenewalsForever bool
	catalogError        error
}

func (catalog *transientRenditionCatalog) RenditionJobWorkByClaim(
	ctx context.Context, claim processingstore.RenditionJobClaim, at time.Time,
) (processingstore.RenditionJobWork, error) {
	if catalog.catalogError != nil && catalog.workFailures.Add(-1) >= 0 {
		return processingstore.RenditionJobWork{}, catalog.catalogError
	}
	work, err := catalog.Store.RenditionJobWorkByClaim(ctx, claim, at)
	if err == nil && catalog.mutateWork != nil {
		catalog.mutateWork(&work)
	}
	return work, err
}

func (catalog *transientRenditionCatalog) BeginRenditionProviderEgress(
	ctx context.Context, claim processingstore.RenditionJobClaim, waiterID string, at time.Time,
	snapshots ...document.RenditionExecutionSnapshotV1,
) (processingstore.ProviderOperationAuthorization, *processingstore.ProviderEgressFence, error) {
	var hookErr error
	catalog.beforeBeginOnce.Do(func() {
		if catalog.beforeBegin != nil {
			hookErr = catalog.beforeBegin(ctx)
		}
	})
	if hookErr != nil {
		return processingstore.ProviderOperationAuthorization{}, nil, hookErr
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
	ctx context.Context, owner string, at time.Time, lease time.Duration, servers processingstore.RenditionServers, skipDescriptor string,
) (processingstore.RenditionJobClaim, bool, error) {
	catalog.claimAttempts.Add(1)
	if catalog.failClaimsForever || catalog.claimFailures.Add(-1) >= 0 {
		if catalog.commitFailedClaim {
			_, _, err := catalog.Store.ClaimNextRenditionJob(ctx, owner, at, lease, servers, skipDescriptor)
			if err != nil {
				return processingstore.RenditionJobClaim{}, false, err
			}
		}
		if catalog.catalogError != nil {
			return processingstore.RenditionJobClaim{}, false, catalog.catalogError
		}
		return processingstore.RenditionJobClaim{}, false, errSyntheticTransientCatalog
	}
	return catalog.Store.ClaimNextRenditionJob(ctx, owner, at, lease, servers, skipDescriptor)
}

func (catalog *transientRenditionCatalog) RecordRenditionBlob(
	ctx context.Context, hash string, size int64, physical corestore.BlobPhysical,
) error {
	catalog.recordAttempts.Add(1)
	if catalog.failRecordsForever || catalog.recordFailures.Add(-1) >= 0 {
		if catalog.catalogError != nil {
			return catalog.catalogError
		}
		return errSyntheticTransientCatalog
	}
	return catalog.Store.RecordRenditionBlob(ctx, hash, size, physical)
}

func (catalog *transientRenditionCatalog) StageRenditionJobBuild(
	ctx context.Context, claim processingstore.RenditionJobClaim, build processingstore.RenditionBuildRecord, at time.Time,
) error {
	catalog.stageAttempts.Add(1)
	if catalog.stageFailures.Add(-1) >= 0 {
		return catalog.stageError
	}
	return catalog.Store.StageRenditionJobBuild(ctx, claim, build, at)
}

func (catalog *transientRenditionCatalog) RenewRenditionJobClaim(
	ctx context.Context, claim processingstore.RenditionJobClaim, at time.Time, lease time.Duration,
) (processingstore.RenditionJobClaim, error) {
	catalog.renewalAttempts.Add(1)
	if catalog.failRenewalsForever {
		return processingstore.RenditionJobClaim{}, errSyntheticTransientCatalog
	}
	return catalog.Store.RenewRenditionJobClaim(ctx, claim, at, lease)
}

func (catalog *transientRenditionCatalog) RenditionJobErrorRetryable(err error) bool {
	return errors.Is(err, errSyntheticTransientCatalog) ||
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
	descriptor := mustRenditionDescriptor(tb, document.RenditionDescriptor{
		ID: "synthetic.worker-v1", ContractVersion: document.RenditionProviderContractVersion,
		PolicyFingerprint: processingHash("worker-policy"),
		TrustBoundary:     document.RenditionTrustLocalProcess,
		SupportedFormats: []document.RenditionFormatCapability{{
			MediaFamily: "pdf", MediaType: "application/pdf", InputKind: document.RenditionInputOriginalFile,
		}},
		ReturnsStructured: true,
		ArtifactRoles:     []document.EvidenceArtifactRole{document.EvidenceArtifactStructured},
	})
	return &workerProvider{descriptor: descriptor}
}

func (provider *workerProvider) Descriptor() document.RenditionDescriptor {
	return provider.descriptor
}

func (provider *workerProvider) Render(
	ctx context.Context, _ document.AuthorizedUpload, authorization document.RenditionAuthorization,
) (document.RenditionResult, error) {
	provider.calls++
	provider.authorizations = append(provider.authorizations, authorization)
	if provider.renderStarted != nil {
		close(provider.renderStarted)
	}
	if provider.renderRelease != nil {
		select {
		case <-provider.renderRelease:
		case <-ctx.Done():
			return document.RenditionResult{}, ctx.Err()
		}
	}
	if provider.renderErr != nil {
		return document.RenditionResult{}, provider.renderErr
	}
	authorizationFingerprint, err := authorization.Fingerprint()
	if err != nil {
		return document.RenditionResult{}, err
	}
	text := cmp.Or(provider.text, "Synthetic worker output")
	if provider.textForSource {
		text += " " + authorization.SourceSHA256
	}
	now := time.Now().UTC()
	return document.RenditionResult{
		Evidence: document.SourceEvidenceV1{
			ContractVersion: document.SourceEvidenceContractV1,
			Completeness:    document.EvidenceDegradedProvenance,
			Family:          authorization.MediaFamily, UnitKind: document.EvidenceUnitGeneric,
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
	tb testing.TB, descriptor document.RenditionDescriptor, mutations ...func(*document.ProcessingProfileV1),
) processingstore.ProcessingProfileRecord {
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
	for _, mutate := range mutations {
		mutate(&profile)
	}
	canonical, fingerprints := mustCanonicalProfile(tb, profile)
	return processingstore.ProcessingProfileRecord{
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
	versionID string, profile processingstore.ProcessingProfileRecord, descriptor document.RenditionDescriptor,
) processingstore.RenditionJobRequest {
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
	return processingstore.RenditionJobRequest{
		ContentVersionID: versionID, Profile: profile,
		ExecutionIdentity: executionIdentity,
		CapturedArtifactPolicy: jsontext.Value(
			`{"roles":[{"max_count":1,"min_count":1,"role":"normalized_evidence"},{"max_count":1,"min_count":1,"role":"sanitized_markdown"}],"version":1}`),
		Authorization: processingstore.ProviderOperationAuthorizationRequest{
			Principal: "operator:synthetic", Scope: "document-processing",
			ProfileFingerprint:      profile.Fingerprint,
			DisclosureFingerprint:   profile.RenditionDisclosureFingerprint,
			InputClasses:            []string{"original_file"},
			RetainedArtifactClasses: []string{"normalized_evidence", "sanitized_markdown"},
		},
	}
}

func grantWorkerConsent(t *testing.T, catalog *store.Store, request processingstore.RenditionJobRequest) {
	t.Helper()
	mustConsent(t, catalog, processingstore.ProcessingConsentGrantRequest{
		Principal: request.Authorization.Principal, Scope: request.Authorization.Scope,
		ProfileFingerprint:      request.Authorization.ProfileFingerprint,
		DisclosureFingerprint:   request.Authorization.DisclosureFingerprint,
		InputClasses:            request.Authorization.InputClasses,
		RetainedArtifactClasses: request.Authorization.RetainedArtifactClasses,
	})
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
	work := processingstore.RenditionJobWork{Profile: workerProcessingProfile(t, provider.Descriptor())}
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

			provider.descriptor = mustRenditionDescriptor(t, descriptor)
			profile := workerProcessingProfile(t, provider.Descriptor())
			fixture.profile = profile
			request := workerJobRequest(fixture.versionID, profile, provider.Descriptor())
			grantWorkerConsent(t, fixture.catalog, request)
			job, _ := mustEnqueueRendition(t, fixture.catalog, request)
			version := mustVersion(t, fixture.catalog, fixture.versionID)
			catalog := &transientRenditionCatalog{Store: fixture.catalog}
			catalog.beforeBegin = func(ctx context.Context) error {
				switch mutation {
				case "replace":
					replacement, err := fixture.blobs.WriteDetailedContext(ctx, bytes.NewReader([]byte("synthetic replacement")))
					if err != nil {
						return err
					}
					_, _, err = fixture.catalog.ReplaceContent(ctx, version.NodeID, corestore.UnconditionalRev, replacement.Hash, replacement.Size, "application/pdf", processingBlobPhysical(t, replacement))
					return err
				case "trash":
					_, _, err := fixture.catalog.Trash(ctx, version.NodeID, corestore.UnconditionalRev)
					return err
				case "revoke":
					_, err := fixture.catalog.RevokeConsent(ctx, processingstore.ProcessingConsentRevocationRequest{Principal: request.Authorization.Principal, Scope: request.Authorization.Scope})
					return err
				}
				return nil
			}
			worker := mustRenditionWorker(t, RenditionWorkerConfig{Catalog: catalog, Blobs: fixture.blobs, Runtime: workerRuntime{provider: provider}, Gate: newTestOperationGate(), Owner: "consent-probe", LeaseDuration: time.Minute, IdleDelay: time.Millisecond})
			processed, runErr := worker.RunOne(t.Context())
			current := mustNode(t, fixture.catalog, version.NodeID)
			state := mustRenditionJob(t, fixture.catalog, job.ID)
			require.NoError(t, runErr)
			require.True(t, processed)
			if mutation == "unchanged" {
				require.Equal(t, 1, provider.calls)
				require.Equal(t, processingstore.RenditionJobCompleted, state.State)
			} else {
				require.Zero(t, provider.calls)
				require.Equal(t, processingstore.RenditionJobFailed, state.State)
				if mutation != "revoke" {
					require.Equal(t, processingstore.RenditionFailureStaleAuthority, state.FailureCode)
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
			base.descriptor = mustRenditionDescriptor(t, descriptor)
			provider := &resumableWorkerProvider{workerProvider: base}
			profile := workerProcessingProfile(t, provider.Descriptor())
			fixture.profile = profile
			request := workerJobRequest(fixture.versionID, profile, provider.Descriptor())
			grantWorkerConsent(t, fixture.catalog, request)
			job, waiter := mustEnqueueRendition(t, fixture.catalog, request)
			version := mustVersion(t, fixture.catalog, fixture.versionID)
			var survivor processingstore.RenditionJobWaiter
			if scenario.shared {
				second := mustFile(t, fixture.catalog, fixture.catalog.RootID(), "shared-source.pdf", version.BlobHash, version.Size, version.MimeType)
				secondRequest := request
				secondRequest.ContentVersionID = second.CurrentVersionID
				_, secondWaiter := mustEnqueueRendition(t, fixture.catalog, secondRequest)
				survivor = secondWaiter
				if secondWaiter.ID < waiter.ID {
					survivor, waiter = waiter, secondWaiter
					version = mustVersion(t, fixture.catalog, second.CurrentVersionID)
				}
			}
			now := time.Now().UTC()
			worker := mustRenditionWorker(t, RenditionWorkerConfig{Catalog: fixture.catalog, Blobs: &failOnceRenditionBlobWriter{delegate: fixture.blobs}, Runtime: resumableWorkerRuntime{provider: provider}, Gate: newTestOperationGate(), Owner: "consent-resume-probe", LeaseDuration: time.Minute, IdleDelay: time.Millisecond, Clock: func() time.Time { return now }})
			mustRunRendition(t, worker)
			current := mustRenditionJob(t, fixture.catalog, job.ID)
			require.Equal(t, processingstore.RenditionJobRetryWait, current.State)
			if scenario.mutation == "trash" {
				mustTrash(t, fixture.catalog, version.NodeID, corestore.UnconditionalRev)
			} else {
				replacement := mustWriteBlob(t, fixture.blobs, bytes.NewReader([]byte("synthetic resume replacement")))
				mustReplace(t, fixture.catalog, version.NodeID, corestore.UnconditionalRev, replacement.Hash, replacement.Size, "application/pdf", processingBlobPhysical(t, replacement))
			}
			now = now.Add(20 * time.Minute)
			_, runErr := worker.RunOne(t.Context())
			current = mustRenditionJob(t, fixture.catalog, job.ID)
			require.NoError(t, runErr)
			require.Equal(t, 1, provider.sourceUploads)
			if scenario.shared {
				require.Equal(t, []string{"remote-job-1"}, provider.resumes)
				require.Equal(t, processingstore.RenditionJobCompleted, current.State)
				published, err := fixture.catalog.RenditionJobWaiterByID(t.Context(), survivor.ID)
				require.NoError(t, err)
				require.Equal(t, "published", published.State)
			} else {
				require.Empty(t, provider.resumes)
				require.Equal(t, processingstore.RenditionJobFailed, current.State)
				require.Equal(t, processingstore.RenditionFailureStaleAuthority, current.FailureCode)
			}
			rejected, err := fixture.catalog.RenditionJobWaiterByID(t.Context(), waiter.ID)
			require.NoError(t, err)
			require.Equal(t, "rejected", rejected.State)
		})
	}
}

func TestPDFReaderPublishesOmissionOnlyBuild(t *testing.T) {
	t.Parallel()
	f := newPhotoDescriptionFixture(t)
	data, err := os.ReadFile("../../document/testdata/scanassessment/born-digital.pdf")
	require.NoError(t, err)
	written := mustWriteBlob(t, f.blobs, bytes.NewReader(data))
	f.node = mustFile(t, f.catalog, f.catalog.RootID(), "digital.pdf", written.Hash, written.Size, "application/pdf", processingBlobPhysical(t, written))
	service := f.newVisionServiceWith(t, map[string]string{"pdf": "synthetic"}, document.PDFPagesProviderID)
	f.grant(t, service, "pdf")
	selector := f.selector("pdf")
	plan := mustPlan(t, service, selector)
	mustStart(t, service, StartRequest{Selector: selector, PlanFingerprint: plan.Fingerprint})
	f.runWorker(t, service)
	view := mustActiveRendition(t, f.catalog, f.node.CurrentVersionID, service.profiles["pdf"].record.Fingerprint)
	require.Equal(t, document.EvidencePartial, view.Build.Completeness)
	require.Empty(t, view.Build.Units)
	_, describes := f.counts()
	require.Zero(t, describes)
}

// QueuedRenditionWorker queues the provider's rendition of the fixture source for processing_test.
func QueuedRenditionWorker(t *testing.T, provider document.RenditionProvider) (*RenditionWorker, *store.Store, string) {
	t.Helper()
	fixture := newPublicationFixture(t)
	job := fixture.queueRendition(t, provider.Descriptor())
	return fixture.worker(t, RenditionWorkerConfig{Runtime: fixedProviderRuntime{provider}}), fixture.catalog, job.ID
}

type fixedProviderRuntime struct{ provider document.RenditionProvider }

func (runtime fixedProviderRuntime) Prepare(
	ctx context.Context, work processingstore.RenditionJobWork, now time.Time,
) (RenditionExecution, error) {
	provider := &workerProvider{descriptor: runtime.provider.Descriptor()}
	execution, err := (workerRuntime{provider: provider}).Prepare(ctx, work, now)
	execution.Provider = runtime.provider
	return execution, err
}

func (runtime fixedProviderRuntime) ResumeProvider(
	context.Context, processingstore.RenditionJobWork, document.RenditionExecutionSnapshotV1,
) (document.RenditionProvider, error) {
	return runtime.provider, nil
}
