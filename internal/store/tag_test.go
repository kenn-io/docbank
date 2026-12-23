package store

import (
	"database/sql"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func checkTagLifecycleAndNodeRevisions(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	s := open(t)
	ctx := t.Context()
	one, err := s.Mkdir(ctx, s.RootID(), "one")
	require.NoError(t, err)
	two, err := s.Mkdir(ctx, s.RootID(), "two")
	require.NoError(t, err)

	tag, err := s.CreateTag(ctx, "cafe\u0301")
	require.NoError(t, err)
	require.NoError(t, validateUUIDv4(tag.ID))
	assert.Equal(t, "café", tag.Name)
	assert.Equal(t, int64(1), tag.Revision)
	assert.Zero(t, tag.AssignmentCount)

	byName, err := s.TagByName(ctx, "café")
	require.NoError(t, err)
	assert.Equal(t, tag, byName)
	_, err = s.CreateTag(ctx, "café")
	require.ErrorIs(t, err, ErrExists)

	change, err := s.AssignTag(ctx, tag.ID, one.ID, one.Revision)
	require.NoError(t, err)
	one = change.Node
	assert.True(t, change.Changed)
	assert.Equal(t, int64(2), one.Revision)
	assert.Equal(t, "/one", change.Path)
	assert.Equal(t, int64(2), change.Tag.Revision)
	assert.Equal(t, 1, change.Tag.AssignmentCount)

	change, err = s.AssignTag(ctx, tag.ID, one.ID, one.Revision)
	require.NoError(t, err)
	assert.False(t, change.Changed)
	assert.Equal(t, one.Revision, change.Node.Revision)
	assert.Equal(t, "/one", change.Path)
	assert.Equal(t, 1, change.Tag.AssignmentCount)

	change, err = s.AssignTag(ctx, tag.ID, two.ID, two.Revision+1)
	require.ErrorIs(t, err, ErrStaleRevision)
	assert.False(t, change.Changed)
	change, err = s.AssignTag(ctx, tag.ID, two.ID, two.Revision)
	require.NoError(t, err)
	two = change.Node
	assert.True(t, change.Changed)
	assert.Equal(t, int64(3), change.Tag.Revision)

	renamed, err := s.RenameTag(ctx, tag.ID, change.Tag.Revision, "archive")
	require.NoError(t, err)
	assert.Equal(t, 2, renamed.AssignmentCount)
	assert.Equal(t, int64(4), renamed.Revision)
	oneAfterRename, err := s.NodeByID(ctx, one.ID)
	require.NoError(t, err)
	twoAfterRename, err := s.NodeByID(ctx, two.ID)
	require.NoError(t, err)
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
	require.ErrorIs(t, err, ErrNotFound)
	twoAfterDelete, err := s.NodeByID(ctx, two.ID)
	require.NoError(t, err)
	assert.Equal(t, twoAfterRename.Revision+1, twoAfterDelete.Revision)

	var assignments int
	require.NoError(t, s.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM node_tags`).Scan(&assignments))
	assert.Zero(t, assignments)
}

func TestTagRenameAndDeleteRejectStaleRevision(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	tag, err := s.CreateTag(ctx, "records")
	require.NoError(t, err)
	node, err := s.Mkdir(ctx, s.RootID(), "records")
	require.NoError(t, err)
	change, err := s.AssignTag(ctx, tag.ID, node.ID, node.Revision)
	require.NoError(t, err)

	_, err = s.RenameTag(ctx, tag.ID, tag.Revision, "archive")
	require.ErrorIs(t, err, ErrStaleRevision)
	_, err = s.DeleteTag(ctx, tag.ID, tag.Revision)
	require.ErrorIs(t, err, ErrStaleRevision)

	current, err := s.TagByID(ctx, tag.ID)
	require.NoError(t, err)
	assert.Equal(t, "records", current.Name)
	assert.Equal(t, change.Tag.Revision, current.Revision)
	assert.Equal(t, 1, current.AssignmentCount)
}

func checkTagPagesKeepAssignmentCounts(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	s := open(t)
	ctx := t.Context()
	tags, total, err := s.Tags(ctx, 1, 0)
	require.NoError(t, err)
	require.Empty(t, tags)
	require.Zero(t, total)

	beta, err := s.CreateTag(ctx, "beta")
	require.NoError(t, err)
	alpha, err := s.CreateTag(ctx, "alpha")
	require.NoError(t, err)
	empty, err := s.CreateTag(ctx, "empty")
	require.NoError(t, err)
	node, err := s.Mkdir(ctx, s.RootID(), "tagged")
	require.NoError(t, err)
	_, err = s.AssignTag(ctx, beta.ID, s.RootID(), UnconditionalRev)
	require.NoError(t, err)
	_, err = s.AssignTag(ctx, beta.ID, node.ID, UnconditionalRev)
	require.NoError(t, err)
	_, err = s.AssignTag(ctx, alpha.ID, node.ID, UnconditionalRev)
	require.NoError(t, err)
	_, _, err = s.Trash(ctx, node.ID, UnconditionalRev)
	require.NoError(t, err)

	tags, total, err = s.Tags(ctx, 1, 0)
	require.NoError(t, err)
	require.Equal(t, 3, total)
	require.Equal(t, []Tag{{ID: alpha.ID, Name: "alpha", Revision: 2, AssignmentCount: 1}}, tags)
	tags, total, err = s.Tags(ctx, 1, 1)
	require.NoError(t, err)
	require.Equal(t, 3, total)
	require.Equal(t, []Tag{{ID: beta.ID, Name: "beta", Revision: 3, AssignmentCount: 2}}, tags)
	tags, total, err = s.Tags(ctx, 1, 2)
	require.NoError(t, err)
	require.Equal(t, 3, total)
	require.Equal(t, []Tag{empty}, tags)
	tags, total, err = s.Tags(ctx, 1, 3)
	require.NoError(t, err)
	require.Empty(t, tags)
	require.Equal(t, 3, total)

	tags, total, err = s.NodeTags(ctx, node.ID, 1, 1)
	require.NoError(t, err)
	require.Equal(t, 2, total)
	require.Equal(t, []Tag{{ID: beta.ID, Name: "beta", Revision: 3, AssignmentCount: 2}}, tags)
	tags, total, err = s.NodeTags(ctx, s.RootID(), 1, 0)
	require.NoError(t, err)
	require.Equal(t, 1, total)
	require.Equal(t, []Tag{{ID: beta.ID, Name: "beta", Revision: 3, AssignmentCount: 2}}, tags)
	tags, total, err = s.NodeTags(ctx, node.ID, 1, 2)
	require.NoError(t, err)
	require.Empty(t, tags)
	require.Equal(t, 2, total)

	for _, want := range []Tag{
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
	unchanged, err := s.AssignTag(ctx, beta.ID, node.ID, UnconditionalRev)
	require.NoError(t, err)
	require.False(t, unchanged.Changed)
	require.Equal(t, Tag{ID: beta.ID, Name: "beta", Revision: 3, AssignmentCount: 2}, unchanged.Tag)
}

func TestTagQueriesAreBoundedAndIncludeTrashedNodes(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	first, err := s.CreateTag(ctx, "beta")
	require.NoError(t, err)
	second, err := s.CreateTag(ctx, "alpha")
	require.NoError(t, err)
	node, err := s.Mkdir(ctx, s.RootID(), "tagged")
	require.NoError(t, err)
	change, err := s.AssignTag(ctx, first.ID, node.ID, node.Revision)
	require.NoError(t, err)
	node = change.Node
	assert.Equal(t, "/tagged", change.Path)
	change, err = s.AssignTag(ctx, second.ID, node.ID, node.Revision)
	require.NoError(t, err)
	node = change.Node
	node, _, err = s.Trash(ctx, node.ID, node.Revision)
	require.NoError(t, err)
	change, err = s.AssignTag(ctx, first.ID, node.ID, node.Revision)
	require.NoError(t, err)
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
	live, err := s.CreateFile(ctx, s.RootID(), "live.txt", fakeHash("c4"), 4, "text/plain",
		BlobPhysical{Encoding: "raw", StoredBytes: 4, PackEligible: true, Created: true, MD5: liveMD5})
	require.NoError(t, err)
	_, err = s.AssignTag(ctx, first.ID, live.ID, live.Revision)
	require.NoError(t, err)
	liveNodes, liveTotal, omittedTrashed, err := s.LiveTaggedNodes(ctx, first.ID, 10, 0)
	require.NoError(t, err)
	assert.Equal(t, 1, liveTotal)
	assert.Equal(t, 1, omittedTrashed)
	require.Len(t, liveNodes, 1)
	assert.Equal(t, live.ID, liveNodes[0].Node.ID)
	assert.Equal(t, liveMD5, liveNodes[0].Node.MD5)
	assert.Equal(t, "/live.txt", liveNodes[0].Path)

	_, _, err = s.NodeTags(ctx, 99999, 10, 0)
	require.ErrorIs(t, err, ErrNotFound)
	_, _, err = s.TaggedNodes(ctx, "00000000-0000-4000-8000-000000000000", 10, 0)
	require.ErrorIs(t, err, ErrNotFound)
	_, _, err = s.Tags(ctx, 0, 0)
	require.ErrorContains(t, err, "between 1 and")
}

func TestTaggedNodesReturnsRootPath(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	tag, err := s.CreateTag(ctx, "root")
	require.NoError(t, err)
	root, err := s.NodeByID(ctx, s.RootID())
	require.NoError(t, err)
	change, err := s.AssignTag(ctx, tag.ID, root.ID, root.Revision)
	require.NoError(t, err)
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

func checkTaggedNodePagesKeepCurrentMetadataAndTrashCounts(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	s := open(t)
	ctx := t.Context()
	tag, err := s.CreateTag(ctx, "records")
	require.NoError(t, err)
	empty, err := s.CreateTag(ctx, "empty")
	require.NoError(t, err)
	dir, err := s.Mkdir(ctx, s.RootID(), "docs")
	require.NoError(t, err)
	trashed, err := s.CreateFile(ctx, dir.ID, "z.txt", fakeHash("a1"), 3, "text/plain")
	require.NoError(t, err)
	live, err := s.CreateFile(ctx, dir.ID, "a.txt", fakeHash("b2"), 5, "text/plain")
	require.NoError(t, err)
	for _, id := range []int64{dir.ID, trashed.ID, live.ID} {
		_, err = s.AssignTag(ctx, tag.ID, id, UnconditionalRev)
		require.NoError(t, err)
	}
	trashed, _, err = s.Trash(ctx, trashed.ID, UnconditionalRev)
	require.NoError(t, err)
	live, _, err = s.ReplaceContent(ctx, live.ID, UnconditionalRev,
		fakeHash("d4"), 4, "application/pdf",
		BlobPhysical{Encoding: "raw", StoredBytes: 4, Created: true,
			MD5: "098f6bcd4621d373cade4e832627b4f6"})
	require.NoError(t, err)

	// IDs, not names, define page order. Trashed assignments retain metadata
	// but have no path; the live page applies its filter before the offset.
	nodes, total, err := s.TaggedNodes(ctx, tag.ID, 1, 1)
	require.NoError(t, err)
	require.Equal(t, 3, total)
	require.Equal(t, []TaggedNode{{Node: trashed}}, nodes)
	nodes, total, err = s.TaggedNodes(ctx, tag.ID, 1, 2)
	require.NoError(t, err)
	require.Equal(t, 3, total)
	require.Equal(t, []TaggedNode{{Node: live, Path: "/docs/a.txt"}}, nodes)
	nodes, total, omitted, err := s.LiveTaggedNodes(ctx, tag.ID, 1, 1)
	require.NoError(t, err)
	require.Equal(t, 2, total)
	require.Equal(t, 1, omitted)
	require.Equal(t, []TaggedNode{{Node: live, Path: "/docs/a.txt"}}, nodes)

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

func checkTagAssignmentPathUsesCurrentTopology(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	s := open(t)
	ctx := t.Context()
	left, err := s.Mkdir(ctx, s.RootID(), "left")
	require.NoError(t, err)
	right, err := s.Mkdir(ctx, s.RootID(), "right")
	require.NoError(t, err)
	leaf, err := s.Mkdir(ctx, left.ID, "leaf")
	require.NoError(t, err)
	tag, err := s.CreateTag(ctx, "topology")
	require.NoError(t, err)

	left, err = s.NodeByID(ctx, left.ID)
	require.NoError(t, err)
	_, _, err = s.Move(ctx, left.ID, right.ID, "moved", left.Revision)
	require.NoError(t, err)
	unchangedLeaf, err := s.NodeByID(ctx, leaf.ID)
	require.NoError(t, err)
	assert.Equal(t, leaf.Revision, unchangedLeaf.Revision,
		"moving an ancestor must not be mistaken for a descendant revision change")

	_, err = s.AssignTagPath(ctx, tag.ID, "/left/leaf")
	require.ErrorIs(t, err, ErrNotFound)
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

func TestTagNameValidation(t *testing.T) {
	t.Parallel()
	for name, input := range map[string]string{
		"empty":        "",
		"invalid utf8": string([]byte{0xff}),
		"nul":          "bad\x00tag",
		"newline":      "bad\ntag",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := NormalizeTagName(input)
			require.ErrorIs(t, err, ErrInvalidTag)
		})
	}
}

func TestTagByIDDoesNotScanAssignments(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	tag, err := s.CreateTag(t.Context(), "records")
	require.NoError(t, err)
	plan := explainQueryPlan(t, s, tagByIDSQL, tag.ID)
	require.NotContains(t, plan, "node_tags")
}

// Compare every public definition view with the actual membership rows.
func assertTagAssignmentCounts(t *testing.T, s *Store) {
	t.Helper()
	ctx := t.Context()
	tags, _, err := s.Tags(ctx, 1000, 0)
	require.NoError(t, err)
	for _, tag := range tags {
		var count int
		require.NoError(t, s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM node_tags WHERE tag_id=$1`, tag.ID).Scan(&count))
		require.Equal(t, count, tag.AssignmentCount, tag.Name)
		byID, err := s.TagByID(ctx, tag.ID)
		require.NoError(t, err)
		require.Equal(t, tag, byID)
		byName, err := s.TagByName(ctx, tag.Name)
		require.NoError(t, err)
		require.Equal(t, tag, byName)
	}
	var ids []int64
	require.NoError(t, queryRows(ctx, s.db, `SELECT id FROM nodes`, nil, func(rows *sql.Rows) error {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return err
		}
		ids = append(ids, id)
		return nil
	}))
	for _, id := range ids {
		page, _, err := s.NodeTags(ctx, id, 1000, 0)
		require.NoError(t, err)
		for _, tag := range page {
			require.Contains(t, tags, tag)
		}
	}
}

func checkTagAssignmentCountsStayExact(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	s := open(t)
	ctx := t.Context()
	parent, err := s.Mkdir(ctx, s.RootID(), "set")
	require.NoError(t, err)
	one, err := s.Mkdir(ctx, parent.ID, "one")
	require.NoError(t, err)
	two, err := s.Mkdir(ctx, parent.ID, "two")
	require.NoError(t, err)
	tag, err := s.CreateTag(ctx, "records")
	require.NoError(t, err)
	other, err := s.CreateTag(ctx, "other")
	require.NoError(t, err)
	assertTagAssignmentCounts(t, s)
	for range 2 {
		change, err := s.AssignTag(ctx, tag.ID, one.ID, UnconditionalRev)
		require.NoError(t, err)
		require.Equal(t, 1, change.Tag.AssignmentCount)
		assertTagAssignmentCounts(t, s)
	}
	for range 2 {
		change, err := s.AssignTagPath(ctx, tag.ID, "/set/two")
		require.NoError(t, err)
		require.Equal(t, 2, change.Tag.AssignmentCount)
		assertTagAssignmentCounts(t, s)
	}
	for range 2 {
		change, err := s.UnassignTag(ctx, tag.ID, one.ID, UnconditionalRev)
		require.NoError(t, err)
		require.Equal(t, 1, change.Tag.AssignmentCount)
		assertTagAssignmentCounts(t, s)
	}
	for range 2 {
		change, err := s.UnassignTagPath(ctx, tag.ID, "/set/two")
		require.NoError(t, err)
		require.Zero(t, change.Tag.AssignmentCount)
		assertTagAssignmentCounts(t, s)
	}
	_, err = s.AssignTag(ctx, tag.ID, two.ID, UnconditionalRev)
	require.NoError(t, err)
	assertTagAssignmentCounts(t, s)
	for _, assign := range []bool{true, true, false, false, true} {
		targets := make([]BatchTagTarget, 0, 3)
		for _, id := range []int64{parent.ID, one.ID, two.ID} {
			node, err := s.NodeByID(ctx, id)
			require.NoError(t, err)
			targets = append(targets, BatchTagTarget{NodeID: id, Revision: node.Revision})
		}
		// Keep one target already unassigned for a mixed removal.
		if !assign {
			_, err = s.UnassignTag(ctx, tag.ID, parent.ID, UnconditionalRev)
			require.NoError(t, err)
			current, err := s.NodeByID(ctx, parent.ID)
			require.NoError(t, err)
			targets[0].Revision = current.Revision
			assertTagAssignmentCounts(t, s)
		}
		receipt, err := s.BatchTags(ctx, BatchTagRequest{OperationID: uuid.New().String(), TagID: tag.ID, Assign: assign, Nodes: targets})
		require.NoError(t, err)
		want := 0
		if assign {
			want = 3
		}
		require.Equal(t, want, receipt.AssignmentCount)
		assertTagAssignmentCounts(t, s)
	}
	for _, id := range []int64{one.ID, two.ID, s.RootID()} {
		_, err = s.AssignTag(ctx, other.ID, id, UnconditionalRev)
		require.NoError(t, err)
		assertTagAssignmentCounts(t, s)
	}
	_, _, err = s.Trash(ctx, parent.ID, UnconditionalRev)
	require.NoError(t, err)
	assertTagAssignmentCounts(t, s)
	before, err := s.TagByID(ctx, tag.ID)
	require.NoError(t, err)
	require.Equal(t, 3, before.AssignmentCount)
	_, err = s.TrashEmpty(ctx, 0, true)
	require.NoError(t, err)
	assertTagAssignmentCounts(t, s)
	after, err := s.TagByID(ctx, tag.ID)
	require.NoError(t, err)
	require.Zero(t, after.AssignmentCount)
	require.Equal(t, before.Revision+1, after.Revision)
	deleted, err := s.DeleteTag(ctx, other.ID, UnconditionalRev)
	require.NoError(t, err)
	require.Equal(t, 1, deleted.AssignmentCount)
	assertTagAssignmentCounts(t, s)
}

func TestTaggedNodesCountUsesIndexes(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	const id = "00000000-0000-4000-8000-000000000001"
	assert.Contains(t, explainQueryPlan(t, s, taggedTrashedByTagSQL, id), "node_tags_tag_node")
	assert.Contains(t, explainQueryPlan(t, s, taggedTrashedByTrashSQL, id), "nodes_trashed")
	assert.Contains(t, explainQueryPlan(t, s, tagTrashChangedSQL, 1, 2), "INTEGER PRIMARY KEY")
}

func TestLiveTaggedNodesMemoSnapshot(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	tag, err := s.CreateTag(ctx, "records")
	require.NoError(t, err)
	node, err := s.Mkdir(ctx, s.RootID(), "record")
	require.NoError(t, err)
	_, err = s.AssignTag(ctx, tag.ID, node.ID, UnconditionalRev)
	require.NoError(t, err)

	var counts atomic.Int64
	readDB := s.db
	release := make(chan struct{})
	close(release)
	s.db = sql.OpenDB(photoSearchBeginConnector{db: readDB, start: func() {}, release: release, query: func(query string) {
		if strings.Contains(query, "SELECT COUNT(*) FROM nodes n CROSS JOIN node_tags nt") || strings.Contains(query, "SELECT COUNT(*) FROM node_tags nt CROSS JOIN nodes n") {
			counts.Add(1)
		}
	}})
	t.Cleanup(func() { require.NoError(t, s.db.Close()); require.NoError(t, readDB.Close()) })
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
	_, _, err = s.TaggedNodes(ctx, tag.ID, 10, 0)
	require.NoError(t, err)
	require.EqualValues(t, 1, counts.Load())

	old, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	require.NoError(t, err)
	t.Cleanup(func() { _ = old.Rollback() })
	count, err := s.tagTrashedCount(ctx, old, tag.ID)
	require.NoError(t, err)
	require.Zero(t, count)
	_, _, err = s.Trash(ctx, node.ID, UnconditionalRev)
	require.NoError(t, err)
	check(0, 1)
	require.EqualValues(t, 2, counts.Load())
	count, err = s.tagTrashedCount(ctx, old, tag.ID)
	require.NoError(t, err)
	require.Zero(t, count)
	require.NoError(t, old.Rollback())
	check(0, 1)
	require.EqualValues(t, 3, counts.Load(), "old snapshot must not replace the newer memo")

	_, err = s.UnassignTag(ctx, tag.ID, node.ID, UnconditionalRev)
	require.NoError(t, err)
	check(0, 0)
	_, err = s.AssignTag(ctx, tag.ID, node.ID, UnconditionalRev)
	require.NoError(t, err)
	check(0, 1)
	_, _, err = s.Restore(ctx, node.ID, UnconditionalRev)
	require.NoError(t, err)
	check(1, 0)
	_, _, err = s.Trash(ctx, node.ID, UnconditionalRev)
	require.NoError(t, err)
	check(0, 1)
	_, err = s.TrashEmpty(ctx, 0, true)
	require.NoError(t, err)
	check(0, 0)
	require.EqualValues(t, 8, counts.Load())
}

func TestLiveTaggedNodesMemoFeed(t *testing.T) {
	t.Parallel()
	checkLiveTaggedNodesMemoFeed(t, newTestStore)
}

func checkLiveTaggedNodesMemoFeed(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	s := newStore(t)
	ctx := t.Context()
	tag, err := s.CreateTag(ctx, "records")
	require.NoError(t, err)
	node, err := s.Mkdir(ctx, s.RootID(), "record")
	require.NoError(t, err)
	file, err := s.CreateFile(ctx, s.RootID(), "processed.txt", fakeHash("c4"), 4, "text/plain")
	require.NoError(t, err)
	_, err = s.AssignTag(ctx, tag.ID, node.ID, UnconditionalRev)
	require.NoError(t, err)

	var counts atomic.Int64
	readDB := s.db
	release := make(chan struct{})
	close(release)
	s.db = sql.OpenDB(photoSearchBeginConnector{db: readDB, start: func() {}, release: release, query: func(query string) {
		if strings.Contains(query, "SELECT COUNT(*) FROM nodes n CROSS JOIN node_tags nt") || strings.Contains(query, "SELECT COUNT(*) FROM node_tags nt CROSS JOIN nodes n") {
			counts.Add(1)
		}
	}})
	t.Cleanup(func() { require.NoError(t, s.db.Close()); require.NoError(t, readDB.Close()) })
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
		require.NoError(t, s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq),0) FROM vault_changes`).Scan(&before))
		require.NoError(t, s.withStorageTx(ctx, func(tx *sql.Tx) error {
			return recordProcessedTx(ctx, tx, file.CurrentVersionID, "")
		}))
		require.NoError(t, s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq),0) FROM vault_changes`).Scan(&after))
		require.Greater(t, after, before)
	}
	check(1, 0, 1)
	processed()
	check(1, 0, 1)
	processed()
	check(1, 0, 1)
	_, _, err = s.Trash(ctx, node.ID, UnconditionalRev)
	require.NoError(t, err)
	check(0, 1, 2)
	processed()
	check(0, 1, 2)
	_, _, err = s.Restore(ctx, node.ID, UnconditionalRev)
	require.NoError(t, err)
	check(1, 0, 3)

	// Removing through the memo position leaves the next interval resumable.
	processed()
	_, err = s.db.ExecContext(ctx, `DELETE FROM vault_changes WHERE seq < (SELECT MAX(seq) FROM vault_changes)`)
	require.NoError(t, err)
	check(1, 0, 3)
	// Pruning a trash event leaves a gap and forces a recount.
	_, _, err = s.Trash(ctx, node.ID, UnconditionalRev)
	require.NoError(t, err)
	processed()
	processed()
	_, err = s.db.ExecContext(ctx, `DELETE FROM vault_changes WHERE seq < (SELECT MAX(seq) FROM vault_changes)`)
	require.NoError(t, err)
	check(0, 1, 4)
	_, _, err = s.Restore(ctx, node.ID, UnconditionalRev)
	require.NoError(t, err)
	check(1, 0, 5)

	rolledBack := errors.New("roll back trash")
	err = s.withStorageTx(ctx, func(tx *sql.Tx) error {
		current, err := nodeByIDTx(ctx, tx, node.ID)
		if err != nil {
			return err
		}
		if err := s.trashNodeTx(ctx, tx, current, nowRFC3339()); err != nil {
			return err
		}
		return rolledBack
	})
	require.ErrorIs(t, err, rolledBack)
	check(1, 0, 5)

	_, err = s.db.ExecContext(ctx, `DELETE FROM vault_changes`)
	require.NoError(t, err)
	check(1, 0, 6)
	_, err = s.db.ExecContext(ctx, `UPDATE vault_change_head SET epoch=$1 WHERE singleton=1`, uuid.New().String())
	require.NoError(t, err)
	check(1, 0, 7)
	check(1, 0, 7)
	if s.postgresSchema != "" {
		tx, err := s.db.BeginTx(ctx, nil)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback() }()
		_, err = tx.ExecContext(ctx, `SET LOCAL enable_seqscan=off`)
		require.NoError(t, err)
		rows, err := tx.QueryContext(ctx, `EXPLAIN (COSTS OFF) `+tagTrashChangedSQL, 1, 2)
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
	checkLiveTaggedNodesMemoConcurrentChanges(t, newTestStore)
}

func TestLiveTaggedNodesMemoSubtree(t *testing.T) {
	t.Parallel()
	checkLiveTaggedNodesMemoSubtree(t, newTestStore)
}

func checkLiveTaggedNodesMemoSubtree(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	s := newStore(t)
	ctx := t.Context()
	tag, err := s.CreateTag(ctx, "records")
	require.NoError(t, err)
	parent, err := s.Mkdir(ctx, s.RootID(), "parent")
	require.NoError(t, err)
	child, err := s.Mkdir(ctx, parent.ID, "child")
	require.NoError(t, err)
	for _, id := range []int64{parent.ID, child.ID} {
		_, err = s.AssignTag(ctx, tag.ID, id, UnconditionalRev)
		require.NoError(t, err)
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
	_, _, err = s.Trash(ctx, child.ID, UnconditionalRev)
	require.NoError(t, err)
	check(1, 1)
	_, _, err = s.Trash(ctx, parent.ID, UnconditionalRev)
	require.NoError(t, err)
	check(0, 2)
	_, _, err = s.Restore(ctx, parent.ID, UnconditionalRev)
	require.NoError(t, err)
	check(1, 1)
	_, _, err = s.Restore(ctx, child.ID, UnconditionalRev)
	require.NoError(t, err)
	check(2, 0)
}

func checkLiveTaggedNodesMemoConcurrentChanges(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	for _, kind := range []string{"processed", "trashed"} {
		t.Run(kind, func(t *testing.T) {
			s := newStore(t)
			ctx := t.Context()
			tag, err := s.CreateTag(ctx, "records")
			require.NoError(t, err)
			file, err := s.CreateFile(ctx, s.RootID(), "record.txt", fakeHash("c4"), 4, "text/plain")
			require.NoError(t, err)
			_, err = s.AssignTag(ctx, tag.ID, file.ID, UnconditionalRev)
			require.NoError(t, err)
			_, _, _, err = s.LiveTaggedNodes(ctx, tag.ID, 10, 0)
			require.NoError(t, err)

			readDB := s.db
			beginRelease := make(chan struct{})
			close(beginRelease)
			started, release := make(chan struct{}), make(chan struct{})
			var blocked atomic.Bool
			s.db = sql.OpenDB(photoSearchBeginConnector{db: readDB, start: func() {}, release: beginRelease, query: func(query string) {
				if strings.Contains(query, "WITH RECURSIVE target AS") && blocked.CompareAndSwap(false, true) {
					close(started)
					<-release
				}
			}})
			t.Cleanup(func() { require.NoError(t, s.db.Close()); require.NoError(t, readDB.Close()) })
			type result struct {
				nodes         []TaggedNode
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
				err = s.withStorageTx(ctx, func(tx *sql.Tx) error {
					return recordProcessedTx(ctx, tx, file.CurrentVersionID, "")
				})
			} else {
				_, _, err = s.Trash(ctx, file.ID, UnconditionalRev)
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
	s := newTestStore(t)
	ctx := t.Context()
	tag, err := s.CreateTag(ctx, " TAX ")
	require.NoError(t, err)
	require.Equal(t, "TAX", tag.Name)
	got, err := s.TagByName(ctx, "TAX")
	require.NoError(t, err)
	require.Equal(t, tag, got)

	for _, name := range []string{"   ", "\u00a0", "records\n"} {
		_, err = s.CreateTag(ctx, name)
		require.ErrorIs(t, err, ErrInvalidTag)
		_, err = s.RenameTag(ctx, tag.ID, tag.Revision, name)
		require.ErrorIs(t, err, ErrInvalidTag)
	}
	renamed, err := s.RenameTag(ctx, tag.ID, tag.Revision, "\u00a0tax filing ")
	require.NoError(t, err)
	require.Equal(t, "tax filing", renamed.Name)
	require.Equal(t, tag.Revision+1, renamed.Revision)
}

func TestRenameLegacyPaddedTag(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	_, err := s.db.ExecContext(ctx, "INSERT INTO tags (id, name, revision) VALUES (?, ?, 1)", uuid.New().String(), "TAX ")
	require.NoError(t, err)
	tag, err := s.TagByName(ctx, "TAX ")
	require.NoError(t, err)
	require.Equal(t, "TAX ", tag.Name)
	renamed, err := s.RenameTag(ctx, tag.ID, tag.Revision, "TAX")
	require.NoError(t, err)
	require.Equal(t, "TAX", renamed.Name)
}
