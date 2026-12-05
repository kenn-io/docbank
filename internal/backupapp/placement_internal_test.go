package backupapp

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/internal/store"
)

type cancelSecondPlacementQuery struct {
	rowQuerier

	cancel  context.CancelFunc
	queries int
}

func (q *cancelSecondPlacementQuery) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	q.queries++
	if q.queries == 2 {
		q.cancel()
	}
	return q.rowQuerier.QueryContext(ctx, query, args...)
}

func TestEncodePlacementManifestSecondQueryCancellation(t *testing.T) {
	s, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "docbank.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	snapshot, err := s.BeginMetadataSnapshot(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, snapshot.Close()) })
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	q := &cancelSecondPlacementQuery{rowQuerier: snapshot, cancel: cancel}

	raw, err := encodePlacementManifest(ctx, q)
	require.Equal(t, 2, q.queries)
	require.Nil(t, raw)
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorContains(t, err, "listing placement locations")
}
