package api_test

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"testing"

	"uuid"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document/media/mediatest"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/apiclient"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/processing"
)

func runMediaUploadThroughSuppliedTranscript(tb testing.TB, size int64, digest string) func() {
	tb.Helper()
	var worker renditionTestWorker
	ts, catalog := newTestServer(tb, configureMediaTestServiceWith(tb, mediaTestOptions{Worker: &worker}))
	cleanup := func() {
		ts.Close()
		catalog.Server.Close()
		_ = catalog.Blobs.Close()
		_ = catalog.Close()
		_ = os.RemoveAll(filepath.Dir(catalog.DBPath))
	}
	failed := true
	defer func() {
		if failed {
			cleanup()
		}
	}()
	client := daemonconn.New(ts.URL, testAPIKey)
	metadata := api.MediaSuppliedMetadata{
		OperationID: uuid.New().String(), Filename: "generated.wav",
		MediaType: "audio/wav", SHA256: digest, ByteLength: size,
		Occurrence: api.MediaOccurrenceBody{Ref: "synthetic-large", Revision: "1", Filename: "generated.wav"},
	}
	retained, err := client.SubmitSuppliedMedia(tb.Context(), metadata, mediatest.SizedWAV(size))
	require.NoError(tb, err)
	version, err := catalog.ContentVersionByID(tb.Context(), retained.ContentVersionID)
	require.NoError(tb, err)
	require.Equal(tb, size, version.Size)
	require.Equal(tb, digest, version.BlobHash)
	transcript := "synthetic ceiling transcript evidence\n"
	input, err := client.ImportMediaArtifact(tb.Context(), retained.SourceID, api.MediaArtifactMetadata{
		OperationID: uuid.New().String(), OccurrenceID: retained.OccurrenceID,
		Kind: "transcript", Filename: "transcript.txt", MediaType: "text/plain",
		SHA256: processingTestHash(transcript), ByteLength: int64(len(transcript)),
	}, strings.NewReader(transcript))
	require.NoError(tb, err)
	selector := api.ProcessingSelector{NodeID: version.NodeID, ContentVersionID: version.ID, Profile: processing.SuppliedMediaProfileName}
	plan, err := client.API().PlanDocumentProcessing(tb.Context(), &apiclient.PlanDocumentProcessingRequestOptions{Body: &api.ProcessingPlanRequest{Selector: selector}})
	require.NoError(tb, err)
	require.Empty(tb, plan.RenditionIneligibleReason)
	_, err = client.API().GrantDocumentProcessingConsent(tb.Context(), &apiclient.GrantDocumentProcessingConsentRequestOptions{Body: &api.ProcessingConsentGrantRequest{Selector: selector, PlanFingerprint: plan.Fingerprint}})
	require.NoError(tb, err)
	queued, err := client.RetryMedia(tb.Context(), retained.SourceID, api.MediaRetryBody{
		OperationID: uuid.New().String(),
		Processing:  &api.MediaProcessingBody{Profile: processing.SuppliedMediaProfileName, SuppliedInputID: input.SuppliedInputID},
	})
	require.NoError(tb, err)
	worker.runQueued(tb)
	status, err := client.MediaStatus(tb.Context(), retained.SourceID)
	require.NoError(tb, err)
	require.Equal(tb, queued.OperationID, status.OperationID)
	require.Equal(tb, "succeeded", status.OperationState)
	evidence, err := client.MediaTranscript(tb.Context(), retained.SourceID, retained.SourceVersionID, retained.ContentVersionID)
	require.NoError(tb, err)
	require.NotNil(tb, evidence.Transcript)
	require.Contains(tb, evidence.Transcript.Units[0].Text, "synthetic ceiling transcript")
	// Oversize metadata fails before the file is read, preserving the wire error.
	metadata.OperationID = uuid.New().String()
	metadata.ByteLength = (4 << 30) + 1
	_, err = client.SubmitSuppliedMedia(tb.Context(), metadata, strings.NewReader("unused"))
	require.ErrorContains(tb, err, "byte_limit")
	failed = false
	return cleanup
}

func TestMediaUploadThroughSuppliedTranscript(t *testing.T) {
	t.Parallel()
	const size int64 = 64 << 10
	hash := sha256.New()
	_, err := io.Copy(hash, mediatest.SizedWAV(size))
	require.NoError(t, err)
	cleanup := runMediaUploadThroughSuppliedTranscript(t, size, hex.EncodeToString(hash.Sum(nil)))
	defer cleanup()
}

func TestMediaHTTPUsesSmallerConfiguredCeiling(t *testing.T) {
	t.Parallel()
	ts, _ := newTestServer(t, func(deps *api.Deps) {
		gate := api.NewOperationGate()
		deps.Gate = gate
		service, err := processing.NewService(t.Context(), processing.ServiceConfig{Catalog: deps.Store, Blobs: deps.Blobs, Gate: gate, SpoolDirectory: filepath.Join(deps.VaultRoot, "blobs", "tmp"), MediaMaxBytes: 64})
		require.NoError(t, err)
		deps.Processing = service
	})
	client := daemonconn.New(ts.URL, testAPIKey)
	raw := mediatest.WAV()
	_, err := client.SubmitSuppliedMedia(t.Context(), api.MediaSuppliedMetadata{
		OperationID: "00000000-0000-4000-8000-000000000905", Filename: "call.wav", MediaType: "audio/wav",
		SHA256: processingTestHash(string(raw)), ByteLength: int64(len(raw)), Occurrence: api.MediaOccurrenceBody{Ref: "small-ceiling", Revision: "1"},
	}, strings.NewReader(string(raw)))
	require.ErrorContains(t, err, "byte_limit")
}

func TestMediaUploadRejectsActualExtraByte(t *testing.T) {
	t.Parallel()
	const size int64 = 64 << 10
	ts, catalog := newTestServer(t, configureMediaTestService(t))
	client := daemonconn.New(ts.URL, testAPIKey)
	_, err := client.SubmitSuppliedMedia(t.Context(), api.MediaSuppliedMetadata{
		OperationID: "00000000-0000-4000-8000-000000000907", Filename: "generated.wav", MediaType: "audio/wav",
		SHA256: processingTestHash("oversize synthetic source"), ByteLength: size, Occurrence: api.MediaOccurrenceBody{Ref: "extra-byte", Revision: "1"},
	}, io.MultiReader(mediatest.SizedWAV(size), strings.NewReader("x")))
	require.ErrorContains(t, err, "byte_limit")
	stages, err := filepath.Glob(filepath.Join(catalog.BlobsDir, "tmp", ".docbank-media-*"))
	require.NoError(t, err)
	require.Empty(t, stages)
	_, total, _, err := catalog.MediaSources(t.Context(), "daemon:operator", "", 10)
	require.NoError(t, err)
	require.Zero(t, total)
}

func BenchmarkMediaUploadFourGiB(b *testing.B) {
	const size int64 = 4 << 30
	b.Run("supplied_transcript", func(b *testing.B) {
		previous := debug.SetMemoryLimit(256 << 20)
		defer debug.SetMemoryLimit(previous)
		hash := sha256.New()
		_, err := io.Copy(hash, mediatest.SizedWAV(size))
		require.NoError(b, err)
		digest := hex.EncodeToString(hash.Sum(nil))
		b.SetBytes(size)
		b.ReportAllocs()
		for b.Loop() {
			cleanup := runMediaUploadThroughSuppliedTranscript(b, size, digest)
			b.StopTimer()
			cleanup()
			b.StartTimer()
		}
		var memory runtime.MemStats
		runtime.ReadMemStats(&memory)
		b.ReportMetric(float64(memory.HeapSys), "heap-sys-B")
	})

	b.Run("reject_extra_byte", func(b *testing.B) {
		ts, catalog := newTestServer(b, configureMediaTestService(b))
		client := daemonconn.New(ts.URL, testAPIKey)
		b.SetBytes(size + 1)
		b.ReportAllocs()
		for b.Loop() {
			_, err := client.SubmitSuppliedMedia(b.Context(), api.MediaSuppliedMetadata{
				OperationID: uuid.New().String(), Filename: "generated.wav", MediaType: "audio/wav",
				SHA256: processingTestHash("oversize synthetic source"), ByteLength: size,
				Occurrence: api.MediaOccurrenceBody{Ref: "extra-byte", Revision: "1"},
			}, io.MultiReader(mediatest.SizedWAV(size), strings.NewReader("x")))
			require.ErrorContains(b, err, "byte_limit")
			stages, err := filepath.Glob(filepath.Join(catalog.BlobsDir, "tmp", ".docbank-media-*"))
			require.NoError(b, err)
			require.Empty(b, stages)
			_, total, _, err := catalog.MediaSources(b.Context(), "daemon:operator", "", 10)
			require.NoError(b, err)
			require.Zero(b, total)
		}
	})
}
