package querystore_test

import (
	"testing"
	"time"

	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

func checkDocumentCatalogSnapshotPostgres(t *testing.T) {
	t.Helper()
	s := storetest.NewPostgresQueryStore(t)
	ctx := t.Context()
	folder := storetest.MustDir(t, s, s.RootID(), "before")
	for _, name := range []string{"a.txt", "B.txt", "é.txt"} {
		storetest.MustFile(t, s, folder.ID, name, storetest.FakeHash(name), 4, "text/plain")
	}

	// Rename the selected folder and insert a document after path lookup.
	// A read-committed page would place the new document under the old path.
	config := s.PostgresConfig.Copy()
	var writeErr error
	config.Tracer = &storetest.AfterFirstSelect{Run: func() {
		if _, _, err := s.Move(ctx, folder.ID, s.RootID(), "after", corestore.UnconditionalRev); err != nil {
			writeErr = err
			return
		}
		_, writeErr = s.CreateFile(ctx, folder.ID, "new.txt", storetest.FakeHash("new-catalog-file"), 5, "text/plain")
	}}
	db := stdlib.OpenDB(*config)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	reader := store.New(&corestore.Core{DB: db, Root: s.RootID(), PostgresSchema: s.PostgresSchema})
	page, err := reader.ListDocuments(ctx, querystore.DocumentCatalogQuery{PathPrefix: "/before"}, nil, querystore.DocumentCatalogTraversalNext)
	require.NoError(t, writeErr)
	require.NoError(t, err)
	require.Equal(t, []string{"/before/B.txt", "/before/a.txt", "/before/é.txt"}, storetest.DocumentCatalogPaths(page.Items))

	page, err = s.ListDocuments(ctx, querystore.DocumentCatalogQuery{PathPrefix: "/after"}, nil, querystore.DocumentCatalogTraversalNext)
	require.NoError(t, err)
	require.Equal(t, []string{"/after/B.txt", "/after/a.txt", "/after/new.txt", "/after/é.txt"}, storetest.DocumentCatalogPaths(page.Items))
}

func checkDocumentCatalogSourcePresentPostgres(t *testing.T) {
	t.Helper()
	s := storetest.NewPostgresQueryStore(t)
	ctx := t.Context()
	for _, name := range []string{"absent.txt", "present.txt"} {
		storetest.SeedWatchRebind(t, s, name, name)
	}
	require.NoError(t, s.ReconcileWatchSourcePresence(ctx, "notes",
		store.WatchPresenceScan{ListedDirs: []string{""}, RegularFiles: []string{"present.txt"}}, time.Now()))
	page, err := s.ListDocuments(ctx, querystore.DocumentCatalogQuery{}, nil, querystore.DocumentCatalogTraversalNext)
	require.NoError(t, err)
	require.Equal(t, []string{"/absent.txt", "/present.txt"}, storetest.DocumentCatalogPaths(page.Items))
	page, err = s.ListDocuments(ctx, querystore.DocumentCatalogQuery{SourcePresent: true}, nil, querystore.DocumentCatalogTraversalNext)
	require.NoError(t, err)
	require.Equal(t, []string{"/present.txt"}, storetest.DocumentCatalogPaths(page.Items))
}
