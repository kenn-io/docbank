package photostore_test

import (
	"bytes"
	"database/sql"
	"encoding/json/v2"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
	"go.kenn.io/docbank/internal/vaultrecord"
)

func checkPhotoSetLifecycle(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	a := storetest.AlbumAsset(t, s, "first.jpg")
	b := storetest.AlbumAsset(t, s, "second.jpg")
	set := mustCreatePhotoSet(t, s, "Holiday")
	set = mustChangeMembers(t, s, set.ID, set.Revision, true, photostore.PhotoSetSelection{AssetIDs: []string{a.ID, b.ID, a.ID}})
	require.Equal(t, int64(2), set.Revision)
	_, err := s.ChangePhotoSetMembers(ctx, set.ID, 1, false, photostore.PhotoSetSelection{AssetIDs: []string{a.ID}})
	require.ErrorIs(t, err, corestore.ErrStaleRevision)
	cover := &a.ID
	set, err = s.UpdatePhotoSet(ctx, set.ID, set.Revision, new("Trip"), new(true), &cover)
	require.NoError(t, err)
	_, err = s.UpdatePhotoSet(ctx, set.ID, set.Revision, nil, nil, new(new("00000000-0000-4000-8000-000000000001")))
	require.ErrorIs(t, err, photostore.ErrInvalidPhotoAlbum)
	noop, err := s.UpdatePhotoSet(ctx, set.ID, set.Revision, new("Trip"), new(true), &cover)
	require.NoError(t, err)
	require.Equal(t, set, noop)
	duplicate, err := s.DuplicatePhotoSet(ctx, set.ID, set.Revision, "Copy")
	require.NoError(t, err)
	require.Equal(t, int64(1), duplicate.Revision)
	require.True(t, duplicate.Starred)
	require.Equal(t, set.CoverAssetID, duplicate.CoverAssetID)
	ids, err := photostore.PhotoSetMemberIDs(ctx, s.DB, set.ID)
	require.NoError(t, err)
	copyIDs, err := photostore.PhotoSetMemberIDs(ctx, s.DB, duplicate.ID)
	require.NoError(t, err)
	require.Equal(t, ids, copyIDs)
	set = mustChangeMembers(t, s, set.ID, set.Revision, false, photostore.PhotoSetSelection{AssetIDs: []string{a.ID}})
	require.Nil(t, set.CoverAssetID)
	deleted, err := s.DeletePhotoSet(ctx, set.ID, set.Revision)
	require.NoError(t, err)
	require.NotNil(t, deleted.DeletedAt)
	_, err = s.PhotoSet(ctx, set.ID, "")
	require.ErrorIs(t, err, corestore.ErrNotFound)
	albums, err := s.ListPhotoSets(ctx, "")
	require.NoError(t, err)
	require.Len(t, albums, 1)
	require.Equal(t, duplicate.ID, albums[0].ID)
	for _, asset := range []photostore.PhotoAsset{a, b} {
		actual := storetest.MustAsset(t, s, asset.ID)
		require.Equal(t, asset, actual)
	}
	require.NoError(t, photostore.ValidatePhotoMetadataState(ctx, s.DB, vaultrecord.CurrentStorageSchemaVersion, s.PostgresSchema != ""))
}

func TestPhotoSetSelectionRollback(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	a := storetest.AlbumAsset(t, s, "selected.jpg")
	set := mustCreatePhotoSet(t, s, "Selection")
	for _, selection := range []photostore.PhotoSetSelection{
		{}, {AssetIDs: []string{a.ID, "00000000-0000-4000-8000-000000000001"}},
		{AssetIDs: []string{a.ID}, Query: new(storetest.SnapshotTestQuery(t, `{}`))},
		{AssetIDs: []string{a.ID}, Coverage: photostore.CoverageSelection{Configuration: "configured"}},
		{Query: new(storetest.SnapshotTestQuery(t, `{"syntax":"advanced","text":"set:invalid"}`))},
		{Query: new(storetest.SnapshotTestQuery(t, `{}`)), Coverage: photostore.CoverageSelection{Configuration: "configured", ProfileFingerprint: "invalid"}},
	} {
		_, err := s.ChangePhotoSetMembers(ctx, set.ID, set.Revision, true, selection)
		require.Error(t, err)
		actual := mustPhotoSet(t, s, set.ID, "")
		require.Zero(t, actual.MemberCount)
		require.Equal(t, set.Revision, actual.Revision)
	}
}

func TestPhotoSetMembersRejectOversizeSelectionAsAlbumError(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	set := mustCreatePhotoSet(t, s, "Oversize")
	ids := make([]string, corestore.MaxBatchTagTargets+1)
	for i := range ids {
		ids[i] = fmt.Sprintf("00000000-0000-4000-8000-%012d", i)
	}
	for _, limit := range []int{0, corestore.MaxBatchTagTargets} {
		_, err := s.ChangePhotoSetMembers(ctx, set.ID, set.Revision, true, photostore.PhotoSetSelection{AssetIDs: ids, Limit: limit})
		require.ErrorIs(t, err, photostore.ErrInvalidPhotoAlbum, "limit %d", limit)
		require.NotErrorIs(t, err, photostore.ErrPhotoEditFileLimit, "limit %d", limit)
	}
}

func TestPhotoSetQueryReceiptsCoverCompleteLargeScope(t *testing.T) {
	t.Parallel()
	const (
		chunkSize      = 8
		explicitTarget = 16
		total          = 25
	)
	s := storetest.New(t)
	s.PhotoSetReceiptChunkSize = chunkSize
	// Query selections are bounded by the receipt chunks, not by the explicit
	// asset ID cap, so the query scope must exceed that cap.
	s.MaxPhotoAuthoredTargets = explicitTarget
	ctx := t.Context()
	require.NoError(t, s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		for i := range total {
			node, _, err := s.CreateFileTx(ctx, tx, s.RootID(), fmt.Sprintf("photo-%05d.jpg", i), storetest.BrowseHash(strconv.Itoa(i)), 20, "image/jpeg")
			if err != nil {
				return err
			}
			if err := s.EnrollNewPhotoFileTx(ctx, tx, node); err != nil {
				return err
			}
		}
		return nil
	}))
	set := mustCreatePhotoSet(t, s, "Large")
	value := storetest.SnapshotTestQuery(t, `{}`)
	set = mustChangeMembers(t, s, set.ID, set.Revision, true, photostore.PhotoSetSelection{Query: &value})
	require.Equal(t, int64(2), set.Revision)
	summary := mustPhotoSet(t, s, set.ID, "")
	require.Equal(t, int64(total), summary.MemberCount)
	rows, err := s.DB.QueryContext(ctx, `SELECT before_revision,after_revision,before_json,after_json FROM photo_change_receipts WHERE set_id=? AND operation='set_add'`, set.ID)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	seen := map[string]bool{}
	count := 0
	for rows.Next() {
		var before, after int64
		var beforeJSON, afterJSON string
		require.NoError(t, rows.Scan(&before, &after, &beforeJSON, &afterJSON))
		require.Equal(t, int64(1), before)
		require.Equal(t, int64(2), after)
		require.LessOrEqual(t, len(beforeJSON), photostore.MaxPhotoReceiptBytes)
		require.LessOrEqual(t, len(afterJSON), photostore.MaxPhotoReceiptBytes)
		var state struct {
			AssetIDs []string `json:"asset_ids"`
		}
		require.NoError(t, json.Unmarshal([]byte(afterJSON), &state))
		require.LessOrEqual(t, len(state.AssetIDs), chunkSize)
		for _, id := range state.AssetIDs {
			require.False(t, seen[id])
			seen[id] = true
		}
		count++
	}
	require.NoError(t, rows.Err())
	require.NoError(t, rows.Close())
	require.Equal(t, (total+chunkSize-1)/chunkSize, count)
	require.Len(t, seen, total)
	set = mustChangeMembers(t, s, set.ID, set.Revision, false, photostore.PhotoSetSelection{Query: &value})
	require.Equal(t, int64(3), set.Revision)
	summary = mustPhotoSet(t, s, set.ID, "")
	require.Zero(t, summary.MemberCount)
	require.NoError(t, photostore.ValidatePhotoMetadataState(ctx, s.DB, vaultrecord.CurrentStorageSchemaVersion, false))
}

func TestPhotoSetBrowseFiltersVisibilityAndCursor(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	set := mustCreatePhotoSet(t, s, "Ordered")
	var ids []string
	for i := range 5 {
		asset := storetest.AlbumAsset(t, s, fmt.Sprintf("photo-%d.jpg", i))
		ids = append(ids, asset.ID)
		if i < 4 {
			node := storetest.MustNode(t, s, asset.Files[0].NodeID)
			storetest.BrowsePhotoMetadata(t, s, node, strconv.Itoa(i), storetest.PhotoMetadataField("created", "image.exif", "DateTimeOriginal", storetest.PhotoTimestamp(fmt.Sprintf("2024-01-%02d", i+1), fmt.Sprintf("2024-01-%02d", i+1), document.SourceMetadataPrecisionDate, document.SourceMetadataTimezoneOmitted, "")))
		}
	}
	set = mustChangeMembers(t, s, set.ID, set.Revision, true, photostore.PhotoSetSelection{AssetIDs: ids})
	otherAlbum := mustCreatePhotoSet(t, s, "Shared members")
	mustChangeMembers(t, s, otherAlbum.ID, otherAlbum.Revision, true, photostore.PhotoSetSelection{AssetIDs: ids})
	for i, id := range ids {
		storetest.MustExec(t, s.DB, `UPDATE photo_set_members SET added_at=? WHERE set_id=? AND asset_id=?`, fmt.Sprintf("2024-02-%02dT00:00:00.000000000Z", i+1), set.ID, id)
	}
	storetest.MustExec(t, s.DB, `UPDATE nodes SET created_at='2024-01-01T00:00:00.000000000Z' WHERE kind='file'`)
	for _, sort := range []string{"added_time", "import_time", "capture_time"} {
		for _, direction := range []string{"asc", "desc"} {
			request := photostore.PhotoBrowseRequest{Query: storetest.SnapshotTestQuery(t, sprintfPhotoSort(sort, direction)), PageSize: 2}
			request.Query.Filters.SetIDs = []string{set.ID}
			var boundary *photostore.PhotoBrowsePosition
			var got []string
			var keys []string
			for {
				page := storetest.MustBrowse(t, s, request, boundary)
				require.Equal(t, int64(5), page.Total)
				for _, item := range page.Items {
					got = append(got, item.AssetID)
					if !item.Position.Missing {
						keys = append(keys, item.Position.Key)
					}
				}
				if page.Next == nil {
					break
				}
				boundary = page.Next
			}
			require.Len(t, got, 5)
			require.ElementsMatch(t, ids, got)
			want := slices.Clone(ids)
			switch sort {
			case "import_time":
				slices.Sort(want)
			case "added_time":
				if direction == "desc" {
					slices.Reverse(want)
				}
			case "capture_time":
				if direction == "desc" {
					slices.Reverse(want[:4])
				}
			}
			require.Equal(t, want, got, sort+" "+direction)
			if direction == "asc" {
				require.True(t, slices.IsSorted(keys))
			} else {
				require.True(t, slices.IsSortedFunc(keys, func(a, b string) int { return strings.Compare(b, a) }))
			}
		}
	}
	_, err := s.ListPhotoAssets(ctx, photostore.PhotoBrowseRequest{Query: storetest.SnapshotTestQuery(t, sprintfPhotoSort("added_time", "asc"))}, nil)
	require.ErrorIs(t, err, corestore.ErrInvalidPhotoQuery)
	request := photostore.PhotoBrowseRequest{Query: storetest.SnapshotTestQuery(t, sprintfPhotoSort("added_time", "asc")), PageSize: 2}
	request.Query.Filters.SetIDs = []string{set.ID, set.ID}
	page := storetest.MustBrowse(t, s, request, nil)
	require.NotNil(t, page.Next)
	other := mustCreatePhotoSet(t, s, "Other")
	request.Query.Filters.SetIDs = []string{other.ID}
	_, err = s.ListPhotoAssets(ctx, request, page.Next)
	require.ErrorIs(t, err, corestore.ErrInvalidPhotoCursor)
	request.Query.Filters.SetIDs = []string{set.ID, other.ID}
	_, err = s.ListPhotoAssets(ctx, request, nil)
	require.ErrorIs(t, err, corestore.ErrInvalidPhotoQuery)
	for _, id := range []string{other.ID, "00000000-0000-4000-8000-000000000001"} {
		request.Query.Filters.SetIDs = []string{id}
		empty := storetest.MustBrowse(t, s, request, nil)
		require.Zero(t, empty.Total)
		require.Empty(t, empty.Items)
	}
	_, err = s.DeletePhotoSet(ctx, other.ID, other.Revision)
	require.NoError(t, err)
	request.Query.Filters.SetIDs = []string{other.ID}
	empty := storetest.MustBrowse(t, s, request, nil)
	require.Zero(t, empty.Total)
	for _, raw := range []string{`{"filters":{"set_ids":["` + set.ID + `"]}}`, `{"syntax":"advanced","text":"set:` + set.ID + `"}`} {
		require.Equal(t, int64(5), storetest.BrowsePhotoPage(t, s, raw).Total)
	}
	asset := storetest.MustAsset(t, s, ids[0])
	mustExclude(t, s, asset.ID, asset.Revision)
	asset = storetest.MustAsset(t, s, ids[1])
	node := storetest.MustNode(t, s, asset.Files[0].NodeID)
	storetest.MustTrash(t, s, node.ID, node.Revision)
	summary := mustPhotoSet(t, s, set.ID, "")
	require.Equal(t, int64(5), summary.MemberCount)
	require.Equal(t, int64(3), summary.IncludedCount)
}

func photoSetCoverScenario(t *testing.T, newStore func(*testing.T) *store.Store) (*store.Store, photostore.PhotoSet, photostore.PhotoAsset) {
	t.Helper()
	s := newStore(t)
	ctx := t.Context()
	a := storetest.AlbumAsset(t, s, "first.jpg")
	b := storetest.AlbumAsset(t, s, "last.jpg")
	var recipe string
	for _, asset := range []photostore.PhotoAsset{a, b} {
		node := storetest.MustNode(t, s, asset.Files[0].NodeID)
		grid := storetest.VisualPreviewRecipe()
		grid.MaxEdgePixels = 512
		g, err := s.PublishVisualPreviewGeneration(ctx, node.CurrentVersionID, storetest.ReadyVisualPreviewWithRecipe(t, node.BlobHash, storetest.BrowseHash("preview-"+asset.ID), 9, grid), &corestore.BlobPhysical{Encoding: corestore.LooseEncodingRaw, StoredBytes: 9})
		require.NoError(t, err)
		recipe = g.RecipeFingerprint
	}
	mustEditAuthored(t, s, []photostore.PhotoAuthoredTarget{{FileID: b.Files[0].ID, Revision: b.Files[0].Revision, Patch: vaultrecord.PhotoAuthoredPatch{Rotation: new(90)}}})
	set := mustCreatePhotoSet(t, s, "Covers")
	require.NoError(t, s.WithLogicalTx(ctx, func(tx *sql.Tx) error {
		var err error
		set, err = s.ChangePhotoSetMembersTx(ctx, tx, set, true, []string{a.ID, b.ID}, []photostore.PhotoSetMemberStamp{
			{ID: a.ID, AddedAt: "2024-01-01T00:00:00.000000000Z"},
			{ID: b.ID, AddedAt: "2024-01-02T00:00:00.000000000Z"},
		})
		return err
	}))
	summary := mustPhotoSet(t, s, set.ID, recipe)
	require.Equal(t, b.ID, *summary.EffectiveCoverAssetID)
	require.Equal(t, 90, summary.CoverRotation)
	if s.PostgresSchema == "" {
		// SQLite has no ANALYZE statistics here. Start from this album's
		// ordered membership index, then seek the cover's dependent rows.
		rows, err := s.DB.QueryContext(ctx, "EXPLAIN QUERY PLAN "+s.PhotoSetCoverSQL()+` ORDER BY m.added_at DESC,m.asset_id ASC LIMIT 1`, set.ID, recipe)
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
		require.NoError(t, rows.Close())
		require.Contains(t, strings.Join(plan, "\n"), "SEARCH m USING COVERING INDEX photo_set_members_added (set_id=?)")
		require.NotContains(t, strings.Join(plan, "\n"), "USE TEMP B-TREE FOR ORDER BY")
	}
	wrongRecipe := mustPhotoSet(t, s, set.ID, storetest.BrowseHash("old-recipe"))
	require.Nil(t, wrongRecipe.EffectiveCoverAssetID)
	cover := &a.ID
	set, err := s.UpdatePhotoSet(ctx, set.ID, set.Revision, nil, nil, &cover)
	require.NoError(t, err)
	summary = mustPhotoSet(t, s, set.ID, recipe)
	require.Equal(t, a.ID, *summary.EffectiveCoverAssetID)
	mustExclude(t, s, a.ID, a.Revision)
	summary = mustPhotoSet(t, s, set.ID, recipe)
	require.Equal(t, b.ID, *summary.EffectiveCoverAssetID)
	require.Equal(t, a.ID, *summary.CoverAssetID)
	node := storetest.MustNode(t, s, b.Files[0].NodeID)
	storetest.MustReplace(t, s, node.ID, node.Revision, storetest.BrowseHash("new-display"), 20, "image/jpeg")
	summary = mustPhotoSet(t, s, set.ID, recipe)
	require.Nil(t, summary.EffectiveCoverAssetID)
	deleted := mustCreatePhotoSet(t, s, "Deleted")
	_, err = s.DeletePhotoSet(ctx, deleted.ID, deleted.Revision)
	require.NoError(t, err)
	empty := storetest.MustAsset(t, s, a.ID)
	storetest.MustDetach(t, s, empty.ID, empty.Revision, empty.Files[0].ID, photostore.PhotoDetachOptions{})
	return s, set, a
}

func TestPhotoSetCoverAndBackup(t *testing.T) {
	t.Parallel()
	s, set, a := photoSetCoverScenario(t, storetest.New)
	ctx := t.Context()
	var original bytes.Buffer
	require.NoError(t, s.ExportMetadata(ctx, &original))
	target := storetest.New(t)
	require.NoError(t, target.ImportMetadata(ctx, bytes.NewReader(original.Bytes())))
	var restored bytes.Buffer
	require.NoError(t, target.ExportMetadata(ctx, &restored))
	require.Equal(t, original.String(), restored.String())
	for _, replacement := range []string{
		strings.Replace(original.String(), `"cover_asset_id":"`+a.ID+`"`, `"cover_asset_id":"00000000-0000-4000-8000-000000000001"`, 1),
		strings.Replace(original.String(), `"type":"photo_set_member","set_id":"`+set.ID+`"`, `"type":"photo_set_member","set_id":"00000000-0000-4000-8000-000000000001"`, 1),
	} {
		invalid := storetest.New(t)
		require.Error(t, invalid.ImportMetadata(ctx, strings.NewReader(replacement)))
	}
}

func checkPhotoSetSelectionMatchesGroupedAndCollapsedBrowse(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s := open(t)
	ctx := t.Context()
	raw := storetest.BrowsePhotoNode(t, s, "capture.raw", storetest.BrowseHash("raw-member"), "image/x-canon-cr2")
	storetest.DetachEnrolledImage(t, s, raw)
	jpeg := storetest.BrowsePhotoNode(t, s, "capture.jpg", storetest.BrowseHash("jpeg-member"), "image/jpeg")
	jpegAsset := storetest.MustAssetOf(t, s, jpeg.ID)
	storetest.MustDetach(t, s, jpegAsset.ID, jpegAsset.Revision, jpegAsset.Files[0].ID, photostore.PhotoDetachOptions{})
	pair := storetest.MustPromote(t, s, raw.ID, nil, photostore.PhotoRoleRAW, "")
	pair = storetest.MustAttach(t, s, pair.ID, pair.Revision, jpeg.ID, photostore.PhotoRoleImage, nil)
	storetest.BrowsePhotoMetadata(t, s, raw, "raw-camera", storetest.PhotoMetadataField("image.exif.camera_make", "image.exif", "Make", storetest.PhotoString("Camera A")))
	storetest.BrowsePhotoMetadata(t, s, jpeg, "jpeg-lens", storetest.PhotoMetadataField("image.exif.lens_model", "image.exif", "LensModel", storetest.PhotoString("Lens B")))
	hash := storetest.BrowseHash("duplicate")
	outside := storetest.BrowsePhotoNode(t, s, "outside.jpg", hash, "image/jpeg")
	inside := storetest.BrowsePhotoNode(t, s, "inside.jpg", hash, "image/jpeg")
	storetest.MustExec(t, s.DB, `UPDATE nodes SET modified_at='2020-01-01T00:00:00.000000000Z' WHERE id=$1`, outside.ID)
	asset := storetest.MustAssetOf(t, s, inside.ID)
	scope := mustCreatePhotoSet(t, s, "Selected")
	scope = mustChangeMembers(t, s, scope.ID, scope.Revision, true, photostore.PhotoSetSelection{AssetIDs: []string{asset.ID}})
	mustSavedQuery(t, s, "Camera", []byte(`{"filters":{"cameras":["Camera A"]}}`))
	for _, text := range []string{
		`{"syntax":"advanced","text":"extension:jpg AND camera:\"Camera A\""}`,
		`{"filters":{"lenses":["Lens B"]}}`,
		`{"syntax":"advanced","text":"saved:Camera"}`,
		`{"filters":{"collapse_duplicates":true}}`,
		`{"filters":{"set_ids":["` + scope.ID + `"],"collapse_duplicates":true},"sort":{"field":"added_time","direction":"desc"}}`,
	} {
		value := storetest.SnapshotTestQuery(t, text)
		page := storetest.MustBrowse(t, s, photostore.PhotoBrowseRequest{Query: value}, nil)
		want := make([]string, 0, len(page.Items))
		for _, row := range page.Items {
			want = append(want, row.AssetID)
		}
		set := mustCreatePhotoSet(t, s, "Selection")
		set = mustChangeMembers(t, s, set.ID, set.Revision, true, photostore.PhotoSetSelection{Query: &value})
		ids, err := photostore.PhotoSetMemberIDs(ctx, s.DB, set.ID)
		require.NoError(t, err)
		require.ElementsMatch(t, want, ids, text)
		if strings.Contains(text, "extension:jpg") {
			require.Equal(t, []string{pair.ID}, ids)
		}
		if strings.Contains(text, "set_ids") {
			require.Equal(t, []string{asset.ID}, want)
			require.Equal(t, []string{asset.ID}, ids)
		}
	}
}
