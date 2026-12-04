package document_test

import (
	"encoding/json/v2"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
)

func TestEmailDocumentJSONRejectsUnboundedAndAmbiguousInput(t *testing.T) {
	for _, raw := range []string{`null`, `{"operation_id":"a","operation_id":"b"}`, `{"unknown":1}`, `{"destination_id":9007199254740992}`, `{"destination_id":1.0}`, `{"reuse":[` + strings.Repeat(`{},`, 1000) + `{}]}`, strings.Repeat(" ", 2<<20) + `{}`} {
		var request document.EmailDocumentPublicationRequest
		require.Error(t, document.UnmarshalEmailDocumentJSON([]byte(raw), &request))
	}
	var request document.EmailDocumentPublicationRequest
	require.NoError(t, document.UnmarshalEmailDocumentJSON([]byte(`{"operation_id":"synthetic","reuse":[]}`), &request))
	require.Equal(t, "synthetic", request.OperationID)
}

func TestEmailDocumentJSONCollectionCountsAttachmentObjects(t *testing.T) {
	identity := document.EmailDocumentIdentity{
		NodeID: 1, VersionID: "00000000-0000-4000-8000-000000000001",
		SHA256: strings.Repeat("a", 64), Size: 128,
	}
	receipt := document.EmailDocumentPublicationReceipt{
		OperationID: "synthetic-attachments", RequestDigest: strings.Repeat("b", 64),
		CreatedAt: "2026-01-01T00:00:00Z", InventoryState: "complete",
	}
	const sampleParts = 16
	for i := range sampleParts {
		child := identity
		child.NodeID += int64(i + 1)
		child.VersionID = fmt.Sprintf("00000000-0000-4000-8000-%012d", i+2)
		receipt.Relations = append(receipt.Relations, document.EmailDocumentRelation{
			OperationID: receipt.OperationID, Order: i + 1, Parent: identity,
			GenerationID: strings.Repeat("c", 64), AttachmentID: strings.Repeat("d", 64),
			PartPath: fmt.Sprintf("1.%d", i+1), SiblingOrder: i + 1,
			Filename: fmt.Sprintf("attachment-%d.txt", i+1), Outcome: "decoded", Child: &child,
		})
	}
	raw, err := json.Marshal(receipt)
	require.NoError(t, err)
	var gotReceipt document.EmailDocumentPublicationReceipt
	require.NoError(t, document.UnmarshalEmailDocumentJSON(raw, &gotReceipt))
	require.NoError(t, document.ValidateEmailDocumentReceipt(gotReceipt))
	require.Equal(t, receipt, gotReceipt)

	page := document.EmailDocumentRelationPage{Total: int64(len(receipt.Relations))}
	for _, relation := range receipt.Relations {
		page.Items = append(page.Items, document.EmailDocumentRelationStatus{
			Relation: relation, State: "pending", Reason: "text_extraction",
		})
	}
	page.NextOperationID, page.NextOrder = receipt.OperationID, len(page.Items)
	raw, err = json.Marshal(page)
	require.NoError(t, err)
	var got document.EmailDocumentRelationPage
	require.NoError(t, document.UnmarshalEmailDocumentJSON(raw, &got))
	require.Equal(t, page, got)
}

// TestEmailDocumentMaximumReceiptFitsJSONByteLimit checks that the JSON byte
// limit admits a receipt with the most relations the codec accepts when every
// relation field is as long as the receipt validator allows. The filename is
// plain ASCII, as SafeEmailFilename produces; a filename of control
// characters passes the validator but encodes up to six bytes per character,
// so this bound covers receipts built from safe filenames only.
func TestEmailDocumentMaximumReceiptFitsJSONByteLimit(t *testing.T) {
	const maxSafeInteger = 1<<53 - 1
	identity := document.EmailDocumentIdentity{
		NodeID: maxSafeInteger, VersionID: "ffffffff-ffff-4fff-bfff-ffffffffffff",
		SHA256: strings.Repeat("f", 64), Size: 128 << 20,
	}
	operationID := "a" + strings.Repeat("z", 127)
	relation := document.EmailDocumentRelation{
		OperationID: operationID, Order: 1, Parent: identity,
		GenerationID: strings.Repeat("c", 64), AttachmentID: strings.Repeat("d", 64),
		PartPath:     strings.Repeat("999999999.", 15) + "999999999",
		SiblingOrder: document.EmailDocumentMaxParts,
		Filename:     strings.Repeat("n", 240), Outcome: "decoded", Child: &identity,
	}
	receipt := document.EmailDocumentPublicationReceipt{
		OperationID: operationID, RequestDigest: strings.Repeat("b", 64),
		CreatedAt: "2026-01-01T00:00:00.999999999+14:00", InventoryState: "partial",
		Relations: []document.EmailDocumentRelation{relation},
	}
	require.NoError(t, document.ValidateEmailDocumentReceipt(receipt), "every relation field is at its validated maximum")

	// The widest Order on every relation over-counts the real receipt, so it
	// is an upper bound on any valid receipt's encoded size.
	relation.Order = document.EmailDocumentMaxParts
	receipt.Relations = slices.Repeat([]document.EmailDocumentRelation{relation}, document.EmailDocumentMaxParts)
	raw, err := json.Marshal(receipt)
	require.NoError(t, err)
	var got document.EmailDocumentPublicationReceipt
	require.NoError(t, document.UnmarshalEmailDocumentJSON(raw, &got), "maximum receipt is %d bytes", len(raw))
	require.Len(t, got.Relations, document.EmailDocumentMaxParts)
}
