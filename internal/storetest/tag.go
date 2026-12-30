package storetest

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/store"
)

// AssertTagAssignmentCounts: Compare every public definition view with the actual membership rows.
func AssertTagAssignmentCounts(t *testing.T, s *store.Store) {
	t.Helper()
	ctx := t.Context()
	tags, _, err := s.Tags(ctx, 1000, 0)
	require.NoError(t, err)
	for _, tag := range tags {
		var count int
		require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM node_tags WHERE tag_id=$1`, tag.ID).Scan(&count))
		require.Equal(t, count, tag.AssignmentCount, tag.Name)
		byID, err := s.TagByID(ctx, tag.ID)
		require.NoError(t, err)
		require.Equal(t, tag, byID)
		byName, err := s.TagByName(ctx, tag.Name)
		require.NoError(t, err)
		require.Equal(t, tag, byName)
	}
	var ids []int64
	require.NoError(t, corestore.QueryRows(ctx, s.DB, `SELECT id FROM nodes`, nil, func(rows *sql.Rows) error {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return err
		}
		ids = append(ids, id)
		return nil
	}))
	for _, id := range ids {
		page, _, err := s.NodeTags(ctx, id, 1000, 0)
		require.NoError(t, err)
		for _, tag := range page {
			require.Contains(t, tags, tag)
		}
	}
}
