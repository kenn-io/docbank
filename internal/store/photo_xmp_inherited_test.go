package store

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"
)

// inheritedPair is a rated JPEG and a RAW that has no photo yet.
func inheritedPair(t *testing.T, s *Store) (PhotoAsset, Node) {
	t.Helper()
	raw := mustFile(t, s, s.RootID(), "capture.cr2", fakeHash("a1"), 4, "image/x-canon-cr2")
	detachEnrolledImage(t, s, raw)
	jpg := mustFile(t, s, s.RootID(), "capture.jpg", fakeHash("b2"), 4, "image/jpeg")
	return mustAssetOf(t, s, jpg.ID), raw
}

func ratePhotoRole(t *testing.T, s *Store, assetID, role string, rating int) {
	t.Helper()
	file := fileByRole(mustAsset(t, s, assetID).Files, role)
	_, err := editPhotoAuthored(t.Context(), s, []PhotoAuthoredTarget{{FileID: file.ID, Revision: file.Revision, Patch: PhotoAuthoredPatch{Rating: &rating}}})
	require.NoError(t, err)
}

func photoXMPWorkOf(t *testing.T, s *Store, fileID string) (w PhotoXMPWork) {
	t.Helper()
	require.NoError(t, s.withReadTx(t.Context(), func(tx *sql.Tx) (err error) {
		w, err = s.loadPhotoXMPWorkTx(t.Context(), tx, fileID)
		return err
	}))
	return w
}

func TestPhotoXMPReceiptDropsSpentCopy(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	asset, raw := inheritedPair(t, s)
	ratePhotoRole(t, s, asset.ID, PhotoRoleImage, 5)
	asset = mustAttach(t, s, asset.ID, mustAsset(t, s, asset.ID).Revision, raw.ID, PhotoRoleRAW, nil)
	id := fileByRole(asset.Files, PhotoRoleRAW).ID
	receipt := func() (data string) {
		t.Helper()
		require.NoError(t, s.db.QueryRowContext(t.Context(), `SELECT after_json FROM photo_change_receipts WHERE operation='xmp_sync'`).Scan(&data))
		return data
	}
	require.Contains(t, receipt(), `"inherited"`)

	ratePhotoRole(t, s, asset.ID, PhotoRoleRAW, 4)
	// The next sync records its outcome.
	w := photoXMPWorkOf(t, s, id)
	require.NoError(t, s.withStorageTx(t.Context(), func(tx *sql.Tx) error {
		return s.settlePhotoXMPTx(t.Context(), tx, w, photoXMPReceipt{State: PhotoXMPStatePending, Reason: "synced"})
	}))
	require.NotContains(t, receipt(), `"inherited"`)
}
