//go:build unix

package ingest

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/jobs"
	"go.kenn.io/docbank/internal/store"
)

func TestWatchSourcePresenceSymlinkEvidence(t *testing.T) {
	for _, ancestor := range []bool{false, true} {
		ing := newTestIngester(t)
		source := writeTree(t, map[string]string{"sub/draft.md": "first"})
		cfg := config.WatchConfig{Name: "notes", Source: source, Destination: "/archive", CaptureOnChange: true, ScanInterval: config.Duration(time.Second)}
		w, err := NewWatcher(ing, t.TempDir(), cfg, runTestMutation, slog.New(slog.DiscardHandler))
		require.NoError(t, err)
		require.NoError(t, w.scan(t.Context(), openWatcherRoot(t, w)))
		ref := "sub/draft.md"
		if ancestor {
			ref = "sub"
		}
		require.NoError(t, os.RemoveAll(filepath.Join(source, filepath.FromSlash(ref))))
		require.NoError(t, os.Symlink(t.TempDir(), filepath.Join(source, filepath.FromSlash(ref))))
		w, err = NewWatcher(ing, t.TempDir(), cfg, runTestMutation, slog.New(slog.DiscardHandler))
		require.NoError(t, err)
		require.NoError(t, w.scan(t.Context(), openWatcherRoot(t, w)))
		fence, err := ing.Store.ResolveProcessingSourceFence(t.Context(), store.ProcessingSourceFenceRequest{Filters: &store.SearchOptions{SourcePresent: true}})
		require.NoError(t, err)
		want := 0
		if ancestor {
			want = 1
		}
		require.Len(t, fence.ContentVersionIDs, want, "a symlinked parent is unlisted; a symlink leaf is absent")
	}
}

func TestWatchDigestReopenDenied(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read mode-000 files")
	}
	synctest.Test(t, func(t *testing.T) {
		watcher, root, _, source, _ := watcherFinalPair(t)
		path := filepath.Join(source, "a.md")
		state, err := (watchSource{root: root, ref: "a.md"}).observe(true)
		require.NoError(t, err)
		require.NoError(t, os.Chmod(path, 0))
		t.Cleanup(func() { require.NoError(t, os.Chmod(path, 0o600)) })
		s := jobs.New(t.Context(), slog.New(slog.DiscardHandler))
		require.NoError(t, s.Start("watch:access", func(ctx context.Context) error {
			return watcher.processObservation(ctx, watchSource{root: root, ref: "a.md"}, state, time.Now(), map[string]struct{}{}, watchScanHints{Dirty: map[string]struct{}{"a.md": {}}})
		}))
		synctest.Wait()
		job := s.Snapshot()[0]
		require.Equal(t, jobs.StatusFailed, job.Status)
		require.Contains(t, job.Error, watchAccessHint)
		require.Equal(t, `File "a.md" within the watched folder needs access. `+watchAccessHint, job.ErrorSummary)
		require.NoError(t, s.Shutdown(t.Context()))
	})
}

func TestWatchDigestReopenRetryableDenial(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can traverse mode-000 directories")
	}
	synctest.Test(t, func(t *testing.T) {
		parent := t.TempDir()
		source := filepath.Join(parent, "source")
		require.NoError(t, os.Mkdir(source, 0o700))
		path := filepath.Join(source, "a.md")
		require.NoError(t, os.WriteFile(path, []byte("first"), 0o600))
		watcher, err := NewWatcher(newTestIngester(t), t.TempDir(), config.WatchConfig{Name: "notes", Source: source, Destination: "/archive", CaptureOnChange: true}, runTestMutation, slog.New(slog.DiscardHandler))
		require.NoError(t, err)
		root := openWatcherRoot(t, watcher)
		require.NoError(t, watcher.scan(t.Context(), root))
		require.NoError(t, os.WriteFile(path, []byte("changed content"), 0o600))
		t.Cleanup(func() { require.NoError(t, os.Chmod(parent, 0o700)) })
		watcher.observeFile = func(file watchSource, withChange bool) (watchFileState, error) {
			state, err := file.observe(withChange)
			if err == nil {
				require.NoError(t, os.Chmod(parent, 0))
			}
			return state, err
		}
		step, _ := stepWatcherFinalRunner(t, watcher, root)
		snapshot := step()
		require.Equal(t, watchAccessHint, snapshot.ErrorSummary)
		require.NoError(t, os.Chmod(parent, 0o700))
		watcher.observeFile = nil
		snapshot = step()
		require.Empty(t, snapshot.ErrorSummary)
	})
}

type chmodAtEOF struct {
	reader io.Reader
	path   string
}

func (r chmodAtEOF) Read(p []byte) (int, error) {
	n, err := r.reader.Read(p)
	if err == io.EOF {
		if chmodErr := os.Chmod(r.path, 0); chmodErr != nil {
			return n, chmodErr
		}
	}
	return n, err
}

func TestWatchUnreadableFileNamesResource(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read mode-000 files")
	}
	synctest.Test(t, func(t *testing.T) {
		source := writeTree(t, map[string]string{"sub/private.txt": "content"})
		file := filepath.Join(source, "sub", "private.txt")
		require.NoError(t, os.Chmod(file, 0))
		t.Cleanup(func() { require.NoError(t, os.Chmod(file, 0o600)) })
		watcher, err := NewWatcher(newTestIngester(t), t.TempDir(), config.WatchConfig{Name: "access", Source: source, Destination: "/archive", CaptureOnChange: true}, runTestMutation, slog.New(slog.DiscardHandler))
		require.NoError(t, err)
		s := jobs.New(t.Context(), slog.New(slog.DiscardHandler))
		require.NoError(t, s.Start("watch:access", watcher.Run))
		synctest.Wait()
		job := s.Snapshot()[0]
		require.Equal(t, jobs.StatusFailed, job.Status)
		require.Contains(t, job.ErrorSummary, "sub/private.txt")
		require.Contains(t, job.ErrorSummary, watchAccessHint)
		require.NoError(t, s.Shutdown(t.Context()))
	})
}

func TestWatchVaultWriteDeniedAfterSourceRead(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can write mode-000 directories")
	}
	synctest.Test(t, func(t *testing.T) {
		fixture := newTestIngesterFixture(t, blob.Options{})
		source := writeTree(t, map[string]string{"new.md": "new content"})
		watcher, err := NewWatcher(fixture.Ingester, t.TempDir(), config.WatchConfig{Name: "access", Source: source, Destination: "/archive", CaptureOnChange: true}, runTestMutation, slog.New(slog.DiscardHandler))
		require.NoError(t, err)
		sourceReaderHook = func(r io.Reader) io.Reader { return chmodAtEOF{reader: r, path: fixture.staging} }
		t.Cleanup(func() { sourceReaderHook = nil; require.NoError(t, os.Chmod(fixture.staging, 0o700)) })
		s := jobs.New(t.Context(), slog.New(slog.DiscardHandler))
		require.NoError(t, s.Start("watch:access", watcher.Run))
		synctest.Wait()
		job := s.Snapshot()[0]
		require.Equal(t, jobs.StatusFailed, job.Status)
		require.Contains(t, job.Error, "permission denied")
		require.NotContains(t, job.Error, watchAccessHint)
		require.Empty(t, job.ErrorSummary)
		require.NoError(t, s.Shutdown(t.Context()))
	})
}

func TestFolderScannerAccessDenialHasNoWatchGuidance(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read mode-000 directories")
	}
	synctest.Test(t, func(t *testing.T) {
		source := t.TempDir()
		scanner, err := NewFolderScanner(config.WatchConfig{Name: "folder", Source: source, Destination: "/archive", SettleTime: config.Duration(time.Second), ScanInterval: config.Duration(time.Second)}, func(context.Context, FolderFile) error { return nil }, failOnReject(t))
		require.NoError(t, err)
		require.NoError(t, os.Chmod(source, 0))
		t.Cleanup(func() { require.NoError(t, os.Chmod(source, 0o700)) })
		s := jobs.New(t.Context(), slog.New(slog.DiscardHandler))
		require.NoError(t, s.Start("folder:scan", func(ctx context.Context) error { return scanner.ScanOnce(ctx, 1) }))
		synctest.Wait()
		job := s.Snapshot()[0]
		require.Equal(t, jobs.StatusFailed, job.Status)
		require.Contains(t, job.Error, "permission denied")
		require.NotContains(t, job.Error, watchAccessHint)
		require.Empty(t, job.ErrorSummary)
		require.False(t, job.Checking)
		require.NoError(t, s.Shutdown(t.Context()))
	})
}

func TestWatcherDoesNotFollowSwappedDirectoryAncestor(t *testing.T) {
	ing := newTestIngester(t)
	source := writeTree(t, map[string]string{"sub/inside.txt": "inside"})
	outside := writeTree(t, map[string]string{"outside.txt": "outside"})
	watcher, err := NewWatcher(ing, t.TempDir(), config.WatchConfig{
		Name: "confined", Source: source, Destination: "/inbox",
		SettleTime: config.Duration(time.Second), ScanInterval: config.Duration(time.Second),
	}, runTestMutation, slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	root := openWatcherRoot(t, watcher)
	t0 := time.Now()
	require.NoError(t, scanWatcherAt(t.Context(), watcher, root, t0))
	require.Len(t, watcher.observations, 1)

	swapped := false
	watcher.beforeDescend = func(rel string) {
		if swapped || rel != "sub" {
			return
		}
		swapped = true
		require.NoError(t, os.Rename(
			filepath.Join(source, "sub"), filepath.Join(source, "detached"),
		))
		require.NoError(t, os.Symlink(outside, filepath.Join(source, "sub")))
	}
	require.NoError(t, scanWatcherAt(t.Context(), watcher, root, t0.Add(time.Second)))
	assert.True(t, swapped)
	assert.Empty(t, watcher.observations)
	_, err = ing.Store.NodeByPath(t.Context(), "/inbox/outside.txt")
	require.ErrorIs(t, err, store.ErrNotFound)
}

func TestWatcherAliasCheckPrunesUnreadableExcludedDirectory(t *testing.T) {
	source := t.TempDir()
	excluded := filepath.Join(source, "private")
	require.NoError(t, os.Mkdir(excluded, 0o700))
	require.NoError(t, os.Chmod(excluded, 0))
	t.Cleanup(func() { require.NoError(t, os.Chmod(excluded, 0o700)) })

	f, err := os.Open(excluded)
	if err == nil {
		_, err = f.ReadDir(-1)
		require.NoError(t, f.Close())
	}
	if err == nil {
		t.Skip("test account can read mode-000 directories")
	}

	watcher, err := NewWatcher(newTestIngester(t), t.TempDir(), config.WatchConfig{
		Name: "excluded-private", Source: source, Destination: "/inbox",
		SettleTime: config.Duration(time.Second), ScanInterval: config.Duration(time.Second),
		Exclude: []string{"private"},
	}, runTestMutation, slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	root, err := watcher.openRoot(t.Context())
	require.NoError(t, err)
	require.NoError(t, root.Close())
}

func TestWatcherFolderAccessRefusal(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read mode-000 directories")
	}
	for _, scenario := range []string{"source at startup", "source after startup", "subfolder after startup", "vault"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				source, vault := writeTree(t, map[string]string{"file.txt": "content"}), t.TempDir()
				watcher, err := NewWatcher(newTestIngester(t), vault, config.WatchConfig{
					Name: "access", Source: source, Destination: "/archive", ScanInterval: config.Duration(time.Second),
				}, runTestMutation, slog.New(slog.DiscardHandler))
				require.NoError(t, err)
				blocked := source
				switch scenario {
				case "vault":
					blocked = vault
				case "subfolder after startup":
					blocked = filepath.Join(source, "private")
					require.NoError(t, os.Mkdir(blocked, 0o700))
				}
				t.Cleanup(func() { require.NoError(t, os.Chmod(blocked, 0o700)) })
				if scenario != "source after startup" && scenario != "subfolder after startup" {
					require.NoError(t, os.Chmod(blocked, 0))
				}
				s := jobs.New(t.Context(), slog.New(slog.DiscardHandler))
				require.NoError(t, s.Start("watch:access", watcher.Run))
				synctest.Wait()
				if scenario == "source after startup" || scenario == "subfolder after startup" {
					require.Equal(t, jobs.StatusRunning, s.Snapshot()[0].Status)
					require.NoError(t, os.Chmod(blocked, 0))
					time.Sleep(2 * time.Second)
					synctest.Wait()
				}
				job := s.Snapshot()[0]
				assert.Equal(t, jobs.StatusFailed, job.Status)
				assert.Contains(t, job.Error, "permission denied")
				if scenario == "vault" {
					assert.Empty(t, job.ErrorSummary)
					assert.NotContains(t, job.Error, watchAccessHint)
				} else {
					assert.Equal(t, watchAccessHint, job.ErrorSummary)
					assert.Contains(t, job.Error, watchAccessHint)
					assert.NotContains(t, job.Error, "watch source access denied")
					assert.NotContains(t, job.Error, "\n")
				}
				require.NoError(t, s.Shutdown(context.WithoutCancel(t.Context())))
			})
		})
	}
}
