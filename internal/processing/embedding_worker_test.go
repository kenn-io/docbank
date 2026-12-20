package processing

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"image/color"
	"io"
	"log/slog"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/packstore"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/media/mediatest"
	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/jobs"
	"go.kenn.io/docbank/internal/query"
	"go.kenn.io/docbank/internal/store"
)

func TestEmbeddingWorkerPublishesBindingsAndInputKindsIndependently(t *testing.T) {
	t.Parallel()
	fixture := newEmbeddingWorkerFixture(t)
	chunk := fixture.work("chunks-a", document.EmbeddingInputRenditionChunk, "chunk-a")
	second := fixture.work("chunks-b", document.EmbeddingInputRenditionChunk, "chunk-b")
	direct := fixture.work("direct", document.EmbeddingInputOriginalFile, "original")
	fixture.catalog.enqueue(chunk, second, direct)

	worker := fixture.worker(t)
	processed, err := worker.ScanOnce(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 3, processed)
	assert.Equal(t, []string{"chunk-a", "chunk-b", "original"}, fixture.catalog.publishedBindings())
	assert.Len(t, fixture.catalog.heads, 3)
	assert.NotEqual(t, fixture.catalog.heads[headKey(chunk)].SetID, fixture.catalog.heads[headKey(second)].SetID)
	assert.Equal(t, 3, fixture.runtime.calls())
}

func TestEmbeddingWorkerFailureDoesNotDisturbSiblingPublication(t *testing.T) {
	t.Parallel()
	fixture := newEmbeddingWorkerFixture(t)
	good := fixture.work("good", document.EmbeddingInputRenditionChunk, "good")
	retrying := fixture.work("retry", document.EmbeddingInputRenditionChunk, "retry")
	terminal := fixture.work("terminal", document.EmbeddingInputOriginalFile, "terminal")
	fixture.runtime.failures[retrying.Binding.Name] = []error{embeddingTransientError{retryAfter: 2 * time.Millisecond}}
	fixture.runtime.failures[terminal.Binding.Name] = []error{embeddingPermanentError{}}
	fixture.catalog.enqueue(good, retrying, terminal)

	processed, err := fixture.worker(t).ScanOnce(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 3, processed)
	assert.Contains(t, fixture.catalog.heads, headKey(good))
	assert.Contains(t, fixture.catalog.heads, headKey(retrying))
	assert.NotContains(t, fixture.catalog.heads, headKey(terminal))
	assert.Equal(t, store.EmbeddingFailureInputRejected, fixture.catalog.failures[headKey(terminal)])
	assert.Equal(t, 2, fixture.runtime.callCount(retrying.Binding.Name))
}

func TestEmbeddingWorkerRejectsMalformedProviderResultsWithoutPublishing(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		mutate func(document.EmbeddingResult) document.EmbeddingResult
	}{
		{"missing", func(value document.EmbeddingResult) document.EmbeddingResult {
			value.Vectors = value.Vectors[:1]
			return value
		}},
		{"duplicate", func(value document.EmbeddingResult) document.EmbeddingResult {
			value.Vectors[1].Key = value.Vectors[0].Key
			return value
		}},
		{"reordered", func(value document.EmbeddingResult) document.EmbeddingResult {
			value.Vectors[0], value.Vectors[1] = value.Vectors[1], value.Vectors[0]
			return value
		}},
		{"wrong dimension", func(value document.EmbeddingResult) document.EmbeddingResult {
			value.Vectors[0].Values = value.Vectors[0].Values[:1]
			return value
		}},
		{"non finite", func(value document.EmbeddingResult) document.EmbeddingResult {
			value.Vectors[0].Values[0] = float32(math.NaN())
			return value
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fixture := newEmbeddingWorkerFixture(t)
			work := fixture.work(test.name, document.EmbeddingInputRenditionChunk, "semantic")
			fixture.runtime.mutate[work.Binding.Name] = test.mutate
			fixture.catalog.enqueue(work)
			processed, err := fixture.worker(t).ScanOnce(t.Context())
			require.NoError(t, err)
			assert.Equal(t, 1, processed)
			assert.Empty(t, fixture.catalog.heads)
			assert.Equal(t, store.EmbeddingFailureInvalidResponse, fixture.catalog.failures[headKey(work)])
		})
	}
}

func TestEmbeddingWorkerRejectsMissingExactE2ArtifactBeforeProviderCall(t *testing.T) {
	t.Parallel()
	fixture := newEmbeddingWorkerFixture(t)
	work := fixture.work("missing-e2-artifact", document.EmbeddingInputRenditionChunk, "semantic")
	work.InputGeneration.GenerationBlobHash = workerHash("canonical-e2-artifact")
	work.InputGeneration.GenerationEncodedSize = 128
	fixture.catalog.enqueue(work)

	processed, err := fixture.worker(t).ScanOnce(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, processed)
	assert.Zero(t, fixture.runtime.callCount(work.Binding.Name))
	assert.Empty(t, fixture.catalog.staged)
	assert.Equal(t, store.EmbeddingFailureInvalidResponse, fixture.catalog.failures[headKey(work)])
}

func TestEmbeddingWorkerNormalizesValidIndexedResultsIntoInputOrder(t *testing.T) {
	t.Parallel()
	fixture := newEmbeddingWorkerFixture(t)
	work := fixture.work("indexed-order", document.EmbeddingInputRenditionChunk, "semantic")
	fixture.runtime.mutate[work.Binding.Name] = func(value document.EmbeddingResult) document.EmbeddingResult {
		zero, one := 0, 1
		value.Vectors[0].Index = &zero
		value.Vectors[1].Index = &one
		value.Vectors[0], value.Vectors[1] = value.Vectors[1], value.Vectors[0]
		return value
	}
	fixture.catalog.enqueue(work)

	processed, err := fixture.worker(t).ScanOnce(t.Context())
	require.NoError(t, err)
	require.Equal(t, 1, processed)
	set := fixture.catalog.onlyStaged(t)
	decoded, _, err := document.DecodeVectorSetV1(set.VectorSet.Payload, document.VectorBounds{
		MaxRows: 2, MaxDimension: work.Descriptor.Dimension, MaxBytes: len(set.VectorSet.Payload),
	})
	require.NoError(t, err)
	assert.Equal(t, work.InputGeneration.Inputs[0].ID, decoded.InputKeys[0])
	assert.Equal(t, []float32{1, 2}, decoded.Vectors[0])
	assert.Equal(t, work.InputGeneration.Inputs[1].ID, decoded.InputKeys[1])
	assert.Equal(t, []float32{2, 2}, decoded.Vectors[1])
}

func TestEmbeddingWorkerAttemptDeadlineCoversProviderAndPersistence(t *testing.T) {
	t.Parallel()
	fixture := newEmbeddingWorkerFixture(t)
	work := fixture.work("deadline", document.EmbeddingInputRenditionChunk, "semantic")
	fixture.catalog.enqueue(work)

	processed, err := fixture.worker(t).ScanOnce(t.Context())
	require.NoError(t, err)
	require.Equal(t, 1, processed)
	assert.True(t, fixture.runtime.sawDeadline())
	assert.True(t, fixture.blobs.sawDeadline())
}

func TestEmbeddingWorkerReopensAuthorizedOriginalForEveryRetry(t *testing.T) {
	t.Parallel()
	fixture := newEmbeddingWorkerFixture(t)
	work := fixture.work("direct-retry", document.EmbeddingInputOriginalFile, "direct")
	fixture.runtime.failures[work.Binding.Name] = []error{embeddingTransientError{}}
	fixture.runtime.reopenOriginal = true
	fixture.runtime.consumeOriginal = true
	fixture.catalog.enqueue(work)

	processed, err := fixture.worker(t).ScanOnce(t.Context())
	require.NoError(t, err)
	require.Equal(t, 1, processed)
	assert.Equal(t, 2, fixture.runtime.callCount(work.Binding.Name))
	assert.Equal(t, 2, fixture.runtime.prepareCount(work.Binding.Name))
	assert.Contains(t, fixture.catalog.heads, headKey(work))
}

func TestProviderEmbeddingRuntimeReopensAndReauthorizesOriginalEveryPrepare(t *testing.T) {
	t.Parallel()
	fixture := newEmbeddingWorkerFixture(t)
	work := fixture.work("production-direct", document.EmbeddingInputOriginalFile, "direct")
	data := mediatest.PNG(2, 2, color.White)
	work.SourceBlobHash = workerHashBytes(data)
	work.SourceBytes = int64(len(data))
	work.SourceFilename = "synthetic.png"
	work.SourceMediaType = "image/png"
	blobs := &embeddingRuntimeTestBlobs{data: data}
	provider := &embeddingWorkerProvider{runtime: fixture.runtime, binding: work.Binding.Name, descriptor: work.Descriptor}
	runtime, err := NewProviderEmbeddingRuntime(provider, blobs, t.TempDir(), fixture.runtime.Classify)
	require.NoError(t, err)

	first, err := runtime.Prepare(t.Context(), work)
	require.NoError(t, err)
	require.Len(t, first.Inputs, 1)
	assert.Equal(t, work.SourceBlobHash, first.Inputs[0].Source.Metadata().SHA256)
	require.NoError(t, first.Inputs[0].Source.Close())
	second, err := runtime.Prepare(t.Context(), work)
	require.NoError(t, err)
	require.NoError(t, second.Inputs[0].Source.Close())
	assert.Equal(t, 2, blobs.opens)
}

func TestProviderEmbeddingRuntimeRejectsUnboundedOriginalAuthority(t *testing.T) {
	t.Parallel()
	fixture := newEmbeddingWorkerFixture(t)
	work := fixture.work("production-direct-bound", document.EmbeddingInputOriginalFile, "direct")
	data := mediatest.PNG(2, 2, color.White)
	work.SourceBlobHash = workerHashBytes(data)
	work.SourceBytes = work.Binding.MaxInputBytes + 1
	work.SourceFilename = "synthetic.png"
	work.SourceMediaType = "image/png"
	blobs := &embeddingRuntimeTestBlobs{data: data}
	provider := &embeddingWorkerProvider{runtime: fixture.runtime, binding: work.Binding.Name, descriptor: work.Descriptor}

	_, err := NewProviderEmbeddingRuntime(provider, blobs, "relative-spool", fixture.runtime.Classify)
	require.ErrorContains(t, err, "absolute")
	runtime, err := NewProviderEmbeddingRuntime(provider, blobs, t.TempDir(), fixture.runtime.Classify)
	require.NoError(t, err)
	_, err = runtime.Prepare(t.Context(), work)
	require.ErrorContains(t, err, "byte authority")
	assert.Zero(t, blobs.opens)
}

func TestEmbeddingWorkerFencesLeaseConsentAndAuthorityDrift(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		hook func(*embeddingWorkerFakeCatalog)
	}{
		{"consent before call", func(c *embeddingWorkerFakeCatalog) { c.failAuthorizeAt = 1 }},
		{"consent before retry", func(c *embeddingWorkerFakeCatalog) { c.failAuthorizeAt = 2 }},
		{"source drift before stage", func(c *embeddingWorkerFakeCatalog) { c.failValidateAt = 2 }},
		{"consent before publish", func(c *embeddingWorkerFakeCatalog) { c.failPublish = store.ErrProcessingConsentRevoked }},
		{"stale attempt loses", func(c *embeddingWorkerFakeCatalog) { c.failPublish = ErrEmbeddingWorkFenced }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fixture := newEmbeddingWorkerFixture(t)
			work := fixture.work(test.name, document.EmbeddingInputRenditionChunk, "semantic")
			if test.name == "consent before retry" {
				fixture.runtime.failures[work.Binding.Name] = []error{embeddingTransientError{}}
			}
			test.hook(fixture.catalog)
			fixture.catalog.enqueue(work)
			processed, err := fixture.worker(t).ScanOnce(t.Context())
			require.NoError(t, err)
			assert.Equal(t, 1, processed)
			assert.Empty(t, fixture.catalog.heads)
			assert.NotContains(t, fixture.catalog.receiptsText(), "synthetic input")
		})
	}
}

func TestEmbeddingWorkerContinuesAfterClaimLosesPublicationFence(t *testing.T) {
	t.Parallel()
	fixture := newEmbeddingWorkerFixture(t)
	first := fixture.work("lost-publication-fence", document.EmbeddingInputRenditionChunk, "first")
	second := fixture.work("after-lost-publication-fence", document.EmbeddingInputRenditionChunk, "second")
	fixture.catalog.failPublish = store.ErrEmbeddingJobFenced
	fixture.catalog.failFailure = store.ErrEmbeddingJobFenced
	fixture.catalog.enqueue(first, second)

	processed, err := fixture.worker(t).ScanOnce(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 2, processed)
	assert.NotContains(t, fixture.catalog.heads, headKey(first))
	assert.Contains(t, fixture.catalog.heads, headKey(second))
}

func TestEmbeddingWorkerContinuesAfterClaimLosesStageOrFinishFence(t *testing.T) {
	t.Parallel()
	for _, phase := range []string{"stage", "finish"} {
		t.Run(phase, func(t *testing.T) {
			fixture := newEmbeddingWorkerFixture(t)
			first := fixture.work("lost-"+phase+"-fence", document.EmbeddingInputRenditionChunk, "first")
			second := fixture.work("after-"+phase+"-fence", document.EmbeddingInputRenditionChunk, "second")
			if phase == "stage" {
				fixture.catalog.failStage = store.ErrCurrentRenditionRootFenced
			} else {
				fixture.catalog.failFinish = store.ErrEmbeddingJobFenced
			}
			fixture.catalog.enqueue(first, second)

			processed, err := fixture.worker(t).ScanOnce(t.Context())
			require.NoError(t, err)
			assert.Equal(t, 2, processed)
			assert.Contains(t, fixture.catalog.heads, headKey(second))
			assert.NotContains(t, fixture.catalog.heads, headKey(first))
		})
	}
}

func TestEmbeddingWorkerResumesAfterLeaseExpiryAndDeduplicatesScan(t *testing.T) {
	t.Parallel()
	fixture := newEmbeddingWorkerFixture(t)
	work := fixture.work("resume", document.EmbeddingInputRenditionChunk, "semantic")
	fixture.catalog.enqueue(work, work)
	first := fixture.worker(t)
	second := fixture.worker(t)

	processed, err := first.ScanOnce(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, processed)
	processed, err = second.ScanOnce(t.Context())
	require.NoError(t, err)
	assert.Zero(t, processed)
	assert.Len(t, fixture.catalog.heads, 1)
	assert.Equal(t, 1, fixture.runtime.callCount(work.Binding.Name))
}

func TestEmbeddingWorkerBoundsRetriesAndRejectsCapacity(t *testing.T) {
	t.Parallel()
	fixture := newEmbeddingWorkerFixture(t)
	retry := fixture.work("retry-bounds", document.EmbeddingInputRenditionChunk, "retry")
	capacity := fixture.work("capacity", document.EmbeddingInputRenditionChunk, "capacity")
	capacity.Inputs = capacity.Inputs[:1]
	capacity.InputGeneration.Inputs = capacity.InputGeneration.Inputs[:1]
	fixture.runtime.failures[retry.Binding.Name] = []error{
		embeddingTransientError{retryAfter: time.Hour}, embeddingTransientError{}, embeddingTransientError{},
	}
	fixture.runtime.failures[capacity.Binding.Name] = []error{embeddingCapacityError{}}
	fixture.catalog.enqueue(retry, capacity)

	worker := fixture.worker(t)
	_, err := worker.ScanOnce(t.Context())
	require.NoError(t, err)
	fixture.now = fixture.now.Add(time.Minute)
	_, err = worker.ScanOnce(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 3, fixture.runtime.callCount(retry.Binding.Name))
	assert.Equal(t, store.EmbeddingFailureProviderUnavailable, fixture.catalog.failures[headKey(retry)])
	assert.Equal(t, store.EmbeddingFailureInputRejected, fixture.catalog.failures[headKey(capacity)])
	assert.LessOrEqual(t, fixture.totalWait, 15*time.Millisecond)
}

func TestEmbeddingWorkerSplitsBatchesByBytesAndMultiItemCapacity(t *testing.T) {
	t.Parallel()
	fixture := newEmbeddingWorkerFixture(t)
	bytesWork := fixture.work("byte-batches", document.EmbeddingInputRenditionChunk, "byte-batches")
	bytesWork = mutateEmbeddingWorkerBinding(t, bytesWork, func(binding *document.EmbeddingBindingV1) {
		binding.MaxInputBytes = 40
	})
	capacityWork := fixture.work("capacity-bisect", document.EmbeddingInputRenditionChunk, "capacity-bisect")
	fixture.runtime.failures[capacityWork.Binding.Name] = []error{embeddingCapacityError{}}
	fixture.catalog.enqueue(bytesWork, capacityWork)

	processed, err := fixture.worker(t).ScanOnce(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 2, processed)
	assert.Equal(t, []int{1, 1}, fixture.runtime.batchSizes(bytesWork.Binding.Name))
	assert.Equal(t, []int{2, 1, 1}, fixture.runtime.batchSizes(capacityWork.Binding.Name))
	assert.Equal(t, 1, fixture.runtime.prepareCount(bytesWork.Binding.Name))
	assert.Equal(t, 1, fixture.runtime.prepareCount(capacityWork.Binding.Name))
	assert.Contains(t, fixture.catalog.heads, headKey(bytesWork))
	assert.Contains(t, fixture.catalog.heads, headKey(capacityWork))
}

func TestEmbeddingWorkerCapacityBisectionReachesSingleItemBatch(t *testing.T) {
	t.Parallel()
	fixture := newEmbeddingWorkerFixture(t)
	work := fixture.work("capacity-deep-bisect", document.EmbeddingInputRenditionChunk, "capacity-deep-bisect")
	work.Inputs = nil
	work.InputGeneration.Inputs = nil
	for index := range 8 {
		text := fmt.Sprintf("synthetic capacity item %d", index)
		inputID := workerHash(fmt.Sprintf("capacity-item-%d", index))
		work.Inputs = append(work.Inputs, document.EmbeddingInput{
			Key: inputID, Role: document.EmbeddingRoleDocument,
			Kind: document.EmbeddingInputRenditionChunk, Text: text,
		})
		work.InputGeneration.Inputs = append(work.InputGeneration.Inputs, store.EmbeddingInputReference{
			ID: inputID, RenderedChecksum: workerHash(work.Binding.ModelInput.EncodeDocument(text)),
		})
	}
	fixture.runtime.capacityAbove[work.Binding.Name] = 1
	fixture.catalog.enqueue(work)

	processed, err := fixture.worker(t).ScanOnce(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, processed)
	assert.Contains(t, fixture.catalog.heads, headKey(work))
	assert.Equal(t, []int{8, 4, 2, 1, 1, 1, 1, 1, 1, 1, 1}, fixture.runtime.batchSizes(work.Binding.Name))
}

func TestEmbeddingWorkerCancellationDuringProviderAndPersistenceIsPrompt(t *testing.T) {
	t.Parallel()
	for _, phase := range []string{"provider", "persistence"} {
		t.Run(phase, func(t *testing.T) {
			// On the bubble's clock, a prompt return takes no time at all; any
			// retry or poll wait before it would show up as elapsed time.
			synctest.Test(t, func(t *testing.T) {
				fixture := newEmbeddingWorkerFixture(t)
				work := fixture.work(phase, document.EmbeddingInputRenditionChunk, "semantic")
				fixture.catalog.enqueue(work)
				ctx, cancel := context.WithCancel(t.Context())
				if phase == "provider" {
					fixture.runtime.block = true
					fixture.runtime.onBlock = cancel
				} else {
					fixture.blobs.block = true
					fixture.blobs.onBlock = cancel
				}
				started := time.Now()
				worker := fixture.worker(t)
				worker.wait = jobs.Wait
				_, err := worker.ScanOnce(ctx)
				require.ErrorIs(t, err, context.Canceled)
				assert.Zero(t, time.Since(started), "cancellation returns without waiting")
				assert.Empty(t, fixture.catalog.heads)
			})
		})
	}
}

func TestEmbeddingWorkerRejectsCorruptOrPartiallyPersistedVectorSet(t *testing.T) {
	t.Parallel()
	for _, phase := range []string{"checksum", "blob", "catalog"} {
		t.Run(phase, func(t *testing.T) {
			fixture := newEmbeddingWorkerFixture(t)
			work := fixture.work(phase, document.EmbeddingInputRenditionChunk, "semantic")
			fixture.catalog.enqueue(work)
			switch phase {
			case "checksum":
				fixture.blobs.corruptReceipt = true
			case "blob":
				fixture.blobs.writeErr = errors.New("private vector write token=secret")
			case "catalog":
				fixture.catalog.failStage = errors.New("private catalog token=secret")
			}
			_, err := fixture.worker(t).ScanOnce(t.Context())
			if phase == "checksum" {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
				assert.NotContains(t, err.Error(), "token=secret")
			}
			assert.Empty(t, fixture.catalog.heads)
		})
	}
}

func TestEmbeddingRuntimeRegistryAndRunLifecycle(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		registry := NewEmbeddingRuntimeRegistry()
		assert.False(t, registry.Ready())
		fixture := newEmbeddingWorkerFixture(t)
		work := fixture.work("registry", document.EmbeddingInputRenditionChunk, "semantic")
		require.NoError(t, registry.Register(work.Descriptor.Fingerprint, fixture.runtime))
		assert.True(t, registry.Ready())
		fixture.catalog.enqueue(work)
		fixture.runtimeRegistry = registry
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		worker := fixture.worker(t)
		worker.wait = jobs.Wait
		go func() { done <- worker.Run(ctx) }()
		synctest.Wait()
		require.Equal(t, 1, fixture.catalog.headCount())
		cancel()
		require.ErrorIs(t, <-done, context.Canceled)
	})
}

func TestEmbeddingWorkerClaimsOnlyAfterMutationGateAdmission(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		fixture := newEmbeddingWorkerFixture(t)
		work := fixture.work("gate-admission", document.EmbeddingInputRenditionChunk, "semantic")
		fixture.catalog.enqueue(work)
		held := make(chan struct{})
		release := make(chan struct{})
		maintenanceDone := make(chan error, 1)
		go func() {
			maintenanceDone <- fixture.gate.MaintainContext(t.Context(), func() error {
				close(held)
				<-release
				return nil
			})
		}()
		<-held
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		worker := fixture.worker(t)
		go func() {
			_, err := worker.ScanOnce(ctx)
			done <- err
		}()
		synctest.Wait()
		require.Zero(t, fixture.catalog.claimCount())
		cancel()
		require.ErrorIs(t, <-done, context.Canceled)
		close(release)
		require.NoError(t, <-maintenanceDone)
	})
}

func TestEmbeddingWorkerReconcilesDurableAuthorityBeforeClaim(t *testing.T) {
	t.Parallel()
	fixture := newEmbeddingWorkerFixture(t)
	fixture.catalog.enqueue(fixture.work("reconcile-before-claim", document.EmbeddingInputRenditionChunk, "semantic"))
	processed, err := fixture.worker(t).ScanOnce(t.Context())
	require.NoError(t, err)
	require.Equal(t, 1, processed)
	assert.Equal(t, []string{"reconcile", "claim", "claim"}, fixture.catalog.catalogEvents())
}

func TestEmbeddingRuntimeRegistryClassifiesWithExactExecutingRuntime(t *testing.T) {
	t.Parallel()
	fixture := newEmbeddingWorkerFixture(t)
	work := fixture.work("exact-classifier", document.EmbeddingInputRenditionChunk, "semantic")
	fixture.runtime.failures[work.Binding.Name] = []error{embeddingPermanentError{}}
	registry := NewEmbeddingRuntimeRegistry()
	require.NoError(t, registry.Register(work.Descriptor.Fingerprint, fixture.runtime))
	require.NoError(t, registry.Register(workerHash("misleading-runtime"), embeddingTransientClassifierRuntime{}))
	fixture.runtimeRegistry = registry
	fixture.catalog.enqueue(work)

	processed, err := fixture.worker(t).ScanOnce(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, processed)
	assert.Equal(t, 1, fixture.runtime.callCount(work.Binding.Name))
	assert.Equal(t, store.EmbeddingFailureInputRejected, fixture.catalog.failures[headKey(work)])
}

func TestEmbeddingRuntimeRegistryClassifiesPerProfileBinding(t *testing.T) {
	t.Parallel()
	fixture := newEmbeddingWorkerFixture(t)
	work := fixture.work("profile-binding-classifier", document.EmbeddingInputRenditionChunk, "semantic")
	registry := NewEmbeddingRuntimeRegistry()
	require.NoError(t, registry.Register(work.Descriptor.Fingerprint, fixture.runtime))
	require.NoError(t, registry.RegisterBinding(work.ProcessingProfile.Fingerprint, work.Binding.Name,
		work.Descriptor.Fingerprint, embeddingScopedClassifierRuntime{
			EmbeddingRuntime: fixture.runtime, classification: EmbeddingProviderTransient,
		}))

	execution, err := registry.Prepare(t.Context(), work)
	require.NoError(t, err)
	classification, _ := execution.Classify(errors.New("synthetic provider failure"))
	require.Equal(t, EmbeddingProviderTransient, classification)
}

type embeddingWorkerFixture struct {
	t               testing.TB
	now             time.Time
	descriptor      document.EmbeddingDescriptor
	profile         store.ProcessingProfileRecord
	catalog         *embeddingWorkerFakeCatalog
	blobs           *embeddingWorkerFakeBlobs
	runtime         *embeddingWorkerFakeRuntime
	runtimeRegistry EmbeddingRuntime
	gate            TestOperationGate
	totalWait       time.Duration
}

func newEmbeddingWorkerFixture(tb testing.TB) *embeddingWorkerFixture {
	tb.Helper()
	descriptor := embeddingWorkerDescriptor(tb)
	profile := embeddingWorkerProfile(tb, descriptor)
	fixture := &embeddingWorkerFixture{
		t: tb, now: time.Date(2026, 8, 26, 12, 0, 0, 0, time.UTC), descriptor: descriptor,
		profile: profile, catalog: newEmbeddingWorkerFakeCatalog(), blobs: &embeddingWorkerFakeBlobs{},
		runtime: &embeddingWorkerFakeRuntime{failures: map[string][]error{}, capacityAbove: map[string]int{}, mutate: map[string]func(document.EmbeddingResult) document.EmbeddingResult{}, callsByBinding: map[string]int{}, preparesByBinding: map[string]int{}, batchesByBinding: map[string][]int{}},
		gate:    newTestOperationGate(),
	}
	fixture.runtimeRegistry = fixture.runtime
	return fixture
}

func (fixture *embeddingWorkerFixture) worker(t *testing.T) *EmbeddingWorker {
	t.Helper()
	worker, err := NewEmbeddingWorker(EmbeddingWorkerConfig{
		Catalog: fixture.catalog, Authority: fixture.catalog, Blobs: fixture.blobs,
		GenerationBlobs: &embeddingRuntimeTestBlobs{data: []byte("unused")}, Runtime: fixture.runtimeRegistry,
		Gate: fixture.gate, Owner: "embedding-worker-test", LeaseDuration: 3 * time.Second,
		IdleDelay: time.Millisecond, RetryLimit: 3, RetryBaseDelay: time.Millisecond,
		MaxRetryDelay: 5 * time.Millisecond, AttemptLifetime: time.Minute,
		MaxRows: 100, MaxDimensions: 16, MaxVectorBlobBytes: 1 << 20,
		DescriptorFingerprints: []string{fixture.descriptor.Fingerprint},
		Clock:                  func() time.Time { return fixture.now },
		Wait: func(ctx context.Context, delay time.Duration) error {
			fixture.totalWait += delay
			select {
			case <-ctx.Done():
				return ctx.Err()
			default:
				return nil
			}
		},
	})
	require.NoError(t, err)
	return worker
}

func (fixture *embeddingWorkerFixture) work(seed string, kind document.EmbeddingInputKind, binding string) EmbeddingWork {
	fixture.t.Helper()
	versionID := "00000000-0000-4000-8000-" + workerHex(seed)[:12]
	inputRefs := []store.EmbeddingInputReference{
		{ID: workerHash(seed + "-1"), RenderedChecksum: workerHash("document: synthetic input one")},
		{ID: workerHash(seed + "-2"), RenderedChecksum: workerHash("document: synthetic input two")},
	}
	inputs := []document.EmbeddingInput{
		{Key: inputRefs[0].ID, Role: document.EmbeddingRoleDocument, Kind: kind, Text: "synthetic input one"},
		{Key: inputRefs[1].ID, Role: document.EmbeddingRoleDocument, Kind: kind, Text: "synthetic input two"},
	}
	if kind == document.EmbeddingInputOriginalFile {
		inputs = []document.EmbeddingInput{{Key: versionID, Role: document.EmbeddingRoleDocument, Kind: kind, Source: &embeddingWorkerUpload{data: []byte("synthetic original")}}}
		inputRefs = []store.EmbeddingInputReference{{ID: versionID, RenderedChecksum: workerHash("synthetic original")}}
	}
	var selected document.EmbeddingBindingV1
	var profile document.ProcessingProfileV1
	require.NoError(fixture.t, jsonUnmarshalProfile(fixture.profile.CanonicalProfile, &profile))
	for _, candidate := range profile.Embeddings {
		if candidate.InputKind == kind {
			selected = candidate
			break
		}
	}
	selected.Name = binding
	profile.Embeddings = []document.EmbeddingBindingV1{selected}
	canonical, fingerprints, err := document.CanonicalProfile(profile)
	require.NoError(fixture.t, err)
	processingProfile := store.ProcessingProfileRecord{
		Fingerprint: fingerprints.Profile, CanonicalProfile: canonical,
		RenditionRequestFingerprint:    fingerprints.RenditionRequest,
		EvidenceLexicalFingerprint:     fingerprints.EvidenceLexical,
		RetentionDisclosureFingerprint: fingerprints.RetentionDisclosure,
		AttachmentPolicyFingerprint:    profile.RetentionDisclosure.AttachmentPolicyFingerprint,
		ConsentFingerprint:             profile.RetentionDisclosure.ConsentFingerprint,
		TrustBoundary:                  profile.RetentionDisclosure.TrustBoundary,
	}
	return EmbeddingWork{
		VaultID: "00000000-0000-4000-8000-000000000001", ContentVersionID: versionID,
		ProcessingProfile: processingProfile, Binding: selected, Descriptor: fixture.descriptor,
		VectorSpaceID: fingerprints.VectorSpace[binding], EmbeddingInputFingerprint: fingerprints.EmbeddingInput[binding], Inputs: inputs,
		InputGeneration: store.EmbeddingInputGenerationRecord{
			ID: workerHash(seed + "-generation"), SourceVersionID: versionID,
			ProcessingProfileFingerprint: processingProfile.Fingerprint,
			EvidenceFingerprint:          workerHash(seed + "-evidence"), TokenizerFingerprint: workerHash(seed + "-tokenizer"),
			ChunkPolicyFingerprint: workerHash(seed + "-chunk"), FormatterFingerprint: workerHash(seed + "-formatter"),
			GenerationChecksum: workerHash(seed + "-generation-checksum"), Inputs: inputRefs,
			CreatedAt: fixture.now.Format("2006-01-02T15:04:05.000000000Z"),
		},
		Consent: store.ProviderOperationAuthorizationRequest{
			Principal: "operator:synthetic", Scope: "embedding:" + binding,
			ProfileFingerprint: processingProfile.Fingerprint, DisclosureFingerprint: selected.DisclosureFingerprint,
			InputClasses: []string{string(kind)}, RetainedArtifactClasses: []string{"embedding_vector_set"},
		},
	}
}

func mutateEmbeddingWorkerBinding(t *testing.T, work EmbeddingWork,
	mutate func(*document.EmbeddingBindingV1),
) EmbeddingWork {
	t.Helper()
	var profile document.ProcessingProfileV1
	require.NoError(t, json.Unmarshal(work.ProcessingProfile.CanonicalProfile, &profile))
	require.Len(t, profile.Embeddings, 1)
	mutate(&profile.Embeddings[0])
	canonical, fingerprints, err := document.CanonicalProfile(profile)
	require.NoError(t, err)
	work.Binding = profile.Embeddings[0]
	work.ProcessingProfile = store.ProcessingProfileRecord{Fingerprint: fingerprints.Profile,
		CanonicalProfile: canonical, RenditionRequestFingerprint: fingerprints.RenditionRequest,
		EvidenceLexicalFingerprint:     fingerprints.EvidenceLexical,
		RetentionDisclosureFingerprint: fingerprints.RetentionDisclosure,
		AttachmentPolicyFingerprint:    profile.RetentionDisclosure.AttachmentPolicyFingerprint,
		ConsentFingerprint:             profile.RetentionDisclosure.ConsentFingerprint,
		TrustBoundary:                  profile.RetentionDisclosure.TrustBoundary}
	work.VectorSpaceID = fingerprints.VectorSpace[work.Binding.Name]
	work.EmbeddingInputFingerprint = fingerprints.EmbeddingInput[work.Binding.Name]
	work.InputGeneration.ProcessingProfileFingerprint = fingerprints.Profile
	work.Consent.ProfileFingerprint = fingerprints.Profile
	return work
}

// The rest of this file is a deterministic authority harness. Assertions are
// made on worker-visible catalog state, never on fake call existence alone.
type embeddingWorkerFakeCatalog struct {
	revision                        uint64
	writeRevision                   func() uint64
	reconcilePage                   func(store.EmbeddingReconcileRequest) (store.EmbeddingReconcileResult, error)
	reconcileError                  func() error
	mu                              sync.Mutex
	queue                           []EmbeddingWork
	nextEpoch                       int64
	heads                           map[string]store.EmbeddingHeadRecord
	failures                        map[string]store.EmbeddingFailureCode
	staged                          map[string]store.EmbeddingSetRecord
	receipts                        []EmbeddingAttemptReceipt
	authorizeCalls, validateCalls   int
	failAuthorizeAt, failValidateAt int
	failPublish, failStage          error
	failFinish                      error
	failFailure                     error
	events                          []string
}

func newEmbeddingWorkerFakeCatalog() *embeddingWorkerFakeCatalog {
	return &embeddingWorkerFakeCatalog{heads: map[string]store.EmbeddingHeadRecord{}, failures: map[string]store.EmbeddingFailureCode{}, staged: map[string]store.EmbeddingSetRecord{}}
}

func (c *embeddingWorkerFakeCatalog) enqueue(work ...EmbeddingWork) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.queue = append(c.queue, work...)
	c.revision++
}
func (c *embeddingWorkerFakeCatalog) WriteRevision() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.writeRevision != nil {
		return c.writeRevision()
	}
	return c.revision
}

func (c *embeddingWorkerFakeCatalog) ReconcileEmbeddingJobs(_ context.Context, request store.EmbeddingReconcileRequest) (store.EmbeddingReconcileResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.events = append(c.events, "reconcile")
	if c.reconcilePage != nil {
		return c.reconcilePage(request)
	}
	if c.reconcileError != nil {
		if err := c.reconcileError(); err != nil {
			return store.EmbeddingReconcileResult{}, err
		}
	}
	return store.EmbeddingReconcileResult{}, nil
}
func (c *embeddingWorkerFakeCatalog) ClaimNextEmbeddingWorkExcluding(_ context.Context, owner string, now time.Time, lease time.Duration, fingerprints, excluded []string) (EmbeddingWorkClaim, EmbeddingWork, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.events = append(c.events, "claim")
	for i := 0; i < len(c.queue); {
		work := c.queue[i]
		if !slices.Contains(fingerprints, work.Descriptor.Fingerprint) {
			i++
			continue
		}
		key := headKey(work)
		if slices.Contains(excluded, workerHash(key)) {
			i++
			continue
		}
		c.queue = slices.Delete(c.queue, i, i+1)
		if _, done := c.heads[key]; done {
			continue
		}
		c.nextEpoch++
		return EmbeddingWorkClaim{AttemptID: workerHash(key), Owner: owner, Epoch: c.nextEpoch, LeaseExpiresAt: now.Add(lease)}, work, true, nil
	}
	return EmbeddingWorkClaim{}, EmbeddingWork{}, false, nil
}
func (c *embeddingWorkerFakeCatalog) EmbeddingProviderRetryPending(context.Context, []string) (bool, error) {
	return false, nil
}
func (c *embeddingWorkerFakeCatalog) catalogEvents() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.events)
}
func (c *embeddingWorkerFakeCatalog) RenewEmbeddingWork(_ context.Context, claim EmbeddingWorkClaim, now time.Time, lease time.Duration) (EmbeddingWorkClaim, error) {
	claim.LeaseExpiresAt = now.Add(lease)
	return claim, nil
}
func (c *embeddingWorkerFakeCatalog) ValidateEmbeddingWork(_ context.Context, _ EmbeddingWorkClaim, _ EmbeddingWork, _ time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.validateCalls++
	if c.validateCalls == c.failValidateAt {
		return ErrEmbeddingWorkFenced
	}
	return nil
}
func (c *embeddingWorkerFakeCatalog) BeginEmbeddingProviderEgress(_ context.Context, _ EmbeddingWorkClaim, work EmbeddingWork, prior *store.ProviderOperationAuthorization, now time.Time) (store.ProviderOperationAuthorization, *store.ProviderEgressFence, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.authorizeCalls++
	if c.authorizeCalls == c.failAuthorizeAt {
		return store.ProviderOperationAuthorization{}, nil, store.ErrProcessingConsentRevoked
	}
	return store.ProviderOperationAuthorization{GrantID: "00000000-0000-4000-8000-000000000002", ProcessingIncarnationID: "00000000-0000-4000-8000-000000000003", RevocationFence: 0, AuthorizedAt: now}, nil, nil
}
func (c *embeddingWorkerFakeCatalog) RecordRenditionBlob(_ context.Context, hash string, size int64, _ store.BlobPhysical) error {
	if hash == "" || size == 0 {
		return errors.New("invalid receipt")
	}
	return nil
}
func (c *embeddingWorkerFakeCatalog) StageEmbeddingSetWithLease(_ context.Context, record store.EmbeddingSetRecord, _ string, _ int64, _ time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.failStage != nil {
		err := c.failStage
		c.failStage = nil
		return err
	}
	c.staged[record.ID] = record
	return nil
}
func (c *embeddingWorkerFakeCatalog) PublishEmbeddingWork(_ context.Context, _ EmbeddingWorkClaim, _ EmbeddingWork,
	head store.EmbeddingHeadRecord, _ store.ProviderOperationAuthorization, receipt EmbeddingAttemptReceipt, _ time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.failPublish != nil {
		err := c.failPublish
		c.failPublish = nil
		return err
	}
	if c.failFinish != nil {
		err := c.failFinish
		c.failFinish = nil
		return err
	}
	c.heads[headKeyParts(head.Key.ContentVersionID, head.Key.BindingID, head.Key.InputKind)] = head
	c.receipts = append(c.receipts, receipt)
	return nil
}

func (c *embeddingWorkerFakeCatalog) FailEmbeddingWork(_ context.Context, _ EmbeddingWorkClaim, work EmbeddingWork, code store.EmbeddingFailureCode, receipt EmbeddingAttemptReceipt, _ time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.failFailure != nil {
		err := c.failFailure
		c.failFailure = nil
		return err
	}
	c.failures[headKey(work)] = code
	c.receipts = append(c.receipts, receipt)
	return nil
}
func (c *embeddingWorkerFakeCatalog) publishedBindings() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	result := make([]string, 0, len(c.heads))
	for _, head := range c.heads {
		result = append(result, head.Key.BindingID)
	}
	slicesSort(result)
	return result
}
func (c *embeddingWorkerFakeCatalog) receiptsText() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return receiptText(c.receipts)
}

func (c *embeddingWorkerFakeCatalog) headCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.heads)
}

func (c *embeddingWorkerFakeCatalog) claimCount() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.nextEpoch
}

func (c *embeddingWorkerFakeCatalog) onlyStaged(t *testing.T) store.EmbeddingSetRecord {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	require.Len(t, c.staged, 1)
	for _, value := range c.staged {
		return value
	}
	return store.EmbeddingSetRecord{}
}

type embeddingWorkerFakeRuntime struct {
	mu                sync.Mutex
	failures          map[string][]error
	capacityAbove     map[string]int
	mutate            map[string]func(document.EmbeddingResult) document.EmbeddingResult
	callsByBinding    map[string]int
	preparesByBinding map[string]int
	block             bool
	onBlock           func()
	reopenOriginal    bool
	inspectInputs     func([]document.EmbeddingInput)
	consumeOriginal   bool
	deadlineSeen      bool
	batchesByBinding  map[string][]int
}

func (c *embeddingWorkerFakeCatalog) FindReusableEmbeddingSet(context.Context, store.EmbeddingJobWork, string, string, bool) (store.EmbeddingSetRecord, error) {
	return store.EmbeddingSetRecord{}, store.ErrNotFound
}

func (r *embeddingWorkerFakeRuntime) Ready() bool { return true }
func (r *embeddingWorkerFakeRuntime) Prepare(_ context.Context, work EmbeddingWork) (EmbeddingExecution, error) {
	r.mu.Lock()
	r.preparesByBinding[work.Binding.Name]++
	reopen := r.reopenOriginal
	r.mu.Unlock()
	inputs := slices.Clone(work.Inputs)
	if reopen {
		for index := range inputs {
			if upload, ok := inputs[index].Source.(*embeddingWorkerUpload); ok {
				inputs[index].Source = &embeddingWorkerUpload{data: slices.Clone(upload.data)}
			}
		}
	}
	return EmbeddingExecution{Provider: &embeddingWorkerProvider{runtime: r, binding: work.Binding.Name, descriptor: work.Descriptor},
		Inputs: inputs, InputGenerationJSON: slices.Clone(work.InputGeneration.GenerationJSON), EvidenceJSON: slices.Clone(work.InputGeneration.EvidenceJSON), Classify: r.Classify}, nil
}
func (r *embeddingWorkerFakeRuntime) Classify(err error) (EmbeddingProviderFailure, time.Duration) {
	var transient embeddingTransientError
	switch {
	case errors.As(err, &transient):
		return EmbeddingProviderTransient, transient.retryAfter
	case errors.As(err, &embeddingCapacityError{}), errors.As(err, &embeddingTimeoutError{}):
		return EmbeddingProviderCapacity, 0
	default:
		return EmbeddingProviderPermanent, 0
	}
}
func (r *embeddingWorkerFakeRuntime) calls() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	total := 0
	for _, n := range r.callsByBinding {
		total += n
	}
	return total
}
func (r *embeddingWorkerFakeRuntime) callCount(binding string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.callsByBinding[binding]
}
func (r *embeddingWorkerFakeRuntime) prepareCount(binding string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.preparesByBinding[binding]
}
func (r *embeddingWorkerFakeRuntime) sawDeadline() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.deadlineSeen
}

func (r *embeddingWorkerFakeRuntime) batchSizes(binding string) []int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.batchesByBinding[binding])
}

type embeddingTransientClassifierRuntime struct{}

func (embeddingTransientClassifierRuntime) Ready() bool { return true }
func (embeddingTransientClassifierRuntime) Prepare(context.Context, EmbeddingWork) (EmbeddingExecution, error) {
	return EmbeddingExecution{}, errors.New("misleading runtime must never prepare exact work")
}
func (embeddingTransientClassifierRuntime) Classify(error) (EmbeddingProviderFailure, time.Duration) {
	return EmbeddingProviderTransient, 0
}

type embeddingScopedClassifierRuntime struct {
	EmbeddingRuntime

	classification EmbeddingProviderFailure
}

func (runtime embeddingScopedClassifierRuntime) Classify(error) (EmbeddingProviderFailure, time.Duration) {
	return runtime.classification, 0
}

type embeddingWorkerProvider struct {
	runtime    *embeddingWorkerFakeRuntime
	binding    string
	descriptor document.EmbeddingDescriptor
}

func (p *embeddingWorkerProvider) Descriptor() document.EmbeddingDescriptor { return p.descriptor }
func (p *embeddingWorkerProvider) Embed(ctx context.Context, inputs []document.EmbeddingInput, _ document.EmbeddingAuthorization) (document.EmbeddingResult, error) {
	p.runtime.mu.Lock()
	p.runtime.callsByBinding[p.binding]++
	p.runtime.batchesByBinding[p.binding] = append(p.runtime.batchesByBinding[p.binding], len(inputs))
	call := p.runtime.callsByBinding[p.binding]
	block, onBlock := p.runtime.block, p.runtime.onBlock
	failures := p.runtime.failures[p.binding]
	capacityAbove := p.runtime.capacityAbove[p.binding]
	mutate := p.runtime.mutate[p.binding]
	inspectInputs := p.runtime.inspectInputs
	consumeOriginal := p.runtime.consumeOriginal
	_, p.runtime.deadlineSeen = ctx.Deadline()
	p.runtime.mu.Unlock()
	if block {
		if onBlock != nil {
			onBlock()
		}
		<-ctx.Done()
		return document.EmbeddingResult{}, ctx.Err()
	}
	if inspectInputs != nil {
		inspectInputs(inputs)
	}
	if consumeOriginal {
		for _, input := range inputs {
			if input.Source == nil {
				continue
			}
			data, err := io.ReadAll(input.Source)
			_ = input.Source.Close()
			if err != nil || len(data) == 0 {
				return document.EmbeddingResult{}, embeddingPermanentError{}
			}
		}
	}
	if capacityAbove > 0 && len(inputs) > capacityAbove {
		return document.EmbeddingResult{}, embeddingCapacityError{}
	}
	if call <= len(failures) {
		return document.EmbeddingResult{}, failures[call-1]
	}
	result := document.EmbeddingResult{Vectors: make([]document.EmbeddingVector, len(inputs))}
	for i, input := range inputs {
		result.Vectors[i] = document.EmbeddingVector{Key: input.Key, Values: []float32{float32(i + 1), 2}}
	}
	if mutate != nil {
		result = mutate(result)
	}
	return result, nil
}

type embeddingWorkerFakeBlobs struct {
	block          bool
	onBlock        func()
	corruptReceipt bool
	writeErr       error
	deadlineSeen   bool
}

type embeddingRuntimeTestBlobs struct {
	data    []byte
	openErr error
	opens   int
}

func (blobs *embeddingRuntimeTestBlobs) OpenContext(_ context.Context, _ string) (io.ReadSeekCloser, error) {
	blobs.opens++
	if blobs.openErr != nil {
		return nil, blobs.openErr
	}
	return &embeddingRuntimeReadSeekCloser{Reader: bytes.NewReader(blobs.data)}, nil
}

type embeddingRuntimeReadSeekCloser struct{ *bytes.Reader }

func (*embeddingRuntimeReadSeekCloser) Close() error { return nil }

func (b *embeddingWorkerFakeBlobs) WithMutation(_ context.Context, fn func() error) error {
	return fn()
}
func (b *embeddingWorkerFakeBlobs) WriteDetailedContext(ctx context.Context, reader io.Reader) (blob.WriteReceipt, error) {
	_, b.deadlineSeen = ctx.Deadline()
	if b.block {
		if b.onBlock != nil {
			b.onBlock()
		}
		<-ctx.Done()
		return blob.WriteReceipt{}, ctx.Err()
	}
	data, err := io.ReadAll(reader)
	if err != nil {
		return blob.WriteReceipt{}, err
	}
	hash := workerHashBytes(data)
	if b.corruptReceipt {
		hash = workerHash("corrupt")
	}
	return blob.WriteReceipt{Hash: hash, Size: int64(len(data)), StoredSize: int64(len(data)), Encoding: packstore.LooseEncodingRaw, Created: true}, b.writeErr
}
func (b *embeddingWorkerFakeBlobs) sawDeadline() bool { return b.deadlineSeen }

type embeddingWorkerUpload struct {
	closed bool
	data   []byte
	offset int
}

func (u *embeddingWorkerUpload) Read(p []byte) (int, error) {
	if u.offset >= len(u.data) {
		return 0, io.EOF
	}
	n := copy(p, u.data[u.offset:])
	u.offset += n
	return n, nil
}
func (u *embeddingWorkerUpload) Close() error { u.closed = true; return nil }
func (u *embeddingWorkerUpload) Metadata() document.AuthorizedUploadMetadata {
	return document.AuthorizedUploadMetadata{Filename: "synthetic.pdf", MediaFamily: "pdf", MediaType: "application/pdf",
		ByteLength: int64(len(u.data)), SHA256: workerHashBytes(u.data), CapabilityRecordChecksum: workerHash("capability"),
		ProviderMetadataChecksum: workerHash("provider-metadata"), InputKind: document.RenditionInputOriginalFile}
}

type embeddingTransientError struct{ retryAfter time.Duration }

func (e embeddingTransientError) Error() string { return "synthetic transient" }

type embeddingPermanentError struct{}

func (embeddingPermanentError) Error() string { return "synthetic permanent" }

type embeddingTimeoutError struct{}

func (embeddingTimeoutError) Error() string   { return "synthetic timeout" }
func (embeddingTimeoutError) Timeout() bool   { return true }
func (embeddingTimeoutError) Temporary() bool { return true }

type embeddingCapacityError struct{}

func (embeddingCapacityError) Error() string { return "synthetic capacity" }

func headKey(work EmbeddingWork) string {
	return headKeyParts(work.ContentVersionID, work.Binding.Name, work.Binding.InputKind)
}
func headKeyParts(version, binding string, kind document.EmbeddingInputKind) string {
	return version + "\x00" + binding + "\x00" + string(kind)
}
func workerHash(value string) string { return workerHashBytes([]byte(value)) }
func workerHex(value string) string  { return workerHash(value) }

func embeddingWorkerDescriptor(tb testing.TB) document.EmbeddingDescriptor {
	tb.Helper()
	contract, err := document.NewModelInputContract(document.ModelInputContractConfig{Profile: document.ModelInputProfileCustom, CompatibilityID: "synthetic-space", Document: document.ModelInputEncoder{Mode: document.ModelInputModeText, Template: "document: {{content}}"}, Query: document.ModelInputEncoder{Mode: document.ModelInputModeText, Template: "query: {{content}}"}})
	require.NoError(tb, err)
	descriptor, err := document.NewEmbeddingDescriptor(document.EmbeddingDescriptor{ID: "synthetic", ContractVersion: document.EmbeddingProviderContractVersion, PolicyFingerprint: workerHash("policy"), TrustBoundary: document.EmbeddingTrustLocalProcess, Model: "synthetic", ModelRevision: "v1", Dimension: 2, Metric: document.VectorMetricCosine, Normalization: document.VectorNormalizationNone, ScalarEncoding: "float32", DocumentFormatter: "document/v1", QueryFormatter: "query/v1", InputKinds: []document.EmbeddingInputKind{document.EmbeddingInputOriginalFile, document.EmbeddingInputRenditionChunk}, CompatibilityID: "synthetic-space", SupportsTextQuery: true, ModelInput: contract, SupportedRequestModes: []document.ModelInputMode{document.ModelInputModeText}})
	require.NoError(tb, err)
	return descriptor
}

func embeddingWorkerProfile(tb testing.TB, descriptor document.EmbeddingDescriptor) store.ProcessingProfileRecord {
	tb.Helper()
	makeBinding := func(name string, kind document.EmbeddingInputKind) document.EmbeddingBindingV1 {
		binding := document.EmbeddingBindingV1{Activation: document.EmbeddingOptional, AuthorizationFingerprint: workerHash("auth"), CompatibilityID: descriptor.CompatibilityID, CredentialBinding: "credential:synthetic", Descriptor: document.ProviderDescriptorV1{ID: descriptor.ID, Fingerprint: descriptor.Fingerprint}, Dimensions: descriptor.Dimension, DisclosureFingerprint: workerHash("disclosure"), DocumentFormatter: descriptor.DocumentFormatter, InputKind: kind, MaxBatchItems: 8, MaxInputBytes: 1 << 20, MaxResponseBytes: 1 << 20, Metric: descriptor.Metric, ModelInput: descriptor.ModelInput, Model: descriptor.Model, Name: name, Normalization: descriptor.Normalization, QueryFormatter: descriptor.QueryFormatter, ScalarEncoding: descriptor.ScalarEncoding, TrustBoundary: string(descriptor.TrustBoundary)}
		if kind == document.EmbeddingInputRenditionChunk {
			binding.MaxInputTokens = 128
			binding.Chunk = &document.EmbeddingChunkPolicyV1{ContextFingerprint: workerHash("context"), Formatter: "synthetic/v1", MaxTokens: 128, OverlapTokens: 8, Tokenizer: "synthetic", TokenizerRevision: "v1", TruncationPolicy: document.TruncationPolicyReject}
		}
		return binding
	}
	profile := document.ProcessingProfileV1{ContractVersion: document.ProcessingProfileContractV1,
		Rendition: &document.RenditionBindingV1{AdapterContract: "synthetic/v1", AuthorizationFingerprint: workerHash("rendition-auth"),
			CredentialBinding: "credential:synthetic", DeploymentFingerprint: workerHash("deployment"),
			Descriptor:            document.ProviderDescriptorV1{ID: "synthetic-rendition", Fingerprint: workerHash("rendition-descriptor")},
			DisclosureFingerprint: workerHash("rendition-disclosure"), MaxDocumentBytes: 1 << 20, MaxResponseBytes: 1 << 20,
			MaxUnits: 100, Name: "synthetic", RequestedArtifacts: []document.EvidenceArtifactRole{document.EvidenceArtifactStructured},
			TrustBoundary: "local_process", UploadOptionsFingerprint: workerHash("upload-options")},
		EvidenceLexical: document.EvidenceLexicalPolicyV1{MaxDocumentChars: 10000, CompletenessFingerprint: workerHash("complete"), LexicalSegmenterFingerprint: workerHash("lexical"), MaxSegmentRunes: 1000, MaxUnitRunes: 1000, NormalizedEvidenceContract: document.NormalizedEvidenceContractV1, NormalizerFingerprint: workerHash("normalizer"), RenditionContract: document.RenditionContractV1, SanitizerFingerprint: workerHash("sanitizer"), SourceEvidenceContract: document.SourceEvidenceContractV1}, RetentionDisclosure: document.RetentionDisclosurePolicyV1{AttachmentPolicyFingerprint: workerHash("attachment"), ConsentFingerprint: workerHash("consent"), TrustBoundary: string(document.EmbeddingTrustLocalProcess)}, Retrieval: document.RetrievalPolicyV1{LexicalLimit: 10, VectorLimit: 10}, Embeddings: []document.EmbeddingBindingV1{makeBinding("chunk", document.EmbeddingInputRenditionChunk), makeBinding("direct", document.EmbeddingInputOriginalFile)}}
	canonical, fingerprints, err := document.CanonicalProfile(profile)
	require.NoError(tb, err)
	return store.ProcessingProfileRecord{Fingerprint: fingerprints.Profile, CanonicalProfile: canonical, EvidenceLexicalFingerprint: fingerprints.EvidenceLexical, RetentionDisclosureFingerprint: fingerprints.RetentionDisclosure, AttachmentPolicyFingerprint: profile.RetentionDisclosure.AttachmentPolicyFingerprint, ConsentFingerprint: profile.RetentionDisclosure.ConsentFingerprint, TrustBoundary: profile.RetentionDisclosure.TrustBoundary}
}

func jsonUnmarshalProfile(data []byte, profile *document.ProcessingProfileV1) error {
	return json.Unmarshal(data, profile)
}
func slicesSort(values []string) { slices.Sort(values) }
func receiptText(receipts []EmbeddingAttemptReceipt) string {
	var buffer bytes.Buffer
	for _, receipt := range receipts {
		buffer.WriteString(receipt.AttemptID)
		buffer.WriteString(receipt.ProviderFingerprint)
		buffer.WriteString(receipt.FailureCode)
	}
	return buffer.String()
}

func TestEmbeddingWorkerPublishesThroughRealCatalogAndBlobStore(t *testing.T) {
	t.Parallel()
	checkEmbeddingWorkerPublishesThroughRealCatalogAndBlobStore(t, newPublicationFixture)
}

func checkEmbeddingWorkerPublishesThroughRealCatalogAndBlobStore(t *testing.T, makeFixture publicationFixtureFactory) {
	t.Helper()
	for _, kind := range []document.EmbeddingInputKind{document.EmbeddingInputOriginalFile, document.EmbeddingInputRenditionChunk} {
		t.Run(string(kind), func(t *testing.T) {
			fixture, fake, worker, request := embeddingWorkerWithFixture(t, makeFixture, kind)
			generation := request.InputGeneration
			processed, err := worker.ScanOnce(t.Context())
			require.NoError(t, err)
			require.Equal(t, 1, processed)
			require.Positive(t, fake.runtime.calls())
			if kind == document.EmbeddingInputRenditionChunk {
				require.Greater(t, fake.runtime.calls(), 1)
			}
			var metadata bytes.Buffer
			require.NoError(t, fixture.catalog.ExportMetadata(t.Context(), &metadata))
			var heads int
			for line := range bytes.SplitSeq(metadata.Bytes(), []byte{'\n'}) {
				if len(line) == 0 {
					continue
				}
				var record struct {
					Type             string `json:"type"`
					ContentVersionID string `json:"content_version_id"`
					FencingToken     int64  `json:"fencing_token"`
				}
				require.NoError(t, json.Unmarshal(line, &record))
				if record.Type == "embedding_head" {
					heads++
					assert.Equal(t, generation.SourceVersionID, record.ContentVersionID)
					assert.Equal(t, int64(1), record.FencingToken)
				}
			}
			require.Equal(t, 1, heads)
			require.NoError(t, fixture.catalog.VerifyRenditionBlobBytes(t.Context(), fixture.blobs))
			providerCalls := fake.runtime.calls()
			processed, err = worker.ScanOnce(t.Context())
			require.NoError(t, err)
			require.Zero(t, processed, "published work must not be sent to the provider again")
			assert.Equal(t, providerCalls, fake.runtime.calls())
			var reused bytes.Buffer
			require.NoError(t, fixture.catalog.ExportMetadata(t.Context(), &reused))
			assert.Equal(t, metadata.Bytes(), reused.Bytes(), "reusing published inputs must leave their stored identities and vector references unchanged")
		})
	}
}

type embeddingIntegrationTokenizer struct{}

func (embeddingIntegrationTokenizer) Identity() document.TokenizerIdentity {
	return document.TokenizerIdentity{Name: "synthetic", Revision: "v1"}
}
func (embeddingIntegrationTokenizer) PrefixTokenCountsMonotonic() bool { return true }
func (embeddingIntegrationTokenizer) Tokenize(text string, limit int) ([]document.TokenBoundary, error) {
	runes := []rune(text)
	if len(runes) > limit {
		return nil, document.ErrTokenizerLimit
	}
	result := make([]document.TokenBoundary, len(runes))
	for index := range result {
		result[index] = document.TokenBoundary{Start: index, End: index + 1}
	}
	return result, nil
}

func newRealEmbeddingWorker(tb testing.TB, kind document.EmbeddingInputKind, additionalBindings ...string) (publicationFixture, *embeddingWorkerFixture, *EmbeddingWorker, store.EmbeddingJobRequest) {
	tb.Helper()
	return embeddingWorkerWithFixture(tb, newPublicationFixture, kind, additionalBindings...)
}

func embeddingWorkerWithFixture(tb testing.TB, makeFixture publicationFixtureFactory, kind document.EmbeddingInputKind, additionalBindings ...string) (publicationFixture, *embeddingWorkerFixture, *EmbeddingWorker, store.EmbeddingJobRequest) {
	tb.Helper()
	fixture, fake, worker, request, _ := embeddingWorkerWithDescriptorFixture(tb, makeFixture, kind, nil, additionalBindings...)
	return fixture, fake, worker, request
}

func embeddingWorkerWithDescriptorFixture(tb testing.TB, makeFixture publicationFixtureFactory, kind document.EmbeddingInputKind, descriptor *document.EmbeddingDescriptor, additionalBindings ...string) (publicationFixture, *embeddingWorkerFixture, *EmbeddingWorker, store.EmbeddingJobRequest, EmbeddingWorkerConfig) {
	tb.Helper()
	fixture := makeFixture(tb)
	fake := newEmbeddingWorkerFixture(tb)
	if descriptor != nil {
		fake.descriptor = *descriptor
		fake.profile = embeddingWorkerProfile(tb, *descriptor)
	}
	var portable, embeddingProfile document.ProcessingProfileV1
	require.NoError(tb, json.Unmarshal(fixture.profile.CanonicalProfile, &portable))
	require.NoError(tb, json.Unmarshal(fake.profile.CanonicalProfile, &embeddingProfile))
	if descriptor != nil {
		rendition := newWorkerProvider(tb).Descriptor()
		portable.Rendition.TrustBoundary = string(rendition.TrustBoundary)
		portable.Rendition.Descriptor = document.ProviderDescriptorV1{ID: rendition.ID, Fingerprint: rendition.Fingerprint}
	}
	var binding document.EmbeddingBindingV1
	for _, candidate := range embeddingProfile.Embeddings {
		if candidate.InputKind == kind {
			binding = candidate
		}
	}
	binding.MaxBatchItems = 1
	portable.Embeddings = []document.EmbeddingBindingV1{binding}
	for _, name := range additionalBindings {
		additional := binding
		additional.Name = name
		additional.CredentialBinding = "credential:" + name
		portable.Embeddings = append(portable.Embeddings, additional)
	}
	canonical, fingerprints, err := document.CanonicalProfile(portable)
	require.NoError(tb, err)
	fixture.profile.CanonicalProfile, fixture.profile.Fingerprint = canonical, fingerprints.Profile
	fixture.profile.RenditionRequestFingerprint = fingerprints.RenditionRequest
	fixture.profile.RetentionDisclosureFingerprint = fingerprints.RetentionDisclosure
	generation := store.EmbeddingInputGenerationRecord{
		ID: workerHash("integration-generation"), ProcessingProfileFingerprint: fixture.profile.Fingerprint,
		EvidenceFingerprint: workerHash("evidence"), TokenizerFingerprint: workerHash("tokenizer"),
		ChunkPolicyFingerprint: workerHash("chunk"), FormatterFingerprint: workerHash("formatter"),
		CreatedAt: metadataEmbeddingTime(time.Now()),
	}
	if kind == document.EmbeddingInputOriginalFile {
		data := mediatest.PNG(2, 2, color.White)
		receipt, err := fixture.blobs.WriteDetailedContext(tb.Context(), bytes.NewReader(data))
		require.NoError(tb, err)
		node, err := fixture.catalog.CreateFile(tb.Context(), fixture.catalog.RootID(), "synthetic.png", receipt.Hash, receipt.Size,
			"image/png", processingBlobPhysical(tb, receipt))
		require.NoError(tb, err)
		generation.SourceVersionID = node.CurrentVersionID
		generation.GenerationChecksum = receipt.Hash
		generation.Inputs = []store.EmbeddingInputReference{{ID: node.CurrentVersionID, RenderedChecksum: receipt.Hash}}
	} else {
		staged := fixture.stage(tb, publicationIDs{"b8", "58"}, strings.Repeat("synthetic chunk evidence ", 12), "Example")
		publisher, err := NewArtifactPublisher(fixture.catalog, fixture.blobs)
		require.NoError(tb, err)
		_, err = publisher.PublishRendition(tb.Context(), staged)
		require.NoError(tb, err)
		artifact := staged.Build.Artifacts[0]
		evidenceJSON, err := readExactEmbeddingBlob(tb.Context(), fixture.blobs, artifact.BlobHash, artifact.Size)
		require.NoError(tb, err)
		var evidence document.NormalizedEvidenceV1
		require.NoError(tb, json.Unmarshal(evidenceJSON, &evidence))
		evidence.Checksum = artifact.BlobHash
		policy, err := document.NewInputPolicy(binding, embeddingIntegrationTokenizer{}, fingerprints.EvidenceLexical, nil)
		require.NoError(tb, err)
		generated, err := document.BuildEmbeddingInputs(evidence, policy, document.GenerationLimits{
			MaxInputs: 100, MaxTotalContentTokens: 10000, MaxTotalRenderedTokens: 10000,
			MaxTotalContentBytes: 1 << 20, MaxTotalRenderedBytes: 1 << 20, MaxFittingWorkTokens: 100000, MaxFittingWorkBytes: 1 << 20,
		})
		require.NoError(tb, err)
		generation.GenerationJSON, err = document.MarshalEmbeddingInputGeneration(generated)
		require.NoError(tb, err)
		receipt, err := fixture.blobs.WriteDetailedContext(tb.Context(), bytes.NewReader(generation.GenerationJSON))
		require.NoError(tb, err)
		require.NoError(tb, fixture.catalog.RecordRenditionBlob(tb.Context(), receipt.Hash, receipt.Size, processingBlobPhysical(tb, receipt)))
		generation.SourceVersionID, generation.AttachmentID = fixture.versionID, staged.Attachment.ID
		generation.ID = workerHash("embedding-generation-attachment/v1\x00" + generated.Checksum + "\x00" + generation.AttachmentID)
		generation.GenerationBlobHash, generation.GenerationEncodedSize = receipt.Hash, receipt.Size
		generation.GenerationChecksum, generation.EvidenceFingerprint = generated.Checksum, generated.EvidenceChecksum
		generation.TokenizerFingerprint = workerHash(binding.Chunk.Tokenizer + "\x00" + binding.Chunk.TokenizerRevision)
		generation.ChunkPolicyFingerprint, generation.FormatterFingerprint = generated.PolicyFingerprint, workerHash(binding.Chunk.Formatter)
		generation.EvidenceJSON = evidenceJSON
		for _, input := range generated.Inputs {
			generation.Inputs = append(generation.Inputs, store.EmbeddingInputReference{ID: input.Key, RenderedChecksum: input.Checksum})
		}
	}
	consent := store.ProviderOperationAuthorizationRequest{Principal: "operator:integration", Scope: "embedding:integration",
		ProfileFingerprint: fixture.profile.Fingerprint, DisclosureFingerprint: binding.DisclosureFingerprint,
		InputClasses: []string{string(kind)}, RetainedArtifactClasses: []string{"embedding_vector_set"},
	}
	// Enqueue installs the profile before checking consent. Register it through
	// the existing source-authority path for direct input, which has no rendition.
	if kind == document.EmbeddingInputOriginalFile {
		staged := fixture.stage(tb, publicationIDs{"b9", "59"}, "synthetic evidence", "Example")
		publisher, err := NewArtifactPublisher(fixture.catalog, fixture.blobs)
		require.NoError(tb, err)
		_, err = publisher.PublishRendition(tb.Context(), staged)
		require.NoError(tb, err)
	}
	_, err = fixture.catalog.GrantConsent(tb.Context(), store.ProcessingConsentGrantRequest{
		Principal: consent.Principal, Scope: consent.Scope, ProfileFingerprint: consent.ProfileFingerprint,
		DisclosureFingerprint: consent.DisclosureFingerprint, InputClasses: consent.InputClasses, RetainedArtifactClasses: consent.RetainedArtifactClasses,
	})
	require.NoError(tb, err)
	request := store.EmbeddingJobRequest{
		ContentVersionID: generation.SourceVersionID, Profile: fixture.profile, BindingID: binding.Name,
		Descriptor: fake.descriptor, InputGeneration: generation, Authorization: consent,
	}
	if descriptor == nil {
		_, err = fixture.catalog.EnqueueEmbeddingJob(tb.Context(), request)
		require.NoError(tb, err)
	}
	runtime, err := NewProviderEmbeddingRuntime(&embeddingWorkerProvider{runtime: fake.runtime, binding: binding.Name, descriptor: fake.descriptor}, fixture.blobs, tb.TempDir(), fake.runtime.Classify)
	require.NoError(tb, err)
	config := EmbeddingWorkerConfig{Catalog: fixture.catalog, Authority: fixture.catalog,
		Blobs: fixture.blobs, GenerationBlobs: fixture.blobs, Runtime: runtime, Gate: newTestOperationGate(), Owner: "integration-worker",
		LeaseDuration: 3 * time.Second, IdleDelay: time.Millisecond, RetryLimit: 3, MaxRetryDelay: time.Second,
		AttemptLifetime: time.Minute, MaxRows: 100, MaxDimensions: 8, MaxVectorBlobBytes: 1 << 20,
		DescriptorFingerprints: []string{fake.descriptor.Fingerprint},
	}
	worker, err := NewEmbeddingWorker(config)
	require.NoError(tb, err)
	return fixture, fake, worker, request, config
}

func TestEmbeddingWorkerReleasesMaintenanceGateDuringProviderCall(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		fixture := newEmbeddingWorkerFixture(t)
		fixture.catalog.enqueue(fixture.work("maintenance", document.EmbeddingInputRenditionChunk, "semantic"))
		started := make(chan struct{})
		fixture.runtime.block = true
		fixture.runtime.onBlock = func() { close(started) }
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		worker := fixture.worker(t)
		go func() { _, err := worker.ScanOnce(ctx); done <- err }()
		<-started
		maintenanceCtx, stop := context.WithTimeout(t.Context(), time.Second)
		defer stop()
		err := fixture.gate.MaintainContext(maintenanceCtx, func() error { return nil })
		cancel()
		require.ErrorIs(t, <-done, context.Canceled)
		require.NoError(t, err, "maintenance must finish while the provider is still running")
	})
}

type observedEmbeddingCatalog struct {
	*store.Store

	afterAuthorize func()
}

func (catalog *observedEmbeddingCatalog) BeginEmbeddingProviderEgress(ctx context.Context, claim EmbeddingWorkClaim, work EmbeddingWork, prior *store.ProviderOperationAuthorization, at time.Time) (store.ProviderOperationAuthorization, *store.ProviderEgressFence, error) {
	auth, fence, err := catalog.Store.BeginEmbeddingProviderEgress(ctx, claim, work, prior, at)
	if err == nil && catalog.afterAuthorize != nil {
		catalog.afterAuthorize()
	}
	return auth, fence, err
}

func TestEmbeddingWorkerFencesConsentThroughProviderCall(t *testing.T) {
	t.Parallel()
	checkEmbeddingWorkerFencesConsentThroughProviderCall(t, newPublicationFixture)
}

func checkEmbeddingWorkerFencesConsentThroughProviderCall(t *testing.T, makeFixture publicationFixtureFactory) {
	t.Helper()
	// The fence's waiters block on channels, so synctest.Wait returns while a
	// revocation waits for the provider call.
	synctest.Test(t, func(t *testing.T) {
		fixture, fake, worker, request := embeddingWorkerWithFixture(t, makeFixture, document.EmbeddingInputOriginalFile)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		authorized, proceed, started := make(chan struct{}), make(chan struct{}), make(chan struct{})
		fake.runtime.block = true
		fake.runtime.onBlock = func() { close(started) }
		worker.catalog = &observedEmbeddingCatalog{Store: fixture.catalog, afterAuthorize: func() {
			close(authorized)
			select {
			case <-proceed:
			case <-ctx.Done():
			}
		}}
		done := make(chan error, 1)
		go func() { _, err := worker.ScanOnce(ctx); done <- err }()
		<-authorized
		revoked := make(chan error, 1)
		go func() {
			_, err := fixture.catalog.RevokeConsent(t.Context(), store.ProcessingConsentRevocationRequest{Principal: request.Authorization.Principal, Scope: request.Authorization.Scope})
			revoked <- err
		}()
		synctest.Wait()
		requireStillWaiting(t, revoked, "revocation crossed authorized provider boundary")
		close(proceed)
		<-started
		synctest.Wait()
		requireStillWaiting(t, revoked, "revocation crossed active provider call")
		cancel()
		require.ErrorIs(t, <-done, context.Canceled)
		require.NoError(t, <-revoked)
	})
}

func TestEmbeddingWorkerRejectsConsentRevokedBeforeProviderCall(t *testing.T) {
	t.Parallel()
	checkEmbeddingWorkerRejectsConsentRevokedBeforeProviderCall(t, newPublicationFixture)
}

func checkEmbeddingWorkerRejectsConsentRevokedBeforeProviderCall(t *testing.T, makeFixture publicationFixtureFactory) {
	t.Helper()
	fixture, fake, worker, request := embeddingWorkerWithFixture(t, makeFixture, document.EmbeddingInputOriginalFile)
	_, err := fixture.catalog.RevokeConsent(t.Context(), store.ProcessingConsentRevocationRequest{Principal: request.Authorization.Principal, Scope: request.Authorization.Scope})
	require.NoError(t, err)
	_, err = worker.ScanOnce(t.Context())
	require.NoError(t, err)
	require.Zero(t, fake.runtime.calls())
}

type afterEmbeddingPrepare struct {
	EmbeddingRuntime

	after func() error
}

func (runtime afterEmbeddingPrepare) Prepare(ctx context.Context, work EmbeddingWork) (EmbeddingExecution, error) {
	execution, err := runtime.EmbeddingRuntime.Prepare(ctx, work)
	if err != nil {
		return execution, err
	}
	return execution, runtime.after()
}

func TestEmbeddingWorkerTargetReportsSourceFence(t *testing.T) {
	t.Parallel()
	checkEmbeddingWorkerTargetReportsSourceFence(t, newPublicationFixture)
}

func checkEmbeddingWorkerTargetReportsSourceFence(t *testing.T, makeFixture publicationFixtureFactory) {
	t.Helper()
	fixture, fake, worker, request := embeddingWorkerWithFixture(t, makeFixture, document.EmbeddingInputOriginalFile)
	version, err := fixture.catalog.ContentVersionByID(t.Context(), request.ContentVersionID)
	require.NoError(t, err)
	node, err := fixture.catalog.NodeByID(t.Context(), version.NodeID)
	require.NoError(t, err)
	worker.runtime = afterEmbeddingPrepare{EmbeddingRuntime: worker.runtime, after: func() error {
		_, _, err := fixture.catalog.Trash(t.Context(), node.ID, node.Revision)
		return err
	}}
	job, err := fixture.catalog.EnqueueEmbeddingJob(t.Context(), request)
	require.NoError(t, err)
	processed, err := worker.RunJob(t.Context(), job.ID)
	require.True(t, processed)
	require.ErrorIs(t, err, ErrEmbeddingWorkFenced)
	status, err := fixture.catalog.EmbeddingJobByID(t.Context(), job.ID)
	require.NoError(t, err)
	require.Equal(t, "abandoned", status.State)
	require.Zero(t, fake.runtime.calls())
}

func TestEmbeddingWorkerAbandonsReplacedRendition(t *testing.T) {
	t.Parallel()
	checkEmbeddingWorkerAbandonsReplacedRendition(t, newPublicationFixture)
}

func checkEmbeddingWorkerAbandonsReplacedRendition(t *testing.T, makeFixture publicationFixtureFactory) {
	t.Helper()
	for _, duringProvider := range []bool{false, true} {
		t.Run(fmt.Sprintf("during-provider=%t", duringProvider), func(t *testing.T) {
			fixture, fake, worker, request := embeddingWorkerWithFixture(t, makeFixture, document.EmbeddingInputRenditionChunk)
			staged := fixture.stage(t, publicationIDs{"ba", "5a"}, "replacement evidence", "Example")
			// A distinct captured-artifact policy permits a new immutable build for
			// the same source and processing profile.
			staged.Build.CapturedArtifactPolicy = []byte(`{"roles":[{"max_count":2,"min_count":1,"role":"normalized_evidence"},{"max_count":1,"min_count":1,"role":"sanitized_markdown"}],"version":1}`)
			staged.Build.CapturedArtifactPolicyFingerprint = workerHashBytes(staged.Build.CapturedArtifactPolicy)
			publisher, err := NewArtifactPublisher(fixture.catalog, fixture.blobs)
			require.NoError(t, err)
			publications := 0
			publish := func() error {
				_, err := publisher.PublishRendition(t.Context(), staged)
				require.NoError(t, err)
				publications++
				return err
			}
			if duringProvider {
				fake.runtime.mutate[request.BindingID] = func(document.EmbeddingResult) document.EmbeddingResult {
					require.NoError(t, publish())
					return document.EmbeddingResult{}
				}
			} else {
				worker.runtime = afterEmbeddingPrepare{EmbeddingRuntime: worker.runtime, after: publish}
			}

			processed, err := worker.ScanOnce(t.Context())
			require.NoError(t, err)
			require.Equal(t, 1, processed)
			require.Equal(t, 1, publications)
			if duringProvider {
				require.Equal(t, 1, fake.runtime.calls())
			} else {
				require.Zero(t, fake.runtime.calls())
			}
			_, _, claimed, err := fixture.catalog.ClaimNextEmbeddingWork(t.Context(), "next-worker", time.Now().Add(time.Hour), time.Minute, worker.descriptorFingerprints)
			require.NoError(t, err)
			require.False(t, claimed, "abandoned work must not remain running until lease expiry")
			var metadata bytes.Buffer
			require.NoError(t, fixture.catalog.ExportMetadata(t.Context(), &metadata))
			for line := range bytes.SplitSeq(metadata.Bytes(), []byte{'\n'}) {
				if len(line) == 0 {
					continue
				}
				var record struct {
					Type string `json:"type"`
				}
				require.NoError(t, json.Unmarshal(line, &record))
				require.NotEqual(t, "embedding_failure", record.Type, "stale work cannot publish a failure against its replacement")
			}
		})
	}
}

func (c *embeddingWorkerFakeCatalog) AbandonEmbeddingWork(context.Context, EmbeddingWorkClaim, time.Time) error {
	return nil
}

func (c *embeddingWorkerFakeCatalog) ReleaseEmbeddingWork(context.Context, EmbeddingWorkClaim, time.Time) error {
	return nil
}

func TestEmbeddingWorkerOutageDoesNotDelayAnotherProvider(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		failure error
		calls   int
	}{
		{"transient", embeddingTransientError{}, 3},
		{"timeout", embeddingTimeoutError{}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			checkEmbeddingWorkerOutageDoesNotDelayAnotherProvider(t, tc.failure, tc.calls)
		})
	}
}

func checkEmbeddingWorkerOutageDoesNotDelayAnotherProvider(t *testing.T, failure error, calls int) {
	t.Helper()
	fixture := newEmbeddingWorkerFixture(t)
	var down []EmbeddingWork
	for i := range 30 {
		down = append(down, fixture.work(fmt.Sprintf("outage-%d", i), document.EmbeddingInputRenditionChunk, "down"))
	}
	healthy := fixture.work("healthy", document.EmbeddingInputRenditionChunk, "healthy")
	descriptor := fixture.descriptor
	descriptor.ID = "synthetic.other-embedding"
	descriptor, err := document.NewEmbeddingDescriptor(descriptor)
	require.NoError(t, err)
	healthy.Descriptor = descriptor
	healthy = mutateEmbeddingWorkerBinding(t, healthy, func(binding *document.EmbeddingBindingV1) {
		binding.Descriptor.ID = descriptor.ID
		binding.Descriptor.Fingerprint = descriptor.Fingerprint
	})
	fixture.catalog.enqueue(down...)
	fixture.catalog.enqueue(healthy)
	fixture.runtime.failures["down"] = make([]error, 90)
	for i := range fixture.runtime.failures["down"] {
		fixture.runtime.failures["down"][i] = failure
	}
	fixture.runtime.inspectInputs = func(inputs []document.EmbeddingInput) {
		if inputs[0].Key != healthy.Inputs[0].Key {
			fixture.now = fixture.now.Add(10 * time.Second)
		}
	}
	worker := fixture.worker(t)
	worker.descriptorFingerprints = append(worker.descriptorFingerprints, descriptor.Fingerprint)
	started := fixture.now
	_, err = worker.ScanOnce(t.Context())
	require.NoError(t, err)
	require.Contains(t, fixture.catalog.heads, headKey(healthy))
	require.Less(t, fixture.now.Sub(started), 10*time.Minute)
	require.Equal(t, calls, fixture.runtime.callCount("down"), "one probe must hold the failed provider")
	require.Len(t, fixture.catalog.queue, 29)
	fixture.now = fixture.now.Add(time.Minute)
	fixture.runtime.failures["down"] = nil
	_, err = worker.ScanOnce(t.Context())
	require.NoError(t, err)
	require.Empty(t, fixture.catalog.queue, "the hold ends after the provider recovers")
}

func TestEmbeddingWorkerReleasesMaintenanceGateDuringRetryDelay(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		fixture := newEmbeddingWorkerFixture(t)
		work := fixture.work("retry-maintenance", document.EmbeddingInputRenditionChunk, "semantic")
		fixture.catalog.enqueue(work)
		fixture.runtime.failures[work.Binding.Name] = []error{embeddingTransientError{}}
		worker := fixture.worker(t)
		worker.wait = func(ctx context.Context, _ time.Duration) error {
			maintenanceCtx, cancel := context.WithTimeout(ctx, time.Second)
			defer cancel()
			return fixture.gate.MaintainContext(maintenanceCtx, func() error { return nil })
		}
		processed, err := worker.ScanOnce(t.Context())
		require.NoError(t, err)
		require.Equal(t, 1, processed)
		require.Equal(t, 2, fixture.runtime.calls())
		require.Contains(t, fixture.catalog.heads, headKey(work))
	})
}

func TestEmbeddingWorkerRetriesTimedOutAttemptAndPublishesSibling(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		// Keep SQLite's pool goroutines and cleanup in the same synctest bubble.
		fixture, fake, worker, request := newRealEmbeddingWorker(t, document.EmbeddingInputOriginalFile)
		worker.attemptLifetime = 3 * time.Second
		// Only the first provider call waits for its attempt deadline.
		fake.runtime.block = true
		fake.runtime.onBlock = func() {
			fake.runtime.mu.Lock()
			fake.runtime.block = false
			fake.runtime.mu.Unlock()
			// The first attempt already owns its deadline; later claims need a full budget.
			worker.attemptLifetime = time.Minute
		}
		data := mediatest.PNG(3, 3, color.Black)
		receipt, err := fixture.blobs.WriteDetailedContext(t.Context(), bytes.NewReader(data))
		require.NoError(t, err)
		node, err := fixture.catalog.CreateFile(t.Context(), fixture.catalog.RootID(), "sibling.png", receipt.Hash, receipt.Size, "image/png", processingBlobPhysical(t, receipt))
		require.NoError(t, err)
		sibling := request
		sibling.ContentVersionID = node.CurrentVersionID
		sibling.InputGeneration.ID = workerHash("sibling-generation")
		sibling.InputGeneration.SourceVersionID = node.CurrentVersionID
		sibling.InputGeneration.GenerationChecksum = receipt.Hash
		sibling.InputGeneration.Inputs = []store.EmbeddingInputReference{{ID: node.CurrentVersionID, RenderedChecksum: receipt.Hash}}
		// Give the sibling a later queue timestamp so the original attempt times out.
		time.Sleep(time.Second)
		_, err = fixture.catalog.EnqueueEmbeddingJob(t.Context(), sibling)
		require.NoError(t, err)
		// A healthy sibling may take longer than the injected timeout.
		fake.runtime.inspectInputs = func([]document.EmbeddingInput) { time.Sleep(4 * time.Second) }
		processed, err := worker.ScanOnce(t.Context())
		require.NoError(t, err)
		require.Equal(t, 2, processed)
		require.NoError(t, t.Context().Err())
		require.Equal(t, 2, fake.runtime.calls())
		var metadata bytes.Buffer
		require.NoError(t, fixture.catalog.ExportMetadata(t.Context(), &metadata))
		var published []string
		for line := range bytes.SplitSeq(metadata.Bytes(), []byte{'\n'}) {
			if len(line) == 0 {
				continue
			}
			var record struct {
				Type             string `json:"type"`
				ContentVersionID string `json:"content_version_id"`
			}
			require.NoError(t, json.Unmarshal(line, &record))
			if record.Type == "embedding_head" {
				published = append(published, record.ContentVersionID)
			}
		}
		require.Equal(t, []string{node.CurrentVersionID}, published)
		processed, err = worker.ScanOnce(t.Context())
		require.NoError(t, err)
		require.Zero(t, processed, "timed-out work must wait for its retry delay")
		claim, retry, found, err := fixture.catalog.ClaimNextEmbeddingWork(t.Context(), "retry-worker", time.Now().Add(2*time.Minute), time.Minute, worker.descriptorFingerprints)
		require.NoError(t, err)
		require.True(t, found)
		require.Equal(t, request.ContentVersionID, retry.ContentVersionID)
		require.Equal(t, int64(2), claim.Epoch)
	})
}

func TestEmbeddingWorkerRetriesProviderOutageUntilItRecovers(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		// Keep SQLite's pool goroutines and cleanup in the same synctest bubble.
		fixture, fake, worker, request := newRealEmbeddingWorker(t, document.EmbeddingInputOriginalFile)
		worker.idleDelay = 5 * time.Second
		fake.runtime.failures[request.BindingID] = []error{
			embeddingTransientError{}, embeddingTransientError{}, embeddingTransientError{},
			embeddingTransientError{}, embeddingTransientError{}, embeddingTransientError{},
			embeddingTransientError{}, embeddingTransientError{}, embeddingTransientError{},
		}
		ctx, cancel := context.WithCancel(t.Context())
		supervisor := jobs.New(ctx, slog.New(slog.DiscardHandler))
		t.Cleanup(func() {
			cancel()
			require.NoError(t, supervisor.Shutdown(context.WithoutCancel(t.Context())))
		})
		require.NoError(t, supervisor.StartWorker("embedding", worker.Run))

		time.Sleep(2*time.Minute + 10*time.Second)
		synctest.Wait()
		snapshot := supervisor.Snapshot()[0]
		require.Equal(t, "Waiting on the embedding provider; retrying automatically.", snapshot.ErrorSummary)
		// It indexes once the provider answers, with no user action.
		time.Sleep(10 * time.Minute)
		synctest.Wait()
		status, err := fixture.catalog.EmbeddingJobsForVersionProfile(t.Context(), request.ContentVersionID, request.Profile.Fingerprint)
		require.NoError(t, err)
		require.Equal(t, "completed", status[0].State)
		snapshot = supervisor.Snapshot()[0]
		require.Empty(t, snapshot.ErrorSummary)
		require.Empty(t, snapshot.Error)
	})
}

type afterEmbeddingStageAuthority struct {
	embeddingWorkerAuthority

	after func()
}

func (a afterEmbeddingStageAuthority) StageEmbeddingSetWithLease(ctx context.Context, record store.EmbeddingSetRecord, rootID string, token int64, at time.Time) error {
	if err := a.embeddingWorkerAuthority.StageEmbeddingSetWithLease(ctx, record, rootID, token, at); err != nil {
		return err
	}
	a.after()
	return nil
}
func TestEmbeddingWorkerRecoversConsentRevokedBeforePublication(t *testing.T) {
	t.Parallel()
	checkEmbeddingWorkerRecoversConsentRevokedBeforePublication(t, newPublicationFixture)
}

func checkEmbeddingWorkerRecoversConsentRevokedBeforePublication(t *testing.T, makeFixture publicationFixtureFactory) {
	t.Helper()
	for _, revoke := range []bool{false, true} {
		t.Run(strconv.FormatBool(revoke), func(t *testing.T) {
			fixture, _, worker, request := embeddingWorkerWithFixture(t, makeFixture, document.EmbeddingInputOriginalFile)
			worker.authority = afterEmbeddingStageAuthority{embeddingWorkerAuthority: worker.authority, after: func() {
				if revoke {
					_, err := fixture.catalog.RevokeConsent(t.Context(), store.ProcessingConsentRevocationRequest{Principal: request.Authorization.Principal, Scope: request.Authorization.Scope})
					require.NoError(t, err)
				}
			}}
			n, err := worker.ScanOnce(t.Context())
			require.NoError(t, err)
			require.Equal(t, 1, n)
			var metadata bytes.Buffer
			require.NoError(t, fixture.catalog.ExportMetadata(t.Context(), &metadata))
			code := ""
			for line := range bytes.SplitSeq(metadata.Bytes(), []byte{'\n'}) {
				if len(line) == 0 {
					continue
				}
				var record struct {
					Type string `json:"type"`
					Code string `json:"failure_code"`
				}
				require.NoError(t, json.Unmarshal(line, &record))
				if record.Type == "embedding_failure" {
					code = record.Code
				}
			}
			if !revoke {
				require.Empty(t, code)
				return
			}
			require.Equal(t, "authorization", code)
			auth := request.Authorization
			_, err = fixture.catalog.GrantConsent(t.Context(), store.ProcessingConsentGrantRequest{Principal: auth.Principal, Scope: auth.Scope, ProfileFingerprint: auth.ProfileFingerprint, DisclosureFingerprint: auth.DisclosureFingerprint, InputClasses: auth.InputClasses, RetainedArtifactClasses: auth.RetainedArtifactClasses})
			require.NoError(t, err)
			_, err = fixture.catalog.EnqueueEmbeddingJob(t.Context(), request)
			require.NoError(t, err)
			worker.authority = fixture.catalog
			n, err = worker.ScanOnce(t.Context())
			require.NoError(t, err)
			require.Equal(t, 1, n)
			metadata.Reset()
			require.NoError(t, fixture.catalog.ExportMetadata(t.Context(), &metadata))
			require.Contains(t, metadata.String(), `"type":"embedding_head"`)
			require.NotContains(t, metadata.String(), `"type":"embedding_failure"`)
		})
	}
}

// Inject errors at the worker/store boundary while retaining real claim state.
type unavailableEmbeddingStore struct {
	*store.Store

	validateErr, renewErr, releaseErr error
	beforeClaim                       func()
	publishFailures                   int
	failedReleaseID                   string
}

type delayedFailedEmbeddingStore struct {
	*store.Store

	afterFail func()
}

func (s *delayedFailedEmbeddingStore) FailEmbeddingWork(ctx context.Context, claim EmbeddingWorkClaim, work EmbeddingWork, code store.EmbeddingFailureCode, receipt EmbeddingAttemptReceipt, at time.Time) error {
	err := s.Store.FailEmbeddingWork(ctx, claim, work, code, receipt, at)
	s.afterFail()
	return err
}

func TestEmbeddingWorkerHeldFailureDoesNotFenceRun(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		fixture, fake, worker, request := embeddingWorkerWithFixture(t, newPublicationFixture, document.EmbeddingInputOriginalFile)
		job, err := fixture.catalog.EnqueueEmbeddingJob(t.Context(), request)
		require.NoError(t, err)
		worker.leaseDuration = 3 * time.Second
		worker.catalog = &delayedFailedEmbeddingStore{Store: fixture.catalog, afterFail: func() {
			// Allow a lease renewal to run after the terminal write and before it returns.
			time.Sleep(2 * time.Second)
		}}
		worker.gate = newTestOperationGate()
		worker.holds.hold(embeddingCredential{Provider: fake.descriptor.ID, Binding: "credential:synthetic"}, worker.clock().Add(time.Hour))
		processed, err := worker.RunJob(t.Context(), job.ID)
		require.True(t, processed)
		require.NoError(t, err)
		status, err := fixture.catalog.EmbeddingJobByID(t.Context(), job.ID)
		require.NoError(t, err)
		require.Equal(t, "failed", status.State)
		require.Equal(t, store.EmbeddingFailureAuthorization, status.FailureCode)
	})
}

func (s *unavailableEmbeddingStore) ClaimEmbeddingWork(ctx context.Context, jobID, owner string, at time.Time,
	lease time.Duration, fingerprints []string,
) (EmbeddingWorkClaim, EmbeddingWork, bool, error) {
	if s.beforeClaim != nil {
		s.beforeClaim()
	}
	return s.Store.ClaimEmbeddingWork(ctx, jobID, owner, at, lease, fingerprints)
}

func (s *unavailableEmbeddingStore) ValidateEmbeddingWork(ctx context.Context, claim EmbeddingWorkClaim, work EmbeddingWork, at time.Time) error {
	if s.validateErr != nil {
		err := s.validateErr
		s.validateErr = nil
		return err
	}
	return s.Store.ValidateEmbeddingWork(ctx, claim, work, at)
}
func (s *unavailableEmbeddingStore) RenewEmbeddingWork(ctx context.Context, claim EmbeddingWorkClaim, at time.Time, lease time.Duration) (EmbeddingWorkClaim, error) {
	if s.renewErr != nil {
		return claim, s.renewErr
	}
	return s.Store.RenewEmbeddingWork(ctx, claim, at, lease)
}

func (s *unavailableEmbeddingStore) ReleaseEmbeddingWork(ctx context.Context, claim EmbeddingWorkClaim, at time.Time) error {
	if s.releaseErr != nil {
		s.failedReleaseID = claim.AttemptID
		return s.releaseErr
	}
	return s.Store.ReleaseEmbeddingWork(ctx, claim, at)
}

func (s *unavailableEmbeddingStore) PublishEmbeddingWork(ctx context.Context, claim EmbeddingWorkClaim, work EmbeddingWork,
	head store.EmbeddingHeadRecord, prior store.ProviderOperationAuthorization, receipt EmbeddingAttemptReceipt, at time.Time) error {
	if s.publishFailures > 0 {
		s.publishFailures--
		return errors.New("synthetic storage outage")
	}
	return s.Store.PublishEmbeddingWork(ctx, claim, work, head, prior, receipt, at)
}

func TestEmbeddingWorkerCancellationDuringClaimPreservesQueuedWork(t *testing.T) {
	t.Parallel()
	checkEmbeddingWorkerCancellationDuringClaimPreservesQueuedWork(t, newPublicationFixture)
}

func checkEmbeddingWorkerCancellationDuringClaimPreservesQueuedWork(t *testing.T, makeFixture publicationFixtureFactory) {
	t.Helper()
	fixture, _, worker, request := embeddingWorkerWithFixture(t, makeFixture, document.EmbeddingInputOriginalFile)
	job, err := fixture.catalog.EnqueueEmbeddingJob(t.Context(), request)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	worker.catalog = &unavailableEmbeddingStore{Store: fixture.catalog, beforeClaim: cancel}
	processed, err := worker.RunJob(ctx, job.ID)
	require.False(t, processed)
	require.ErrorIs(t, err, context.Canceled)
	worker.catalog = fixture.catalog
	processed, err = worker.RunJob(t.Context(), job.ID)
	require.NoError(t, err)
	require.True(t, processed, "cancellation must leave the intent ready for the next worker")
}

func TestEmbeddingWorkerReportsCancellationAndCleanupFailure(t *testing.T) {
	t.Parallel()
	checkEmbeddingWorkerReportsCancellationAndCleanupFailure(t, newPublicationFixture)
}

func checkEmbeddingWorkerReportsCancellationAndCleanupFailure(t *testing.T, makeFixture publicationFixtureFactory) {
	t.Helper()
	for _, test := range []struct{ targeted, cleanupFails bool }{
		{false, false}, {false, true}, {true, false}, {true, true},
	} {
		t.Run(fmt.Sprintf("targeted=%t/cleanup-fails=%t", test.targeted, test.cleanupFails), func(t *testing.T) {
			fixture, fake, worker, request := embeddingWorkerWithFixture(t, makeFixture, document.EmbeddingInputOriginalFile)
			catalog := &unavailableEmbeddingStore{Store: fixture.catalog}
			if test.cleanupFails {
				catalog.releaseErr = errors.New("synthetic storage outage")
			}
			worker.catalog = catalog
			job, err := fixture.catalog.EnqueueEmbeddingJob(t.Context(), request)
			require.NoError(t, err)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			fake.runtime.mutate[request.BindingID] = func(result document.EmbeddingResult) document.EmbeddingResult {
				cancel()
				return result
			}
			if test.targeted {
				_, err = worker.RunJob(ctx, job.ID)
			} else {
				err = worker.Run(ctx)
			}
			if test.cleanupFails {
				require.ErrorIs(t, err, ErrEmbeddingPersistence)
				require.NotErrorIs(t, err, context.Canceled, "cleanup failure must not look like normal shutdown")
			} else {
				require.ErrorIs(t, err, context.Canceled)
			}
		})
	}
}

func TestEmbeddingWorkerStorageErrorsLeaveClaimsRecoverable(t *testing.T) {
	t.Parallel()
	checkEmbeddingWorkerStorageErrorsLeaveClaimsRecoverable(t, newPublicationFixture)
}

func checkEmbeddingWorkerStorageErrorsLeaveClaimsRecoverable(t *testing.T, makeFixture publicationFixtureFactory) {
	t.Helper()
	for _, phase := range []string{"validation", "renewal"} {
		t.Run(phase, func(t *testing.T) {
			fixture, fake, worker, _ := embeddingWorkerWithFixture(t, makeFixture, document.EmbeddingInputOriginalFile)
			catalog := &unavailableEmbeddingStore{Store: fixture.catalog}
			unavailable := errors.New("synthetic storage outage")
			switch phase {
			case "validation":
				catalog.validateErr = unavailable
			case "renewal":
				catalog.renewErr = unavailable
				fake.runtime.block = true
			}
			worker.catalog, worker.authority = catalog, catalog
			_, err := worker.ScanOnce(t.Context())
			require.ErrorIs(t, err, ErrEmbeddingPersistence)
			require.NotErrorIs(t, err, ErrEmbeddingWorkFenced)
			var metadata bytes.Buffer
			require.NoError(t, fixture.catalog.ExportMetadata(t.Context(), &metadata))
			require.NotContains(t, metadata.String(), `"type":"embedding_failure"`)
			worker.catalog, worker.authority = fixture.catalog, fixture.catalog
			fake.runtime.block = false
			now := time.Now().Add(time.Minute)
			worker.clock = func() time.Time { return now }
			processed, err := worker.ScanOnce(t.Context())
			require.NoError(t, err)
			require.Equal(t, 1, processed, "storage errors must not abandon the job")
			metadata.Reset()
			require.NoError(t, fixture.catalog.ExportMetadata(t.Context(), &metadata))
			require.Contains(t, metadata.String(), `"type":"embedding_head"`)
		})
	}
}
func TestEmbeddingWorkerRecoversStorageRetries(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		fixture := newEmbeddingWorkerFixture(t)
		work := fixture.work("catalog-recovery", document.EmbeddingInputRenditionChunk, "receipt")
		fixture.catalog.enqueue(work)
		worker := fixture.worker(t)
		worker.retryBaseDelay, worker.idleDelay, worker.maxRetryDelay = time.Second, time.Second, 30*time.Second
		calls := 0
		fixture.catalog.reconcileError = func() error {
			calls++
			if calls <= 6 || calls == 8 {
				return errors.New("synthetic catalog outage")
			}
			return nil
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		supervisor := jobs.New(ctx, slog.New(slog.DiscardHandler))
		var delays []time.Duration
		var snapshots []jobs.Snapshot
		worker.wait = func(ctx context.Context, delay time.Duration) error {
			delays = append(delays, delay)
			snapshots = append(snapshots, supervisor.Snapshot()[0])
			if len(delays) == 7 {
				// Bump the revision so reconciliation runs again after recovery.
				fixture.catalog.enqueue()
				fixture.now = fixture.now.Add(time.Minute)
			}
			if len(delays) == 8 {
				cancel()
				return jobs.Wait(ctx, delay)
			}
			return nil
		}
		require.NoError(t, supervisor.Start("process:embeddings", worker.Run))
		synctest.Wait()
		require.NoError(t, supervisor.Shutdown(context.WithoutCancel(t.Context())))
		require.Equal(t, []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 30 * time.Second, time.Second, time.Second}, delays)
		for _, index := range []int{0, 1, 2, 3, 4, 5, 7} {
			snapshot := snapshots[index]
			assert.Equal(t, jobs.StatusRunning, snapshot.Status)
			assert.False(t, snapshot.Busy)
			assert.Equal(t, ErrEmbeddingPersistence.Error(), snapshot.Error)
			assert.Equal(t, "Embedding storage unavailable; retrying.", snapshot.ErrorSummary)
		}
		assert.Empty(t, snapshots[6].Error)
		assert.Empty(t, snapshots[6].ErrorSummary)
		assert.Contains(t, fixture.catalog.heads, headKey(work))
	})
}

// enqueueTwoImageJobs queues request and a second image so one can index
// while the other is held back.
func enqueueTwoImageJobs(t *testing.T, fixture publicationFixture, request store.EmbeddingJobRequest) (store.EmbeddingJob, store.EmbeddingJob) {
	t.Helper()
	first, err := fixture.catalog.EnqueueEmbeddingJob(t.Context(), request)
	require.NoError(t, err)
	receipt, err := fixture.blobs.WriteDetailedContext(t.Context(), bytes.NewReader(mediatest.PNG(2, 2, color.White)))
	require.NoError(t, err)
	node, err := fixture.catalog.CreateFile(t.Context(), fixture.catalog.RootID(), "second.png", receipt.Hash, receipt.Size, "image/png", processingBlobPhysical(t, receipt))
	require.NoError(t, err)
	request.ContentVersionID = node.CurrentVersionID
	request.InputGeneration.ID = workerHash("second-generation")
	request.InputGeneration.SourceVersionID = node.CurrentVersionID
	request.InputGeneration.Inputs = []store.EmbeddingInputReference{{ID: node.CurrentVersionID, RenderedChecksum: receipt.Hash}}
	second, err := fixture.catalog.EnqueueEmbeddingJob(t.Context(), request)
	require.NoError(t, err)
	return first, second
}

func TestEmbeddingWorkerExcludesPendingRelease(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		fixture, _, worker, request := embeddingWorkerWithFixture(t, newPublicationFixture, document.EmbeddingInputOriginalFile)
		first, second := enqueueTwoImageJobs(t, fixture, request)
		catalog := &unavailableEmbeddingStore{Store: fixture.catalog, publishFailures: 1, releaseErr: errors.New("synthetic storage outage")}
		worker.catalog, worker.authority = catalog, catalog
		now := time.Now()
		worker.clock = func() time.Time { return now }
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		supervisor := jobs.New(ctx, slog.New(slog.DiscardHandler))
		waits := 0
		var lookupErr error
		worker.injectedWait = true
		worker.wait = func(ctx context.Context, _ time.Duration) error {
			waits++
			if waits <= 5 {
				assert.NotEmpty(t, supervisor.Snapshot()[0].ErrorSummary)
				if waits >= 2 {
					assert.Contains(t, []string{first.ID, second.ID}, catalog.failedReleaseID)
					failed, err := fixture.catalog.EmbeddingJobByID(t.Context(), catalog.failedReleaseID)
					lookupErr = errors.Join(lookupErr, err)
					assert.Equal(t, "running", failed.State)
					siblingID := first.ID
					if siblingID == catalog.failedReleaseID {
						siblingID = second.ID
					}
					sibling, err := fixture.catalog.EmbeddingJobByID(t.Context(), siblingID)
					lookupErr = errors.Join(lookupErr, err)
					assert.Equal(t, "completed", sibling.State)
					now = now.Add(worker.leaseDuration + time.Second)
				}
				if waits == 5 {
					catalog.releaseErr = nil
				}
				return nil
			}
			assert.Empty(t, supervisor.Snapshot()[0].Error)
			cancel()
			return ctx.Err()
		}
		require.NoError(t, supervisor.Start("process:embeddings", worker.Run))
		synctest.Wait()
		require.NoError(t, supervisor.Shutdown(context.WithoutCancel(t.Context())))
		require.NoError(t, lookupErr)
		for _, id := range []string{first.ID, second.ID} {
			status, err := fixture.catalog.EmbeddingJobByID(t.Context(), id)
			require.NoError(t, err)
			assert.Equal(t, "completed", status.State)
			assert.Empty(t, status.FailureCode)
		}
	})
}

func TestEmbeddingWorkerRecoversProviderAuthorization(t *testing.T) {
	t.Parallel()
	checkEmbeddingWorkerRecoversProviderAuthorization(t, newPublicationFixture)
}

func enqueueEmbeddingSiblings(t *testing.T, fixture publicationFixture, request store.EmbeddingJobRequest) {
	t.Helper()
	for i := range 2 {
		data := mediatest.PNG(3+i, 3+i, color.Black)
		receipt, err := fixture.blobs.WriteDetailedContext(t.Context(), bytes.NewReader(data))
		require.NoError(t, err)
		node, err := fixture.catalog.CreateFile(t.Context(), fixture.catalog.RootID(), fmt.Sprintf("sibling-%d.png", i), receipt.Hash, receipt.Size, "image/png", processingBlobPhysical(t, receipt))
		require.NoError(t, err)
		sibling := request
		sibling.ContentVersionID = node.CurrentVersionID
		sibling.InputGeneration.ID = workerHash(fmt.Sprintf("sibling-generation-%d", i))
		sibling.InputGeneration.SourceVersionID = node.CurrentVersionID
		sibling.InputGeneration.GenerationChecksum = receipt.Hash
		sibling.InputGeneration.Inputs = []store.EmbeddingInputReference{{ID: node.CurrentVersionID, RenderedChecksum: receipt.Hash}}
		_, err = fixture.catalog.EnqueueEmbeddingJob(t.Context(), sibling)
		require.NoError(t, err)
	}
}

func checkEmbeddingWorkerRecoversProviderAuthorization(t *testing.T, makeFixture publicationFixtureFactory) {
	t.Helper()
	fixture, fake, _, request, config := embeddingWorkerWithDescriptorFixture(t, makeFixture, document.EmbeddingInputOriginalFile, nil)
	enqueueEmbeddingSiblings(t, fixture, request)
	fake.runtime.failures[request.BindingID] = []error{errors.New("synthetic credential unavailable"), errors.New("synthetic credential unavailable")}
	runtime := rejectingEmbeddingRuntime(t, fixture, fake, request)
	registry := NewEmbeddingRuntimeRegistry()
	require.NoError(t, registry.Register(fake.descriptor.Fingerprint, runtime))
	config.Runtime = registry
	worker, err := NewEmbeddingWorker(config)
	require.NoError(t, err)
	// EnqueueEmbeddingJob timestamps rediscovered jobs with the wall clock.
	// Keep the worker's fake clock ahead while the fixture performs database work.
	now := worker.clock().Add(24 * time.Hour)
	worker.clock = func() time.Time { return now }
	processed, err := worker.ScanOnce(t.Context())
	require.NoError(t, err)
	require.Equal(t, 3, processed)
	var metadata bytes.Buffer
	require.NoError(t, fixture.catalog.ExportMetadata(t.Context(), &metadata))
	require.Contains(t, metadata.String(), `"failure_code":"authorization"`)
	now = now.Add(time.Second)
	restartedRegistry := NewEmbeddingRuntimeRegistry()
	require.NoError(t, restartedRegistry.Register(fake.descriptor.Fingerprint, runtime))
	config.Runtime = restartedRegistry
	config.Clock = func() time.Time { return now }
	restarted, err := NewEmbeddingWorker(config)
	require.NoError(t, err)
	processed, err = restarted.ScanOnce(t.Context())
	require.NoError(t, err)
	require.Equal(t, 3, processed)
	require.Equal(t, 2, fake.runtime.callCount(request.BindingID))
	now = now.Add(embeddingRejectedKeyRetry - time.Second)
	_, err = restarted.ScanOnce(t.Context())
	require.NoError(t, err)
	require.Equal(t, 2, fake.runtime.callCount(request.BindingID))
	now = now.Add(time.Second)
	processed, err = restarted.ScanOnce(t.Context())
	require.NoError(t, err)
	require.Equal(t, 3, processed)
	require.Equal(t, 5, fake.runtime.callCount(request.BindingID))
	metadata.Reset()
	require.NoError(t, fixture.catalog.ExportMetadata(t.Context(), &metadata))
	require.Equal(t, 3, strings.Count(metadata.String(), `"type":"embedding_head"`))
}

func TestEmbeddingWorkerConcurrentExpiredAuthorizationRetry(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		first := newEmbeddingWorkerFixture(t)
		second := newEmbeddingWorkerFixture(t)
		work := first.work("first", document.EmbeddingInputRenditionChunk, "semantic")
		first.catalog.enqueue(work)
		other := second.work("second", document.EmbeddingInputRenditionChunk, "semantic")
		other.VaultID = "separate-vault"
		second.catalog.enqueue(other)
		first.runtime.failures["semantic"] = []error{embeddingTransientError{}}
		entered, release := make(chan struct{}), make(chan struct{})
		first.runtime.inspectInputs = func([]document.EmbeddingInput) {
			if first.runtime.callCount("semantic") == 1 {
				close(entered)
				<-release
			}
		}
		worker1, worker2 := first.worker(t), second.worker(t)
		worker2.runtime, worker2.holds = worker1.runtime, worker1.holds
		key := worker1.holds.credentialForBinding(work.Binding)
		worker1.holds.hold(key, time.Now())
		done := make(chan error, 1)
		go func() { _, err := worker1.ScanOnce(t.Context()); done <- err }()
		<-entered
		_, err := worker2.ScanOnce(t.Context())
		require.NoError(t, err)
		require.Equal(t, 1, first.runtime.callCount("semantic"))
		close(release)
		require.NoError(t, <-done)
		require.Equal(t, 2, first.runtime.callCount("semantic"))
		require.Contains(t, first.catalog.heads, headKey(work))
	})
}

func TestEmbeddingWorkerIdleUntilAuthorizationRetry(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		fixture := newEmbeddingWorkerFixture(t)
		worker := fixture.worker(t)
		worker.injectedWait = false
		worker.clock = time.Now
		worker.idleDelay = time.Minute
		worker.reconcileAt = time.Now().Add(time.Second)
		start := time.Now()
		require.NoError(t, worker.idle(t.Context(), false))
		require.Equal(t, time.Second, time.Since(start))
	})
}

func TestEmbeddingWorkerWaitsAfterTransientAuthorizationProbe(t *testing.T) {
	t.Parallel()
	fixture := newEmbeddingWorkerFixture(t)
	work := fixture.work("transient-probe", document.EmbeddingInputRenditionChunk, "semantic")
	fixture.catalog.enqueue(work)
	fixture.runtime.failures["semantic"] = []error{embeddingTransientError{}}
	worker := fixture.worker(t)
	worker.retryLimit = 1
	worker.idleDelay = time.Minute
	key := worker.holds.credentialForBinding(work.Binding)
	worker.holds.hold(key, fixture.now)

	_, err := worker.ScanOnce(t.Context())
	require.NoError(t, err)
	require.Equal(t, fixture.now, worker.holds.deadline(key))
	service := &Service{embeddings: &EmbeddingRuntimeRegistry{holds: worker.holds}}
	require.True(t, service.PendingEmbeddingRetries())
	require.NoError(t, worker.idle(t.Context(), false))
	require.Equal(t, time.Minute, fixture.totalWait)
	_, err = worker.ScanOnce(t.Context())
	require.NoError(t, err)
	reconciliations := 0
	for _, event := range fixture.catalog.catalogEvents() {
		if event == "reconcile" {
			reconciliations++
		}
	}
	require.Equal(t, 1, reconciliations)
}

func TestEmbeddingWorkerReportsRejectedKey(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		fixture, fake, worker, request := embeddingWorkerWithFixture(t, newPublicationFixture, document.EmbeddingInputRenditionChunk, "second")
		fake.runtime.failures[request.BindingID] = []error{errors.New("secret provider response")}
		fake.runtime.failures["second"] = []error{errors.New("synthetic second refusal")}
		runtime := rejectingEmbeddingRuntime(t, fixture, fake, request)
		registry := NewEmbeddingRuntimeRegistry()
		require.NoError(t, registry.Register(fake.descriptor.Fingerprint, runtime))
		registry.profiles[request.Profile.Fingerprint] = request.Profile
		secondRequest := request
		secondRequest.BindingID = "second"
		secondRuntime := rejectingEmbeddingRuntime(t, fixture, fake, secondRequest)
		require.NoError(t, registry.RegisterBinding(request.Profile.Fingerprint, "second", fake.descriptor.Fingerprint, secondRuntime))
		worker.runtime, worker.holds = registry, registry.holds
		now := time.Now()
		worker.clock = func() time.Time { return now }
		calls := 0
		firstKey, secondKey := "credential:synthetic", "credential:second"
		fake.runtime.inspectInputs = func([]document.EmbeddingInput) {
			calls++
			if calls == 1 && fake.runtime.callCount("second") == 1 {
				firstKey, secondKey = secondKey, firstKey
			}
			if calls == 2 {
				now = now.Add(embeddingRejectedKeyRetry / 2)
			}
		}
		_, err := fixture.catalog.EnqueueEmbeddingJob(t.Context(), secondRequest)
		require.NoError(t, err)
		wake := make(chan struct{})
		worker.injectedWait = true
		worker.wait = func(ctx context.Context, _ time.Duration) error {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-wake:
				return nil
			}
		}
		supervisor := jobs.New(t.Context(), slog.New(slog.DiscardHandler))
		require.NoError(t, supervisor.StartWorker("process:embeddings", worker.Run))
		synctest.Wait()
		snapshot := supervisor.Snapshot()[0]
		require.Contains(t, snapshot.Error, fake.descriptor.ID)
		require.Contains(t, snapshot.Error, "credential:synthetic")
		require.Contains(t, snapshot.Error, "credential:second")
		require.Equal(t, embeddingAuthorizationSummary, snapshot.ErrorSummary)
		now = now.Add(embeddingRejectedKeyRetry / 2)
		wake <- struct{}{}
		synctest.Wait()
		snapshot = supervisor.Snapshot()[0]
		require.NotContains(t, snapshot.Error, firstKey)
		require.Contains(t, snapshot.Error, secondKey)
		require.Equal(t, embeddingAuthorizationSummary, snapshot.ErrorSummary)
		require.NoError(t, supervisor.Shutdown(t.Context()))
	})
	t.Run("storage and authorization", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f := newEmbeddingWorkerFixture(t)
			f.catalog.reconcileError = func() error { return errors.New("synthetic storage failure") }
			registry := NewEmbeddingRuntimeRegistry()
			require.NoError(t, registry.Register(f.descriptor.Fingerprint, authorizationTestRuntime{EmbeddingRuntime: f.runtime, reached: make(chan struct{}), release: make(chan struct{})}))
			f.runtimeRegistry = registry
			background := f.worker(t)
			background.wait = func(ctx context.Context, _ time.Duration) error { <-ctx.Done(); return ctx.Err() }
			supervisor := jobs.New(t.Context(), slog.New(slog.DiscardHandler))
			require.NoError(t, supervisor.StartWorker("process:embeddings", background.Run))
			synctest.Wait()
			direct := newEmbeddingWorkerFixture(t)
			direct.catalog.enqueue(direct.work("bad", document.EmbeddingInputRenditionChunk, "rejected"))
			direct.runtimeRegistry = registry
			_, err := direct.worker(t).ScanOnce(t.Context())
			require.NoError(t, err)
			snapshot := supervisor.Snapshot()[0]
			require.Contains(t, snapshot.ErrorSummary, "storage")
			require.Contains(t, snapshot.ErrorSummary, "embedding provider")
			require.NoError(t, supervisor.Shutdown(t.Context()))
		})
	})
}

func TestEmbeddingWorkerRetainsAuthorizedInputsWhenProviderMutatesBatch(t *testing.T) {
	t.Parallel()
	fixture := newEmbeddingWorkerFixture(t)
	work := fixture.work("input-ownership", document.EmbeddingInputRenditionChunk, "chunks")
	fixture.catalog.enqueue(work)
	fixture.runtime.inspectInputs = func(inputs []document.EmbeddingInput) {
		inputs[0].Key = "provider-replacement"
	}
	_, err := fixture.worker(t).ScanOnce(t.Context())
	require.NoError(t, err)
	assert.Empty(t, fixture.catalog.heads)
	assert.Equal(t, store.EmbeddingFailureInvalidResponse, fixture.catalog.failures[headKey(work)])
}

func TestEmbeddingWorkerSealsUploadsAndClosesOriginalAfterProviderReplacesInput(t *testing.T) {
	t.Parallel()
	for _, corruptSource := range []bool{false, true} {
		t.Run(strconv.FormatBool(corruptSource), func(t *testing.T) {
			fixture := newEmbeddingWorkerFixture(t)
			work := fixture.work("upload-ownership", document.EmbeddingInputOriginalFile, "original")
			original, ok := work.Inputs[0].Source.(*embeddingWorkerUpload)
			require.True(t, ok)
			fixture.catalog.enqueue(work)
			var filename string
			fixture.runtime.inspectInputs = func(inputs []document.EmbeddingInput) {
				filename = inputs[0].Source.Metadata().Filename
				inputs[0].Source = nil
				if corruptSource {
					original.data[0] ^= 1
				}
			}
			_, err := fixture.worker(t).ScanOnce(t.Context())
			require.NoError(t, err)
			assert.Empty(t, filename)
			assert.True(t, original.closed)
			if corruptSource {
				assert.Empty(t, fixture.catalog.heads)
				assert.Equal(t, store.EmbeddingFailureInvalidResponse, fixture.catalog.failures[headKey(work)])
			} else {
				assert.Contains(t, fixture.catalog.heads, headKey(work))
			}
		})
	}
}

func TestEmbeddingWorkerRejectsOversizedInputBeforeProvider(t *testing.T) {
	t.Parallel()
	fixture := newEmbeddingWorkerFixture(t)
	work := fixture.work("oversized-original", document.EmbeddingInputOriginalFile, "direct")
	work = mutateEmbeddingWorkerBinding(t, work, func(binding *document.EmbeddingBindingV1) { binding.MaxInputBytes = 1 })
	data := mediatest.PNG(2, 2, color.White)
	work.SourceBlobHash, work.SourceBytes = workerHashBytes(data), int64(len(data))
	work.SourceFilename, work.SourceMediaType = "synthetic.png", "image/png"
	work.InputGeneration.GenerationChecksum = work.SourceBlobHash
	work.InputGeneration.Inputs[0].RenderedChecksum = work.SourceBlobHash
	provider := &embeddingWorkerProvider{runtime: fixture.runtime, binding: work.Binding.Name, descriptor: work.Descriptor}
	runtime, err := NewProviderEmbeddingRuntime(provider, &embeddingRuntimeTestBlobs{data: data}, t.TempDir(), fixture.runtime.Classify)
	require.NoError(t, err)
	fixture.runtimeRegistry = runtime
	fixture.catalog.enqueue(work)
	_, err = fixture.worker(t).ScanOnce(t.Context())
	require.NoError(t, err)
	require.Zero(t, fixture.runtime.calls())
	require.Equal(t, store.EmbeddingFailureInputRejected, fixture.catalog.failures[headKey(work)])
}

func TestEmbeddingWorkerPreservesPreparationFailureKinds(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name        string
		preparation error
		failure     store.EmbeddingFailureCode
		persistence bool
	}{
		{name: "consent", preparation: store.ErrProcessingConsentRevoked, failure: store.EmbeddingFailureAuthorization},
		{name: "storage", preparation: errors.New("synthetic blob read failure"), persistence: true},
		{name: "runtime", preparation: ErrEmbeddingRuntimeUnavailable, failure: store.EmbeddingFailureProviderUnavailable},
		{name: "fenced", preparation: store.ErrEmbeddingJobFenced},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newEmbeddingWorkerFixture(t)
			work := fixture.work("prepare-"+test.name, document.EmbeddingInputRenditionChunk, "chunks")
			fixture.catalog.enqueue(work)
			fixture.runtimeRegistry = afterEmbeddingPrepare{EmbeddingRuntime: fixture.runtime, after: func() error { return test.preparation }}
			_, err := fixture.worker(t).ScanOnce(t.Context())
			if test.persistence {
				require.ErrorIs(t, err, ErrEmbeddingPersistence)
			} else {
				require.NoError(t, err)
			}
			require.Zero(t, fixture.runtime.calls())
			if test.failure == "" {
				require.Empty(t, fixture.catalog.failures)
			} else {
				require.Equal(t, test.failure, fixture.catalog.failures[headKey(work)])
			}
		})
	}
}

func TestEmbeddingWorkerClassifiesOriginalMetadataAndBlobErrors(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, mediaType string
		blobErr         error
	}{
		{name: "missing MIME"},
		{name: "malformed MIME", mediaType: "image/png; invalid"},
		{name: "blob unavailable", mediaType: "image/png", blobErr: errors.New("synthetic blob unavailable")},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newEmbeddingWorkerFixture(t)
			work := fixture.work("original-metadata", document.EmbeddingInputOriginalFile, "direct")
			data := mediatest.PNG(2, 2, color.White)
			work.SourceBlobHash, work.SourceBytes = workerHashBytes(data), int64(len(data))
			work.SourceFilename, work.SourceMediaType = "synthetic.png", test.mediaType
			work.InputGeneration.GenerationChecksum = work.SourceBlobHash
			work.InputGeneration.Inputs[0].RenderedChecksum = work.SourceBlobHash
			blobs := &embeddingRuntimeTestBlobs{data: data, openErr: test.blobErr}
			provider := &embeddingWorkerProvider{runtime: fixture.runtime, binding: work.Binding.Name, descriptor: work.Descriptor}
			runtime, err := NewProviderEmbeddingRuntime(provider, blobs, t.TempDir(), fixture.runtime.Classify)
			require.NoError(t, err)
			fixture.runtimeRegistry = runtime
			fixture.catalog.enqueue(work)
			_, err = fixture.worker(t).ScanOnce(t.Context())
			if test.blobErr != nil {
				require.ErrorIs(t, err, ErrEmbeddingPersistence)
				require.Empty(t, fixture.catalog.failures)
				require.Equal(t, 1, blobs.opens)
			} else {
				require.NoError(t, err)
				require.Equal(t, store.EmbeddingFailureInputRejected, fixture.catalog.failures[headKey(work)])
				require.Zero(t, blobs.opens)
			}
			require.Zero(t, fixture.runtime.calls())
		})
	}
}

func TestEmbeddingWorkerRecordsClassifiedInvalidProviderResponse(t *testing.T) {
	t.Parallel()
	checkEmbeddingWorkerRecordsClassifiedInvalidProviderResponse(t, newPublicationFixture)
}

func checkEmbeddingWorkerRecordsClassifiedInvalidProviderResponse(t *testing.T, makeFixture publicationFixtureFactory) {
	t.Helper()
	fixture, fake, worker, request := embeddingWorkerWithFixture(t, makeFixture, document.EmbeddingInputOriginalFile)
	fake.runtime.failures[request.BindingID] = []error{errors.New("synthetic malformed provider response")}
	runtime, err := NewProviderEmbeddingRuntime(&embeddingWorkerProvider{runtime: fake.runtime, binding: request.BindingID, descriptor: fake.descriptor}, fixture.blobs, t.TempDir(), func(error) (EmbeddingProviderFailure, time.Duration) { return EmbeddingProviderInvalidResponse, 0 })
	require.NoError(t, err)
	worker.runtime = runtime
	_, err = worker.ScanOnce(t.Context())
	require.NoError(t, err)
	var metadata bytes.Buffer
	require.NoError(t, fixture.catalog.ExportMetadata(t.Context(), &metadata))
	require.Contains(t, metadata.String(), `"failure_code":"invalid_response"`)
	require.NotContains(t, metadata.String(), `"type":"embedding_head"`)
	require.Equal(t, 1, fake.runtime.calls())
}

func TestEmbeddingWorkerSpacesReconciliationWithoutDelayingQueuedWork(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		fixture := newEmbeddingWorkerFixture(t)
		worker := fixture.worker(t)
		now := time.Now().UTC()
		worker.clock = func() time.Time { return now }
		passes := 0
		fixture.catalog.reconcileError = func() error {
			passes++
			// Discovery must not exclude exclusive maintenance.
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			return fixture.gate.MaintainContext(ctx, func() error { return nil })
		}
		_, err := worker.ScanOnce(t.Context())
		require.NoError(t, err)
		fixture.catalog.enqueue(fixture.work("late-queued", document.EmbeddingInputOriginalFile, "direct"))
		now = now.Add(time.Second)
		processed, err := worker.ScanOnce(t.Context())
		require.NoError(t, err)
		require.Equal(t, 1, processed)
		require.Equal(t, 1, passes)
		now = now.Add(time.Minute)
		_, err = worker.ScanOnce(t.Context())
		require.NoError(t, err)
		require.Equal(t, 2, passes)
		worker.RequestReconciliation()
		_, err = worker.ScanOnce(t.Context())
		require.NoError(t, err)
		require.Equal(t, 3, passes)
		_, err = worker.ScanOnce(t.Context())
		require.NoError(t, err)
		require.Equal(t, 3, passes)
	})
}

func TestImageEmbeddingRuntimePreviewValidation(t *testing.T) {
	t.Parallel()
	checkImageEmbeddingRuntimePreviewValidation(t, newPhotoDescriptionFixture)
}

func checkImageEmbeddingRuntimePreviewValidation(t *testing.T, makeFixture photoDescriptionFixtureFactory) {
	t.Helper()
	f := makeFixture(t)
	x := newImageEmbeddingService(t, f)
	registry := x.service.EmbeddingRuntimes()
	profile := x.service.profiles["images"].record
	generation, _, err := registry.ImageGeneration(t.Context(), profile, x.binding, f.node.CurrentVersionID)
	require.NoError(t, err)
	work := EmbeddingWork{ContentVersionID: f.node.CurrentVersionID, ProcessingProfile: profile, Binding: x.binding, Descriptor: x.descriptor,
		VectorSpaceID: x.service.profiles["images"].vectorSpaces[x.binding.Name], InputGeneration: generation}
	execution, err := registry.Prepare(t.Context(), work)
	require.NoError(t, err)
	defer closeEmbeddingInputs(execution.Inputs)
	require.Len(t, execution.Inputs, 1)
	assert.Equal(t, document.EmbeddingInputImage, execution.Inputs[0].Kind)
	metadata := execution.Inputs[0].Source.Metadata()
	assert.Equal(t, document.RenditionInputDerivedUpload, metadata.InputKind)
	data, err := io.ReadAll(execution.Inputs[0].Source)
	require.NoError(t, err)
	assert.NotEqual(t, f.written.Hash, workerHashBytes(data))
	assert.Equal(t, metadata.SHA256, workerHashBytes(data))
	rejected := publishRejectedPreview(t, f)("invalid-preview.jpg")
	work = EmbeddingWork{ContentVersionID: rejected.CurrentVersionID, ProcessingProfile: profile, Binding: x.binding, Descriptor: x.descriptor,
		VectorSpaceID: x.service.profiles["images"].vectorSpaces[x.binding.Name]}
	_, err = registry.Prepare(t.Context(), work)
	require.ErrorIs(t, err, ErrEmbeddingInputRejected)
}

func TestImageEmbeddingProfilesSharingDescriptorRegisterOneRuntime(t *testing.T) {
	t.Parallel()
	f := newPhotoDescriptionFixture(t)
	x := newImageEmbeddingService(t, f)
	// Two profiles that share a descriptor register one runtime for it.
	sibling := x.portable
	sibling.Embeddings = slices.Clone(x.portable.Embeddings)
	sibling.Embeddings[0].DisclosureFingerprint = workerHash("sibling-disclosure")
	shared, err := NewService(t.Context(), ServiceConfig{Catalog: f.catalog, Blobs: f.blobs, Gate: newTestOperationGate(), SpoolDirectory: t.TempDir(), Lifecycle: t.Context(), Principal: "synthetic-operator", Scope: "document-processing", Profiles: map[string]ProfileConfig{"images": {Profile: x.portable, EmbeddingProviders: map[string]document.EmbeddingProvider{x.binding.Name: x.provider}}, "sibling": {Profile: sibling, EmbeddingProviders: map[string]document.EmbeddingProvider{x.binding.Name: x.provider}}}})
	require.NoError(t, err)
	assert.True(t, shared.EmbeddingRuntimes().Ready())
	assert.Equal(t, []string{x.descriptor.Fingerprint}, shared.EmbeddingRuntimes().Fingerprints())
}

func newImageEmbeddingService(t *testing.T, f *photoDescriptionFixture, wrapProvider ...func(*embeddingWorkerProvider) document.EmbeddingProvider) photoSearchFixture {
	t.Helper()
	fake := newEmbeddingWorkerFixture(t)
	descriptor := fake.descriptor
	descriptor.InputKinds = []document.EmbeddingInputKind{document.EmbeddingInputImage}
	descriptor, err := document.NewEmbeddingDescriptor(descriptor)
	require.NoError(t, err)
	var portable document.ProcessingProfileV1
	require.NoError(t, json.Unmarshal(fake.profile.CanonicalProfile, &portable))
	binding := portable.Embeddings[1]
	binding.InputKind = document.EmbeddingInputImage
	binding.Descriptor.Fingerprint = descriptor.Fingerprint
	portable.Rendition = nil
	portable.Embeddings = []document.EmbeddingBindingV1{binding}
	provider := &embeddingWorkerProvider{runtime: fake.runtime, binding: binding.Name, descriptor: descriptor}
	var selected document.EmbeddingProvider = provider
	if len(wrapProvider) > 0 {
		selected = wrapProvider[0](provider)
	}
	fake.runtime.consumeOriginal = true
	service, err := NewService(t.Context(), ServiceConfig{Catalog: f.catalog, Blobs: f.blobs, Gate: newTestOperationGate(), SpoolDirectory: t.TempDir(), Lifecycle: t.Context(), Principal: "synthetic-operator", Scope: "document-processing", Profiles: map[string]ProfileConfig{"images": {Profile: portable, EmbeddingSimilarityFloors: map[string]float64{binding.Name: 0.2}, EmbeddingProviders: map[string]document.EmbeddingProvider{binding.Name: selected}, EmbeddingClassifiers: map[string]func(error) (EmbeddingProviderFailure, time.Duration){binding.Name: fake.runtime.Classify}}}})
	require.NoError(t, err)
	return photoSearchFixture{f: f, fake: fake, descriptor: descriptor, portable: portable, binding: binding, provider: provider, service: service}
}

type photoSearchFixture struct {
	f          *photoDescriptionFixture
	fake       *embeddingWorkerFixture
	descriptor document.EmbeddingDescriptor
	portable   document.ProcessingProfileV1
	binding    document.EmbeddingBindingV1
	provider   *embeddingWorkerProvider
	service    *Service
	indexer    *IndexWorker
}

func newPhotoSearchFixture(t *testing.T, wrapProvider ...func(*embeddingWorkerProvider) document.EmbeddingProvider) photoSearchFixture {
	t.Helper()
	f := newPhotoDescriptionFixture(t)
	_, err := f.catalog.SetPhotoAssetExcluded(t.Context(), f.asset.ID, f.asset.Revision, true)
	require.NoError(t, err)
	f.node, err = f.catalog.CreateFile(t.Context(), f.catalog.RootID(), "last-photo.jpg", f.written.Hash, f.written.Size, "image/jpeg", processingBlobPhysical(t, f.written))
	require.NoError(t, err)
	f.asset, err = f.catalog.PhotoAssetForNode(t.Context(), f.node.ID)
	require.NoError(t, err)
	_, err = EnsureVisualPreview(t.Context(), f.catalog, f.blobs, f.node.CurrentVersionID, f.recipe)
	require.NoError(t, err)
	x := newImageEmbeddingService(t, f, wrapProvider...)
	fake, descriptor, portable, binding, provider, service := x.fake, x.descriptor, x.portable, x.binding, x.provider, x.service
	f.grant(t, service, "images")
	worker, err := NewEmbeddingWorker(EmbeddingWorkerConfig{Catalog: f.catalog, Authority: f.catalog, Blobs: f.blobs, GenerationBlobs: f.blobs, Runtime: service.EmbeddingRuntimes(), Gate: newTestOperationGate(), Owner: "synthetic-images", RetryLimit: 3, RetryBaseDelay: time.Millisecond, MaxRetryDelay: time.Second, AttemptLifetime: 10 * time.Minute, MaxRows: 100, MaxDimensions: 100, MaxVectorBlobBytes: 1 << 20, LeaseDuration: time.Minute, IdleDelay: time.Millisecond, DescriptorFingerprints: []string{descriptor.Fingerprint}})
	require.NoError(t, err)
	processed, err := worker.ScanOnce(t.Context())
	require.NoError(t, err)
	require.Equal(t, 1, processed)
	spaces, err := f.catalog.ListVectorIndexSpaces(t.Context())
	require.NoError(t, err)
	indexer, err := NewIndexWorker(IndexWorkerConfig{Catalog: f.catalog, Owner: "synthetic-image-index", Mutate: newTestOperationGate().MutateContext, BuildLease: time.Minute, ReaderLease: time.Minute, IdleDelay: time.Millisecond, ReadVectorSet: func(ctx context.Context, member store.VectorIndexMember) ([]byte, error) {
		return readExactEmbeddingBlob(ctx, f.blobs, member.PayloadBlobHash, member.PayloadSize)
	}})
	require.NoError(t, err)
	_, err = indexer.Rebuild(t.Context(), spaces[0])
	require.NoError(t, err)
	return photoSearchFixture{f, fake, descriptor, portable, binding, provider, service, indexer}
}

func (x photoSearchFixture) alternate(t *testing.T, consent, indexed bool) (*Service, *embeddingWorkerProvider) {
	t.Helper()
	f, descriptor, portable, binding, provider, service, indexer := x.f, x.descriptor, x.portable, x.binding, x.provider, x.service, x.indexer
	// Search selection follows active image index authority across profiles.
	alternateDescriptor := descriptor
	alternateDescriptor.ModelRevision += "-alternate"
	alternateDescriptor, err := document.NewEmbeddingDescriptor(alternateDescriptor)
	require.NoError(t, err)
	alternate := portable
	alternate.Embeddings = slices.Clone(portable.Embeddings)
	alternate.Embeddings[0].Descriptor.Fingerprint = alternateDescriptor.Fingerprint
	alternateProvider := &embeddingWorkerProvider{runtime: x.fake.runtime, binding: binding.Name, descriptor: alternateDescriptor}
	two, err := NewService(t.Context(), ServiceConfig{Catalog: f.catalog, Blobs: f.blobs, Gate: newTestOperationGate(), SpoolDirectory: t.TempDir(), Lifecycle: t.Context(), Principal: service.principal, Scope: service.scope, Profiles: map[string]ProfileConfig{"z-images": {Profile: portable, EmbeddingSimilarityFloors: map[string]float64{binding.Name: 0.2}, EmbeddingProviders: map[string]document.EmbeddingProvider{binding.Name: provider}}, "a-images": {Profile: alternate, EmbeddingSimilarityFloors: map[string]float64{binding.Name: 0.2}, EmbeddingProviders: map[string]document.EmbeddingProvider{binding.Name: alternateProvider}}}})
	require.NoError(t, err)
	if consent || indexed {
		f.grant(t, two, "a-images")
	}
	if indexed {
		alternateProfile := two.profiles["a-images"]
		rows, err := f.catalog.ListPhotoAssets(t.Context(), store.PhotoBrowseRequest{Query: query.Query{V: 1, Mode: "lexical", Syntax: "advanced", Filters: query.Filters{AssetIDs: []string{f.asset.ID}}, Sort: query.Sort{Field: "name", Direction: "asc"}}, PageSize: 1}, nil)
		require.NoError(t, err)
		version, err := f.catalog.ContentVersionByID(t.Context(), rows.Items[0].ContentVersionID)
		require.NoError(t, err)
		_, err = two.runEmbeddings(t.Context(), version, alternateProfile, two.principal, two.scope, "", nil, processingRunOptions{})
		require.NoError(t, err)

		_, alternateIDs, err := document.CanonicalProfile(alternate)
		require.NoError(t, err)
		_, err = indexer.Rebuild(t.Context(), alternateIDs.VectorSpace[binding.Name])
		require.NoError(t, err)
		if !consent {
			_, err = two.RevokeConsent(t.Context())
			require.NoError(t, err)
			f.grant(t, two, "z-images")
		}
	}
	return two, alternateProvider
}

func TestSearchPhotosMeaningOmitsPhotosBelowSimilarityFloor(t *testing.T) {
	t.Parallel()
	x := newPhotoSearchFixture(t)
	// The indexed image is [1, 2]; this query has zero cosine similarity.
	x.fake.runtime.mutate[x.binding.Name] = func(result document.EmbeddingResult) document.EmbeddingResult {
		result.Vectors[0].Values = []float32{2, -1}
		return result
	}
	request := store.PhotoBrowseRequest{Query: query.Query{V: 1, Syntax: "simple", Mode: "semantic", Text: "a dog", Sort: query.Sort{Field: "relevance", Direction: "desc"}}}
	ranked, err := x.service.SearchPhotos(t.Context(), request)
	require.NoError(t, err)
	require.Equal(t, "semantic", ranked.ActualMode)
	require.Empty(t, ranked.FallbackReason)
	require.Empty(t, ranked.Members)

	request.Query.Mode, request.Query.Text = "hybrid", "last-photo"
	ranked, err = x.service.SearchPhotos(t.Context(), request)
	require.NoError(t, err)
	require.Equal(t, "hybrid", ranked.ActualMode)
	require.Empty(t, ranked.FallbackReason)
	require.Len(t, ranked.Members, 1)
	require.Equal(t, x.f.asset.ID, ranked.Members[0].AssetID)
}

func TestSearchPhotosRanksAndFiltersSupportedQueries(t *testing.T) {
	t.Parallel()
	x := newPhotoSearchFixture(t)
	f, service := x.f, x.service
	filtered, err := service.SearchPhotos(t.Context(), store.PhotoBrowseRequest{Query: query.Query{V: 1, Syntax: "simple", Mode: "semantic", Text: "sunset", Filters: query.Filters{AssetIDs: []string{"00000000-0000-4000-8000-000000000001"}}, Sort: query.Sort{Field: "relevance", Direction: "desc"}}})
	require.NoError(t, err)
	require.Equal(t, "semantic", filtered.ActualMode)
	require.Empty(t, filtered.Members)
	// Use one indexed fixture for syntax and lexical-before-semantic ordering.
	names := []string{"sunset (dune.jpg", "sunset OR zzz.jpg", "sunset beach.jpg", "sunset distant beach.jpg"}
	_, _, err = f.catalog.Move(t.Context(), f.node.ID, f.catalog.RootID(), names[0], f.node.Revision)
	require.NoError(t, err)
	for _, name := range names[1:] {
		node, err := f.catalog.CreateFile(t.Context(), f.catalog.RootID(), name, f.written.Hash, f.written.Size, "image/jpeg", processingBlobPhysical(t, f.written))
		require.NoError(t, err)
		_, err = EnsureVisualPreview(t.Context(), f.catalog, f.blobs, node.CurrentVersionID, f.recipe)
		require.NoError(t, err)
		version, err := f.catalog.ContentVersionByID(t.Context(), node.CurrentVersionID)
		require.NoError(t, err)
		_, err = service.runEmbeddings(t.Context(), version, service.profiles["images"], service.principal, service.scope, "", nil, processingRunOptions{})
		require.NoError(t, err)
	}
	spaces, err := f.catalog.ListVectorIndexSpaces(t.Context())
	require.NoError(t, err)
	for _, space := range spaces {
		_, err = x.indexer.Rebuild(t.Context(), space)
		require.NoError(t, err)
	}
	for _, tc := range []struct {
		syntax, text string
		lexical      []string
	}{
		{"simple", `"sunset beach"`, names[2:]},
		{"advanced", `"sunset beach"`, names[2:3]},
	} {
		t.Run(tc.syntax+" "+tc.text, func(t *testing.T) {
			ranked, err := service.SearchPhotos(t.Context(), store.PhotoBrowseRequest{Query: query.Query{V: 1, Syntax: tc.syntax, Mode: "hybrid", Text: tc.text, Sort: query.Sort{Field: "relevance", Direction: "desc"}}})
			require.NoError(t, err)
			require.Equal(t, "hybrid", ranked.ActualMode)
			require.Empty(t, ranked.FallbackReason)
			require.Len(t, ranked.Members, 4)
			var lexical []string
			for _, member := range ranked.Members[:len(tc.lexical)] {
				node, err := f.catalog.NodeByID(t.Context(), member.NodeID)
				require.NoError(t, err)
				lexical = append(lexical, node.Name)
			}
			require.ElementsMatch(t, tc.lexical, lexical)
		})
	}
	t.Run("partial semantic index", func(t *testing.T) {
		_, err := f.catalog.CreateFile(t.Context(), f.catalog.RootID(), "unindexed.jpg", workerHash("unindexed"), 20, "image/jpeg")
		require.NoError(t, err)
		ranked, err := service.SearchPhotos(t.Context(), store.PhotoBrowseRequest{Query: query.Query{V: 1, Syntax: "simple", Mode: "semantic", Text: "sunset", Sort: query.Sort{Field: "relevance", Direction: "desc"}}})
		require.NoError(t, err)
		require.Equal(t, "semantic", ranked.ActualMode)
		require.Empty(t, ranked.FallbackReason)
		require.True(t, ranked.CoverageIncomplete)
		require.Len(t, ranked.Members, 4)
	})
	t.Run("unindexed scope", func(t *testing.T) {
		node, err := f.catalog.CreateFile(t.Context(), f.catalog.RootID(), "unindexed-scope.jpg", f.written.Hash, f.written.Size, "image/jpeg", processingBlobPhysical(t, f.written))
		require.NoError(t, err)
		asset, err := f.catalog.PhotoAssetForNode(t.Context(), node.ID)
		require.NoError(t, err)
		result, err := service.SearchPhotos(t.Context(), store.PhotoBrowseRequest{Query: query.Query{V: 1, Syntax: "simple", Mode: "semantic", Text: "harbor", Filters: query.Filters{AssetIDs: []string{asset.ID}}, Sort: query.Sort{Field: "relevance", Direction: "desc"}}})
		require.NoError(t, err)
		require.Equal(t, "semantic", result.ActualMode)
		require.Empty(t, result.FallbackReason)
		require.True(t, result.CoverageIncomplete)
	})
}

func TestSearchPhotosFallsBackToLexical(t *testing.T) {
	t.Parallel()
	semantic := func() store.PhotoBrowseRequest {
		return store.PhotoBrowseRequest{Query: query.Query{V: 1, Syntax: "simple", Mode: "semantic", Text: "sunset", Sort: query.Sort{Field: "relevance", Direction: "desc"}}}
	}
	for _, mode := range []string{"semantic", "hybrid"} {
		t.Run(mode+" provider deadline", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				x := newPhotoSearchFixture(t)
				x.f.server.Close() // The unused vision listener would keep the fake clock from advancing.
				calls := x.fake.runtime.callCount(x.binding.Name)
				x.fake.runtime.block = true
				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				request := semantic()
				request.Query.Mode = mode
				ranked, err := x.service.SearchPhotos(ctx, request)
				require.NoError(t, err)
				require.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)
				require.Equal(t, calls+1, x.fake.runtime.callCount(x.binding.Name))
				require.Equal(t, mode, ranked.RequestedMode)
				require.Equal(t, "lexical", ranked.ActualMode)
				require.Equal(t, "provider_unavailable", ranked.FallbackReason)
				require.Empty(t, ranked.Members)
			})
		})
	}

	t.Run("consent_required", func(t *testing.T) {
		t.Parallel()
		x := newPhotoSearchFixture(t)
		_, err := x.service.RevokeConsent(t.Context())
		require.NoError(t, err)
		ranked, err := x.service.SearchPhotos(t.Context(), semantic())
		require.NoError(t, err)
		require.Equal(t, "lexical", ranked.ActualMode)
		require.Equal(t, "consent_required", ranked.FallbackReason)
		require.Empty(t, ranked.Members)
	})
	t.Run("unsupported_query", func(t *testing.T) {
		t.Parallel()
		x := newPhotoSearchFixture(t)
		calls := x.fake.runtime.callCount(x.binding.Name)
		request := semantic()
		request.Query.Syntax, request.Query.Text = "advanced", "sunset OR harbor"
		ranked, err := x.service.SearchPhotos(t.Context(), request)
		require.NoError(t, err)
		require.Equal(t, "unsupported_query", ranked.FallbackReason)
		require.Equal(t, calls, x.fake.runtime.callCount(x.binding.Name))
	})
	t.Run("missing similarity floor", func(t *testing.T) {
		t.Parallel()
		x := newPhotoSearchFixture(t)
		delete(x.service.profiles["images"].embeddingSimilarityFloors, x.binding.Name)
		calls := x.fake.runtime.callCount(x.binding.Name)
		request := semantic()
		request.Query.Text = "a dog"
		ranked, err := x.service.SearchPhotos(t.Context(), request)
		require.NoError(t, err)
		require.Equal(t, "lexical", ranked.ActualMode)
		require.Equal(t, "similarity_floor_unset", ranked.FallbackReason)
		require.Empty(t, ranked.Members)
		require.Equal(t, calls, x.fake.runtime.callCount(x.binding.Name))
	})
	t.Run("provider_unavailable", func(t *testing.T) {
		x := newPhotoSearchFixture(t)
		binding, provider, service := x.binding, x.provider, x.service
		prior := provider.runtime
		unavailable := newEmbeddingWorkerFixture(t).runtime
		unavailable.failures[binding.Name] = []error{errors.New("synthetic query provider failure")}
		provider.runtime = unavailable
		defer func() { provider.runtime = prior }()
		ranked, err := service.SearchPhotos(t.Context(), semantic())
		require.NoError(t, err)
		require.Equal(t, "lexical", ranked.ActualMode)
		require.Equal(t, "provider_unavailable", ranked.FallbackReason)
	})
}

func TestSearchPhotosUsesLaterAvailableProfile(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, mode       string
		consent, indexed bool
		failure          error
	}{
		{name: "no consent", mode: "semantic", indexed: true},
		{name: "no index", mode: "hybrid", consent: true},
		{name: "transient failure", mode: "semantic", consent: true, indexed: true, failure: embeddingTransientError{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			x := newPhotoSearchFixture(t)
			two, provider := x.alternate(t, tc.consent, tc.indexed)
			if tc.failure != nil {
				unavailable := newEmbeddingWorkerFixture(t).runtime
				unavailable.failures[x.binding.Name] = []error{tc.failure}
				provider.runtime = unavailable
			}
			ranked, err := two.SearchPhotos(t.Context(), store.PhotoBrowseRequest{Query: query.Query{V: 1, Syntax: "simple", Mode: tc.mode, Text: "sunset", Sort: query.Sort{Field: "relevance", Direction: "desc"}}})
			require.NoError(t, err)
			require.Equal(t, tc.mode, ranked.ActualMode)
			require.Len(t, ranked.Members, 1)
			require.Equal(t, x.f.asset.ID, ranked.Members[0].AssetID)
			require.Empty(t, ranked.FallbackReason)
		})
	}
}

func TestEmbeddingWorkerCompletesUnalignedDiscoveryStreams(t *testing.T) {
	t.Parallel()
	for _, textFirst := range []bool{true, false} {
		t.Run(strconv.FormatBool(textFirst), func(t *testing.T) {
			x := newImageEmbeddingService(t, newPhotoDescriptionFixture(t))
			f := x.fake
			f.runtimeRegistry = x.service.embeddings
			f.descriptor = x.descriptor
			worker := f.worker(t)
			now := time.Now().UTC()
			worker.clock = func() time.Time { return now }
			calls := 0
			f.catalog.reconcilePage = func(request store.EmbeddingReconcileRequest) (store.EmbeddingReconcileResult, error) {
				calls++
				if !request.SkipImages {
					// Real reconciliation pages images only with profiles and a preparer.
					require.NotEmpty(t, request.ImageProfiles)
					require.NotNil(t, request.PrepareImageGeneration)
				}
				switch calls {
				case 1:
					require.False(t, request.SkipGenerations)
					require.False(t, request.SkipImages)
					return store.EmbeddingReconcileResult{Next: "text-page-1", ImageNext: store.ImageReconcilePosition{ProfileFingerprint: "images", ContentVersionID: "image-page-1"}}, nil
				case 2:
					require.Equal(t, "text-page-1", request.After)
					require.Equal(t, "image-page-1", request.ImageAfter.ContentVersionID)
					if textFirst {
						return store.EmbeddingReconcileResult{ImageNext: store.ImageReconcilePosition{ProfileFingerprint: "images", ContentVersionID: "image-page-2"}}, nil
					}
					return store.EmbeddingReconcileResult{Next: "text-page-2"}, nil
				case 3:
					require.Equal(t, textFirst, request.SkipGenerations)
					require.Equal(t, !textFirst, request.SkipImages)
					return store.EmbeddingReconcileResult{}, nil
				case 4:
					require.False(t, request.SkipGenerations)
					require.False(t, request.SkipImages)
					require.Empty(t, request.After)
					require.Empty(t, request.ImageAfter)
					return store.EmbeddingReconcileResult{}, nil
				default:
					t.Fatal("unexpected discovery page")
					return store.EmbeddingReconcileResult{}, nil
				}
			}
			for range 3 {
				_, err := worker.ScanOnce(t.Context())
				require.NoError(t, err)
			}
			_, err := worker.ScanOnce(t.Context())
			require.NoError(t, err)
			require.Equal(t, 3, calls, "completed cycle waits without rescanning")
			f.catalog.revision++
			now = now.Add(time.Minute)
			_, err = worker.ScanOnce(t.Context())
			require.NoError(t, err)
			require.Equal(t, 4, calls, "catalog write starts a fresh cycle")
		})
	}
}

type rejectedPreviewFixture struct {
	f       *photoDescriptionFixture
	fake    *embeddingWorkerFixture
	worker  *EmbeddingWorker
	now     time.Time
	calls   int
	publish func(name string) store.PhotoAsset
}

// publishRejectedPreview returns a publisher that adds a photo whose ready
// preview names a hash-valid blob that is not a JPEG.
func publishRejectedPreview(t *testing.T, f *photoDescriptionFixture) func(name string) store.Node {
	t.Helper()
	rejected, err := f.blobs.WriteDetailedContext(t.Context(), bytes.NewReader([]byte("hash-valid bytes that are not JPEG")))
	require.NoError(t, err)
	canonical, _, err := document.MarshalVisualPreviewV1(document.VisualPreviewV1{ContractVersion: document.VisualPreviewContractV1, SourceSHA256: f.written.Hash, Recipe: f.recipe, State: document.VisualPreviewReady, Output: &document.VisualPreviewOutputV1{BlobSHA256: rejected.Hash, Size: rejected.Size, MediaType: "image/jpeg", Width: 24, Height: 24}})
	require.NoError(t, err)
	return func(name string) store.Node {
		node, err := f.catalog.CreateFile(t.Context(), f.catalog.RootID(), name, f.written.Hash, f.written.Size, "image/jpeg", processingBlobPhysical(t, f.written))
		require.NoError(t, err)
		_, err = f.catalog.PublishVisualPreviewGeneration(t.Context(), node.CurrentVersionID, canonical, new(processingBlobPhysical(t, rejected)))
		require.NoError(t, err)
		return node
	}
}

func newRejectedPreviewFixture(t *testing.T) *rejectedPreviewFixture {
	t.Helper()
	f := newPhotoDescriptionFixture(t)
	_, err := f.catalog.SetPhotoAssetExcluded(t.Context(), f.asset.ID, f.asset.Revision, true)
	require.NoError(t, err)
	publishRejected := publishRejectedPreview(t, f)
	x := newImageEmbeddingService(t, f)
	fake, descriptor, binding, service := x.fake, x.descriptor, x.binding, x.service
	configured := service.profiles["images"]
	_, err = f.catalog.GrantConsent(t.Context(), store.ProcessingConsentGrantRequest{Principal: service.principal, Scope: service.scope, ProfileFingerprint: configured.record.Fingerprint, DisclosureFingerprint: binding.DisclosureFingerprint, InputClasses: []string{"image"}, RetainedArtifactClasses: []string{"embedding_vector_set"}})
	require.NoError(t, err)

	fake.runtimeRegistry = service.embeddings
	fake.descriptor = descriptor
	fake.catalog.writeRevision = f.catalog.WriteRevision
	fixture := &rejectedPreviewFixture{f: f, fake: fake, now: time.Now().UTC()}
	fake.catalog.reconcilePage = func(request store.EmbeddingReconcileRequest) (store.EmbeddingReconcileResult, error) {
		prepare := request.PrepareImageGeneration
		request.PrepareImageGeneration = func(ctx context.Context, profile store.ProcessingProfileRecord, binding document.EmbeddingBindingV1, version string) (store.EmbeddingInputGenerationRecord, document.EmbeddingDescriptor, error) {
			fixture.calls++
			return prepare(ctx, profile, binding, version)
		}
		return f.catalog.ReconcileEmbeddingJobs(t.Context(), request)
	}
	fixture.publish = func(name string) store.PhotoAsset {
		asset, err := f.catalog.PhotoAssetForNode(t.Context(), publishRejected(name).ID)
		require.NoError(t, err)
		return asset
	}
	fixture.worker = fake.worker(t)
	fixture.worker.clock = func() time.Time { return fixture.now }
	return fixture
}

func (x *rejectedPreviewFixture) scan(t *testing.T) {
	t.Helper()
	_, err := x.worker.ScanOnce(t.Context())
	require.NoError(t, err)
	x.now = x.now.Add(time.Minute)
}

func TestEmbeddingWorkerBoundsProcessLocalRejectedPreviewCache(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		verify func(*testing.T, *rejectedPreviewFixture)
	}{
		{name: "remembered until restart", verify: func(t *testing.T, x *rejectedPreviewFixture) {
			t.Helper()
			x.publish("rejected-preview.jpg")
			x.scan(t)
			x.scan(t)
			_, err := x.f.catalog.Mkdir(t.Context(), x.f.catalog.RootID(), "wake-discovery")
			require.NoError(t, err)
			x.scan(t)
			require.Equal(t, 1, x.calls)

			restarted := x.fake.worker(t)
			restarted.clock = x.worker.clock
			_, err = restarted.ScanOnce(t.Context())
			require.NoError(t, err)
			require.Equal(t, 2, x.calls)
			var metadata bytes.Buffer
			require.NoError(t, x.f.catalog.ExportMetadata(t.Context(), &metadata))
			require.NotContains(t, metadata.String(), `"type":"embedding_input_generation"`)
			require.NotContains(t, metadata.String(), `"type":"embedding_failure"`)
		}},
		{name: "evicts after the bound", verify: func(t *testing.T, x *rejectedPreviewFixture) {
			t.Helper()
			const limit = 8
			x.worker.maxImageRejections = limit
			for i := range limit + 1 {
				x.publish("rejected-" + strconv.Itoa(i) + ".jpg")
			}
			for range 30 {
				if x.calls > limit {
					break
				}
				x.scan(t)
				require.LessOrEqual(t, len(x.worker.imageRejections), limit)
			}
			require.Greater(t, x.calls, limit, "scans reach every rejected preview")
			settled := x.calls
			_, err := x.f.catalog.Mkdir(t.Context(), x.f.catalog.RootID(), "wake-discovery")
			require.NoError(t, err)
			x.scan(t)
			require.Greater(t, x.calls, settled, "evicted rejections are prepared again after a write")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tc.verify(t, newRejectedPreviewFixture(t))
		})
	}
}
