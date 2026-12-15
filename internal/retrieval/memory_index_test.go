package retrieval

import (
	"context"
	"errors"
	"slices"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/vectorindex"
)

// memoryIndex is an exact in-memory SemanticIndex over one vector set, so
// retrieval tests control the neighbor order without a vault. The store's
// own tests cover the Kit-backed view.
type memoryIndex struct {
	space, generation, metric string
	rows                      []vectorindex.RowIdentity
	vectors                   [][]float32
	// searchLimits records the limit of every whole-space search.
	searchLimits []int
	// maxSearch caps the limit Search accepts; zero means no cap.
	maxSearch int
}

func newMemoryIndex(space, generation string, set document.VectorSetV1) *memoryIndex {
	_, setID, err := document.EncodeVectorSetV1(set)
	if err != nil {
		panic(err)
	}
	index := &memoryIndex{space: space, generation: generation, metric: set.Metric}
	for i, key := range set.InputKeys {
		index.rows = append(index.rows, vectorindex.RowIdentity{SetID: setID, InputKey: key, InputChecksum: set.InputChecksums[i]})
		index.vectors = append(index.vectors, set.Vectors[i])
	}
	return index
}

func (index *memoryIndex) VectorSpaceID() string { return index.space }
func (index *memoryIndex) GenerationID() string  { return index.generation }
func (index *memoryIndex) Metric() string        { return index.metric }
func (index *memoryIndex) RowCount() int         { return len(index.rows) }
func (index *memoryIndex) SearchLimit() int      { return index.maxSearch }

func (index *memoryIndex) score(query []float32, row int) vectorindex.Neighbor {
	neighbor := vectorindex.Neighbor{RowIdentity: index.rows[row]}
	vector := index.vectors[row]
	switch index.metric {
	case document.VectorMetricL2:
		neighbor.Distance = vectorindex.Euclidean(query, vector)
	case document.VectorMetricDotProduct:
		for i := range query {
			neighbor.Score += float64(query[i]) * float64(vector[i])
		}
	default:
		neighbor.Score = vectorindex.Cosine(query, vector)
	}
	return neighbor
}

func (index *memoryIndex) Search(_ context.Context, query []float32, limit int) ([]vectorindex.Neighbor, error) {
	index.searchLimits = append(index.searchLimits, limit)
	if index.maxSearch > 0 && limit > index.maxSearch {
		return nil, errors.New("vector index search limit exceeds the index's cap")
	}
	neighbors := make([]vectorindex.Neighbor, len(index.rows))
	for row := range index.rows {
		neighbors[row] = index.score(query, row)
	}
	vectorindex.SortNeighbors(index.metric, neighbors)
	return neighbors[:min(limit, len(neighbors))], nil
}

func (index *memoryIndex) position(identity vectorindex.RowIdentity) (int, error) {
	row := slices.Index(index.rows, identity)
	if row < 0 {
		return 0, errors.New("vector index selected row is absent from generation")
	}
	return row, nil
}

func (index *memoryIndex) SearchRows(_ context.Context, query []float32, rows []vectorindex.RowIdentity) ([]vectorindex.Neighbor, error) {
	neighbors := make([]vectorindex.Neighbor, 0, len(rows))
	for _, identity := range rows {
		row, err := index.position(identity)
		if err != nil {
			return nil, err
		}
		neighbors = append(neighbors, index.score(query, row))
	}
	vectorindex.SortNeighbors(index.metric, neighbors)
	return neighbors, nil
}

func (index *memoryIndex) SearchSimilarRows(ctx context.Context, sources, candidates []vectorindex.RowIdentity) ([]vectorindex.Neighbor, error) {
	if len(candidates) > 0 && len(sources) > vectorindex.MaxSimilarScoringPairs/len(candidates) {
		return nil, vectorindex.ErrSimilarSearchScoringBudgetExceeded
	}
	best := make(map[vectorindex.RowIdentity]vectorindex.Neighbor, len(candidates))
	for _, source := range slices.SortedFunc(slices.Values(sources), vectorindex.CompareIdentity) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		sourceRow, err := index.position(source)
		if err != nil {
			return nil, err
		}
		for _, candidate := range candidates {
			row, err := index.position(candidate)
			if err != nil {
				return nil, err
			}
			scored := index.score(index.vectors[sourceRow], row)
			scored.SourceRow = source
			if prior, seen := best[candidate]; !seen || vectorindex.Better(index.metric, scored, prior) {
				best[candidate] = scored
			}
		}
	}
	neighbors := make([]vectorindex.Neighbor, 0, len(best))
	for _, neighbor := range best {
		neighbors = append(neighbors, neighbor)
	}
	vectorindex.SortNeighbors(index.metric, neighbors)
	return neighbors, nil
}
