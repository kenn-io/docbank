package ingest

import (
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/jobs"
)

func TestWatcherReportsCheckingDuringOpenAndScan(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ing := newTestIngester(t)
		source := t.TempDir()
		require.NoError(t, os.Mkdir(filepath.Join(source, "folder"), 0o700))
		watcher, err := NewWatcher(ing, t.TempDir(), config.WatchConfig{
			Name: "access", Source: source, Destination: "/archive",
			ScanInterval: config.Duration(time.Second),
		}, runTestMutation, slog.New(slog.DiscardHandler))
		require.NoError(t, err)
		entered, release := make(chan struct{}), make(chan struct{})
		calls := 0
		watcher.beforeDescend = func(string) {
			calls++
			if calls <= 3 {
				entered <- struct{}{}
				<-release
			}
		}
		s := jobs.New(t.Context(), slog.New(slog.DiscardHandler))
		require.NoError(t, s.Start("watch:access", watcher.Run))
		for range 2 {
			<-entered
			snapshot := s.Snapshot()[0]
			assert.True(t, snapshot.Checking)
			assert.False(t, snapshot.Busy)
			release <- struct{}{}
		}
		synctest.Wait()
		assert.False(t, s.Snapshot()[0].Checking)
		time.Sleep(time.Second)
		<-entered
		assert.False(t, s.Snapshot()[0].Checking, "later scans should not report checking")
		release <- struct{}{}
		require.NoError(t, s.Shutdown(t.Context()))
	})
}
