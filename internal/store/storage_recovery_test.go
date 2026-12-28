package store_test

import (
	"encoding/json/v2"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
	"go.kenn.io/kit/packstore"
)

func checkStorageRecoveryRejectsDestinationAuthorityChangedDuringPublication(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	secondary, err := s.PrepareSecondaryBlobStore(
		"archive", "filesystem", "archive_nas",
	)
	require.NoError(t, err)
	require.NoError(t, s.RegisterBlobStore(ctx, secondary))

	hash := storetest.FakeHash("abcd")
	storetest.MustExec(t, s.DB, `INSERT INTO blobs(hash,size,created_at) VALUES($1,4,$2)`,
		hash, corestore.NowRFC3339(),
	)
	storetest.MustExec(t, s.DB, `
		INSERT INTO blob_locations(
			blob_hash,store_id,generation,kind,encoding,stored_size,pack_eligible
		) VALUES
			($1,$2,$3,'loose','raw',4,1),
			($4,$5,$6,'loose','raw',4,1)`,
		hash, s.PrimaryStoreID, "40000000-0000-4000-8000-000000000001",
		hash, secondary.ID, "40000000-0000-4000-8000-000000000002",
	)

	plan, err := s.PlanStorageRecovery(ctx, "repair", hash, secondary.ID)
	require.NoError(t, err)
	planJSON, err := json.Marshal(plan)
	require.NoError(t, err)
	operation, err := s.CreateStorageOperation(ctx, store.StorageOperationCreate{
		Kind: "repair", RequestDigest: plan.Digest,
		RequestJSON: string(planJSON), PlanJSON: string(planJSON), TotalObjects: 1,
	})
	require.NoError(t, err)
	_, err = s.ClaimStorageOperation(ctx, operation.ID)
	require.NoError(t, err)
	require.NoError(t, s.BeginStorageRecoveryPublication(ctx, operation.ID, plan))
	require.NoError(t, s.BeginStorageRecoveryPublication(ctx, operation.ID, plan))

	storetest.MustExec(t, s.DB, `
		UPDATE blob_locations SET generation=$1
		WHERE blob_hash=$2 AND store_id=$3`,
		"40000000-0000-4000-8000-000000000003", hash, secondary.ID,
	)
	err = s.CommitStorageRecovery(ctx, operation.ID, plan, packstore.ReadLocation{
		StoreID:    packstore.StoreID(secondary.ID),
		Generation: "40000000-0000-4000-8000-000000000004",
		Loose: &packstore.LooseLocation{
			Encoding:    packstore.LooseEncodingRaw,
			LogicalSize: 4,
			StoredSize:  4,
		},
	}, `{"completed":true}`, time.Now().Add(24*time.Hour))
	require.ErrorIs(t, err, corestore.ErrStaleRevision)
}
