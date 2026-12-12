package pdfproduction

import (
	"context"
	"errors"
	"fmt"
	"image"
	"math"

	"github.com/klippa-app/go-pdfium"
	"github.com/klippa-app/go-pdfium/enums"
	"github.com/klippa-app/go-pdfium/references"
	"github.com/klippa-app/go-pdfium/requests"
	"github.com/klippa-app/go-pdfium/structs"

	"go.kenn.io/docbank/document"
)

// maxNativeRuleBreadth is the widest box, in point/10000, that a rule may
// occupy across its length. PDFium's bounds for a stroked line extend by the
// stroke width on both sides, so this admits strokes up to one point wide and
// filled bars up to two points thick.
const maxNativeRuleBreadth = 20000

// maxNativeFrameStrokeWidth is the widest effective page-space stroke, in PDF
// points, allowed on a thin stroked rectangular frame (matching the 1 pt limit
// of single stroked lines).
const maxNativeFrameStrokeWidth = 1.0

// minNativeFrameSpan is the shortest longer-side span, in point/10000 (24 pt =
// 1/3 inch), required for a closed stroked rectangular frame. Smaller closed
// squares (such as checkboxes or body-size 0/O glyphs) stay unordered gaps.
const minNativeFrameSpan = 240000

// minNativeFrameHalfPad is the minimum half-width, in point/10000 (0.12 pt,
// half of one 300 DPI pixel), used for a hairline frame edge box so zero-width
// strokes keep a nonzero strip for the pixel proof.
const minNativeFrameHalfPad = 1200

// nativeRule is a path candidate whose visibility can be checked independently:
// a thin horizontal or vertical rule (table border, underline, or horizontal
// rule), a thin stroked rectangular frame (such as an email warning box or
// bordered callout), or an opaque-white filled background rectangle. Fill and
// stroke record how the path was painted so the visibility proof can restore
// it. boxes holds the thin allowed-ink strips checked by acceptNativeRules
// when non-empty; bounds is the full object box returned if the proof refuses
// the candidate.
type nativeRule struct {
	object references.FPDF_PAGEOBJECT
	bounds [4]int64
	boxes  [][4]int64
	fill   enums.FPDF_FILLMODE
	stroke bool
}

type nativePathKind uint8

const (
	nativePathOther nativePathKind = iota
	nativePathRule
	nativePathInvisible
)

// classifyNativePath checks whether a path object qualifies for one of the two
// bounded path proofs:
//
//   - nativePathRule: one thin horizontal or vertical line (unclosed undashed
//     stroke with no fill, or filled axis-aligned rectangle with no stroke,
//     both within maxNativeRuleBreadth across), or a closed, undashed,
//     axis-aligned stroked rectangle with no fill, effective stroke width at
//     most 1 pt on both axes, and longer side at least 24 pt (verified against
//     its four thin edge strips only, never its interior).
//   - nativePathInvisible: a thicker filled axis-aligned rectangle with no
//     stroke, no transparency or non-normal blend mode, and opaque-white fill
//     (as browsers emit behind shaded cells with printBackground off, or PDF
//     writers emit for page backgrounds). Callers still prove hiding every
//     candidate changes zero pixels on the rendered page.
func classifyNativePath(instance pdfium.Pdfium, object references.FPDF_PAGEOBJECT, bounds [4]int64) (nativeRule, nativePathKind, error) {
	rule := nativeRule{object: object, bounds: bounds}
	mode, err := instance.FPDFPath_GetDrawMode(&requests.FPDFPath_GetDrawMode{PageObject: object})
	if err != nil {
		return rule, nativePathOther, fmt.Errorf("read native path draw mode: %w", err)
	}
	rule.fill, rule.stroke = mode.FillMode, mode.Stroke
	stroked := mode.FillMode == enums.FPDF_FILLMODE_NONE && mode.Stroke
	filled := mode.FillMode != enums.FPDF_FILLMODE_NONE && !mode.Stroke
	if !stroked && !filled {
		return rule, nativePathOther, nil
	}
	thin := min(bounds[2]-bounds[0], bounds[3]-bounds[1]) <= maxNativeRuleBreadth
	if stroked {
		dashes, err := instance.FPDFPageObj_GetDashCount(&requests.FPDFPageObj_GetDashCount{PageObject: object})
		if err != nil {
			return rule, nativePathOther, fmt.Errorf("read native path dashes: %w", err)
		}
		if dashes.DashCount != 0 {
			return rule, nativePathOther, nil
		}
	}
	points, lastClosed, ok, err := nativePolyline(instance, object)
	if err != nil || !ok {
		return rule, nativePathOther, err
	}
	matrix, err := instance.FPDFPageObj_GetMatrix(&requests.FPDFPageObj_GetMatrix{PageObject: object})
	if err != nil {
		return rule, nativePathOther, fmt.Errorf("read native path matrix: %w", err)
	}
	if stroked && len(points) == 2 {
		if !thin || lastClosed {
			return rule, nativePathOther, nil
		}
		if nativeEdgeAxis(matrix.Matrix, points[0], points[1]) >= 0 {
			return rule, nativePathRule, nil
		}
		return rule, nativePathOther, nil
	}
	rectPoints, isRect := nativeAxisAlignedRect(matrix.Matrix, points, stroked, lastClosed)
	if !isRect {
		return rule, nativePathOther, nil
	}
	if stroked {
		// Closed stroked rectangular frame: require <= 1 pt effective stroke on
		// both axes, >= 24 pt longer side, and verify ink against its four thin
		// edge strips only.
		width, err := instance.FPDFPageObj_GetStrokeWidth(&requests.FPDFPageObj_GetStrokeWidth{PageObject: object})
		if err != nil {
			return rule, nativePathOther, fmt.Errorf("read native path stroke width: %w", err)
		}
		strokeWidth := float64(width.StrokeWidth)
		if math.IsNaN(strokeWidth) || math.IsInf(strokeWidth, 0) || strokeWidth < 0 {
			return rule, nativePathOther, nil
		}
		m := matrix.Matrix
		strokeX := strokeWidth * math.Hypot(float64(m.A), float64(m.C))
		strokeY := strokeWidth * math.Hypot(float64(m.B), float64(m.D))
		if math.IsNaN(strokeX) || math.IsInf(strokeX, 0) || strokeX > maxNativeFrameStrokeWidth ||
			math.IsNaN(strokeY) || math.IsInf(strokeY, 0) || strokeY > maxNativeFrameStrokeWidth {
			return rule, nativePathOther, nil
		}
		edges, ok, err := nativeFrameEdgeBoxes(m, rectPoints, strokeX, strokeY)
		if err != nil || !ok {
			return rule, nativePathOther, err
		}
		rule.boxes = edges
		return rule, nativePathRule, nil
	}
	if thin {
		return rule, nativePathRule, nil
	}
	transparent, err := instance.FPDFPageObj_HasTransparency(&requests.FPDFPageObj_HasTransparency{PageObject: object})
	if err != nil {
		return rule, nativePathOther, fmt.Errorf("read native path transparency: %w", err)
	}
	if transparent.HasTransparency {
		return rule, nativePathOther, nil
	}
	// Pattern and other non-solid fills return an error from GetFillColor; treat
	// them as ordinary non-text gaps rather than failing preparation.
	fill, fillErr := instance.FPDFPageObj_GetFillColor(&requests.FPDFPageObj_GetFillColor{PageObject: object})
	if fillErr != nil {
		return rule, nativePathOther, nil //nolint:nilerr // Non-solid fills fail GetFillColor; keep them as ordinary gaps.
	}
	if fill.FillColor.R == 255 && fill.FillColor.G == 255 && fill.FillColor.B == 255 && fill.FillColor.A == 255 {
		return rule, nativePathInvisible, nil
	}
	return rule, nativePathOther, nil
}

// nativeEdgeAxis reports which page axis the edge from a to b runs along: 0 for
// horizontal, 1 for vertical, and -1 for a point or a slant.
func nativeEdgeAxis(m structs.FPDF_FS_MATRIX, a, b [2]float32) int {
	dx, dy := float64(b[0]-a[0]), float64(b[1]-a[1])
	pageX := float64(m.A)*dx + float64(m.C)*dy
	pageY := float64(m.B)*dx + float64(m.D)*dy
	switch {
	case pageX != 0 && pageY == 0:
		return 0
	case pageX == 0 && pageY != 0:
		return 1
	}
	return -1
}

// nativeAxisAlignedRect verifies four edges that alternate between horizontal
// and vertical in page space. Stroked frames must be closed (either five points
// returning to the start, or four points with the final segment closed).
func nativeAxisAlignedRect(m structs.FPDF_FS_MATRIX, points [][2]float32, requireClosed, lastClosed bool) ([][2]float32, bool) {
	returned := len(points) == 5 && points[4] == points[0]
	if returned {
		points = points[:4]
	}
	if len(points) != 4 {
		return nil, false
	}
	if requireClosed && !returned && !lastClosed {
		return nil, false
	}
	previous := nativeEdgeAxis(m, points[3], points[0])
	for index := range points {
		current := nativeEdgeAxis(m, points[index], points[(index+1)%4])
		if current < 0 || current == previous {
			return nil, false
		}
		previous = current
	}
	return points, true
}

func nativeFrameEdgeBoxes(m structs.FPDF_FS_MATRIX, points [][2]float32, strokeX, strokeY float64) ([][4]int64, bool, error) {
	var minX, minY, maxX, maxY float64
	for index, point := range points {
		px := float64(m.A)*float64(point[0]) + float64(m.C)*float64(point[1]) + float64(m.E)
		py := float64(m.B)*float64(point[0]) + float64(m.D)*float64(point[1]) + float64(m.F)
		if index == 0 {
			minX, maxX, minY, maxY = px, px, py, py
		} else {
			minX, maxX = min(minX, px), max(maxX, px)
			minY, maxY = min(minY, py), max(maxY, py)
		}
	}
	qLeft, err := quantizePoint(minX)
	if err != nil {
		return nil, false, err
	}
	qBottom, err := quantizePoint(minY)
	if err != nil {
		return nil, false, err
	}
	qRight, err := quantizePoint(maxX)
	if err != nil {
		return nil, false, err
	}
	qTop, err := quantizePoint(maxY)
	if err != nil {
		return nil, false, err
	}
	if max(qRight-qLeft, qTop-qBottom) < minNativeFrameSpan {
		return nil, false, nil
	}
	padX := max(int64(math.Ceil(strokeX*5000)), minNativeFrameHalfPad)
	padY := max(int64(math.Ceil(strokeY*5000)), minNativeFrameHalfPad)
	return [][4]int64{
		{qLeft - padX, qBottom - padY, qRight + padX, qBottom + padY},
		{qLeft - padX, qTop - padY, qRight + padX, qTop + padY},
		{qLeft - padX, qBottom - padY, qLeft + padX, qTop + padY},
		{qRight - padX, qBottom - padY, qRight + padX, qTop + padY},
	}, true, nil
}

// nativePolyline returns the points of a path made of one move followed by at
// most four straight lines, rejecting any subpath closed before the last
// segment, along with whether the final segment closes the subpath.
func nativePolyline(instance pdfium.Pdfium, object references.FPDF_PAGEOBJECT) ([][2]float32, bool, bool, error) {
	count, err := instance.FPDFPath_CountSegments(&requests.FPDFPath_CountSegments{PageObject: object})
	if err != nil {
		return nil, false, false, fmt.Errorf("count native path segments: %w", err)
	}
	if count.Count < 2 || count.Count > 5 {
		return nil, false, false, nil
	}
	points := make([][2]float32, 0, count.Count)
	lastClosed := false
	for index := range count.Count {
		segment, err := instance.FPDFPath_GetPathSegment(&requests.FPDFPath_GetPathSegment{PageObject: object, Index: index})
		if err != nil {
			return nil, false, false, fmt.Errorf("read native path segment: %w", err)
		}
		kind, err := instance.FPDFPathSegment_GetType(&requests.FPDFPathSegment_GetType{PathSegment: segment.PathSegment})
		if err != nil {
			return nil, false, false, fmt.Errorf("read native path segment type: %w", err)
		}
		want := enums.FPDF_SEGMENT_LINETO
		if index == 0 {
			want = enums.FPDF_SEGMENT_MOVETO
		}
		if kind.Type != want {
			return nil, false, false, nil
		}
		closed, err := instance.FPDFPathSegment_GetClose(&requests.FPDFPathSegment_GetClose{PathSegment: segment.PathSegment})
		if err != nil {
			return nil, false, false, fmt.Errorf("read native path segment close: %w", err)
		}
		if index < count.Count-1 {
			if closed.IsClose {
				return nil, false, false, nil
			}
		} else {
			lastClosed = closed.IsClose
		}
		point, err := instance.FPDFPathSegment_GetPoint(&requests.FPDFPathSegment_GetPoint{PathSegment: segment.PathSegment})
		if err != nil {
			return nil, false, false, fmt.Errorf("read native path point: %w", err)
		}
		points = append(points, [2]float32{point.X, point.Y})
	}
	return points, lastClosed, true, nil
}

// acceptNativeRules hides every candidate rule, renders the page, and restores
// them. The rules are accepted only when every changed pixel lies inside a
// rule's thin allowed boxes, so each rule painted only thin lines or frame
// edges. Otherwise they are all returned for whole-page masks.
func acceptNativeRules(ctx context.Context, instance pdfium.Pdfium, documentRef references.FPDF_DOCUMENT, page requests.Page,
	frame document.PageFrameV1, baseline image.Image, rules []nativeRule) (_ [][4]int64, resultErr error) {
	if len(rules) == 0 {
		return nil, nil
	}
	refused := make([][4]int64, 0, len(rules))
	rects := make([]image.Rectangle, 0, len(rules))
	for _, rule := range rules {
		refused = append(refused, rule.bounds)
		boxes := rule.boxes
		if len(boxes) == 0 {
			boxes = [][4]int64{rule.bounds}
		}
		for _, allowed := range boxes {
			box, ok, err := nativePhysicalBounds(frame, allowed)
			if err != nil {
				return nil, err
			}
			if ok {
				rects = append(rects, physicalPixelRect(baseline.Bounds(), frame, box, 1))
			}
		}
	}
	hidden := 0
	defer func() {
		for _, rule := range rules[:hidden] {
			_, err := instance.FPDFPath_SetDrawMode(&requests.FPDFPath_SetDrawMode{PageObject: rule.object, FillMode: rule.fill, Stroke: rule.stroke})
			if err != nil {
				resultErr = errors.Join(resultErr, fmt.Errorf("restore native rule: %w", err))
			}
		}
	}()
	for _, rule := range rules {
		if _, err := instance.FPDFPath_SetDrawMode(&requests.FPDFPath_SetDrawMode{PageObject: rule.object, FillMode: enums.FPDF_FILLMODE_NONE, Stroke: false}); err != nil {
			return nil, fmt.Errorf("hide native rule for visibility proof: %w", err)
		}
		hidden++
	}
	noRules, cleanup, err := renderNativePage(instance, documentRef, page, frame)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	inside, err := nativeGlyphAmbiguity(ctx, baseline.Bounds(), rects)
	if err != nil {
		return nil, err
	}
	bounds := baseline.Bounds()
	for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
		if y&31 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		for x := bounds.Min.X; x < bounds.Max.X; x++ {
			if baseline.At(x, y) != noRules.At(x, y) && inside[(y-bounds.Min.Y)*bounds.Dx()+x-bounds.Min.X] == 0 {
				return refused, nil
			}
		}
	}
	return nil, nil
}

// acceptNativeInvisibleRects hides every candidate opaque-white filled
// rectangle, renders the page, and restores them. They are accepted only when
// the rendered page is pixel-for-pixel identical to baseline, proving they
// painted no visible pixels and covered no visible content. Otherwise every
// candidate stays an unordered gap.
func acceptNativeInvisibleRects(ctx context.Context, instance pdfium.Pdfium, documentRef references.FPDF_DOCUMENT, page requests.Page,
	frame document.PageFrameV1, baseline image.Image, rects []nativeRule) (_ [][4]int64, resultErr error) {
	if len(rects) == 0 {
		return nil, nil
	}
	refused := make([][4]int64, 0, len(rects))
	for _, rect := range rects {
		refused = append(refused, rect.bounds)
	}
	hidden := 0
	defer func() {
		for _, rect := range rects[:hidden] {
			_, err := instance.FPDFPath_SetDrawMode(&requests.FPDFPath_SetDrawMode{PageObject: rect.object, FillMode: rect.fill, Stroke: rect.stroke})
			if err != nil {
				resultErr = errors.Join(resultErr, fmt.Errorf("restore invisible background rectangle: %w", err))
			}
		}
	}()
	for _, rect := range rects {
		if _, err := instance.FPDFPath_SetDrawMode(&requests.FPDFPath_SetDrawMode{PageObject: rect.object, FillMode: enums.FPDF_FILLMODE_NONE, Stroke: false}); err != nil {
			return nil, fmt.Errorf("hide invisible background rectangle for visibility proof: %w", err)
		}
		hidden++
	}
	without, cleanup, err := renderNativePage(instance, documentRef, page, frame)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	equal, err := nativeImagesEqual(ctx, baseline, without)
	if err != nil {
		return nil, err
	}
	if !equal {
		return refused, nil
	}
	return nil, nil
}
