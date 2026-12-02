package ingest

import (
	"context"
	"encoding/json/v2"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/blobtest"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/kit/packstore"
)

func secondaryIngester(t *testing.T) (ingesterTestFixture, store.BlobStore) {
	t.Helper()
	home := t.TempDir()
	s, err := store.Open(t.Context(), filepath.Join(home, "docbank.db"))
	require.NoError(t, err)
	secondaries, bindings := blobtest.Secondaries(t, s, home, blob.EnsureFilesystemNamespace, blob.NewFilesystemBackend, "archive")
	secondary := secondaries[0]
	registry := blob.NewRegistry(t.Context(), s.VaultID(), bindings, []blob.StoreSpec{{ID: secondary.ID, Kind: secondary.Kind, Role: secondary.Role, Lifecycle: secondary.Lifecycle, Binding: secondary.Binding, OwnershipEpoch: secondary.OwnershipEpoch}})
	return ingesterFixtureWithStore(t, s, home, blob.Options{Registry: registry}), secondary
}

func moveToSecondary(t *testing.T, ing *Ingester, secondary store.BlobStore, nodeID int64) {
	t.Helper()
	plan, err := ing.Store.PlanPlacement(t.Context(), store.PlacementRequest{
		TargetNodeID: nodeID, SourceStoreID: ing.Store.PrimaryBlobStoreID(), DestinationStoreID: secondary.ID, RetireSource: true,
	})
	require.NoError(t, err)
	planJSON, err := json.Marshal(plan)
	require.NoError(t, err)
	requestJSON, err := json.Marshal(plan.Request)
	require.NoError(t, err)
	op, err := ing.Store.CreateStorageOperation(t.Context(), store.StorageOperationCreate{
		Kind: "place", RequestDigest: plan.Digest, RequestJSON: string(requestJSON), PlanJSON: string(planJSON), TotalObjects: int64(len(plan.Hashes)),
	})
	require.NoError(t, err)
	require.NoError(t, (blob.PlacementRunner{Metadata: ing.Store, Blobs: ing.Blobs}).Run(t.Context(), op.ID))
	for _, hash := range plan.Hashes {
		resolution, err := ing.Store.ResolveBlobLocations(t.Context(), packstore.Hash(hash.Hash))
		require.NoError(t, err)
		require.Len(t, resolution.Candidates, 1)
		require.Equal(t, packstore.StoreID(secondary.ID), resolution.Candidates[0].StoreID)
	}
}

func TestRerunUsesSecondaryContent(t *testing.T) {
	fixture, secondary := secondaryIngester(t)
	ing := fixture.Ingester
	source, _ := randomTree(t, 5, 128<<10)
	first, err := ing.AddPaths(t.Context(), []string{source}, "/archive")
	require.NoError(t, err)
	require.Equal(t, 5, first.Added)
	node, err := ing.Store.NodeByPath(t.Context(), "/archive/"+filepath.Base(source))
	require.NoError(t, err)
	moveToSecondary(t, ing, secondary, node.ID)
	blockStaging(t, fixture.staging)
	second, err := ing.AddPaths(t.Context(), []string{source}, "/archive")
	require.NoError(t, err)
	require.Empty(t, second.Failed)
	require.Equal(t, 5, second.Skipped)
}

func TestWatcherRestartUsesSecondaryContent(t *testing.T) {
	fixture, secondary := secondaryIngester(t)
	ing := fixture.Ingester
	source, _ := randomTree(t, 5, 128<<10)
	cfg := config.WatchConfig{Name: "videos", Source: source, Destination: "/archive", SettleTime: config.Duration(time.Second), ScanInterval: config.Duration(time.Second)}
	at := time.Unix(1_700_000_000, 0)
	var completed int
	scanFresh := func() {
		t.Helper()
		watcher, err := NewWatcher(ing, t.TempDir(), cfg, func(ctx context.Context, fn func() error) error {
			err := fn()
			if err == nil {
				completed++
			}
			return err
		}, slog.New(slog.DiscardHandler))
		require.NoError(t, err)
		root := openWatcherRoot(t, watcher)
		require.NoError(t, scanWatcherAt(t.Context(), watcher, root, at))
		at = at.Add(time.Second)
		require.NoError(t, scanWatcherAt(t.Context(), watcher, root, at))
		at = at.Add(time.Second)
	}
	scanFresh()
	require.Equal(t, 5, completed)
	node, err := ing.Store.NodeByPath(t.Context(), "/archive")
	require.NoError(t, err)
	moveToSecondary(t, ing, secondary, node.ID)
	blockStaging(t, fixture.staging)
	scanFresh()
	require.Equal(t, 10, completed)
}
