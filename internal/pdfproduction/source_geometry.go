package pdfproduction

import (
	"math"

	"go.kenn.io/docbank/document"
)

// PDFium exposes binary32 page boxes. A frame coordinate q is the source
// decimal rounded to point/10000, so PDFium's value must be the binary32
// projection of some decimal that rounds to q. Projecting both ends of that
// rounding interval gives the exact accepted range without changing the frame
// or accepting a general epsilon. Producers such as LibreOffice write page
// sizes with more decimals than the frame keeps, so the projection of q itself
// is not enough. Large coordinates that lose more than one point/10000 unit
// refuse.
func nativeBoxMatches(actual, expected [4]int64) bool {
	for i, q := range expected {
		if q < -document.MaxPageInteger || q > document.MaxPageInteger {
			return false
		}
		p, err := quantizePoint(float64(float32(float64(q) / 10000)))
		if err != nil || p < -document.MaxPageInteger || p > document.MaxPageInteger || p-q < -1 || p-q > 1 {
			return false
		}
		low, lowErr := quantizePoint(float64(float32((float64(q) - 0.5) / 10000)))
		high, highErr := quantizePoint(float64(float32((float64(q) + 0.5) / 10000)))
		if lowErr != nil || highErr != nil || actual[i] < low || actual[i] > high {
			return false
		}
	}
	return true
}

// Source dimensions round forward into the frame's physical units. Reversing
// that rounding and applying a point epsilon rejects valid rounded frames.
// Output verification deliberately retains its separate writer contract.
func sourceDimensionMatches(points float64, physical int64) bool {
	units := math.Round(points * 10000 / 72)
	return points > 0 && units > 0 && units <= float64(document.MaxPageInteger) && units == float64(physical)
}
