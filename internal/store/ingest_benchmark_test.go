package store

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
)

// ingestBenchmarkSizes adds a 100k-file folder when DOCBANK_INGEST_SCALE=1.
func ingestBenchmarkSizes(sizes ...int) []int {
	if os.Getenv("DOCBANK_INGEST_SCALE") == "1" {
		sizes = append(sizes, 100000)
	}
	return sizes
}

// BenchmarkResolveIngestName isolates the work performed for every local add
// and HTTP upload as the destination directory grows, with the incoming
// content new or copied elsewhere. Setup uses real file authority but is
// excluded from timing.
func BenchmarkResolveIngestName(b *testing.B) {
	shared := strings.Repeat("f", 64)
	for _, siblings := range ingestBenchmarkSizes(0, 100, 1000, 10000) {
		for _, copies := range []int{0, 2000} {
			b.Run(fmt.Sprintf("siblings=%d/copies=%d", siblings, copies), func(b *testing.B) {
				s, err := Open(b.Context(), filepath.Join(b.TempDir(), "docbank.db"))
				require.NoError(b, err)
				b.Cleanup(func() { require.NoError(b, s.Close()) })
				for i := range siblings {
					mustFile(b, s, s.RootID(), fmt.Sprintf("file-%06d.bin", i),
						fmt.Sprintf("%064x", i+1), 4096, "application/octet-stream")
				}
				elsewhere := mustDir(b, s, s.RootID(), "elsewhere")
				for i := range copies {
					mustFile(b, s, elsewhere.ID, fmt.Sprintf("copy-%06d.bin", i),
						shared, 4096, "application/octet-stream")
				}
				tx, err := s.WriteDB.BeginTx(b.Context(), nil)
				require.NoError(b, err)
				defer func() { require.NoError(b, tx.Rollback()) }()
				b.ReportAllocs()
				for b.Loop() {
					name, _, skipped, err := photostore.ResolveIngestNameTx(b.Context(), tx, s.RootID(), "new.bin",
						shared, "cli", "new.bin")
					require.NoError(b, err)
					require.False(b, skipped)
					require.Equal(b, "new.bin", name)
				}
			})
		}
	}
}

// Identical bytes under distinct names are separate documents. Resolving a
// new name or reimport must check their origins without one query per sibling.
func BenchmarkResolveIngestNameSharedContent(b *testing.B) {
	for _, siblings := range []int{100, 1000, 10000} {
		b.Run(fmt.Sprintf("siblings=%d", siblings), func(b *testing.B) {
			s, err := Open(b.Context(), filepath.Join(b.TempDir(), "docbank.db"))
			require.NoError(b, err)
			b.Cleanup(func() { require.NoError(b, s.Close()) })
			run := mustIngestRun(b, s, "cli", "Synthetic identical files")
			var first, last corestore.Node
			for i := range siblings {
				name := fmt.Sprintf("file-%06d.bin", i)
				node, err := s.IngestFileExact(b.Context(), run, s.RootID(), name,
					fakeHash("a1"), 1024, "application/octet-stream", "/synthetic/"+name, "")
				require.NoError(b, err)
				if i == 0 {
					first = node
				}
				last = node
			}
			tx, err := s.WriteDB.BeginTx(b.Context(), nil)
			require.NoError(b, err)
			defer func() { require.NoError(b, tx.Rollback()) }()
			for _, tc := range []struct {
				label, name string
				existingID  int64
			}{
				{"new", "new.bin", 0},
				{"first", first.Name, first.ID},
				{"last", last.Name, last.ID},
			} {
				b.Run(tc.label, func(b *testing.B) {
					b.ReportAllocs()
					for b.Loop() {
						name, id, skipped, err := photostore.ResolveIngestNameTx(b.Context(), tx, s.RootID(), tc.name, fakeHash("a1"), "cli", tc.name)
						if err != nil || id != tc.existingID || skipped != (tc.existingID != 0) ||
							(!skipped && name != tc.name) {
							b.Fatalf("resolved name=%q id=%d skipped=%v err=%v", name, id, skipped, err)
						}
					}
				})
			}
		})
	}
}
