package ingest

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/jobs"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/kit/packstore"
)

type scanResult struct {
	complete bool
	err      error
}

func checkedScan(complete bool, err error) scanResult { return scanResult{complete, err} }
func requireScanComplete(t *testing.T, result scanResult) {
	t.Helper()
	require.NoError(t, result.err)
	require.True(t, result.complete)
}
func requireScanErrorIs(t *testing.T, result scanResult, target error) {
	t.Helper()
	require.False(t, result.complete)
	require.ErrorIs(t, result.err, target)
}

func openWatcherRoot(t *testing.T, watcher *Watcher) *watchRoot {
	t.Helper()
	root, err := watcher.openRoot(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, root.Close()) })
	return root
}

func renameWatcherRoot(t *testing.T, root *watchRoot, moved string) {
	t.Helper()
	// Windows prevents renaming an open os.Root. Reopen the moved directory
	// while retaining the original pinned path and identity for verification.
	if runtime.GOOS == "windows" {
		require.NoError(t, root.Close())
	}
	require.NoError(t, os.Rename(root.path, moved))
	if runtime.GOOS == "windows" {
		reopened, err := os.OpenRoot(moved)
		require.NoError(t, err)
		root.root = reopened
	}
	info, err := root.root.Stat(".")
	require.NoError(t, err)
	require.True(t, os.SameFile(root.identity, info))
}

func scanWatcherAt(ctx context.Context, watcher *Watcher, root *watchRoot, at time.Time) error {
	previous := watcher.now
	watcher.now = func() time.Time { return at }
	defer func() { watcher.now = previous }()
	return watcher.scan(ctx, root)
}

func TestWatcherReportsBusyOnlyWhenIngesting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ing := newTestIngester(t)
		processed := 0
		var admissionBusy []bool
		source := writeTree(t, map[string]string{"report.txt": "report"})
		var supervisor *jobs.Supervisor
		watcher := mustWatcher(t, ing, t.TempDir(), config.WatchConfig{
			Name: "activity", Source: source, Destination: "/archive",
			SettleTime: config.Duration(time.Second), ScanInterval: config.Duration(time.Second),
		}, func(_ context.Context, fn func() error) error {
			assert.True(t, supervisor.Snapshot()[0].Busy, "ingesting a settled file is busy")
			err := fn()
			if err == nil {
				processed++
			}
			return err
		}, slog.New(slog.DiscardHandler))
		watcher.AfterImport = func(context.Context, corestore.Node) error {
			admissionBusy = append(admissionBusy, supervisor.Snapshot()[0].Busy)
			return errors.New("synthetic queue unavailable")
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		supervisor = jobs.New(ctx, slog.New(slog.DiscardHandler))
		t.Cleanup(func() { require.NoError(t, supervisor.Shutdown(context.Background())) })
		observedAfterIngest := false
		watcher.beforeObserve = func(string) {
			assert.False(t, supervisor.Snapshot()[0].Busy, "observing files is idle")
			if processed > 0 {
				_, err := ing.Store.NodeByPath(ctx, "/archive/report.txt")
				require.NoError(t, err)
				observedAfterIngest = true
			}
		}
		require.NoError(t, supervisor.StartWorker("watch:activity", watcher.Run))
		synctest.Wait()
		require.NoError(t, os.WriteFile(filepath.Join(source, "z-unsettled.txt"), []byte("still writing"), 0o600))
		time.Sleep(time.Second)
		synctest.Wait()
		assert.Equal(t, 1, processed)
		require.Equal(t, []bool{true}, admissionBusy, "processing admission is busy")
		// A scan collects its inventory before importing, so the next scan
		// observes after the import. Keep the second file unsettled for it.
		require.NoError(t, os.WriteFile(filepath.Join(source, "z-unsettled.txt"), []byte("still writing more"), 0o600))
		time.Sleep(time.Second)
		synctest.Wait()
		assert.Equal(t, 1, processed)
		assert.True(t, observedAfterIngest, "scan inspected an unsettled file after the import committed")
		assert.False(t, supervisor.Snapshot()[0].Busy, "the scan finished")
		assert.Equal(t, []bool{true, true}, admissionBusy)
		require.NoError(t, supervisor.Settle(ctx))
	})
}

func TestWatcherAdmissionRetryCapAndHeldScanFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ing := newTestIngester(t)
		source := writeTree(t, map[string]string{"report.txt": "report"})
		watcher := mustWatcher(t, ing, t.TempDir(), config.WatchConfig{
			Name: "inbox", Source: source, Destination: "/archive",
			ScanInterval: config.Duration(30 * time.Minute),
		}, runTestMutation, slog.New(slog.DiscardHandler))
		attempts := 0
		fail, failScan := true, false
		watcher.observeFile = func(file watchSource, withChange bool) (watchFileState, error) {
			if failScan {
				return watchFileState{}, errors.Join(errors.New("synthetic scan failure"), fs.ErrPermission)
			}
			return file.observe(withChange)
		}
		watcher.AfterImport = func(context.Context, corestore.Node) error {
			attempts++
			if fail {
				return errors.New("queue unavailable")
			}
			return nil
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		supervisor := jobs.New(ctx, slog.New(slog.DiscardHandler))
		t.Cleanup(func() { require.NoError(t, supervisor.Shutdown(context.Background())) })
		require.NoError(t, supervisor.StartWorker("watch:inbox", watcher.Run))
		synctest.Wait()
		require.Equal(t, 1, attempts)
		time.Sleep(5 * time.Second)
		synctest.Wait()
		require.Equal(t, 2, attempts)
		time.Sleep(10*time.Minute + 35*time.Second)
		synctest.Wait()
		require.Equal(t, 9, attempts)
		require.Equal(t, []string{"watch:inbox"}, supervisor.PendingRetries())
		atCap := attempts
		time.Sleep(10 * time.Minute)
		synctest.Wait()
		require.Equal(t, atCap+1, attempts)
		require.NotEmpty(t, supervisor.Snapshot()[0].Error)
		require.NotEmpty(t, supervisor.Snapshot()[0].ErrorSummary)
		failScan = true
		time.Sleep(9*time.Minute + 25*time.Second)
		synctest.Wait()
		snapshot := supervisor.Snapshot()[0]
		require.Equal(t, jobs.StatusRunning, snapshot.Status)
		require.Contains(t, snapshot.Error, "synthetic scan failure")
		require.Contains(t, snapshot.Error, "queue unavailable")
		require.Equal(t, watchAccessHint+" "+admissionSummary, snapshot.ErrorSummary)
		fail, failScan = false, false
		time.Sleep(35 * time.Second)
		synctest.Wait()
		require.Equal(t, atCap+2, attempts)
		require.Equal(t, "scanning watch \"inbox\": observing entry \"report.txt\": synthetic scan failure\npermission denied. "+watchAccessHint, supervisor.Snapshot()[0].Error)
		// Draining the admission retains guidance for the held scan error.
		require.Equal(t, watchAccessHint, supervisor.Snapshot()[0].ErrorSummary)
		require.Empty(t, supervisor.PendingRetries())
	})
}

func FuzzWatcherSameSizeAndMtimeContentVersions(f *testing.F) {
	f.Add([]byte("first\n"), byte(1))
	f.Add([]byte("first\n"), byte(0))
	f.Fuzz(func(t *testing.T, initial []byte, mask byte) {
		if len(initial) == 0 || len(initial) > 256 {
			t.Skip()
		}
		updated := bytes.Clone(initial)
		updated[len(updated)-1] ^= mask
		assertWatcherSameSizeAndMtimeVersions(t, initial, updated)
	})
}

// A size-and-mtime fingerprint alone leaves this ordinary edit invisible.
func assertWatcherSameSizeAndMtimeVersions(t *testing.T, initial, changed []byte) {
	t.Helper()
	wantVersions := 1
	if !bytes.Equal(initial, changed) {
		wantVersions = 2
	}
	ing := newTestIngester(t)
	mutationCalls := 0
	mutate := func(_ context.Context, fn func() error) error {
		mutationCalls++
		return fn()
	}
	source := writeTree(t, map[string]string{"notes.txt": string(initial)})
	watcher := mustWatcher(t, ing, t.TempDir(), config.WatchConfig{
		Name: "notes", Source: source, Destination: "/archive",
		SettleTime: config.Duration(10 * time.Second), ScanInterval: config.Duration(time.Second),
	}, mutate, slog.New(slog.DiscardHandler))
	root := openWatcherRoot(t, watcher)
	t0 := time.Unix(1_700_000_000, 0)
	require.NoError(t, scanWatcherAt(t.Context(), watcher, root, t0))
	require.NoError(t, scanWatcherAt(t.Context(), watcher, root, t0.Add(10*time.Second)))
	accepted := mustNodeAt(t, ing.Store, "/archive/notes.txt")
	assert.Equal(t, 1, mutationCalls)

	for _, seconds := range []int{11, 12, 13} {
		require.NoError(t, scanWatcherAt(t.Context(), watcher, root, t0.Add(time.Duration(seconds)*time.Second)))
	}
	assert.Equal(t, 1, mutationCalls)

	sourcePath := filepath.Join(source, "notes.txt")
	rewriteSourceWithRestoredMtime(t, sourcePath, changed)

	for _, seconds := range []int{20, 29} {
		require.NoError(t, scanWatcherAt(t.Context(), watcher, root, t0.Add(time.Duration(seconds)*time.Second)))
		node, err := ing.Store.NodeByID(t.Context(), accepted.ID)
		require.NoError(t, err)
		assert.Equal(t, accepted, node)
		_, total := mustContentVersions(t, ing.Store, accepted.ID)
		assert.Equal(t, 1, total)
		assert.Equal(t, 1, mutationCalls)
	}
	require.NoError(t, scanWatcherAt(t.Context(), watcher, root, t0.Add(30*time.Second)))
	updated := mustNodeAt(t, ing.Store, "/archive/notes.txt")
	assert.Equal(t, accepted.ID, updated.ID)
	if wantVersions == 2 {
		assert.NotEqual(t, accepted.CurrentVersionID, updated.CurrentVersionID)
	} else {
		assert.Equal(t, accepted.CurrentVersionID, updated.CurrentVersionID)
	}
	content, err := ing.Blobs.OpenContext(t.Context(), updated.BlobHash)
	require.NoError(t, err)
	currentBytes, err := io.ReadAll(content)
	require.NoError(t, err)
	require.NoError(t, content.Close())
	assert.Equal(t, changed, currentBytes)
	for _, seconds := range []int{40, 50} {
		require.NoError(t, scanWatcherAt(t.Context(), watcher, root, t0.Add(time.Duration(seconds)*time.Second)))
		node, err := ing.Store.NodeByID(t.Context(), accepted.ID)
		require.NoError(t, err)
		assert.Equal(t, updated, node)
	}
	versions, total := mustContentVersions(t, ing.Store, accepted.ID)
	assert.Equal(t, wantVersions, total)
	assert.Equal(t, 2, mutationCalls)
	require.Len(t, versions, wantVersions)
	for _, version := range versions {
		content, err := ing.Blobs.OpenContext(t.Context(), version.BlobHash)
		require.NoError(t, err)
		got, err := io.ReadAll(content)
		require.NoError(t, err)
		require.NoError(t, content.Close())
		if version.ID == accepted.CurrentVersionID {
			assert.Equal(t, initial, got)
		} else {
			assert.Equal(t, changed, got)
		}
	}
}

// Rewrite the file with the same size and restored mtime, retrying until native
// change time moves. The stat above marks the change time as observed, so
// kernels with fine-grained change times (Linux 6.13+ multigrain timestamps,
// APFS, NTFS) move it on the first rewrite. A coarse clock may need another
// rewrite; retry immediately rather than sleeping.
func rewriteSourceWithRestoredMtime(t *testing.T, path string, content []byte) {
	t.Helper()
	file, err := os.Open(path)
	require.NoError(t, err)
	defer func() { require.NoError(t, file.Close()) }()
	before, err := file.Stat()
	require.NoError(t, err)
	require.Equal(t, before.Size(), int64(len(content)))
	stamp := fileChangeTime(file, before)
	if stamp == 0 {
		t.Skip("test filesystem does not report native change time")
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		require.NoError(t, os.WriteFile(path, content, 0o600))
		require.NoError(t, os.Chtimes(path, before.ModTime(), before.ModTime()))
		after, err := file.Stat()
		require.NoError(t, err)
		if fileChangeTime(file, after) != stamp {
			return
		}
		require.True(t, time.Now().Before(deadline), "filesystem change time did not advance")
	}
}

func TestWatcherWaitsForStabilityAndUpdatesTheSameMovedNode(t *testing.T) {
	ing := newTestIngester(t)
	expectedUpdatedContent := []byte("{\"message\":\"second\"}\n")
	mutationCalls := 0
	mutate := func(_ context.Context, fn func() error) error {
		mutationCalls++
		return fn()
	}
	source := writeTree(t, map[string]string{
		"sub/session.jsonl": "{\"message\":\"first\"}\n",
		"ignored.tmp":       "partial",
	})
	watcher := mustWatcher(t, ing, t.TempDir(), config.WatchConfig{
		Name: "sessions", Source: source, Destination: "/archive",
		SettleTime: config.Duration(10 * time.Second), ScanInterval: config.Duration(time.Second),
		Exclude: []string{"ignored.tmp"},
	}, mutate, slog.New(slog.DiscardHandler))
	root := openWatcherRoot(t, watcher)
	t0 := time.Unix(1_700_000_000, 0)

	require.NoError(t, scanWatcherAt(t.Context(), watcher, root, t0))
	_, err := ing.Store.NodeByPath(t.Context(), "/archive/sub/session.jsonl")
	require.ErrorIs(t, err, corestore.ErrNotFound)
	require.NoError(t, scanWatcherAt(t.Context(), watcher, root, t0.Add(9*time.Second)))
	_, err = ing.Store.NodeByPath(t.Context(), "/archive/sub/session.jsonl")
	require.ErrorIs(t, err, corestore.ErrNotFound)

	require.NoError(t, scanWatcherAt(t.Context(), watcher, root, t0.Add(10*time.Second)))
	assert.Equal(t, 1, mutationCalls)
	node := mustNodeAt(t, ing.Store, "/archive/sub/session.jsonl")
	assert.Equal(t, int64(1), node.Revision)
	_, err = ing.Store.NodeByPath(t.Context(), "/archive/ignored.tmp")
	require.ErrorIs(t, err, corestore.ErrNotFound)

	movedParent, err := ing.Store.MkdirAll(t.Context(), "/organized")
	require.NoError(t, err)
	moved, movedPath, err := ing.Store.Move(
		t.Context(), node.ID, movedParent.ID, "renamed.jsonl", node.Revision,
	)
	require.NoError(t, err)
	assert.Equal(t, "/organized/renamed.jsonl", movedPath)

	sourcePath := filepath.Join(source, "sub", "session.jsonl")
	require.NoError(t, os.WriteFile(sourcePath, []byte("{\"message\":\"second\"}\n"), 0o644))
	changedAt := time.Now().Add(2 * time.Second)
	require.NoError(t, os.Chtimes(sourcePath, changedAt, changedAt))
	require.NoError(t, scanWatcherAt(t.Context(), watcher, root, t0.Add(20*time.Second)))
	require.NoError(t, scanWatcherAt(t.Context(), watcher, root, t0.Add(30*time.Second)))
	assert.Equal(t, 2, mutationCalls)

	updated, err := ing.Store.NodeByID(t.Context(), node.ID)
	require.NoError(t, err)
	assert.Equal(t, moved.ID, updated.ID)
	assert.Equal(t, "renamed.jsonl", updated.Name)
	assert.Equal(t, moved.Revision+1, updated.Revision)
	versions, total := mustContentVersions(t, ing.Store, node.ID)
	assert.Equal(t, 2, total)
	require.Len(t, versions, 2)
	content, err := ing.Blobs.OpenContext(t.Context(), updated.BlobHash)
	require.NoError(t, err)
	contentBytes, err := io.ReadAll(content)
	require.NoError(t, err)
	require.NoError(t, content.Close())
	assert.Equal(t, expectedUpdatedContent, contentBytes)

	manualContent := "{\"message\":\"local edit\"}\n"
	manualHash, manualSize, err := ing.Blobs.WriteContext(t.Context(), strings.NewReader(manualContent))
	require.NoError(t, err)
	manuallyEdited, _, err := ing.Store.ReplaceContent(
		t.Context(), node.ID, updated.Revision, manualHash, manualSize, "application/json",
	)
	require.NoError(t, err)

	// A daemon restart deliberately forgets observations and makes the same
	// unchanged source prove a full settle window again. Its durable source
	// cursor must preserve the independent edit instead of reinstalling source
	// bytes as another version.
	restarted := mustWatcher(t, ing, t.TempDir(), watcher.config, runTestMutation, slog.New(slog.DiscardHandler))
	restartedRoot := openWatcherRoot(t, restarted)
	require.NoError(t, scanWatcherAt(t.Context(), restarted, restartedRoot, t0.Add(40*time.Second)))
	require.NoError(t, scanWatcherAt(t.Context(), restarted, restartedRoot, t0.Add(50*time.Second)))
	afterRestart, err := ing.Store.NodeByID(t.Context(), node.ID)
	require.NoError(t, err)
	assert.Equal(t, manuallyEdited, afterRestart)
	_, total = mustContentVersions(t, ing.Store, node.ID)
	assert.Equal(t, 3, total)
	sourceBytes, err := os.ReadFile(sourcePath)
	require.NoError(t, err)
	assert.Equal(t, expectedUpdatedContent, sourceBytes)
}

func TestWatcherWildcardExclusionRemainsLiteral(t *testing.T) {
	ing := newTestIngester(t)
	source := writeTree(t, map[string]string{"keep.tmp": "watch me"})
	watcher := mustWatcher(t, ing, t.TempDir(), config.WatchConfig{
		Name: "literal", Source: source, Destination: "/archive",
		SettleTime: config.Duration(time.Second), ScanInterval: config.Duration(time.Second),
		Exclude: []string{"*.tmp"},
	}, runTestMutation, slog.New(slog.DiscardHandler))
	root := openWatcherRoot(t, watcher)
	at := time.Unix(1_700_000_000, 0)
	require.NoError(t, scanWatcherAt(t.Context(), watcher, root, at))
	require.NoError(t, scanWatcherAt(t.Context(), watcher, root, at.Add(time.Second)))
	mustNodeAt(t, ing.Store, "/archive/keep.tmp")
}

func TestWatcherDoesNotCountTraversalTimeTowardSettle(t *testing.T) {
	ing := newTestIngester(t)
	source := writeTree(t, map[string]string{
		"a.txt": "observed first",
		"z.txt": "observed last",
	})
	watcher := mustWatcher(t, ing, t.TempDir(), config.WatchConfig{
		Name: "slow-scan", Source: source, Destination: "/inbox",
		SettleTime: config.Duration(10 * time.Second), ScanInterval: config.Duration(time.Second),
	}, runTestMutation, slog.New(slog.DiscardHandler))
	root := openWatcherRoot(t, watcher)
	t0 := time.Unix(1_700_000_000, 0)

	setObservationTimes := func(times ...time.Time) {
		next := 0
		watcher.now = func() time.Time {
			require.Less(t, next, len(times))
			observedAt := times[next]
			next++
			return observedAt
		}
	}
	// Simulate a scan that reaches z.txt nine seconds after a.txt.
	setObservationTimes(t0, t0.Add(9*time.Second))
	require.NoError(t, watcher.scan(t.Context(), root))
	assert.Equal(t, t0, watcher.observations["a.txt"].stableSince)
	assert.Equal(t, t0.Add(9*time.Second), watcher.observations["z.txt"].stableSince)

	// At the next observation only a.txt has been stable for the full window.
	setObservationTimes(t0.Add(10*time.Second), t0.Add(10*time.Second))
	require.NoError(t, watcher.scan(t.Context(), root))
	mustNodeAt(t, ing.Store, "/inbox/a.txt")
	_, err := ing.Store.NodeByPath(t.Context(), "/inbox/z.txt")
	require.ErrorIs(t, err, corestore.ErrNotFound)
}

func TestWatcherRequiresMinimumSourceAgeAfterRestart(t *testing.T) {
	ing := newTestIngester(t)
	source := writeTree(t, map[string]string{
		"session.jsonl": "{\"kind\":\"closed-session\"}\n",
	})
	producedAt := time.Unix(1_700_000_000, 0)
	sourcePath := filepath.Join(source, "session.jsonl")
	require.NoError(t, os.Chtimes(sourcePath, producedAt, producedAt))
	cfg := config.WatchConfig{
		Name: "sessions", Source: source, Destination: "/archive",
		SettleTime: config.Duration(10 * time.Minute),
		MinimumAge: config.Duration(time.Hour), ScanInterval: config.Duration(time.Minute),
	}
	watcher := mustWatcher(t, ing, t.TempDir(), cfg, runTestMutation, slog.New(slog.DiscardHandler))
	root := openWatcherRoot(t, watcher)
	require.NoError(t, scanWatcherAt(t.Context(), watcher, root, producedAt))

	// Restarting discards the first stability observation. Even after the new
	// watcher proves a complete settle window, the source is not eligible until
	// its modification time reaches the independent minimum-age boundary.
	restarted := mustWatcher(t, ing, t.TempDir(), cfg, runTestMutation, slog.New(slog.DiscardHandler))
	restartedRoot := openWatcherRoot(t, restarted)
	require.NoError(t, scanWatcherAt(
		t.Context(), restarted, restartedRoot, producedAt.Add(20*time.Minute),
	))
	require.NoError(t, scanWatcherAt(
		t.Context(), restarted, restartedRoot, producedAt.Add(30*time.Minute),
	))
	_, err := ing.Store.NodeByPath(t.Context(), "/archive/session.jsonl")
	require.ErrorIs(t, err, corestore.ErrNotFound)

	require.NoError(t, scanWatcherAt(
		t.Context(), restarted, restartedRoot, producedAt.Add(time.Hour),
	))
	node := mustNodeAt(t, ing.Store, "/archive/session.jsonl")
	assert.Equal(t, int64(1), node.Revision)
}

func TestWatcherQueuesCommittedBatchOnCancel(t *testing.T) {
	source := writeTree(t, map[string]string{"a.txt": "first", "b.txt": "second"})
	watcher, err := NewWatcher(newTestIngester(t), t.TempDir(), config.WatchConfig{
		Name: "batch", Source: source, Destination: "/archive",
		SettleTime: config.Duration(time.Second), ScanInterval: config.Duration(time.Second),
	}, runTestMutation, slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	root := openWatcherRoot(t, watcher)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var queued []string
	watcher.AfterImport = queueOnCancel(t, cancel, &queued)
	now := time.Now()
	require.NoError(t, scanWatcherAt(ctx, watcher, root, now))
	err = scanWatcherAt(ctx, watcher, root, now.Add(time.Second))
	if err != nil {
		require.ErrorIs(t, err, context.Canceled)
	}
	require.Equal(t, []string{"a.txt", "b.txt"}, queued)
}

func queueOnCancel(t *testing.T, cancel context.CancelFunc, queued *[]string) func(context.Context, corestore.Node) error {
	t.Helper()
	var first time.Time
	return func(ctx context.Context, node corestore.Node) error {
		require.NoError(t, ctx.Err())
		deadline, bounded := ctx.Deadline()
		require.True(t, bounded)
		if first.IsZero() {
			require.LessOrEqual(t, time.Until(deadline), jobs.DrainTimeout)
			first = deadline
		}
		require.Equal(t, first, deadline)
		*queued = append(*queued, node.Name)
		cancel()
		return nil
	}
}

func TestWatcherBatchRetriesOnlyChangedSource(t *testing.T) {
	ing := newTestIngester(t)
	source := writeTree(t, map[string]string{"a.txt": "same", "b.txt": "old", "c.txt": "same"})
	changed := filepath.Join(source, "b.txt")
	rewrite := false
	watcher, err := NewWatcher(ing, t.TempDir(), config.WatchConfig{
		Name: "batch", Source: source, Destination: "/archive",
		SettleTime: config.Duration(time.Second), ScanInterval: config.Duration(time.Second),
	}, func(_ context.Context, fn func() error) error {
		if rewrite {
			rewrite = false
			require.NoError(t, os.WriteFile(changed, []byte("new version"), 0o600))
		}
		return fn()
	}, slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	root := openWatcherRoot(t, watcher)
	var imported []string
	watcher.AfterImport = func(_ context.Context, node corestore.Node) error {
		imported = append(imported, node.Name)
		return nil
	}
	now := time.Now()
	require.NoError(t, scanWatcherAt(t.Context(), watcher, root, now))
	rewrite = true
	require.NoError(t, scanWatcherAt(t.Context(), watcher, root, now.Add(time.Second)))
	require.Equal(t, []string{"a.txt", "c.txt"}, imported)
	_, err = ing.Store.NodeByPath(t.Context(), "/archive/b.txt")
	require.ErrorIs(t, err, corestore.ErrNotFound)
	require.NoError(t, scanWatcherAt(t.Context(), watcher, root, now.Add(2*time.Second)))
	require.NoError(t, scanWatcherAt(t.Context(), watcher, root, now.Add(3*time.Second)))
	require.Equal(t, []string{"a.txt", "c.txt", "b.txt"}, imported)
}

func TestWatcherRetriesFileThatDisappearsBeforeIngest(t *testing.T) {
	ing := newTestIngester(t)
	source := writeTree(t, map[string]string{"document.txt": "ready"})
	sourcePath := filepath.Join(source, "document.txt")
	removeBeforeIngest := false
	mutate := func(_ context.Context, fn func() error) error {
		if removeBeforeIngest {
			removeBeforeIngest = false
			require.NoError(t, os.Remove(sourcePath))
		}
		return fn()
	}
	watcher := mustWatcher(t, ing, t.TempDir(), config.WatchConfig{
		Name: "disappearing", Source: source, Destination: "/inbox",
		SettleTime: config.Duration(time.Second), ScanInterval: config.Duration(time.Second),
	}, mutate, slog.New(slog.DiscardHandler))
	root := openWatcherRoot(t, watcher)
	t0 := time.Now()

	require.NoError(t, scanWatcherAt(t.Context(), watcher, root, t0))
	assert.Len(t, watcher.observations, 1)
	removeBeforeIngest = true
	require.NoError(t, scanWatcherAt(t.Context(), watcher, root, t0.Add(time.Second)))
	assert.Empty(t, watcher.observations)
	_, err := ing.Store.NodeByPath(t.Context(), "/inbox/document.txt")
	require.ErrorIs(t, err, corestore.ErrNotFound)

	require.NoError(t, os.WriteFile(sourcePath, []byte("ready"), 0o600))
	require.NoError(t, scanWatcherAt(t.Context(), watcher, root, t0.Add(2*time.Second)))
	require.NoError(t, scanWatcherAt(t.Context(), watcher, root, t0.Add(3*time.Second)))
	node := mustNodeAt(t, ing.Store, "/inbox/document.txt")
	assert.Equal(t, "document.txt", node.Name)
}

func TestWatcherRejectsVaultOverlapAndSkipsDestinationConflicts(t *testing.T) {
	ing := newTestIngester(t)
	ctx := t.Context()

	vaultRoot := t.TempDir()
	overlapping := filepath.Join(vaultRoot, "incoming")
	require.NoError(t, os.Mkdir(overlapping, 0o700))
	t.Run("vault", func(t *testing.T) {
		watcher := mustWatcher(t, ing, vaultRoot, config.WatchConfig{
			Name: "vault", Source: overlapping, Destination: "/inbox",
			SettleTime: config.Duration(time.Second), ScanInterval: config.Duration(time.Second),
		}, runTestMutation, nil)
		_, err := watcher.openRoot(ctx)
		require.ErrorContains(t, err, "overlaps the vault root")
	})

	source := writeTree(t, map[string]string{"conflict.txt": "watched", "copy.txt": "existing"})
	parent, err := ing.Store.MkdirAll(t.Context(), "/inbox")
	require.NoError(t, err)
	hash, size, err := ing.Blobs.WriteContext(t.Context(), stringsReader("existing"))
	require.NoError(t, err)
	_, err = ing.Store.CreateFile(t.Context(), parent.ID, "conflict.txt", hash, size, "text/plain")
	require.NoError(t, err)
	packed, err := ing.Blobs.Maintainer().Pack(ctx, packstore.PackOptions{})
	require.NoError(t, err)
	require.Equal(t, 1, packed.BlobsPacked)
	require.NoError(t, store.NewPackCatalog(ing.Store).DeleteIndexEntry(ctx, packstore.Hash(hash)))
	_, err = ing.Store.PhysicalContent(ctx, hash)
	require.ErrorIs(t, err, corestore.ErrPhysicalAuthorityMissing)

	var logs bytes.Buffer
	watcher, err := NewWatcher(ing, vaultRoot, config.WatchConfig{
		Name: "conflict", Source: source, Destination: "/inbox",
		SettleTime: config.Duration(time.Second), ScanInterval: config.Duration(time.Second),
	}, runTestMutation, slog.New(slog.NewTextHandler(&logs, nil)))
	require.NoError(t, err)
	root := openWatcherRoot(t, watcher)
	var queued []string
	watcher.AfterImport = func(_ context.Context, node corestore.Node) error {
		queued = append(queued, node.Name)
		return nil
	}
	now := time.Now()
	require.NoError(t, scanWatcherAt(ctx, watcher, root, now))
	require.NoError(t, scanWatcherAt(ctx, watcher, root, now.Add(time.Second)))
	require.Contains(t, logs.String(), "source=conflict.txt")
	require.NoError(t, scanWatcherAt(ctx, watcher, root, now.Add(2*time.Second)))
	require.Equal(t, 1, strings.Count(logs.String(), "level=WARN"))
	require.Equal(t, hash, mustNodeAt(t, ing.Store, "/inbox/conflict.txt").BlobHash)
	_, err = ing.Store.NodeByPath(ctx, "/inbox/conflict (2).txt")
	require.ErrorIs(t, err, corestore.ErrNotFound)
	_, err = ing.Store.PhysicalContent(ctx, hash)
	require.NoError(t, err)
	require.Equal(t, []string{"copy.txt"}, queued)
}

func TestPathsOverlapUsesFilesystemIdentityForAliases(t *testing.T) {
	vaultRoot := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(vaultRoot, "incoming"), 0o700))
	alias := filepath.Join(t.TempDir(), "vault-alias")
	if err := os.Symlink(vaultRoot, alias); err != nil {
		t.Skipf("creating a directory alias: %v", err)
	}
	aliasedChild := filepath.Join(alias, "incoming")
	assert.False(t, pathContains(vaultRoot, aliasedChild),
		"the test must exercise identity rather than lexical containment")

	overlaps, err := PathsOverlap(t.Context(), vaultRoot, aliasedChild)
	require.NoError(t, err)
	assert.True(t, overlaps)
}

func TestWatchBindingOverlapSourcePaths(t *testing.T) {
	root := t.TempDir()
	binding := filepath.Join(root, "store")
	require.NoError(t, os.MkdirAll(filepath.Join(binding, "packs"), 0o700))
	source := filepath.Join(root, "missing")
	name, overlaps, err := WatchBindingOverlap(t.Context(), []config.WatchConfig{{Name: "inbox", Source: source}}, config.StoreBindingConfig{Kind: "filesystem", Path: binding})
	require.NoError(t, err)
	assert.False(t, overlaps)
	assert.Empty(t, name)
}

func TestWatchBindingOverlapRejectsMissingPathThroughAlias(t *testing.T) {
	watchSource := t.TempDir()
	alias := filepath.Join(t.TempDir(), "watch-alias")
	if err := os.Symlink(watchSource, alias); err != nil {
		t.Skipf("creating a directory alias: %v", err)
	}
	bindingPath := filepath.Join(alias, "archive")
	assert.False(t, pathContains(watchSource, bindingPath),
		"the test must exercise identity rather than lexical containment")

	watchName, overlaps, err := WatchBindingOverlap(
		t.Context(), []config.WatchConfig{{Name: "inbox", Source: watchSource}},
		config.StoreBindingConfig{Kind: "filesystem", Path: bindingPath},
	)
	require.NoError(t, err)
	assert.Equal(t, "inbox", watchName)
	assert.True(t, overlaps)
}

func TestWatchBindingOverlapRejectsMissingPathThroughDescendantAlias(t *testing.T) {
	watchSource := t.TempDir()
	watchedSubdir := filepath.Join(watchSource, "documents")
	require.NoError(t, os.Mkdir(watchedSubdir, 0o700))
	alias := filepath.Join(t.TempDir(), "documents-alias")
	if err := os.Symlink(watchedSubdir, alias); err != nil {
		t.Skipf("creating a directory alias: %v", err)
	}
	bindingPath := filepath.Join(alias, "archive")
	assert.False(t, pathContains(watchSource, bindingPath),
		"the test must exercise identity rather than lexical containment")

	watchName, overlaps, err := WatchBindingOverlap(
		t.Context(), []config.WatchConfig{{Name: "inbox", Source: watchSource}},
		config.StoreBindingConfig{Kind: "filesystem", Path: bindingPath},
	)
	require.NoError(t, err)
	assert.Equal(t, "inbox", watchName)
	assert.True(t, overlaps)
}

func TestPathsOverlapUsesFilesystemIdentityForCaseAliases(t *testing.T) {
	parent := t.TempDir()
	vaultRoot := filepath.Join(parent, "CaseSensitiveWatch")
	require.NoError(t, os.Mkdir(vaultRoot, 0o700))
	alias := filepath.Join(parent, "casesensitivewatch")
	vaultInfo, err := os.Stat(vaultRoot)
	require.NoError(t, err)
	aliasInfo, err := os.Stat(alias)
	if os.IsNotExist(err) {
		t.Skip("filesystem is case-sensitive")
	}
	require.NoError(t, err)
	if !os.SameFile(vaultInfo, aliasInfo) {
		t.Skip("case variant does not identify the same directory")
	}

	overlaps, err := PathsOverlap(t.Context(), vaultRoot, alias)
	require.NoError(t, err)
	assert.True(t, overlaps)
}

func TestWatchTreeFindsVaultThroughUnrelatedAlias(t *testing.T) {
	backing := t.TempDir()
	vault := filepath.Join(backing, "private", "vault")
	require.NoError(t, os.MkdirAll(vault, 0o700))
	vaultAlias := filepath.Join(t.TempDir(), "vault-alias")
	if err := os.Symlink(vault, vaultAlias); err != nil {
		t.Skipf("creating a directory alias: %v", err)
	}
	assert.False(t, pathContains(backing, vaultAlias),
		"the alias must hide lexical ancestry")

	root, err := os.OpenRoot(backing)
	require.NoError(t, err)
	defer func() { require.NoError(t, root.Close()) }()
	mount, err := watchMountForRoot(root)
	require.NoError(t, err)
	vaultInfo, err := os.Stat(vaultAlias)
	require.NoError(t, err)

	contains, err := watchTreeContainsAnyDirectory(
		t.Context(), root, mount, []fs.FileInfo{vaultInfo}, exclusions{}, "", nil,
	)
	require.NoError(t, err)
	assert.True(t, contains)
}

func TestWatcherAliasCheckIgnoresEntryRemovedDuringStartup(t *testing.T) {
	source := writeTree(t, map[string]string{"vanishing/file.txt": "temporary"})
	watcher := mustWatcher(t, newTestIngester(t), t.TempDir(), config.WatchConfig{
		Name: "vanishing", Source: source, Destination: "/inbox",
		SettleTime: config.Duration(time.Second), ScanInterval: config.Duration(time.Second),
	}, runTestMutation, slog.New(slog.DiscardHandler))
	removed := false
	watcher.beforeDescend = func(rel string) {
		if removed || rel != "vanishing" {
			return
		}
		removed = true
		require.NoError(t, os.RemoveAll(filepath.Join(source, rel)))
	}
	root, err := watcher.openRoot(t.Context())
	require.NoError(t, err)
	require.NoError(t, root.Close())
	assert.True(t, removed)
}

func TestWatchDirectoryIdentitiesIncludeDescendants(t *testing.T) {
	vault := t.TempDir()
	logs := filepath.Join(vault, "logs")
	require.NoError(t, os.Mkdir(logs, 0o700))
	root, err := os.OpenRoot(vault)
	require.NoError(t, err)
	identities, err := watchDirectoryIdentities(t.Context(), root)
	require.NoError(t, err)
	require.NoError(t, root.Close())
	logsInfo, err := os.Stat(logs)
	require.NoError(t, err)
	assert.True(t, matchesWatchDirectory(logsInfo, identities))
}

func TestWatchDirectoryIdentitiesIgnoresTransientEntries(t *testing.T) {
	vault := t.TempDir()
	logs := filepath.Join(vault, "logs")
	keep := filepath.Join(logs, "keep")
	vanishingDir := filepath.Join(vault, "tmp-stage")
	vanishingNested := filepath.Join(logs, "tmp-nested")
	vanishingFile := filepath.Join(vault, ".daemon.1234.json.tmp-1")
	require.NoError(t, os.MkdirAll(keep, 0o700))
	require.NoError(t, os.Mkdir(vanishingDir, 0o700))
	require.NoError(t, os.Mkdir(vanishingNested, 0o700))
	require.NoError(t, os.WriteFile(vanishingFile, []byte("runtime"), 0o600))

	externalTarget := t.TempDir()
	symlinkCreated := os.Symlink(externalTarget, filepath.Join(vault, "external-link")) == nil

	root, err := os.OpenRoot(vault)
	require.NoError(t, err)
	defer func() { require.NoError(t, root.Close()) }()

	removed := make(map[string]bool)
	identities, err := collectWatchDirectoryIdentities(t.Context(), root, "", func(rel string) {
		switch rel {
		case ".daemon.1234.json.tmp-1":
			removed[rel] = true
			require.NoError(t, os.Remove(vanishingFile))
		case "tmp-stage":
			removed[rel] = true
			require.NoError(t, os.RemoveAll(vanishingDir))
		case "logs/tmp-nested":
			removed[rel] = true
			require.NoError(t, os.RemoveAll(vanishingNested))
		}
	})
	require.NoError(t, err)
	assert.Equal(t, map[string]bool{
		".daemon.1234.json.tmp-1": true,
		"tmp-stage":               true,
		"logs/tmp-nested":         true,
	}, removed)

	for _, dir := range []string{vault, logs, keep} {
		info, statErr := os.Stat(dir)
		require.NoError(t, statErr)
		assert.True(t, matchesWatchDirectory(info, identities), "expected vault directory %q in identities", dir)
	}
	if symlinkCreated {
		targetInfo, statErr := os.Stat(externalTarget)
		require.NoError(t, statErr)
		assert.False(t, matchesWatchDirectory(targetInfo, identities), "symlink target must not be collected")
	}

	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = collectWatchDirectoryIdentities(canceledCtx, root, "", nil)
	require.ErrorIs(t, err, context.Canceled)
}

func checkWatchedSourceChanged(t *testing.T, ing *Ingester, source string, expected localFileFingerprint) {
	t.Helper()
	watcher, err := NewWatcher(ing, t.TempDir(), config.WatchConfig{
		Name: "documents", Source: source, Destination: "/inbox",
		SettleTime: config.Duration(time.Second), ScanInterval: config.Duration(time.Second),
	}, runTestMutation, slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	watcher.immediate = true
	batch := []pendingWatch{{
		source: watchSource{root: openWatcherRoot(t, watcher), ref: "document.txt"},
		state:  watchFileState{fingerprint: expected},
	}}
	require.ErrorIs(t, watcher.flushWatch(t.Context(), batch, make(map[string]struct{}), nil), ErrSourceChanged)
	_, err = ing.Store.NodeByPath(t.Context(), "/inbox/document.txt")
	require.ErrorIs(t, err, corestore.ErrNotFound)
}

func TestWatchedFileMustMatchItsSettledFingerprint(t *testing.T) {
	ing := newTestIngester(t)
	source := writeTree(t, map[string]string{"document.txt": "first"})
	sourcePath := filepath.Join(source, "document.txt")
	settled, err := observeLocalFileFingerprint(sourcePath)
	require.NoError(t, err)
	t.Run("change time only", func(t *testing.T) {
		source := writeTree(t, map[string]string{"document.txt": "first"})
		sourcePath := filepath.Join(source, "document.txt")
		local, err := observeLocalFileFingerprint(sourcePath)
		require.NoError(t, err)
		file, err := os.Open(sourcePath)
		require.NoError(t, err)
		local.change = fileChangeTime(file, local.info)
		require.NoError(t, file.Close())
		require.NotZero(t, local.change)
		rewriteSourceWithRestoredMtime(t, sourcePath, []byte("other"))
		checkWatchedSourceChanged(t, ing, source, local)
	})
	replacementPath := filepath.Join(source, "replacement.tmp")
	require.NoError(t, os.WriteFile(replacementPath, []byte("other"), 0o600))
	observedAt := time.Unix(0, settled.modTime)
	require.NoError(t, os.Chtimes(replacementPath, observedAt, observedAt))
	require.NoError(t, os.Remove(sourcePath))
	require.NoError(t, os.Rename(replacementPath, sourcePath))
	replacement, err := observeLocalFileFingerprint(sourcePath)
	require.NoError(t, err)
	require.Equal(t, settled.size, replacement.size)
	require.Equal(t, settled.modTime, replacement.modTime)
	require.False(t, settled.matches(replacement))
	for _, tc := range []struct {
		left, right int64
		matches     bool
	}{{0, 1, false}, {1, 0, false}} {
		left, right := settled, settled
		left.change, right.change = tc.left, tc.right
		require.Equal(t, tc.matches, left.matches(right), "change times %d, %d", tc.left, tc.right)
	}

	checkWatchedSourceChanged(t, ing, source, settled)
}

func TestLocalFileReadRejectsConcurrentChange(t *testing.T) {
	ing := newTestIngester(t)
	filePath := filepath.Join(t.TempDir(), "changing.bin")
	require.NoError(t, os.WriteFile(filePath, make([]byte, progressByteInterval*2), 0o600))
	changed := false
	progress := newProgressTracker(func(event ProgressEvent) {
		if changed || event.BytesRead < progressByteInterval {
			return
		}
		changed = true
		require.NoError(t, os.WriteFile(filePath, []byte("changed"), 0o600))
	})
	_, err := ing.readLocalFile(context.Background(), filePath, filePath, progress, nil)
	require.ErrorIs(t, err, ErrSourceChanged)
	assert.True(t, changed)
}

func stringsReader(value string) io.Reader { return strings.NewReader(value) }

func runTestMutation(_ context.Context, fn func() error) error { return fn() }

func TestWatchTreeTraversalHonorsContext(t *testing.T) {
	t.Parallel()
	for _, expired := range []bool{false, true} {
		t.Run(fmt.Sprintf("expired=%t", expired), func(t *testing.T) {
			root, err := os.OpenRoot(writeTree(t, map[string]string{"nested/file.txt": "content"}))
			require.NoError(t, err)
			defer func() { require.NoError(t, root.Close()) }()
			mount, err := watchMountForRoot(root)
			require.NoError(t, err)
			target, err := os.Stat(t.TempDir())
			require.NoError(t, err)
			var ctx context.Context
			var cancel context.CancelFunc
			want := context.Canceled
			if expired {
				ctx, cancel = context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
				want = context.DeadlineExceeded
			} else {
				ctx, cancel = context.WithCancel(t.Context())
				cancel()
			}
			defer cancel()
			_, err = watchTreeContainsAnyDirectory(ctx, root, mount, []fs.FileInfo{target}, exclusions{}, "", nil)
			require.ErrorIs(t, err, want)
		})
	}
}

func TestWatchedFileReadRejectsConcurrentPathReplacement(t *testing.T) {
	ing := newTestIngester(t)
	dir := t.TempDir()
	filePath := filepath.Join(dir, "document.bin")
	replacementPath := filepath.Join(dir, "replacement.tmp")
	content := make([]byte, progressByteInterval*2)
	require.NoError(t, os.WriteFile(filePath, content, 0o600))
	settled, err := observeLocalFileFingerprint(filePath)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(replacementPath, content, 0o600))
	require.NoError(t, os.Chtimes(replacementPath,
		time.Unix(0, settled.modTime), time.Unix(0, settled.modTime)))

	replaced := false
	progress := newProgressTracker(func(event ProgressEvent) {
		if replaced || event.BytesRead < progressByteInterval {
			return
		}
		replaced = true
		require.NoError(t, os.Remove(filePath))
		require.NoError(t, os.Rename(replacementPath, filePath))
	})
	_, err = ing.readLocalFile(
		context.Background(), filePath, filePath, progress, &settled,
	)
	require.ErrorIs(t, err, ErrSourceChanged)
	assert.True(t, replaced)
}

func TestWatcherCheckoutAdmission(t *testing.T) {
	for _, tc := range []struct {
		name    string
		retired bool
		files   bool
	}{
		{name: "reserved blocks until cancel"},
		{name: "retired empty admits immediately", retired: true},
		{name: "retired files wait until cleared", retired: true, files: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ing := newTestIngester(t)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				destination := t.TempDir()
				watchSource := destination
				if tc.files {
					destination = filepath.Join(watchSource, "checkout")
					require.NoError(t, os.Mkdir(destination, 0o700))
				}
				node, err := ing.Store.CreateFile(ctx, ing.Store.RootID(), "photo.jpg", strings.Repeat("a", 64), 20, "image/jpeg")
				require.NoError(t, err)
				asset, err := ing.Store.PhotoAssetForNode(ctx, node.ID)
				require.NoError(t, err)
				checkout, op, _, err := ing.Store.CreatePhotoCheckout(ctx, photostore.PhotoCheckoutSelection{AssetIDs: []string{asset.ID}}, destination, "", 0)
				require.NoError(t, err)
				if tc.retired {
					require.NoError(t, ing.Store.FinishPhotoCheckout(ctx, checkout.ID, op.ID, store.StorageOperationCompleted, "{}", "", time.Now().Add(time.Hour)))
					_, err = ing.Store.RetirePhotoCheckout(ctx, checkout.ID)
					require.NoError(t, err)
				}
				partial := filepath.Join(destination, "edited.jpg")
				if tc.files {
					require.NoError(t, os.WriteFile(partial, []byte("edits"), 0o600))
				}
				var log bytes.Buffer
				watcher := mustWatcher(t, ing, t.TempDir(), config.WatchConfig{Name: "inbox", Source: watchSource, Destination: "/inbox", ScanInterval: config.Duration(time.Hour)}, runTestMutation, slog.New(slog.NewTextHandler(&log, nil)))
				done := make(chan error, 1)
				var supervisor *jobs.Supervisor
				if tc.files {
					supervisor = jobs.New(ctx, nil)
					defer func() { require.NoError(t, supervisor.Shutdown(context.Background())) }()
					require.NoError(t, supervisor.Start("watch:inbox", watcher.Run))
				} else {
					go func() {
						root, err := watcher.openRoot(ctx)
						if err == nil {
							err = root.Close()
						}
						done <- err
					}()
				}
				synctest.Wait()
				if !tc.retired || tc.files {
					if !tc.retired {
						select {
						case err := <-done:
							t.Fatalf("watch stopped before checkout cleared: %v", err)
						default:
						}
						cancel()
						require.ErrorIs(t, <-done, context.Canceled)
						return
					}
					snapshot := supervisor.Snapshot()[0]
					require.Equal(t, jobs.StatusRunning, snapshot.Status)
					require.False(t, snapshot.Checking)
					require.Contains(t, snapshot.Error, destination)
					require.Contains(t, snapshot.Error, checkout.ID)
					require.Contains(t, snapshot.Error, "clear or move")
					time.Sleep(2 * time.Minute)
					synctest.Wait()
					require.Equal(t, 1, strings.Count(log.String(), "watch is waiting"))
					require.NoError(t, os.Remove(partial))
				} else {
					select {
					case err := <-done:
						require.NoError(t, err)
					default:
						t.Fatal("clear watch source did not admit immediately")
					}
				}
				if tc.files {
					time.Sleep(30 * time.Second)
					synctest.Wait()
					snapshot := supervisor.Snapshot()[0]
					require.Equal(t, jobs.StatusRunning, snapshot.Status)
					require.Empty(t, snapshot.Error)
					released, err := ing.Store.PhotoCheckout(ctx, checkout.ID)
					require.NoError(t, err)
					require.Empty(t, released.Destination)
				}
			})
		})
	}
}

func TestWatchExcludePatternsRejectInvalidConfiguration(t *testing.T) {
	for _, pattern := range []string{"[", `a\*.swp`} {
		cfg := config.WatchConfig{Name: "invalid-pattern", Source: t.TempDir(), Destination: "/archive", SettleTime: config.Duration(time.Second), ScanInterval: config.Duration(time.Second), ExcludePatterns: []string{pattern}}
		_, err := NewWatcher(newTestIngester(t), t.TempDir(), cfg, runTestMutation, slog.New(slog.DiscardHandler))
		require.ErrorContains(t, err, `watch "invalid-pattern" exclusions`)
		_, err = NewFolderScanner(cfg, func(context.Context, FolderFile) error { return nil }, failOnReject(t))
		require.ErrorContains(t, err, `watch "invalid-pattern" exclusions`)
	}
}

func TestWatcherDefaultExcludes(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		t.Run(fmt.Sprintf("enabled=%t", enabled), func(t *testing.T) {
			ing := newTestIngester(t)
			files := map[string]string{
				"clip.mp4":                "complete",
				".syncthing.clip.mp4.tmp": "partial",
				"~syncthing~b.tmp":        "partial",
				"n.sync-conflict-20260101-120000-ABCDEFG.md": "conflict",
				"d/r.pdf.crdownload":                         "partial",
			}
			source := writeTree(t, files)
			cfg := config.WatchConfig{Name: "defaults", Source: source, Destination: "/archive", SettleTime: config.Duration(time.Second), ScanInterval: config.Duration(time.Second)}
			if !enabled {
				cfg.DefaultExcludes = new(false)
			}
			watcher := mustWatcher(t, ing, t.TempDir(), cfg, runTestMutation, slog.New(slog.DiscardHandler))
			var excluded []string
			watcher.excluded = func(_ context.Context, ref string) error {
				excluded = append(excluded, filepath.ToSlash(ref))
				return nil
			}
			root := openWatcherRoot(t, watcher)
			at := time.Unix(1_700_000_000, 0)
			require.NoError(t, scanWatcherAt(t.Context(), watcher, root, at))
			require.NoError(t, scanWatcherAt(t.Context(), watcher, root, at.Add(time.Second)))
			for ref := range files {
				_, err := ing.Store.NodeByPath(t.Context(), "/archive/"+ref)
				if enabled && ref != "clip.mp4" {
					require.Error(t, err)
					assert.Contains(t, excluded, ref)
				} else {
					require.NoError(t, err)
					assert.NotContains(t, excluded, ref)
				}
			}
		})
	}
}

func TestWatcherExcludePatternsSkipFilesAndPruneDirectories(t *testing.T) {
	ing := newTestIngester(t)
	source := writeTree(t, map[string]string{"note.md": "note", ".syncthing.note.md.tmp": "partial", "a/b/x.swp": "swap", "cache-1/data.bin": "cached", "keep/real.md": "real"})
	watcher := mustWatcher(t, ing, t.TempDir(), config.WatchConfig{Name: "patterns", Source: source, Destination: "/archive", SettleTime: config.Duration(time.Second), ScanInterval: config.Duration(time.Second), ExcludePatterns: []string{".syncthing.*.tmp", "*.swp", "cache-*"}}, runTestMutation, slog.New(slog.DiscardHandler))
	var excluded, descended []string
	watcher.excluded = func(_ context.Context, ref string) error {
		excluded = append(excluded, filepath.ToSlash(ref))
		return nil
	}
	watcher.beforeDescend = func(ref string) { descended = append(descended, filepath.ToSlash(ref)) }
	root := openWatcherRoot(t, watcher)
	at := time.Unix(1_700_000_000, 0)
	require.NoError(t, scanWatcherAt(t.Context(), watcher, root, at))
	require.NoError(t, scanWatcherAt(t.Context(), watcher, root, at.Add(time.Second)))
	for _, ref := range []string{"note.md", "keep/real.md"} {
		mustNodeAt(t, ing.Store, "/archive/"+ref)
	}
	for _, ref := range []string{".syncthing.note.md.tmp", "a/b/x.swp", "cache-1"} {
		assert.Contains(t, excluded, ref)
		_, err := ing.Store.NodeByPath(t.Context(), "/archive/"+ref)
		require.Error(t, err)
	}
	assert.NotContains(t, descended, "cache-1")
	assert.NotContains(t, excluded, "cache-1/data.bin")
}

func TestWatchTreeExcludePatternsPruneStartupTraversal(t *testing.T) {
	source := writeTree(t, map[string]string{"cache-1/inner/data.txt": "cached"})
	root, err := os.OpenRoot(source)
	require.NoError(t, err)
	defer func() { require.NoError(t, root.Close()) }()
	mount, err := watchMountForRoot(root)
	require.NoError(t, err)
	target, err := os.Stat(filepath.Join(source, "cache-1", "inner"))
	require.NoError(t, err)
	excludes, err := compileExclusions(nil, []string{"cache-*"})
	require.NoError(t, err)
	var descended []string
	contains, err := watchTreeContainsAnyDirectory(t.Context(), root, mount, []fs.FileInfo{target}, excludes, "", func(rel string) { descended = append(descended, rel) })
	require.NoError(t, err)
	assert.False(t, contains)
	assert.NotContains(t, descended, "cache-1")
}

func TestWatchCaptureOnChangeAdmission(t *testing.T) {
	for _, tc := range []struct {
		name       string
		prompt     bool
		minimumAge time.Duration
		retry      bool
	}{
		{name: "prompt", prompt: true},
		{name: "settled"},
		{name: "prompt minimum age", prompt: true, minimumAge: time.Hour},
		{name: "prompt transient retry", prompt: true, retry: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ing := newTestIngester(t)
			source := writeTree(t, map[string]string{"notes.txt": "first"})
			pathname := filepath.Join(source, "notes.txt")
			attempts := 0
			watcher := mustWatcher(t, ing, t.TempDir(), config.WatchConfig{
				Name: "notes", Source: source, Destination: "/archive", CaptureOnChange: tc.prompt,
				SettleTime: config.Duration(10 * time.Second), MinimumAge: config.Duration(tc.minimumAge), ScanInterval: config.Duration(time.Hour),
			}, func(_ context.Context, fn func() error) error {
				attempts++
				if tc.retry && attempts == 1 {
					return ErrRetryLater
				}
				return fn()
			}, slog.New(slog.DiscardHandler))
			root := openWatcherRoot(t, watcher)
			now := time.Now().Add(2 * time.Hour)
			if tc.minimumAge > 0 {
				now = time.Now()
			}
			require.NoError(t, scanWatcherAt(t.Context(), watcher, root, now))
			_, err := ing.Store.NodeByPath(t.Context(), "/archive/notes.txt")
			if !tc.prompt || tc.minimumAge > 0 || tc.retry {
				require.ErrorIs(t, err, corestore.ErrNotFound)
			} else {
				require.NoError(t, err)
			}
			if tc.retry {
				now = now.Add(time.Second)
				require.NoError(t, scanWatcherAt(t.Context(), watcher, root, now))
			}
			if tc.minimumAge > 0 {
				now = time.Now().Add(3 * time.Hour)
				require.NoError(t, scanWatcherAt(t.Context(), watcher, root, now))
			} else if !tc.prompt {
				now = now.Add(10 * time.Second)
				require.NoError(t, scanWatcherAt(t.Context(), watcher, root, now))
			}
			first := mustNodeAt(t, ing.Store, "/archive/notes.txt")
			rewriteSourceWithRestoredMtime(t, pathname, []byte("other"))
			if tc.minimumAge > 0 {
				require.NoError(t, os.Chtimes(pathname, now, now))
			}
			now = now.Add(time.Second)
			require.NoError(t, scanWatcherAt(t.Context(), watcher, root, now))
			_, count := mustContentVersions(t, ing.Store, first.ID)
			if tc.prompt && tc.minimumAge == 0 {
				require.Equal(t, 2, count)
			} else {
				require.Equal(t, 1, count)
			}
			if count == 1 {
				now = now.Add(10*time.Second + tc.minimumAge)
				require.NoError(t, scanWatcherAt(t.Context(), watcher, root, now))
			}
			second := mustNodeAt(t, ing.Store, "/archive/notes.txt")
			require.Equal(t, first.ID, second.ID)
			require.NotEqual(t, first.CurrentVersionID, second.CurrentVersionID)
			require.NoError(t, scanWatcherAt(t.Context(), watcher, root, now))
			_, count = mustContentVersions(t, ing.Store, first.ID)
			require.Equal(t, 2, count)
		})
	}
}

func TestPromptWatchDirtyHintsStayConfined(t *testing.T) {
	ing := newTestIngester(t)
	source := writeTree(t, map[string]string{"safe.txt": "safe", "blocked.txt": "blocked"})
	outside := writeTree(t, map[string]string{"secret.txt": "outside"})
	if err := os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(source, "link.txt")); err != nil {
		t.Skipf("symlink creation unavailable: %v", err)
	}
	watcher := mustWatcher(t, ing, t.TempDir(), config.WatchConfig{
		Name: "notes", Source: source, Destination: "/archive", CaptureOnChange: true,
		SettleTime: config.Duration(time.Hour), ScanInterval: config.Duration(time.Hour),
		Exclude: []string{"blocked.txt"},
	}, runTestMutation, slog.New(slog.DiscardHandler))
	root := openWatcherRoot(t, watcher)
	requireScanComplete(t, checkedScan(watcher.scanWithHints(t.Context(), root, watchScanHints{Reconcile: true})))
	requireScanComplete(t, checkedScan(watcher.scanWithHints(t.Context(), root, watchScanHints{
		Dirty: map[string]struct{}{"blocked.txt": {}, "link.txt": {}},
	})))
	for _, ref := range []string{"blocked.txt", "link.txt", "secret.txt"} {
		_, err := ing.Store.NodeByPath(t.Context(), "/archive/"+ref)
		require.ErrorIs(t, err, corestore.ErrNotFound)
	}
	renameWatcherRoot(t, root, source+"-moved")
	require.NoError(t, os.Symlink(outside, source))
	requireScanErrorIs(t, checkedScan(watcher.scanWithHints(t.Context(), root, watchScanHints{
		Dirty: map[string]struct{}{"safe.txt": {}},
	})), ErrSourceChanged)
	_, err := ing.Store.NodeByPath(t.Context(), "/archive/secret.txt")
	require.ErrorIs(t, err, corestore.ErrNotFound)
}

func TestPromptWatchDirtyUnchangedSourcePreservesManualHeadAcrossRestart(t *testing.T) {
	ing := newTestIngester(t)
	source := writeTree(t, map[string]string{"notes.txt": "source"})
	cfg := config.WatchConfig{Name: "notes", Source: source, Destination: "/archive",
		CaptureOnChange: true, SettleTime: config.Duration(time.Hour), ScanInterval: config.Duration(time.Hour)}
	watcher := mustWatcher(t, ing, t.TempDir(), cfg, runTestMutation, slog.New(slog.DiscardHandler))
	root := openWatcherRoot(t, watcher)
	require.NoError(t, watcher.scan(t.Context(), root))
	node := mustNodeAt(t, ing.Store, "/archive/notes.txt")
	hash, size, err := ing.Blobs.WriteContext(t.Context(), strings.NewReader("manual"))
	require.NoError(t, err)
	manual, _, err := ing.Store.ReplaceContent(t.Context(), node.ID, node.Revision, hash, size, "text/plain")
	require.NoError(t, err)
	requireScanComplete(t, checkedScan(watcher.scanWithHints(t.Context(), root, watchScanHints{
		Dirty: map[string]struct{}{"notes.txt": {}},
	})))
	after, err := ing.Store.NodeByID(t.Context(), node.ID)
	require.NoError(t, err)
	require.Equal(t, manual, after)
	restarted := mustWatcher(t, ing, t.TempDir(), cfg, runTestMutation, slog.New(slog.DiscardHandler))
	nextRoot := openWatcherRoot(t, restarted)
	require.NoError(t, restarted.scan(t.Context(), nextRoot))
	after, err = ing.Store.NodeByID(t.Context(), node.ID)
	require.NoError(t, err)
	require.Equal(t, manual, after)
}

func TestWatcherLiveRenameKeepsNodeAndHistory(t *testing.T) {
	ing := newTestIngester(t)
	source := writeTree(t, map[string]string{"draft.md": "first"})
	requireRenameEvidence(t, filepath.Join(source, "draft.md"))
	watcher := mustWatcher(t, ing, t.TempDir(), config.WatchConfig{Name: "notes", Source: source, Destination: "/archive", SettleTime: config.Duration(10 * time.Second), ScanInterval: config.Duration(time.Second)}, runTestMutation, slog.New(slog.DiscardHandler))
	root := openWatcherRoot(t, watcher)
	at := time.Unix(1700000000, 0)
	require.NoError(t, scanWatcherAt(t.Context(), watcher, root, at))
	require.NoError(t, scanWatcherAt(t.Context(), watcher, root, at.Add(10*time.Second)))
	original := mustNodeAt(t, ing.Store, "/archive/draft.md")
	require.NoError(t, os.Mkdir(filepath.Join(source, "notes"), 0o755))
	require.NoError(t, os.Rename(filepath.Join(source, "draft.md"), filepath.Join(source, "notes", "final.md")))
	require.NoError(t, scanWatcherAt(t.Context(), watcher, root, at.Add(11*time.Second)))
	require.NoError(t, scanWatcherAt(t.Context(), watcher, root, at.Add(21*time.Second)))
	cursors := mustPushCursors(t, ing.Store)
	require.Len(t, cursors, 1)
	assert.Equal(t, "notes/final.md", cursors[0].Ref)
	assert.Equal(t, original.ID, cursors[0].NodeID)
	_, total := mustContentVersions(t, ing.Store, original.ID)
	assert.Equal(t, 1, total)
	require.NoError(t, os.WriteFile(filepath.Join(source, "notes", "final.md"), []byte("second"), 0o644))
	require.NoError(t, scanWatcherAt(t.Context(), watcher, root, at.Add(22*time.Second)))
	require.NoError(t, scanWatcherAt(t.Context(), watcher, root, at.Add(32*time.Second)))
	_, total = mustContentVersions(t, ing.Store, original.ID)
	assert.Equal(t, 2, total)
	versions, _ := mustContentVersions(t, ing.Store, original.ID)
	bytesByVersion := make(map[string]string)
	for _, version := range versions {
		reader, openErr := ing.Blobs.OpenContext(t.Context(), version.BlobHash)
		require.NoError(t, openErr)
		data, readErr := io.ReadAll(reader)
		require.NoError(t, readErr)
		require.NoError(t, reader.Close())
		bytesByVersion[version.ID] = string(data)
	}
	assert.Equal(t, "first", bytesByVersion[original.CurrentVersionID])
	cfg := watcher.config
	restarted := mustWatcher(t, ing, t.TempDir(), cfg, runTestMutation, slog.New(slog.DiscardHandler))
	nextRoot := openWatcherRoot(t, restarted)
	require.NoError(t, scanWatcherAt(t.Context(), restarted, nextRoot, at.Add(40*time.Second)))
	require.NoError(t, scanWatcherAt(t.Context(), restarted, nextRoot, at.Add(50*time.Second)))
	cursors = mustPushCursors(t, ing.Store)
	require.Len(t, cursors, 1)
	assert.Equal(t, original.ID, cursors[0].NodeID)
	_, total = mustContentVersions(t, ing.Store, original.ID)
	assert.Equal(t, 2, total)
}

func TestWatcherRenameAndEditBeforeFirstScanKeepsNode(t *testing.T) {
	ing := newTestIngester(t)
	source := writeTree(t, map[string]string{"draft.md": "first"})
	requireRenameEvidence(t, filepath.Join(source, "draft.md"))
	watcher := mustWatcher(t, ing, t.TempDir(), config.WatchConfig{
		Name: "notes", Source: source, Destination: "/archive",
		SettleTime: config.Duration(10 * time.Second), ScanInterval: config.Duration(time.Second),
	}, runTestMutation, slog.New(slog.DiscardHandler))
	root := openWatcherRoot(t, watcher)
	at := time.Unix(1700000000, 0)
	require.NoError(t, scanWatcherAt(t.Context(), watcher, root, at))
	require.NoError(t, scanWatcherAt(t.Context(), watcher, root, at.Add(10*time.Second)))
	original := mustNodeAt(t, ing.Store, "/archive/draft.md")
	require.NoError(t, os.Rename(filepath.Join(source, "draft.md"), filepath.Join(source, "final.md")))
	require.NoError(t, os.WriteFile(filepath.Join(source, "final.md"), []byte("second longer"), 0o644))
	require.NoError(t, scanWatcherAt(t.Context(), watcher, root, at.Add(11*time.Second)))
	require.NoError(t, scanWatcherAt(t.Context(), watcher, root, at.Add(21*time.Second)))
	cursors := mustPushCursors(t, ing.Store)
	require.Len(t, cursors, 1)
	assert.Equal(t, original.ID, cursors[0].NodeID)
	assert.Equal(t, "final.md", cursors[0].Ref)
	_, total := mustContentVersions(t, ing.Store, original.ID)
	assert.Equal(t, 2, total)
}

func TestWatcherMarksUpdatedDocumentByCurrentName(t *testing.T) {
	ctx := t.Context()
	ing := newTestIngester(t)
	source := writeTree(t, map[string]string{"draft.txt": "first"})
	cfg := config.WatchConfig{Name: "inbox", Source: source, Destination: "/archive"}
	w, err := NewWatcher(ing, t.TempDir(), cfg, runTestMutation, slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	root := openWatcherRoot(t, w)
	require.NoError(t, w.scan(ctx, root))
	node, err := ing.Store.NodeByPath(ctx, "/archive/draft.txt")
	require.NoError(t, err)
	_, _, err = ing.Store.Move(ctx, node.ID, ing.Store.RootID(), "report.pdf", node.Revision)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(source, "draft.txt"), []byte("updated contents"), 0o644))
	w.QueueImport = func(_ context.Context, _, name string) bool { return name == "report.pdf" }
	w.AfterImport = func(context.Context, corestore.Node) error { return errors.New("queue unavailable") }
	require.NoError(t, w.scan(ctx, root))
	pending, err := ing.Store.PendingWatchImports(ctx, cfg.Name)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	require.Equal(t, "report.pdf", pending[0].Name)
}

func TestWatcherShutdownKeepsOnlyUnqueuedImports(t *testing.T) {
	ing := newTestIngester(t)
	source := writeTree(t, map[string]string{"a.txt": "first", "b.txt": "second"})
	cfg := config.WatchConfig{Name: "inbox", Source: source, Destination: "/archive"}
	w, err := NewWatcher(ing, t.TempDir(), cfg, runTestMutation, slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	w.QueueImport = func(context.Context, string, string) bool { return true }
	w.AfterImport = func(context.Context, corestore.Node) error { return errors.New("queue unavailable") }
	require.NoError(t, w.scan(t.Context(), openWatcherRoot(t, w)))

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var queued int64
	w.AfterImport = func(_ context.Context, node corestore.Node) error {
		queued = node.ID
		cancel()
		return nil
	}
	require.ErrorIs(t, w.Run(ctx), context.Canceled)
	require.NotZero(t, queued)
	pending, err := ing.Store.PendingWatchImports(t.Context(), cfg.Name)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	require.NotEqual(t, queued, pending[0].ID)
}

func TestWatcherResumesPendingImports(t *testing.T) {
	unavailable := errors.New("queue unavailable")
	for _, tc := range []struct {
		name      string
		admission error
	}{
		{"retry", unavailable},
		{"without consent", unavailable},
		{"queued", nil},
		{"terminal", processingstore.ErrRenditionJobTerminal},
		{"operator required", processingstore.ErrRenditionJobOperatorRequired},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ing := newTestIngester(t)
				source := writeTree(t, map[string]string{"a.pdf": "%PDF-1.4 first"})
				cfg := config.WatchConfig{Name: "inbox", Source: source, Destination: "/archive", ScanInterval: config.Duration(time.Second)}
				consent := tc.name != "without consent"
				newWatcher := func() *Watcher {
					t.Helper()
					w, err := NewWatcher(ing, t.TempDir(), cfg, runTestMutation, slog.New(slog.DiscardHandler))
					require.NoError(t, err)
					w.QueueImport = func(context.Context, string, string) bool { return consent }
					return w
				}
				w := newWatcher()
				var imported []corestore.Node
				w.AfterImport = func(_ context.Context, node corestore.Node) error {
					imported = append(imported, node)
					return tc.admission
				}
				require.NoError(t, w.scan(t.Context(), openWatcherRoot(t, w)))
				require.Len(t, imported, 1)
				consent = true
				cfg.Source = filepath.Join(t.TempDir(), "offline")
				restart := func() []corestore.Node {
					t.Helper()
					w := newWatcher()
					var offered []corestore.Node
					w.AfterImport = func(_ context.Context, node corestore.Node) error {
						offered = append(offered, node)
						if len(offered) == 1 {
							return unavailable
						}
						return nil
					}
					require.ErrorContains(t, w.Run(t.Context()), "opening watch")
					return offered
				}
				if tc.name == "retry" {
					require.Equal(t, []corestore.Node{imported[0], imported[0]}, restart())
				}
				require.Empty(t, restart())
			})
		})
	}
}

func TestWatcherAfterImportKeepsCommittedVersionAndScannerStatus(t *testing.T) {
	ing := newTestIngester(t)
	source := writeTree(t, map[string]string{"report.txt": "first"})
	inside := false
	watcher := mustWatcher(t, ing, t.TempDir(), config.WatchConfig{
		Name: "inbox", Source: source, Destination: "/inbox", CaptureOnChange: true,
	}, func(_ context.Context, fn func() error) error {
		inside = true
		defer func() { inside = false }()
		return fn()
	}, slog.New(slog.DiscardHandler))
	var imported []corestore.Node
	watcher.AfterImport = func(ctx context.Context, node corestore.Node) error {
		require.False(t, inside)
		version, err := ing.Store.ContentVersionByID(ctx, node.CurrentVersionID)
		require.NoError(t, err)
		require.Equal(t, node.ID, version.NodeID)
		imported = append(imported, node)
		if len(imported) == 1 {
			return errors.New("synthetic queue unavailable")
		}
		return nil
	}
	root := openWatcherRoot(t, watcher)
	require.NoError(t, watcher.scan(t.Context(), root))
	require.Len(t, imported, 1)
	require.NoError(t, watcher.scan(t.Context(), root))
	require.Len(t, imported, 2)
	require.Equal(t, imported[0].CurrentVersionID, imported[1].CurrentVersionID)
	require.NoError(t, os.WriteFile(filepath.Join(source, "report.txt"), []byte("second version"), 0600))
	require.NoError(t, watcher.scan(t.Context(), root))
	require.Len(t, imported, 3)
	require.Equal(t, imported[0].ID, imported[2].ID)
	require.NotEqual(t, imported[0].CurrentVersionID, imported[2].CurrentVersionID)
}

func TestWatcherAdmissionRetriesArePacedAndSuperseded(t *testing.T) {
	ing := newTestIngester(t)
	source := writeTree(t, map[string]string{"a.txt": "first a", "b.txt": "first b"})
	watcher := mustWatcher(t, ing, t.TempDir(), config.WatchConfig{
		Name: "inbox", Source: source, Destination: "/inbox", CaptureOnChange: true,
	}, runTestMutation, slog.New(slog.DiscardHandler))
	now := time.Now()
	watcher.now = func() time.Time { return now }
	var calls []corestore.Node
	finished := make(map[int64]time.Time)
	watcher.AfterImport = func(_ context.Context, node corestore.Node) error {
		calls = append(calls, node)
		if len(calls) == 3 || len(calls) == 4 {
			now = now.Add(time.Second)
		}
		finished[node.ID] = now
		return errors.New("queue unavailable")
	}
	root := openWatcherRoot(t, watcher)
	require.NoError(t, watcher.scan(t.Context(), root))
	require.Len(t, calls, 2)
	hints := watchScanHints{Dirty: map[string]struct{}{"unrelated.txt": {}}}
	requireScanComplete(t, checkedScan(watcher.scanWithHints(t.Context(), root, hints)))
	require.Len(t, calls, 4)
	for id, pending := range watcher.admissions {
		require.Equal(t, finished[id].Add(5*time.Second), pending.next)
	}
	for range 4 {
		requireScanComplete(t, checkedScan(watcher.scanWithHints(t.Context(), root, hints)))
	}
	require.Len(t, calls, 4)
	first := calls[0]
	require.NoError(t, os.WriteFile(filepath.Join(source, "a.txt"), []byte("second a"), 0o600))
	require.NoError(t, watcher.scan(t.Context(), root))
	require.Len(t, calls, 5)
	require.Equal(t, first.ID, calls[4].ID)
	require.NotEqual(t, first.CurrentVersionID, calls[4].CurrentVersionID)
	requireScanComplete(t, checkedScan(watcher.scanWithHints(t.Context(), root, hints)))
	require.Len(t, calls, 6)
	require.Equal(t, calls[4].CurrentVersionID, calls[5].CurrentVersionID)
	now = now.Add(5 * time.Second)
	require.NoError(t, watcher.scan(t.Context(), root))
	require.Len(t, calls, 8)
}

func TestWatcherTagsImportedFiles(t *testing.T) {
	watcher, root, ing, source, _ := watcherFinalPair(t)
	receipts, err := ing.Store.CreateTag(t.Context(), "receipts")
	require.NoError(t, err)
	watcher.config.Tags = []string{"receipts"}
	require.NoError(t, os.WriteFile(filepath.Join(source, "receipt.txt"), []byte("first"), 0o600))
	require.NoError(t, watcher.scan(t.Context(), root))
	node := mustNodeAt(t, ing.Store, "/archive/receipt.txt")
	tags, total, err := ing.Store.NodeTags(t.Context(), node.ID, 10, 0)
	require.NoError(t, err)
	require.Equal(t, 1, total)
	assert.Equal(t, "receipts", tags[0].Name)
	_, err = ing.Store.UnassignTag(t.Context(), receipts.ID, node.ID, node.Revision)
	require.NoError(t, err)
	_, err = ing.Store.DeleteTag(t.Context(), receipts.ID, corestore.UnconditionalRev)
	require.NoError(t, err)
	// A fresh watcher must recognize existing imports from stored membership.
	watcher = mustWatcher(t, ing, t.TempDir(), watcher.config, runTestMutation, slog.New(slog.DiscardHandler))
	root = openWatcherRoot(t, watcher)
	pendingContents := []string{"new receipt", "rewritten pending receipt"}
	for i, content := range []string{"second version", "third distinct version"} {
		require.NoError(t, os.WriteFile(filepath.Join(source, "new.txt"), []byte(pendingContents[i]), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(source, "receipt.txt"), []byte(content), 0o600))
		require.NoError(t, watcher.scan(t.Context(), root))
		_, versions := mustContentVersions(t, ing.Store, node.ID)
		assert.Equal(t, i+2, versions, "each edit must be recorded while new imports are blocked")
		_, err = ing.Store.NodeByPath(t.Context(), "/archive/new.txt")
		require.ErrorIs(t, err, corestore.ErrNotFound)
		loose, err := ing.Blobs.ListDetailed(t.Context())
		require.NoError(t, err)
		assert.NotContains(t, loose, fmt.Sprintf("%x", sha256.Sum256([]byte(pendingContents[i]))), "rejected source must not publish a loose blob")
	}
	_, err = ing.Store.CreateTag(t.Context(), "receipts")
	require.NoError(t, err)
	require.NoError(t, watcher.scan(t.Context(), root))
	imported := mustNodeAt(t, ing.Store, "/archive/new.txt")
	tags, total, err = ing.Store.NodeTags(t.Context(), imported.ID, 10, 0)
	require.NoError(t, err)
	require.Equal(t, 1, total)
	assert.Equal(t, "receipts", tags[0].Name)
	_, total, err = ing.Store.NodeTags(t.Context(), node.ID, 10, 0)
	require.NoError(t, err)
	require.Zero(t, total)
}

func TestWatcherReportsFilesHeldForUnavailableTag(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ing := newTestIngester(t)
		source := writeTree(t, map[string]string{"scan.txt": "first"})
		watcher := mustWatcher(t, ing, t.TempDir(), config.WatchConfig{
			Name: "notes", Source: source, Destination: "/archive", Tags: []string{"receipts", "tax"},
			SettleTime: config.Duration(1500 * time.Millisecond),
		}, runTestMutation, slog.New(slog.DiscardHandler))
		next, logs := stepWatcherFinalRunner(t, watcher, openWatcherRoot(t, watcher))
		require.Empty(t, next().Error)
		require.Empty(t, next().Error)
		const unavailable = `tag "receipts" is unavailable`
		const summary = `New files are held: tag "receipts" is unavailable.`
		held := next()
		require.Equal(t, unavailable, held.Error)
		require.Equal(t, summary, held.ErrorSummary)
		// Renaming the held file restarts its settling, not the hold.
		renamed := filepath.Join(source, "renamed.txt")
		require.NoError(t, os.Rename(filepath.Join(source, "scan.txt"), renamed))
		require.Equal(t, unavailable, next().Error)
		// Windows and root ignore the mode, so the file stays readable there.
		if runtime.GOOS != "windows" && os.Geteuid() != 0 {
			require.NoError(t, os.Chmod(renamed, 0))
			t.Cleanup(func() { _ = os.Chmod(renamed, 0o600) })
			// The unreadable file's summary doesn't hide the tag.
			unreadable := next()
			require.Contains(t, unreadable.Error, unavailable)
			require.Equal(t, summary+" "+watchBlockedFilesSummary, unreadable.ErrorSummary)
			require.NoError(t, os.Chmod(renamed, 0o600))
		}
		require.Equal(t, unavailable, next().Error)
		require.Equal(t, unavailable, next().Error)
		require.Equal(t, 1, strings.Count(logs.String(), "holding new files"), logs.String())
		_, err := ing.Store.CreateTag(t.Context(), "receipts")
		require.NoError(t, err)
		// A file that is settling again isn't retried, yet the error moves on
		// to the tag that is still missing.
		require.NoError(t, os.Rename(renamed, filepath.Join(source, "settling.txt")))
		stillHeld := next()
		require.Equal(t, `tag "tax" is unavailable`, stillHeld.Error)
		require.Equal(t, `New files are held: tag "tax" is unavailable.`, stillHeld.ErrorSummary)
		require.Equal(t, 1, strings.Count(logs.String(), "holding new files"), logs.String())
		_, err = ing.Store.CreateTag(t.Context(), "tax")
		require.NoError(t, err)
		require.Empty(t, next().Error)
		next()
		mustNodeAt(t, ing.Store, "/archive/settling.txt")
	})
}

func TestWatcherTagHoldKeepsOtherFailuresInSummary(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ing := newTestIngester(t)
		source := writeTree(t, map[string]string{"scan.txt": "first"})
		watcher := mustWatcher(t, ing, t.TempDir(), config.WatchConfig{
			Name: "notes", Source: source, Destination: "/archive", Tags: []string{"receipts"},
			CaptureOnChange: true,
		}, runTestMutation, slog.New(slog.DiscardHandler))
		step, _ := stepWatcherFinalRunner(t, watcher, openWatcherRoot(t, watcher))
		const held = `New files are held: tag "receipts" is unavailable.`
		require.Equal(t, held, step().ErrorSummary)
		watcher.notificationErr = errors.New("synthetic notification failure")
		require.Equal(t, held+" Another watch error occurred; inspect with the Docbank CLI for details.",
			step().ErrorSummary)
	})
}

func TestOnlyHeldWatchErrorsKeepsJoinedFailures(t *testing.T) {
	missing := &corestore.TagResolutionError{Name: "receipts", Err: corestore.ErrNotFound}
	cleanup := errors.New("cleaning loose blob abc: permission denied")
	assert.True(t, onlyHeldWatchErrors(fmt.Errorf("importing a.txt: %w", errors.Join(missing))))
	assert.False(t, onlyHeldWatchErrors(fmt.Errorf("importing a.txt: %w", errors.Join(missing, cleanup))))
	assert.False(t, onlyHeldWatchErrors(errors.Join(corestore.ErrWatchSourceTrashed, cleanup)))
	assert.False(t, onlyHeldWatchErrors(errors.Join(corestore.ErrExists, cleanup)))
	assert.False(t, onlyHeldWatchErrors(cleanup))
}

func TestWatcherMissingTagAndTrashedTarget(t *testing.T) {
	watcher, root, ing, source, _ := watcherFinalPair(t)
	ctx := t.Context()
	tag, err := ing.Store.CreateTag(ctx, "receipts")
	require.NoError(t, err)
	watcher.config.Tags = []string{"receipts"}
	require.NoError(t, os.WriteFile(filepath.Join(source, "a.txt"), []byte("first"), 0o600))
	require.NoError(t, watcher.scan(ctx, root))
	node := mustNodeAt(t, ing.Store, "/archive/a.txt")
	_, _, err = ing.Store.Trash(ctx, node.ID, node.Revision)
	require.NoError(t, err)
	_, err = ing.Store.DeleteTag(ctx, tag.ID, corestore.UnconditionalRev)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(source, "a.txt"), []byte("second version"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(source, "new.txt"), []byte("new receipt"), 0o600))
	require.NoError(t, watcher.scan(ctx, root))
	_, err = ing.Store.NodeByPath(ctx, "/archive/new.txt")
	require.ErrorIs(t, err, corestore.ErrNotFound)
}

func TestWatcherRetriesTrashedTarget(t *testing.T) {
	watcher, root, ing, source, sibling := watcherFinalPair(t)
	ctx := t.Context()
	node := mustNodeAt(t, ing.Store, "/archive/a.md")
	trashed, _, err := ing.Store.Trash(ctx, node.ID, node.Revision)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(source, "a.md"), []byte("second version"), 0o600))
	var log bytes.Buffer
	watcher.logger = slog.New(slog.NewTextHandler(&log, nil))
	require.NoError(t, watcher.scan(ctx, root))
	require.Contains(t, log.String(), "level=WARN")
	require.Contains(t, log.String(), "a.md")
	require.NoError(t, os.WriteFile(filepath.Join(source, "b.md"), []byte("edited sibling"), 0o600))
	require.NoError(t, watcher.scan(ctx, root))
	requireSiblingVersions(t, ing, sibling, 2)

	watcher = mustWatcher(t, ing, t.TempDir(), watcher.config, runTestMutation, watcher.logger)
	root = openWatcherRoot(t, watcher)
	require.NoError(t, os.WriteFile(filepath.Join(source, "new.md"), []byte("new"), 0o600))
	now := time.Now()
	require.NoError(t, scanWatcherAt(ctx, watcher, root, now))
	mustNodeAt(t, ing.Store, "/archive/new.md")
	_, err = ing.Store.NodeByPath(ctx, "/archive/a.md")
	require.ErrorIs(t, err, corestore.ErrNotFound)
	restored, _, err := ing.Store.Restore(ctx, node.ID, trashed.Revision)
	require.NoError(t, err)
	require.Equal(t, node.CurrentVersionID, restored.CurrentVersionID)
	require.NoError(t, scanWatcherAt(ctx, watcher, root, now.Add(time.Minute)))
	updated := mustNodeAt(t, ing.Store, "/archive/a.md")
	require.Equal(t, node.ID, updated.ID)
	require.NotEqual(t, node.CurrentVersionID, updated.CurrentVersionID)
}

// After a restart, unchanged watched files write no staging copy, and a file
// edited while the daemon was down still imports its new bytes.
func TestWatcherRestartDoesNotStageUnchangedContent(t *testing.T) {
	fixture := newTestIngesterFixture(t, blob.Options{})
	ing := fixture.Ingester
	_, paths := randomTree(t, 5, 8<<20)
	source := filepath.Dir(paths[0])
	cfg := config.WatchConfig{
		Name: "videos", Source: source, Destination: "/archive",
		SettleTime: config.Duration(10 * time.Second), ScanInterval: config.Duration(time.Second),
	}
	at := time.Unix(1_700_000_000, 0)
	lookups := 0
	scanFresh := func() {
		t.Helper()
		watcher := mustWatcher(t, ing, t.TempDir(), cfg, runTestMutation, slog.New(slog.DiscardHandler))
		watcher.QueueImport = func(context.Context, string, string) bool { lookups++; return false }
		root := openWatcherRoot(t, watcher)
		require.NoError(t, scanWatcherAt(t.Context(), watcher, root, at))
		at = at.Add(10 * time.Second)
		require.NoError(t, scanWatcherAt(t.Context(), watcher, root, at))
		require.Len(t, watcher.observations, len(paths))
		for _, observation := range watcher.observations {
			require.True(t, observation.processed)
		}
		at = at.Add(time.Second)
	}
	scanFresh()
	require.Equal(t, len(paths), lookups)
	edited := paths[0]
	destination := "/archive/" + filepath.Base(edited)
	before := mustNodeAt(t, ing.Store, destination)

	restore := blockStaging(t, fixture.staging)
	scanFresh()
	require.Equal(t, len(paths), lookups)
	unchanged := mustNodeAt(t, ing.Store, destination)
	assert.Equal(t, before, unchanged)
	restore()

	info, err := os.Stat(edited)
	require.NoError(t, err)
	replacement := make([]byte, info.Size())
	_, err = rand.Read(replacement)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(edited, replacement, 0o644))
	require.NoError(t, os.Chtimes(edited, info.ModTime(), info.ModTime()))
	scanFresh()
	require.Equal(t, len(paths)+1, lookups)
	after := mustNodeAt(t, ing.Store, destination)
	assert.Equal(t, before.Revision+1, after.Revision)
	reader, err := ing.Blobs.OpenContext(t.Context(), after.BlobHash)
	require.NoError(t, err)
	data, err := io.ReadAll(reader)
	require.NoError(t, err)
	require.NoError(t, reader.Close())
	assert.Equal(t, replacement, data)
}

func TestWatcherVaultPermissionDoesNotReportSourceAccess(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("directory permissions cannot be restricted with chmod")
	}
	fixture := newTestIngesterFixture(t, blob.Options{})
	source := writeTree(t, map[string]string{"report.txt": "report"})
	watcher := mustWatcher(t, fixture.Ingester, t.TempDir(), config.WatchConfig{
		Name: "inbox", Source: source, Destination: "/archive",
		SettleTime: config.Duration(time.Second), ScanInterval: config.Duration(time.Second),
	}, runTestMutation, slog.New(slog.DiscardHandler))
	root := openWatcherRoot(t, watcher)
	at := time.Unix(1_700_000_000, 0)
	require.NoError(t, scanWatcherAt(t.Context(), watcher, root, at))
	require.NoError(t, os.Chmod(fixture.staging, 0o500))
	t.Cleanup(func() { _ = os.Chmod(fixture.staging, 0o700) })
	err := scanWatcherAt(t.Context(), watcher, root, at.Add(time.Second))
	require.ErrorIs(t, err, fs.ErrPermission)
	assert.Contains(t, err.Error(), "storing content")
	assert.NotContains(t, err.Error(), watchAccessHint)
}

func TestWatcherMutationPermissionDoesNotReportSourceAccess(t *testing.T) {
	ing := newTestIngester(t)
	files := map[string]string{"a.txt": "first"}
	for i := range localBatchSize {
		files[fmt.Sprintf("b%02d.txt", i)] = "second"
	}
	source := writeTree(t, files)
	var mutations int
	watcher := mustWatcher(t, ing, t.TempDir(), config.WatchConfig{
		Name: "inbox", Source: source, Destination: "/archive", CaptureOnChange: true,
	}, func(_ context.Context, fn func() error) error {
		mutations++
		if mutations == 2 {
			return fmt.Errorf("vault mutation: %w", fs.ErrPermission)
		}
		return fn()
	}, slog.New(slog.DiscardHandler))
	root := openWatcherRoot(t, watcher)
	err := watcher.scan(t.Context(), root)
	require.ErrorIs(t, err, fs.ErrPermission)
	assert.NotContains(t, err.Error(), watchAccessHint)
	mustNodeAt(t, ing.Store, "/archive/a.txt")
}

type deniedSourceReader struct{}

func (deniedSourceReader) Read([]byte) (int, error) {
	return 0, &SourceAccessError{Err: fs.ErrPermission}
}

func TestWatcherSourceReadPermissionDuringVaultWrite(t *testing.T) {
	ing := newTestIngester(t)
	reader := io.MultiReader(strings.NewReader("initial source bytes"), deniedSourceReader{})
	_, err := ing.Blobs.WriteDetailedContext(t.Context(), reader)
	require.ErrorIs(t, err, fs.ErrPermission)
	watcher := &Watcher{}
	err = watcher.ingestDenied(fmt.Errorf("storing content: %w", vaultWriteError{err}))
	assert.Contains(t, err.Error(), watchAccessHint)
}

func TestWatcherMissingSourceSummary(t *testing.T) {
	assertMissingSourceSummary(t, filepath.Join(t.TempDir(), "missing"))
}

func assertMissingSourceSummary(t *testing.T, source string) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		logger := slog.New(slog.DiscardHandler)
		watcher := mustWatcher(t, newTestIngester(t), t.TempDir(), config.WatchConfig{Name: "scans", Source: source, Destination: "/archive"}, runTestMutation, logger)
		s := jobs.New(t.Context(), logger)
		require.NoError(t, s.Start("watch:scans", watcher.Run))
		synctest.Wait()
		snapshot := s.Snapshot()[0]
		assert.Equal(t, jobs.StatusFailed, snapshot.Status)
		assert.Contains(t, snapshot.Error, filepath.Base(source))
		assert.Equal(t, "Source folder not found. Check the path or reconnect the drive, then restart Docbank.", snapshot.ErrorSummary)
		require.NoError(t, s.Shutdown(t.Context()))
	})
}

func TestWatcherCheckoutTraversalReportsSourceAccess(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("directory permissions cannot be restricted with chmod")
	}
	synctest.Test(t, func(t *testing.T) {
		ing := newTestIngester(t)
		source := t.TempDir()
		folder := filepath.Join(source, "restricted")
		require.NoError(t, os.Mkdir(folder, 0o700))
		require.NoError(t, os.Chmod(folder, 0))
		t.Cleanup(func() { _ = os.Chmod(folder, 0o700) })
		node, err := ing.Store.CreateFile(t.Context(), ing.Store.RootID(), "photo.jpg", strings.Repeat("a", 64), 20, "image/jpeg")
		require.NoError(t, err)
		asset, err := ing.Store.PhotoAssetForNode(t.Context(), node.ID)
		require.NoError(t, err)
		_, _, _, err = ing.Store.CreatePhotoCheckout(t.Context(), photostore.PhotoCheckoutSelection{AssetIDs: []string{asset.ID}}, t.TempDir(), "", 0)
		require.NoError(t, err)
		watcher := mustWatcher(t, ing, t.TempDir(), config.WatchConfig{Name: "access", Source: source, Destination: "/archive"}, runTestMutation, slog.New(slog.DiscardHandler))
		s := jobs.New(t.Context(), slog.New(slog.DiscardHandler))
		require.NoError(t, s.Start("watch:access", watcher.Run))
		synctest.Wait()
		snapshot := s.Snapshot()[0]
		assert.Equal(t, jobs.StatusFailed, snapshot.Status)
		assert.Contains(t, snapshot.ErrorSummary, watchAccessHint)
		assert.NotContains(t, snapshot.Error, "clear or move")
		require.NoError(t, s.Shutdown(t.Context()))
	})
}
