package processing

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"image/color"
	"log/slog"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/media/mediatest"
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
		e.Classify = r.Classify
	}
	return e, err
}

func (authorizationTestRuntime) Classify(error) (EmbeddingProviderFailure, time.Duration) {
	return EmbeddingProviderAuthorization, 0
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
	key := worker.holds.credentialForBinding(p.Embeddings[0])
	key.Descriptor = ""
	worker.holds.hold(key, worker.clock().Add(time.Hour))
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
		otherEndpoint  bool
		otherModelRuns bool
	}{{"forbidden", 403, false, false}, {"unauthorized", 401, false, false}, {"forbidden other endpoint", 403, true, true}, {"unauthorized other endpoint", 401, true, true}} {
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
			worker.holds.registerEndpoint(bad.Binding.Descriptor.Fingerprint, "https://one.example.test")
			endpoint := "https://one.example.test"
			if tc.otherEndpoint {
				endpoint = "https://two.example.test"
			}
			worker.holds.registerEndpoint(good.Binding.Descriptor.Fingerprint, endpoint)
			_, err = worker.ScanOnce(t.Context())
			require.NoError(t, err)
			_, found := f.catalog.heads[headKey(good)]
			require.Equal(t, tc.otherModelRuns, found)
		})
	}
}

func TestEmbeddingHoldSurvivesTransientProbe(t *testing.T) {
	t.Parallel()
	fixture := newEmbeddingWorkerFixture(t)
	work := fixture.work("probe", document.EmbeddingInputRenditionChunk, "probe")
	fixture.runtime.failures[work.Binding.Name] = []error{embeddingTransientError{}}
	worker := fixture.worker(t)
	worker.retryLimit = 1
	key := worker.holds.credentialForBinding(work.Binding)
	key.Descriptor = ""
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
	key := worker.holds.credentialForBinding(work.Binding)
	key.Descriptor = ""
	worker.catalog = holdDuringAuthorizationCatalog{embeddingWorkerCatalog: worker.catalog, hold: func() {
		worker.holds.hold(key, fixture.now.Add(time.Hour))
	}}
	generation := work.InputGeneration
	_, _, code, err := worker.executeBatches(t.Context(), EmbeddingWorkClaim{}, work, &generation, &EmbeddingAttemptReceipt{}, fixture.now)
	require.Error(t, err)
	require.Equal(t, store.EmbeddingFailureAuthorization, code)
	require.Zero(t, fixture.runtime.callCount(work.Binding.Name))
}

func TestEmbeddingHoldHidesAfterConsentRevoked(t *testing.T) {
	t.Parallel()
	checkEmbeddingHoldHidesAfterConsentRevoked(t, newPublicationFixture)
}

func TestEmbeddingHoldSurvivesAnEmptyQueue(t *testing.T) {
	t.Parallel()
	checkEmbeddingHoldSurvivesAnEmptyQueue(t, newPublicationFixture)
}

func checkEmbeddingHoldSurvivesAnEmptyQueue(t *testing.T, makeFixture publicationFixtureFactory) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		fixture, fake, _, request, config := embeddingWorkerWithDescriptorFixture(t, makeFixture, document.EmbeddingInputOriginalFile, nil)
		fake.runtime.failures[request.BindingID] = []error{errors.New("synthetic refusal")}
		runtime, err := NewProviderEmbeddingRuntime(&embeddingWorkerProvider{runtime: fake.runtime, binding: request.BindingID, descriptor: request.Descriptor}, fixture.blobs, t.TempDir(), func(error) (EmbeddingProviderFailure, time.Duration) { return EmbeddingProviderAuthorization, 0 })
		require.NoError(t, err)
		registry := NewEmbeddingRuntimeRegistry()
		require.NoError(t, registry.Register(request.Descriptor.Fingerprint, runtime))
		service := &Service{embeddings: registry}
		config.Runtime = registry
		now := time.Now().UTC().Add(time.Second)
		config.Clock = func() time.Time { return now }
		wake := make(chan struct{})
		config.Wait = func(ctx context.Context, _ time.Duration) error {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-wake:
				return nil
			}
		}
		worker, err := NewEmbeddingWorker(config)
		require.NoError(t, err)
		supervisor := jobs.New(t.Context(), slog.New(slog.DiscardHandler))
		require.NoError(t, supervisor.StartWorker("process:embeddings", worker.Run))
		synctest.Wait()
		require.Equal(t, 1, fake.runtime.callCount(request.BindingID))
		require.Contains(t, supervisor.Snapshot()[0].ErrorSummary, "embedding provider")
		require.True(t, service.PendingEmbeddingRetries(), "a rejected key keeps the daemon alive for its retry")
		version, err := fixture.catalog.ContentVersionByID(t.Context(), request.ContentVersionID)
		require.NoError(t, err)
		_, _, err = fixture.catalog.Trash(t.Context(), version.NodeID, store.UnconditionalRev)
		require.NoError(t, err)
		now = now.Add(time.Minute)
		wake <- struct{}{}
		synctest.Wait()
		require.Empty(t, supervisor.Snapshot()[0].ErrorSummary)
		require.False(t, service.PendingEmbeddingRetries(), "retiring the only eligible document permits idle shutdown")
		receipt, err := fixture.blobs.WriteDetailedContext(t.Context(), bytes.NewReader(mediatest.PNG(3, 3, color.Black)))
		require.NoError(t, err)
		node, err := fixture.catalog.CreateFile(t.Context(), fixture.catalog.RootID(), "new.png", receipt.Hash, receipt.Size, "image/png", processingBlobPhysical(t, receipt))
		require.NoError(t, err)
		request.ContentVersionID = node.CurrentVersionID
		request.InputGeneration.ID = workerHash("new-generation")
		request.InputGeneration.SourceVersionID = node.CurrentVersionID
		request.InputGeneration.GenerationChecksum = receipt.Hash
		request.InputGeneration.Inputs = []store.EmbeddingInputReference{{ID: node.CurrentVersionID, RenderedChecksum: receipt.Hash}}
		job, err := fixture.catalog.EnqueueEmbeddingJob(t.Context(), request)
		require.NoError(t, err)
		wake <- struct{}{}
		synctest.Wait()
		require.Equal(t, 1, fake.runtime.callCount(request.BindingID), "a new document must respect the existing hold")
		require.Contains(t, supervisor.Snapshot()[0].ErrorSummary, "embedding provider")
		require.True(t, service.PendingEmbeddingRetries())
		now = now.Add(time.Hour)
		wake <- struct{}{}
		synctest.Wait()
		require.Equal(t, 2, fake.runtime.callCount(request.BindingID))
		status, err := fixture.catalog.EmbeddingJobByID(t.Context(), job.ID)
		require.NoError(t, err)
		require.Equal(t, "completed", status.State)
		require.False(t, service.PendingEmbeddingRetries(), "a successful retry permits idle shutdown")
		require.NoError(t, supervisor.Shutdown(t.Context()))
	})
}

func checkEmbeddingHoldHidesAfterConsentRevoked(t *testing.T, makeFixture publicationFixtureFactory) {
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
	key := worker.holds.credentialForBinding(profile.Embeddings[0])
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
	require.True(t, worker.holds.deadline(key).After(now), "the key remains held after consent is revoked")
}
