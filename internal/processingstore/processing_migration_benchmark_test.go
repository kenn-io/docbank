package processingstore_test

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

// Include both a superseded text version and a terminal extraction failure.
// Neither should make a settled catalog rebuild its successful text on open.
func BenchmarkSettledLegacyMigration(b *testing.B) {
	for _, files := range []int{100, 1000} {
		b.Run(fmt.Sprintf("files=%d", files), func(b *testing.B) {
			s, err := store.Open(b.Context(), filepath.Join(b.TempDir(), "docbank.db"))
			require.NoError(b, err)
			b.Cleanup(func() { require.NoError(b, s.Close()) })
			ctx := b.Context()
			text := strings.Repeat("searchable migration benchmark ", 256)
			last := populateLegacyMigrationBenchmark(ctx, b, s, files, text)
			storetest.MustReplace(b, s, last.ID, last.Revision,
				fmt.Sprintf("%064x", files+1), 1, "application/octet-stream")
			_, err = s.MigrateLegacyPlainText(ctx)
			require.NoError(b, err)
			failed := storetest.MustFile(b, s, s.RootID(), "failed.txt",
				fmt.Sprintf("%064x", files+2), 1, "text/plain")
			require.NoError(b, s.RecordExtraction(ctx, peoplestore.ExtractionResult{
				BlobHash: failed.BlobHash, Extractor: "plain-text", ExtractorVersion: 1,
				Status: processingstore.ExtractionFailed, Error: "synthetic terminal failure",
			}))
			b.ReportAllocs()
			for b.Loop() {
				_, err := s.MigrateLegacyPlainText(ctx)
				require.NoError(b, err)
			}
		})
	}
}

func BenchmarkPostCutoverTextExtraction(b *testing.B) {
	for _, files := range []int{1000, 10000} {
		b.Run(fmt.Sprintf("files=%d", files), func(b *testing.B) {
			ctx := b.Context()
			s, err := store.Open(ctx, filepath.Join(b.TempDir(), "docbank.db"))
			require.NoError(b, err)
			b.Cleanup(func() { require.NoError(b, s.Close()) })
			text := strings.Repeat("searchable migration benchmark ", 64)
			populateLegacyMigrationBenchmark(ctx, b, s, files, text)
			_, err = s.MigrateLegacyPlainText(ctx)
			require.NoError(b, err)
			next := files
			b.ReportAllocs()
			for b.Loop() {
				b.StopTimer()
				next++
				hash := fmt.Sprintf("%064x", next)
				storetest.MustFile(b, s, s.RootID(), fmt.Sprintf("text-%04d.txt", next), hash, int64(len(text)), "text/plain")
				b.StartTimer()
				require.NoError(b, s.RecordExtraction(ctx, peoplestore.ExtractionResult{
					BlobHash: hash, Extractor: "plain-text", ExtractorVersion: 1,
					Status: processingstore.ExtractionOK, Text: text,
				}))
			}
		})
	}
}

func populateLegacyMigrationBenchmark(ctx context.Context, b *testing.B, s *store.Store, files int, text string) corestore.Node {
	b.Helper()
	var last corestore.Node
	for i := range files {
		hash := fmt.Sprintf("%064x", i+1)
		var err error
		last, err = s.CreateFile(ctx, s.RootID(), fmt.Sprintf("text-%04d.txt", i), hash, int64(len(text)), "text/plain")
		require.NoError(b, err)
		require.NoError(b, s.RecordExtraction(ctx, peoplestore.ExtractionResult{
			BlobHash: hash, Extractor: "plain-text", ExtractorVersion: 1,
			Status: processingstore.ExtractionOK, Text: text,
		}))
	}
	return last
}
