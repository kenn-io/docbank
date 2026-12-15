package store

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/recordtime"
)

// Not parallel: the recorded clock is process-wide, and Go starts parallel
// tests only after this one has restored it.
func TestStartFixedEpochFromEnv(t *testing.T) {
	t.Cleanup(func() { recordtime.Start(time.Time{}) })

	t.Setenv(recordtime.FixedEpochEnv, "")
	epoch, err := recordtime.StartFixedEpochFromEnv()
	require.NoError(t, err)
	assert.True(t, epoch.IsZero())
	assert.Less(t, time.Since(Now()).Abs(), time.Minute)

	t.Setenv(recordtime.FixedEpochEnv, "next tuesday")
	_, err = recordtime.StartFixedEpochFromEnv()
	require.ErrorContains(t, err, recordtime.FixedEpochEnv)
	assert.Less(t, time.Since(Now()).Abs(), time.Minute)

	t.Setenv(recordtime.FixedEpochEnv, "2026-01-15T10:00:00Z")
	epoch, err = recordtime.StartFixedEpochFromEnv()
	require.NoError(t, err)
	assert.True(t, epoch.Equal(time.Date(2026, 1, 15, 10, 0, 0, 0, time.UTC)))
	assert.Less(t, Now().Sub(epoch), time.Minute)
}

// Not parallel, for the same reason.
func TestFixedEpochStampsStoredTimesAndKeepsLifetimes(t *testing.T) {
	epoch := time.Date(2026, 1, 15, 10, 0, 0, 0, time.UTC)
	recordtime.Start(epoch)
	t.Cleanup(func() { recordtime.Start(time.Time{}) })
	s := newTestStore(t)
	ctx := t.Context()

	dir, err := s.Mkdir(ctx, s.rootID, "reports")
	require.NoError(t, err)
	for _, stamp := range []string{dir.CreatedAt, dir.ModifiedAt} {
		recorded, err := time.Parse(timestampLayout, stamp)
		require.NoError(t, err)
		assert.False(t, recorded.Before(epoch), stamp)
		assert.Less(t, recorded.Sub(epoch), time.Minute, stamp)
	}

	// The upload's 24-hour lifetime is measured on the same clock that
	// stamped it, so a fixed start months in the past does not expire it.
	req := MailboxContainerRequest{ID: "container-epoch", Owner: "owner-epoch", SHA256: fakeHash("cc"), Size: 3, Format: "mbox"}
	_, err = s.BeginMailboxContainer(ctx, req)
	require.NoError(t, err)
	require.NoError(t, s.CleanupMailboxContainers(ctx))
	require.NoError(t, s.RecordRenditionBlob(ctx, req.SHA256, 3, BlobPhysical{Encoding: "raw", StoredBytes: 3, PackEligible: true, Created: true}))
	require.NoError(t, s.PutMailboxChunk(ctx, req.Owner, req.ID, MailboxChunk{Index: 0, SHA256: req.SHA256, Size: 3}))
}
