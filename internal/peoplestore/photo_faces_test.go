package peoplestore_test

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
	"go.kenn.io/docbank/internal/vaultrecord"
)

func checkPersonFacePreviews(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	for _, mode := range []string{"dated", "tied", "projection"} {
		t.Run(mode, func(t *testing.T) {
			s := newStore(t)
			ctx := t.Context()
			person := storetest.MustPerson(t, s, "Ada", "operator")
			var nodes []corestore.Node
			var assets []photostore.PhotoAsset
			var faces []processingstore.PhotoFace
			for i := range 6 {
				node := storetest.BrowsePhotoNode(t, s, fmt.Sprintf("portrait-%d.jpg", i), storetest.FakeHash(fmt.Sprintf("%02x", i+1)), "image/jpeg")
				stamp := fmt.Sprintf("2026-01-%02dT12:00:00Z", i+1)
				if mode == "tied" && i < 4 {
					stamp = "2026-02-01T12:00:00Z"
				}
				storetest.BrowsePhotoMetadata(t, s, node, fmt.Sprintf("preview-%d", i), storetest.EXIFCapture(stamp))
				var face processingstore.PhotoFace
				var err error
				if mode == "projection" {
					_, err = s.MarkPersonInPhoto(ctx, node.CurrentVersionID, person.PersonID, "")
				} else {
					face, _, err = s.CreatePhotoFace(ctx, node.CurrentVersionID, uuid.NewString(), document.FaceBox{Width: 0.2, Height: 0.2}, person.PersonID)
				}
				require.NoError(t, err)
				asset := storetest.MustAssetOf(t, s, node.ID)
				nodes, assets, faces = append(nodes, node), append(assets, asset), append(faces, face)
			}
			if mode == "projection" {
				box := document.FaceBox{X: .1, Y: .2, Width: .4, Height: .4}
				storetest.MustPhotoFace(t, s, nodes[5].CurrentVersionID, uuid.NewString(), document.FaceBox{Width: .1, Height: .1}, person.PersonID)
				storetest.MustPhotoFace(t, s, nodes[5].CurrentVersionID, uuid.NewString(), box, person.PersonID)
				recipe := storetest.VisualPreviewRecipe()
				recipe.MaxEdgePixels = 512
				generation, err := s.PublishVisualPreviewGeneration(ctx, nodes[5].CurrentVersionID, storetest.ReadyVisualPreviewWithRecipe(t, nodes[5].BlobHash, storetest.FakeHash("b1"), 9, recipe), &corestore.BlobPhysical{Encoding: corestore.LooseEncodingRaw, StoredBytes: 9})
				require.NoError(t, err)
				storetest.MustEditBatch(t, s, photostore.PhotoAuthoredBatch{Targets: storetest.PreparedPhotoTargets(ctx, t, s, photostore.PhotoSetSelection{AssetIDs: []string{assets[5].ID}}), Patch: vaultrecord.PhotoAuthoredPatch{Rotation: new(90)}})
				rows, err := s.PersonFacePreviews(ctx, person.PersonID, generation.RecipeFingerprint, false)
				require.NoError(t, err)
				require.Equal(t, []photostore.PersonFacePreview{
					{AssetID: assets[5].ID, ContentVersionID: nodes[5].CurrentVersionID, GenerationID: generation.GenerationID, Rotation: 90, Box: &box},
					{AssetID: assets[4].ID, ContentVersionID: nodes[4].CurrentVersionID},
					{AssetID: assets[3].ID, ContentVersionID: nodes[3].CurrentVersionID},
				}, rows.Items)
				return
			}
			read := func() []photostore.PersonFacePreview {
				t.Helper()
				rows, err := s.PersonFacePreviews(ctx, person.PersonID, "grid-recipe", false)
				require.NoError(t, err)
				return rows.Items
			}
			rows := read()
			require.Len(t, rows, 3)
			if mode == "tied" {
				ids := []string{assets[0].ID, assets[1].ID, assets[2].ID, assets[3].ID}
				slices.Sort(ids)
				require.Equal(t, []string{ids[0], ids[1], ids[2]}, []string{rows[0].AssetID, rows[1].AssetID, rows[2].AssetID})
				return
			}
			require.Equal(t, []string{assets[5].ID, assets[4].ID, assets[3].ID}, []string{rows[0].AssetID, rows[1].AssetID, rows[2].AssetID})
			storetest.MustDecideFace(t, s, nodes[3].CurrentVersionID, photostore.PhotoFaceDecisionRequest{Action: "dismiss", FaceID: faces[3].FaceID, Revision: 1})
			rows = read()
			require.Equal(t, []string{assets[5].ID, assets[4].ID, assets[2].ID}, []string{rows[0].AssetID, rows[1].AssetID, rows[2].AssetID})
			require.NoError(t, s.SetupPhotoHidden(ctx, "synthetic-passcode"))
			storetest.MustHideAsset(t, s, assets[2].ID, assets[2].Revision, true)
			rows = read()
			require.Equal(t, []string{assets[5].ID, assets[4].ID, assets[1].ID}, []string{rows[0].AssetID, rows[1].AssetID, rows[2].AssetID})
			_, err := s.PersonFacePreviews(ctx, person.PersonID, "grid-recipe", true)
			require.ErrorIs(t, err, photostore.ErrHiddenLocked)
			page, err := s.PersonFacePreviews(storetest.UnlockedContext(ctx, t, s, "synthetic-passcode"), person.PersonID, "grid-recipe", true)
			require.NoError(t, err)
			require.Equal(t, []photostore.PersonFacePreview{{AssetID: assets[2].ID, ContentVersionID: nodes[2].CurrentVersionID, Box: &faces[2].Box}}, page.Items)
		})
	}
	t.Run("older boxed asset", func(t *testing.T) {
		s := newStore(t)
		ctx := t.Context()
		person := storetest.MustPerson(t, s, "Ada", "operator")
		box := document.FaceBox{X: .1, Y: .2, Width: .3, Height: .4}
		var previews []photostore.PersonFacePreview
		for i := range 4 {
			node := storetest.BrowsePhotoNode(t, s, fmt.Sprintf("portrait-%d.jpg", i), storetest.FakeHash(fmt.Sprintf("%02x", i+1)), "image/jpeg")
			storetest.BrowsePhotoMetadata(t, s, node, fmt.Sprintf("preview-%d", i), storetest.EXIFCapture(fmt.Sprintf("2026-01-%02dT12:00:00Z", i+1)))
			asset := storetest.MustAssetOf(t, s, node.ID)
			preview := photostore.PersonFacePreview{AssetID: asset.ID, ContentVersionID: node.CurrentVersionID}
			var err error
			if i == 0 {
				_, _, err = s.CreatePhotoFace(ctx, node.CurrentVersionID, uuid.NewString(), box, person.PersonID)
				preview.Box = &box
			} else {
				_, err = s.MarkPersonInPhoto(ctx, node.CurrentVersionID, person.PersonID, "")
			}
			require.NoError(t, err)
			previews = append(previews, preview)
		}
		page, err := s.PersonFacePreviews(ctx, person.PersonID, "grid-recipe", false)
		require.NoError(t, err)
		require.Equal(t, []photostore.PersonFacePreview{previews[3], previews[2], previews[0]}, page.Items)
	})
}

func checkPersonFacePreviewsPreferAssignedSource(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	asset, members := storetest.PhotoTrashFixture(t, s)
	jpeg, _ := storetest.MustReplace(t, s, members[1].ID, members[1].Revision, storetest.FakeHash("b2"), 20, "image/jpeg")
	image := storetest.FileByRole(asset.Files, photostore.PhotoRoleImage)
	storetest.MustSetDisplay(t, s, asset.ID, asset.Revision, &image.ID)
	person := storetest.MustPerson(t, s, "Ada", "operator")
	storetest.MustMarkPerson(t, s, jpeg.CurrentVersionID, person.PersonID, "")
	page, err := s.PersonFacePreviews(ctx, person.PersonID, "grid-recipe", false)
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	require.Nil(t, page.Items[0].Box)
	source := members[0]
	box := document.FaceBox{Width: .2, Height: .2}
	storetest.MustPhotoFace(t, s, source.CurrentVersionID, uuid.NewString(), box, person.PersonID)
	page, err = s.PersonFacePreviews(ctx, person.PersonID, "grid-recipe", false)
	require.NoError(t, err)
	require.Equal(t, []photostore.PersonFacePreview{{AssetID: asset.ID, ContentVersionID: source.CurrentVersionID, Box: &box}}, page.Items)
}

func checkPersonPhotoPreviewSourceFollowsAssignment(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	asset, members := storetest.PhotoTrashFixture(t, s)
	source := members[0]
	person := storetest.MustPerson(t, s, "Ada", "operator")
	face := storetest.MustPhotoFace(t, s, source.CurrentVersionID, uuid.NewString(), document.FaceBox{Width: .2, Height: .2}, person.PersonID)
	require.NoError(t, s.PersonPhotoPreviewSource(ctx, asset.ID, source.CurrentVersionID, person.PersonID))
	other := storetest.MustPerson(t, s, "Grace", "operator")
	storetest.MustDecideFace(t, s, source.CurrentVersionID, photostore.PhotoFaceDecisionRequest{Action: "name", FaceID: face.FaceID, PersonID: other.PersonID, Revision: face.Revision})
	require.ErrorIs(t, s.PersonPhotoPreviewSource(ctx, asset.ID, source.CurrentVersionID, person.PersonID), corestore.ErrNotFound)
	require.NoError(t, s.PersonPhotoPreviewSource(ctx, asset.ID, source.CurrentVersionID, other.PersonID))
	storetest.MustDecideFace(t, s, source.CurrentVersionID, photostore.PhotoFaceDecisionRequest{Action: "retract", FaceID: face.FaceID, Revision: face.Revision + 1})
	require.ErrorIs(t, s.PersonPhotoPreviewSource(ctx, asset.ID, source.CurrentVersionID, other.PersonID), corestore.ErrNotFound)
	storetest.MustDecideFace(t, s, source.CurrentVersionID, photostore.PhotoFaceDecisionRequest{Action: "name", FaceID: face.FaceID, PersonID: person.PersonID, Revision: face.Revision + 2})
	require.NoError(t, s.PersonPhotoPreviewSource(ctx, asset.ID, source.CurrentVersionID, person.PersonID))
	recipe, err := document.BuiltInVisualPreviewRecipe("grid")
	require.NoError(t, err)
	generation, err := s.PublishVisualPreviewGeneration(ctx, source.CurrentVersionID, storetest.ReadyVisualPreviewWithRecipe(t, source.BlobHash, storetest.FakeHash("e5"), 9, recipe), &corestore.BlobPhysical{Encoding: corestore.LooseEncodingRaw, StoredBytes: 9})
	require.NoError(t, err)
	for _, change := range []string{"excluded", "trashed"} {
		asset = storetest.MustAsset(t, s, asset.ID)
		if change == "excluded" {
			_, err = s.SetPhotoAssetExcluded(ctx, asset.ID, asset.Revision, true)
		} else {
			_, _, err = s.Trash(ctx, source.ID, corestore.UnconditionalRev)
		}
		require.NoError(t, err)
		require.ErrorIs(t, s.PersonPhotoPreviewSource(ctx, asset.ID, source.CurrentVersionID, person.PersonID), corestore.ErrNotFound, change)
		_, err = s.PhotoVisualPreviewByGeneration(ctx, asset.ID, generation.GenerationID, person.PersonID, "")
		require.ErrorIs(t, err, corestore.ErrNotFound, change)
		if change == "excluded" {
			asset = storetest.MustAsset(t, s, asset.ID)
			_, err = s.SetPhotoAssetExcluded(ctx, asset.ID, asset.Revision, false)
		} else {
			_, _, err = s.Restore(ctx, source.ID, corestore.UnconditionalRev)
		}
		require.NoError(t, err)
		require.NoError(t, s.PersonPhotoPreviewSource(ctx, asset.ID, source.CurrentVersionID, person.PersonID))
		_, err = s.PhotoVisualPreviewByGeneration(ctx, asset.ID, generation.GenerationID, person.PersonID, "")
		require.NoError(t, err)
	}
	source = storetest.MustNode(t, s, source.ID)
	storetest.MustReplace(t, s, source.ID, source.Revision, storetest.FakeHash("stale-preview"), 4, "image/jpeg")
	require.ErrorIs(t, s.PersonPhotoPreviewSource(ctx, asset.ID, source.CurrentVersionID, person.PersonID), corestore.ErrNotFound)
}

func checkWholePhotoMarkCreatesPersonAtomically(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	node := storetest.BrowsePhotoNode(t, s, "portrait.jpg", storetest.FakeHash("a1"), "image/jpeg")
	personID := uuid.NewString()
	mark := storetest.MustMarkPerson(t, s, node.CurrentVersionID, personID, "Grace")
	repeated := storetest.MustMarkPerson(t, s, node.CurrentVersionID, personID, "Grace")
	require.Equal(t, mark, repeated)
	var namedPeople int
	require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM persons WHERE display_name='Grace'`).Scan(&namedPeople))
	require.Equal(t, 1, namedPeople)
	faces, assertions, people, err := storetest.PhotoFacePersonNames(ctx, s, node.CurrentVersionID)
	require.NoError(t, err)
	require.Empty(t, faces)
	require.Equal(t, []photostore.PersonDocumentAssertion{mark}, assertions)
	require.True(t, mark.PhotoMark)
	require.Equal(t, "assert", mark.Action)
	require.Equal(t, []photostore.PhotoFacePerson{{PersonID: mark.PersonID, DisplayName: "Grace", State: "curated"}}, people)

	for _, invalid := range []struct {
		personID, name string
		want           error
	}{
		{personID, "Ada", processingstore.ErrInvalidPhotoFace},
		{"", "", processingstore.ErrInvalidPhotoFace},
		{uuid.NewString(), " ", processingstore.ErrInvalidPhotoFace},
		{uuid.NewString(), strings.Repeat("a", 201), processingstore.ErrInvalidPhotoFace},
		{uuid.NewString(), strings.Repeat("雪", 67), processingstore.ErrInvalidPhotoFace},
		{"", "Grace", processingstore.ErrInvalidPhotoFace},
		{uuid.NewString(), "", corestore.ErrNotFound},
	} {
		_, err := s.MarkPersonInPhoto(ctx, node.CurrentVersionID, invalid.personID, invalid.name)
		require.ErrorIs(t, err, invalid.want)
	}

	storetest.SeedFaceAssertionSlots(t, s, node.CurrentVersionID, document.MaxPhotoRecordsPerVersion-1)
	_, err = s.MarkPersonInPhoto(ctx, node.CurrentVersionID, uuid.NewString(), "Refused name")
	require.ErrorIs(t, err, photostore.ErrPhotoFaceLimit)
	var count int
	require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM persons WHERE display_name='Refused name'`).Scan(&count))
	require.Zero(t, count)
	_, assertions = storetest.MustFacesOf(t, s, node.CurrentVersionID)
	require.Len(t, assertions, document.MaxPhotoRecordsPerVersion)
}

func checkPhotoFaceManualNamesAndBoxValidation(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	node := storetest.BrowsePhotoNode(t, s, "portrait.jpg", storetest.FakeHash("a1"), "image/jpeg")
	person := storetest.MustPerson(t, s, "Ada", "operator")
	box := document.FaceBox{X: 0.1, Y: 0.2, Width: 0.3, Height: 0.4}
	named := storetest.MustPhotoFace(t, s, node.CurrentVersionID, uuid.New().String(), box, person.PersonID)
	require.NotEmpty(t, named.AssertionID)
	faces, _ := storetest.MustFacesOf(t, s, node.CurrentVersionID)
	require.Equal(t, named, faces[0])
	assertions := storetest.MustAssertions(t, s, node.CurrentVersionID)
	require.Len(t, assertions, 1)
	require.Equal(t, "depicted", assertions[0].Role)
	marked := storetest.MustMarkPerson(t, s, node.CurrentVersionID, person.PersonID, "")
	require.Equal(t, named.AssertionID, marked.AssertionID)
	second := storetest.MustPhotoFace(t, s, node.CurrentVersionID, uuid.New().String(), box, person.PersonID)
	require.Equal(t, named.AssertionID, second.AssertionID)
	faces, _ = storetest.MustFacesOf(t, s, node.CurrentVersionID)
	require.Len(t, faces, 2)
	_, _, err := s.CreatePhotoFace(ctx, node.CurrentVersionID, uuid.New().String(), document.FaceBox{}, person.PersonID)
	require.ErrorIs(t, err, processingstore.ErrInvalidPhotoFace)
	t.Run("returns names for curated and retired people", func(t *testing.T) {
		_, _, people, err := storetest.PhotoFacePersonNames(ctx, s, node.CurrentVersionID)
		require.NoError(t, err)
		require.Equal(t, []photostore.PhotoFacePerson{{PersonID: person.PersonID, DisplayName: "Ada", State: "curated"}}, people)
		mustRetirePerson(t, s, person.PersonID, person.Revision)
		_, _, people, err = storetest.PhotoFacePersonNames(ctx, s, node.CurrentVersionID)
		require.NoError(t, err)
		require.Equal(t, []photostore.PhotoFacePerson{{PersonID: person.PersonID, DisplayName: "Ada", State: "retired"}}, people)
	})
	storetest.CheckRetentionMetadata(t, s)
}

func checkPhotoFaceEarlierPeopleOnPairedFiles(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	run := storetest.MustIngestRun(t, s, "photo-import", t.TempDir())
	root := filepath.Join(t.TempDir(), "cam")
	raw := storetest.PhotoImportTestMember(filepath.Join(root, "IMG_0001.ARW"), photostore.PhotoRoleRAW, storetest.FakeHash("raw-v1"), "image/x-sony-arw")
	jpeg := storetest.PhotoImportTestMember(filepath.Join(root, "IMG_0001.JPG"), photostore.PhotoRoleImage, storetest.FakeHash("jpg"), "image/jpeg")
	// The RAW joins a JPEG that is already marked.
	alone := storetest.MustIngestGroup(t, s, run, storetest.PhotoImportTestGroup(jpeg)).Nodes[0]
	eve := storetest.MustPerson(t, s, "Eve", "operator")
	storetest.MustMarkPerson(t, s, alone.CurrentVersionID, eve.PersonID, "")
	first := storetest.MustIngestGroup(t, s, run, storetest.PhotoImportTestGroup(raw, jpeg))
	rawNode, shown := first.Nodes[0], first.Nodes[1].CurrentVersionID
	faces, _, _, joined, err := s.PhotoFacePeople(t.Context(), rawNode.CurrentVersionID)
	require.NoError(t, err)
	require.Empty(t, faces)
	require.Equal(t, []photostore.PhotoFacePerson{{PersonID: eve.PersonID, DisplayName: "Eve", State: "curated", CreatedAt: eve.CreatedAt}}, joined)
	mustRetirePerson(t, s, eve.PersonID, eve.Revision)
	ada := storetest.MustPerson(t, s, "Ada", "operator")
	grace := storetest.MustPerson(t, s, "Grace", "operator")
	storetest.MustMarkPerson(t, s, rawNode.CurrentVersionID, ada.PersonID, "")
	storetest.MustPhotoFace(t, s, rawNode.CurrentVersionID, uuid.NewString(), document.FaceBox{Width: 0.2, Height: 0.2}, grace.PersonID)
	offeredAda := photostore.PhotoFacePerson{PersonID: ada.PersonID, DisplayName: "Ada", State: "curated", CreatedAt: ada.CreatedAt}
	offeredGrace := photostore.PhotoFacePerson{PersonID: grace.PersonID, DisplayName: "Grace", State: "curated", CreatedAt: grace.CreatedAt}
	earlier := func() []photostore.PhotoFacePerson {
		faces, _, _, people, err := s.PhotoFacePeople(t.Context(), shown)
		require.NoError(t, err)
		require.Empty(t, faces)
		return people
	}
	require.Equal(t, []photostore.PhotoFacePerson{offeredAda, offeredGrace}, earlier())

	// Every later import brings edits of the same exposure.
	reimport := func() photostore.PhotoImportResult {
		var hashes []string
		for _, name := range []string{"raw-v1", "raw-v2", "raw-v3", "raw-v4", "raw-v5", "jpg", "jpg-v2", "jpg-v3"} {
			hashes = append(hashes, storetest.FakeHash(name))
		}
		return storetest.MustIngestGroup(t, s, run, storetest.SameCapture(storetest.PhotoImportTestGroup(raw, jpeg), hashes...))
	}
	raw.BlobHash = storetest.FakeHash("raw-v2")
	edited := reimport()
	require.Equal(t, rawNode.ID, edited.Nodes[0].ID)
	require.Equal(t, []photostore.PhotoFacePerson{offeredAda, offeredGrace}, earlier())

	storetest.MustMarkPerson(t, s, shown, grace.PersonID, "")
	require.Equal(t, []photostore.PhotoFacePerson{offeredAda}, earlier())

	current := edited.Nodes[0].CurrentVersionID
	marked := storetest.MustMarkPerson(t, s, current, ada.PersonID, "")
	require.Equal(t, []photostore.PhotoFacePerson{offeredAda}, earlier())
	storetest.MustDecideFace(t, s, current, photostore.PhotoFaceDecisionRequest{AssertionID: marked.AssertionID, Action: "retract", Revision: marked.Revision})
	require.Empty(t, earlier())

	// Lin, marked on the RAW, is added on the JPEG from the offer and cleared there, so
	// the RAW mark is offered again once the JPEG is replaced.
	lin := storetest.MustPerson(t, s, "Lin", "operator")
	offeredLin := photostore.PhotoFacePerson{PersonID: lin.PersonID, DisplayName: "Lin", State: "curated", CreatedAt: lin.CreatedAt}
	storetest.MustMarkPerson(t, s, current, lin.PersonID, "")
	raw.BlobHash = storetest.FakeHash("raw-v3")
	edited = reimport()
	require.Equal(t, []photostore.PhotoFacePerson{offeredLin}, earlier())
	marked = storetest.MustMarkPerson(t, s, shown, lin.PersonID, "")
	storetest.MustDecideFace(t, s, shown, photostore.PhotoFaceDecisionRequest{AssertionID: marked.AssertionID, Action: "retract", Revision: marked.Revision})
	superseded := shown
	jpeg.BlobHash = storetest.FakeHash("jpg-v2")
	shown = reimport().Nodes[1].CurrentVersionID
	require.Equal(t, []photostore.PhotoFacePerson{offeredGrace, offeredLin}, earlier())

	// A person cleared on both files and marked again on one is offered after both are replaced.
	maria := storetest.MustPerson(t, s, "Maria", "operator")
	noa := storetest.MustPerson(t, s, "Noa", "operator")
	offeredMaria := photostore.PhotoFacePerson{PersonID: maria.PersonID, DisplayName: "Maria", State: "curated", CreatedAt: maria.CreatedAt}
	offeredNoa := photostore.PhotoFacePerson{PersonID: noa.PersonID, DisplayName: "Noa", State: "curated", CreatedAt: noa.CreatedAt}
	current = edited.Nodes[0].CurrentVersionID
	for _, order := range []struct{ personID, first, second string }{{maria.PersonID, current, shown}, {noa.PersonID, shown, current}} {
		for _, versionID := range []string{order.first, order.second} {
			marked = storetest.MustMarkPerson(t, s, versionID, order.personID, "")
			storetest.MustDecideFace(t, s, versionID, photostore.PhotoFaceDecisionRequest{AssertionID: marked.AssertionID, Action: "retract", Revision: marked.Revision})
		}
		storetest.MustMarkPerson(t, s, order.first, order.personID, "")
	}
	raw.BlobHash, jpeg.BlobHash = storetest.FakeHash("raw-v4"), storetest.FakeHash("jpg-v3")
	shown = reimport().Nodes[1].CurrentVersionID
	require.Equal(t, []photostore.PhotoFacePerson{offeredGrace, offeredLin, offeredMaria, offeredNoa}, earlier())
	mustRetirePerson(t, s, grace.PersonID, grace.Revision)
	require.Equal(t, []photostore.PhotoFacePerson{offeredLin, offeredMaria, offeredNoa}, earlier())

	// A superseded version cannot take a mark, so it offers nobody.
	mia := storetest.MustPerson(t, s, "Mia", "operator")
	raw.BlobHash = storetest.FakeHash("raw-v5")
	storetest.MustMarkPerson(t, s, storetest.MustNode(t, s, rawNode.ID).CurrentVersionID, mia.PersonID, "")
	reimport()
	shown = superseded
	require.Empty(t, earlier())
}

func checkPhotoFaceMergeRetargetsDuplicateAssertions(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)

	node := storetest.BrowsePhotoNode(t, s, "portrait.jpg", storetest.FakeHash("a1"), "image/jpeg")
	ada := storetest.MustPerson(t, s, "Ada", "operator")
	duplicate := storetest.MustPerson(t, s, "Ada duplicate", "operator")
	first := storetest.MustPhotoFace(t, s, node.CurrentVersionID, uuid.New().String(), document.FaceBox{Width: 0.2, Height: 0.2}, ada.PersonID)
	second := storetest.MustPhotoFace(t, s, node.CurrentVersionID, uuid.New().String(), document.FaceBox{X: 0.5, Width: 0.2, Height: 0.2}, duplicate.PersonID)
	require.NotEqual(t, first.AssertionID, second.AssertionID)
	operation := uuid.NewString()
	mustMergePersons(t, s, ada.PersonID, duplicate.PersonID, operation, 1, 1)
	faces, assertions := storetest.MustFacesOf(t, s, node.CurrentVersionID)
	require.Len(t, faces, 2)
	for _, face := range faces {
		require.Equal(t, first.AssertionID, face.AssertionID)
	}
	require.Len(t, assertions, 1)
	require.Equal(t, ada.PersonID, assertions[0].PersonID)
	storetest.CheckRetentionMetadata(t, s)
}

func checkPhotoFaceReplaysNamedFaceAfterPersonRetires(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	node := storetest.BrowsePhotoNode(t, s, "portrait.jpg", storetest.FakeHash("a1"), "image/jpeg")
	person := storetest.MustPerson(t, s, "Ada", "operator")
	box := document.FaceBox{Width: 0.2, Height: 0.2}
	faceID := uuid.New().String()
	face, assertion, err := s.CreatePhotoFace(ctx, node.CurrentVersionID, faceID, box, person.PersonID)
	require.NoError(t, err)
	mustRetirePerson(t, s, person.PersonID, person.Revision)
	replayed, saved, err := s.CreatePhotoFace(ctx, node.CurrentVersionID, faceID, box, person.PersonID)
	require.NoError(t, err)
	require.Equal(t, face, replayed)
	require.Equal(t, assertion, saved)
	_, _, err = s.CreatePhotoFace(ctx, node.CurrentVersionID, uuid.New().String(), box, person.PersonID)
	require.ErrorIs(t, err, corestore.ErrNotFound)
}

func checkPhotoFaceReplaysMergedPersonAfterSurvivorRetires(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	node := storetest.BrowsePhotoNode(t, s, "portrait.jpg", storetest.FakeHash("a1"), "image/jpeg")
	absorbed := storetest.MustPerson(t, s, "Ada", "operator")
	middle := storetest.MustPerson(t, s, "Ada middle", "operator")
	survivor := storetest.MustPerson(t, s, "Ada survivor", "operator")
	stranger := storetest.MustPerson(t, s, "Grace", "operator")
	box := document.FaceBox{Width: 0.2, Height: 0.2}
	faceID := uuid.New().String()
	face := storetest.MustPhotoFace(t, s, node.CurrentVersionID, faceID, box, absorbed.PersonID)
	for _, merge := range []struct {
		survivorID, absorbedID string
		absorbedRevision       int64
	}{{middle.PersonID, absorbed.PersonID, 1}, {survivor.PersonID, middle.PersonID, 2}} {
		operation := uuid.NewString()
		mustMergePersons(t, s, merge.survivorID, merge.absorbedID, operation, 1, merge.absorbedRevision)
	}
	current := storetest.MustPersonByID(t, s, survivor.PersonID)
	mustRetirePerson(t, s, survivor.PersonID, current.Revision)
	replayed, saved, err := s.CreatePhotoFace(ctx, node.CurrentVersionID, faceID, box, absorbed.PersonID)
	require.NoError(t, err)
	require.Equal(t, face.FaceID, replayed.FaceID)
	require.Equal(t, survivor.PersonID, saved.PersonID)
	_, _, err = s.CreatePhotoFace(ctx, node.CurrentVersionID, faceID, box, stranger.PersonID)
	require.ErrorIs(t, err, corestore.ErrExists)
	_, err = s.MarkPersonInPhoto(ctx, node.CurrentVersionID, absorbed.PersonID, "")
	require.ErrorIs(t, err, corestore.ErrNotFound)
}

func checkPhotoFaceHiddenReadsAndWrites(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	node := storetest.BrowsePhotoNode(t, s, "portrait.jpg", storetest.FakeHash("a1"), "image/jpeg")
	person := storetest.MustPerson(t, s, "Ada", "operator")
	face := storetest.MustPhotoFace(t, s, node.CurrentVersionID, uuid.New().String(), document.FaceBox{Width: 0.2, Height: 0.2}, "")
	asset := storetest.MustAssetOf(t, s, node.ID)
	require.NoError(t, s.SetupPhotoHidden(ctx, "synthetic-passcode"))
	storetest.MustHideAsset(t, s, asset.ID, asset.Revision, true)
	faces, _, _, err := storetest.PhotoFacePersonNames(ctx, s, node.CurrentVersionID)
	require.ErrorIs(t, err, photostore.ErrHiddenLocked)
	require.Empty(t, faces)
	_, _, err = s.CreatePhotoFace(ctx, node.CurrentVersionID, uuid.New().String(), document.FaceBox{Width: 0.2, Height: 0.2}, "")
	require.ErrorIs(t, err, photostore.ErrHiddenLocked)
	_, _, err = s.CreatePhotoFace(ctx, node.CurrentVersionID, face.FaceID, face.Box, "")
	require.ErrorIs(t, err, photostore.ErrHiddenLocked)
	_, err = s.MarkPersonInPhoto(ctx, node.CurrentVersionID, person.PersonID, "")
	require.ErrorIs(t, err, photostore.ErrHiddenLocked)
	unlocked := storetest.UnlockedContext(ctx, t, s, "synthetic-passcode")
	faces, _, _, err = storetest.PhotoFacePersonNames(unlocked, s, node.CurrentVersionID)
	require.NoError(t, err)
	require.Equal(t, []processingstore.PhotoFace{face}, faces)
	require.NoError(t, s.LockPhotoHidden(ctx))
	faces, _, _, err = storetest.PhotoFacePersonNames(unlocked, s, node.CurrentVersionID)
	require.ErrorIs(t, err, photostore.ErrHiddenLocked)
	require.Empty(t, faces)
}

func checkPhotoFaceAuditWritesFailClosed(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	node := storetest.BrowsePhotoNode(t, s, "portrait.jpg", storetest.FakeHash("a1"), "image/jpeg")
	person := storetest.MustPerson(t, s, "Ada", "operator")
	storetest.MustPhotoFace(t, s, node.CurrentVersionID, uuid.New().String(), document.FaceBox{Width: 0.2, Height: 0.2}, "")
	storetest.SeedInitialAuditAuthority(t, s, s.RootID())
	_, _, err := s.CreatePhotoFace(ctx, node.CurrentVersionID, uuid.New().String(), document.FaceBox{Width: 0.2, Height: 0.2}, person.PersonID)
	require.ErrorIs(t, err, corestore.ErrAuditMutationUnsupported)
	_, err = s.MarkPersonInPhoto(ctx, node.CurrentVersionID, person.PersonID, "")
	require.ErrorIs(t, err, corestore.ErrAuditMutationUnsupported)
	var count int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM photo_faces`).Scan(&count))
	require.Equal(t, 1, count)
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM person_document_assertions`).Scan(&count))
	require.Zero(t, count)
}

func checkPhotoFaceBoxStaysStoredWhenPhotoRotationChanges(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	node := storetest.BrowsePhotoNode(t, s, "portrait.jpg", storetest.FakeHash("a1"), "image/jpeg")
	box := document.FaceBox{X: 0.1, Y: 0.2, Width: 0.3, Height: 0.4}
	face := storetest.MustPhotoFace(t, s, node.CurrentVersionID, uuid.New().String(), box, "")
	asset := storetest.MustAssetOf(t, s, node.ID)
	rotation := 90
	_, err := storetest.EditPhotoAuthored(ctx, s, []photostore.PhotoAuthoredTarget{{
		FileID: asset.Files[0].ID, Revision: asset.Files[0].Revision, Patch: vaultrecord.PhotoAuthoredPatch{Rotation: &rotation},
	}})
	require.NoError(t, err)
	asset = storetest.MustAssetOf(t, s, node.ID)
	require.Equal(t, 90, asset.Files[0].Rotation)

	faces, _ := storetest.MustFacesOf(t, s, node.CurrentVersionID)
	require.Equal(t, face.Box, faces[0].Box)
}

func checkPhotoFaceObservationTargetEligibility(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	for _, change := range []string{"trashed raw", "sidecar", "replaced image", "replaced raw", "excluded"} {
		t.Run(change, func(t *testing.T) {
			t.Parallel()
			s := newStore(t)
			ctx := t.Context()
			asset, nodes := storetest.PhotoTrashFixture(t, s)
			imageFile := storetest.FileByRole(asset.Files, photostore.PhotoRoleImage)
			asset = storetest.MustSetDisplay(t, s, asset.ID, asset.Revision, &imageFile.ID)
			person := storetest.MustPerson(t, s, "Ada", "operator")
			box := document.FaceBox{Width: 0.2, Height: 0.2}
			storetest.MustPhotoFace(t, s, nodes[0].CurrentVersionID, uuid.New().String(), box, "")
			target := nodes[0]
			var err error
			switch change {
			case "trashed raw":
				_, _, err = s.Trash(ctx, *target.ParentID, corestore.UnconditionalRev)
			case "sidecar":
				target = nodes[2]
			case "replaced image", "replaced raw":
				if change == "replaced image" {
					target = nodes[1]
				}
				target, _, err = s.ReplaceContent(ctx, target.ID, target.Revision, storetest.FakeHash("d4"), 4, "text/plain")
			case "excluded":
				_, err = s.SetPhotoAssetExcluded(ctx, asset.ID, asset.Revision, true)
			}
			require.NoError(t, err)
			unavailable, _, _, err := storetest.PhotoFacePersonNames(ctx, s, target.CurrentVersionID)
			require.ErrorIs(t, err, corestore.ErrNotFound)
			require.Empty(t, unavailable)
			_, _, err = s.CreatePhotoFace(ctx, target.CurrentVersionID, uuid.New().String(), box, person.PersonID)
			require.ErrorIs(t, err, corestore.ErrNotFound)
			_, err = s.MarkPersonInPhoto(ctx, target.CurrentVersionID, person.PersonID, "")
			require.ErrorIs(t, err, corestore.ErrNotFound)
			_, err = s.AssertDocumentPerson(ctx, photostore.PersonDocumentAssertion{ContentVersionID: target.CurrentVersionID, PersonID: person.PersonID, Role: "depicted", Action: "assert", Revision: 1})
			require.ErrorIs(t, err, corestore.ErrNotFound)
		})
	}
}

func checkPhotoFaceReadIncludesSuppressedReference(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	node := storetest.BrowsePhotoNode(t, s, "portrait.jpg", storetest.FakeHash("a1"), "image/jpeg")
	person := storetest.MustPerson(t, s, "Ada", "operator")
	face, assertion, err := s.CreatePhotoFace(ctx, node.CurrentVersionID, uuid.New().String(), document.FaceBox{Width: 0.2, Height: 0.2}, person.PersonID)
	require.NoError(t, err)
	assertion.Action = "suppress"
	suppressed := storetest.MustAssertPerson(t, s, *assertion)
	faces, assertions := storetest.MustFacesOf(t, s, node.CurrentVersionID)
	face.Revision++
	require.Equal(t, []processingstore.PhotoFace{face}, faces)
	require.Equal(t, []photostore.PersonDocumentAssertion{suppressed}, assertions)
}

func checkPhotoFaceGenericDepictedAuthorization(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	node := storetest.BrowsePhotoNode(t, s, "portrait.jpg", storetest.FakeHash("a1"), "image/jpeg")
	person := storetest.MustPerson(t, s, "Ada", "operator")
	assertion := storetest.MustMarkPerson(t, s, node.CurrentVersionID, person.PersonID, "")
	asset := storetest.MustAssetOf(t, s, node.ID)
	require.NoError(t, s.SetupPhotoHidden(ctx, "synthetic-passcode"))
	storetest.MustHideAsset(t, s, asset.ID, asset.Revision, true)
	assertion.Action = "suppress"
	_, err := s.AssertDocumentPerson(ctx, assertion)
	require.ErrorIs(t, err, photostore.ErrHiddenLocked)
	other := storetest.MustPerson(t, s, "Grace", "operator")
	create := photostore.PersonDocumentAssertion{ContentVersionID: node.CurrentVersionID, PersonID: other.PersonID, Role: "depicted", Action: "assert", Revision: 1}
	_, err = s.AssertDocumentPerson(ctx, create)
	require.ErrorIs(t, err, photostore.ErrHiddenLocked)
	create.Role = "author"
	storetest.MustAssertPerson(t, s, create)
	_, err = s.AssertDocumentPerson(storetest.UnlockedContext(ctx, t, s, "synthetic-passcode"), assertion)
	require.NoError(t, err)
}

func checkPeoplePhotoSummary(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	person := storetest.MustPerson(t, s, "Ada", "operator")
	storetest.MustPerson(t, s, "A Contact", "operator")
	hiddenOnly := storetest.MustPerson(t, s, "Hidden only", "operator")
	var nodes []corestore.Node
	var assets []photostore.PhotoAsset
	var faces []processingstore.PhotoFace
	for i := range 3 {
		node := storetest.BrowsePhotoNode(t, s, fmt.Sprintf("summary-%d.jpg", i), storetest.FakeHash(fmt.Sprintf("%02x", i+30)), "image/jpeg")
		storetest.BrowsePhotoMetadata(t, s, node, fmt.Sprintf("summary-%d", i), storetest.EXIFCapture(fmt.Sprintf("2026-01-%02dT12:00:00Z", i+1)))
		asset := storetest.MustAssetOf(t, s, node.ID)
		size := .4 - float64(i)*.1
		face := storetest.MustPhotoFace(t, s, node.CurrentVersionID, uuid.NewString(), document.FaceBox{X: .1, Y: .1, Width: size, Height: size}, person.PersonID)
		nodes = append(nodes, node)
		assets = append(assets, asset)
		faces = append(faces, face)
	}
	// Repeated faces and whole-photo evidence count the asset once.
	storetest.MustPhotoFace(t, s, nodes[0].CurrentVersionID, uuid.NewString(), document.FaceBox{Width: .1, Height: .1}, person.PersonID)
	storetest.MustMarkPerson(t, s, nodes[0].CurrentVersionID, person.PersonID, "")
	options := peoplestore.PeopleSearchOptions{PhotoSummary: true, GridRecipe: "grid"}
	// The older, larger face wins over newer background faces.
	rows, _, err := s.PeopleByDisplayName(ctx, "Ada", "", "", 100, true, options)
	require.NoError(t, err)
	require.Equal(t, nodes[0].CurrentVersionID, rows[0].PhotoSummary.Face.ContentVersionID)
	// A ready preview wins even when its face is smaller.
	generation, err := s.PublishVisualPreviewGeneration(ctx, nodes[1].CurrentVersionID, storetest.ReadyVisualPreviewWithRecipe(t, nodes[1].BlobHash, storetest.FakeHash("b1"), 9, storetest.VisualPreviewRecipe()), &corestore.BlobPhysical{Encoding: corestore.LooseEncodingRaw, StoredBytes: 9})
	require.NoError(t, err)
	options.GridRecipe = generation.RecipeFingerprint
	rows, _, err = s.PeopleByDisplayName(ctx, "Ada", "", "", 100, true, options)
	require.NoError(t, err)
	require.Equal(t, nodes[1].CurrentVersionID, rows[0].PhotoSummary.Face.ContentVersionID)
	p := storetest.MustPersonByID(t, s, person.PersonID)
	storetest.MustDecideFace(t, s, nodes[0].CurrentVersionID, photostore.PhotoFaceDecisionRequest{Action: "key", Revision: 1, PersonID: p.PersonID, PersonRevision: p.Revision, FaceID: faces[0].FaceID})
	require.NoError(t, s.SetupPhotoHidden(ctx, "synthetic-passcode"))
	storetest.MustHideAsset(t, s, assets[2].ID, assets[2].Revision, true)
	unlocked := storetest.UnlockedContext(ctx, t, s, "synthetic-passcode")
	_, err = s.MarkPersonInPhoto(unlocked, nodes[2].CurrentVersionID, hiddenOnly.PersonID, "")
	require.NoError(t, err)
	// Filter contacts before applying the page limit.
	page, _, err := s.PeopleByDisplayName(ctx, "", "", "", 1, true, options)
	require.NoError(t, err)
	require.Len(t, page, 1)
	require.Equal(t, person.PersonID, page[0].PersonID)
	rows, _, err = s.PeopleByDisplayName(unlocked, "", "", "", 100, true, options)
	require.NoError(t, err)
	// A person without photo evidence gets no card.
	require.Len(t, rows, 2)
	require.Equal(t, int64(2), rows[0].PhotoSummary.LibraryCount)
	require.Equal(t, int64(1), *rows[0].PhotoSummary.HiddenCount)
	require.Equal(t, hiddenOnly.PersonID, rows[1].PersonID)
	require.Equal(t, int64(1), *rows[1].PhotoSummary.HiddenCount)
	require.Equal(t, nodes[0].CurrentVersionID, rows[0].PhotoSummary.Face.ContentVersionID)
	rows, _, err = s.PeopleByDisplayName(ctx, "", "", "", 100, true, options)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Nil(t, rows[0].PhotoSummary.HiddenCount)
	// Hiding the selected face makes the remaining readable face the card source.
	_, err = s.SetPhotoAssetHidden(unlocked, assets[0].ID, assets[0].Revision, true)
	require.NoError(t, err)
	rows, _, err = s.PeopleByDisplayName(ctx, "Ada", "", "", 100, true, options)
	require.NoError(t, err)
	require.Equal(t, nodes[1].CurrentVersionID, rows[0].PhotoSummary.Face.ContentVersionID)
	// Unlocking restores the Hidden key face.
	rows, _, err = s.PeopleByDisplayName(unlocked, "Ada", "", "", 100, true, options)
	require.NoError(t, err)
	require.Equal(t, nodes[0].CurrentVersionID, rows[0].PhotoSummary.Face.ContentVersionID)
	require.True(t, rows[0].PhotoSummary.FaceHidden)
	// A Hidden-only person gets a portrait while unlocked.
	_, _, err = s.CreatePhotoFace(unlocked, nodes[2].CurrentVersionID, uuid.NewString(), document.FaceBox{X: .5, Y: .5, Width: .2, Height: .2}, hiddenOnly.PersonID)
	require.NoError(t, err)
	rows, _, err = s.PeopleByDisplayName(unlocked, "Hidden only", "", "", 100, true, options)
	require.NoError(t, err)
	require.Equal(t, nodes[2].CurrentVersionID, rows[0].PhotoSummary.Face.ContentVersionID)
	require.True(t, rows[0].PhotoSummary.FaceHidden)
	require.Equal(t, int64(1), *rows[0].PhotoSummary.HiddenCount)
	require.Zero(t, rows[0].PhotoSummary.LibraryCount)
	rows, _, err = s.PeopleByDisplayName(ctx, "Hidden only", "", "", 100, true, options)
	require.NoError(t, err)
	require.Empty(t, rows)
}

func checkPeoplePhotoSummaryEligibilityAcrossVisibilityAndOrder(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	person := storetest.MustPerson(t, s, "Ada", "operator")
	storetest.MustPerson(t, s, "ada", "operator")
	node := storetest.BrowsePhotoNode(t, s, "ada.jpg", storetest.FakeHash("ada-photo"), "image/jpeg")
	storetest.MustMarkPerson(t, s, node.CurrentVersionID, person.PersonID, "")
	faceOnly := storetest.MustPerson(t, s, "Ada", "operator")
	storetest.MustPhotoFace(t, s, node.CurrentVersionID, uuid.NewString(), document.FaceBox{Width: .2, Height: .2}, faceOnly.PersonID)
	hiddenOnly := storetest.MustPerson(t, s, "Ada", "operator")
	hidden := storetest.BrowsePhotoNode(t, s, "ada-hidden.jpg", storetest.FakeHash("ada-hidden"), "image/jpeg")
	storetest.MustMarkPerson(t, s, hidden.CurrentVersionID, hiddenOnly.PersonID, "")
	asset := storetest.MustAssetOf(t, s, hidden.ID)
	require.NoError(t, s.SetupPhotoHidden(ctx, "synthetic-passcode"))
	storetest.MustHideAsset(t, s, asset.ID, asset.Revision, true)
	token, _, err := s.UnlockPhotoHidden(ctx, "synthetic-passcode")
	require.NoError(t, err)
	for _, hiddenToken := range []string{"", token} {
		want := []string{person.PersonID, faceOnly.PersonID}
		if hiddenToken != "" {
			want = append(want, hiddenOnly.PersonID)
		}
		slices.Sort(want)
		for _, recent := range []bool{false, true} {
			for _, prefix := range []string{"", "ada"} {
				rows, _, err := s.PeopleByDisplayName(photostore.WithPhotoHiddenToken(ctx, hiddenToken), prefix, "", "", 24, true, peoplestore.PeopleSearchOptions{PhotoSummary: true, RecentFirst: recent})
				require.NoError(t, err)
				var ids []string
				for _, row := range rows {
					ids = append(ids, row.PersonID)
				}
				require.Equal(t, want, ids)
			}
		}
	}
}

func checkPeoplePhotoSummaryPairedSources(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	asset, nodes := storetest.PhotoTrashFixture(t, s)
	imageFile := storetest.FileByRole(asset.Files, photostore.PhotoRoleImage)
	storetest.MustSetDisplay(t, s, asset.ID, asset.Revision, &imageFile.ID)
	person := storetest.MustPerson(t, s, "Ada", "operator")
	for _, node := range nodes[:2] {
		storetest.MustPhotoFace(t, s, node.CurrentVersionID, uuid.NewString(), document.FaceBox{Width: .2, Height: .2}, person.PersonID)
	}
	options := peoplestore.PeopleSearchOptions{PhotoSummary: true, GridRecipe: "grid"}
	rows, _, err := s.PeopleByDisplayName(ctx, "Ada", "", "", 100, true, options)
	require.NoError(t, err)
	require.Equal(t, int64(1), rows[0].PhotoSummary.LibraryCount)
	// Once the RAW changes, its old face no longer supplies the crop.
	storetest.MustReplace(t, s, nodes[0].ID, nodes[0].Revision, storetest.FakeHash("d4"), 4, "image/x-canon-cr2")
	rows, _, err = s.PeopleByDisplayName(ctx, "Ada", "", "", 100, true, options)
	require.NoError(t, err)
	require.Equal(t, int64(1), rows[0].PhotoSummary.LibraryCount)
	require.Equal(t, nodes[1].CurrentVersionID, rows[0].PhotoSummary.Face.ContentVersionID)
}

func checkPeoplePhotoSummarySharedPhotos(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	ada := storetest.MustPerson(t, s, "Ada", "operator")
	bob := storetest.MustPerson(t, s, "Bob", "operator")
	// Ada's faces are on the left and Bob's on the right.
	left := map[string]float64{ada.PersonID: .1, bob.PersonID: .5}
	for i, people := range [][]photostore.Person{{ada, bob}, {ada, bob}, {bob}} {
		node := storetest.BrowsePhotoNode(t, s, fmt.Sprintf("shared-%d.jpg", i), storetest.FakeHash(fmt.Sprintf("%02x", i+60)), "image/jpeg")
		for _, person := range people {
			storetest.MustPhotoFace(t, s, node.CurrentVersionID, uuid.NewString(), document.FaceBox{X: left[person.PersonID], Y: .1, Width: .3, Height: .3}, person.PersonID)
		}
	}
	options := peoplestore.PeopleSearchOptions{PhotoSummary: true, GridRecipe: "grid"}
	page, _, err := s.PeopleByDisplayName(ctx, "", "", "", 24, true, options)
	require.NoError(t, err)
	require.Len(t, page, 2)
	// Photos shared by people on one page count for each of them.
	require.Equal(t, int64(2), page[0].PhotoSummary.LibraryCount)
	require.Equal(t, int64(3), page[1].PhotoSummary.LibraryCount)
	// The portrait is the person's own face, not another face in the same photo.
	require.InDelta(t, .1, page[0].PhotoSummary.Face.Box.X, 1e-9)
	require.InDelta(t, .5, page[1].PhotoSummary.Face.Box.X, 1e-9)
}

func checkMarkPersonInPhotoNamedRetryAfterMerge(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	node := storetest.BrowsePhotoNode(t, s, "portrait.jpg", storetest.FakeHash("a1"), "image/jpeg")
	id := uuid.NewString()
	storetest.MustMarkPerson(t, s, node.CurrentVersionID, id, "Ada duplicate")
	survivor := storetest.MustPerson(t, s, "Ada", "operator")
	mustMergePersons(t, s, survivor.PersonID, id, uuid.NewString(), 1, 1)
	storetest.CheckRetentionMetadata(t, s)
	_, err := s.MarkPersonInPhoto(ctx, node.CurrentVersionID, id, "Ada duplicate")
	require.ErrorIs(t, err, corestore.ErrNotFound)
	storetest.CheckRetentionMetadata(t, s)
	var count int
	require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM persons WHERE person_id=$1`, id).Scan(&count))
	require.Zero(t, count)
}
