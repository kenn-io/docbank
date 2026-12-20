package store

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/document"
)

// vectorIndexPublish configures publishVectorIndexForTest.
type vectorIndexPublish struct {
	// Vectors supplies the rows of a vector set by its ID. Other sets get
	// synthetic rows shaped by their catalog rows and vector space.
	Vectors map[string][][]float32
	// Rebuild publishes a new generation instead of updating the head.
	Rebuild bool
	// Owner names the build claim; the default is "test-index".
	Owner string
}

// publishVectorIndexForTest indexes a space's current membership through the
// worker's update path and publishes it.
func publishVectorIndexForTest(tb testing.TB, s *Store, space string, at time.Time, options vectorIndexPublish) VectorIndexGenerationRecord {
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
	plan := stageVectorIndexForTest(tb, s, claim, source, at, options)
	record, err := s.PublishVectorIndexGeneration(ctx, claim, plan.GenerationID, at)
	require.NoError(tb, err)
	return record
}

// stageVectorIndexForTest brings a generation to the claimed source without
// publishing it, and returns the update it applied.
func stageVectorIndexForTest(tb testing.TB, s *Store, claim VectorIndexBuildClaim, source VectorIndexSource, at time.Time, options vectorIndexPublish) VectorIndexUpdate {
	tb.Helper()
	ctx := tb.Context()
	plan, err := s.PrepareVectorIndexUpdate(ctx, claim, source, options.Rebuild, at)
	require.NoError(tb, err)
	require.NoError(tb, s.RemoveVectorIndexSets(ctx, claim, plan.GenerationID, plan.Remove, at))
	sets := make([]IndexedVectorSet, 0, len(plan.Add))
	for _, member := range plan.Add {
		rows, ok := options.Vectors[member.VectorSetID]
		if !ok {
			rows = syntheticVectorRowsForTest(tb, s, plan.VectorSpace, member.VectorSetID)
		}
		sets = append(sets, IndexedVectorSet{VectorSetID: member.VectorSetID,
			Set: document.VectorSetV1{VectorSpaceFingerprint: source.VectorSpaceID, Vectors: rows}})
	}
	require.NoError(tb, s.SaveVectorIndexSets(ctx, claim, plan.GenerationID, sets, at))
	return plan
}

// syntheticVectorRowsForTest gives each catalog row of a vector set a distinct
// valid vector in the space: row i is (i+1, 2, 3, ...), unit length when the
// space requires it.
func syntheticVectorRowsForTest(tb testing.TB, s *Store, space EmbeddingVectorSpaceRecord, setID string) [][]float32 {
	tb.Helper()
	var count int
	require.NoError(tb, s.db.QueryRowContext(tb.Context(),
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
			row = unitLength(row)
		}
		rows[i] = row
	}
	return rows
}

// vectorIndexGenerationExistsForTest reports whether a generation's catalog
// row remains.
func vectorIndexGenerationExistsForTest(tb testing.TB, s *Store, generationID string) bool {
	tb.Helper()
	var exists bool
	require.NoError(tb, s.db.QueryRowContext(tb.Context(),
		`SELECT EXISTS(SELECT 1 FROM vector_index_generations WHERE generation_id=$1)`, generationID).Scan(&exists))
	return exists
}
