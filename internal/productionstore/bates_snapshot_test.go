package productionstore_test

import (
	"strings"
	"sync"
	"testing"
	"uuid"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/productionstore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

func numberedSnapshotFixture(t *testing.T, s *store.Store) (productionstore.SnapshotSealRequest, productionstore.BatesPlanRequest) {
	t.Helper()
	node := storetest.MustFile(t, s, s.RootID(), "original.pdf", storetest.FakeHash("a1"), 123, "application/pdf")
	ns, err := s.EnsureBatesNamespace(t.Context(), "QUAL", "", 6)
	require.NoError(t, err)
	occurrence := strings.Repeat("a", 32)
	snapshot := productionstore.SnapshotSealRequest{SnapshotID: uuid.New().String(), Members: []querystore.CollectionSnapshotMember{{
		Ordinal: 1, OccurrenceID: occurrence, NodeID: node.ID, ContentVersionID: node.CurrentVersionID,
		BlobSHA256: node.BlobHash, Size: 123, FamilyID: occurrence, FamilyOrder: 1, DisplayName: node.Name,
		FrozenFieldsJSON: "{}", DocumentKind: "other", SourcePageCount: 1, SelectedSourcePages: []int{1},
		SelectedPDFSHA256: node.BlobHash, Representations: []querystore.CollectionSnapshotRepresentation{{
			OccurrenceID: occurrence, Role: "native", Status: "available", TextAuthority: "none",
			ContentVersionID: node.CurrentVersionID, BlobSHA256: node.BlobHash, Size: 123,
			MediaType: "application/pdf", VerifiedPageCount: 1}},
	}}}
	r := productionstore.BatesPlanRequest{OperationID: uuid.New().String(), NamespaceID: ns.NamespaceID,
		SnapshotID: snapshot.SnapshotID, RecipeSHA256: storetest.FakeHash("b1"), StartAt: 1,
		Pages: []productionstore.BatesPageInput{{OccurrenceID: occurrence, UnstampedSHA256: node.BlobHash,
			SourcePage: 1, VerifiedPageCount: 1}}}
	return snapshot, r
}

func TestBatesSnapshotReservationAtomic(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	snapshot, request := numberedSnapshotFixture(t, s)
	storetest.MustExec(t, s.DB, `CREATE TRIGGER refuse_test_allocation BEFORE INSERT ON bates_allocations
		BEGIN SELECT RAISE(ABORT, 'injected allocation failure'); END`)
	_, err := s.ReserveSnapshotBatesRange(t.Context(), snapshot, request)
	require.ErrorContains(t, err, "injected allocation failure")
	path := s.DBPath
	require.NoError(t, s.Close())
	s, err = store.Open(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	var count, cursor int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM collection_snapshots`).Scan(&count))
	require.Zero(t, count)
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT next_sequence FROM bates_namespace_cursors`).Scan(&cursor))
	require.Equal(t, 1, cursor)
	storetest.MustExec(t, s.DB, `DROP TRIGGER refuse_test_allocation`)
	first, err := s.ReserveSnapshotBatesRange(t.Context(), snapshot, request)
	require.NoError(t, err)
	request.OperationID, request.SnapshotID = uuid.New().String(), uuid.New().String()
	snapshot.SnapshotID = request.SnapshotID
	replay, err := s.ReserveSnapshotBatesRange(t.Context(), snapshot, request)
	require.NoError(t, err)
	require.Equal(t, first, replay)
	request.RecipeSHA256 = storetest.FakeHash("c1")
	_, err = s.ReserveSnapshotBatesRange(t.Context(), snapshot, request)
	require.ErrorIs(t, err, productionstore.ErrBatesReservationConflict)
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM collection_snapshots`).Scan(&count))
	require.Equal(t, 1, count)
}

func TestBatesSnapshotReservationConcurrent(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	other, err := store.Open(t.Context(), s.DBPath)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, other.Close()) })
	stores := []*store.Store{s, other}
	snapshot, request := numberedSnapshotFixture(t, s)
	var group sync.WaitGroup
	results := make([]productionstore.BatesAllocation, 4)
	errs := make([]error, 4)
	for i := range results {
		group.Go(func() {
			candidate, operation := snapshot, request
			operation.SnapshotID, operation.OperationID = uuid.New().String(), uuid.New().String()
			candidate.SnapshotID = operation.SnapshotID
			results[i], errs[i] = stores[i%len(stores)].ReserveSnapshotBatesRange(t.Context(), candidate, operation)
		})
	}
	group.Wait()
	for i := range results {
		require.NoError(t, errs[i])
		require.Equal(t, results[0], results[i])
	}
	var count int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM collection_snapshots`).Scan(&count))
	require.Equal(t, 1, count)
}

func checkBatesSnapshotReservationRechecksLiveSource(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	snapshot, request := numberedSnapshotFixture(t, s)
	storetest.MustTrash(t, s, snapshot.Members[0].NodeID, corestore.UnconditionalRev)
	_, err := s.ReserveSnapshotBatesRange(t.Context(), snapshot, request)
	require.ErrorIs(t, err, corestore.ErrNotFound)
	var snapshots, allocations int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM collection_snapshots`).Scan(&snapshots))
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM bates_allocations`).Scan(&allocations))
	require.Zero(t, snapshots)
	require.Zero(t, allocations)
}
