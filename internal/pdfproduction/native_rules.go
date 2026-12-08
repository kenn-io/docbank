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
// occupy across its length. PDFium's path bounds extend by the stroke width on
// both sides, so this admits strokes up to one point wide.
const maxNativeRuleBreadth = 20000

// nativeRule is a path that draws one thin horizontal or vertical line, such
// as a table border or a horizontal rule.
type nativeRule struct {
	object references.FPDF_PAGEOBJECT
	bounds [4]int64
}

// nativeThinRule reports whether a path object draws exactly one straight,
// unclosed, undashed horizontal or vertical stroke with no fill, inside a box
// at most maxNativeRuleBreadth across. Such a line cannot form a letter on its
// own. Several of them can, so callers still have to prove that the rendered
// ink stays inside each rule's box.
func nativeThinRule(instance pdfium.Pdfium, object references.FPDF_PAGEOBJECT, bounds [4]int64) (bool, error) {
	if min(bounds[2]-bounds[0], bounds[3]-bounds[1]) > maxNativeRuleBreadth {
		return false, nil
	}
	mode, err := instance.FPDFPath_GetDrawMode(&requests.FPDFPath_GetDrawMode{PageObject: object})
	if err != nil {
		return false, fmt.Errorf("read native path draw mode: %w", err)
	}
	if mode.FillMode != enums.FPDF_FILLMODE_NONE || !mode.Stroke {
		return false, nil
	}
	dashes, err := instance.FPDFPageObj_GetDashCount(&requests.FPDFPageObj_GetDashCount{PageObject: object})
	if err != nil {
		return false, fmt.Errorf("read native path dashes: %w", err)
	}
	if dashes.DashCount != 0 {
		return false, nil
	}
	segments, err := instance.FPDFPath_CountSegments(&requests.FPDFPath_CountSegments{PageObject: object})
	if err != nil {
		return false, fmt.Errorf("count native path segments: %w", err)
	}
	if segments.Count != 2 {
		return false, nil
	}
	var points [2][2]float32
	for index, want := range []enums.FPDF_SEGMENT{enums.FPDF_SEGMENT_MOVETO, enums.FPDF_SEGMENT_LINETO} {
		segment, err := instance.FPDFPath_GetPathSegment(&requests.FPDFPath_GetPathSegment{PageObject: object, Index: index})
		if err != nil {
			return false, fmt.Errorf("read native path segment: %w", err)
		}
		kind, err := instance.FPDFPathSegment_GetType(&requests.FPDFPathSegment_GetType{PathSegment: segment.PathSegment})
		if err != nil {
			return false, fmt.Errorf("read native path segment type: %w", err)
		}
		closed, err := instance.FPDFPathSegment_GetClose(&requests.FPDFPathSegment_GetClose{PathSegment: segment.PathSegment})
		if err != nil {
			return false, fmt.Errorf("read native path segment close: %w", err)
		}
		if kind.Type != want || closed.IsClose {
			return false, nil
		}
		point, err := instance.FPDFPathSegment_GetPoint(&requests.FPDFPathSegment_GetPoint{PathSegment: segment.PathSegment})
		if err != nil {
			return false, fmt.Errorf("read native path point: %w", err)
		}
		points[index] = [2]float32{point.X, point.Y}
	}
	matrix, err := instance.FPDFPageObj_GetMatrix(&requests.FPDFPageObj_GetMatrix{PageObject: object})
	if err != nil {
		return false, fmt.Errorf("read native path matrix: %w", err)
	}
	m := matrix.Matrix
	dx, dy := float64(points[1][0]-points[0][0]), float64(points[1][1]-points[0][1])
	pageX := float64(m.A)*dx + float64(m.C)*dy
	pageY := float64(m.B)*dx + float64(m.D)*dy
	// Exactly one page axis may change: a point or a diagonal is not a rule.
	return (pageX == 0) != (pageY == 0), nil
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
			_, err := instance.FPDFPath_SetDrawMode(&requests.FPDFPath_SetDrawMode{PageObject: rule.object, FillMode: enums.FPDF_FILLMODE_NONE, Stroke: true})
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
