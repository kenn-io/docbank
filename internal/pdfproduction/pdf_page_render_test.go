package pdfproduction

import (
	"bytes"
	"fmt"
	"image"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document/media/mediatest"
)

func TestRenderDistinctPDFPages(t *testing.T) {
	data := mediatest.PDFScanPages(2)
	first, err := RenderPDFPage(t.Context(), data, 0, 20, 1600)
	require.NoError(t, err)
	size, format, err := image.DecodeConfig(bytes.NewReader(first))
	require.NoError(t, err)
	require.Equal(t, "jpeg", format)
	require.LessOrEqual(t, max(size.Width, size.Height), 1600)
	second, err := RenderPDFPage(t.Context(), data, 1, 20, 1600)
	require.NoError(t, err)
	require.NotEqual(t, first, second)
	_, err = RenderPDFPage(t.Context(), data, 2, 20, 1600)
	require.Error(t, err)
	rendered, err := RenderPDFPage(t.Context(), mediatest.PDFTextPages([]string{"words"}, false), 0, 20, 1600)
	require.NoError(t, err)
	require.NotEmpty(t, rendered)
	rendered, err = RenderPDFPage(t.Context(), mediatest.PDFTextPages([]string{"   "}, false), 0, 20, 1600)
	require.NoError(t, err)
	require.NotEmpty(t, rendered)
}

func TestScannedPDFPages(t *testing.T) {
	for _, tc := range []struct {
		name string
		data []byte
		want []int
	}{
		{"page numbers over scans", mediatest.PDFScanPages(2, "1", "2"), []int{0, 1}},
		{"small receipt with page number", mediatest.PDFTextPages([]string{"1"}, false), []int{0}},
		{"small logo with paragraph", mediatest.PDFTextPages([]string{"a paragraph with sufficient native text"}, false), nil},
		{"whitespace overlay", mediatest.PDFTextPages([]string{"   "}, false), []int{0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, pages, err := ScannedPDFPages(t.Context(), tc.data, 5000, 20)
			require.NoError(t, err)
			require.Equal(t, tc.want, pages)
		})
	}
}

func TestImageUnionArea(t *testing.T) {
	require.InDelta(t, 40.0, imageUnionArea([]imageBox{{-2, 0, 4, 10}, {0, 0, 4, 10}}, 10, 10), 1e-9)
	require.InDelta(t, 60.0, imageUnionArea([]imageBox{{0, 0, 4, 10}, {2, 0, 6, 10}}, 10, 10), 1e-9)
}

func TestScannedPDFImageObjects(t *testing.T) {
	for _, tc := range []struct {
		name, objects, drawing string
		scanned                bool
	}{
		{"image in transformed form", "/XObject << /Art 6 0 R >>", "q 2 0 0 2 0 0 cm /Art Do Q", true},
		{"overlapping images below half", "/XObject << /Photo 5 0 R >>", "q 40 0 0 100 0 0 cm /Photo Do Q q 40 0 0 100 0 0 cm /Photo Do Q", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			content := "BT /F1 8 Tf 1 90 Td (native paragraph with enough readable characters) Tj ET " + tc.drawing
			form := "q 40 0 0 40 0 0 cm /Photo Do Q"
			data := mediatest.PDFObjects("synthetic image objects", []string{
				"<< /Type /Catalog /Pages 2 0 R >>",
				"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
				"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 100 100] /Resources << /Font << /F1 << /Type /Font /Subtype /Type1 /BaseFont /Helvetica >> >> " + tc.objects + " >> /Contents 4 0 R >>",
				fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(content), content),
				"<< /Type /XObject /Subtype /Image /Width 1 /Height 1 /ColorSpace /DeviceRGB /BitsPerComponent 8 /Length 3 >>\nstream\nABC\nendstream",
				fmt.Sprintf("<< /Type /XObject /Subtype /Form /BBox [0 0 40 40] /Resources << /XObject << /Photo 5 0 R >> >> /Length %d >>\nstream\n%s\nendstream", len(form), form),
			})
			_, pages, err := ScannedPDFPages(t.Context(), data, 20, 20)
			require.NoError(t, err)
			require.Equal(t, tc.scanned, len(pages) == 1)
		})
	}
}
