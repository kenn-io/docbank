//go:build unix

package ingest

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/jobs"
	"go.kenn.io/docbank/internal/querystore"
)

func TestWatchSourcePresenceSymlinkEvidence(t *testing.T) {
	for _, ancestor := range []bool{false, true} {
		ing := newTestIngester(t)
		source := writeTree(t, map[string]string{"sub/draft.md": "first"})
		cfg := config.WatchConfig{Name: "notes", Source: source, Destination: "/archive", CaptureOnChange: true, ScanInterval: config.Duration(time.Second)}
		w := mustWatcher(t, ing, t.TempDir(), cfg, runTestMutation, slog.New(slog.DiscardHandler))
		require.NoError(t, w.scan(t.Context(), openWatcherRoot(t, w)))
		ref := "sub/draft.md"
		if ancestor {
			ref = "sub"
		}
		require.NoError(t, os.RemoveAll(filepath.Join(source, filepath.FromSlash(ref))))
		require.NoError(t, os.Symlink(t.TempDir(), filepath.Join(source, filepath.FromSlash(ref))))
		w = mustWatcher(t, ing, t.TempDir(), cfg, runTestMutation, slog.New(slog.DiscardHandler))
		require.NoError(t, w.scan(t.Context(), openWatcherRoot(t, w)))
		fence, err := ing.Store.ResolveProcessingSourceFence(t.Context(), querystore.ProcessingSourceFenceRequest{Filters: &querystore.SearchOptions{SourcePresent: true}})
		require.NoError(t, err)
		want := 0
		if ancestor {
			want = 1
		}
		require.Len(t, fence.ContentVersionIDs, want, "a symlinked parent is unlisted; a symlink leaf is absent")
	}
}

func TestWatcherDoesNotFollowSwappedDirectoryAncestor(t *testing.T) {
	ing := newTestIngester(t)
	source := writeTree(t, map[string]string{"sub/inside.txt": "inside"})
	outside := writeTree(t, map[string]string{"outside.txt": "outside"})
	watcher := mustWatcher(t, ing, t.TempDir(), config.WatchConfig{
		Name: "confined", Source: source, Destination: "/inbox",
		SettleTime: config.Duration(time.Second), ScanInterval: config.Duration(time.Second),
	}, runTestMutation, slog.New(slog.DiscardHandler))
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
	_, err := ing.Store.NodeByPath(t.Context(), "/inbox/outside.txt")
	require.ErrorIs(t, err, corestore.ErrNotFound)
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

	watcher := mustWatcher(t, newTestIngester(t), t.TempDir(), config.WatchConfig{
		Name: "excluded-private", Source: source, Destination: "/inbox",
		SettleTime: config.Duration(time.Second), ScanInterval: config.Duration(time.Second),
		Exclude: []string{"private"},
	}, runTestMutation, slog.New(slog.DiscardHandler))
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
				watcher := mustWatcher(t, newTestIngester(t), vault, config.WatchConfig{
					Name: "access", Source: source, Destination: "/archive", ScanInterval: config.Duration(time.Second),
				}, runTestMutation, slog.New(slog.DiscardHandler))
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
					assert.NotContains(t, job.Error, "\n")
				}
				require.NoError(t, s.Shutdown(context.WithoutCancel(t.Context())))
			})
		})
	}
}

func TestWatcherRetriesUnreadableFile(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read mode-000 files")
	}
	synctest.Test(t, func(t *testing.T) {
		source := writeTree(t, map[string]string{"unreadable.txt": "unreadable", "z.txt": "readable"})
		blocked := filepath.Join(source, "unreadable.txt")
		require.NoError(t, os.Chmod(blocked, 0))
		t.Cleanup(func() { require.NoError(t, os.Chmod(blocked, 0o600)) })
		ing := newTestIngester(t)
		watcher := mustWatcher(t, ing, t.TempDir(), config.WatchConfig{
			Name: "access", Source: source, Destination: "/archive", ScanInterval: config.Duration(time.Second),
		}, runTestMutation, slog.New(slog.DiscardHandler))
		s := jobs.New(t.Context(), slog.New(slog.DiscardHandler))
		require.NoError(t, s.Start("watch:access", watcher.Run))
		synctest.Wait()
		job := s.Snapshot()[0]
		require.Equal(t, jobs.StatusRunning, job.Status)
		require.Contains(t, job.Error, "unreadable.txt")
		require.Equal(t, watchBlockedFilesSummary, job.ErrorSummary)
		mustNodeAt(t, ing.Store, "/archive/z.txt")
		require.NoError(t, os.Chmod(blocked, 0o600))
		time.Sleep(time.Second)
		synctest.Wait()
		require.Empty(t, s.Snapshot()[0].Error)
		mustNodeAt(t, ing.Store, "/archive/unreadable.txt")
		require.NoError(t, s.Shutdown(context.WithoutCancel(t.Context())))
	})
}

func TestWatcherTagHoldSurvivesManyUnreadableFiles(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read mode-000 files")
	}
	synctest.Test(t, func(t *testing.T) {
		files := map[string]string{"readable.txt": "readable"}
		for i := range 40 {
			files[fmt.Sprintf("unreadable-%02d.txt", i)] = "unreadable"
		}
		source := writeTree(t, files)
		for name := range files {
			if name == "readable.txt" {
				continue
			}
			blocked := filepath.Join(source, name)
			require.NoError(t, os.Chmod(blocked, 0))
			t.Cleanup(func() { require.NoError(t, os.Chmod(blocked, 0o600)) })
		}
		watcher := mustWatcher(t, newTestIngester(t), t.TempDir(), config.WatchConfig{
			Name: "access", Source: source, Destination: "/archive", Tags: []string{"receipts"},
			ScanInterval: config.Duration(time.Second),
		}, runTestMutation, slog.New(slog.DiscardHandler))
		s := jobs.New(t.Context(), slog.New(slog.DiscardHandler))
		require.NoError(t, s.Start("watch:access", watcher.Run))
		synctest.Wait()
		require.Contains(t, s.Snapshot()[0].Error, `tag "receipts" is unavailable`)
		require.NoError(t, s.Shutdown(context.WithoutCancel(t.Context())))
	})
}

func TestWatcherInvalidFolderName(t *testing.T) {
	watcher, root, _, source, _ := watcherFinalPair(t)
	dir := filepath.Join(source, "bad\xff")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Skipf("filesystem rejects invalid UTF-8: %v", err)
	}
	for _, name := range []string{"one.md", "two.md"} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(name), 0o600))
	}
	err := watcher.scan(t.Context(), root)
	require.ErrorIs(t, err, errWatchBlocked)
	require.Equal(t, 1, strings.Count(err.Error(), "bad\\xff"))
	require.ErrorContains(t, err, "\"bad\\xff\"")
}

func TestWatcherInvalidFileName(t *testing.T) {
	watcher, root, ing, source, _ := watcherFinalPair(t)
	file := filepath.Join(source, "bad\xff.md")
	if err := os.WriteFile(file, []byte("held"), 0o600); err != nil {
		t.Skipf("filesystem rejects invalid UTF-8: %v", err)
	}
	require.NoError(t, os.WriteFile(filepath.Join(source, "later.md"), []byte("later"), 0o600))
	err := watcher.scan(t.Context(), root)
	require.ErrorIs(t, err, errWatchBlocked)
	require.ErrorContains(t, err, `bad\xff.md`)
	mustNodeAt(t, ing.Store, "/archive/later.md")
	require.NoError(t, os.Rename(file, filepath.Join(source, "fixed.md")))
	require.NoError(t, watcher.scan(t.Context(), root))
	mustNodeAt(t, ing.Store, "/archive/fixed.md")
}

func TestWatcherRetriesFileDeniedAtImport(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read mode-000 files")
	}
	watcher, root, ing, source, _ := watcherFinalPair(t)
	blocked := filepath.Join(source, "blocked.md")
	require.NoError(t, os.WriteFile(blocked, []byte("held"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(source, "later.md"), []byte("later"), 0o600))
	watcher.observeFile = func(file watchSource, withChange bool) (watchFileState, error) {
		state, err := file.observe(withChange)
		if file.ref == "blocked.md" {
			require.NoError(t, err)
			require.NoError(t, os.Chmod(blocked, 0))
		}
		return state, err
	}
	require.ErrorContains(t, watcher.scan(t.Context(), root), `can't open the file "blocked.md"`)
	mustNodeAt(t, ing.Store, "/archive/later.md")
	_, err := ing.Store.NodeByPath(t.Context(), "/archive/blocked.md")
	require.ErrorIs(t, err, corestore.ErrNotFound)

	watcher.observeFile = nil
	require.NoError(t, os.Chmod(blocked, 0o600))
	require.NoError(t, watcher.scan(t.Context(), root))
	mustNodeAt(t, ing.Store, "/archive/blocked.md")
}

func TestWatcherFileAccessLostAfterObservation(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read mode-000 files")
	}
	synctest.Test(t, func(t *testing.T) {
		source := writeTree(t, map[string]string{"first.txt": "first", "second.txt": "second"})
		blocked := filepath.Join(source, "second.txt")
		t.Cleanup(func() { require.NoError(t, os.Chmod(blocked, 0o600)) })
		watcher := mustWatcher(t, newTestIngester(t), t.TempDir(), config.WatchConfig{
			Name: "access", Source: source, Destination: "/archive", SettleTime: config.Duration(time.Second), ScanInterval: config.Duration(time.Second),
		}, runTestMutation, slog.New(slog.DiscardHandler))
		watcher.AfterImport = func(_ context.Context, node corestore.Node) error {
			return os.Chmod(blocked, 0)
		}
		s := jobs.New(t.Context(), slog.New(slog.DiscardHandler))
		require.NoError(t, s.Start("watch:access", watcher.Run))
		synctest.Wait()
		require.Len(t, watcher.observations, 2)
		time.Sleep(2 * time.Second)
		synctest.Wait()
		job := s.Snapshot()[0]
		require.Equal(t, jobs.StatusRunning, job.Status)
		require.Contains(t, job.Error, "second.txt")
		require.Equal(t, watchBlockedFilesSummary, job.ErrorSummary)
		require.NoError(t, s.Shutdown(context.WithoutCancel(t.Context())))
	})
}

func TestWatcherHeldFolderRefusalFailsAfterAdmissionDrains(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read mode-000 directories")
	}
	synctest.Test(t, func(t *testing.T) {
		source := writeTree(t, map[string]string{"file.txt": "content"})
		watcher := mustWatcher(t, newTestIngester(t), t.TempDir(), config.WatchConfig{
			Name: "access", Source: source, Destination: "/archive", ScanInterval: config.Duration(time.Second),
		}, runTestMutation, slog.New(slog.DiscardHandler))
		fail := true
		watcher.AfterImport = func(context.Context, corestore.Node) error {
			if fail {
				return errors.New("queue unavailable")
			}
			return nil
		}
		s := jobs.New(t.Context(), slog.New(slog.DiscardHandler))
		require.NoError(t, s.StartWorker("watch:access", watcher.Run))
		synctest.Wait()
		require.NotEmpty(t, s.PendingRetries())
		require.NoError(t, os.Chmod(source, 0))
		t.Cleanup(func() { _ = os.Chmod(source, 0o700) })
		time.Sleep(5 * time.Second)
		synctest.Wait()
		job := s.Snapshot()[0]
		require.Equal(t, jobs.StatusRunning, job.Status)
		require.Equal(t, watchAccessHint+" "+admissionSummary, job.ErrorSummary)
		require.Contains(t, job.Error, "queue unavailable")
		fail = false
		time.Sleep(10 * time.Second)
		synctest.Wait()
		job = s.Snapshot()[0]
		require.Equal(t, jobs.StatusFailed, job.Status)
		require.Equal(t, watchAccessHint, job.ErrorSummary)
		require.Contains(t, job.Error, watchAccessHint)
		require.NoError(t, s.Shutdown(t.Context()))
	})
}

func TestWatchRenameDeniedAtRecheck(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read mode-000 files")
	}
	for _, stage := range []string{"before rebind", "inside mutation"} {
		t.Run(stage, func(t *testing.T) {
			watcher, root, _, source, _ := promptRenameFixture(t, runTestMutation)
			file := filepath.Join(source, "notes", "final.md")
			watcher.beforeRebind = func(string) {
				if stage == "before rebind" {
					require.NoError(t, os.Chmod(file, 0))
					return
				}
				watcher.mutate = func(ctx context.Context, fn func() error) error {
					require.NoError(t, os.Chmod(file, 0))
					return fn()
				}
			}
			require.ErrorContains(t, watcher.scan(t.Context(), root), `can't open the file "notes/final.md"`)
			require.NotNil(t, watcher.observations["draft.md"].accepted)
		})
	}
}
