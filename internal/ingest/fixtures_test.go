package ingest

import (
	"context"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/store"
)

// The must helpers are setup steps that tests share. Each one fails the test when
// its step fails. Call the operation directly when its error is what is checked.

func mustScanWithHints(tb testing.TB, target *Watcher, root *watchRoot, hints watchScanHints) bool {
	tb.Helper()
	result, err := target.scanWithHints(tb.Context(), root, hints)
	require.NoError(tb, err)
	return result
}

// mustContentVersions returns a file's first ten versions.
func mustContentVersions(tb testing.TB, target *store.Store, nodeID int64) ([]corestore.ContentVersion, int) {
	tb.Helper()
	result1, result2, err := target.ContentVersions(tb.Context(), nodeID, 10, 0)
	require.NoError(tb, err)
	return result1, result2
}

func mustNodeAt(tb testing.TB, target *store.Store, path string) corestore.Node {
	tb.Helper()
	result, err := target.NodeByPath(tb.Context(), path)
	require.NoError(tb, err)
	return result
}

// mustPushCursors returns the first ten sources of the "notes" folder.
func mustPushCursors(tb testing.TB, target *store.Store) []store.PushCursor {
	tb.Helper()
	result, err := target.PushCursors(tb.Context(), "notes", "", 10)
	require.NoError(tb, err)
	return result
}

func mustFolderScanner(tb testing.TB, cfg config.WatchConfig, process func(context.Context, FolderFile) error, reject func(ctx context.Context, ref string, err error) error) *FolderScanner {
	tb.Helper()
	result, err := NewFolderScanner(cfg, process, reject)
	require.NoError(tb, err)
	return result
}

func mustWatcher(tb testing.TB, ing *Ingester, vaultRoot string, cfg config.WatchConfig, mutate func(context.Context, func() error) error, logger *slog.Logger) *Watcher {
	tb.Helper()
	result, err := NewWatcher(ing, vaultRoot, cfg, mutate, logger)
	require.NoError(tb, err)
	return result
}
