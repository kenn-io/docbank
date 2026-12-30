package storetest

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
	"go.kenn.io/docbank/internal/store"
)

func ValidPackageRequest(t *testing.T, s *store.Store) productionstore.PackageRequest {
	t.Helper()
	body := []byte("Synthetic package document")
	hash := sha256.Sum256(body)
	node := MustFile(t, s, s.RootID(), "package.txt", hex.EncodeToString(hash[:]), int64(len(body)), "text/plain")
	snapshotID, err := corestore.NewUUIDv4()
	require.NoError(t, err)
	occurrence := strings.Repeat("f", 32)
	_, err = s.SealCollectionSnapshot(t.Context(), productionstore.SnapshotSealRequest{
		SnapshotID: snapshotID,
		Members: []querystore.CollectionSnapshotMember{{
			Ordinal: 1, OccurrenceID: occurrence, NodeID: node.ID,
			ContentVersionID: node.CurrentVersionID, BlobSHA256: node.BlobHash, Size: int64(len(body)),
			FamilyID: occurrence, FamilyOrder: 1, DisplayName: node.Name,
			FrozenFieldsJSON: "{}", DocumentKind: "other",
		}},
	})
	require.NoError(t, err)
	manifestBlob := FakeHash("b2")
	require.NoError(t, s.WithStorageTx(t.Context(), func(tx *sql.Tx) error {
		return s.EnsureBlobTx(t.Context(), tx, manifestBlob, 12)
	}))
	profileHash := sha256.Sum256([]byte("{}"))
	packageID, err := corestore.NewUUIDv4()
	require.NoError(t, err)
	return productionstore.PackageRequest{
		PackageID: packageID, SnapshotID: snapshotID, Direction: "produced",
		PackageName: "export-001", PartyLabel: "Example recipient",
		ProfileJSON: "{}", ProfileSHA256: hex.EncodeToString(profileHash[:]),
		MappingJSON: "{}", MappingSHA256: hex.EncodeToString(profileHash[:]),
		ManifestSHA256: FakeHash("b1"), ManifestBlobSHA256: manifestBlob,
		State: "sealed", Volumes: []productionstore.PackageVolume{{Ordinal: 1, VolumeName: "VOL001",
			DeclaredRoot: "VOL001", MappedRoot: "VOL001", ResolvedRootSHA256: FakeHash("b3")}},
	}
}
