package store_test

import (
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
	"testing"
)

func addTestPack(
	t *testing.T,
	s *store.Store,
	packID string,
	entryCount int64,
	storedBytes int64,
	createdAt string,
	scanHash ...string,
) {
	t.Helper()
	scan := ""
	if len(scanHash) > 0 {
		scan = scanHash[0]
	}
	storetest.MustExec(t, s.DB, `
		INSERT INTO blob_packs(
			store_id, pack_id, entry_count, stored_bytes, created_at, scan_hash
		) VALUES(?, ?, ?, ?, ?, ?)`,
		s.PrimaryStoreID, packID, entryCount, storedBytes, createdAt, scan,
	)
}

func addTestPackEntry(
	t *testing.T,
	s *store.Store,
	hash string,
	packID string,
	offset int64,
	storedLen int64,
	rawLen int64,
) {
	t.Helper()
	storetest.MustExec(t, s.DB, `
		INSERT INTO blob_pack_entries(
			blob_hash, store_id, pack_id, pack_offset, stored_len, raw_len, flags, crc32c
		) VALUES(?, ?, ?, ?, ?, ?, 0, 0)`,
		hash, s.PrimaryStoreID, packID, offset, storedLen, rawLen,
	)
}
