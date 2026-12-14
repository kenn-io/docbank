package ingest

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/store"
)

func memoryPreviewWatcher(t *testing.T, src string) *Watcher {
	t.Helper()
	src, err := filepath.EvalSymlinks(src)
	require.NoError(t, err)
	cfg := config.WatchConfig{Name: "notes", Source: src, Destination: "/notes", Memory: "preview",
		Exclude: []string{"private", "ops/local"}, ExcludePatterns: []string{"sec*"}}
	w, err := NewWatcher(newTestIngester(t), t.TempDir(), cfg, func(context.Context, func() error) error {
		t.Fatal("preview attempted a mutation")
		return nil
	}, nil)
	require.NoError(t, err)
	return w
}

func TestMemoryPreview(t *testing.T) {
	root := writeTree(t, map[string]string{
		"z.md": "z", "ops/a.MD": "a", "private/hidden.md": "h", "secret/x.md": "s",
		".tmp/x.md": "t", "a.txt": "x", "ops/local/notes.md": "private",
		"ops/#temp.md": "t", "ops/~draft.md": "d", "a.BAK.md": "b",
		"b.tmp.md": "b", "c.sync-conflict-1.md": "c",
	})
	w := memoryPreviewWatcher(t, root)
	w.beforeDescend = func(rel string) { require.Equal(t, "ops", rel) }
	p, err := w.PreviewMemory(t.Context())
	require.NoError(t, err)
	require.Equal(t, []string{"ops/a.MD", "z.md"}, p.Included)
	require.Equal(t, []string{".tmp", "a.BAK.md", "a.txt", "b.tmp.md", "c.sync-conflict-1.md",
		"ops/#temp.md", "ops/local", "ops/~draft.md", "private", "secret"}, p.Excluded)
	require.Equal(t, 15, p.EntryUnits) // twelve results, one child directory, two subscriptions
	require.Equal(t, maxWatchEntryUnits, p.EntryLimit)
	require.False(t, p.PollingExpected)
	require.Equal(t, "/notes", p.Destination)
	require.Error(t, w.Run(t.Context()))
	w.config.Memory = ""
	_, err = w.PreviewMemory(t.Context())
	require.Error(t, err)
}

func TestMemoryPreviewLinks(t *testing.T) {
	root := t.TempDir()
	other := writeTree(t, map[string]string{"private.md": "private"})
	if err := os.Symlink(other, filepath.Join(root, "linked")); err != nil {
		t.Skip(err)
	}
	require.NoError(t, os.Symlink(filepath.Join(other, "private.md"), filepath.Join(root, "file.md")))
	w := memoryPreviewWatcher(t, root)
	p, err := w.PreviewMemory(t.Context())
	require.NoError(t, err)
	require.Equal(t, []string{}, p.Included)
	require.Equal(t, []string{"file.md", "linked"}, p.Excluded)
	w.config.Source = filepath.Join(w.config.Source, "linked")
	_, err = w.PreviewMemory(t.Context())
	require.ErrorIs(t, err, ErrSourceChanged)
}

func TestMemoryPreviewProtection(t *testing.T) {
	ctx := t.Context()
	w := memoryPreviewWatcher(t, writeTree(t, map[string]string{"ops/notes.md": "A"}))
	w.ProtectMemoryPaths(filepath.Join(w.config.Source, "ops"))
	p, err := w.PreviewMemory(ctx)
	require.Error(t, err)
	require.Zero(t, p)
	w.memoryProtected = nil
	vault := w.vaultRoot
	w.vaultRoot = w.config.Source
	_, err = w.PreviewMemory(ctx)
	require.Error(t, err)
	w.vaultRoot = vault

	// A replacement between listing and descent must invalidate the entire inventory.
	w.beforeDescend = func(rel string) {
		require.NoError(t, os.Rename(filepath.Join(w.config.Source, rel), filepath.Join(w.config.Source, "other")))
		require.NoError(t, os.Mkdir(filepath.Join(w.config.Source, rel), 0700))
	}
	p, err = w.PreviewMemory(ctx)
	require.ErrorIs(t, err, ErrSourceChanged)
	require.Zero(t, p)
}

func TestMemoryPreviewRejectsCheckout(t *testing.T) {
	w := memoryPreviewWatcher(t, t.TempDir())
	ctx, s := t.Context(), w.ing.Store
	node, err := s.CreateFile(ctx, s.RootID(), "photo.jpg", strings.Repeat("a", 64), 20, "image/jpeg")
	require.NoError(t, err)
	asset, err := s.PhotoAssetForNode(ctx, node.ID)
	require.NoError(t, err)
	checkout, _, _, err := s.CreatePhotoCheckout(ctx, store.PhotoCheckoutSelection{AssetIDs: []string{asset.ID}}, w.config.Source, "", 0)
	require.NoError(t, err)
	require.True(t, checkout.DestinationReserved)
	_, err = w.PreviewMemory(ctx)
	require.ErrorContains(t, err, "overlaps")
}

func TestMemoryPreviewBudget(t *testing.T) {
	// A newline occupies two JSON bytes, plus quotes and a separator.
	p := memoryInventory{remaining: 5}
	require.NoError(t, p.charge("\n"))
	require.ErrorIs(t, p.charge("a"), ErrMemoryPreviewTooLarge)
	p.remaining = 4
	require.ErrorIs(t, p.charge("\n"), ErrMemoryPreviewTooLarge)
}

func TestMemoryPreviewDoesNotWalkUnrelatedBackup(t *testing.T) {
	w := memoryPreviewWatcher(t, writeTree(t, map[string]string{"a.md": "a"}))
	backup := writeTree(t, map[string]string{"private/archive.md": "private"})
	private := filepath.Join(backup, "private")
	if err := os.Chmod(private, 0); err != nil {
		t.Skip(err)
	}
	t.Cleanup(func() { require.NoError(t, os.Chmod(private, 0700)) })
	w.ProtectMemoryPaths(backup)
	result, err := w.PreviewMemory(t.Context())
	require.NoError(t, err)
	require.Equal(t, []string{"a.md"}, result.Included)
}
