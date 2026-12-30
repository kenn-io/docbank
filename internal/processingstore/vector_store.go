package processingstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/store/pgschema"
	"go.kenn.io/kit/search/sqlquery"
	"go.kenn.io/kit/vector"
	"go.kenn.io/kit/vector/pgvector"
	"go.kenn.io/kit/vector/sqlitevec"
)

// The vector index stores rows through Kit's vector stores: sqlitevec vec0
// tables on SQLite, and on PostgreSQL one pgvector table with an HNSW index
// per generation. One Kit document is one canonical vector set in one
// generation; its chunks are the set's rows in row order.
const (
	vectorStorePrefix    = "vector_store"
	vectorIndexSetsTable = "vector_index_sets"
)

// VectorStoreChunkSize is how many vectors sqlite-vec stores per chunk. Its
// default of 1024 makes one 1024-dimension row read walk about 1024 pages,
// roughly 0.3 ms; 64 reads in microseconds without slowing KNN scans.
const VectorStoreChunkSize = 64

// SqliteVectorSearchLimit is the most neighbors one sqlite-vec KNN query
// returns.
const SqliteVectorSearchLimit = 4096

// Backend dimension ceilings for disposable vector indexes. Retained canonical
// vector sets can exceed these limits; such spaces are classified as
// ErrVectorIndexSpaceUnsupported instead of corrupting restores or stopping
// other vector spaces.
const (
	MaxSQLiteVectorDimensions   = 8192
	maxPostgresVectorDimensions = 16000
)

// ErrVectorIndexBackendUnavailable reports a PostgreSQL vault whose server has
// no pgvector extension. Semantic search reports the index as unavailable.
var ErrVectorIndexBackendUnavailable = errors.New("vector index storage needs the pgvector extension")

// ErrVectorIndexSpaceUnsupported reports a valid retained vector space whose
// shape (such as dimension count) exceeds what the active index backend can
// index. Retained canonical vectors remain intact, and restore/background
// scans skip only the unsupported space.
var ErrVectorIndexSpaceUnsupported = errors.New("vector space exceeds backend index limits")

// VectorStore is the Store's Kit backend. On SQLite, writes and lifecycle
// changes go through the writer pool and reads through the reader pool, so a
// long read never holds the writer connection.
type VectorStore struct {
	sqliteWriter *sqlitevec.Store[int64, string]
	sqliteReader *sqlitevec.Store[int64, string]
	pg           *pgvector.Store[int64, string]
}

type vectorStoreState struct {
	mu    sync.Mutex
	store *VectorStore
}

func (s *Processing) VectorStore(ctx context.Context) (*VectorStore, error) {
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

func (s *Processing) openVectorStore(ctx context.Context) (*VectorStore, error) {
	if s.PostgresSchema != "" {
		var installed bool
		if err := s.DB.QueryRowContext(ctx, `SELECT EXISTS(
			SELECT 1 FROM pg_class c
			JOIN pg_namespace m ON m.oid = c.relnamespace
			WHERE m.nspname = $1 AND c.relname = 'vector_store_generations'
		)`, s.PostgresSchema).Scan(&installed); err != nil {
			return nil, fmt.Errorf("checking postgres vector index tables: %w", err)
		}
		if !installed {
			return nil, ErrVectorIndexBackendUnavailable
		}
		var extVersion string
		var extSchemaUsable bool
		err := s.DB.QueryRowContext(ctx, `SELECT extversion, has_schema_privilege(current_user, extnamespace, 'USAGE')
			FROM pg_extension WHERE extname='vector'`).Scan(&extVersion, &extSchemaUsable)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrVectorIndexBackendUnavailable
		}
		if err != nil {
			return nil, fmt.Errorf("checking pgvector extension version: %w", err)
		}
		if !extSchemaUsable || !pgschema.VectorExtensionSupported(extVersion) {
			return nil, ErrVectorIndexBackendUnavailable
		}
		chunksSchema := pgschema.VectorSchema(s.PostgresSchema)
		var chunksSchemaReady bool
		if err := s.DB.QueryRowContext(ctx, `SELECT EXISTS(
			SELECT 1 FROM pg_namespace n
			JOIN pg_namespace m ON m.nspname=$2
			JOIN pg_class t ON t.relnamespace=m.oid AND t.relname='vector_index_sets'
			WHERE n.nspname=$1
			  AND n.nspowner = m.nspowner
			  AND COALESCE(obj_description(n.oid, 'pg_namespace'), '') = $3
			  AND has_schema_privilege(current_user, n.oid, 'USAGE')
			  AND has_schema_privilege(current_user, n.oid, 'CREATE')
			  AND has_table_privilege(current_user, t.oid, 'REFERENCES')
		)`, chunksSchema, s.PostgresSchema, pgschema.VectorSchemaComment(s.PostgresSchema)).Scan(&chunksSchemaReady); err != nil {
			return nil, fmt.Errorf("checking postgres vector chunks schema: %w", err)
		}
		if !chunksSchemaReady {
			return nil, ErrVectorIndexBackendUnavailable
		}
		pg, err := pgvector.New[int64, string](ctx, s.DB, pgvector.Schema{
			DocsTable: vectorIndexSetsTable, IDColumn: "set_key", ContentColumn: "content",
			RevisionColumn: "revision", Prefix: vectorStorePrefix,
			ChunksSchema: chunksSchema,
			Begin: func(ctx context.Context, _ *sql.TxOptions) (*sql.Tx, error) {
				return s.WriteDB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
			},
		})
		if err != nil {
			return nil, fmt.Errorf("opening postgres vector index: %w", err)
		}
		return &VectorStore{pg: pg}, nil
	}
	// Exact searches over chosen sets read vectors one row at a time. Small
	// vec0 chunks keep each read to a few pages; see VectorStoreChunkSize.
	schema := sqlitevec.Schema{
		DocsTable: vectorIndexSetsTable, IDColumn: "set_key", ContentColumn: "content",
		EmbedGenColumn: "embed_gen", VectorsPrefix: vectorStorePrefix, VectorChunkSize: VectorStoreChunkSize,
	}
	var writer *sqlitevec.Store[int64, string]
	if s.WriteDB != nil {
		var err error
		writer, err = sqlitevec.New[int64, string](ctx, s.WriteDB, schema)
		if err != nil {
			return nil, fmt.Errorf("opening sqlite vector index: %w", err)
		}
	}
	reader, err := sqlitevec.New[int64, string](ctx, s.DB, schema)
	if err != nil {
		return nil, fmt.Errorf("opening sqlite vector index reader: %w", err)
	}
	return &VectorStore{sqliteWriter: writer, sqliteReader: reader}, nil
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

// validateSpaceShape checks whether this backend can index model before
// registering a generation.
func (v *VectorStore) validateSpaceShape(model vector.Generation) error {
	if v.pg != nil {
		if model.Dimensions <= 0 || model.Dimensions > maxPostgresVectorDimensions {
			return fmt.Errorf("%w: %d dimensions exceeds PostgreSQL halfvec limit of %d",
				ErrVectorIndexSpaceUnsupported, model.Dimensions, maxPostgresVectorDimensions)
		}
		return nil
	}
	if model.Dimensions <= 0 || model.Dimensions > MaxSQLiteVectorDimensions {
		return fmt.Errorf("%w: %d dimensions exceeds sqlite-vec limit of %d",
			ErrVectorIndexSpaceUnsupported, model.Dimensions, MaxSQLiteVectorDimensions)
	}
	return nil
}

// ensureGeneration registers a generation in Kit, or confirms an existing one
// has the same model and sets its state.
func (v *VectorStore) ensureGeneration(ctx context.Context, generationID string, model vector.Generation, state vector.State) error {
	if err := v.validateSpaceShape(model); err != nil {
		return err
	}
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

func (v *VectorStore) setState(ctx context.Context, generationID string, state vector.State) error {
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
func (v *VectorStore) reclaim(ctx context.Context, generationID string) error {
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

// saveSQLiteTx writes the sets inside the caller's write transaction, so
// build-claim fencing and vector writes commit atomically.
func (v *VectorStore) saveSQLiteTx(ctx context.Context, tx *sql.Tx, generationID string, sets []indexedVectorSet) error {
	documents := make([]sqlitevec.Document[int64], len(sets))
	for i, item := range sets {
		documents[i] = sqlitevec.Document[int64]{Doc: item.setKey, Vectors: chunkVectors(item.set)}
	}
	if err := v.sqliteWriter.SaveDocumentsTx(ctx, tx, generationID, documents); err != nil {
		return fmt.Errorf("saving vector sets: %w", err)
	}
	return nil
}

// deleteSQLiteTx removes the listed vector sets' vectors, chunk rows, and
// stamps inside the caller's write transaction.
func (v *VectorStore) deleteSQLiteTx(ctx context.Context, tx *sql.Tx, keys []int64) error {
	for _, key := range keys {
		if err := v.sqliteWriter.DeleteVectorsTx(ctx, tx, key); err != nil {
			return fmt.Errorf("deleting vector set %d: %w", key, err)
		}
	}
	return nil
}

// savePostgres writes every set in the caller's READ COMMITTED transaction.
func (v *VectorStore) savePostgres(ctx context.Context, tx *sql.Tx, generationID string, sets []indexedVectorSet) error {
	documents := make([]pgvector.Document[int64], len(sets))
	for i, item := range sets {
		documents[i] = pgvector.Document[int64]{Doc: item.setKey, Revision: int64(1), Vectors: chunkVectors(item.set)}
	}
	stale, err := v.pg.SaveDocuments(ctx, tx, generationID, documents)
	if err != nil {
		if errors.Is(err, pgvector.ErrVectorRange) {
			return fmt.Errorf("%w: %w", ErrVectorIndexSpaceUnsupported, err)
		}
		return fmt.Errorf("saving vector sets: %w", err)
	}
	if len(stale) != 0 {
		return fmt.Errorf("vector set %d left the index while saving: %w", stale[0], ErrVectorIndexSourceStale)
	}
	return nil
}

// search ranks the generation's current chunks inside the caller's read
// transaction tx. setKeys limits the search to those vector sets; nil searches
// the whole generation. When exact is true on SQLite, the query scans all
// current rows with BuildFilteredQuery instead of capping at vec0's KNN limit
// (used to resolve cutoff ties spanning more than 4,096 rows).
func (v *VectorStore) search(ctx context.Context, tx *sql.Tx, generationID string, metric vector.Metric,
	query []float32, setKeys []int64, limit int, exact bool,
) ([]vector.Hit[int64], error) {
	if v.pg != nil {
		if setKeys != nil {
			return nil, errors.New("pgvector search does not support scoped set keys")
		}
		// Scoped PostgreSQL searches (SearchRows / SearchSimilarRows) read
		// selected chunks via setVectors and score them in Go; search is only
		// used for whole-generation HNSW queries on PostgreSQL.
		hits, err := v.pg.QueryGenerationWithPredicateTx(ctx, tx, generationID, query, limit, sqlquery.Predicate{})
		if err != nil {
			if errors.Is(err, pgvector.ErrVectorRange) {
				return nil, fmt.Errorf("%w: %w", ErrVectorIndexSpaceUnsupported, err)
			}
			return nil, fmt.Errorf("searching vector index: %w", err)
		}
		return hits, nil
	}
	var built sqlquery.Query
	var err error
	if setKeys == nil && !exact {
		built, err = v.sqliteReader.BuildCandidateQuery(ctx, tx, generationID, query,
			sqlitevec.CandidateQuery{CandidateLimit: limit, ResultLimit: limit})
	} else {
		filtered := sqlitevec.FilteredQuery{ResultLimit: limit}
		if setKeys != nil {
			documents := make([]any, len(setKeys))
			for i, key := range setKeys {
				documents[i] = key
			}
			filtered.Documents = documents
		}
		built, err = v.sqliteReader.BuildFilteredQuery(ctx, tx, generationID, query, filtered)
	}
	if err != nil {
		return nil, fmt.Errorf("building vector index query: %w", err)
	}
	hits, err := built.All(ctx, tx, func(rows *sql.Rows) (vector.Hit[int64], error) {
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

// setVectors reads the stored rows of each set, in row order, using q so the
// read shares the caller's transaction snapshot. PostgreSQL returns the
// half-precision values pgvector stores; cosine generations hold them scaled
// so the largest component is one.
func (v *VectorStore) setVectors(ctx context.Context, q corestore.MetadataQuerier, generationID string, setKeys []int64) (map[int64][][]float32, error) {
	result := make(map[int64][][]float32, len(setKeys))
	if len(setKeys) == 0 {
		return result, nil
	}
	if v.pg != nil {
		var byDoc map[int64][]vector.ChunkVector
		var err error
		if tx, ok := q.(*sql.Tx); ok {
			byDoc, err = v.pg.ReadChunksTx(ctx, tx, generationID, setKeys)
		} else {
			byDoc, err = v.pg.ReadChunks(ctx, generationID, setKeys)
		}
		if errors.Is(err, vector.ErrGenerationNotFound) {
			return result, nil
		}
		if err != nil {
			return nil, fmt.Errorf("reading pgvector chunks for generation %s: %w", generationID, err)
		}
		for key, chunks := range byDoc {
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
	for _, key := range setKeys {
		chunks, err := v.sqliteReader.ReadChunks(ctx, q, generationID, key)
		if errors.Is(err, vector.ErrGenerationNotFound) {
			return result, nil
		}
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
