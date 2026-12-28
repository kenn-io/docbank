package store_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/storetest"
)

func TestReceiptCleanupIndexesSQLite(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	for _, test := range []struct {
		name, query, index string
		argument           any
	}{
		{"purge", s.PurgedPhotoReceiptsSQL(), "photo_change_receipts_xmp_file", "[2]"},
		{"prune", s.RetainedPhotoXMPReceiptsSQL(), "photo_change_receipts_xmp_sidecar", int64(2)},
	} {
		t.Run(test.name, func(t *testing.T) {
			tx, err := s.WriteDB.BeginTx(t.Context(), nil)
			require.NoError(t, err)
			defer func() { require.NoError(t, tx.Rollback()) }()

			rows, err := tx.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+test.query, test.argument)
			require.NoError(t, err)
			defer func() { require.NoError(t, rows.Close()) }()
			var details []string
			for rows.Next() {
				var id, parent, unused int
				var detail string
				require.NoError(t, rows.Scan(&id, &parent, &unused, &detail))
				details = append(details, detail)
			}
			require.NoError(t, rows.Err())
			require.Contains(t, strings.Join(details, "\n"), "SEARCH r USING INDEX "+test.index+" (<expr>=?)")
		})
	}
}
