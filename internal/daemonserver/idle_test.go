package daemonserver

import (
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/jobs"
	"go.kenn.io/docbank/internal/productionstore"
	"go.kenn.io/docbank/internal/store"
)

func noPendingLocalText(context.Context) (bool, error) { return false, nil }

func TestPendingMailboxJobsRequiresRunningWorker(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		catalog, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "docbank.db"))
		require.NoError(t, err)
		defer func() { require.NoError(t, catalog.Close()) }()
		container := productionstore.MailboxContainerRequest{ID: "source", Owner: "owner", SHA256: strings.Repeat("a", 64), Size: 3, Format: "mbox"}
		_, err = catalog.BeginMailboxContainer(t.Context(), container)
		require.NoError(t, err)
		require.NoError(t, catalog.RecordRenditionBlob(t.Context(), container.SHA256, 3, corestore.BlobPhysical{Encoding: "raw", StoredBytes: 3, PackEligible: true, Created: true}))
		require.NoError(t, catalog.PutMailboxChunk(t.Context(), container.Owner, container.ID, productionstore.MailboxChunk{Index: 0, SHA256: container.SHA256, Size: 3}))
		_, err = catalog.SealMailboxContainer(t.Context(), container.Owner, container.ID, container.SHA256, 3)
		require.NoError(t, err)
		_, err = catalog.BeginMailboxJob(t.Context(), container.Owner, productionstore.MailboxJobRequest{ID: "job", ContainerID: container.ID, ContainerSHA256: container.SHA256, Settings: productionstore.MailboxSettings{DestinationID: catalog.RootID()}})
		require.NoError(t, err)
		s := jobs.New(t.Context(), slog.New(slog.DiscardHandler))
		defer func() { require.NoError(t, s.Shutdown(context.WithoutCancel(t.Context()))) }()
		fail := make(chan struct{})
		for _, name := range []string{"import:mailbox:1", "import:mailbox:2"} {
			require.NoError(t, s.StartWorker(name, func(ctx context.Context) error {
				select {
				case <-fail:
					return errors.New("worker failed")
				case <-ctx.Done():
					return ctx.Err()
				}
			}))
		}
		pending, err := pendingMailboxJobs(t.Context(), s, catalog)
		require.NoError(t, err)
		require.True(t, pending)
		close(fail)
		synctest.Wait()
		pending, err = pendingMailboxJobs(t.Context(), s, catalog)
		require.NoError(t, err)
		require.False(t, pending)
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
