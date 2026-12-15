package recordtime

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRecordedDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		epoch := time.Date(2026, 1, 15, 10, 0, 0, 0, time.UTC)
		Start(epoch)
		defer Start(time.Time{})
		expiry := epoch.Add(time.Minute)
		ctx, cancel := context.WithDeadline(t.Context(), RuntimeDeadline(expiry))
		defer cancel()
		time.Sleep(59 * time.Second)
		require.NoError(t, ctx.Err())
		assert.Equal(t, epoch.Add(59*time.Second), Now())
		time.Sleep(time.Second)
		synctest.Wait()
		require.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)
		assert.False(t, Now().Before(expiry))
	})
}

func TestSharedStart(t *testing.T) {
	t.Setenv(FixedEpochEnv, "2026-01-15T10:00:00Z")
	t.Setenv("DOCBANK_SCREENSHOT_START", "invalid")
	_, err := StartFixedEpochFromEnv()
	require.ErrorContains(t, err, "DOCBANK_SCREENSHOT_START")
	synctest.Test(t, func(t *testing.T) {
		defer Start(time.Time{})
		t.Setenv("DOCBANK_SCREENSHOT_START", time.Now().Format(time.RFC3339Nano))
		time.Sleep(15 * time.Second)
		_, err := StartFixedEpochFromEnv()
		require.NoError(t, err)
		assert.Equal(t, "2026-01-15T10:00:15Z", Now().Format(time.RFC3339))
		expiry := Now().Add(time.Minute)
		time.Sleep(20 * time.Second)
		_, err = StartFixedEpochFromEnv()
		require.NoError(t, err)
		assert.Equal(t, 40*time.Second, time.Until(RuntimeDeadline(expiry)))
	})
}
