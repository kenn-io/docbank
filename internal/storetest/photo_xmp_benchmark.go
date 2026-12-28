package storetest

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/store"
)

func SeedBenchmarkDirectories(tb testing.TB, s *store.Store, count int) {
	tb.Helper()
	ctx := tb.Context()
	require.NoError(tb, s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `WITH RECURSIVE i(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM i WHERE n<?)
 INSERT INTO nodes(parent_id,name,kind,created_at,modified_at) SELECT ?,printf('unrelated-%06d',n),'dir','2024-01-01T00:00:00.000000000Z','2024-01-01T00:00:00.000000000Z' FROM i`, count, s.RootID())
		return err
	}))
}
