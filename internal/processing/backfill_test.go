package processing_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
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

type fakeBackfillCatalog struct {
	mu       sync.Mutex
	keys     []string
	failing  map[string]int
	done     map[string]bool
	listErrs int
	attempts map[string]int
	times    map[string][]time.Time
	listed   int
}

func (c *fakeBackfillCatalog) list(_ context.Context, after string, limit int) ([]string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.listed++
	if c.listErrs > 0 {
		c.listErrs--
		return nil, errors.New("synthetic list failure")
	}
	var page []string
	for _, key := range c.keys {
		if key > after && !c.done[key] {
			page = append(page, key)
			if len(page) == limit {
				break
			}
		}
	}
	return page, nil
}

func (c *fakeBackfillCatalog) process(_ context.Context, key string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.attempts[key]++
	c.times[key] = append(c.times[key], time.Now())
	if c.failing[key] > 0 {
		c.failing[key]--
		return errors.New("synthetic failure for " + key)
	}
	c.done[key] = true
	return nil
}

func newFakeBackfillCatalog(keys ...string) *fakeBackfillCatalog {
	return &fakeBackfillCatalog{
		keys: keys, failing: map[string]int{}, done: map[string]bool{},
		attempts: map[string]int{}, times: map[string][]time.Time{},
	}
}

func newTestBackfill(catalog *fakeBackfillCatalog, page int, drain bool) *processing.Backfill[string] {
	return &processing.Backfill[string]{
		Name: "test", Page: page, IdleDelay: time.Millisecond, DrainOnce: drain,
		List: catalog.list, Key: func(key string) string { return key }, Process: catalog.process,
	}
}

func boundBackfillLists(t *testing.T, backfill *processing.Backfill[string], cancel context.CancelFunc) {
	t.Helper()
	const limit = 100000
	var calls atomic.Int64
	list := backfill.List
	backfill.List = func(ctx context.Context, after string, page int) ([]string, error) {
		if calls.Add(1) > limit {
			cancel()
			return nil, context.Canceled
		}
		return list(ctx, after, page)
	}
	if revision := backfill.WriteRevision; revision != nil {
		var revisions atomic.Int64
		backfill.WriteRevision = func() uint64 {
			if revisions.Add(1) > limit {
				cancel()
			}
			return revision()
		}
		t.Cleanup(func() { assert.LessOrEqual(t, revisions.Load(), int64(limit), "backfill checked revision too often") })
	}
	t.Cleanup(func() { assert.LessOrEqual(t, calls.Load(), int64(limit), "backfill listed too often") })
}

func TestBackfillSettlesUntilWriteRevisionChanges(t *testing.T) {
	t.Parallel()
	t.Run("revision", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			catalog := newFakeBackfillCatalog("a")
			var revision atomic.Uint64
			backfill := newTestBackfill(catalog, 1, false)
			backfill.WriteRevision = revision.Load
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan error, 1)
			go func() { done <- backfill.Run(ctx) }()
			synctest.Wait()
			time.Sleep(3 * processing.BackfillMaxIdleDelay)
			synctest.Wait()
			catalog.mu.Lock()
			listed := catalog.listed
			assert.True(t, catalog.done["a"])
			catalog.mu.Unlock()
			time.Sleep(3 * processing.BackfillMaxIdleDelay)
			synctest.Wait()
			catalog.mu.Lock()
			assert.Equal(t, listed, catalog.listed, "a drained catalog stays idle")
			catalog.keys = append(catalog.keys, "b")
			catalog.mu.Unlock()
			revision.Add(1)
			time.Sleep(processing.BackfillMaxIdleDelay)
			synctest.Wait()
			cancel()
			require.ErrorIs(t, <-done, context.Canceled)
			assert.True(t, catalog.done["b"], "a committed write wakes the backfill")
			assert.Equal(t, 1, catalog.attempts["b"])
		})
	})
	t.Run("supervisor", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			catalog := newFakeBackfillCatalog("a")
			backfill := newTestBackfill(catalog, 1, false)
			backfill.WriteRevision = func() uint64 { return 0 }
			listCount := func() int {
				catalog.mu.Lock()
				defer catalog.mu.Unlock()
				return catalog.listed
			}
			supervisor := jobs.New(t.Context(), slog.New(slog.DiscardHandler))
			defer func() { require.NoError(t, supervisor.Shutdown(context.WithoutCancel(t.Context()))) }()
			require.NoError(t, supervisor.StartWorker("test", backfill.Run))
			synctest.Wait()
			time.Sleep(3 * processing.BackfillMaxIdleDelay)
			synctest.Wait()
			listed := listCount()
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			require.NoError(t, supervisor.Settle(ctx))
			require.Equal(t, listed, listCount(), "settling the supervisor does not relist an unchanged catalog")
		})
	})
	t.Run("retry due", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			catalog := newFakeBackfillCatalog("m")
			catalog.failing["m"] = 1000
			backfill := newTestBackfill(catalog, 1, false)
			backfill.IdleDelay = time.Second
			backfill.WriteRevision = func() uint64 { return 0 }
			ctx, cancel := context.WithCancel(t.Context())
			boundBackfillLists(t, backfill, cancel)
			done := make(chan error, 1)
			go func() { done <- backfill.Run(ctx) }()
			time.Sleep(12 * time.Minute)
			synctest.Wait()
			catalog.mu.Lock()
			listed, attempts := catalog.listed, catalog.attempts["m"]
			catalog.mu.Unlock()
			time.Sleep(8 * time.Minute)
			synctest.Wait()
			catalog.mu.Lock()
			listedAfter := catalog.listed
			catalog.mu.Unlock()
			time.Sleep(2 * time.Minute)
			synctest.Wait()
			catalog.mu.Lock()
			listedRetry, attemptsAfter := catalog.listed, catalog.attempts["m"]
			catalog.mu.Unlock()
			cancel()
			require.ErrorIs(t, <-done, context.Canceled)
			require.Equal(t, 8, attempts)
			assert.Equal(t, listed, listedAfter, "a pending retry should not cause catalog reads")
			assert.Equal(t, 9, attemptsAfter, "the due retry wakes the lane")
			assert.Equal(t, 2, listedRetry-listedAfter, "a failed retry needs only one scan")
		})
	})
}

func TestBackfillCapsIdleDelay(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		catalog := newFakeBackfillCatalog()
		backfill := newTestBackfill(catalog, 1, false)
		backfill.IdleDelay, backfill.MaxIdleDelay = time.Second, time.Second
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- backfill.Run(ctx) }()
		time.Sleep(10*time.Second + time.Millisecond)
		synctest.Wait()
		cancel()
		require.ErrorIs(t, <-done, context.Canceled)
		assert.Equal(t, 11, catalog.listed, "an empty scan waits at most one second")
	})
}

func TestBackfillNewTargetIsNotHeldByABackedOffTarget(t *testing.T) {
	t.Parallel()
	t.Run("with revision", func(t *testing.T) {
		t.Parallel()
		catalog := newBackedOffCatalog(2999)
		synctest.Test(t, func(t *testing.T) {
			backfill := newTestBackfill(catalog, 10, false)
			backfill.IdleDelay = time.Second
			var revision atomic.Uint64
			backfill.WriteRevision = revision.Load
			ctx, cancel := context.WithCancel(t.Context())
			boundBackfillLists(t, backfill, cancel)
			done := make(chan error, 1)
			go func() { done <- backfill.Run(ctx) }()
			defer func() {
				cancel()
				assert.ErrorIs(t, <-done, context.Canceled)
			}()
			attempts := func() int {
				catalog.mu.Lock()
				defer catalog.mu.Unlock()
				return catalog.attempts["m2998"]
			}
			for seconds := 0; seconds < 1000 && attempts() < 8; seconds++ {
				time.Sleep(time.Second)
				synctest.Wait()
			}
			require.Equal(t, 8, attempts())
			time.Sleep(5 * time.Minute)
			synctest.Wait()
			catalog.mu.Lock()
			catalog.keys = append(catalog.keys, "z")
			catalog.mu.Unlock()
			revision.Add(1)
			time.Sleep(30 * time.Second)
			synctest.Wait()
			catalog.mu.Lock()
			processed := catalog.done["z"]
			catalog.mu.Unlock()
			assert.True(t, processed, "new target should be processed within 30 seconds")
		})
		for i, at := range catalog.times["m2998"][1:] {
			delay := min(processing.BackfillFirstRetryDelay<<min(i, 7), processing.BackfillMaxRetryDelay)
			assert.GreaterOrEqual(t, at.Sub(catalog.times["m2998"][i]), delay)
		}
	})
	t.Run("without revision", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			catalog := newBackedOffCatalog(3000)
			backfill := newTestBackfill(catalog, 50, false)
			backfill.IdleDelay = time.Second
			ctx, cancel := context.WithCancel(t.Context())
			boundBackfillLists(t, backfill, cancel)
			done := make(chan error, 1)
			go func() { done <- backfill.Run(ctx) }()
			defer func() {
				cancel()
				assert.ErrorIs(t, <-done, context.Canceled)
			}()
			time.Sleep(12 * time.Minute)
			synctest.Wait()
			catalog.mu.Lock()
			before := catalog.listed
			catalog.mu.Unlock()
			time.Sleep(30 * time.Second)
			synctest.Wait()
			catalog.mu.Lock()
			listed := catalog.listed - before
			catalog.keys = append(catalog.keys, "z")
			catalog.mu.Unlock()
			time.Sleep(30 * time.Second)
			synctest.Wait()
			catalog.mu.Lock()
			processed := catalog.done["z"]
			catalog.mu.Unlock()
			assert.LessOrEqual(t, listed, 150, "deferred pages should be paced")
			assert.True(t, processed, "new work should still be reached promptly")
		})
	})
}

// newBackedOffCatalog lists n targets that keep failing.
func newBackedOffCatalog(n int) *fakeBackfillCatalog {
	catalog := newFakeBackfillCatalog()
	for i := range n {
		key := fmt.Sprintf("m%04d", i)
		catalog.keys = append(catalog.keys, key)
		catalog.failing[key] = 1000
	}
	return catalog
}

func TestBackfillBusyKeepsListingUntilReleased(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		catalog := newFakeBackfillCatalog()
		var busy atomic.Bool
		busy.Store(true)
		backfill := newTestBackfill(catalog, 1, false)
		backfill.WriteRevision = func() uint64 { return 0 }
		backfill.Busy = busy.Load
		listCount := func() int {
			catalog.mu.Lock()
			defer catalog.mu.Unlock()
			return catalog.listed
		}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- backfill.Run(ctx) }()
		synctest.Wait()
		first := listCount()
		time.Sleep(3 * processing.BackfillMaxIdleDelay)
		synctest.Wait()
		require.Greater(t, listCount(), first, "busy work keeps the lane polling")
		busy.Store(false)
		time.Sleep(processing.BackfillMaxIdleDelay)
		synctest.Wait()
		settled := listCount()
		time.Sleep(3 * processing.BackfillMaxIdleDelay)
		synctest.Wait()
		require.Equal(t, settled, listCount(), "the lane settles once busy work ends")
		cancel()
		require.ErrorIs(t, <-done, context.Canceled)
	})
}

func TestBackfillWriteDuringEmptyListingWakesNextScan(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		catalog := newFakeBackfillCatalog()
		var revision atomic.Uint64
		backfill := newTestBackfill(catalog, 1, false)
		backfill.WriteRevision = revision.Load
		backfill.List = func(ctx context.Context, after string, limit int) ([]string, error) {
			targets, err := catalog.list(ctx, after, limit)
			if revision.Load() == 0 {
				catalog.mu.Lock()
				catalog.keys = append(catalog.keys, "a")
				catalog.mu.Unlock()
				revision.Add(1)
			}
			return targets, err
		}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- backfill.Run(ctx) }()
		time.Sleep(processing.BackfillMaxIdleDelay)
		synctest.Wait()
		cancel()
		require.ErrorIs(t, <-done, context.Canceled)
		assert.True(t, catalog.done["a"], "settling uses the revision before List")
	})
}

func TestBackfillDrainsEveryTargetAcrossPagesAndStops(t *testing.T) {
	t.Parallel()
	// The pause after the partial last page passes on fake time.
	synctest.Test(t, func(t *testing.T) {
		catalog := newFakeBackfillCatalog("a", "b", "c", "d", "e")
		backfill := newTestBackfill(catalog, 2, true)
		gated := 0
		backfill.Mutate = func(_ context.Context, fn func() error) error { gated++; return fn() }

		require.NoError(t, backfill.Run(t.Context()))
		assert.Len(t, catalog.done, 5)
		assert.Equal(t, 5, gated, "every target runs under the gate on its own")
		for _, key := range catalog.keys {
			assert.Equal(t, 1, catalog.attempts[key], key)
		}
	})
}

func TestBackfillQuarantinesFailingTargetsWithoutBlockingOthers(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		catalog := newFakeBackfillCatalog("a", "b", "c")
		catalog.failing["b"] = 1
		var nowMu sync.Mutex
		now := time.Date(2026, time.September, 2, 12, 0, 0, 0, time.UTC)
		backfill := newTestBackfill(catalog, 10, true)
		backfill.Now = func() time.Time {
			nowMu.Lock()
			defer nowMu.Unlock()
			return now
		}

		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- backfill.Run(ctx) }()

		synctest.Wait()
		require.True(t, func() bool {
			catalog.mu.Lock()
			defer catalog.mu.Unlock()
			return catalog.done["a"] && catalog.done["c"] && catalog.attempts["b"] == 1
		}(), "siblings progress while b is quarantined")
		nowMu.Lock()
		now = now.Add(processing.BackfillFirstRetryDelay)
		nowMu.Unlock()
		require.NoError(t, <-done, "the retry of b succeeds and the drain completes")
		assert.True(t, catalog.done["b"])
		assert.Equal(t, 2, catalog.attempts["b"])
	})
}

func TestBackfillRetriesAListingFailure(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		catalog := newFakeBackfillCatalog("a")
		catalog.listErrs = 1
		backfill := newTestBackfill(catalog, 10, true)

		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		require.NoError(t, backfill.Run(ctx))
		assert.True(t, catalog.done["a"])
		assert.GreaterOrEqual(t, catalog.listed, 2)
	})
}

func TestBackfillBoundsOnlyDrainRetries(t *testing.T) {
	t.Parallel()
	for _, testCase := range []struct {
		name    string
		listing bool
		drain   bool
	}{
		{name: "drain listing", listing: true, drain: true},
		{name: "drain processing", drain: true},
		{name: "watch listing", listing: true},
		{name: "watch processing"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				catalog := newFakeBackfillCatalog("a")
				if testCase.listing {
					catalog.listErrs = 100000
				} else {
					catalog.failing["a"] = 100000
				}
				backfill := newTestBackfill(catalog, 1, testCase.drain)
				ctx, cancel := context.WithTimeout(t.Context(), time.Hour)
				defer cancel()
				err := backfill.Run(ctx)
				require.Error(t, err)
				attempts := catalog.attempts["a"]
				if testCase.listing {
					attempts = catalog.listed
				}
				if !testCase.drain {
					require.ErrorIs(t, err, context.DeadlineExceeded)
					require.Greater(t, attempts, 3)
					return
				}
				require.NotErrorIs(t, err, context.DeadlineExceeded,
					"one-shot work must return its failure without depending on cancellation")
				require.Equal(t, 3, attempts)
			})
		})
	}
}

func TestBackfillKeepsWatchingWhenNotDraining(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		catalog := newFakeBackfillCatalog("a")
		backfill := newTestBackfill(catalog, 10, false)
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- backfill.Run(ctx) }()
		synctest.Wait()
		time.Sleep(processing.BackfillBatchPause + backfill.IdleDelay)
		synctest.Wait()
		require.True(t, func() bool {
			catalog.mu.Lock()
			defer catalog.mu.Unlock()
			return catalog.done["a"] && catalog.listed >= 3
		}(), "an empty scan is followed by another scan")
		cancel()
		require.ErrorIs(t, <-done, context.Canceled)
	})
}

func TestBackfillRejectsIncompleteConfiguration(t *testing.T) {
	t.Parallel()
	backfill := &processing.Backfill[string]{Page: 1, IdleDelay: time.Millisecond}
	require.Error(t, backfill.Run(t.Context()))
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

func TestControlledBackfillRetriesFailedTarget(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		catalog := newFakeBackfillCatalog("a", "b")
		catalog.failing["a"] = 1
		backfill := newTestBackfill(catalog, 2, true)
		backfill.Control = func(context.Context) (store.LaneControl, error) { return store.LaneControl{Concurrency: 2}, nil }
		require.NoError(t, backfill.Run(t.Context()))
		require.Equal(t, 2, catalog.attempts["a"])
		require.Equal(t, 1, catalog.attempts["b"])
	})
}

func TestControlledBackfillRelistsPageAfterControlFailure(t *testing.T) {
	t.Parallel()
	t.Run("relist order", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			catalog := newFakeBackfillCatalog("a", "b", "c", "d")
			backfill := newTestBackfill(catalog, 2, true)
			var order []string
			process := backfill.Process
			backfill.Process = func(ctx context.Context, key string) error {
				order = append(order, key)
				return process(ctx, key)
			}
			var calls atomic.Int32
			backfill.Control = func(context.Context) (store.LaneControl, error) {
				if calls.Add(1) == 2 {
					return store.LaneControl{}, errors.New("read failed")
				}
				return store.LaneControl{Concurrency: 1}, nil
			}
			require.NoError(t, backfill.Run(t.Context()))
			require.Equal(t, []string{"a", "b", "c", "d"}, order)
		})
	})
	t.Run("backoff duration", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			catalog := newFakeBackfillCatalog("a")
			catalog.failing["a"] = 1
			backfill := newTestBackfill(catalog, 2, false)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var calls atomic.Int32
			backfill.Control = func(context.Context) (store.LaneControl, error) {
				switch n := calls.Add(1); {
				case n == 1:
					return store.LaneControl{Concurrency: 1}, nil
				case n > 10:
					cancel()
				}
				return store.LaneControl{}, errors.New("read failed")
			}
			started := time.Now()
			require.ErrorIs(t, backfill.Run(ctx), context.Canceled)
			require.GreaterOrEqual(t, time.Since(started), 9*processing.BackfillListRetryDelay,
				"each control failure waits before relisting, even with an overdue retry")
		})
	})
}
