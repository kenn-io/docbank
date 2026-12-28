package peoplestore_test

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

// BenchmarkIngestMetadata includes one metadata transaction per file, without
// blob I/O. BenchmarkAddPaths in internal/ingest measures durable blob writes too.
// Each iteration starts a fresh catalog; seeding and checkpointing are untimed.
func BenchmarkIngestMetadata(b *testing.B) {
	const batch = 128
	for _, mimeType := range []string{"application/octet-stream", "text/plain"} {
		for _, existing := range []int{0, 10000} {
			b.Run(fmt.Sprintf("%s/existing=%d", mimeType, existing), func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					b.StopTimer()
					dir := b.TempDir()
					s, err := store.Open(b.Context(), filepath.Join(dir, "docbank.db"))
					require.NoError(b, err)
					require.NoError(b, s.WithStorageTx(b.Context(), func(tx *sql.Tx) error {
						for i := range existing {
							_, _, err := s.CreateFileTx(b.Context(), tx, s.RootID(),
								fmt.Sprintf("seed-%05d.bin", i), fmt.Sprintf("%064x", i+1), 8192, "application/octet-stream")
							if err != nil {
								return err
							}
						}
						return nil
					}))
					run := storetest.MustIngestRun(b, s, "cli", "Synthetic corpus")
					require.NoError(b, s.Checkpoint(b.Context()))
					b.StartTimer()
					for i := range batch {
						name := fmt.Sprintf("file-%04d", i)
						_, added, err := s.IngestFileWithMembership(b.Context(), run, s.RootID(),
							name, fmt.Sprintf("%064x", existing+i+1), 8192, mimeType, "/synthetic/"+name, "")
						require.NoError(b, err)
						require.True(b, added)
					}
					b.StopTimer()
					require.NoError(b, s.Close())
					require.NoError(b, os.RemoveAll(dir))
					b.StartTimer()
				}
				b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*batch), "ns/file")
			})
		}
	}
}

func BenchmarkRebuildTextExtractionState(b *testing.B) {
	for _, files := range []int{128, 1000} {
		b.Run(fmt.Sprintf("files=%d", files), func(b *testing.B) {
			s, err := store.Open(b.Context(), filepath.Join(b.TempDir(), "docbank.db"))
			require.NoError(b, err)
			b.Cleanup(func() { require.NoError(b, s.Close()) })
			for i := range files {
				storetest.MustFile(b, s, s.RootID(), fmt.Sprintf("file-%04d.txt", i),
					fmt.Sprintf("%064x", i+1), 8192, "text/plain")
			}
			b.ReportAllocs()
			for b.Loop() {
				require.NoError(b, s.WithStorageTx(b.Context(), func(tx *sql.Tx) error {
					return peoplestore.RebuildImportedTextExtractionStateTx(b.Context(), tx)
				}))
			}
			var queued, searchable int
			require.NoError(b, s.DB.QueryRowContext(b.Context(), `SELECT count(*) FROM text_extraction_queue`).Scan(&queued))
			require.NoError(b, s.DB.QueryRowContext(b.Context(), `SELECT count(*) FROM text_searchable_versions`).Scan(&searchable))
			require.Equal(b, files, queued)
			require.Equal(b, files, searchable)
		})
	}
}

func BenchmarkSeedTextExtractionQueue(b *testing.B) {
	for _, settled := range []bool{true, false} {
		for _, versions := range []int{1_000, 10_000, 100_000} {
			b.Run(fmt.Sprintf("settled=%t/versions=%d", settled, versions), func(b *testing.B) {
				ctx := b.Context()
				s := storetest.New(b)
				first := storetest.MustFile(b, s, s.RootID(), "first.txt", storetest.FakeHash("a1"), 20, "text/plain")
				require.NoError(b, s.WithStorageTx(ctx, func(tx *sql.Tx) error {
					return storetest.BulkBenchmarkFileVersionsTx(ctx, tx, first, first.ID, versions-1)
				}))
				require.NoError(b, s.SeedTextExtractionQueue(ctx, "plain-text", 1))
				if settled {
					require.NoError(b, s.RecordExtraction(ctx, peoplestore.ExtractionResult{
						BlobHash: first.BlobHash, Extractor: "plain-text", ExtractorVersion: 1,
						Status: processingstore.ExtractionOK, Text: "synthetic text",
					}))
				}
				b.ReportAllocs()
				for b.Loop() {
					require.NoError(b, s.SeedTextExtractionQueue(ctx, "plain-text", 1))
				}
				var searchable, queued int
				require.NoError(b, s.DB.QueryRowContext(ctx, `SELECT count(*) FROM text_searchable_versions`).Scan(&searchable))
				require.NoError(b, s.DB.QueryRowContext(ctx, `SELECT count(*) FROM text_extraction_queue`).Scan(&queued))
				require.Equal(b, versions, searchable)
				if settled {
					require.Zero(b, queued)
				} else {
					require.Equal(b, 1, queued)
				}
			})
		}
	}
}
