package processingstore_test

import (
	"database/sql"
	"encoding/json/v2"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/store/pgschema"
	"go.kenn.io/docbank/internal/storetest"
	"go.kenn.io/docbank/internal/vectorindex"
)

// checkVectorIndexViewOrdersEqualScoresByIdentity ranks a cosine space whose
// rows 0, 2 and 4 point the same way, so they tie and must come back in row
// identity order.
func checkVectorIndexViewOrdersEqualScoresByIdentity(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	d := storetest.NewVectorIndexDocuments(t, open, 5)
	record := storetest.PublishVectorIndexForTest(t, d.S, d.Space, time.Now().UTC(), storetest.VectorIndexPublish{
		Vectors: d.Vectors([2]float32{10, 0}, [2]float32{1, 0.5}, [2]float32{0.5, 0}, [2]float32{0, 1}, [2]float32{3, 0}),
	})
	require.Equal(t, 5, record.RowCount)
	view, err := d.S.OpenVectorIndexView(t.Context(), record)
	require.NoError(t, err)
	want := []vectorindex.RowIdentity{d.Rows[0], d.Rows[2], d.Rows[4], d.Rows[1], d.Rows[3]}

	neighbors, err := view.Search(t.Context(), storetest.VectorIndexQuery(1, 0), 5)
	require.NoError(t, err)
	assert.Equal(t, want, storetest.NeighborRows(neighbors))
	for i, score := range []float64{1, 1, 1, 1 / math.Sqrt(1.25), 0} {
		assert.InDelta(t, score, neighbors[i].Score, 1e-3, "neighbor %d", i)
	}
	// Three rows tie at the top. A limit that cuts through the tie keeps the
	// lowest identities, whatever order the store returns them in.
	for limit := 1; limit <= 2; limit++ {
		neighbors, err = view.Search(t.Context(), storetest.VectorIndexQuery(1, 0), limit)
		require.NoError(t, err)
		assert.Equal(t, want[:limit], storetest.NeighborRows(neighbors), "limit %d", limit)
	}

	neighbors, err = view.SearchRows(t.Context(), storetest.VectorIndexQuery(1, 0), []vectorindex.RowIdentity{d.Rows[3], d.Rows[4], d.Rows[1]})
	require.NoError(t, err)
	assert.Equal(t, []vectorindex.RowIdentity{d.Rows[4], d.Rows[1], d.Rows[3]}, storetest.NeighborRows(neighbors),
		"a limited search scores exactly the allowed rows")
	_, err = view.SearchRows(t.Context(), storetest.VectorIndexQuery(1, 0), []vectorindex.RowIdentity{{SetID: d.Rows[0].SetID, InputKey: "absent", InputChecksum: d.Rows[0].InputChecksum}})
	require.ErrorContains(t, err, "absent from generation")

	// Rows 0 and 2 score every candidate equally, so each keeps the lower
	// source row.
	sources := []vectorindex.RowIdentity{d.Rows[2], d.Rows[0]}
	similar, err := view.SearchSimilarRows(t.Context(), sources, []vectorindex.RowIdentity{d.Rows[1], d.Rows[3], d.Rows[4]})
	require.NoError(t, err)
	assert.Equal(t, []vectorindex.RowIdentity{d.Rows[4], d.Rows[1], d.Rows[3]}, storetest.NeighborRows(similar))
	require.Less(t, d.Rows[0].SetID, d.Rows[2].SetID)
	for _, neighbor := range similar {
		assert.Equal(t, d.Rows[0], neighbor.SourceRow, "candidate %s", neighbor.SetID)
	}
}

// checkVectorIndexUpdatesPublishedGenerationInPlace adds and removes members
// through the published generation. While an update changes its rows, readers
// refuse the generation.
func checkVectorIndexUpdatesPublishedGenerationInPlace(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	d := storetest.NewVectorIndexDocuments(t, open, 2)
	now := time.Now().UTC()
	published := storetest.PublishVectorIndexForTest(t, d.S, d.Space, now, storetest.VectorIndexPublish{})
	require.Equal(t, 2, published.RowCount)

	node := storetest.MustFile(t, d.S, d.S.RootID(), "added.pdf", storetest.HashVectorIndexTest("added"), 20, "application/pdf")
	added := storetest.EmbeddingSetFixture(t.Context(), d.S, node.CurrentVersionID, d.First.ProcessingProfileFingerprint, d.First.InputKind, d.First.BindingID, "")
	require.NoError(t, d.S.StageEmbeddingSet(t.Context(), added))
	require.NoError(t, d.S.PublishEmbeddingHead(t.Context(), processingstore.EmbeddingHeadRecord{
		FencingToken: 1, Key: processingstore.EmbeddingHeadKey{ContentVersionID: node.CurrentVersionID, BindingID: added.BindingID, InputKind: added.InputKind},
		SetID: added.ID, VectorSpaceID: added.VectorSpace.ID, ProcessingProfileFingerprint: added.ProcessingProfileFingerprint, PublishedAt: storetest.EmbeddingCatalogTime,
	}))
	source, err := d.S.CaptureVectorIndexSource(t.Context(), d.Space)
	require.NoError(t, err)
	claim, claimed, err := d.S.ClaimVectorIndexBuild(t.Context(), d.Space, source.ManifestChecksum, "incremental", now, time.Hour)
	require.NoError(t, err)
	require.True(t, claimed)
	plan, err := d.S.PrepareVectorIndexUpdate(t.Context(), claim, source, false, now)
	require.NoError(t, err)
	assert.Equal(t, published.ID, plan.GenerationID, "an update keeps the published generation")
	assert.False(t, plan.Created)
	assert.Empty(t, plan.Remove)
	require.Len(t, plan.Add, 1)
	assert.Equal(t, added.VectorSet.ID, plan.Add[0].VectorSetID, "only the new set is saved")
	head, err := d.S.ActiveVectorIndexHead(t.Context(), d.Space)
	require.NoError(t, err)
	assert.Empty(t, head.SourceManifestChecksum, "a head whose rows are changing names no source")
	_, err = d.S.AcquireVectorIndexGeneration(t.Context(), d.Space, "during-update", now, time.Minute)
	require.ErrorIs(t, err, processingstore.ErrVectorIndexSourceStale)

	set := processingstore.IndexedVectorSet{VectorSetID: added.VectorSet.ID, Set: document.VectorSetV1{
		VectorSpaceFingerprint: d.Space, Vectors: [][]float32{storetest.VectorIndexQuery(0, 1)}}}
	require.NoError(t, d.S.SaveVectorIndexSets(t.Context(), claim, plan.GenerationID, []processingstore.IndexedVectorSet{set}, now))
	updated, err := d.S.PublishVectorIndexGeneration(t.Context(), claim, plan.GenerationID, now)
	require.NoError(t, err)
	assert.Equal(t, published.ID, updated.ID)
	assert.Equal(t, 3, updated.RowCount)
	lease, err := d.S.AcquireVectorIndexGeneration(t.Context(), d.Space, "after-update", now, time.Minute)
	require.NoError(t, err)
	view, err := d.S.OpenVectorIndexView(t.Context(), lease.Generation)
	require.NoError(t, err)
	neighbors, err := view.Search(t.Context(), storetest.VectorIndexQuery(0, 1), 1)
	require.NoError(t, err)
	require.Len(t, neighbors, 1)
	assert.Equal(t, added.VectorSet.ID, neighbors[0].SetID, "the saved set is searchable")
	require.NoError(t, d.S.ReleaseVectorIndexGeneration(t.Context(), lease.ID, lease.FencingToken, now))

	storetest.MustTrash(t, d.S, node.ID, corestore.UnconditionalRev)
	source, err = d.S.CaptureVectorIndexSource(t.Context(), d.Space)
	require.NoError(t, err)
	claim, claimed, err = d.S.ClaimVectorIndexBuild(t.Context(), d.Space, source.ManifestChecksum, "incremental", now, time.Hour)
	require.NoError(t, err)
	require.True(t, claimed)
	plan, err = d.S.PrepareVectorIndexUpdate(t.Context(), claim, source, false, now)
	require.NoError(t, err)
	assert.Equal(t, published.ID, plan.GenerationID)
	assert.Empty(t, plan.Add)
	assert.Equal(t, []string{added.VectorSet.ID}, plan.Remove)
	require.NoError(t, d.S.RemoveVectorIndexSets(t.Context(), claim, plan.GenerationID, plan.Remove, now))
	var sets int
	require.NoError(t, d.S.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM vector_index_sets WHERE vector_set_id=$1`, added.VectorSet.ID).Scan(&sets))
	assert.Zero(t, sets)
	updated, err = d.S.PublishVectorIndexGeneration(t.Context(), claim, plan.GenerationID, now)
	require.NoError(t, err)
	assert.Equal(t, 2, updated.RowCount)
	view, err = d.S.OpenVectorIndexView(t.Context(), updated)
	require.NoError(t, err)
	neighbors, err = view.Search(t.Context(), storetest.VectorIndexQuery(0, 1), 3)
	require.NoError(t, err)
	assert.ElementsMatch(t, d.Rows, storetest.NeighborRows(neighbors), "the removed set's rows are gone")
}

// checkVectorIndexRebuildKeepsLeasedGenerationSearchable replaces the head
// with a new generation while a reader holds the old one.
func checkVectorIndexRebuildKeepsLeasedGenerationSearchable(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	d := storetest.NewVectorIndexDocuments(t, open, 2)
	now := time.Now().UTC()
	first := storetest.PublishVectorIndexForTest(t, d.S, d.Space, now, storetest.VectorIndexPublish{Vectors: d.Vectors([2]float32{1, 0}, [2]float32{0, 1})})
	lease, err := d.S.AcquireVectorIndexGeneration(t.Context(), d.Space, "old-reader", now, time.Minute)
	require.NoError(t, err)
	second := storetest.PublishVectorIndexForTest(t, d.S, d.Space, now, storetest.VectorIndexPublish{Rebuild: true, Vectors: d.Vectors([2]float32{0, 1}, [2]float32{1, 0})})
	require.NotEqual(t, first.ID, second.ID)
	active, err := d.S.ActiveVectorIndexGeneration(t.Context(), d.Space)
	require.NoError(t, err)
	assert.Equal(t, second.ID, active.ID)

	removed, err := d.S.ReclaimVectorIndexGenerations(t.Context(), now)
	require.NoError(t, err)
	assert.Zero(t, removed, "a leased generation stays")
	old, err := d.S.OpenVectorIndexView(t.Context(), lease.Generation)
	require.NoError(t, err)
	neighbors, err := old.Search(t.Context(), storetest.VectorIndexQuery(1, 0), 1)
	require.NoError(t, err)
	assert.Equal(t, []vectorindex.RowIdentity{d.Rows[0]}, storetest.NeighborRows(neighbors), "the leased reader keeps its own rows")
	current, err := d.S.OpenVectorIndexView(t.Context(), active)
	require.NoError(t, err)
	neighbors, err = current.Search(t.Context(), storetest.VectorIndexQuery(1, 0), 1)
	require.NoError(t, err)
	assert.Equal(t, []vectorindex.RowIdentity{d.Rows[1]}, storetest.NeighborRows(neighbors))

	require.NoError(t, d.S.ReleaseVectorIndexGeneration(t.Context(), lease.ID, lease.FencingToken, now))
	removed, err = d.S.ReclaimVectorIndexGenerations(t.Context(), now)
	require.NoError(t, err)
	assert.Equal(t, 1, removed)
	assert.False(t, vectorIndexGenerationExistsForTest(t, d.S, first.ID))
	// Kit keeps a retired generation's catalog row but drops its vectors.
	join := `g.ordinal=st.ordinal`
	if d.S.PostgresSchema != "" {
		join = `g.id=st.generation_id`
	}
	var stamped int
	require.NoError(t, d.S.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM vector_store_stamps st
		JOIN vector_store_generations g ON `+join+` WHERE g.gen_key=$1`, first.ID).Scan(&stamped))
	assert.Zero(t, stamped, "reclamation drops the generation's vectors")
	neighbors, err = current.Search(t.Context(), storetest.VectorIndexQuery(1, 0), 2)
	require.NoError(t, err)
	assert.Len(t, neighbors, 2, "the published generation keeps its rows")
}

func TestVectorIndexSimilarSearchEnforcesScoringBudget(t *testing.T) {
	t.Parallel()
	d := storetest.NewVectorIndexDocuments(t, storetest.New, 1)
	record := storetest.PublishVectorIndexForTest(t, d.S, d.Space, time.Now().UTC(), storetest.VectorIndexPublish{})
	view, err := d.S.OpenVectorIndexView(t.Context(), record)
	require.NoError(t, err)
	identities := func(prefix string, count int) []vectorindex.RowIdentity {
		rows := make([]vectorindex.RowIdentity, count)
		for i := range rows {
			rows[i] = vectorindex.RowIdentity{SetID: fmt.Sprintf("%s-%d", prefix, i), InputKey: "key", InputChecksum: "checksum"}
		}
		return rows
	}
	_, err = view.SearchSimilarRows(t.Context(), identities("source", 1001), identities("candidate", 1000))
	require.ErrorIs(t, err, vectorindex.ErrSimilarSearchScoringBudgetExceeded)
	_, err = view.SearchSimilarRows(t.Context(), []vectorindex.RowIdentity{d.Rows[0], d.Rows[0]}, nil)
	require.ErrorContains(t, err, "duplicate")
}

// TestVectorIndexSQLiteSearchSpansVectorChunks indexes more rows than two
// sqlite-vec chunks hold. A limited search over rows from every chunk scores
// each one exactly, and Search refuses a limit the KNN query cannot serve.
func TestVectorIndexSQLiteSearchSpansVectorChunks(t *testing.T) {
	t.Parallel()
	const members = 2*processingstore.VectorStoreChunkSize + 22
	d := storetest.NewVectorIndexDocuments(t, storetest.New, members)
	// Row i points at angle i/members of a right angle, so every cosine
	// score against the query differs.
	directions := make([][2]float32, members)
	for i := range directions {
		angle := float64(i) / members * math.Pi / 2
		directions[i] = [2]float32{float32(math.Cos(angle)), float32(math.Sin(angle))}
	}
	vectors := d.Vectors(directions...)
	record := storetest.PublishVectorIndexForTest(t, d.S, d.Space, time.Now().UTC(), storetest.VectorIndexPublish{Vectors: vectors})
	require.Equal(t, members, record.RowCount)
	var chunks int
	require.NoError(t, d.S.DB.QueryRowContext(t.Context(), fmt.Sprintf(
		`SELECT COUNT(*) FROM vector_store_v%d_chunks`, vectorStoreOrdinalForTest(t, d.S, record.ID))).Scan(&chunks))
	require.GreaterOrEqual(t, chunks, 3, "the rows must span several vec0 chunks")

	view, err := d.S.OpenVectorIndexView(t.Context(), record)
	require.NoError(t, err)
	query := storetest.VectorIndexQuery(0.3, 1)
	selected := []vectorindex.RowIdentity{d.Rows[members-1], d.Rows[3], d.Rows[processingstore.VectorStoreChunkSize+5], d.Rows[2*processingstore.VectorStoreChunkSize+1], d.Rows[processingstore.VectorStoreChunkSize-1]}
	want := make([]vectorindex.Neighbor, len(selected))
	for i, row := range selected {
		want[i] = vectorindex.Neighbor{RowIdentity: row, Score: vectorindex.Cosine(query, vectors[row.SetID][0])}
	}
	vectorindex.SortNeighbors(document.VectorMetricCosine, want)
	got, err := view.SearchRows(t.Context(), query, selected)
	require.NoError(t, err)
	require.Equal(t, storetest.NeighborRows(want), storetest.NeighborRows(got))
	for i := range want {
		assert.InDelta(t, want[i].Score, got[i].Score, 1e-5, "row %s", want[i].SetID)
	}

	all, err := view.SearchRows(t.Context(), query, d.Rows)
	require.NoError(t, err)
	require.Len(t, all, members, "a limited search returns every selected row")

	limit := view.SearchLimit()
	require.Equal(t, processingstore.SqliteVectorSearchLimit, limit)
	neighbors, err := view.Search(t.Context(), query, limit)
	require.NoError(t, err)
	assert.Equal(t, storetest.NeighborRows(all), storetest.NeighborRows(neighbors), "a search at the limit returns every row")
	_, err = view.Search(t.Context(), query, limit+1)
	require.ErrorContains(t, err, "outside 1..")
	_, err = view.Search(t.Context(), query, 0)
	require.ErrorContains(t, err, "outside 1..")
}

// vectorStoreOrdinalForTest returns the sqlite-vec table ordinal Kit assigned
// to a generation.
func vectorStoreOrdinalForTest(t *testing.T, s *store.Store, generationID string) int64 {
	t.Helper()
	var ordinal int64
	require.NoError(t, s.DB.QueryRowContext(t.Context(),
		`SELECT ordinal FROM vector_store_generations WHERE gen_key=$1`, generationID).Scan(&ordinal))
	return ordinal
}

// TestVectorIndexViewRanksEachMetric checks that each vector-space metric
// orders the same rows its own way and reports its own scores. Only image
// spaces can choose a metric in these fixtures, so it runs on SQLite.
func TestVectorIndexViewRanksEachMetric(t *testing.T) {
	t.Parallel()
	corpus := [][]float64{{10, 0}, {1, 0.5}, {0.5, 0.1}, {0, 1}}
	query := storetest.VectorIndexQuery(1, 0)
	for _, tc := range []struct {
		metric string
		order  []int
		score  func([]float32) float64
	}{
		{document.VectorMetricCosine, []int{0, 2, 1, 3}, func(v []float32) float64 { return vectorindex.Cosine(query, v) }},
		{document.VectorMetricL2, []int{1, 2, 3, 0}, func(v []float32) float64 { return vectorindex.Euclidean(query, v) }},
		{document.VectorMetricDotProduct, []int{0, 1, 2, 3}, func(v []float32) float64 { return float64(v[0]) }},
	} {
		t.Run(tc.metric, func(t *testing.T) {
			t.Parallel()
			f := storetest.NewImageEmbeddingCatalogFixture(t)
			if tc.metric != document.VectorMetricCosine {
				f = storetest.ImageFixtureWithMetric(t, f, tc.metric)
			}
			run := storetest.MustIngestRun(t, f.S, "cli", "synthetic metric ranking")
			index := storetest.NewCursorIndexFixture(f)
			for i, values := range corpus {
				// Hours apart, so no two photos stack.
				id := storetest.StackPhoto(t, f.S, run, fmt.Sprintf("/metric/%d.jpg", i), fmt.Sprintf("2024-06-10T%02d:00:00Z", 10+i), document.SourceMetadataPrecisionSecond)
				index.Publish(t, id, append(values, 0, 0, 0, 0, 0, 0))
			}
			record := index.Generation(t, "metric-ranking")
			view, err := f.S.OpenVectorIndexView(t.Context(), record)
			require.NoError(t, err)
			neighbors, err := view.Search(t.Context(), query, len(corpus))
			require.NoError(t, err)
			require.Len(t, neighbors, len(corpus))
			for rank, i := range tc.order {
				vector := index.Vectors[i]
				assert.Equal(t, index.Checksums[i], neighbors[rank].SetID, "rank %d", rank)
				if tc.metric == document.VectorMetricL2 {
					assert.InDelta(t, tc.score(vector.Vectors[0]), neighbors[rank].Distance, 1e-4, "rank %d", rank)
				} else {
					assert.InDelta(t, tc.score(vector.Vectors[0]), neighbors[rank].Score, 1e-4, "rank %d", rank)
				}
			}
		})
	}
}

// checkVectorIndexWithoutPgvectorPostgres runs a vault whose server lacks
// pgvector's tables: the index is unavailable and semantic search is off.
func checkVectorIndexWithoutPgvectorPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	setup, owner, login := storetest.NewTemplateDatabase(t)
	// Setup skips these tables and companion schema when the server has no
	// pgvector extension, so they exist only on a pgvector server.
	_, err := setup.ExecContext(t.Context(), `DROP SCHEMA IF EXISTS documents_vectors CASCADE; DROP TABLE IF EXISTS documents.vector_store_stamps, documents.vector_store_generations`)
	require.NoError(t, err)
	s, record, source := storetest.PublishedVectorIndexFixture(t, storetest.OpenPostgresStore(t, owner, login))
	available, err := s.VectorIndexAvailable(t.Context())
	require.NoError(t, err)
	assert.False(t, available)
	pending, err := s.VectorIndexPublicationPending(t.Context(), source.VectorSpaceID)
	require.NoError(t, err)
	assert.False(t, pending, "there is no index to publish")
	now := time.Now().UTC()
	claim, claimed, err := s.ClaimVectorIndexBuild(t.Context(), source.VectorSpaceID, source.ManifestChecksum, "builder", now, time.Minute)
	require.NoError(t, err)
	require.True(t, claimed)
	_, err = s.PrepareVectorIndexUpdate(t.Context(), claim, source, false, now)
	require.ErrorIs(t, err, processingstore.ErrVectorIndexBackendUnavailable)
	_, err = s.AcquireSemanticSearchAuthority(t.Context(), record.ProcessingProfileFingerprint, record.BindingID,
		"reader", now, time.Minute, querystore.SearchOptions{})
	require.ErrorIs(t, err, processingstore.ErrVectorIndexBackendUnavailable)
	var tables int
	require.NoError(t, setup.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM pg_tables WHERE schemaname='documents' AND tablename LIKE 'vector_store%'`).Scan(&tables))
	assert.Zero(t, tables, "the store never creates pgvector tables at runtime")

	// Even when setup installed vector_store_generations and documents_vectors,
	// missing companion/table/extension privileges or an untagged companion
	// schema must surface ErrVectorIndexBackendUnavailable instead of a raw
	// permission error.
	setup2, owner2, login2 := storetest.NewTemplateDatabase(t)
	var extVersion string
	extErr := setup2.QueryRowContext(t.Context(), `SELECT extversion FROM pg_extension WHERE extname='vector'`).Scan(&extVersion)
	vectorSupported := extErr == nil && pgschema.VectorExtensionSupported(extVersion)
	if vectorSupported {
		var hasCompanion bool
		require.NoError(t, setup2.QueryRowContext(t.Context(), `SELECT EXISTS(SELECT 1 FROM pg_namespace WHERE nspname='documents_vectors')`).Scan(&hasCompanion))
		require.True(t, hasCompanion, "setup on pgvector >= 0.8.0 must install documents_vectors")

		quotedLogin := pgx.Identifier{login2.User}.Sanitize()
		_, err := setup2.ExecContext(t.Context(), `REVOKE CREATE ON SCHEMA documents_vectors FROM `+quotedLogin)
		require.NoError(t, err)
		s2 := storetest.OpenPostgresStore(t, owner2, login2)
		avail2, err := s2.VectorIndexAvailable(t.Context())
		require.NoError(t, err)
		assert.False(t, avail2, "missing CREATE on companion schema must report vector backend unavailable")

		// Replacing the companion schema with an untagged schema (even with
		// USAGE and CREATE granted) must also be refused at runtime, and
		// restoring the ownership comment alone must restore availability.
		_, err = setup2.ExecContext(t.Context(), `GRANT CREATE ON SCHEMA documents_vectors TO `+quotedLogin+`; COMMENT ON SCHEMA documents_vectors IS NULL`)
		require.NoError(t, err)
		s3 := storetest.OpenPostgresStore(t, owner2, login2)
		avail3, err := s3.VectorIndexAvailable(t.Context())
		require.NoError(t, err)
		assert.False(t, avail3, "untagged companion schema must be rejected at runtime")

		_, err = setup2.ExecContext(t.Context(), `COMMENT ON SCHEMA documents_vectors IS 'docbank:vector_chunks:documents'`)
		require.NoError(t, err)
		s3Restored := storetest.OpenPostgresStore(t, owner2, login2)
		avail3Restored, err := s3Restored.VectorIndexAvailable(t.Context())
		require.NoError(t, err)
		assert.True(t, avail3Restored, "restoring companion schema tag must restore availability")

		// Missing REFERENCES on vector_index_sets must also report unavailable.
		_, err = setup2.ExecContext(t.Context(), `REVOKE REFERENCES ON documents.vector_index_sets FROM `+quotedLogin)
		require.NoError(t, err)
		s4 := storetest.OpenPostgresStore(t, owner2, login2)
		avail4, err := s4.VectorIndexAvailable(t.Context())
		require.NoError(t, err)
		assert.False(t, avail4, "missing REFERENCES on vector_index_sets must report vector backend unavailable")
		_, err = setup2.ExecContext(t.Context(), `GRANT REFERENCES ON documents.vector_index_sets TO `+quotedLogin)
		require.NoError(t, err)

		// Moving pgvector into a custom schema without USAGE for the runtime
		// login must report unavailable before the USAGE grant and succeed
		// once USAGE is granted.
		_, err = setup2.ExecContext(t.Context(), `CREATE SCHEMA extensions; ALTER EXTENSION vector SET SCHEMA extensions`)
		require.NoError(t, err)
		s5 := storetest.OpenPostgresStore(t, owner2, login2)
		avail5, err := s5.VectorIndexAvailable(t.Context())
		require.NoError(t, err)
		assert.False(t, avail5, "missing USAGE on custom pgvector extension schema must report vector backend unavailable")

		_, err = setup2.ExecContext(t.Context(), `GRANT USAGE ON SCHEMA extensions TO `+quotedLogin)
		require.NoError(t, err)
		s6 := storetest.OpenPostgresStore(t, owner2, login2)
		avail6, err := s6.VectorIndexAvailable(t.Context())
		require.NoError(t, err)
		assert.True(t, avail6, "granting USAGE on custom pgvector extension schema must restore availability")
		d6 := storetest.NewVectorIndexDocuments(t, func(*testing.T) *store.Store { return s6 }, 1)
		gen6 := storetest.PublishVectorIndexForTest(t, d6.S, d6.Space, time.Now().UTC(), storetest.VectorIndexPublish{
			Vectors: map[string][][]float32{d6.Rows[0].SetID: {storetest.VectorIndexQuery(1, 0)}},
		})
		view6, err := d6.S.OpenVectorIndexView(t.Context(), gen6)
		require.NoError(t, err)
		hits6, err := view6.Search(t.Context(), storetest.VectorIndexQuery(1, 0), 1)
		require.NoError(t, err)
		require.Len(t, hits6, 1)
		assert.Equal(t, d6.Rows[0], hits6[0].RowIdentity)
	}
}

// TestVectorIndexSQLiteResolvesCutoffTiesPastKNNLimit verifies that when more
// than 4,096 rows tie at the cutoff score on SQLite, Search still orders all
// tied rows deterministically by RowIdentity even when the lowest identity was
// inserted last.
func TestVectorIndexSQLiteResolvesCutoffTiesPastKNNLimit(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := storetest.New(t)
	now := time.Now().UTC()

	// Create two files with genuine VectorSetV1 payloads where setLow.ID < setHigh.ID
	// lexicographically, and give setHigh 4,096 identical rows while setLow has 1 row.
	s, _, profile, _ := storetest.SeedEmbeddingCatalog(t, s)
	nodeHigh := storetest.MustFile(t, s, s.RootID(), "high.pdf", storetest.HashVectorIndexTest("tie-high"), 20, "application/pdf")
	nodeLow := storetest.MustFile(t, s, s.RootID(), "low.pdf", storetest.HashVectorIndexTest("tie-low"), 20, "application/pdf")
	var profileV1 document.ProcessingProfileV1
	require.NoError(t, json.Unmarshal(profile.CanonicalProfile, &profileV1))
	_, fingerprints, err := document.CanonicalProfile(profileV1)
	require.NoError(t, err)
	var chunkBinding document.EmbeddingBindingV1
	for _, b := range profileV1.Embeddings {
		if b.Name == "chunk" {
			chunkBinding = b
		}
	}
	inputPolicy, err := document.NewInputPolicy(chunkBinding, storetest.EmbeddingCatalogTokenizer{}, fingerprints.EvidenceLexical, nil)
	require.NoError(t, err)
	evPolicy, err := document.NewEvidencePolicy(1 << 20)
	require.NoError(t, err)
	unit64 := []float64{1, 0, 0, 0, 0, 0, 0, 0}
	unit := storetest.VectorIndexQuery(1, 0)

	type preparedChunkSet struct {
		evidence  document.NormalizedEvidenceV1
		generated document.EmbeddingInputGeneration
		payload   []byte
		setID     string
	}
	prepareChunkSet := func(texts []string) preparedChunkSet {
		units := make([]document.SourceEvidenceUnitV1, len(texts))
		for i, text := range texts {
			units[i] = document.SourceEvidenceUnitV1{
				Order: i, Text: text,
				Locator: document.SourceEvidenceLocatorV1{
					Kind: document.EvidenceLocatorPage, IndexOrigin: document.EvidenceIndexOriginOne,
					Start: int64(i + 1), End: int64(i + 1),
				},
			}
		}
		evidence, err := document.NormalizeEvidenceV1(document.SourceEvidenceV1{
			ContractVersion: document.SourceEvidenceContractV1, Completeness: document.EvidenceComplete,
			Family: "pdf", UnitKind: document.EvidenceUnitPage, Units: units,
		}, evPolicy)
		require.NoError(t, err)
		generated, err := document.BuildEmbeddingInputs(evidence, inputPolicy, document.GenerationLimits{
			MaxInputs:              len(texts) + 16,
			MaxTotalContentTokens:  int64(len(texts)+16) * 16,
			MaxTotalRenderedTokens: int64(len(texts)+16) * 64,
			MaxTotalContentBytes:   int64(len(texts)+16) * 64,
			MaxTotalRenderedBytes:  int64(len(texts)+16) * 256,
			MaxFittingWorkTokens:   int64(len(texts)+16) * 256,
			MaxFittingWorkBytes:    int64(len(texts)+16) * 1024,
		})
		require.NoError(t, err)
		require.Len(t, generated.Inputs, len(texts))
		keys := make([]string, len(generated.Inputs))
		checksums := make([]string, len(generated.Inputs))
		values := make([][]float64, len(generated.Inputs))
		for i, inp := range generated.Inputs {
			keys[i], checksums[i], values[i] = inp.Key, inp.Checksum, unit64
		}
		canonicalVectors, err := document.NewVectorSetV1(document.VectorSetV1Input{
			VectorSpaceFingerprint: fingerprints.VectorSpace["chunk"],
			Metric:                 chunkBinding.Metric,
			Normalization:          chunkBinding.Normalization,
			Dimension:              chunkBinding.Dimensions,
			InputKeys:              keys, InputChecksums: checksums, Values: values,
		})
		require.NoError(t, err)
		payload, setID, err := document.EncodeVectorSetV1(canonicalVectors)
		require.NoError(t, err)
		return preparedChunkSet{evidence: evidence, generated: generated, payload: payload, setID: setID}
	}
	stagePreparedChunkSet := func(versionID, sourceBlobHash string, prep preparedChunkSet) processingstore.EmbeddingSetRecord {
		build := storetest.CatalogRenditionBuild(s, profile)
		build.ID = storetest.TestSHA256([]byte("tie-build\x00" + versionID))
		build.SourceSHA256 = sourceBlobHash
		build.EvidenceChecksum = prep.evidence.Checksum
		for i := range build.Artifacts {
			build.Artifacts[i].ID = "artifact_" + storetest.TestSHA256([]byte(fmt.Sprintf("tie-art\x00%s\x00%d", versionID, i)))
		}
		require.NoError(t, s.StageRenditionBuild(ctx, build))
		att := processingstore.RenditionAttachmentRecord{
			ID: storetest.TestSHA256([]byte("tie-att\x00" + versionID)), VaultID: s.VaultID(), ContentVersionID: versionID,
			BuildID: build.ID, Profile: profile, AttachedAt: storetest.EmbeddingCatalogTime,
		}
		require.NoError(t, storetest.PublishRenditionForTest(t, s, att, storetest.EmbeddingCatalogTime, storetest.TestSHA256([]byte("tie-lex\x00"+versionID))))

		evidenceJSON, _, err := document.MarshalNormalizedEvidenceV1(prep.evidence)
		require.NoError(t, err)
		genJSON, err := document.MarshalEmbeddingInputGeneration(prep.generated)
		require.NoError(t, err)
		genBlobHash := storetest.TestSHA256(genJSON)
		evBlobHash := storetest.TestSHA256(evidenceJSON)
		payloadHash := storetest.TestSHA256(prep.payload)
		require.NoError(t, s.WithStorageTx(ctx, func(tx *sql.Tx) error {
			if err := s.EnsureBlobTx(ctx, tx, evBlobHash, int64(len(evidenceJSON))); err != nil {
				return err
			}
			if err := s.EnsureBlobTx(ctx, tx, genBlobHash, int64(len(genJSON))); err != nil {
				return err
			}
			return s.EnsureBlobTx(ctx, tx, payloadHash, int64(len(prep.payload)))
		}))
		refs := make([]processingstore.EmbeddingInputReference, len(prep.generated.Inputs))
		for i, inp := range prep.generated.Inputs {
			refs[i] = processingstore.EmbeddingInputReference{ID: inp.Key, RenderedChecksum: inp.Checksum}
		}
		rec := storetest.EmbeddingSetFixture(ctx, s, versionID, profile.Fingerprint, document.EmbeddingInputRenditionChunk, "chunk", att.ID)
		rec.InputGeneration.ID = storetest.TestSHA256([]byte("embedding-generation-attachment/v1\x00" + prep.generated.Checksum + "\x00" + att.ID))
		rec.InputGeneration.AttachmentID = att.ID
		rec.InputGeneration.EvidenceJSON = evidenceJSON
		rec.InputGeneration.GenerationJSON = genJSON
		rec.InputGeneration.GenerationBlobHash = genBlobHash
		rec.InputGeneration.GenerationEncodedSize = int64(len(genJSON))
		rec.InputGeneration.GenerationChecksum = prep.generated.Checksum
		rec.InputGeneration.Inputs = refs
		rec.VectorSet = processingstore.EmbeddingVectorSetRecord{
			ID: prep.setID, ContractVersion: processingstore.EmbeddingVectorSetContractV1, VectorSpaceID: rec.VectorSpace.ID,
			PayloadBlobHash: payloadHash, PayloadChecksum: prep.setID, Payload: prep.payload,
		}
		rec.ID = storetest.TestSHA256([]byte("tie-es\x00" + prep.setID))
		require.NoError(t, s.StageEmbeddingSet(ctx, rec))
		require.NoError(t, s.PublishEmbeddingHead(ctx, processingstore.EmbeddingHeadRecord{
			FencingToken: 1, Key: processingstore.EmbeddingHeadKey{ContentVersionID: versionID, BindingID: rec.BindingID, InputKind: rec.InputKind},
			SetID: rec.ID, VectorSpaceID: rec.VectorSpace.ID, ProcessingProfileFingerprint: profile.Fingerprint, PublishedAt: storetest.EmbeddingCatalogTime,
		}))
		return rec
	}

	highTexts := make([]string, processingstore.SqliteVectorSearchLimit)
	for i := range highTexts {
		highTexts[i] = fmt.Sprintf("h%d", i)
	}
	highPrep := prepareChunkSet(highTexts)
	setHighID := highPrep.setID
	highSet := stagePreparedChunkSet(nodeHigh.CurrentVersionID, storetest.HashVectorIndexTest("tie-high"), highPrep)

	// Publish setHigh FIRST so its 4,096 rows occupy vec0 rowids 1..4096.
	highVecs := make([][]float32, processingstore.SqliteVectorSearchLimit)
	for i := range highVecs {
		highVecs[i] = unit
	}
	storetest.PublishVectorIndexForTest(t, s, highSet.VectorSpace.ID, now, storetest.VectorIndexPublish{
		Vectors: map[string][][]float32{setHighID: highVecs},
	})

	// Now add setLow LAST with a deterministic payload whose set_id < setHighID,
	// so its single identical vector occupies vec0 rowid 4097 yet must win tie-breaking.
	var lowPrep preparedChunkSet
	for attempt := range 64 {
		lowPrep = prepareChunkSet([]string{fmt.Sprintf("low%d", attempt)})
		if lowPrep.setID < setHighID {
			break
		}
	}
	setLowID := lowPrep.setID
	require.Less(t, setLowID, setHighID, "failed to find low vector set ID smaller than high ID")
	_ = stagePreparedChunkSet(nodeLow.CurrentVersionID, storetest.HashVectorIndexTest("tie-low"), lowPrep)
	published := storetest.PublishVectorIndexForTest(t, s, highSet.VectorSpace.ID, now.Add(time.Second), storetest.VectorIndexPublish{
		Vectors: map[string][][]float32{setLowID: {unit}},
	})
	require.Equal(t, processingstore.SqliteVectorSearchLimit+1, published.RowCount)

	view, err := s.OpenVectorIndexView(ctx, published)
	require.NoError(t, err)
	neighbors, err := view.Search(ctx, unit, 1)
	require.NoError(t, err)
	require.Len(t, neighbors, 1)
	assert.Equal(t, setLowID, neighbors[0].SetID, "lowest identity inserted past 4,096 tied rows must win deterministic tie-break")

	// Requesting the full SQLite KNN cap (4,096) must also fall back to exact
	// scoring when the 4,096th row ties with rows beyond the cap.
	full, err := view.Search(ctx, unit, processingstore.SqliteVectorSearchLimit)
	require.NoError(t, err)
	require.Len(t, full, processingstore.SqliteVectorSearchLimit)
	assert.Equal(t, setLowID, full[0].SetID, "capped 4,096-result search must include the lowest identity past the KNN cap")
}

// checkVectorIndexConcurrencyAndIsolation verifies:
// 1. A fenced worker's RemoveVectorIndexSets cannot delete rows published by a replacement worker.
// 2. An active leased reader detects in-place mutations (including trash+restore ABA) as ErrVectorIndexSourceStale.
// 3. RowVectorsTx reads identities and vectors from one consistent snapshot and set_key is monotonic.
// 4. A generation reserved for reclamation (reclaiming=1) cannot be resumed or published.
func checkVectorIndexConcurrencyAndIsolation(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	ctx := t.Context()
	now := time.Now().UTC()
	d := storetest.NewVectorIndexDocuments(t, open, 2)
	extraNode := storetest.MustFile(t, d.S, d.S.RootID(), "ephemeral.pdf", storetest.HashVectorIndexTest("ephemeral"), 20, "application/pdf")
	extra := storetest.EmbeddingSetFixture(ctx, d.S, extraNode.CurrentVersionID, d.First.ProcessingProfileFingerprint, d.First.InputKind, d.First.BindingID, "")
	require.NoError(t, d.S.StageEmbeddingSet(ctx, extra))
	require.NoError(t, d.S.PublishEmbeddingHead(ctx, processingstore.EmbeddingHeadRecord{
		FencingToken: 1, Key: processingstore.EmbeddingHeadKey{ContentVersionID: extraNode.CurrentVersionID, BindingID: extra.BindingID, InputKind: extra.InputKind},
		SetID: extra.ID, VectorSpaceID: extra.VectorSpace.ID, ProcessingProfileFingerprint: extra.ProcessingProfileFingerprint, PublishedAt: storetest.EmbeddingCatalogTime,
	}))
	extraRow := vectorindex.RowIdentity{SetID: extra.VectorSet.ID, InputKey: extra.InputGeneration.Inputs[0].ID, InputChecksum: extra.InputGeneration.Inputs[0].RenderedChecksum}
	baseVectors := map[string][][]float32{
		d.Rows[0].SetID: {storetest.VectorIndexQuery(1, 0)},
		d.Rows[1].SetID: {storetest.VectorIndexQuery(0, 1)},
		extraRow.SetID:  {storetest.VectorIndexQuery(0.6, 0.8)},
	}
	storetest.PublishVectorIndexForTest(t, d.S, d.Space, now, storetest.VectorIndexPublish{Vectors: baseVectors})

	// 1. Fenced worker cannot remove rows after a replacement worker takes over.
	storetest.MustTrash(t, d.S, extraNode.ID, corestore.UnconditionalRev)
	trashedSource, err := d.S.CaptureVectorIndexSource(ctx, d.Space)
	require.NoError(t, err)
	oldClaim, claimed, err := d.S.ClaimVectorIndexBuild(ctx, d.Space, trashedSource.ManifestChecksum, "old-worker", now, time.Hour)
	require.NoError(t, err)
	require.True(t, claimed)
	oldPlan, err := d.S.PrepareVectorIndexUpdate(ctx, oldClaim, trashedSource, false, now)
	require.NoError(t, err)
	require.Equal(t, []string{extra.VectorSet.ID}, oldPlan.Remove)

	// Restore the document and let a replacement worker claim and publish first.
	_, _, err = d.S.Restore(ctx, extraNode.ID, corestore.UnconditionalRev)
	require.NoError(t, err)
	restored := storetest.PublishVectorIndexForTest(t, d.S, d.Space, now.Add(time.Second), storetest.VectorIndexPublish{Owner: "new-worker", Vectors: baseVectors})
	require.Equal(t, 3, restored.RowCount)
	err = d.S.RemoveVectorIndexSets(ctx, oldClaim, oldPlan.GenerationID, oldPlan.Remove, now.Add(time.Second))
	require.ErrorIs(t, err, processingstore.ErrVectorIndexBuildFenced, "fenced worker must not delete restored vectors")
	view, err := d.S.OpenVectorIndexView(ctx, restored)
	require.NoError(t, err)
	hits, err := view.SearchRows(ctx, storetest.VectorIndexQuery(0.6, 0.8), []vectorindex.RowIdentity{extraRow})
	require.NoError(t, err)
	require.Len(t, hits, 1, "restored set must stay searchable after fenced removal attempt")

	// 2. Leased reader detects in-place removal and ABA restore as ErrVectorIndexSourceStale.
	lease, err := d.S.AcquireVectorIndexGeneration(ctx, d.Space, "active-reader", now.Add(2*time.Second), time.Hour)
	require.NoError(t, err)
	leasedView, err := d.S.OpenVectorIndexView(ctx, lease.Generation)
	require.NoError(t, err)

	// Also hold a read snapshot tx for RowVectorsTx before trash/remove/restore.
	var snapRows map[vectorindex.RowIdentity][]float32
	snapStarted := make(chan struct{})
	releaseSnap := make(chan struct{})
	snapDone := make(chan error, 1)
	go func() {
		snapDone <- d.S.WithReadTx(ctx, func(tx *sql.Tx) error {
			// Take a read snapshot by reading vector_index_generations before concurrent mutations.
			var count int
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM vector_index_generations`).Scan(&count); err != nil {
				return err
			}
			close(snapStarted)
			<-releaseSnap
			unpinned, err := d.S.VectorIndexViewIn(ctx, tx, d.Space, lease.Generation.ID, 0, 0)
			if err != nil {
				return err
			}
			snapRows, err = unpinned.RowVectorsTx(ctx, tx, []vectorindex.RowIdentity{extraRow})
			return err
		})
	}()
	<-snapStarted

	// Record max set_key before deletion so we can assert monotonic non-reuse.
	var maxKeyBefore int64
	require.NoError(t, d.S.DB.QueryRowContext(ctx, `SELECT MAX(set_key) FROM vector_index_sets`).Scan(&maxKeyBefore))

	storetest.MustTrash(t, d.S, extraNode.ID, corestore.UnconditionalRev)
	afterTrash := storetest.PublishVectorIndexForTest(t, d.S, d.Space, now.Add(3*time.Second), storetest.VectorIndexPublish{Vectors: baseVectors})
	require.Equal(t, 2, afterTrash.RowCount)
	// Scoped search on the leased view must classify the concurrent removal as stale_index, not missing-row HTTP 500.
	_, err = leasedView.SearchRows(ctx, storetest.VectorIndexQuery(0.6, 0.8), []vectorindex.RowIdentity{extraRow})
	require.ErrorIs(t, err, processingstore.ErrVectorIndexSourceStale)

	// Restore back to the exact same source checksum (ABA!) and re-publish in place.
	_, _, err = d.S.Restore(ctx, extraNode.ID, corestore.UnconditionalRev)
	require.NoError(t, err)
	afterRestore := storetest.PublishVectorIndexForTest(t, d.S, d.Space, now.Add(4*time.Second), storetest.VectorIndexPublish{Vectors: baseVectors})
	require.Equal(t, lease.Generation.SourceManifestChecksum, afterRestore.SourceManifestChecksum)
	require.Greater(t, afterRestore.Revision, lease.Generation.Revision)
	_, err = leasedView.Search(ctx, storetest.VectorIndexQuery(0.6, 0.8), 1)
	require.ErrorIs(t, err, processingstore.ErrVectorIndexSourceStale, "ABA restore must still invalidate a view opened at an older revision")
	var maxKeyAfter int64
	require.NoError(t, d.S.DB.QueryRowContext(ctx, `SELECT MAX(set_key) FROM vector_index_sets`).Scan(&maxKeyAfter))
	assert.Greater(t, maxKeyAfter, maxKeyBefore, "deleted set_key must never be reused")

	// Release snapshot reader: it still observed extraRow consistently from before the trash.
	close(releaseSnap)
	require.NoError(t, <-snapDone)
	require.Contains(t, snapRows, extraRow, "RowVectorsTx must preserve snapshot consistency across concurrent updates")
	require.NoError(t, d.S.ReleaseVectorIndexGeneration(ctx, lease.ID, lease.FencingToken, now.Add(5*time.Second)))

	// 3. A generation reserved for reclamation (reclaiming=1) cannot be resumed or published.
	src, err := d.S.CaptureVectorIndexSource(ctx, d.Space)
	require.NoError(t, err)
	claim, claimed, err := d.S.ClaimVectorIndexBuild(ctx, d.Space, src.ManifestChecksum, "reclaim-race", now.Add(6*time.Second), time.Hour)
	require.NoError(t, err)
	require.True(t, claimed)
	staged := storetest.StageVectorIndexForTest(t, d.S, claim, src, now.Add(6*time.Second), storetest.VectorIndexPublish{Rebuild: true, Vectors: baseVectors})
	_, err = d.S.WriteDB.ExecContext(ctx, `UPDATE vector_index_generations SET reclaiming=1 WHERE generation_id=$1`, staged.GenerationID)
	require.NoError(t, err)
	_, err = d.S.PublishVectorIndexGeneration(ctx, claim, staged.GenerationID, now.Add(6*time.Second))
	require.ErrorIs(t, err, processingstore.ErrVectorIndexBuildFenced, "reserved reclaiming generation must not be publishable")
	nextPlan, err := d.S.PrepareVectorIndexUpdate(ctx, claim, src, true, now.Add(6*time.Second))
	require.NoError(t, err)
	assert.NotEqual(t, staged.GenerationID, nextPlan.GenerationID, "PrepareVectorIndexUpdate must not resume a reclaiming generation")
}

// TestVectorIndexClassifiesOversizedDimensionsUnsupported verifies that a valid
// retained vector space above the backend's dimension limit is classified as
// ErrVectorIndexSpaceUnsupported instead of leaving an orphan generation.
func TestVectorIndexClassifiesOversizedDimensionsUnsupported(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := storetest.New(t)
	s, versionID, baseProfile, _ := storetest.SeedEmbeddingCatalog(t, s)
	wideDims := processingstore.MaxSQLiteVectorDimensions + 1
	wideDescriptor := storetest.EmbeddingCatalogDescriptor()
	wideDescriptor.Dimension = wideDims
	wideDescriptor.Fingerprint = ""
	wideDescriptor, err := document.NewEmbeddingDescriptor(wideDescriptor)
	require.NoError(t, err)
	var wideProfileV1 document.ProcessingProfileV1
	require.NoError(t, json.Unmarshal(baseProfile.CanonicalProfile, &wideProfileV1))
	foundOptional := false
	for i := range wideProfileV1.Embeddings {
		if wideProfileV1.Embeddings[i].Name == "optional" {
			wideProfileV1.Embeddings[i].Dimensions = wideDims
			wideProfileV1.Embeddings[i].Descriptor.Fingerprint = wideDescriptor.Fingerprint
			wideProfileV1.Embeddings[i].CompatibilityID = wideDescriptor.CompatibilityID
			foundOptional = true
		}
	}
	require.True(t, foundOptional)
	wideCanonical, wideFingerprints, err := document.CanonicalProfile(wideProfileV1)
	require.NoError(t, err)
	wideProfile := processingstore.ProcessingProfileRecord{
		Fingerprint:                    wideFingerprints.Profile,
		CanonicalProfile:               wideCanonical,
		RenditionRequestFingerprint:    wideFingerprints.RenditionRequest,
		EvidenceLexicalFingerprint:     wideFingerprints.EvidenceLexical,
		RetentionDisclosureFingerprint: wideFingerprints.RetentionDisclosure,
		AttachmentPolicyFingerprint:    wideProfileV1.RetentionDisclosure.AttachmentPolicyFingerprint,
		ConsentFingerprint:             wideProfileV1.RetentionDisclosure.ConsentFingerprint,
		RenditionDisclosureFingerprint: wideProfileV1.Rendition.DisclosureFingerprint,
		TrustBoundary:                  wideProfileV1.RetentionDisclosure.TrustBoundary,
	}
	require.NoError(t, s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		return processingstore.EnsureProcessingProfileTx(ctx, tx, wideProfile, false)
	}))
	wide := storetest.EmbeddingSetFixture(ctx, s, versionID, baseProfile.Fingerprint, document.EmbeddingInputOriginalFile, "optional", "")
	wide.ProcessingProfileFingerprint = wideProfile.Fingerprint
	wide.EmbeddingInputFingerprint = wideFingerprints.EmbeddingInput["optional"]
	wide.VectorSpace = processingstore.EmbeddingVectorSpaceRecord{
		ID:                    wideFingerprints.VectorSpace["optional"],
		ContractVersion:       processingstore.EmbeddingVectorSpaceContractV1,
		Descriptor:            wideDescriptor,
		DescriptorFingerprint: wideDescriptor.Fingerprint,
		CompatibilityID:       wideDescriptor.CompatibilityID,
		Dimensions:            wideDims,
	}
	wide.InputGeneration.ID = storetest.HashVectorIndexTest("wide-input-gen")
	wide.InputGeneration.ProcessingProfileFingerprint = wideProfile.Fingerprint
	values := make([]float64, wideDims)
	values[0] = 1
	canonicalVectors, err := document.NewVectorSetV1(document.VectorSetV1Input{
		VectorSpaceFingerprint: wide.VectorSpace.ID,
		Metric:                 wideDescriptor.Metric,
		Normalization:          wideDescriptor.Normalization,
		Dimension:              wideDims,
		InputKeys:              []string{wide.InputGeneration.Inputs[0].ID},
		InputChecksums:         []string{wide.InputGeneration.Inputs[0].RenderedChecksum},
		Values:                 [][]float64{values},
	})
	require.NoError(t, err)
	payload, payloadChecksum, err := document.EncodeVectorSetV1(canonicalVectors)
	require.NoError(t, err)
	payloadHash := storetest.TestSHA256(payload)
	require.NoError(t, s.WithStorageTx(ctx, func(tx *sql.Tx) error { return s.EnsureBlobTx(ctx, tx, payloadHash, int64(len(payload))) }))
	wide.VectorSet = processingstore.EmbeddingVectorSetRecord{
		ID: payloadChecksum, ContractVersion: processingstore.EmbeddingVectorSetContractV1, VectorSpaceID: wide.VectorSpace.ID,
		PayloadBlobHash: payloadHash, PayloadChecksum: payloadChecksum, Payload: payload,
	}
	wide.ID = storetest.HashVectorIndexTest("wide-embedding-set")
	require.NoError(t, s.StageEmbeddingSet(ctx, wide))
	require.NoError(t, s.PublishEmbeddingHead(ctx, processingstore.EmbeddingHeadRecord{
		FencingToken: 1, Key: processingstore.EmbeddingHeadKey{ContentVersionID: versionID, BindingID: wide.BindingID, InputKind: wide.InputKind},
		SetID: wide.ID, VectorSpaceID: wide.VectorSpace.ID, ProcessingProfileFingerprint: wideProfile.Fingerprint, PublishedAt: storetest.EmbeddingCatalogTime,
	}))
	pending, err := s.VectorIndexPublicationPending(ctx, wide.VectorSpace.ID)
	require.NoError(t, err)
	assert.False(t, pending, "oversized space must not stay pending for recurring publication")

	source, err := s.CaptureVectorIndexSource(ctx, wide.VectorSpace.ID)
	require.NoError(t, err)
	now := time.Now().UTC()
	claim, claimed, err := s.ClaimVectorIndexBuild(ctx, wide.VectorSpace.ID, source.ManifestChecksum, "oversized", now, time.Hour)
	require.NoError(t, err)
	require.True(t, claimed)
	_, err = s.PrepareVectorIndexUpdate(ctx, claim, source, false, now)
	require.ErrorIs(t, err, processingstore.ErrVectorIndexSpaceUnsupported)
	var generations int
	require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM vector_index_generations WHERE vector_space_id=$1`, wide.VectorSpace.ID).Scan(&generations))
	assert.Zero(t, generations, "refused oversized space must not leave an empty generation behind")
}

// TestVectorIndexReclaimRetainsPartialProgressUntilMembershipChanges verifies
// that an abandoned partial build for unchanged source membership survives
// reclamation so later scans retry only missing sets, while membership changes
// make obsolete partial generations reclaimable again.
func TestVectorIndexReclaimRetainsPartialProgressUntilMembershipChanges(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	now := time.Now().UTC()
	d := storetest.NewVectorIndexDocuments(t, storetest.New, 2)
	source, err := d.S.CaptureVectorIndexSource(ctx, d.Space)
	require.NoError(t, err)
	require.Len(t, source.Members, 2)

	// First scan saves only the healthy set and abandons because the other set is unavailable.
	claim1, claimed, err := d.S.ClaimVectorIndexBuild(ctx, d.Space, source.ManifestChecksum, "scan-1", now, time.Hour)
	require.NoError(t, err)
	require.True(t, claimed)
	plan1, err := d.S.PrepareVectorIndexUpdate(ctx, claim1, source, false, now)
	require.NoError(t, err)
	require.True(t, plan1.Created)
	require.Len(t, plan1.Add, 2)
	healthy := plan1.Add[0]
	missing := plan1.Add[1]
	require.NoError(t, d.S.SaveVectorIndexSets(ctx, claim1, plan1.GenerationID, []processingstore.IndexedVectorSet{{
		VectorSetID: healthy.VectorSetID,
		Set:         document.VectorSetV1{VectorSpaceFingerprint: d.Space, Vectors: [][]float32{storetest.VectorIndexQuery(1, 0)}},
	}}, now))
	require.NoError(t, d.S.AbandonVectorIndexBuild(ctx, claim1, now.Add(time.Second)))

	// Reclamation must keep the resumable partial generation while membership is unchanged.
	removed, err := d.S.ReclaimVectorIndexGenerations(ctx, now.Add(2*time.Second))
	require.NoError(t, err)
	assert.Zero(t, removed, "reclamation must retain partial progress for unchanged source membership")
	assert.True(t, vectorIndexGenerationExistsForTest(t, d.S, plan1.GenerationID))

	// A later scan resumes the partial generation and asks only for the missing set.
	claim2, claimed, err := d.S.ClaimVectorIndexBuild(ctx, d.Space, source.ManifestChecksum, "scan-2", now.Add(3*time.Second), time.Hour)
	require.NoError(t, err)
	require.True(t, claimed)
	plan2, err := d.S.PrepareVectorIndexUpdate(ctx, claim2, source, false, now.Add(3*time.Second))
	require.NoError(t, err)
	assert.Equal(t, plan1.GenerationID, plan2.GenerationID)
	require.Len(t, plan2.Add, 1, "already-saved healthy set must not be re-indexed")
	assert.Equal(t, missing.VectorSetID, plan2.Add[0].VectorSetID)
	require.NoError(t, d.S.AbandonVectorIndexBuild(ctx, claim2, now.Add(4*time.Second)))

	// Once membership changes, the abandoned partial generation becomes obsolete and is reclaimed.
	var missingNodeID int64
	require.NoError(t, d.S.DB.QueryRowContext(ctx, `SELECT n.id FROM nodes n
		JOIN embedding_sets e ON e.content_version_id=n.current_version_id
		WHERE e.vector_set_id=$1`, missing.VectorSetID).Scan(&missingNodeID))
	storetest.MustTrash(t, d.S, missingNodeID, corestore.UnconditionalRev)
	removed, err = d.S.ReclaimVectorIndexGenerations(ctx, now.Add(5*time.Second))
	require.NoError(t, err)
	assert.Equal(t, 1, removed, "obsolete partial generation must be reclaimed once membership changes")
	assert.False(t, vectorIndexGenerationExistsForTest(t, d.S, plan1.GenerationID))
}

// checkVectorIndexPurgeFencesLeasedReader verifies that purging an orphan
// canonical vector set while a reader holds a lease bumps the generation's
// revision, preserves the vector space row while the generation exists, and
// reports ErrVectorIndexSourceStale instead of a missing-catalog error.
func checkVectorIndexPurgeFencesLeasedReader(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	ctx := t.Context()
	now := time.Now().UTC()
	d := storetest.NewVectorIndexDocuments(t, open, 2)
	vecs := map[string][][]float32{
		d.Rows[0].SetID: {storetest.VectorIndexQuery(1, 0)},
		d.Rows[1].SetID: {storetest.VectorIndexQuery(0, 1)},
	}
	storetest.PublishVectorIndexForTest(t, d.S, d.Space, now, storetest.VectorIndexPublish{Vectors: vecs})
	lease, err := d.S.AcquireVectorIndexGeneration(ctx, d.Space, "purge-reader", now.Add(time.Second), time.Hour)
	require.NoError(t, err)
	view, err := d.S.OpenVectorIndexView(ctx, lease.Generation)
	require.NoError(t, err)

	// Detach every embedding_sets reference and purge orphan canonical sets.
	require.NoError(t, d.S.WithStorageTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM embedding_heads WHERE vector_space_id=$1`, d.Space); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM embedding_sets WHERE vector_space_id=$1`, d.Space); err != nil {
			return err
		}
		collected, err := d.S.CollectOrphanEmbeddingArtifactsTx(ctx, tx, now.Add(2*time.Second).Format(corestore.TimestampLayout), nil, nil)
		if err != nil {
			return err
		}
		require.Equal(t, 2, collected.VectorSets)
		return nil
	}))

	// The vector space row must remain while the leased generation exists.
	var spaces int
	require.NoError(t, d.S.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM embedding_vector_spaces WHERE vector_space_id=$1`, d.Space).Scan(&spaces))
	assert.Equal(t, 1, spaces, "vector space row must not be collected while a generation still references it")

	_, err = view.Search(ctx, storetest.VectorIndexQuery(1, 0), 2)
	require.ErrorIs(t, err, processingstore.ErrVectorIndexSourceStale)
	_, err = view.SearchRows(ctx, storetest.VectorIndexQuery(1, 0), d.Rows)
	require.ErrorIs(t, err, processingstore.ErrVectorIndexSourceStale)
	_, err = view.RowVectors(ctx, d.Rows)
	require.ErrorIs(t, err, processingstore.ErrVectorIndexSourceStale)
}

// checkVectorIndexSearchRowsAndSimilarRowsExactPostgres verifies that
// SearchRows and SearchSimilarRows read selected chunks directly and score
// them exactly in Go instead of relying on HNSW's bounded iterative scan.
func checkVectorIndexSearchRowsAndSimilarRowsExactPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	ctx := t.Context()
	setup, owner, login := storetest.NewTemplateDatabase(t)
	// Keep approximate scans constrained while exact row searches must score
	// all 80 rows, beyond the initial HNSW search size of 40. The scan limit
	// does not guarantee any particular row is absent: pgvector can still
	// return candidates it discovered before reaching the limit.
	var dbName string
	require.NoError(t, setup.QueryRowContext(ctx, `SELECT current_database()`).Scan(&dbName))
	quotedDB := pgx.Identifier{dbName}.Sanitize()
	for _, setting := range []string{
		`SET hnsw.max_scan_tuples = 1`,
		`SET enable_seqscan = off`,
		`SET enable_sort = off`,
	} {
		_, err := setup.ExecContext(ctx, `ALTER DATABASE `+quotedDB+` `+setting)
		require.NoError(t, err)
	}
	s := storetest.OpenPostgresStore(t, owner, login)
	d := storetest.NewVectorIndexDocuments(t, func(*testing.T) *store.Store { return s }, 80)
	vecs := make(map[string][][]float32, len(d.Rows))
	for i, row := range d.Rows {
		angle := float64(i) * (math.Pi / float64(len(d.Rows)))
		vecs[row.SetID] = [][]float32{storetest.VectorIndexQuery(float32(math.Cos(angle)), float32(math.Sin(angle)))}
	}
	gen := storetest.PublishVectorIndexForTest(t, d.S, d.Space, time.Now().UTC(), storetest.VectorIndexPublish{Vectors: vecs})
	view, err := d.S.OpenVectorIndexView(ctx, gen)
	require.NoError(t, err)

	// Limit validation on PostgreSQL must not print "outside 1..0".
	_, err = view.Search(ctx, storetest.VectorIndexQuery(1, 0), 0)
	require.ErrorContains(t, err, "must be at least 1")

	// A whole-generation search with one result selects the nearest row.
	// Scoping to the farthest row must instead score that row directly,
	// rather than filtering a limited whole-generation result afterward.
	nearest, err := view.Search(ctx, storetest.VectorIndexQuery(1, 0), 1)
	require.NoError(t, err)
	require.Len(t, nearest, 1)
	assert.Equal(t, d.Rows[0], nearest[0].RowIdentity)

	farthest := d.Rows[len(d.Rows)-1]
	farthestAngle := float64(len(d.Rows)-1) * (math.Pi / float64(len(d.Rows)))
	wantFarthestScore := math.Cos(farthestAngle)
	singleRowHits, err := view.SearchRows(ctx, storetest.VectorIndexQuery(1, 0), []vectorindex.RowIdentity{farthest})
	require.NoError(t, err)
	require.Len(t, singleRowHits, 1, "SearchRows must score the single farthest row directly")
	assert.Equal(t, farthest, singleRowHits[0].RowIdentity)
	assert.InDelta(t, wantFarthestScore, singleRowHits[0].Score, 1e-2)

	singleSimilarHits, err := view.SearchSimilarRows(ctx, d.Rows[:1], []vectorindex.RowIdentity{farthest})
	require.NoError(t, err)
	require.Len(t, singleSimilarHits, 1, "SearchSimilarRows must score the single farthest row directly")
	assert.Equal(t, farthest, singleSimilarHits[0].RowIdentity)
	assert.InDelta(t, wantFarthestScore, singleSimilarHits[0].Score, 1e-2)

	hits, err := view.SearchRows(ctx, storetest.VectorIndexQuery(1, 0), d.Rows)
	require.NoError(t, err)
	require.Len(t, hits, len(d.Rows), "SearchRows must score every selected row regardless of hnsw.max_scan_tuples")
	for i, hit := range hits {
		assert.Equal(t, d.Rows[i], hit.RowIdentity)
		wantScore := math.Cos(float64(i) * math.Pi / float64(len(d.Rows)))
		assert.InDelta(t, wantScore, hit.Score, 1e-2)
	}

	similar, err := view.SearchSimilarRows(ctx, d.Rows[:2], d.Rows[2:])
	require.NoError(t, err)
	require.Len(t, similar, len(d.Rows)-2, "SearchSimilarRows must score every candidate row exactly")
	// Of the two source rows, row 1 is closer to every candidate on the arc.
	for i, hit := range similar {
		assert.Equal(t, d.Rows[i+2], hit.RowIdentity)
		wantScore := math.Cos(float64(i+1) * math.Pi / float64(len(d.Rows)))
		assert.InDelta(t, wantScore, hit.Score, 1e-2)
	}
}

// checkVectorIndexOrphanKitReclaimPostgres verifies that PostgreSQL's
// ReclaimVectorIndexGenerations sweeps a Kit-only orphan that was already
// marked state='retired' before crashing prior to dropping its chunk table and
// stamps, and does not double-count the completed tombstone afterward.
func checkVectorIndexOrphanKitReclaimPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	ctx := t.Context()
	now := time.Now().UTC()
	d := storetest.NewVectorIndexDocuments(t, storetest.NewPostgresQueryStore, 1)
	gen := storetest.PublishVectorIndexForTest(t, d.S, d.Space, now, storetest.VectorIndexPublish{
		Vectors: map[string][][]float32{d.Rows[0].SetID: {storetest.VectorIndexQuery(1, 0)}},
	})
	var kitID int64
	require.NoError(t, d.S.DB.QueryRowContext(ctx, `SELECT id FROM vector_store_generations WHERE gen_key=$1`, gen.ID).Scan(&kitID))
	chunkTable := pgx.Identifier{pgschema.VectorSchema(d.S.PostgresSchema), fmt.Sprintf("vector_store_chunks_g%d", kitID)}.Sanitize()

	// Simulate an interrupted reclaim where state='retired' committed before
	// dropping the chunk table/stamps, and catalog metadata was deleted.
	_, err := d.S.WriteDB.ExecContext(ctx, `UPDATE vector_store_generations SET state='retired' WHERE gen_key=$1`, gen.ID)
	require.NoError(t, err)
	_, err = d.S.WriteDB.ExecContext(ctx, `DELETE FROM vector_index_heads WHERE vector_space_id=$1`, d.Space)
	require.NoError(t, err)
	_, err = d.S.WriteDB.ExecContext(ctx, `DELETE FROM vector_index_sets WHERE generation_id=$1`, gen.ID)
	require.NoError(t, err)
	_, err = d.S.WriteDB.ExecContext(ctx, `DELETE FROM vector_index_generations WHERE generation_id=$1`, gen.ID)
	require.NoError(t, err)

	var existsBefore bool
	require.NoError(t, d.S.DB.QueryRowContext(ctx, `SELECT to_regclass($1) IS NOT NULL`, chunkTable).Scan(&existsBefore))
	require.True(t, existsBefore, "chunk table must exist before orphan reclaim")

	removed, err := d.S.ReclaimVectorIndexGenerations(ctx, now.Add(time.Minute))
	require.NoError(t, err)
	assert.Equal(t, 1, removed)

	var existsAfter bool
	require.NoError(t, d.S.DB.QueryRowContext(ctx, `SELECT to_regclass($1) IS NOT NULL`, chunkTable).Scan(&existsAfter))
	assert.False(t, existsAfter, "orphaned PostgreSQL chunk table must be dropped even if state was already retired")

	removedAgain, err := d.S.ReclaimVectorIndexGenerations(ctx, now.Add(2*time.Minute))
	require.NoError(t, err)
	assert.Zero(t, removedAgain, "completed PostgreSQL retired tombstone must not be swept again")
}

// checkVectorIndexHalfvecOverflowPostgres verifies that valid retained L2
// vectors whose magnitude exceeds pgvector halfvec range (65504) are classified
// as ErrVectorIndexSpaceUnsupported, that recording the unsupported outcome
// clears VectorIndexPublicationPending until authoritative membership changes,
// and that publishing valid membership clears the recorded row.
func checkVectorIndexHalfvecOverflowPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	ctx := t.Context()
	now := time.Now().UTC()
	d := storetest.NewVectorIndexDocuments(t, storetest.NewPostgresQueryStore, 2)
	_, err := d.S.WriteDB.ExecContext(ctx, `UPDATE embedding_vector_spaces SET metric=$1, normalization=$2 WHERE vector_space_id=$3`,
		document.VectorMetricL2, document.VectorNormalizationNone, d.Space)
	require.NoError(t, err)
	source, err := d.S.CaptureVectorIndexSource(ctx, d.Space)
	require.NoError(t, err)
	pending, err := d.S.VectorIndexPublicationPending(ctx, d.Space)
	require.NoError(t, err)
	require.True(t, pending, "unpublished in-dimension space must initially be pending")

	claim, claimed, err := d.S.ClaimVectorIndexBuild(ctx, d.Space, source.ManifestChecksum, "overflow", now, time.Hour)
	require.NoError(t, err)
	require.True(t, claimed)
	plan, err := d.S.PrepareVectorIndexUpdate(ctx, claim, source, false, now)
	require.NoError(t, err)
	huge := make([]float32, len(storetest.VectorIndexQuery(1, 0)))
	huge[0] = 70000
	err = d.S.SaveVectorIndexSets(ctx, claim, plan.GenerationID, []processingstore.IndexedVectorSet{{
		VectorSetID: d.Rows[0].SetID,
		Set:         document.VectorSetV1{VectorSpaceFingerprint: d.Space, Vectors: [][]float32{huge}},
	}}, now)
	require.ErrorIs(t, err, processingstore.ErrVectorIndexSpaceUnsupported)

	// Recording the unsupported outcome for this exact source manifest allows
	// idle shutdown (VectorIndexPublicationPending becomes false).
	require.NoError(t, d.S.RecordVectorIndexUnsupportedSpace(ctx, claim, err.Error(), now))
	require.NoError(t, d.S.AbandonVectorIndexBuild(ctx, claim, now))
	pending, err = d.S.VectorIndexPublicationPending(ctx, d.Space)
	require.NoError(t, err)
	assert.False(t, pending, "recorded unsupported halfvec space must not stay pending for unchanged membership")

	// Trashing the offending document changes source membership, which must
	// immediately re-enable pending work and clear the recorded row once
	// the remaining valid membership publishes.
	var firstNodeID int64
	require.NoError(t, d.S.DB.QueryRowContext(ctx, `SELECT cv.node_id FROM embedding_sets es
		JOIN content_versions cv ON cv.version_id=es.content_version_id
		WHERE es.vector_set_id=$1`, d.Rows[0].SetID).Scan(&firstNodeID))
	storetest.MustTrash(t, d.S, firstNodeID, corestore.UnconditionalRev)
	pending, err = d.S.VectorIndexPublicationPending(ctx, d.Space)
	require.NoError(t, err)
	assert.True(t, pending, "authoritative membership change must re-enable publication")

	storetest.PublishVectorIndexForTest(t, d.S, d.Space, now.Add(time.Second), storetest.VectorIndexPublish{
		Vectors: map[string][][]float32{d.Rows[1].SetID: {storetest.VectorIndexQuery(1, 0)}},
	})
	var remaining int
	require.NoError(t, d.S.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM vector_index_unsupported_spaces WHERE vector_space_id=$1`, d.Space).Scan(&remaining))
	assert.Zero(t, remaining, "publishing a valid generation must clear vector_index_unsupported_spaces")
}

// checkVectorIndexBrowseSnapshotConsistency verifies that photo browsing's
// withLexicalGenerationRead passes its active transaction through RowVectorsTx
// (including PostgreSQL's ReadChunksTx) so concurrent in-place vector updates
// do not drop vectors from the browsing snapshot.
func checkVectorIndexBrowseSnapshotConsistency(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	ctx := t.Context()
	now := time.Now().UTC()
	d := storetest.NewVectorIndexDocuments(t, newStore, 2)
	gen := storetest.PublishVectorIndexForTest(t, d.S, d.Space, now, storetest.VectorIndexPublish{
		Vectors: map[string][][]float32{
			d.Rows[0].SetID: {storetest.VectorIndexQuery(1, 0)},
			d.Rows[1].SetID: {storetest.VectorIndexQuery(0, 1)},
		},
	})
	var secondNodeID int64
	require.NoError(t, d.S.DB.QueryRowContext(ctx, `SELECT cv.node_id FROM embedding_sets es
		JOIN content_versions cv ON cv.version_id=es.content_version_id
		WHERE es.vector_set_id=$1`, d.Rows[1].SetID).Scan(&secondNodeID))

	err := d.S.WithLexicalGenerationRead(ctx, func(q corestore.MetadataQuerier, _ processingstore.LexicalGeneration) error {
		tx, ok := q.(*sql.Tx)
		require.True(t, ok, "withLexicalGenerationRead must supply a *sql.Tx so RowVectorsTx stays in the browsing snapshot")
		reader, err := d.S.OpenVectorReader(ctx, tx, map[string]string{d.Space: gen.ID})
		require.NoError(t, err)
		defer func() { require.NoError(t, reader.Close(ctx)) }()
		require.Len(t, reader.Indexes, 1)

		// Concurrently trash row 1 and republish the generation in place
		// (removing row 1 from both vector_index_sets and Kit's chunks) while
		// the browsing transaction stays open.
		_, _, trashErr := d.S.Trash(ctx, secondNodeID, corestore.UnconditionalRev)
		require.NoError(t, trashErr)
		storetest.PublishVectorIndexForTest(t, d.S, d.Space, now.Add(time.Second), storetest.VectorIndexPublish{
			Owner:   "concurrent-browse-publisher",
			Vectors: map[string][][]float32{d.Rows[0].SetID: {storetest.VectorIndexQuery(1, 0)}},
		})

		// The browsing transaction must still see BOTH rows from its snapshot.
		got, err := reader.Indexes[0].RowVectorsTx(ctx, tx, d.Rows)
		require.NoError(t, err)
		require.Len(t, got, 2, "RowVectorsTx inside withLexicalGenerationRead must read the browsing snapshot even after concurrent row removal")
		require.Contains(t, got, d.Rows[0])
		require.Contains(t, got, d.Rows[1])
		return nil
	})
	require.NoError(t, err)
}

// TestVectorIndexUnleasedReclaimingRowVectorsAndOrphanKitReclaim verifies that:
// (1) an unleased view (expectedRevision == 0) never queries a dropped vec0
// table once reclaiming=1 is set, and
// (2) ReclaimVectorIndexGenerations drops orphaned vector_store_generations
// rows absent from vector_index_generations.
func TestVectorIndexUnleasedReclaimingRowVectorsAndOrphanKitReclaim(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	now := time.Now().UTC()
	d := storetest.NewVectorIndexDocuments(t, storetest.New, 1)
	gen := storetest.PublishVectorIndexForTest(t, d.S, d.Space, now, storetest.VectorIndexPublish{
		Vectors: map[string][][]float32{d.Rows[0].SetID: {storetest.VectorIndexQuery(1, 0)}},
	})
	// Open an unleased view (expectedRevision == 0).
	unleased := gen
	unleased.Revision = 0
	view, err := d.S.OpenVectorIndexView(ctx, unleased)
	require.NoError(t, err)

	// Mark reclaiming=1 and drop the underlying vec0 table, simulating mid-reclaim.
	var ord int64
	require.NoError(t, d.S.DB.QueryRowContext(ctx, `SELECT ordinal FROM vector_store_generations WHERE gen_key=$1`, gen.ID).Scan(&ord))
	_, err = d.S.WriteDB.ExecContext(ctx, fmt.Sprintf(`DROP TABLE vector_store_v%d`, ord))
	require.NoError(t, err)
	_, err = d.S.WriteDB.ExecContext(ctx, `UPDATE vector_index_generations SET reclaiming=1 WHERE generation_id=$1`, gen.ID)
	require.NoError(t, err)

	rows, err := view.RowVectors(ctx, d.Rows)
	require.NoError(t, err, "unleased RowVectors must return empty map instead of no-such-table during reclaim")
	assert.Empty(t, rows)
	_, err = view.Search(ctx, storetest.VectorIndexQuery(1, 0), 1)
	require.ErrorIs(t, err, processingstore.ErrVectorIndexSourceStale)

	// Simulate an interrupted reclaim where Kit already marked state='retired'
	// before crashing prior to dropping chunks/stamps, and verify
	// ReclaimVectorIndexGenerations still sweeps the leaked storage.
	_, err = d.S.WriteDB.ExecContext(ctx, `UPDATE vector_store_generations SET state='retired' WHERE gen_key=$1`, gen.ID)
	require.NoError(t, err)
	_, err = d.S.WriteDB.ExecContext(ctx, `DELETE FROM vector_index_heads WHERE vector_space_id=$1`, d.Space)
	require.NoError(t, err)
	_, err = d.S.WriteDB.ExecContext(ctx, `DELETE FROM vector_index_sets WHERE generation_id=$1`, gen.ID)
	require.NoError(t, err)
	_, err = d.S.WriteDB.ExecContext(ctx, `DELETE FROM vector_index_generations WHERE generation_id=$1`, gen.ID)
	require.NoError(t, err)
	removed, err := d.S.ReclaimVectorIndexGenerations(ctx, now.Add(time.Minute))
	require.NoError(t, err)
	assert.Equal(t, 1, removed)
	var state string
	require.NoError(t, d.S.DB.QueryRowContext(ctx, `SELECT state FROM vector_store_generations WHERE gen_key=$1`, gen.ID).Scan(&state))
	assert.Equal(t, "retired", state, "orphaned Kit generation must remain retired")
	var chunksLeft int
	require.NoError(t, d.S.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM vector_store_chunks WHERE ordinal=$1`, ord).Scan(&chunksLeft))
	assert.Zero(t, chunksLeft, "orphaned Kit chunks must be deleted even if state was already retired")
	removedAgain, err := d.S.ReclaimVectorIndexGenerations(ctx, now.Add(2*time.Minute))
	require.NoError(t, err)
	assert.Zero(t, removedAgain, "completed retired tombstone with no physical storage must not be counted again")
}

// checkVectorIndexPhotoReaderSurvivesReclaim verifies that opening a photo
// vector reader protects its selected generation from retirement and cleanup
// until the reader closes, so concurrent trashing of the last eligible
// document and reclamation cannot drop a PostgreSQL chunk table mid-read.
func checkVectorIndexPhotoReaderSurvivesReclaim(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	ctx := t.Context()
	now := time.Now().UTC()
	d := storetest.NewVectorIndexDocuments(t, newStore, 1)
	gen := storetest.PublishVectorIndexForTest(t, d.S, d.Space, now, storetest.VectorIndexPublish{
		Vectors: map[string][][]float32{
			d.Rows[0].SetID: {storetest.VectorIndexQuery(1, 0)},
		},
	})
	var nodeID int64
	require.NoError(t, d.S.DB.QueryRowContext(ctx, `SELECT cv.node_id FROM embedding_sets es
		JOIN content_versions cv ON cv.version_id=es.content_version_id
		WHERE es.vector_set_id=$1`, d.Rows[0].SetID).Scan(&nodeID))

	err := d.S.WithLexicalGenerationRead(ctx, func(q corestore.MetadataQuerier, _ processingstore.LexicalGeneration) error {
		tx, ok := q.(*sql.Tx)
		require.True(t, ok)
		reader, err := d.S.OpenVectorReader(ctx, tx, map[string]string{d.Space: gen.ID})
		require.NoError(t, err)
		require.Len(t, reader.Indexes, 1)

		// Trash the last eligible document, retire the empty head, and run
		// cleanup between opening the reader and loading its vectors.
		_, _, trashErr := d.S.Trash(ctx, nodeID, corestore.UnconditionalRev)
		require.NoError(t, trashErr)
		require.NoError(t, d.S.RetireEmptyVectorIndexHead(ctx, d.Space, now.Add(time.Second)))
		removed, reclaimErr := d.S.ReclaimVectorIndexGenerations(ctx, now.Add(2*time.Second))
		require.NoError(t, reclaimErr)
		if d.S.PostgresSchema != "" {
			assert.Zero(t, removed, "PostgreSQL photo vector reader lease must prevent reclamation while open")
		}

		got, err := reader.Indexes[0].RowVectorsTx(ctx, tx, d.Rows)
		require.NoError(t, err, "photo vector read must survive retirement and cleanup between open and load")
		require.Contains(t, got, d.Rows[0])

		require.NoError(t, reader.Close(ctx))
		return nil
	})
	require.NoError(t, err)

	if d.S.PostgresSchema != "" {
		removed, err := d.S.ReclaimVectorIndexGenerations(ctx, now.Add(3*time.Second))
		require.NoError(t, err)
		assert.Equal(t, 1, removed, "closing the photo vector reader must release its lease so cleanup reclaims the retired generation")
	}
}

// checkVectorIndexIncrementalUpdateReplacesMissingStorage verifies that when an
// active generation's physical vector storage table disappears (while stamps
// and chunk mappings survive), a routine incremental addition (rebuild=false)
// allocates a fresh replacement generation instead of letting EnsureGeneration
// recreate an empty table underneath stale stamps/rowid mappings.
func checkVectorIndexIncrementalUpdateReplacesMissingStorage(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	ctx := t.Context()
	now := time.Now().UTC()
	d := storetest.NewVectorIndexDocuments(t, newStore, 2)

	// Start with only document 0 live by trashing document 1 first, then
	// publish generation G1 with vector A = (1, 0, ...).
	var node1 int64
	require.NoError(t, d.S.DB.QueryRowContext(ctx, `SELECT cv.node_id FROM embedding_sets es
		JOIN content_versions cv ON cv.version_id=es.content_version_id
		WHERE es.vector_set_id=$1`, d.Rows[1].SetID).Scan(&node1))
	storetest.MustTrash(t, d.S, node1, corestore.UnconditionalRev)

	vecA := storetest.VectorIndexQuery(1, 0)
	vecB := storetest.VectorIndexQuery(0, 1)
	g1 := storetest.PublishVectorIndexForTest(t, d.S, d.Space, now, storetest.VectorIndexPublish{
		Vectors: map[string][][]float32{d.Rows[0].SetID: {vecA}},
	})

	// Drop the active generation's physical vector table while leaving
	// vector_store_generations, vector_store_stamps, and SQLite
	// vector_store_chunks intact.
	if d.S.PostgresSchema != "" {
		var kitGenID int64
		require.NoError(t, d.S.DB.QueryRowContext(ctx, `SELECT id FROM vector_store_generations WHERE gen_key=$1`, g1.ID).Scan(&kitGenID))
		chunksTable := pgx.Identifier{pgschema.VectorSchema(d.S.PostgresSchema), fmt.Sprintf("vector_store_chunks_g%d", kitGenID)}.Sanitize()
		_, err := d.S.WriteDB.ExecContext(ctx, `DROP TABLE `+chunksTable)
		require.NoError(t, err)
	} else {
		var ordinal int64
		require.NoError(t, d.S.DB.QueryRowContext(ctx, `SELECT ordinal FROM vector_store_generations WHERE gen_key=$1`, g1.ID).Scan(&ordinal))
		_, err := d.S.WriteDB.ExecContext(ctx, fmt.Sprintf(`DROP TABLE vector_store_v%d`, ordinal))
		require.NoError(t, err)
	}

	// Restore document 1 so membership grows from {A} to {A, B}, then run a
	// routine incremental update (rebuild=false).
	_, _, err := d.S.Restore(ctx, node1, corestore.UnconditionalRev)
	require.NoError(t, err)
	source, err := d.S.CaptureVectorIndexSource(ctx, d.Space)
	require.NoError(t, err)
	require.Len(t, source.Members, 2)

	claim, claimed, err := d.S.ClaimVectorIndexBuild(ctx, d.Space, source.ManifestChecksum, "incremental-recovery", now.Add(time.Second), time.Hour)
	require.NoError(t, err)
	require.True(t, claimed)
	plan, err := d.S.PrepareVectorIndexUpdate(ctx, claim, source, false, now.Add(time.Second))
	require.NoError(t, err)
	require.NotEqual(t, g1.ID, plan.GenerationID, "routine update must replace a generation whose physical table is missing")
	require.True(t, plan.Created)
	require.Len(t, plan.Add, 2, "replacement generation must re-add both A and B instead of trusting stale stamps")

	bySet := map[string][][]float32{
		d.Rows[0].SetID: {vecA},
		d.Rows[1].SetID: {vecB},
	}
	sets := make([]processingstore.IndexedVectorSet, 0, len(plan.Add))
	for _, member := range plan.Add {
		sets = append(sets, processingstore.IndexedVectorSet{
			VectorSetID: member.VectorSetID,
			Set:         document.VectorSetV1{VectorSpaceFingerprint: d.Space, Vectors: bySet[member.VectorSetID]},
		})
	}
	require.NoError(t, d.S.SaveVectorIndexSets(ctx, claim, plan.GenerationID, sets, now.Add(2*time.Second)))
	g2, err := d.S.PublishVectorIndexGeneration(ctx, claim, plan.GenerationID, now.Add(2*time.Second))
	require.NoError(t, err)
	require.Equal(t, plan.GenerationID, g2.ID)

	view, err := d.S.OpenVectorIndexView(ctx, g2)
	require.NoError(t, err)
	hitsA, err := view.Search(ctx, vecA, 2)
	require.NoError(t, err)
	require.Len(t, hitsA, 2)
	assert.Equal(t, d.Rows[0], hitsA[0].RowIdentity, "document A must keep its own vector after recovery")
	assert.InDelta(t, 1.0, hitsA[0].Score, 1e-2)
	assert.Equal(t, d.Rows[1], hitsA[1].RowIdentity, "document B must keep its own vector after recovery")
	assert.InDelta(t, 0.0, hitsA[1].Score, 1e-2)
}

// checkVectorIndexResumeRejectsPartialStorageLoss verifies that an interrupted
// building generation whose physical chunk rows or SQLite chunk mappings were
// lost while its table and vector_store_stamps survived is never resumed (even
// by an explicit rebuild) and is instead replaced and reclaimed.
func checkVectorIndexResumeRejectsPartialStorageLoss(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	ctx := t.Context()
	now := time.Now().UTC()
	d := storetest.NewVectorIndexDocuments(t, newStore, 2)

	source, err := d.S.CaptureVectorIndexSource(ctx, d.Space)
	require.NoError(t, err)
	require.Len(t, source.Members, 2)

	vecA := storetest.VectorIndexQuery(1, 0)
	vecB := storetest.VectorIndexQuery(0, 1)
	bySet := map[string][][]float32{
		d.Rows[0].SetID: {vecA},
		d.Rows[1].SetID: {vecB},
	}

	// Start a build for {A, B}, save only A, and leave the generation unpublished.
	firstClaim, claimed, err := d.S.ClaimVectorIndexBuild(ctx, d.Space, source.ManifestChecksum, "interrupted-builder", now, time.Minute)
	require.NoError(t, err)
	require.True(t, claimed)
	partial, err := d.S.PrepareVectorIndexUpdate(ctx, firstClaim, source, true, now)
	require.NoError(t, err)
	require.True(t, partial.Created)
	require.Len(t, partial.Add, 2)
	require.NoError(t, d.S.SaveVectorIndexSets(ctx, firstClaim, partial.GenerationID, []processingstore.IndexedVectorSet{{
		VectorSetID: d.Rows[0].SetID,
		Set:         document.VectorSetV1{VectorSpaceFingerprint: d.Space, Vectors: bySet[d.Rows[0].SetID]},
	}}, now.Add(time.Second)))

	// Remove A's physical chunk storage while keeping the physical table and A's
	// vector_store_stamps row intact.
	if d.S.PostgresSchema != "" {
		var kitGenID int64
		require.NoError(t, d.S.DB.QueryRowContext(ctx, `SELECT id FROM vector_store_generations WHERE gen_key=$1`, partial.GenerationID).Scan(&kitGenID))
		chunksTable := pgx.Identifier{pgschema.VectorSchema(d.S.PostgresSchema), fmt.Sprintf("vector_store_chunks_g%d", kitGenID)}.Sanitize()
		_, err = d.S.WriteDB.ExecContext(ctx, `DELETE FROM `+chunksTable)
		require.NoError(t, err)
	} else {
		var ordinal int64
		require.NoError(t, d.S.DB.QueryRowContext(ctx, `SELECT ordinal FROM vector_store_generations WHERE gen_key=$1`, partial.GenerationID).Scan(&ordinal))
		_, err = d.S.WriteDB.ExecContext(ctx, `DELETE FROM vector_store_chunks WHERE ordinal=$1`, ordinal)
		require.NoError(t, err)
	}

	// Once the interrupted build lease expires, a retry/explicit rebuild must
	// reject the damaged building generation and re-add both A and B into a new one.
	retryAt := now.Add(2 * time.Minute)
	secondClaim, claimed, err := d.S.ClaimVectorIndexBuild(ctx, d.Space, source.ManifestChecksum, "recovery-builder", retryAt, time.Hour)
	require.NoError(t, err)
	require.True(t, claimed)
	retry, err := d.S.PrepareVectorIndexUpdate(ctx, secondClaim, source, true, retryAt)
	require.NoError(t, err)
	require.NotEqual(t, partial.GenerationID, retry.GenerationID, "must not resume a building generation whose chunk coverage was lost")
	require.True(t, retry.Created)
	require.Len(t, retry.Add, 2, "fresh replacement generation must re-add both A and B")

	sets := make([]processingstore.IndexedVectorSet, 0, len(retry.Add))
	for _, member := range retry.Add {
		sets = append(sets, processingstore.IndexedVectorSet{
			VectorSetID: member.VectorSetID,
			Set:         document.VectorSetV1{VectorSpaceFingerprint: d.Space, Vectors: bySet[member.VectorSetID]},
		})
	}
	require.NoError(t, d.S.SaveVectorIndexSets(ctx, secondClaim, retry.GenerationID, sets, retryAt.Add(time.Second)))
	published, err := d.S.PublishVectorIndexGeneration(ctx, secondClaim, retry.GenerationID, retryAt.Add(time.Second))
	require.NoError(t, err)
	require.Equal(t, retry.GenerationID, published.ID)

	intact, err := d.S.VectorIndexGenerationIntact(ctx, published.ID)
	require.NoError(t, err)
	assert.True(t, intact)

	view, err := d.S.OpenVectorIndexView(ctx, published)
	require.NoError(t, err)
	hitsA, err := view.Search(ctx, vecA, 2)
	require.NoError(t, err)
	require.Len(t, hitsA, 2)
	assert.Equal(t, d.Rows[0], hitsA[0].RowIdentity)
	assert.InDelta(t, 1.0, hitsA[0].Score, 1e-2)
	assert.Equal(t, d.Rows[1], hitsA[1].RowIdentity)
	assert.InDelta(t, 0.0, hitsA[1].Score, 1e-2)

	reclaimed, err := d.S.ReclaimVectorIndexGenerations(ctx, retryAt.Add(2*time.Second))
	require.NoError(t, err)
	assert.GreaterOrEqual(t, reclaimed, 1, "damaged unpublished generation must be reclaimed")
	assert.False(t, vectorIndexGenerationExistsForTest(t, d.S, partial.GenerationID))
}
