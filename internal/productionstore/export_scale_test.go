package productionstore_test

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"uuid"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document/bundle"
	"go.kenn.io/docbank/internal/productionstore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

func seedExportMembers(tb testing.TB, s *store.Store, start, end int) []bundle.Member {
	tb.Helper()
	members := make([]bundle.Member, 0, end-start)
	for lower := start; lower < end; lower += 1000 {
		upper := min(lower+1000, end)
		require.NoError(tb, s.WithStorageTx(tb.Context(), func(tx *sql.Tx) error {
			for index := lower; index < upper; index++ {
				n, _, err := s.CreateFileTx(tb.Context(), tx, s.RootID(), fmt.Sprintf("synthetic-export-%06d.txt", index), storetest.FakeHash("e1"), 12, "text/plain")
				if err != nil {
					return err
				}
				members = append(members, bundle.Member{NodeID: n.ID, VersionID: n.CurrentVersionID, SHA256: n.BlobHash, Size: n.Size})
			}
			return nil
		}))
	}
	return members
}

func checkExportUploadMultiChunkRequiresEveryChunkAndExactDigest(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	const chunkSize = 4
	s := open(t)
	s.ExportChunkSize = chunkSize
	members := seedExportMembers(t, s, 0, chunkSize+1)
	source, err := s.CreateExportSource(t.Context(), "owner", bundle.SourceRequest{OperationID: uuid.New().String(), Kind: "upload", Total: len(members), MemberHash: productionstore.ExportMemberHash(members)}, nil)
	require.NoError(t, err)
	require.ErrorIs(t, s.PutExportChunk(t.Context(), "owner", source.ID, 0, members), bundle.ErrLimit)
	require.ErrorIs(t, s.PutExportChunk(t.Context(), "owner", source.ID, 2, members[chunkSize:]), bundle.ErrConflict)
	require.NoError(t, s.PutExportChunk(t.Context(), "owner", source.ID, 0, members[:chunkSize]))
	_, err = s.SealExportSource(t.Context(), "owner", source.ID)
	require.ErrorIs(t, err, bundle.ErrConflict)
	require.NoError(t, s.PutExportChunk(t.Context(), "owner", source.ID, 0, members[:chunkSize]))
	require.NoError(t, s.PutExportChunk(t.Context(), "owner", source.ID, 1, members[chunkSize:]))
	sealed, err := s.SealExportSource(t.Context(), "owner", source.ID)
	require.NoError(t, err)
	require.Equal(t, chunkSize+1, sealed.Total)
	require.Equal(t, source.MemberHash, sealed.MemberHash)
	storetest.MustExec(t, s.DB, `UPDATE export_sources SET expires_at='2000-01-01T00:00:00.000000000Z' WHERE id=$1`, source.ID)
	require.NoError(t, s.CleanupExportAuthority(t.Context()))
	var retained int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT count(*) FROM export_members WHERE source_id=$1`, source.ID).Scan(&retained))
	require.Zero(t, retained)
}

func BenchmarkExportScale(b *testing.B) {
	query := storetest.SnapshotTestQuery(b, `{}`)

	b.Run("admit_25k", func(b *testing.B) {
		s := storetest.New(b)
		seedExportMembers(b, s, 0, 25000)
		service := querystore.NewQuerySnapshotService(s.Query)
		b.Cleanup(func() { require.NoError(b, service.Close()) })

		var sourceElapsed, planElapsed time.Duration
		var roleBytes, metadataBytes int64
		var iterations int
		b.ReportAllocs()
		for b.Loop() {
			start := time.Now()
			request := bundle.SourceRequest{OperationID: uuid.New().String(), Kind: "query", Query: &query}
			source, err := s.CreateExportSource(b.Context(), "owner", request, func(ctx context.Context) ([]bundle.Member, error) {
				page, err := service.Create(ctx, "owner", querystore.SnapshotRequest{Query: query})
				if err != nil {
					return nil, err
				}
				rows, err := service.CopyMembersBounded(ctx, "owner", page.SnapshotID, page.MemberHash, bundle.MaxMembers)
				if err != nil {
					return nil, err
				}
				members := make([]bundle.Member, len(rows))
				for i, m := range rows {
					members[i] = bundle.Member{NodeID: m.NodeID, VersionID: m.ContentVersionID, SHA256: m.BlobHash, Size: m.Size}
				}
				return members, nil
			})
			require.NoError(b, err)
			require.Equal(b, 25000, source.Total)
			sourceElapsed += time.Since(start)

			start = time.Now()
			plan, err := s.CreateExportPlan(b.Context(), "owner", bundle.PlanRequest{OperationID: uuid.New().String(), SourceID: source.ID, MemberHash: source.MemberHash, Roles: []bundle.RolePolicy{{Role: "original"}}})
			require.NoError(b, err)
			require.Equal(b, 25000, plan.Total)
			planElapsed += time.Since(start)
			roleBytes, metadataBytes = plan.RoleBytes, plan.MetadataBytes
			iterations++

			b.StopTimer()
			storetest.MustExec(b, s.DB, `UPDATE export_plans SET expires_at='2000-01-01T00:00:00.000000000Z' WHERE id=$1`, plan.ID)
			storetest.MustExec(b, s.DB, `UPDATE export_sources SET expires_at='2000-01-01T00:00:00.000000000Z' WHERE id=$1`, source.ID)
			require.NoError(b, s.CleanupExportAuthority(b.Context()))
			b.StartTimer()
		}
		if iterations > 0 {
			b.ReportMetric(float64(sourceElapsed.Microseconds())/float64(iterations)/1000, "source-ms/op")
			b.ReportMetric(float64(planElapsed.Microseconds())/float64(iterations)/1000, "plan-ms/op")
		}
		b.ReportMetric(float64(roleBytes), "role-B/op")
		b.ReportMetric(float64(metadataBytes), "metadata-B/op")
	})

	b.Run("oversize_118k", func(b *testing.B) {
		s := storetest.New(b)
		seedExportMembers(b, s, 0, 118000)
		service := querystore.NewQuerySnapshotService(s.Query)
		b.Cleanup(func() { require.NoError(b, service.Close()) })

		b.ReportAllocs()
		for b.Loop() {
			page, err := service.Create(b.Context(), "oversize", querystore.SnapshotRequest{Query: query})
			require.NoError(b, err)
			require.Equal(b, int64(118000), page.Total)
			members, err := service.CopyMembersBounded(b.Context(), "oversize", page.SnapshotID, page.MemberHash, bundle.MaxMembers)
			require.ErrorIs(b, err, querystore.ErrQuerySnapshotTooLarge)
			require.Nil(b, members)
		}
	})
}
