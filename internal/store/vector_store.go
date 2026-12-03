package store

import (
	"context"
	"database/sql"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"strings"
	"sync"

	"go.kenn.io/docbank/document"
	"go.kenn.io/kit/search/sqlquery"
	"go.kenn.io/kit/vector"
	"go.kenn.io/kit/vector/pgvector"
	"go.kenn.io/kit/vector/sqlitevec"
)

// The vector index stores rows through Kit's vector stores: sqlitevec vec0
// tables on SQLite, and on PostgreSQL one pgvector table with an HNSW index
// per generation. One Kit document is one canonical vector set; its chunks are
// the set's rows in row order.
const (
	vectorStorePrefix    = "vector_store"
	vectorIndexSetsTable = "vector_index_sets"
)

// vectorStoreChunkSize is how many vectors sqlite-vec stores per chunk. Its
// default of 1024 makes one 1024-dimension row read walk about 1024 pages,
// roughly 0.3 ms; 64 reads in microseconds without slowing KNN scans.
const vectorStoreChunkSize = 64

// sqliteVectorSearchLimit is the most neighbors one sqlite-vec KNN query
// returns.
const sqliteVectorSearchLimit = 4096

// ErrVectorIndexBackendUnavailable reports a PostgreSQL vault whose server has
// no pgvector extension. Semantic search reports the index as unavailable.
var ErrVectorIndexBackendUnavailable = errors.New("vector index storage needs the pgvector extension")

// vectorStore is the Store's Kit backend. On SQLite, writes and lifecycle
// changes go through the writer pool and reads through the reader pool, so a
// long read never holds the writer connection.
type vectorStore struct {
	sqliteWriter *sqlitevec.Store[int64, string]
	sqliteReader *sqlitevec.Store[int64, string]
	pg           *pgvector.Store[int64, string]
}

type vectorStoreState struct {
	mu    sync.Mutex
	store *vectorStore
}

func (s *Store) vectorStore(ctx context.Context) (*vectorStore, error) {
	s.vectorBackend.mu.Lock()
	defer s.vectorBackend.mu.Unlock()
	if s.vectorBackend.store != nil {
		return s.vectorBackend.store, nil
	}
	backend, err := s.openVectorStore(ctx)
	if err != nil {
		return nil, err
	}
	s.vectorBackend.store = backend
	return backend, nil
}

func (s *Store) openVectorStore(ctx context.Context) (*vectorStore, error) {
	if s.postgresSchema != "" {
		var installed bool
		if err := s.db.QueryRowContext(ctx, `SELECT to_regclass('vector_store_generations') IS NOT NULL`).Scan(&installed); err != nil {
			return nil, fmt.Errorf("checking postgres vector index tables: %w", err)
		}
		if !installed {
			return nil, ErrVectorIndexBackendUnavailable
		}
		pg, err := pgvector.New[int64, string](ctx, s.db, pgvector.Schema{
			DocsTable: vectorIndexSetsTable, IDColumn: "set_key", ContentColumn: "content",
			RevisionColumn: "revision", Prefix: vectorStorePrefix,
			Begin: func(ctx context.Context, _ *sql.TxOptions) (*sql.Tx, error) {
				return s.writeDB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
			},
		})
		if err != nil {
			return nil, fmt.Errorf("opening postgres vector index: %w", err)
		}
		return &vectorStore{pg: pg}, nil
	}
	// Exact searches over chosen sets read vectors one row at a time. Small
	// vec0 chunks keep each read to a few pages; see vectorStoreChunkSize.
	schema := sqlitevec.Schema{
		DocsTable: vectorIndexSetsTable, IDColumn: "set_key", ContentColumn: "content",
		EmbedGenColumn: "embed_gen", VectorsPrefix: vectorStorePrefix, VectorChunkSize: vectorStoreChunkSize,
	}
	writer, err := sqlitevec.New[int64, string](ctx, s.writeDB, schema)
	if err != nil {
		return nil, fmt.Errorf("opening sqlite vector index: %w", err)
	}
	reader, err := sqlitevec.New[int64, string](ctx, s.db, schema)
	if err != nil {
		return nil, fmt.Errorf("opening sqlite vector index reader: %w", err)
	}
	return &vectorStore{sqliteWriter: writer, sqliteReader: reader}, nil
}

// vectorStoreMetric maps a docbank vector-space metric to Kit's metric.
func vectorStoreMetric(metric string) (vector.Metric, error) {
	switch metric {
	case document.VectorMetricCosine:
		return vector.MetricCosine, nil
	case document.VectorMetricL2:
		return vector.MetricL2, nil
	case document.VectorMetricDotProduct:
		return vector.MetricInnerProduct, nil
	default:
		return "", fmt.Errorf("vector index metric %q is unsupported", metric)
	}
}

func vectorStoreModel(space EmbeddingVectorSpaceRecord) (vector.Generation, error) {
	metric, err := vectorStoreMetric(space.Metric)
	if err != nil {
		return vector.Generation{}, err
	}
	return vector.Generation{Model: space.ID, Dimensions: space.Dimensions, Metric: metric}, nil
}

// ensureGeneration registers a generation in Kit, or confirms an existing one
// has the same model and sets its state.
func (v *vectorStore) ensureGeneration(ctx context.Context, generationID string, model vector.Generation, state vector.State) error {
	var err error
	if v.pg != nil {
		err = v.pg.EnsureGeneration(ctx, generationID, model, state)
	} else {
		err = v.sqliteWriter.EnsureGeneration(ctx, generationID, model, state)
	}
	if err != nil {
		return fmt.Errorf("registering vector index generation: %w", err)
	}
	return nil
}

func (v *vectorStore) setState(ctx context.Context, generationID string, state vector.State) error {
	var err error
	if v.pg != nil {
		err = v.pg.SetGenerationState(ctx, generationID, state)
	} else {
		err = v.sqliteWriter.SetGenerationState(ctx, generationID, state)
	}
	if err != nil {
		return fmt.Errorf("setting vector index generation state: %w", err)
	}
	return nil
}

// reclaim retires and drops one generation's vectors. A generation that Kit
// never registered has nothing to drop.
func (v *vectorStore) reclaim(ctx context.Context, generationID string) error {
	err := v.setState(ctx, generationID, vector.StateRetired)
	if errors.Is(err, vector.ErrGenerationNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if v.pg != nil {
		err = v.pg.Reclaim(ctx, generationID)
	} else {
		err = v.sqliteWriter.Reclaim(ctx, generationID)
	}
	if err != nil {
		return fmt.Errorf("reclaiming vector index generation: %w", err)
	}
	return nil
}

// indexedVectorSet is one canonical vector set ready to save.
type indexedVectorSet struct {
	setKey int64
	set    document.VectorSetV1
}

func chunkVectors(set document.VectorSetV1) []vector.ChunkVector {
	chunks := make([]vector.ChunkVector, len(set.Vectors))
	for i, row := range set.Vectors {
		chunks[i] = vector.ChunkVector{ChunkIndex: i, Vector: row}
	}
	return chunks
}

// saveSQLite writes the sets in one Kit transaction, which also stamps each
// set as covered by the generation. A failed batch saves nothing, and the
// next update retries it.
func (v *vectorStore) saveSQLite(ctx context.Context, generationID string, sets []indexedVectorSet) error {
	documents := make([]sqlitevec.Document[int64], len(sets))
	for i, item := range sets {
		documents[i] = sqlitevec.Document[int64]{Doc: item.setKey, Vectors: chunkVectors(item.set)}
	}
	if err := v.sqliteWriter.SaveDocuments(ctx, generationID, documents); err != nil {
		return fmt.Errorf("saving vector sets: %w", err)
	}
	return nil
}

// savePostgres writes every set in the caller's READ COMMITTED transaction.
func (v *vectorStore) savePostgres(ctx context.Context, tx *sql.Tx, generationID string, sets []indexedVectorSet) error {
	documents := make([]pgvector.Document[int64], len(sets))
	for i, item := range sets {
		documents[i] = pgvector.Document[int64]{Doc: item.setKey, Revision: int64(1), Vectors: chunkVectors(item.set)}
	}
	stale, err := v.pg.SaveDocuments(ctx, tx, generationID, documents)
	if err != nil {
		return fmt.Errorf("saving vector sets: %w", err)
	}
	if len(stale) != 0 {
		return fmt.Errorf("vector set %d left the index while saving: %w", stale[0], ErrVectorIndexSourceStale)
	}
	return nil
}

// search ranks the generation's current chunks. setKeys limits the search to
// those vector sets; nil searches the whole generation. Hits come back best
// first. A whole-generation SQLite search uses vec0 KNN; a limited search
// looks up the listed sets' chunks and scores each one exactly.
func (v *vectorStore) search(ctx context.Context, q sqlquery.Queryer, generationID string, metric vector.Metric,
	query []float32, setKeys []int64, limit int,
) ([]vector.Hit[int64], error) {
	var predicate sqlquery.Predicate
	if setKeys != nil {
		encoded, err := json.Marshal(setKeys)
		if err != nil {
			return nil, err
		}
		predicate = sqlquery.Predicate{SQL: "d.set_key IN (SELECT jsonb_array_elements_text(?::jsonb)::bigint)", Args: []any{string(encoded)}}
	}
	if v.pg != nil {
		hits, err := v.pg.QueryGenerationWithPredicate(ctx, generationID, query, limit, predicate)
		if err != nil {
			return nil, fmt.Errorf("searching vector index: %w", err)
		}
		return hits, nil
	}
	var built sqlquery.Query
	var err error
	if setKeys == nil {
		built, err = v.sqliteReader.BuildCandidateQuery(ctx, q, generationID, query,
			sqlitevec.CandidateQuery{CandidateLimit: limit, ResultLimit: limit})
	} else {
		documents := make([]any, len(setKeys))
		for i, key := range setKeys {
			documents[i] = key
		}
		built, err = v.sqliteReader.BuildFilteredQuery(ctx, q, generationID, query,
			sqlitevec.FilteredQuery{ResultLimit: limit, Documents: documents})
	}
	if err != nil {
		return nil, fmt.Errorf("building vector index query: %w", err)
	}
	hits, err := built.All(ctx, q, func(rows *sql.Rows) (vector.Hit[int64], error) {
		var hit vector.Hit[int64]
		var distance float64
		if err := rows.Scan(&hit.Doc, &hit.ChunkIndex, &hit.Revision, &distance); err != nil {
			return hit, err
		}
		if hit.Score, err = metric.ScoreFromDistance(distance); err != nil {
			return hit, fmt.Errorf("scoring vector index hit: %w", err)
		}
		return hit, nil
	})
	if err != nil {
		return nil, fmt.Errorf("searching vector index: %w", err)
	}
	return hits, nil
}

// setVectors reads the stored rows of each set, in row order. PostgreSQL
// returns the half-precision values pgvector stores; cosine generations hold
// them scaled so the largest component is one.
func (v *vectorStore) setVectors(ctx context.Context, q metadataQuerier, generationID string, setKeys []int64) (map[int64][][]float32, error) {
	result := make(map[int64][][]float32, len(setKeys))
	if v.pg != nil {
		indexed := make(map[int64]map[int][]float32)
		// Kit names each generation's chunk table after its generation ID and
		// drops it when the generation is reclaimed.
		var table sql.NullString
		err := q.QueryRowContext(ctx, `SELECT to_regclass(format('%s_chunks_g%s', $1::text, id))::text
			FROM vector_store_generations WHERE gen_key=$2`, vectorStorePrefix, generationID).Scan(&table)
		if errors.Is(err, sql.ErrNoRows) || err == nil && !table.Valid {
			return result, nil
		}
		if err != nil {
			return nil, err
		}
		err = queryInChunks(ctx, q, `SELECT c.doc_key, c.chunk_index, c.embedding::text FROM `+table.String+` c
			WHERE c.doc_key IN (`, setKeys, func(rows *sql.Rows) error {
			var key int64
			var index int
			var literal string
			if err := rows.Scan(&key, &index, &literal); err != nil {
				return err
			}
			row, err := parseVectorLiteral(literal)
			if err != nil {
				return err
			}
			if indexed[key] == nil {
				indexed[key] = make(map[int][]float32)
			}
			indexed[key][index] = row
			return nil
		})
		if err != nil {
			return nil, err
		}
		for key, byIndex := range indexed {
			rows := make([][]float32, len(byIndex))
			for index, row := range byIndex {
				if index < 0 || index >= len(rows) {
					return nil, fmt.Errorf("vector set %d has a gap before row %d", key, index)
				}
				rows[index] = row
			}
			result[key] = rows
		}
		return result, nil
	}
	snapshot, err := v.sqliteReader.Snapshot(ctx, generationID)
	if err != nil {
		return nil, fmt.Errorf("opening vector index snapshot: %w", err)
	}
	defer func() { _ = snapshot.Close() }()
	for _, key := range setKeys {
		chunks, err := snapshot.Chunks(ctx, key)
		if err != nil {
			return nil, fmt.Errorf("reading vector set %d: %w", key, err)
		}
		if len(chunks) == 0 {
			continue
		}
		rows := make([][]float32, len(chunks))
		for i, chunk := range chunks {
			if chunk.ChunkIndex != i {
				return nil, fmt.Errorf("vector set %d has a gap at row %d", key, i)
			}
			rows[i] = chunk.Vector
		}
		result[key] = rows
	}
	return result, nil
}

// parseVectorLiteral reads pgvector's text form, such as "[1,0.5,-2]".
func parseVectorLiteral(literal string) ([]float32, error) {
	trimmed := strings.TrimSpace(literal)
	if len(trimmed) < 2 || trimmed[0] != '[' || trimmed[len(trimmed)-1] != ']' {
		return nil, fmt.Errorf("malformed vector literal %q", literal)
	}
	body := trimmed[1 : len(trimmed)-1]
	if body == "" {
		return nil, nil
	}
	parts := strings.Split(body, ",")
	row := make([]float32, len(parts))
	for i, part := range parts {
		var value float32
		if _, err := fmt.Sscan(strings.TrimSpace(part), &value); err != nil {
			return nil, fmt.Errorf("malformed vector component %q: %w", part, err)
		}
		row[i] = value
	}
	return row, nil
}
