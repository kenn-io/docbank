package store

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
)

func TestPhotoStackPagingMatchesGroups(t *testing.T) {
	t.Parallel()
	type testCase struct {
		name      string
		seconds   []int
		vectors   [][]float64
		groups    [][]int
		unindexed bool
	}
	var cases []testCase
	for _, count := range []int{3, 4, 5} {
		seconds := make([]int, count)
		for i := range seconds {
			seconds[i] = i * 20
		}
		var groups [][]int
		if count <= 4 {
			group := make([]int, count)
			for i := range group {
				group[i] = i
			}
			groups = [][]int{group}
		}
		cases = append(cases, testCase{name: fmt.Sprintf("minute boundary/%d", count), seconds: seconds, groups: groups})
	}
	cases = append(cases,
		testCase{
			name:      "unindexed images",
			seconds:   []int{0, 60, 80, 141},
			unindexed: true,
		},
		testCase{
			name:    "above cutoff with a dissimilar middle frame",
			seconds: []int{0, 60, 80, 141},
			vectors: [][]float64{{1, 0, 0, 0, 0, 0, 0, 0}, {.99, .14106736, 0, 0, 0, 0, 0, 0}, {0, 1, 0, 0, 0, 0, 0, 0}, {1, 0, 0, 0, 0, 0, 0, 0}},
			groups:  [][]int{{0, 1}},
		},
		testCase{
			name:    "identical images outside window",
			seconds: []int{0, 141},
			vectors: [][]float64{{1, 0, 0, 0, 0, 0, 0, 0}, {1, 0, 0, 0, 0, 0, 0, 0}},
		},
		testCase{
			name:    "nontransitive similarity",
			seconds: []int{0, 20, 40},
			vectors: [][]float64{{1, 0, 0, 0, 0, 0, 0, 0}, {.96, .28, 0, 0, 0, 0, 0, 0}, {.96, -.28, 0, 0, 0, 0, 0, 0}},
			groups:  [][]int{{0, 1}},
		},
		testCase{
			name:    "burst then time lapse",
			seconds: []int{0, 1, 2, 22, 42, 62, 82, 102, 122},
			groups:  [][]int{{0, 1, 2}},
		},
	)

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newImageEmbeddingCatalogFixture(t)
			run, err := f.s.BeginIngest(t.Context(), "cli", "synthetic indexed photo run")
			require.NoError(t, err)
			index := newCursorIndexFixture(f)
			ids := make([]string, len(tc.seconds))
			for i, second := range tc.seconds {
				stamp := time.Date(2026, 1, 1, 12, 0, second, 0, time.UTC).Format(time.RFC3339)
				ids[i] = stackPhoto(t, f.s, run, fmt.Sprintf("/indexed/%d.jpg", i), stamp, document.SourceMetadataPrecisionSecond)
				vector := []float64{1, float64(i%7) * .01, 0, 0, 0, 0, 0, 0}
				if len(tc.vectors) > 0 {
					vector = tc.vectors[i]
				}
				if !tc.unindexed {
					index.publish(t, ids[i], vector)
				}
			}
			if !tc.unindexed {
				index.generation(t, "indexed-photo-run")
			}
			var want [][]string
			if len(tc.groups) > 0 {
				want = make([][]string, len(tc.groups))
			}
			for i, group := range tc.groups {
				for _, member := range group {
					want[i] = append(want[i], ids[member])
				}
			}
			assertPhotoStackSpanPages(t, f.s, ids, want)
		})
	}
	t.Run("indexed and unindexed neighbors", func(t *testing.T) {
		f := newImageEmbeddingCatalogFixture(t)
		run, err := f.s.BeginIngest(t.Context(), "cli", "synthetic mixed-vector frames")
		require.NoError(t, err)
		index := newCursorIndexFixture(f)
		var ids []string
		for i := range 4 {
			stamp := time.Date(2026, 1, 1, 0, 0, i*20, 0, time.UTC)
			id := stackPhoto(t, f.s, run, fmt.Sprintf("/mixed/%d.jpg", i), stamp.Format(time.RFC3339), document.SourceMetadataPrecisionSecond)
			ids = append(ids, id)
			if i != 2 {
				index.publish(t, id, []float64{1, 0, 0, 0, 0, 0, 0, 0})
			}
		}
		index.generation(t, "mixed-vector-frames")
		assertPhotoStackSpanPages(t, f.s, ids, [][]string{ids[:2]})
	})
	t.Run("interleaved folders with equal timestamps across page boundaries", func(t *testing.T) {
		t.Parallel()
		s := newTestStore(t)
		run, err := s.BeginIngest(t.Context(), "cli", "synthetic interleaved bursts")
		require.NoError(t, err)
		steps := []int{0, 1, 3, 2, 0, 1, 1, 3, 3, 2, 1, 0, 2, 3, 1, 2, 0, 3, 1, 1}
		base := time.Date(2024, 6, 10, 12, 0, 0, 0, time.UTC)
		var ids []string
		for folder, offset := range []int{0, 1, 2} {
			stamp := base.Add(time.Duration(offset) * time.Second)
			for index := range steps {
				stamp = stamp.Add(time.Duration(steps[(index+folder*7)%len(steps)]) * time.Second)
				ids = append(ids, stackPhoto(t, s, run, fmt.Sprintf("/roll-%d/frame-%02d.jpg", folder, index),
					stamp.Format(time.RFC3339), document.SourceMetadataPrecisionSecond))
			}
		}
		groups, _, _, incomplete, err := s.PhotoStackGroups(t.Context(), ids, false, "")
		require.NoError(t, err)
		require.False(t, incomplete)
		want := make([][]string, len(groups))
		for index, group := range groups {
			want[index] = slices.Sorted(slices.Values(group))
		}
		require.NotEmpty(t, want)
		for _, size := range []int{1, 2, 3, 7, 50} {
			for _, direction := range []string{"asc", "desc"} {
				request := captureRequest(t, direction)
				request.PageSize = size
				items, stacks := stackPages(t, s, request)
				got := make([][]string, len(stacks))
				for index, stack := range stacks {
					got[index] = slices.Sorted(slices.Values(stack))
				}
				require.ElementsMatch(t, want, got, "size %d %s", size, direction)
				require.ElementsMatch(t, ids, slices.Concat(items...), "size %d %s: every photo appears once", size, direction)
			}
		}
	})
}

func assertPhotoStackSpanPages(t *testing.T, s *Store, ids []string, want [][]string) {
	t.Helper()
	groups, unavailable, _, incomplete, err := s.PhotoStackGroups(t.Context(), ids, false, "")
	require.NoError(t, err)
	require.Empty(t, unavailable)
	require.False(t, incomplete)
	require.Len(t, groups, len(want))
	if len(want) > 0 {
		require.Equal(t, want, groups)
	}
	for _, direction := range []string{"asc", "desc"} {
		for _, size := range []int{1, 50} {
			t.Run(fmt.Sprintf("%s/%d", direction, size), func(t *testing.T) {
				request := captureRequest(t, direction)
				request.PageSize = size
				_, stacks := stackPages(t, s, request)
				expected := slices.Clone(want)
				if direction == "desc" {
					slices.Reverse(expected)
				}
				require.Equal(t, expected, stacks)
			})
		}
	}
}

func TestPhotoJumpMatchesWalk(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	run, err := s.BeginIngest(t.Context(), "cli", "synthetic timeline jump")
	require.NoError(t, err)
	var ids []string
	for i, stamp := range []string{"2025-02-05T00:00:00Z", "2025-01-02T03:00:00Z", "2025-01-02T00:00:01Z", "2025-01-01T23:59:59Z", "2024-12-31T23:59:59Z", "2024-12-31T23:00:00-12:00", "2024-12-01T00:00:00Z", ""} {
		ids = append(ids, stackPhoto(t, s, run, fmt.Sprintf("/jump/%d.jpg", i), stamp, document.SourceMetadataPrecisionSecond))
	}
	for i, stamp := range []string{"2025-01-02T00:00:01Z", "2025-01-02T00:00:00Z", "2025-01-01T23:59:59Z"} {
		ids = append(ids, stackPhoto(t, s, run, fmt.Sprintf("/interleaved/%d.jpg", i), stamp, document.SourceMetadataPrecisionSecond))
	}
	for _, stacks := range []bool{false, true} {
		for _, filtered := range []bool{false, true} {
			request := captureRequest(t, "desc")
			request.Stacks = stacks
			request.PageSize = 50
			if filtered {
				request.Query.Filters.AssetIDs = ids[1:]
			}
			walk, err := s.ListPhotoAssets(t.Context(), request, nil)
			require.NoError(t, err)
			request.JumpMonth = "2024-12"
			jump, err := s.ListPhotoAssets(t.Context(), request, nil)
			require.NoError(t, err)
			require.NotEmpty(t, jump.Items)
			require.Equal(t, ids[1], jump.Items[0].AssetID)
			index := slices.IndexFunc(walk.Items, func(row PhotoBrowseRow) bool { return row.AssetID == jump.Items[0].AssetID })
			require.GreaterOrEqual(t, index, 0)
			require.Equal(t, walk.Items[index:], jump.Items)
		}
	}
}

func TestPhotoJumpGrouping(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	run, err := s.BeginIngest(t.Context(), "cli", "synthetic jump grouping")
	require.NoError(t, err)
	var ids []string
	start := time.Date(2024, 1, 31, 21, 0, 0, 0, time.UTC)
	for i := range 13 {
		stamp := start.Add(time.Duration(i) * 3 * time.Hour).Format(time.RFC3339)
		ids = append(ids, stackPhoto(t, s, run, fmt.Sprintf("/grouping/%d.jpg", i), stamp, document.SourceMetadataPrecisionSecond))
	}
	for _, stacks := range []bool{false, true} {
		for _, filtered := range []bool{false, true} {
			t.Run(fmt.Sprintf("stacks=%t/filtered=%t", stacks, filtered), func(t *testing.T) {
				t.Parallel()
				request := captureRequest(t, "desc")
				request.Stacks, request.PageSize = stacks, 1
				if filtered {
					request.Query.Filters.AssetIDs = ids[:len(ids)-1]
				}
				walk, _ := stackPages(t, s, request)
				request.JumpMonth = "2024-01"
				page, err := s.ListPhotoAssets(t.Context(), request, nil)
				require.NoError(t, err)
				want := ids[len(ids)-1]
				if filtered {
					want = ids[len(ids)-2]
				}
				require.Equal(t, want, page.Items[0].AssetID)
				all := rowIDs(page.Items)
				request.JumpMonth = ""
				for page.Next != nil {
					page, err = s.ListPhotoAssets(t.Context(), request, page.Next)
					require.NoError(t, err)
					all = append(all, rowIDs(page.Items)...)
				}
				full := slices.Concat(walk...)
				require.Equal(t, full[slices.Index(full, want):], all)
			})
		}
	}
}

func TestPhotoJumpBeforeOldestDatedPhoto(t *testing.T) {
	t.Parallel()
	for _, stacks := range []bool{false, true} {
		for _, undated := range []bool{false, true} {
			t.Run(fmt.Sprintf("stacks=%t/undated=%t", stacks, undated), func(t *testing.T) {
				t.Parallel()
				s := newTestStore(t)
				run, err := s.BeginIngest(t.Context(), "cli", "synthetic old jump")
				require.NoError(t, err)
				stackPhoto(t, s, run, "/photos/dated.jpg", "2025-01-01T00:00:00Z", document.SourceMetadataPrecisionSecond)
				want := []string{}
				if undated {
					node, err := s.IngestFileExact(t.Context(), run, s.RootID(), "undated.jpg", browseHash("undated"), 20, "image/jpeg", "/photos/undated.jpg", "")
					require.NoError(t, err)
					asset, err := s.PhotoAssetForNode(t.Context(), node.ID)
					require.NoError(t, err)
					want = append(want, asset.ID)
				}
				request := captureRequest(t, "desc")
				request.Stacks, request.PageSize, request.JumpMonth = stacks, 1, "2020-01"
				page, err := s.ListPhotoAssets(t.Context(), request, nil)
				require.NoError(t, err)
				require.Equal(t, want, rowIDs(page.Items))
				require.Nil(t, page.Next)
			})
		}
	}
}

func TestPhotoJumpSessionScanIsBounded(t *testing.T) {
	t.Parallel()
	// A chain of photos 3 hours apart follows one anchor photo before the
	// padded end of January. With a budget of 6 rows, a chain of 6 reaches the
	// newest photo and starts at the top; a chain of 7 keeps the month-end start.
	for _, chain := range []int{6, 7} {
		for _, stacks := range []bool{false, true} {
			t.Run(fmt.Sprintf("chain=%d/stacks=%t", chain, stacks), func(t *testing.T) {
				t.Parallel()
				s := newTestStore(t)
				run, err := s.BeginIngest(t.Context(), "cli", "synthetic timelapse")
				require.NoError(t, err)
				ids := []string{stackPhoto(t, s, run, "/timelapse/anchor.jpg", "2024-02-01T22:00:00Z", document.SourceMetadataPrecisionSecond)}
				start := time.Date(2024, 2, 2, 1, 0, 0, 0, time.UTC)
				for i := range chain {
					stamp := start.Add(time.Duration(i) * 3 * time.Hour).Format(time.RFC3339)
					ids = append(ids, stackPhoto(t, s, run, fmt.Sprintf("/timelapse/%d.jpg", i), stamp, document.SourceMetadataPrecisionSecond))
				}
				request := captureRequest(t, "desc")
				request.Stacks, request.PageSize, request.JumpMonth, request.sessionRows = stacks, 5, "2024-01", 6
				page, err := s.ListPhotoAssets(t.Context(), request, nil)
				require.NoError(t, err)
				want := ids[0]
				if chain == 6 {
					want = ids[len(ids)-1]
				}
				require.Equal(t, want, page.Items[0].AssetID)
			})
		}
	}
}

func TestPhotoJumpSessionBudgetSpansCrossingStack(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	run, err := s.BeginIngest(t.Context(), "cli", "synthetic crossing timelapse")
	require.NoError(t, err)
	// One burst stack crosses the padded end of January, 2024-02-02.
	older := stackPhoto(t, s, run, "/crossing/old.jpg", "2024-02-01T23:59:59Z", document.SourceMetadataPrecisionSecond)
	middle := stackPhoto(t, s, run, "/crossing/mid.jpg", "2024-02-02T00:00:00Z", document.SourceMetadataPrecisionSecond)
	newer := stackPhoto(t, s, run, "/crossing/new.jpg", "2024-02-02T00:00:01Z", document.SourceMetadataPrecisionSecond)
	start := time.Date(2024, 2, 2, 3, 0, 1, 0, time.UTC)
	for i := range 5 {
		stamp := start.Add(time.Duration(i) * 3 * time.Hour).Format(time.RFC3339)
		stackPhoto(t, s, run, fmt.Sprintf("/timelapse/%d.jpg", i), stamp, document.SourceMetadataPrecisionSecond)
	}
	request := captureRequest(t, "desc")
	request.Stacks, request.PageSize, request.JumpMonth, request.sessionRows = true, 1, "2024-01", 6
	page, err := s.ListPhotoAssets(t.Context(), request, nil)
	require.NoError(t, err)
	// The chain after the start is 7 rows, over the budget of 6. The stack moves
	// the start to its newest photo, and the 6 rows from there must not earn a
	// second budget that reaches the top.
	require.Equal(t, []string{newer, middle, older}, rowIDs(page.Items))
}

func TestPhotoJumpKeepsStackAtInclusiveBoundary(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	run, err := s.BeginIngest(t.Context(), "cli", "synthetic boundary stack")
	require.NoError(t, err)
	older := stackPhoto(t, s, run, "/crossing/old.jpg", "2024-02-02T00:00:00Z", document.SourceMetadataPrecisionSecond)
	newer := stackPhoto(t, s, run, "/crossing/new.jpg", "2024-02-02T00:00:01Z", document.SourceMetadataPrecisionSecond)
	stackPhoto(t, s, run, "/chain/a.jpg", "2024-02-02T03:00:01Z", document.SourceMetadataPrecisionSecond)
	stackPhoto(t, s, run, "/chain/b.jpg", "2024-02-02T06:00:01Z", document.SourceMetadataPrecisionSecond)
	request := captureRequest(t, "desc")
	request.Stacks, request.PageSize, request.JumpMonth, request.sessionRows = true, 1, "2024-01", 1
	page, err := s.ListPhotoAssets(t.Context(), request, nil)
	require.NoError(t, err)
	require.Equal(t, []string{newer, older}, rowIDs(page.Items))
	require.Len(t, page.Stacks, 1)
}

func TestPhotoJumpMonthsKeepsCrossingStack(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	run, err := s.BeginIngest(t.Context(), "cli", "synthetic crossing stack")
	require.NoError(t, err)
	older := stackPhoto(t, s, run, "/crossing/old.jpg", "2024-02-01T23:59:59Z", document.SourceMetadataPrecisionSecond)
	newer := stackPhoto(t, s, run, "/crossing/new.jpg", "2024-02-02T00:00:01Z", document.SourceMetadataPrecisionSecond)
	request := captureRequest(t, "desc")
	request.Stacks, request.PageSize = true, 1
	request.JumpMonth = "2024-01"
	page, err := s.ListPhotoAssets(t.Context(), request, nil)
	require.NoError(t, err)
	require.Equal(t, []string{newer, older}, rowIDs(page.Items))
	require.Len(t, page.Stacks, 1)
}

func TestPhotoJumpCursorContinues(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	run, err := s.BeginIngest(t.Context(), "cli", "synthetic jump pagination")
	require.NoError(t, err)
	for i, stamp := range []string{"2025-04-01T00:00:00Z", "2024-12-20T00:00:00Z", "2024-12-10T00:00:00Z", "2024-11-01T00:00:00Z"} {
		stackPhoto(t, s, run, fmt.Sprintf("/jump-page/%d.jpg", i), stamp, document.SourceMetadataPrecisionSecond)
	}
	for _, stacks := range []bool{false, true} {
		request := captureRequest(t, "desc")
		request.Stacks, request.PageSize = stacks, 2
		walk, _ := stackPages(t, s, request)
		request.JumpMonth = "2024-12"
		page, err := s.ListPhotoAssets(t.Context(), request, nil)
		require.NoError(t, err)
		require.NotNil(t, page.Next)
		request.JumpMonth = ""
		next, err := s.ListPhotoAssets(t.Context(), request, page.Next)
		require.NoError(t, err)
		all := append(rowIDs(page.Items), rowIDs(next.Items)...)
		full := slices.Concat(walk...)
		index := slices.Index(full, all[0])
		require.GreaterOrEqual(t, index, 0)
		require.Equal(t, full[index:], all)
	}
}
