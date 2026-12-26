package processing_test

import (
	"context"
	"log/slog"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/internal/jobs"
	"go.kenn.io/docbank/internal/processing"
	"go.kenn.io/docbank/internal/store"
)

func TestBackfillReportsBusyUntilEveryConcurrentItemFinishes(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		supervisor := jobs.New(t.Context(), slog.New(slog.DiscardHandler))
		defer func() { require.NoError(t, supervisor.Shutdown(context.Background())) }()
		var paused atomic.Bool
		paused.Store(true)
		first, second := make(chan struct{}), make(chan struct{})
		listed := false
		worker := &processing.Backfill[string]{
			Name: "previews", Page: 2, IdleDelay: time.Second,
			List: func(context.Context, string, int) ([]string, error) {
				if listed {
					return nil, nil
				}
				listed = true
				return []string{"a", "b"}, nil
			},
			Key: func(key string) string { return key },
			Control: func(context.Context) (store.LaneControl, error) {
				return store.LaneControl{Paused: paused.Load(), Concurrency: 2}, nil
			},
			Process: func(ctx context.Context, key string) error {
				release := first
				if key == "b" {
					release = second
				}
				select {
				case <-release:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			},
		}
		require.NoError(t, supervisor.Start("derive:visual-previews", worker.Run))
		synctest.Wait()
		assert.False(t, supervisor.Snapshot()[0].Busy, "paused before dispatch")
		paused.Store(false)
		time.Sleep(jobs.LanePollInterval)
		synctest.Wait()
		assert.True(t, supervisor.Snapshot()[0].Busy)
		close(first)
		synctest.Wait()
		assert.True(t, supervisor.Snapshot()[0].Busy, "second item is still processing")
		close(second)
		synctest.Wait()
		assert.False(t, supervisor.Snapshot()[0].Busy, "worker is waiting for more work")
	})
}

func TestBackfillBatchesEmptyWakeScans(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		wake := make(chan struct{}, 1)
		var batch batchScan
		lane := batch.lane(wake)
		lane.List = func(context.Context, string, int) ([]string, error) {
			batch.scans.Add(1)
			return nil, nil
		}
		go func() { _ = lane.Run(ctx) }()
		synctest.Wait()
		batch.revision.Add(1) // An unrelated write triggers the next scheduled scan.
		time.Sleep(time.Second)
		synctest.Wait()
		require.Equal(t, int32(2), batch.scans.Load())
		for range 2 {
			batch.revision.Add(1) // Oversized PDFs signal but yield no targets.
			wake <- struct{}{}
			synctest.Wait()
			require.Equal(t, int32(3), batch.scans.Load())
		}
		time.Sleep(time.Second)
		synctest.Wait()
		require.Equal(t, int32(4), batch.scans.Load())
	})
}

func TestBackfillWakesAfterIdleAndBatchesArrivals(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		wake := make(chan struct{}, 1)
		var batch batchScan
		lane := batch.lane(wake)
		go func() { _ = lane.Run(ctx) }()
		synctest.Wait()
		batch.revision.Add(1)
		wake <- struct{}{}
		synctest.Wait()
		require.Equal(t, 2, int(batch.scans.Load()))

		for i := range 4 {
			time.Sleep(200 * time.Millisecond)
			batch.revision.Add(1) // Unrelated writes change the revision without signaling.
			if i%2 == 1 {
				select {
				case wake <- struct{}{}:
				default:
				}
			}
			synctest.Wait()
			require.Equal(t, 2, int(batch.scans.Load()))
		}
		time.Sleep(200 * time.Millisecond)
		synctest.Wait()
		require.Equal(t, 3, int(batch.scans.Load()))
	})
}

type batchScan struct {
	revision atomic.Uint64
	scans    atomic.Int32
}

func (b *batchScan) lane(wake <-chan struct{}) processing.Backfill[string] {
	return processing.Backfill[string]{
		Name: "pdf", Page: 50, IdleDelay: time.Second, Wake: wake,
		WriteRevision: b.revision.Load,
		List: func(_ context.Context, cursor string, _ int) ([]string, error) {
			if cursor == "" {
				if b.scans.Add(1) == 2 {
					return []string{"pdf"}, nil
				}
			}
			return nil, nil
		},
		Key:     func(s string) string { return s },
		Process: func(context.Context, string) error { return nil },
	}
}
