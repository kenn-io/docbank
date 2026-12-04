package formatdetect_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"strings"
	"testing"

	"github.com/pdfcpu/pdfcpu/pkg/api"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/model"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/document/internal/formatdetect"
	"go.kenn.io/docbank/document/media/mediatest"
)

func TestUnlockPDF(t *testing.T) {
	for _, tc := range []struct {
		name, user string
		passwords  []string
		keyBits    int
		wantErr    error
	}{
		{"wrong password", "open", []string{"wrong"}, 128, formatdetect.ErrPDFEncrypted},
		{"user password", "open", []string{"wrong", "open"}, 256, nil},
		{"empty user password", "", nil, 256, nil},
		{"owner password", "open", []string{"owner"}, 128, nil},
		{"AES-256 password with space", "open pass", []string{"open pass"}, 256, nil},
		{"AES-256 password with punctuation", "open £’", []string{"open £’"}, 256, nil},
		{"prohibited candidate before matching password", "open", []string{"\x07", "open"}, 256, nil},
		{"legacy encoding candidate before matching password", "open", []string{"£", "open"}, 256, nil},
		{"AES-128 password with space", "open pass", []string{"open pass"}, 128, nil},
		// Legacy PDF handlers compare PDFDocEncoding A3 for the UTF-8 password £.
		{"PDFDocEncoding", "\xa3", []string{"£"}, 128, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source, err := mediatest.EncryptedPDF(t.Context(), tc.user, "owner", tc.keyBits)
			require.NoError(t, err)
			plain, _, err := formatdetect.UnlockPDF(t.Context(), source, tc.passwords, 1<<20)
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			pages, err := formatdetect.CountPDFPages(t.Context(), plain)
			require.NoError(t, err)
			require.Equal(t, int64(1), pages)
		})
	}
	_, _, err := formatdetect.UnlockPDF(t.Context(), []byte("broken PDF"), []string{"wrong", "open"}, 1<<20)
	require.Error(t, err)
	require.NotErrorIs(t, err, formatdetect.ErrPDFEncrypted)
}

func TestCountPDFPagesPasswordPolicy(t *testing.T) {
	plain := mediatest.PDFObjects("page count", []string{
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [3 0 R 4 0 R 5 0 R] /Count 3 >>",
		"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] >>",
		"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] >>",
		"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] >>",
	})
	ownerOnly, err := mediatest.EncryptPDF(t.Context(), plain, "", "owner", 128)
	require.NoError(t, err)
	protected, err := mediatest.EncryptedPDF(t.Context(), "open", "owner", 128)
	require.NoError(t, err)
	objects := []string{
		"<< /Type /Catalog /Pages 2 0 R >>",
		"",
	}
	// Streams cannot live inside /ObjStm, so an incompressible content stream
	// raises len(encrypted) above the decoded /ObjStm size without inflating
	// the page count, while WriteObjectStream=false still expands decrypted > encrypted.
	var padding bytes.Buffer
	var counter [8]byte
	for i := range 256 {
		binary.BigEndian.PutUint64(counter[:], uint64(i))
		sum := sha256.Sum256(counter[:])
		fmt.Fprintf(&padding, "%% %x\n", sum)
	}
	objects = append(objects, fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", padding.Len(), padding.String()))
	const compressedPages = 64
	kids := make([]string, 0, compressedPages)
	for index := range compressedPages {
		kids = append(kids, fmt.Sprintf("%d 0 R", index+4))
		pageObj := "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] >>"
		if index == 0 {
			pageObj = "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Contents 3 0 R >>"
		}
		objects = append(objects, pageObj)
	}
	objects[1] = fmt.Sprintf("<< /Type /Pages /Kids [%s] /Count %d >>", strings.Join(kids, " "), compressedPages)
	compressed := mediatest.PDFObjects("compressed page count", objects)
	var packed, decrypted bytes.Buffer
	require.NoError(t, api.Optimize(t.Context(), bytes.NewReader(compressed), &packed, model.NewStatelessConfiguration(), nil))
	encrypted, err := mediatest.EncryptPDF(t.Context(), packed.Bytes(), "", "owner", 128)
	require.NoError(t, err)
	require.Contains(t, string(encrypted), "/ObjStm")
	configuration := model.NewStatelessConfiguration()
	configuration.WriteObjectStream = false
	configuration.WriteXRefStream = false
	require.NoError(t, api.Decrypt(t.Context(), bytes.NewReader(encrypted), &decrypted, configuration))
	require.Greater(t, decrypted.Len(), len(encrypted))

	for _, tc := range []struct {
		name    string
		count   func(context.Context, []byte) (int64, error)
		data    []byte
		pages   int64
		wantErr error
	}{
		{"owner password", formatdetect.CountPDFPagesWithEmptyPassword, ownerOnly, 3, nil},
		{"user password", formatdetect.CountPDFPagesWithEmptyPassword, protected, 0, formatdetect.ErrPDFEncrypted},
		{"strict owner password", formatdetect.CountPDFPages, ownerOnly, 0, formatdetect.ErrPDFEncrypted},
		{"strict user password", formatdetect.CountPDFPages, protected, 0, formatdetect.ErrPDFEncrypted},
		{"compressed owner password", formatdetect.CountPDFPagesWithEmptyPassword, encrypted, compressedPages, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pages, err := tc.count(t.Context(), tc.data)
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tc.pages, pages)
		})
	}
}

func TestUnlockPDFBoundsExpandedObjectOutput(t *testing.T) {
	// Encrypted object streams compress these repetitive annotations.
	// Decryption writes ordinary objects, expanding them beyond the limit.
	objects := []string{
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		"",
	}
	var annotations strings.Builder
	for i := range 40 {
		fmt.Fprintf(&annotations, "%d 0 R ", i+4)
		objects = append(objects, "<< /Type /Annot /Subtype /Text /Rect [0 0 1 1] /Contents ("+strings.Repeat("synthetic ", 800)+") >>")
	}
	objects[2] = "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 100 100] /Annots [" + annotations.String() + "] >>"
	plain := mediatest.PDFObjects("compressed objects", objects)
	var packed bytes.Buffer
	require.NoError(t, api.Optimize(t.Context(), bytes.NewReader(plain), &packed, model.NewStatelessConfiguration(), nil))
	encrypted, err := mediatest.EncryptPDF(t.Context(), packed.Bytes(), "open", "owner", 128)
	require.NoError(t, err)
	const maxExpandedBytes = 64 << 10
	require.Less(t, len(encrypted), maxExpandedBytes)
	unlocked, _, err := formatdetect.UnlockPDF(t.Context(), encrypted, []string{"open"}, maxExpandedBytes)
	require.ErrorIs(t, err, formatdetect.ErrPDFExpandedBytes)
	require.Nil(t, unlocked)
}
