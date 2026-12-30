package processingstore_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

func checkRetainSuppliedMediaReusesCallerRevisionAcrossOperations(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	request := storetest.SuppliedMediaPublicationFixture(t, s)
	first, err := s.RetainSuppliedMedia(t.Context(), request)
	require.NoError(t, err)
	request.Operation.ID = "00000000-0000-4000-8000-000000000062"
	second, err := s.RetainSuppliedMedia(t.Context(), request)
	require.NoError(t, err)
	require.Equal(t, first.OccurrenceID, second.OccurrenceID)
	require.Equal(t, first.SourceVersionID, second.SourceVersionID)
	request.Operation.ID = "00000000-0000-4000-8000-000000000063"
	request.Occurrence.Filename = "changed.mp3"
	_, err = s.RetainSuppliedMedia(t.Context(), request)
	require.ErrorIs(t, err, processingstore.ErrMediaOccurrenceConflict)
}

func checkImportMediaInputArtifactRejectsChangedImmutableAuthority(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	publication := storetest.SuppliedMediaPublicationFixture(t, s)
	retained, err := s.RetainSuppliedMedia(t.Context(), publication)
	require.NoError(t, err)
	request := processingstore.MediaInputArtifactRequest{
		Operation: processingstore.MediaOperation{ID: "00000000-0000-4000-8000-000000000064", Principal: "operator",
			Verb: "import_recording_artifact", SourceID: retained.SourceID, RequestSHA256: storetest.TestSHA256([]byte("artifact-request"))},
		InputID: storetest.TestSHA256([]byte("artifact")), OccurrenceID: retained.OccurrenceID, SourceVersionID: retained.SourceVersionID,
		VirtualPath: "/media-input/transcript.txt", MediaType: "text/plain", ByteLength: 20,
		Physical: corestore.BlobPhysical{Encoding: "raw", StoredBytes: 20, Created: true},
		Kind:     "transcript", Origin: "supplied", Language: "en", InputSHA: storetest.TestSHA256([]byte("transcript")),
	}
	first, err := s.ImportMediaInputArtifact(t.Context(), request)
	require.NoError(t, err)
	request.Operation.ID = "00000000-0000-4000-8000-000000000065"
	replayed, err := s.ImportMediaInputArtifact(t.Context(), request)
	require.NoError(t, err)
	require.Equal(t, first.SuppliedInputID, replayed.SuppliedInputID)
	for _, field := range []string{"origin", "provider", "language"} {
		t.Run(field, func(t *testing.T) {
			changed := request
			changed.Operation.ID = "00000000-0000-4000-8000-000000000066"
			switch field {
			case "origin":
				changed.Origin = "provider"
			case "provider":
				changed.Provider = "synthetic-provider"
			case "language":
				changed.Language = "fr"
			}
			_, err := s.ImportMediaInputArtifact(t.Context(), changed)
			require.ErrorIs(t, err, processingstore.ErrMediaOperationConflict)
		})
	}
}

func checkSuppliedInputSelectorsFilterKind(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	publication := storetest.SuppliedMediaPublicationFixture(t, s)
	retained, err := s.RetainSuppliedMedia(t.Context(), publication)
	require.NoError(t, err)
	transcriptHash := storetest.TestSHA256([]byte("transcript-input"))
	captionHash := storetest.TestSHA256([]byte("caption-input"))
	transcriptID := storetest.TestSHA256([]byte("transcript-id"))
	captionID := storetest.TestSHA256([]byte("caption-id"))
	input := func(operationID, inputID, inputHash, kind, language string) processingstore.MediaInputArtifactRequest {
		return processingstore.MediaInputArtifactRequest{
			Operation: processingstore.MediaOperation{ID: operationID, Principal: "operator", Verb: "import_recording_artifact",
				SourceID: retained.SourceID, RequestSHA256: storetest.TestSHA256([]byte(operationID))},
			InputID: inputID, OccurrenceID: retained.OccurrenceID, SourceVersionID: retained.SourceVersionID,
			VirtualPath: "/media-input/" + kind + ".txt", MediaType: "text/plain", ByteLength: 10,
			Physical: corestore.BlobPhysical{Encoding: "raw", StoredBytes: 10, Created: true},
			Kind:     kind, Origin: "supplied", Provider: "loom", Language: language, InputSHA: inputHash,
		}
	}
	_, err = s.ImportMediaInputArtifact(t.Context(), input(
		"00000000-0000-4000-8000-000000000067", transcriptID, transcriptHash, processingstore.MediaInputTranscript, "en"))
	require.NoError(t, err)
	_, err = s.ImportMediaInputArtifact(t.Context(), input(
		"00000000-0000-4000-8000-000000000068", captionID, captionHash, processingstore.MediaInputCaption, ""))
	require.NoError(t, err)

	transcript, err := s.SuppliedTranscriptForSourceID(t.Context(), "operator", processingstore.MediaInputTranscript,
		retained.SourceID, publication.ContentVersion.BlobHash, transcriptID)
	require.NoError(t, err)
	require.Equal(t, transcriptID, transcript.InputID)
	require.Equal(t, processingstore.MediaInputTranscript, transcript.Kind)
	require.Equal(t, "supplied", transcript.Origin)
	require.Equal(t, "en", transcript.Language)

	caption, err := s.SuppliedTranscriptForSourceVersion(t.Context(), "operator", processingstore.MediaInputCaption,
		retained.SourceID, retained.SourceVersionID, captionID)
	require.NoError(t, err)
	require.Equal(t, captionID, caption.InputID)
	require.Equal(t, processingstore.MediaInputCaption, caption.Kind)
	require.Equal(t, captionHash, caption.InputSHA256)

	binding, err := s.SuppliedTranscriptBindingForSource(t.Context(), "operator", processingstore.MediaInputCaption,
		publication.ContentVersion.BlobHash, captionID)
	require.NoError(t, err)
	require.Equal(t, captionID, binding.InputID)
	_, err = s.SuppliedTranscriptBindingForSource(t.Context(), "operator", processingstore.MediaInputTranscript,
		publication.ContentVersion.BlobHash, captionID)
	require.ErrorIs(t, err, corestore.ErrNotFound)
	_, err = s.SuppliedTranscriptForSourceID(t.Context(), "operator", "media", retained.SourceID,
		publication.ContentVersion.BlobHash, "")
	require.ErrorContains(t, err, "invalid supplied input kind")

	unbound, err := s.SuppliedTranscriptForSource(t.Context(), "operator", publication.ContentVersion.BlobHash)
	require.NoError(t, err)
	require.Equal(t, transcriptID, unbound.InputID)
	latest, err := s.SuppliedTranscriptForSourceVersion(t.Context(), "operator", processingstore.MediaInputTranscript,
		retained.SourceID, retained.SourceVersionID, "")
	require.NoError(t, err)
	require.Equal(t, transcript, latest)
	latest, err = s.SuppliedTranscriptForSourceID(t.Context(), "operator", processingstore.MediaInputCaption,
		retained.SourceID, publication.ContentVersion.BlobHash, "")
	require.NoError(t, err)
	require.Equal(t, caption, latest)
	visible, err := s.MediaInputBindingVisible(t.Context(), "operator", retained.SourceID, retained.SourceVersionID, transcriptID)
	require.NoError(t, err)
	require.True(t, visible)
	visible, err = s.MediaInputBindingVisible(t.Context(), "other", retained.SourceID, retained.SourceVersionID, transcriptID)
	require.NoError(t, err)
	require.False(t, visible)
	for _, test := range []struct {
		principal, version, input string
		visible                   bool
	}{
		{"operator", retained.ContentVersionID, transcriptID, true},
		{"other", retained.ContentVersionID, transcriptID, false},
		{"operator", publication.ContentVersion.ID, "missing", false},
		{"operator", "00000000-0000-4000-8000-000000000099", transcriptID, false},
	} {
		visible, err := s.MediaInputBindingVisibleForContentVersion(t.Context(), test.principal, test.version, test.input)
		require.NoError(t, err)
		require.Equal(t, test.visible, visible)
	}

	_, err = s.SuppliedTranscriptForSourceVersion(t.Context(), "other", processingstore.MediaInputTranscript,
		retained.SourceID, retained.SourceVersionID, transcriptID)
	require.ErrorIs(t, err, corestore.ErrNotFound)
	source, version, err := s.MediaSourceBindingForContentVersion(t.Context(), "operator", retained.ContentVersionID)
	require.NoError(t, err)
	require.Equal(t, retained.SourceID, source)
	require.Equal(t, retained.SourceVersionID, version)
	stored, err := s.SuppliedMediaContentVersion(t.Context(), retained.SourceID, publication.ContentVersion.BlobHash, publication.ContentVersion.Size)
	require.NoError(t, err)
	require.Equal(t, publication.ContentVersion, stored)

	require.NoError(t, revokeTestOccurrence(t.Context(), s, "operator", retained.OccurrenceID))
	visible, err = s.MediaInputBindingVisible(t.Context(), "operator", retained.SourceID, retained.SourceVersionID, transcriptID)
	require.NoError(t, err)
	require.False(t, visible)
	visible, err = s.MediaInputBindingVisibleForContentVersion(t.Context(), "operator", retained.ContentVersionID, transcriptID)
	require.NoError(t, err)
	require.False(t, visible)

	_, err = s.SuppliedTranscriptBindingForSource(t.Context(), "operator", processingstore.MediaInputTranscript, publication.ContentVersion.BlobHash, transcriptID)
	require.ErrorIs(t, err, corestore.ErrNotFound)
	_, err = s.ImportMediaInputArtifact(t.Context(), input(
		"00000000-0000-4000-8000-000000000069", storetest.TestSHA256([]byte("late-input")), transcriptHash, processingstore.MediaInputTranscript, "en"))
	require.ErrorIs(t, err, corestore.ErrNotFound)
	storetest.CheckRetentionMetadata(t, s)
}
