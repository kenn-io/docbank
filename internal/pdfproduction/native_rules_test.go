package pdfproduction

import (
	"context"
	"fmt"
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
		// Invisible opaque-white paths (page fill, Chromium printBackground=false
		// shaded cells, rounded Bezier cards/pills, white thick/dashed/small
		// strokes, white fill+stroke, DeviceGray, DeviceCMYK, 90-degree rotation)
		// combined with thin table borders.
		"invisible_white_backgrounds": "1 1 1 rg 0 0 612 792 re f " +
			"1 g 72 680 220 40 re f " +
			"0 0 0 0 k 72 630 220 40 re f " +
			"1 1 1 rg 80 580 m 260 580 l 266 580 270 584 270 590 c 270 610 l 270 616 266 620 260 620 c 80 620 l 74 620 70 616 70 610 c 70 590 l 70 584 74 580 80 580 c h f " +
			"1 1 1 RG 3 w [2 2] 0 d 72 540 120 20 re S [] 0 d " +
			"1 1 1 rg 1 1 1 RG 2 w 210 540 100 20 re B " +
			"q 0.75 0 0 -0.75 72 760 cm 1 1 1 rg 9 9 268 24 re f 0 0 0 rg 8 8 270 1 re f Q " +
			"q 0 1 -1 0 612 0 cm 1 1 1 rg 650 300 40 120 re f Q",
		// Closed thin stroked rectangular frames: Chromium email .warning box in
		// flipped pixel space, 1 pt / hairline / m-l-h / repeated-start boxes,
		// a 90-degree rotated frame, and a white background fill behind them.
		"stroked_frames": "1 1 1 rg 0 0 612 792 re f 0 0 0 RG " +
			"q 0.75 0 0 -0.75 33.75 758.25 cm 1 w 8.5 66.5 709 27 re S Q " +
			"1 w 72 620 200 24 re S " +
			"0 w 72 580 120 18 re S " +
			"0.5 w 72 540 m 200 540 l 200 564 l 72 564 l h S " +
			"0.5 w 220 540 m 340 540 l 340 564 l 220 564 l 220 540 l S " +
			"q 0 1 -1 0 612 0 cm 0.75 w 450 200 24 100 re S Q",
		// Mitered CSS thin borders and <hr> inset bevel endcaps: Chromium 1 px
		// and 2 px inset <hr> rules, a four-color CSS border box, a four-trapezoid
		// box with no rectangles, a 90-degree rotated mitered corner, and a
		// five-point repeated-start trapezoid.
		"mitered_borders_and_hr_bevels": "q 0.75 0 0 -0.75 33.75 758.25 cm " +
			"8 42 688 1 re f 8 43 688 1 re f 695 43 m 695 44 l 696 44 l 696 42 l f 8 42 m 8 44 l 9 43 l 9 42 l f " +
			"8 70 688 2 re f 8 72 688 2 re f 694 72 m 694 74 l 696 74 l 696 70 l f 8 70 m 8 74 l 10 72 l 10 70 l f " +
			"8 100 688 1 re f 8 132 688 1 re f 695 101 m 695 132 l 696 133 l 696 100 l f 8 100 m 8 133 l 9 132 l 9 101 l f Q " +
			"72 620 m 272 620 l 271 619 l 73 619 l f " +
			"72 580 m 272 580 l 271 581 l 73 581 l f " +
			"72 580 m 72 620 l 73 619 l 73 581 l f " +
			"272 580 m 272 620 l 271 619 l 271 581 l 272 580 l f " +
			"q 0 1 -1 0 612 0 cm 450 200 100 1 re f 450 200 m 450 240 l 451 240 l 451 201 l f Q",
		// Closed thin stroked rounded rectangular frames: standard 4-corner card,
		// horizontal pill in flipped pixel space, top-rounded hairline card,
		// 90-degree rotated rounded frame, and a frame starting mid-edge.
		"rounded_stroked_frames": "0 0 0 RG " +
			"0.75 w " + roundedRectPath(72, 650, 200, 30, 6, 6, 6, 6) + " S " +
			"q 0.75 0 0 -0.75 33.75 758.25 cm 1 w " + roundedRectPath(10, 10, 120, 24, 12, 12, 12, 12) + " S Q " +
			"0 w " + roundedRectPath(72, 590, 200, 30, 0, 0, 8, 8) + " S " +
			"q 0 1 -1 0 612 0 cm 0.75 w " + roundedRectPath(450, 200, 100, 24, 5, 5, 5, 5) + " S Q " +
			"0.5 w 150 540 m 266 540 l 269.3137 540 272 542.6863 272 546 c 272 564 l 272 567.3137 269.3137 570 266 570 c " +
			"78 570 l 74.6863 570 72 567.3137 72 564 c 72 546 l 72 542.6863 74.6863 540 78 540 c 150 540 l h S",
	} {
		t.Run(name, func(t *testing.T) {
			content := rules + " 0 0 0 rg BT /F1 24 Tf 80 720 Td (SECRET KEEP) Tj ET"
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
		"thick filled bar":              "72 700 228 2.5 re f",
		"filled and stroked":            "0.5 w 72 700 228 1 re B",
		"filled bevel":                  "72 700 m 73 700 l 73 702 l 72 701 l f",
		"filled triangle":               "72 700 m 300 700 l 300 701 l f",
		"filled slant":                  "72 700 m 300 700.5 l 300 701.5 l 72 701 l f",
		"filled zigzag":                 "72 700 m 300 700 l 300 701 l 300 702 l f",
		"stroke and fill":               "0.5 w 72 700 m 300 700 l B",
		"thick line":                    "3 w 72 700 m 300 700 l S",
		"diagonal":                      "0.2 w 72 700 m 300 700.5 l S",
		"dashed":                        "0.5 w [2 2] 0 d 72 700 m 300 700 l S",
		"curve":                         "0.5 w 72 700 m 100 700 200 700 300 700 c S",
		"closed":                        "0.5 w 72 700 m 300 700 l h S",
		"corner":                        "0.5 w 72 700 m 300 700 l 300 650 l S",
		"dot":                           "1 w 1 J 72 700 m 72 700 l S",
		"rotated thick":                 "q 0 1 -1 0 0 0 cm 3 w 700 -72 m 700 -300 l S Q",
		"skewed into a slant":           "q 1 0.002 0 1 0 0 cm 0.2 w 72 600 m 300 600 l S Q",
		"shaded light gray rect":        "0.9333 0.9333 0.9333 rg 72 650 228 24 re f",
		"almost white rect":             "0.99 0.99 0.99 rg 72 650 228 24 re f",
		"almost white rounded card":     "0.99 0.99 0.99 rg 80 650 m 260 650 l 266 650 270 654 270 660 c 270 680 l 70 680 l h f",
		"almost white thick stroke":     "0.99 0.99 0.99 RG 3 w 72 650 228 24 re S",
		"white filled and black stroke": "1 1 1 rg 0 0 0 RG 0.5 w 72 650 228 24 re B",
		"black filled and white stroke": "0 0 0 rg 1 1 1 RG 0.5 w 72 650 228 24 re B",
		"early closed thin filled bar":  "0 0 0 rg 72 650 m 300 650 l h 300 651 l 72 651 l f",
		"white covering thinbar":        "0 0 0 rg 72 660 228 1 re f 1 1 1 rg 120 650 40 24 re f",
		"white rounded covering bar":    "0 0 0 rg 72 660 228 1 re f 1 1 1 rg 120 650 m 160 650 l 164 650 166 654 166 660 c 166 670 l 120 670 l h f",
		"white stroke covering bar":     "0 0 0 rg 72 660 228 1 re f 1 1 1 RG 3 w 120 650 40 24 re S",
		"white fill+stroke cover bar":   "0 0 0 rg 72 660 228 1 re f 1 1 1 rg 1 1 1 RG 2 w 120 650 40 24 re B",
		"white covering frame":          "0.75 w 72 650 200 30 re S 1 1 1 rg 120 645 40 40 re f",
		"white covering text":           "BT /F1 24 Tf 80 650 Td (HIDDEN) Tj ET 1 1 1 rg 72 640 160 40 re f",
		"small stroked checkbox":        "1 w 72 650 10 10 re S",
		"small stroked zero box":        "1 w 72 650 12 18 re S",
		"thick stroked frame":           "1.5 w 72 650 200 24 re S",
		"anisotropic thick frame":       "q 3 0 0 1 0 0 cm 0.5 w 24 650 80 24 re S Q",
		"dashed stroked frame":          "0.5 w [2 2] 0 d 72 650 200 24 re S",
		"open three-sided U frame":      "0.5 w 72 650 m 272 650 l 272 674 l 72 674 l S",
		"stroked and filled frame":      "0.5 w 72 650 200 24 re B",
		"skewed stroked frame":          "q 1 0.01 0 1 0 0 cm 0.5 w 72 650 200 24 re S Q",
		"stroked triangle":              "0.5 w 72 650 m 272 650 l 272 674 l h S",
		"early closed stroked frame":    "0.5 w 72 650 m 272 650 l h 272 674 l 72 674 l S",
		"standalone long mitered bar":   "72 650 m 72 690 l 73 689 l 73 651 l f",
		"half supported mitered bar":    "72 690 200 1 re f 72 650 m 72 691 l 73 690 l 73 651 l f",
		"touching only mitered bar":     "72 691 200 1 re f 72 650 m 72 691 l 73 690 l 73 650 l f",
		"bevel poking past rule":        "72 690 200 1 re f 72 689 m 72 691 l 73 690 l 73 689 l f",
		"bevel bridging rule gap":       "72 690 200 1 re f 72 692 200 1 re f 72 690 m 72 693 l 73 692 l 73 690 l f",
		"bevel in mitered empty corner": "72 650 0.5 40 re f 271.5 650 0.5 40 re f 72 690 m 272 690 l 270 688 l 74 688 l f 72.6 688 m 72.6 689 l 73.0 688.6 l 73.0 688 l f",
		"bevel in stroked line margin":  "1 w 72 690 m 272 690 l S 120 689 m 120 689.4 l 120.4 689.2 l 120.4 689 l f",
		"mitered bowtie":                "72 690 200 1 re f 72 650 m 72 691 l 73 650 l 73 690 l f",
		"supported slanted parallel":    "72 690 200 1 re f 72 650 200 1 re f 72 650 m 72 690 l 73 691 l 73 651 l f",
		"excessive miter inset":         "72 690 200 1 re f 72 650 m 72 691 l 73 688 l 73 650 l f",
		"thick mitered bar":             "72 690 200 1 re f 72 650 m 72 691 l 75 690 l 75 650 l f",
		"stroked mitered trapezoid":     "72 690 200 1 re f 0.5 w 72 650 m 72 691 l 73 690 l 73 650 l h S",
		"small rounded checkbox":        "0.75 w " + roundedRectPath(72, 650, 10, 10, 2, 2, 2, 2) + " S",
		"thick rounded frame":           "1.5 w " + roundedRectPath(72, 650, 200, 30, 6, 6, 6, 6) + " S",
		"dashed rounded frame":          "0.75 w [2 2] 0 d " + roundedRectPath(72, 650, 200, 30, 6, 6, 6, 6) + " S",
		"filled+stroked rounded frame":  "0.75 w " + roundedRectPath(72, 650, 200, 30, 6, 6, 6, 6) + " B",
		"open rounded U frame":          "0.75 w 72 680 m 72 656 l 72 652.6863 74.6863 650 78 650 c 266 650 l 269.3137 650 272 652.6863 272 656 c 272 680 l S",
		"stroked circle":                "0.75 w " + roundedRectPath(72, 650, 30, 30, 15, 15, 15, 15) + " S",
		"stroked D shape":               "0.75 w 72 650 m 72 680 l 80.2843 680 87 673.2843 87 665 c 87 656.7157 80.2843 650 72 650 c h S",
		"chamfered octagon":             "0.75 w 78 650 m 266 650 l 272 656 l 272 674 l 266 680 l 78 680 l 72 674 l 72 656 l h S",
		"concave corner frame":          "0.75 w 78 650 m 266 650 l 266 653.3137 268.6863 656 272 656 c 272 674 l 268.6863 674 266 676.6863 266 680 c 78 680 l 78 676.6863 75.3137 674 72 674 c 72 656 l 75.3137 656 78 653.3137 78 650 c h S",
		"flat cubic chamfer frame":      "0.75 w 78 650 m 266 650 l 268 652 270 654 272 656 c 272 674 l 270 676 268 678 266 680 c 78 680 l 76 678 74 676 72 674 c 72 656 l 74 654 76 652 78 650 c h S",
		"skewed rounded frame":          "q 1 0.05 0 1 0 0 cm 0.75 w " + roundedRectPath(72, 650, 200, 30, 6, 6, 6, 6) + " S Q",
		"multi-subpath rounded frame":   "0.75 w " + roundedRectPath(72, 650, 200, 30, 6, 6, 6, 6) + " 120 665 m 180 665 l S",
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

func pdfWithResources(content, resources string, extra ...string) []byte {
	stream := fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(content), content)
	objects := []string{
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		fmt.Sprintf("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 4 0 R >> %s >> /Contents 5 0 R >>", resources),
		rulesFont,
		stream,
	}
	objects = append(objects, extra...)
	var pdf strings.Builder
	pdf.WriteString("%PDF-1.4\n")
	offsets := make([]int, len(objects))
	for i, obj := range objects {
		offsets[i] = pdf.Len()
		fmt.Fprintf(&pdf, "%d 0 obj\n%s\nendobj\n", i+1, obj)
	}
	xref := pdf.Len()
	fmt.Fprintf(&pdf, "xref\n0 %d\n0000000000 65535 f \n", len(objects)+1)
	for _, offset := range offsets {
		fmt.Fprintf(&pdf, "%010d 00000 n \n", offset)
	}
	fmt.Fprintf(&pdf, "trailer << /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objects)+1, xref)
	return []byte(pdf.String())
}

func TestAlignInvisibleWhiteRectsRejectTransparencyBlendAndPattern(t *testing.T) {
	// Two overlapping /BM /Difference white rectangles cancel out visually on a
	// white page, so blend-mode rejection must keep both as unordered gaps.
	for _, tc := range []struct {
		name      string
		content   string
		resources string
		extra     []string
		wantGaps  int
	}{
		{
			name:      "non-normal multiply blend",
			content:   "BT /F1 24 Tf 80 720 Td (SECRET KEEP) Tj ET q /G1 gs 1 1 1 rg 72 650 200 30 re f Q",
			resources: "/ExtGState << /G1 6 0 R >>",
			extra:     []string{"<< /Type /ExtGState /BM /Multiply /ca 1 /CA 1 >>"},
			wantGaps:  1,
		},
		{
			name:      "canceling difference blend",
			content:   "BT /F1 24 Tf 80 720 Td (SECRET KEEP) Tj ET q /G1 gs 1 1 1 rg 72 650 200 30 re f 72 650 200 30 re f Q",
			resources: "/ExtGState << /G1 6 0 R >>",
			extra:     []string{"<< /Type /ExtGState /BM /Difference /ca 1 /CA 1 >>"},
			wantGaps:  1,
		},
		{
			name:      "transparent white fill",
			content:   "BT /F1 24 Tf 80 720 Td (SECRET KEEP) Tj ET q /G1 gs 1 1 1 rg 72 650 200 30 re f Q",
			resources: "/ExtGState << /G1 6 0 R >>",
			extra:     []string{"<< /Type /ExtGState /ca 0 /CA 1 >>"},
			wantGaps:  1,
		},
		{
			name:      "tiling pattern fill",
			content:   "BT /F1 24 Tf 80 720 Td (SECRET KEEP) Tj ET /Pattern cs /P1 scn 72 650 200 30 re f",
			resources: "/Pattern << /P1 6 0 R >>",
			extra: []string{
				"<< /Type /Pattern /PatternType 1 /PaintType 1 /TilingType 1 /BBox [0 0 10 10] /XStep 10 /YStep 10 /Resources << >> /Length 17 >>\nstream\n1 1 1 rg 0 0 10 10 re f\nendstream",
			},
			wantGaps: 1,
		},
		{
			name:      "non-normal multiply white stroke",
			content:   "BT /F1 24 Tf 80 720 Td (SECRET KEEP) Tj ET q /G1 gs 1 1 1 RG 3 w 72 650 200 30 re S Q",
			resources: "/ExtGState << /G1 6 0 R >>",
			extra:     []string{"<< /Type /ExtGState /BM /Multiply /ca 1 /CA 1 >>"},
			wantGaps:  1,
		},
		{
			name:      "transparent white stroke",
			content:   "BT /F1 24 Tf 80 720 Td (SECRET KEEP) Tj ET q /G1 gs 1 1 1 RG 3 w 72 650 200 30 re S Q",
			resources: "/ExtGState << /G1 6 0 R >>",
			extra:     []string{"<< /Type /ExtGState /ca 1 /CA 0 >>"},
			wantGaps:  1,
		},
		{
			name:      "tiling pattern white stroke",
			content:   "BT /F1 24 Tf 80 720 Td (SECRET KEEP) Tj ET /Pattern CS /P1 SCN 3 w 72 650 200 30 re S",
			resources: "/Pattern << /P1 6 0 R >>",
			extra: []string{
				"<< /Type /Pattern /PatternType 1 /PaintType 1 /TilingType 1 /BBox [0 0 10 10] /XStep 10 /YStep 10 /Resources << >> /Length 17 >>\nstream\n1 1 1 rg 0 0 10 10 re f\nendstream",
			},
			wantGaps: 1,
		},
		{
			name:      "canceling difference white rounded path",
			content:   "BT /F1 24 Tf 80 720 Td (SECRET KEEP) Tj ET q /G1 gs 1 1 1 rg 80 650 m 260 650 l 266 650 270 654 270 660 c 270 680 l 70 680 l h f 80 650 m 260 650 l 266 650 270 654 270 660 c 270 680 l 70 680 l h f Q",
			resources: "/ExtGState << /G1 6 0 R >>",
			extra:     []string{"<< /Type /ExtGState /BM /Difference /ca 1 /CA 1 >>"},
			wantGaps:  1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := pdfWithResources(tc.content, tc.resources, tc.extra...)
			m := alignNativeFixture(t, data, "SECRET KEEP")
			unordered := 0
			for _, gap := range m.Gaps {
				if gap.Unordered {
					unordered++
				}
			}
			require.Equal(t, tc.wantGaps, unordered)
		})
	}
}

func TestNativeInvisibleRectsFallBackTogetherAndRestore(t *testing.T) {
	// First white rectangle is invisible on white; second covers part of a thin
	// black bar. Both must be refused together and restored cleanly.
	content := "0 0 0 rg 72 660 228 1 re f 1 1 1 rg 72 700 100 30 re f 120 650 40 24 re f"
	data := redactiontest.FontPDF(content, rulesFont, "")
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
		inv, err := nativePageObjects(ctx, p, page)
		require.NoError(t, err)
		require.Len(t, inv.rules, 1)
		require.Len(t, inv.invisiblePaths, 2)
		baseline, cleanup, err := renderNativePage(p, doc.Document, page, frame)
		require.NoError(t, err)
		defer cleanup()

		// Only the first white rectangle on its own changes zero pixels.
		refusedFirst, err := acceptNativeInvisiblePaths(ctx, p, doc.Document, page, frame, baseline, inv.invisiblePaths[:1])
		require.NoError(t, err)
		require.Empty(t, refusedFirst)

		// Together with the covering rectangle, both fall back as gaps.
		refusedAll, err := acceptNativeInvisiblePaths(ctx, p, doc.Document, page, frame, baseline, inv.invisiblePaths)
		require.NoError(t, err)
		require.Equal(t, [][4]int64{inv.invisiblePaths[0].bounds, inv.invisiblePaths[1].bounds}, refusedAll)

		// Both rectangles are restored cleanly so the covering rectangle still hides the bar.
		restored, restoredCleanup, err := renderNativePage(p, doc.Document, page, frame)
		require.NoError(t, err)
		defer restoredCleanup()
		equal, err := nativeImagesEqual(ctx, baseline, restored)
		require.NoError(t, err)
		require.True(t, equal, "the proof restores every invisible rectangle")
		return nil
	})
	require.NoError(t, err)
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
		inv, err := nativePageObjects(ctx, p, page)
		require.NoError(t, err)
		rules := inv.rules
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

func TestNativeStrokedFrameChecksOnlyEdgeStripsNotInterior(t *testing.T) {
	data := redactiontest.FontPDF("0.75 w 72 650 200 30 re S", rulesFont, "")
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
		inv, err := nativePageObjects(ctx, p, page)
		require.NoError(t, err)
		rules := inv.rules
		require.Len(t, rules, 1)
		require.Len(t, rules[0].boxes, 4, "frame proof must use four thin edge strips")
		for _, strip := range rules[0].boxes {
			require.LessOrEqual(t, min(strip[2]-strip[0], strip[3]-strip[1]), int64(maxNativeRuleBreadth))
		}
		baseline, cleanup, err := renderNativePage(p, doc.Document, page, frame)
		require.NoError(t, err)
		defer cleanup()

		refused, err := acceptNativeRules(ctx, p, doc.Document, page, frame, baseline, rules)
		require.NoError(t, err)
		require.Empty(t, refused)

		// Dropping one edge strip proves the pixel check rejects ink outside
		// the remaining three strips and falls back to the full outer frame box.
		missingEdge := slices.Clone(rules)
		missingEdge[0].boxes = rules[0].boxes[:3]
		refused, err = acceptNativeRules(ctx, p, doc.Document, page, frame, baseline, missingEdge)
		require.NoError(t, err)
		require.Equal(t, [][4]int64{rules[0].bounds}, refused)

		restored, restoredCleanup, err := renderNativePage(p, doc.Document, page, frame)
		require.NoError(t, err)
		defer restoredCleanup()
		equal, err := nativeImagesEqual(ctx, baseline, restored)
		require.NoError(t, err)
		require.True(t, equal, "the proof restores the stroked frame")
		return nil
	})
	require.NoError(t, err)
}

func TestAlignTinyFourTrapezoidSquareStillNeedsPageMask(t *testing.T) {
	// Four tiny 3 pt mitered trapezoids (<= 4 pt long) arranged in a closed box
	// must not bootstrap each other into acceptance.
	tiny := "72 653 m 75 653 l 74 652 l 73 652 l f " +
		"72 650 m 75 650 l 74 651 l 73 651 l f " +
		"72 650 m 72 653 l 73 652 l 73 651 l f " +
		"75 650 m 75 653 l 74 652 l 74 651 l f"
	content := "BT /F1 24 Tf 80 720 Td (SECRET KEEP) Tj ET " + tiny
	m := alignNativeFixture(t, redactiontest.FontPDF(content, rulesFont, ""), "SECRET KEEP")
	unordered := 0
	for _, gap := range m.Gaps {
		if gap.Unordered {
			unordered++
		}
	}
	require.Equal(t, 4, unordered)
}

func roundedRectPath(x, y, w, h, rBL, rBR, rTR, rTL float64) string {
	const k = 0.55228475
	var b strings.Builder
	fmt.Fprintf(&b, "%.4f %.4f m ", x+rBL, y)
	if w-rBL-rBR > 0 {
		fmt.Fprintf(&b, "%.4f %.4f l ", x+w-rBR, y)
	}
	if rBR > 0 {
		fmt.Fprintf(&b, "%.4f %.4f %.4f %.4f %.4f %.4f c ", x+w-rBR+k*rBR, y, x+w, y+rBR-k*rBR, x+w, y+rBR)
	}
	if h-rBR-rTR > 0 {
		fmt.Fprintf(&b, "%.4f %.4f l ", x+w, y+h-rTR)
	}
	if rTR > 0 {
		fmt.Fprintf(&b, "%.4f %.4f %.4f %.4f %.4f %.4f c ", x+w, y+h-rTR+k*rTR, x+w-rTR+k*rTR, y+h, x+w-rTR, y+h)
	}
	if w-rTR-rTL > 0 {
		fmt.Fprintf(&b, "%.4f %.4f l ", x+rTL, y+h)
	}
	if rTL > 0 {
		fmt.Fprintf(&b, "%.4f %.4f %.4f %.4f %.4f %.4f c ", x+rTL-k*rTL, y+h, x, y+h-rTL+k*rTL, x, y+h-rTL)
	}
	if h-rTL-rBL > 0 {
		fmt.Fprintf(&b, "%.4f %.4f l ", x, y+rBL)
	}
	if rBL > 0 {
		fmt.Fprintf(&b, "%.4f %.4f %.4f %.4f %.4f %.4f c ", x, y+rBL-k*rBL, x+rBL-k*rBL, y, x+rBL, y)
	}
	b.WriteString("h")
	return b.String()
}

func TestNativeRoundedFrameChecksOnlyPerimeterStripsNotInterior(t *testing.T) {
	data := redactiontest.FontPDF("0.75 w "+roundedRectPath(72, 650, 200, 30, 8, 8, 8, 8)+" S", rulesFont, "")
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
		inv, err := nativePageObjects(ctx, p, page)
		require.NoError(t, err)
		rules := inv.rules
		require.Len(t, rules, 1)
		require.GreaterOrEqual(t, len(rules[0].boxes), 8, "rounded frame proof must use perimeter strips")
		// Center of hollow interior (172, 665) must stay outside every allowed strip.
		const centerX, centerY int64 = 1720000, 6650000
		for _, strip := range rules[0].boxes {
			inside := centerX >= strip[0] && centerX <= strip[2] && centerY >= strip[1] && centerY <= strip[3]
			require.False(t, inside, "hollow interior must not be covered by perimeter strip %v", strip)
		}
		baseline, cleanup, err := renderNativePage(p, doc.Document, page, frame)
		require.NoError(t, err)
		defer cleanup()

		refused, err := acceptNativeRules(ctx, p, doc.Document, page, frame, baseline, rules)
		require.NoError(t, err)
		require.Empty(t, refused)

		// Dropping one strip proves ink outside the remaining perimeter fails
		// closed to the full outer frame bounds.
		missingStrip := slices.Clone(rules)
		missingStrip[0].boxes = rules[0].boxes[:len(rules[0].boxes)-1]
		refused, err = acceptNativeRules(ctx, p, doc.Document, page, frame, baseline, missingStrip)
		require.NoError(t, err)
		require.Equal(t, [][4]int64{rules[0].bounds}, refused)

		restored, restoredCleanup, err := renderNativePage(p, doc.Document, page, frame)
		require.NoError(t, err)
		defer restoredCleanup()
		equal, err := nativeImagesEqual(ctx, baseline, restored)
		require.NoError(t, err)
		require.True(t, equal, "the proof restores the rounded frame")
		return nil
	})
	require.NoError(t, err)
}
