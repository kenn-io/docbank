package store_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/storetest"
)

func TestStaleRevisionRejected(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	d := storetest.MustDir(t, s, s.RootID(), "d")
	f := storetest.MustFile(t, s, s.RootID(), "f.txt", storetest.FakeHash("a1"), 1, "text/plain")

	_, _, err := s.Move(ctx, f.ID, d.ID, "f.txt", f.Revision+1)
	require.ErrorIs(t, err, corestore.ErrStaleRevision)
	_, _, err = s.Trash(ctx, f.ID, f.Revision+1)
	require.ErrorIs(t, err, corestore.ErrStaleRevision)

	// Nothing mutated: still live at the root under its original name.
	got := storetest.MustNodeAt(t, s, "/f.txt")
	assert.Equal(t, f.Revision, got.Revision)

	trashed := storetest.MustTrash(t, s, f.ID, f.Revision)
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
	s := storetest.New(t)
	ctx := t.Context()
	f := storetest.MustFile(t, s, s.RootID(), "f.txt", storetest.FakeHash("a1"), 1, "text/plain")

	_, _, err := s.Move(ctx, f.ID, s.RootID(), "g.txt", -2)
	require.ErrorIs(t, err, corestore.ErrStaleRevision)
	_, _, err = s.Trash(ctx, f.ID, -2)
	require.ErrorIs(t, err, corestore.ErrStaleRevision)

	// Untouched: still live under its original name.
	storetest.MustNodeAt(t, s, "/f.txt")

	trashed := storetest.MustTrash(t, s, f.ID, f.Revision)
	_, _, err = s.Restore(ctx, f.ID, -2)
	require.ErrorIs(t, err, corestore.ErrStaleRevision)
	_, _, err = s.Restore(ctx, f.ID, trashed.Revision)
	require.NoError(t, err)
}
