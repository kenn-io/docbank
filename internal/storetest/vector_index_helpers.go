package storetest

import (
	"context"
	"database/sql"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
)

// CountVectorSourceCaptures counts full membership scans on the read pool.
func CountVectorSourceCaptures(t *testing.T, s *store.Store) *atomic.Int64 {
	t.Helper()
	var captures atomic.Int64
	release := make(chan struct{})
	close(release)
	readDB := s.DB
	s.DB = sql.OpenDB(PhotoSearchBeginConnector{Db: readDB, Start: func() {}, Release: release, Query: func(_ context.Context, query string) {
		if strings.Contains(query, "JOIN embedding_vector_sets") {
			captures.Add(1)
		}
	}})
	t.Cleanup(func() {
		require.NoError(t, s.DB.Close())
		require.NoError(t, readDB.Close())
	})
	return &captures
}

// VectorIndexPublish configures publishVectorIndexForTest.
type VectorIndexPublish struct {
	// Vectors supplies the rows of a vector set by its ID. Other sets get
	// synthetic rows shaped by their catalog rows and vector space.
	Vectors map[string][][]float32
	// Rebuild publishes a new generation instead of updating the head.
	Rebuild bool
	// Owner names the build claim; the default is "test-index".
	Owner string
}

// PublishVectorIndexForTest indexes a space's current membership through the
// worker's update path and publishes it.
func PublishVectorIndexForTest(tb testing.TB, s *store.Store, space string, at time.Time, options VectorIndexPublish) processingstore.VectorIndexGenerationRecord {
	tb.Helper()
	ctx := tb.Context()
	if options.Owner == "" {
		options.Owner = "test-index"
	}
	source, err := s.CaptureVectorIndexSource(ctx, space)
	require.NoError(tb, err)
	claim, claimed, err := s.ClaimVectorIndexBuild(ctx, space, source.ManifestChecksum, options.Owner, at, time.Hour)
	require.NoError(tb, err)
	require.True(tb, claimed)
	plan := StageVectorIndexForTest(tb, s, claim, source, at, options)
	record, err := s.PublishVectorIndexGeneration(ctx, claim, plan.GenerationID, at)
	require.NoError(tb, err)
	return record
}

// StageVectorIndexForTest brings a generation to the claimed source without
// publishing it, and returns the update it applied.
func StageVectorIndexForTest(tb testing.TB, s *store.Store, claim processingstore.VectorIndexBuildClaim, source processingstore.VectorIndexSource, at time.Time, options VectorIndexPublish) processingstore.VectorIndexUpdate {
	tb.Helper()
	ctx := tb.Context()
	plan, err := s.PrepareVectorIndexUpdate(ctx, claim, source, options.Rebuild, at)
	require.NoError(tb, err)
	require.NoError(tb, s.RemoveVectorIndexSets(ctx, claim, plan.GenerationID, plan.Remove, at))
	sets := make([]processingstore.IndexedVectorSet, 0, len(plan.Add))
	for _, member := range plan.Add {
		rows, ok := options.Vectors[member.VectorSetID]
		if !ok {
			rows = syntheticVectorRowsForTest(tb, s, plan.VectorSpace, member.VectorSetID)
		}
		sets = append(sets, processingstore.IndexedVectorSet{VectorSetID: member.VectorSetID,
			Set: document.VectorSetV1{VectorSpaceFingerprint: source.VectorSpaceID, Vectors: rows}})
	}
	require.NoError(tb, s.SaveVectorIndexSets(ctx, claim, plan.GenerationID, sets, at))
	return plan
}

// syntheticVectorRowsForTest gives each catalog row of a vector set a distinct
// valid vector in the space: row i is (i+1, 2, 3, ...), unit length when the
// space requires it.
func syntheticVectorRowsForTest(tb testing.TB, s *store.Store, space processingstore.EmbeddingVectorSpaceRecord, setID string) [][]float32 {
	tb.Helper()
	var count int
	require.NoError(tb, s.DB.QueryRowContext(tb.Context(),
		`SELECT COUNT(*) FROM embedding_vector_rows WHERE vector_set_id=$1`, setID).Scan(&count))
	require.Positive(tb, count, "vector set %s has no catalog rows", setID)
	rows := make([][]float32, count)
	for i := range rows {
		row := make([]float32, space.Dimensions)
		for d := range row {
			row[d] = float32(d + 1)
		}
		row[0] = float32(i + 1)
		if space.Normalization == document.VectorNormalizationUnitLength {
			row = processingstore.UnitLength(row)
		}
		rows[i] = row
	}
	return rows
}
