package photostore_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/storetest"
)

func TestPhotoStackCursorSurvivesIndexPublication(t *testing.T) {
	t.Parallel()
	type direction struct {
		name, last, next string
		size             int
	}
	type scenario struct {
		burst      []string
		indexed    []string // photos published before the cursors are taken
		published  []string // photos published in the generation the cursors resume across
		directions []direction
	}
	for _, tc := range []struct {
		name  string
		setup func(photo func(source, stamp string) string) scenario
	}{
		{"unrelated publication", func(photo func(source, stamp string) string) scenario {
			// A burst in /A, a neighbour in /B on each side of it, and a photo hours away.
			before := photo("/B/before.jpg", "2024-06-10T11:59:58Z")
			burst := []string{photo("/A/one.jpg", "2024-06-10T12:00:00Z"), photo("/A/two.jpg", "2024-06-10T12:00:01Z")}
			after := photo("/B/after.jpg", "2024-06-10T12:00:03Z")
			unrelated := photo("/C/far.jpg", "2024-06-10T18:00:00Z")
			return scenario{burst: burst, indexed: burst, published: []string{unrelated}, directions: []direction{{"asc", "", after, 2}, {"desc", "", before, 3}}}
		}},
		{"first index", func(photo func(source, stamp string) string) scenario {
			// An unindexed burst sits between two pairs of neighbours that are 29s and
			// 30s away: outside the 2s burst gap, inside the 60s indexed gap.
			w := photo("/B/w.jpg", "2024-06-10T11:59:00Z")
			x := photo("/B/x.jpg", "2024-06-10T11:59:30Z")
			burst := []string{photo("/A/one.jpg", "2024-06-10T12:00:00Z"), photo("/A/two.jpg", "2024-06-10T12:00:01Z")}
			y := photo("/B/y.jpg", "2024-06-10T12:00:30Z")
			z := photo("/B/z.jpg", "2024-06-10T12:01:00Z")
			far := photo("/C/far.jpg", "2024-06-10T18:00:00Z")
			// The first index covers the burst itself and the far photo: no stack membership changes.
			return scenario{burst: burst, published: append(append([]string{}, burst...), far), directions: []direction{{"asc", y, z, 5}, {"desc", x, w, 6}}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := storetest.NewImageEmbeddingCatalogFixture(t)
			s := f.S
			run := storetest.MustIngestRun(t, s, "cli", "synthetic cursor window")
			sc := tc.setup(func(source, stamp string) string {
				return storetest.StackPhoto(t, s, run, source, stamp, document.SourceMetadataPrecisionSecond)
			})
			index := storetest.NewCursorIndexFixture(f)
			var before processingstore.VectorIndexGenerationRecord
			if len(sc.indexed) > 0 {
				for _, id := range sc.indexed {
					index.Publish(t, id, []float64{1, 0, 0, 0, 0, 0, 0, 0})
				}
				before = index.Generation(t, "cursor-generation-before")
			}
			cursors := make([]*photostore.PhotoBrowsePosition, len(sc.directions))
			for i, d := range sc.directions {
				request := captureRequest(t, d.name)
				request.PageSize = d.size
				first := storetest.MustBrowse(t, s, request, nil)
				if d.last != "" {
					require.Contains(t, rowIDs(first.Items), d.last, d.name)
				}
				require.NotContains(t, rowIDs(first.Items), d.next, d.name)
				require.Equal(t, [][]string{sc.burst}, stackAssetIDs(first.Stacks), d.name)
				require.NotNil(t, first.Next)
				cursors[i] = first.Next
			}
			for _, id := range sc.published {
				index.Publish(t, id, []float64{0, 1, 0, 0, 0, 0, 0, 0})
			}
			after := index.ReplaceGeneration(t, "cursor-generation-after")
			if before.ID != "" {
				require.NotEqual(t, before.ID, after.ID, "replacement must publish a new generation")
			}
			for i, d := range sc.directions {
				t.Run(d.name, func(t *testing.T) {
					request := captureRequest(t, d.name)
					request.PageSize = d.size
					next, err := s.ListPhotoAssets(t.Context(), request, cursors[i])
					require.NoError(t, err, "an index publication that changes no stack must preserve its cursor")
					require.Contains(t, rowIDs(next.Items), d.next)
				})
			}
		})
	}
}

func stackAssetIDs(stacks []photostore.PhotoStack) [][]string {
	ids := make([][]string, len(stacks))
	for i, stack := range stacks {
		ids[i] = stack.AssetIDs
	}
	return ids
}
