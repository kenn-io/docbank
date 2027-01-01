package corestore_test

import (
	"context"
	"fmt"
	"io"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

func TestBeginWalkPageSizeBounds(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	walker, err := s.BeginWalk(t.Context(), "/", corestore.MaxWalkPageSize+1, false)
	if walker != nil {
		t.Cleanup(func() { require.NoError(t, walker.Close()) })
	}
	require.Nil(t, walker)
	require.ErrorContains(t, err, "walk page size must be between 1 and 5000")
}

func TestWalkerConcurrentNextAndClose(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)

	type nextResult struct {
		page []corestore.WalkEntry
		err  error
	}
	for range 100 {
		walker, err := s.BeginWalk(t.Context(), "/", 1, false)
		require.NoError(t, err)
		start := make(chan struct{})
		nextDone := make(chan nextResult, 1)
		closeDone := make(chan error, 1)
		go func() {
			<-start
			page, err := walker.Next(t.Context())
			nextDone <- nextResult{page: page, err: err}
		}()
		go func() {
			<-start
			closeDone <- walker.Close()
		}()
		close(start)

		result := <-nextDone
		if result.err != nil {
			require.ErrorIs(t, result.err, io.EOF)
			assert.Nil(t, result.page)
		} else {
			require.Len(t, result.page, 1)
			assert.Equal(t, s.RootID(), result.page[0].Node.ID)
		}
		require.NoError(t, <-closeDone)
	}
}

func TestWalkOrdersDuplicatePathsByNodeIDAndOptionallyIncludesTrash(t *testing.T) {
	t.Parallel()
	checkWalkOrdersDuplicatePathsByNodeIDAndOptionallyIncludesTrash(t, storetest.New)
}

func checkWalkOrdersDuplicatePathsByNodeIDAndOptionallyIncludesTrash(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s := open(t)
	first := storetest.MustFile(t, s, s.RootID(), "same.txt", storetest.FakeHash("81"), 5, "text/plain")
	trashed := storetest.MustTrash(t, s, first.ID, first.Revision)
	live := storetest.MustFile(t, s, s.RootID(), "same.txt", storetest.FakeHash("82"), 4, "text/plain")
	root := storetest.MustNode(t, s, s.RootID())

	withTrash, err := s.BeginWalk(t.Context(), "/", 1, true)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, withTrash.Close()) })
	assert.Equal(t, []corestore.WalkEntry{
		{Path: "/", Node: root},
		{Path: "/same.txt", Node: trashed},
		{Path: "/same.txt", Node: live},
	}, collectStoreWalk(t, withTrash))

	liveOnly, err := s.BeginWalk(t.Context(), "/", 1, false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, liveOnly.Close()) })
	assert.Equal(t, []corestore.WalkEntry{
		{Path: "/", Node: root},
		{Path: "/same.txt", Node: live},
	}, collectStoreWalk(t, liveOnly))
}

func TestWalkNonRootScopeNeverSeedsRequestedRootsSibling(t *testing.T) {
	t.Parallel()
	for _, driver := range storetest.WalkTestDrivers() {
		t.Run(driver.Name, func(t *testing.T) {
			checkWalkNonRootScopeNeverSeedsRequestedRootsSibling(t, func(t *testing.T) *store.Store {
				t.Helper()
				return storetest.NewTestStoreWithDriver(t, driver.Driver)
			})
		})
	}
}

func checkWalkNonRootScopeNeverSeedsRequestedRootsSibling(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s := open(t)
	scope := storetest.MustDir(t, s, s.RootID(), "scope")
	child := storetest.MustDir(t, s, scope.ID, "child")
	scope = storetest.MustNode(t, s, scope.ID)
	storetest.MustDir(t, s, s.RootID(), "zulu")

	walker, err := s.BeginWalk(t.Context(), "/scope", 1, false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, walker.Close()) })
	assert.Equal(t, []corestore.WalkEntry{
		{Path: "/scope", Node: scope},
		{Path: "/scope/child", Node: child},
	}, collectStoreWalk(t, walker))
}

func TestWalkSetupAndPageWorkStayBoundedAcrossSubtreeSizes(t *testing.T) {
	t.Parallel()
	for _, driver := range storetest.WalkTestDrivers() {
		t.Run(driver.Name, func(t *testing.T) {
			checkWalkSetupAndPageWorkStayBoundedAcrossSubtreeSizes(t, func(t *testing.T) *store.Store {
				t.Helper()
				return storetest.NewTestStoreWithDriver(t, driver.Driver)
			})
		})
	}
}

func checkWalkSetupAndPageWorkStayBoundedAcrossSubtreeSizes(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	var setupReads int64
	for _, size := range []int{8, 800} {
		s := open(t)
		for i := range size {
			storetest.MustDir(t, s, s.RootID(), fmt.Sprintf("node-%04d", i))
		}

		walker, err := s.BeginWalk(t.Context(), "/", 7, false)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, walker.Close()) })
		before := walker.Stats()
		if setupReads == 0 {
			setupReads = before.SetupNodeReads
		}
		assert.Equal(t, setupReads, before.SetupNodeReads)
		assert.LessOrEqual(t, before.SetupNodeReads, int64(2))

		page, err := walker.Next(t.Context())
		require.NoError(t, err)
		require.Len(t, page, 7)
		after := walker.Stats()
		assert.Equal(t, int64(len(page)), after.LastPageRowsExamined)
		assert.LessOrEqual(t, after.LastPageIndexedSeeks, int64(2*len(page)))
	}
}

func TestWalkLiveOnlySeekUsesPartialIndexAcrossTrashedCardinality(t *testing.T) {
	t.Parallel()
	for _, driver := range storetest.WalkTestDrivers() {
		t.Run(driver.Name, func(t *testing.T) {
			for _, first := range []bool{true, false} {
				name := "next sibling"
				if first {
					name = "first child"
				}
				t.Run(name+" plan", func(t *testing.T) {
					s := storetest.NewTestStoreWithDriver(t, driver.Driver)
					query, args := corestore.WalkSeekQuery(s.RootID(), false, "middle", 1, first, false)
					plan := storetest.ExplainQueryPlan(t, s, query, args...)
					// SQLite 3.55 reports an index-only lookup as COVERING INDEX.
					plan = strings.ReplaceAll(plan, "USING COVERING INDEX", "USING INDEX")
					assert.Contains(t, plan, "USING INDEX live_sibling_names")
				})
			}

			var baseline corestore.WalkStats
			for _, trashed := range []int{0, 4000} {
				s := storetest.NewTestStoreWithDriver(t, driver.Driver)
				insertTrashedWalkSiblings(t, s, trashed/2, "a")
				live := storetest.MustFile(t, s, s.RootID(), "middle", storetest.FakeHash("91"), 1,
					"text/plain")
				insertTrashedWalkSiblings(t, s, trashed/2, "z")

				walker, err := s.BeginWalk(t.Context(), "/", 2, false)
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, walker.Close()) })
				page, err := walker.Next(t.Context())
				require.NoError(t, err)
				require.Len(t, page, 2)
				assert.Equal(t, "/", page[0].Path)
				assert.Equal(t, corestore.WalkEntry{Path: "/middle", Node: live}, page[1])
				stats := walker.Stats()
				assert.Equal(t, int64(2), stats.LastPageRowsExamined)
				assert.Equal(t, int64(2), stats.LastPageIndexedSeeks)
				if trashed == 0 {
					baseline = stats
				} else {
					assert.Equal(t, baseline.LastPageRowsExamined, stats.LastPageRowsExamined)
					assert.Equal(t, baseline.LastPageIndexedSeeks, stats.LastPageIndexedSeeks)
				}
			}
		})
	}
}

func TestWalkIncludeTrashUsesBoundedDuplicateRangeSeeksAcrossCardinality(t *testing.T) {
	t.Parallel()
	for _, driver := range storetest.WalkTestDrivers() {
		t.Run(driver.Name, func(t *testing.T) {
			s := storetest.NewTestStoreWithDriver(t, driver.Driver)
			query, args := corestore.WalkSeekQuery(s.RootID(), true, "duplicate", 1, false, false)
			plan := storetest.ExplainQueryPlan(t, s, query, args...)
			assert.Contains(t, plan, "parent_id=? AND name=? AND id>?")
			query, args = corestore.WalkNextNameSeekQuery(s.RootID(), "duplicate", false)
			plan = storetest.ExplainQueryPlan(t, s, query, args...)
			assert.Contains(t, plan, "parent_id=? AND name>?")

			for _, count := range []int{4, 4000} {
				s := storetest.NewTestStoreWithDriver(t, driver.Driver)
				duplicateIDs := insertDuplicateTrashedWalkSiblings(t, s, count)
				zulu := storetest.MustDir(t, s, s.RootID(), "zulu")
				walker, err := s.BeginWalk(t.Context(), "/", 2, true)
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, walker.Close()) })

				wantIDs := append([]int64{s.RootID()}, duplicateIDs...)
				wantIDs = append(wantIDs, zulu.ID)
				pageCount := 3
				for pageIndex := range pageCount {
					page, err := walker.Next(t.Context())
					require.NoError(t, err)
					require.Len(t, page, 2)
					for offset, entry := range page {
						index := pageIndex*2 + offset
						assert.Equal(t, wantIDs[index], entry.Node.ID)
						wantPath := "/duplicate"
						if index == 0 {
							wantPath = "/"
						} else if index == len(wantIDs)-1 {
							wantPath = "/zulu"
						}
						assert.Equal(t, wantPath, entry.Path)
					}
					stats := walker.Stats()
					assert.Equal(t, int64(2), stats.LastPageRowsExamined)
					wantSeeks := int64(4)
					if pageIndex == 0 {
						wantSeeks = 3
					} else if count == 4 && pageIndex == 2 {
						wantSeeks = 6
					}
					assert.Equal(t, wantSeeks, stats.LastPageIndexedSeeks)
				}
			}
		})
	}
}

func insertTrashedWalkSiblings(t *testing.T, s *store.Store, count int, prefix string) {
	t.Helper()
	tx, err := s.DB.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	for i := range count {
		storetest.MustExec(t, tx, `
			INSERT INTO nodes (
				parent_id, name, kind, created_at, modified_at, trashed_at
			) VALUES (?, ?, 'dir', ?, ?, ?)`,
			s.RootID(), fmt.Sprintf("%s-%04d", prefix, i),
			"2026-07-21T00:00:00.000000000Z", "2026-07-21T00:00:00.000000000Z",
			"2026-07-21T00:00:00.000000000Z")
	}
	require.NoError(t, tx.Commit())
}

func insertDuplicateTrashedWalkSiblings(t *testing.T, s *store.Store, count int) []int64 {
	t.Helper()
	tx, err := s.DB.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	ids := make([]int64, 0, count)
	for range count {
		result, err := tx.ExecContext(t.Context(), `
			INSERT INTO nodes (
				parent_id, name, kind, created_at, modified_at, trashed_at
			) VALUES (?, 'duplicate', 'dir', ?, ?, ?)`,
			s.RootID(), "2026-07-21T00:00:00.000000000Z",
			"2026-07-21T00:00:00.000000000Z", "2026-07-21T00:00:00.000000000Z")
		require.NoError(t, err)
		id, err := result.LastInsertId()
		require.NoError(t, err)
		ids = append(ids, id)
	}
	require.NoError(t, tx.Commit())
	return ids
}

func TestWalkOrdersWideDuplicateDirectoryFrontierGlobally(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	wantIDs := []int64{s.RootID()}
	for i := range 20 {
		dir := storetest.MustDir(t, s, s.RootID(), "duplicate")
		child := storetest.MustFile(t, s, dir.ID, "child", storetest.FakeHash(fmt.Sprintf("%02d", i)), 1,
			"text/plain")
		wantIDs = append(wantIDs, dir.ID, child.ID)
		dir = storetest.MustNode(t, s, dir.ID)
		storetest.MustTrash(t, s, dir.ID, dir.Revision)
	}
	sibling := storetest.MustDir(t, s, s.RootID(), "duplicate-0")
	wantIDs = append(wantIDs, sibling.ID)

	walker, err := s.BeginWalk(t.Context(), "/", 3, true)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, walker.Close()) })
	entries := collectStoreWalk(t, walker)
	want := append([]corestore.WalkEntry(nil), entries...)
	sort.Slice(want, func(i, j int) bool {
		if want[i].Path != want[j].Path {
			return want[i].Path < want[j].Path
		}
		return want[i].Node.ID < want[j].Node.ID
	})
	assert.Equal(t, want, entries)
	assert.Len(t, entries, 42)
	gotIDs := make([]int64, 0, len(entries))
	for _, entry := range entries {
		gotIDs = append(gotIDs, entry.Node.ID)
	}
	assert.ElementsMatch(t, wantIDs, gotIDs)
}

func TestWalkEnforcesDepthAndPathBoundsIncrementally(t *testing.T) {
	t.Parallel()
	t.Run("depth", func(t *testing.T) {
		for _, test := range []struct {
			name      string
			depth     int
			wantError bool
		}{
			{name: "at limit", depth: corestore.MaxWalkDepth},
			{name: "past limit", depth: corestore.MaxWalkDepth + 1, wantError: true},
		} {
			t.Run(test.name, func(t *testing.T) {
				s := storetest.New(t)
				parentID := s.RootID()
				for depth := 1; depth <= test.depth; depth++ {
					dir := storetest.MustDir(t, s, parentID, "x")
					parentID = dir.ID
				}

				walker, err := s.BeginWalk(t.Context(), "/", corestore.MaxWalkPageSize, false)
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, walker.Close()) })
				page, err := walker.Next(t.Context())
				if test.wantError {
					assert.Nil(t, page)
					require.ErrorContains(t, err, "walk depth exceeds 256")
					return
				}
				require.NoError(t, err)
				assert.Len(t, page, corestore.MaxWalkDepth+1)
			})
		}
	})

	t.Run("path bytes", func(t *testing.T) {
		s := storetest.New(t)
		storetest.MustDir(t, s, s.RootID(), strings.Repeat("x", corestore.MaxWalkPathBytes))

		walker, err := s.BeginWalk(t.Context(), "/", 2, false)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, walker.Close()) })
		_, err = walker.Next(t.Context())
		require.ErrorContains(t, err, "walk path exceeds 16384 bytes")
	})
}

func TestWalkMidPageCancellationRollsBackFrontierAndStats(t *testing.T) {
	t.Parallel()
	for _, driver := range storetest.WalkTestDrivers() {
		t.Run(driver.Name, func(t *testing.T) {
			checkWalkMidPageCancellationRollsBackFrontierAndStats(t, func(t *testing.T) *store.Store {
				t.Helper()
				return storetest.NewTestStoreWithDriver(t, driver.Driver)
			})
		})
	}
}

func checkWalkMidPageCancellationRollsBackFrontierAndStats(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s := open(t)
	children := make([]corestore.Node, 0, 40)
	for i := range 40 {
		name := fmt.Sprintf("child-%02d", i)
		child := storetest.MustDir(t, s, s.RootID(), name)
		children = append(children, child)
	}
	root := storetest.MustNode(t, s, s.RootID())
	walker, err := s.BeginWalk(t.Context(), "/", 20, false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, walker.Close()) })
	before := walker.Stats()

	cancelCtx, cancel := context.WithCancel(t.Context())
	walker.PageContextErr = func(ctx context.Context, rowsExamined int64) error {
		if rowsExamined == 1 {
			cancel()
		}
		return ctx.Err()
	}
	page, err := walker.Next(cancelCtx)
	assert.Nil(t, page)
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, before, walker.Stats(),
		"a rolled-back page must not publish partial work counters")

	page, err = walker.Next(t.Context())
	require.NoError(t, err)
	require.Len(t, page, 20)
	assert.Equal(t, corestore.WalkEntry{Path: "/", Node: root}, page[0])
	for i := 1; i < 20; i++ {
		assert.Equal(t, corestore.WalkEntry{
			Path: fmt.Sprintf("/child-%02d", i-1), Node: children[i-1],
		}, page[i])
	}
}

func collectStoreWalk(t *testing.T, walker *corestore.Walker) []corestore.WalkEntry {
	t.Helper()
	var entries []corestore.WalkEntry
	for {
		page, err := walker.Next(t.Context())
		if err != nil {
			require.ErrorIs(t, err, io.EOF)
			return entries
		}
		entries = append(entries, page...)
	}
}
