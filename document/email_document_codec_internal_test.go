package document

import (
	"encoding/json/v2"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestEmailDocumentJSONCollectionLimitCountsArrayElements(t *testing.T) {
	const limit = 8
	identity := EmailDocumentIdentity{
		NodeID: 1, VersionID: "00000000-0000-4000-8000-000000000001",
		SHA256: strings.Repeat("a", 64), Size: 128,
	}
	receipt := EmailDocumentPublicationReceipt{
		OperationID: "synthetic-attachments", RequestDigest: strings.Repeat("b", 64),
		CreatedAt: "2026-01-01T00:00:00Z", InventoryState: "complete",
	}
	for i := range limit {
		child := identity
		child.NodeID += int64(i + 1)
		child.VersionID = fmt.Sprintf("00000000-0000-4000-8000-%012d", i+2)
		receipt.Relations = append(receipt.Relations, EmailDocumentRelation{
			OperationID: receipt.OperationID, Order: i + 1, Parent: identity,
			GenerationID: strings.Repeat("c", 64), AttachmentID: strings.Repeat("d", 64),
			PartPath: fmt.Sprintf("1.%d", i+1), SiblingOrder: i + 1,
			Filename: fmt.Sprintf("attachment-%d.txt", i+1), Outcome: "decoded", Child: &child,
		})
	}
	// Each relation contains nested Parent and Child objects, so at the exact array
	// limit the JSON holds more than 3*limit objects; only array elements count.
	raw, err := json.Marshal(receipt)
	require.NoError(t, err)
	var got EmailDocumentPublicationReceipt
	require.NoError(t, unmarshalEmailDocumentJSONWithLimit(raw, &got, limit))
	require.NoError(t, validateEmailDocumentReceiptWithLimit(got, limit))
	require.Equal(t, receipt, got)

	// The extra relation is valid on its own, so only the relation count can
	// reject the receipt.
	extra := receipt.Relations[0]
	extra.Order = limit + 1
	receipt.Relations = append(receipt.Relations, extra)
	raw, err = json.Marshal(receipt)
	require.NoError(t, err)
	var oversized EmailDocumentPublicationReceipt
	require.ErrorContains(t, unmarshalEmailDocumentJSONWithLimit(raw, &oversized, limit), "collection exceeds limit")
	require.EqualError(t, validateEmailDocumentReceiptWithLimit(receipt, limit), "invalid email document receipt")
}
