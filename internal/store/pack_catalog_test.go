package store_test

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
	"go.kenn.io/kit/pack"
	"go.kenn.io/kit/packstore"
	"go.kenn.io/kit/packstore/packstoretest"
)

func checkPackCatalogContractSQLite(t *testing.T) {
	t.Helper()
	t.Parallel()
	packstoretest.RunCatalogContract(t, newDocbankPackHarness, packstoretest.ContractOptions{
		Now:       time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC),
		NewPackID: pack.NewPackID,
	})
}

func TestListPackUsageTracksMembershipAndRepack(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	h := &docbankPackHarness{t: t, store: s}
	catalog := h.Catalog()
	ctx := t.Context()
	first, second := pack.NewPackID(), pack.NewPackID()
	created := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	a, err := packstore.ParseHash(storetest.FakeHash("aa"))
	require.NoError(t, err)
	b, err := packstore.ParseHash(storetest.FakeHash("bb"))
	require.NoError(t, err)
	dead, err := packstore.ParseHash(storetest.FakeHash("dd"))
	require.NoError(t, err)
	h.SetMember(a, true)
	h.SetMember(b, true)
	h.SetMember(dead, true)
	entryA := packstore.IndexEntry{
		Hash: a, PackID: first, Offset: pack.MinEntryOffset, StoredLen: 5, RawLen: 13,
	}
	entryB := packstore.IndexEntry{
		Hash: b, PackID: first, Offset: pack.MinEntryOffset + 32, StoredLen: 9, RawLen: 27,
	}
	h.PutPack(packstore.PackRecord{
		PackID: first, EntryCount: 3, StoredBytes: 30, CreatedAt: created,
	},
		[]packstore.IndexEntry{entryA, entryB, {
			Hash: dead, PackID: first, Offset: pack.MinEntryOffset + 64, StoredLen: 16, RawLen: 31,
		}})
	h.SetMember(dead, false)
	want := []packstore.PackUsage{{
		PackID: first, EntryCount: 3, StoredBytes: 30, CreatedAt: created,
		LiveEntries: 2, LiveStoredBytes: 14, LiveRawBytes: 40,
		MaxLiveStoredLen: 9, MaxLiveRawLen: 27,
	}}
	usage, err := catalog.ListPackUsage(ctx)
	require.NoError(t, err)
	require.Equal(t, want, usage, "dangling mappings do not count as live content")

	// Restore membership directly to exercise the blob-insert trigger. SetMember
	// also publishes loose authority, which removes the old primary mapping.
	storetest.MustExec(t, s.DB, `INSERT INTO blobs(hash, size, created_at) VALUES (?, 31, ?)`,
		dead.String(), created.Format(corestore.TimestampLayout))
	revived := []packstore.PackUsage{{
		PackID: first, EntryCount: 3, StoredBytes: 30, CreatedAt: created,
		LiveEntries: 3, LiveStoredBytes: 30, LiveRawBytes: 71,
		MaxLiveStoredLen: 16, MaxLiveRawLen: 31,
	}}
	usage, err = catalog.ListPackUsage(ctx)
	require.NoError(t, err)
	require.Equal(t, revived, usage, "restored membership restores totals and maxima")
	h.SetMember(dead, false)

	require.NoError(t, catalog.DeleteIndexEntry(ctx, b))
	want[0].LiveEntries, want[0].LiveStoredBytes, want[0].LiveRawBytes = 1, 5, 13
	want[0].MaxLiveStoredLen, want[0].MaxLiveRawLen = 5, 13
	usage, err = catalog.ListPackUsage(ctx)
	require.NoError(t, err)
	require.Equal(t, want, usage, "removing the largest live mapping reduces totals and maxima")

	entryA.PackID, entryA.Offset = second, pack.MinEntryOffset
	require.NoError(t, catalog.CommitRepack(ctx, []string{first}, []packstore.PackRecord{{
		PackID: second, EntryCount: 1, StoredBytes: 5, CreatedAt: created.Add(time.Second),
	}}, []packstore.RepackMove{{OldPackID: first, NewEntry: entryA}}))
	want = []packstore.PackUsage{
		{PackID: first, EntryCount: 3, StoredBytes: 30, CreatedAt: created},
		{PackID: second, EntryCount: 1, StoredBytes: 5, CreatedAt: created.Add(time.Second),
			LiveEntries: 1, LiveStoredBytes: 5, LiveRawBytes: 13,
			MaxLiveStoredLen: 5, MaxLiveRawLen: 13},
	}
	usage, err = catalog.ListPackUsage(ctx)
	require.NoError(t, err)
	require.Equal(t, want, usage, "repacking retains the empty source until retirement")
}

func TestPackAdoptionClearsLooseAuthority(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	hash, err := packstore.ParseHash("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	require.NoError(t, err)
	storetest.MustFile(t, s, s.RootID(), "compressed.txt", hash.String(), 20, "text/plain",
		corestore.BlobPhysical{Encoding: "zstd", StoredBytes: 9, PackEligible: true})

	packID := pack.NewPackID()
	record := packstore.PackRecord{
		PackID: packID, EntryCount: 1, StoredBytes: 32,
		CreatedAt: time.Date(2026, 7, 20, 0, 0, 0, 0, time.UTC),
	}
	entry := packstore.IndexEntry{
		Hash: hash, PackID: packID, Offset: pack.MinEntryOffset,
		StoredLen: 9, RawLen: 20,
	}
	require.NoError(t, store.NewPackCatalog(s).RecordPack(t.Context(), record, []packstore.Adoption{{
		Entry: entry, OriginalHashes: []string{hash.String()},
	}}))

	physical, err := s.PhysicalContent(t.Context(), hash.String())
	require.NoError(t, err)
	assert.Equal(t, corestore.PhysicalContent{
		Kind: "packed", Encoding: "raw", LogicalBytes: 20, StoredBytes: 9, PackEligible: true,
	}, physical)
	var kind string
	var encoding any
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `
		SELECT kind, encoding FROM blob_locations
		WHERE blob_hash = ? AND store_id = ?`,
		hash.String(), s.PrimaryStoreID).Scan(&kind, &encoding))
	assert.Equal(t, corestore.BlobLocationKindPacked, kind)
	assert.Nil(t, encoding)

	// A later logical reference through the legacy raw-default API must not
	// overwrite the existing packed authority.
	storetest.MustFile(t, s, s.RootID(), "same-content.txt", hash.String(), 20, "text/plain")
	after, err := s.PhysicalContent(t.Context(), hash.String())
	require.NoError(t, err)
	assert.Equal(t, physical, after)
}

func TestDeletingPackRevokesItsPackedLocations(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	hash, err := packstore.ParseHash(storetest.FakeHash("d1"))
	require.NoError(t, err)
	storetest.MustFile(t, s, s.RootID(), "packed.txt", hash.String(), 20, "text/plain")
	packID := pack.NewPackID()
	catalog := store.NewPackCatalog(s)
	require.NoError(t, catalog.RecordPack(ctx, packstore.PackRecord{
		PackID: packID, EntryCount: 1, StoredBytes: 32,
		CreatedAt: time.Date(2026, 7, 20, 0, 0, 0, 0, time.UTC),
	}, []packstore.Adoption{{Entry: packstore.IndexEntry{
		Hash: hash, PackID: packID, Offset: pack.MinEntryOffset,
		StoredLen: 9, RawLen: 20,
	}}}))

	require.NoError(t, catalog.DeletePackRecord(ctx, packID))

	_, err = s.PhysicalContent(ctx, hash.String())
	require.ErrorIs(t, err, corestore.ErrPhysicalAuthorityMissing)
	_, err = catalog.Resolve(ctx, hash)
	require.ErrorIs(t, err, corestore.ErrPhysicalAuthorityMissing)
}

func TestLogicalWritesRejectMissingPhysicalAuthority(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	missingHash, err := packstore.ParseHash(storetest.FakeHash("deadbeef"))
	require.NoError(t, err)
	original := storetest.MustFile(t, s, s.RootID(), "original.txt", missingHash.String(), 20, "text/plain",
		corestore.BlobPhysical{Encoding: "raw", StoredBytes: 20, PackEligible: true})

	packID := pack.NewPackID()
	require.NoError(t, store.NewPackCatalog(s).RecordPack(ctx, packstore.PackRecord{
		PackID: packID, EntryCount: 1, StoredBytes: 32,
		CreatedAt: time.Date(2026, 7, 20, 0, 0, 0, 0, time.UTC),
	}, []packstore.Adoption{{Entry: packstore.IndexEntry{
		Hash: missingHash, PackID: packID, Offset: pack.MinEntryOffset,
		StoredLen: 9, RawLen: 20,
	}}}))
	require.NoError(t, store.NewPackCatalog(s).DeleteIndexEntry(ctx, missingHash))
	_, err = s.PhysicalContent(ctx, missingHash.String())
	require.ErrorIs(t, err, corestore.ErrPhysicalAuthorityMissing)
	_, err = store.NewPackCatalog(s).Resolve(ctx, missingHash)
	require.ErrorIs(t, err, corestore.ErrPhysicalAuthorityMissing)

	var nodesBefore, versionsBefore int64
	require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM nodes`).Scan(&nodesBefore))
	require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM content_versions`).Scan(&versionsBefore))
	_, err = s.CreateFile(ctx, s.RootID(), "duplicate.txt", missingHash.String(), 20, "text/plain",
		corestore.BlobPhysical{Encoding: "raw", StoredBytes: 20, PackEligible: true})
	require.ErrorIs(t, err, corestore.ErrPhysicalAuthorityMissing)
	var nodesAfter, versionsAfter int64
	require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM nodes`).Scan(&nodesAfter))
	require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM content_versions`).Scan(&versionsAfter))
	assert.Equal(t, nodesBefore, nodesAfter)
	assert.Equal(t, versionsBefore, versionsAfter)

	targetHash := storetest.FakeHash("replacement-target")
	target := storetest.MustFile(t, s, s.RootID(), "target.txt", targetHash, 7, "text/plain",
		corestore.BlobPhysical{Encoding: "raw", StoredBytes: 7, PackEligible: true})
	_, _, err = s.ReplaceContent(ctx, target.ID, target.Revision, missingHash.String(), 20, "text/plain",
		corestore.BlobPhysical{Encoding: "raw", StoredBytes: 20, PackEligible: true})
	require.ErrorIs(t, err, corestore.ErrPhysicalAuthorityMissing)
	unchanged := storetest.MustNode(t, s, target.ID)
	assert.Equal(t, target.Revision, unchanged.Revision)
	assert.Equal(t, targetHash, unchanged.BlobHash)

	// Existing logical references remain intact for the explicit repair path.
	stillPresent := storetest.MustNode(t, s, original.ID)
	assert.Equal(t, missingHash.String(), stillPresent.BlobHash)
}

func TestRevertRejectsMissingPhysicalAuthority(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	oldHash, err := packstore.ParseHash(storetest.FakeHash("cab005e"))
	require.NoError(t, err)
	file := storetest.MustFile(t, s, s.RootID(), "document.txt", oldHash.String(), 20, "text/plain")
	oldVersionID := file.CurrentVersionID
	file, _ = storetest.MustReplace(t, s, file.ID, file.Revision, storetest.FakeHash("face"), 9, "text/plain")

	packID := pack.NewPackID()
	require.NoError(t, store.NewPackCatalog(s).RecordPack(ctx, packstore.PackRecord{
		PackID: packID, EntryCount: 1, StoredBytes: 32,
		CreatedAt: time.Date(2026, 7, 20, 0, 0, 0, 0, time.UTC),
	}, []packstore.Adoption{{Entry: packstore.IndexEntry{
		Hash: oldHash, PackID: packID, Offset: pack.MinEntryOffset,
		StoredLen: 9, RawLen: 20,
	}}}))
	require.NoError(t, store.NewPackCatalog(s).DeleteIndexEntry(ctx, oldHash))

	revertedNode, revertedVersion, revertedSource, err := s.RevertContent(
		ctx, file.ID, file.Revision, oldVersionID,
	)
	require.ErrorIs(t, err, corestore.ErrPhysicalAuthorityMissing)
	assert.Empty(t, revertedNode.Kind)
	assert.Empty(t, revertedVersion.ID)
	assert.Empty(t, revertedSource.ID)
	unchanged := storetest.MustNode(t, s, file.ID)
	assert.Equal(t, file.Revision, unchanged.Revision)
	assert.Equal(t, file.CurrentVersionID, unchanged.CurrentVersionID)
}

func TestRepairBlobAuthorityPreservesReferences(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	hash := storetest.FakeHash("a11ce")
	replacementHash := storetest.FakeHash("b0b")
	first := storetest.MustFile(t, s, s.RootID(), "first.txt", hash, 20, "text/plain",
		corestore.BlobPhysical{Encoding: "raw", StoredBytes: 20, PackEligible: true})
	storetest.MustReplace(t, s, first.ID, first.Revision, replacementHash, 9, "text/plain",
		corestore.BlobPhysical{Encoding: "raw", StoredBytes: 9, PackEligible: true})
	storetest.MustFile(t, s, s.RootID(), "second.txt", hash, 20, "text/plain")

	parsed, err := packstore.ParseHash(hash)
	require.NoError(t, err)
	packID := pack.NewPackID()
	require.NoError(t, store.NewPackCatalog(s).RecordPack(ctx, packstore.PackRecord{
		PackID: packID, EntryCount: 1, StoredBytes: 32,
		CreatedAt: time.Date(2026, 7, 20, 0, 0, 0, 0, time.UTC),
	}, []packstore.Adoption{{Entry: packstore.IndexEntry{
		Hash: parsed, PackID: packID, Offset: pack.MinEntryOffset,
		StoredLen: 9, RawLen: 20,
	}}}))

	_, err = s.RepairBlobAuthority(ctx, hash, 21,
		corestore.BlobPhysical{Encoding: "zstd", StoredBytes: 8, PackEligible: true})
	require.Error(t, err)
	physical, err := s.PhysicalContent(ctx, hash)
	require.NoError(t, err)
	assert.Equal(t, "packed", physical.Kind)

	references, err := s.RepairBlobAuthority(ctx, hash, 20,
		corestore.BlobPhysical{Encoding: "zstd", StoredBytes: 8, PackEligible: true,
			MD5: "f6fdffe48c908deb0f4c3bd36c032e72"})
	require.NoError(t, err)
	assert.Equal(t, int64(2), references)
	physical, err = s.PhysicalContent(ctx, hash)
	require.NoError(t, err)
	assert.Equal(t, corestore.PhysicalContent{
		Kind: "loose", Encoding: "zstd", LogicalBytes: 20,
		StoredBytes: 8, PackEligible: true,
	}, physical)

	var versions int64
	require.NoError(t, s.DB.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM content_versions WHERE blob_hash = ?`, hash).Scan(&versions))
	assert.Equal(t, int64(2), versions)
	var mappings int64
	require.NoError(t, s.DB.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM blob_pack_entries WHERE blob_hash = ?`, hash).Scan(&mappings))
	assert.Zero(t, mappings)
	checksum, err := s.BlobChecksums(ctx, hash)
	require.NoError(t, err)
	assert.Equal(t, "f6fdffe48c908deb0f4c3bd36c032e72", checksum.MD5)
}

func TestRepairBlobAuthorityRequiresExistingMembership(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	_, err := s.RepairBlobAuthority(t.Context(), storetest.FakeHash("missing"), 10,
		corestore.BlobPhysical{Encoding: "raw", StoredBytes: 10, PackEligible: true})
	require.ErrorIs(t, err, corestore.ErrNotFound)
}

type docbankPackHarness struct {
	t     *testing.T
	store *store.Store
}

func newDocbankPackHarness(t *testing.T) packstoretest.CatalogHarness {
	t.Helper()
	return &docbankPackHarness{t: t, store: storetest.New(t)}
}

func (h *docbankPackHarness) Catalog() packstore.Catalog { return store.NewPackCatalog(h.store) }

func (h *docbankPackHarness) SetMember(hash packstore.Hash, member bool) {
	h.t.Helper()
	if member {
		err := h.store.WithStorageTx(h.t.Context(), func(tx *sql.Tx) error {
			return h.store.EnsureBlobTx(h.t.Context(), tx, hash.String(), 13, corestore.BlobPhysical{
				Encoding: corestore.LooseEncodingRaw, StoredBytes: 13, PackEligible: true,
				Created: true,
			})
		})
		require.NoError(h.t, err)
		return
	}
	err := h.store.DeleteBlobRows(h.t.Context(), []string{hash.String()})
	require.NoError(h.t, err)
}

func (h *docbankPackHarness) SetCandidate(candidate packstore.Candidate) {
	h.t.Helper()
	_, err := h.store.DB.ExecContext(h.t.Context(), `UPDATE blobs SET size = $1 WHERE hash = $2`,
		candidate.Size, candidate.Hash.String())
	require.NoError(h.t, err)
	_, err = h.store.DB.ExecContext(h.t.Context(), `
		UPDATE blob_locations
		SET stored_size = $1, pack_eligible = CASE WHEN CAST($2 AS BIGINT) <= $3 THEN 1 ELSE 0 END
		WHERE blob_hash = $4 AND store_id = $5`,
		candidate.Size, candidate.Size, corestore.MaxPackEligibleBytes,
		candidate.Hash.String(), h.store.PrimaryStoreID)
	require.NoError(h.t, err)
}

func (h *docbankPackHarness) PutPack(record packstore.PackRecord, entries []packstore.IndexEntry) {
	h.t.Helper()
	adoptions := make([]packstore.Adoption, 0, len(entries))
	for _, entry := range entries {
		adoptions = append(adoptions, packstore.Adoption{Entry: entry})
	}
	require.NoError(h.t, store.NewPackCatalog(h.store).RecordPack(h.t.Context(), record, adoptions))
}

func (h *docbankPackHarness) Snapshot() packstoretest.CatalogState {
	h.t.Helper()
	ctx := context.Background()
	state := packstoretest.CatalogState{
		Members: make(map[packstore.Hash]bool),
		Entries: make(map[packstore.Hash]packstore.IndexEntry),
		Packs:   make(map[string]packstore.PackRecord),
	}
	refs, err := store.NewPackCatalog(h.store).ListReferences(ctx)
	require.NoError(h.t, err)
	for _, ref := range refs.References {
		state.Members[ref.Hash] = true
	}
	entries, err := store.NewPackCatalog(h.store).ListIndexed(ctx)
	require.NoError(h.t, err)
	for _, entry := range entries {
		state.Entries[entry.Hash] = entry
	}
	records, err := store.NewPackCatalog(h.store).ListPackRecords(ctx)
	require.NoError(h.t, err)
	for _, record := range records {
		state.Packs[record.PackID] = record
	}
	return state
}
