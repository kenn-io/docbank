package processing

import (
	"context"
	"encoding/json/v2"
	"errors"
	"log/slog"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/openaicompat"
	"go.kenn.io/docbank/internal/jobs"
	"go.kenn.io/docbank/internal/store"
)

type authorizationTestRuntime struct {
	EmbeddingRuntime

	reached chan struct{}
	release chan struct{}
	status  int
}

func (r authorizationTestRuntime) Prepare(ctx context.Context, work EmbeddingWork) (EmbeddingExecution, error) {
	e, err := r.EmbeddingRuntime.Prepare(ctx, work)
	if err == nil {
		e.Provider = authorizationTestProvider{EmbeddingProvider: e.Provider, name: work.Binding.Name, reached: r.reached, release: r.release, status: r.status}
		e.Classify = func(error) (EmbeddingProviderFailure, time.Duration) { return EmbeddingProviderAuthorization, 0 }
	}
	return e, err
}

type authorizationTestProvider struct {
	document.EmbeddingProvider

	name    string
	reached chan struct{}
	release chan struct{}
	status  int
}

func (p authorizationTestProvider) Embed(ctx context.Context, inputs []document.EmbeddingInput, a document.EmbeddingAuthorization) (document.EmbeddingResult, error) {
	if p.name == "rejected" {
		status := p.status
		if status == 0 {
			status = 403
		}
		return document.EmbeddingResult{}, &openaicompat.ProviderError{Kind: openaicompat.ErrUnauthorized, StatusCode: status}
	}
	if p.name == "slow" {
		close(p.reached)
		select {
		case <-p.release:
		case <-ctx.Done():
			return document.EmbeddingResult{}, ctx.Err()
		}
	}
	return p.EmbeddingProvider.Embed(ctx, inputs, a)
}
func TestEmbeddingHoldReportedDuringOtherWork(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f := newEmbeddingWorkerFixture(t)
		bad := f.work("bad", document.EmbeddingInputRenditionChunk, "rejected")
		slow := mutateEmbeddingWorkerBinding(t, f.work("slow", document.EmbeddingInputRenditionChunk, "slow"), func(b *document.EmbeddingBindingV1) { b.CredentialBinding = "credential:other" })
		later := mutateEmbeddingWorkerBinding(t, f.work("later", document.EmbeddingInputRenditionChunk, "later"), func(b *document.EmbeddingBindingV1) { b.CredentialBinding = "credential:other" })
		f.catalog.enqueue(bad, slow, later)
		reached, release := make(chan struct{}), make(chan struct{})
		f.runtimeRegistry = authorizationTestRuntime{EmbeddingRuntime: f.runtime, reached: reached, release: release}
		worker := f.worker(t)
		supervisor := jobs.New(t.Context(), slog.New(slog.DiscardHandler))
		require.NoError(t, supervisor.StartWorker("process:embeddings", worker.Run))
		<-reached
		synctest.Wait()
		snapshot := supervisor.Snapshot()[0]
		close(release)
		require.Contains(t, snapshot.Error, "credential:synthetic")
		require.NoError(t, supervisor.Shutdown(t.Context()))
	})
}

type countingAuthorizationRuntime struct {
	EmbeddingRuntime

	prepares int
}

func (r *countingAuthorizationRuntime) Prepare(ctx context.Context, work EmbeddingWork) (EmbeddingExecution, error) {
	r.prepares++
	return r.EmbeddingRuntime.Prepare(ctx, work)
}
func TestEmbeddingHoldSkipsPreparation(t *testing.T) {
	t.Parallel()
	fixture, fake, _, request, config := embeddingWorkerWithDescriptorFixture(t, newPublicationFixture, document.EmbeddingInputOriginalFile, nil)
	enqueueEmbeddingSiblings(t, fixture, request)
	runtime, err := NewProviderEmbeddingRuntime(&embeddingWorkerProvider{runtime: fake.runtime, binding: request.BindingID, descriptor: fake.descriptor}, fixture.blobs, t.TempDir(), func(error) (EmbeddingProviderFailure, time.Duration) { return EmbeddingProviderAuthorization, 0 })
	require.NoError(t, err)
	counter := &countingAuthorizationRuntime{EmbeddingRuntime: runtime}
	config.Runtime = counter
	worker, err := NewEmbeddingWorker(config)
	require.NoError(t, err)
	var p document.ProcessingProfileV1
	require.NoError(t, json.Unmarshal(request.Profile.CanonicalProfile, &p))
	worker.holds.hold(credentialForBinding(p.Embeddings[0]), worker.clock().Add(time.Hour))
	processed, err := worker.ScanOnce(t.Context())
	require.NoError(t, err)
	require.Equal(t, 3, processed)
	require.Zero(t, counter.prepares, "held documents should not load and prepare input")
}

func TestEmbeddingHoldScopesProviderRefusal(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name           string
		status         int
		otherModelRuns bool
	}{{"forbidden", 403, true}, {"unauthorized", 401, false}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newEmbeddingWorkerFixture(t)
			bad := f.work("bad", document.EmbeddingInputRenditionChunk, "rejected")
			good := f.work("good", document.EmbeddingInputRenditionChunk, "allowed")
			otherDescriptor := good.Descriptor
			otherDescriptor.Model = "allowed-model"
			otherDescriptor, err := document.NewEmbeddingDescriptor(otherDescriptor)
			require.NoError(t, err)
			adjust := func(work EmbeddingWork) EmbeddingWork {
				work = mutateEmbeddingWorkerBinding(t, work, func(b *document.EmbeddingBindingV1) {
					b.Model = otherDescriptor.Model
					b.Descriptor.Fingerprint = otherDescriptor.Fingerprint
				})
				work.Descriptor = otherDescriptor
				return work
			}
			good = adjust(good)
			f.catalog.enqueue(bad, good)
			f.runtimeRegistry = authorizationTestRuntime{EmbeddingRuntime: f.runtime, reached: make(chan struct{}), release: make(chan struct{}), status: tc.status}
			worker := f.worker(t)
			_, err = worker.ScanOnce(t.Context())
			require.NoError(t, err)
			_, found := f.catalog.heads[headKey(good)]
			require.Equal(t, tc.otherModelRuns, found)
		})
	}
}

func TestEmbeddingHoldPreservesStorageWarning(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f := newEmbeddingWorkerFixture(t)
		f.catalog.reconcileError = func() error { return errors.New("synthetic storage failure") }
		background := f.worker(t)
		background.wait = func(ctx context.Context, _ time.Duration) error { <-ctx.Done(); return ctx.Err() }
		supervisor := jobs.New(t.Context(), slog.New(slog.DiscardHandler))
		require.NoError(t, supervisor.StartWorker("process:embeddings", background.Run))
		synctest.Wait()
		require.Contains(t, supervisor.Snapshot()[0].ErrorSummary, "storage")

		direct := newEmbeddingWorkerFixture(t)
		bad := direct.work("bad", document.EmbeddingInputRenditionChunk, "rejected")
		direct.catalog.enqueue(bad)
		direct.runtimeRegistry = authorizationTestRuntime{EmbeddingRuntime: direct.runtime, reached: make(chan struct{}), release: make(chan struct{})}
		worker := direct.worker(t)
		worker.holds = background.holds
		_, err := worker.ScanOnce(t.Context())
		require.NoError(t, err)
		snapshot := supervisor.Snapshot()[0]
		require.Contains(t, snapshot.ErrorSummary, "storage")
		require.Contains(t, snapshot.ErrorSummary, "embedding provider")
		require.NoError(t, supervisor.Shutdown(t.Context()))
	})
}

func TestEmbeddingHoldSurvivesTransientProbe(t *testing.T) {
	t.Parallel()
	fixture := newEmbeddingWorkerFixture(t)
	work := fixture.work("probe", document.EmbeddingInputRenditionChunk, "probe")
	fixture.runtime.failures[work.Binding.Name] = []error{embeddingTransientError{}}
	worker := fixture.worker(t)
	worker.retryLimit = 1
	key := credentialForBinding(work.Binding)
	deadline := fixture.now.Add(-time.Minute)
	worker.holds.hold(key, deadline)
	generation := work.InputGeneration
	_, _, code, err := worker.executeBatches(t.Context(), EmbeddingWorkClaim{}, work, &generation, &EmbeddingAttemptReceipt{}, fixture.now)
	require.Error(t, err)
	require.Equal(t, store.EmbeddingFailureProviderUnavailable, code)
	require.Equal(t, deadline, worker.holds.deadline(key))
}

type holdDuringAuthorizationCatalog struct {
	embeddingWorkerCatalog

	hold func()
}

func (c holdDuringAuthorizationCatalog) BeginEmbeddingProviderEgress(ctx context.Context, claim EmbeddingWorkClaim, work EmbeddingWork, prior *store.ProviderOperationAuthorization, now time.Time) (store.ProviderOperationAuthorization, *store.ProviderEgressFence, error) {
	authorization, fence, err := c.embeddingWorkerCatalog.BeginEmbeddingProviderEgress(ctx, claim, work, prior, now)
	c.hold()
	return authorization, fence, err
}

func TestEmbeddingHoldInstalledDuringAuthorizationStopsCall(t *testing.T) {
	t.Parallel()
	fixture := newEmbeddingWorkerFixture(t)
	work := fixture.work("authorization-race", document.EmbeddingInputRenditionChunk, "authorization-race")
	worker := fixture.worker(t)
	worker.catalog = holdDuringAuthorizationCatalog{embeddingWorkerCatalog: worker.catalog, hold: func() {
		worker.holds.hold(credentialForBinding(work.Binding), fixture.now.Add(time.Hour))
	}}
	generation := work.InputGeneration
	_, _, code, err := worker.executeBatches(t.Context(), EmbeddingWorkClaim{}, work, &generation, &EmbeddingAttemptReceipt{}, fixture.now)
	require.Error(t, err)
	require.Equal(t, store.EmbeddingFailureAuthorization, code)
	require.Zero(t, fixture.runtime.callCount(work.Binding.Name))
}

func TestEmbeddingHoldClearsAfterConsentRevoked(t *testing.T) {
	t.Parallel()
	checkEmbeddingHoldClearsAfterConsentRevoked(t, newPublicationFixture)
}

func checkEmbeddingHoldClearsAfterConsentRevoked(t *testing.T, makeFixture publicationFixtureFactory) {
	t.Helper()
	fixture, fake, worker, request := embeddingWorkerWithFixture(t, makeFixture, document.EmbeddingInputOriginalFile)
	fake.runtime.failures[request.BindingID] = []error{errors.New("synthetic refusal")}
	runtime, err := NewProviderEmbeddingRuntime(&embeddingWorkerProvider{runtime: fake.runtime, binding: request.BindingID, descriptor: request.Descriptor}, fixture.blobs, t.TempDir(), func(error) (EmbeddingProviderFailure, time.Duration) { return EmbeddingProviderAuthorization, 0 })
	require.NoError(t, err)
	registry := NewEmbeddingRuntimeRegistry()
	require.NoError(t, registry.Register(request.Descriptor.Fingerprint, runtime))
	worker.runtime, worker.holds = registry, registry.holds
	now := time.Now().UTC().Add(time.Second)
	worker.clock = func() time.Time { return now }
	_, err = worker.ScanOnce(t.Context())
	require.NoError(t, err)
	var profile document.ProcessingProfileV1
	require.NoError(t, json.Unmarshal(request.Profile.CanonicalProfile, &profile))
	key := credentialForBinding(profile.Embeddings[0])
	key.Descriptor = ""
	require.False(t, worker.holds.deadline(key).IsZero())
	now = now.Add(time.Minute)
	_, err = worker.ScanOnce(t.Context())
	require.NoError(t, err)
	require.False(t, worker.holds.deadline(key).IsZero(), "consented work still depends on the hold")
	require.Equal(t, 1, fake.runtime.callCount(request.BindingID))
	_, err = fixture.catalog.RevokeConsent(t.Context(), store.ProcessingConsentRevocationRequest{Principal: request.Authorization.Principal, Scope: request.Authorization.Scope})
	require.NoError(t, err)
	now = now.Add(time.Minute)
	_, err = worker.ScanOnce(t.Context())
	require.NoError(t, err)
	require.True(t, worker.holds.deadline(key).IsZero(), "no eligible work remains after consent is revoked")
}
