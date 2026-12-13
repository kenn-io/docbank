package pdfproduction

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"image"
	"math"
	"slices"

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

// minNativeMiteredBarSpan is the shortest outer length, in point/10000 (4 pt),
// for a mitered thin filled border bar whose mitered ends meet perpendicular
// rules. Shorter mitered trapezoids (such as Chromium's 1.5 pt or 3 pt <hr>
// inset bevel endcaps) are admitted only when surviving perpendicular long
// rules cover their entire bounding box.
const minNativeMiteredBarSpan = 2 * maxNativeRuleBreadth

// nativeMiterCoverSlop is 1 unit of point/10000 (0.0001 pt) used when checking
// that touching perpendicular bars cover a short mitered endcap's quantized
// edges despite binary32 CTM rounding.
const nativeMiterCoverSlop = 1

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
// a thin horizontal or vertical rule (table border, underline, mitered CSS
// border, or horizontal rule), a thin stroked rectangular frame (such as an
// email warning box or bordered callout), or an opaque-white filled background
// rectangle. Fill and stroke record how the path was painted so the visibility
// proof can restore it. axis records 0 for horizontal bars, 1 for vertical
// bars, and -1 otherwise. boxes holds the thin allowed-ink strips checked by
// acceptNativeRules when non-empty; bounds is the full object box returned if
// the proof refuses the candidate.
type nativeRule struct {
	object references.FPDF_PAGEOBJECT
	bounds [4]int64
	boxes  [][4]int64
	fill   enums.FPDF_FILLMODE
	stroke bool
	axis   int
}

// nativeMiteredBar is a candidate thin filled axis-aligned trapezoid (a CSS
// mitered border or horizontal-rule bevel endcap). It joins the page's rules
// only after resolveNativeMiteredBars proves its mitered ends meet surviving
// perpendicular long rules (or, for short endcaps up to 4 pt, that surviving
// perpendicular long rules cover its entire bounding box).
type nativeMiteredBar struct {
	rule        nativeRule
	lowMitered  bool
	highMitered bool
	lowEndBox   [4]int64
	highEndBox  [4]int64
	longSpan    int64
}

type nativePathKind uint8

const (
	nativePathOther nativePathKind = iota
	nativePathRule
	nativePathMiteredBar
	nativePathInvisible
)

type nativePathCandidate struct {
	kind  nativePathKind
	rule  nativeRule
	miter nativeMiteredBar
}

// classifyNativePath checks whether a path object qualifies for one of the
// bounded path proofs:
//
//   - nativePathRule: one thin horizontal or vertical line (unclosed undashed
//     stroke with no fill, or filled axis-aligned rectangle with no stroke,
//     both within maxNativeRuleBreadth across), or a closed, undashed,
//     axis-aligned stroked rectangle with no fill, effective stroke width at
//     most 1 pt on both axes, and longer side at least 24 pt (verified against
//     its four thin edge strips only, never its interior).
//   - nativePathMiteredBar: one thin filled axis-aligned convex trapezoid with
//     no stroke whose mitered ends have inset at most maxNativeRuleBreadth
//     (admitted only when resolveNativeMiteredBars pairs it with surviving
//     perpendicular long rules).
//   - nativePathInvisible: any other painted path with no transparency or
//     non-normal blend mode whose active fill and/or stroke colors are solid
//     opaque white (as browsers emit for page fills, shaded table cells,
//     rounded cards, pills, and white borders when printBackground is off).
//     Callers still prove hiding every candidate changes zero pixels on the
//     rendered page.
func classifyNativePath(instance pdfium.Pdfium, object references.FPDF_PAGEOBJECT, bounds [4]int64) (nativePathCandidate, error) {
	rule := nativeRule{object: object, bounds: bounds, axis: -1}
	mode, err := instance.FPDFPath_GetDrawMode(&requests.FPDFPath_GetDrawMode{PageObject: object})
	if err != nil {
		return nativePathCandidate{}, fmt.Errorf("read native path draw mode: %w", err)
	}
	if mode.FillMode == enums.FPDF_FILLMODE_NONE && !mode.Stroke {
		return nativePathCandidate{}, nil
	}
	rule.fill, rule.stroke = mode.FillMode, mode.Stroke
	candidate, err := classifyNativeRulePath(instance, object, rule)
	if err != nil || candidate.kind != nativePathOther {
		return candidate, err
	}
	white, err := nativeOpaqueWhitePath(instance, object, rule.fill, rule.stroke)
	if err != nil || !white {
		return nativePathCandidate{}, err
	}
	return nativePathCandidate{kind: nativePathInvisible, rule: rule}, nil
}

func classifyNativeRulePath(instance pdfium.Pdfium, object references.FPDF_PAGEOBJECT, rule nativeRule) (nativePathCandidate, error) {
	stroked := rule.fill == enums.FPDF_FILLMODE_NONE && rule.stroke
	filled := rule.fill != enums.FPDF_FILLMODE_NONE && !rule.stroke
	if !stroked && !filled {
		return nativePathCandidate{}, nil
	}
	bounds := rule.bounds
	thin := min(bounds[2]-bounds[0], bounds[3]-bounds[1]) <= maxNativeRuleBreadth
	if stroked {
		dashes, err := instance.FPDFPageObj_GetDashCount(&requests.FPDFPageObj_GetDashCount{PageObject: object})
		if err != nil {
			return nativePathCandidate{}, fmt.Errorf("read native path dashes: %w", err)
		}
		if dashes.DashCount != 0 {
			return nativePathCandidate{}, nil
		}
	}
	points, lastClosed, ok, err := nativePolyline(instance, object)
	if err != nil || !ok {
		return nativePathCandidate{}, err
	}
	matrix, err := instance.FPDFPageObj_GetMatrix(&requests.FPDFPageObj_GetMatrix{PageObject: object})
	if err != nil {
		return nativePathCandidate{}, fmt.Errorf("read native path matrix: %w", err)
	}
	if stroked && len(points) == 2 {
		if !thin || lastClosed {
			return nativePathCandidate{}, nil
		}
		if axis := nativeEdgeAxis(matrix.Matrix, points[0], points[1]); axis >= 0 {
			rule.axis = axis
			return nativePathCandidate{kind: nativePathRule, rule: rule}, nil
		}
		return nativePathCandidate{}, nil
	}
	rectPoints, isRect := nativeAxisAlignedRect(matrix.Matrix, points, stroked, lastClosed)
	if !isRect {
		if filled && thin {
			miter, ok, err := nativeAxisAlignedMiteredBar(matrix.Matrix, points, rule)
			if err != nil || !ok {
				return nativePathCandidate{}, err
			}
			return nativePathCandidate{kind: nativePathMiteredBar, miter: miter}, nil
		}
		return nativePathCandidate{}, nil
	}
	if stroked {
		// Closed stroked rectangular frame: require <= 1 pt effective stroke on
		// both axes, >= 24 pt longer side, and verify ink against its four thin
		// edge strips only.
		width, err := instance.FPDFPageObj_GetStrokeWidth(&requests.FPDFPageObj_GetStrokeWidth{PageObject: object})
		if err != nil {
			return nativePathCandidate{}, fmt.Errorf("read native path stroke width: %w", err)
		}
		strokeWidth := float64(width.StrokeWidth)
		if math.IsNaN(strokeWidth) || math.IsInf(strokeWidth, 0) || strokeWidth < 0 {
			return nativePathCandidate{}, nil
		}
		m := matrix.Matrix
		strokeX := strokeWidth * math.Hypot(float64(m.A), float64(m.C))
		strokeY := strokeWidth * math.Hypot(float64(m.B), float64(m.D))
		if math.IsNaN(strokeX) || math.IsInf(strokeX, 0) || strokeX > maxNativeFrameStrokeWidth ||
			math.IsNaN(strokeY) || math.IsInf(strokeY, 0) || strokeY > maxNativeFrameStrokeWidth {
			return nativePathCandidate{}, nil
		}
		edges, ok, err := nativeFrameEdgeBoxes(m, rectPoints, strokeX, strokeY)
		if err != nil || !ok {
			return nativePathCandidate{}, err
		}
		rule.boxes = edges
		return nativePathCandidate{kind: nativePathRule, rule: rule}, nil
	}
	if thin {
		width, height := bounds[2]-bounds[0], bounds[3]-bounds[1]
		switch {
		case width > height:
			rule.axis = 0
		case height > width:
			rule.axis = 1
		}
		return nativePathCandidate{kind: nativePathRule, rule: rule}, nil
	}
	return nativePathCandidate{}, nil
}

func nativeOpaqueWhitePath(instance pdfium.Pdfium, object references.FPDF_PAGEOBJECT, fillMode enums.FPDF_FILLMODE, stroke bool) (bool, error) {
	transparent, err := instance.FPDFPageObj_HasTransparency(&requests.FPDFPageObj_HasTransparency{PageObject: object})
	if err != nil {
		return false, fmt.Errorf("read native path transparency: %w", err)
	}
	if transparent.HasTransparency {
		return false, nil
	}
	// Pattern and other non-solid paints return an error from GetFillColor /
	// GetStrokeColor; treat them as ordinary non-text gaps rather than failing
	// preparation.
	if fillMode != enums.FPDF_FILLMODE_NONE {
		fill, fillErr := instance.FPDFPageObj_GetFillColor(&requests.FPDFPageObj_GetFillColor{PageObject: object})
		if fillErr != nil {
			return false, nil //nolint:nilerr // Non-solid fills fail GetFillColor; keep them as ordinary gaps.
		}
		if fill.FillColor.R != 255 || fill.FillColor.G != 255 || fill.FillColor.B != 255 || fill.FillColor.A != 255 {
			return false, nil
		}
	}
	if stroke {
		strokeColor, strokeErr := instance.FPDFPageObj_GetStrokeColor(&requests.FPDFPageObj_GetStrokeColor{PageObject: object})
		if strokeErr != nil {
			return false, nil //nolint:nilerr // Non-solid strokes fail GetStrokeColor; keep them as ordinary gaps.
		}
		if strokeColor.StrokeColor.R != 255 || strokeColor.StrokeColor.G != 255 || strokeColor.StrokeColor.B != 255 || strokeColor.StrokeColor.A != 255 {
			return false, nil
		}
	}
	return true, nil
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

// nativeAxisAlignedMiteredBar checks whether four vertices form a filled,
// non-self-intersecting convex trapezoid with two parallel horizontal or
// vertical edges separated by at most maxNativeRuleBreadth, where one parallel
// edge's interval contains the other (rejecting slanted parallelograms) and
// each mitered end has inset at most maxNativeRuleBreadth.
func nativeAxisAlignedMiteredBar(m structs.FPDF_FS_MATRIX, points [][2]float32, rule nativeRule) (nativeMiteredBar, bool, error) {
	returned := len(points) == 5 && points[4] == points[0]
	if returned {
		points = points[:4]
	}
	if len(points) != 4 {
		return nativeMiteredBar{}, false, nil
	}
	var a0, a1, b0, b1 [2]float32
	axis := -1
	if e0 := nativeEdgeAxis(m, points[0], points[1]); e0 >= 0 && nativeEdgeAxis(m, points[2], points[3]) == e0 {
		axis = e0
		a0, a1, b0, b1 = points[0], points[1], points[2], points[3]
	} else if e1 := nativeEdgeAxis(m, points[1], points[2]); e1 >= 0 && nativeEdgeAxis(m, points[3], points[0]) == e1 {
		axis = e1
		a0, a1, b0, b1 = points[1], points[2], points[3], points[0]
	}
	if axis < 0 {
		return nativeMiteredBar{}, false, nil
	}
	project := func(p [2]float32) (long, across float64) {
		px := float64(m.A)*float64(p[0]) + float64(m.C)*float64(p[1]) + float64(m.E)
		py := float64(m.B)*float64(p[0]) + float64(m.D)*float64(p[1]) + float64(m.F)
		if axis == 0 {
			return px, py
		}
		return py, px
	}
	la0, aa0 := project(a0)
	la1, _ := project(a1)
	lb0, ab0 := project(b0)
	lb1, _ := project(b1)
	// In cyclic order a0->a1->b0->b1, a simple convex trapezoid traverses its
	// two parallel edges in opposite directions along the bar axis.
	if !((la1-la0)*(lb1-lb0) < 0) {
		return nativeMiteredBar{}, false, nil
	}
	qAcrossA, err := quantizePoint(aa0)
	if err != nil {
		return nativeMiteredBar{}, false, err
	}
	qAcrossB, err := quantizePoint(ab0)
	if err != nil {
		return nativeMiteredBar{}, false, err
	}
	qAcrossMin, qAcrossMax := min(qAcrossA, qAcrossB), max(qAcrossA, qAcrossB)
	breadth := qAcrossMax - qAcrossMin
	if breadth <= 0 || breadth > maxNativeRuleBreadth {
		return nativeMiteredBar{}, false, nil
	}
	qA0, err := quantizePoint(la0)
	if err != nil {
		return nativeMiteredBar{}, false, err
	}
	qA1, err := quantizePoint(la1)
	if err != nil {
		return nativeMiteredBar{}, false, err
	}
	qB0, err := quantizePoint(lb0)
	if err != nil {
		return nativeMiteredBar{}, false, err
	}
	qB1, err := quantizePoint(lb1)
	if err != nil {
		return nativeMiteredBar{}, false, err
	}
	aMin, aMax := min(qA0, qA1), max(qA0, qA1)
	bMin, bMax := min(qB0, qB1), max(qB0, qB1)
	if aMin == aMax || bMin == bMax {
		return nativeMiteredBar{}, false, nil
	}
	var outerMin, outerMax, innerMin, innerMax int64
	switch {
	case aMin <= bMin && bMax <= aMax:
		outerMin, outerMax, innerMin, innerMax = aMin, aMax, bMin, bMax
	case bMin <= aMin && aMax <= bMax:
		outerMin, outerMax, innerMin, innerMax = bMin, bMax, aMin, aMax
	default:
		return nativeMiteredBar{}, false, nil
	}
	lowInset := innerMin - outerMin
	highInset := outerMax - innerMax
	if (lowInset == 0 && highInset == 0) || lowInset > maxNativeRuleBreadth || highInset > maxNativeRuleBreadth {
		return nativeMiteredBar{}, false, nil
	}
	makeBox := func(longMin, longMax int64) [4]int64 {
		if axis == 0 {
			return [4]int64{longMin, qAcrossMin, longMax, qAcrossMax}
		}
		return [4]int64{qAcrossMin, longMin, qAcrossMax, longMax}
	}
	rule.axis = axis
	miter := nativeMiteredBar{
		rule:     rule,
		longSpan: outerMax - outerMin,
	}
	if lowInset > 0 {
		miter.lowMitered = true
		miter.lowEndBox = makeBox(outerMin, innerMin)
	}
	if highInset > 0 {
		miter.highMitered = true
		miter.highEndBox = makeBox(innerMax, outerMax)
	}
	return miter, true, nil
}

// resolveNativeMiteredBars admits candidate mitered thin filled bars only when
// paired with surviving perpendicular long rules (> 4 pt):
//   - Long mitered bars (> 4 pt) must have each mitered end overlap a surviving
//     perpendicular long rule in 2D.
//   - Short mitered endcaps (<= 4 pt, such as Chromium's <hr> inset bevels)
//     must have their entire bounding box covered by unmitered filled
//     rectangular bars (> 4 pt), whose bounding boxes equal their solid painted
//     area (never a mitered trapezoid's empty corner or a stroked line's
//     unpainted bound margin).
//
// Any unsupported candidate is returned as an unordered non-text gap.
func resolveNativeMiteredBars(rules []nativeRule, mitered []nativeMiteredBar) (accepted []nativeRule, refused [][4]int64) {
	if len(mitered) == 0 {
		return nil, nil
	}
	var baseLong []nativeRule
	for _, r := range rules {
		if nativeRuleLongSpan(r) > minNativeMiteredBarSpan {
			baseLong = append(baseLong, r)
		}
	}
	var longMitered, shortCaps []nativeMiteredBar
	for _, m := range mitered {
		if m.longSpan > minNativeMiteredBarSpan {
			longMitered = append(longMitered, m)
		} else {
			shortCaps = append(shortCaps, m)
		}
	}
	alive := make([]bool, len(longMitered))
	for i := range alive {
		alive[i] = true
	}
	hasPartner := func(endBox [4]int64, perpAxis int) bool {
		for _, r := range baseLong {
			if r.axis == perpAxis && nativeBoxesOverlap2D(endBox, r.bounds) {
				return true
			}
		}
		for i, m := range longMitered {
			if alive[i] && m.rule.axis == perpAxis && nativeBoxesOverlap2D(endBox, m.rule.bounds) {
				return true
			}
		}
		return false
	}
	for changed := true; changed; {
		changed = false
		for i, m := range longMitered {
			if !alive[i] {
				continue
			}
			perp := 1 - m.rule.axis
			if (m.lowMitered && !hasPartner(m.lowEndBox, perp)) ||
				(m.highMitered && !hasPartner(m.highEndBox, perp)) {
				alive[i] = false
				changed = true
			}
		}
	}
	for i, m := range longMitered {
		if alive[i] {
			accepted = append(accepted, m.rule)
		} else {
			refused = append(refused, m.rule.bounds)
		}
	}
	for _, capBar := range shortCaps {
		if nativeShortCapCovered(capBar.rule, baseLong) {
			accepted = append(accepted, capBar.rule)
		} else {
			refused = append(refused, capBar.rule.bounds)
		}
	}
	return accepted, refused
}

func nativeRuleLongSpan(r nativeRule) int64 {
	switch r.axis {
	case 0:
		return r.bounds[2] - r.bounds[0]
	case 1:
		return r.bounds[3] - r.bounds[1]
	default:
		return 0
	}
}

func nativeBoxesOverlap2D(a, b [4]int64) bool {
	return min(a[2], b[2]) > max(a[0], b[0]) && min(a[3], b[3]) > max(a[1], b[1])
}

func nativeShortCapCovered(capRule nativeRule, longBars []nativeRule) bool {
	perp := 1 - capRule.axis
	var capAcrossMin, capAcrossMax, capLongMin, capLongMax int64
	if capRule.axis == 0 {
		capLongMin, capLongMax = capRule.bounds[0], capRule.bounds[2]
		capAcrossMin, capAcrossMax = capRule.bounds[1], capRule.bounds[3]
	} else {
		capAcrossMin, capAcrossMax = capRule.bounds[0], capRule.bounds[2]
		capLongMin, capLongMax = capRule.bounds[1], capRule.bounds[3]
	}
	var intervals [][2]int64
	for _, bar := range longBars {
		if bar.axis != perp || bar.stroke {
			continue
		}
		var barLongMin, barLongMax, barAcrossMin, barAcrossMax int64
		if bar.axis == 0 {
			barLongMin, barLongMax = bar.bounds[0], bar.bounds[2]
			barAcrossMin, barAcrossMax = bar.bounds[1], bar.bounds[3]
		} else {
			barAcrossMin, barAcrossMax = bar.bounds[0], bar.bounds[2]
			barLongMin, barLongMax = bar.bounds[1], bar.bounds[3]
		}
		if barLongMin > capAcrossMin+nativeMiterCoverSlop || barLongMax < capAcrossMax-nativeMiterCoverSlop {
			continue
		}
		if barAcrossMax < capLongMin-nativeMiterCoverSlop || barAcrossMin > capLongMax+nativeMiterCoverSlop {
			continue
		}
		intervals = append(intervals, [2]int64{barAcrossMin, barAcrossMax})
	}
	if len(intervals) == 0 {
		return false
	}
	slices.SortFunc(intervals, func(a, b [2]int64) int {
		if c := cmp.Compare(a[0], b[0]); c != 0 {
			return c
		}
		return cmp.Compare(a[1], b[1])
	})
	if intervals[0][0] > capLongMin+nativeMiterCoverSlop {
		return false
	}
	covered := intervals[0][1]
	for _, iv := range intervals[1:] {
		if iv[0] > covered+nativeMiterCoverSlop {
			break
		}
		covered = max(covered, iv[1])
	}
	return covered >= capLongMax-nativeMiterCoverSlop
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

// acceptNativeInvisiblePaths hides every candidate opaque-white path, renders
// the page, and restores them. They are accepted only when the rendered page is
// pixel-for-pixel identical to baseline, proving they painted no visible pixels
// and covered no visible content. Otherwise every candidate stays an unordered
// gap.
func acceptNativeInvisiblePaths(ctx context.Context, instance pdfium.Pdfium, documentRef references.FPDF_DOCUMENT, page requests.Page,
	frame document.PageFrameV1, baseline image.Image, paths []nativeRule) (_ [][4]int64, resultErr error) {
	if len(paths) == 0 {
		return nil, nil
	}
	refused := make([][4]int64, 0, len(paths))
	for _, p := range paths {
		refused = append(refused, p.bounds)
	}
	hidden := 0
	defer func() {
		for _, p := range paths[:hidden] {
			_, err := instance.FPDFPath_SetDrawMode(&requests.FPDFPath_SetDrawMode{PageObject: p.object, FillMode: p.fill, Stroke: p.stroke})
			if err != nil {
				resultErr = errors.Join(resultErr, fmt.Errorf("restore invisible white path: %w", err))
			}
		}
	}()
	for _, p := range paths {
		if _, err := instance.FPDFPath_SetDrawMode(&requests.FPDFPath_SetDrawMode{PageObject: p.object, FillMode: enums.FPDF_FILLMODE_NONE, Stroke: false}); err != nil {
			return nil, fmt.Errorf("hide invisible white path for visibility proof: %w", err)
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
