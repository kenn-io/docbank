package querystore_test

import (
	"database/sql"
	"fmt"
	"os"
	"runtime"
	"runtime/pprof"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/storetest"
	"go.kenn.io/docbank/internal/vaultrecord"
)

// BenchmarkQuerySnapshotScale records large synthetic projection measurements
// without making ordinary test runs pay the fixture cost.
func BenchmarkQuerySnapshotScale(b *testing.B) {
	s := storetest.New(b)
	run := storetest.MustIngestRun(b, s, "cli", "Synthetic snapshot scale")
	const sourceCount = 1024
	hashes := make([]string, sourceCount)
	for i := range hashes {
		hashes[i] = storetest.TestSHA256([]byte(fmt.Sprintf("synthetic-snapshot-source-%04d", i)))
	}
	value := storetest.SnapshotTestQuery(b, `{}`)
	seeded := 0
	b.Logf("host go=%s os=%s arch=%s cpus=%d sqlite_driver=%T", runtime.Version(), runtime.GOOS,
		runtime.GOARCH, runtime.NumCPU(), s.Driver)
	b.Logf("fixture source_count=%d mime_type=text/plain batch_size=1000 source_size_min=100 source_size_max=%d generation=native provenance=canonical",
		sourceCount, 100+sourceCount-1)
	for _, target := range []int{25000, 118000} {
		added := target - seeded
		seedStarted := time.Now()
		func() {
			stopProfile := startQuerySnapshotSetupProfile(b, target)
			defer stopProfile()
			for seeded < target {
				batchEnd := min(seeded+1000, target)
				require.NoError(b, s.WithStorageTx(b.Context(), func(tx *sql.Tx) error {
					if _, err := s.EnsureIngestRunTx(b.Context(), tx, run); err != nil {
						return err
					}
					for index := seeded; index < batchEnd; index++ {
						name := fmt.Sprintf("synthetic-snapshot-%06d.txt", index)
						source := index % sourceCount
						hash := hashes[source]
						node, _, err := s.CreateFileTx(b.Context(), tx, s.RootID(), name, hash,
							int64(100+source), "text/plain")
						if err != nil {
							return err
						}
						fact := corestore.MetadataProvenance{
							Type: vaultrecord.MetadataProvenanceType, NodeID: node.ID, IngestID: run.ID(),
							OriginalPath: "/synthetic/" + name,
						}
						identity, err := corestore.ProvenanceIdentity(fact)
						if err != nil {
							return err
						}
						_, err = tx.ExecContext(b.Context(), `INSERT INTO provenance(
							identity,node_id,ingest_id,original_path
						) VALUES(?,?,?,?)`, identity, node.ID, run.ID(), fact.OriginalPath)
						if err != nil {
							return err
						}
					}
					return nil
				}))
				seeded = batchEnd
				if seeded%10000 == 0 || seeded == target {
					b.Logf("seed_progress target=%d current_members=%d stage_elapsed=%s",
						target, seeded, time.Since(seedStarted))
				}
			}
		}()
		b.Logf("seed target=%d added=%d elapsed=%s", target, added, time.Since(seedStarted))
		b.Run(fmt.Sprintf("members=%d/materialize", target), func(b *testing.B) {
			for b.Loop() {
				projection, err := s.MaterializeQuerySnapshot(b.Context(), querystore.SnapshotRequest{Query: value})
				require.NoError(b, err)
				assert.Equal(b, int64(target), projection.Total)
				assert.Len(b, projection.MemberHash, 64)
				assert.Positive(b, projection.SerializedBytes)
				assert.LessOrEqual(b, projection.SerializedBytes, querystore.QuerySnapshotMaxBytes)
			}
		})
		b.Run(fmt.Sprintf("members=%d/all_facets", target), func(b *testing.B) {
			req := querystore.SnapshotRequest{
				Query: value,
				Facets: []string{
					"collections", "tags", "media_family", "extension", "modified", "size",
					"text_coverage", "duplicates",
				},
			}
			for b.Loop() {
				faceted, err := s.MaterializeQuerySnapshot(b.Context(), req)
				require.NoError(b, err)
				available := 0
				reasons := make(map[string]int)
				for _, facet := range faceted.Facets {
					if facet.Available {
						available++
					} else {
						reasons[facet.Reason]++
					}
				}
				assert.Equal(b, 7, available, "all facets except unconfigured text coverage must finish within the budget")
				assert.Equal(b, map[string]int{"coverage_unconfigured": 1}, reasons)
			}
		})
		b.Run(fmt.Sprintf("members=%d/cache_create_and_page", target), func(b *testing.B) {
			for b.Loop() {
				service := querystore.NewQuerySnapshotService(s.Query)
				first, err := service.Create(b.Context(), "synthetic-scale-owner", querystore.SnapshotRequest{
					Query: value, PageSize: 250,
				})
				require.NoError(b, err)
				require.Equal(b, int64(target), first.Total)
				require.Len(b, first.Rows, 250)
				require.NotEmpty(b, first.NextCursor)

				next, err := service.Page(b.Context(), "synthetic-scale-owner", first.SnapshotID, first.NextCursor)
				require.NoError(b, err)
				require.Len(b, next.Rows, 250)
				require.NotEmpty(b, next.PrevCursor)
				require.NoError(b, service.Close())
			}
		})
	}
}

func startQuerySnapshotSetupProfile(tb testing.TB, target int) func() {
	tb.Helper()
	prefix := os.Getenv("DOCBANK_QUERY_SNAPSHOT_SETUP_PROFILE")
	if prefix == "" {
		return func() {}
	}
	path := fmt.Sprintf("%s-%d.pprof", prefix, target)
	file, err := os.Create(path)
	require.NoError(tb, err)
	require.NoError(tb, pprof.StartCPUProfile(file))
	started := time.Now()
	return func() {
		pprof.StopCPUProfile()
		require.NoError(tb, file.Close())
		tb.Logf("seed_profile target=%d elapsed=%s path=%s", target, time.Since(started), path)
	}
}
