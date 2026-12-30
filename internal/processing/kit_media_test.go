package processing

import (
	"bytes"
	"compress/zlib"
	"context"
	"crypto/sha256"
	"encoding/json/v2"
	"errors"
	"fmt"
	"image/color"
	"maps"
	"math"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kenn-io/kennembed/embedserver"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/media"
	"go.kenn.io/docbank/document/media/mediatest"
	"go.kenn.io/docbank/document/openaicompat"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/retrieval"
	"go.kenn.io/kit/embedclient"
	"go.kenn.io/kit/embedconfig"
)

type kitMediaBackend struct {
	mu     sync.Mutex
	hashes map[[32]byte]string
	labels []string
	inputs []embedclient.Input
}

func (b *kitMediaBackend) Encode(_ context.Context, _ int, inputs []embedclient.Input) ([][]float32, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	vectors := make([][]float32, len(inputs))
	for i, input := range inputs {
		b.inputs = append(b.inputs, input)
		label := b.hashes[sha256.Sum256(input.Data)]
		if label == "" {
			for _, candidate := range b.labels {
				if strings.Contains(input.Text, candidate) {
					label = candidate
					break
				}
			}
		}
		index := slices.Index(b.labels, label)
		if index < 0 {
			return nil, errors.New("unrecognized synthetic input")
		}
		angle := float64(index) * math.Pi / 6
		vectors[i] = []float32{float32(math.Cos(angle)), float32(math.Sin(angle))}
	}
	return vectors, nil
}
func (b *kitMediaBackend) recorded() []embedclient.Input {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]embedclient.Input(nil), b.inputs...)
}

type kitMediaResolver struct{ provider document.EmbeddingProvider }

func (r kitMediaResolver) ResolveQueryEncoder(_ context.Context, _ document.EmbeddingDescriptor) (document.EmbeddingProvider, error) {
	return r.provider, nil
}

// PDF FlateDecode streams use zlib. The scan shares one image across its pages.
func kitFlateScan(t *testing.T, pages, width, height int) []byte {
	t.Helper()
	var compressed bytes.Buffer
	writer := zlib.NewWriter(&compressed)
	_, err := writer.Write(bytes.Repeat([]byte{255}, width*height*3))
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	objects := []string{"<< /Type /Catalog /Pages 2 0 R >>", "", fmt.Sprintf("<< /Type /XObject /Subtype /Image /Width %d /Height %d /ColorSpace /DeviceRGB /BitsPerComponent 8 /Length %d /Filter /FlateDecode >>\nstream\n%s\nendstream", width, height, compressed.Len(), compressed.Bytes())}
	kids := make([]string, 0, pages)
	for range pages {
		page := len(objects) + 1
		kids = append(kids, fmt.Sprintf("%d 0 R", page))
		content := "q 100 0 0 100 0 0 cm /Im Do Q"
		objects = append(objects, fmt.Sprintf("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 100 100] /Resources << /XObject << /Im 3 0 R >> >> /Contents %d 0 R >>", page+1), fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(content), content))
	}
	objects[1] = fmt.Sprintf("<< /Type /Pages /Kids [%s] /Count %d >>", strings.Join(kids, " "), pages)
	return mediatest.PDFObjects("synthetic", objects)
}

func TestKitMediaFallbackEligibility(t *testing.T) {
	t.Parallel()
	fixture := newPublicationFixture(t)
	descriptor := embeddingWorkerDescriptor(t)
	descriptor.ID = openaicompat.ProviderID
	binding := document.EmbeddingBindingV1{Name: "kit", InputKind: document.EmbeddingInputOriginalFile, MaxInputBytes: media.MaxBytes, DisclosureFingerprint: workerHash("disclosure")}
	profile := configuredProfile{record: fixture.profile, embedders: map[string]document.EmbeddingProvider{"kit": localTextEmbeddingProvider{descriptor: descriptor}}}
	service := Service{blobs: fixture.blobs}
	for _, tc := range []struct {
		name, mediaType string
		data            []byte
		eligible        bool
	}{
		{"image", "image/png", mediatest.PNG(2, 2, color.White), true},
		{"seven pages", "application/pdf", kitFlateScan(t, 7, 8, 8), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			receipt, err := fixture.blobs.WriteDetailedContext(t.Context(), bytes.NewReader(tc.data))
			require.NoError(t, err)
			require.NoError(t, fixture.catalog.RecordRenditionBlob(t.Context(), receipt.Hash, receipt.Size, processingBlobPhysical(t, receipt)))
			eligible, err := service.kitMediaEligible(t.Context(), corestore.ContentVersion{BlobHash: receipt.Hash, Size: receipt.Size, MimeType: tc.mediaType}, profile, binding)
			require.NoError(t, err)
			require.Equal(t, tc.eligible, eligible)
		})
	}
	// Unrelated types are refused before the blob is read; the hash names no blob.
	missing := corestore.ContentVersion{BlobHash: strings.Repeat("a", 64), Size: 100}
	for _, mediaType := range []string{"text/plain", "audio/mpeg", "application/octet-stream"} {
		missing.MimeType = mediaType
		eligible, err := service.kitMediaEligible(t.Context(), missing, profile, binding)
		require.NoError(t, err, mediaType)
		require.False(t, eligible)
	}
}

func kitMediaFallbackFixture(t *testing.T) (publicationFixture, *Service, processingstore.EmbeddingJobRequest, corestore.ContentVersion) {
	t.Helper()
	fixture, fake, _, original := newRealEmbeddingWorker(t, document.EmbeddingInputOriginalFile)
	var portable document.ProcessingProfileV1
	require.NoError(t, json.Unmarshal(original.Profile.CanonicalProfile, &portable))
	portable.Rendition = nil
	portable.RetentionDisclosure.RetainSanitizedMarkdown = false
	portable.RetentionDisclosure.RetainProviderMarkdown = false
	portable.Embeddings[0].Activation = document.EmbeddingRequired
	fallback := portable.Embeddings[0]
	fallback.Name = "fallback"
	portable.Embeddings[0].MediaFallbackBinding = fallback.Name
	portable.Embeddings = append(portable.Embeddings, fallback)
	provider := &embeddingWorkerProvider{runtime: fake.runtime, binding: original.BindingID, descriptor: original.Descriptor}
	service, err := NewService(t.Context(), ServiceConfig{Catalog: fixture.catalog, Blobs: fixture.blobs,
		Gate: newWorkerTestGate(), SpoolDirectory: t.TempDir(), Lifecycle: t.Context(),
		Principal: original.Authorization.Principal, Scope: original.Authorization.Scope,
		Profiles: map[string]ProfileConfig{"media": {Profile: portable,
			EmbeddingProviders: map[string]document.EmbeddingProvider{original.BindingID: provider, "fallback": provider}}}})
	require.NoError(t, err)
	t.Cleanup(service.Stop)
	version, err := fixture.catalog.ContentVersionByID(t.Context(), original.ContentVersionID)
	require.NoError(t, err)
	return fixture, service, original, version
}

func TestKitMediaFallbackStatus(t *testing.T) {
	t.Parallel()
	_, service, original, version := kitMediaFallbackFixture(t)
	selector := Selector{NodeID: version.NodeID, ContentVersionID: version.ID, Profile: "media"}
	plan, err := service.Plan(t.Context(), selector)
	require.NoError(t, err)
	_, err = service.Start(t.Context(), StartRequest{Selector: selector, PlanFingerprint: plan.Fingerprint, Consent: true})
	require.NoError(t, err)
	fingerprint := service.profiles["media"].record.Fingerprint
	status, err := service.profileStatus(t.Context(), "test", fingerprint, nil, []processingstore.EmbeddingJobStatus{{BindingID: "fallback", State: "completed"}})
	require.NoError(t, err)
	require.Equal(t, "completed", status.State)
	status, err = service.profileStatus(t.Context(), "test", fingerprint, nil, nil)
	require.NoError(t, err)
	require.Equal(t, "partial", status.State)
	status, err = service.profileStatus(t.Context(), "kit-job", fingerprint, nil, []processingstore.EmbeddingJobStatus{
		{ID: "kit-job", BindingID: original.BindingID, State: "completed", Activation: document.EmbeddingRequired},
		{ID: "old-fallback", BindingID: "fallback", State: "failed", Activation: document.EmbeddingRequired, FailureCode: processingstore.EmbeddingFailureAuthorization},
	})
	require.NoError(t, err)
	require.Equal(t, "completed", status.State, "a completed media job is independent of an older failed alternative")
	status, err = service.profileStatus(t.Context(), "old-fallback", fingerprint, nil, []processingstore.EmbeddingJobStatus{
		{ID: "kit-job", BindingID: original.BindingID, State: "completed", Activation: document.EmbeddingRequired},
		{ID: "old-fallback", BindingID: "fallback", State: "failed", Activation: document.EmbeddingRequired, FailureCode: processingstore.EmbeddingFailureAuthorization},
	})
	require.NoError(t, err)
	require.Equal(t, "failed", status.State, "a requested failed job remains visible")
	withOtherRequired := service.profiles["media"].portable
	otherRequired := withOtherRequired.Embeddings[0]
	otherRequired.Name, otherRequired.MediaFallbackBinding = "other-required", ""
	withOtherRequired.Embeddings = append(slices.Clone(withOtherRequired.Embeddings), otherRequired)
	require.True(t, missingRequiredEmbedding(withOtherRequired, []processingstore.EmbeddingJobStatus{{BindingID: "fallback", State: "completed"}}))
}

type cancelInspectionProvider struct {
	document.EmbeddingProvider

	cancel context.CancelFunc
}

func (p cancelInspectionProvider) Descriptor() document.EmbeddingDescriptor {
	descriptor := p.EmbeddingProvider.Descriptor()
	p.cancel()
	return descriptor
}

func TestKitMediaFallbackCoverage(t *testing.T) {
	t.Parallel()
	fixture, service, original, version := kitMediaFallbackFixture(t)
	missing := "00000000-0000-4000-8000-000000000001"
	stale, err := service.Coverage(t.Context(), "media", SourceFence{VaultUID: fixture.catalog.VaultID(), ContentVersionIDs: []string{version.ID, missing}})
	require.NoError(t, err)
	for _, binding := range stale.Embeddings {
		require.Equal(t, 1, binding.Stale)
	}
	selector := Selector{NodeID: version.NodeID, ContentVersionID: version.ID, Profile: "media"}
	plan, err := service.Plan(t.Context(), selector)
	require.NoError(t, err)
	_, err = service.Start(t.Context(), StartRequest{Selector: selector, PlanFingerprint: plan.Fingerprint, Consent: true})
	require.NoError(t, err)
	coverage, err := service.Coverage(t.Context(), "media", SourceFence{VaultUID: fixture.catalog.VaultID(), ContentVersionIDs: []string{version.ID}})
	require.NoError(t, err)
	require.Equal(t, "complete", coverage.State)
	var pending []string
	for i := range 4 {
		data, mime := mediatest.PNG(16, 16, color.Black), "image/png"
		if i%2 != 0 {
			data, mime = kitFlateScan(t, 7, 8, 8), "application/pdf"
		}
		written, err := fixture.blobs.WriteDetailedContext(t.Context(), bytes.NewReader(data))
		require.NoError(t, err)
		node, err := fixture.catalog.CreateFile(t.Context(), fixture.catalog.RootID(), fmt.Sprintf("pending-%d", i), written.Hash, written.Size, mime, processingBlobPhysical(t, written))
		require.NoError(t, err)
		pending = append(pending, node.CurrentVersionID)
	}
	pendingCoverage, err := service.Coverage(t.Context(), "media", SourceFence{VaultUID: fixture.catalog.VaultID(), ContentVersionIDs: pending})
	require.NoError(t, err)
	require.Len(t, pendingCoverage.Embeddings, 2)
	for _, binding := range pendingCoverage.Embeddings {
		require.Equal(t, 2, binding.Total)
		require.Equal(t, 2, binding.Unavailable)
	}
	damagedData := mediatest.PNG(24, 24, color.White)
	damaged, err := fixture.blobs.WriteDetailedContext(t.Context(), bytes.NewReader(damagedData))
	require.NoError(t, err)
	damagedNode, err := fixture.catalog.CreateFile(t.Context(), fixture.catalog.RootID(), "damaged.png", damaged.Hash, damaged.Size, "image/png", processingBlobPhysical(t, damaged))
	require.NoError(t, err)
	damagedData[len(damagedData)-1] ^= 1
	path := filepath.Join(filepath.Dir(fixture.databasePath), "blobs", damaged.Hash[:2], damaged.Hash)
	require.NoError(t, os.WriteFile(path, damagedData, 0600))
	damagedCoverage, err := service.Coverage(t.Context(), "media", SourceFence{VaultUID: fixture.catalog.VaultID(), ContentVersionIDs: []string{version.ID, damagedNode.CurrentVersionID}})
	require.NoError(t, err)
	require.Len(t, damagedCoverage.Embeddings, 2)
	for _, binding := range damagedCoverage.Embeddings {
		require.Equal(t, 1, binding.Unavailable)
		if binding.Name == original.BindingID {
			require.Equal(t, 2, binding.Total)
			require.Equal(t, 1, binding.Complete)
		} else {
			require.Equal(t, "fallback", binding.Name)
			require.Equal(t, 1, binding.Total)
		}
	}
	canceled, cancel := context.WithCancel(t.Context())
	defer cancel()
	profile := service.profiles["media"]
	profile.embedders = maps.Clone(profile.embedders)
	profile.embedders[original.BindingID] = cancelInspectionProvider{EmbeddingProvider: profile.embedders[original.BindingID], cancel: cancel}
	_, err = service.coverageSkippedBindings(canceled, damagedNode.CurrentVersionID, profile)
	require.ErrorIs(t, err, context.Canceled)
	other, err := fixture.blobs.WriteDetailedContext(t.Context(), bytes.NewReader(mediatest.PNG(16, 16, color.Black)))
	require.NoError(t, err)
	otherNode, err := fixture.catalog.CreateFile(t.Context(), fixture.catalog.RootID(), "missing.png", other.Hash, other.Size, "image/png", processingBlobPhysical(t, other))
	require.NoError(t, err)
	require.NoError(t, fixture.blobs.Remove(other.Hash))
	missingCoverage, err := service.Coverage(t.Context(), "media", SourceFence{VaultUID: fixture.catalog.VaultID(), ContentVersionIDs: []string{version.ID, otherNode.CurrentVersionID}})
	require.NoError(t, err)
	require.Len(t, missingCoverage.Embeddings, 2)
	for _, binding := range missingCoverage.Embeddings {
		if binding.Name == original.BindingID {
			require.Equal(t, 2, binding.Total)
			require.Equal(t, 1, binding.Complete)
		} else {
			require.Equal(t, "fallback", binding.Name)
			require.Equal(t, 1, binding.Total)
		}
		require.Equal(t, 1, binding.Unavailable)
	}
}

func TestKitMediaFallbackStartAndSimilarity(t *testing.T) {
	t.Parallel()
	fixture, service, original, version := kitMediaFallbackFixture(t)
	selector := Selector{NodeID: version.NodeID, ContentVersionID: version.ID, Profile: "media"}
	plan, err := service.Plan(t.Context(), selector)
	require.NoError(t, err)
	job, err := service.Start(t.Context(), StartRequest{Selector: selector, PlanFingerprint: plan.Fingerprint, Consent: true})
	require.NoError(t, err)
	status, err := service.Status(t.Context(), job.ID)
	require.NoError(t, err)
	require.Equal(t, "completed", status.State)
	require.Equal(t, 1, status.CompletedBindings)
	retained, err := fixture.blobs.WriteDetailedContext(t.Context(), bytes.NewReader(kitFlateScan(t, 7, 8, 8)))
	require.NoError(t, err)
	retainedNode, err := fixture.catalog.CreateFile(t.Context(), fixture.catalog.RootID(), "retained.pdf", retained.Hash, retained.Size, "application/pdf", processingBlobPhysical(t, retained))
	require.NoError(t, err)
	retainedSelector := Selector{NodeID: retainedNode.ID, ContentVersionID: retainedNode.CurrentVersionID, Profile: "media"}
	retainedPlan, err := service.Plan(t.Context(), retainedSelector)
	require.NoError(t, err)
	_, err = service.Start(t.Context(), StartRequest{Selector: retainedSelector, PlanFingerprint: retainedPlan.Fingerprint, Consent: true})
	require.NoError(t, err)
	require.NoError(t, fixture.blobs.Remove(retained.Hash))
	retainedSimilar, err := service.FindSimilar(t.Context(), SimilarRequest{Selector: retainedSelector, Fence: SourceFence{VaultUID: fixture.catalog.VaultID(), ContentVersionIDs: []string{retainedNode.CurrentVersionID}}})
	require.NoError(t, err)
	require.Equal(t, "fallback", retainedSimilar.BindingID)
	require.Nil(t, retainedSimilar.MissingCoverage)
	similar, err := service.FindSimilar(t.Context(), SimilarRequest{Selector: selector, Fence: SourceFence{VaultUID: fixture.catalog.VaultID(), ContentVersionIDs: []string{version.ID}}})
	require.NoError(t, err)
	require.Equal(t, original.BindingID, similar.BindingID)
	t.Run("mixed profile", func(t *testing.T) {
		mediaService := service
		descriptor := embeddingWorkerDescriptor(t)
		descriptor.ModelRevision, descriptor.Fingerprint = "text-v1", ""
		descriptor, err := document.NewEmbeddingDescriptor(descriptor)
		require.NoError(t, err)
		_, textSetup := newLocalTextBackfillFixture(t, newWorkerProvider(t), localTextEmbeddingProvider{descriptor: descriptor})
		text := textSetup.Service.profiles["pdf"]
		portable := text.portable
		portable.Embeddings = append(slices.Clone(portable.Embeddings), mediaService.profiles["media"].portable.Embeddings...)
		service, err := NewService(t.Context(), ServiceConfig{Catalog: fixture.catalog, Blobs: fixture.blobs, Gate: newWorkerTestGate(), SpoolDirectory: t.TempDir(), Profiles: map[string]ProfileConfig{"mixed": {Profile: portable, RenditionProvider: text.provider, EmbeddingProviders: map[string]document.EmbeddingProvider{"chunk": text.embedders["chunk"], original.BindingID: mediaService.profiles["media"].embedders[original.BindingID], "fallback": mediaService.profiles["media"].embedders["fallback"]}, Tokenizers: text.tokenizers}}})
		require.NoError(t, err)
		t.Cleanup(service.Stop)
		selector := Selector{Profile: "mixed", NodeID: version.NodeID, ContentVersionID: version.ID}
		plan, err := service.Plan(t.Context(), selector)
		require.NoError(t, err)
		_, err = service.Start(t.Context(), StartRequest{Selector: selector, PlanFingerprint: plan.Fingerprint, Consent: true, runOptions: processingRunOptions{directOnly: true}})
		require.NoError(t, err)
		require.NoError(t, fixture.blobs.Remove(version.BlobHash))
		report, err := service.FindSimilar(t.Context(), SimilarRequest{Selector: selector, Fence: SourceFence{VaultUID: fixture.catalog.VaultID(), ContentVersionIDs: []string{version.ID}}})
		require.NoError(t, err)
		require.Equal(t, original.BindingID, report.BindingID)
		require.Nil(t, report.MissingCoverage)
	})
}

func TestKitMediaIndexAndSearch(t *testing.T) {
	t.Parallel()
	items := []struct {
		name, media, label string
		data               []byte
	}{
		{"white.jpg", "image/jpeg", "amber", mediatest.JPEG(2, 2, color.White)},
		{"image.webp", "image/webp", "birch", mediatest.WebP(16, 16)},
		{"scan.pdf", "application/pdf", "grove", kitFlateScan(t, 6, 4096, 1707)},
		{"green.mp4", "video/mp4", "ember", mediatest.H265MP4()},
	}
	backend := &kitMediaBackend{hashes: make(map[[32]byte]string)}
	for _, item := range items {
		backend.labels = append(backend.labels, item.label)
		backend.hashes[sha256.Sum256(item.data)] = item.label
	}
	server := httptest.NewServer(embedserver.Handler(backend, []string{"gemini-embedding-2"}))
	defer server.Close()
	descriptor := embeddingWorkerDescriptor(t)
	contract, err := document.NewModelInputContract(document.ModelInputContractConfig{Profile: document.ModelInputProfileNomic})
	require.NoError(t, err)
	descriptor.ModelInput, descriptor.CompatibilityID = contract, contract.CompatibilityID
	descriptor.ID, descriptor.TrustBoundary = openaicompat.ProviderID, document.EmbeddingTrustOperatorNetwork
	descriptor.DocumentFormatter, descriptor.QueryFormatter = openaicompat.DocumentFormatterV1, openaicompat.QueryFormatterV1
	descriptor.InputKinds = []document.EmbeddingInputKind{document.EmbeddingInputOriginalFile}
	descriptor.Model = "gemini-embedding-2"
	profile := openaicompat.Profile{API: embedconfig.APIKit, Origin: server.URL, Descriptor: descriptor, ModelInput: contract, DeploymentEpoch: descriptor.ModelRevision, RequestTimeout: time.Second, MaxBatchItems: 8, MaxInputBytes: 64 << 20, MaxRequestBytes: 96 << 20, MaxResponseBytes: 1 << 20}
	profile.Descriptor.PolicyFingerprint, err = openaicompat.PolicyFingerprint(profile)
	require.NoError(t, err)
	profile.Descriptor, err = document.NewEmbeddingDescriptor(profile.Descriptor)
	require.NoError(t, err)
	provider, err := openaicompat.New(profile, nil, server.Client())
	require.NoError(t, err)
	fixture, _, _, request, config := embeddingWorkerWithDescriptorFixture(t, newPublicationFixture, document.EmbeddingInputOriginalFile, &profile.Descriptor)
	var portable document.ProcessingProfileV1
	require.NoError(t, json.Unmarshal(request.Profile.CanonicalProfile, &portable))
	portable.Embeddings[0].MaxInputBytes = 64 << 20
	canonical, fingerprints, err := document.CanonicalProfile(portable)
	require.NoError(t, err)
	fixture.profile.CanonicalProfile, fixture.profile.Fingerprint = canonical, fingerprints.Profile
	fixture.profile.RenditionRequestFingerprint = fingerprints.RenditionRequest
	fixture.profile.RetentionDisclosureFingerprint = fingerprints.RetentionDisclosure
	staged := fixture.stage(t, publicationIDs{build: "aa", attachment: "bb"}, "synthetic evidence", "Example")
	publisher, err := NewArtifactPublisher(fixture.catalog, fixture.blobs)
	require.NoError(t, err)
	_, err = publisher.PublishRendition(t.Context(), staged)
	require.NoError(t, err)
	request.Profile = fixture.profile
	request.InputGeneration.ProcessingProfileFingerprint = fingerprints.Profile
	request.Authorization.ProfileFingerprint = fingerprints.Profile
	_, err = fixture.catalog.GrantConsent(t.Context(), processingstore.ProcessingConsentGrantRequest{
		Principal: request.Authorization.Principal, Scope: request.Authorization.Scope,
		ProfileFingerprint: fingerprints.Profile, DisclosureFingerprint: request.Authorization.DisclosureFingerprint,
		InputClasses: request.Authorization.InputClasses, RetainedArtifactClasses: request.Authorization.RetainedArtifactClasses,
	})
	require.NoError(t, err)
	runtime, err := NewProviderEmbeddingRuntime(provider, fixture.blobs, t.TempDir(), func(error) (EmbeddingProviderFailure, time.Duration) { return EmbeddingProviderPermanent, 0 })
	require.NoError(t, err)
	config.Runtime = runtime
	worker, err := NewEmbeddingWorker(config)
	require.NoError(t, err)
	enqueue := func(i int, name, media string, data []byte) (string, processingstore.EmbeddingJobStatus) {
		t.Helper()
		receipt, err := fixture.blobs.WriteDetailedContext(t.Context(), bytes.NewReader(data))
		require.NoError(t, err)
		node, err := fixture.catalog.CreateFile(t.Context(), fixture.catalog.RootID(), name, receipt.Hash, receipt.Size, media, processingBlobPhysical(t, receipt))
		require.NoError(t, err)
		work := request
		work.ContentVersionID = node.CurrentVersionID
		work.InputGeneration.SourceVersionID = node.CurrentVersionID
		work.InputGeneration.ID = workerHash(fmt.Sprintf("kit-media-%d", i))
		work.InputGeneration.GenerationChecksum = receipt.Hash
		work.InputGeneration.Inputs = []processingstore.EmbeddingInputReference{{ID: node.CurrentVersionID, RenderedChecksum: receipt.Hash}}
		job, err := fixture.catalog.EnqueueEmbeddingJob(t.Context(), work)
		require.NoError(t, err)
		_, err = worker.ScanOnce(t.Context())
		require.NoError(t, err)
		status, err := fixture.catalog.EmbeddingJobByID(t.Context(), job.ID)
		require.NoError(t, err)
		return node.CurrentVersionID, status
	}
	ids := make([]string, len(items))
	for i, item := range items {
		var status processingstore.EmbeddingJobStatus
		ids[i], status = enqueue(i, item.name, item.media, item.data)
		require.Equal(t, "completed", status.State, "%s: %+v", item.name, status)
		if i == 0 {
			before := len(backend.recorded())
			for j, rejectedItem := range []struct {
				name, media string
				data        []byte
			}{
				{"seven.pdf", "application/pdf", kitFlateScan(t, 7, 8, 8)},
				{"long.mp4", "video/mp4", mediatest.H264LongMP4()},
			} {
				_, rejected := enqueue(len(items)+j, rejectedItem.name, rejectedItem.media, rejectedItem.data)
				require.Equal(t, "failed", rejected.State, rejectedItem.name)
				require.Equal(t, processingstore.EmbeddingFailureInputRejected, rejected.FailureCode, rejectedItem.name)
				require.Len(t, backend.recorded(), before)
			}
		}
	}
	require.Len(t, backend.recorded(), len(items))
	spaces, err := fixture.catalog.ListVectorIndexSpaces(t.Context())
	require.NoError(t, err)
	require.Len(t, spaces, 1)
	index, err := NewIndexWorker(IndexWorkerConfig{Catalog: fixture.catalog, Mutate: newTestOperationGate().MutateContext, Owner: "kit-test", BuildLease: time.Minute, ReaderLease: time.Minute, IdleDelay: time.Millisecond, ReadVectorSet: func(ctx context.Context, member processingstore.VectorIndexMember) ([]byte, error) {
		return fixture.catalog.ReadVectorIndexVectorSet(ctx, fixture.blobs, member)
	}})
	require.NoError(t, err)
	_, err = index.Rebuild(t.Context(), spaces[0])
	require.NoError(t, err)
	searcher, err := retrieval.NewSearcher(retrieval.SearcherConfig{Backend: fixture.catalog, Encoders: kitMediaResolver{provider}, Owner: "kit-test", LeaseDuration: time.Minute})
	require.NoError(t, err)
	for i, item := range items {
		report, err := searcher.Search(t.Context(), retrieval.Query{Text: item.label, Mode: retrieval.ModeSemantic, Limit: 10, ProcessingProfileFingerprint: request.Profile.Fingerprint, BindingID: request.BindingID, Authorization: document.EmbeddingAuthorization{ProviderID: profile.Descriptor.ID, DescriptorFingerprint: profile.Descriptor.Fingerprint, PolicyFingerprint: profile.Descriptor.PolicyFingerprint, MaxBatchItems: 1, MaxInputBytes: 1 << 20, MaxResponseBytes: 1 << 20}})
		require.NoError(t, err)
		var resultIDs []string
		for _, result := range report.Results {
			resultIDs = append(resultIDs, result.Document.ContentVersionID)
		}
		require.Contains(t, resultIDs, ids[i], item.label)
	}
}

func TestKitMediaLimitBeforeBlobRead(t *testing.T) {
	t.Parallel()
	openError := errors.New("synthetic open")
	for _, tc := range []struct {
		name, providerID string
		size             int64
		rejected         bool
	}{
		{"kit over limit", openaicompat.ProviderID, media.MaxBytes + 1, true},
		{"kit at limit", openaicompat.ProviderID, media.MaxBytes, false},
		{"other", "synthetic", media.MaxBytes + 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			descriptor := embeddingWorkerDescriptor(t)
			descriptor.ID = tc.providerID
			blobs := &embeddingRuntimeTestBlobs{openErr: openError}
			provider := &embeddingWorkerProvider{descriptor: descriptor}
			runtime, err := NewProviderEmbeddingRuntime(provider, blobs, t.TempDir(), func(error) (EmbeddingProviderFailure, time.Duration) { return EmbeddingProviderPermanent, 0 })
			require.NoError(t, err)
			work := EmbeddingWork{Descriptor: descriptor, Binding: document.EmbeddingBindingV1{InputKind: document.EmbeddingInputOriginalFile, MaxInputBytes: 64 << 20}, SourceBytes: tc.size, SourceMediaType: "application/pdf"}
			_, err = runtime.Prepare(t.Context(), work)
			if tc.rejected {
				require.ErrorIs(t, err, ErrEmbeddingInputRejected)
				require.Zero(t, blobs.opens)
			} else {
				require.ErrorIs(t, err, openError)
				require.Equal(t, 1, blobs.opens)
			}
		})
	}
}
