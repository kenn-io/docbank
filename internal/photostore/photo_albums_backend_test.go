package photostore_test

import (
	"database/sql"
	"encoding/json/v2"
	"fmt"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

func checkPhotoSetReceiptsAndOrdering(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	s.PhotoSetReceiptChunkSize = 2
	ctx := t.Context()
	var ids []string
	require.NoError(t, s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		for i := range 3 {
			name := fmt.Sprintf("photo-%03d.jpg", i)
			node, _, err := s.CreateFileTx(ctx, tx, s.RootID(), name, storetest.BrowseHash(name), 20, "image/jpeg")
			if err != nil {
				return err
			}
			asset, err := s.InsertPhotoAssetTx(ctx, tx, node.ID, photostore.PhotoRoleImage, photostore.PhotoKindPhoto)
			if err != nil {
				return err
			}
			ids = append(ids, asset.ID)
		}
		return nil
	}))
	set := mustCreatePhotoSet(t, s, "a")
	set = mustChangeMembers(t, s, set.ID, set.Revision, true, photostore.PhotoSetSelection{AssetIDs: append(slices.Clone(ids), ids[0])})
	rows, err := s.DB.QueryContext(ctx, `SELECT before_revision,after_revision,after_json FROM photo_change_receipts WHERE set_id=$1 AND operation='set_add'`, set.ID)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	var recorded []string
	var chunks []int
	for rows.Next() {
		var before, after int64
		var raw string
		require.NoError(t, rows.Scan(&before, &after, &raw))
		var receipt struct {
			Set photostore.PhotoSet `json:"set"`
			IDs []string            `json:"asset_ids"`
		}
		require.NoError(t, json.Unmarshal([]byte(raw), &receipt))
		require.EqualValues(t, 1, before)
		require.Equal(t, set.Revision, after)
		require.Equal(t, set, receipt.Set)
		require.Contains(t, [][]string{ids[:2], ids[2:]}, receipt.IDs)
		chunks = append(chunks, len(receipt.IDs))
		recorded = append(recorded, receipt.IDs...)
	}
	require.NoError(t, rows.Err())
	require.NoError(t, rows.Close())
	require.ElementsMatch(t, []int{2, 1}, chunks)
	require.ElementsMatch(t, ids, recorded)
	noop := mustChangeMembers(t, s, set.ID, set.Revision, true, photostore.PhotoSetSelection{AssetIDs: ids})
	require.Equal(t, set, noop)
	var count int
	require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM photo_change_receipts WHERE set_id=$1 AND operation='set_add'`, set.ID).Scan(&count))
	require.Equal(t, 2, count)
	for _, name := range []string{"_x", "Z", "B", "b", "star"} {
		album := mustCreatePhotoSet(t, s, name)
		if name == "star" {
			_, err = s.UpdatePhotoSet(ctx, album.ID, album.Revision, nil, new(true), nil)
			require.NoError(t, err)
		}
	}
	albums, err := s.ListPhotoSets(ctx, "")
	require.NoError(t, err)
	var names []string
	for _, album := range albums {
		names = append(names, album.Name)
	}
	require.Equal(t, []string{"star", "B", "Z", "_x", "a", "b"}, names)
	require.EqualValues(t, len(ids), albums[4].MemberCount)
	storetest.CheckRetentionMetadata(t, s)
}

func checkPhotoSetHiddenSummaries(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	hidden := storetest.AlbumAsset(t, s, "hidden-cover.jpg")
	visible := storetest.AlbumAsset(t, s, "visible.jpg")
	album := mustCreatePhotoSet(t, s, "Hidden cover")
	album = mustChangeMembers(t, s, album.ID, album.Revision, true, photostore.PhotoSetSelection{AssetIDs: []string{hidden.ID, visible.ID}})
	cover := &hidden.ID
	album, err := s.UpdatePhotoSet(ctx, album.ID, album.Revision, nil, nil, &cover)
	require.NoError(t, err)
	require.NoError(t, s.SetupPhotoHidden(ctx, "synthetic-passcode"))
	storetest.MustHideAsset(t, s, hidden.ID, hidden.Revision, true)
	summary := mustPhotoSet(t, s, album.ID, "")
	require.Nil(t, summary.CoverAssetID)
	require.EqualValues(t, 2, summary.MemberCount)
	require.EqualValues(t, 1, summary.IncludedCount)
	copied, err := s.DuplicatePhotoSet(ctx, album.ID, album.Revision, "Copy")
	require.NoError(t, err)
	require.Nil(t, copied.CoverAssetID)
	_, err = s.ChangePhotoSetMembers(ctx, album.ID, album.Revision, false, photostore.PhotoSetSelection{AssetIDs: []string{hidden.ID}})
	require.ErrorIs(t, err, photostore.ErrHiddenLocked)
	unlocked := storetest.UnlockedContext(ctx, t, s, "synthetic-passcode")
	summary, err = s.PhotoSet(unlocked, copied.ID, "")
	require.NoError(t, err)
	require.Equal(t, &hidden.ID, summary.CoverAssetID)
	require.EqualValues(t, 1, summary.IncludedCount, "album summaries always use visible covers")
	_, err = s.ChangePhotoSetMembers(unlocked, album.ID, album.Revision, false, photostore.PhotoSetSelection{AssetIDs: []string{hidden.ID}})
	require.NoError(t, err)
	summary, err = s.PhotoSet(unlocked, album.ID, "")
	require.NoError(t, err)
	require.Nil(t, summary.CoverAssetID)
	require.EqualValues(t, 1, summary.MemberCount)
}

func checkPhotoSetSnapshotsPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	for _, list := range []bool{false, true} {
		t.Run(fmt.Sprintf("list=%t", list), func(t *testing.T) {
			t.Parallel()
			s := storetest.NewPostgresQueryStore(t)
			ctx := t.Context()
			asset := storetest.AlbumAsset(t, s, "snapshot.jpg")
			album := mustCreatePhotoSet(t, s, "Before")
			album = mustChangeMembers(t, s, album.ID, album.Revision, true, photostore.PhotoSetSelection{AssetIDs: []string{asset.ID}})
			before := mustPhotoSet(t, s, album.ID, "")
			reader := storetest.PostgresSnapshotReader(t, s, func() {
				_, err := s.DeletePhotoSet(ctx, album.ID, album.Revision)
				require.NoError(t, err)
			})
			if list {
				during, err := reader.ListPhotoSets(ctx, "")
				require.NoError(t, err)
				require.Equal(t, []photostore.PhotoSetSummary{before}, during)
			} else {
				during := mustPhotoSet(t, reader, album.ID, "")
				require.Equal(t, before, during)
			}
			_, err := s.PhotoSet(ctx, album.ID, "")
			require.ErrorIs(t, err, corestore.ErrNotFound)
		})
	}
}

func checkPhotoSetRollbackPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	for _, operation := range []string{"create", "update", "add", "remove", "duplicate", "delete"} {
		t.Run(operation, func(t *testing.T) {
			t.Parallel()
			setup, owner, login := storetest.NewTemplateDatabase(t)
			s := storetest.OpenPostgresStore(t, owner, login)
			ctx := t.Context()
			first := storetest.AlbumAsset(t, s, "first.jpg")
			second := storetest.AlbumAsset(t, s, "second.jpg")
			album := mustCreatePhotoSet(t, s, "Kept")
			album = mustChangeMembers(t, s, album.ID, album.Revision, true, photostore.PhotoSetSelection{AssetIDs: []string{first.ID}})
			before := mustPhotoSet(t, s, album.ID, "")
			var role string
			require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT current_user`).Scan(&role))
			_, err := setup.ExecContext(ctx, "REVOKE INSERT ON documents.photo_change_receipts FROM "+pgx.Identifier{role}.Sanitize())
			require.NoError(t, err)
			var receipts int
			require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM photo_change_receipts`).Scan(&receipts))
			run := func() error {
				var err error
				switch operation {
				case "create":
					_, err = s.CreatePhotoSet(ctx, "Rolled back")
				case "update":
					_, err = s.UpdatePhotoSet(ctx, album.ID, album.Revision, new("Rolled back"), nil, nil)
				case "add":
					_, err = s.ChangePhotoSetMembers(ctx, album.ID, album.Revision, true, photostore.PhotoSetSelection{AssetIDs: []string{second.ID}})
				case "remove":
					_, err = s.ChangePhotoSetMembers(ctx, album.ID, album.Revision, false, photostore.PhotoSetSelection{AssetIDs: []string{first.ID}})
				case "duplicate":
					_, err = s.DuplicatePhotoSet(ctx, album.ID, album.Revision, "Rolled back")
				case "delete":
					_, err = s.DeletePhotoSet(ctx, album.ID, album.Revision)
				}
				return err
			}
			require.ErrorContains(t, run(), "permission denied")
			albums, err := s.ListPhotoSets(ctx, "")
			require.NoError(t, err)
			require.Equal(t, []photostore.PhotoSetSummary{before}, albums)
			ids, err := photostore.PhotoSetMemberIDs(ctx, s.DB, album.ID)
			require.NoError(t, err)
			require.Equal(t, []string{first.ID}, ids)
			var after int
			require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM photo_change_receipts`).Scan(&after))
			require.Equal(t, receipts, after)
		})
	}
}
