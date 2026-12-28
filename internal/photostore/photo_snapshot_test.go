package photostore_test

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
	"go.kenn.io/docbank/internal/vaultrecord"
)

func TestPhotoSnapshotOrderAndFlagsMatchBrowse(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	var assetIDs []string
	for _, file := range []struct {
		name, mime                    string
		size, captureDay, modifiedDay int
	}{
		{"harbor.jpg", "image/jpeg", 40, 2, 3},
		{"harbor harbor.png", "image/png", 10, 4, 2},
		{"harbor plain.gif", "image/gif", 30, 1, 4},
		{"harbor plain-two.webp", "image/webp", 20, 3, 1},
	} {
		node := storetest.MustFile(t, s, s.RootID(), file.name, storetest.BrowseHash(file.name), int64(file.size), file.mime)
		stamp := fmt.Sprintf("2024-01-%02dT00:00:00Z", file.captureDay)
		storetest.BrowsePhotoMetadata(t, s, node, file.name, storetest.PhotoMetadataField("created", "image.exif", "DateTimeOriginal", storetest.PhotoTimestamp(stamp, stamp, document.SourceMetadataPrecisionSecond, document.SourceMetadataTimezoneUTC, "")))
		asset := storetest.MustAssetOf(t, s, node.ID)
		assetIDs = append(assetIDs, asset.ID)
		display := asset.Files[0]
		mustEditAuthored(t, s, []photostore.PhotoAuthoredTarget{{FileID: display.ID, Revision: display.Revision, Patch: vaultrecord.PhotoAuthoredPatch{Flag: new("pick")}}})
		storetest.MustExec(t, s.DB, `UPDATE nodes SET modified_at=? WHERE id=?`, fmt.Sprintf("2024-01-%02dT00:00:00.000000000Z", file.modifiedDay), node.ID)
	}
	service := querystore.NewQuerySnapshotService(s.Query)
	t.Cleanup(func() { require.NoError(t, service.Close()) })
	for _, field := range []string{"name", "relevance", "capture_time", "import_time", "modified_at", "size", "media_type", "added_time"} {
		value := storetest.SnapshotTestQuery(t, fmt.Sprintf(`{"text":"harbor","sort":{"field":%q,"direction":"desc"}}`, field))
		if field == "added_time" {
			album := mustCreatePhotoSet(t, s, "Ordered")
			mustChangeMembers(t, s, album.ID, album.Revision, true, photostore.PhotoSetSelection{AssetIDs: assetIDs})
			value.Filters.SetIDs = []string{album.ID}
		}
		browse := storetest.MustBrowse(t, s, photostore.PhotoBrowseRequest{Query: value}, nil)
		page, err := service.Create(t.Context(), "owner", querystore.SnapshotRequest{Photos: true, Query: value})
		require.NoError(t, err)
		require.Len(t, page.Rows, 4)
		for i, row := range page.Rows {
			require.Equal(t, browse.Items[i].AssetID, row.AssetID, field)
			require.Equal(t, new("pick"), row.Flag, field)
		}
	}
}

func checkPhotoSnapshotPageChecksRequestedMembershipAndPreservesFrozenRows(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	for _, mutation := range []string{"excluded", "moved node to hidden asset", "benign edits"} {
		t.Run(mutation, func(t *testing.T) {
			s := open(t)
			original := storetest.AuthoredPair(t, s)
			assetIDs := make([]string, 51)
			assetIDs[0] = original.ID
			for i := 1; i < len(assetIDs); i++ {
				name := fmt.Sprintf("target-%02d.jpg", i)
				node := storetest.BrowsePhotoNode(t, s, name, storetest.BrowseHash(name), "image/jpeg")
				asset := storetest.MustAssetOf(t, s, node.ID)
				assetIDs[i] = asset.ID
			}
			service := querystore.NewQuerySnapshotService(s.Query)
			t.Cleanup(func() { require.NoError(t, service.Close()) })
			first, err := service.Create(t.Context(), "owner", querystore.SnapshotRequest{
				Photos: true, PageSize: 50, Query: storetest.SnapshotTestQuery(t, `{"sort":{"field":"name","direction":"asc"}}`),
			})
			require.NoError(t, err)
			require.NotEmpty(t, first.NextCursor)
			if mutation == "benign edits" {
				next, err := service.Page(t.Context(), "owner", first.SnapshotID, first.NextCursor)
				require.NoError(t, err)
				var frozenFile photostore.PhotoFile
				for _, file := range original.Files {
					if file.NodeID == first.Rows[0].NodeID {
						frozenFile = file
					}
				}
				require.NotEmpty(t, frozenFile.ID)
				mustEditAuthored(t, s, []photostore.PhotoAuthoredTarget{{FileID: frozenFile.ID, Revision: frozenFile.Revision, Patch: vaultrecord.PhotoAuthoredPatch{Caption: new("Updated caption"), Flag: new("reject")}}})
				tag := storetest.MustTag(t, s, "Later tag")
				display := storetest.MustNode(t, s, frozenFile.NodeID)
				storetest.MustAssignTag(t, s, tag.ID, display.ID, display.Revision)
				display = storetest.MustNode(t, s, display.ID)
				storetest.MustReplace(t, s, display.ID, display.Revision, storetest.BrowseHash("replacement-display"), 20, display.MimeType)
				page, err := service.Page(t.Context(), "owner", first.SnapshotID, next.PrevCursor)
				require.NoError(t, err)
				require.Equal(t, first.Rows, page.Rows)
				return
			}
			if mutation == "moved node to hidden asset" {
				next, err := service.Page(t.Context(), "owner", first.SnapshotID, first.NextCursor)
				require.NoError(t, err)
				var frozenFile photostore.PhotoFile
				for _, file := range original.Files {
					if file.NodeID == first.Rows[0].NodeID {
						frozenFile = file
					}
				}
				require.NotEmpty(t, frozenFile.ID)
				original = storetest.MustDetach(t, s, original.ID, original.Revision, frozenFile.ID, photostore.PhotoDetachOptions{ClearDependentSidecars: true})
				require.NotNil(t, original.DisplayFileID)
				node := storetest.BrowsePhotoNode(t, s, "destination.jpg", storetest.BrowseHash("destination"), "image/jpeg")
				destination := storetest.MustAssetOf(t, s, node.ID)
				destination = storetest.MustAttach(t, s, destination.ID, destination.Revision, frozenFile.NodeID, frozenFile.Role, nil)
				moved, err := service.Page(t.Context(), "owner", first.SnapshotID, next.PrevCursor)
				require.NoError(t, err)
				require.Equal(t, first.Rows, moved.Rows)
				require.NoError(t, s.SetupPhotoHidden(t.Context(), "synthetic-passcode"))
				storetest.MustHideAsset(t, s, destination.ID, destination.Revision, true)
				page, err := service.Page(t.Context(), "owner", first.SnapshotID, next.PrevCursor)
				require.ErrorIs(t, err, photostore.ErrPhotoSnapshotMemberNotInLibrary)
				require.Empty(t, page.Rows)
				return
			}
			for _, id := range []string{assetIDs[0], assetIDs[50]} {
				asset := storetest.MustAsset(t, s, id)
				mustExclude(t, s, asset.ID, asset.Revision)
				page, err := service.Page(t.Context(), "owner", first.SnapshotID, first.NextCursor)
				if id == assetIDs[0] {
					require.NoError(t, err)
					require.Len(t, page.Rows, 1)
					require.Equal(t, assetIDs[50], page.Rows[0].AssetID)
				} else {
					require.ErrorIs(t, err, photostore.ErrPhotoSnapshotMemberNotInLibrary)
				}
			}
		})
	}
}

func checkPhotoSnapshotRunRejectsMemberLeavingLibrary(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	for name, leaving := range map[string]int{"first page": 0, "beyond first page": 50} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := open(t)
			assets := make([]photostore.PhotoAsset, 51)
			for i := range assets {
				assets[i] = storetest.AlbumAsset(t, s, fmt.Sprintf("photo-%02d.jpg", i))
			}
			saved := mustSavedQuery(t, s, "Photos", []byte(`{}`))
			service := querystore.NewQuerySnapshotServiceWith(s.Query, querystore.QuerySnapshotServiceOptions{
				SavedRunBeforeCommitHook: func(ctx context.Context) error {
					asset := assets[leaving]
					_, err := s.SetPhotoAssetExcluded(ctx, asset.ID, asset.Revision, true)
					return err
				},
			})
			t.Cleanup(func() { require.NoError(t, service.Close()) })
			_, _, err := service.RunSaved(t.Context(), "owner", saved.ID, saved.Revision, querystore.SnapshotRequest{Photos: true, PageSize: 50}, nil)
			require.ErrorIs(t, err, photostore.ErrPhotoSnapshotMemberNotInLibrary)
			require.Zero(t, storetest.SavedQueryRunCount(t, s, saved.ID, true))
		})
	}
}

func TestPhotoSnapshotCreatePhotoAlbum(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{"trashed", "RAW detached from a kept asset", "empty result", "Documents snapshot"} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			s := storetest.New(t)
			value := storetest.SnapshotTestQuery(t, `{"sort":{"field":"name"}}`)
			var asset photostore.PhotoAsset
			var frozenOrder []string
			if scenario == "RAW detached from a kept asset" {
				asset = storetest.AuthoredPair(t, s)
				assets := []photostore.PhotoAsset{asset, storetest.AlbumAsset(t, s, "first.cr2"), storetest.AlbumAsset(t, s, "last.cr2"), storetest.AlbumAsset(t, s, "middle.cr2")}
				slices.SortFunc(assets, func(a, b photostore.PhotoAsset) int { return strings.Compare(a.ID, b.ID) })
				for i, member := range assets {
					for _, file := range member.Files {
						if member.ID != asset.ID || file.Role == photostore.PhotoRoleRAW {
							// Descending names deliberately reverse UUID order.
							storetest.MustExec(t, s.DB, `UPDATE nodes SET name=? WHERE id=?`, fmt.Sprintf("harbor-%d.cr2", i), file.NodeID)
						}
					}
				}
				value = storetest.SnapshotTestQuery(t, `{"syntax":"advanced","text":"name:cr2","sort":{"field":"name","direction":"desc"}}`)
			} else if scenario != "empty result" {
				asset = storetest.AlbumAsset(t, s, "harbor.jpg")
			}
			service := querystore.NewQuerySnapshotService(s.Query)
			t.Cleanup(func() { require.NoError(t, service.Close()) })
			page, err := service.Create(t.Context(), "owner", querystore.SnapshotRequest{Photos: scenario != "Documents snapshot", Query: value})
			require.NoError(t, err)
			switch scenario {
			case "trashed":
				_, err = s.DB.ExecContext(t.Context(), `UPDATE nodes SET trashed_at=? WHERE id=?`, corestore.NowRFC3339(), asset.Files[0].NodeID)
			case "RAW detached from a kept asset":
				require.Len(t, page.Rows, 4)
				for _, row := range page.Rows {
					frozenOrder = append(frozenOrder, row.AssetID)
				}
				var raw photostore.PhotoFile
				for _, file := range asset.Files {
					if file.Role == photostore.PhotoRoleRAW {
						raw = file
					}
				}
				require.NotEmpty(t, raw.ID)
				asset = storetest.MustDetach(t, s, asset.ID, asset.Revision, raw.ID, photostore.PhotoDetachOptions{ClearDependentSidecars: true})
				require.NotNil(t, asset.DisplayFileID)
				require.EqualValues(t, 3, storetest.BrowsePhotoPage(t, s, `{"syntax":"advanced","text":"name:cr2"}`).Total)
			}
			require.NoError(t, err)
			album, err := service.CreatePhotoAlbum(t.Context(), "owner", page.SnapshotID, page.MemberHash, "Frozen", nil)
			if scenario == "Documents snapshot" {
				require.ErrorIs(t, err, photostore.ErrInvalidPhotoAlbum)
				return
			}
			if scenario == "trashed" {
				require.ErrorIs(t, err, photostore.ErrPhotoSnapshotMemberNotInLibrary)
				var albums, receipts int
				require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT (SELECT COUNT(*) FROM photo_sets),(SELECT COUNT(*) FROM photo_change_receipts WHERE operation LIKE 'set_%')`).Scan(&albums, &receipts))
				require.Zero(t, albums)
				require.Zero(t, receipts)
				return
			}
			require.NoError(t, err)
			stored := mustPhotoSet(t, s, album.ID, "")
			require.Equal(t, "Frozen", stored.Name)
			var receipts int
			require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM photo_change_receipts WHERE set_id=? AND operation='set_create'`, album.ID).Scan(&receipts))
			require.Equal(t, 1, receipts)
			ids, err := photostore.PhotoSetMemberIDs(t.Context(), s.DB, album.ID)
			require.NoError(t, err)
			switch scenario {
			case "empty result":
				require.Empty(t, ids)
			case "RAW detached from a kept asset":
				require.ElementsMatch(t, frozenOrder, ids)
				browse := storetest.BrowsePhotoPage(t, s, fmt.Sprintf(`{"filters":{"set_ids":[%q]},"sort":{"field":"added_time","direction":"desc"}}`, album.ID))
				var actual []string
				for _, row := range browse.Items {
					actual = append(actual, row.AssetID)
				}
				require.Equal(t, frozenOrder, actual)
			}
		})
	}
}

func TestPhotoRankedSnapshotPreservesModeAndOrderAndEnforcesHiddenVisibility(t *testing.T) {
	t.Parallel()
	t.Run("reversed order across the page boundary", func(t *testing.T) {
		t.Parallel()
		f := storetest.NewImageEmbeddingCatalogFixture(t)
		run := storetest.MustIngestRun(t, f.S, "cli", "synthetic ranked photo stack")
		ids := make([]string, 51)
		members := make([]photostore.SnapshotMember, len(ids))
		index := storetest.NewCursorIndexFixture(f)
		for i := range ids {
			stamp := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC).Add(time.Duration(i*120) * time.Second)
			if i == 1 {
				stamp = stamp.Add(-90 * time.Second)
			}
			ids[i] = storetest.StackPhoto(t, f.S, run, fmt.Sprintf("/ranked/frame-%02d.jpg", i), stamp.Format(time.RFC3339), document.SourceMetadataPrecisionSecond)
			asset := storetest.MustAsset(t, f.S, ids[i])
			node := storetest.MustNode(t, f.S, asset.Files[0].NodeID)
			members[i] = photostore.SnapshotMember{AssetID: ids[i], NodeID: node.ID, ContentVersionID: node.CurrentVersionID}
			if i <= 1 {
				index.Publish(t, ids[i], []float64{1, 0, 0, 0, 0, 0, 0, 0})
			}
		}
		slices.Reverse(members)
		index.Generation(t, "ranked-photo-stack")
		mustDecideStack(t, f.S, photostore.PhotoStackDecision{BurstGapSeconds: 2, AssetIDs: ids[:2], Targets: storetest.PreparedPhotoTargets(t.Context(), t, f.S, photostore.PhotoSetSelection{AssetIDs: ids[:2], Limit: photostore.MaxPhotoStackTargets}), Decision: "representative", CurrentID: ids[0]})

		service := querystore.NewQuerySnapshotService(f.S.Query)
		t.Cleanup(func() { require.NoError(t, service.Close()) })
		request := querystore.SnapshotRequest{
			Photos: true, PageSize: 50,
			Query:        storetest.SnapshotTestQuery(t, `{"mode":"semantic","text":"sunset","sort":{"field":"relevance","direction":"desc"}}`),
			PhotoRanking: &photostore.PhotoRanking{RequestedMode: "semantic", ActualMode: "semantic", CoverageIncomplete: true, Members: members},
		}
		first, err := service.Create(t.Context(), "owner", request)
		require.NoError(t, err)
		require.Equal(t, int64(51), first.Total)
		require.Equal(t, members[0].AssetID, first.Rows[0].AssetID)
		current, err := service.CurrentPhotoPage(t.Context(), first, photostore.PhotoBrowseRequest{})
		require.NoError(t, err)
		require.Equal(t, ids[50], current.Items[0].AssetID)
		hidden := querystore.SnapshotRequest{Photos: true, PhotoHidden: true, Query: first.Query, PageSize: 50}
		_, err = service.PhotoPage(t.Context(), "owner", first.SnapshotID, first.NextCursor, hidden)
		require.ErrorIs(t, err, querystore.ErrSnapshotCursor)
		page, err := service.CurrentPhotoPage(t.Context(), first, photostore.PhotoBrowseRequest{Stacks: true})
		require.NoError(t, err)
		for _, id := range ids[:2] {
			require.True(t, slices.ContainsFunc(page.Items, func(row photostore.PhotoBrowseRow) bool { return row.AssetID == id }), "a selectable stack must include every member's display row")
		}
		require.Equal(t, ids[0], page.Items[49].AssetID, "the chosen representative must occupy the stack's highest-ranked position")
		require.Equal(t, []photostore.PhotoStack{{AssetIDs: ids[:2], RepresentativeID: ids[0]}}, page.Stacks)

		next, err := service.PhotoPage(t.Context(), "owner", first.SnapshotID, first.NextCursor, request)
		require.NoError(t, err)
		require.Equal(t, "semantic", next.PhotoRanking.ActualMode)
		require.True(t, next.PhotoRanking.CoverageIncomplete)
		require.Equal(t, members[50].AssetID, next.Rows[0].AssetID)
		page, err = service.CurrentPhotoPage(t.Context(), next, photostore.PhotoBrowseRequest{Stacks: true})
		require.NoError(t, err)
		for _, id := range ids[:2] {
			require.True(t, slices.ContainsFunc(page.Items, func(row photostore.PhotoBrowseRow) bool { return row.AssetID == id }), "a continuation must include its stack representative and member rows")
		}
		require.Equal(t, ids[0], page.Items[0].AssetID)
		require.Equal(t, []photostore.PhotoStack{{AssetIDs: ids[:2], RepresentativeID: ids[0]}}, page.Stacks)
	})
	t.Run("member hidden before create is omitted", func(t *testing.T) {
		t.Parallel()
		s := storetest.New(t)
		ids := storetest.BurstPhotos(t, s, 3)
		service := querystore.NewQuerySnapshotService(s.Query)
		t.Cleanup(func() { require.NoError(t, service.Close()) })
		all := createAllPhotosSnapshot(t, service)
		require.NoError(t, s.SetupPhotoHidden(t.Context(), "synthetic-passcode"))
		asset := storetest.MustAsset(t, s, ids[0])
		storetest.MustHideAsset(t, s, asset.ID, asset.Revision, true)
		page := createRankedPhotosSnapshot(t, service, all)
		require.EqualValues(t, 2, page.Total)
		for _, row := range page.Rows {
			require.NotEqual(t, ids[0], row.AssetID)
		}
	})
}

// createAllPhotosSnapshot snapshots every photo in capture order so a ranked
// snapshot can reuse its members.
func createAllPhotosSnapshot(t *testing.T, service *querystore.QuerySnapshotService) querystore.SnapshotPage {
	t.Helper()
	all, err := service.Create(t.Context(), "owner", querystore.SnapshotRequest{Photos: true, Query: captureRequest(t, "asc").Query})
	require.NoError(t, err)
	return all
}

// createRankedPhotosSnapshot ranks the members of all by a semantic query.
func createRankedPhotosSnapshot(t *testing.T, service *querystore.QuerySnapshotService, all querystore.SnapshotPage) querystore.SnapshotPage {
	t.Helper()
	ranked, err := service.Create(t.Context(), "owner", querystore.SnapshotRequest{Photos: true, Query: storetest.SnapshotTestQuery(t, `{"mode":"semantic","text":"sunset","sort":{"field":"relevance","direction":"desc"}}`), PhotoRanking: &photostore.PhotoRanking{RequestedMode: "semantic", ActualMode: "semantic", Members: querystore.SnapshotMembers(all.Rows)}})
	require.NoError(t, err)
	return ranked
}

func TestPhotoSnapshotSuggestionBadgesKeepRankOrderAndCountTowardSizeLimit(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	machine := storetest.BrowsePhotoNode(t, s, "machine.jpg", storetest.BrowseHash("machine"), "image/jpeg")
	plain := storetest.BrowsePhotoNode(t, s, "harbor.jpg", storetest.BrowseHash("harbor"), "image/jpeg")
	machineAsset := storetest.MustAssetOf(t, s, machine.ID)
	plainAsset := storetest.MustAssetOf(t, s, plain.ID)
	storetest.PutPhotoSuggestion(t, s, machineAsset, document.PhotoDescription{Caption: "harbor"})
	for _, mode := range []string{"lexical", "hybrid", "semantic"} {
		t.Run(mode, func(t *testing.T) {
			ranking := &photostore.PhotoRanking{RequestedMode: "hybrid", ActualMode: mode}
			expected := []string{plainAsset.ID, machineAsset.ID}
			if mode != "lexical" {
				ranking.Members = []photostore.SnapshotMember{
					{AssetID: machineAsset.ID, NodeID: machine.ID, ContentVersionID: machine.CurrentVersionID},
					{AssetID: plainAsset.ID, NodeID: plain.ID, ContentVersionID: plain.CurrentVersionID},
				}
				expected = []string{machineAsset.ID, plainAsset.ID}
			}
			request := querystore.SnapshotRequest{Photos: true, PhotoRanking: ranking, Query: storetest.SnapshotTestQuery(t, `{"mode":"hybrid","text":"harbor","sort":{"field":"relevance","direction":"desc"}}`)}
			projection, err := s.MaterializeQuerySnapshot(t.Context(), request)
			require.NoError(t, err)
			require.Len(t, projection.Rows, 2)
			for i, row := range projection.Rows {
				require.Equal(t, expected[i], row.AssetID)
				require.Equal(t, mode != "semantic" && row.AssetID == machineAsset.ID, row.SuggestionMatch)
				if row.SuggestionMatch {
					encoded, err := json.Marshal(row)
					require.NoError(t, err)
					_, err = s.BuildQuerySnapshot(t.Context(), request, querystore.SnapshotMaterializeOptions{MaxRowBytes: int64(len(encoded) - 1)})
					require.ErrorIs(t, err, querystore.ErrQuerySnapshotTooLarge)
				}
			}
		})
	}
}

func checkStructuredPhotoWorkspace(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s := open(t)
	ctx := t.Context()
	first := storetest.BrowsePhotoNode(t, s, "alpha.jpg", storetest.BrowseHash("workspace-alpha"), "image/jpeg")
	second := storetest.BrowsePhotoNode(t, s, "beta.jpg", storetest.BrowseHash("workspace-beta"), "image/jpeg")
	firstAsset := storetest.MustAssetOf(t, s, first.ID)
	secondAsset := storetest.MustAssetOf(t, s, second.ID)
	// Freeze the photos in reverse asset-ID order, regardless of the generated IDs.
	direction := "asc"
	if firstAsset.ID < secondAsset.ID {
		first, second = second, first
		firstAsset, secondAsset = secondAsset, firstAsset
		direction = "desc"
	}
	stamp := "2024-02-29T12:00:00Z"
	storetest.BrowsePhotoMetadata(t, s, first, "workspace-capture", storetest.PhotoMetadataField(
		"created", "image.exif", "DateTimeOriginal", storetest.PhotoTimestamp(stamp, stamp, document.SourceMetadataPrecisionSecond, document.SourceMetadataTimezoneUTC, "")))
	calendar, err := s.MaterializeQuerySnapshot(ctx, querystore.SnapshotRequest{FacetsOnly: true, Query: storetest.SnapshotTestQuery(t, "{}"), Facets: []string{"capture_day"}})
	require.NoError(t, err)
	require.Equal(t, map[string]int64{"2024-02-29": 1}, storetest.FacetCounts(storetest.FacetByDimension(t, calendar, "capture_day")))
	tag := storetest.MustTag(t, s, "On Review")
	storetest.MustAssignTag(t, s, tag.ID, first.ID, first.Revision)
	definition := mustSavedQuery(t, s, "Review photos", fmt.Appendf(nil, `{"sort":{"field":"name","direction":%q}}`, direction))
	service := querystore.NewQuerySnapshotService(s.Query)
	t.Cleanup(func() { require.NoError(t, service.Close()) })
	run, frozen, err := service.RunSaved(ctx, "owner", definition.ID, definition.Revision, querystore.SnapshotRequest{Photos: true}, nil)
	require.NoError(t, err)
	require.Equal(t, frozen.MemberHash, run.MemberHash)
	require.Len(t, frozen.Rows, 2)
	require.Equal(t, []int64{first.ID, second.ID}, []int64{frozen.Rows[0].NodeID, frozen.Rows[1].NodeID})
	require.Equal(t, "/"+first.Name, frozen.Rows[0].Path)
	require.Len(t, frozen.Rows[0].Tags, 1)
	require.Equal(t, tag.ID, frozen.Rows[0].Tags[0].ID)

	asset := storetest.MustAssetOf(t, s, first.ID)
	display := asset.Files[0]
	mustEditAuthored(t, s, []photostore.PhotoAuthoredTarget{{FileID: display.ID, Revision: display.Revision, Patch: vaultrecord.PhotoAuthoredPatch{Flag: new("pick")}}})
	page, err := service.CurrentPhotoPage(ctx, frozen, photostore.PhotoBrowseRequest{})
	require.NoError(t, err)
	require.Equal(t, []string{firstAsset.ID, secondAsset.ID}, rowIDs(page.Items))
	require.Equal(t, "pick", page.Items[0].Flag)
	require.Empty(t, *frozen.Rows[0].Flag)

	album, err := service.CreatePhotoAlbum(ctx, "owner", frozen.SnapshotID, frozen.MemberHash, "Frozen review", nil)
	require.NoError(t, err)
	added := storetest.BrowsePhotoPage(t, s, fmt.Sprintf(`{"filters":{"set_ids":[%q]},"sort":{"field":"added_time","direction":"desc"}}`, album.ID))
	require.Equal(t, rowIDs(page.Items), rowIDs(added.Items))
	asset = storetest.MustAssetOf(t, s, first.ID)
	mustExclude(t, s, asset.ID, asset.Revision)
	_, err = service.CurrentPhotoPage(ctx, frozen, photostore.PhotoBrowseRequest{})
	require.ErrorIs(t, err, photostore.ErrPhotoSnapshotMemberNotInLibrary)
	next, _, err := service.RunSaved(ctx, "owner", definition.ID, definition.Revision, querystore.SnapshotRequest{Photos: true}, nil)
	require.NoError(t, err)
	require.Equal(t, run.RunID, next.PreviousRunID)
	require.EqualValues(t, -1, next.Comparison.TotalDelta)
}
