package store_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

func checkChecksumRecordingSQLite(t *testing.T) {
	t.Helper()
	t.Parallel()
	checkChecksumRecording(t, storetest.New(t))
}

func checkChecksumRecordingPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	checkChecksumRecording(t, storetest.NewPostgresQueryStore(t))
}

func checkChecksumRecording(t *testing.T, s *store.Store) {
	t.Helper()
	ctx := t.Context()
	const hash = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const md5 = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	_, err := s.WriteDB.ExecContext(ctx, `INSERT INTO blobs(hash,size,created_at) VALUES($1,17,$2)`, hash, "2026-01-01T00:00:00.000000000Z")
	require.NoError(t, err)
	record := corestore.BlobChecksumRecord{BlobSHA256: hash, MD5: md5}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	require.ErrorIs(t, s.RecordVerifiedBlobChecksum(cancelled, record), context.Canceled)
	_, err = s.BlobChecksums(ctx, hash)
	require.ErrorIs(t, err, corestore.ErrNotFound)
	require.NoError(t, s.RecordVerifiedBlobChecksum(ctx, record))
	require.NoError(t, s.RecordVerifiedBlobChecksum(ctx, record))
	require.ErrorContains(t, s.RecordVerifiedBlobChecksum(ctx, corestore.BlobChecksumRecord{
		BlobSHA256: hash, MD5: "cccccccccccccccccccccccccccccccc",
	}), "different MD5")
	stored, err := s.BlobChecksums(ctx, hash)
	require.NoError(t, err)
	require.Equal(t, record, stored)
	const missing = "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"
	require.ErrorIs(t, s.RecordVerifiedBlobChecksum(ctx, corestore.BlobChecksumRecord{
		BlobSHA256: missing, MD5: md5,
	}), corestore.ErrNotFound)
	_, err = s.BlobChecksums(ctx, missing)
	require.ErrorIs(t, err, corestore.ErrNotFound)
}
