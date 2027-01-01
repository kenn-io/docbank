package processingstore_test

import (
	"bytes"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

// recordingWithInputs is one supplied recording in its own folder.
type recordingWithInputs struct {
	store   *store.Store
	folder  corestore.Node
	node    corestore.Node
	receipt processingstore.MediaPublicationReceipt
	inputs  string // Folder for imported transcripts and captions.
}

func retainRecording(t *testing.T, s *store.Store, name string) recordingWithInputs {
	t.Helper()
	folder := storetest.MustDir(t, s, s.RootID(), name)
	node := storetest.MustFile(t, s, folder.ID, name+".mp3", storetest.TestSHA256([]byte(name)), 10, "audio/mpeg")
	sourceID := storetest.TestSHA256([]byte("source " + name))
	operation := storetest.TestMediaOperation("submit_supplied_media", "operator")
	operation.SourceID = sourceID
	receipt, err := s.RetainSuppliedMedia(t.Context(), processingstore.MediaPublicationRequest{
		Operation: operation, SourceID: sourceID,
		ContentVersion: storetest.MustVersion(t, s, node.CurrentVersionID), CaptureJSON: "{}",
		Occurrence: processingstore.MediaOccurrenceInput{SourceID: sourceID, Principal: "operator", Ref: name,
			Revision: "1", Filename: name + ".mp3", MessageJSON: "{}"},
	})
	require.NoError(t, err)
	return recordingWithInputs{store: s, folder: folder, node: node, receipt: receipt, inputs: "/media-input/"}
}

// addInput imports a transcript or caption with the given text and returns its document ID.
func (r recordingWithInputs) addInput(t *testing.T, kind, text string) int64 {
	t.Helper()
	hash := storetest.TestSHA256([]byte(text))
	operation := storetest.TestMediaOperation("import_recording_artifact", "operator")
	operation.SourceID = r.receipt.SourceID
	receipt, err := r.store.ImportMediaInputArtifact(t.Context(), processingstore.MediaInputArtifactRequest{
		Operation: operation, InputID: storetest.TestSHA256([]byte(r.receipt.OccurrenceID + kind + text)),
		OccurrenceID: r.receipt.OccurrenceID, SourceVersionID: r.receipt.SourceVersionID,
		VirtualPath: r.inputs + hash + ".txt", MediaType: "text/plain", ByteLength: 10,
		Physical: corestore.BlobPhysical{Encoding: "raw", StoredBytes: 10, Created: true},
		Kind:     kind, Origin: "supplied", InputSHA: hash,
	})
	require.NoError(t, err)
	return storetest.MustVersion(t, r.store, receipt.ContentVersionID).NodeID
}

func checkRecordingTrashTakesItsText(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	requireTrashed := func(want bool, ids ...int64) {
		t.Helper()
		for _, id := range ids {
			node, err := s.NodeByID(t.Context(), id)
			require.NoError(t, err)
			require.Equal(t, want, node.TrashedAt != nil, "document %d (%s)", id, node.Name)
		}
	}
	trash := func(id int64) {
		t.Helper()
		_, _, err := s.Trash(t.Context(), id, corestore.UnconditionalRev)
		require.NoError(t, err)
	}
	restore := func(id int64) {
		t.Helper()
		_, _, err := s.Restore(t.Context(), id, corestore.UnconditionalRev)
		require.NoError(t, err)
	}

	first, second := retainRecording(t, s, "first"), retainRecording(t, s, "second")
	transcript := first.addInput(t, processingstore.MediaInputTranscript, "first transcript")
	caption := first.addInput(t, processingstore.MediaInputCaption, "first caption")
	shared := first.addInput(t, processingstore.MediaInputTranscript, "shared transcript")
	require.Equal(t, shared, second.addInput(t, processingstore.MediaInputTranscript, "shared transcript"))
	discarded := first.addInput(t, processingstore.MediaInputTranscript, "discarded transcript")
	ordinary := storetest.MustFile(t, s, s.RootID(), "ordinary.txt", storetest.TestSHA256([]byte("ordinary")), 10, "text/plain").ID

	edited := first.addInput(t, processingstore.MediaInputTranscript, "corrected transcript")
	storetest.MustReplace(t, s, edited, storetest.MustNode(t, s, edited).Revision,
		storetest.TestSHA256([]byte("owner's corrections")), 12, "text/plain")

	// The owner removed one transcript earlier, so restoring must leave it out.
	trash(discarded)
	trash(first.node.ID)
	requireTrashed(true, transcript, caption, discarded)
	requireTrashed(false, shared, edited, ordinary)

	// Text that arrives for a trashed recording stays out of the vault too.
	late := first.addInput(t, processingstore.MediaInputTranscript, "late transcript")
	requireTrashed(true, late)

	restore(first.node.ID)
	requireTrashed(false, transcript, caption, shared, late)
	requireTrashed(true, discarded)

	// Trashing a folder takes the text of every recording in it.
	trash(first.folder.ID)
	requireTrashed(true, transcript, caption, late)
	requireTrashed(false, shared)
	trash(second.folder.ID)
	requireTrashed(true, shared)
	restore(first.folder.ID)
	requireTrashed(false, transcript, caption, late, shared)
	requireTrashed(true, second.node.ID)

	// Revoking the last live use has the same effect as trashing it.
	revoke := storetest.TestMediaOperation("revoke_occurrence", "operator")
	_, err := s.RecordMediaOccurrenceRevocation(t.Context(), revoke, first.receipt.OccurrenceID, "1")
	require.NoError(t, err)
	requireTrashed(true, transcript, caption, late, shared)
	requireTrashed(false, first.node.ID)
}

func TestRecordingRestoreKeepsEarlierTextDeletionWithEqualClockTimes(t *testing.T) {
	t.Parallel()
	for _, audited := range []bool{false, true} {
		name := "ordinary"
		if audited {
			name = "audited"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := storetest.New(t)
				recording := retainRecording(t, s, "call")
				recording.inputs = "/call/text/"
				discarded := recording.addInput(t, processingstore.MediaInputTranscript, "discarded transcript")
				retained := recording.addInput(t, processingstore.MediaInputCaption, "retained caption")
				if audited {
					storetest.SeedInitialAuditAuthority(t, s, recording.folder.ID)
				}
				before := time.Now()
				for _, id := range []int64{discarded, recording.node.ID} {
					_, _, err := s.Trash(t.Context(), id, corestore.UnconditionalRev)
					require.NoError(t, err)
				}
				var late int64
				if !audited {
					late = recording.addInput(t, processingstore.MediaInputTranscript, "late transcript")
				}
				// Both deletions run in the same clock tick, as can happen on Windows.
				require.Equal(t, before, time.Now())
				_, _, err := s.Restore(t.Context(), recording.node.ID, corestore.UnconditionalRev)
				require.NoError(t, err)
				require.NotNil(t, storetest.MustNode(t, s, discarded).TrashedAt)
				require.Nil(t, storetest.MustNode(t, s, retained).TrashedAt)
				if late != 0 {
					require.Nil(t, storetest.MustNode(t, s, late).TrashedAt)
				}
				require.NoError(t, s.ValidateMetadata(t.Context()))
			})
		})
	}
}

func TestAuditedRecordingTrashTakesItsText(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	recording := retainRecording(t, s, "call")
	recording.inputs = "/call/text/"
	inside := recording.addInput(t, processingstore.MediaInputTranscript, "audited transcript")
	recording.inputs = "/media-input/"
	outside := recording.addInput(t, processingstore.MediaInputCaption, "caption outside the audited folder")
	storetest.SeedInitialAuditAuthority(t, s, recording.folder.ID)

	_, _, err := s.Trash(t.Context(), recording.node.ID, corestore.UnconditionalRev)
	require.NoError(t, err)
	require.NotNil(t, storetest.MustNode(t, s, inside).TrashedAt)
	// An audited vault refuses changes outside its audited folders.
	require.Nil(t, storetest.MustNode(t, s, outside).TrashedAt)
	require.NoError(t, s.ValidateMetadata(t.Context()))

	_, _, err = s.Restore(t.Context(), recording.node.ID, corestore.UnconditionalRev)
	require.NoError(t, err)
	require.Nil(t, storetest.MustNode(t, s, recording.node.ID).TrashedAt)
	require.Nil(t, storetest.MustNode(t, s, inside).TrashedAt)
	require.NoError(t, s.ValidateMetadata(t.Context()))
	restored := storetest.New(t)
	require.NoError(t, restored.ImportMetadata(t.Context(), bytes.NewReader(storetest.ExportMetadata(t, s))))
}

// A transcript that cannot return to its audited folder must not keep the
// recording in the trash.
func TestAuditedRecordingRestoresWithoutItsTextFolder(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	recording := retainRecording(t, s, "call")
	recording.inputs = "/call/text/"
	transcript := recording.addInput(t, processingstore.MediaInputTranscript, "audited transcript")
	storetest.SeedInitialAuditAuthority(t, s, recording.folder.ID)

	for _, id := range []int64{recording.node.ID, storetest.MustNodeAt(t, s, "/call/text").ID} {
		_, _, err := s.Trash(t.Context(), id, corestore.UnconditionalRev)
		require.NoError(t, err)
	}
	_, _, err := s.Restore(t.Context(), recording.node.ID, corestore.UnconditionalRev)
	require.NoError(t, err)
	require.Nil(t, storetest.MustNode(t, s, recording.node.ID).TrashedAt)
	require.NotNil(t, storetest.MustNode(t, s, transcript).TrashedAt)
	require.NoError(t, s.ValidateMetadata(t.Context()))
}
