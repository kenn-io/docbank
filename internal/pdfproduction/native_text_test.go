package pdfproduction

import (
	"bytes"
	"context"
	"image"
	"runtime/debug"
	"strings"
	"testing"

	"github.com/go-pdf/fpdf"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/redaction"
	"go.kenn.io/docbank/internal/canonical"
	"go.kenn.io/docbank/internal/redactiontest"
)

func TestNativeImagesEqualRGBASubimages(t *testing.T) {
	bounds := image.Rect(2, 31, 6, 34)
	left, ok := image.NewRGBA(image.Rect(0, 0, 8, 35)).SubImage(bounds).(*image.RGBA)
	require.True(t, ok)
	right, ok := image.NewRGBA(image.Rect(1, 30, 10, 35)).SubImage(bounds).(*image.RGBA)
	require.True(t, ok)
	left.Pix[left.PixOffset(bounds.Max.X, bounds.Min.Y)] = 1

	equal, err := nativeImagesEqual(t.Context(), left, right)
	require.NoError(t, err)
	require.True(t, equal)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = nativeImagesEqual(ctx, left, right)
	require.ErrorIs(t, err, context.Canceled)

	last := right.PixOffset(bounds.Max.X-1, bounds.Max.Y-1)
	for _, channel := range []int{0, 3} {
		right.Pix[last+channel] = 1
		equal, err = nativeImagesEqual(t.Context(), left, right)
		require.NoError(t, err)
		require.False(t, equal)
		right.Pix[last+channel] = 0
	}
}

func TestNativeVisibilityAmbiguityStopsOnCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := nativeGlyphAmbiguity(ctx, image.Rect(0, 0, 100, 100), []image.Rectangle{image.Rect(0, 0, 100, 100)})
	require.ErrorIs(t, err, context.Canceled)
}

func buildNativeTextPDF(tb testing.TB, count int) ([]byte, document.PageSource, []document.PageFrameV1) {
	tb.Helper()
	pdf := fpdf.New("P", "pt", "Letter", "")
	pdf.SetFont("Helvetica", "", 12)
	for range count {
		pdf.AddPage()
		pdf.Text(72, 72, "alpha")
	}
	var encoded bytes.Buffer
	require.NoError(tb, pdf.Output(&encoded))
	data := encoded.Bytes()
	source := document.PageSource{VersionID: "00000000-0000-4000-8000-000000000001",
		SHA256: hashBytes(data), Size: int64(len(data))}
	frames := make([]document.PageFrameV1, count)
	for index := range frames {
		var err error
		frames[index], err = document.NewPDFPageFrame(source, index+1,
			[4]float64{0, 0, 612, 792}, [4]float64{0, 0, 612, 792}, 0)
		require.NoError(tb, err)
	}
	return data, source, frames
}

func assertAlphaNativePages(tb testing.TB, pages []NativeTextPage, count int) {
	tb.Helper()
	require.Len(tb, pages, count)
	for index, page := range pages {
		require.Equal(tb, index+1, page.Number)
		var text strings.Builder
		for _, glyph := range page.Glyphs {
			text.WriteString(glyph.Text)
		}
		require.Equal(tb, "alpha", text.String())
	}
}

func TestInspectNativeTextAcrossPages(t *testing.T) {
	// A live 512 MiB backing buffer can delay GC past the worker's RSS ceiling.
	// Exercise all 16 supported native pages without relying on earlier GC.
	previousGC := debug.SetGCPercent(300)
	defer debug.SetGCPercent(previousGC)
	const count = 16
	data, source, frames := buildNativeTextPDF(t, count)
	pages, err := InspectNativeText(t.Context(), Source{t.TempDir(),
		bytes.NewReader(data), source.Size, source.SHA256}, frames, nil)
	require.NoError(t, err)
	assertAlphaNativePages(t, pages, count)
	// Each page fits on its own, but retaining both must honor the
	// document observation budget before alignment builds the map.
	first, _, err := canonical.BoundedSize(pages[0], 1<<20)
	require.NoError(t, err)
	second, _, err := canonical.BoundedSize(pages[1], 1<<20)
	require.NoError(t, err)
	_, err = inspectNativeText(t.Context(), nativeTextInput{source: Source{t.TempDir(),
		bytes.NewReader(data), source.Size, source.SHA256}, frames: frames, maxObservationBytes: first + second - 1})
	var problem *redaction.Problem
	require.ErrorAs(t, err, &problem)
	require.Equal(t, "render_limit", problem.Code)
}

func BenchmarkInspectNativeText1000Pages(b *testing.B) {
	previousGC := debug.SetGCPercent(300)
	defer debug.SetGCPercent(previousGC)
	const count = 1000
	data, source, frames := buildNativeTextPDF(b, count)
	b.ReportAllocs()
	for b.Loop() {
		pages, err := InspectNativeText(b.Context(), Source{b.TempDir(),
			bytes.NewReader(data), source.Size, source.SHA256}, frames, nil)
		require.NoError(b, err)
		assertAlphaNativePages(b, pages, count)
	}
}

func TestInspectNativeTextFromInspection(t *testing.T) {
	runtime := redactiontest.PageRuntime(t)
	const text = "of the staff of life, if it fits."
	data := redactiontest.FontPDF("BT /F1 12 Tf 72.37 720 Td ("+text+") Tj ET",
		"<< /Type /Font /Subtype /Type1 /BaseFont /Courier >>", "")
	source := document.PageSource{VersionID: "00000000-0000-4000-8000-000000000001",
		SHA256: hashBytes(data), Size: int64(len(data))}
	inspection, err := runtime.Inspect(t.Context(), data, source, "application/pdf")
	require.NoError(t, err)
	pages, err := InspectNativeTextFromInspection(t.Context(), NativeInspectionInput{
		Source:     Source{Reader: bytes.NewReader(data), Size: source.Size, SHA256: source.SHA256, StagingDirectory: t.TempDir()},
		Inspection: inspection, MaxObservationBytes: 8 << 20,
	})
	require.NoError(t, err)
	require.Len(t, pages, 1)
	var observed strings.Builder
	for _, glyph := range pages[0].Glyphs {
		require.Empty(t, glyph.GapReason)
		observed.WriteString(glyph.Text)
	}
	require.Equal(t, text, observed.String())
}
