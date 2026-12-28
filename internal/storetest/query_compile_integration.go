package storetest

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/query"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/store"
)

func CompileFixtureQuery(t *testing.T, s *store.Store, text string, filters query.Filters) photostore.CompiledQuery {
	t.Helper()
	value, err := query.Parse([]byte(`{"syntax":"advanced"}`))
	require.NoError(t, err)
	value.Text, value.Filters = text, filters
	compiled, err := querystore.CompileQuery(t.Context(), value, querystore.QueryResolver{Q: s.DB, Postgres: s.PostgresSchema != ""})
	require.NoError(t, err)
	return compiled
}

func CompiledFixtureIDs(t *testing.T, q corestore.MetadataQuerier, compiled photostore.CompiledQuery, generation string) []int64 {
	t.Helper()
	predicate, args, err := compiled.Bind(generation)
	require.NoError(t, err)
	rows, err := q.QueryContext(t.Context(), `SELECT n.id FROM `+corestore.NodeFrom+` WHERE `+predicate+` ORDER BY n.id`, args...)
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()
	ids := []int64{}
	for rows.Next() {
		var id int64
		require.NoError(t, rows.Scan(&id))
		ids = append(ids, id)
	}
	require.NoError(t, rows.Err())
	return ids
}

func SeedCompiledLegacyText(t *testing.T, s *store.Store, node corestore.Node, text string) {
	t.Helper()
	MustExec(t, s.DB, `INSERT INTO content_index(blob_hash,extractor,text) VALUES(?,?,?)`, node.BlobHash, "synthetic-test", text)
	MustExec(t, s.DB, `INSERT OR IGNORE INTO text_searchable_versions(version_id) VALUES(?)`, node.CurrentVersionID)
}
