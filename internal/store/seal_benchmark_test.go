package store_test

import (
	"database/sql"
	"fmt"
	"io"
	"slices"
	"testing"

	"uuid"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document/bundle"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/pgstoretest"
	"go.kenn.io/docbank/internal/productionstore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

// BenchmarkSeal seals half of the files in a vault. The PostgreSQL runs need
// DOCBANK_TEST_POSTGRES_DSN.
func BenchmarkSeal(b *testing.B) {
	b.Run("sqlite", func(b *testing.B) {
		s := storetest.New(b)
		benchmarkSeal(b, s, s.DB)
	})
	b.Run("postgres", func(b *testing.B) {
		setup, cfg, login := pgstoretest.NewDatabase(b)
		benchmarkSeal(b, storetest.OpenPostgresStore(b, cfg.SchemaOwner, login), setup)
	})
}

// benchmarkSeal takes the schema owner's pool because PostgreSQL lets only the
// owner run ANALYZE.
func benchmarkSeal(b *testing.B, s *store.Store, owner *sql.DB) {
	b.Helper()
	const files, sealed = 20_000, 10_000
	members := seedSealMembers(b, s, files)[:sealed]
	_, err := owner.ExecContext(b.Context(), "ANALYZE")
	require.NoError(b, err)

	b.Run("package_check", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			for batch := range slices.Chunk(members, 1000) {
				require.NoError(b, productionstore.ValidateSnapshotMembersTx(b.Context(), s.DB, productionstore.SnapshotSealRequest{Members: batch}, s.PostgresSchema != ""))
			}
		}
	})

	b.Run("package", func(b *testing.B) {
		stream := storetest.StreamSnapshotMembers(b, members...)
		b.ReportAllocs()
		for b.Loop() {
			_, err := stream.Seek(0, io.SeekStart)
			require.NoError(b, err)
			sealed, err := s.SealCollectionSnapshotStream(b.Context(), productionstore.SnapshotSealHeader{SnapshotID: uuid.New().String()}, stream)
			require.NoError(b, err)

			b.StopTimer()
			storetest.MustExec(b, s.DB, `DELETE FROM collection_snapshots WHERE snapshot_id=$1`, sealed.SnapshotID)
			b.StartTimer()
		}
	})

	b.Run("export", func(b *testing.B) {
		exported := make([]bundle.Member, len(members))
		for i, member := range members {
			exported[i] = bundle.Member{NodeID: member.NodeID, VersionID: member.ContentVersionID, SHA256: member.BlobSHA256, Size: member.Size}
		}
		request := bundle.SourceRequest{Kind: "upload", Total: len(exported), MemberHash: productionstore.ExportMemberHash(exported)}
		b.ReportAllocs()
		for b.Loop() {
			b.StopTimer()
			request.OperationID = uuid.New().String()
			source, err := s.CreateExportSource(b.Context(), "owner", request, nil)
			require.NoError(b, err)
			chunk := 0
			for part := range slices.Chunk(exported, bundle.ChunkMembers) {
				require.NoError(b, s.PutExportChunk(b.Context(), "owner", source.ID, chunk, part))
				chunk++
			}
			b.StartTimer()

			_, err = s.SealExportSource(b.Context(), "owner", source.ID)
			require.NoError(b, err)

			b.StopTimer()
			storetest.MustExec(b, s.DB, `UPDATE export_sources SET expires_at='2000-01-01T00:00:00.000000000Z' WHERE id=$1`, source.ID)
			require.NoError(b, s.CleanupExportAuthority(b.Context()))
			b.StartTimer()
		}
	})
}

// seedSealMembers creates files that each have a native, a page image and a
// text representation.
func seedSealMembers(b *testing.B, s *store.Store, files int) []querystore.CollectionSnapshotMember {
	b.Helper()
	ctx := b.Context()
	members := make([]querystore.CollectionSnapshotMember, files)
	require.NoError(b, s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		for i := range members {
			node, _, err := s.CreateFileTx(ctx, tx, s.RootID(), fmt.Sprintf("file-%05d.pdf", i),
				fmt.Sprintf("%064x", i+1), 100, "application/pdf")
			if err != nil {
				return err
			}
			occurrence := fmt.Sprintf("%032x", i+1)
			native := querystore.CollectionSnapshotRepresentation{OccurrenceID: occurrence, Role: "native",
				Status: productionstore.RoleAvailable, TextAuthority: "none", ContentVersionID: node.CurrentVersionID,
				BlobSHA256: node.BlobHash, Size: node.Size, MediaType: "application/pdf", VerifiedPageCount: 1}
			representations := []querystore.CollectionSnapshotRepresentation{native}
			for prefix, role := range []string{"page_image", "text"} {
				hash := fmt.Sprintf("%d%063x", prefix+1, i+1)
				if _, err := tx.ExecContext(ctx, `INSERT INTO blobs(hash,size,created_at) VALUES($1,$2,$3)`,
					hash, 50, corestore.NowRFC3339()); err != nil {
					return err
				}
				representations = append(representations, querystore.CollectionSnapshotRepresentation{OccurrenceID: occurrence,
					Role: role, Status: productionstore.RoleAvailable, TextAuthority: "none",
					ContentVersionID: node.CurrentVersionID, BlobSHA256: hash, Size: 50, MediaType: "text/plain"})
			}
			members[i] = querystore.CollectionSnapshotMember{Ordinal: i + 1, OccurrenceID: occurrence,
				NodeID: node.ID, ContentVersionID: node.CurrentVersionID, BlobSHA256: node.BlobHash, Size: node.Size,
				FamilyID: occurrence, FamilyOrder: 1, DisplayName: node.Name, FrozenFieldsJSON: "{}",
				DocumentKind: "pdf", SourcePageCount: 1, SelectedPDFSHA256: node.BlobHash,
				SelectedSourcePages: []int{1}, Representations: representations}
		}
		return nil
	}))
	return members
}
