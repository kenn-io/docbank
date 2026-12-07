package pdfproduction

import (
	"bytes"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-pdf/fpdf"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document/redaction"
	"go.kenn.io/docbank/internal/redactiontest"
)

func TestAlignWhitespaceIgnoresExtraBorder(t *testing.T) {
	for _, font := range []string{"Courier", "Times"} {
		t.Run(font, func(t *testing.T) {
			pdf := whitespacePDF(t, font, 72, "SECRET KEEP SECRET")
			m := alignNativeFixture(t, pdf, "SECRET KEEP SECRET")
			require.Equal(t, "SECRET KEEP SECRET", m.Text)
			require.Empty(t, m.Gaps)
			decision := redaction.Decision{
				ID:       "00000000-0000-4000-8000-000000000002",
				MemberID: "00000000-0000-4000-8000-000000000003",
				Action:   "redact",
				Selector: redaction.Selector{
					Kind: "rectangle", MapSHA256: m.SHA256,
					Boxes: []redaction.Box{{
						Page: 1, FrameSHA256: m.Pages[0].FrameSHA256,
						X0: 9000, Y0: 7800, X1: 16400, Y1: 11000,
					}},
				},
			}
			plan, err := redaction.Resolve(
				m, "redact_selected", []redaction.Decision{decision}, QualifiedRecipe(),
			)
			require.NoError(t, err)
			text, err := redaction.Text(plan)
			require.NoError(t, err)
			require.Equal(t, "[REDACTED] KEEP SECRET\f", string(text))
		})
	}
}

func TestAlignWhitespaceAttributesAdjacentInk(t *testing.T) {
	const text = "of the staff of life, if it fits."
	pdf := whitespacePDF(t, "Times", 72.37, text)
	m := alignNativeFixture(t, pdf, text)
	// At this fractional position, ink from "," and "f" reaches the spaces
	// after them. It is inside those characters' own boxes, so it is theirs.
	require.Equal(t, text, m.Text)
	require.Empty(t, m.Gaps)
	start := int64(strings.Index(text, "life"))
	span := redaction.Span{Start: start, End: start + int64(len("life,"))}
	decision := redaction.Decision{
		ID:       "00000000-0000-4000-8000-000000000002",
		MemberID: "00000000-0000-4000-8000-000000000003",
		Action:   "redact",
		Selector: redaction.Selector{Kind: "text", MapSHA256: m.SHA256, Span: &span},
	}
	plan, err := redaction.Resolve(m, "redact_selected", []redaction.Decision{decision}, QualifiedRecipe())
	require.NoError(t, err)
	redacted, err := redaction.Text(plan)
	require.NoError(t, err)
	require.Equal(t, "of the staff of [REDACTED] if it fits.\f", string(redacted))
}

func TestAlignChromiumLiberationSansWords(t *testing.T) {
	// Chromium embeds Liberation Sans as a composite font, so no font proof
	// applies. Kerned and antialiased letters still reach into the spaces.
	data, err := os.ReadFile("testdata/chromium-liberation-sans.pdf")
	require.NoError(t, err)
	const evidence = "Account holder Jordan Example signed the agreement on March 3. The reference\r\n" +
		"number is 4417-ALPHA and the balance stays private. Contact the office before Friday.\r\n" +
		"Second paragraph keeps ordinary words like apple, river, and window."
	m := alignNativeFixture(t, data, evidence)
	require.Empty(t, m.Gaps)
	start := int64(strings.Index(m.Text, "Jordan Example"))
	require.Positive(t, start)
	span := redaction.Span{Start: start, End: start + int64(len("Jordan Example"))}
	decision := redaction.Decision{
		ID:       "00000000-0000-4000-8000-000000000002",
		MemberID: "00000000-0000-4000-8000-000000000003",
		Action:   "redact",
		Selector: redaction.Selector{Kind: "text", MapSHA256: m.SHA256, Span: &span},
	}
	plan, err := redaction.Resolve(m, "redact_selected", []redaction.Decision{decision}, QualifiedRecipe())
	require.NoError(t, err)
	redacted, err := redaction.Text(plan)
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(string(redacted), "Account holder [REDACTED] signed the agreement"),
		"%q", redacted)
	require.NotContains(t, string(redacted), "Jordan")
}

func TestAlignSpaceInkOutsideAdjacentGlyphsRequiresMask(t *testing.T) {
	// The period is mapped to a space. "AB" is 24-point Helvetica at x=72, so
	// A spans about 72-88 and B about 88-104 points.
	for _, tc := range []struct {
		name string
		x, y int
		gap  bool
	}{
		{name: "beside the line", x: 140, y: 724, gap: true},
		{name: "inside the earlier glyph", x: 78, y: 726, gap: true},
		{name: "inside the adjacent glyph", x: 94, y: 726, gap: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			content := fmt.Sprintf("BT /F1 24 Tf 72 720 Td (AB) Tj ET BT /F1 6 Tf %d %d Td <2E> Tj ET", tc.x, tc.y)
			font := "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica " +
				"/Encoding /WinAnsiEncoding /ToUnicode 6 0 R >>"
			cmap := "1 begincodespacerange <00> <FF> endcodespacerange 1 beginbfchar <2E> <0020> endbfchar"
			m := alignNativeFixture(t, redactiontest.FontPDF(content, font, cmap), "AB")
			hasGap := slices.ContainsFunc(m.Gaps, func(gap redaction.Gap) bool {
				return gap.Anchor < int64(len(m.Text)) && m.Text[gap.Anchor] == ' '
			})
			require.Equal(t, tc.gap, hasGap, "gaps %+v in %q", m.Gaps, m.Text)
			_, err := redaction.Resolve(m, "redact_selected", nil, QualifiedRecipe())
			if !tc.gap {
				// Masking B burns its box with the recipe's padding, so the period
				// cannot outlive B's redaction.
				require.NoError(t, err)
				return
			}
			var problem *redaction.Problem
			require.ErrorAs(t, err, &problem)
			require.Equal(t, "mapping_incomplete", problem.Code)
		})
	}
}

func TestNativeSpaceNeighborsSkipWhitespaceAndStopAtRejected(t *testing.T) {
	glyph := func(text, gap string) nativeGlyphObservation {
		return nativeGlyphObservation{Text: text, GapReason: gap}
	}
	glyphs := []nativeGlyphObservation{
		glyph(" ", ""),                     // 0: nothing before
		glyph("a", ""),                     // 1
		glyph(" ", ""),                     // 2
		glyph("\n", "missing_text_object"), // 3: generated whitespace is skipped
		glyph(" ", "visible_whitespace"),   // 4
		glyph("b", ""),                     // 5
		glyph(" ", ""),                     // 6
		glyph("", "no_unambiguous_rendered_pixel_contribution"), // 7
		glyph(" ", ""), // 8
		glyph("c", ""), // 9
		glyph(" ", ""), // 10: nothing after
	}
	before, after := nativeSpaceNeighbors(glyphs)
	for _, tc := range []struct{ index, before, after int }{
		{0, -1, 1}, {2, 1, 5}, {4, 1, 5}, {6, 5, -1}, {8, -1, 9}, {10, 9, -1},
	} {
		require.Equal(t, tc.before, before[tc.index], "before %d", tc.index)
		require.Equal(t, tc.after, after[tc.index], "after %d", tc.index)
	}
}

func whitespacePDF(t *testing.T, font string, x float64, text string) []byte {
	t.Helper()
	pdf := fpdf.New("P", "pt", "Letter", "")
	pdf.SetCatalogSort(true)
	pdf.SetCreationDate(time.Unix(0, 0).UTC())
	pdf.SetModificationDate(time.Unix(0, 0).UTC())
	pdf.AddPage()
	pdf.SetFont(font, "", 12)
	pdf.Text(x, 72, text)
	var encoded bytes.Buffer
	require.NoError(t, pdf.Output(&encoded))
	return encoded.Bytes()
}
