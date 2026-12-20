// Package vectorindex holds the row identities, ordering, and vector math that
// vector-index readers share. The store keeps the index itself in Kit's
// vector stores.
package vectorindex

import (
	"errors"
	"math"
	"slices"
	"strings"

	"go.kenn.io/docbank/document"
)

// RowIdentity names one logical vector row: a row of a canonical vector set,
// identified by its input key and the checksum of that input.
type RowIdentity struct {
	SetID         string
	InputKey      string
	InputChecksum string
}

// Neighbor identifies a logical row without exposing its vector payload.
// Score is populated for cosine and dot product; Distance is populated for L2.
type Neighbor struct {
	RowIdentity

	SourceRow RowIdentity

	Score    float64
	Distance float64
}

// ErrSimilarSearchScoringBudgetExceeded reports a similar search whose
// source rows times candidate rows exceed MaxSimilarScoringPairs.
var ErrSimilarSearchScoringBudgetExceeded = errors.New("similar search scoring budget exceeded")

// MaxSimilarScoringPairs bounds the source-by-candidate work of one similar
// search.
const MaxSimilarScoringPairs = 1_000_000

// ValidateQuery checks that a query vector can be scored in a vector space.
func ValidateQuery(metric, normalization string, dimension int, query []float32) error {
	if len(query) != dimension {
		return errors.New("vector index query dimension does not match generation")
	}
	if !document.IsValidVectorMetric(metric) ||
		normalization != document.VectorNormalizationNone && normalization != document.VectorNormalizationUnitLength {
		return errors.New("vector index metric or normalization is unsupported")
	}
	normSquared := 0.0
	for _, value := range query {
		if math.IsNaN(float64(value)) || math.IsInf(float64(value), 0) {
			return errors.New("vector index contains a non-finite scalar")
		}
		normSquared += float64(value) * float64(value)
	}
	if metric == document.VectorMetricCosine && normSquared == 0 {
		return errors.New("vector index cosine vectors must be non-zero")
	}
	if normalization == document.VectorNormalizationUnitLength && math.Abs(math.Sqrt(normSquared)-1) > 1e-4 {
		return errors.New("vector index unit-length vector does not match normalization contract")
	}
	return nil
}

// Better reports whether a ranks before b under metric, ignoring identity.
func Better(metric string, a, b Neighbor) bool {
	if metric == document.VectorMetricL2 {
		return a.Distance < b.Distance
	}
	return a.Score > b.Score
}

// CompareNeighbors orders best first, then by row identity, so equal scores
// always come back in the same order.
func CompareNeighbors(metric string, a, b Neighbor) int {
	switch {
	case Better(metric, a, b):
		return -1
	case Better(metric, b, a):
		return 1
	}
	return CompareIdentity(a.RowIdentity, b.RowIdentity)
}

// SortNeighbors sorts neighbors with CompareNeighbors.
func SortNeighbors(metric string, neighbors []Neighbor) {
	slices.SortFunc(neighbors, func(a, b Neighbor) int { return CompareNeighbors(metric, a, b) })
}

// Cosine returns the cosine similarity of equal-length vectors.
// Both vectors must be finite and non-zero.
func Cosine(left, right []float32) float64 {
	dotProduct, leftNorm, rightNorm := 0.0, 0.0, 0.0
	for index := range left {
		leftValue, rightValue := float64(left[index]), float64(right[index])
		dotProduct += leftValue * rightValue
		leftNorm += leftValue * leftValue
		rightNorm += rightValue * rightValue
	}
	return dotProduct / (math.Sqrt(leftNorm) * math.Sqrt(rightNorm))
}

// Euclidean returns the distance between vectors in the same space.
func Euclidean(left, right []float32) float64 {
	if len(left) != len(right) || len(left) == 0 {
		return math.Inf(1)
	}
	squared := 0.0
	for index := range left {
		delta := float64(left[index]) - float64(right[index])
		squared += delta * delta
	}
	return math.Sqrt(squared)
}

// DotProduct returns the inner product of equal-length vectors.
func DotProduct(left, right []float32) float64 {
	sum := 0.0
	for index := range left {
		sum += float64(left[index]) * float64(right[index])
	}
	return sum
}

// CompareIdentity orders rows by vector set, input key, and input checksum.
func CompareIdentity(left, right RowIdentity) int {
	if comparison := strings.Compare(left.SetID, right.SetID); comparison != 0 {
		return comparison
	}
	if comparison := strings.Compare(left.InputKey, right.InputKey); comparison != 0 {
		return comparison
	}
	return strings.Compare(left.InputChecksum, right.InputChecksum)
}

// UnitCentroid returns the normalized sum of vectors from one vector space.
func UnitCentroid(vectors [][]float32) []float32 {
	if len(vectors) == 0 {
		return nil
	}
	sum := make([]float64, len(vectors[0]))
	for _, v := range vectors {
		for i, x := range v {
			sum[i] += float64(x)
		}
	}
	var norm float64
	for _, x := range sum {
		norm += x * x
	}
	if norm == 0 {
		return nil
	}
	norm = math.Sqrt(norm)
	result := make([]float32, len(sum))
	for i, x := range sum {
		result[i] = float32(x / norm)
	}
	return result
}
