package querystore_test

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/pgstoretest"
	"go.kenn.io/docbank/internal/pgtest"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/store/pgschema"
	"go.kenn.io/docbank/internal/storetest"
)

func checkLexicalSearchIndexesPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	setup, owner, login := storetest.NewTemplateDatabase(t)
	s := storetest.OpenPostgresStore(t, owner, login)
	ctx := t.Context()
	// A populated corpus gives the planner a reason to choose the selective GIN
	// lookup. Use canonical DDL and normal runtime reads, without forcing a plan.
	for i := range 2048 {
		name, text := fmt.Sprintf("ordinary-reference-%d.txt", i), "ordinary reference text"
		if i == 2047 {
			name, text = "mércury-invoice.pdf", "mercury invoice"
		}
		node := storetest.MustFile(t, s, s.RootID(), name, storetest.TestSHA256([]byte(name)), 1, "text/plain")
		require.NoError(t, s.RecordExtraction(ctx, peoplestore.ExtractionResult{BlobHash: node.BlobHash, Extractor: "synthetic", ExtractorVersion: 1, Status: processingstore.ExtractionOK, Text: text}))
	}
	_, err := setup.ExecContext(ctx, `ANALYZE documents.nodes; ANALYZE documents.extracted_text`)
	require.NoError(t, err)
	query, err := querystore.PostgresNameSearch("mercury", querystore.SearchOptions{}, 10, false)
	require.NoError(t, err)
	rows, err := s.DB.QueryContext(ctx, "EXPLAIN "+query.SQL, query.Args...)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	var plan []string
	for rows.Next() {
		var line string
		require.NoError(t, rows.Scan(&line))
		plan = append(plan, line)
	}
	require.NoError(t, rows.Err())
	require.NoError(t, rows.Close())
	require.Contains(t, strings.Join(plan, "\n"), "nodes_search")
	hits, overflow, err := s.SearchPage(ctx, "mercury", 10)
	require.NoError(t, err)
	require.False(t, overflow)
	require.Len(t, hits, 1)
	require.Equal(t, "/mércury-invoice.pdf", hits[0].Path)
	// Raw extraction also uses the installed expression index; no source text is
	// reconstructed from a token vector or changed by normalization.
	query, err = querystore.PostgresContentSearch(`"mercury"`, "", querystore.SearchOptions{})
	require.NoError(t, err)
	rows, err = s.DB.QueryContext(ctx, "EXPLAIN "+query.SQL, query.Args...)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	plan = nil
	for rows.Next() {
		var line string
		require.NoError(t, rows.Scan(&line))
		plan = append(plan, line)
	}
	require.NoError(t, rows.Err())
	require.NoError(t, rows.Close())
	require.Contains(t, strings.Join(plan, "\n"), "extracted_text_search")
}

func BenchmarkPostgresContentSearch(b *testing.B) {
	setup, owner := pgtest.NewDatabase(b)
	cfg := pgschema.Config{Schema: "documents", SchemaOwner: owner}
	connection := pgstoretest.RuntimeConfig(b, setup, cfg)
	s, err := store.OpenPostgres(b.Context(), connection, cfg, b.TempDir())
	require.NoError(b, err)
	b.Cleanup(func() { require.NoError(b, s.Close()) })
	text := strings.Repeat("ordinary background prose ", 2048) + "needle retained evidence"
	for i := range 1000 {
		name := fmt.Sprintf("document-%04d.txt", i)
		node := storetest.MustFile(b, s, s.RootID(), name, storetest.TestSHA256([]byte(name)), int64(len(text)), "text/plain")
		require.NoError(b, s.RecordExtraction(b.Context(), peoplestore.ExtractionResult{BlobHash: node.BlobHash, Extractor: "synthetic", ExtractorVersion: 1, Status: processingstore.ExtractionOK, Text: text}))
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		hits, truncated, err := s.SearchExplainedLexicalCandidates(b.Context(), "needle", 10, querystore.SearchOptions{}, true)
		require.NoError(b, err)
		require.Len(b, hits, 10)
		require.True(b, truncated)
	}
}

func checkLexicalExcerptsSnapshotPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	s := storetest.NewPostgresQueryStore(t)
	ctx := t.Context()
	var alpha corestore.Node
	for _, name := range []string{"beta.txt", "alpha.txt"} {
		node := storetest.MustFile(t, s, s.RootID(), name, storetest.TestSHA256([]byte(name)), 3, "text/plain")
		text := "needle beta evidence"
		if name == "alpha.txt" {
			alpha = node
			require.NoError(t, s.RecordExtraction(ctx, peoplestore.ExtractionResult{BlobHash: node.BlobHash, Extractor: "alternate", ExtractorVersion: 1, Status: processingstore.ExtractionOK, Text: "unrelated prose"}))
			text = "needle old evidence"
		}
		require.NoError(t, s.RecordExtraction(ctx, peoplestore.ExtractionResult{BlobHash: node.BlobHash, Extractor: "synthetic", ExtractorVersion: 1, Status: processingstore.ExtractionOK, Text: text}))
	}
	conn, err := s.DB.Conn(ctx)
	require.NoError(t, err)
	var cfg *pgx.ConnConfig
	err = conn.Raw(func(raw any) error {
		driver, ok := raw.(interface{ Conn() *pgx.Conn })
		require.True(t, ok)
		cfg = driver.Conn().Config().Copy()
		return nil
	})
	require.NoError(t, conn.Close())
	require.NoError(t, err)
	var once sync.Once
	changed := false
	var writeErr error
	cfg.Tracer = storetest.RenditionQueryStart(func(_ context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) {
		if strings.Contains(data.SQL, "ts_headline(") {
			once.Do(func() {
				writeErr = s.RecordExtraction(ctx, peoplestore.ExtractionResult{BlobHash: alpha.BlobHash, Extractor: "synthetic", ExtractorVersion: 2, Status: processingstore.ExtractionOK, Text: "needle replacement evidence"})
				changed = true
			})
		}
	})
	db := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	reader := store.New(&corestore.Core{DB: db, Root: s.Root, Vault: s.Vault, PostgresSchema: s.PostgresSchema})
	during, truncated, err := reader.SearchExplainedLexicalCandidates(ctx, "needle", 2, querystore.SearchOptions{}, true)
	require.NoError(t, err)
	require.NoError(t, writeErr)
	require.True(t, changed)
	require.False(t, truncated)
	require.Len(t, during, 2)
	require.Equal(t, "alpha.txt", during[0].Node.Name)
	require.Contains(t, during[0].Excerpt, "old evidence")
	require.Equal(t, "beta.txt", during[1].Node.Name)
	require.Contains(t, during[1].Excerpt, "beta evidence")
	after, _, err := s.SearchExplainedLexicalCandidates(ctx, "needle", 2, querystore.SearchOptions{}, true)
	require.NoError(t, err)
	require.Len(t, after, 2)
	require.Contains(t, after[0].Excerpt, "replacement evidence")
}

// A headline reads the original text, which the folded query alone can't mark.
func checkLexicalExcerptsMarkStoredWordsPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	s := storetest.NewPostgresQueryStore(t)
	ctx := t.Context()
	filler := strings.Repeat("filler words here ", 60)
	var many strings.Builder
	for i := range 30000 {
		fmt.Fprintf(&many, "café%d ", i)
	}
	crowded, _, _ := strings.Cut(many.String(), "café1001 ")
	for i, test := range []struct {
		name, text, query string
		marked            []string
	}{
		{"accent", filler + "Müller", "muller", []string{"\x01Müller\x02"}},
		{"combining mark", filler + "Mu\u0308ller", "muller", []string{"\x01Mu\u0308ller\x02"}},
		{"phrase", filler + "Anna Müller", `"anna muller"`, []string{"\x01Anna\x02 \x01Müller\x02"}},
		{"keeps a preview that already marks a word", "Anna Schmidt " + filler + "Anna Müller", `"anna muller"`, []string{"\x01Anna\x02 Schmidt"}},
		{"more spellings than one query holds", many.String(), "cafe", []string{"\x01café"}},
		{"hyphenated", "Müller-Smith met Smith", "muller", []string{"\x01Müller\x02"}},
		{"word too long to index", "jálapeño jalape" + strings.Repeat("ñ", 1100), "jalape", []string{"\x01jálapeño\x02"}},
		{"control byte before punctuation", "\x01— café Müller", "muller", []string{"\x01Müller\x02"}},
		{"source highlight markers", "\x01secret\x02 " + filler + "Müller", "muller", []string{"\x01Müller\x02"}},
		{"one word with more spellings than the cap", "müller " + crowded, "cafe muller", []string{"\x01müller\x02"}},
		{"typed and folded spelling", "Straße and Strasse", "Straße", []string{"\x01Straße\x02 and \x01Strasse\x02"}},
	} {
		name := fmt.Sprintf("excerpt-%d.txt", i)
		node := storetest.MustFile(t, s, s.RootID(), name, storetest.TestSHA256([]byte(name)), 1, "text/plain")
		require.NoError(t, s.RecordExtraction(ctx, peoplestore.ExtractionResult{BlobHash: node.BlobHash,
			Extractor: "synthetic", ExtractorVersion: 1, Status: processingstore.ExtractionOK, Text: test.text}))
		var rowID int64
		require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT id FROM extracted_text WHERE blob_hash=$1`, node.BlobHash).Scan(&rowID))
		excerpts, err := querystore.PostgresContentExcerpts(ctx, s.DB, test.query, "", []int64{rowID})
		require.NoError(t, err, test.name)
		require.Len(t, excerpts, 1, test.name)
		for _, marked := range test.marked {
			require.Contains(t, excerpts[0], marked, test.name)
		}
		if test.name == "hyphenated" {
			require.NotContains(t, excerpts[0], "\x01Smith")
		}
	}
}
