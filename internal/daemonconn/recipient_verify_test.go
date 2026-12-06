package daemonconn

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/processing"
)

func buildTestRecipientZIP(t *testing.T, count int) ([]byte, processing.RecipientPackageReceipt) {
	t.Helper()
	docs := make([]processing.RecipientPackageDocument, count)
	pdfs := make([][]byte, count)
	texts := make([][]byte, count)
	for i := range count {
		pdfs[i] = fmt.Appendf(nil, "%%PDF-1.7 synthetic doc %d\n", i+1)
		texts[i] = fmt.Appendf(nil, "SAFE DOCUMENT %d\f", i+1)
		pdfSum := sha256.Sum256(pdfs[i])
		textSum := sha256.Sum256(texts[i])
		label := fmt.Sprintf("CASE%06d", i+1)
		docs[i] = processing.RecipientPackageDocument{
			Ordinal:                i + 1,
			DocumentID:             label,
			AllocationID:           fmt.Sprintf("%08d-1111-4111-8111-111111111111", i+1),
			NamespaceID:            "22222222-2222-4222-8222-222222222222",
			ArtifactManifestSHA256: strings.Repeat("a", 64),
			RecipeSHA256:           strings.Repeat("b", 64),
			ReviewSHA256:           strings.Repeat("c", 64),
			PageCount:              1,
			Labels:                 []string{label},
			PDF: processing.RecipientPackageFile{
				Path:   fmt.Sprintf("VOL001/PDF/%06d.pdf", i+1),
				Size:   int64(len(pdfs[i])),
				SHA256: hex.EncodeToString(pdfSum[:]),
			},
			Text: processing.RecipientPackageFile{
				Path:   fmt.Sprintf("VOL001/TEXT/%06d.txt", i+1),
				Size:   int64(len(texts[i])),
				SHA256: hex.EncodeToString(textSum[:]),
			},
		}
	}
	var out bytes.Buffer
	receipt, err := processing.WriteRecipientPackage(t.Context(), &out, docs, func(_ context.Context, i int) (io.ReadCloser, []byte, error) {
		return io.NopCloser(bytes.NewReader(pdfs[i])), texts[i], nil
	})
	require.NoError(t, err)
	return out.Bytes(), receipt
}

func rewriteRecipientZIP(t *testing.T, archive []byte, mutate func(w *zip.Writer, entries []*zip.File)) []byte {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
	require.NoError(t, err)
	var out bytes.Buffer
	zw := zip.NewWriter(&out)
	mutate(zw, zr.File)
	require.NoError(t, zw.Close())
	return out.Bytes()
}

func copyZipEntry(t *testing.T, zw *zip.Writer, f *zip.File, override []byte, method uint16) {
	t.Helper()
	header := &zip.FileHeader{Name: f.Name, Method: method, ModifiedDate: 33} //nolint:staticcheck // DOS date avoids extended timestamps.
	header.SetMode(0o600)
	w, err := zw.CreateHeader(header)
	require.NoError(t, err)
	if override != nil {
		_, err = w.Write(override)
		require.NoError(t, err)
		return
	}
	r, err := f.Open()
	require.NoError(t, err)
	_, err = io.Copy(w, io.LimitReader(r, processing.MaxRecipientPackageMetadataBytes))
	require.NoError(t, err)
	require.NoError(t, r.Close())
}

func TestVerifyRecipientPackageArchive(t *testing.T) {
	t.Parallel()
	archive, expected := buildTestRecipientZIP(t, 2)
	verified, err := VerifyRecipientPackageArchive(t.Context(), bytes.NewReader(archive), int64(len(archive)))
	require.NoError(t, err)
	require.Equal(t, expected, verified.Receipt)
	require.Len(t, verified.ReceiptSHA256, 64)
	require.Len(t, verified.PDFs, 2)
	for i, pdf := range verified.PDFs {
		got, err := io.ReadAll(pdf)
		require.NoError(t, err)
		require.Equal(t, fmt.Sprintf("%%PDF-1.7 synthetic doc %d\n", i+1), string(got))
	}

	// Confirm an unchanged rewrite passes so every mutation case below fails only for its target edit.
	unchanged := rewriteRecipientZIP(t, archive, func(zw *zip.Writer, entries []*zip.File) {
		for _, f := range entries {
			copyZipEntry(t, zw, f, nil, zip.Store)
		}
	})
	rewritten, err := VerifyRecipientPackageArchive(t.Context(), bytes.NewReader(unchanged), int64(len(unchanged)))
	require.NoError(t, err)
	require.Equal(t, expected, rewritten.Receipt)

	cases := map[string][]byte{
		"empty":     nil,
		"truncated": archive[:len(archive)/2],
		"extra entry": rewriteRecipientZIP(t, archive, func(zw *zip.Writer, entries []*zip.File) {
			for _, f := range entries {
				copyZipEntry(t, zw, f, nil, zip.Store)
			}
			h := &zip.FileHeader{Name: "stray.txt", Method: zip.Store, ModifiedDate: 33} //nolint:staticcheck // DOS date matches writer.
			w, err := zw.CreateHeader(h)
			require.NoError(t, err)
			_, err = w.Write([]byte("stray"))
			require.NoError(t, err)
		}),
		"zip comment": rewriteRecipientZIP(t, archive, func(zw *zip.Writer, entries []*zip.File) {
			for _, f := range entries {
				copyZipEntry(t, zw, f, nil, zip.Store)
			}
			require.NoError(t, zw.SetComment("unexpected"))
		}),
		"deflated receipt": rewriteRecipientZIP(t, archive, func(zw *zip.Writer, entries []*zip.File) {
			for i, f := range entries {
				method := zip.Store
				if i == len(entries)-1 {
					method = zip.Deflate
				}
				copyZipEntry(t, zw, f, nil, method)
			}
		}),
		"tampered pdf": rewriteRecipientZIP(t, archive, func(zw *zip.Writer, entries []*zip.File) {
			for i, f := range entries {
				var override []byte
				if i == 2 {
					override = []byte("%PDF-1.7 tampered doc 2\n")
				}
				copyZipEntry(t, zw, f, override, zip.Store)
			}
		}),
		"tampered opt": rewriteRecipientZIP(t, archive, func(zw *zip.Writer, entries []*zip.File) {
			for _, f := range entries {
				var override []byte
				if f.Name == "VOL001/DATA.OPT" {
					override = []byte("BAD,VOL001,PDF\\000001.pdf,Y,,,1\r\n")
				}
				copyZipEntry(t, zw, f, override, zip.Store)
			}
		}),
		"unknown receipt member": rewriteRecipientZIP(t, archive, func(zw *zip.Writer, entries []*zip.File) {
			for i, f := range entries {
				var override []byte
				if i == len(entries)-1 {
					r, err := f.Open()
					require.NoError(t, err)
					raw, err := io.ReadAll(r)
					require.NoError(t, err)
					require.NoError(t, r.Close())
					override = bytes.Replace(raw, []byte(`{"contract":`), []byte(`{"extra":1,"contract":`), 1)
				}
				copyZipEntry(t, zw, f, override, zip.Store)
			}
		}),
	}
	for name, data := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := VerifyRecipientPackageArchive(t.Context(), bytes.NewReader(data), int64(len(data)))
			if name == "empty" {
				require.ErrorIs(t, err, processing.ErrRecipientPackageLimit)
				return
			}
			require.ErrorIs(t, err, processing.ErrRecipientPackageIntegrity)
		})
	}
}
