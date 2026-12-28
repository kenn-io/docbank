package ingest

import (
	"encoding/json/v2"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/blobtest"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/kit/packstore"
)

func secondaryIngester(t *testing.T) (ingesterTestFixture, corestore.BlobStore) {
	t.Helper()
	home := t.TempDir()
	s, err := store.Open(t.Context(), filepath.Join(home, "docbank.db"))
	require.NoError(t, err)
	secondaries, bindings := blobtest.Secondaries(t, s, home, blob.EnsureFilesystemNamespace, blob.NewFilesystemBackend, "archive")
	secondary := secondaries[0]
	registry := blob.NewRegistry(t.Context(), s.VaultID(), bindings, []blob.StoreSpec{{ID: secondary.ID, Kind: secondary.Kind, Role: secondary.Role, Lifecycle: secondary.Lifecycle, Binding: secondary.Binding, OwnershipEpoch: secondary.OwnershipEpoch}})
	return ingesterFixtureWithStore(t, s, home, blob.Options{Registry: registry}), secondary
}

func moveToSecondary(t *testing.T, ing *Ingester, secondary corestore.BlobStore, nodeID int64) {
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
