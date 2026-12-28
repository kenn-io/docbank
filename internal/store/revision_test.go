package store

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
)

func TestStaleRevisionRejected(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	d := mustDir(t, s, s.RootID(), "d")
	f := mustFile(t, s, s.RootID(), "f.txt", fakeHash("a1"), 1, "text/plain")

	_, _, err := s.Move(ctx, f.ID, d.ID, "f.txt", f.Revision+1)
	require.ErrorIs(t, err, corestore.ErrStaleRevision)
	_, _, err = s.Trash(ctx, f.ID, f.Revision+1)
	require.ErrorIs(t, err, corestore.ErrStaleRevision)

	// Nothing mutated: still live at the root under its original name.
	got := mustNodeAt(t, s, "/f.txt")
	assert.Equal(t, f.Revision, got.Revision)

	trashed := mustTrash(t, s, f.ID, f.Revision)
	assert.NotNil(t, trashed.TrashedAt)
	_, _, err = s.Restore(ctx, f.ID, trashed.Revision+1)
	require.ErrorIs(t, err, corestore.ErrStaleRevision)
	_, _, err = s.Restore(ctx, f.ID, trashed.Revision)
	require.NoError(t, err)
}

// Only UnconditionalRev (-1) skips the precondition. Any other negative can
// never equal a real revision, so it must fail stale — an accidentally
// propagated bad value must not silently mutate.
func TestBelowSentinelRevisionFailsStale(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	f := mustFile(t, s, s.RootID(), "f.txt", fakeHash("a1"), 1, "text/plain")

	_, _, err := s.Move(ctx, f.ID, s.RootID(), "g.txt", -2)
	require.ErrorIs(t, err, corestore.ErrStaleRevision)
	_, _, err = s.Trash(ctx, f.ID, -2)
	require.ErrorIs(t, err, corestore.ErrStaleRevision)

	// Untouched: still live under its original name.
	mustNodeAt(t, s, "/f.txt")

	trashed := mustTrash(t, s, f.ID, f.Revision)
	_, _, err = s.Restore(ctx, f.ID, -2)
	require.ErrorIs(t, err, corestore.ErrStaleRevision)
	_, _, err = s.Restore(ctx, f.ID, trashed.Revision)
	require.NoError(t, err)
}
