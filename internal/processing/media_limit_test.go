package processing

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/docling"
	"go.kenn.io/docbank/document/media/mediatest"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
)

func TestMediaMaxBytesAllowsSuppliedMedia(t *testing.T) {
	t.Parallel()
	for _, maximum := range []int64{-1, 0, 1 << 30, 4 << 30, (4 << 30) + 1} {
		t.Run(strconv.FormatInt(maximum, 10), func(t *testing.T) {
			fixture := newPublicationFixture(t)
			node := storeFile(t, fixture.catalog, fixture.blobs, "call.wav", mediatest.WAV(), "audio/wav")
			service, err := NewService(t.Context(), ServiceConfig{Catalog: fixture.catalog, Blobs: fixture.blobs,
				Gate: newWorkerTestGate(), SpoolDirectory: t.TempDir(), MediaMaxBytes: maximum,
			})
			if maximum < 0 || maximum > 4<<30 {
				require.ErrorContains(t, err, "media byte limit")
				return
			}
			require.NoError(t, err)
			receipt := mustSubmitSuppliedMedia(t, service, SuppliedMediaRequest{
				OperationID: "00000000-0000-4000-8000-000000000703", Filename: "call.wav",
				MediaType: "audio/wav", SHA256: node.BlobHash, ByteLength: node.Size,
				ExistingContentVersionID: node.CurrentVersionID,
				Occurrence:               MediaOccurrenceInput{Ref: "message", Revision: "1"},
			})
			require.Equal(t, node.CurrentVersionID, receipt.ContentVersionID)
		})
	}
}

func TestStageMediaFourGiBCeiling(t *testing.T) {
	t.Parallel()
	raw := mediatest.WAV()
	_, err := stageMedia(t.Context(), bytes.NewReader(raw), io.Discard, int64(len(raw)), 4<<30, processingHash(string(raw)))
	require.NoError(t, err)
	_, err = stageMedia(t.Context(), bytes.NewReader(raw), io.Discard, (4<<30)+1, 4<<30, processingHash(string(raw)))
	require.ErrorContains(t, err, "byte_limit")
}

func TestAudioAdmissionUsesSmallerCeilingAndProfile(t *testing.T) {
	t.Parallel()
	f := newPublicationFixture(t)
	_, profile := mustSuppliedMediaProfile(t, f.catalog, f.blobs, "synthetic:operator")
	configured := configuredProfile{portable: profile.Profile, provider: profile.RenditionProvider, mediaMaxBytes: 3 << 30}
	admitted := func(filename, mediaType string, size int64) int64 {
		version := corestore.ContentVersion{MimeType: mediaType, Size: size}
		return admittedSourceBytes(inspectionPolicy(filename, version, configured), configured)
	}
	require.Equal(t, int64(3<<30), admitted("call.wav", "audio/wav", 2<<30))
	configured.portable.Rendition.MaxDocumentBytes = 2 << 30
	require.Equal(t, int64(2<<30), admitted("call.wav", "audio/wav", 2<<30))
	configured.mediaMaxBytes = 64
	require.Equal(t, int64(1<<30), admitted("notes.txt", "text/plain", 2<<30), "the media ceiling does not bound documents")
}

func TestSmallAudioKeepsDocumentInspectionBound(t *testing.T) {
	t.Parallel()
	f := newPublicationFixture(t)
	_, profile := mustSuppliedMediaProfile(t, f.catalog, f.blobs, "synthetic:operator")
	// A custom profile above 1 GiB queued audio work under the 1 GiB inspection
	// bound before WAV and MP3 could stream past it. Small sources must keep
	// that policy so their queued execution identities still match.
	configured := configuredProfile{portable: profile.Profile, provider: profile.RenditionProvider, mediaMaxBytes: 4 << 30}
	configured.portable.Rendition.MaxDocumentBytes = 2 << 30
	for _, size := range []int64{64, 1 << 30} {
		policy := inspectionPolicy("call.wav", corestore.ContentVersion{MimeType: "audio/wav", Size: size}, configured)
		require.Equal(t, int64(1<<30), policy.MaxSourceBytes, "size %d", size)
		require.Equal(t, int64(1<<30), policy.MaxExpandedBytes, "size %d", size)
		require.Equal(t, int64(1<<30), policy.MaxEntryBytes, "size %d", size)
	}
	large := inspectionPolicy("call.wav", corestore.ContentVersion{MimeType: "audio/wav", Size: (1 << 30) + 1}, configured)
	require.Equal(t, int64(2<<30), large.MaxSourceBytes)
}

func TestConfiguredCeilingAppliesToRetainedAudioPlanAndRuntime(t *testing.T) {
	t.Parallel()
	f := newPublicationFixture(t)
	raw := mediatest.WAV()
	node := storeFile(t, f.catalog, f.blobs, "call.wav", raw, "audio/wav")
	name, profile := mustSuppliedMediaProfile(t, f.catalog, f.blobs, "synthetic:operator")
	service := mustService(t, ServiceConfig{Catalog: f.catalog, Blobs: f.blobs, Gate: newWorkerTestGate(), SpoolDirectory: t.TempDir(), MediaMaxBytes: 64, Profiles: map[string]ProfileConfig{name: profile}})
	plan := mustPlan(t, service, Selector{NodeID: node.ID, ContentVersionID: node.CurrentVersionID, Profile: name})
	require.Equal(t, "source_bytes_exceeded", plan.RenditionIneligibleReason)
	work := processingstore.RenditionJobWork{Profile: service.profiles[name].record, Job: processingstore.RenditionJob{SourceSHA256: node.BlobHash}, Waiter: processingstore.RenditionJobWaiter{ContentVersionID: node.CurrentVersionID}, ExecutionIdentity: document.RenditionExecutionIdentityV1{Upload: document.AuthorizedUploadMetadata{Filename: "call.wav", MediaType: "audio/wav", ByteLength: node.Size}}}
	_, err := service.renditions.Prepare(t.Context(), work, service.clock())
	require.ErrorIs(t, err, ErrSourceIneligible)
}

func TestPlanStreamsLargeSourceOnlyForAdmittedAudio(t *testing.T) {
	t.Parallel()
	f := newPublicationFixture(t)
	name, profile := mustSuppliedMediaProfile(t, f.catalog, f.blobs, "synthetic:operator")
	service := mustService(t, ServiceConfig{Catalog: f.catalog, Blobs: f.blobs, Gate: newWorkerTestGate(),
		SpoolDirectory: t.TempDir(), MediaMaxBytes: 3 << 30, Profiles: map[string]ProfileConfig{name: profile}})
	for i, test := range []struct {
		filename, mediaType string
		size                int64
		long                bool
		refusal             string
	}{
		{"call.wav", "audio/wav", 2 << 30, true, ""},
		{"call.mp3", "audio/mpeg", 3 << 30, true, ""},
		{"call.wav", "audio/wav", 1 << 30, false, ""},
		{"call.wav", "audio/wav", (3 << 30) + 1, false, "source_bytes_exceeded"},
		{"call.m4a", "audio/mp4", 2 << 30, true, ""},
		{"call.m4a", "audio/x-m4a", (3 << 30) + 1, false, "source_bytes_exceeded"},
		{"notes.txt", "text/plain", 2 << 30, false, "source_bytes_exceeded"},
	} {
		hash := fmt.Sprintf("%064x", i+1)
		node := mustFile(t, f.catalog, f.catalog.RootID(), fmt.Sprintf("%d-%s", i, test.filename), hash, test.size,
			test.mediaType, corestore.BlobPhysical{Encoding: "raw", StoredBytes: test.size})
		selector := Selector{NodeID: node.ID, ContentVersionID: node.CurrentVersionID, Profile: name}
		require.Equal(t, test.long, service.PlanStreamsLargeSource(t.Context(), selector), test.filename)
		if test.refusal != "" {
			plan, err := service.Plan(t.Context(), selector)
			require.NoError(t, err, test.filename)
			require.Equal(t, test.refusal, plan.RenditionIneligibleReason, test.filename)
		}
	}
	require.False(t, service.PlanStreamsLargeSource(t.Context(), Selector{NodeID: 1, ContentVersionID: "missing", Profile: name}))
}

func TestProviderRuntimeAuthorizesAfterPreparation(t *testing.T) {
	t.Parallel()
	f := newPublicationFixture(t)
	raw := mediatest.WAV()
	node := storeFile(t, f.catalog, f.blobs, "call.wav", raw, "audio/wav")
	name, profile := mustSuppliedMediaProfile(t, f.catalog, f.blobs, "synthetic:operator")
	started := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	// Preparation of a large source on slow storage can outlast the 10-minute
	// interval. Time passes once the sealed spool copy exists.
	prepared := started.Add(11 * time.Minute)
	spool := t.TempDir()
	clock := func() time.Time {
		if entries, err := os.ReadDir(spool); err == nil && len(entries) > 0 {
			return prepared
		}
		return started
	}
	service := mustService(t, ServiceConfig{Catalog: f.catalog, Blobs: f.blobs, Gate: newWorkerTestGate(), SpoolDirectory: spool,
		Clock: clock, Profiles: map[string]ProfileConfig{name: profile}})
	require.Equal(t, started, clock(), "the spool directory must start empty")
	work := processingstore.RenditionJobWork{Profile: service.profiles[name].record, Job: processingstore.RenditionJob{SourceSHA256: node.BlobHash}, Waiter: processingstore.RenditionJobWaiter{ContentVersionID: node.CurrentVersionID}, ExecutionIdentity: document.RenditionExecutionIdentityV1{Upload: document.AuthorizedUploadMetadata{Filename: "call.wav", MediaType: "audio/wav", ByteLength: node.Size}}}
	execution, err := service.renditions.Prepare(t.Context(), work, started)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, execution.Upload.Close()) })
	_, err = document.SealRenditionExecutionAt(prepared, execution.Provider, execution.Upload,
		execution.Authorization, execution.EvidencePolicy, execution.RenditionPolicy)
	require.NoError(t, err)
}

func TestConfiguredCeilingChangeKeepsQueuedExecutionIdentity(t *testing.T) {
	t.Parallel()
	f := newPublicationFixture(t)
	raw := mediatest.WAV()
	node := storeFile(t, f.catalog, f.blobs, "call.wav", raw, "audio/wav")
	version := mustVersion(t, f.catalog, node.CurrentVersionID)
	name, profile := mustSuppliedMediaProfile(t, f.catalog, f.blobs, "synthetic:operator")
	newCeilingService := func(maximum int64) *Service {
		service := mustService(t, ServiceConfig{Catalog: f.catalog, Blobs: f.blobs, Gate: newWorkerTestGate(),
			SpoolDirectory: t.TempDir(), MediaMaxBytes: maximum, Profiles: map[string]ProfileConfig{name: profile}})
		return service
	}
	queuedUnder := newCeilingService(0)
	queued, err := queuedUnder.prepareRendition(t.Context(), node, version, queuedUnder.profiles[name])
	require.NoError(t, err)
	_, fingerprint, err := document.CanonicalRenditionExecutionIdentityV1(queued.identity)
	require.NoError(t, err)
	// The queued source stays within both ceilings, so changing the ceiling
	// must not change what the worker seals for it.
	for _, maximum := range []int64{1 << 20, 4 << 30} {
		service := newCeilingService(maximum)
		work := processingstore.RenditionJobWork{Profile: service.profiles[name].record,
			Job:               processingstore.RenditionJob{SourceSHA256: node.BlobHash, ExecutionIdentityFingerprint: fingerprint},
			Waiter:            processingstore.RenditionJobWaiter{ContentVersionID: node.CurrentVersionID},
			ExecutionIdentity: queued.identity}
		execution, err := service.renditions.Prepare(t.Context(), renditionProviderRuntimeWork(work), service.clock())
		require.NoError(t, err, "ceiling %d", maximum)
		sealed, err := document.SealRenditionExecutionAt(service.clock(), execution.Provider, execution.Upload,
			execution.Authorization, execution.EvidencePolicy, execution.RenditionPolicy)
		require.NoError(t, err, "ceiling %d", maximum)
		_, err = renditionExecutionSnapshotForWork(work, sealed)
		require.NoError(t, err, "ceiling %d", maximum)
		require.NoError(t, execution.Upload.Close())
	}
}

// TestWorkerASRPlanRejectsAudioOverOneHour catches plans that advertise audio
// the worker adapter cannot submit, while keeping the exact boundary eligible.
func TestWorkerASRPlanRejectsAudioOverOneHour(t *testing.T) {
	t.Parallel()
	f := newPublicationFixture(t)
	name, profile := mustSuppliedMediaProfile(t, f.catalog, f.blobs, "synthetic:operator")
	descriptor, err := docling.WorkerASRDescriptor(100_000)
	require.NoError(t, err)
	provider := &mediaWorkerProvider{workerProvider: &workerProvider{descriptor: descriptor}}
	profile.RenditionProvider = provider
	profile.RenditionDisclosure = RuntimeDisclosure{Endpoint: "http://127.0.0.1:5002"}
	profile.Profile.Rendition.AdapterContract = document.WorkerASRAdapter
	profile.Profile.Rendition.Descriptor = document.ProviderDescriptorV1{ID: descriptor.ID, Fingerprint: descriptor.Fingerprint}
	profile.Profile.Rendition.TrustBoundary = string(descriptor.TrustBoundary)
	profile.Profile.RetentionDisclosure.TrustBoundary = string(descriptor.TrustBoundary)
	service := mustService(t, ServiceConfig{Catalog: f.catalog, Blobs: f.blobs, Gate: newWorkerTestGate(), SpoolDirectory: t.TempDir(), Profiles: map[string]ProfileConfig{name: profile}})
	for _, test := range []struct {
		name       string
		audioBytes int
		eligible   bool
	}{
		{"one hour", 3_600_000, true},
		{"one millisecond over", 3_600_001, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			// 1 kHz, 8-bit mono PCM uses one byte per millisecond.
			raw := make([]byte, 44+test.audioBytes+test.audioBytes%2)
			copy(raw, mediatest.WAV()[:44])
			binary.LittleEndian.PutUint32(raw[4:8], uint32(len(raw)-8))
			binary.LittleEndian.PutUint32(raw[24:28], 1000)
			binary.LittleEndian.PutUint32(raw[28:32], 1000)
			binary.LittleEndian.PutUint32(raw[40:44], uint32(test.audioBytes))
			written := mustWriteBlob(t, f.blobs, bytes.NewReader(raw))
			node := mustFile(t, f.catalog, f.catalog.RootID(), test.name+".wav", written.Hash, written.Size, "audio/wav", processingBlobPhysical(t, written))
			plan := mustPlan(t, service, Selector{NodeID: node.ID, ContentVersionID: node.CurrentVersionID, Profile: name})
			if test.eligible {
				require.Empty(t, plan.RenditionIneligibleReason)
			} else {
				require.Equal(t, "worker_audio_duration_exceeded", plan.RenditionIneligibleReason)
			}
		})
	}
}
