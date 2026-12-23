package pdfproduction

import (
	"bytes"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/redaction"
	"go.kenn.io/docbank/internal/redactiontest"
)

func TestInspectActualTextMustMatchGlyphText(t *testing.T) {
	const font = "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica /Encoding /WinAnsiEncoding /ToUnicode 6 0 R >>"
	// The A glyph is mapped to the fi ligature, so its own text is "ﬁ".
	const cmap = "1 begincodespacerange <00> <FF> endcodespacerange 1 beginbfchar <41> <FB01> endbfchar"
	for _, tc := range []struct {
		name, glyph, actual, accepted string
		nested                        bool
	}{
		{name: "same text", glyph: "c", actual: "c", accepted: "c"},
		{name: "different text", glyph: "c", actual: "x"},
		{name: "expanded ligature", glyph: "A", actual: "fi", accepted: "fi"},
		{name: "different ligature", glyph: "A", actual: "fl"},
		{name: "nested spans", glyph: "c", actual: "c", nested: true},
		{name: "extra text", glyph: "c", actual: "cd"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			span := "/Span <</ActualText (" + tc.actual + ")>> BDC "
			glyph := "(" + tc.glyph + ") Tj EMC "
			if tc.nested {
				span, glyph = span+span, glyph+"EMC "
			}
			content := "BT /F1 24 Tf 72 720 Td (ab) Tj ET BT /F1 24 Tf 72 680 Td " + span + glyph + "ET"
			data := redactiontest.FontPDF(content, font, cmap)
			frame := mustPageFrame(t, document.PageSource{VersionID: "00000000-0000-4000-8000-000000000001",
				SHA256: sum(data), Size: int64(len(data))}, 1, [4]float64{0, 0, 612, 792}, [4]float64{0, 0, 612, 792}, 0)
			pages, err := InspectNativeText(t.Context(), Source{Reader: bytes.NewReader(data), Size: int64(len(data)),
				SHA256: sum(data), StagingDirectory: t.TempDir()}, []document.PageFrameV1{frame}, nil)
			require.NoError(t, err)
			var accepted strings.Builder
			refused := 0
			for _, glyph := range pages[0].Glyphs[2:] { // after "ab"
				switch glyph.GapReason {
				case "":
					accepted.WriteString(glyph.Text)
				case "actual_text_disagreement":
					refused++
				}
			}
			require.Equal(t, tc.accepted, accepted.String())
			require.Equal(t, tc.accepted == "", refused > 0, "glyphs %+v", pages[0].Glyphs)
		})
	}
}

func TestInspectActualTextWrappedHyphen(t *testing.T) {
	const font = "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica /Encoding /WinAnsiEncoding >>"
	const content = "BT /F1 24 Tf 72 720 Td /Span <</ActualText (Secret name. An exam-)>> BDC (Secret name. An exam-) Tj EMC 0 -32 Td (ple of wrapped text.) Tj ET"
	data := redactiontest.FontPDF(content, font, "")
	frame := mustPageFrame(t, document.PageSource{VersionID: "00000000-0000-4000-8000-000000000001",
		SHA256: sum(data), Size: int64(len(data))}, 1, [4]float64{0, 0, 612, 792}, [4]float64{0, 0, 612, 792}, 0)
	pages, err := InspectNativeText(t.Context(), Source{Reader: bytes.NewReader(data), Size: int64(len(data)),
		SHA256: sum(data), StagingDirectory: t.TempDir()}, []document.PageFrameV1{frame}, nil)
	require.NoError(t, err)
	var text strings.Builder
	for _, glyph := range pages[0].Glyphs {
		require.Empty(t, glyph.GapReason)
		text.WriteString(glyph.Text)
	}
	require.Equal(t, "Secret name. An exam-ple of wrapped text.", text.String())
}

func TestInspectVerifiedActualTextKeepsGlyphBoxes(t *testing.T) {
	// PDFium divides a substituted object's box evenly among its characters.
	// Narrow i glyphs would then push SECRET's boxes right of its ink.
	const font = "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica /Encoding /WinAnsiEncoding >>"
	inspect := func(content string) []NativeGlyph {
		data := redactiontest.FontPDF(content, font, "")
		frame := mustPageFrame(t, document.PageSource{VersionID: "00000000-0000-4000-8000-000000000001",
			SHA256: sum(data), Size: int64(len(data))}, 1, [4]float64{0, 0, 612, 792}, [4]float64{0, 0, 612, 792}, 0)
		pages, err := InspectNativeText(t.Context(), Source{Reader: bytes.NewReader(data), Size: int64(len(data)),
			SHA256: sum(data), StagingDirectory: t.TempDir()}, []document.PageFrameV1{frame}, nil)
		require.NoError(t, err)
		return pages[0].Glyphs
	}
	plain := inspect("BT /F1 24 Tf 72 720 Td (iiii SECRET) Tj ET")
	marked := inspect("BT /F1 24 Tf 72 720 Td /Span <</ActualText (iiii SECRET)>> BDC (iiii SECRET) Tj EMC ET")
	require.Len(t, marked, len(plain))
	for index := range plain {
		require.Equal(t, plain[index].Text, marked[index].Text)
		require.Empty(t, marked[index].GapReason, "glyph %d", index)
		require.Equal(t, plain[index].Bounds, marked[index].Bounds, "glyph %d %q", index, plain[index].Text)
	}
}

func TestAlignChromiumLigatureWords(t *testing.T) {
	// Chromium draws "ffi" in "office" as one DejaVu Sans glyph mapped to
	// U+FB03 and records the letters in /ActualText.
	data, err := os.ReadFile("testdata/chromium-dejavu-sans-ligature.pdf")
	require.NoError(t, err)
	const evidence = "Account holder Jordan Example signed the agreement on March 3. The\r\n" +
		"reference number is 4417-ALPHA and the balance stays private. Contact the\r\n" +
		"office before Friday.\r\n" +
		"Second paragraph keeps ordinary words like apple, river, and window."
	m := alignNativeFixture(t, data, evidence)
	require.Empty(t, m.Gaps)
	start := int64(strings.Index(m.Text, "office"))
	require.Positive(t, start)
	span := redaction.Span{Start: start, End: start + int64(len("office"))}
	decision := redaction.Decision{
		ID:       "00000000-0000-4000-8000-000000000002",
		MemberID: "00000000-0000-4000-8000-000000000003",
		Action:   "redact",
		Selector: redaction.Selector{Kind: "text", MapSHA256: m.SHA256, Span: &span},
	}
	plan := mustResolve(t, m, []redaction.Decision{decision}, QualifiedRecipe())
	redacted, err := redaction.Text(plan)
	require.NoError(t, err)
	require.Contains(t, string(redacted), "Contact the\r\n[REDACTED] before Friday.")
}

func TestInspectLigatureLettersShareOneGlyph(t *testing.T) {
	// A font's Unicode map can give one ligature glyph several letters, as
	// LaTeX and LibreOffice do. PDFium reports each with the glyph's whole box.
	const font = "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica /Encoding /WinAnsiEncoding /ToUnicode 6 0 R >>"
	for _, tc := range []struct{ name, unicode, accepted string }{
		{name: "ffi ligature", unicode: "006600660069", accepted: "ffi"},
		{name: "fl ligature", unicode: "0066006C", accepted: "fl"},
		{name: "other letters", unicode: "00780079007A"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmap := "1 begincodespacerange <00> <FF> endcodespacerange 1 beginbfchar <41> <" + tc.unicode + "> endbfchar"
			data := redactiontest.FontPDF("BT /F1 24 Tf 72 720 Td (o) Tj (A) Tj (ce) Tj ET", font, cmap)
			frame := mustPageFrame(t, document.PageSource{VersionID: "00000000-0000-4000-8000-000000000001",
				SHA256: sum(data), Size: int64(len(data))}, 1, [4]float64{0, 0, 612, 792}, [4]float64{0, 0, 612, 792}, 0)
			pages, err := InspectNativeText(t.Context(), Source{Reader: bytes.NewReader(data), Size: int64(len(data)),
				SHA256: sum(data), StagingDirectory: t.TempDir()}, []document.PageFrameV1{frame}, nil)
			require.NoError(t, err)
			var text strings.Builder
			gaps := 0
			for _, glyph := range pages[0].Glyphs {
				if glyph.GapReason == "" {
					text.WriteString(glyph.Text)
				} else {
					gaps++
				}
			}
			if tc.accepted == "" {
				require.Equal(t, "oce", text.String())
				require.Equal(t, 3, gaps, "glyphs %+v", pages[0].Glyphs)
				return
			}
			require.Equal(t, "o"+tc.accepted+"ce", text.String())
			require.Zero(t, gaps, "glyphs %+v", pages[0].Glyphs)
		})
	}
}
