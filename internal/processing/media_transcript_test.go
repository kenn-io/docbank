package processing

import (
	"bytes"
	"io"
	"testing"
	"uuid"

	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/media/mediatest"
	"go.kenn.io/docbank/document/mediatranscript"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/retrieval"
)

func TestMediaTranscriptRequiresCanonicalContentVersionID(t *testing.T) {
	t.Parallel()
	fixture := newPublicationFixture(t)
	service, err := NewService(t.Context(), ServiceConfig{Catalog: fixture.catalog, Blobs: fixture.blobs,
		Gate: newWorkerTestGate(), SpoolDirectory: t.TempDir(), Principal: "operator:transcript"})
	require.NoError(t, err)
	for _, contentVersionID := range []string{
		"",
		"not-a-uuid",
		"00000000-0000-4000-8000-00000000000A",
		"00000000-0000-7000-8000-000000000001",
		"00000000-0000-4000-0000-000000000001",
	} {
		_, err = service.MediaTranscript(t.Context(), MediaTranscriptRequest{
			SourceID: "source", SourceVersionID: "version", ContentVersionID: contentVersionID})
		require.ErrorIs(t, err, ErrMediaTranscriptInvalid, contentVersionID)
	}
	_, err = service.MediaTranscript(t.Context(), MediaTranscriptRequest{
		SourceID: "source", SourceVersionID: "version", ContentVersionID: "00000000-0000-4000-8000-000000000001"})
	require.ErrorIs(t, err, corestore.ErrNotFound, "a canonical UUIDv4 passes validation and reaches the lookup")
}

func TestMediaTranscriptUsesCoverageProfileDuringRetry(t *testing.T) {
	t.Parallel()
	coverage := processingstore.MediaPublicationReceipt{OperationState: "succeeded",
		ProcessingProfile: "generated-media", ProcessingProfileFingerprint: "generated-fingerprint",
	}
	processing := processingstore.MediaPublicationReceipt{OperationState: "queued",
		ProcessingProfile: SuppliedCaptionProfileName, ProcessingProfileFingerprint: "supplied-fingerprint",
	}
	profile := func() string {
		t.Helper()
		service := &Service{}
		_, receipt, err := service.mediaProcessingAttempts(t.Context(), []processingstore.MediaPublicationReceipt{processing, coverage})
		require.NoError(t, err)
		return service.mediaTranscriptProfileFromReceipt(receipt)
	}
	require.Equal(t, "generated-fingerprint", profile())
	coverage.ProcessingProfile, coverage.ProcessingProfileFingerprint = "removed-profile", ""
	require.Empty(t, profile(), "a later retry cannot stand in for the covering profile")
}

func TestMediaTranscriptMismatchedContentVersionReturnsStaleWithoutText(t *testing.T) {
	t.Parallel()
	checkMediaTranscriptMismatchedContentVersionReturnsStaleWithoutText(t, newPublicationFixture)
}

func checkMediaTranscriptMismatchedContentVersionReturnsStaleWithoutText(t *testing.T, open publicationFixtureFactory) {
	t.Helper()
	fixture := open(t)
	raw := mediatest.WAV()
	written, err := fixture.blobs.WriteDetailedContext(t.Context(), bytes.NewReader(raw))
	require.NoError(t, err)
	node, err := fixture.catalog.CreateFile(t.Context(), fixture.catalog.RootID(), "call.wav", written.Hash, written.Size,
		"audio/wav", processingBlobPhysical(t, written))
	require.NoError(t, err)
	service, err := NewService(t.Context(), ServiceConfig{Catalog: fixture.catalog, Blobs: fixture.blobs,
		Gate: newWorkerTestGate(), SpoolDirectory: t.TempDir(), Principal: "operator:transcript"})
	require.NoError(t, err)
	retained, err := service.SubmitSuppliedMedia(t.Context(), SuppliedMediaRequest{
		OperationID: uuid.New().String(), Filename: "call.wav", MediaType: "audio/wav", SHA256: written.Hash,
		ByteLength: written.Size, ExistingContentVersionID: node.CurrentVersionID,
		Occurrence: MediaOccurrenceInput{Ref: "call", Revision: "1"},
	})
	require.NoError(t, err)
	wrong := uuid.New().String()
	result, err := service.MediaTranscript(t.Context(), MediaTranscriptRequest{
		SourceID: retained.SourceID, SourceVersionID: retained.SourceVersionID, ContentVersionID: wrong,
	})
	require.NoError(t, err)
	require.Equal(t, mediaTranscriptEvidenceStale, result.EvidenceState)
	require.Nil(t, result.Transcript)
	require.Equal(t, wrong, result.ContentVersionID)
}

type captionFixture struct {
	fixture        publicationFixture
	base, captions *Service
	remote         MediaReceipt
	video          []byte
	videoReceipt   MediaReceipt
	profile        string
}

func newCaptionFixture(t *testing.T, ref string, fixture publicationFixture) captionFixture {
	t.Helper()
	base := newRemoteRecordingTestService(t, fixture, "operator:"+ref, 0, nil)
	remote := loomRemoteForTest(t, base, ref)
	video := mediatest.H264AACMP4()
	videoReceipt, err := base.ImportRecordingArtifact(t.Context(), MediaArtifactRequest{
		OperationID: uuid.New().String(), SourceID: remote.SourceID, OccurrenceID: remote.OccurrenceID,
		Kind: "media", Origin: "supplied", Provider: "synthetic", Filename: "call.mp4", MediaType: "video/mp4",
		SHA256: processingSHA256(video), ByteLength: int64(len(video)), Content: bytes.NewReader(video),
	})
	require.NoError(t, err)
	name, profile, err := NewSuppliedCaptionProfile(fixture.catalog, fixture.blobs, base.principal)
	require.NoError(t, err)
	captions, err := NewService(t.Context(), ServiceConfig{Catalog: fixture.catalog, Blobs: fixture.blobs,
		Gate: newWorkerTestGate(), SpoolDirectory: t.TempDir(), Principal: base.principal,
		Profiles: map[string]ProfileConfig{name: profile}})
	require.NoError(t, err)
	version, err := fixture.catalog.ContentVersionByID(t.Context(), videoReceipt.ContentVersionID)
	require.NoError(t, err)
	selector := Selector{NodeID: version.NodeID, ContentVersionID: version.ID, Profile: name}
	plan, err := captions.Plan(t.Context(), selector)
	require.NoError(t, err)
	_, err = captions.GrantConsent(t.Context(), ConsentGrantRequest{Selector: selector, PlanFingerprint: plan.Fingerprint})
	require.NoError(t, err)
	return captionFixture{fixture: fixture, base: base, captions: captions, remote: remote, video: video,
		videoReceipt: videoReceipt, profile: name}
}

// caption imports one SRT cue for an occurrence and queues its processing.
func (f captionFixture) caption(t *testing.T, occurrenceID, cue string) MediaReceipt {
	t.Helper()
	srt := []byte("1\n00:00:00,000 --> 00:00:01,000\n" + cue + "\n")
	artifact, err := f.base.ImportRecordingArtifact(t.Context(), MediaArtifactRequest{
		OperationID: uuid.New().String(), SourceID: f.remote.SourceID, OccurrenceID: occurrenceID,
		Kind: "caption", Origin: "supplied", Provider: "synthetic", Language: "en", Filename: "call.srt",
		MediaType: "application/x-subrip", SHA256: processingSHA256(srt), ByteLength: int64(len(srt)),
		Content: bytes.NewReader(srt),
	})
	require.NoError(t, err)
	queued, err := f.captions.RetryMedia(t.Context(), uuid.New().String(), f.remote.SourceID,
		MediaProcessingRequest{Profile: f.profile, SuppliedInputID: artifact.SuppliedInputID})
	require.NoError(t, err)
	return queued
}

func TestMediaTranscriptFollowsCoverageAndTheCurrentFile(t *testing.T) {
	t.Parallel()
	checkMediaTranscriptFollowsCoverageAndTheCurrentFile(t, newPublicationFixture)
}

func checkMediaTranscriptFollowsCoverageAndTheCurrentFile(t *testing.T, open publicationFixtureFactory) {
	t.Helper()
	f := newCaptionFixture(t, "transcript-read", open(t))
	request := MediaTranscriptRequest{SourceID: f.remote.SourceID,
		SourceVersionID: f.videoReceipt.SourceVersionID, ContentVersionID: f.videoReceipt.ContentVersionID}
	read := func() MediaTranscript {
		t.Helper()
		result, err := f.captions.MediaTranscript(t.Context(), request)
		require.NoError(t, err)
		return result
	}
	initial := read()
	require.Equal(t, mediaTranscriptEvidenceUnavailable, initial.EvidenceState)
	require.Equal(t, "unprocessed", initial.CoverageState)
	version, err := f.fixture.catalog.ContentVersionByID(t.Context(), request.ContentVersionID)
	require.NoError(t, err)
	require.Equal(t, version.NodeID, initial.NodeID)
	require.Equal(t, version.BlobHash, initial.SourceSHA256)
	require.Nil(t, initial.Transcript)

	queued := f.caption(t, f.remote.OccurrenceID, "synthetic cue")
	pending := read()
	require.Equal(t, mediaTranscriptEvidencePending, pending.EvidenceState)
	require.Equal(t, "queued", pending.OperationState)
	require.Nil(t, pending.Transcript)
	runLoomRenditionJob(t, f.captions, queued.JobID)
	ready := read()
	require.Equal(t, mediaTranscriptEvidenceReady, ready.EvidenceState)
	require.Equal(t, "transcribed", ready.CoverageState)
	require.NotNil(t, ready.Transcript)
	require.Equal(t, "supplied", ready.Transcript.Origin)
	require.Equal(t, "en", ready.Transcript.Language)
	require.Equal(t, "partial", ready.Transcript.SpeechState)
	active, err := f.fixture.catalog.ActiveRendition(t.Context(), request.ContentVersionID,
		f.captions.profiles[f.profile].record.Fingerprint)
	require.NoError(t, err)
	require.Equal(t, active.Build.ID, ready.Transcript.BuildID)
	require.Equal(t, active.Build.SourceSHA256, ready.SourceSHA256)
	require.Equal(t, active.Build.EvidenceChecksum, ready.Transcript.EvidenceChecksum)
	require.Equal(t, active.Attachment.Profile.Fingerprint, ready.Transcript.ProfileFingerprint)
	require.Len(t, ready.Transcript.ArtifactSHA256, 64)
	require.Equal(t, queued.SuppliedInputID, ready.Transcript.SuppliedInputID)
	require.Len(t, ready.Transcript.Units, 1)
	require.Equal(t, "synthetic cue", ready.Transcript.Units[0].Text)
	require.Equal(t, &retrieval.MediaTimeSpan{StartMS: 0, EndMS: 1000}, ready.Transcript.Units[0].TimeSpan)

	// Readable at import, but the second cue starts after the recording ends.
	failedQueued := f.caption(t, f.remote.OccurrenceID, "late\n\n2\n01:00:00,000 --> 01:00:01,000\nlater")
	runLoomRenditionJob(t, f.captions, failedQueued.JobID)
	failed := read()
	require.Equal(t, mediaTranscriptEvidenceReady, failed.EvidenceState, "a failed retry keeps covering evidence")
	require.Equal(t, "failed", failed.OperationState)
	require.Equal(t, "synthetic cue", failed.Transcript.Units[0].Text)
	require.Equal(t, ready.Transcript.BuildID, failed.Transcript.BuildID)
	require.Equal(t, ready.Transcript.SuppliedInputID, failed.Transcript.SuppliedInputID)
	require.NotEqual(t, failedQueued.SuppliedInputID, failed.Transcript.SuppliedInputID)

	replacement := f.caption(t, f.remote.OccurrenceID, "replacement cue")
	require.Equal(t, request.SourceVersionID, replacement.SourceVersionID)
	require.Equal(t, request.ContentVersionID, replacement.ContentVersionID)
	runLoomRenditionJob(t, f.captions, replacement.JobID)
	updated := read()
	require.Equal(t, "replacement cue", updated.Transcript.Units[0].Text)
	require.NotEqual(t, ready.Transcript.BuildID, updated.Transcript.BuildID)
	require.Equal(t, replacement.SuppliedInputID, updated.Transcript.SuppliedInputID)

	node, err := f.fixture.catalog.NodeByID(t.Context(), version.NodeID)
	require.NoError(t, err)
	changed := append([]byte(nil), f.video...)
	changed[len(changed)-1]++
	changedBlob, err := f.fixture.blobs.WriteDetailedContext(t.Context(), bytes.NewReader(changed))
	require.NoError(t, err)
	node, _, err = f.fixture.catalog.ReplaceContent(t.Context(), node.ID, node.Revision,
		changedBlob.Hash, changedBlob.Size, "video/mp4", processingBlobPhysical(t, changedBlob))
	require.NoError(t, err)
	replaced := read()
	require.Equal(t, mediaTranscriptEvidenceStale, replaced.EvidenceState)
	require.Nil(t, replaced.Transcript)

	_, _, err = f.fixture.catalog.Trash(t.Context(), node.ID, node.Revision)
	require.NoError(t, err)
	trashed := read()
	require.Equal(t, mediaTranscriptEvidenceUnavailable, trashed.EvidenceState)
	require.Nil(t, trashed.Transcript)
}

func TestMediaTranscriptGeneratedBuildHasNoSuppliedInput(t *testing.T) {
	t.Parallel()
	checkMediaTranscriptGeneratedBuildHasNoSuppliedInput(t, newPublicationFixture)
}

func checkMediaTranscriptGeneratedBuildHasNoSuppliedInput(t *testing.T, open publicationFixtureFactory) {
	t.Helper()
	f := mediaStateFixtureWithPublication(t, open(t))
	f.provider.timedWithoutArtifact = true
	retained, err := f.service.SubmitSuppliedMedia(t.Context(),
		f.suppliedRequest(uuid.New().String(), &MediaProcessingRequest{Profile: "speech"}))
	require.NoError(t, err)
	require.NoError(t, f.run(t, retained.JobID))
	result, err := f.service.MediaTranscript(t.Context(), MediaTranscriptRequest{
		SourceID: retained.SourceID, SourceVersionID: retained.SourceVersionID,
		ContentVersionID: retained.ContentVersionID})
	require.NoError(t, err)
	require.Equal(t, mediaTranscriptEvidenceReady, result.EvidenceState)
	active, err := f.catalog.ActiveRendition(t.Context(), retained.ContentVersionID,
		f.service.profiles["speech"].record.Fingerprint)
	require.NoError(t, err)
	require.Equal(t, active.Build.ID, result.Transcript.BuildID)
	require.Equal(t, "generated", result.Transcript.Origin)
	require.Empty(t, result.Transcript.SuppliedInputID)
	require.Empty(t, result.Transcript.ArtifactSHA256)
	require.Equal(t, "partial", result.Transcript.SpeechState)
	require.Equal(t, "generated speech", result.Transcript.Units[0].Text)
}

func TestMediaTranscriptSharedRecordingKeepsForeignCaptionOut(t *testing.T) {
	t.Parallel()
	checkMediaTranscriptSharedRecordingKeepsForeignCaptionOut(t, newPublicationFixture)
}

func checkMediaTranscriptSharedRecordingKeepsForeignCaptionOut(t *testing.T, open publicationFixtureFactory) {
	t.Helper()
	f := newCaptionFixture(t, "transcript-shared", open(t))
	queuedA := f.caption(t, f.remote.OccurrenceID, "caption A")
	runLoomRenditionJob(t, f.captions, queuedA.JobID)

	occurrenceB, sourceVersionB := "occurrence\\shared-b", "source-version\x00shared-b"
	_, err := f.fixture.catalog.RecordMediaOccurrence(t.Context(), processingstore.MediaOperation{
		ID: uuid.New().String(), Principal: f.base.principal, Verb: "declare_occurrence",
		RequestSHA256: processingSHA256([]byte(occurrenceB)), SourceID: f.remote.SourceID,
	}, processingstore.MediaOccurrenceInput{ID: occurrenceB, SourceID: f.remote.SourceID, Principal: f.base.principal,
		Ref: occurrenceB, Revision: "1", Filename: "call.mp4", MessageJSON: "{}"})
	require.NoError(t, err)
	require.NoError(t, f.fixture.catalog.PublishMediaSourceVersion(t.Context(), processingstore.MediaSourceVersionInput{
		ID: sourceVersionB, SourceID: f.remote.SourceID, Revision: 2, ExpectedHeadRevision: 1,
		ContentVersionID: f.videoReceipt.ContentVersionID, CaptureJSON: "{}",
		BindOccurrenceIDs: []string{occurrenceB},
	}))
	queuedB := f.caption(t, occurrenceB, "caption B")
	require.Equal(t, sourceVersionB, queuedB.SourceVersionID)
	runLoomRenditionJob(t, f.captions, queuedB.JobID)

	requestA := MediaTranscriptRequest{SourceID: f.remote.SourceID, SourceVersionID: queuedA.SourceVersionID,
		ContentVersionID: f.videoReceipt.ContentVersionID}
	requestB := requestA
	requestB.SourceVersionID = sourceVersionB
	a, err := f.captions.MediaTranscript(t.Context(), requestA)
	require.NoError(t, err)
	require.Equal(t, mediaTranscriptEvidenceStale, a.EvidenceState, "version A must not read caption B")
	require.Nil(t, a.Transcript)
	b, err := f.captions.MediaTranscript(t.Context(), requestB)
	require.NoError(t, err)
	require.Equal(t, mediaTranscriptEvidenceReady, b.EvidenceState)
	require.Equal(t, "caption B", b.Transcript.Units[0].Text)

	_, err = f.captions.RevokeMediaOccurrence(t.Context(), uuid.New().String(), occurrenceB, "1")
	require.NoError(t, err)
	_, err = f.captions.MediaTranscript(t.Context(), requestB)
	require.ErrorIs(t, err, corestore.ErrNotFound)
}

func TestMediaTranscriptSpeechCompleteness(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                     string
		truncated                bool
		text                     string
		unitKind                 document.EvidenceUnitKind
		omissions, unitOmissions []document.EvidenceOmissionV1
		want                     string
	}{
		{name: "speech only", text: "speech", unitKind: document.EvidenceUnitSegment, want: "complete"},
		{name: "non speech", text: "speech", unitKind: document.EvidenceUnitSegment, omissions: []document.EvidenceOmissionV1{{Kind: document.EvidenceOmissionField, Field: "non_speech_content"}}, want: "complete"},
		{name: "truncated", text: "speech", unitKind: document.EvidenceUnitSegment, truncated: true, want: "partial"},
		{name: "missing speech", text: "speech", unitKind: document.EvidenceUnitSegment, omissions: []document.EvidenceOmissionV1{{Kind: document.EvidenceOmissionField, Field: "speech"}}, want: "partial"},
		{name: "blank", text: " \t", unitKind: document.EvidenceUnitSegment, want: "partial"},
		{name: "untimed", text: "speech", unitKind: document.EvidenceUnitGeneric, want: "partial"},
		{name: "unit omission", text: "speech", unitKind: document.EvidenceUnitSegment, unitOmissions: []document.EvidenceOmissionV1{{Kind: document.EvidenceOmissionField, Field: "speech"}}, want: "partial"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			evidence := document.NormalizedEvidenceV1{UnitKind: tc.unitKind, Units: []document.NormalizedEvidenceUnitV1{{Text: tc.text, Omissions: tc.unitOmissions}}, Omissions: tc.omissions}
			require.Equal(t, tc.want, transcriptSpeechState(evidence, tc.truncated))
		})
	}
}

func TestMediaTranscriptArtifactContract(t *testing.T) {
	t.Parallel()
	f := newPublicationFixture(t)
	service := &Service{blobs: f.blobs}
	timed, _, err := mediatranscript.Marshal(mediatranscript.ArtifactV1{ContractVersion: "media-transcript/v1", Origin: "generated", Provider: "synthetic", Language: "en", Segments: []mediatranscript.Segment{{Text: "hello", EndMS: 1000}}})
	require.NoError(t, err)
	for _, tc := range []struct {
		name, origin, language, speech string
		raw                            []byte
		valid                          bool
	}{
		{"timed generated", "generated", "en", "complete", timed, true},
		{"timed with supplied input", "supplied", "en", "partial", timed, true},
		{"supplied with input", "supplied", "", "partial", []byte(`{"contract_version":"supplied-transcript/v1","provider":"synthetic","text":"hello"}`), true},
		{"supplied without input", "generated", "", "partial", []byte(`{"contract_version":"supplied-transcript/v1","provider":"synthetic","text":"hello"}`), true},
		{"supplied missing text", "generated", "", "", []byte(`{"contract_version":"supplied-transcript/v1","provider":"synthetic"}`), false},
		{"supplied empty text", "generated", "", "", []byte(`{"contract_version":"supplied-transcript/v1","provider":"synthetic","text":" "}`), false},
		{"supplied missing provider", "generated", "", "", []byte(`{"contract_version":"supplied-transcript/v1","text":"hello"}`), false},
		{"supplied noncanonical", "generated", "", "", []byte(`{ "contract_version":"supplied-transcript/v1","provider":"synthetic","text":"hello"}`), false},
		{"missing", "generated", "", "", []byte(`{"provider":"synthetic"}`), false},
		{"future", "generated", "", "", []byte(`{"contract_version":"supplied-transcript/v2"}`), false},
		{"non-json", "generated", "", "", []byte(`not json`), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			blob, err := f.blobs.WriteDetailedContext(t.Context(), bytes.NewReader(tc.raw))
			require.NoError(t, err)
			require.NoError(t, f.catalog.RecordRenditionBlob(t.Context(), blob.Hash, blob.Size, processingBlobPhysical(t, blob)))
			build := processingstore.RenditionBuildRecord{Artifacts: []processingstore.RenditionArtifactRecord{{Role: string(document.EvidenceArtifactTranscript), BlobHash: blob.Hash, Checksum: blob.Hash, Size: blob.Size, State: processingstore.RenditionArtifactVerified}}}
			result := MediaTranscriptEvidence{Origin: tc.origin, SpeechState: "complete"}
			err = service.mediaTranscriptArtifactIdentity(t.Context(), build, &result)
			if !tc.valid {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, blob.Hash, result.ArtifactSHA256)
			require.Equal(t, tc.language, result.Language)
			require.Equal(t, tc.speech, result.SpeechState)
			build.Artifacts[0].Size++
			err = service.mediaTranscriptArtifactIdentity(t.Context(), build, &result)
			require.ErrorContains(t, err, "read exactly")
			build.Artifacts[0].Size = MaxRenditionBytes + 1
			err = service.mediaTranscriptArtifactIdentity(t.Context(), build, &result)
			require.ErrorContains(t, err, "authority is invalid")
		})
	}
}

func TestMediaRenditionReadPreservesOriginalInputBinding(t *testing.T) {
	t.Parallel()
	f := newCaptionFixture(t, "retained-input", newPublicationFixture(t))
	queued := f.caption(t, f.remote.OccurrenceID, "synthetic retained cue")
	runLoomRenditionJob(t, f.captions, queued.JobID)
	active, err := f.fixture.catalog.ActiveRendition(t.Context(), f.videoReceipt.ContentVersionID, f.captions.profiles[f.profile].record.Fingerprint)
	require.NoError(t, err)
	version, err := f.fixture.catalog.ContentVersionByID(t.Context(), f.videoReceipt.ContentVersionID)
	require.NoError(t, err)
	read := func() error {
		_, err := f.captions.readRenditionTextWindow(t.Context(), RenditionWindowRequest{VaultUID: f.fixture.catalog.VaultID(), NodeID: version.NodeID, ContentVersionID: version.ID, AttachmentID: active.Attachment.ID, MaxChars: 20}, nil)
		return err
	}
	require.NoError(t, read())
	sourceID := processingHash("another retained source")
	_, err = f.fixture.catalog.RetainSuppliedMedia(t.Context(), processingstore.MediaPublicationRequest{
		Operation: processingstore.MediaOperation{ID: uuid.New().String(), Principal: f.base.principal, Verb: "submit_supplied_media", SourceID: sourceID, RequestSHA256: processingHash("another retention")},
		SourceID:  sourceID, ContentVersion: version, CaptureJSON: "{}",
		Occurrence: processingstore.MediaOccurrenceInput{SourceID: sourceID, Principal: f.base.principal, Ref: "another retention", Revision: "1", Filename: "call.mp4", MessageJSON: "{}"},
	})
	require.NoError(t, err)
	latestSource, _, err := f.fixture.catalog.MediaSourceBindingForContentVersion(t.Context(), f.base.principal, version.ID)
	require.NoError(t, err)
	require.Equal(t, sourceID, latestSource)
	require.NoError(t, read(), "another source must not replace the conversion's input authority")
	full, err := f.captions.RenditionByAttachment(t.Context(), active.Attachment.ID, 0)
	require.NoError(t, err)
	_, err = io.Copy(io.Discard, full.Reader)
	require.NoError(t, err)
	require.NoError(t, full.Reader.Verify())
	require.NoError(t, full.Reader.Close())
	_, err = f.base.RevokeMediaOccurrence(t.Context(), uuid.New().String(), f.remote.OccurrenceID, "1")
	require.NoError(t, err)
	visible, err := f.fixture.catalog.ContentVersionVisible(t.Context(), version.ID, f.base.principal)
	require.NoError(t, err)
	require.True(t, visible, "the other source still grants access to the file")
	require.ErrorIs(t, read(), corestore.ErrNotFound)
	_, err = f.captions.RenditionByAttachment(t.Context(), active.Attachment.ID, 0)
	require.ErrorIs(t, err, corestore.ErrNotFound)
}
