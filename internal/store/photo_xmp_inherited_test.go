package store

import (
	"context"
	"database/sql"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/vaultrecord"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// inheritedPair is a rated JPEG and a RAW that has no photo yet.
func inheritedPair(t *testing.T, s *Store) (photostore.PhotoAsset, corestore.Node) {
	t.Helper()
	raw := mustFile(t, s, s.RootID(), "capture.cr2", fakeHash("a1"), 4, "image/x-canon-cr2")
	detachEnrolledImage(t, s, raw)
	jpg := mustFile(t, s, s.RootID(), "capture.jpg", fakeHash("b2"), 4, "image/jpeg")
	return mustAssetOf(t, s, jpg.ID), raw
}

func ratePhotoRole(t *testing.T, s *Store, assetID, role string, rating int) {
	t.Helper()
	file := fileByRole(mustAsset(t, s, assetID).Files, role)
	_, err := editPhotoAuthored(t.Context(), s, []photostore.PhotoAuthoredTarget{{FileID: file.ID, Revision: file.Revision, Patch: vaultrecord.PhotoAuthoredPatch{Rating: &rating}}})
	require.NoError(t, err)
}

func photoXMPWorkOf(t *testing.T, s *Store, fileID string) (w photostore.PhotoXMPWork) {
	t.Helper()
	require.NoError(t, s.WithReadTx(t.Context(), func(tx *sql.Tx) (err error) {
		w, err = s.LoadPhotoXMPWorkTx(t.Context(), tx, fileID)
		return err
	}))
	return w
}

func TestPhotoXMPReceiptDropsSpentCopy(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	asset, raw := inheritedPair(t, s)
	ratePhotoRole(t, s, asset.ID, photostore.PhotoRoleImage, 5)
	asset = mustAttach(t, s, asset.ID, mustAsset(t, s, asset.ID).Revision, raw.ID, photostore.PhotoRoleRAW, nil)
	id := fileByRole(asset.Files, photostore.PhotoRoleRAW).ID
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
	s := newTestStore(t)
	asset, _ := inheritedPair(t, s)
	file := fileByRole(asset.Files, photostore.PhotoRoleImage)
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
