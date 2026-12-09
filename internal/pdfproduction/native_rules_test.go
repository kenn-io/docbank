package pdfproduction

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/klippa-app/go-pdfium"
	"github.com/klippa-app/go-pdfium/requests"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/redaction"
	"go.kenn.io/docbank/internal/redactiontest"
)

const rulesFont = "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica /Encoding /WinAnsiEncoding >>"

func TestAlignThinRulesAllowWordMasks(t *testing.T) {
	for name, rules := range map[string]string{
		// One-point and hairline borders, one drawn under a translation.
		"stroked": "1 w 72 750 m 300 750 l S 0.4 w 72 710 m 300 710 l S 72 710 m 72 750 l S 300 710 m 300 750 l S " +
			"q 1 0 0 1 150 0 cm 0.1 w 0 710 m 0 750 l S Q",
		// Borders as browsers draw them: closed rectangles in a flipped
		// pixel space, plus an underline and a two-point bar.
		"filled": "q 0.75 0 0 -0.75 72 760 cm 0 0 m 304 0 l 304 1 l 0 1 l 0 0 l h f 0 0 m 1 0 l 1 60 l 0 60 l h f Q " +
			"80 715 90 0.75 re f 72 705 228 2 re f",
	} {
		t.Run(name, func(t *testing.T) {
			content := "BT /F1 24 Tf 80 720 Td (SECRET KEEP) Tj ET " + rules
			m := alignNativeFixture(t, redactiontest.FontPDF(content, rulesFont, ""), "SECRET KEEP")
			require.Empty(t, m.Gaps)
			secret := strings.Index(m.Text, "SECRET")
			require.GreaterOrEqual(t, secret, 0)
			var boxes []redaction.Box
			for _, atom := range m.Atoms {
				if atom.Span.Start >= int64(secret) && atom.Span.End <= int64(secret+len("SECRET")) {
					boxes = append(boxes, atom.Boxes...)
				}
			}
			decision := redaction.Decision{
				ID:       "00000000-0000-4000-8000-000000000002",
				MemberID: "00000000-0000-4000-8000-000000000003",
				Action:   "redact",
				Selector: redaction.Selector{Kind: "rectangle", MapSHA256: m.SHA256, Boxes: boxes},
			}
			resolved, err := redaction.Resolve(m, "redact_selected", []redaction.Decision{decision}, QualifiedRecipe())
			require.NoError(t, err)
			keep := int64(strings.Index(m.Text, "KEEP"))
			require.Len(t, resolved.Removed, 1)
			require.LessOrEqual(t, resolved.Removed[0].Start, int64(secret))
			require.GreaterOrEqual(t, resolved.Removed[0].End, int64(secret+len("SECRET")))
			require.LessOrEqual(t, resolved.Removed[0].End, keep, "KEEP stays readable")
		})
	}
}

func TestAlignOtherPathsStillNeedPageMask(t *testing.T) {
	for name, path := range map[string]string{
		"thick filled bar":    "72 700 228 2.5 re f",
		"filled and stroked":  "0.5 w 72 700 228 1 re B",
		"filled bevel":        "72 700 m 73 700 l 73 702 l 72 701 l f",
		"filled triangle":     "72 700 m 300 700 l 300 701 l f",
		"filled slant":        "72 700 m 300 700.5 l 300 701.5 l 72 701 l f",
		"filled zigzag":       "72 700 m 300 700 l 300 701 l 300 702 l f",
		"stroke and fill":     "0.5 w 72 700 m 300 700 l B",
		"thick line":          "3 w 72 700 m 300 700 l S",
		"diagonal":            "0.2 w 72 700 m 300 700.5 l S",
		"dashed":              "0.5 w [2 2] 0 d 72 700 m 300 700 l S",
		"curve":               "0.5 w 72 700 m 100 700 200 700 300 700 c S",
		"closed":              "0.5 w 72 700 m 300 700 l h S",
		"corner":              "0.5 w 72 700 m 300 700 l 300 650 l S",
		"dot":                 "1 w 1 J 72 700 m 72 700 l S",
		"rotated thick":       "q 0 1 -1 0 0 0 cm 3 w 700 -72 m 700 -300 l S Q",
		"skewed into a slant": "q 1 0.002 0 1 0 0 cm 0.2 w 72 600 m 300 600 l S Q",
	} {
		t.Run(name, func(t *testing.T) {
			content := "BT /F1 24 Tf 80 720 Td (SECRET KEEP) Tj ET " + path
			m := alignNativeFixture(t, redactiontest.FontPDF(content, rulesFont, ""), "SECRET KEEP")
			unordered := 0
			for _, gap := range m.Gaps {
				if gap.Unordered {
					unordered++
				}
			}
			require.Equal(t, 1, unordered)
		})
	}
}

func TestNativeRulesFallBackTogetherWhenInkEscapesTheirBoxes(t *testing.T) {
	data := redactiontest.FontPDF("0.4 w 72 750 m 300 750 l S 72 650 228 0.75 re f", rulesFont, "")
	frame, err := document.NewPDFPageFrame(document.PageSource{VersionID: "00000000-0000-4000-8000-000000000001",
		SHA256: sum(data), Size: int64(len(data))}, 1, [4]float64{0, 0, 612, 792}, [4]float64{0, 0, 612, 792}, 0)
	require.NoError(t, err)
	engine, err := NewPDFium(QualifiedRecipe())
	require.NoError(t, err)
	defer func() { require.NoError(t, engine.Close()) }()
	native, ok := engine.(*pdfiumEngine)
	require.True(t, ok)
	err = native.withInstanceContext(t.Context(), func(ctx context.Context, p pdfium.Pdfium) error {
		doc, err := p.OpenDocument(&requests.OpenDocument{File: &data})
		require.NoError(t, err)
		defer func() {
			_, err := p.FPDF_CloseDocument(&requests.FPDF_CloseDocument{Document: doc.Document})
			require.NoError(t, err)
		}()
		loaded, err := p.FPDF_LoadPage(&requests.FPDF_LoadPage{Document: doc.Document, Index: 0})
		require.NoError(t, err)
		defer func() {
			_, err := p.FPDF_ClosePage(&requests.FPDF_ClosePage{Page: loaded.Page})
			require.NoError(t, err)
		}()
		page := requests.Page{ByReference: &loaded.Page}
		_, _, _, rules, err := nativePageObjects(ctx, p, page)
		require.NoError(t, err)
		require.Len(t, rules, 2)
		baseline, cleanup, err := renderNativePage(p, doc.Document, page, frame)
		require.NoError(t, err)
		defer cleanup()

		refused, err := acceptNativeRules(ctx, p, doc.Document, page, frame, baseline, rules)
		require.NoError(t, err)
		require.Empty(t, refused)

		// A box that misses half of the second rule's ink proves nothing
		// about either rule.
		short := slices.Clone(rules)
		short[1].bounds[2] = short[1].bounds[0] + 1000000
		refused, err = acceptNativeRules(ctx, p, doc.Document, page, frame, baseline, short)
		require.NoError(t, err)
		require.Equal(t, [][4]int64{short[0].bounds, short[1].bounds}, refused)

		restored, restoredCleanup, err := renderNativePage(p, doc.Document, page, frame)
		require.NoError(t, err)
		defer restoredCleanup()
		equal, err := nativeImagesEqual(ctx, baseline, restored)
		require.NoError(t, err)
		require.True(t, equal, "the proof restores every rule")
		return nil
	})
	require.NoError(t, err)
}
