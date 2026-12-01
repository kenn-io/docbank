package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/jobs"
	"go.kenn.io/docbank/internal/mailbox"
	"go.kenn.io/docbank/internal/processing"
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
			idleWatch(t.Context(), tracker, 30*time.Minute, slog.New(slog.DiscardHandler), noPendingLocalText, func() time.Duration { return time.Duration(1<<63 - 1) }, func() { stops.Add(1) })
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
			idleWatch(t.Context(), tracker, 30*time.Minute, slog.New(slog.DiscardHandler), noPendingLocalText, func() time.Duration { return time.Duration(1<<63 - 1) }, func() { stops.Add(1) })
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

func TestIdleWatchWaitsWhileJobReportsWork(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tracker := api.NewActivityTracker()
		supervisor := jobs.New(t.Context(), slog.New(slog.DiscardHandler))
		release := make(chan struct{})
		require.NoError(t, supervisor.Start("worker", func(ctx context.Context) error {
			jobs.ReportBusy(ctx, true)
			<-release
			return nil
		}))
		var stops atomic.Int64
		done := make(chan struct{})
		go func() {
			defer close(done)
			idleWatch(t.Context(), tracker, 30*time.Minute, slog.New(slog.DiscardHandler), noPendingLocalText, supervisor.WorkIdleFor, func() { stops.Add(1) })
		}()
		time.Sleep(24 * time.Hour)
		synctest.Wait()
		require.Zero(t, stops.Load())
		close(release)
		synctest.Wait()
		time.Sleep(30*time.Minute - time.Nanosecond)
		synctest.Wait()
		require.Zero(t, stops.Load())
		time.Sleep(time.Nanosecond)
		<-done
		require.Equal(t, int64(1), stops.Load())
		require.NoError(t, supervisor.Shutdown(t.Context()))
	})
}

func TestIdleWatchSeesWorkStartingDuringPendingCheck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tracker := api.NewActivityTracker()
		supervisor := jobs.New(t.Context(), slog.New(slog.DiscardHandler))
		defer supervisor.Shutdown(context.WithoutCancel(t.Context()))
		start, started, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
		require.NoError(t, supervisor.Start("worker", func(ctx context.Context) error {
			<-start
			jobs.ReportBusy(ctx, true)
			close(started)
			<-release
			return nil
		}))
		var stops atomic.Int64
		pending := func(context.Context) (bool, error) {
			close(start)
			<-started
			return false, nil
		}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			idleWatch(ctx, tracker, time.Minute, slog.New(slog.DiscardHandler), pending, supervisor.WorkIdleFor, func() { stops.Add(1) })
		}()
		time.Sleep(time.Minute)
		synctest.Wait()
		require.Zero(t, stops.Load())
		cancel()
		<-done
		close(release)
	})
}

func TestIdleWatchWaitsForMailboxImport(t *testing.T) {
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
		request := store.MailboxJobRequest{ID: "job", ContainerID: container.ID, ContainerSHA256: container.SHA256, Settings: store.MailboxSettings{DestinationID: catalog.RootID()}}
		_, err = catalog.BeginMailboxJob(t.Context(), container.Owner, request)
		require.NoError(t, err)
		tracker := api.NewActivityTracker()
		logger := slog.New(slog.DiscardHandler)
		supervisor := jobs.New(t.Context(), logger)
		defer supervisor.Shutdown(context.WithoutCancel(t.Context()))
		gate := api.NewOperationGate()
		release, held := make(chan struct{}), make(chan struct{})
		go func() {
			_ = gate.MaintainContext(t.Context(), func() error { close(held); <-release; return nil })
		}()
		<-held
		pending, err := startMailboxJobs(t.Context(), supervisor, catalog, blobs, root, gate, tracker, logger)
		require.NoError(t, err)
		var stops atomic.Int64
		done := make(chan struct{})
		go func() {
			defer close(done)
			idleWatch(t.Context(), tracker, time.Minute, logger, pending, supervisor.WorkIdleFor, func() { stops.Add(1) })
		}()
		time.Sleep(5 * time.Minute)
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
		time.Sleep(time.Nanosecond)
		<-done
		require.Equal(t, int64(1), stops.Load())
	})
}

func TestIdleWatchIgnoresFailingBackfillRetries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tracker := api.NewActivityTracker()
		logger := slog.New(slog.DiscardHandler)
		supervisor := jobs.New(t.Context(), logger)
		defer supervisor.Shutdown(context.WithoutCancel(t.Context()))
		worker := &processing.Backfill[string]{Name: "test", Page: 1, IdleDelay: time.Second,
			List: func(_ context.Context, after string, _ int) ([]string, error) {
				if after == "" {
					return []string{"item"}, nil
				}
				return nil, nil
			},
			Key:     func(s string) string { return s },
			Process: func(context.Context, string) error { return errors.New("synthetic failure") },
		}
		require.NoError(t, supervisor.StartWorker("backfill", worker.Run))
		var stops atomic.Int64
		done := make(chan struct{})
		go func() {
			defer close(done)
			idleWatch(t.Context(), tracker, 30*time.Minute, logger, noPendingLocalText, supervisor.WorkIdleFor, func() { stops.Add(1) })
		}()
		time.Sleep(33 * time.Minute)
		synctest.Wait()
		require.Equal(t, int64(1), stops.Load())
		require.Equal(t, 33*time.Minute, tracker.IdleFor())
		<-done
	})
}

func TestIdleWatchStopsWhenMailboxWorkersExit(t *testing.T) {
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
		request := store.MailboxJobRequest{ID: "job", ContainerID: container.ID, ContainerSHA256: container.SHA256, Settings: store.MailboxSettings{DestinationID: catalog.RootID()}}
		_, err = catalog.BeginMailboxJob(t.Context(), container.Owner, request)
		require.NoError(t, err)

		tracker := api.NewActivityTracker()
		logger := slog.New(slog.DiscardHandler)
		supervisor := jobs.New(t.Context(), logger)
		defer supervisor.Shutdown(context.WithoutCancel(t.Context()))
		pending, err := startMailboxJobs(t.Context(), supervisor, catalog, blobs, root, api.NewOperationGate(), tracker, logger)
		require.NoError(t, err)
		require.NoError(t, supervisor.Shutdown(t.Context()))
		hasPending, err := pending(t.Context())
		require.NoError(t, err)
		require.False(t, hasPending)
		job, err := catalog.MailboxJob(t.Context(), container.Owner, request.ID)
		require.NoError(t, err)
		require.Equal(t, "queued", job.State)
		var stops atomic.Int64
		done := make(chan struct{})
		go func() {
			defer close(done)
			idleWatch(t.Context(), tracker, time.Minute, logger, pending, supervisor.WorkIdleFor, func() { stops.Add(1) })
		}()
		time.Sleep(time.Minute)
		<-done
		require.Equal(t, int64(1), stops.Load())
	})
}

func TestBackgroundDaemonKeepsMailboxImportAlive(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("DOCBANK_HOME", home)
	t.Setenv(daemonconn.EnvBackgroundDaemon, "1")
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte("[server]\nidle_timeout = \"30m\"\n"), 0o600))
	stop, daemon := startServeReady(t)
	defer stop()
	found := false
	for _, snapshot := range daemon.jobs.Snapshot() {
		if snapshot.Name == "daemon.idle-timeout" && snapshot.Status == jobs.StatusRunning {
			found = true
		}
	}
	require.True(t, found)
	source := writeSourceFile(t, "synthetic.mbox", "From sender@example.org Sat Jan  1 00:00:00 2022\nSubject: Example\n\nBody\n")
	command := newMailboxCommand()
	var out bytes.Buffer
	command.SetOut(&out)
	command.SetErr(io.Discard)
	command.SetArgs([]string{"import", source, "--id", "source"})
	require.NoError(t, command.ExecuteContext(t.Context()))
	var job store.MailboxJob
	require.NoError(t, json.Unmarshal(out.Bytes(), &job))
	settleDaemon(t)
	pending, err := daemon.idlePending(t.Context())
	require.NoError(t, err)
	require.False(t, pending)
	require.False(t, daemon.jobs.Working())
	connection, err := daemonconn.Ensure(t.Context())
	require.NoError(t, err)
	completed, err := connection.MailboxJob(t.Context(), job.ID)
	require.NoError(t, err)
	require.Equal(t, "complete", completed.State)
	found = false
	for _, snapshot := range daemon.jobs.Snapshot() {
		if snapshot.Name == "daemon.idle-timeout" && snapshot.Status == jobs.StatusRunning {
			found = true
		}
	}
	require.True(t, found)
}
