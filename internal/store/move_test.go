package store_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/storetest"
	"go.kenn.io/docbank/internal/vaultrecord"
)

func TestMoveRename(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()

	docs := storetest.MustDir(t, s, s.RootID(), "docs")
	f := storetest.MustFile(t, s, docs.ID, "a.txt", storetest.FakeHash("a1"), 1, "text/plain")

	// Pure rename.
	renamed, renamedPath, err := s.Move(ctx, f.ID, docs.ID, "b.txt", -1)
	require.NoError(t, err)
	assert.Equal(t, "b.txt", renamed.Name)
	assert.Equal(t, f.Revision+1, renamed.Revision)
	assert.Equal(t, "/docs/b.txt", renamedPath)

	// Reparent to root.
	_, movedPath, err := s.Move(ctx, f.ID, s.RootID(), "b.txt", -1)
	require.NoError(t, err)
	assert.Equal(t, "/b.txt", movedPath)
}

func TestMoveBumpsBothParents(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)

	src := storetest.MustDir(t, s, s.RootID(), "src")
	dst := storetest.MustDir(t, s, s.RootID(), "dst")
	f := storetest.MustFile(t, s, src.ID, "a.txt", storetest.FakeHash("a1"), 1, "text/plain")

	srcBefore := storetest.MustNode(t, s, src.ID)
	dstBefore := storetest.MustNode(t, s, dst.ID)

	storetest.MustMove(t, s, f.ID, dst.ID, "a.txt", -1)

	srcAfter := storetest.MustNode(t, s, src.ID)
	dstAfter := storetest.MustNode(t, s, dst.ID)
	assert.Equal(t, srcBefore.Revision+1, srcAfter.Revision)
	assert.Equal(t, dstBefore.Revision+1, dstAfter.Revision)
}

func TestMoveRejectsCycleCollisionRoot(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()

	a := storetest.MustDir(t, s, s.RootID(), "a")
	b := storetest.MustDir(t, s, a.ID, "b")

	// Cycle: a under its own child b; and a under itself.
	_, _, err := s.Move(ctx, a.ID, b.ID, "a", -1)
	require.ErrorIs(t, err, corestore.ErrCycle)
	_, _, err = s.Move(ctx, a.ID, a.ID, "a", -1)
	require.ErrorIs(t, err, corestore.ErrCycle)

	// Collision at destination.
	storetest.MustDir(t, s, s.RootID(), "b")
	_, _, err = s.Move(ctx, b.ID, s.RootID(), "b", -1)
	require.ErrorIs(t, err, corestore.ErrExists)

	// Root cannot move.
	_, _, err = s.Move(ctx, s.RootID(), a.ID, "root", -1)
	require.ErrorIs(t, err, corestore.ErrIsRoot)

	// Destination must be a live dir.
	f := storetest.MustFile(t, s, s.RootID(), "f.txt", storetest.FakeHash("a1"), 1, "text/plain")
	_, _, err = s.Move(ctx, b.ID, f.ID, "b", -1)
	assert.ErrorIs(t, err, corestore.ErrNotDir)
}

func TestMoveRejectsMissingOrTrashedSource(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()

	// Nonexistent node id.
	_, _, err := s.Move(ctx, 999999, s.RootID(), "nope", -1)
	require.ErrorIs(t, err, corestore.ErrNotFound)

	// Trashed source node.
	f := storetest.MustFile(t, s, s.RootID(), "a.txt", storetest.FakeHash("a1"), 1, "text/plain")
	storetest.MustTrash(t, s, f.ID, -1)
	_, _, err = s.Move(ctx, f.ID, s.RootID(), "b.txt", -1)
	require.ErrorIs(t, err, corestore.ErrNotFound)
}

func TestMovePath(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()

	docs := storetest.MustDir(t, s, s.RootID(), "docs")
	storetest.MustDir(t, s, s.RootID(), "filed")
	f := storetest.MustFile(t, s, docs.ID, "a.txt", storetest.FakeHash("a1"), 1, "text/plain")

	// Non-existing dest path: parent + basename = rename.
	moved, movedPath, err := s.MovePath(ctx, "/docs/a.txt", "/docs/b.txt")
	require.NoError(t, err)
	assert.Equal(t, f.ID, moved.ID)
	assert.Equal(t, "b.txt", moved.Name)
	assert.Equal(t, "/docs/b.txt", movedPath)

	// Dest is an existing dir: move into, keep name.
	_, movedPath, err = s.MovePath(ctx, "/docs/b.txt", "/filed")
	require.NoError(t, err)
	assert.Equal(t, "/filed/b.txt", movedPath)

	// Dest exists and is a file: refused.
	storetest.MustFile(t, s, docs.ID, "c.txt", storetest.FakeHash("c1"), 1, "text/plain")
	_, _, err = s.MovePath(ctx, "/filed/b.txt", "/docs/c.txt")
	require.ErrorIs(t, err, corestore.ErrExists)

	// Missing source, missing dest parent, root source, cycle.
	_, _, err = s.MovePath(ctx, "/nope", "/docs/x")
	require.ErrorIs(t, err, corestore.ErrNotFound)
	_, _, err = s.MovePath(ctx, "/filed/b.txt", "/nope/x")
	require.ErrorIs(t, err, corestore.ErrNotFound)
	_, _, err = s.MovePath(ctx, "/", "/docs")
	require.ErrorIs(t, err, corestore.ErrIsRoot)
	storetest.MustDir(t, s, docs.ID, "sub")
	_, _, err = s.MovePath(ctx, "/docs", "/docs/sub")
	assert.ErrorIs(t, err, corestore.ErrCycle)
}

func TestMoveToPathUsesStableIdentityAndRevision(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()

	docs := storetest.MustDir(t, s, s.RootID(), "docs")
	filed := storetest.MustDir(t, s, s.RootID(), "filed")
	f := storetest.MustFile(t, s, docs.ID, "a.txt", storetest.FakeHash("a1"), 1, "text/plain")

	moved, movedPath, err := s.MoveToPath(ctx, f.ID, f.Revision, "/filed/b.txt")
	require.NoError(t, err)
	assert.Equal(t, f.ID, moved.ID)
	assert.Equal(t, "b.txt", moved.Name)
	assert.Equal(t, filed.ID, *moved.ParentID)
	assert.Equal(t, "/filed/b.txt", movedPath)

	_, _, err = s.MoveToPath(ctx, f.ID, f.Revision, "/docs")
	require.ErrorIs(t, err, corestore.ErrStaleRevision)
	stillMoved := storetest.MustNodeAt(t, s, "/filed/b.txt")
	assert.Equal(t, f.ID, stillMoved.ID)
}

func TestMovePathRejectsDotSegments(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()

	docs := storetest.MustDir(t, s, s.RootID(), "docs")
	storetest.MustFile(t, s, docs.ID, "a.txt", storetest.FakeHash("a1"), 1, "text/plain")

	// path.Dir semantics would Clean "/missing/../renamed" into a rename at
	// the root; virtual paths have no dot segments, so this must be
	// rejected outright and nothing may land at /renamed.
	_, _, err := s.MovePath(ctx, "/docs/a.txt", "/missing/../renamed")
	require.ErrorIs(t, err, vaultrecord.ErrInvalidName)
	_, err = s.NodeByPath(ctx, "/renamed")
	require.ErrorIs(t, err, corestore.ErrNotFound)

	_, _, err = s.MovePath(ctx, "/docs/a.txt", "/docs/..")
	require.ErrorIs(t, err, vaultrecord.ErrInvalidName)
	_, _, err = s.MovePath(ctx, "/docs/a.txt", "/docs/.")
	require.ErrorIs(t, err, vaultrecord.ErrInvalidName)

	// The file never moved.
	storetest.MustNodeAt(t, s, "/docs/a.txt")
}
