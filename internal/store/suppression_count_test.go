//go:build cgo

package store

import (
	"testing"

	"github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/require"
)

func TestDuplicateSuppressionChecks(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	conn, err := s.db.Conn(ctx)
	require.NoError(t, err)
	defer func() { require.NoError(t, conn.Close()) }()
	reads := 0
	require.NoError(t, conn.Raw(func(driver any) error {
		sqlite, ok := driver.(*sqlite3.SQLiteConn)
		require.True(t, ok)
		return sqlite.RegisterFunc("count_check", func() int {
			reads++
			return 1
		}, false)
	}))
	_, err = conn.ExecContext(ctx, `CREATE TEMP VIEW derivative_purge_suppressions AS
		SELECT '' AS source_sha256, '' AS profile_fingerprint, '' AS build_id, 1 AS active WHERE count_check()`)
	require.NoError(t, err)
	tx, err := conn.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { require.NoError(t, tx.Rollback()) }()
	form := ExtractionResult{BlobHash: fakeHash("ab"), Extractor: legacyPlainTextExtractor, ExtractorVersion: legacyPlainTextExtractorVersion, Status: ExtractionOK, Text: "plain"}
	_, err = extractionResultSuppressedTx(ctx, tx, form)
	require.NoError(t, err)
	single := reads
	require.Positive(t, single)
	reads = 0
	_, err = extractionResultSuppressedTx(ctx, tx, form, form)
	require.NoError(t, err)
	require.Equal(t, single, reads)
}
