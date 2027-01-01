package corestore_test

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
	"go.kenn.io/docbank/internal/vaultrecord"
)

func checkTagLifecycleAndNodeRevisions(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s := open(t)
	ctx := t.Context()
	one := storetest.MustDir(t, s, s.RootID(), "one")
	two := storetest.MustDir(t, s, s.RootID(), "two")

	tag := storetest.MustTag(t, s, "cafe\u0301")
	require.NoError(t, corestore.ValidateUUIDv4(tag.ID))
	assert.Equal(t, "café", tag.Name)
	assert.Equal(t, int64(1), tag.Revision)
	assert.Zero(t, tag.AssignmentCount)

	byName, err := s.TagByName(ctx, "café")
	require.NoError(t, err)
	assert.Equal(t, tag, byName)
	_, err = s.CreateTag(ctx, "café")
	require.ErrorIs(t, err, corestore.ErrExists)

	change := storetest.MustAssignTag(t, s, tag.ID, one.ID, one.Revision)
	one = change.Node
	assert.True(t, change.Changed)
	assert.Equal(t, int64(2), one.Revision)
	assert.Equal(t, "/one", change.Path)
	assert.Equal(t, int64(2), change.Tag.Revision)
	assert.Equal(t, 1, change.Tag.AssignmentCount)

	change = storetest.MustAssignTag(t, s, tag.ID, one.ID, one.Revision)
	assert.False(t, change.Changed)
	assert.Equal(t, one.Revision, change.Node.Revision)
	assert.Equal(t, "/one", change.Path)
	assert.Equal(t, 1, change.Tag.AssignmentCount)

	change, err = s.AssignTag(ctx, tag.ID, two.ID, two.Revision+1)
	require.ErrorIs(t, err, corestore.ErrStaleRevision)
	assert.False(t, change.Changed)
	change = storetest.MustAssignTag(t, s, tag.ID, two.ID, two.Revision)
	two = change.Node
	assert.True(t, change.Changed)
	assert.Equal(t, int64(3), change.Tag.Revision)

	renamed, err := s.RenameTag(ctx, tag.ID, change.Tag.Revision, "archive")
	require.NoError(t, err)
	assert.Equal(t, 2, renamed.AssignmentCount)
	assert.Equal(t, int64(4), renamed.Revision)
	oneAfterRename := storetest.MustNode(t, s, one.ID)
	twoAfterRename := storetest.MustNode(t, s, two.ID)
	assert.Equal(t, one.Revision+1, oneAfterRename.Revision)
	assert.Equal(t, two.Revision+1, twoAfterRename.Revision)

	change, err = s.UnassignTag(ctx, tag.ID, one.ID, oneAfterRename.Revision)
	require.NoError(t, err)
	one = change.Node
	assert.True(t, change.Changed)
	assert.Equal(t, 1, change.Tag.AssignmentCount)
	assert.Equal(t, int64(5), change.Tag.Revision)
	assert.Equal(t, oneAfterRename.Revision+1, one.Revision)

	deleted, err := s.DeleteTag(ctx, tag.ID, change.Tag.Revision)
	require.NoError(t, err)
	assert.Equal(t, "archive", deleted.Name)
	assert.Equal(t, 1, deleted.AssignmentCount)
	_, err = s.TagByID(ctx, tag.ID)
	require.ErrorIs(t, err, corestore.ErrNotFound)
	twoAfterDelete := storetest.MustNode(t, s, two.ID)
	assert.Equal(t, twoAfterRename.Revision+1, twoAfterDelete.Revision)

	var assignments int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM node_tags`).Scan(&assignments))
	assert.Zero(t, assignments)
}

func TestTagRenameAndDeleteRejectStaleRevision(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	tag := storetest.MustTag(t, s, "records")
	node := storetest.MustDir(t, s, s.RootID(), "records")
	change := storetest.MustAssignTag(t, s, tag.ID, node.ID, node.Revision)

	_, err := s.RenameTag(ctx, tag.ID, tag.Revision, "archive")
	require.ErrorIs(t, err, corestore.ErrStaleRevision)
	_, err = s.DeleteTag(ctx, tag.ID, tag.Revision)
	require.ErrorIs(t, err, corestore.ErrStaleRevision)

	current, err := s.TagByID(ctx, tag.ID)
	require.NoError(t, err)
	assert.Equal(t, "records", current.Name)
	assert.Equal(t, change.Tag.Revision, current.Revision)
	assert.Equal(t, 1, current.AssignmentCount)
}

func checkTagPagesKeepAssignmentCounts(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s := open(t)
	ctx := t.Context()
	tags, total, err := s.Tags(ctx, 1, 0)
	require.NoError(t, err)
	require.Empty(t, tags)
	require.Zero(t, total)

	beta := storetest.MustTag(t, s, "beta")
	alpha := storetest.MustTag(t, s, "alpha")
	empty := storetest.MustTag(t, s, "empty")
	node := storetest.MustDir(t, s, s.RootID(), "tagged")
	storetest.MustAssignTag(t, s, beta.ID, s.RootID(), corestore.UnconditionalRev)
	storetest.MustAssignTag(t, s, beta.ID, node.ID, corestore.UnconditionalRev)
	storetest.MustAssignTag(t, s, alpha.ID, node.ID, corestore.UnconditionalRev)
	storetest.MustTrash(t, s, node.ID, corestore.UnconditionalRev)

	tags, total, err = s.Tags(ctx, 1, 0)
	require.NoError(t, err)
	require.Equal(t, 3, total)
	require.Equal(t, []vaultrecord.Tag{{ID: alpha.ID, Name: "alpha", Revision: 2, AssignmentCount: 1}}, tags)
	tags, total, err = s.Tags(ctx, 1, 1)
	require.NoError(t, err)
	require.Equal(t, 3, total)
	require.Equal(t, []vaultrecord.Tag{{ID: beta.ID, Name: "beta", Revision: 3, AssignmentCount: 2}}, tags)
	tags, total, err = s.Tags(ctx, 1, 2)
	require.NoError(t, err)
	require.Equal(t, 3, total)
	require.Equal(t, []vaultrecord.Tag{empty}, tags)
	tags, total, err = s.Tags(ctx, 1, 3)
	require.NoError(t, err)
	require.Empty(t, tags)
	require.Equal(t, 3, total)

	tags, total, err = s.NodeTags(ctx, node.ID, 1, 1)
	require.NoError(t, err)
	require.Equal(t, 2, total)
	require.Equal(t, []vaultrecord.Tag{{ID: beta.ID, Name: "beta", Revision: 3, AssignmentCount: 2}}, tags)
	tags, total, err = s.NodeTags(ctx, s.RootID(), 1, 0)
	require.NoError(t, err)
	require.Equal(t, 1, total)
	require.Equal(t, []vaultrecord.Tag{{ID: beta.ID, Name: "beta", Revision: 3, AssignmentCount: 2}}, tags)
	tags, total, err = s.NodeTags(ctx, node.ID, 1, 2)
	require.NoError(t, err)
	require.Empty(t, tags)
	require.Equal(t, 2, total)

	for _, want := range []vaultrecord.Tag{
		{ID: alpha.ID, Name: "alpha", Revision: 2, AssignmentCount: 1},
		{ID: beta.ID, Name: "beta", Revision: 3, AssignmentCount: 2},
		{ID: empty.ID, Name: "empty", Revision: 1, AssignmentCount: 0},
	} {
		byID, err := s.TagByID(ctx, want.ID)
		require.NoError(t, err)
		require.Equal(t, want, byID)
		byName, err := s.TagByName(ctx, want.Name)
		require.NoError(t, err)
		require.Equal(t, want, byName)
	}
	unchanged := storetest.MustAssignTag(t, s, beta.ID, node.ID, corestore.UnconditionalRev)
	require.False(t, unchanged.Changed)
	require.Equal(t, vaultrecord.Tag{ID: beta.ID, Name: "beta", Revision: 3, AssignmentCount: 2}, unchanged.Tag)
}

func TestTagQueriesAreBoundedAndIncludeTrashedNodes(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	first := storetest.MustTag(t, s, "beta")
	second := storetest.MustTag(t, s, "alpha")
	node := storetest.MustDir(t, s, s.RootID(), "tagged")
	change := storetest.MustAssignTag(t, s, first.ID, node.ID, node.Revision)
	node = change.Node
	assert.Equal(t, "/tagged", change.Path)
	change = storetest.MustAssignTag(t, s, second.ID, node.ID, node.Revision)
	node = change.Node
	node = storetest.MustTrash(t, s, node.ID, node.Revision)
	change = storetest.MustAssignTag(t, s, first.ID, node.ID, node.Revision)
	assert.False(t, change.Changed)
	assert.Empty(t, change.Path)
	node = change.Node

	tags, total, err := s.Tags(ctx, 1, 0)
	require.NoError(t, err)
	assert.Equal(t, 2, total)
	require.Len(t, tags, 1)
	assert.Equal(t, "alpha", tags[0].Name)

	nodeTags, total, err := s.NodeTags(ctx, node.ID, 10, 0)
	require.NoError(t, err)
	assert.Equal(t, 2, total)
	require.Len(t, nodeTags, 2)
	assert.Equal(t, []string{"alpha", "beta"}, []string{nodeTags[0].Name, nodeTags[1].Name})
	nodeTags, total, err = s.NodeTags(ctx, s.RootID(), 10, 0)
	require.NoError(t, err)
	assert.Empty(t, nodeTags)
	assert.Zero(t, total)

	nodes, total, err := s.TaggedNodes(ctx, first.ID, 10, 0)
	require.NoError(t, err)
	assert.Equal(t, 1, total)
	require.Len(t, nodes, 1)
	assert.Equal(t, node.ID, nodes[0].Node.ID)
	require.NotNil(t, nodes[0].Node.TrashedAt)
	assert.Empty(t, nodes[0].Path)

	const liveMD5 = "098f6bcd4621d373cade4e832627b4f6"
	live := storetest.MustFile(t, s, s.RootID(), "live.txt", storetest.FakeHash("c4"), 4, "text/plain",
		corestore.BlobPhysical{Encoding: "raw", StoredBytes: 4, PackEligible: true, Created: true, MD5: liveMD5})
	storetest.MustAssignTag(t, s, first.ID, live.ID, live.Revision)
	liveNodes, liveTotal, omittedTrashed, err := s.LiveTaggedNodes(ctx, first.ID, 10, 0)
	require.NoError(t, err)
	assert.Equal(t, 1, liveTotal)
	assert.Equal(t, 1, omittedTrashed)
	require.Len(t, liveNodes, 1)
	assert.Equal(t, live.ID, liveNodes[0].Node.ID)
	assert.Equal(t, liveMD5, liveNodes[0].Node.MD5)
	assert.Equal(t, "/live.txt", liveNodes[0].Path)

	_, _, err = s.NodeTags(ctx, 99999, 10, 0)
	require.ErrorIs(t, err, corestore.ErrNotFound)
	_, _, err = s.TaggedNodes(ctx, "00000000-0000-4000-8000-000000000000", 10, 0)
	require.ErrorIs(t, err, corestore.ErrNotFound)
	_, _, err = s.Tags(ctx, 0, 0)
	require.ErrorContains(t, err, "between 1 and")
}

func TestTaggedNodesReturnsRootPath(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	tag := storetest.MustTag(t, s, "root")
	root := storetest.MustNode(t, s, s.RootID())
	change := storetest.MustAssignTag(t, s, tag.ID, root.ID, root.Revision)
	assert.Equal(t, root.Revision+1, change.Node.Revision)
	assert.Equal(t, "/", change.Path)
	assert.Equal(t, 1, change.Tag.AssignmentCount)
	assert.True(t, change.Changed)

	nodes, total, err := s.TaggedNodes(ctx, tag.ID, 10, 0)
	require.NoError(t, err)
	assert.Equal(t, 1, total)
	require.Len(t, nodes, 1)
	assert.Equal(t, "/", nodes[0].Path)
}

func checkTaggedNodePagesKeepCurrentMetadataAndTrashCounts(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s := open(t)
	ctx := t.Context()
	tag := storetest.MustTag(t, s, "records")
	empty := storetest.MustTag(t, s, "empty")
	dir := storetest.MustDir(t, s, s.RootID(), "docs")
	trashed := storetest.MustFile(t, s, dir.ID, "z.txt", storetest.FakeHash("a1"), 3, "text/plain")
	live := storetest.MustFile(t, s, dir.ID, "a.txt", storetest.FakeHash("b2"), 5, "text/plain")
	for _, id := range []int64{dir.ID, trashed.ID, live.ID} {
		storetest.MustAssignTag(t, s, tag.ID, id, corestore.UnconditionalRev)
	}
	trashed = storetest.MustTrash(t, s, trashed.ID, corestore.UnconditionalRev)
	live, _ = storetest.MustReplace(t, s, live.ID, corestore.UnconditionalRev,
		storetest.FakeHash("d4"), 4, "application/pdf",
		corestore.BlobPhysical{Encoding: "raw", StoredBytes: 4, Created: true,
			MD5: "098f6bcd4621d373cade4e832627b4f6"})

	// IDs, not names, define page order. Trashed assignments retain metadata
	// but have no path; the live page applies its filter before the offset.
	nodes, total, err := s.TaggedNodes(ctx, tag.ID, 1, 1)
	require.NoError(t, err)
	require.Equal(t, 3, total)
	require.Equal(t, []corestore.TaggedNode{{Node: trashed}}, nodes)
	nodes, total, err = s.TaggedNodes(ctx, tag.ID, 1, 2)
	require.NoError(t, err)
	require.Equal(t, 3, total)
	require.Equal(t, []corestore.TaggedNode{{Node: live, Path: "/docs/a.txt"}}, nodes)
	nodes, total, omitted, err := s.LiveTaggedNodes(ctx, tag.ID, 1, 1)
	require.NoError(t, err)
	require.Equal(t, 2, total)
	require.Equal(t, 1, omitted)
	require.Equal(t, []corestore.TaggedNode{{Node: live, Path: "/docs/a.txt"}}, nodes)

	nodes, total, omitted, err = s.LiveTaggedNodes(ctx, tag.ID, 1, 2)
	require.NoError(t, err)
	require.Empty(t, nodes)
	require.Equal(t, 2, total)
	require.Equal(t, 1, omitted)
	nodes, total, err = s.TaggedNodes(ctx, tag.ID, 1, 3)
	require.NoError(t, err)
	require.Empty(t, nodes)
	require.Equal(t, 3, total)
	nodes, total, err = s.TaggedNodes(ctx, empty.ID, 1, 0)
	require.NoError(t, err)
	require.Empty(t, nodes)
	require.Zero(t, total)
}

func checkTagAssignmentPathUsesCurrentTopology(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s := open(t)
	ctx := t.Context()
	left := storetest.MustDir(t, s, s.RootID(), "left")
	right := storetest.MustDir(t, s, s.RootID(), "right")
	leaf := storetest.MustDir(t, s, left.ID, "leaf")
	tag := storetest.MustTag(t, s, "topology")

	left = storetest.MustNode(t, s, left.ID)
	storetest.MustMove(t, s, left.ID, right.ID, "moved", left.Revision)
	unchangedLeaf := storetest.MustNode(t, s, leaf.ID)
	assert.Equal(t, leaf.Revision, unchangedLeaf.Revision,
		"moving an ancestor must not be mistaken for a descendant revision change")

	_, err := s.AssignTagPath(ctx, tag.ID, "/left/leaf")
	require.ErrorIs(t, err, corestore.ErrNotFound)
	change, err := s.AssignTagPath(ctx, tag.ID, "/right/moved/leaf")
	require.NoError(t, err)
	assert.Equal(t, leaf.ID, change.Node.ID)
	assert.Equal(t, "/right/moved/leaf", change.Path)
	assert.True(t, change.Changed)

	change, err = s.UnassignTagPath(ctx, tag.ID, "/right/moved/leaf")
	require.NoError(t, err)
	assert.Equal(t, leaf.ID, change.Node.ID)
	assert.Equal(t, "/right/moved/leaf", change.Path)
	assert.True(t, change.Changed)
}

func TestTagByIDDoesNotScanAssignments(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	tag := storetest.MustTag(t, s, "records")
	plan := storetest.ExplainQueryPlan(t, s, corestore.TagByIDSQL, tag.ID)
	require.NotContains(t, plan, "node_tags")
}

func checkTagAssignmentCountsStayExact(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s := open(t)
	ctx := t.Context()
	parent := storetest.MustDir(t, s, s.RootID(), "set")
	one := storetest.MustDir(t, s, parent.ID, "one")
	two := storetest.MustDir(t, s, parent.ID, "two")
	tag := storetest.MustTag(t, s, "records")
	other := storetest.MustTag(t, s, "other")
	storetest.AssertTagAssignmentCounts(t, s)
	for range 2 {
		change := storetest.MustAssignTag(t, s, tag.ID, one.ID, corestore.UnconditionalRev)
		require.Equal(t, 1, change.Tag.AssignmentCount)
		storetest.AssertTagAssignmentCounts(t, s)
	}
	for range 2 {
		change, err := s.AssignTagPath(ctx, tag.ID, "/set/two")
		require.NoError(t, err)
		require.Equal(t, 2, change.Tag.AssignmentCount)
		storetest.AssertTagAssignmentCounts(t, s)
	}
	for range 2 {
		change, err := s.UnassignTag(ctx, tag.ID, one.ID, corestore.UnconditionalRev)
		require.NoError(t, err)
		require.Equal(t, 1, change.Tag.AssignmentCount)
		storetest.AssertTagAssignmentCounts(t, s)
	}
	for range 2 {
		change, err := s.UnassignTagPath(ctx, tag.ID, "/set/two")
		require.NoError(t, err)
		require.Zero(t, change.Tag.AssignmentCount)
		storetest.AssertTagAssignmentCounts(t, s)
	}
	storetest.MustAssignTag(t, s, tag.ID, two.ID, corestore.UnconditionalRev)
	storetest.AssertTagAssignmentCounts(t, s)
	for _, assign := range []bool{true, true, false, false, true} {
		targets := make([]corestore.BatchTagTarget, 0, 3)
		for _, id := range []int64{parent.ID, one.ID, two.ID} {
			node := storetest.MustNode(t, s, id)
			targets = append(targets, corestore.BatchTagTarget{NodeID: id, Revision: node.Revision})
		}
		// Keep one target already unassigned for a mixed removal.
		if !assign {
			_, err := s.UnassignTag(ctx, tag.ID, parent.ID, corestore.UnconditionalRev)
			require.NoError(t, err)
			current := storetest.MustNode(t, s, parent.ID)
			targets[0].Revision = current.Revision
			storetest.AssertTagAssignmentCounts(t, s)
		}
		receipt, err := s.BatchTags(ctx, corestore.BatchTagRequest{OperationID: uuid.New().String(), TagID: tag.ID, Assign: assign, Nodes: targets})
		require.NoError(t, err)
		want := 0
		if assign {
			want = 3
		}
		require.Equal(t, want, receipt.AssignmentCount)
		storetest.AssertTagAssignmentCounts(t, s)
	}
	for _, id := range []int64{one.ID, two.ID, s.RootID()} {
		storetest.MustAssignTag(t, s, other.ID, id, corestore.UnconditionalRev)
		storetest.AssertTagAssignmentCounts(t, s)
	}
	storetest.MustTrash(t, s, parent.ID, corestore.UnconditionalRev)
	storetest.AssertTagAssignmentCounts(t, s)
	before, err := s.TagByID(ctx, tag.ID)
	require.NoError(t, err)
	require.Equal(t, 3, before.AssignmentCount)
	_, err = s.TrashEmpty(ctx, 0, true)
	require.NoError(t, err)
	storetest.AssertTagAssignmentCounts(t, s)
	after, err := s.TagByID(ctx, tag.ID)
	require.NoError(t, err)
	require.Zero(t, after.AssignmentCount)
	require.Equal(t, before.Revision+1, after.Revision)
	deleted, err := s.DeleteTag(ctx, other.ID, corestore.UnconditionalRev)
	require.NoError(t, err)
	require.Equal(t, 1, deleted.AssignmentCount)
	storetest.AssertTagAssignmentCounts(t, s)
}

func TestTaggedNodesCountUsesIndexes(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	const id = "00000000-0000-4000-8000-000000000001"
	assert.Contains(t, storetest.ExplainQueryPlan(t, s, corestore.TaggedTrashedByTagSQL, id), "node_tags_tag_node")
	assert.Contains(t, storetest.ExplainQueryPlan(t, s, corestore.TaggedTrashedByTrashSQL, id), "nodes_trashed")
	assert.Contains(t, storetest.ExplainQueryPlan(t, s, corestore.TagTrashChangedSQL, 1, 2), "INTEGER PRIMARY KEY")
}

func TestLiveTaggedNodesMemoSnapshot(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	tag := storetest.MustTag(t, s, "records")
	node := storetest.MustDir(t, s, s.RootID(), "record")
	storetest.MustAssignTag(t, s, tag.ID, node.ID, corestore.UnconditionalRev)

	var counts atomic.Int64
	readDB := s.DB
	release := make(chan struct{})
	close(release)
	s.DB = sql.OpenDB(storetest.PhotoSearchBeginConnector{Db: readDB, Start: func() {}, Release: release, Query: func(_ context.Context, query string) {
		if strings.Contains(query, "SELECT COUNT(*) FROM nodes n CROSS JOIN node_tags nt") || strings.Contains(query, "SELECT COUNT(*) FROM node_tags nt CROSS JOIN nodes n") {
			counts.Add(1)
		}
	}})
	t.Cleanup(func() { require.NoError(t, s.DB.Close()); require.NoError(t, readDB.Close()) })
	check := func(wantLive, wantOmitted int) {
		t.Helper()
		_, live, omitted, err := s.LiveTaggedNodes(ctx, tag.ID, 10, 0)
		require.NoError(t, err)
		require.Equal(t, wantLive, live)
		require.Equal(t, wantOmitted, omitted)
	}
	check(1, 0)
	check(1, 0)
	require.EqualValues(t, 1, counts.Load())
	_, _, err := s.TaggedNodes(ctx, tag.ID, 10, 0)
	require.NoError(t, err)
	require.EqualValues(t, 1, counts.Load())

	old, err := s.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	require.NoError(t, err)
	t.Cleanup(func() { _ = old.Rollback() })
	count, err := s.TagTrashedCount(ctx, old, tag.ID)
	require.NoError(t, err)
	require.Zero(t, count)
	storetest.MustTrash(t, s, node.ID, corestore.UnconditionalRev)
	check(0, 1)
	require.EqualValues(t, 2, counts.Load())
	count, err = s.TagTrashedCount(ctx, old, tag.ID)
	require.NoError(t, err)
	require.Zero(t, count)
	require.NoError(t, old.Rollback())
	check(0, 1)
	require.EqualValues(t, 3, counts.Load(), "old snapshot must not replace the newer memo")

	_, err = s.UnassignTag(ctx, tag.ID, node.ID, corestore.UnconditionalRev)
	require.NoError(t, err)
	check(0, 0)
	storetest.MustAssignTag(t, s, tag.ID, node.ID, corestore.UnconditionalRev)
	check(0, 1)
	_, _, err = s.Restore(ctx, node.ID, corestore.UnconditionalRev)
	require.NoError(t, err)
	check(1, 0)
	storetest.MustTrash(t, s, node.ID, corestore.UnconditionalRev)
	check(0, 1)
	_, err = s.TrashEmpty(ctx, 0, true)
	require.NoError(t, err)
	check(0, 0)
	require.EqualValues(t, 8, counts.Load())
}

func TestLiveTaggedNodesMemoFeed(t *testing.T) {
	t.Parallel()
	checkLiveTaggedNodesMemoFeed(t, storetest.New)
}

func checkLiveTaggedNodesMemoFeed(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	s := newStore(t)
	ctx := t.Context()
	tag := storetest.MustTag(t, s, "records")
	node := storetest.MustDir(t, s, s.RootID(), "record")
	file := storetest.MustFile(t, s, s.RootID(), "processed.txt", storetest.FakeHash("c4"), 4, "text/plain")
	storetest.MustAssignTag(t, s, tag.ID, node.ID, corestore.UnconditionalRev)

	var counts atomic.Int64
	readDB := s.DB
	release := make(chan struct{})
	close(release)
	s.DB = sql.OpenDB(storetest.PhotoSearchBeginConnector{Db: readDB, Start: func() {}, Release: release, Query: func(_ context.Context, query string) {
		if strings.Contains(query, "SELECT COUNT(*) FROM nodes n CROSS JOIN node_tags nt") || strings.Contains(query, "SELECT COUNT(*) FROM node_tags nt CROSS JOIN nodes n") {
			counts.Add(1)
		}
	}})
	t.Cleanup(func() { require.NoError(t, s.DB.Close()); require.NoError(t, readDB.Close()) })
	check := func(live, omitted, cold int) {
		t.Helper()
		_, gotLive, gotOmitted, err := s.LiveTaggedNodes(ctx, tag.ID, 10, 0)
		require.NoError(t, err)
		require.Equal(t, live, gotLive)
		require.Equal(t, omitted, gotOmitted)
		require.EqualValues(t, cold, counts.Load())
	}
	processed := func() {
		t.Helper()
		var before, after int64
		require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq),0) FROM vault_changes`).Scan(&before))
		require.NoError(t, s.WithStorageTx(ctx, func(tx *sql.Tx) error {
			return corestore.RecordProcessedTx(ctx, tx, file.CurrentVersionID, "")
		}))
		require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq),0) FROM vault_changes`).Scan(&after))
		require.Greater(t, after, before)
	}
	check(1, 0, 1)
	processed()
	check(1, 0, 1)
	processed()
	check(1, 0, 1)
	storetest.MustTrash(t, s, node.ID, corestore.UnconditionalRev)
	check(0, 1, 2)
	processed()
	check(0, 1, 2)
	_, _, err := s.Restore(ctx, node.ID, corestore.UnconditionalRev)
	require.NoError(t, err)
	check(1, 0, 3)

	// Removing through the memo position leaves the next interval resumable.
	processed()
	storetest.MustExec(t, s.DB, `DELETE FROM vault_changes WHERE seq < (SELECT MAX(seq) FROM vault_changes)`)
	check(1, 0, 3)
	// Pruning a trash event leaves a gap and forces a recount.
	storetest.MustTrash(t, s, node.ID, corestore.UnconditionalRev)
	processed()
	processed()
	storetest.MustExec(t, s.DB, `DELETE FROM vault_changes WHERE seq < (SELECT MAX(seq) FROM vault_changes)`)
	check(0, 1, 4)
	_, _, err = s.Restore(ctx, node.ID, corestore.UnconditionalRev)
	require.NoError(t, err)
	check(1, 0, 5)

	rolledBack := errors.New("roll back trash")
	err = s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		current, err := corestore.NodeByIDTx(ctx, tx, node.ID)
		if err != nil {
			return err
		}
		if err := s.TrashNodeTx(ctx, tx, current, corestore.NowRFC3339(), false); err != nil {
			return err
		}
		return rolledBack
	})
	require.ErrorIs(t, err, rolledBack)
	check(1, 0, 5)

	storetest.MustExec(t, s.DB, `DELETE FROM vault_changes`)
	check(1, 0, 6)
	storetest.MustExec(t, s.DB, `UPDATE vault_change_head SET epoch=$1 WHERE singleton=1`, uuid.New().String())
	check(1, 0, 7)
	check(1, 0, 7)
	if s.PostgresSchema != "" {
		tx, err := s.DB.BeginTx(ctx, nil)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback() }()
		storetest.MustExec(t, tx, `SET LOCAL enable_seqscan=off`)
		rows, err := tx.QueryContext(ctx, `EXPLAIN (COSTS OFF) `+corestore.TagTrashChangedSQL, 1, 2)
		require.NoError(t, err)
		defer func() { require.NoError(t, rows.Close()) }()
		var plan strings.Builder
		for rows.Next() {
			var line string
			require.NoError(t, rows.Scan(&line))
			plan.WriteString(line)
		}
		require.NoError(t, rows.Err())
		require.Contains(t, plan.String(), "vault_changes_pkey")
	}
}

func TestLiveTaggedNodesMemoConcurrentChanges(t *testing.T) {
	t.Parallel()
	checkLiveTaggedNodesMemoConcurrentChanges(t, storetest.New)
}

func TestLiveTaggedNodesMemoSubtree(t *testing.T) {
	t.Parallel()
	checkLiveTaggedNodesMemoSubtree(t, storetest.New)
}

func checkLiveTaggedNodesMemoSubtree(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	s := newStore(t)
	ctx := t.Context()
	tag := storetest.MustTag(t, s, "records")
	parent := storetest.MustDir(t, s, s.RootID(), "parent")
	child := storetest.MustDir(t, s, parent.ID, "child")
	for _, id := range []int64{parent.ID, child.ID} {
		storetest.MustAssignTag(t, s, tag.ID, id, corestore.UnconditionalRev)
	}
	check := func(live, omitted int) {
		t.Helper()
		nodes, gotLive, gotOmitted, err := s.LiveTaggedNodes(ctx, tag.ID, 10, 0)
		require.NoError(t, err)
		require.Len(t, nodes, live)
		require.Equal(t, live, gotLive)
		require.Equal(t, omitted, gotOmitted)
	}
	check(2, 0)
	storetest.MustTrash(t, s, child.ID, corestore.UnconditionalRev)
	check(1, 1)
	storetest.MustTrash(t, s, parent.ID, corestore.UnconditionalRev)
	check(0, 2)
	_, _, err := s.Restore(ctx, parent.ID, corestore.UnconditionalRev)
	require.NoError(t, err)
	check(1, 1)
	_, _, err = s.Restore(ctx, child.ID, corestore.UnconditionalRev)
	require.NoError(t, err)
	check(2, 0)
}

func checkLiveTaggedNodesMemoConcurrentChanges(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	for _, kind := range []string{"processed", "trashed"} {
		t.Run(kind, func(t *testing.T) {
			s := newStore(t)
			ctx := t.Context()
			tag := storetest.MustTag(t, s, "records")
			file := storetest.MustFile(t, s, s.RootID(), "record.txt", storetest.FakeHash("c4"), 4, "text/plain")
			storetest.MustAssignTag(t, s, tag.ID, file.ID, corestore.UnconditionalRev)
			_, _, _, err := s.LiveTaggedNodes(ctx, tag.ID, 10, 0)
			require.NoError(t, err)

			readDB := s.DB
			beginRelease := make(chan struct{})
			close(beginRelease)
			started, release := make(chan struct{}), make(chan struct{})
			var blocked atomic.Bool
			s.DB = sql.OpenDB(storetest.PhotoSearchBeginConnector{Db: readDB, Start: func() {}, Release: beginRelease, Query: func(_ context.Context, query string) {
				if strings.Contains(query, "WITH RECURSIVE target AS") && blocked.CompareAndSwap(false, true) {
					close(started)
					<-release
				}
			}})
			t.Cleanup(func() { require.NoError(t, s.DB.Close()); require.NoError(t, readDB.Close()) })
			type result struct {
				nodes         []corestore.TaggedNode
				live, omitted int
				err           error
			}
			done := make(chan result, 1)
			go func() {
				nodes, live, omitted, err := s.LiveTaggedNodes(ctx, tag.ID, 10, 0)
				done <- result{nodes, live, omitted, err}
			}()
			<-started
			if kind == "processed" {
				err = s.WithStorageTx(ctx, func(tx *sql.Tx) error {
					return corestore.RecordProcessedTx(ctx, tx, file.CurrentVersionID, "")
				})
			} else {
				_, _, err = s.Trash(ctx, file.ID, corestore.UnconditionalRev)
			}
			close(release)
			require.NoError(t, err)
			got := <-done
			require.NoError(t, got.err)
			require.Len(t, got.nodes, 1)
			require.Equal(t, 1, got.live)
			require.Zero(t, got.omitted)
			_, live, omitted, err := s.LiveTaggedNodes(ctx, tag.ID, 10, 0)
			require.NoError(t, err)
			if kind == "trashed" {
				require.Zero(t, live)
				require.Equal(t, 1, omitted)
			} else {
				require.Equal(t, 1, live)
				require.Zero(t, omitted)
			}
		})
	}
}

func TestNewTagNames(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	tag, err := s.CreateTag(ctx, " TAX ")
	require.NoError(t, err)
	require.Equal(t, "TAX", tag.Name)

	for _, name := range []string{"   ", "records\n"} {
		_, err = s.CreateTag(ctx, name)
		require.ErrorIs(t, err, vaultrecord.ErrInvalidTag)
		_, err = s.RenameTag(ctx, tag.ID, tag.Revision, name)
		require.ErrorIs(t, err, vaultrecord.ErrInvalidTag)
	}
	renamed, err := s.RenameTag(ctx, tag.ID, tag.Revision, "\u00a0tax filing ")
	require.NoError(t, err)
	require.Equal(t, "tax filing", renamed.Name)

	_, err = s.DB.ExecContext(ctx, "INSERT INTO tags (id, name, revision) VALUES (?, ?, 1)", uuid.New().String(), "TAX ")
	require.NoError(t, err)
	legacy, err := s.TagByName(ctx, "TAX ")
	require.NoError(t, err)
	require.Equal(t, "TAX ", legacy.Name)
	renamed, err = s.RenameTag(ctx, legacy.ID, legacy.Revision, "TAX")
	require.NoError(t, err)
	require.Equal(t, "TAX", renamed.Name)
}
