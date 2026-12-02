package vectorindex

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
)

// This test fails if generation bytes depend on caller slice order or search
// stops using exact cosine ordering with stable logical-row tie breaks.
func TestBuildGenerationIsDeterministicAndSearchesExactCosine(t *testing.T) {
	sets := []document.VectorSetV1{
		testVectorSet(document.VectorMetricCosine, document.VectorNormalizationUnitLength,
			[]string{"chunk-b"}, [][]float32{{0, 1}}),
		testVectorSet(document.VectorMetricCosine, document.VectorNormalizationUnitLength,
			[]string{"chunk-a", "chunk-c"}, [][]float32{{1, 0}, {0, 1}}),
	}
	manifest := testManifest(t, sets)

	first, err := BuildGeneration(manifest, sets, Options{})
	require.NoError(t, err)
	second, err := BuildGeneration(manifest, []document.VectorSetV1{sets[1], sets[0]}, Options{})
	require.NoError(t, err)
	assert.Equal(t, first.Bytes(), second.Bytes())

	opened, err := OpenGeneration(bytes.NewReader(first.Bytes()), int64(len(first.Bytes())))
	require.NoError(t, err)
	neighbors, err := opened.Search([]float32{1, 0}, 3)
	require.NoError(t, err)
	require.Len(t, neighbors, 3)
	assert.Equal(t, "chunk-a", neighbors[0].InputKey)
	assert.InDelta(t, 1.0, neighbors[0].Score, 1e-12)
	assert.Zero(t, neighbors[0].Distance)
	assert.Less(t, neighbors[1].SetID+"\x00"+neighbors[1].InputKey,
		neighbors[2].SetID+"\x00"+neighbors[2].InputKey)
	assert.Zero(t, neighbors[1].Score)
	assert.Zero(t, neighbors[2].Score)
}

// This test fails if a caller can supply a row fence yet the ANN scan still
// scores or returns a row outside that fence.
func TestSearchRowsScoresOnlySelectedRows(t *testing.T) {
	set := testVectorSet(document.VectorMetricCosine, document.VectorNormalizationUnitLength,
		[]string{"revoked", "allowed"}, [][]float32{{0, 1}, {1, 0}})
	generation, err := BuildGeneration(testManifest(t, []document.VectorSetV1{set}),
		[]document.VectorSetV1{set}, Options{})
	require.NoError(t, err)
	all, err := generation.Search([]float32{1, 0}, 2)
	require.NoError(t, err)

	neighbors, err := generation.SearchRows([]float32{1, 0}, []RowIdentity{all[0].RowIdentity})
	require.NoError(t, err)
	require.Len(t, neighbors, 1)
	assert.Equal(t, "allowed", neighbors[0].InputKey)
	assert.InDelta(t, 1, neighbors[0].Score, 1e-12)

	neighbors, err = generation.SearchRows([]float32{1, 0}, nil)
	require.NoError(t, err)
	assert.Empty(t, neighbors)
	_, err = generation.SearchRows([]float32{1, 0}, []RowIdentity{all[0].RowIdentity, all[0].RowIdentity})
	require.ErrorContains(t, err, "duplicate identity")
	_, err = generation.SearchRows([]float32{1, 0}, []RowIdentity{all[0].RowIdentity, {InputKey: "absent"}})
	require.ErrorContains(t, err, "absent from generation")
}

// This test fails if a codec change alters any architecture-independent v1
// header, offset, identity, row-major float, or whole-generation checksum byte.
func TestGenerationEncodesGoldenBinary(t *testing.T) {
	sets := []document.VectorSetV1{
		testVectorSet(document.VectorMetricDotProduct, document.VectorNormalizationNone,
			[]string{"golden-a"}, [][]float32{{1.5, -2}}),
		testVectorSet(document.VectorMetricDotProduct, document.VectorNormalizationNone,
			[]string{"golden-b"}, [][]float32{{0, 3.25}}),
	}
	generation, err := BuildGeneration(testManifest(t, sets), sets, Options{})
	require.NoError(t, err)
	want, err := os.ReadFile("testdata/vector-index-v1.golden.bin")
	require.NoError(t, err)
	assert.Equal(t, want, generation.Bytes())
	opened, err := OpenGeneration(bytes.NewReader(want), int64(len(want)))
	require.NoError(t, err)
	assert.Equal(t, want, opened.Bytes())
	digest := sha256.Sum256(want)
	assert.Equal(t, "20a953023d9e2c3a5793a09743531504fda8e922b84237bf57a5be15fc5415eb", hex.EncodeToString(digest[:]))
}

// Built and opened projections must own their state after callers release or
// reuse the source slices and serialized buffer.
func TestGenerationOwnsBuildAndOpenInputs(t *testing.T) {
	set := testVectorSet(document.VectorMetricDotProduct, document.VectorNormalizationNone,
		[]string{"row-a", "row-b"}, [][]float32{{1, 0}, {0, 1}})
	manifest := testManifest(t, []document.VectorSetV1{set})
	built, err := BuildGeneration(manifest, []document.VectorSetV1{set}, Options{})
	require.NoError(t, err)
	wantBytes := built.Bytes()
	encoded := bytes.Clone(wantBytes)
	opened, err := OpenGeneration(bytes.NewReader(encoded), int64(len(encoded)))
	require.NoError(t, err)
	wantMetadata := built.Metadata()
	wantNeighbors, err := built.Search([]float32{1, 0}, 2)
	require.NoError(t, err)

	manifest.SetIDs[0] = strings.Repeat("0", 64)
	set.InputKeys[0] = "changed"
	set.InputChecksums[0] = strings.Repeat("0", 64)
	set.Vectors[0][0] = -1
	clear(encoded)
	for _, generation := range []*Generation{built, opened} {
		assert.Equal(t, wantMetadata, generation.Metadata())
		assert.Equal(t, wantBytes, generation.Bytes())
		neighbors, err := generation.Search([]float32{1, 0}, 2)
		require.NoError(t, err)
		assert.Equal(t, wantNeighbors, neighbors)
	}
}

// This test fails if dot-product ranking stops preferring larger scores or L2
// ranking stops preferring smaller exact Euclidean distances.
func TestSearchUsesExactDotProductAndEuclideanOrdering(t *testing.T) {
	tests := []struct {
		name       string
		metric     string
		query      []float32
		vectors    [][]float32
		wantKeys   []string
		wantValues []float64
	}{
		{
			name: "dot product", metric: document.VectorMetricDotProduct,
			query: []float32{2, -1}, vectors: [][]float32{{1, 1}, {2, 0}, {-1, 0}},
			wantKeys: []string{"row-b", "row-a", "row-c"}, wantValues: []float64{4, 1, -2},
		},
		{
			name: "euclidean", metric: document.VectorMetricL2,
			query: []float32{1, 1}, vectors: [][]float32{{4, 5}, {1, 2}, {2, 3}},
			wantKeys: []string{"row-b", "row-c", "row-a"}, wantValues: []float64{1, math.Sqrt(5), 5},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			set := testVectorSet(test.metric, document.VectorNormalizationNone,
				[]string{"row-a", "row-b", "row-c"}, test.vectors)
			generation, err := BuildGeneration(testManifest(t, []document.VectorSetV1{set}),
				[]document.VectorSetV1{set}, Options{})
			require.NoError(t, err)
			neighbors, err := generation.Search(test.query, 3)
			require.NoError(t, err)
			for index, neighbor := range neighbors {
				assert.Equal(t, test.wantKeys[index], neighbor.InputKey)
				if test.metric == document.VectorMetricL2 {
					assert.InDelta(t, test.wantValues[index], neighbor.Distance, 1e-12)
					assert.Zero(t, neighbor.Score)
				} else {
					assert.InDelta(t, test.wantValues[index], neighbor.Score, 1e-12)
					assert.Zero(t, neighbor.Distance)
				}
			}
		})
	}
}

func testVectorSet(metric, normalization string, keys []string, vectors [][]float32) document.VectorSetV1 {
	checksums := make([]string, len(keys))
	for index := range checksums {
		checksums[index] = strings.Repeat(string(rune('a'+index)), 64)
	}
	return document.VectorSetV1{
		VectorSpaceFingerprint: strings.Repeat("f", 64),
		Metric:                 metric, Normalization: normalization, Dimension: len(vectors[0]),
		InputKeys: keys, InputChecksums: checksums, Vectors: vectors,
	}
}

func testManifest(tb testing.TB, sets []document.VectorSetV1) Manifest {
	tb.Helper()
	setIDs := make([]string, len(sets))
	for index, set := range sets {
		_, checksum, err := document.EncodeVectorSetV1(set)
		require.NoError(tb, err)
		setIDs[index] = checksum
	}
	manifest, err := NewManifest(setIDs)
	require.NoError(tb, err)
	return manifest
}

func TestPreflightSourceMatchesGeneration(t *testing.T) {
	for _, metric := range []string{document.VectorMetricDotProduct, document.VectorMetricCosine, document.VectorMetricL2} {
		sets := []document.VectorSetV1{
			testVectorSet(metric, document.VectorNormalizationNone, []string{"a"}, [][]float32{{1, 0}}),
			testVectorSet(metric, document.VectorNormalizationNone, []string{"longer-key", "c"}, [][]float32{{0, 1}, {1, 0}}),
		}
		built, err := BuildGeneration(testManifest(t, sets), sets, Options{})
		require.NoError(t, err)
		var sizes []SourceSetSize
		for _, set := range sets {
			payload, _, err := document.EncodeVectorSetV1(set)
			require.NoError(t, err)
			sizes = append(sizes, SourceSetSize{Rows: len(set.Vectors), Dimensions: set.Dimension, PayloadSize: int64(len(payload))})
		}
		first := sets[0]
		size, err := PreflightSource(first.VectorSpaceFingerprint, metric, first.Normalization, first.Dimension, sizes, Options{})
		require.NoError(t, err)
		require.Equal(t, uint64(len(built.Bytes())), size)
		_, err = PreflightSource(first.VectorSpaceFingerprint, metric, first.Normalization, first.Dimension, sizes, Options{MaxBytes: int64(size)})
		require.NoError(t, err)
		_, err = PreflightSource(first.VectorSpaceFingerprint, metric, first.Normalization, first.Dimension, sizes, Options{MaxBytes: int64(size - 1)})
		require.ErrorIs(t, err, ErrGenerationTooLarge)
		_, err = PreflightSource(first.VectorSpaceFingerprint, metric, first.Normalization, first.Dimension, sizes, Options{MaxRows: 2})
		require.ErrorIs(t, err, ErrGenerationTooManyRows)
		_, err = PreflightSource(first.VectorSpaceFingerprint, metric, first.Normalization, first.Dimension, sizes, Options{MaxRows: 2, MaxBytes: int64(size - 1)})
		require.ErrorIs(t, err, ErrGenerationTooManyRows)
		require.ErrorContains(t, err, fmt.Sprintf("%d bytes", size))
		require.ErrorContains(t, err, fmt.Sprintf("%d byte", size-1))
		sizes[0].PayloadSize = 1
		_, err = PreflightSource(first.VectorSpaceFingerprint, metric, first.Normalization, first.Dimension, sizes, Options{})
		require.Error(t, err)
		require.NotErrorIs(t, err, ErrGenerationTooLarge)
	}
}

func TestPreflightSourceReportsRowLimitForManySets(t *testing.T) {
	set := testVectorSet(document.VectorMetricDotProduct, document.VectorNormalizationNone, []string{"a"}, [][]float32{{1, 0}})
	payload, _, err := document.EncodeVectorSetV1(set)
	require.NoError(t, err)
	sizes := make([]SourceSetSize, defaultMaxRows+1)
	for i := range sizes {
		sizes[i] = SourceSetSize{Rows: 1, Dimensions: set.Dimension, PayloadSize: int64(len(payload))}
	}
	_, err = PreflightSource(set.VectorSpaceFingerprint, set.Metric, set.Normalization, set.Dimension, sizes, Options{})
	require.ErrorIs(t, err, ErrGenerationTooManyRows)
	require.NotContains(t, err.Error(), "set limit")
}
