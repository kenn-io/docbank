package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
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

func TestIdleWatchKeepsQueuedMailboxUntilClaimed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		root := t.TempDir()
		catalog, err := store.Open(t.Context(), filepath.Join(root, "docbank.db"))
		require.NoError(t, err)
		defer func() { assert.NoError(t, catalog.Close()) }()
		blobs, err := blob.New(store.NewPackCatalog(catalog), filepath.Join(root, "blobs"))
		require.NoError(t, err)
		defer func() { assert.NoError(t, blobs.Close()) }()
		service := &mailbox.Service{Store: catalog, Blobs: blobs, Spool: root}
		raw := []byte("From sender@example.org Sat Jan  1 00:00:00 2022\nSubject: First\n\nBody\n")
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
		logger := slog.New(slog.DiscardHandler)
		_, err = catalog.ClaimMailboxJob(t.Context())
		require.NoError(t, err)
		orphaned := jobs.New(t.Context(), logger)
		require.NoError(t, orphaned.StartWorker("import:mailbox:1", func(context.Context) error { return errors.New("worker failed") }))
		require.NoError(t, orphaned.StartWorker("import:mailbox:2", func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }))
		synctest.Wait()
		var orphanStops atomic.Int64
		go idleWatch(t.Context(), api.NewActivityTracker(), 50*time.Millisecond, logger, func(ctx context.Context) (bool, error) {
			return pendingMailboxJobs(ctx, orphaned, catalog)
		}, orphaned.WorkIdleFor, func() { orphanStops.Add(1) })
		time.Sleep(50 * time.Millisecond)
		synctest.Wait()
		require.Equal(t, int64(1), orphanStops.Load(), "an abandoned claim cannot keep the daemon running")
		require.NoError(t, orphaned.Shutdown(t.Context()))
		require.NoError(t, catalog.ResetMailboxClaims(t.Context()))
		failed := jobs.New(t.Context(), logger)
		for _, name := range []string{"import:mailbox:1", "import:mailbox:2"} {
			require.NoError(t, failed.StartWorker(name, func(context.Context) error { return errors.New("worker failed") }))
		}
		synctest.Wait()
		pending, err := pendingMailboxJobs(t.Context(), failed, catalog)
		require.NoError(t, err)
		require.False(t, pending, "queued jobs cannot run after both workers fail")
		var failedStops atomic.Int64
		go idleWatch(t.Context(), api.NewActivityTracker(), 50*time.Millisecond, logger, func(ctx context.Context) (bool, error) {
			return pendingMailboxJobs(ctx, failed, catalog)
		}, failed.WorkIdleFor, func() { failedStops.Add(1) })
		time.Sleep(50 * time.Millisecond)
		synctest.Wait()
		require.Equal(t, int64(1), failedStops.Load())
		require.NoError(t, failed.Shutdown(t.Context()))
		s := jobs.New(t.Context(), logger)
		defer func() { assert.NoError(t, s.Shutdown(context.WithoutCancel(t.Context()))) }()
		release := make(chan struct{})
		claimed, finishClaim := make(chan struct{}), make(chan struct{})
		var mutations atomic.Int64
		service.Mutate = func(ctx context.Context, fn func() error) error {
			err := fn()
			if mutations.Add(1) == 1 {
				close(claimed)
				select {
				case <-finishClaim:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			return err
		}
		require.NoError(t, s.StartWorker("import:mailbox:1", func(ctx context.Context) error {
			select {
			case <-release:
				return service.RunWorker(ctx)
			case <-ctx.Done():
				return ctx.Err()
			}
		}))
		var stops atomic.Int64
		go idleWatch(t.Context(), api.NewActivityTracker(), 50*time.Millisecond, logger, func(ctx context.Context) (bool, error) {
			return pendingMailboxJobs(ctx, s, catalog)
		}, s.WorkIdleFor, func() { stops.Add(1) })
		time.Sleep(200 * time.Millisecond)
		synctest.Wait()
		require.Zero(t, stops.Load())
		close(release)
		<-claimed
		time.Sleep(100 * time.Millisecond)
		synctest.Wait()
		require.Zero(t, stops.Load(), "the claim stays active before import work starts")
		close(finishClaim)
		time.Sleep(300 * time.Millisecond)
		synctest.Wait()
		job, err := catalog.MailboxJob(t.Context(), container.Owner, request.ID)
		require.NoError(t, err)
		require.Equal(t, "complete", job.State)
		time.Sleep(200 * time.Millisecond)
		synctest.Wait()
		require.Equal(t, int64(1), stops.Load())
	})
}

func TestIdleWatchWaitsAfterShortJobBetweenPolls(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logger := slog.New(slog.DiscardHandler)
		s := jobs.New(t.Context(), logger)
		defer func() { assert.NoError(t, s.Shutdown(context.WithoutCancel(t.Context()))) }()
		release := make(chan struct{})
		require.NoError(t, s.Start("short", func(ctx context.Context) error {
			<-release
			jobs.ReportBusy(ctx, true)
			jobs.ReportBusy(ctx, false)
			return nil
		}))
		var stops atomic.Int64
		go idleWatch(t.Context(), api.NewActivityTracker(), time.Minute, logger, noPendingLocalText, s.WorkIdleFor, func() { stops.Add(1) })
		time.Sleep(59 * time.Second)
		close(release)
		synctest.Wait()
		time.Sleep(59*time.Second + 999*time.Millisecond)
		synctest.Wait()
		require.Zero(t, stops.Load())
		time.Sleep(7 * time.Second)
		synctest.Wait()
		require.Equal(t, int64(1), stops.Load())
	})
}

func TestIdleWatchIgnoresEmptyRetention(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		catalog, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "docbank.db"))
		require.NoError(t, err)
		defer func() { assert.NoError(t, catalog.Close()) }()
		logger := slog.New(slog.DiscardHandler)
		s := jobs.New(t.Context(), logger)
		defer func() { assert.NoError(t, s.Shutdown(context.WithoutCancel(t.Context()))) }()
		require.NoError(t, startRetentionMaintenance(s, catalog, api.NewOperationGate(), logger))
		var stops atomic.Int64
		go idleWatch(t.Context(), api.NewActivityTracker(), 2*time.Hour, logger, noPendingLocalText, s.WorkIdleFor, func() { stops.Add(1) })
		time.Sleep(2*time.Hour + 12*time.Minute)
		synctest.Wait()
		require.Equal(t, int64(1), stops.Load())
	})
}

func TestIdleWatchIgnoresEmptyMailboxPolls(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		catalog, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "docbank.db"))
		require.NoError(t, err)
		defer func() { assert.NoError(t, catalog.Close()) }()
		logger := slog.New(slog.DiscardHandler)
		s := jobs.New(t.Context(), logger)
		defer func() { assert.NoError(t, s.Shutdown(context.WithoutCancel(t.Context()))) }()
		service := &mailbox.Service{Store: catalog}
		require.NoError(t, s.StartWorker("import:mailbox:1", service.RunWorker))
		var stops atomic.Int64
		go idleWatch(t.Context(), api.NewActivityTracker(), time.Second, logger, noPendingLocalText, s.WorkIdleFor, func() { stops.Add(1) })
		time.Sleep(1100 * time.Millisecond)
		synctest.Wait()
		require.Equal(t, int64(1), stops.Load())
	})
}

func TestMailboxClaimDoesNotShowBusy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		catalog, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "docbank.db"))
		require.NoError(t, err)
		defer func() { assert.NoError(t, catalog.Close()) }()
		s := jobs.New(t.Context(), slog.New(slog.DiscardHandler))
		defer func() { assert.NoError(t, s.Shutdown(context.WithoutCancel(t.Context()))) }()
		started := make(chan struct{})
		service := &mailbox.Service{Store: catalog, Mutate: func(ctx context.Context, fn func() error) error {
			close(started)
			<-ctx.Done()
			return ctx.Err()
		}}
		require.NoError(t, s.StartWorker("import:mailbox:1", service.RunWorker))
		<-started
		require.False(t, s.Snapshot()[0].Busy)
		require.Zero(t, s.WorkIdleFor())
	})
}

func TestIdleWatchSeesWorkStartingDuringPendingCheck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var working atomic.Bool
		var stops atomic.Int64
		go idleWatch(t.Context(), api.NewActivityTracker(), time.Minute, slog.New(slog.DiscardHandler), func(context.Context) (bool, error) {
			working.Store(true)
			return false, nil
		}, func() time.Duration {
			if working.Load() {
				return 0
			}
			return time.Hour
		}, func() { stops.Add(1) })
		time.Sleep(time.Minute)
		synctest.Wait()
		require.True(t, working.Load())
		require.Zero(t, stops.Load())
	})
}

func TestIdleWatchStopsDaemonAfterQuietTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tracker := api.NewActivityTracker()
		var stops atomic.Int64
		done := make(chan struct{})
		go func() {
			defer close(done)
			idleWatch(t.Context(), tracker, 30*time.Minute, slog.New(slog.DiscardHandler), noPendingLocalText, func() time.Duration { return time.Hour }, func() { stops.Add(1) })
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
			idleWatch(t.Context(), tracker, 30*time.Minute, slog.New(slog.DiscardHandler), noPendingLocalText, func() time.Duration { return time.Hour }, func() { stops.Add(1) })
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
func TestIdleWatchWaitsForEmbeddingRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tracker := api.NewActivityTracker()
		var pending atomic.Bool
		pending.Store(true)
		var stops atomic.Int64
		done := make(chan struct{})
		go func() {
			defer close(done)
			idleWatch(t.Context(), tracker, 30*time.Minute, slog.New(slog.DiscardHandler), func(context.Context) (bool, error) { return pending.Load(), nil }, func() time.Duration { return time.Hour }, func() { stops.Add(1) })
		}()
		time.Sleep(time.Hour)
		synctest.Wait()
		require.Zero(t, stops.Load())
		pending.Store(false)
		time.Sleep(30 * time.Minute)
		<-done
		require.Equal(t, int64(1), stops.Load())
	})
}

func TestIdleWatchIgnoresWaitingJobs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logger := slog.New(slog.DiscardHandler)
		s := jobs.New(t.Context(), logger)
		defer func() { assert.NoError(t, s.Shutdown(context.WithoutCancel(t.Context()))) }()
		require.NoError(t, s.Start("paused", func(ctx context.Context) error {
			<-ctx.Done()
			return ctx.Err()
		}))
		require.NoError(t, s.Start("polling", func(ctx context.Context) error {
			for {
				jobs.ReportBusy(ctx, true)
				jobs.ReportIdle(ctx, false)
				if err := jobs.Idle(ctx, 30*time.Second, false); err != nil {
					return err
				}
			}
		}))
		var stops atomic.Int64
		go idleWatch(t.Context(), api.NewActivityTracker(), time.Minute, logger, noPendingLocalText, s.WorkIdleFor, func() { stops.Add(1) })
		time.Sleep(time.Minute)
		synctest.Wait()
		require.Equal(t, int64(1), stops.Load())
	})
}

func TestIdleWatchOutlastsMailboxImport(t *testing.T) {
	now := time.Now()
	const timeout = time.Second
	synctest.Test(t, func(t *testing.T) {
		time.Sleep(time.Until(now))
		root := t.TempDir()
		catalog, err := store.Open(t.Context(), filepath.Join(root, "docbank.db"))
		require.NoError(t, err)
		defer func() { assert.NoError(t, catalog.Close()) }()
		blobs, err := blob.New(store.NewPackCatalog(catalog), filepath.Join(root, "blobs"))
		require.NoError(t, err)
		defer func() { assert.NoError(t, blobs.Close()) }()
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
		release, held := make(chan struct{}), make(chan struct{})
		var writes atomic.Int64
		service.Mutate = func(ctx context.Context, fn func() error) error {
			if writes.Add(1) <= 2 {
				return fn()
			}
			if writes.Load() == 3 {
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
		defer func() { assert.NoError(t, supervisor.Shutdown(context.WithoutCancel(t.Context()))) }()
		require.NoError(t, supervisor.StartWorker("import:mailbox", service.RunWorker))
		_, err = catalog.BeginMailboxJob(t.Context(), container.Owner, request)
		require.NoError(t, err)
		var stops atomic.Int64
		go idleWatch(t.Context(), api.NewActivityTracker(), timeout, logger, noPendingLocalText, supervisor.WorkIdleFor, func() { stops.Add(1) })
		<-held
		time.Sleep(5*timeout + timeout/20)
		synctest.Wait()
		require.Zero(t, stops.Load())
		close(release)
		synctest.Wait()
		job, err := catalog.MailboxJob(t.Context(), container.Owner, request.ID)
		require.NoError(t, err)
		require.Equal(t, "complete", job.State)
		time.Sleep(timeout - time.Nanosecond)
		synctest.Wait()
		require.Zero(t, stops.Load(), "the idle timeout restarts when the import finishes")
		time.Sleep(timeout / 5)
		synctest.Wait()
		require.Equal(t, int64(1), stops.Load())
	})
}
