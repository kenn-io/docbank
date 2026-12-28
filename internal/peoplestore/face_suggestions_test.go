package peoplestore_test

import (
	"strconv"
	"testing"
	"uuid"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

func checkHiddenFaceCardCoverage(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	require.NoError(t, s.SetupPhotoHidden(ctx, "synthetic-passcode"))
	var faces []photostore.FaceSuggestionFace
	var hiddenNodeID int64
	for i := range 4 {
		node := storetest.BrowsePhotoNode(t, s, strconv.Itoa(i)+".jpg", storetest.FakeHash("a1"), "image/jpeg")
		face, _, err := s.CreatePhotoFace(ctx, node.CurrentVersionID, uuid.New().String(), document.FaceBox{Width: .2, Height: .2}, "")
		require.NoError(t, err)
		faces = append(faces, photostore.FaceSuggestionFace{PhotoFace: face})
		hiddenNodeID = node.ID
	}
	full, err := photostore.NewFaceCandidate(faces, "", "")
	require.NoError(t, err)
	require.NoError(t, s.ReplaceFaceSuggestions(ctx, storetest.FaceMatchingSnapshot(t, s), []photostore.PersonMatchCandidate{full}))
	asset, err := s.PhotoAssetForNode(ctx, hiddenNodeID)
	require.NoError(t, err)
	_, err = s.SetPhotoAssetHidden(ctx, asset.ID, asset.Revision, true)
	require.NoError(t, err)
	visible, err := photostore.NewFaceCandidate(faces[:3], "", "")
	require.NoError(t, err)
	token, _, err := s.UnlockPhotoHidden(ctx, "synthetic-passcode")
	require.NoError(t, err)
	unlocked := photostore.WithPhotoHiddenToken(ctx, token)
	snapshot, err := s.FaceMatchingInputs(unlocked)
	require.NoError(t, err)
	require.NoError(t, s.ReplaceFaceSuggestions(unlocked, snapshot, []photostore.PersonMatchCandidate{visible}))
	page, _, err := s.FaceCandidates(ctx, nil, 24, 0)
	require.NoError(t, err)
	require.Len(t, page, 1)
	require.Len(t, page[0].Faces, 3)
}

func checkFaceCandidateCurrentScope(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	pair := storetest.FaceCandidateGroup(t, s)
	person, err := s.CreatePerson(ctx, "Ada", "operator")
	require.NoError(t, err)
	visible := storetest.BrowsePhotoNode(t, s, "visible-reference.jpg", storetest.FakeHash("a3"), "image/jpeg")
	_, err = s.MarkPersonInPhoto(ctx, visible.CurrentVersionID, person.PersonID, "")
	require.NoError(t, err)
	reference := storetest.BrowsePhotoNode(t, s, "hidden-reference.jpg", storetest.FakeHash("b3"), "image/jpeg")
	_, _, err = s.CreatePhotoFace(ctx, reference.CurrentVersionID, uuid.New().String(), document.FaceBox{Width: .2, Height: .2}, person.PersonID)
	require.NoError(t, err)
	faces := []photostore.FaceSuggestionFace{{PhotoFace: pair.First}, {PhotoFace: pair.Second}}
	named, err := photostore.NewFaceCandidate(faces, person.PersonID, person.DisplayName)
	require.NoError(t, err)
	require.NoError(t, s.ReplaceFaceSuggestions(ctx, storetest.FaceMatchingSnapshot(t, s), []photostore.PersonMatchCandidate{named, pair.Group}))
	require.NoError(t, s.SetupPhotoHidden(ctx, "synthetic-passcode"))
	asset, err := s.PhotoAssetForNode(ctx, reference.ID)
	require.NoError(t, err)
	asset, err = s.SetPhotoAssetHidden(ctx, asset.ID, asset.Revision, true)
	require.NoError(t, err)
	page, total, err := s.FaceCandidates(ctx, nil, 1, 0)
	require.NoError(t, err)
	require.EqualValues(t, 1, total)
	require.Len(t, page, 1)
	require.Empty(t, page[0].SuggestedPersonID)
	page, total, err = s.FaceCandidates(ctx, nil, 1, 1)
	require.NoError(t, err)
	require.EqualValues(t, 1, total)
	require.Empty(t, page)
	token, _, err := s.UnlockPhotoHidden(ctx, "synthetic-passcode")
	require.NoError(t, err)
	unlocked := photostore.WithPhotoHiddenToken(ctx, token)
	all, _, err := s.FaceCandidates(unlocked, nil, 24, 0)
	require.NoError(t, err)
	require.Len(t, all, 2)
	var candidate photostore.FaceCandidate
	for _, c := range all {
		if c.SuggestedPersonID == person.PersonID {
			candidate = c
		}
	}
	require.NotEmpty(t, candidate.CandidateID)
	for _, decision := range []peoplestore.CandidateDecision{{Action: "reject"}, {Action: "link", PersonID: person.PersonID, FaceIDs: []string{pair.Second.FaceID}}} {
		decision.CandidateID = candidate.CandidateID
		decision.ExpectedRevision = candidate.Revision
		decision.FaceOnly = true
		_, err = s.DecidePersonCandidate(ctx, nil, decision)
		require.ErrorIs(t, err, corestore.ErrNotFound)
	}
	retained, _, err := s.PersonCandidates(ctx, "open", 24, 0)
	require.NoError(t, err)
	require.Len(t, retained, 2)
	for _, c := range retained {
		require.EqualValues(t, 1, c.Revision)
	}
	_, err = s.SetPhotoAssetHidden(unlocked, asset.ID, asset.Revision, false)
	require.NoError(t, err)
	page, total, err = s.FaceCandidates(ctx, nil, 24, 0)
	require.NoError(t, err)
	require.EqualValues(t, 2, total)
	require.Len(t, page, 2)
}
