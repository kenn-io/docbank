package photostore_test

import (
	"context"
	"database/sql"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
	"go.kenn.io/docbank/internal/vaultrecord"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// inheritedPair is a rated JPEG and a RAW that has no photo yet.
func inheritedPair(t *testing.T, s *store.Store) (photostore.PhotoAsset, corestore.Node) {
	t.Helper()
	raw := storetest.MustFile(t, s, s.RootID(), "capture.cr2", storetest.FakeHash("a1"), 4, "image/x-canon-cr2")
	storetest.DetachEnrolledImage(t, s, raw)
	jpg := storetest.MustFile(t, s, s.RootID(), "capture.jpg", storetest.FakeHash("b2"), 4, "image/jpeg")
	return storetest.MustAssetOf(t, s, jpg.ID), raw
}

func ratePhotoRole(t *testing.T, s *store.Store, assetID, role string, rating int) {
	t.Helper()
	file := storetest.FileByRole(storetest.MustAsset(t, s, assetID).Files, role)
	_, err := storetest.EditPhotoAuthored(t.Context(), s, []photostore.PhotoAuthoredTarget{{FileID: file.ID, Revision: file.Revision, Patch: vaultrecord.PhotoAuthoredPatch{Rating: &rating}}})
	require.NoError(t, err)
}

func photoXMPWorkOf(t *testing.T, s *store.Store, fileID string) (w photostore.PhotoXMPWork) {
	t.Helper()
	require.NoError(t, s.WithReadTx(t.Context(), func(tx *sql.Tx) (err error) {
		w, err = s.LoadPhotoXMPWorkTx(t.Context(), tx, fileID)
		return err
	}))
	return w
}

func TestPhotoXMPReceiptDropsSpentCopy(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	asset, raw := inheritedPair(t, s)
	ratePhotoRole(t, s, asset.ID, photostore.PhotoRoleImage, 5)
	asset = storetest.MustAttach(t, s, asset.ID, storetest.MustAsset(t, s, asset.ID).Revision, raw.ID, photostore.PhotoRoleRAW, nil)
	id := storetest.FileByRole(asset.Files, photostore.PhotoRoleRAW).ID
	receipt := func() (data string) {
		t.Helper()
		require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT after_json FROM photo_change_receipts WHERE operation='xmp_sync'`).Scan(&data))
		return data
	}
	require.Contains(t, receipt(), `"inherited"`)

	ratePhotoRole(t, s, asset.ID, photostore.PhotoRoleRAW, 4)
	// The next sync records its outcome.
	w := photoXMPWorkOf(t, s, id)
	require.NoError(t, s.WithStorageTx(t.Context(), func(tx *sql.Tx) error {
		return s.SettlePhotoXMPTx(t.Context(), tx, w, photostore.PhotoXMPReceipt{State: photostore.PhotoXMPStatePending, Reason: "synced"})
	}))
	require.NotContains(t, receipt(), `"inherited"`)
}

type capturedQuery struct {
	corestore.MetadataQuerier

	query string
	args  []any
}

func (c *capturedQuery) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	c.query, c.args = query, args
	return c.MetadataQuerier.QueryContext(ctx, query, args...)
}

// Each RAW that joins a photo at import looks up its delivered name.
func TestPhotoDeliveredNameReadsOnlyItsPhoto(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	asset, _ := inheritedPair(t, s)
	file := storetest.FileByRole(asset.Files, photostore.PhotoRoleImage)
	node, err := s.NodeByID(t.Context(), file.NodeID)
	require.NoError(t, err)
	captured := &capturedQuery{MetadataQuerier: s.DB}
	extension, err := s.PhotoDeliveredExtensionTx(t.Context(), captured, file, node)
	require.NoError(t, err)
	require.Equal(t, "jpg", extension)

	rows, err := s.DB.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+captured.query, captured.args...)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		require.NoError(t, rows.Scan(&id, &parent, &unused, &detail))
		plan = append(plan, detail)
	}
	require.NoError(t, rows.Err())
	require.Regexp(t, `SEARCH f USING (COVERING )?INDEX photo_files_asset`, strings.Join(plan, "\n"))
}
