package productionstore_test

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/productionstore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

func TestPackageLabelAndReceiptRetainHistoricalVersionsDuringPrune(t *testing.T) {
	t.Parallel()
	for _, authority := range []string{"label", "receipt"} {
		t.Run(authority, func(t *testing.T) {
			s := storetest.New(t)
			pkg, node := storetest.SeedReceivedPackage(t, s, authority)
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
				storetest.MustExec(t, s.DB, `INSERT INTO package_import_receipts(
					receipt_id,package_id,record_key,occurrence_id,content_version_id,state,receipt_json,recorded_at
				) VALUES(?,?,?,?,?,?,?,?)`, receiptID, pkg.PackageID, key, occurrence, node.CurrentVersionID,
					"committed", []byte(`{}`), corestore.NowRFC3339())
			}
			require.NoError(t, err)
			updated, _ := storetest.MustReplace(t, s, node.ID, node.Revision,
				storetest.FakeHash("d1"), 12, "text/plain")
			for _, run := range []bool{false, true} {
				_, err = s.PruneContentVersions(t.Context(), node.ID, updated.Revision,
					store.VersionPruneSelector{VersionIDs: []string{node.CurrentVersionID}}, run)
				require.ErrorIs(t, err, productionstore.ErrPackageRetained)
			}
		})
	}
}

func TestPackageManifestAndSelectedRepresentationRemainBlobRoots(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	request := storetest.ValidPackageRequest(t, s)
	manifest := request.ManifestBlobSHA256
	representation := storetest.FakeHash("c4")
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
	require.NotContains(t, storetest.BlobHashes(unreachable), manifest)
	require.NotContains(t, storetest.BlobHashes(unreachable), representation)
}
