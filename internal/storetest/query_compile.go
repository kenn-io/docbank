package storetest

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/query"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/store"
)

func CompilerQuery(t *testing.T, text string) query.Query {
	t.Helper()
	value, err := query.Parse([]byte(`{"syntax":"advanced"}`))
	require.NoError(t, err)
	value.Text = text
	return value
}

func PersonMatchNodeIDs(t *testing.T, s *store.Store, value query.Query) []int64 {
	t.Helper()
	compiled, err := querystore.CompileQuery(t.Context(), value, querystore.QueryResolver{Q: s.DB})
	require.NoError(t, err)
	predicate, args, err := compiled.Bind("")
	require.NoError(t, err)
	rows, err := s.DB.QueryContext(t.Context(), `SELECT n.id FROM nodes n JOIN content_versions cv ON cv.node_id=n.id WHERE `+predicate+` ORDER BY n.id`, args...)
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()
	var ids []int64
	for rows.Next() {
		var id int64
		require.NoError(t, rows.Scan(&id))
		ids = append(ids, id)
	}
	require.NoError(t, rows.Err())
	return ids
}
