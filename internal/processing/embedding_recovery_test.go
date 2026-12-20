package processing

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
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
	"go.kenn.io/docbank/document/cohere"
	"go.kenn.io/docbank/document/gemini"
	"go.kenn.io/docbank/document/media/mediatest"
	"go.kenn.io/docbank/document/openaicompat"
	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/retrieval"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/kit/embedclient"
)

type timeoutTestRuntime struct {
	*embeddingWorkerFakeRuntime

	provider document.EmbeddingProvider
}

func (r timeoutTestRuntime) Prepare(ctx context.Context, work EmbeddingWork) (EmbeddingExecution, error) {
	execution, err := r.embeddingWorkerFakeRuntime.Prepare(ctx, work)
	execution.Provider = r.provider
	execution.Classify = r.Classify
	return execution, err
}

func (r timeoutTestRuntime) Classify(err error) (EmbeddingProviderFailure, time.Duration) {
	if timeout, ok := errors.AsType[*embedclient.TransportError](err); ok && timeout.Timeout() {
		return EmbeddingProviderCapacity, 0
	}
	if errors.Is(err, openaicompat.ErrCapacityResponse) {
		return EmbeddingProviderCapacity, 0
	}
	return EmbeddingProviderPermanent, 0
}

func TestEmbeddingWorkerKitTimeoutAndCapacity(t *testing.T) {
	t.Parallel()
	for _, failure := range []string{"timeout", "capacity"} {
		t.Run(failure, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				var mu sync.Mutex
				var sizes []int
				server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					var request struct {
						Input []string `json:"input"`
					}
					if !assert.NoError(t, json.UnmarshalRead(r.Body, &request)) {
						return
					}
					mu.Lock()
					sizes = append(sizes, len(request.Input))
					mu.Unlock()
					if failure == "timeout" {
						<-r.Context().Done()
						return
					}
					if len(request.Input) > 1 {
						w.WriteHeader(http.StatusRequestEntityTooLarge)
						return
					}
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"object":"list","model":"synthetic","data":[{"object":"embedding","index":0,"embedding":[1,0]}]}`))
				}))
				fixture := newEmbeddingWorkerFixture(t)
				descriptor := fixture.descriptor
				descriptor.ID, descriptor.TrustBoundary = openaicompat.ProviderID, document.EmbeddingTrustOperatorNetwork
				descriptor.DocumentFormatter, descriptor.QueryFormatter = openaicompat.DocumentFormatterV1, openaicompat.QueryFormatterV1
				descriptor.InputKinds = []document.EmbeddingInputKind{document.EmbeddingInputRenditionChunk}
				profile := openaicompat.Profile{Origin: "http://example.com", Descriptor: descriptor, ModelInput: descriptor.ModelInput, DeploymentEpoch: descriptor.ModelRevision, RequestTimeout: time.Second, MaxBatchItems: 8, MaxInputBytes: 1 << 20, MaxRequestBytes: 2 << 20, MaxResponseBytes: 1 << 20}
				var err error
				profile.Descriptor.PolicyFingerprint, err = openaicompat.PolicyFingerprint(profile)
				require.NoError(t, err)
				profile.Descriptor, err = document.NewEmbeddingDescriptor(profile.Descriptor)
				require.NoError(t, err)
				provider, err := openaicompat.New(profile, nil, server.Client())
				require.NoError(t, err)
				fixture.descriptor = provider.Descriptor()
				fixture.profile = embeddingWorkerProfile(t, fixture.descriptor)
				fixture.runtimeRegistry = timeoutTestRuntime{embeddingWorkerFakeRuntime: fixture.runtime, provider: provider}
				work := fixture.work("kit-"+failure, document.EmbeddingInputRenditionChunk, "semantic")
				for i := range work.Inputs {
					work.InputGeneration.Inputs[i].RenderedChecksum = workerHash(work.Binding.ModelInput.EncodeDocument(work.Inputs[i].Text))
				}
				fixture.catalog.enqueue(work)
				worker := fixture.worker(t)
				_, err = worker.ScanOnce(t.Context())
				require.NoError(t, err)
				mu.Lock()
				defer mu.Unlock()
				if failure == "timeout" {
					assert.Equal(t, []int{2, 1}, sizes)
					assert.Equal(t, store.EmbeddingFailureProviderUnavailable, fixture.catalog.failures[headKey(work)])
				} else {
					assert.Equal(t, []int{2, 1, 1}, sizes)
					assert.Contains(t, fixture.catalog.heads, headKey(work))
				}
			})
		})
	}
}

type recoveryEmbeddingProvider interface {
	document.EmbeddingProvider
	document.EmbeddingVectorIdentityProvider
}

type recoveryTextProvider struct {
	recoveryEmbeddingProvider

	endpoint  string
	documents *atomic.Int64
	calls     *atomic.Int64
}

func newRecoveryProvider(t *testing.T, descriptor document.EmbeddingDescriptor) *recoveryTextProvider {
	t.Helper()
	var documents atomic.Int64
	var calls atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		assert.Equal(t, "/v1/embeddings", r.URL.Path)
		var input struct {
			Input []string `json:"input"`
		}
		if !assert.NoError(t, json.UnmarshalRead(r.Body, &input)) {
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		data := make([]map[string]any, len(input.Input))
		for i, text := range input.Input {
			if !strings.HasPrefix(text, "search_query:") {
				documents.Add(1)
			}
			data[i] = map[string]any{"object": "embedding", "embedding": []float32{1, 2}, "index": i}
		}
		w.Header().Set("Content-Type", "application/json")
		assert.NoError(t, json.MarshalWrite(w, map[string]any{"object": "list", "model": descriptor.Model, "data": data}))
	}))
	t.Cleanup(server.Close)
	profile := openaicompat.Profile{Origin: server.URL, Descriptor: descriptor, ModelInput: descriptor.ModelInput, DeploymentEpoch: descriptor.ModelRevision, RequestTimeout: time.Second, MaxBatchItems: 8, MaxInputBytes: 1 << 20, MaxRequestBytes: 2 << 20, MaxResponseBytes: 1 << 20}
	var err error
	profile.Descriptor.PolicyFingerprint, err = openaicompat.PolicyFingerprint(profile)
	require.NoError(t, err)
	profile.Descriptor, err = document.NewEmbeddingDescriptor(profile.Descriptor)
	require.NoError(t, err)
	provider, err := openaicompat.New(profile, nil, server.Client())
	require.NoError(t, err)
	return &recoveryTextProvider{recoveryEmbeddingProvider: provider, endpoint: server.URL, documents: &documents, calls: &calls}
}

type embeddingRecoveryFixture struct {
	publicationFixture

	sets         []store.EmbeddingSetRecord
	workerConfig EmbeddingWorkerConfig
	request      store.EmbeddingJobRequest
	profile      document.ProcessingProfileV1
	versions     []string
	legacySpace  string
	provider     *recoveryTextProvider
}

func newEmbeddingRecoveryFixture(t *testing.T) embeddingRecoveryFixture {
	t.Helper()
	return embeddingRecoveryWithFixture(t, newPublicationFixture)
}

func embeddingRecoveryWithFixture(t *testing.T, makeFixture publicationFixtureFactory) embeddingRecoveryFixture {
	t.Helper()
	kind := document.EmbeddingInputRenditionChunk
	descriptor := embeddingWorkerDescriptor(t)
	input := document.ModelInputContractConfig{Profile: document.ModelInputProfileNomic}
	contract, err := document.NewModelInputContract(input)
	require.NoError(t, err)
	descriptor.ModelInput, descriptor.CompatibilityID = contract, contract.CompatibilityID
	descriptor.ID, descriptor.TrustBoundary = openaicompat.ProviderID, document.EmbeddingTrustOperatorNetwork
	descriptor.DocumentFormatter, descriptor.QueryFormatter = openaicompat.DocumentFormatterV1, openaicompat.QueryFormatterV1
	descriptor.InputKinds = []document.EmbeddingInputKind{kind}

	initial := newRecoveryProvider(t, descriptor)
	descriptor = initial.Descriptor()
	fixture, _, _, request, workerConfig := embeddingWorkerWithDescriptorFixture(t, makeFixture, kind, &descriptor)
	var portable document.ProcessingProfileV1
	require.NoError(t, json.Unmarshal(request.Profile.CanonicalProfile, &portable))
	_, fp, err := document.CanonicalProfile(portable)
	require.NoError(t, err)
	result := embeddingRecoveryFixture{publicationFixture: fixture, workerConfig: workerConfig, request: request, profile: portable, legacySpace: fp.VectorSpace[request.BindingID], provider: initial}
	service := result.service(t, descriptor, initial)
	for index := range 2 {
		request := request
		data := append(mediatest.PDF(), []byte(fmt.Sprintf("\n%% synthetic document %d", index))...)
		receipt, err := fixture.blobs.WriteDetailedContext(t.Context(), bytes.NewReader(data))
		require.NoError(t, err)
		node, err := fixture.catalog.CreateFile(t.Context(), fixture.catalog.RootID(), fmt.Sprintf("document-%d.pdf", index), receipt.Hash, receipt.Size, "application/pdf", processingBlobPhysical(t, receipt))
		require.NoError(t, err)
		request.ContentVersionID = node.CurrentVersionID
		result.grant(t, service, false)
		job, waiter, err := service.enqueueRendition(t.Context(), node, store.ContentVersion{ID: node.CurrentVersionID, NodeID: node.ID, BlobHash: receipt.Hash, Size: receipt.Size, MimeType: "application/pdf"}, service.profiles["current"], service.renditionConsentRequest(service.profiles["current"]), "")
		require.NoError(t, err)
		_, err = service.runRenditionJob(t.Context(), job.ID, waiter.ID)
		require.NoError(t, err)
		version, err := fixture.catalog.ContentVersionByID(t.Context(), node.CurrentVersionID)
		require.NoError(t, err)
		request.InputGeneration, err = service.chunkEmbeddingGeneration(t.Context(), version, service.profiles["current"], portable.Embeddings[0])
		require.NoError(t, err)

		embeddingJob, err := fixture.catalog.EnqueueEmbeddingJob(t.Context(), request)
		require.NoError(t, err)
		claim, claimedWork, found, err := fixture.catalog.ClaimEmbeddingWork(t.Context(), embeddingJob.ID, "legacy-fixture", time.Now(), time.Minute, []string{request.Descriptor.Fingerprint})
		require.NoError(t, err)
		require.True(t, found)
		result.versions = append(result.versions, request.ContentVersionID)
		work := EmbeddingWork{VaultID: fixture.catalog.VaultID(), ContentVersionID: request.ContentVersionID, ProcessingProfile: request.Profile, Binding: portable.Embeddings[0], Descriptor: request.Descriptor, VectorSpaceID: result.legacySpace, EmbeddingInputFingerprint: fp.EmbeddingInput[request.BindingID], InputGeneration: request.InputGeneration}
		vectors := document.EmbeddingResult{}
		for _, input := range request.InputGeneration.Inputs {
			vectors.Vectors = append(vectors.Vectors, document.EmbeddingVector{Key: input.ID, Values: []float32{1, 2}})
		}
		record, payload, err := buildEmbeddingSet(work, vectors, time.Now().UTC())
		require.NoError(t, err)
		receipt, err = fixture.blobs.WriteDetailedContext(t.Context(), bytes.NewReader(payload))
		require.NoError(t, err)
		require.NoError(t, fixture.catalog.RecordRenditionBlob(t.Context(), receipt.Hash, receipt.Size, processingBlobPhysical(t, receipt)))
		require.NoError(t, fixture.catalog.StageEmbeddingSetWithLease(t.Context(), record, claim.AttemptID, claim.Epoch, time.Now()))
		result.sets = append(result.sets, record)
		prior, err := fixture.catalog.AuthorizeProviderOperation(t.Context(), request.Authorization)
		require.NoError(t, err)
		head := store.EmbeddingHeadRecord{Key: store.EmbeddingHeadKey{ContentVersionID: request.ContentVersionID, BindingID: request.BindingID, InputKind: kind}, SetID: record.ID, VectorSpaceID: result.legacySpace, ProcessingProfileFingerprint: request.Profile.Fingerprint, PublishedAt: metadataEmbeddingTime(time.Now()), FencingToken: claim.Epoch}
		require.NoError(t, fixture.catalog.PublishEmbeddingWork(t.Context(), claim, claimedWork, head, prior, store.EmbeddingAttemptReceipt{AttemptID: embeddingJob.ID}, time.Now()))
	}
	return result
}

func (f embeddingRecoveryFixture) service(t *testing.T, descriptor document.EmbeddingDescriptor, provider document.EmbeddingProvider) *Service {
	t.Helper()
	portable := f.profile
	portable.Embeddings = append([]document.EmbeddingBindingV1(nil), portable.Embeddings...)
	portable.Embeddings[0].Descriptor.Fingerprint = descriptor.Fingerprint
	config := ProfileConfig{Profile: portable, EmbeddingProviders: map[string]document.EmbeddingProvider{f.request.BindingID: provider}, Tokenizers: map[string]document.Tokenizer{f.request.BindingID: embeddingIntegrationTokenizer{}}}
	text, ok := provider.(*recoveryTextProvider)
	require.True(t, ok)
	config.EmbeddingDisclosures = map[string]RuntimeDisclosure{f.request.BindingID: {Endpoint: text.endpoint}}
	rendition := newWorkerProvider(t)
	rendition.textForSource = true
	config.RenditionProvider = rendition
	service, err := NewService(t.Context(), ServiceConfig{Catalog: f.catalog, Blobs: f.blobs, Gate: newTestOperationGate(), SpoolDirectory: t.TempDir(), Lifecycle: t.Context(), Principal: f.request.Authorization.Principal, Scope: f.request.Authorization.Scope, Profiles: map[string]ProfileConfig{"current": config}})
	require.NoError(t, err)
	return service
}

func (f embeddingRecoveryFixture) grant(t *testing.T, service *Service, query bool) {
	t.Helper()
	target := service.profiles["current"]
	for _, authorization := range service.profileConsentRequests(target) {
		if !query && authorization.InputClasses[0] == "query_text" {
			continue
		}
		_, err := f.catalog.GrantConsent(t.Context(), store.ProcessingConsentGrantRequest{Principal: service.principal, Scope: service.scope, ProfileFingerprint: target.record.Fingerprint, DisclosureFingerprint: authorization.DisclosureFingerprint, InputClasses: authorization.InputClasses, RetainedArtifactClasses: authorization.RetainedArtifactClasses})
		require.NoError(t, err)
	}
}

func TestEmbeddingBuildReusesRetainedPayload(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"missing first legacy payload", "restored legacy space"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newEmbeddingRecoveryFixture(t)
			provider := newRecoveryProvider(t, f.request.Descriptor)
			service := f.service(t, provider.Descriptor(), provider)
			versionID, uploads := f.versions[0], provider.documents
			switch name {
			case "missing first legacy payload":
				first := f.sets[0]
				work := EmbeddingWork{VaultID: f.catalog.VaultID(), ContentVersionID: first.ContentVersionID, ProcessingProfile: f.request.Profile, Binding: f.profile.Embeddings[0], Descriptor: f.request.Descriptor, VectorSpaceID: f.legacySpace, EmbeddingInputFingerprint: first.EmbeddingInputFingerprint, InputGeneration: first.InputGeneration}
				vectors := document.EmbeddingResult{}
				for _, input := range first.InputGeneration.Inputs {
					vectors.Vectors = append(vectors.Vectors, document.EmbeddingVector{Key: input.ID, Values: []float32{3, 4}})
				}
				later, payload, err := buildEmbeddingSet(work, vectors, time.Now().UTC())
				require.NoError(t, err)
				receipt, err := f.blobs.WriteDetailedContext(t.Context(), bytes.NewReader(payload))
				require.NoError(t, err)
				require.NoError(t, f.catalog.RecordRenditionBlob(t.Context(), receipt.Hash, receipt.Size, processingBlobPhysical(t, receipt)))
				require.NoError(t, f.catalog.StageEmbeddingSet(t.Context(), later))
				require.NotEqual(t, first.ID, later.ID)
				if later.ID < first.ID {
					first = later
				}
				require.NoError(t, f.blobs.Remove(first.VectorSet.PayloadBlobHash))
			case "restored legacy space":
				receipt, err := f.blobs.WriteDetailedContext(t.Context(), bytes.NewReader(append(mediatest.PDF(), []byte("\n% selected after endpoint move")...)))
				require.NoError(t, err)
				node, err := f.catalog.CreateFile(t.Context(), f.catalog.RootID(), "new-document.pdf", receipt.Hash, receipt.Size, "application/pdf", processingBlobPhysical(t, receipt))
				require.NoError(t, err)
				selector := Selector{Profile: "current", NodeID: node.ID, ContentVersionID: node.CurrentVersionID}
				plan, err := service.Plan(t.Context(), selector)
				require.NoError(t, err)
				_, err = service.Start(t.Context(), StartRequest{Selector: selector, PlanFingerprint: plan.Fingerprint, Consent: true})
				require.NoError(t, err)
				service = f.service(t, f.request.Descriptor, f.provider)
				require.Equal(t, f.legacySpace, service.profiles["current"].vectorSpaces[f.request.BindingID])
				versionID, uploads = node.CurrentVersionID, f.provider.documents
			}
			version, err := f.catalog.ContentVersionByID(t.Context(), versionID)
			require.NoError(t, err)
			selector := Selector{Profile: "current", NodeID: version.NodeID, ContentVersionID: version.ID}
			plan, err := service.Plan(t.Context(), selector)
			require.NoError(t, err)
			job, err := service.Start(t.Context(), StartRequest{Selector: selector, PlanFingerprint: plan.Fingerprint, Consent: true})
			require.NoError(t, err)
			require.Len(t, job.EmbeddingJobIDs, 1)
			status, err := f.catalog.EmbeddingJobByID(t.Context(), job.EmbeddingJobIDs[0])
			require.NoError(t, err)
			require.Equal(t, "completed", status.State)
			require.Zero(t, uploads.Load(), "compatible retained payloads must prevent document upload")
		})
	}
}

func TestEmbeddingReuseAcrossVersions(t *testing.T) {
	t.Parallel()
	f := newEmbeddingRecoveryFixture(t)
	provider := newRecoveryProvider(t, f.request.Descriptor)
	service := f.service(t, provider.Descriptor(), provider)
	original, err := f.catalog.ContentVersionByID(t.Context(), f.versions[0])
	require.NoError(t, err)
	receipt, err := f.blobs.WriteDetailedContext(t.Context(), bytes.NewReader(append(mediatest.PDF(), []byte("\n% synthetic document 0")...)))
	require.NoError(t, err)
	require.Equal(t, original.BlobHash, receipt.Hash)
	node, err := f.catalog.CreateFile(t.Context(), f.catalog.RootID(), "duplicate.pdf", original.BlobHash, original.Size, original.MimeType, processingBlobPhysical(t, receipt))
	require.NoError(t, err)
	selector := Selector{Profile: "current", NodeID: node.ID, ContentVersionID: node.CurrentVersionID}
	plan, err := service.Plan(t.Context(), selector)
	require.NoError(t, err)
	job, err := service.Start(t.Context(), StartRequest{Selector: selector, PlanFingerprint: plan.Fingerprint, Consent: true})
	require.NoError(t, err)
	require.Len(t, job.EmbeddingJobIDs, 1)
	status, err := f.catalog.EmbeddingJobByID(t.Context(), job.EmbeddingJobIDs[0])
	require.NoError(t, err)
	require.Equal(t, "completed", status.State)
	require.Positive(t, status.ReusedRows)
	require.Zero(t, status.ProviderCalls)
	require.Zero(t, provider.documents.Load())
	f.grant(t, service, true)
	_, _, err = f.catalog.TrashPath(t.Context(), "/document-0.pdf")
	require.NoError(t, err)
	search, err := service.Search(t.Context(), SearchRequest{Profile: "current", Fence: SourceFence{VaultUID: f.catalog.VaultID(), ContentVersionIDs: []string{node.CurrentVersionID}}, Query: "synthetic", Mode: "semantic", Limit: 1})
	require.NoError(t, err)
	require.Len(t, search.Results, 1)
	require.Equal(t, node.CurrentVersionID, search.Results[0].Document.ContentVersionID)
}

func TestEmbeddingBuildEmbedsWhenRetainedPayloadIsUnavailable(t *testing.T) {
	t.Parallel()
	f := newEmbeddingRecoveryFixture(t)
	require.NoError(t, f.blobs.Remove(f.sets[0].VectorSet.PayloadBlobHash))
	provider := newRecoveryProvider(t, f.request.Descriptor)
	service := f.service(t, provider.Descriptor(), provider)
	version, err := f.catalog.ContentVersionByID(t.Context(), f.versions[0])
	require.NoError(t, err)
	selector := Selector{Profile: "current", NodeID: version.NodeID, ContentVersionID: version.ID}
	plan, err := service.Plan(t.Context(), selector)
	require.NoError(t, err)
	job, err := service.Start(t.Context(), StartRequest{Selector: selector, PlanFingerprint: plan.Fingerprint, Consent: true})
	require.NoError(t, err)
	require.Len(t, job.EmbeddingJobIDs, 1)
	status, err := f.catalog.EmbeddingJobByID(t.Context(), job.EmbeddingJobIDs[0])
	require.NoError(t, err)
	require.Equal(t, "completed", status.State)
	require.Positive(t, provider.documents.Load(), "a selected build without usable retained vectors must use the consented provider")
}

func TestEmbeddingConsentForOneDocumentDoesNotSelectAnother(t *testing.T) {
	t.Parallel()
	f := newEmbeddingRecoveryFixture(t)
	require.NoError(t, f.blobs.Remove(f.sets[0].VectorSet.PayloadBlobHash))
	provider := newRecoveryProvider(t, f.request.Descriptor)
	service := f.service(t, provider.Descriptor(), provider)
	other, err := f.catalog.ContentVersionByID(t.Context(), f.versions[1])
	require.NoError(t, err)
	selector := Selector{Profile: "current", NodeID: other.NodeID, ContentVersionID: other.ID}
	plan, err := service.Plan(t.Context(), selector)
	require.NoError(t, err)
	_, err = service.Start(t.Context(), StartRequest{Selector: selector, PlanFingerprint: plan.Fingerprint, Consent: true})
	require.NoError(t, err)
	config := f.workerConfig
	config.Runtime = service.embeddings
	config.DescriptorFingerprints = []string{provider.Descriptor().Fingerprint}
	worker, err := NewEmbeddingWorker(config)
	require.NoError(t, err)
	_, err = worker.ScanOnce(t.Context())
	require.NoError(t, err)
	jobs, err := f.catalog.EmbeddingJobsForVersionProfile(t.Context(), f.versions[0], service.profiles["current"].record.Fingerprint)
	require.NoError(t, err)
	require.Empty(t, jobs, "consent for one document must not enroll another document under the new profile")
	require.Zero(t, provider.documents.Load(), "the unselected document must not reach the new endpoint")
}

func TestEmbeddingSelectedSpaceRecoversAbandonedJob(t *testing.T) {
	t.Parallel()
	f := newEmbeddingRecoveryFixture(t)
	for _, name := range []string{"new semantic space", "existing semantic space after endpoint change"} {
		t.Run(name, func(t *testing.T) {
			provider := newRecoveryProvider(t, f.request.Descriptor)
			service := f.service(t, provider.Descriptor(), provider)
			f.grant(t, service, false)
			target := service.profiles["current"]
			version, err := f.catalog.ContentVersionByID(t.Context(), f.versions[0])
			require.NoError(t, err)
			node, err := f.catalog.NodeByID(t.Context(), version.NodeID)
			require.NoError(t, err)
			rendition, waiter, err := service.enqueueRendition(t.Context(), node, version, target, service.renditionConsentRequest(target), "")
			require.NoError(t, err)
			_, err = service.runRenditionJob(t.Context(), rendition.ID, waiter.ID)
			require.NoError(t, err)
			binding := target.portable.Embeddings[0]
			generation, err := service.chunkEmbeddingGeneration(t.Context(), version, target, binding)
			require.NoError(t, err)
			request := f.request
			request.ContentVersionID, request.Profile, request.Descriptor = version.ID, target.record, provider.Descriptor()
			request.VectorSpaceID, request.InputGeneration = target.vectorSpaces[binding.Name], generation
			request.Authorization.ProfileFingerprint, request.Authorization.DisclosureFingerprint = target.record.Fingerprint, binding.DisclosureFingerprint
			job, err := f.catalog.EnqueueEmbeddingJob(t.Context(), request)
			require.NoError(t, err)
			claim, _, found, err := f.catalog.ClaimEmbeddingWork(t.Context(), job.ID, "interrupted-selection", time.Now(), time.Minute, []string{provider.Descriptor().Fingerprint})
			require.NoError(t, err)
			require.True(t, found)
			require.NoError(t, f.catalog.AbandonEmbeddingWork(t.Context(), claim, time.Now()))
			config := f.workerConfig
			config.Runtime, config.DescriptorFingerprints = service.embeddings, []string{provider.Descriptor().Fingerprint}
			worker, err := NewEmbeddingWorker(config)
			require.NoError(t, err)
			processed, err := worker.ScanOnce(t.Context())
			require.NoError(t, err)
			require.Equal(t, 1, processed)
			status, err := f.catalog.EmbeddingJobByID(t.Context(), job.ID)
			require.NoError(t, err)
			require.Equal(t, "completed", status.State)
		})
	}
}

func TestEmbeddingUpgradeRetainsLocalSimilarityAfterConsentRevocation(t *testing.T) {
	t.Parallel()
	checkEmbeddingUpgradeRetainsLocalSimilarityAfterConsentRevocation(t, newPublicationFixture)
}

func checkEmbeddingUpgradeRetainsLocalSimilarityAfterConsentRevocation(t *testing.T, makeFixture publicationFixtureFactory) {
	t.Helper()
	f := embeddingRecoveryWithFixture(t, makeFixture)
	provider := newRecoveryProvider(t, f.request.Descriptor)
	service := f.service(t, provider.Descriptor(), provider)
	space, err := provider.VectorIdentity()
	require.NoError(t, err)
	require.Equal(t, space, service.profiles["current"].vectorSpaces[f.request.BindingID])
	for _, id := range f.versions {
		version, err := f.catalog.ContentVersionByID(t.Context(), id)
		require.NoError(t, err)
		selector := Selector{Profile: "current", NodeID: version.NodeID, ContentVersionID: version.ID}
		plan, err := service.Plan(t.Context(), selector)
		require.NoError(t, err)
		_, err = service.Start(t.Context(), StartRequest{Selector: selector, PlanFingerprint: plan.Fingerprint, Consent: true})
		require.NoError(t, err)
	}
	version, err := f.catalog.ContentVersionByID(t.Context(), f.versions[0])
	require.NoError(t, err)
	search, err := service.Search(t.Context(), SearchRequest{Profile: "current", Fence: SourceFence{VaultUID: f.catalog.VaultID(), ContentVersionIDs: []string{version.ID}}, Query: "synthetic", Mode: "semantic", Limit: 1})
	require.NoError(t, err)
	require.Len(t, search.Results, 1)
	require.Equal(t, version.ID, search.Results[0].Document.ContentVersionID)
	_, err = f.catalog.RevokeConsent(t.Context(), store.ProcessingConsentRevocationRequest{Principal: f.request.Authorization.Principal, Scope: f.request.Authorization.Scope})
	require.NoError(t, err)
	var before, after bytes.Buffer
	require.NoError(t, f.catalog.ExportMetadata(t.Context(), &before))
	service = f.service(t, provider.Descriptor(), provider)
	require.Equal(t, space, service.profiles["current"].vectorSpaces[f.request.BindingID])
	fence := SourceFence{VaultUID: f.catalog.VaultID(), ContentVersionIDs: f.versions}
	report, err := service.FindSimilar(t.Context(), SimilarRequest{Selector: Selector{Profile: "current", NodeID: version.NodeID, ContentVersionID: version.ID}, Fence: fence})
	require.NoError(t, err)
	require.Len(t, report.Results, 1)
	coverage, err := service.Coverage(t.Context(), "current", fence)
	require.NoError(t, err)
	require.Equal(t, 2, coverage.Embeddings[0].Complete)
	require.NoError(t, f.catalog.ExportMetadata(t.Context(), &after))
	require.Equal(t, before.String(), after.String())
}

func TestEmbeddingSemanticSearchAfterSecondEndpointMove(t *testing.T) {
	t.Parallel()
	checkEmbeddingSemanticSearchAfterSecondEndpointMove(t, newPublicationFixture)
}

func checkEmbeddingSemanticSearchAfterSecondEndpointMove(t *testing.T, makeFixture publicationFixtureFactory) {
	t.Helper()
	f := embeddingRecoveryWithFixture(t, makeFixture)
	first := newRecoveryProvider(t, f.request.Descriptor)
	service := f.service(t, first.Descriptor(), first)
	for _, id := range f.versions {
		version, err := f.catalog.ContentVersionByID(t.Context(), id)
		require.NoError(t, err)
		selector := Selector{Profile: "current", NodeID: version.NodeID, ContentVersionID: version.ID}
		plan, err := service.Plan(t.Context(), selector)
		require.NoError(t, err)
		_, err = service.Start(t.Context(), StartRequest{Selector: selector, PlanFingerprint: plan.Fingerprint, Consent: true})
		require.NoError(t, err)
	}
	space, err := first.VectorIdentity()
	require.NoError(t, err)
	second := newRecoveryProvider(t, f.request.Descriptor)
	require.NotEqual(t, first.Descriptor().Fingerprint, second.Descriptor().Fingerprint)
	service = f.service(t, second.Descriptor(), second)
	require.Equal(t, space, service.profiles["current"].vectorSpaces[f.request.BindingID])
	version, err := f.catalog.ContentVersionByID(t.Context(), f.versions[0])
	require.NoError(t, err)
	selector := Selector{Profile: "current", NodeID: version.NodeID, ContentVersionID: version.ID}
	plan, err := service.Plan(t.Context(), selector)
	require.NoError(t, err)
	_, err = service.Start(t.Context(), StartRequest{Selector: selector, PlanFingerprint: plan.Fingerprint, Consent: true})
	require.NoError(t, err)
	f.grant(t, service, true)
	for _, mode := range []string{"semantic", "hybrid"} {
		search, err := service.Search(t.Context(), SearchRequest{Profile: "current", Fence: SourceFence{VaultUID: f.catalog.VaultID(), ContentVersionIDs: []string{version.ID}}, Query: "synthetic", Mode: mode, Limit: 1})
		require.NoError(t, err)
		require.Len(t, search.Results, 1)
		require.Equal(t, version.ID, search.Results[0].Document.ContentVersionID)
		if mode == "hybrid" {
			require.Equal(t, 1, search.Results[0].LexicalRank)
			require.Equal(t, 1, search.Results[0].SemanticRank)
		}
	}
	require.Zero(t, second.documents.Load(), "building and searching a retained space must not re-embed its documents")
}

type rejectedEvidenceBlobs struct {
	embeddingRuntimeBlobs

	evidence string
}

func (b rejectedEvidenceBlobs) OpenContext(ctx context.Context, hash string) (io.ReadSeekCloser, error) {
	if hash == b.evidence {
		return &embeddingRuntimeReadSeekCloser{Reader: bytes.NewReader([]byte("synthetic evidence that does not match its fingerprint"))}, nil
	}
	return b.embeddingRuntimeBlobs.OpenContext(ctx, hash)
}

func TestEmbeddingReuseRejectsInvalidRetainedEvidence(t *testing.T) {
	t.Parallel()
	f := newEmbeddingRecoveryFixture(t)
	provider := newRecoveryProvider(t, f.request.Descriptor)
	service := f.service(t, provider.Descriptor(), provider)
	f.grant(t, service, false)
	target := service.profiles["current"]
	version, err := f.catalog.ContentVersionByID(t.Context(), f.versions[0])
	require.NoError(t, err)
	node, err := f.catalog.NodeByID(t.Context(), version.NodeID)
	require.NoError(t, err)
	rendition, waiter, err := service.enqueueRendition(t.Context(), node, version, target, service.renditionConsentRequest(target), "")
	require.NoError(t, err)
	_, err = service.runRenditionJob(t.Context(), rendition.ID, waiter.ID)
	require.NoError(t, err)
	binding := target.portable.Embeddings[0]
	generation, err := service.chunkEmbeddingGeneration(t.Context(), version, target, binding)
	require.NoError(t, err)
	request := f.request
	request.ContentVersionID, request.Profile, request.Descriptor = version.ID, target.record, provider.Descriptor()
	request.VectorSpaceID, request.InputGeneration = target.vectorSpaces[binding.Name], generation
	request.Authorization.ProfileFingerprint, request.Authorization.DisclosureFingerprint = target.record.Fingerprint, binding.DisclosureFingerprint
	job, err := f.catalog.EnqueueEmbeddingJob(t.Context(), request)
	require.NoError(t, err)
	config := f.workerConfig
	config.Runtime, config.DescriptorFingerprints = service.embeddings, []string{provider.Descriptor().Fingerprint}
	config.GenerationBlobs = rejectedEvidenceBlobs{embeddingRuntimeBlobs: f.blobs, evidence: generation.EvidenceFingerprint}
	worker, err := NewEmbeddingWorker(config)
	require.NoError(t, err)
	_, err = worker.ScanOnce(t.Context())
	require.NoError(t, err)
	status, err := f.catalog.EmbeddingJobByID(t.Context(), job.ID)
	require.NoError(t, err)
	require.Equal(t, "failed", status.State)
	require.Equal(t, store.EmbeddingFailureInputRejected, status.FailureCode, "invalid retained evidence must fail like the provider path instead of retrying")
	require.Zero(t, provider.documents.Load())
}

func TestSearchAllLiveEmptyScope(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"fresh without consent", "all trashed", "filter matches none", "populated without index"} {
		t.Run(name, func(t *testing.T) {
			f := newEmbeddingRecoveryFixture(t)
			f.profile.Embeddings[0].Activation = document.EmbeddingRequired
			if name != "all trashed" && name != "filter matches none" {
				catalog, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "docbank.db"))
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, catalog.Close()) })
				f.catalog = catalog
			} else if name == "all trashed" {
				for _, path := range []string{"/source.pdf", "/document-0.pdf", "/document-1.pdf"} {
					_, _, err := f.catalog.TrashPath(t.Context(), path)
					require.NoError(t, err)
				}
			}
			provider := newRecoveryProvider(t, f.request.Descriptor)
			service := f.service(t, provider.Descriptor(), provider)
			if name != "fresh without consent" {
				f.grant(t, service, true)
			}
			if name == "populated without index" {
				receipt, err := f.blobs.WriteDetailedContext(t.Context(), strings.NewReader("unprocessed synthetic text"))
				require.NoError(t, err)
				_, err = f.catalog.CreateFile(t.Context(), f.catalog.RootID(), "unprocessed.txt", receipt.Hash, receipt.Size, "text/plain", processingBlobPhysical(t, receipt))
				require.NoError(t, err)
			}
			filters := &store.SearchOptions{}
			if name == "filter matches none" {
				filters.MIMEType = "text/plain"
			}
			report, err := service.Search(t.Context(), SearchRequest{Profile: "current", Query: "synthetic", Mode: "hybrid", AllLive: filters})
			if name == "populated without index" {
				require.ErrorIs(t, err, store.ErrVectorIndexUnavailable)
				return
			}
			require.NoError(t, err)
			assert.Empty(t, report.Results)
			assert.Empty(t, report.Degradations)
			assert.Equal(t, retrieval.ModeHybrid, report.RequestedMode)
			assert.Equal(t, retrieval.ModeHybrid, report.ActualMode)
			assert.Equal(t, retrieval.Coverage{State: retrieval.CoverageComplete, BindingRequired: true}, report.Coverage)
			assert.Zero(t, provider.calls.Load())
		})
	}
	t.Run("without embedding bindings", func(t *testing.T) {
		f := newEmbeddingRecoveryFixture(t)
		f.profile.Embeddings = nil
		for _, populated := range []bool{false, true} {
			t.Run(fmt.Sprintf("populated=%t", populated), func(t *testing.T) {
				catalog := f.catalog
				if !populated {
					var err error
					catalog, err = store.Open(t.Context(), filepath.Join(t.TempDir(), "docbank.db"))
					require.NoError(t, err)
					t.Cleanup(func() { require.NoError(t, catalog.Close()) })
				}
				service, err := NewService(t.Context(), ServiceConfig{Catalog: catalog, Blobs: f.blobs,
					Gate: newTestOperationGate(), SpoolDirectory: t.TempDir(), Lifecycle: t.Context(),
					Profiles: map[string]ProfileConfig{"current": {Profile: f.profile, RenditionProvider: newWorkerProvider(t)}}})
				require.NoError(t, err)
				report, err := service.Search(t.Context(), SearchRequest{Profile: "current", Query: "synthetic", Mode: "semantic", AllLive: &store.SearchOptions{}})
				require.ErrorContains(t, err, "semantic retrieval is not configured")
				assert.Equal(t, retrieval.Report{}, report)
				for _, mode := range []retrieval.Mode{retrieval.ModeLexical, retrieval.ModeAuto} {
					t.Run(string(mode), func(t *testing.T) {
						report, err := service.Search(t.Context(), SearchRequest{Profile: "current", Query: "synthetic", Mode: string(mode), AllLive: &store.SearchOptions{}})
						require.NoError(t, err)
						assert.Equal(t, retrieval.ModeLexical, report.ActualMode)
						assert.Equal(t, retrieval.Coverage{State: retrieval.CoverageUnknown}, report.Coverage)
					})
				}
			})
		}
	})
}

func TestSearchAllLiveBeyondExplicitFenceLimit(t *testing.T) {
	t.Parallel()
	f := newEmbeddingRecoveryFixture(t)
	f.profile.Embeddings[0].Activation = document.EmbeddingRequired
	_, _, err := f.catalog.TrashPath(t.Context(), "/source.pdf")
	require.NoError(t, err)
	provider := newRecoveryProvider(t, f.request.Descriptor)
	service := f.service(t, provider.Descriptor(), provider)
	for _, id := range f.versions {
		version, err := f.catalog.ContentVersionByID(t.Context(), id)
		require.NoError(t, err)
		selector := Selector{Profile: "current", NodeID: version.NodeID, ContentVersionID: id}
		plan, err := service.Plan(t.Context(), selector)
		require.NoError(t, err)
		_, err = service.Start(t.Context(), StartRequest{Selector: selector, PlanFingerprint: plan.Fingerprint, Consent: true})
		require.NoError(t, err)
	}
	const fenceLimit = 16
	f.catalog.SetMaxSearchSourceFenceIDsForTest(fenceLimit)
	f.grant(t, service, true)
	receipt, err := f.blobs.WriteDetailedContext(t.Context(), strings.NewReader("unprocessed synthetic text"))
	require.NoError(t, err)
	for index := range fenceLimit + 1 {
		_, err := f.catalog.CreateFile(t.Context(), f.catalog.RootID(), fmt.Sprintf("extra-%d.txt", index), receipt.Hash, receipt.Size, "text/plain", processingBlobPhysical(t, receipt))
		require.NoError(t, err)
	}
	request := SearchRequest{Profile: "current", Query: "synthetic", Mode: "semantic", AllLive: &store.SearchOptions{}}
	report, err := service.Search(t.Context(), request)
	require.NoError(t, err)
	require.Len(t, report.Results, 2)
	assert.Equal(t, fenceLimit+3, report.Coverage.ScopedDocuments)
	assert.Equal(t, 2, report.Coverage.CompleteDocuments)
	assert.True(t, report.Coverage.BindingRequired)
	assert.Equal(t, retrieval.CoverageState("incomplete"), report.Coverage.State)
	for _, result := range report.Results {
		assert.Contains(t, f.versions, result.Document.ContentVersionID)
	}
	request.AllLive = &store.SearchOptions{MIMEType: "application/pdf"}
	report, err = service.Search(t.Context(), request)
	require.NoError(t, err)
	assert.Equal(t, 2, report.Coverage.ScopedDocuments)
	assert.Equal(t, 2, report.Coverage.CompleteDocuments)
	assert.Equal(t, retrieval.CoverageState("complete"), report.Coverage.State)
}

func TestEmbeddingReuseLockCancellation(t *testing.T) {
	t.Parallel()
	holds := newEmbeddingAuthorizationHolds()
	work := EmbeddingWork{VaultID: "vault"}
	unlock, err := holds.lockBuild(t.Context(), work)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = holds.lockBuild(ctx, work)
	require.ErrorIs(t, err, context.Canceled)
	unlock()
	unlock, err = holds.lockBuild(t.Context(), work)
	require.NoError(t, err)
	unlock()
}

func TestEmbeddingReuseLockSerializesIdenticalInputs(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		holds := newEmbeddingAuthorizationHolds()
		work := EmbeddingWork{VaultID: "vault"}
		unlock, err := holds.lockBuild(t.Context(), work)
		require.NoError(t, err)
		other := work
		other.VectorSpaceID = "different-space"
		releaseOther, err := holds.lockBuild(t.Context(), other)
		require.NoError(t, err)
		releaseOther()
		acquired := make(chan struct{})
		done := make(chan error, 1)
		go func() {
			release, err := holds.lockBuild(t.Context(), work)
			if err == nil {
				close(acquired)
				release()
			}
			done <- err
		}()
		synctest.Wait()
		select {
		case <-acquired:
			t.Fatal("identical work acquired a held lock")
		default:
		}
		unlock()
		require.NoError(t, <-done)
		select {
		case <-acquired:
		default:
			t.Fatal("waiting work did not acquire the lock")
		}
	})
}

func TestEmbeddingReuseInputMetadata(t *testing.T) {
	a := []document.EmbeddingInput{{HeadingPath: []string{"one"}, SourceSpans: []document.ChunkSpan{{UnitIndex: 0, CharStart: 0, CharEnd: 4}}}}
	b := []document.EmbeddingInput{{HeadingPath: []string{"one"}, SourceSpans: []document.ChunkSpan{{UnitIndex: 0, CharStart: 0, CharEnd: 4}}}}
	require.True(t, sameEmbeddingInputMetadata(a, b))
	b[0].HeadingPath = []string{"two"}
	require.False(t, sameEmbeddingInputMetadata(a, b))
	b[0].HeadingPath = []string{"one"}
	b[0].SourceSpans[0].CharEnd = 5
	require.False(t, sameEmbeddingInputMetadata(a, b))
}

func TestEmbeddingReuseProviderInputKeys(t *testing.T) {
	t.Parallel()
	descriptor := embeddingWorkerDescriptor(t)
	provider := &embeddingWorkerProvider{descriptor: descriptor}
	worker := &EmbeddingWorker{runtime: &ProviderEmbeddingRuntime{provider: provider}}
	require.False(t, worker.providerSeesOnlyRenderedInput(descriptor))
	worker.runtime = &ProviderEmbeddingRuntime{provider: &openaicompat.Client{}}
	require.True(t, worker.providerSeesOnlyRenderedInput(descriptor))
	worker.runtime = &ProviderEmbeddingRuntime{provider: &document.LocalPhotoProvider{}}
	require.True(t, worker.providerSeesOnlyRenderedInput(descriptor))
}

func TestEmbeddingReuseConcurrentBuilds(t *testing.T) {
	t.Parallel()
	f := newEmbeddingRecoveryFixture(t)
	provider := newRecoveryProvider(t, f.request.Descriptor)
	service := f.service(t, provider.Descriptor(), provider)
	data := append(mediatest.PDF(), []byte("\n% concurrent synthetic document")...)
	selectors := make([]Selector, 2)
	plans := make([]string, 2)
	for i := range selectors {
		receipt, err := f.blobs.WriteDetailedContext(t.Context(), bytes.NewReader(data))
		require.NoError(t, err)
		node, err := f.catalog.CreateFile(t.Context(), f.catalog.RootID(), fmt.Sprintf("concurrent-%d.pdf", i), receipt.Hash, receipt.Size, "application/pdf", processingBlobPhysical(t, receipt))
		require.NoError(t, err)
		selectors[i] = Selector{Profile: "current", NodeID: node.ID, ContentVersionID: node.CurrentVersionID}
		plan, err := service.Plan(t.Context(), selectors[i])
		require.NoError(t, err)
		plans[i] = plan.Fingerprint
	}
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for i := range selectors {
		wg.Go(func() {
			_, err := service.Start(t.Context(), StartRequest{Selector: selectors[i], PlanFingerprint: plans[i], Consent: true})
			errs <- err
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	require.EqualValues(t, 1, provider.documents.Load())
}

func TestEmbeddingReuseChangedInputCallsProvider(t *testing.T) {
	t.Parallel()
	f := newEmbeddingRecoveryFixture(t)
	provider := newRecoveryProvider(t, f.request.Descriptor)
	service := f.service(t, provider.Descriptor(), provider)
	data := append(mediatest.PDF(), []byte("\n% different synthetic content")...)
	receipt, err := f.blobs.WriteDetailedContext(t.Context(), bytes.NewReader(data))
	require.NoError(t, err)
	node, err := f.catalog.CreateFile(t.Context(), f.catalog.RootID(), "different.pdf", receipt.Hash, receipt.Size, "application/pdf", processingBlobPhysical(t, receipt))
	require.NoError(t, err)
	selector := Selector{Profile: "current", NodeID: node.ID, ContentVersionID: node.CurrentVersionID}
	plan, err := service.Plan(t.Context(), selector)
	require.NoError(t, err)
	_, err = service.Start(t.Context(), StartRequest{Selector: selector, PlanFingerprint: plan.Fingerprint, Consent: true})
	require.NoError(t, err)
	require.Positive(t, provider.documents.Load())
}

func TestEmbeddingReuseRequiresConsent(t *testing.T) {
	t.Parallel()
	f := newEmbeddingRecoveryFixture(t)
	provider := newRecoveryProvider(t, f.request.Descriptor)
	service := f.service(t, provider.Descriptor(), provider)
	_, err := f.catalog.RevokeConsent(t.Context(), store.ProcessingConsentRevocationRequest{Principal: f.request.Authorization.Principal, Scope: f.request.Authorization.Scope})
	require.NoError(t, err)
	version, err := f.catalog.ContentVersionByID(t.Context(), f.versions[0])
	require.NoError(t, err)
	selector := Selector{Profile: "current", NodeID: version.NodeID, ContentVersionID: version.ID}
	plan, err := service.Plan(t.Context(), selector)
	require.NoError(t, err)
	_, err = service.Start(t.Context(), StartRequest{Selector: selector, PlanFingerprint: plan.Fingerprint})
	require.ErrorIs(t, err, ErrConsentRequired)
	require.Zero(t, provider.documents.Load())
}

func TestEmbeddingReuseHonorsCurrentInputLimit(t *testing.T) {
	t.Parallel()
	f := newEmbeddingRecoveryFixture(t)
	f.profile.Embeddings = append([]document.EmbeddingBindingV1(nil), f.profile.Embeddings...)
	f.profile.Embeddings[0].MaxInputBytes = 1
	provider := newRecoveryProvider(t, f.request.Descriptor)
	service := f.service(t, provider.Descriptor(), provider)
	version, err := f.catalog.ContentVersionByID(t.Context(), f.versions[0])
	require.NoError(t, err)
	selector := Selector{Profile: "current", NodeID: version.NodeID, ContentVersionID: version.ID}
	plan, err := service.Plan(t.Context(), selector)
	require.NoError(t, err)
	_, err = service.Start(t.Context(), StartRequest{Selector: selector, PlanFingerprint: plan.Fingerprint, Consent: true})
	require.ErrorContains(t, err, "indivisible token exceeds")
	require.Zero(t, provider.documents.Load())
}

func TestEmbeddingReuseAfterStoreReopen(t *testing.T) {
	t.Parallel()
	f := newEmbeddingRecoveryFixture(t)
	require.NoError(t, f.blobs.Close())
	require.NoError(t, f.catalog.Close())
	catalog, err := store.Open(t.Context(), f.databasePath)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, catalog.Close()) })
	blobs, err := blob.New(store.NewPackCatalog(catalog), filepath.Join(filepath.Dir(f.databasePath), "blobs"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, blobs.Close()) })
	f.catalog, f.blobs = catalog, blobs
	provider := newRecoveryProvider(t, f.request.Descriptor)
	service := f.service(t, provider.Descriptor(), provider)
	data := append(mediatest.PDF(), []byte("\n% synthetic document 0")...)
	receipt, err := blobs.WriteDetailedContext(t.Context(), bytes.NewReader(data))
	require.NoError(t, err)
	node, err := catalog.CreateFile(t.Context(), catalog.RootID(), "reopened.pdf", receipt.Hash, receipt.Size, "application/pdf", processingBlobPhysical(t, receipt))
	require.NoError(t, err)
	selector := Selector{Profile: "current", NodeID: node.ID, ContentVersionID: node.CurrentVersionID}
	plan, err := service.Plan(t.Context(), selector)
	require.NoError(t, err)
	job, err := service.Start(t.Context(), StartRequest{Selector: selector, PlanFingerprint: plan.Fingerprint, Consent: true})
	require.NoError(t, err)
	require.Len(t, job.EmbeddingJobIDs, 1)
	status, err := catalog.EmbeddingJobByID(t.Context(), job.EmbeddingJobIDs[0])
	require.NoError(t, err)
	require.Equal(t, "completed", status.State)
	require.Positive(t, status.ReusedRows)
	require.Zero(t, provider.documents.Load())
}

func TestEmbeddingReuseDirectFileProviders(t *testing.T) {
	t.Parallel()
	for _, provider := range []document.EmbeddingProvider{&cohere.Client{}, &gemini.Client{}} {
		t.Run(fmt.Sprintf("%T", provider), func(t *testing.T) {
			worker := &EmbeddingWorker{runtime: &ProviderEmbeddingRuntime{provider: provider}}
			require.True(t, worker.providerSeesOnlyRenderedInput(provider.Descriptor()), "provider must allow identical original files with different version IDs to reuse")
		})
	}
}
