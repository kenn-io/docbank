package productionstore_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

func checkPackageIdentityIsIdempotentAndImmutable(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	request := storetest.ValidPackageRequest(t, s)
	created, err := s.CreatePackage(t.Context(), request)
	require.NoError(t, err)
	require.Equal(t, request.PackageID, created.PackageID)
	require.Equal(t, request.SnapshotID, created.SnapshotID)
	require.Equal(t, request.Volumes, created.Volumes)
	require.Equal(t, 1, created.MemberCount)
	require.NotEmpty(t, created.CreatedAt)

	read, err := s.Package(t.Context(), request.PackageID)
	require.NoError(t, err)
	require.Equal(t, created, read)
	again, err := s.CreatePackage(t.Context(), request)
	require.NoError(t, err)
	require.Equal(t, created, again)

	request.PackageName = "changed-export"
	_, err = s.CreatePackage(t.Context(), request)
	require.ErrorIs(t, err, querystore.ErrPackageConflict)
	if s.PostgresSchema == "" {
		_, err = s.DB.ExecContext(t.Context(), `UPDATE packages SET package_name='altered' WHERE package_id=$1`, request.PackageID)
		require.ErrorContains(t, err, "package identity is immutable")
	}
}

func TestPackageCreationRequiresDirectionSpecificAdmission(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	base := storetest.ValidPackageRequest(t, s)
	received := base
	received.Direction = "received"
	received.State = "importing"
	_, err := s.CreatePackage(t.Context(), received)
	require.ErrorIs(t, err, querystore.ErrPackageConflict, "received imports need their own ingest run")

	produced := base
	produced.State = "importing"
	_, err = s.CreatePackage(t.Context(), produced)
	require.ErrorIs(t, err, querystore.ErrPackageConflict, "produced packages begin sealed")
}

func checkPackagesListsStablePagesAndFiltersDirection(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	base := storetest.ValidPackageRequest(t, s)
	ids := []string{
		"00000000-0000-4000-8000-000000000001",
		"00000000-0000-4000-8000-000000000002",
		"00000000-0000-4000-8000-000000000003",
	}
	for _, id := range ids {
		request := base
		request.PackageID = id
		_, err := s.CreatePackage(t.Context(), request)
		require.NoError(t, err)
	}
	first, err := s.Packages(t.Context(), "produced", "", 2)
	require.NoError(t, err)
	require.Len(t, first, 2)
	require.Equal(t, ids[0], first[0].PackageID)
	require.Equal(t, ids[1], first[1].PackageID)
	second, err := s.Packages(t.Context(), "produced", first[1].PackageID, 2)
	require.NoError(t, err)
	require.Len(t, second, 1)
	require.Equal(t, ids[2], second[0].PackageID)
	none, err := s.Packages(t.Context(), "received", "", 2)
	require.NoError(t, err)
	require.Empty(t, none)
	_, err = s.Packages(t.Context(), "invalid", "", 2)
	require.ErrorIs(t, err, querystore.ErrPackageConflict)
}
