package processingstore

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
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/vaultrecord"
	"go.kenn.io/docbank/internal/vectorindex"
)

// VectorIndexView reads one generation of a vector space. Hits map back to
// logical rows through the vector set's catalog rows, so a view never returns
// a row whose identity the catalog no longer records. When opened from a
// published record with a positive Revision, every read verifies that the
// generation's revision is unchanged and not reclaiming inside the same read
// snapshot, returning ErrVectorIndexSourceStale if an in-place update
// intervened.
type VectorIndexView struct {
	store            *Processing
	backend          *VectorStore
	generationID     string
	expectedRevision int64
	space            EmbeddingVectorSpaceRecord
	metric           vector.Metric
	rowCount         int
}

// OpenVectorIndexView reads a published generation. Readers opened from a
// leased or active generation record verify its mutation revision on every
// read snapshot.
func (s *Processing) OpenVectorIndexView(ctx context.Context, generation VectorIndexGenerationRecord) (*VectorIndexView, error) {
	return s.VectorIndexViewIn(ctx, s.DB, generation.VectorSpaceID, generation.ID, generation.RowCount, generation.Revision)
}

func (s *Processing) VectorIndexViewIn(ctx context.Context, q corestore.MetadataQuerier, spaceID, generationID string, rowCount int, expectedRevision int64) (*VectorIndexView, error) {
	backend, err := s.VectorStore(ctx)
	if err != nil {
		return nil, err
	}
	space, err := LoadVectorSpaceTx(ctx, q, spaceID)
	if err != nil {
		return nil, err
	}
	metric, err := vectorStoreMetric(space.Metric)
	if err != nil {
		return nil, err
	}
	return &VectorIndexView{store: s, backend: backend, generationID: generationID,
		expectedRevision: expectedRevision, space: space, metric: metric, rowCount: rowCount}, nil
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

func (v *VectorIndexView) checkGenerationLiveTx(ctx context.Context, q corestore.MetadataQuerier) (bool, error) {
	var revision, reclaiming int64
	err := q.QueryRowContext(ctx, `SELECT revision,reclaiming FROM vector_index_generations WHERE generation_id=$1`,
		v.generationID).Scan(&revision, &reclaiming)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && reclaiming != 0) {
		if v.expectedRevision > 0 {
			return false, ErrVectorIndexSourceStale
		}
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if v.expectedRevision > 0 && revision != v.expectedRevision {
		return false, ErrVectorIndexSourceStale
	}
	return true, nil
}

// SearchLimit is the largest limit Search accepts, or zero when it has no
// limit. sqlite-vec answers at most 4096 neighbors per KNN query.
func (v *VectorIndexView) SearchLimit() int {
	if v.backend.pg != nil {
		return 0
	}
	return SqliteVectorSearchLimit
}

// Search returns the limit best rows of the whole generation, best first.
func (v *VectorIndexView) Search(ctx context.Context, query []float32, limit int) ([]vectorindex.Neighbor, error) {
	if err := v.validateQuery(query); err != nil {
		return nil, fmt.Errorf("vector index query: %w", err)
	}
	if v.SearchLimit() > 0 {
		if limit < 1 || limit > v.SearchLimit() {
			return nil, fmt.Errorf("vector index search limit %d is outside 1..%d", limit, v.SearchLimit())
		}
	} else if limit < 1 {
		return nil, fmt.Errorf("vector index search limit %d must be at least 1", limit)
	}
	var result []vectorindex.Neighbor
	err := v.store.WithReadTx(ctx, func(tx *sql.Tx) error {
		live, err := v.checkGenerationLiveTx(ctx, tx)
		if err != nil {
			return err
		}
		if !live {
			return ErrVectorIndexSourceStale
		}
		// The stores order equal distances arbitrarily. Fetch past the limit
		// until the last hit ranks strictly below the cutoff, so every row
		// tied at the cutoff is present and identity order decides which ones
		// fit. When a SQLite tie spans at least SqliteVectorSearchLimit rows,
		// switch to an exact scan (BuildFilteredQuery) which has no 4,096 cap.
		fetch := limit + 1
		exact := false
		for {
			if v.SearchLimit() > 0 && !exact {
				fetch = min(fetch, v.SearchLimit())
			}
			hits, err := v.backend.search(ctx, tx, v.generationID, v.metric, query, nil, fetch, exact)
			if err != nil {
				return err
			}
			neighbors, err := v.neighborsTx(ctx, tx, hits, nil)
			if err != nil {
				return err
			}
			vectorindex.SortNeighbors(v.space.Metric, neighbors)
			clamped := v.SearchLimit() > 0 && !exact && fetch == v.SearchLimit()
			if len(neighbors) <= limit && (!clamped || len(hits) < fetch) {
				result = neighbors
				return nil
			}
			if len(neighbors) > limit {
				last := neighbors[len(neighbors)-1]
				if len(hits) < fetch || vectorindex.Better(v.space.Metric, neighbors[limit-1], last) {
					result = neighbors[:limit]
					return nil
				}
			}
			if clamped {
				exact = true
			}
			fetch *= 2
		}
	})
	return result, err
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
	var neighbors []vectorindex.Neighbor
	err = v.store.WithReadTx(ctx, func(tx *sql.Tx) error {
		live, err := v.checkGenerationLiveTx(ctx, tx)
		if err != nil {
			return err
		}
		if !live {
			return ErrVectorIndexSourceStale
		}
		neighbors, err = v.searchSelectedTx(ctx, tx, query, selected)
		return err
	})
	if err != nil {
		return nil, err
	}
	vectorindex.SortNeighbors(v.space.Metric, neighbors)
	return neighbors, nil
}

// searchSelectedTx scores query against every selected row inside tx.
func (v *VectorIndexView) searchSelectedTx(ctx context.Context, tx *sql.Tx, query []float32, selected map[vectorindex.RowIdentity]struct{}) ([]vectorindex.Neighbor, error) {
	located, err := v.locateRowsTx(ctx, tx, slices.Collect(maps.Keys(selected)))
	if err != nil {
		return nil, err
	}
	if len(located.rows) != len(selected) {
		return nil, errors.New("vector index selected row is absent from generation")
	}
	if v.backend.pg != nil {
		stored, err := v.backend.setVectors(ctx, tx, v.generationID, located.sets)
		if err != nil {
			return nil, err
		}
		return v.scoreStoredVectors(query, located, stored, selected)
	}
	return v.scoreLocatedTx(ctx, tx, query, located, selected)
}

func (v *VectorIndexView) scoreStoredVectors(query []float32, located locatedVectorRows,
	stored map[int64][][]float32, selected map[vectorindex.RowIdentity]struct{},
) ([]vectorindex.Neighbor, error) {
	neighbors := make([]vectorindex.Neighbor, 0, len(selected))
	for identity := range selected {
		at := located.rows[identity]
		set := stored[at.setKey]
		if at.row >= len(set) {
			if v.expectedRevision > 0 {
				return nil, ErrVectorIndexSourceStale
			}
			return nil, errors.New("vector index selected row is absent from generation")
		}
		neighbor, err := scoreVectorRow(v.space.Metric, identity, query, set[at.row])
		if err != nil {
			return nil, err
		}
		neighbors = append(neighbors, neighbor)
	}
	return neighbors, nil
}

func scoreVectorRow(metric string, identity vectorindex.RowIdentity, query, row []float32) (vectorindex.Neighbor, error) {
	if len(query) != len(row) {
		return vectorindex.Neighbor{}, errors.New("vector index row dimension does not match generation")
	}
	neighbor := vectorindex.Neighbor{RowIdentity: identity}
	switch metric {
	case document.VectorMetricCosine:
		score := vectorindex.Cosine(query, row)
		if math.IsNaN(score) || math.IsInf(score, 0) {
			return vectorindex.Neighbor{}, errors.New("vector index score is non-finite")
		}
		neighbor.Score = score
	case document.VectorMetricL2:
		distance := vectorindex.Euclidean(query, row)
		if math.IsNaN(distance) || math.IsInf(distance, 0) {
			return vectorindex.Neighbor{}, errors.New("vector index distance is non-finite")
		}
		neighbor.Distance = distance
	case document.VectorMetricDotProduct:
		score := vectorindex.DotProduct(query, row)
		if math.IsNaN(score) || math.IsInf(score, 0) {
			return vectorindex.Neighbor{}, errors.New("vector index score is non-finite")
		}
		neighbor.Score = score
	default:
		return vectorindex.Neighbor{}, fmt.Errorf("vector index metric %q is unsupported", metric)
	}
	return neighbor, nil
}

func (v *VectorIndexView) scoreLocatedTx(ctx context.Context, tx *sql.Tx, query []float32, located locatedVectorRows,
	selected map[vectorindex.RowIdentity]struct{},
) ([]vectorindex.Neighbor, error) {
	hits, err := v.backend.search(ctx, tx, v.generationID, v.metric, query, located.sets, located.rowsInSets, false)
	if err != nil {
		return nil, err
	}
	neighbors := make([]vectorindex.Neighbor, 0, len(selected))
	for _, hit := range hits {
		identity, ok := located.byLocation[vectorRowLocation{setKey: hit.Doc, row: hit.ChunkIndex}]
		if !ok {
			if v.expectedRevision > 0 {
				return nil, ErrVectorIndexSourceStale
			}
			return nil, fmt.Errorf("vector index row %d of set %d has no catalog row", hit.ChunkIndex, hit.Doc)
		}
		if _, wanted := selected[identity]; !wanted {
			continue
		}
		neighbor := vectorindex.Neighbor{RowIdentity: identity, Score: float64(hit.Score)}
		if v.space.Metric == document.VectorMetricL2 {
			neighbor.Score, neighbor.Distance = 0, -float64(hit.Score)
		}
		neighbors = append(neighbors, neighbor)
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
	var neighbors []vectorindex.Neighbor
	err = v.store.WithReadTx(ctx, func(tx *sql.Tx) error {
		live, err := v.checkGenerationLiveTx(ctx, tx)
		if err != nil {
			return err
		}
		if !live {
			return ErrVectorIndexSourceStale
		}
		vectors, err := v.rowVectorsTx(ctx, tx, sources)
		if err != nil {
			return err
		}
		if len(vectors) != len(sources) {
			return errors.New("vector index source row is absent from generation")
		}
		if len(selected) == 0 {
			neighbors = []vectorindex.Neighbor{}
			return nil
		}
		located, err := v.locateRowsTx(ctx, tx, slices.Collect(maps.Keys(selected)))
		if err != nil {
			return err
		}
		if len(located.rows) != len(selected) {
			return errors.New("vector index selected row is absent from generation")
		}
		var storedPG map[int64][][]float32
		if v.backend.pg != nil {
			storedPG, err = v.backend.setVectors(ctx, tx, v.generationID, located.sets)
			if err != nil {
				return err
			}
		}
		ordered := slices.SortedFunc(slices.Values(sources), vectorindex.CompareIdentity)
		best := make(map[vectorindex.RowIdentity]vectorindex.Neighbor, len(selected))
		for _, source := range ordered {
			if err := ctx.Err(); err != nil {
				return err
			}
			var scored []vectorindex.Neighbor
			if v.backend.pg != nil {
				scored, err = v.scoreStoredVectors(vectors[source], located, storedPG, selected)
			} else {
				scored, err = v.scoreLocatedTx(ctx, tx, vectors[source], located, selected)
			}
			if err != nil {
				return err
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
		neighbors = slices.Collect(maps.Values(best))
		vectorindex.SortNeighbors(v.space.Metric, neighbors)
		return ctx.Err()
	})
	return neighbors, err
}

// RowVectors returns the stored vectors of the rows this generation indexes,
// reading identities and vectors in one consistent read transaction. Rows it
// does not index are absent from the result. On PostgreSQL the values are half
// precision; unit-length spaces are renormalized after reading.
func (v *VectorIndexView) RowVectors(ctx context.Context, rows []vectorindex.RowIdentity) (map[vectorindex.RowIdentity][]float32, error) {
	if len(rows) == 0 {
		return map[vectorindex.RowIdentity][]float32{}, nil
	}
	var result map[vectorindex.RowIdentity][]float32
	err := v.store.WithReadTx(ctx, func(tx *sql.Tx) error {
		var err error
		result, err = v.rowVectorsTx(ctx, tx, rows)
		return err
	})
	return result, err
}

// RowVectorsTx reads RowVectors inside the caller's existing transaction or
// connection handle q. Pass a *sql.Tx so catalog lookups and vector reads
// share one snapshot on both SQLite and PostgreSQL; if q is a pool handle, it
// opens a read transaction.
func (v *VectorIndexView) RowVectorsTx(ctx context.Context, q corestore.MetadataQuerier, rows []vectorindex.RowIdentity) (map[vectorindex.RowIdentity][]float32, error) {
	if len(rows) == 0 {
		return map[vectorindex.RowIdentity][]float32{}, nil
	}
	switch q.(type) {
	case *sql.Tx, *sql.Conn:
		return v.rowVectorsTx(ctx, q, rows)
	default:
		return v.RowVectors(ctx, rows)
	}
}

func (v *VectorIndexView) rowVectorsTx(ctx context.Context, q corestore.MetadataQuerier, rows []vectorindex.RowIdentity) (map[vectorindex.RowIdentity][]float32, error) {
	live, err := v.checkGenerationLiveTx(ctx, q)
	if err != nil || !live {
		return map[vectorindex.RowIdentity][]float32{}, err
	}
	located, err := v.locateRowsTx(ctx, q, rows)
	if err != nil || len(located.rows) == 0 {
		return map[vectorindex.RowIdentity][]float32{}, err
	}
	stored, err := v.backend.setVectors(ctx, q, v.generationID, located.sets)
	if err != nil {
		return nil, err
	}
	result := make(map[vectorindex.RowIdentity][]float32, len(located.rows))
	for identity, at := range located.rows {
		set := stored[at.setKey]
		if at.row >= len(set) {
			continue
		}
		row := set[at.row]
		if v.backend.pg != nil && v.space.Normalization == document.VectorNormalizationUnitLength {
			row = UnitLength(row)
		}
		result[identity] = row
	}
	return result, nil
}

func UnitLength(row []float32) []float32 {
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

type locatedVectorRows struct {
	rows       map[vectorindex.RowIdentity]vectorRowLocation
	sets       []int64
	byLocation map[vectorRowLocation]vectorindex.RowIdentity
	rowsInSets int
}

// locateRowsTx finds the indexed rows among identities in this generation
// inside q. It also returns the keys of the vector sets holding them, the
// reverse location-to-identity map for all rows in those sets, and how many
// rows those sets hold in total.
func (v *VectorIndexView) locateRowsTx(ctx context.Context, q corestore.MetadataQuerier, identities []vectorindex.RowIdentity) (locatedVectorRows, error) {
	wanted := make(map[vectorindex.RowIdentity]struct{}, len(identities))
	var setIDs []string
	for _, identity := range identities {
		wanted[identity] = struct{}{}
		setIDs = append(setIDs, identity.SetID)
	}
	setIDs = vaultrecord.UniqueSorted(setIDs)
	out := locatedVectorRows{
		rows:       make(map[vectorindex.RowIdentity]vectorRowLocation, len(identities)),
		byLocation: make(map[vectorRowLocation]vectorindex.RowIdentity, len(identities)),
	}
	var indexedSets []int64
	err := QueryInChunks(ctx, q, `SELECT d.set_key, d.vector_set_id, r.row_order, r.input_id, r.checksum
		FROM vector_index_sets d JOIN embedding_vector_rows r ON r.vector_set_id=d.vector_set_id
		WHERE d.generation_id=$1 AND d.vector_set_id IN (`, setIDs, func(rows *sql.Rows) error {
		var at vectorRowLocation
		var identity vectorindex.RowIdentity
		if err := rows.Scan(&at.setKey, &identity.SetID, &at.row, &identity.InputKey, &identity.InputChecksum); err != nil {
			return err
		}
		out.rowsInSets++
		out.byLocation[at] = identity
		if len(indexedSets) == 0 || indexedSets[len(indexedSets)-1] != at.setKey {
			indexedSets = append(indexedSets, at.setKey)
		}
		if _, ok := wanted[identity]; ok {
			out.rows[identity] = at
		}
		return nil
	}, v.generationID)
	out.sets = vaultrecord.UniqueSorted(indexedSets)
	return out, err
}

// neighborsTx maps Kit hits to logical rows inside q. With selected set, hits
// outside it are dropped.
func (v *VectorIndexView) neighborsTx(ctx context.Context, q corestore.MetadataQuerier, hits []vector.Hit[int64], selected map[vectorindex.RowIdentity]struct{}) ([]vectorindex.Neighbor, error) {
	if len(hits) == 0 {
		return []vectorindex.Neighbor{}, nil
	}
	keys := make([]int64, 0, len(hits))
	for _, hit := range hits {
		keys = append(keys, hit.Doc)
	}
	keys = vaultrecord.UniqueSorted(keys)
	identities := make(map[vectorRowLocation]vectorindex.RowIdentity, len(hits))
	err := QueryInChunks(ctx, q, `SELECT d.set_key, r.row_order, r.vector_set_id, r.input_id, r.checksum
		FROM vector_index_sets d JOIN embedding_vector_rows r ON r.vector_set_id=d.vector_set_id
		WHERE d.generation_id=$1 AND d.set_key IN (`, keys, func(rows *sql.Rows) error {
		var at vectorRowLocation
		var identity vectorindex.RowIdentity
		if err := rows.Scan(&at.setKey, &at.row, &identity.SetID, &identity.InputKey, &identity.InputChecksum); err != nil {
			return err
		}
		identities[at] = identity
		return nil
	}, v.generationID)
	if err != nil {
		return nil, err
	}
	neighbors := make([]vectorindex.Neighbor, 0, len(hits))
	for _, hit := range hits {
		identity, ok := identities[vectorRowLocation{setKey: hit.Doc, row: hit.ChunkIndex}]
		if !ok {
			if v.expectedRevision > 0 {
				return nil, ErrVectorIndexSourceStale
			}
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
