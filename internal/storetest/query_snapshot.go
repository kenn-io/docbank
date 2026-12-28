package storetest

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/query"
)

func SnapshotTestQuery(tb testing.TB, raw string) query.Query {
	tb.Helper()
	value, err := query.Parse([]byte(raw))
	require.NoError(tb, err)
	return value
}
