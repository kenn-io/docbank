package processing

import (
	"context"
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/store"
)

func suggestionVector(i int, values ...float32) faceVector {
	id := fmt.Sprintf("00000000-0000-4000-8000-%012d", i)
	return faceVector{Face: store.FaceSuggestionFace{
		PhotoFace:       store.PhotoFace{FaceID: id, ContentVersionID: fmt.Sprintf("00000000-0000-4000-8001-%012d", i)},
		MatchingAssetID: fmt.Sprintf("00000000-0000-4000-8002-%012d", i),
	}, Space: "model", Values: values}
}

func TestUnnamedFaceSuggestionRequiresThreePhotos(t *testing.T) {
	t.Parallel()
	raw, jpeg := suggestionVector(1, 1, 0), suggestionVector(2, 1, 0)
	jpeg.Face.MatchingAssetID = raw.Face.MatchingAssetID
	vectors := []faceVector{raw, jpeg, suggestionVector(3, 1, 0)}
	suggestions, err := buildFaceSuggestions(t.Context(), vectors)
	require.NoError(t, err)
	require.Empty(t, suggestions)

	suggestions, err = buildFaceSuggestions(t.Context(), append(vectors, suggestionVector(4, 1, 0)))
	require.NoError(t, err)
	require.Len(t, suggestions, 1)
	require.EqualValues(t, 4, suggestions[0].OccurrenceCount)
}

func TestFaceSuggestionsMatchClusterAndMask(t *testing.T) {
	t.Parallel()
	a := suggestionVector(1, 1, 0)
	a.Face.PersonID = "00000000-0000-4000-8000-000000000020"
	a.Face.PersonName = "Ada"
	a.Face.AssertionID = "named"
	b := suggestionVector(2, .8, .6)
	c := suggestionVector(3, -1, 0)
	d := suggestionVector(4, -.8, -.6)
	e := suggestionVector(5, -.8, .6)
	suggestions, err := buildFaceSuggestions(t.Context(), []faceVector{e, d, c, b, a})
	require.NoError(t, err)
	require.Len(t, suggestions, 2)
	require.Equal(t, a.Face.PersonID, suggestions[0].SuggestedPersonID)
	require.EqualValues(t, 1, suggestions[0].OccurrenceCount)
	require.Empty(t, suggestions[1].SuggestedPersonID)
	require.EqualValues(t, 3, suggestions[1].OccurrenceCount)
	b.Face.RejectedPersonIDs = []string{a.Face.PersonID}
	c.Face.Dismissed = true
	suggestions, err = buildFaceSuggestions(t.Context(), []faceVector{a, b, c, d, e})
	require.NoError(t, err)
	require.Empty(t, suggestions)
}

func TestFaceSuggestionLargestLeaderAndHiddenScope(t *testing.T) {
	t.Parallel()
	// Only the middle vector is close enough to both outer vectors.
	var vectors []faceVector
	for i := range 2 {
		a, b, c := suggestionVector(3*i+1, .6, .8), suggestionVector(3*i+2, 1, 0), suggestionVector(3*i+3, .6, -.8)
		a.Face.Box = document.FaceBox{Width: .1, Height: .2}
		b.Face.Box = document.FaceBox{Width: .3, Height: .4}
		c.Face.Box = document.FaceBox{Width: .4, Height: .2}
		a.Face.Hidden, b.Face.Hidden, c.Face.Hidden = i == 1, i == 1, i == 1
		vectors = append(vectors, c, b, a)
	}
	suggestions, err := buildFaceSuggestions(t.Context(), vectors)
	require.NoError(t, err)
	require.Len(t, suggestions, 2)
	for i, group := range suggestions {
		require.EqualValues(t, 3, group.OccurrenceCount)
		require.Equal(t, "face:"+suggestionVector(3*i+2).Face.FaceID, group.ActorKey)
	}
}

func TestFaceSuggestionEvidenceSplitRequiresThreePhotosPerCard(t *testing.T) {
	t.Parallel()
	var vectors []faceVector
	var faces []store.FaceSuggestionFace
	for i := range 51 {
		v := suggestionVector(i+1, 1, 0)
		v.Face.Box = document.FaceBox{Width: float64(i+1) / 100, Height: .2}
		vectors = append(vectors, v)
		faces = append(faces, v.Face)
	}
	for _, count := range []int{49, 51} {
		suggestions, err := buildFaceSuggestions(t.Context(), append([]faceVector(nil), vectors[:count]...))
		require.NoError(t, err)
		selected := slices.Clone(faces[count-48 : count])
		slices.Reverse(selected)
		expected, err := store.NewFaceCandidate(selected, "", "")
		require.NoError(t, err)
		require.Equal(t, []store.PersonMatchCandidate{expected}, suggestions)
	}
	// Even if the entire group spans three photos, the best 48 must do so.
	for i := 3; i < len(vectors); i++ {
		vectors[i].Face.MatchingAssetID = faces[i%2].MatchingAssetID
	}
	suggestions, err := buildFaceSuggestions(t.Context(), vectors)
	require.NoError(t, err)
	require.Empty(t, suggestions)
}

func TestFaceSuggestionNamedEvidenceOrder(t *testing.T) {
	t.Parallel()
	a, b, c := suggestionVector(1, 1, 0), suggestionVector(2, 1, 0), suggestionVector(3, 1, 0)
	a.Face.PersonID, a.Face.PersonName, a.Face.AssertionID = "00000000-0000-4000-8000-000000000020", "Ada", "named"
	c.Face.Box = document.FaceBox{Width: .5, Height: .5}
	suggestions, err := buildFaceSuggestions(t.Context(), []faceVector{c, b, a})
	require.NoError(t, err)
	expected, err := store.NewFaceCandidate([]store.FaceSuggestionFace{b.Face, c.Face}, a.Face.PersonID, a.Face.PersonName)
	require.NoError(t, err)
	require.Equal(t, []store.PersonMatchCandidate{expected}, suggestions)
}

func TestFaceSuggestionNamedGroupAdmissionOrder(t *testing.T) {
	t.Parallel()
	a, b := suggestionVector(10, 1, 0), suggestionVector(11, -1, 0)
	a.Face.PersonID, a.Face.PersonName, a.Face.AssertionID = "00000000-0000-4000-8000-000000000020", "Ada", "named"
	b.Face.PersonID, b.Face.PersonName, b.Face.AssertionID = "00000000-0000-4000-8000-000000000021", "Bea", "named"
	first, other, larger := suggestionVector(1, 1, 0), suggestionVector(2, -1, 0), suggestionVector(3, 1, 0)
	first.Face.Box = document.FaceBox{Width: .1, Height: .1}
	other.Face.Box = document.FaceBox{Width: .9, Height: .9}
	larger.Face.Box = document.FaceBox{Width: .5, Height: .5}
	suggestions, err := buildFaceSuggestions(t.Context(), []faceVector{a, b, first, other, larger})
	require.NoError(t, err)
	require.Len(t, suggestions, 2)
	// With room for one card, the group containing the lowest FaceID wins.
	require.Equal(t, a.Face.PersonID, suggestions[0].SuggestedPersonID)
	require.Equal(t, b.Face.PersonID, suggestions[1].SuggestedPersonID)
}

func TestFaceSuggestionCentroidsKeepFaceIDOrder(t *testing.T) {
	t.Parallel()
	// The tiny x component survives only if the two unit x components cancel first.
	vectors := []faceVector{
		suggestionVector(1, 1, 0), suggestionVector(3, 1e-20, 1),
		suggestionVector(2, -1, 0), suggestionVector(4, 0, -1),
	}
	for i := range vectors {
		vectors[i].Face.PersonID = "00000000-0000-4000-8000-000000000020"
		vectors[i].Face.AssertionID = "named"
		vectors[i].Face.Box = document.FaceBox{Width: .2, Height: .5 - float64(i)*.1}
	}
	pass := newFaceSuggestionPass(vectors)
	require.Equal(t, []float32{1, 0}, pass.centroids[0].Values)
	require.Equal(t, pass.centroids, pass.visibleCentroids)
}

func TestFaceSuggestionUsesUnitCentroid(t *testing.T) {
	t.Parallel()
	id := "00000000-0000-4000-8000-000000000030"
	versionID := "00000000-0000-4000-8000-000000000010"
	vectors := []faceVector{
		{Face: store.FaceSuggestionFace{PhotoFace: store.PhotoFace{FaceID: "00000000-0000-4000-8000-000000000001", ContentVersionID: versionID, AssertionID: "named"}, PersonID: id, PersonName: "Ada"}, Space: "model", Values: []float32{.2, .9797959}},
		{Face: store.FaceSuggestionFace{PhotoFace: store.PhotoFace{FaceID: "00000000-0000-4000-8000-000000000002", ContentVersionID: versionID, AssertionID: "named"}, PersonID: id, PersonName: "Ada"}, Space: "model", Values: []float32{.2, -.9797959}},
		{Face: store.FaceSuggestionFace{PhotoFace: store.PhotoFace{FaceID: "00000000-0000-4000-8000-000000000003", ContentVersionID: versionID}}, Space: "model", Values: []float32{1, 0}},
		{Face: store.FaceSuggestionFace{PhotoFace: store.PhotoFace{FaceID: "00000000-0000-4000-8000-000000000004", ContentVersionID: versionID, AssertionID: "named"}, PersonID: "00000000-0000-4000-8000-000000000020", PersonName: "Bea"}, Space: "model", Values: []float32{.8, .6}},
	}
	suggestions, err := buildFaceSuggestions(t.Context(), vectors)
	require.NoError(t, err)
	require.Len(t, suggestions, 1)
	require.Equal(t, id, suggestions[0].SuggestedPersonID)
}

// Preserve the exact leader algorithm and measure its cost on mostly distinct
// faces, rather than hiding the scaling cost behind duplicate vectors.
func BenchmarkFaceSuggestionsDistinct(b *testing.B) {
	for _, count := range []int{2000, 8000} {
		b.Run(strconv.Itoa(count), func(b *testing.B) {
			random := rand.New(rand.NewPCG(1, 2)) //nolint:gosec // G404: deterministic synthetic face vectors.
			vectors := make([]faceVector, count)
			for i := range vectors {
				values := make([]float32, 512)
				var norm float64
				for j := range values {
					values[j] = float32(random.Float64()*2 - 1)
					norm += float64(values[j]) * float64(values[j])
				}
				for j := range values {
					values[j] /= float32(math.Sqrt(norm))
				}
				vectors[i] = faceVector{Face: store.FaceSuggestionFace{PhotoFace: store.PhotoFace{FaceID: fmt.Sprintf("00000000-0000-4000-8000-%012d", i+1), ContentVersionID: "00000000-0000-4000-8000-000000000100"}}, Space: "model", Values: values}
			}
			b.ResetTimer()
			for b.Loop() {
				pass := newFaceSuggestionPass(vectors)
				batches := 0
				var longest time.Duration
				for {
					start := time.Now()
					done, err := pass.advance(b.Context(), faceSuggestionComparisonBatch)
					longest = max(longest, time.Since(start))
					batches++
					if err != nil {
						b.Fatal(err)
					}
					if done {
						break
					}
				}
				b.ReportMetric(float64(batches), "batches/op")
				b.ReportMetric(float64(longest.Microseconds())/1000, "max-batch-ms")
			}
		})
	}
}

func TestFaceSuggestionsHonorCancellation(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := buildFaceSuggestions(ctx, []faceVector{{Face: store.FaceSuggestionFace{PhotoFace: store.PhotoFace{FaceID: "00000000-0000-4000-8000-000000000001"}}, Space: "model", Values: []float32{1, 0}}})
	require.ErrorIs(t, err, context.Canceled)
}

func TestFaceSuggestionComparisonBudget(t *testing.T) {
	t.Parallel()
	vectors := make([]faceVector, 4)
	for i := range vectors {
		values := make([]float32, 4)
		values[i] = 1
		vectors[i] = faceVector{Face: store.FaceSuggestionFace{PhotoFace: store.PhotoFace{FaceID: fmt.Sprintf("%d", i)}}, Space: "model", Values: values}
	}
	pass := newFaceSuggestionPass(vectors)
	done, err := pass.advance(t.Context(), 4)
	require.NoError(t, err)
	require.False(t, done)
	require.Equal(t, 3, pass.face)
	require.Equal(t, 1, pass.group, "four comparisons stop midway through the fourth face")
	done, err = pass.advance(t.Context(), 2)
	require.NoError(t, err)
	require.True(t, done, "the remaining two comparisons finish the pass")
}

func buildFaceSuggestions(ctx context.Context, vectors []faceVector) ([]store.PersonMatchCandidate, error) {
	pass := newFaceSuggestionPass(vectors)
	for {
		done, err := pass.advance(ctx, 1)
		if err != nil {
			return nil, err
		}
		if done {
			return pass.candidates()
		}
	}
}
