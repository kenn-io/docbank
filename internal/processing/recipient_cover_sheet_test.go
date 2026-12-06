package processing

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/canonical"
)

func TestFormatRecipientCoverSheet(t *testing.T) {
	t.Parallel()
	docs := recipientTestDocuments(2, 2)
	docs[0].Labels = []string{"CASE|0001", "CASE|0002"}
	docs[0].DocumentID = docs[0].Labels[0]
	docs[1].Labels = []string{"CASE`0003", "CASE`0004"}
	docs[1].DocumentID = docs[1].Labels[0]
	var zipBuf bytes.Buffer
	receipt, err := WriteRecipientPackage(t.Context(), &zipBuf, docs, func(context.Context, int) (io.ReadCloser, []byte, error) {
		return io.NopCloser(strings.NewReader("PDF")), []byte("SAFE\fSECOND\f"), nil
	})
	require.NoError(t, err)
	archiveSum := sha256.Sum256(zipBuf.Bytes())
	rawReceipt, err := canonical.Marshal(receipt)
	require.NoError(t, err)
	receiptSum := sha256.Sum256(rawReceipt)

	in := RecipientCoverSheetInput{
		ArchiveName:   "recipient.zip",
		ArchiveSize:   int64(zipBuf.Len()),
		ArchiveSHA256: hex.EncodeToString(archiveSum[:]),
		ReceiptSHA256: hex.EncodeToString(receiptSum[:]),
		Receipt:       receipt,
	}
	out, err := FormatRecipientCoverSheet(in)
	require.NoError(t, err)

	text := string(out)
	require.Contains(t, text, "- **Archive:** `recipient.zip`\n")
	require.Contains(t, text, "- **Archive SHA-256:** `"+in.ArchiveSHA256+"`\n")
	require.Contains(t, text, "- **Receipt SHA-256:** `"+in.ReceiptSHA256+"`\n")
	require.Contains(t, text, "- **Documents:** 2\n- **Pages:** 4\n")
	require.Contains(t, text, "| 1 | `CASE\\|0001` | `CASE\\|0001` | `CASE\\|0002` | 2 | `VOL001/PDF/000001.pdf` |")
	require.Contains(t, text, "| 2 | ``CASE`0003`` | ``CASE`0003`` | ``CASE`0004`` | 2 | `VOL001/PDF/000002.pdf` |")
	require.Contains(t, text, "Unmasked image content and producer identity are not proven.")

	// Reject unsafe archive names, bad digests, and mismatched totals.
	for name, mutate := range map[string]func(*RecipientCoverSheetInput){
		"path separator": func(v *RecipientCoverSheetInput) { v.ArchiveName = "../recipient.zip" },
		"newline":        func(v *RecipientCoverSheetInput) { v.ArchiveName = "recipient\n.zip" },
		"bad archive sha": func(v *RecipientCoverSheetInput) {
			v.ArchiveSHA256 = "not-a-hash"
		},
		"zero size": func(v *RecipientCoverSheetInput) { v.ArchiveSize = 0 },
		"bad pages": func(v *RecipientCoverSheetInput) { v.Receipt.PageCount = 99 },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			bad := in
			mutate(&bad)
			_, err := FormatRecipientCoverSheet(bad)
			require.Error(t, err)
		})
	}
}
