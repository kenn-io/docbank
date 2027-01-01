package store_test

import (
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/pgtest"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/store/pgschema"
	"go.kenn.io/docbank/internal/storetest"
)

func checkBatchMoveAppliesFinalTopologyAtomically(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s := open(t)
	ctx := t.Context()
	left := storetest.MustDir(t, s, s.RootID(), "left")
	right := storetest.MustDir(t, s, s.RootID(), "right")
	first := storetest.MustFile(t, s, left.ID, "first.txt", storetest.FakeHash("first"), 5, "text/plain")
	second := storetest.MustFile(t, s, right.ID, "second.txt", storetest.FakeHash("second"), 6, "text/plain")

	results, err := s.BatchMove(ctx, []store.BatchMoveRequest{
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

	atRight := storetest.MustNodeAt(t, s, "/right/second.txt")
	assert.Equal(t, first.ID, atRight.ID)
	atLeft := storetest.MustNodeAt(t, s, "/left/first.txt")
	assert.Equal(t, second.ID, atLeft.ID)
}

func TestBatchMoveSupportsNestedNetChanges(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	a := storetest.MustDir(t, s, s.RootID(), "a")
	b := storetest.MustDir(t, s, a.ID, "b")
	storetest.MustDir(t, s, s.RootID(), "x")
	storetest.MustDir(t, s, s.RootID(), "y")
	a = storetest.MustNode(t, s, a.ID)
	b = storetest.MustNode(t, s, b.ID)

	results, err := s.BatchMove(ctx, []store.BatchMoveRequest{
		{NodeID: a.ID, IfRevision: a.Revision, DestinationPath: "/x/a"},
		{NodeID: b.ID, IfRevision: b.Revision, DestinationPath: "/y/b"},
	})
	require.NoError(t, err)
	assert.Equal(t, "/x/a", results[0].Path)
	assert.Equal(t, "/y/b", results[1].Path)
}

func checkBatchMoveResolvesDestinationParentsInFinalTree(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s := open(t)
	ctx := t.Context()
	a := storetest.MustDir(t, s, s.RootID(), "a")
	unchanged := storetest.MustFile(t, s, a.ID, "unchanged.txt", storetest.FakeHash("unchanged"), 9, "text/plain")
	storetest.MustDir(t, s, s.RootID(), "x")
	item := storetest.MustFile(t, s, s.RootID(), "item.txt", storetest.FakeHash("item"), 4, "text/plain")

	_, err := s.BatchMove(ctx, []store.BatchMoveRequest{
		{SourcePath: "/a", DestinationPath: "/x/a"},
		{SourcePath: "/item.txt", DestinationPath: "/a/item.txt"},
	})
	require.ErrorIs(t, err, corestore.ErrNotFound)
	storetest.MustNodeAt(t, s, "/a")
	storetest.MustNodeAt(t, s, "/item.txt")

	results, err := s.BatchMove(ctx, []store.BatchMoveRequest{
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
	moved := storetest.MustNodeAt(t, s, "/x/a/item.txt")
	assert.Equal(t, item.ID, moved.ID)
	assert.Equal(t, a.ID, *moved.ParentID)
	assert.Equal(t, moved, results[1].Node, "receipt includes the updated node projection")

	results, err = s.BatchMove(ctx, []store.BatchMoveRequest{
		{SourcePath: "/x/a/unchanged.txt", DestinationPath: "//x//a/unchanged.txt/"},
		{NodeID: moved.ID, IfRevision: moved.Revision, DestinationPath: "/x/a/item.txt"},
	})
	require.NoError(t, err)
	assert.Equal(t, []store.BatchMoveResult{
		{Node: unchanged, FromPath: "/x/a/unchanged.txt", Path: "/x/a/unchanged.txt"},
		{Node: moved, FromPath: "/x/a/item.txt", Path: "/x/a/item.txt"},
	}, results, "a wholly unchanged batch still returns canonical receipts in request order")
}

func TestBatchMoveSwapsDirectoryCoordinates(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	left := storetest.MustDir(t, s, s.RootID(), "left")
	right := storetest.MustDir(t, s, s.RootID(), "right")
	leftChild := storetest.MustFile(t, s, left.ID, "left.txt", storetest.FakeHash("left"), 4, "text/plain")
	rightChild := storetest.MustFile(t, s, right.ID, "right.txt", storetest.FakeHash("right"), 5, "text/plain")

	results, err := s.BatchMove(ctx, []store.BatchMoveRequest{
		{SourcePath: "/left", DestinationPath: "/right"},
		{SourcePath: "/right", DestinationPath: "/left"},
	})
	require.NoError(t, err)
	assert.Equal(t, left.ID, results[0].Node.ID)
	assert.Equal(t, "/right", results[0].Path)
	assert.Equal(t, right.ID, results[1].Node.ID)
	assert.Equal(t, "/left", results[1].Path)
	leftResult := storetest.MustNodeAt(t, s, "/right/left.txt")
	assert.Equal(t, leftChild.ID, leftResult.ID)
	rightResult := storetest.MustNodeAt(t, s, "/left/right.txt")
	assert.Equal(t, rightChild.ID, rightResult.ID)
}

func TestBatchMoveCanOccupyVacatedDirectoryCoordinate(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	archive := storetest.MustDir(t, s, s.RootID(), "archive")
	slot := storetest.MustDir(t, s, s.RootID(), "slot")
	item := storetest.MustFile(t, s, s.RootID(), "item.txt", storetest.FakeHash("item"), 4, "text/plain")

	_, err := s.BatchMove(ctx, []store.BatchMoveRequest{
		{SourcePath: "/slot", DestinationPath: "/archive/slot"},
		{SourcePath: "/item.txt", DestinationPath: "/slot"},
	})
	require.NoError(t, err)
	finalSlot := storetest.MustNodeAt(t, s, "/slot")
	assert.Equal(t, item.ID, finalSlot.ID)
	archived := storetest.MustNodeAt(t, s, "/archive/slot")
	assert.Equal(t, slot.ID, archived.ID)
	assert.Equal(t, archive.ID, *archived.ParentID)
}

func checkBatchMoveFailureRollsBackWholePlan(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s := open(t)
	ctx := t.Context()
	src := storetest.MustDir(t, s, s.RootID(), "src")
	dst := storetest.MustDir(t, s, s.RootID(), "dst")
	first := storetest.MustFile(t, s, src.ID, "first.txt", storetest.FakeHash("first"), 5, "text/plain")
	second := storetest.MustFile(t, s, src.ID, "second.txt", storetest.FakeHash("second"), 6, "text/plain")

	_, err := s.BatchMove(ctx, []store.BatchMoveRequest{
		{NodeID: first.ID, IfRevision: first.Revision, DestinationPath: "/dst/first.txt"},
		{NodeID: second.ID, IfRevision: second.Revision + 1, DestinationPath: "/dst/second.txt"},
	})
	require.ErrorIs(t, err, corestore.ErrStaleRevision)
	storetest.MustNodeAt(t, s, "/src/first.txt")
	storetest.MustNodeAt(t, s, "/src/second.txt")
	children, err := s.Children(ctx, dst.ID)
	require.NoError(t, err)
	assert.Empty(t, children)
}

func checkBatchMoveChangeWriteRollbackPostgres(t *testing.T) {
	t.Helper()
	setup, owner := pgtest.NewDatabase(t)
	s := storetest.NewPostgresSchemaStore(t, setup, pgschema.Config{Schema: "documents", SchemaOwner: owner})
	ctx := t.Context()
	first := storetest.MustFile(t, s, s.RootID(), "first.txt", storetest.FakeHash("first"), 5, "text/plain")
	second := storetest.MustFile(t, s, s.RootID(), "second.txt", storetest.FakeHash("second"), 6, "text/plain")
	parent := storetest.MustNode(t, s, s.RootID())
	changes, head, err := s.VaultChanges(ctx, "", 10)
	require.NoError(t, err)
	var role string
	require.NoError(t, s.DB.QueryRowContext(ctx, "SELECT current_user").Scan(&role))
	_, err = setup.ExecContext(ctx, "REVOKE INSERT ON documents.vault_changes FROM "+pgx.Identifier{role}.Sanitize())
	require.NoError(t, err)

	_, err = s.BatchMove(ctx, []store.BatchMoveRequest{
		{SourcePath: "/first.txt", DestinationPath: "/second.txt"},
		{SourcePath: "/second.txt", DestinationPath: "/first.txt"},
	})
	require.ErrorContains(t, err, "permission denied for table vault_changes")
	for path, want := range map[string]corestore.Node{"/first.txt": first, "/second.txt": second, "/": parent} {
		got := storetest.MustNodeAt(t, s, path)
		require.Equal(t, want, got, path)
	}
	after, afterHead, err := s.VaultChanges(ctx, "", 10)
	require.NoError(t, err)
	require.Equal(t, changes, after)
	require.Equal(t, head, afterHead)
}

func TestBatchMoveRejectsDuplicateSourceAndMissingFinalParent(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	a := storetest.MustDir(t, s, s.RootID(), "a")
	b := storetest.MustDir(t, s, a.ID, "b")
	a = storetest.MustNode(t, s, a.ID)

	_, err := s.BatchMove(ctx, []store.BatchMoveRequest{
		{NodeID: a.ID, IfRevision: a.Revision, DestinationPath: "/renamed"},
		{SourcePath: "/a", DestinationPath: "/other"},
	})
	require.ErrorIs(t, err, corestore.ErrInvalidBatchMove)

	_, err = s.BatchMove(ctx, []store.BatchMoveRequest{
		{NodeID: a.ID, IfRevision: a.Revision, DestinationPath: "/a/b/a"},
		{NodeID: b.ID, IfRevision: b.Revision, DestinationPath: "/a/b"},
	})
	require.ErrorIs(t, err, corestore.ErrNotFound)
}

func TestBatchMoveRejectsCollisionThroughMovedParent(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	a := storetest.MustDir(t, s, s.RootID(), "a")
	child := storetest.MustFile(t, s, a.ID, "c", storetest.FakeHash("child"), 5, "text/plain")
	file := storetest.MustFile(t, s, s.RootID(), "file", storetest.FakeHash("file"), 4, "text/plain")

	for _, destination := range []string{"/b", "/missing/b"} {
		_, err := s.BatchMove(ctx, []store.BatchMoveRequest{
			{SourcePath: "/a", DestinationPath: destination},
			{SourcePath: "/file", DestinationPath: destination + "/c"},
		})
		require.ErrorIs(t, err, corestore.ErrExists, "collisions precede missing-parent errors")
	}
	unchanged := storetest.MustNodeAt(t, s, "/a/c")
	assert.Equal(t, child, unchanged)
	unchanged = storetest.MustNodeAt(t, s, "/file")
	assert.Equal(t, file, unchanged)
}

func TestBatchMoveRejectsInvalidNodes(t *testing.T) {
	t.Parallel()
	t.Run("trailing slash", func(t *testing.T) {
		s := storetest.New(t)
		file := storetest.MustFile(t, s, s.RootID(), "a.txt", storetest.FakeHash("file"), 4, "text/plain")
		_, err := s.BatchMove(t.Context(), []store.BatchMoveRequest{{SourcePath: "/a.txt", DestinationPath: "/filed/"}})
		require.ErrorIs(t, err, corestore.ErrInvalidBatchMove)
		assert.Equal(t, file, storetest.MustNodeAt(t, s, "/a.txt"))
	})

	t.Run("file parent", func(t *testing.T) {
		s := storetest.New(t)
		ctx := t.Context()
		_, err := s.CreateFile(ctx, s.RootID(), "file", storetest.FakeHash("file"), 4, "text/plain")
		require.NoError(t, err)
		other, err := s.CreateFile(ctx, s.RootID(), "other", storetest.FakeHash("other"), 5, "text/plain")
		require.NoError(t, err)
		_, err = s.BatchMove(ctx, []store.BatchMoveRequest{{SourcePath: "/other", DestinationPath: "/file/other"}})
		require.ErrorIs(t, err, corestore.ErrNotDir)
		unchanged, err := s.NodeByPath(ctx, "/other")
		require.NoError(t, err)
		assert.Equal(t, other, unchanged)
	})

	t.Run("trashed source", func(t *testing.T) {
		s := storetest.New(t)
		ctx := t.Context()
		file, err := s.CreateFile(ctx, s.RootID(), "file", storetest.FakeHash("file"), 4, "text/plain")
		require.NoError(t, err)
		_, _, err = s.Trash(ctx, file.ID, file.Revision)
		require.NoError(t, err)
		file, err = s.NodeByID(ctx, file.ID)
		require.NoError(t, err)
		_, err = s.BatchMove(ctx, []store.BatchMoveRequest{{NodeID: file.ID, IfRevision: file.Revision, DestinationPath: "/restored"}})
		require.ErrorIs(t, err, corestore.ErrNotFound)
		unchanged, err := s.NodeByID(ctx, file.ID)
		require.NoError(t, err)
		assert.Equal(t, file, unchanged)
	})
}
