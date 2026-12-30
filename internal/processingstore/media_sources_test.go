package processingstore_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/storetest"
)

func TestMediaSourceKeyKeepsRemoteIdentitiesSeparate(t *testing.T) {
	t.Parallel()
	vault := "00000000-0000-4000-8000-000000000001"
	a, err := processingstore.MediaSourceKey("remote_recording", vault, "cap.cloud", "app-a", "recording-a")
	require.NoError(t, err)
	b, err := processingstore.MediaSourceKey("remote_recording", vault, "cap.cloud", "app-a", "recording-b")
	require.NoError(t, err)
	require.NotEqual(t, a, b)
	c, err := processingstore.MediaSourceKey("remote_recording", vault, "cap.cloud", "app-b", "recording-a")
	require.NoError(t, err)
	require.NotEqual(t, a, c)
	_, err = processingstore.MediaSourceKey("supplied_media", vault, "cap.cloud", "", strings.Repeat("a", 64))
	require.Error(t, err)

	s := storetest.New(t)
	var n int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT count(*) FROM sqlite_schema
		WHERE type='table' AND name IN ('media_sources','media_source_versions',
		'media_occurrences','media_input_artifacts','media_operations')`).Scan(&n))
	require.Equal(t, 5, n)
}
