package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"path/filepath"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/jobs"
	"go.kenn.io/docbank/internal/mailbox"
	"go.kenn.io/docbank/internal/store"
)

func noPendingLocalText(context.Context) (bool, error) { return false, nil }

func TestEmptyRetentionDoesNotResetIdle(t *testing.T) {
	now := time.Now()
	synctest.Test(t, func(t *testing.T) {
		time.Sleep(time.Until(now))
		catalog, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "docbank.db"))
		require.NoError(t, err)
		defer catalog.Close()
		tracker := api.NewActivityTracker()
		logger := slog.New(slog.DiscardHandler)
		supervisor := jobs.NewWithActivity(t.Context(), logger, tracker)
		defer supervisor.Shutdown(context.WithoutCancel(t.Context()))
		require.NoError(t, startRetentionMaintenance(supervisor, catalog, api.NewOperationGate(), logger))
		synctest.Wait()
		time.Sleep(2 * time.Hour)
		synctest.Wait()
		assert.Equal(t, 2*time.Hour, tracker.IdleFor())
	})
}

func TestIdleWatchWaitsForQueuedMailboxImport(t *testing.T) {
	now := time.Now()
	synctest.Test(t, func(t *testing.T) {
		time.Sleep(time.Until(now))
		root := t.TempDir()
		catalog, err := store.Open(t.Context(), filepath.Join(root, "docbank.db"))
		require.NoError(t, err)
		defer catalog.Close()
		blobs, err := blob.New(store.NewPackCatalog(catalog), filepath.Join(root, "blobs"))
		require.NoError(t, err)
		defer blobs.Close()
		service := &mailbox.Service{Store: catalog, Blobs: blobs, Spool: root}
		raw := []byte("From sender@example.org Sat Jan  1 00:00:00 2022\nSubject: Example\n\nBody\n")
		hash := sha256.Sum256(raw)
		container := store.MailboxContainerRequest{ID: "source", Owner: "owner", SHA256: hex.EncodeToString(hash[:]), Size: int64(len(raw)), Format: "mbox"}
		_, err = catalog.BeginMailboxContainer(t.Context(), container)
		require.NoError(t, err)
		require.NoError(t, service.UploadChunk(t.Context(), container.Owner, container.ID, 0, container.SHA256, container.Size, bytes.NewReader(raw)))
		_, err = service.Seal(t.Context(), container.Owner, container.ID)
		require.NoError(t, err)
		tracker := api.NewActivityTracker()
		logger := slog.New(slog.DiscardHandler)
		supervisor := jobs.NewWithActivity(t.Context(), logger, tracker)
		defer supervisor.Shutdown(context.WithoutCancel(t.Context()))
		ready, release := make(chan struct{}), make(chan struct{})
		calls := 0
		service.Mutate = func(ctx context.Context, fn func() error) error {
			calls++
			if calls == 3 {
				close(ready)
				select {
				case <-release:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			return fn()
		}
		require.NoError(t, supervisor.StartWorker("mailbox", service.RunWorker))
		var stops atomic.Int64
		require.NoError(t, supervisor.Start("idle", func(ctx context.Context) error {
			idleWatch(ctx, tracker, 100*time.Millisecond, logger, catalog.PendingMailboxJobs, func() { stops.Add(1) })
			return nil
		}))
		synctest.Wait()
		request := store.MailboxJobRequest{ID: "job", ContainerID: container.ID, ContainerSHA256: container.SHA256, Settings: store.MailboxSettings{DestinationID: catalog.RootID()}}
		_, err = catalog.BeginMailboxJob(t.Context(), container.Owner, request)
		require.NoError(t, err)
		time.Sleep(100 * time.Millisecond)
		synctest.Wait()
		assert.Zero(t, stops.Load())
		time.Sleep(150 * time.Millisecond)
		<-ready
		time.Sleep(time.Second)
		synctest.Wait()
		assert.Zero(t, stops.Load())
		close(release)
		synctest.Wait()
		job, err := catalog.MailboxJob(t.Context(), container.Owner, request.ID)
		require.NoError(t, err)
		require.Equal(t, "complete", job.State)
		time.Sleep(100 * time.Millisecond)
		synctest.Wait()
		assert.Equal(t, int64(1), stops.Load())
	})
}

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
