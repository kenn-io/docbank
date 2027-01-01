package store_test

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/productionstore"
	"go.kenn.io/docbank/internal/recordtime"
	"go.kenn.io/docbank/internal/storetest"
)

// Not parallel: the recorded clock is process-wide, and Go starts parallel
// tests only after this one has restored it.
func TestStartFixedEpochFromEnv(t *testing.T) {
	t.Setenv("DOCBANK_SCREENSHOT_START", "")
	synctest.Test(t, func(t *testing.T) {
		defer recordtime.Start(time.Time{})

		t.Setenv(recordtime.FixedEpochEnv, "")
		epoch, err := recordtime.StartFixedEpochFromEnv()
		require.NoError(t, err)
		assert.True(t, epoch.IsZero())
		assert.Equal(t, time.Now(), corestore.Now())

		t.Setenv(recordtime.FixedEpochEnv, "next tuesday")
		_, err = recordtime.StartFixedEpochFromEnv()
		require.ErrorContains(t, err, recordtime.FixedEpochEnv)
		assert.Equal(t, time.Now(), corestore.Now())

		t.Setenv(recordtime.FixedEpochEnv, "2026-01-15T10:00:00Z")
		epoch, err = recordtime.StartFixedEpochFromEnv()
		require.NoError(t, err)
		assert.True(t, epoch.Equal(time.Date(2026, 1, 15, 10, 0, 0, 0, time.UTC)))
		assert.Equal(t, epoch, corestore.Now())
	})
}

// Not parallel, for the same reason.
func TestFixedEpochStampsStoredTimesAndKeepsLifetimes(t *testing.T) {
	t.Setenv("DOCBANK_SCREENSHOT_START", "")
	synctest.Test(t, func(t *testing.T) {
		epoch := time.Date(2026, 1, 15, 10, 0, 0, 0, time.UTC)
		t.Setenv(recordtime.FixedEpochEnv, epoch.Format(time.RFC3339))
		_, err := recordtime.StartFixedEpochFromEnv()
		require.NoError(t, err)
		defer recordtime.Start(time.Time{})
		s := storetest.New(t)
		ctx := t.Context()

		dir := storetest.MustDir(t, s, s.Root, "reports")
		for _, stamp := range []string{dir.CreatedAt, dir.ModifiedAt} {
			recorded, err := time.Parse(corestore.TimestampLayout, stamp)
			require.NoError(t, err)
			assert.Equal(t, epoch, recorded)
		}

		file := storetest.MustFile(t, s, dir.ID, "report", storetest.FakeHash("a"), 1, "text/plain")
		validity, err := s.NodeValidity(ctx, file.ID, "")
		require.NoError(t, err)
		assert.Equal(t, epoch.Format(time.DateOnly), validity.AsOf)

		// The upload's 24-hour lifetime is measured on the same clock that
		// stamped it, so a fixed start months in the past does not expire it.
		req := productionstore.MailboxContainerRequest{ID: "container-epoch", Owner: "owner-epoch", SHA256: storetest.FakeHash("cc"), Size: 3, Format: "mbox"}
		_, err = s.BeginMailboxContainer(ctx, req)
		require.NoError(t, err)
		require.NoError(t, s.CleanupMailboxContainers(ctx))
		require.NoError(t, s.RecordRenditionBlob(ctx, req.SHA256, 3, corestore.BlobPhysical{Encoding: "raw", StoredBytes: 3, PackEligible: true, Created: true}))
		require.NoError(t, s.PutMailboxChunk(ctx, req.Owner, req.ID, productionstore.MailboxChunk{Index: 0, SHA256: req.SHA256, Size: 3}))
	})
}
