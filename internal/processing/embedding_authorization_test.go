package processing

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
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
}

func (r authorizationTestRuntime) Prepare(ctx context.Context, work EmbeddingWork) (EmbeddingExecution, error) {
	e, err := r.EmbeddingRuntime.Prepare(ctx, work)
	if err == nil {
		e.Provider = authorizationTestProvider{EmbeddingProvider: e.Provider, name: work.Binding.Name, reached: r.reached, release: r.release}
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
}

func (p authorizationTestProvider) Embed(ctx context.Context, inputs []document.EmbeddingInput, a document.EmbeddingAuthorization) (document.EmbeddingResult, error) {
	if p.name == "rejected" {
		return document.EmbeddingResult{}, fmt.Errorf("secret provider response: %w", &openaicompat.ProviderError{Kind: openaicompat.ErrUnauthorized, StatusCode: 403})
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
		f.catalog.enqueue(bad, slow)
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
		require.Contains(t, snapshot.Error, f.descriptor.ID)
		require.NotContains(t, snapshot.Error, "secret provider response")
		require.Equal(t, embeddingAuthorizationSummary, snapshot.ErrorSummary)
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
	runtime, err := NewProviderEmbeddingRuntime(&embeddingWorkerProvider{runtime: fake.runtime, binding: request.BindingID, descriptor: fake.descriptor}, fixture.blobs, t.TempDir(), func(error) (EmbeddingProviderFailure, time.Duration) { return EmbeddingProviderAuthorization, 0 })
	require.NoError(t, err)
	counter := &countingAuthorizationRuntime{EmbeddingRuntime: runtime}
	config.Runtime = counter
	worker, err := NewEmbeddingWorker(config)
	require.NoError(t, err)
	var p document.ProcessingProfileV1
	require.NoError(t, json.Unmarshal(request.Profile.CanonicalProfile, &p))
	key := worker.holds.credentialForBinding(p.Embeddings[0])
	worker.holds.hold(key, worker.clock().Add(time.Hour))
	processed, err := worker.ScanOnce(t.Context())
	require.NoError(t, err)
	require.Zero(t, processed, "held jobs must remain unclaimed")
	require.Zero(t, counter.prepares, "held documents should not load and prepare input")
}

func TestEmbeddingHoldScopesProviderRefusal(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name          string
		otherEndpoint bool
	}{{"same endpoint", false}, {"different endpoint", true}} {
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
			f.runtimeRegistry = authorizationTestRuntime{EmbeddingRuntime: f.runtime, reached: make(chan struct{}), release: make(chan struct{})}
			worker := f.worker(t)
			worker.holds.registerEndpoint(bad.Binding.Descriptor.Fingerprint, "https://one.example.test")
			endpoint := "https://one.example.test"
			if tc.otherEndpoint {
				endpoint = "https://two.example.test"
			}
			worker.holds.registerEndpoint(good.Binding.Descriptor.Fingerprint, endpoint)
			worker.descriptorFingerprints = append(worker.descriptorFingerprints, otherDescriptor.Fingerprint)
			_, err = worker.ScanOnce(t.Context())
			require.NoError(t, err)
			_, found := f.catalog.heads[headKey(good)]
			require.Equal(t, tc.otherEndpoint, found)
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
	deadline := fixture.now.Add(-time.Minute)
	worker.holds.hold(key, deadline)
	generation := work.InputGeneration
	_, _, code, err := worker.executeBatches(t.Context(), EmbeddingWorkClaim{}, work, &generation, &EmbeddingAttemptReceipt{}, fixture.now)
	require.Error(t, err)
	require.Equal(t, store.EmbeddingFailureProviderUnavailable, code)
	require.Equal(t, deadline, worker.holds.deadline(key))
}

func TestEmbeddingHoldExpiresForClaimsButKeepsWarning(t *testing.T) {
	t.Parallel()
	holds := newEmbeddingAuthorizationHolds()
	key := embeddingCredential{Provider: "provider", Binding: "credential:key", Endpoint: "endpoint"}
	holds.registerEndpoint("descriptor", key.Endpoint)
	deadline := time.Now().Add(time.Hour)
	holds.hold(key, deadline)
	require.Len(t, holds.exclusions([]string{"descriptor"}, deadline.Add(-time.Second)), 1)
	holds.report(t.Context(), deadline)
	require.Empty(t, holds.exclusions([]string{"descriptor"}, deadline))
	require.Equal(t, deadline, holds.deadline(key))
	holds.resolve(key, deadline, deadline)
	require.True(t, holds.deadline(key).IsZero())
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
	worker.catalog = holdDuringAuthorizationCatalog{embeddingWorkerCatalog: worker.catalog, hold: func() {
		worker.holds.hold(key, fixture.now.Add(time.Hour))
	}}
	generation := work.InputGeneration
	_, _, code, err := worker.executeBatches(t.Context(), EmbeddingWorkClaim{}, work, &generation, &EmbeddingAttemptReceipt{}, fixture.now)
	require.Error(t, err)
	require.Equal(t, store.EmbeddingFailureAuthorization, code)
	require.Zero(t, fixture.runtime.callCount(work.Binding.Name))
}

func rejectingEmbeddingRuntime(t *testing.T, fixture publicationFixture, fake *embeddingWorkerFixture, request store.EmbeddingJobRequest) *ProviderEmbeddingRuntime {
	t.Helper()
	runtime, err := NewProviderEmbeddingRuntime(&embeddingWorkerProvider{runtime: fake.runtime, binding: request.BindingID, descriptor: request.Descriptor}, fixture.blobs, t.TempDir(), func(error) (EmbeddingProviderFailure, time.Duration) { return EmbeddingProviderAuthorization, 0 })
	require.NoError(t, err)
	return runtime
}

func TestEmbeddingHoldSurvivesAnEmptyQueue(t *testing.T) {
	t.Parallel()
	checkEmbeddingHoldSurvivesAnEmptyQueue(t, newPublicationFixture)
}

func checkEmbeddingHoldSurvivesAnEmptyQueue(t *testing.T, makeFixture publicationFixtureFactory) {
	t.Helper()
	for _, revoked := range []bool{false, true} {
		t.Run(map[bool]string{false: "trashed", true: "consent revoked"}[revoked], func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				fixture, fake, _, request, config := embeddingWorkerWithDescriptorFixture(t, makeFixture, document.EmbeddingInputOriginalFile, nil)
				fake.runtime.failures[request.BindingID] = []error{errors.New("synthetic refusal")}
				runtime := rejectingEmbeddingRuntime(t, fixture, fake, request)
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
				if revoked {
					_, err = fixture.catalog.RevokeConsent(t.Context(), store.ProcessingConsentRevocationRequest{Principal: request.Authorization.Principal, Scope: request.Authorization.Scope})
				} else {
					version, versionErr := fixture.catalog.ContentVersionByID(t.Context(), request.ContentVersionID)
					require.NoError(t, versionErr)
					_, _, err = fixture.catalog.Trash(t.Context(), version.NodeID, store.UnconditionalRev)
				}
				require.NoError(t, err)
				now = now.Add(time.Minute)
				wake <- struct{}{}
				synctest.Wait()
				require.Empty(t, supervisor.Snapshot()[0].ErrorSummary)
				require.False(t, service.PendingEmbeddingRetries(), "removing eligibility permits idle shutdown")
				if revoked {
					require.NoError(t, supervisor.Shutdown(t.Context()))
					return
				}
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
				now = now.Add(embeddingRejectedKeyRetry)
				wake <- struct{}{}
				synctest.Wait()
				require.Equal(t, 2, fake.runtime.callCount(request.BindingID))
				status, err := fixture.catalog.EmbeddingJobByID(t.Context(), job.ID)
				require.NoError(t, err)
				require.Equal(t, "completed", status.State)
				require.False(t, service.PendingEmbeddingRetries(), "a successful retry permits idle shutdown")
				require.NoError(t, supervisor.Shutdown(t.Context()))
			})
		})
	}
}
