package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"

	"go.kenn.io/kit/vector"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/vectorindex"
)

// VectorIndexView reads one generation of a vector space. Hits map back to
// logical rows through the vector set's catalog rows, so a view never returns
// a row whose identity the catalog no longer records.
type VectorIndexView struct {
	store        *Store
	backend      *vectorStore
	generationID string
	space        EmbeddingVectorSpaceRecord
	metric       vector.Metric
	rowCount     int
}

// OpenVectorIndexView reads a published generation. The caller holds a reader
// lease, or accepts that the rows may change while it reads them.
func (s *Store) OpenVectorIndexView(ctx context.Context, generation VectorIndexGenerationRecord) (*VectorIndexView, error) {
	return s.openVectorIndexView(ctx, s.db, generation.VectorSpaceID, generation.ID, generation.RowCount)
}

func (s *Store) openVectorIndexView(ctx context.Context, q metadataQuerier, spaceID, generationID string, rowCount int) (*VectorIndexView, error) {
	backend, err := s.vectorStore(ctx)
	if err != nil {
		return nil, err
	}
	space, err := loadVectorSpaceTx(ctx, q, spaceID)
	if err != nil {
		return nil, err
	}
	metric, err := vectorStoreMetric(space.Metric)
	if err != nil {
		return nil, err
	}
	return &VectorIndexView{store: s, backend: backend, generationID: generationID, space: space,
		metric: metric, rowCount: rowCount}, nil
}

func (v *VectorIndexView) VectorSpaceID() string { return v.space.ID }

func (v *VectorIndexView) GenerationID() string { return v.generationID }

// RowCount is the number of rows the generation held when it was published.
func (v *VectorIndexView) RowCount() int { return v.rowCount }

// Metric is the vector space's metric, as document.VectorMetric* names it.
func (v *VectorIndexView) Metric() string { return v.space.Metric }

// ExactVectors reports whether RowVectors returns the stored float32 values.
// pgvector stores half-precision values, so PostgreSQL views do not.
func (v *VectorIndexView) ExactVectors() bool { return v.backend.pg == nil }

func (v *VectorIndexView) validateQuery(query []float32) error {
	return vectorindex.ValidateQuery(v.space.Metric, v.space.Normalization, v.space.Dimensions, query)
}

// SearchLimit is the largest limit Search accepts, or zero when it has no
// limit. sqlite-vec answers at most 4096 neighbors per KNN query.
func (v *VectorIndexView) SearchLimit() int {
	if v.backend.pg != nil {
		return 0
	}
	return sqliteVectorSearchLimit
}

// Search returns the limit best rows of the whole generation, best first.
func (v *VectorIndexView) Search(ctx context.Context, query []float32, limit int) ([]vectorindex.Neighbor, error) {
	if err := v.validateQuery(query); err != nil {
		return nil, fmt.Errorf("vector index query: %w", err)
	}
	if limit < 1 || v.SearchLimit() > 0 && limit > v.SearchLimit() {
		return nil, fmt.Errorf("vector index search limit %d is outside 1..%d", limit, v.SearchLimit())
	}
	// The stores order equal distances arbitrarily. Fetch past the limit until
	// the last hit ranks strictly below the cutoff, so every row tied at the
	// cutoff is present and the identity order decides which ones fit. At
	// SQLite's search limit no wider fetch exists; ties there stay arbitrary.
	fetch := limit + 1
	for {
		if v.SearchLimit() > 0 {
			fetch = min(fetch, v.SearchLimit())
		}
		hits, err := v.backend.search(ctx, v.store.db, v.generationID, v.metric, query, nil, fetch)
		if err != nil {
			return nil, err
		}
		neighbors, err := v.neighbors(ctx, hits, nil)
		if err != nil {
			return nil, err
		}
		vectorindex.SortNeighbors(v.space.Metric, neighbors)
		if len(neighbors) <= limit {
			return neighbors, nil
		}
		last := neighbors[len(neighbors)-1]
		if len(hits) < fetch || fetch == v.SearchLimit() || vectorindex.Better(v.space.Metric, neighbors[limit-1], last) {
			return neighbors[:limit], nil
		}
		fetch *= 2
	}
}

// SearchRows scores exactly the supplied rows and returns all of them, best
// first. Every row must be indexed in this generation.
func (v *VectorIndexView) SearchRows(ctx context.Context, query []float32, rows []vectorindex.RowIdentity) ([]vectorindex.Neighbor, error) {
	if err := v.validateQuery(query); err != nil {
		return nil, fmt.Errorf("vector index query: %w", err)
	}
	if len(rows) == 0 {
		return nil, nil
	}
	selected, err := uniqueRowIdentities(rows, "selected")
	if err != nil {
		return nil, err
	}
	neighbors, err := v.searchSelected(ctx, query, selected)
	if err != nil {
		return nil, err
	}
	vectorindex.SortNeighbors(v.space.Metric, neighbors)
	return neighbors, nil
}

// searchSelected scores query against every selected row in one filtered
// query over the rows' vector sets.
func (v *VectorIndexView) searchSelected(ctx context.Context, query []float32, selected map[vectorindex.RowIdentity]struct{}) ([]vectorindex.Neighbor, error) {
	located, sets, rowsInSets, err := v.locateRows(ctx, slices.Collect(maps.Keys(selected)))
	if err != nil {
		return nil, err
	}
	if len(located) != len(selected) {
		return nil, errors.New("vector index selected row is absent from generation")
	}
	hits, err := v.backend.search(ctx, v.store.db, v.generationID, v.metric, query, sets, rowsInSets)
	if err != nil {
		return nil, err
	}
	neighbors, err := v.neighbors(ctx, hits, selected)
	if err != nil {
		return nil, err
	}
	if len(neighbors) != len(selected) {
		return nil, errors.New("vector index selected row is absent from generation")
	}
	return neighbors, nil
}

// SearchSimilarRows scores every candidate row against every source row and
// keeps each candidate's best score. Equal scores keep the lowest source row.
func (v *VectorIndexView) SearchSimilarRows(ctx context.Context, sources, candidates []vectorindex.RowIdentity) ([]vectorindex.Neighbor, error) {
	if len(sources) == 0 {
		return nil, errors.New("vector index source rows are required")
	}
	if _, err := uniqueRowIdentities(sources, "source"); err != nil {
		return nil, err
	}
	selected, err := uniqueRowIdentities(candidates, "selected")
	if err != nil {
		return nil, err
	}
	if len(selected) > 0 && len(sources) > vectorindex.MaxSimilarScoringPairs/len(selected) {
		return nil, vectorindex.ErrSimilarSearchScoringBudgetExceeded
	}
	vectors, err := v.RowVectors(ctx, sources)
	if err != nil {
		return nil, err
	}
	if len(vectors) != len(sources) {
		return nil, errors.New("vector index source row is absent from generation")
	}
	if len(selected) == 0 {
		return []vectorindex.Neighbor{}, nil
	}
	ordered := slices.SortedFunc(slices.Values(sources), vectorindex.CompareIdentity)
	best := make(map[vectorindex.RowIdentity]vectorindex.Neighbor, len(selected))
	for _, source := range ordered {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		scored, err := v.searchSelected(ctx, vectors[source], selected)
		if err != nil {
			return nil, err
		}
		for _, candidate := range scored {
			candidate.SourceRow = source
			// Sources run in identity order, so an equal score keeps the
			// lower source row.
			if prior, seen := best[candidate.RowIdentity]; !seen || vectorindex.Better(v.space.Metric, candidate, prior) {
				best[candidate.RowIdentity] = candidate
			}
		}
	}
	neighbors := slices.Collect(maps.Values(best))
	vectorindex.SortNeighbors(v.space.Metric, neighbors)
	return neighbors, ctx.Err()
}

// RowVectors returns the stored vectors of the rows this generation indexes.
// Rows it does not index are absent from the result. On PostgreSQL the values
// are half precision; unit-length spaces are renormalized after reading.
func (v *VectorIndexView) RowVectors(ctx context.Context, rows []vectorindex.RowIdentity) (map[vectorindex.RowIdentity][]float32, error) {
	located, _, _, err := v.locateRows(ctx, rows)
	if err != nil || len(located) == 0 {
		return map[vectorindex.RowIdentity][]float32{}, err
	}
	keys := make([]int64, 0, len(located))
	for _, at := range located {
		keys = append(keys, at.setKey)
	}
	keys = uniqueSorted(keys)
	stored, err := v.backend.setVectors(ctx, v.store.db, v.generationID, keys)
	if err != nil {
		return nil, err
	}
	result := make(map[vectorindex.RowIdentity][]float32, len(located))
	for identity, at := range located {
		set := stored[at.setKey]
		if at.row >= len(set) {
			continue
		}
		row := set[at.row]
		if v.backend.pg != nil && v.space.Normalization == document.VectorNormalizationUnitLength {
			row = unitLength(row)
		}
		result[identity] = row
	}
	return result, nil
}

func unitLength(row []float32) []float32 {
	norm := 0.0
	for _, value := range row {
		norm += float64(value) * float64(value)
	}
	if norm == 0 {
		return row
	}
	norm = math.Sqrt(norm)
	out := make([]float32, len(row))
	for i, value := range row {
		out[i] = float32(float64(value) / norm)
	}
	return out
}

// vectorRowLocation is where a logical row lives in Kit: the vector set's
// document key and the row's position, which is Kit's chunk index.
type vectorRowLocation struct {
	setKey int64
	row    int
}

// locateRows finds the indexed rows among identities. It also returns the
// keys of the vector sets holding them and how many rows those sets hold in
// total, which bounds an exact search over the sets.
func (v *VectorIndexView) locateRows(ctx context.Context, identities []vectorindex.RowIdentity) (map[vectorindex.RowIdentity]vectorRowLocation, []int64, int, error) {
	wanted := make(map[vectorindex.RowIdentity]struct{}, len(identities))
	var setIDs []string
	for _, identity := range identities {
		wanted[identity] = struct{}{}
		setIDs = append(setIDs, identity.SetID)
	}
	setIDs = uniqueSorted(setIDs)
	located := make(map[vectorindex.RowIdentity]vectorRowLocation, len(identities))
	var indexedSets []int64
	total := 0
	err := queryInChunks(ctx, v.store.db, `SELECT d.set_key, d.vector_set_id, r.row_order, r.input_id, r.checksum
		FROM vector_index_sets d JOIN embedding_vector_rows r ON r.vector_set_id=d.vector_set_id
		WHERE d.vector_space_id=$1 AND d.vector_set_id IN (`, setIDs, func(rows *sql.Rows) error {
		var at vectorRowLocation
		var identity vectorindex.RowIdentity
		if err := rows.Scan(&at.setKey, &identity.SetID, &at.row, &identity.InputKey, &identity.InputChecksum); err != nil {
			return err
		}
		total++
		if len(indexedSets) == 0 || indexedSets[len(indexedSets)-1] != at.setKey {
			indexedSets = append(indexedSets, at.setKey)
		}
		if _, ok := wanted[identity]; ok {
			located[identity] = at
		}
		return nil
	}, v.space.ID)
	return located, uniqueSorted(indexedSets), total, err
}

// neighbors maps Kit hits to logical rows. With selected set, hits outside
// it are dropped.
func (v *VectorIndexView) neighbors(ctx context.Context, hits []vector.Hit[int64], selected map[vectorindex.RowIdentity]struct{}) ([]vectorindex.Neighbor, error) {
	if len(hits) == 0 {
		return []vectorindex.Neighbor{}, nil
	}
	keys := make([]int64, 0, len(hits))
	for _, hit := range hits {
		keys = append(keys, hit.Doc)
	}
	keys = uniqueSorted(keys)
	identities := make(map[vectorRowLocation]vectorindex.RowIdentity, len(hits))
	err := queryInChunks(ctx, v.store.db, `SELECT d.set_key, r.row_order, r.vector_set_id, r.input_id, r.checksum
		FROM vector_index_sets d JOIN embedding_vector_rows r ON r.vector_set_id=d.vector_set_id
		WHERE d.set_key IN (`, keys, func(rows *sql.Rows) error {
		var at vectorRowLocation
		var identity vectorindex.RowIdentity
		if err := rows.Scan(&at.setKey, &at.row, &identity.SetID, &identity.InputKey, &identity.InputChecksum); err != nil {
			return err
		}
		identities[at] = identity
		return nil
	})
	if err != nil {
		return nil, err
	}
	neighbors := make([]vectorindex.Neighbor, 0, len(hits))
	for _, hit := range hits {
		identity, ok := identities[vectorRowLocation{setKey: hit.Doc, row: hit.ChunkIndex}]
		if !ok {
			return nil, fmt.Errorf("vector index row %d of set %d has no catalog row", hit.ChunkIndex, hit.Doc)
		}
		if selected != nil {
			if _, ok := selected[identity]; !ok {
				continue
			}
		}
		neighbor := vectorindex.Neighbor{RowIdentity: identity, Score: float64(hit.Score)}
		if v.space.Metric == document.VectorMetricL2 {
			neighbor.Score, neighbor.Distance = 0, -float64(hit.Score)
		}
		neighbors = append(neighbors, neighbor)
	}
	return neighbors, nil
}

func uniqueRowIdentities(rows []vectorindex.RowIdentity, role string) (map[vectorindex.RowIdentity]struct{}, error) {
	unique := make(map[vectorindex.RowIdentity]struct{}, len(rows))
	for _, row := range rows {
		if _, duplicate := unique[row]; duplicate {
			return nil, fmt.Errorf("vector index %s rows contain a duplicate identity", role)
		}
		unique[row] = struct{}{}
	}
	return unique, nil
}
