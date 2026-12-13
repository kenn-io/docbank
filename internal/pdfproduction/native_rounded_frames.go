package pdfproduction

import (
	"fmt"
	"math"

	"github.com/klippa-app/go-pdfium"
	"github.com/klippa-app/go-pdfium/enums"
	"github.com/klippa-app/go-pdfium/references"
	"github.com/klippa-app/go-pdfium/requests"
	"github.com/klippa-app/go-pdfium/structs"
)

// maxNativeRoundedFrameSegments bounds PDFium path segments inspected for one
// rounded rectangular frame candidate. Chromium emits 101 segments for an
// 8-cubic-per-corner CSS rounded border.
const maxNativeRoundedFrameSegments = 256

// roundedFrameEdgeTol is the page-space tolerance, in PDF points (0.001 pt),
// for matching straight sides and corner endpoints against the frame's outer
// bounding box despite binary32 CTM rounding.
const roundedFrameEdgeTol = 1e-3

// roundedFrameDegenerateTol is the page-space length below which a closing
// segment is treated as exact coincidence with the start point.
const roundedFrameDegenerateTol = 1e-4

// roundedFrameMinSideLen is the minimum straight length, in PDF points,
// required on at least one pair of opposite sides of a rounded frame. This
// admits rounded cards and pills while refusing circles, ovals, and D-shapes.
const roundedFrameMinSideLen = 1.0

// roundedFrameMinRadius is the minimum corner radius, in PDF points, for a
// curved corner arc so start and end points stay well separated from the box
// corner.
const roundedFrameMinRadius = 0.04

// roundedFrameRadialTol is the maximum normalized elliptical radius error
// |hypot((x-cx)/rx, (y-cy)/ry) - 1| permitted along a quarter-ellipse corner
// arc (1%). Real cubic quarter-ellipses stay below 0.03%, while chamfers and
// concave corners exceed 25%.
const roundedFrameRadialTol = 0.01

// roundedFrameBoxStepPt is the maximum page-space chord span, in PDF points,
// for each bounding strip along a rounded corner arc so allowed-ink boxes hug
// the stroke tightly and never cover the hollow interior.
const roundedFrameBoxStepPt = 2.0

// maxRoundedFrameArcSubsteps caps per-cubic subdivision boxes so a single
// corner curve never produces excessive boxes.
const maxRoundedFrameArcSubsteps = 64

type nativePagePoint struct {
	x, y float64
}

type nativePathSeg struct {
	cubic      bool
	p0, c1, c2 nativePagePoint
	p3         nativePagePoint
}

func nativeFrameStrokeWidths(instance pdfium.Pdfium, object references.FPDF_PAGEOBJECT, m structs.FPDF_FS_MATRIX) (float64, float64, bool, error) {
	width, err := instance.FPDFPageObj_GetStrokeWidth(&requests.FPDFPageObj_GetStrokeWidth{PageObject: object})
	if err != nil {
		return 0, 0, false, fmt.Errorf("read native path stroke width: %w", err)
	}
	strokeWidth := float64(width.StrokeWidth)
	if math.IsNaN(strokeWidth) || math.IsInf(strokeWidth, 0) || strokeWidth < 0 {
		return 0, 0, false, nil
	}
	strokeX := strokeWidth * math.Hypot(float64(m.A), float64(m.C))
	strokeY := strokeWidth * math.Hypot(float64(m.B), float64(m.D))
	if math.IsNaN(strokeX) || math.IsInf(strokeX, 0) || strokeX > maxNativeFrameStrokeWidth ||
		math.IsNaN(strokeY) || math.IsInf(strokeY, 0) || strokeY > maxNativeFrameStrokeWidth {
		return 0, 0, false, nil
	}
	return strokeX, strokeY, true, nil
}

// classifyNativeRoundedFrame checks whether an undashed, exclusively stroked
// path forms one closed axis-aligned rounded rectangular frame (such as a CSS
// border-radius card, banner, button, or pill) with effective stroke <= 1 pt
// on both axes, longer side >= 24 pt, at least one pair of opposite straight
// sides >= 1 pt, and convex quarter-ellipse corner arcs. When accepted,
// rule.boxes holds tight perimeter strips hugging only the straight edges and
// curved corners, never the hollow interior.
func classifyNativeRoundedFrame(instance pdfium.Pdfium, object references.FPDF_PAGEOBJECT, rule nativeRule) (nativePathCandidate, error) {
	if max(rule.bounds[2]-rule.bounds[0], rule.bounds[3]-rule.bounds[1]) < minNativeFrameSpan {
		return nativePathCandidate{}, nil
	}
	matrix, err := instance.FPDFPageObj_GetMatrix(&requests.FPDFPageObj_GetMatrix{PageObject: object})
	if err != nil {
		return nativePathCandidate{}, fmt.Errorf("read native path matrix: %w", err)
	}
	strokeX, strokeY, ok, err := nativeFrameStrokeWidths(instance, object, matrix.Matrix)
	if err != nil || !ok {
		return nativePathCandidate{}, err
	}
	segs, ok, err := nativeClosedCurvedPath(instance, object, matrix.Matrix)
	if err != nil || !ok {
		return nativePathCandidate{}, err
	}
	boxes, ok, err := nativeRoundedFrameBoxes(segs, strokeX, strokeY)
	if err != nil || !ok {
		return nativePathCandidate{}, err
	}
	rule.boxes = boxes
	return nativePathCandidate{kind: nativePathRule, rule: rule}, nil
}

func nativeClosedCurvedPath(instance pdfium.Pdfium, object references.FPDF_PAGEOBJECT, m structs.FPDF_FS_MATRIX) ([]nativePathSeg, bool, error) {
	count, err := instance.FPDFPath_CountSegments(&requests.FPDFPath_CountSegments{PageObject: object})
	if err != nil {
		return nil, false, fmt.Errorf("count native path segments: %w", err)
	}
	if count.Count < 4 || count.Count > maxNativeRoundedFrameSegments {
		return nil, false, nil
	}
	readSeg := func(index int) (enums.FPDF_SEGMENT, nativePagePoint, bool, error) {
		seg, err := instance.FPDFPath_GetPathSegment(&requests.FPDFPath_GetPathSegment{PageObject: object, Index: index})
		if err != nil {
			return 0, nativePagePoint{}, false, fmt.Errorf("read native path segment: %w", err)
		}
		kind, err := instance.FPDFPathSegment_GetType(&requests.FPDFPathSegment_GetType{PathSegment: seg.PathSegment})
		if err != nil {
			return 0, nativePagePoint{}, false, fmt.Errorf("read native path segment type: %w", err)
		}
		closed, err := instance.FPDFPathSegment_GetClose(&requests.FPDFPathSegment_GetClose{PathSegment: seg.PathSegment})
		if err != nil {
			return 0, nativePagePoint{}, false, fmt.Errorf("read native path segment close: %w", err)
		}
		pt, err := instance.FPDFPathSegment_GetPoint(&requests.FPDFPathSegment_GetPoint{PathSegment: seg.PathSegment})
		if err != nil {
			return 0, nativePagePoint{}, false, fmt.Errorf("read native path point: %w", err)
		}
		px := float64(m.A)*float64(pt.X) + float64(m.C)*float64(pt.Y) + float64(m.E)
		py := float64(m.B)*float64(pt.X) + float64(m.D)*float64(pt.Y) + float64(m.F)
		return kind.Type, nativePagePoint{x: px, y: py}, closed.IsClose, nil
	}
	isFinitePoint := func(p nativePagePoint) bool {
		return !math.IsNaN(p.x) && !math.IsInf(p.x, 0) && !math.IsNaN(p.y) && !math.IsInf(p.y, 0)
	}
	firstKind, start, firstClosed, err := readSeg(0)
	if err != nil {
		return nil, false, err
	}
	if firstKind != enums.FPDF_SEGMENT_MOVETO || firstClosed || !isFinitePoint(start) {
		return nil, false, nil
	}
	cur := start
	lastClosed := false
	hasCubic := false
	segs := make([]nativePathSeg, 0, count.Count)
	for i := 1; i < count.Count; {
		kind, p1, closed, err := readSeg(i)
		if err != nil {
			return nil, false, err
		}
		if !isFinitePoint(p1) {
			return nil, false, nil
		}
		switch kind {
		case enums.FPDF_SEGMENT_LINETO:
			if i < count.Count-1 {
				if closed {
					return nil, false, nil
				}
			} else {
				lastClosed = closed
			}
			if math.Hypot(p1.x-cur.x, p1.y-cur.y) > roundedFrameDegenerateTol {
				segs = append(segs, nativePathSeg{p0: cur, p3: p1})
			}
			cur = p1
			i++
		case enums.FPDF_SEGMENT_BEZIERTO:
			if closed || i+2 >= count.Count {
				return nil, false, nil
			}
			k2, p2, c2, err := readSeg(i + 1)
			if err != nil {
				return nil, false, err
			}
			if k2 != enums.FPDF_SEGMENT_BEZIERTO || c2 || !isFinitePoint(p2) {
				return nil, false, nil
			}
			k3, p3, c3, err := readSeg(i + 2)
			if err != nil {
				return nil, false, err
			}
			if k3 != enums.FPDF_SEGMENT_BEZIERTO || !isFinitePoint(p3) {
				return nil, false, nil
			}
			if i+2 < count.Count-1 {
				if c3 {
					return nil, false, nil
				}
			} else {
				lastClosed = c3
			}
			segs = append(segs, nativePathSeg{cubic: true, p0: cur, c1: p1, c2: p2, p3: p3})
			hasCubic = true
			cur = p3
			i += 3
		default:
			return nil, false, nil
		}
	}
	if !hasCubic || len(segs) < 4 {
		return nil, false, nil
	}
	distEnd := math.Hypot(cur.x-start.x, cur.y-start.y)
	if !lastClosed && distEnd > roundedFrameEdgeTol {
		return nil, false, nil
	}
	if distEnd > roundedFrameEdgeTol {
		segs = append(segs, nativePathSeg{p0: cur, p3: start})
	} else {
		segs[len(segs)-1].p3 = start
	}
	return segs, true, nil
}

func nativeRoundedFrameBoxes(segs []nativePathSeg, strokeX, strokeY float64) ([][4]int64, bool, error) {
	minX, maxX := segs[0].p0.x, segs[0].p0.x
	minY, maxY := segs[0].p0.y, segs[0].p0.y
	include := func(p nativePagePoint) {
		minX, maxX = min(minX, p.x), max(maxX, p.x)
		minY, maxY = min(minY, p.y), max(maxY, p.y)
	}
	for _, s := range segs {
		include(s.p0)
		include(s.p3)
		if s.cubic {
			include(s.c1)
			include(s.c2)
		}
	}
	width, height := maxX-minX, maxY-minY
	if width < roundedFrameMinSideLen || height < roundedFrameMinSideLen {
		return nil, false, nil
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

	// Sides in CCW order: 0=Bottom (y=minY, +x), 1=Right (x=maxX, +y),
	// 2=Top (y=maxY, -x), 3=Left (x=minX, -y).
	onSide := func(p nativePagePoint, side int) bool {
		switch side {
		case 0:
			return math.Abs(p.y-minY) <= roundedFrameEdgeTol
		case 1:
			return math.Abs(p.x-maxX) <= roundedFrameEdgeTol
		case 2:
			return math.Abs(p.y-maxY) <= roundedFrameEdgeTol
		case 3:
			return math.Abs(p.x-minX) <= roundedFrameEdgeTol
		default:
			return false
		}
	}
	lineSide := func(s nativePathSeg) (int, int, bool) {
		if s.cubic {
			return -1, 0, false
		}
		for side := range 4 {
			if !onSide(s.p0, side) || !onSide(s.p3, side) {
				continue
			}
			var delta float64
			switch side {
			case 0:
				delta = s.p3.x - s.p0.x
			case 1:
				delta = s.p3.y - s.p0.y
			case 2:
				delta = s.p0.x - s.p3.x
			case 3:
				delta = s.p0.y - s.p3.y
			}
			if math.Abs(delta) <= roundedFrameEdgeTol {
				return -1, 0, false
			}
			if delta > 0 {
				return side, 1, true
			}
			return side, -1, true
		}
		return -1, 0, false
	}

	// Find a straight side segment whose predecessor does not lie on the same
	// side, and rotate the closed ring to start there.
	startIdx := -1
	startSide := -1
	dir := 0
	for i, s := range segs {
		side, sdir, ok := lineSide(s)
		if !ok {
			if !s.cubic {
				return nil, false, nil
			}
			continue
		}
		prev := segs[(i-1+len(segs))%len(segs)]
		if prevSide, _, prevOK := lineSide(prev); prevOK && prevSide == side {
			continue
		}
		startIdx, startSide, dir = i, side, sdir
		break
	}
	if startIdx < 0 {
		return nil, false, nil
	}
	ring := make([]nativePathSeg, len(segs))
	for i := range segs {
		ring[i] = segs[(startIdx+i)%len(segs)]
	}

	sideDist := func(p nativePagePoint, side int) float64 {
		switch side {
		case 0:
			return p.y - minY
		case 1:
			return maxX - p.x
		case 2:
			return maxY - p.y
		case 3:
			return p.x - minX
		default:
			return math.Inf(1)
		}
	}
	cornerPoint := func(sideA, sideB int) nativePagePoint {
		var pt nativePagePoint
		for _, s := range [2]int{sideA, sideB} {
			switch s {
			case 0:
				pt.y = minY
			case 1:
				pt.x = maxX
			case 2:
				pt.y = maxY
			case 3:
				pt.x = minX
			}
		}
		return pt
	}

	var sideLen [4]float64
	idx := 0
	curPt := ring[0].p0
	for step := range 4 {
		curSide := (startSide + step*dir + 4) % 4
		nextSide := (curSide + dir + 4) % 4
		for idx < len(ring) && !ring[idx].cubic {
			s := ring[idx]
			side, sdir, ok := lineSide(s)
			if !ok || side != curSide || sdir != dir {
				break
			}
			sideLen[curSide] += math.Hypot(s.p3.x-s.p0.x, s.p3.y-s.p0.y)
			curPt = s.p3
			idx++
		}
		corner := cornerPoint(curSide, nextSide)
		if idx == len(ring) || !ring[idx].cubic {
			if math.Hypot(curPt.x-corner.x, curPt.y-corner.y) > roundedFrameEdgeTol {
				return nil, false, nil
			}
			continue
		}
		arcStart := idx
		reached := false
		for idx < len(ring) && ring[idx].cubic {
			s := ring[idx]
			idx++
			curPt = s.p3
			if onSide(s.p3, nextSide) {
				// Keep consuming if a subsequent cubic continues strictly
				// closer to nextSide (finely subdivided corner arcs); stop
				// immediately when the next cubic moves away (pill equator).
				if idx < len(ring) && ring[idx].cubic && sideDist(ring[idx].p3, nextSide) < sideDist(s.p3, nextSide)-1e-6 {
					continue
				}
				reached = true
				break
			}
		}
		if !reached {
			return nil, false, nil
		}
		if !validateRoundedCornerArc(ring[arcStart:idx], curSide, nextSide, corner, width, height) {
			return nil, false, nil
		}
	}
	if idx != len(ring) || math.Hypot(curPt.x-ring[0].p0.x, curPt.y-ring[0].p0.y) > roundedFrameEdgeTol {
		return nil, false, nil
	}
	hasOppositeStraight := (sideLen[0] >= roundedFrameMinSideLen && sideLen[2] >= roundedFrameMinSideLen) ||
		(sideLen[1] >= roundedFrameMinSideLen && sideLen[3] >= roundedFrameMinSideLen)
	if !hasOppositeStraight {
		return nil, false, nil
	}

	padX := max(int64(math.Ceil(strokeX*5000)), minNativeFrameHalfPad)
	padY := max(int64(math.Ceil(strokeY*5000)), minNativeFrameHalfPad)
	boxes := make([][4]int64, 0, len(ring))
	appendBox := func(a, b nativePagePoint) error {
		x0, err := quantizePoint(min(a.x, b.x))
		if err != nil {
			return err
		}
		y0, err := quantizePoint(min(a.y, b.y))
		if err != nil {
			return err
		}
		x1, err := quantizePoint(max(a.x, b.x))
		if err != nil {
			return err
		}
		y1, err := quantizePoint(max(a.y, b.y))
		if err != nil {
			return err
		}
		boxes = append(boxes, [4]int64{x0 - padX, y0 - padY, x1 + padX, y1 + padY})
		return nil
	}
	for _, s := range ring {
		if !s.cubic {
			if err := appendBox(s.p0, s.p3); err != nil {
				return nil, false, err
			}
			continue
		}
		span := max(math.Abs(s.p3.x-s.p0.x), math.Abs(s.p3.y-s.p0.y))
		steps := min(max(int(math.Ceil(span/roundedFrameBoxStepPt)), 1), maxRoundedFrameArcSubsteps)
		prev := s.p0
		for k := 1; k <= steps; k++ {
			next := evalCubic(s.p0, s.c1, s.c2, s.p3, float64(k)/float64(steps))
			if err := appendBox(prev, next); err != nil {
				return nil, false, err
			}
			prev = next
		}
	}
	return boxes, true, nil
}

func validateRoundedCornerArc(arc []nativePathSeg, fromSide, _ int, corner nativePagePoint, frameWidth, frameHeight float64) bool {
	startPt := arc[0].p0
	endPt := arc[len(arc)-1].p3
	rx := math.Abs(endPt.x - startPt.x)
	ry := math.Abs(endPt.y - startPt.y)
	if rx < roundedFrameMinRadius || ry < roundedFrameMinRadius {
		return false
	}
	if rx > frameWidth/2+roundedFrameEdgeTol || ry > frameHeight/2+roundedFrameEdgeTol {
		return false
	}
	var cx, cy float64
	if fromSide == 1 || fromSide == 3 {
		// Vertical -> horizontal: start lies on x=corner.x, end lies on y=corner.y.
		cx, cy = endPt.x, startPt.y
	} else {
		// Horizontal -> vertical: start lies on y=corner.y, end lies on x=corner.x.
		cx, cy = startPt.x, endPt.y
	}
	signOf := func(v float64) float64 {
		if v < 0 {
			return -1
		}
		return 1
	}
	sx := signOf(endPt.x - startPt.x)
	sy := signOf(endPt.y - startPt.y)
	qx := signOf(corner.x - cx)
	qy := signOf(corner.y - cy)
	quadMinX, quadMaxX := min(startPt.x, endPt.x)-roundedFrameEdgeTol, max(startPt.x, endPt.x)+roundedFrameEdgeTol
	quadMinY, quadMaxY := min(startPt.y, endPt.y)-roundedFrameEdgeTol, max(startPt.y, endPt.y)+roundedFrameEdgeTol
	inQuad := func(p nativePagePoint) bool {
		return p.x >= quadMinX && p.x <= quadMaxX && p.y >= quadMinY && p.y <= quadMaxY
	}
	for _, s := range arc {
		if !inQuad(s.p0) || !inQuad(s.c1) || !inQuad(s.c2) || !inQuad(s.p3) {
			return false
		}
		// Control polygon must advance monotonically along both corner axes.
		pts := [4]nativePagePoint{s.p0, s.c1, s.c2, s.p3}
		for k := range 3 {
			if (pts[k+1].x-pts[k].x)*sx < -roundedFrameEdgeTol ||
				(pts[k+1].y-pts[k].y)*sy < -roundedFrameEdgeTol {
				return false
			}
		}
		for _, t := range [5]float64{0, 0.25, 0.5, 0.75, 1} {
			p := evalCubic(s.p0, s.c1, s.c2, s.p3, t)
			if (p.x-cx)*qx < -roundedFrameEdgeTol || (p.y-cy)*qy < -roundedFrameEdgeTol {
				return false
			}
			r := math.Hypot((p.x-cx)/rx, (p.y-cy)/ry)
			if math.IsNaN(r) || math.Abs(r-1.0) > roundedFrameRadialTol {
				return false
			}
		}
	}
	return true
}

func evalCubic(p0, c1, c2, p3 nativePagePoint, t float64) nativePagePoint {
	u := 1 - t
	u2, t2 := u*u, t*t
	u3, t3 := u2*u, t2*t
	return nativePagePoint{
		x: u3*p0.x + 3*u2*t*c1.x + 3*u*t2*c2.x + t3*p3.x,
		y: u3*p0.y + 3*u2*t*c1.y + 3*u*t2*c2.y + t3*p3.y,
	}
}
