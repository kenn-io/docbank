package store

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"time"

	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/kit/packstore"
)

// PackCatalog adapts docbank's blob membership and physical metadata to Kit's
// application-neutral storage engine. A blobs row establishes logical
// membership; indexed loose state or a pack mapping separately grants read
// authority. Nodes, versions, and future external pins decide whether GC may
// remove logical membership.
type PackCatalog struct{ store *Store }

// NewPackCatalog constructs a packed-storage catalog over s.
func NewPackCatalog(s *Store) *PackCatalog { return &PackCatalog{store: s} }

var _ packstore.Catalog = (*PackCatalog)(nil)
var _ packstore.LocationResolver = (*PackCatalog)(nil)

// ResolveLocations exposes the store-scoped physical authority used by Kit's
// multi-location reader. Maintenance still uses the released single-layout
// Catalog surface as a thin adapter over the same rows.
func (c *PackCatalog) ResolveLocations(
	ctx context.Context, hash packstore.Hash,
) (packstore.Resolution, error) {
	return c.store.ResolveBlobLocations(ctx, hash)
}

// PrimaryStoreID identifies the built-in filesystem backend.
func (c *PackCatalog) PrimaryStoreID() packstore.StoreID {
	return packstore.StoreID(c.store.PrimaryStoreID)
}

// PrimaryOwnership is the fixed local namespace identity. Unlike secondary
// bindings its location is implicit in the vault, but Kit still uses the
// marker to fence destructive physical work.
func (c *PackCatalog) PrimaryOwnership() packstore.Ownership {
	// Kit's packstore.Catalog interface gives this method no context.
	primary, err := c.store.PrimaryBlobStore(context.Background())
	if err != nil {
		return packstore.Ownership{}
	}
	return packstore.Ownership{
		Format: packstore.OwnershipFormatV1,
		Vault:  c.store.VaultID(),
		Store:  packstore.StoreID(primary.ID),
		Epoch:  primary.OwnershipEpoch,
	}
}

// PackRestoreCatalog grants packed authority in an unpublished restored
// database. It deliberately accepts a *sql.DB rather than a Store because Kit
// owns the staged database lifecycle until restore publication.
type PackRestoreCatalog struct{ db *sql.DB }

// NewPackRestoreCatalog constructs a restore-only packed catalog over db.
func NewPackRestoreCatalog(db *sql.DB) *PackRestoreCatalog { return &PackRestoreCatalog{db: db} }

var _ packstore.RestoreCatalog = (*PackRestoreCatalog)(nil)

// ReplaceRestoredPacks atomically discards pack metadata captured from the
// source vault and grants authority only to packs Kit published and verified
// in the restore target.
func (c *PackRestoreCatalog) ReplaceRestoredPacks(
	ctx context.Context, records []packstore.PackRecord, adoptions []packstore.Adoption,
) error {
	packIDs := make(map[string]struct{}, len(records))
	for _, record := range records {
		if err := record.Validate(); err != nil {
			return fmt.Errorf("validating restored blob pack %s: %w", record.PackID, err)
		}
		if _, duplicate := packIDs[record.PackID]; duplicate {
			return fmt.Errorf("duplicate restored blob pack %s", record.PackID)
		}
		packIDs[record.PackID] = struct{}{}
	}
	hashes := make(map[packstore.Hash]struct{}, len(adoptions))
	for _, adoption := range adoptions {
		if err := adoption.Entry.Validate(); err != nil {
			return fmt.Errorf("validating restored packed blob %s: %w", adoption.Entry.Hash, err)
		}
		if _, ok := packIDs[adoption.Entry.PackID]; !ok {
			return fmt.Errorf("restored packed blob %s names unknown pack %s",
				adoption.Entry.Hash, adoption.Entry.PackID)
		}
		if _, duplicate := hashes[adoption.Entry.Hash]; duplicate {
			return fmt.Errorf("duplicate restored packed blob %s", adoption.Entry.Hash)
		}
		hashes[adoption.Entry.Hash] = struct{}{}
	}

	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("beginning restored pack catalog replacement: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	primary, err := corestore.PrimaryBlobStoreTx(ctx, tx)
	if err != nil {
		return fmt.Errorf("reading restored primary blob store: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM blob_pack_entries`); err != nil {
		return fmt.Errorf("clearing restored packed blob mappings: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM blob_packs`); err != nil {
		return fmt.Errorf("clearing restored blob pack records: %w", err)
	}
	if err := insertRestoredPacksTx(ctx, tx, primary.ID, records, adoptions); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("committing restored pack catalog replacement: %w", err)
	}
	return nil
}

// insertRestoredPacksTx installs physical authority already verified by the restore reader.
func insertRestoredPacksTx(ctx context.Context, tx *sql.Tx, storeID string, records []packstore.PackRecord, adoptions []packstore.Adoption) error {
	for _, record := range records {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO blob_packs (store_id, pack_id, entry_count, stored_bytes, created_at)
			VALUES ($1, $2, $3, $4, $5)`, storeID, record.PackID, record.EntryCount, record.StoredBytes,
			record.CreatedAt.UTC().Format(corestore.TimestampLayout)); err != nil {
			return fmt.Errorf("recording restored blob pack %s: %w", record.PackID, err)
		}
	}
	for _, adoption := range adoptions {
		if err := writeAdoption(ctx, tx, storeID, adoption.Entry, false); err != nil {
			return err
		}
	}
	for _, record := range records {
		if err := finalizePackScanHash(ctx, tx, storeID, record.PackID); err != nil {
			return err
		}
	}
	return nil
}

func (c *PackCatalog) Resolve(ctx context.Context, hash packstore.Hash) (packstore.Location, error) {
	row := c.store.DB.QueryRowContext(ctx, `
		SELECT l.encoding, l.stored_size,
		       i.pack_id, i.pack_offset, i.stored_len, i.raw_len, i.flags, i.crc32c
		FROM blobs b
		LEFT JOIN blob_locations l
		  ON l.blob_hash = b.hash AND l.store_id = $1
		LEFT JOIN blob_pack_entries i
		  ON i.blob_hash = l.blob_hash AND i.store_id = l.store_id
		WHERE b.hash = $2`, c.store.PrimaryStoreID, hash.String())
	var looseEncoding, packID sql.NullString
	var looseStored sql.NullInt64
	var offset, stored, raw, flags, crc sql.NullInt64
	if err := row.Scan(
		&looseEncoding, &looseStored, &packID, &offset, &stored, &raw, &flags, &crc,
	); err != nil {
		if err == sql.ErrNoRows {
			return packstore.Location{}, nil
		}
		return packstore.Location{}, fmt.Errorf("resolving packed blob %s: %w", hash, err)
	}
	location := packstore.Location{Member: true}
	if !packID.Valid {
		if !looseEncoding.Valid || !looseStored.Valid {
			return packstore.Location{}, fmt.Errorf(
				"resolving blob %s: %w", hash, corestore.ErrPhysicalAuthorityMissing,
			)
		}
		return location, nil
	}
	if !offset.Valid || !stored.Valid || !raw.Valid || !flags.Valid || !crc.Valid ||
		flags.Int64 < 0 || flags.Int64 > math.MaxUint8 || crc.Int64 < 0 || crc.Int64 > math.MaxUint32 {
		return packstore.Location{}, fmt.Errorf("packed blob %s has invalid footer metadata", hash)
	}
	entry := packstore.IndexEntry{Hash: hash, PackID: packID.String,
		Offset: offset.Int64, StoredLen: stored.Int64, RawLen: raw.Int64,
		Flags: uint8(flags.Int64), CRC32C: uint32(crc.Int64)}
	if err := entry.Validate(); err != nil {
		return packstore.Location{}, fmt.Errorf("validating packed blob %s: %w", hash, err)
	}
	location.Pack = &entry
	return location, nil
}

func (c *PackCatalog) ListReferences(ctx context.Context) (packstore.ReferenceInventory, error) {
	rows, err := c.store.DB.QueryContext(ctx, `SELECT hash FROM blobs ORDER BY hash`)
	if err != nil {
		return packstore.ReferenceInventory{}, fmt.Errorf("listing blob references: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var refs []packstore.Reference
	complete := true
	for rows.Next() {
		var original string
		if err := rows.Scan(&original); err != nil {
			return packstore.ReferenceInventory{}, fmt.Errorf("scanning blob reference: %w", err)
		}
		hash, err := packstore.ParseHash(original)
		if err != nil {
			complete = false
			slog.Error("malformed blob hash; suppressing destructive packed-storage repair",
				"hash", original, "error", err)
			continue
		}
		refs = append(refs, packstore.Reference{Hash: hash, OriginalHashes: []string{original}})
	}
	if err := rows.Err(); err != nil {
		return packstore.ReferenceInventory{}, fmt.Errorf("listing blob references: %w", err)
	}
	return packstore.ReferenceInventory{References: refs, Complete: complete}, nil
}

func (c *PackCatalog) ListUnpacked(ctx context.Context) ([]packstore.Candidate, error) {
	rows, err := c.store.DB.QueryContext(ctx, `
		SELECT b.hash, b.size, l.encoding
		FROM blobs b JOIN blob_locations l ON l.blob_hash = b.hash
		WHERE l.store_id = $1 AND l.kind = $2 AND l.pack_eligible = 1
		ORDER BY b.hash`, c.store.PrimaryStoreID, corestore.BlobLocationKindLoose)
	if err != nil {
		return nil, fmt.Errorf("listing unpacked blobs: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var result []packstore.Candidate
	for rows.Next() {
		var original string
		var encoding string
		var size int64
		if err := rows.Scan(&original, &size, &encoding); err != nil {
			return nil, fmt.Errorf("scanning unpacked blob: %w", err)
		}
		hash, err := packstore.ParseHash(original)
		if err != nil {
			slog.Error("malformed unpacked blob hash; preserving loose content",
				"hash", original, "error", err)
			continue
		}
		path := hash.String()[:2] + "/" + hash.String()
		switch encoding {
		case corestore.LooseEncodingRaw:
		case corestore.LooseEncodingZstd:
			path += ".zst"
		default:
			return nil, fmt.Errorf("unpacked blob %s has invalid loose encoding %q", hash, encoding)
		}
		result = append(result, packstore.Candidate{Hash: hash,
			OriginalHashes: []string{original}, Paths: []string{path}, Size: size})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("listing unpacked blobs: %w", err)
	}
	return result, nil
}

func (c *PackCatalog) ListIndexed(ctx context.Context) ([]packstore.IndexEntry, error) {
	return c.listEntries(ctx, `
		SELECT blob_hash, pack_id, pack_offset, stored_len, raw_len, flags, crc32c
		FROM blob_pack_entries WHERE store_id = $1 ORDER BY blob_hash`,
		c.store.PrimaryStoreID)
}

func (c *PackCatalog) ListPackRecords(ctx context.Context) ([]packstore.PackRecord, error) {
	rows, err := c.store.DB.QueryContext(ctx, `
		SELECT pack_id, entry_count, stored_bytes, created_at
		FROM blob_packs WHERE store_id = $1 ORDER BY created_at, pack_id`,
		c.store.PrimaryStoreID)
	if err != nil {
		return nil, fmt.Errorf("listing blob packs: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var result []packstore.PackRecord
	for rows.Next() {
		record, err := scanPackRecord(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, record)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("listing blob packs: %w", err)
	}
	return result, nil
}

func (c *PackCatalog) ListPackEntries(ctx context.Context, packID string) ([]packstore.IndexEntry, error) {
	return c.listEntries(ctx, `
		SELECT blob_hash, pack_id, pack_offset, stored_len, raw_len, flags, crc32c
		FROM blob_pack_entries
		WHERE store_id = $1 AND pack_id = $2 ORDER BY blob_hash`,
		c.store.PrimaryStoreID, packID)
}

func (c *PackCatalog) HasPackRecord(ctx context.Context, packID string) (bool, error) {
	var exists bool
	if err := c.store.DB.QueryRowContext(ctx,
		`SELECT EXISTS(
			SELECT 1 FROM blob_packs WHERE store_id = $1 AND pack_id = $2
		)`, c.store.PrimaryStoreID, packID).Scan(&exists); err != nil {
		return false, fmt.Errorf("checking blob pack %s: %w", packID, err)
	}
	return exists, nil
}

func (c *PackCatalog) PruneUnreferenced(ctx context.Context) (int64, error) {
	var out int64
	err := c.store.WithStorageTx(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `
		DELETE FROM blob_pack_entries
		WHERE store_id = $1
		  AND NOT EXISTS (
			SELECT 1 FROM blobs b WHERE b.hash = blob_pack_entries.blob_hash
		  )`, c.store.PrimaryStoreID)
		if err != nil {
			return fmt.Errorf("pruning unreferenced pack mappings: %w", err)
		}
		n, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("counting pruned pack mappings: %w", err)
		}
		out = n
		return nil
	})
	return out, err
}

func (c *PackCatalog) RecordPack(ctx context.Context, record packstore.PackRecord, adoptions []packstore.Adoption) error {
	return c.writePack(ctx, record, adoptions, false)
}

func (c *PackCatalog) AdoptPack(ctx context.Context, record packstore.PackRecord, adoptions []packstore.Adoption) error {
	return c.writePack(ctx, record, adoptions, true)
}

func (c *PackCatalog) writePack(ctx context.Context, record packstore.PackRecord,
	adoptions []packstore.Adoption, replace bool) error {
	if err := record.Validate(); err != nil {
		return fmt.Errorf("validating blob pack %s: %w", record.PackID, err)
	}
	return c.store.WithStorageTx(ctx, func(tx *sql.Tx) error {
		hashes := make([]string, 0, len(adoptions))
		for _, adoption := range adoptions {
			hashes = append(hashes, adoption.Entry.Hash.String())
		}
		packs, err := c.store.PackSummaryKeysTx(ctx, tx, hashes)
		if err != nil {
			return err
		}
		packs = append(packs, [2]string{c.store.PrimaryStoreID, record.PackID})
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO blob_packs (store_id, pack_id, entry_count, stored_bytes, created_at)
			VALUES ($1, $2, $3, $4, $5)`, c.store.PrimaryStoreID, record.PackID,
			record.EntryCount, record.StoredBytes,
			record.CreatedAt.UTC().Format(corestore.TimestampLayout)); err != nil {
			return fmt.Errorf("recording blob pack %s: %w", record.PackID, err)
		}
		for _, adoption := range adoptions {
			if err := adoption.Entry.Validate(); err != nil {
				return fmt.Errorf("validating packed blob %s: %w", adoption.Entry.Hash, err)
			}
			if adoption.Entry.PackID != record.PackID {
				return fmt.Errorf("pack entry %s names %s, expected %s",
					adoption.Entry.Hash, adoption.Entry.PackID, record.PackID)
			}
			if err := writeAdoption(
				ctx, tx, c.store.PrimaryStoreID, adoption.Entry, replace,
			); err != nil {
				return err
			}
		}
		if err := finalizePackScanHash(ctx, tx, c.store.PrimaryStoreID, record.PackID); err != nil {
			return err
		}
		return c.store.RefreshPackSummariesTx(ctx, tx, packs)
	})
}

func finalizePackScanHash(
	ctx context.Context,
	tx *sql.Tx,
	storeID string,
	packID string,
) error {
	result, err := tx.ExecContext(ctx, `
		UPDATE blob_packs
		SET scan_hash = COALESCE((
			SELECT MIN(blob_hash) FROM blob_pack_entries
			WHERE store_id = $1 AND pack_id = $2
		), '')
		WHERE store_id = $3 AND pack_id = $4`,
		storeID, packID, storeID, packID)
	if err != nil {
		return fmt.Errorf("finalizing scan hash for blob pack %s: %w", packID, err)
	}
	if err := requireOneRow(result, "finalizing scan hash for blob pack "+packID); err != nil {
		return err
	}
	return nil
}

func writeAdoption(
	ctx context.Context,
	tx *sql.Tx,
	storeID string,
	entry packstore.IndexEntry,
	replace bool,
) error {
	generation, err := corestore.BlobLocationGeneration()
	if err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `
		INSERT INTO blob_locations(
			blob_hash, store_id, generation, kind, encoding, stored_size, pack_eligible
		)
		SELECT $1, $2, $3, $4, NULL, $5, CASE WHEN CAST($6 AS BIGINT) <= $7 THEN 1 ELSE 0 END
		WHERE EXISTS (SELECT 1 FROM blobs WHERE hash = $8)
		ON CONFLICT(blob_hash, store_id) DO UPDATE SET
			generation=excluded.generation,
			kind=excluded.kind,
			encoding=NULL,
			stored_size=excluded.stored_size,
			pack_eligible=excluded.pack_eligible`,
		entry.Hash.String(), storeID, generation, corestore.BlobLocationKindPacked,
		entry.StoredLen, entry.RawLen, corestore.MaxPackEligibleBytes, entry.Hash.String(),
	)
	if err != nil {
		return fmt.Errorf("recording packed blob location %s: %w", entry.Hash, err)
	}
	if err := requireOneRow(result, "recording packed blob location "+entry.Hash.String()); err != nil {
		return err
	}
	if replace {
		result, err = tx.ExecContext(ctx, `
			INSERT INTO blob_pack_entries
				(blob_hash, store_id, pack_id, pack_offset, stored_len, raw_len, flags, crc32c)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
			ON CONFLICT(blob_hash, store_id) DO UPDATE SET
				pack_id=excluded.pack_id, pack_offset=excluded.pack_offset,
				stored_len=excluded.stored_len, raw_len=excluded.raw_len,
				flags=excluded.flags, crc32c=excluded.crc32c`,
			entry.Hash.String(), storeID, entry.PackID, entry.Offset, entry.StoredLen,
			entry.RawLen, entry.Flags, entry.CRC32C)
		if err != nil {
			return fmt.Errorf("adopting packed blob %s: %w", entry.Hash, err)
		}
		if err := requireOneRow(result, "adopting packed blob "+entry.Hash.String()); err != nil {
			return err
		}
		return nil
	}
	result, err = tx.ExecContext(ctx, `
		INSERT INTO blob_pack_entries
			(blob_hash, store_id, pack_id, pack_offset, stored_len, raw_len, flags, crc32c)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
		entry.Hash.String(), storeID, entry.PackID, entry.Offset, entry.StoredLen,
		entry.RawLen, entry.Flags, entry.CRC32C)
	if err != nil {
		return fmt.Errorf("recording packed blob %s: %w", entry.Hash, err)
	}
	if err := requireOneRow(result, "recording packed blob "+entry.Hash.String()); err != nil {
		return err
	}
	return nil
}

// RepairBlobAuthority atomically makes one already-verified loose receipt the
// physical authority for an existing blob. Logical membership, nodes, content
// versions, and immutable pack bytes are preserved; only the packed mapping is
// retired so maintenance can reclaim its dead bytes later.
func (s *Store) RepairBlobAuthority(
	ctx context.Context, hash string, size int64, physical corestore.BlobPhysical,
) (int64, error) {
	var references int64
	err := s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		var err error
		references, err = s.repairBlobAuthorityTx(ctx, tx, hash, size, physical)
		return err
	})
	if err != nil {
		return 0, err
	}
	return references, nil
}

// RecordRestoredLooseContent records Kit's verified receipts in one transaction
// before the restored database is published. A rejected receipt leaves the
// entire batch unchanged.
func (s *Store) RecordRestoredLooseContent(ctx context.Context, receipts []packstore.WriteResult) error {
	return s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		for _, receipt := range receipts {
			encoding, err := corestore.LooseEncodingName(receipt.Encoding)
			if err != nil {
				return fmt.Errorf("recording restored blob %s: %w", receipt.Hash, err)
			}
			if _, err := s.repairBlobAuthorityTx(ctx, tx, receipt.Hash.String(), receipt.Size, corestore.BlobPhysical{
				Encoding: encoding, StoredBytes: receipt.StoredSize,
				PackEligible: receipt.Size <= corestore.MaxPackEligibleBytes,
			}); err != nil {
				return fmt.Errorf("recording restored blob %s: %w", receipt.Hash, err)
			}
		}
		return nil
	})
}

func (s *Store) repairBlobAuthorityTx(
	ctx context.Context, tx *sql.Tx, hash string, size int64, physical corestore.BlobPhysical,
) (int64, error) {
	storage, err := corestore.NormalizeBlobPhysical(size, []corestore.BlobPhysical{physical})
	if err != nil {
		return 0, fmt.Errorf("recording repaired blob %s: %w", hash, err)
	}
	var references int64
	var recordedSize int64
	err = tx.QueryRowContext(ctx, `SELECT size FROM blobs WHERE hash = $1`, hash).Scan(&recordedSize)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, corestore.ErrNotFound
	}
	if err != nil {
		return 0, fmt.Errorf("reading repaired blob %s: %w", hash, err)
	}
	if recordedSize != size {
		return 0, fmt.Errorf("blob %s: recorded size %d does not match repaired size %d",
			hash, recordedSize, size)
	}
	if err := corestore.EnsureBlobChecksumTx(ctx, tx, corestore.BlobChecksumRecord{
		BlobSHA256: hash, MD5: storage.MD5,
	}); err != nil {
		return 0, err
	}
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM content_versions WHERE blob_hash = $1`, hash,
	).Scan(&references); err != nil {
		return 0, fmt.Errorf("counting repaired blob references %s: %w", hash, err)
	}
	if err := s.WriteLooseDocumentLocationTx(ctx, tx, hash, storage); err != nil {
		return 0, err
	}
	return references, nil
}

func (c *PackCatalog) DeletePackRecord(ctx context.Context, packID string) error {
	return c.store.WithStorageTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			DELETE FROM blob_locations
			WHERE store_id=$1 AND kind=$2
			  AND blob_hash IN (
			    SELECT blob_hash FROM blob_pack_entries
			    WHERE store_id=$3 AND pack_id=$4
			  )`,
			c.store.PrimaryStoreID, corestore.BlobLocationKindPacked,
			c.store.PrimaryStoreID, packID,
		); err != nil {
			return fmt.Errorf("revoking blob pack %s locations: %w", packID, err)
		}
		if _, err := tx.ExecContext(ctx, `
			DELETE FROM blob_packs WHERE store_id = $1 AND pack_id = $2`,
			c.store.PrimaryStoreID, packID,
		); err != nil {
			return fmt.Errorf("deleting blob pack %s: %w", packID, err)
		}
		return nil
	})
}

func (c *PackCatalog) DeleteIndexEntry(ctx context.Context, hash packstore.Hash) error {
	return c.store.WithStorageTx(ctx, func(tx *sql.Tx) error {
		packs, err := c.store.PackSummaryKeysTx(ctx, tx, []string{hash.String()})
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			DELETE FROM blob_pack_entries WHERE blob_hash = $1 AND store_id = $2`,
			hash.String(), c.store.PrimaryStoreID); err != nil {
			return fmt.Errorf("deleting packed blob mapping %s: %w", hash, err)
		}
		if _, err := tx.ExecContext(ctx, `
			DELETE FROM blob_locations
			WHERE blob_hash = $1 AND store_id = $2 AND kind = $3`,
			hash.String(), c.store.PrimaryStoreID, corestore.BlobLocationKindPacked); err != nil {
			return fmt.Errorf("revoking packed blob location %s: %w", hash, err)
		}
		return c.store.RefreshPackSummariesTx(ctx, tx, packs)
	})
}

func (c *PackCatalog) ListPackUsage(ctx context.Context) ([]packstore.PackUsage, error) {
	// SQLite triggers and PostgreSQL mutation helpers maintain these summaries
	// when mappings or blob membership change. Reporting usage visits packs.
	rows, err := c.store.DB.QueryContext(ctx, `
		SELECT pack_id, entry_count, stored_bytes, created_at,
		       live_entries, live_stored_bytes, live_raw_bytes,
		       max_live_stored_len, max_live_raw_len
		FROM blob_packs
		WHERE store_id = $1
		ORDER BY created_at, pack_id`, c.store.PrimaryStoreID)
	if err != nil {
		return nil, fmt.Errorf("listing blob pack usage: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var result []packstore.PackUsage
	for rows.Next() {
		var packID, created string
		var usage packstore.PackUsage
		if err := rows.Scan(&packID, &usage.EntryCount, &usage.StoredBytes, &created,
			&usage.LiveEntries, &usage.LiveStoredBytes, &usage.LiveRawBytes,
			&usage.MaxLiveStoredLen, &usage.MaxLiveRawLen); err != nil {
			return nil, fmt.Errorf("scanning blob pack usage: %w", err)
		}
		createdAt, err := time.Parse(corestore.TimestampLayout, created)
		if err != nil {
			return nil, fmt.Errorf("parsing blob pack %s creation time: %w", packID, err)
		}
		usage.PackID, usage.CreatedAt = packID, createdAt
		result = append(result, usage)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("listing blob pack usage: %w", err)
	}
	return result, nil
}

func (c *PackCatalog) ListLivePackEntries(ctx context.Context, packID string) ([]packstore.IndexEntry, error) {
	return c.listEntries(ctx, `
		SELECT i.blob_hash, i.pack_id, i.pack_offset, i.stored_len, i.raw_len, i.flags, i.crc32c
		FROM blob_pack_entries i JOIN blobs b ON b.hash = i.blob_hash
		WHERE i.store_id = $1 AND i.pack_id = $2 ORDER BY i.blob_hash`,
		c.store.PrimaryStoreID, packID)
}

func (c *PackCatalog) CommitRepack(ctx context.Context, sourceIDs []string,
	records []packstore.PackRecord, moves []packstore.RepackMove) error {
	sources := make(map[string]struct{}, len(sourceIDs))
	for _, id := range sourceIDs {
		if _, duplicate := sources[id]; duplicate {
			return fmt.Errorf("duplicate repack source %s", id)
		}
		sources[id] = struct{}{}
	}
	newPacks := make(map[string]struct{}, len(records))
	for _, record := range records {
		if err := record.Validate(); err != nil {
			return fmt.Errorf("validating replacement pack %s: %w", record.PackID, err)
		}
		if _, duplicate := newPacks[record.PackID]; duplicate {
			return fmt.Errorf("duplicate replacement pack %s", record.PackID)
		}
		newPacks[record.PackID] = struct{}{}
	}
	expected := make(map[packstore.Hash]string, len(moves))
	for _, move := range moves {
		if err := move.NewEntry.Validate(); err != nil {
			return fmt.Errorf("validating replacement blob %s: %w", move.NewEntry.Hash, err)
		}
		if _, ok := sources[move.OldPackID]; !ok {
			return fmt.Errorf("repack move for %s names unknown source %s", move.NewEntry.Hash, move.OldPackID)
		}
		if _, ok := newPacks[move.NewEntry.PackID]; !ok {
			return fmt.Errorf("repack move for %s names unknown replacement %s", move.NewEntry.Hash, move.NewEntry.PackID)
		}
		if _, duplicate := expected[move.NewEntry.Hash]; duplicate {
			return fmt.Errorf("duplicate repack move for %s", move.NewEntry.Hash)
		}
		expected[move.NewEntry.Hash] = move.OldPackID
	}
	return c.store.WithStorageTx(ctx, func(tx *sql.Tx) error {
		actual, err := c.store.liveMappingsForPacks(ctx, tx, c.store.PrimaryStoreID, sourceIDs)
		if err != nil {
			return err
		}
		if len(actual) != len(expected) {
			return fmt.Errorf("repack live mapping set changed: expected %d, found %d", len(expected), len(actual))
		}
		for hash, oldID := range expected {
			if actual[hash] != oldID {
				return fmt.Errorf("repack mapping changed for %s", hash)
			}
		}
		for _, record := range records {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO blob_packs (
					store_id, pack_id, entry_count, stored_bytes, created_at
				) VALUES ($1, $2, $3, $4, $5)`,
				c.store.PrimaryStoreID, record.PackID, record.EntryCount, record.StoredBytes,
				record.CreatedAt.UTC().Format(corestore.TimestampLayout)); err != nil {
				return fmt.Errorf("recording replacement pack %s: %w", record.PackID, err)
			}
		}
		for _, move := range moves {
			e := move.NewEntry
			generation, err := corestore.BlobLocationGeneration()
			if err != nil {
				return err
			}
			result, err := tx.ExecContext(ctx, `
				UPDATE blob_pack_entries
				SET pack_id = $1, pack_offset = $2, stored_len = $3, raw_len = $4, flags = $5, crc32c = $6
				WHERE blob_hash = $7 AND store_id = $8 AND pack_id = $9
				  AND EXISTS (SELECT 1 FROM blobs WHERE hash = $10)`,
				e.PackID, e.Offset, e.StoredLen, e.RawLen, e.Flags, e.CRC32C,
				e.Hash.String(), c.store.PrimaryStoreID, move.OldPackID, e.Hash.String())
			if err != nil {
				return fmt.Errorf("moving packed blob %s: %w", e.Hash, err)
			}
			if err := requireOneRow(result, "moving packed blob "+e.Hash.String()); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `
				UPDATE blob_locations
				SET generation = $1, stored_size = $2
				WHERE blob_hash = $3 AND store_id = $4`,
				generation, e.StoredLen, e.Hash.String(), c.store.PrimaryStoreID,
			); err != nil {
				return fmt.Errorf("advancing repacked blob %s generation: %w", e.Hash, err)
			}
		}
		for _, record := range records {
			if err := finalizePackScanHash(
				ctx, tx, c.store.PrimaryStoreID, record.PackID,
			); err != nil {
				return err
			}
		}
		packs := make([][2]string, 0, len(sourceIDs)+len(records))
		for _, id := range sourceIDs {
			packs = append(packs, [2]string{c.store.PrimaryStoreID, id})
		}
		for _, record := range records {
			packs = append(packs, [2]string{c.store.PrimaryStoreID, record.PackID})
		}
		return c.store.RefreshPackSummariesTx(ctx, tx, packs)
	})
}

func (s *Store) liveMappingsForPacks(
	ctx context.Context,
	tx *sql.Tx,
	storeID string,
	packIDs []string,
) (map[packstore.Hash]string, error) {
	if len(packIDs) == 0 {
		return map[packstore.Hash]string{}, nil
	}
	encoded, err := json.Marshal(packIDs)
	if err != nil {
		return nil, err
	}
	d := corestore.MetadataJSONDialect{Postgres: s.PostgresSchema != ""}
	query := `SELECT i.blob_hash, i.pack_id FROM blob_pack_entries i
        JOIN blobs b ON b.hash = i.blob_hash
        WHERE i.store_id = $1 AND i.pack_id IN (SELECT value FROM ` + d.ArrayValues("$2") + `)`
	rows, err := tx.QueryContext(ctx, query, storeID, string(encoded))
	if err != nil {
		return nil, fmt.Errorf("checking repack mappings: %w", err)
	}
	defer func() { _ = rows.Close() }()
	result := make(map[packstore.Hash]string)
	for rows.Next() {
		var raw, packID string
		if err := rows.Scan(&raw, &packID); err != nil {
			return nil, fmt.Errorf("scanning repack mapping: %w", err)
		}
		hash, err := packstore.ParseHash(raw)
		if err != nil {
			return nil, fmt.Errorf("parsing repack mapping hash %q: %w", raw, err)
		}
		result[hash] = packID
	}
	return result, rows.Err()
}

func (c *PackCatalog) DeleteEmptyPackRecord(ctx context.Context, packID string) (bool, error) {
	var out bool
	err := c.store.WithStorageTx(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `
		DELETE FROM blob_packs WHERE store_id = $1 AND pack_id = $2
		  AND NOT EXISTS (
			SELECT 1 FROM blob_pack_entries WHERE store_id = $3 AND pack_id = $4
		  )`,
			c.store.PrimaryStoreID, packID, c.store.PrimaryStoreID, packID)
		if err != nil {
			return fmt.Errorf("deleting empty blob pack %s: %w", packID, err)
		}
		n, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("counting deleted blob pack %s: %w", packID, err)
		}
		out = n == 1
		return nil
	})
	return out, err
}

func (c *PackCatalog) ClearPackMetadata(ctx context.Context) error {
	return c.store.WithStorageTx(ctx, func(tx *sql.Tx) error {
		// Unpack has already restored every mapped object as canonical raw
		// loose content. Re-establish that physical authority before retiring
		// the pack catalog so status and later pack passes are immediately
		// truthful without requiring a reopen migration.
		unpacked, err := unpackedBlobAuthority(ctx, tx, c.store.PrimaryStoreID)
		if err != nil {
			return err
		}
		for _, item := range unpacked {
			if err := corestore.WriteLooseLocationTx(
				ctx, tx, c.store.PrimaryStoreID, item.hash,
				corestore.BlobPhysical{
					Encoding: corestore.LooseEncodingRaw, StoredBytes: item.size,
					PackEligible: item.size <= corestore.MaxPackEligibleBytes,
				},
			); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `
			DELETE FROM blob_pack_entries WHERE store_id = $1`,
			c.store.PrimaryStoreID); err != nil {
			return fmt.Errorf("restoring loose authority for unpacked blobs: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `
			DELETE FROM blob_packs WHERE store_id = $1`,
			c.store.PrimaryStoreID); err != nil {
			return fmt.Errorf("clearing blob pack records: %w", err)
		}
		return nil
	})
}

type unpackedBlob struct {
	hash string
	size int64
}

func unpackedBlobAuthority(
	ctx context.Context, tx *sql.Tx, storeID string,
) ([]unpackedBlob, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT e.blob_hash, b.size
		FROM blob_pack_entries e JOIN blobs b ON b.hash = e.blob_hash
		WHERE e.store_id = $1`, storeID)
	if err != nil {
		return nil, fmt.Errorf("listing unpacked blob authority: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var unpacked []unpackedBlob
	for rows.Next() {
		var item unpackedBlob
		if err := rows.Scan(&item.hash, &item.size); err != nil {
			return nil, fmt.Errorf("scanning unpacked blob authority: %w", err)
		}
		unpacked = append(unpacked, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("listing unpacked blob authority: %w", err)
	}
	return unpacked, nil
}

func (c *PackCatalog) listEntries(ctx context.Context, query string, args ...any) ([]packstore.IndexEntry, error) {
	rows, err := c.store.DB.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("listing packed blob mappings: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var result []packstore.IndexEntry
	for rows.Next() {
		entry, err := scanPackEntry(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, entry)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("listing packed blob mappings: %w", err)
	}
	return result, nil
}

func scanPackEntry(row corestore.Scanner) (packstore.IndexEntry, error) {
	var raw string
	var entry packstore.IndexEntry
	var flags, crc int64
	if err := row.Scan(&raw, &entry.PackID, &entry.Offset, &entry.StoredLen, &entry.RawLen, &flags, &crc); err != nil {
		return packstore.IndexEntry{}, fmt.Errorf("scanning packed blob mapping: %w", err)
	}
	if flags < 0 || flags > math.MaxUint8 || crc < 0 || crc > math.MaxUint32 {
		return packstore.IndexEntry{}, fmt.Errorf("packed blob %s has out-of-range footer metadata", raw)
	}
	hash, err := packstore.ParseHash(raw)
	if err != nil {
		return packstore.IndexEntry{}, fmt.Errorf("parsing packed blob hash %q: %w", raw, err)
	}
	entry.Hash, entry.Flags, entry.CRC32C = hash, uint8(flags), uint32(crc)
	if err := entry.Validate(); err != nil {
		return packstore.IndexEntry{}, fmt.Errorf("validating packed blob %s: %w", hash, err)
	}
	return entry, nil
}

func scanPackRecord(row corestore.Scanner) (packstore.PackRecord, error) {
	var record packstore.PackRecord
	var created string
	if err := row.Scan(&record.PackID, &record.EntryCount, &record.StoredBytes, &created); err != nil {
		return packstore.PackRecord{}, fmt.Errorf("scanning blob pack: %w", err)
	}
	createdAt, err := time.Parse(corestore.TimestampLayout, created)
	if err != nil {
		return packstore.PackRecord{}, fmt.Errorf("parsing blob pack %s creation time: %w", record.PackID, err)
	}
	record.CreatedAt = createdAt
	if err := record.Validate(); err != nil {
		return packstore.PackRecord{}, fmt.Errorf("validating blob pack %s: %w", record.PackID, err)
	}
	return record, nil
}

func requireOneRow(result sql.Result, operation string) error {
	n, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("%s: %w", operation, err)
	}
	if n != 1 {
		return fmt.Errorf("%s: expected one affected row, got %d", operation, n)
	}
	return nil
}
