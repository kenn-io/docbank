package store

import (
	"bytes"
	"encoding/json/v2"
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
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/vaultrecord"
)

func checkPersonFacePreviews(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	for _, mode := range []string{"dated", "tied", "projection"} {
		t.Run(mode, func(t *testing.T) {
			s := newStore(t)
			ctx := t.Context()
			person := mustPerson(t, s, "Ada", "operator")
			var nodes []corestore.Node
			var assets []photostore.PhotoAsset
			var faces []processingstore.PhotoFace
			for i := range 6 {
				node := browsePhotoNode(t, s, fmt.Sprintf("portrait-%d.jpg", i), fakeHash(fmt.Sprintf("%02x", i+1)), "image/jpeg")
				stamp := fmt.Sprintf("2026-01-%02dT12:00:00Z", i+1)
				if mode == "tied" && i < 4 {
					stamp = "2026-02-01T12:00:00Z"
				}
				browsePhotoMetadata(t, s, node, fmt.Sprintf("preview-%d", i), exifCapture(stamp))
				var face processingstore.PhotoFace
				var err error
				if mode == "projection" {
					_, err = s.MarkPersonInPhoto(ctx, node.CurrentVersionID, person.PersonID, "")
				} else {
					face, _, err = s.CreatePhotoFace(ctx, node.CurrentVersionID, uuid.NewString(), document.FaceBox{Width: 0.2, Height: 0.2}, person.PersonID)
				}
				require.NoError(t, err)
				asset := mustAssetOf(t, s, node.ID)
				nodes, assets, faces = append(nodes, node), append(assets, asset), append(faces, face)
			}
			if mode == "projection" {
				box := document.FaceBox{X: .1, Y: .2, Width: .4, Height: .4}
				mustPhotoFace(t, s, nodes[5].CurrentVersionID, uuid.NewString(), document.FaceBox{Width: .1, Height: .1}, person.PersonID)
				mustPhotoFace(t, s, nodes[5].CurrentVersionID, uuid.NewString(), box, person.PersonID)
				recipe := visualPreviewRecipe()
				recipe.MaxEdgePixels = 512
				generation, err := s.PublishVisualPreviewGeneration(ctx, nodes[5].CurrentVersionID, readyVisualPreviewWithRecipe(t, nodes[5].BlobHash, fakeHash("b1"), 9, recipe), &corestore.BlobPhysical{Encoding: corestore.LooseEncodingRaw, StoredBytes: 9})
				require.NoError(t, err)
				mustEditBatch(t, s, photostore.PhotoAuthoredBatch{Targets: preparedPhotoTargets(ctx, t, s, photostore.PhotoSetSelection{AssetIDs: []string{assets[5].ID}}), Patch: vaultrecord.PhotoAuthoredPatch{Rotation: new(90)}})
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
			mustDecideFace(t, s, nodes[3].CurrentVersionID, photostore.PhotoFaceDecisionRequest{Action: "dismiss", FaceID: faces[3].FaceID, Revision: 1})
			rows = read()
			require.Equal(t, []string{assets[5].ID, assets[4].ID, assets[2].ID}, []string{rows[0].AssetID, rows[1].AssetID, rows[2].AssetID})
			require.NoError(t, s.SetupPhotoHidden(ctx, "synthetic-passcode"))
			mustHideAsset(t, s, assets[2].ID, assets[2].Revision, true)
			rows = read()
			require.Equal(t, []string{assets[5].ID, assets[4].ID, assets[1].ID}, []string{rows[0].AssetID, rows[1].AssetID, rows[2].AssetID})
			_, err := s.PersonFacePreviews(ctx, person.PersonID, "grid-recipe", true)
			require.ErrorIs(t, err, photostore.ErrHiddenLocked)
			page, err := s.PersonFacePreviews(unlockedContext(ctx, t, s, "synthetic-passcode"), person.PersonID, "grid-recipe", true)
			require.NoError(t, err)
			require.Equal(t, []photostore.PersonFacePreview{{AssetID: assets[2].ID, ContentVersionID: nodes[2].CurrentVersionID, Box: &faces[2].Box}}, page.Items)
		})
	}
	t.Run("older boxed asset", func(t *testing.T) {
		s := newStore(t)
		ctx := t.Context()
		person := mustPerson(t, s, "Ada", "operator")
		box := document.FaceBox{X: .1, Y: .2, Width: .3, Height: .4}
		var previews []photostore.PersonFacePreview
		for i := range 4 {
			node := browsePhotoNode(t, s, fmt.Sprintf("portrait-%d.jpg", i), fakeHash(fmt.Sprintf("%02x", i+1)), "image/jpeg")
			browsePhotoMetadata(t, s, node, fmt.Sprintf("preview-%d", i), exifCapture(fmt.Sprintf("2026-01-%02dT12:00:00Z", i+1)))
			asset := mustAssetOf(t, s, node.ID)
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

func checkPersonFacePreviewsPreferAssignedSource(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	asset, members := photoTrashFixture(t, s)
	jpeg, _ := mustReplace(t, s, members[1].ID, members[1].Revision, fakeHash("b2"), 20, "image/jpeg")
	image := fileByRole(asset.Files, photostore.PhotoRoleImage)
	mustSetDisplay(t, s, asset.ID, asset.Revision, &image.ID)
	person := mustPerson(t, s, "Ada", "operator")
	mustMarkPerson(t, s, jpeg.CurrentVersionID, person.PersonID, "")
	page, err := s.PersonFacePreviews(ctx, person.PersonID, "grid-recipe", false)
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	require.Nil(t, page.Items[0].Box)
	source := members[0]
	box := document.FaceBox{Width: .2, Height: .2}
	mustPhotoFace(t, s, source.CurrentVersionID, uuid.NewString(), box, person.PersonID)
	page, err = s.PersonFacePreviews(ctx, person.PersonID, "grid-recipe", false)
	require.NoError(t, err)
	require.Equal(t, []photostore.PersonFacePreview{{AssetID: asset.ID, ContentVersionID: source.CurrentVersionID, Box: &box}}, page.Items)
}

func checkPersonPhotoPreviewSourceFollowsAssignment(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	asset, members := photoTrashFixture(t, s)
	source := members[0]
	person := mustPerson(t, s, "Ada", "operator")
	face := mustPhotoFace(t, s, source.CurrentVersionID, uuid.NewString(), document.FaceBox{Width: .2, Height: .2}, person.PersonID)
	require.NoError(t, s.PersonPhotoPreviewSource(ctx, asset.ID, source.CurrentVersionID, person.PersonID))
	other := mustPerson(t, s, "Grace", "operator")
	mustDecideFace(t, s, source.CurrentVersionID, photostore.PhotoFaceDecisionRequest{Action: "name", FaceID: face.FaceID, PersonID: other.PersonID, Revision: face.Revision})
	require.ErrorIs(t, s.PersonPhotoPreviewSource(ctx, asset.ID, source.CurrentVersionID, person.PersonID), corestore.ErrNotFound)
	require.NoError(t, s.PersonPhotoPreviewSource(ctx, asset.ID, source.CurrentVersionID, other.PersonID))
	mustDecideFace(t, s, source.CurrentVersionID, photostore.PhotoFaceDecisionRequest{Action: "retract", FaceID: face.FaceID, Revision: face.Revision + 1})
	require.ErrorIs(t, s.PersonPhotoPreviewSource(ctx, asset.ID, source.CurrentVersionID, other.PersonID), corestore.ErrNotFound)
	mustDecideFace(t, s, source.CurrentVersionID, photostore.PhotoFaceDecisionRequest{Action: "name", FaceID: face.FaceID, PersonID: person.PersonID, Revision: face.Revision + 2})
	require.NoError(t, s.PersonPhotoPreviewSource(ctx, asset.ID, source.CurrentVersionID, person.PersonID))
	recipe, err := document.BuiltInVisualPreviewRecipe("grid")
	require.NoError(t, err)
	generation, err := s.PublishVisualPreviewGeneration(ctx, source.CurrentVersionID, readyVisualPreviewWithRecipe(t, source.BlobHash, fakeHash("e5"), 9, recipe), &corestore.BlobPhysical{Encoding: corestore.LooseEncodingRaw, StoredBytes: 9})
	require.NoError(t, err)
	for _, change := range []string{"excluded", "trashed"} {
		asset = mustAsset(t, s, asset.ID)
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
			asset = mustAsset(t, s, asset.ID)
			_, err = s.SetPhotoAssetExcluded(ctx, asset.ID, asset.Revision, false)
		} else {
			_, _, err = s.Restore(ctx, source.ID, corestore.UnconditionalRev)
		}
		require.NoError(t, err)
		require.NoError(t, s.PersonPhotoPreviewSource(ctx, asset.ID, source.CurrentVersionID, person.PersonID))
		_, err = s.PhotoVisualPreviewByGeneration(ctx, asset.ID, generation.GenerationID, person.PersonID, "")
		require.NoError(t, err)
	}
	source = mustNode(t, s, source.ID)
	mustReplace(t, s, source.ID, source.Revision, fakeHash("stale-preview"), 4, "image/jpeg")
	require.ErrorIs(t, s.PersonPhotoPreviewSource(ctx, asset.ID, source.CurrentVersionID, person.PersonID), corestore.ErrNotFound)
}

func checkWholePhotoMarkCreatesPersonAtomically(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	node := browsePhotoNode(t, s, "portrait.jpg", fakeHash("a1"), "image/jpeg")
	personID := uuid.NewString()
	mark := mustMarkPerson(t, s, node.CurrentVersionID, personID, "Grace")
	repeated := mustMarkPerson(t, s, node.CurrentVersionID, personID, "Grace")
	require.Equal(t, mark, repeated)
	var namedPeople int
	require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM persons WHERE display_name='Grace'`).Scan(&namedPeople))
	require.Equal(t, 1, namedPeople)
	faces, assertions, people, err := s.PhotoFacePersonNames(ctx, node.CurrentVersionID)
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

	seedFaceAssertionSlots(t, s, node.CurrentVersionID, document.MaxPhotoRecordsPerVersion-1)
	_, err = s.MarkPersonInPhoto(ctx, node.CurrentVersionID, uuid.NewString(), "Refused name")
	require.ErrorIs(t, err, photostore.ErrPhotoFaceLimit)
	var count int
	require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM persons WHERE display_name='Refused name'`).Scan(&count))
	require.Zero(t, count)
	_, assertions = mustFacesOf(t, s, node.CurrentVersionID)
	require.Len(t, assertions, document.MaxPhotoRecordsPerVersion)
}

func checkPhotoFaceManualNamesAndBoxValidation(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	node := browsePhotoNode(t, s, "portrait.jpg", fakeHash("a1"), "image/jpeg")
	person := mustPerson(t, s, "Ada", "operator")
	box := document.FaceBox{X: 0.1, Y: 0.2, Width: 0.3, Height: 0.4}
	named := mustPhotoFace(t, s, node.CurrentVersionID, uuid.New().String(), box, person.PersonID)
	require.NotEmpty(t, named.AssertionID)
	faces, _ := mustFacesOf(t, s, node.CurrentVersionID)
	require.Equal(t, named, faces[0])
	assertions := mustAssertions(t, s, node.CurrentVersionID)
	require.Len(t, assertions, 1)
	require.Equal(t, "depicted", assertions[0].Role)
	marked := mustMarkPerson(t, s, node.CurrentVersionID, person.PersonID, "")
	require.Equal(t, named.AssertionID, marked.AssertionID)
	second := mustPhotoFace(t, s, node.CurrentVersionID, uuid.New().String(), box, person.PersonID)
	require.Equal(t, named.AssertionID, second.AssertionID)
	faces, _ = mustFacesOf(t, s, node.CurrentVersionID)
	require.Len(t, faces, 2)
	_, _, err := s.CreatePhotoFace(ctx, node.CurrentVersionID, uuid.New().String(), document.FaceBox{}, person.PersonID)
	require.ErrorIs(t, err, processingstore.ErrInvalidPhotoFace)
	t.Run("returns names for curated and retired people", func(t *testing.T) {
		_, _, people, err := s.PhotoFacePersonNames(ctx, node.CurrentVersionID)
		require.NoError(t, err)
		require.Equal(t, []photostore.PhotoFacePerson{{PersonID: person.PersonID, DisplayName: "Ada", State: "curated"}}, people)
		mustRetirePerson(t, s, person.PersonID, person.Revision)
		_, _, people, err = s.PhotoFacePersonNames(ctx, node.CurrentVersionID)
		require.NoError(t, err)
		require.Equal(t, []photostore.PhotoFacePerson{{PersonID: person.PersonID, DisplayName: "Ada", State: "retired"}}, people)
	})
	checkRetentionMetadata(t, s)
}

func checkPhotoFaceEarlierPeopleOnPairedFiles(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	run := mustIngestRun(t, s, "photo-import", t.TempDir())
	root := filepath.Join(t.TempDir(), "cam")
	raw := photoImportTestMember(filepath.Join(root, "IMG_0001.ARW"), photostore.PhotoRoleRAW, fakeHash("raw-v1"), "image/x-sony-arw")
	jpeg := photoImportTestMember(filepath.Join(root, "IMG_0001.JPG"), photostore.PhotoRoleImage, fakeHash("jpg"), "image/jpeg")
	// The RAW joins a JPEG that is already marked.
	alone := mustIngestGroup(t, s, run, photoImportTestGroup(jpeg)).Nodes[0]
	eve := mustPerson(t, s, "Eve", "operator")
	mustMarkPerson(t, s, alone.CurrentVersionID, eve.PersonID, "")
	first := mustIngestGroup(t, s, run, photoImportTestGroup(raw, jpeg))
	rawNode, shown := first.Nodes[0], first.Nodes[1].CurrentVersionID
	faces, _, _, joined, err := s.PhotoFacePeople(t.Context(), rawNode.CurrentVersionID)
	require.NoError(t, err)
	require.Empty(t, faces)
	require.Equal(t, []photostore.PhotoFacePerson{{PersonID: eve.PersonID, DisplayName: "Eve", State: "curated", CreatedAt: eve.CreatedAt}}, joined)
	mustRetirePerson(t, s, eve.PersonID, eve.Revision)
	ada := mustPerson(t, s, "Ada", "operator")
	grace := mustPerson(t, s, "Grace", "operator")
	mustMarkPerson(t, s, rawNode.CurrentVersionID, ada.PersonID, "")
	mustPhotoFace(t, s, rawNode.CurrentVersionID, uuid.NewString(), document.FaceBox{Width: 0.2, Height: 0.2}, grace.PersonID)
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
			hashes = append(hashes, fakeHash(name))
		}
		return mustIngestGroup(t, s, run, sameCapture(photoImportTestGroup(raw, jpeg), hashes...))
	}
	raw.BlobHash = fakeHash("raw-v2")
	edited := reimport()
	require.Equal(t, rawNode.ID, edited.Nodes[0].ID)
	require.Equal(t, []photostore.PhotoFacePerson{offeredAda, offeredGrace}, earlier())

	mustMarkPerson(t, s, shown, grace.PersonID, "")
	require.Equal(t, []photostore.PhotoFacePerson{offeredAda}, earlier())

	current := edited.Nodes[0].CurrentVersionID
	marked := mustMarkPerson(t, s, current, ada.PersonID, "")
	require.Equal(t, []photostore.PhotoFacePerson{offeredAda}, earlier())
	mustDecideFace(t, s, current, photostore.PhotoFaceDecisionRequest{AssertionID: marked.AssertionID, Action: "retract", Revision: marked.Revision})
	require.Empty(t, earlier())

	// Lin, marked on the RAW, is added on the JPEG from the offer and cleared there, so
	// the RAW mark is offered again once the JPEG is replaced.
	lin := mustPerson(t, s, "Lin", "operator")
	offeredLin := photostore.PhotoFacePerson{PersonID: lin.PersonID, DisplayName: "Lin", State: "curated", CreatedAt: lin.CreatedAt}
	mustMarkPerson(t, s, current, lin.PersonID, "")
	raw.BlobHash = fakeHash("raw-v3")
	edited = reimport()
	require.Equal(t, []photostore.PhotoFacePerson{offeredLin}, earlier())
	marked = mustMarkPerson(t, s, shown, lin.PersonID, "")
	mustDecideFace(t, s, shown, photostore.PhotoFaceDecisionRequest{AssertionID: marked.AssertionID, Action: "retract", Revision: marked.Revision})
	superseded := shown
	jpeg.BlobHash = fakeHash("jpg-v2")
	shown = reimport().Nodes[1].CurrentVersionID
	require.Equal(t, []photostore.PhotoFacePerson{offeredGrace, offeredLin}, earlier())

	// A person cleared on both files and marked again on one is offered after both are replaced.
	maria := mustPerson(t, s, "Maria", "operator")
	noa := mustPerson(t, s, "Noa", "operator")
	offeredMaria := photostore.PhotoFacePerson{PersonID: maria.PersonID, DisplayName: "Maria", State: "curated", CreatedAt: maria.CreatedAt}
	offeredNoa := photostore.PhotoFacePerson{PersonID: noa.PersonID, DisplayName: "Noa", State: "curated", CreatedAt: noa.CreatedAt}
	current = edited.Nodes[0].CurrentVersionID
	for _, order := range []struct{ personID, first, second string }{{maria.PersonID, current, shown}, {noa.PersonID, shown, current}} {
		for _, versionID := range []string{order.first, order.second} {
			marked = mustMarkPerson(t, s, versionID, order.personID, "")
			mustDecideFace(t, s, versionID, photostore.PhotoFaceDecisionRequest{AssertionID: marked.AssertionID, Action: "retract", Revision: marked.Revision})
		}
		mustMarkPerson(t, s, order.first, order.personID, "")
	}
	raw.BlobHash, jpeg.BlobHash = fakeHash("raw-v4"), fakeHash("jpg-v3")
	shown = reimport().Nodes[1].CurrentVersionID
	require.Equal(t, []photostore.PhotoFacePerson{offeredGrace, offeredLin, offeredMaria, offeredNoa}, earlier())
	mustRetirePerson(t, s, grace.PersonID, grace.Revision)
	require.Equal(t, []photostore.PhotoFacePerson{offeredLin, offeredMaria, offeredNoa}, earlier())

	// A superseded version cannot take a mark, so it offers nobody.
	mia := mustPerson(t, s, "Mia", "operator")
	raw.BlobHash = fakeHash("raw-v5")
	mustMarkPerson(t, s, mustNode(t, s, rawNode.ID).CurrentVersionID, mia.PersonID, "")
	reimport()
	shown = superseded
	require.Empty(t, earlier())
}

func checkPhotoFaceMergeRetargetsDuplicateAssertions(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)

	node := browsePhotoNode(t, s, "portrait.jpg", fakeHash("a1"), "image/jpeg")
	ada := mustPerson(t, s, "Ada", "operator")
	duplicate := mustPerson(t, s, "Ada duplicate", "operator")
	first := mustPhotoFace(t, s, node.CurrentVersionID, uuid.New().String(), document.FaceBox{Width: 0.2, Height: 0.2}, ada.PersonID)
	second := mustPhotoFace(t, s, node.CurrentVersionID, uuid.New().String(), document.FaceBox{X: 0.5, Width: 0.2, Height: 0.2}, duplicate.PersonID)
	require.NotEqual(t, first.AssertionID, second.AssertionID)
	operation := uuid.NewString()
	mustMergePersons(t, s, ada.PersonID, duplicate.PersonID, operation, 1, 1)
	faces, assertions := mustFacesOf(t, s, node.CurrentVersionID)
	require.Len(t, faces, 2)
	for _, face := range faces {
		require.Equal(t, first.AssertionID, face.AssertionID)
	}
	require.Len(t, assertions, 1)
	require.Equal(t, ada.PersonID, assertions[0].PersonID)
	checkRetentionMetadata(t, s)
}

func checkPhotoFaceReplaysNamedFaceAfterPersonRetires(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	node := browsePhotoNode(t, s, "portrait.jpg", fakeHash("a1"), "image/jpeg")
	person := mustPerson(t, s, "Ada", "operator")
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

func checkPhotoFaceReplaysMergedPersonAfterSurvivorRetires(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	node := browsePhotoNode(t, s, "portrait.jpg", fakeHash("a1"), "image/jpeg")
	absorbed := mustPerson(t, s, "Ada", "operator")
	middle := mustPerson(t, s, "Ada middle", "operator")
	survivor := mustPerson(t, s, "Ada survivor", "operator")
	stranger := mustPerson(t, s, "Grace", "operator")
	box := document.FaceBox{Width: 0.2, Height: 0.2}
	faceID := uuid.New().String()
	face := mustPhotoFace(t, s, node.CurrentVersionID, faceID, box, absorbed.PersonID)
	for _, merge := range []struct {
		survivorID, absorbedID string
		absorbedRevision       int64
	}{{middle.PersonID, absorbed.PersonID, 1}, {survivor.PersonID, middle.PersonID, 2}} {
		operation := uuid.NewString()
		mustMergePersons(t, s, merge.survivorID, merge.absorbedID, operation, 1, merge.absorbedRevision)
	}
	current := mustPersonByID(t, s, survivor.PersonID)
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

func checkPhotoFaceHiddenReadsAndWrites(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	node := browsePhotoNode(t, s, "portrait.jpg", fakeHash("a1"), "image/jpeg")
	person := mustPerson(t, s, "Ada", "operator")
	face := mustPhotoFace(t, s, node.CurrentVersionID, uuid.New().String(), document.FaceBox{Width: 0.2, Height: 0.2}, "")
	asset := mustAssetOf(t, s, node.ID)
	require.NoError(t, s.SetupPhotoHidden(ctx, "synthetic-passcode"))
	mustHideAsset(t, s, asset.ID, asset.Revision, true)
	faces, _, _, err := s.PhotoFacePersonNames(ctx, node.CurrentVersionID)
	require.ErrorIs(t, err, photostore.ErrHiddenLocked)
	require.Empty(t, faces)
	_, _, err = s.CreatePhotoFace(ctx, node.CurrentVersionID, uuid.New().String(), document.FaceBox{Width: 0.2, Height: 0.2}, "")
	require.ErrorIs(t, err, photostore.ErrHiddenLocked)
	_, _, err = s.CreatePhotoFace(ctx, node.CurrentVersionID, face.FaceID, face.Box, "")
	require.ErrorIs(t, err, photostore.ErrHiddenLocked)
	_, err = s.MarkPersonInPhoto(ctx, node.CurrentVersionID, person.PersonID, "")
	require.ErrorIs(t, err, photostore.ErrHiddenLocked)
	unlocked := unlockedContext(ctx, t, s, "synthetic-passcode")
	faces, _, _, err = s.PhotoFacePersonNames(unlocked, node.CurrentVersionID)
	require.NoError(t, err)
	require.Equal(t, []processingstore.PhotoFace{face}, faces)
	require.NoError(t, s.LockPhotoHidden(ctx))
	faces, _, _, err = s.PhotoFacePersonNames(unlocked, node.CurrentVersionID)
	require.ErrorIs(t, err, photostore.ErrHiddenLocked)
	require.Empty(t, faces)
}

func TestPhotoFaceMetadataRoundTripAndInvalidReferences(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	node := browsePhotoNode(t, s, "portrait.jpg", fakeHash("a1"), "image/jpeg")
	person := mustPerson(t, s, "Ada", "operator")
	face := mustPhotoFace(t, s, node.CurrentVersionID, uuid.New().String(), document.FaceBox{Width: 0.2, Height: 0.2}, person.PersonID)
	var exported bytes.Buffer
	require.NoError(t, s.ExportMetadata(ctx, &exported))
	require.NoError(t, s.ValidateMetadata(ctx))
	target := newTestStore(t)
	require.NoError(t, target.ImportMetadata(ctx, bytes.NewReader(exported.Bytes())))
	faces, _ := mustFacesOf(t, target, node.CurrentVersionID)
	require.Equal(t, []processingstore.PhotoFace{face}, faces)
	var roundtrip bytes.Buffer
	require.NoError(t, target.ExportMetadata(ctx, &roundtrip))
	require.Equal(t, exported.String(), roundtrip.String())
	for _, field := range []string{"content_version_id", "assertion_id"} {
		t.Run(field, func(t *testing.T) {
			lines := strings.Split(exported.String(), "\n")
			for i, line := range lines {
				if strings.Contains(line, `"type":"photo_face"`) {
					var record map[string]any
					require.NoError(t, json.Unmarshal([]byte(line), &record))
					record[field] = "11111111-1111-4111-8111-111111111111"
					raw, err := json.Marshal(record)
					require.NoError(t, err)
					lines[i] = string(raw)
				}
			}
			invalid := newTestStore(t)
			require.ErrorIs(t, invalid.ImportMetadata(ctx, strings.NewReader(strings.Join(lines, "\n"))), processingstore.ErrInvalidPhotoFace)
		})
	}
}

func checkPhotoFaceAuditWritesFailClosed(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	node := browsePhotoNode(t, s, "portrait.jpg", fakeHash("a1"), "image/jpeg")
	person := mustPerson(t, s, "Ada", "operator")
	mustPhotoFace(t, s, node.CurrentVersionID, uuid.New().String(), document.FaceBox{Width: 0.2, Height: 0.2}, "")
	seedInitialAuditAuthority(t, s, s.RootID())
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

func TestPhotoFaceWholePhotoMarkIsIdempotent(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	node := browsePhotoNode(t, s, "portrait.jpg", fakeHash("a1"), "image/jpeg")
	person := mustPerson(t, s, "Ada", "operator")
	first := mustMarkPerson(t, s, node.CurrentVersionID, person.PersonID, "")
	before := metadataExport(t, s)
	var epoch int64
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT binding_epoch FROM document_people_state`).Scan(&epoch))
	repeated := mustMarkPerson(t, s, node.CurrentVersionID, person.PersonID, "")
	require.Equal(t, first, repeated)
	require.Equal(t, before, metadataExport(t, s))
	var unchanged int64
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT binding_epoch FROM document_people_state`).Scan(&unchanged))
	require.Equal(t, epoch, unchanged)
	require.NoError(t, s.ValidateMetadata(ctx))
}

func TestPhotoFaceRestoreBoundsAndSemanticReferences(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	node := browsePhotoNode(t, s, "portrait.jpg", fakeHash("a1"), "image/jpeg")
	person := mustPerson(t, s, "Ada", "operator")
	face := mustPhotoFace(t, s, node.CurrentVersionID, uuid.New().String(), document.FaceBox{Width: 0.2, Height: 0.2}, person.PersonID)
	other := mustFile(t, s, s.RootID(), "other.jpg", fakeHash("b2"), 4, "image/jpeg")
	wrongVersion := mustMarkPerson(t, s, other.CurrentVersionID, person.PersonID, "")
	wrongRole := mustAssertPerson(t, s, photostore.PersonDocumentAssertion{ContentVersionID: node.CurrentVersionID, PersonID: person.PersonID, Role: "author", Action: "assert", Revision: 1})
	var exported bytes.Buffer
	require.NoError(t, s.ExportMetadata(ctx, &exported))
	for _, assertion := range []photostore.PersonDocumentAssertion{wrongVersion, wrongRole} {
		// Mutate only the face row, preserving the assertion rows and immutable receipts.
		lines := strings.Split(exported.String(), "\n")
		for i, line := range lines {
			if strings.Contains(line, `"type":"photo_face"`) {
				lines[i] = strings.Replace(line, face.AssertionID, assertion.AssertionID, 1)
			}
		}
		invalid := strings.Join(lines, "\n")
		require.ErrorIs(t, newTestStore(t).ImportMetadata(ctx, strings.NewReader(invalid)), processingstore.ErrInvalidPhotoFace)
	}
	var row map[string]any
	for line := range strings.SplitSeq(exported.String(), "\n") {
		if strings.Contains(line, `"type":"photo_face"`) {
			require.NoError(t, json.Unmarshal([]byte(line), &row))
		}
	}
	var bounded strings.Builder
	bounded.WriteString(exported.String())
	for range document.MaxPhotoRecordsPerVersion - 1 {
		id := uuid.NewString()
		row["face_id"] = id
		raw, err := json.Marshal(row)
		require.NoError(t, err)
		bounded.Write(raw)
		bounded.WriteByte('\n')
	}
	target := newTestStore(t)
	require.NoError(t, target.ImportMetadata(ctx, strings.NewReader(bounded.String())))
	replayed := mustPhotoFace(t, target, node.CurrentVersionID, face.FaceID, face.Box, person.PersonID)
	require.Equal(t, face, replayed)
	_, _, err := target.CreatePhotoFace(ctx, node.CurrentVersionID, uuid.New().String(), face.Box, "")
	require.ErrorIs(t, err, photostore.ErrPhotoFaceLimit)
	id := uuid.NewString()
	row["face_id"] = id
	raw, err := json.Marshal(row)
	require.NoError(t, err)
	bounded.Write(raw)
	bounded.WriteByte('\n')
	require.ErrorIs(t, newTestStore(t).ImportMetadata(ctx, strings.NewReader(bounded.String())), processingstore.ErrInvalidPhotoFace)
}

func TestPhotoFaceRetryAndPeoplePublication(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	node := browsePhotoNode(t, s, "portrait.jpg", fakeHash("a1"), "image/jpeg")
	person := mustPerson(t, s, "Ada", "operator")
	otherPerson := mustPerson(t, s, "Grace", "operator")
	box := document.FaceBox{Width: 0.2, Height: 0.2}
	var epoch int64
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT binding_epoch FROM document_people_state`).Scan(&epoch))
	for _, personID := range []string{"", person.PersonID} {
		id := uuid.New().String()
		face, assertion, err := s.CreatePhotoFace(ctx, node.CurrentVersionID, id, box, personID)
		require.NoError(t, err)
		before := metadataExport(t, s)
		replayed, saved, err := s.CreatePhotoFace(ctx, node.CurrentVersionID, id, box, personID)
		require.NoError(t, err)
		require.Equal(t, face, replayed)
		require.Equal(t, assertion, saved)
		require.Equal(t, before, metadataExport(t, s))
		var actual int64
		require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT binding_epoch FROM document_people_state`).Scan(&actual))
		require.Equal(t, epoch, actual)

		changed := box
		changed.X = 0.5
		_, _, err = s.CreatePhotoFace(ctx, node.CurrentVersionID, id, changed, personID)
		require.ErrorIs(t, err, corestore.ErrExists)
		_, _, err = s.CreatePhotoFace(ctx, node.CurrentVersionID, id, box, otherPerson.PersonID)
		require.ErrorIs(t, err, corestore.ErrExists)
		other := browsePhotoNode(t, s, id+".jpg", fakeHash("b2"), "image/jpeg")
		_, _, err = s.CreatePhotoFace(ctx, other.CurrentVersionID, id, box, personID)
		require.ErrorIs(t, err, corestore.ErrExists)
	}
	target := requireDocumentEventTarget(t, s, node.CurrentVersionID)
	record := documentEventRecord(t, s.VaultID(), node.CurrentVersionID, "a1")
	record.DocumentKind = querystore.DocumentEventKindForMIMEType(target.MIMEType)
	raw, _, err := document.MarshalDocumentEventsV1(record)
	require.NoError(t, err)
	inputsSHA := requireDocumentEventInputsSHA256(t, s, target)
	_, err = s.PublishDocumentEvents(ctx, target, querystore.DocumentEventsDeriverFingerprint, inputsSHA, raw)
	require.NoError(t, err)
	publication := documentPeoplePublicationForInput(t, mustPeopleInputs(t, s, node.CurrentVersionID))
	mustPhotoFace(t, s, node.CurrentVersionID, uuid.New().String(), document.FaceBox{Width: 0.2, Height: 0.2}, otherPerson.PersonID)
	_, err = s.PublishDocumentPeople(ctx, publication)
	require.ErrorIs(t, err, peoplestore.ErrPeopleInputsChanged)
}

func checkPhotoFaceBoxStaysStoredWhenPhotoRotationChanges(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	node := browsePhotoNode(t, s, "portrait.jpg", fakeHash("a1"), "image/jpeg")
	box := document.FaceBox{X: 0.1, Y: 0.2, Width: 0.3, Height: 0.4}
	face := mustPhotoFace(t, s, node.CurrentVersionID, uuid.New().String(), box, "")
	asset := mustAssetOf(t, s, node.ID)
	rotation := 90
	_, err := editPhotoAuthored(ctx, s, []photostore.PhotoAuthoredTarget{{
		FileID: asset.Files[0].ID, Revision: asset.Files[0].Revision, Patch: vaultrecord.PhotoAuthoredPatch{Rotation: &rotation},
	}})
	require.NoError(t, err)
	asset = mustAssetOf(t, s, node.ID)
	require.Equal(t, 90, asset.Files[0].Rotation)

	faces, _ := mustFacesOf(t, s, node.CurrentVersionID)
	require.Equal(t, face.Box, faces[0].Box)
}

func TestPhotoFacePurgeAndPruneRestoreReferences(t *testing.T) {
	t.Parallel()
	for _, remove := range []string{"purge", "prune"} {
		t.Run(remove, func(t *testing.T) {
			t.Parallel()
			s := newTestStore(t)
			ctx := t.Context()
			node := browsePhotoNode(t, s, "portrait.jpg", fakeHash("a1"), "image/jpeg")
			person := mustPerson(t, s, "Ada", "operator")
			mustPhotoFace(t, s, node.CurrentVersionID, uuid.New().String(), document.FaceBox{Width: 0.2, Height: 0.2}, person.PersonID)
			var err error
			if remove == "purge" {
				mustTrash(t, s, node.ID, node.Revision)
				_, err = s.TrashEmpty(ctx, 0, true)
			} else {
				updated, _, replaceErr := s.ReplaceContent(ctx, node.ID, node.Revision, fakeHash("b2"), 20, "image/jpeg")
				require.NoError(t, replaceErr)
				_, err = s.PruneContentVersions(ctx, node.ID, updated.Revision, VersionPruneSelector{VersionIDs: []string{node.CurrentVersionID}}, true)
			}
			require.NoError(t, err)
			var count int64
			require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM photo_faces`).Scan(&count))
			require.Zero(t, count)
			require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM person_document_assertions`).Scan(&count))
			require.Zero(t, count)
			target := restoredFromExport(t, s)
			require.NoError(t, target.ValidateMetadata(ctx))
		})
	}
}

func checkPhotoFaceObservationTargetEligibility(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	for _, change := range []string{"trashed raw", "sidecar", "replaced image", "replaced raw", "excluded"} {
		t.Run(change, func(t *testing.T) {
			t.Parallel()
			s := newStore(t)
			ctx := t.Context()
			asset, nodes := photoTrashFixture(t, s)
			imageFile := fileByRole(asset.Files, photostore.PhotoRoleImage)
			asset = mustSetDisplay(t, s, asset.ID, asset.Revision, &imageFile.ID)
			person := mustPerson(t, s, "Ada", "operator")
			box := document.FaceBox{Width: 0.2, Height: 0.2}
			mustPhotoFace(t, s, nodes[0].CurrentVersionID, uuid.New().String(), box, "")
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
				target, _, err = s.ReplaceContent(ctx, target.ID, target.Revision, fakeHash("d4"), 4, "text/plain")
			case "excluded":
				_, err = s.SetPhotoAssetExcluded(ctx, asset.ID, asset.Revision, true)
			}
			require.NoError(t, err)
			unavailable, _, _, err := s.PhotoFacePersonNames(ctx, target.CurrentVersionID)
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

func checkPhotoFaceReadIncludesSuppressedReference(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	node := browsePhotoNode(t, s, "portrait.jpg", fakeHash("a1"), "image/jpeg")
	person := mustPerson(t, s, "Ada", "operator")
	face, assertion, err := s.CreatePhotoFace(ctx, node.CurrentVersionID, uuid.New().String(), document.FaceBox{Width: 0.2, Height: 0.2}, person.PersonID)
	require.NoError(t, err)
	assertion.Action = "suppress"
	suppressed := mustAssertPerson(t, s, *assertion)
	faces, assertions := mustFacesOf(t, s, node.CurrentVersionID)
	face.Revision++
	require.Equal(t, []processingstore.PhotoFace{face}, faces)
	require.Equal(t, []photostore.PersonDocumentAssertion{suppressed}, assertions)
}

func seedFaceAssertionSlots(t *testing.T, s *Store, version string, count int) {
	t.Helper()
	mustExec(t, s.DB, `WITH RECURSIVE slots(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM slots WHERE i<$1) INSERT INTO persons(person_id,display_name,display_name_folded,origin,state,revision,created_at,updated_at) SELECT '00000000-0000-4000-9000-' || substr('000000000000' || CAST(i AS TEXT),length(CAST(i AS TEXT))+1,12),'Synthetic person','synthetic person','operator','curated',1,$2,$3 FROM slots`, count, corestore.NowRFC3339(), corestore.NowRFC3339())
	mustExec(t, s.DB, `INSERT INTO person_document_assertions(assertion_id,content_version_id,person_id,role,action,note,recorded_at,revision) SELECT person_id,$1,person_id,'depicted','assert','',$2,1 FROM persons WHERE person_id LIKE '00000000-0000-4000-9000-%'`, version, corestore.NowRFC3339())
}

func TestPhotoFaceAssertionCapacityAndRestore(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name string
		run  func(*testing.T)
	}{
		{"capacity and restore", func(t *testing.T) {
			t.Helper()
			s := newTestStore(t)
			ctx := t.Context()
			node := browsePhotoNode(t, s, "portrait.jpg", fakeHash("a1"), "image/jpeg")
			seedFaceAssertionSlots(t, s, node.CurrentVersionID, document.MaxPhotoRecordsPerVersion-1)
			person := mustPerson(t, s, "Ada", "operator")
			marked := mustMarkPerson(t, s, node.CurrentVersionID, person.PersonID, "")
			repeated := mustMarkPerson(t, s, node.CurrentVersionID, person.PersonID, "")
			require.Equal(t, marked, repeated)
			box := document.FaceBox{Width: 0.2, Height: 0.2}
			mustPhotoFace(t, s, node.CurrentVersionID, uuid.New().String(), box, person.PersonID)
			overflow := mustPerson(t, s, "Grace", "operator")
			_, err := s.MarkPersonInPhoto(ctx, node.CurrentVersionID, overflow.PersonID, "")
			require.ErrorIs(t, err, photostore.ErrPhotoFaceLimit)
			_, _, err = s.CreatePhotoFace(ctx, node.CurrentVersionID, uuid.New().String(), box, overflow.PersonID)
			require.ErrorIs(t, err, photostore.ErrPhotoFaceLimit)
			overflowAssertion := photostore.PersonDocumentAssertion{ContentVersionID: node.CurrentVersionID, PersonID: overflow.PersonID, Role: "depicted", Action: "assert", Revision: 1}
			_, err = s.AssertDocumentPerson(ctx, overflowAssertion)
			require.ErrorIs(t, err, photostore.ErrPhotoFaceLimit)
			overflowAssertion.Role = "author"
			mustAssertPerson(t, s, overflowAssertion)
			_, assertions := mustFacesOf(t, s, node.CurrentVersionID)
			require.Len(t, assertions, document.MaxPhotoRecordsPerVersion)
			var exported bytes.Buffer
			require.NoError(t, s.ExportMetadata(ctx, &exported))
			require.NoError(t, newTestStore(t).ImportMetadata(ctx, bytes.NewReader(exported.Bytes())))
			record := peoplestore.MetadataPersonDocumentAssertion{Type: peoplestore.MetadataPersonAssertionType, AssertionID: uuid.New().String(), ContentVersionID: node.CurrentVersionID, PersonID: overflow.PersonID, Role: "depicted", Action: "suppress", Revision: 1, RecordedAt: corestore.NowRFC3339()}
			raw, err := json.Marshal(record)
			require.NoError(t, err)
			exported.Write(raw)
			exported.WriteByte('\n')
			require.ErrorIs(t, newTestStore(t).ImportMetadata(ctx, bytes.NewReader(exported.Bytes())), processingstore.ErrInvalidPhotoFace)
		}},
		{"unreferenced withdrawal", func(t *testing.T) {
			t.Helper()
			s := newTestStore(t)
			ctx := t.Context()
			p := mustPerson(t, s, "Ada", "operator")
			n, f := faceForDecisionTest(t, s, "")
			seedFaceAssertionSlots(t, s, n.CurrentVersionID, 1000)
			mustExec(t, s.DB, `UPDATE person_document_assertions SET action='withdrawn' WHERE content_version_id=$1`, n.CurrentVersionID)
			decideFaceForTest(t, s, n, f.FaceID, p.PersonID, "name")
			_, assertions := mustFacesOf(t, s, n.CurrentVersionID)
			require.Len(t, assertions, 1)
			require.NoError(t, s.ValidateMetadata(ctx))
		}},
		{"referenced withdrawal", func(t *testing.T) {
			t.Helper()
			s := newTestStore(t)
			ctx := t.Context()
			p := mustPerson(t, s, "Ada", "operator")
			n, _ := faceForDecisionTest(t, s, p.PersonID)
			seedFaceAssertionSlots(t, s, n.CurrentVersionID, 999)
			rows := mustAssertions(t, s, n.CurrentVersionID)
			var withdrawn photostore.PersonDocumentAssertion
			for _, a := range rows {
				if a.PersonID == p.PersonID {
					withdrawn = a
				}
			}
			withdrawn.Action = "withdrawn"
			withdrawn = mustAssertPerson(t, s, withdrawn)
			other := mustPerson(t, s, "Grace", "operator")
			_, err := s.MarkPersonInPhoto(ctx, n.CurrentVersionID, other.PersonID, "")
			require.ErrorIs(t, err, photostore.ErrPhotoFaceLimit)
			withdrawn.Action = "assert"
			mustAssertPerson(t, s, withdrawn)
			_, assertions := mustFacesOf(t, s, n.CurrentVersionID)
			require.Len(t, assertions, 1000)
			require.NoError(t, s.ValidateMetadata(ctx))
		}},
		{"undo rename", func(t *testing.T) {
			t.Helper()
			s := newTestStore(t)
			ctx := t.Context()
			a := mustPerson(t, s, "Ada", "operator")
			b := mustPerson(t, s, "Grace", "operator")
			n, f := faceForDecisionTest(t, s, a.PersonID)
			seedFaceAssertionSlots(t, s, n.CurrentVersionID, 999)
			receipt := decideFaceForTest(t, s, n, f.FaceID, b.PersonID, "name")
			mustUndoFace(t, s, receipt.ReceiptID)
			faces, assertions := mustFacesOf(t, s, n.CurrentVersionID)
			require.Len(t, assertions, 1000)
			require.Equal(t, f.AssertionID, faces[0].AssertionID)
			require.NoError(t, s.ValidateMetadata(ctx))
		}},
	} {
		t.Run(test.name, test.run)
	}
}

func checkPhotoFaceGenericDepictedAuthorization(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	node := browsePhotoNode(t, s, "portrait.jpg", fakeHash("a1"), "image/jpeg")
	person := mustPerson(t, s, "Ada", "operator")
	assertion := mustMarkPerson(t, s, node.CurrentVersionID, person.PersonID, "")
	asset := mustAssetOf(t, s, node.ID)
	require.NoError(t, s.SetupPhotoHidden(ctx, "synthetic-passcode"))
	mustHideAsset(t, s, asset.ID, asset.Revision, true)
	assertion.Action = "suppress"
	_, err := s.AssertDocumentPerson(ctx, assertion)
	require.ErrorIs(t, err, photostore.ErrHiddenLocked)
	other := mustPerson(t, s, "Grace", "operator")
	create := photostore.PersonDocumentAssertion{ContentVersionID: node.CurrentVersionID, PersonID: other.PersonID, Role: "depicted", Action: "assert", Revision: 1}
	_, err = s.AssertDocumentPerson(ctx, create)
	require.ErrorIs(t, err, photostore.ErrHiddenLocked)
	create.Role = "author"
	mustAssertPerson(t, s, create)
	_, err = s.AssertDocumentPerson(unlockedContext(ctx, t, s, "synthetic-passcode"), assertion)
	require.NoError(t, err)
}

func checkPeoplePhotoSummary(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	person := mustPerson(t, s, "Ada", "operator")
	mustPerson(t, s, "A Contact", "operator")
	hiddenOnly := mustPerson(t, s, "Hidden only", "operator")
	var nodes []corestore.Node
	var assets []photostore.PhotoAsset
	var faces []processingstore.PhotoFace
	for i := range 3 {
		node := browsePhotoNode(t, s, fmt.Sprintf("summary-%d.jpg", i), fakeHash(fmt.Sprintf("%02x", i+30)), "image/jpeg")
		browsePhotoMetadata(t, s, node, fmt.Sprintf("summary-%d", i), exifCapture(fmt.Sprintf("2026-01-%02dT12:00:00Z", i+1)))
		asset := mustAssetOf(t, s, node.ID)
		size := .4 - float64(i)*.1
		face := mustPhotoFace(t, s, node.CurrentVersionID, uuid.NewString(), document.FaceBox{X: .1, Y: .1, Width: size, Height: size}, person.PersonID)
		nodes = append(nodes, node)
		assets = append(assets, asset)
		faces = append(faces, face)
	}
	// Repeated faces and whole-photo evidence count the asset once.
	mustPhotoFace(t, s, nodes[0].CurrentVersionID, uuid.NewString(), document.FaceBox{Width: .1, Height: .1}, person.PersonID)
	mustMarkPerson(t, s, nodes[0].CurrentVersionID, person.PersonID, "")
	options := peoplestore.PeopleSearchOptions{PhotoSummary: true, GridRecipe: "grid"}
	// The older, larger face wins over newer background faces.
	rows, _, err := s.PeopleByDisplayName(ctx, "Ada", "", "", 100, true, options)
	require.NoError(t, err)
	require.Equal(t, nodes[0].CurrentVersionID, rows[0].PhotoSummary.Face.ContentVersionID)
	// A ready preview wins even when its face is smaller.
	generation, err := s.PublishVisualPreviewGeneration(ctx, nodes[1].CurrentVersionID, readyVisualPreviewWithRecipe(t, nodes[1].BlobHash, fakeHash("b1"), 9, visualPreviewRecipe()), &corestore.BlobPhysical{Encoding: corestore.LooseEncodingRaw, StoredBytes: 9})
	require.NoError(t, err)
	options.GridRecipe = generation.RecipeFingerprint
	rows, _, err = s.PeopleByDisplayName(ctx, "Ada", "", "", 100, true, options)
	require.NoError(t, err)
	require.Equal(t, nodes[1].CurrentVersionID, rows[0].PhotoSummary.Face.ContentVersionID)
	p := mustPersonByID(t, s, person.PersonID)
	mustDecideFace(t, s, nodes[0].CurrentVersionID, photostore.PhotoFaceDecisionRequest{Action: "key", Revision: 1, PersonID: p.PersonID, PersonRevision: p.Revision, FaceID: faces[0].FaceID})
	require.NoError(t, s.SetupPhotoHidden(ctx, "synthetic-passcode"))
	mustHideAsset(t, s, assets[2].ID, assets[2].Revision, true)
	unlocked := unlockedContext(ctx, t, s, "synthetic-passcode")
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

func checkPeoplePhotoSummaryEligibilityAcrossVisibilityAndOrder(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	person := mustPerson(t, s, "Ada", "operator")
	mustPerson(t, s, "ada", "operator")
	node := browsePhotoNode(t, s, "ada.jpg", fakeHash("ada-photo"), "image/jpeg")
	mustMarkPerson(t, s, node.CurrentVersionID, person.PersonID, "")
	faceOnly := mustPerson(t, s, "Ada", "operator")
	mustPhotoFace(t, s, node.CurrentVersionID, uuid.NewString(), document.FaceBox{Width: .2, Height: .2}, faceOnly.PersonID)
	hiddenOnly := mustPerson(t, s, "Ada", "operator")
	hidden := browsePhotoNode(t, s, "ada-hidden.jpg", fakeHash("ada-hidden"), "image/jpeg")
	mustMarkPerson(t, s, hidden.CurrentVersionID, hiddenOnly.PersonID, "")
	asset := mustAssetOf(t, s, hidden.ID)
	require.NoError(t, s.SetupPhotoHidden(ctx, "synthetic-passcode"))
	mustHideAsset(t, s, asset.ID, asset.Revision, true)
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

func checkPeoplePhotoSummaryPairedSources(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	asset, nodes := photoTrashFixture(t, s)
	imageFile := fileByRole(asset.Files, photostore.PhotoRoleImage)
	mustSetDisplay(t, s, asset.ID, asset.Revision, &imageFile.ID)
	person := mustPerson(t, s, "Ada", "operator")
	for _, node := range nodes[:2] {
		mustPhotoFace(t, s, node.CurrentVersionID, uuid.NewString(), document.FaceBox{Width: .2, Height: .2}, person.PersonID)
	}
	options := peoplestore.PeopleSearchOptions{PhotoSummary: true, GridRecipe: "grid"}
	rows, _, err := s.PeopleByDisplayName(ctx, "Ada", "", "", 100, true, options)
	require.NoError(t, err)
	require.Equal(t, int64(1), rows[0].PhotoSummary.LibraryCount)
	// Once the RAW changes, its old face no longer supplies the crop.
	mustReplace(t, s, nodes[0].ID, nodes[0].Revision, fakeHash("d4"), 4, "image/x-canon-cr2")
	rows, _, err = s.PeopleByDisplayName(ctx, "Ada", "", "", 100, true, options)
	require.NoError(t, err)
	require.Equal(t, int64(1), rows[0].PhotoSummary.LibraryCount)
	require.Equal(t, nodes[1].CurrentVersionID, rows[0].PhotoSummary.Face.ContentVersionID)
}

func checkPeoplePhotoSummarySharedPhotos(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	ada := mustPerson(t, s, "Ada", "operator")
	bob := mustPerson(t, s, "Bob", "operator")
	// Ada's faces are on the left and Bob's on the right.
	left := map[string]float64{ada.PersonID: .1, bob.PersonID: .5}
	for i, people := range [][]photostore.Person{{ada, bob}, {ada, bob}, {bob}} {
		node := browsePhotoNode(t, s, fmt.Sprintf("shared-%d.jpg", i), fakeHash(fmt.Sprintf("%02x", i+60)), "image/jpeg")
		for _, person := range people {
			mustPhotoFace(t, s, node.CurrentVersionID, uuid.NewString(), document.FaceBox{X: left[person.PersonID], Y: .1, Width: .3, Height: .3}, person.PersonID)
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

func checkMarkPersonInPhotoNamedRetryAfterMerge(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	node := browsePhotoNode(t, s, "portrait.jpg", fakeHash("a1"), "image/jpeg")
	id := uuid.NewString()
	mustMarkPerson(t, s, node.CurrentVersionID, id, "Ada duplicate")
	survivor := mustPerson(t, s, "Ada", "operator")
	mustMergePersons(t, s, survivor.PersonID, id, uuid.NewString(), 1, 1)
	checkRetentionMetadata(t, s)
	_, err := s.MarkPersonInPhoto(ctx, node.CurrentVersionID, id, "Ada duplicate")
	require.ErrorIs(t, err, corestore.ErrNotFound)
	checkRetentionMetadata(t, s)
	var count int
	require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM persons WHERE person_id=$1`, id).Scan(&count))
	require.Zero(t, count)
}
