package corestore_test

import (
	"context"
	"database/sql"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
	"go.kenn.io/docbank/internal/vaultrecord"
)

func TestDirectoryChildrenPageUsesLiveChildIndex(t *testing.T) {
	t.Parallel()
	for _, driver := range storetest.WalkTestDrivers() {
		t.Run(driver.Name, func(t *testing.T) {
			s := storetest.NewTestStoreWithDriver(t, driver.Driver)
			plan := storetest.ExplainQueryPlan(t, s, corestore.DirectoryChildrenPageIDsSQL, s.RootID(), 1000, 0)
			assert.Contains(t, plan, "USING COVERING INDEX nodes_live_children")
			assert.NotContains(t, plan, "TEMP B-TREE")

			plan = storetest.ExplainQueryPlan(t, s, corestore.DirectoryChildrenCountSQL, s.RootID())
			// SQLite 3.55 can count live children from the partial sibling-name
			// index instead of nodes_live_children. Both are covering lookups.
			assert.True(t,
				strings.Contains(plan, "USING COVERING INDEX nodes_live_children") ||
					strings.Contains(plan, "USING COVERING INDEX live_sibling_names"),
				plan)
		})
	}
}

func TestDirectoryChildrenPageOrdersBeforeItCutsThePage(t *testing.T) {
	t.Parallel()
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			var s *store.Store
			if backend == "postgres" {
				s = storetest.NewPostgresQueryStore(t)
			} else {
				s = storetest.New(t)
			}
			dir := storetest.MustDir(t, s, s.RootID(), "list")
			modified := func(node corestore.Node, day string) {
				storetest.MustExec(t, s.WriteDB, `UPDATE nodes SET modified_at=$1 WHERE id=$2`, "2026-01-"+day+"T00:00:00.000000000Z", node.ID)
			}
			modified(storetest.MustDir(t, s, dir.ID, "zdir"), "05")
			modified(storetest.MustDir(t, s, dir.ID, "adir"), "04")
			for _, file := range []struct {
				name, mime, day string
				size            int64
			}{
				{"a.txt", "text/plain", "03", 1},
				{"b.pdf", "application/pdf", "01", 5},
				{"c.txt", "text/plain; charset=utf-8", "01", 5},
				{"d.eml", "message/rfc822", "02", 2},
			} {
				modified(storetest.MustFile(t, s, dir.ID, file.name, storetest.FakeHash(file.name), file.size, file.mime), file.day)
			}
			for _, tc := range []struct {
				order corestore.ChildOrder
				want  string
			}{
				{corestore.ChildOrder{}, "adir zdir a.txt b.pdf c.txt d.eml"},
				{corestore.ChildOrder{Sort: corestore.ChildSortName, Descending: true}, "zdir adir d.eml c.txt b.pdf a.txt"},
				{corestore.ChildOrder{Sort: corestore.ChildSortSize}, "adir zdir a.txt d.eml b.pdf c.txt"},
				{corestore.ChildOrder{Sort: corestore.ChildSortSize, Descending: true}, "adir zdir b.pdf c.txt d.eml a.txt"},
				{corestore.ChildOrder{Sort: corestore.ChildSortModified}, "adir zdir b.pdf c.txt d.eml a.txt"},
				{corestore.ChildOrder{Sort: corestore.ChildSortModified, Descending: true}, "zdir adir a.txt d.eml b.pdf c.txt"},
				{corestore.ChildOrder{Sort: corestore.ChildSortType}, "adir zdir d.eml b.pdf a.txt c.txt"},
				{corestore.ChildOrder{Sort: corestore.ChildSortType, Descending: true}, "adir zdir a.txt c.txt b.pdf d.eml"},
			} {
				var names []string
				for offset := 0; offset <= 6; offset += 4 {
					page, err := s.DirectoryChildrenPage(t.Context(), dir.ID, tc.order, 4, offset)
					require.NoError(t, err)
					assert.Equal(t, 6, page.Total)
					for _, child := range page.Children {
						names = append(names, child.Name)
					}
				}
				assert.Equal(t, tc.want, strings.Join(names, " "), "%+v", tc.order)
			}
		})
	}
}

func TestNodeViewPinsNodeAndPathAcrossConcurrentTrash(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	parent := storetest.MustDir(t, s, s.RootID(), "archive")
	node := storetest.MustDir(t, s, parent.ID, "records")

	trashStarted := make(chan struct{})
	trashed := make(chan error, 1)
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	snapshot, err := corestore.NodeByIDTx(t.Context(), tx, node.ID)
	require.NoError(t, err)

	go func() {
		close(trashStarted)
		_, _, trashErr := s.Trash(context.Background(), node.ID, node.Revision)
		trashed <- trashErr
	}()
	<-trashStarted
	view, err := corestore.NodeViewForNode(ctx, tx, snapshot)
	require.NoError(t, err)
	assert.Nil(t, view.Node.TrashedAt)
	assert.Equal(t, "/archive/records", view.Path)
	require.NoError(t, tx.Commit())
	require.NoError(t, <-trashed)

	after, err := s.NodeViewByID(ctx, node.ID)
	require.NoError(t, err)
	assert.NotNil(t, after.Node.TrashedAt)
	assert.Empty(t, after.Path)
}

func TestMkdirAndLookup(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()

	docs := storetest.MustDir(t, s, s.RootID(), "docs")
	assert.Equal(t, "docs", docs.Name)
	assert.True(t, docs.IsDir())
	assert.Equal(t, int64(1), docs.Revision)

	byID := storetest.MustNode(t, s, docs.ID)
	assert.Equal(t, docs.ID, byID.ID)

	byPath := storetest.MustNodeAt(t, s, "/docs")
	assert.Equal(t, docs.ID, byPath.ID)

	root := storetest.MustNodeAt(t, s, "/")
	assert.Equal(t, s.RootID(), root.ID)

	_, err := s.NodeByPath(ctx, "/nope")
	require.ErrorIs(t, err, corestore.ErrNotFound)

	p, err := s.Path(ctx, docs.ID)
	require.NoError(t, err)
	assert.Equal(t, "/docs", p)
}

func TestChildByNameNormalizesAndExcludesTrash(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	created := storetest.MustDir(t, s, s.RootID(), "café")

	got, err := s.ChildByName(ctx, s.RootID(), "cafe\u0301")
	require.NoError(t, err)
	assert.Equal(t, created.ID, got.ID)

	trashed := storetest.MustFile(t, s, s.RootID(), "old.txt", storetest.FakeHash("child-trash"), 1, "text/plain")
	storetest.MustTrash(t, s, trashed.ID, trashed.Revision)
	_, err = s.ChildByName(ctx, s.RootID(), "old.txt")
	assert.ErrorIs(t, err, corestore.ErrNotFound)
}

func TestPathOnMissingNodeReturnsNotFound(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()

	_, err := s.Path(ctx, 99999)
	assert.ErrorIs(t, err, corestore.ErrNotFound)
}

func TestMkdirRejectsCollisionAndBadNames(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()

	storetest.MustDir(t, s, s.RootID(), "docs")
	_, err := s.Mkdir(ctx, s.RootID(), "docs")
	require.ErrorIs(t, err, corestore.ErrExists)
	_, err = s.Mkdir(ctx, s.RootID(), "a/b")
	require.ErrorIs(t, err, vaultrecord.ErrInvalidName)
}

func TestMkdirPathCreatesOneExactDirectory(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()

	projects := storetest.MustDir(t, s, s.RootID(), "Projects")
	created, path, err := s.MkdirPath(ctx, "/Projects/Reports/")
	require.NoError(t, err)
	assert.Equal(t, "/Projects/Reports", path)
	assert.Equal(t, "Reports", created.Name)
	assert.Equal(t, projects.ID, *created.ParentID)

	resolved := storetest.MustNodeAt(t, s, path)
	assert.Equal(t, created.ID, resolved.ID)

	_, _, err = s.MkdirPath(ctx, "/Projects/Reports")
	require.ErrorIs(t, err, corestore.ErrExists)
	_, _, err = s.MkdirPath(ctx, "/Missing/Reports")
	require.ErrorIs(t, err, corestore.ErrNotFound)
	_, _, err = s.MkdirPath(ctx, "/")
	require.ErrorIs(t, err, corestore.ErrExists)
	_, _, err = s.MkdirPath(ctx, "Projects/Relative")
	require.ErrorIs(t, err, vaultrecord.ErrInvalidName)
	_, _, err = s.MkdirPath(ctx, "/Projects/../Reports")
	require.ErrorIs(t, err, vaultrecord.ErrInvalidName)
}

func TestMkdirPathRejectsFileParent(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	storetest.MustFile(t, s, s.RootID(), "document.txt", storetest.FakeHash("mkdir-parent"), 1, "text/plain")

	_, _, err := s.MkdirPath(t.Context(), "/document.txt/child")
	require.ErrorIs(t, err, corestore.ErrNotDir)
}

func TestMkdirBumpsParentRevision(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)

	before := storetest.MustNode(t, s, s.RootID())
	storetest.MustDir(t, s, s.RootID(), "docs")
	after := storetest.MustNode(t, s, s.RootID())
	assert.Equal(t, before.Revision+1, after.Revision)
}

func TestMkdirAllCreatesIntermediates(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()

	leaf, err := s.MkdirAll(ctx, "/a/b/c")
	require.NoError(t, err)
	p, err := s.Path(ctx, leaf.ID)
	require.NoError(t, err)
	assert.Equal(t, "/a/b/c", p)

	// Idempotent.
	again, err := s.MkdirAll(ctx, "/a/b/c")
	require.NoError(t, err)
	assert.Equal(t, leaf.ID, again.ID)
}

func TestMkdirAllConcurrent(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()

	const n = 8
	var wg sync.WaitGroup
	ids := make([]int64, n)
	errs := make([]error, n)
	for i := range n {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			leaf, err := s.MkdirAll(ctx, "/a/b/c")
			ids[i] = leaf.ID
			errs[i] = err
		}(i)
	}
	wg.Wait()

	for i := range n {
		require.NoError(t, errs[i])
		assert.Equal(t, ids[0], ids[i])
	}

	kids, err := s.Children(ctx, s.RootID())
	require.NoError(t, err)
	require.Len(t, kids, 1)
	assert.Equal(t, "a", kids[0].Name)
}

func TestChildrenSortedDirsFirst(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()

	storetest.MustDir(t, s, s.RootID(), "zdir")
	storetest.MustDir(t, s, s.RootID(), "adir")
	storetest.MustFile(t, s, s.RootID(), "alpha.txt", strings.Repeat("a", 64), 1, "text/plain")

	kids, err := s.Children(ctx, s.RootID())
	require.NoError(t, err)
	require.Len(t, kids, 3)
	assert.Equal(t, "adir", kids[0].Name)
	assert.Equal(t, "zdir", kids[1].Name)
	assert.Equal(t, "alpha.txt", kids[2].Name)

	_, err = s.Children(ctx, kids[0].ID)
	require.NoError(t, err)
}

func TestChildrenPageBoundsResultsAndPreservesTotal(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()

	dir := storetest.MustDir(t, s, s.RootID(), "inbox")
	storetest.MustDir(t, s, dir.ID, "zdir")
	storetest.MustDir(t, s, dir.ID, "adir")
	for _, name := range []string{"bravo.txt", "alpha.txt"} {
		storetest.MustFile(t, s, dir.ID, name, strings.Repeat("a", 64), 1, "text/plain")
	}
	storetest.MustDir(t, s, s.RootID(), "outside")
	deleted := storetest.MustDir(t, s, dir.ID, "deleted")
	storetest.MustTrash(t, s, deleted.ID, corestore.UnconditionalRev)

	first, total, err := s.ChildrenPage(ctx, dir.ID, 3, 0)
	require.NoError(t, err)
	assert.Equal(t, 4, total)
	require.Len(t, first, 3)
	assert.Equal(t, []string{"adir", "zdir", "alpha.txt"}, []string{
		first[0].Name, first[1].Name, first[2].Name,
	})
	assert.Equal(t, strings.Repeat("a", 64), first[2].BlobHash)
	assert.Equal(t, int64(1), first[2].Size)
	assert.Equal(t, "text/plain", first[2].MimeType)

	last, total, err := s.ChildrenPage(ctx, dir.ID, 3, 3)
	require.NoError(t, err)
	assert.Equal(t, 4, total)
	require.Len(t, last, 1)
	assert.Equal(t, "bravo.txt", last[0].Name)

	empty, total, err := s.ChildrenPage(ctx, dir.ID, 3, 4)
	require.NoError(t, err)
	assert.Equal(t, 4, total)
	assert.Empty(t, empty)

	_, _, err = s.ChildrenPage(ctx, first[2].ID, 3, 0)
	require.ErrorIs(t, err, corestore.ErrNotDir)
	_, _, err = s.ChildrenPage(ctx, 1<<62, 3, 0)
	require.ErrorIs(t, err, corestore.ErrNotFound)
	_, _, err = s.ChildrenPage(ctx, s.RootID(), 0, 0)
	require.Error(t, err)
	_, _, err = s.ChildrenPage(ctx, s.RootID(), 3, -1)
	require.Error(t, err)
}
