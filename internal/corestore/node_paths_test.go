package corestore_test

import (
	"context"
	"database/sql"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/storetest"
)

type pathPlanQuerier struct {
	*sql.DB

	query string
	args  []any
}

func (q *pathPlanQuerier) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	q.query, q.args = query, args
	return q.DB.QueryRowContext(ctx, query, args...)
}

func TestNodeByPathUsesLiveNameIndex(t *testing.T) {
	t.Parallel()
	for _, driver := range storetest.WalkTestDrivers() {
		t.Run(driver.Name, func(t *testing.T) {
			s := storetest.NewTestStoreWithDriver(t, driver.Driver)
			directory, err := s.MkdirAll(t.Context(), "/corpus/wide")
			require.NoError(t, err)
			q := &pathPlanQuerier{DB: s.DB}
			got, err := s.NodeByPathIn(t.Context(), q, "/corpus/wide")
			require.NoError(t, err)
			require.Equal(t, directory.ID, got.ID)
			plan := storetest.ExplainQueryPlan(t, s, q.query, q.args...)
			// SQLite 3.55 reports an index-only lookup as COVERING INDEX.
			plan = strings.ReplaceAll(plan, "USING COVERING INDEX", "USING INDEX")
			require.Contains(t, plan, "SEARCH child USING INDEX live_sibling_names (parent_id=? AND name=?)")
		})
	}
}
