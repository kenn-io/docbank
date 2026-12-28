package store

import (
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/pgtest"
	"go.kenn.io/docbank/internal/store/pgschema"
)

func checkBatchMoveAppliesFinalTopologyAtomically(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	s := open(t)
	ctx := t.Context()
	left := mustDir(t, s, s.RootID(), "left")
	right := mustDir(t, s, s.RootID(), "right")
	first := mustFile(t, s, left.ID, "first.txt", fakeHash("first"), 5, "text/plain")
	second := mustFile(t, s, right.ID, "second.txt", fakeHash("second"), 6, "text/plain")

	results, err := s.BatchMove(ctx, []BatchMoveRequest{
		{SourcePath: "/left/first.txt", DestinationPath: "/right/second.txt"},
		{NodeID: second.ID, IfRevision: second.Revision, DestinationPath: "/left/first.txt"},
	})
	require.NoError(t, err)
	require.Len(t, results, 2)
	assert.Equal(t, first.ID, results[0].Node.ID)
	assert.Equal(t, "/left/first.txt", results[0].FromPath)
	assert.Equal(t, "/right/second.txt", results[0].Path)
	assert.Equal(t, second.ID, results[1].Node.ID)
	assert.Equal(t, "/right/second.txt", results[1].FromPath)
	assert.Equal(t, "/left/first.txt", results[1].Path)

	atRight := mustNodeAt(t, s, "/right/second.txt")
	assert.Equal(t, first.ID, atRight.ID)
	atLeft := mustNodeAt(t, s, "/left/first.txt")
	assert.Equal(t, second.ID, atLeft.ID)
}

func TestBatchMoveSupportsNestedNetChanges(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	a := mustDir(t, s, s.RootID(), "a")
	b := mustDir(t, s, a.ID, "b")
	mustDir(t, s, s.RootID(), "x")
	mustDir(t, s, s.RootID(), "y")
	a = mustNode(t, s, a.ID)
	b = mustNode(t, s, b.ID)

	results, err := s.BatchMove(ctx, []BatchMoveRequest{
		{NodeID: a.ID, IfRevision: a.Revision, DestinationPath: "/x/a"},
		{NodeID: b.ID, IfRevision: b.Revision, DestinationPath: "/y/b"},
	})
	require.NoError(t, err)
	assert.Equal(t, "/x/a", results[0].Path)
	assert.Equal(t, "/y/b", results[1].Path)
}

func checkBatchMoveResolvesDestinationParentsInFinalTree(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	s := open(t)
	ctx := t.Context()
	a := mustDir(t, s, s.RootID(), "a")
	unchanged := mustFile(t, s, a.ID, "unchanged.txt", fakeHash("unchanged"), 9, "text/plain")
	mustDir(t, s, s.RootID(), "x")
	item := mustFile(t, s, s.RootID(), "item.txt", fakeHash("item"), 4, "text/plain")

	_, err := s.BatchMove(ctx, []BatchMoveRequest{
		{SourcePath: "/a", DestinationPath: "/x/a"},
		{SourcePath: "/item.txt", DestinationPath: "/a/item.txt"},
	})
	require.ErrorIs(t, err, corestore.ErrNotFound)
	mustNodeAt(t, s, "/a")
	mustNodeAt(t, s, "/item.txt")

	results, err := s.BatchMove(ctx, []BatchMoveRequest{
		{SourcePath: "/a", DestinationPath: "/x/a"},
		{SourcePath: "/item.txt", DestinationPath: "/x/a/item.txt"},
		{SourcePath: "/a/unchanged.txt", DestinationPath: "//x//a/unchanged.txt/"},
	})
	require.NoError(t, err)
	require.Len(t, results, 3)
	assert.Equal(t, "/x/a", results[0].Path)
	assert.Equal(t, "/x/a/item.txt", results[1].Path)
	assert.Equal(t, "/a/unchanged.txt", results[2].FromPath)
	assert.Equal(t, "/x/a/unchanged.txt", results[2].Path)
	assert.Equal(t, unchanged, results[2].Node, "moving only the ancestor preserves the node projection")
	moved := mustNodeAt(t, s, "/x/a/item.txt")
	assert.Equal(t, item.ID, moved.ID)
	assert.Equal(t, a.ID, *moved.ParentID)
	assert.Equal(t, moved, results[1].Node, "receipt includes the updated node projection")

	results, err = s.BatchMove(ctx, []BatchMoveRequest{
		{SourcePath: "/x/a/unchanged.txt", DestinationPath: "//x//a/unchanged.txt/"},
		{NodeID: moved.ID, IfRevision: moved.Revision, DestinationPath: "/x/a/item.txt"},
	})
	require.NoError(t, err)
	assert.Equal(t, []BatchMoveResult{
		{Node: unchanged, FromPath: "/x/a/unchanged.txt", Path: "/x/a/unchanged.txt"},
		{Node: moved, FromPath: "/x/a/item.txt", Path: "/x/a/item.txt"},
	}, results, "a wholly unchanged batch still returns canonical receipts in request order")
}

func TestBatchMoveSwapsDirectoryCoordinates(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	left := mustDir(t, s, s.RootID(), "left")
	right := mustDir(t, s, s.RootID(), "right")
	leftChild := mustFile(t, s, left.ID, "left.txt", fakeHash("left"), 4, "text/plain")
	rightChild := mustFile(t, s, right.ID, "right.txt", fakeHash("right"), 5, "text/plain")

	results, err := s.BatchMove(ctx, []BatchMoveRequest{
		{SourcePath: "/left", DestinationPath: "/right"},
		{SourcePath: "/right", DestinationPath: "/left"},
	})
	require.NoError(t, err)
	assert.Equal(t, left.ID, results[0].Node.ID)
	assert.Equal(t, "/right", results[0].Path)
	assert.Equal(t, right.ID, results[1].Node.ID)
	assert.Equal(t, "/left", results[1].Path)
	leftResult := mustNodeAt(t, s, "/right/left.txt")
	assert.Equal(t, leftChild.ID, leftResult.ID)
	rightResult := mustNodeAt(t, s, "/left/right.txt")
	assert.Equal(t, rightChild.ID, rightResult.ID)
}

func TestBatchMoveCanOccupyVacatedDirectoryCoordinate(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	archive := mustDir(t, s, s.RootID(), "archive")
	slot := mustDir(t, s, s.RootID(), "slot")
	item := mustFile(t, s, s.RootID(), "item.txt", fakeHash("item"), 4, "text/plain")

	_, err := s.BatchMove(ctx, []BatchMoveRequest{
		{SourcePath: "/slot", DestinationPath: "/archive/slot"},
		{SourcePath: "/item.txt", DestinationPath: "/slot"},
	})
	require.NoError(t, err)
	finalSlot := mustNodeAt(t, s, "/slot")
	assert.Equal(t, item.ID, finalSlot.ID)
	archived := mustNodeAt(t, s, "/archive/slot")
	assert.Equal(t, slot.ID, archived.ID)
	assert.Equal(t, archive.ID, *archived.ParentID)
}

func checkBatchMoveFailureRollsBackWholePlan(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	s := open(t)
	ctx := t.Context()
	src := mustDir(t, s, s.RootID(), "src")
	dst := mustDir(t, s, s.RootID(), "dst")
	first := mustFile(t, s, src.ID, "first.txt", fakeHash("first"), 5, "text/plain")
	second := mustFile(t, s, src.ID, "second.txt", fakeHash("second"), 6, "text/plain")

	_, err := s.BatchMove(ctx, []BatchMoveRequest{
		{NodeID: first.ID, IfRevision: first.Revision, DestinationPath: "/dst/first.txt"},
		{NodeID: second.ID, IfRevision: second.Revision + 1, DestinationPath: "/dst/second.txt"},
	})
	require.ErrorIs(t, err, corestore.ErrStaleRevision)
	mustNodeAt(t, s, "/src/first.txt")
	mustNodeAt(t, s, "/src/second.txt")
	children, err := s.Children(ctx, dst.ID)
	require.NoError(t, err)
	assert.Empty(t, children)
}

func checkBatchMoveChangeWriteRollbackPostgres(t *testing.T) {
	t.Helper()
	setup, owner := pgtest.NewDatabase(t)
	s := newPostgresSchemaStore(t, setup, pgschema.Config{Schema: "documents", SchemaOwner: owner})
	ctx := t.Context()
	first := mustFile(t, s, s.RootID(), "first.txt", fakeHash("first"), 5, "text/plain")
	second := mustFile(t, s, s.RootID(), "second.txt", fakeHash("second"), 6, "text/plain")
	parent := mustNode(t, s, s.RootID())
	changes, head, err := s.VaultChanges(ctx, "", 10)
	require.NoError(t, err)
	var role string
	require.NoError(t, s.DB.QueryRowContext(ctx, "SELECT current_user").Scan(&role))
	_, err = setup.ExecContext(ctx, "REVOKE INSERT ON documents.vault_changes FROM "+pgx.Identifier{role}.Sanitize())
	require.NoError(t, err)

	_, err = s.BatchMove(ctx, []BatchMoveRequest{
		{SourcePath: "/first.txt", DestinationPath: "/second.txt"},
		{SourcePath: "/second.txt", DestinationPath: "/first.txt"},
	})
	require.ErrorContains(t, err, "permission denied for table vault_changes")
	for path, want := range map[string]corestore.Node{"/first.txt": first, "/second.txt": second, "/": parent} {
		got := mustNodeAt(t, s, path)
		require.Equal(t, want, got, path)
	}
	after, afterHead, err := s.VaultChanges(ctx, "", 10)
	require.NoError(t, err)
	require.Equal(t, changes, after)
	require.Equal(t, head, afterHead)
}

func TestBatchMoveRejectsDuplicateSourceAndMissingFinalParent(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	a := mustDir(t, s, s.RootID(), "a")
	b := mustDir(t, s, a.ID, "b")
	a = mustNode(t, s, a.ID)

	_, err := s.BatchMove(ctx, []BatchMoveRequest{
		{NodeID: a.ID, IfRevision: a.Revision, DestinationPath: "/renamed"},
		{SourcePath: "/a", DestinationPath: "/other"},
	})
	require.ErrorIs(t, err, corestore.ErrInvalidBatchMove)

	_, err = s.BatchMove(ctx, []BatchMoveRequest{
		{NodeID: a.ID, IfRevision: a.Revision, DestinationPath: "/a/b/a"},
		{NodeID: b.ID, IfRevision: b.Revision, DestinationPath: "/a/b"},
	})
	require.ErrorIs(t, err, corestore.ErrNotFound)
}

func TestBatchMoveRejectsCollisionThroughMovedParent(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	a := mustDir(t, s, s.RootID(), "a")
	child := mustFile(t, s, a.ID, "c", fakeHash("child"), 5, "text/plain")
	file := mustFile(t, s, s.RootID(), "file", fakeHash("file"), 4, "text/plain")

	for _, destination := range []string{"/b", "/missing/b"} {
		_, err := s.BatchMove(ctx, []BatchMoveRequest{
			{SourcePath: "/a", DestinationPath: destination},
			{SourcePath: "/file", DestinationPath: destination + "/c"},
		})
		require.ErrorIs(t, err, corestore.ErrExists, "collisions precede missing-parent errors")
	}
	unchanged := mustNodeAt(t, s, "/a/c")
	assert.Equal(t, child, unchanged)
	unchanged = mustNodeAt(t, s, "/file")
	assert.Equal(t, file, unchanged)
}

func TestBatchMoveRejectsInvalidNodes(t *testing.T) {
	t.Parallel()
	t.Run("trailing slash", func(t *testing.T) {
		s := newTestStore(t)
		file := mustFile(t, s, s.RootID(), "a.txt", fakeHash("file"), 4, "text/plain")
		_, err := s.BatchMove(t.Context(), []BatchMoveRequest{{SourcePath: "/a.txt", DestinationPath: "/filed/"}})
		require.ErrorIs(t, err, corestore.ErrInvalidBatchMove)
		assert.Equal(t, file, mustNodeAt(t, s, "/a.txt"))
	})

	t.Run("file parent", func(t *testing.T) {
		s := newTestStore(t)
		ctx := t.Context()
		_, err := s.CreateFile(ctx, s.RootID(), "file", fakeHash("file"), 4, "text/plain")
		require.NoError(t, err)
		other, err := s.CreateFile(ctx, s.RootID(), "other", fakeHash("other"), 5, "text/plain")
		require.NoError(t, err)
		_, err = s.BatchMove(ctx, []BatchMoveRequest{{SourcePath: "/other", DestinationPath: "/file/other"}})
		require.ErrorIs(t, err, corestore.ErrNotDir)
		unchanged, err := s.NodeByPath(ctx, "/other")
		require.NoError(t, err)
		assert.Equal(t, other, unchanged)
	})

	t.Run("trashed source", func(t *testing.T) {
		s := newTestStore(t)
		ctx := t.Context()
		file, err := s.CreateFile(ctx, s.RootID(), "file", fakeHash("file"), 4, "text/plain")
		require.NoError(t, err)
		_, _, err = s.Trash(ctx, file.ID, file.Revision)
		require.NoError(t, err)
		file, err = s.NodeByID(ctx, file.ID)
		require.NoError(t, err)
		_, err = s.BatchMove(ctx, []BatchMoveRequest{{NodeID: file.ID, IfRevision: file.Revision, DestinationPath: "/restored"}})
		require.ErrorIs(t, err, corestore.ErrNotFound)
		unchanged, err := s.NodeByID(ctx, file.ID)
		require.NoError(t, err)
		assert.Equal(t, file, unchanged)
	})
}
