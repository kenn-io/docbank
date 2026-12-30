package storetest

import (
	"testing"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/store"
)

func AttachmentRequest(t *testing.T, s *store.Store, view photostore.EmailMetadataView, operation string) document.EmailDocumentPublicationRequest {
	t.Helper()
	dir := MustNode(t, s, s.RootID())
	return document.EmailDocumentPublicationRequest{OperationID: operation, Parent: document.EmailDocumentIdentity{NodeID: view.Version.NodeID, VersionID: view.Version.ID, SHA256: view.Version.BlobHash, Size: view.Version.Size}, GenerationID: view.Generation.ID, AttachmentID: view.Attachment.ID, DestinationID: dir.ID, DestinationRevision: dir.Revision, Reuse: []document.EmailDocumentReuse{}}
}
