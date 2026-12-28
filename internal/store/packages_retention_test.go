package store

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/productionstore"
	"go.kenn.io/docbank/internal/querystore"
)

func TestSealedSnapshotRetainsSourceVersionDuringPrune(t *testing.T) {
	t.Parallel()
	checkSealedSnapshotRetainsSourceVersionDuringPrune(t, false)
}

func checkSealedSnapshotRetainsSourceVersionDuringPrune(t *testing.T, postgres bool) {
	t.Helper()
	s := newTestStore(t)
	body := []byte("Original package source")
	hash := sha256.Sum256(body)
	node := mustFile(t, s, s.RootID(), "original.txt", hex.EncodeToString(hash[:]), int64(len(body)), "text/plain")
	oldVersion := node.CurrentVersionID
	snapshotID, err := corestore.NewUUIDv4()
	require.NoError(t, err)
	occurrence := strings.Repeat("e", 32)
	_, err = s.SealCollectionSnapshot(t.Context(), productionstore.SnapshotSealRequest{
		SnapshotID: snapshotID,
		Members: []querystore.CollectionSnapshotMember{{
			Ordinal: 1, OccurrenceID: occurrence, NodeID: node.ID,
			ContentVersionID: oldVersion, BlobSHA256: hex.EncodeToString(hash[:]), Size: int64(len(body)),
			FamilyID: occurrence, FamilyOrder: 1, DisplayName: node.Name,
			FrozenFieldsJSON: "{}", DocumentKind: "other",
		}},
	})
	require.NoError(t, err)
	replacement := []byte("New current version")
	replacementHash := sha256.Sum256(replacement)
	updated, _ := mustReplace(t, s, node.ID, node.Revision,
		hex.EncodeToString(replacementHash[:]), int64(len(replacement)), "text/plain")
	if postgres {
		s, _ = copyRetentionStore(t, s)
	}
	selector := VersionPruneSelector{VersionIDs: []string{oldVersion}}
	for _, run := range []bool{false, true} {
		_, err = s.PruneContentVersions(t.Context(), node.ID, updated.Revision, selector, run)
		require.ErrorIs(t, err, productionstore.ErrPackageRetained)
	}
	mustVersion(t, s, oldVersion)
}

func TestTrashEmptySkipsSealedSnapshotSourceAndDeletesOtherTrash(t *testing.T) {
	t.Parallel()
	checkTrashEmptySkipsSealedSnapshotSourceAndDeletesOtherTrash(t, false)
}

func checkTrashEmptySkipsSealedSnapshotSourceAndDeletesOtherTrash(t *testing.T, postgres bool) {
	t.Helper()
	s := newTestStore(t)
	protected := mustFile(t, s, s.RootID(), "snapshot-source.txt", fakeHash("c1"), 10, "text/plain")
	unrelated := mustFile(t, s, s.RootID(), "unrelated.txt", fakeHash("c2"), 10, "text/plain")
	snapshotID, err := corestore.NewUUIDv4()
	require.NoError(t, err)
	occurrence := strings.Repeat("a", 32)
	_, err = s.SealCollectionSnapshot(t.Context(), productionstore.SnapshotSealRequest{SnapshotID: snapshotID,
		Members: []querystore.CollectionSnapshotMember{{Ordinal: 1, OccurrenceID: occurrence,
			NodeID: protected.ID, ContentVersionID: protected.CurrentVersionID,
			BlobSHA256: protected.BlobHash, Size: 10, FamilyID: occurrence, FamilyOrder: 1,
			DisplayName: protected.Name, FrozenFieldsJSON: "{}", DocumentKind: "other"}}})
	require.NoError(t, err)
	mustTrash(t, s, protected.ID, protected.Revision)
	mustTrash(t, s, unrelated.ID, unrelated.Revision)
	if postgres {
		s, _ = copyRetentionStore(t, s)
	}
	preview, err := s.TrashEmptyBounded(t.Context(), 0, 1, false)
	require.NoError(t, err)
	require.EqualValues(t, 1, preview.Candidates)
	require.False(t, preview.More)
	run, err := s.TrashEmptyBounded(t.Context(), 0, 1, true)
	require.NoError(t, err)
	require.EqualValues(t, 1, run.Deleted)
	mustNode(t, s, protected.ID)
	_, err = s.NodeByID(t.Context(), unrelated.ID)
	require.ErrorIs(t, err, corestore.ErrNotFound)
}

func TestPackageLabelAndReceiptRetainHistoricalVersionsDuringPrune(t *testing.T) {
	t.Parallel()
	for _, authority := range []string{"label", "receipt"} {
		t.Run(authority, func(t *testing.T) {
			s := newTestStore(t)
			pkg, node := seedReceivedPackage(t, s, authority)
			key, err := productionstore.PackageRecordKey("VOL001.dat", 1, "DOC-A")
			require.NoError(t, err)
			occurrence := productionstore.PackageOccurrenceID(pkg.PackageID, key)
			switch authority {
			case "label":
				_, err = s.DB.ExecContext(t.Context(), `INSERT INTO package_labels(
					package_id,provenance,label_set,label,occurrence_id,content_version_id,
					page_state,endpoint) VALUES(?,?,?,?,?,?,?,?)`, pkg.PackageID, "received", "EXT",
					"EXT000001", occurrence, node.CurrentVersionID, "unknown", "begin")
			case "receipt":
				receiptID, idErr := corestore.NewUUIDv4()
				require.NoError(t, idErr)
				mustExec(t, s.DB, `INSERT INTO package_import_receipts(
					receipt_id,package_id,record_key,occurrence_id,content_version_id,state,receipt_json,recorded_at
				) VALUES(?,?,?,?,?,?,?,?)`, receiptID, pkg.PackageID, key, occurrence, node.CurrentVersionID,
					"committed", []byte(`{}`), corestore.NowRFC3339())
			}
			require.NoError(t, err)
			updated, _ := mustReplace(t, s, node.ID, node.Revision,
				fakeHash("d1"), 12, "text/plain")
			for _, run := range []bool{false, true} {
				_, err = s.PruneContentVersions(t.Context(), node.ID, updated.Revision,
					VersionPruneSelector{VersionIDs: []string{node.CurrentVersionID}}, run)
				require.ErrorIs(t, err, productionstore.ErrPackageRetained)
			}
		})
	}
}

func TestPackageManifestAndSelectedRepresentationRemainBlobRoots(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	request := validPackageRequest(t, s)
	manifest := request.ManifestBlobSHA256
	representation := fakeHash("c4")
	require.NoError(t, s.WithStorageTx(t.Context(), func(tx *sql.Tx) error {
		return s.EnsureBlobTx(t.Context(), tx, representation, 23)
	}))
	members, err := s.SnapshotMembers(t.Context(), request.SnapshotID, 0, 1)
	require.NoError(t, err)
	members[0].Representations = []querystore.CollectionSnapshotRepresentation{{
		OccurrenceID: members[0].OccurrenceID, Role: "supplied_text", Ordinal: 0,
		Status: "available", TextAuthority: "supplied", BlobSHA256: representation,
		Size: 23, MediaType: "text/plain",
	}}
	withSidecar, err := corestore.NewUUIDv4()
	require.NoError(t, err)
	_, err = s.SealCollectionSnapshot(t.Context(), productionstore.SnapshotSealRequest{
		SnapshotID: withSidecar, Members: members,
	})
	require.NoError(t, err)
	request.SnapshotID = withSidecar
	_, err = s.CreatePackage(t.Context(), request)
	require.NoError(t, err)
	var captured []string
	rows, err := s.DB.QueryContext(t.Context(), corestore.BackupBlobAuthorityCTE()+
		`SELECT hash FROM backup_authorized_blobs WHERE hash IN (?,?) ORDER BY hash`, manifest, representation)
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()
	for rows.Next() {
		var hash string
		require.NoError(t, rows.Scan(&hash))
		captured = append(captured, hash)
	}
	require.NoError(t, rows.Err())
	require.ElementsMatch(t, []string{manifest, representation}, captured)
	unreachable, err := s.UnreachableBlobs(t.Context())
	require.NoError(t, err)
	require.NotContains(t, blobHashes(unreachable), manifest)
	require.NotContains(t, blobHashes(unreachable), representation)
}
