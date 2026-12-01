package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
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

func TestIdleWatchStopsDaemonAfterQuietTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tracker := api.NewActivityTracker()
		var stops atomic.Int64
		done := make(chan struct{})
		go func() {
			defer close(done)
			idleWatch(t.Context(), tracker, 30*time.Minute, slog.New(slog.DiscardHandler), noPendingLocalText, func() time.Duration { return 24 * time.Hour }, func() { stops.Add(1) })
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
			idleWatch(t.Context(), tracker, 30*time.Minute, slog.New(slog.DiscardHandler), noPendingLocalText, func() time.Duration { return 24 * time.Hour }, func() { stops.Add(1) })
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

func TestIdleWatchOutlastsMailboxImport(t *testing.T) {
	testIdleWatchMailboxImport(t, 5*time.Minute)
}

func TestIdleWatchWaitsAfterShortMailboxImport(t *testing.T) {
	testIdleWatchMailboxImport(t, 54*time.Second)
}

func testIdleWatchMailboxImport(t *testing.T, duration time.Duration) {
	t.Helper()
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
		raw := []byte("From sender@example.org Sat Jan  1 00:00:00 2022\nSubject: First\n\nBody\n\nFrom sender@example.org Sat Jan  1 00:00:01 2022\nSubject: Second\n\nBody\n")
		hash := sha256.Sum256(raw)
		container := store.MailboxContainerRequest{ID: "source", Owner: "owner", SHA256: hex.EncodeToString(hash[:]), Size: int64(len(raw)), Format: "mbox"}
		_, err = catalog.BeginMailboxContainer(t.Context(), container)
		require.NoError(t, err)
		require.NoError(t, service.UploadChunk(t.Context(), container.Owner, container.ID, 0, container.SHA256, container.Size, bytes.NewReader(raw)))
		_, err = service.Seal(t.Context(), container.Owner, container.ID)
		require.NoError(t, err)
		request := store.MailboxJobRequest{ID: "job", ContainerID: container.ID, ContainerSHA256: container.SHA256, Settings: store.MailboxSettings{DestinationID: catalog.RootID()}}
		_, err = catalog.BeginMailboxJob(t.Context(), container.Owner, request)
		require.NoError(t, err)
		release, held := make(chan struct{}), make(chan struct{})
		var writes atomic.Int64
		service.Mutate = func(ctx context.Context, fn func() error) error {
			if writes.Add(1) == 1 {
				return fn()
			}
			if writes.Load() == 2 {
				close(held)
			}
			select {
			case <-release:
				return fn()
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		logger := slog.New(slog.DiscardHandler)
		supervisor := jobs.New(t.Context(), logger)
		defer supervisor.Shutdown(context.WithoutCancel(t.Context()))
		require.NoError(t, supervisor.StartWorker("import:mailbox", service.RunWorker))
		<-held
		tracker := api.NewActivityTracker()
		var stops atomic.Int64
		done := make(chan struct{})
		go func() {
			defer close(done)
			idleWatch(t.Context(), tracker, time.Minute, logger, noPendingLocalText, supervisor.WorkIdleFor, func() { stops.Add(1) })
		}()
		time.Sleep(duration)
		synctest.Wait()
		require.Zero(t, stops.Load())
		close(release)
		synctest.Wait()
		job, err := catalog.MailboxJob(t.Context(), container.Owner, request.ID)
		require.NoError(t, err)
		require.Equal(t, "complete", job.State)
		time.Sleep(time.Minute - time.Nanosecond)
		synctest.Wait()
		require.Zero(t, stops.Load())
		time.Sleep(12*time.Second + time.Nanosecond)
		<-done
		require.Equal(t, int64(1), stops.Load())
	})
}

func TestIdleWatchIgnoresPausedJobsAndTracksRetries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logger := slog.New(slog.DiscardHandler)
		supervisor := jobs.New(t.Context(), logger)
		defer supervisor.Shutdown(context.WithoutCancel(t.Context()))
		require.NoError(t, supervisor.Start("paused", func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }))
		stopRetry := make(chan struct{})
		require.NoError(t, supervisor.Start("retry", func(ctx context.Context) error {
			for {
				jobs.ReportBusy(ctx, true)
				jobs.ReportBusy(ctx, false)
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-stopRetry:
					return nil
				case <-time.After(30 * time.Second):
				}
			}
		}))
		var stops atomic.Int64
		done := make(chan struct{})
		go func() {
			defer close(done)
			idleWatch(t.Context(), api.NewActivityTracker(), time.Minute, logger, noPendingLocalText, supervisor.WorkIdleFor, func() { stops.Add(1) })
		}()
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		require.Zero(t, stops.Load())
		close(stopRetry)
		synctest.Wait()
		time.Sleep(72 * time.Second)
		<-done
		require.Equal(t, int64(1), stops.Load())
	})
}

func TestIdleWatchShortJobBetweenPolls(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logger := slog.New(slog.DiscardHandler)
		supervisor := jobs.New(t.Context(), logger)
		defer supervisor.Shutdown(context.WithoutCancel(t.Context()))
		tracker := api.NewActivityTracker()
		var stops atomic.Int64
		go idleWatch(t.Context(), tracker, time.Minute, logger, noPendingLocalText, supervisor.WorkIdleFor, func() { stops.Add(1) })
		time.Sleep(55 * time.Second)
		require.NoError(t, supervisor.Start("short", func(ctx context.Context) error {
			jobs.ReportBusy(ctx, true)
			jobs.ReportBusy(ctx, false)
			return nil
		}))
		synctest.Wait()
		time.Sleep(59*time.Second + time.Nanosecond)
		synctest.Wait()
		require.Zero(t, stops.Load())
		time.Sleep(7 * time.Second)
		synctest.Wait()
		require.Equal(t, int64(1), stops.Load())
	})
}
