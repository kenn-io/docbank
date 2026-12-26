package processing

import (
	"context"
	"errors"
	"strconv"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/store"
)

func TestControlledBackfillPauseAndLowerLimitWithinPage(t *testing.T) {
	t.Parallel()
	for _, pause := range []bool{true, false} {
		t.Run(strconv.FormatBool(pause), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var paused atomic.Bool
				var limit atomic.Int32
				limit.Store(3)
				started := make(chan string, 5)
				release := make(chan struct{})
				b := Backfill[string]{Key: func(s string) string { return s }, Control: func(context.Context) (store.LaneControl, error) {
					return store.LaneControl{Paused: paused.Load(), Concurrency: int(limit.Load())}, nil
				}, Process: func(_ context.Context, key string) error { started <- key; <-release; return nil }}
				done := make(chan error, 1)
				go func() {
					_, _, err := b.processPage(t.Context(), []string{"a", "b", "c", "d", "e"}, newBackfillRetrySet())
					done <- err
				}()
				synctest.Wait()
				require.Len(t, started, 3)
				if pause {
					paused.Store(true)
					for range 3 {
						release <- struct{}{}
					}
					synctest.Wait()
					require.Len(t, started, 3)
					limit.Store(1)
					paused.Store(false)
					time.Sleep(100 * time.Millisecond)
				} else {
					limit.Store(1)
					for range 2 {
						release <- struct{}{}
						synctest.Wait()
						require.Len(t, started, 3)
					}
					release <- struct{}{}
				}
				synctest.Wait()
				require.Len(t, started, 4)
				release <- struct{}{}
				synctest.Wait()
				require.Len(t, started, 5)
				release <- struct{}{}
				require.NoError(t, <-done)
				seen := make(map[string]bool)
				for range 5 {
					key := <-started
					require.False(t, seen[key])
					seen[key] = true
				}
			})
		})
	}
}

func TestControlledBackfillReturnsPanicsToSupervisor(t *testing.T) {
	t.Parallel()
	b := Backfill[string]{Key: func(s string) string { return s }, Control: func(context.Context) (store.LaneControl, error) {
		return store.LaneControl{Concurrency: 1}, nil
	}, Process: func(context.Context, string) error { panic("synthetic preview panic") }}
	require.PanicsWithValue(t, "synthetic preview panic", func() {
		_, _, _ = b.processPage(t.Context(), []string{"a"}, newBackfillRetrySet())
	})
}

func TestControlledBackfillCancellationAndRetries(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		b := Backfill[string]{Key: func(s string) string { return s }, Control: func(context.Context) (store.LaneControl, error) {
			return store.LaneControl{Paused: true, Concurrency: 1}, nil
		}, Process: func(context.Context, string) error { t.Fatal("paused target dispatched"); return nil }}
		done := make(chan error, 1)
		go func() { _, _, err := b.processPage(ctx, []string{"a"}, newBackfillRetrySet()); done <- err }()
		synctest.Wait()
		cancel()
		require.ErrorIs(t, <-done, context.Canceled)
		workerFailure := errors.New("active preview failed")
		calls := 0
		drained := Backfill[string]{Key: func(s string) string { return s }, Control: func(context.Context) (store.LaneControl, error) {
			calls++
			if calls == 1 {
				return store.LaneControl{Concurrency: 1}, nil
			}
			return store.LaneControl{}, errors.New("read failed")
		}, Process: func(context.Context, string) error { return workerFailure }}
		_, _, err := drained.processPage(t.Context(), []string{"active", "next"}, newBackfillRetrySet())
		require.ErrorIs(t, err, workerFailure, "Run logs failures drained after a control error")
		require.ErrorIs(t, err, errBackfillControl)
	})
}

func TestBackfillRetrySetDropsTargetsAbsentFromCompletedScan(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, time.August, 30, 12, 0, 0, 0, time.UTC)
	retries := newBackfillRetrySet()
	retries.failed("gone", now)
	retries.failed("present", now)
	retries.retainSeen()
	retries.seen("present")
	retries.retainSeen()
	assert.Equal(t, []string{"present"}, retryKeys(retries))
}

func TestBackfillRetrySetWaitDelay(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, time.August, 30, 12, 0, 0, 0, time.UTC)
	retries := newBackfillRetrySet()
	retries.failed("target", now)
	assert.Equal(t, time.Second, retries.waitDelay(now, time.Second))
	assert.Equal(t, 5*time.Second, retries.waitDelay(now, time.Minute))
}

func retryKeys(retries backfillRetrySet) []string {
	keys := make([]string, 0, len(retries))
	for key := range retries {
		keys = append(keys, key)
	}
	return keys
}

const (
	BackfillFirstRetryDelay = backfillFirstRetryDelay
	BackfillMaxRetryDelay   = backfillMaxRetryDelay
	BackfillBatchPause      = backfillBatchPause
	BackfillMaxIdleDelay    = backfillMaxIdleDelay
	BackfillListRetryDelay  = backfillListRetryDelay
)
