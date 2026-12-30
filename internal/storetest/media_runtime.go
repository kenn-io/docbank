package storetest

import (
	"testing"

	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
)

func SuppliedMediaPublicationFixture(t *testing.T, s *store.Store) processingstore.MediaPublicationRequest {
	t.Helper()
	file := MustFile(t, s, s.RootID(), "recording.mp3", TestSHA256([]byte("recording")), 10, "audio/mpeg")
	version := MustVersion(t, s, file.CurrentVersionID)
	sourceID := TestSHA256([]byte("supplied-source"))
	return processingstore.MediaPublicationRequest{
		Operation: processingstore.MediaOperation{ID: "00000000-0000-4000-8000-000000000061", Principal: "operator",
			Verb: "submit_supplied_media", RequestSHA256: TestSHA256([]byte("request")), SourceID: sourceID},
		SourceID: sourceID, ContentVersion: version, CaptureJSON: "{}",
		Occurrence: processingstore.MediaOccurrenceInput{SourceID: sourceID, Principal: "operator", Ref: "recording",
			Revision: "1", Filename: "recording.mp3", MessageJSON: "{}"},
	}
}
