package main

import (
	"context"
	"fmt"
	"log/slog"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/jobs"
)

func noPendingLocalText(context.Context) (bool, error) { return false, nil }

func TestIdleWatchWaitsForBusyJobs(t *testing.T) {
	for _, busy := range []bool{true, false} {
		t.Run(fmt.Sprintf("busy=%t", busy), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				tracker := api.NewActivityTracker()
				logger := slog.New(slog.DiscardHandler)
				supervisor := jobs.NewWithActivity(t.Context(), logger, tracker)
				defer supervisor.Stop()
				release := make(chan struct{})
				require.NoError(t, supervisor.StartWorker("worker", func(ctx context.Context) error {
					jobs.ReportBusy(ctx, busy)
					<-release
					return nil
				}))
				var stops atomic.Int64
				require.NoError(t, supervisor.Start("daemon.idle-timeout", func(ctx context.Context) error {
					idleWatch(ctx, tracker, 30*time.Minute, logger, noPendingLocalText, func() { stops.Add(1) })
					return nil
				}))
				synctest.Wait()
				if busy {
					time.Sleep(24*time.Hour - time.Nanosecond)
					synctest.Wait()
					assert.Zero(t, stops.Load())
					close(release)
					synctest.Wait()
					time.Sleep(30 * time.Minute)
					synctest.Wait()
					assert.Zero(t, stops.Load())
					time.Sleep(time.Nanosecond)
				} else {
					time.Sleep(30 * time.Minute)
					close(release)
				}
				synctest.Wait()
				assert.Equal(t, int64(1), stops.Load())
			})
		})
	}
}

func TestIdleWatchWaitsAfterShortBusyJob(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tracker := api.NewActivityTracker()
		logger := slog.New(slog.DiscardHandler)
		supervisor := jobs.NewWithActivity(t.Context(), logger, tracker)
		defer supervisor.Stop()
		var stops atomic.Int64
		require.NoError(t, supervisor.Start("daemon.idle-timeout", func(ctx context.Context) error {
			idleWatch(ctx, tracker, 30*time.Minute, logger, noPendingLocalText, func() { stops.Add(1) })
			return nil
		}))
		synctest.Wait()
		time.Sleep(29 * time.Minute)
		release := make(chan struct{})
		require.NoError(t, supervisor.StartWorker("short-job", func(ctx context.Context) error {
			<-release
			return nil
		}))
		time.Sleep(30 * time.Second)
		close(release)
		synctest.Wait()
		time.Sleep(30*time.Minute - time.Nanosecond)
		synctest.Wait()
		assert.Zero(t, stops.Load())
		time.Sleep(30*time.Second + time.Nanosecond)
		synctest.Wait()
		assert.Equal(t, int64(1), stops.Load())
	})
}

func TestIdleWatchStopsDaemonAfterQuietTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tracker := api.NewActivityTracker()
		var stops atomic.Int64
		done := make(chan struct{})
		go func() {
			defer close(done)
			idleWatch(t.Context(), tracker, 30*time.Minute, slog.New(slog.DiscardHandler), noPendingLocalText, func() { stops.Add(1) })
		}()
		time.Sleep(30*time.Minute - time.Nanosecond)
		synctest.Wait()
		assert.Zero(t, stops.Load(), "a daemon quiet for less than idle_timeout keeps running")
		time.Sleep(time.Nanosecond)
		<-done
		assert.Equal(t, int64(1), stops.Load())
	})
}

func TestIdleWatchWaitsWhileActivityIsHeld(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tracker := api.NewActivityTracker()
		tracker.Begin()
		var stops atomic.Int64
		done := make(chan struct{})
		go func() {
			defer close(done)
			idleWatch(t.Context(), tracker, 30*time.Minute, slog.New(slog.DiscardHandler), noPendingLocalText, func() { stops.Add(1) })
		}()
		time.Sleep(24 * time.Hour)
		synctest.Wait()
		assert.Zero(t, stops.Load(), "held activity, such as a backup schedule, keeps the daemon running")

		tracker.End()
		time.Sleep(30*time.Minute - time.Nanosecond)
		synctest.Wait()
		assert.Zero(t, stops.Load(), "the quiet window starts when the activity ends")
		time.Sleep(time.Nanosecond)
		<-done
		require.Equal(t, int64(1), stops.Load())
	})
}
