package store_test

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/productionstore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

func TestSealedSnapshotRetainsSourceVersionDuringPrune(t *testing.T) {
	t.Parallel()
	checkSealedSnapshotRetainsSourceVersionDuringPrune(t, false)
}

func checkSealedSnapshotRetainsSourceVersionDuringPrune(t *testing.T, postgres bool) {
	t.Helper()
	s := storetest.New(t)
	body := []byte("Original package source")
	hash := sha256.Sum256(body)
	node := storetest.MustFile(t, s, s.RootID(), "original.txt", hex.EncodeToString(hash[:]), int64(len(body)), "text/plain")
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
	updated, _ := storetest.MustReplace(t, s, node.ID, node.Revision,
		hex.EncodeToString(replacementHash[:]), int64(len(replacement)), "text/plain")
	if postgres {
		s, _ = storetest.CopyRetentionStore(t, s)
	}
	selector := store.VersionPruneSelector{VersionIDs: []string{oldVersion}}
	for _, run := range []bool{false, true} {
		_, err = s.PruneContentVersions(t.Context(), node.ID, updated.Revision, selector, run)
		require.ErrorIs(t, err, productionstore.ErrPackageRetained)
	}
	storetest.MustVersion(t, s, oldVersion)
}

func TestTrashEmptySkipsSealedSnapshotSourceAndDeletesOtherTrash(t *testing.T) {
	t.Parallel()
	checkTrashEmptySkipsSealedSnapshotSourceAndDeletesOtherTrash(t, false)
}

func checkTrashEmptySkipsSealedSnapshotSourceAndDeletesOtherTrash(t *testing.T, postgres bool) {
	t.Helper()
	s := storetest.New(t)
	protected := storetest.MustFile(t, s, s.RootID(), "snapshot-source.txt", storetest.FakeHash("c1"), 10, "text/plain")
	unrelated := storetest.MustFile(t, s, s.RootID(), "unrelated.txt", storetest.FakeHash("c2"), 10, "text/plain")
	snapshotID, err := corestore.NewUUIDv4()
	require.NoError(t, err)
	occurrence := strings.Repeat("a", 32)
	_, err = s.SealCollectionSnapshot(t.Context(), productionstore.SnapshotSealRequest{SnapshotID: snapshotID,
		Members: []querystore.CollectionSnapshotMember{{Ordinal: 1, OccurrenceID: occurrence,
			NodeID: protected.ID, ContentVersionID: protected.CurrentVersionID,
			BlobSHA256: protected.BlobHash, Size: 10, FamilyID: occurrence, FamilyOrder: 1,
			DisplayName: protected.Name, FrozenFieldsJSON: "{}", DocumentKind: "other"}}})
	require.NoError(t, err)
	storetest.MustTrash(t, s, protected.ID, protected.Revision)
	storetest.MustTrash(t, s, unrelated.ID, unrelated.Revision)
	if postgres {
		s, _ = storetest.CopyRetentionStore(t, s)
	}
	preview, err := s.TrashEmptyBounded(t.Context(), 0, 1, false)
	require.NoError(t, err)
	require.EqualValues(t, 1, preview.Candidates)
	require.False(t, preview.More)
	run, err := s.TrashEmptyBounded(t.Context(), 0, 1, true)
	require.NoError(t, err)
	require.EqualValues(t, 1, run.Deleted)
	storetest.MustNode(t, s, protected.ID)
	_, err = s.NodeByID(t.Context(), unrelated.ID)
	require.ErrorIs(t, err, corestore.ErrNotFound)
}
