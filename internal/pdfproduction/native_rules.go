package pdfproduction

import (
	"context"
	"errors"
	"fmt"
	"image"

	"github.com/klippa-app/go-pdfium"
	"github.com/klippa-app/go-pdfium/enums"
	"github.com/klippa-app/go-pdfium/references"
	"github.com/klippa-app/go-pdfium/requests"

	"go.kenn.io/docbank/document"
)

// maxNativeRuleBreadth is the widest box, in point/10000, that a rule may
// occupy across its length. PDFium's bounds for a stroked line extend by the
// stroke width on both sides, so this admits strokes up to one point wide and
// filled bars up to two points thick.
const maxNativeRuleBreadth = 20000

// nativeRule is a path that draws one thin horizontal or vertical line, such
// as a table border, an underline or a horizontal rule. Fill and stroke record
// how the path was painted so the visibility proof can restore it.
type nativeRule struct {
	object references.FPDF_PAGEOBJECT
	bounds [4]int64
	fill   enums.FPDF_FILLMODE
	stroke bool
}

// nativeThinRule reports whether a path object paints one thin horizontal or
// vertical line inside a box at most maxNativeRuleBreadth across. Two shapes
// qualify: a straight, unclosed, undashed stroke with no fill, as LibreOffice
// and LaTeX draw borders; and a filled rectangle with no stroke, as browsers
// and word processors draw them. Such a line cannot form a letter on its own.
// Several of them can, so callers still have to prove that the rendered ink
// stays inside each rule's box.
func nativeThinRule(instance pdfium.Pdfium, object references.FPDF_PAGEOBJECT, bounds [4]int64) (nativeRule, bool, error) {
	rule := nativeRule{object: object, bounds: bounds}
	if min(bounds[2]-bounds[0], bounds[3]-bounds[1]) > maxNativeRuleBreadth {
		return rule, false, nil
	}
	mode, err := instance.FPDFPath_GetDrawMode(&requests.FPDFPath_GetDrawMode{PageObject: object})
	if err != nil {
		return rule, false, fmt.Errorf("read native path draw mode: %w", err)
	}
	rule.fill, rule.stroke = mode.FillMode, mode.Stroke
	stroked := mode.FillMode == enums.FPDF_FILLMODE_NONE && mode.Stroke
	filled := mode.FillMode != enums.FPDF_FILLMODE_NONE && !mode.Stroke
	if !stroked && !filled {
		return rule, false, nil
	}
	if stroked {
		dashes, err := instance.FPDFPageObj_GetDashCount(&requests.FPDFPageObj_GetDashCount{PageObject: object})
		if err != nil {
			return rule, false, fmt.Errorf("read native path dashes: %w", err)
		}
		if dashes.DashCount != 0 {
			return rule, false, nil
		}
	}
	points, ok, err := nativePolyline(instance, object, stroked)
	if err != nil || !ok {
		return rule, false, err
	}
	matrix, err := instance.FPDFPageObj_GetMatrix(&requests.FPDFPageObj_GetMatrix{PageObject: object})
	if err != nil {
		return rule, false, fmt.Errorf("read native path matrix: %w", err)
	}
	// axis reports which page axis the edge from a to b runs along: 0 for
	// horizontal, 1 for vertical, and -1 for a point or a slant.
	axis := func(a, b [2]float32) int {
		m := matrix.Matrix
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
	if stroked {
		return rule, len(points) == 2 && axis(points[0], points[1]) >= 0, nil
	}
	// A filled rectangle: four edges that alternate between the two page axes.
	// A path that returns to its start repeats the first point.
	if len(points) == 5 && points[4] == points[0] {
		points = points[:4]
	}
	if len(points) != 4 {
		return rule, false, nil
	}
	previous := axis(points[3], points[0])
	for index := range points {
		current := axis(points[index], points[(index+1)%4])
		if current < 0 || current == previous {
			return rule, false, nil
		}
		previous = current
	}
	return rule, true, nil
}

// nativePolyline returns the points of a path made of one move followed by at
// most four straight lines. Unclosed rejects a path that closes itself.
func nativePolyline(instance pdfium.Pdfium, object references.FPDF_PAGEOBJECT, unclosed bool) ([][2]float32, bool, error) {
	count, err := instance.FPDFPath_CountSegments(&requests.FPDFPath_CountSegments{PageObject: object})
	if err != nil {
		return nil, false, fmt.Errorf("count native path segments: %w", err)
	}
	if count.Count < 2 || count.Count > 5 {
		return nil, false, nil
	}
	points := make([][2]float32, 0, count.Count)
	for index := range count.Count {
		segment, err := instance.FPDFPath_GetPathSegment(&requests.FPDFPath_GetPathSegment{PageObject: object, Index: index})
		if err != nil {
			return nil, false, fmt.Errorf("read native path segment: %w", err)
		}
		kind, err := instance.FPDFPathSegment_GetType(&requests.FPDFPathSegment_GetType{PathSegment: segment.PathSegment})
		if err != nil {
			return nil, false, fmt.Errorf("read native path segment type: %w", err)
		}
		want := enums.FPDF_SEGMENT_LINETO
		if index == 0 {
			want = enums.FPDF_SEGMENT_MOVETO
		}
		if kind.Type != want {
			return nil, false, nil
		}
		if unclosed {
			closed, err := instance.FPDFPathSegment_GetClose(&requests.FPDFPathSegment_GetClose{PathSegment: segment.PathSegment})
			if err != nil {
				return nil, false, fmt.Errorf("read native path segment close: %w", err)
			}
			if closed.IsClose {
				return nil, false, nil
			}
		}
		point, err := instance.FPDFPathSegment_GetPoint(&requests.FPDFPathSegment_GetPoint{PathSegment: segment.PathSegment})
		if err != nil {
			return nil, false, fmt.Errorf("read native path point: %w", err)
		}
		points = append(points, [2]float32{point.X, point.Y})
	}
	return points, true, nil
}

// acceptNativeRules hides every candidate rule, renders the page, and restores
// them. The rules are accepted only when every changed pixel lies inside a
// rule's own box, so each rule painted no more than one thin line. Otherwise
// they are all returned for whole-page masks.
func acceptNativeRules(ctx context.Context, instance pdfium.Pdfium, documentRef references.FPDF_DOCUMENT, page requests.Page,
	frame document.PageFrameV1, baseline image.Image, rules []nativeRule) (_ [][4]int64, resultErr error) {
	if len(rules) == 0 {
		return nil, nil
	}
	refused := make([][4]int64, 0, len(rules))
	rects := make([]image.Rectangle, 0, len(rules))
	for _, rule := range rules {
		refused = append(refused, rule.bounds)
		box, ok, err := nativePhysicalBounds(frame, rule.bounds)
		if err != nil {
			return nil, err
		}
		if ok {
			rects = append(rects, physicalPixelRect(baseline.Bounds(), frame, box, 1))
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
