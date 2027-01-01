package querystore_test

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

// BenchmarkDocumentCatalogPage includes page contents and both continuation
// checks. Fixture creation is excluded from timing.
func BenchmarkDocumentCatalogPage(b *testing.B) {
	for _, corpus := range []struct{ files, folders int }{{100, 0}, {10000, 0}, {10000, 40}} {
		files := corpus.files
		b.Run(fmt.Sprintf("files=%d/folders=%d", files, corpus.folders), func(b *testing.B) {
			s, err := store.Open(b.Context(), filepath.Join(b.TempDir(), "docbank.db"))
			require.NoError(b, err)
			b.Cleanup(func() { require.NoError(b, s.Close()) })
			ctx := b.Context()
			parents := []int64{s.RootID()}
			prefix := func(i int) string { return "" }
			if corpus.folders > 0 {
				parents = nil
				prefix = func(i int) string { return fmt.Sprintf("/a/b/c/%02d", i*corpus.folders/files) }
				for i := range corpus.folders {
					dir, err := s.MkdirAll(ctx, prefix(i*files/corpus.folders))
					require.NoError(b, err)
					parents = append(parents, dir.ID)
				}
			}
			var middle querystore.DocumentCatalogPosition
			require.NoError(b, s.WithStorageTx(ctx, func(tx *sql.Tx) error {
				for i := range files {
					name := fmt.Sprintf("file-%05d.bin", i)
					node, _, err := s.CreateFileTx(ctx, tx, parents[i*len(parents)/files], name,
						fmt.Sprintf("%064x", i+1), int64(i+1), "application/octet-stream")
					if err != nil {
						return err
					}
					if i == files/2-1 {
						middle = querystore.DocumentCatalogPosition{Path: prefix(i) + "/" + name, Value: prefix(i) + "/" + name, NodeID: node.ID}
					}
				}
				return nil
			}))
			for _, tc := range []struct {
				name      string
				boundary  *querystore.DocumentCatalogPosition
				start     int
				traversal querystore.DocumentCatalogTraversal
			}{
				{"first", nil, 0, querystore.DocumentCatalogTraversalNext},
				{"middle", &middle, files / 2, querystore.DocumentCatalogTraversalNext},
				{"previous", &middle, files/2 - 51, querystore.DocumentCatalogTraversalPrevious},
			} {
				if tc.start < 0 {
					continue
				}
				b.Run(tc.name, func(b *testing.B) {
					query := querystore.DocumentCatalogQuery{PageSize: 50}
					firstPath := prefix(tc.start) + fmt.Sprintf("/file-%05d.bin", tc.start)
					lastPath := prefix(tc.start+49) + fmt.Sprintf("/file-%05d.bin", tc.start+49)
					b.ReportAllocs()
					for b.Loop() {
						page, err := s.ListDocuments(ctx, query, tc.boundary, tc.traversal)
						require.NoError(b, err)
						require.Len(b, page.Items, 50)
						require.Equal(b, firstPath, page.Items[0].Path)
						require.Equal(b, lastPath, page.Items[49].Path)
						require.Equal(b, tc.start > 0, page.HasPrevious)
						require.Equal(b, tc.start+50 < files, page.HasNext)
					}
				})
			}
		})
	}
}

func BenchmarkResolveDocumentSummaries(b *testing.B) {
	for _, corpus := range []struct{ files, depth int }{
		{100, 0}, {10000, 0}, {100, 8}, {10000, 8},
	} {
		b.Run(fmt.Sprintf("files=%d/depth=%d", corpus.files, corpus.depth), func(b *testing.B) {
			s, err := store.Open(b.Context(), filepath.Join(b.TempDir(), "docbank.db"))
			require.NoError(b, err)
			b.Cleanup(func() { require.NoError(b, s.Close()) })
			ctx := b.Context()
			prefix := strings.Repeat("/dir", corpus.depth)
			parent, err := s.MkdirAll(ctx, prefix)
			require.NoError(b, err)
			identities := make([]querystore.DocumentCatalogIdentity, 0, 50)
			require.NoError(b, s.WithStorageTx(ctx, func(tx *sql.Tx) error {
				for i := range corpus.files {
					name := fmt.Sprintf("file-%05d.bin", i)
					node, _, err := s.CreateFileTx(ctx, tx, parent.ID, name,
						fmt.Sprintf("%064x", i+1), int64(i+1), "application/octet-stream")
					if err != nil {
						return err
					}
					if i >= corpus.files-50 {
						identities = append(identities, querystore.DocumentCatalogIdentity{
							NodeID: node.ID, ContentVersionID: node.CurrentVersionID, Path: prefix + "/" + name,
						})
					}
				}
				return nil
			}))
			for _, count := range []int{1, 50} {
				b.Run(fmt.Sprintf("selected=%d", count), func(b *testing.B) {
					b.ReportAllocs()
					for b.Loop() {
						items, err := s.ResolveDocumentSummaries(ctx, identities[:count])
						require.NoError(b, err)
						require.Len(b, items, count)
						require.Equal(b, identities[0].Path, items[0].Path)
						require.Equal(b, identities[count-1].Path, items[count-1].Path)
					}
				})
			}
		})
	}
}

// BenchmarkDocumentCatalogProcessingHistory includes the processing-state
// lookup with one shared job and a waiter per document except file 49.
func BenchmarkDocumentCatalogProcessingHistory(b *testing.B) {
	for _, files := range []int{100, 10000} {
		b.Run(fmt.Sprintf("files=%d", files), func(b *testing.B) {
			s, err := store.Open(b.Context(), filepath.Join(b.TempDir(), "docbank.db"))
			require.NoError(b, err)
			b.Cleanup(func() { require.NoError(b, s.Close()) })
			ctx := b.Context()
			identities := make([]querystore.DocumentCatalogIdentity, 0, files)
			require.NoError(b, s.WithStorageTx(ctx, func(tx *sql.Tx) error {
				for i := range files {
					name := fmt.Sprintf("file-%05d.pdf", i)
					node, _, err := s.CreateFileTx(ctx, tx, s.RootID(), name,
						storetest.CatalogSourceHash, 20, "application/pdf")
					if err != nil {
						return err
					}
					identities = append(identities, querystore.DocumentCatalogIdentity{
						NodeID: node.ID, ContentVersionID: node.CurrentVersionID, Path: "/" + name,
					})
				}
				return nil
			}))
			request := storetest.RenditionJobTestRequest(identities[0].ContentVersionID, storetest.CatalogProcessingProfile(b, false))
			_, err = s.GrantConsent(ctx, storetest.GrantRequestForAuthorization(request.Authorization, nil))
			require.NoError(b, err)
			for i, identity := range identities {
				if i == 49 {
					continue
				}
				request.ContentVersionID = identity.ContentVersionID
				storetest.MustEnqueueRendition(b, s, request)
			}
			for _, operation := range []string{"page", "resolve"} {
				b.Run(operation, func(b *testing.B) {
					b.ReportAllocs()
					for b.Loop() {
						var items []processingstore.DocumentSummary
						if operation == "page" {
							page, err := s.ListDocuments(ctx, querystore.DocumentCatalogQuery{PageSize: 50}, nil,
								querystore.DocumentCatalogTraversalNext)
							require.NoError(b, err)
							require.True(b, page.HasNext)
							items = page.Items
						} else {
							items, err = s.ResolveDocumentSummaries(ctx, identities[:50])
							require.NoError(b, err)
						}
						require.Len(b, items, 50)
						require.Equal(b, "/file-00000.pdf", items[0].Path)
						require.Equal(b, "/file-00049.pdf", items[49].Path)
						for _, item := range items[:49] {
							require.Equal(b, "queued", item.LatestProcessingState)
						}
						require.Empty(b, items[49].LatestProcessingState)
					}
				})
			}
		})
	}
}
