package photostore_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
	"go.kenn.io/kit/packstore"
)

func TestFaceCandidateRejectionAfterSourceUnavailable(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"named", "unnamed"} {
		for _, change := range []string{"excluded", "replaced", "trashed"} {
			for _, restore := range []bool{false, true} {
				t.Run(kind+"/"+change+"/restored="+strconv.FormatBool(restore), func(t *testing.T) {
					t.Parallel()
					s := storetest.New(t)
					ctx := t.Context()
					var nodes []corestore.Node
					var faces []photostore.FaceSuggestionFace
					for _, name := range []string{"a.jpg", "b.jpg", "c.jpg", "d.jpg"} {
						node := storetest.BrowsePhotoNode(t, s, name, storetest.FakeHash("a1"), "image/jpeg")
						face, _, err := s.CreatePhotoFace(ctx, node.CurrentVersionID, uuid.New().String(), document.FaceBox{Width: .2, Height: .2}, "")
						require.NoError(t, err)
						nodes = append(nodes, node)
						faces = append(faces, photostore.FaceSuggestionFace{PhotoFace: face})
					}
					personID, name := "", ""
					if kind == "named" {
						person, err := s.CreatePerson(ctx, "Ada", "operator")
						require.NoError(t, err)
						personID, name = person.PersonID, person.DisplayName
					}
					group, err := photostore.NewFaceCandidate(faces, personID, name)
					require.NoError(t, err)
					require.NoError(t, s.ReplaceFaceSuggestions(ctx, storetest.FaceMatchingSnapshot(t, s), []photostore.PersonMatchCandidate{group}))
					original, _, err := s.PersonCandidates(ctx, "open", 24, 0)
					require.NoError(t, err)
					require.Len(t, original, 1)
					switch change {
					case "excluded":
						asset, err := s.PhotoAssetForNode(ctx, nodes[0].ID)
						require.NoError(t, err)
						_, err = s.SetPhotoAssetExcluded(ctx, asset.ID, asset.Revision, true)
						require.NoError(t, err)
					case "replaced":
						_, _, err = s.ReplaceContent(ctx, nodes[0].ID, nodes[0].Revision, storetest.FakeHash("b2"), 8, "image/jpeg")
						require.NoError(t, err)
					case "trashed":
						_, _, err = s.Trash(ctx, nodes[0].ID, corestore.UnconditionalRev)
						require.NoError(t, err)
					}
					page, total, err := s.FaceCandidates(ctx, nil, 24, 0)
					require.NoError(t, err)
					require.EqualValues(t, 1, total)
					require.Len(t, page, 1)
					require.Len(t, page[0].Faces, 3)
					decided, err := s.DecidePersonCandidate(ctx, nil, peoplestore.CandidateDecision{CandidateID: page[0].CandidateID, ExpectedRevision: page[0].Revision, Action: "reject", FaceOnly: true})
					require.NoError(t, err)
					require.Equal(t, "rejected", decided.State)
					require.Equal(t, original[0].EvidenceSHA256, decided.EvidenceSHA256)
					catalog := s
					if restore {
						var backup bytes.Buffer
						require.NoError(t, s.ExportMetadata(ctx, &backup))
						catalog = storetest.New(t)
						require.NoError(t, catalog.ImportMetadata(ctx, &backup))
					}
					remaining, err := photostore.NewFaceCandidate(faces[1:], personID, name)
					require.NoError(t, err)
					require.NoError(t, catalog.ReplaceFaceSuggestions(ctx, storetest.FaceMatchingSnapshot(t, catalog), []photostore.PersonMatchCandidate{remaining}))
					page, total, err = catalog.FaceCandidates(ctx, nil, 24, 0)
					require.NoError(t, err)
					// Rejection covers the original four-face evidence, for either kind.
					require.Len(t, page, 1)
					require.Len(t, page[0].Faces, 3)
					require.EqualValues(t, 1, total)
				})
			}
		}
	}
}

func TestFaceDismissedRegroupKeepsDecisionIdentity(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	nodes := []corestore.Node{storetest.BrowsePhotoNode(t, s, "a.jpg", storetest.FakeHash("a1"), "image/jpeg"), storetest.BrowsePhotoNode(t, s, "b.jpg", storetest.FakeHash("b2"), "image/jpeg"), storetest.BrowsePhotoNode(t, s, "c.jpg", storetest.FakeHash("c3"), "image/jpeg"), storetest.BrowsePhotoNode(t, s, "d.jpg", storetest.FakeHash("d4"), "image/jpeg")}
	slices.SortFunc(nodes, func(a, b corestore.Node) int { return strings.Compare(a.CurrentVersionID, b.CurrentVersionID) })
	var faces []photostore.FaceSuggestionFace
	for i, id := range []string{"00000000-0000-4000-8000-000000000004", "00000000-0000-4000-8000-000000000003", "00000000-0000-4000-8000-000000000002", "00000000-0000-4000-8000-000000000001"} {
		face, _, err := s.CreatePhotoFace(ctx, nodes[i].CurrentVersionID, id, document.FaceBox{Width: .3, Height: .4}, "")
		require.NoError(t, err)
		faces = append(faces, photostore.FaceSuggestionFace{PhotoFace: face})
	}
	slices.Reverse(faces)
	group, err := photostore.NewFaceCandidate(faces, "", "")
	require.NoError(t, err)
	require.NoError(t, s.ReplaceFaceSuggestions(ctx, storetest.FaceMatchingSnapshot(t, s), []photostore.PersonMatchCandidate{group}))
	storetest.DecideFaceForTest(t, s, nodes[3], faces[0].FaceID, "", "dismiss")
	page, _, err := s.FaceCandidates(ctx, nil, 24, 0)
	require.NoError(t, err)
	require.Len(t, page, 1)
	_, err = s.DecidePersonCandidate(ctx, nil, peoplestore.CandidateDecision{CandidateID: page[0].CandidateID, ExpectedRevision: page[0].Revision, Action: "reject", FaceOnly: true})
	require.NoError(t, err)
	remaining, err := photostore.NewFaceCandidate(faces[1:], "", "")
	require.NoError(t, err)
	require.NoError(t, s.ReplaceFaceSuggestions(ctx, storetest.FaceMatchingSnapshot(t, s), []photostore.PersonMatchCandidate{remaining}))
	page, _, err = s.FaceCandidates(ctx, nil, 24, 0)
	require.NoError(t, err)
	require.Empty(t, page)
}

func TestFaceConfirmedGroupReturnsAfterRetraction(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	pair := storetest.FaceCandidateGroup(t, s)
	node, first, second, group := pair.Node, pair.First, pair.Second, pair.Group
	require.NoError(t, s.ReplaceFaceSuggestions(ctx, storetest.FaceMatchingSnapshot(t, s), []photostore.PersonMatchCandidate{group}))
	page, _, err := s.FaceCandidates(ctx, nil, 24, 0)
	require.NoError(t, err)
	require.Len(t, page, 1)
	_, err = s.DecidePersonCandidate(ctx, nil, peoplestore.CandidateDecision{CandidateID: page[0].CandidateID, ExpectedRevision: page[0].Revision, Action: "new_person", DisplayName: "Ada", FaceOnly: true})
	require.NoError(t, err)
	storetest.DecideFaceForTest(t, s, node, first.FaceID, "", "retract")
	storetest.DecideFaceForTest(t, s, node, second.FaceID, "", "retract")
	for i, other := range pair.OtherNodes {
		storetest.DecideFaceForTest(t, s, other, pair.Faces[i+2].FaceID, "", "retract")
	}
	require.NoError(t, s.ReplaceFaceSuggestions(ctx, storetest.FaceMatchingSnapshot(t, s), []photostore.PersonMatchCandidate{group}))
	page, _, err = s.FaceCandidates(ctx, nil, 24, 0)
	require.NoError(t, err)
	require.Len(t, page, 1)
	require.NoError(t, s.ValidateMetadata(ctx))
}

func TestFaceSuggestionsAtomicNameAndRejection(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"new person", "existing", "reject"} {
		t.Run(mode, func(t *testing.T) {
			s := storetest.New(t)
			ctx := t.Context()
			pair := storetest.FaceCandidateGroup(t, s)
			node, input := pair.Node, pair.Group
			require.NoError(t, s.ReplaceFaceSuggestions(ctx, storetest.FaceMatchingSnapshot(t, s), []photostore.PersonMatchCandidate{input}))
			page, total, err := s.FaceCandidates(ctx, nil, 24, 0)
			require.NoError(t, err)
			require.EqualValues(t, 1, total)
			require.Len(t, page, 1)
			require.Len(t, page[0].Faces, 4)
			action := "new_person"
			person := ""
			name := "Ada"
			if mode == "existing" {
				p, err := s.CreatePerson(ctx, "Ada", "operator")
				require.NoError(t, err)
				person = p.PersonID
				action = "link"
				name = ""
			}
			if mode == "reject" {
				action = "reject"
				name = ""
			}
			decided, err := s.DecidePersonCandidate(ctx, nil, peoplestore.CandidateDecision{CandidateID: page[0].CandidateID, ExpectedRevision: page[0].Revision, Action: action, PersonID: person, DisplayName: name, FaceOnly: true})
			require.NoError(t, err)
			faces, assertions, _, err := storetest.PhotoFacePersonNames(ctx, s, node.CurrentVersionID)
			require.NoError(t, err)
			if mode == "reject" {
				require.Empty(t, assertions)
				for _, f := range faces {
					require.False(t, f.Dismissed)
				}
			} else {
				require.Len(t, assertions, 1)
				require.Equal(t, decided.DecidedPersonID, assertions[0].PersonID)
				for _, f := range faces {
					require.Equal(t, assertions[0].AssertionID, f.AssertionID)
				}
			}
			require.NoError(t, s.ValidateMetadata(ctx))
		})
	}
}

func TestFaceCandidateRegroupIdentityAndRevisionFences(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	group := storetest.FaceCandidateGroup(t, s).Group
	signature := faceMatchingSignature(t, s)
	_, err := s.CreateFile(ctx, s.RootID(), "unrelated.txt", storetest.FakeHash("e1"), 12, "text/plain")
	require.NoError(t, err)
	require.Equal(t, signature, faceMatchingSignature(t, s))
	require.NoError(t, s.ReplaceFaceSuggestions(ctx, storetest.FaceMatchingSnapshot(t, s), []photostore.PersonMatchCandidate{group}))
	require.Equal(t, signature, faceMatchingSignature(t, s))
	page, _, err := s.FaceCandidates(ctx, nil, 24, 0)
	require.NoError(t, err)
	require.Len(t, page, 1)
	captured := storetest.FaceMatchingSnapshot(t, s)
	signature = captured.Signature
	decided, err := s.DecidePersonCandidate(ctx, nil, peoplestore.CandidateDecision{CandidateID: page[0].CandidateID, ExpectedRevision: page[0].Revision, Action: "reject", FaceOnly: true})
	require.NoError(t, err)
	require.NotEqual(t, signature, faceMatchingSignature(t, s))
	require.ErrorIs(t, s.ReplaceFaceSuggestions(ctx, captured, nil), corestore.ErrStaleRevision)
	require.NoError(t, s.ReplaceFaceSuggestions(ctx, storetest.FaceMatchingSnapshot(t, s), []photostore.PersonMatchCandidate{group}))
	retained, _, err := s.PersonCandidates(ctx, "rejected", 24, 0)
	require.NoError(t, err)
	require.Len(t, retained, 1)
	require.Equal(t, retained[0].EvidenceSHA256, decided.EvidenceSHA256)
}

func TestFaceCandidateConfirmationHonorsCurrentFaceDecisions(t *testing.T) {
	t.Parallel()
	for _, action := range []string{"dismiss", "reject"} {
		t.Run(action, func(t *testing.T) {
			t.Parallel()
			s := storetest.New(t)
			ctx := t.Context()
			pair := storetest.FaceCandidatePair(t, s)
			person, err := s.CreatePerson(ctx, "Ada", "operator")
			require.NoError(t, err)
			group, err := photostore.NewFaceCandidate([]photostore.FaceSuggestionFace{{PhotoFace: pair.First}, {PhotoFace: pair.Second}}, person.PersonID, person.DisplayName)
			require.NoError(t, err)
			require.NoError(t, s.ReplaceFaceSuggestions(ctx, storetest.FaceMatchingSnapshot(t, s), []photostore.PersonMatchCandidate{group}))
			decisionPerson := person.PersonID
			if action == "dismiss" {
				decisionPerson = ""
			}
			storetest.DecideFaceForTest(t, s, pair.Node, pair.First.FaceID, decisionPerson, action)
			page, _, err := s.FaceCandidates(ctx, nil, 24, 0)
			require.NoError(t, err)
			require.Len(t, page, 1)
			require.Len(t, page[0].Faces, 1)
			decision := peoplestore.CandidateDecision{CandidateID: page[0].CandidateID, ExpectedRevision: page[0].Revision, FaceOnly: true, Action: "link", PersonID: person.PersonID}
			_, err = s.DecidePersonCandidate(ctx, nil, decision)
			require.NoError(t, err)
			faces, _, _, err := storetest.PhotoFacePersonNames(ctx, s, pair.Node.CurrentVersionID)
			require.NoError(t, err)
			for _, face := range faces {
				if face.FaceID == pair.First.FaceID {
					require.Empty(t, face.AssertionID, "confirmation must honor the face omitted from review")
				} else {
					require.NotEmpty(t, face.AssertionID)
				}
			}
		})
	}
}

func TestFaceCandidateConfirmationUsesSelectedFaces(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	pair := storetest.FaceCandidateGroup(t, s)
	node, first, second, group := pair.Node, pair.First, pair.Second, pair.Group
	require.NoError(t, s.ReplaceFaceSuggestions(ctx, storetest.FaceMatchingSnapshot(t, s), []photostore.PersonMatchCandidate{group}))
	page, _, err := s.FaceCandidates(ctx, nil, 24, 0)
	require.NoError(t, err)
	decision := peoplestore.CandidateDecision{CandidateID: page[0].CandidateID, ExpectedRevision: page[0].Revision, FaceOnly: true, Action: "new_person", DisplayName: "Ada", FaceIDs: []string{uuid.New().String()}}
	_, err = s.DecidePersonCandidate(ctx, nil, decision)
	require.ErrorIs(t, err, photostore.ErrInvalidPerson)
	decision.FaceIDs = []string{second.FaceID, second.FaceID}
	_, err = s.DecidePersonCandidate(ctx, nil, decision)
	require.ErrorIs(t, err, photostore.ErrInvalidPerson)
	decision.FaceIDs = []string{second.FaceID}
	saved, err := s.DecidePersonCandidate(ctx, nil, decision)
	require.NoError(t, err)
	require.NoError(t, s.ReplaceFaceSuggestions(ctx, storetest.FaceMatchingSnapshot(t, s), []photostore.PersonMatchCandidate{group}))
	retained, _, err := s.PersonCandidates(ctx, "linked", 24, 0)
	require.NoError(t, err)
	require.Len(t, retained, 1)
	require.Equal(t, saved.Revision, retained[0].Revision)
	require.Equal(t, saved.DecidedPersonID, retained[0].DecidedPersonID)
	faces, assertions, _, err := storetest.PhotoFacePersonNames(ctx, s, node.CurrentVersionID)
	require.NoError(t, err)
	require.Len(t, assertions, 1)
	for _, f := range faces {
		if f.FaceID == first.FaceID {
			require.Empty(t, f.AssertionID)
			require.False(t, f.Dismissed)
			_, err = s.DecidePhotoFace(ctx, node.CurrentVersionID, photostore.PhotoFaceDecisionRequest{FaceID: f.FaceID, Revision: f.Revision, Action: "name", PersonID: saved.DecidedPersonID})
			require.NoError(t, err)
		} else {
			require.Equal(t, assertions[0].AssertionID, f.AssertionID)
		}
	}
	require.NoError(t, s.ValidateMetadata(ctx))
}

func TestFaceCandidatePersonVisibilityAndCurrentName(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	person, err := s.CreatePerson(ctx, "Old Name", "operator")
	require.NoError(t, err)
	hidden, _ := storetest.FaceForDecisionTest(t, s, person.PersonID)
	visible := storetest.BrowsePhotoNode(t, s, "library.jpg", storetest.FakeHash("f2"), "image/jpeg")
	face, _, err := s.CreatePhotoFace(ctx, visible.CurrentVersionID, uuid.New().String(), document.FaceBox{Width: .2, Height: .2}, "")
	require.NoError(t, err)
	candidate, err := photostore.NewFaceCandidate([]photostore.FaceSuggestionFace{{PhotoFace: face}}, person.PersonID, person.DisplayName)
	require.NoError(t, err)
	require.NoError(t, s.ReplaceFaceSuggestions(ctx, storetest.FaceMatchingSnapshot(t, s), []photostore.PersonMatchCandidate{candidate}))
	require.NoError(t, s.SetupPhotoHidden(ctx, "synthetic-passcode"))
	asset, err := s.PhotoAssetForNode(ctx, hidden.ID)
	require.NoError(t, err)
	_, err = s.SetPhotoAssetHidden(ctx, asset.ID, asset.Revision, true)
	require.NoError(t, err)
	rows, total, err := s.FaceCandidates(ctx, nil, 24, 0)
	require.NoError(t, err)
	require.Empty(t, rows)
	require.Zero(t, total)
	token, _, err := s.UnlockPhotoHidden(ctx, "synthetic-passcode")
	require.NoError(t, err)
	unlocked := photostore.WithPhotoHiddenToken(ctx, token)
	rows, total, err = s.FaceCandidates(unlocked, nil, 24, 0)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.EqualValues(t, 1, total)
	renamed, err := s.UpdatePerson(unlocked, person.PersonID, person.Revision, "New Name")
	require.NoError(t, err)
	require.NoError(t, s.ReplaceFaceSuggestions(ctx, storetest.FaceMatchingSnapshot(t, s), []photostore.PersonMatchCandidate{candidate}))
	rows, _, err = s.FaceCandidates(unlocked, nil, 24, 0)
	require.NoError(t, err)
	require.Equal(t, renamed.DisplayName, rows[0].DisplayName)
	survivor, err := s.CreatePerson(unlocked, "Survivor", "operator")
	require.NoError(t, err)
	_, err = s.MergePersons(unlocked, survivor.PersonID, renamed.PersonID, uuid.New().String(), survivor.Revision, renamed.Revision)
	require.NoError(t, err)
	// Rebuilding an old match resolves its retired person before retaining it.
	merged, err := photostore.NewFaceCandidate([]photostore.FaceSuggestionFace{{PhotoFace: face}}, renamed.PersonID, "Old Name")
	require.NoError(t, err)
	require.NoError(t, s.ReplaceFaceSuggestions(ctx, storetest.FaceMatchingSnapshot(t, s), []photostore.PersonMatchCandidate{merged}))
	rows, _, err = s.FaceCandidates(unlocked, nil, 24, 0)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, survivor.PersonID, rows[0].SuggestedPersonID)
	require.Equal(t, survivor.DisplayName, rows[0].DisplayName)
}

func checkFaceCandidateCatalogReads(t *testing.T, postgres bool) {
	t.Helper()
	var s *store.Store
	if postgres {
		s = storetest.NewPostgresQueryStore(t)
	} else {
		s = storetest.New(t)
	}
	ctx := t.Context()
	pair := storetest.FaceCandidateGroup(t, s)
	node := pair.Node
	require.NoError(t, s.ReplaceFaceSuggestions(ctx, storetest.FaceMatchingSnapshot(t, s), []photostore.PersonMatchCandidate{pair.Group}))
	rows, _, err := s.PersonCandidates(ctx, "open", 24, 0)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	page, total, err := s.FaceCandidates(ctx, nil, 24, 0)
	require.NoError(t, err)
	require.EqualValues(t, 1, total)
	require.Len(t, page, 1)
	require.Equal(t, rows[0].CandidateID, page[0].CandidateID)
	require.Len(t, page[0].Faces, 4)
	asset, err := s.PhotoAssetForNode(ctx, node.ID)
	require.NoError(t, err)
	asset, err = s.SetPhotoAssetExcluded(ctx, asset.ID, asset.Revision, true)
	require.NoError(t, err)
	page, total, err = s.FaceCandidates(ctx, nil, 24, 0)
	require.NoError(t, err)
	// The offered group stays listed with the faces from its other two photos.
	require.EqualValues(t, 1, total)
	require.Len(t, page, 1)
	require.Len(t, page[0].Faces, 2)
	_, err = s.SetPhotoAssetExcluded(ctx, asset.ID, asset.Revision, false)
	require.NoError(t, err)
	page, total, err = s.FaceCandidates(ctx, nil, 24, 0)
	require.NoError(t, err)
	require.Len(t, page, 1)
	require.EqualValues(t, 1, total)
	require.Len(t, page[0].Faces, 4)
	for _, gone := range []corestore.Node{node, pair.OtherNodes[0]} {
		_, _, err = s.Trash(ctx, gone.ID, corestore.UnconditionalRev)
		require.NoError(t, err)
	}
	page, total, err = s.FaceCandidates(ctx, nil, 24, 0)
	require.NoError(t, err)
	require.Empty(t, page)
	require.Zero(t, total)
}

func faceMatchingSignature(t *testing.T, s *store.Store) string {
	t.Helper()
	return storetest.FaceMatchingSnapshot(t, s).Signature
}

func TestFaceCandidateCover(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	person, err := s.CreatePerson(ctx, "Ada", "operator")
	require.NoError(t, err)
	var faces []photostore.FaceSuggestionFace
	for i, name := range []string{"small.jpg", "large.jpg", "medium.jpg"} {
		node := storetest.BrowsePhotoNode(t, s, name, storetest.FakeHash("a1"), "image/jpeg")
		width := []float64{.1, .5, .3}[i]
		id := "00000000-0000-4000-8000-00000000000" + strconv.Itoa(i+1)
		face, _, err := s.CreatePhotoFace(ctx, node.CurrentVersionID, id, document.FaceBox{Width: width, Height: .3}, "")
		require.NoError(t, err)
		faces = append(faces, photostore.FaceSuggestionFace{PhotoFace: face})
	}
	unnamed, err := photostore.NewFaceCandidate(faces, "", "")
	require.NoError(t, err)
	named, err := photostore.NewFaceCandidate(faces, person.PersonID, person.DisplayName)
	require.NoError(t, err)
	require.NoError(t, s.ReplaceFaceSuggestions(ctx, storetest.FaceMatchingSnapshot(t, s), []photostore.PersonMatchCandidate{unnamed, named}))
	page, total, err := s.FaceCandidates(ctx, nil, 24, 0)
	require.NoError(t, err)
	require.EqualValues(t, 2, total)
	require.Len(t, page, 2)
	for _, group := range page {
		require.Len(t, group.Faces, 3)
		if group.SuggestedPersonID == "" {
			require.Equal(t, faces[1].FaceID, group.Faces[0].FaceID)
		} else {
			require.Equal(t, faces[0].FaceID, group.Faces[0].FaceID)
		}
	}
}

func TestFaceSuggestionsExpandTwoPhotoCards(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	var faces []photostore.FaceSuggestionFace
	for i := range 4 {
		node := storetest.BrowsePhotoNode(t, s, strconv.Itoa(i)+".jpg", storetest.FakeHash("a1"), "image/jpeg")
		face, _, err := s.CreatePhotoFace(ctx, node.CurrentVersionID, uuid.New().String(), document.FaceBox{Width: .2, Height: .2}, "")
		require.NoError(t, err)
		faces = append(faces, photostore.FaceSuggestionFace{PhotoFace: face})
	}
	var pairs []photostore.PersonMatchCandidate
	for pair := range slices.Chunk(faces, 2) {
		card, err := photostore.NewFaceCandidate(pair, "", "")
		require.NoError(t, err)
		pairs = append(pairs, card)
	}
	require.NoError(t, s.ReplaceFaceSuggestions(ctx, storetest.FaceMatchingSnapshot(t, s), pairs))
	full, err := photostore.NewFaceCandidate(faces, "", "")
	require.NoError(t, err)
	require.NoError(t, s.ReplaceFaceSuggestions(ctx, storetest.FaceMatchingSnapshot(t, s), []photostore.PersonMatchCandidate{full}))
	page, _, err := s.FaceCandidates(ctx, nil, 24, 0)
	require.NoError(t, err)
	require.True(t, slices.ContainsFunc(page, func(card photostore.FaceCandidate) bool { return len(card.Faces) == 4 }))
}

func TestFaceSuggestionsRegroupAfterExclusions(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	var faces []photostore.FaceSuggestionFace
	var exclude []int64
	for i := range 9 {
		node := storetest.BrowsePhotoNode(t, s, strconv.Itoa(i)+".jpg", storetest.FakeHash("a1"), "image/jpeg")
		if i%3 != 0 {
			exclude = append(exclude, node.ID)
		}
		face, _, err := s.CreatePhotoFace(ctx, node.CurrentVersionID, uuid.New().String(), document.FaceBox{Width: .2, Height: .2}, "")
		require.NoError(t, err)
		faces = append(faces, photostore.FaceSuggestionFace{PhotoFace: face})
	}
	var original []photostore.PersonMatchCandidate
	for group := range slices.Chunk(faces, 3) {
		card, err := photostore.NewFaceCandidate(group, "", "")
		require.NoError(t, err)
		original = append(original, card)
	}
	require.NoError(t, s.ReplaceFaceSuggestions(ctx, storetest.FaceMatchingSnapshot(t, s), original))
	for _, id := range exclude {
		asset, err := s.PhotoAssetForNode(ctx, id)
		require.NoError(t, err)
		_, err = s.SetPhotoAssetExcluded(ctx, asset.ID, asset.Revision, true)
		require.NoError(t, err)
	}
	card, err := photostore.NewFaceCandidate([]photostore.FaceSuggestionFace{faces[0], faces[3], faces[6]}, "", "")
	require.NoError(t, err)
	require.NoError(t, s.ReplaceFaceSuggestions(ctx, storetest.FaceMatchingSnapshot(t, s), []photostore.PersonMatchCandidate{card}))
	page, _, err := s.FaceCandidates(ctx, nil, 24, 0)
	require.NoError(t, err)
	require.Len(t, page, 1)
	require.Len(t, page[0].Faces, 3)
}

func TestOpenUnnamedFaceCandidateKeepsTwoReviewablePhotos(t *testing.T) {
	t.Parallel()
	for _, action := range []string{"name", "dismiss"} {
		t.Run(action, func(t *testing.T) {
			t.Parallel()
			s := storetest.New(t)
			ctx := t.Context()
			pair := storetest.FaceCandidateGroup(t, s)
			require.NoError(t, s.ReplaceFaceSuggestions(ctx, storetest.FaceMatchingSnapshot(t, s), []photostore.PersonMatchCandidate{pair.Group}))
			personID := ""
			if action == "name" {
				person, err := s.CreatePerson(ctx, "Synthetic person", "operator")
				require.NoError(t, err)
				personID = person.PersonID
			}
			storetest.DecideFaceForTest(t, s, pair.OtherNodes[0], pair.Faces[2].FaceID, personID, action)
			page, total, err := s.FaceCandidates(ctx, nil, 1, 0)
			require.NoError(t, err)
			require.EqualValues(t, 1, total)
			require.Len(t, page, 1)
			require.Len(t, page[0].Faces, 3)
		})
	}
}

func TestFaceSnapshotPublicationSkipsRetiredTarget(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	pair := storetest.FaceCandidateGroup(t, s)
	person, err := s.CreatePerson(ctx, "Ada", "operator")
	require.NoError(t, err)
	face, _, err := s.CreatePhotoFace(ctx, pair.Node.CurrentVersionID, uuid.New().String(), document.FaceBox{Y: .5, Width: .2, Height: .2}, "")
	require.NoError(t, err)
	named, err := photostore.NewFaceCandidate([]photostore.FaceSuggestionFace{{PhotoFace: face}}, person.PersonID, person.DisplayName)
	require.NoError(t, err)
	_, err = s.RetirePerson(ctx, person.PersonID, person.Revision)
	require.NoError(t, err)
	require.NoError(t, s.ReplaceFaceSuggestions(ctx, storetest.FaceMatchingSnapshot(t, s), []photostore.PersonMatchCandidate{named, pair.Group}))
	page, _, err := s.FaceCandidates(ctx, nil, 24, 0)
	require.NoError(t, err)
	require.Len(t, page, 1)
	require.Empty(t, page[0].SuggestedPersonID)
}

func TestRejectedGroupPruningDoesNotRejectSurvivingFace(t *testing.T) {
	t.Parallel()
	for _, named := range []bool{false, true} {
		t.Run("named="+strconv.FormatBool(named), func(t *testing.T) {
			t.Parallel()
			s := storetest.New(t)
			ctx := t.Context()
			firstNode, first := storetest.FaceForDecisionTest(t, s, "")
			secondNode := storetest.BrowsePhotoNode(t, s, "survivor.jpg", storetest.FakeHash("b2"), "image/jpeg")
			second, _, err := s.CreatePhotoFace(ctx, secondNode.CurrentVersionID, uuid.New().String(), document.FaceBox{Width: .2, Height: .2}, "")
			require.NoError(t, err)
			personID, name := "", ""
			if named {
				person, err := s.CreatePerson(ctx, "Ada", "operator")
				require.NoError(t, err)
				personID, name = person.PersonID, person.DisplayName
			}
			thirdNode := storetest.BrowsePhotoNode(t, s, "third.jpg", storetest.FakeHash("d4"), "image/jpeg")
			third, _, err := s.CreatePhotoFace(ctx, thirdNode.CurrentVersionID, uuid.New().String(), document.FaceBox{Width: .2, Height: .2}, "")
			require.NoError(t, err)
			group, err := photostore.NewFaceCandidate([]photostore.FaceSuggestionFace{{PhotoFace: first}, {PhotoFace: second}, {PhotoFace: third}}, personID, name)
			require.NoError(t, err)
			require.NoError(t, s.ReplaceFaceSuggestions(ctx, storetest.FaceMatchingSnapshot(t, s), []photostore.PersonMatchCandidate{group}))
			page, _, err := s.FaceCandidates(ctx, nil, 24, 0)
			require.NoError(t, err)
			require.Len(t, page, 1)
			rejected, err := s.DecidePersonCandidate(ctx, nil, peoplestore.CandidateDecision{CandidateID: page[0].CandidateID, ExpectedRevision: page[0].Revision, Action: "reject", FaceOnly: true})
			require.NoError(t, err)
			updated, _, err := s.ReplaceContent(ctx, firstNode.ID, firstNode.Revision, storetest.FakeHash("c3"), 20, "image/jpeg")
			require.NoError(t, err)
			pruned, err := s.PruneContentVersions(ctx, firstNode.ID, updated.Revision, store.VersionPruneSelector{AllPrior: true}, true)
			require.NoError(t, err)
			require.Equal(t, 1, pruned.DeletedVersions)
			faces, _, _, err := storetest.PhotoFacePersonNames(ctx, s, secondNode.CurrentVersionID)
			require.NoError(t, err)
			require.Len(t, faces, 1)
			require.Empty(t, faces[0].RejectedPersonIDs)
			require.False(t, faces[0].Dismissed)
			retained, _, err := s.PersonCandidates(ctx, "rejected", 24, 0)
			require.NoError(t, err)
			require.Len(t, retained, 1)
			require.Equal(t, rejected.EvidenceSHA256, retained[0].EvidenceSHA256)
			require.EqualValues(t, 3, retained[0].OccurrenceCount)
		})
	}
}

func TestExactGroupRejectionAllowsMemberPersonMerge(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	pair := storetest.FaceCandidatePair(t, s)
	ada, err := s.CreatePerson(ctx, "Ada", "operator")
	require.NoError(t, err)
	beth, err := s.CreatePerson(ctx, "Beth", "operator")
	require.NoError(t, err)
	group, err := photostore.NewFaceCandidate([]photostore.FaceSuggestionFace{{PhotoFace: pair.First}, {PhotoFace: pair.Second}}, ada.PersonID, ada.DisplayName)
	require.NoError(t, err)
	require.NoError(t, s.ReplaceFaceSuggestions(ctx, storetest.FaceMatchingSnapshot(t, s), []photostore.PersonMatchCandidate{group}))
	page, _, err := s.FaceCandidates(ctx, nil, 24, 0)
	require.NoError(t, err)
	require.Len(t, page, 1)
	_, err = s.DecidePersonCandidate(ctx, nil, peoplestore.CandidateDecision{CandidateID: page[0].CandidateID, ExpectedRevision: page[0].Revision, Action: "reject", FaceOnly: true})
	require.NoError(t, err)
	storetest.DecideFaceForTest(t, s, pair.Node, pair.First.FaceID, beth.PersonID, "name")
	_, err = s.MergePersons(ctx, ada.PersonID, beth.PersonID, uuid.New().String(), ada.Revision, beth.Revision)
	require.NoError(t, err, "rejecting a pair for Ada does not reject an individual member for Ada")
}

type noopRenditionBlobReader struct{}

func (noopRenditionBlobReader) OpenStreamContext(context.Context, string) (packstore.VerifiedReadCloser, int64, error) {
	return nil, 0, os.ErrNotExist
}

// TestDecidePersonCandidateColdSQLiteStoreDoesNotDeadlock verifies that
// calling DecidePersonCandidate with a non-nil blob reader, locked hidden
// photos, a named face candidate, and a published face index on a freshly
// reopened SQLite store opens and reads the face index inside the write
// transaction without deadlocking on s.writeDB.
func TestDecidePersonCandidateColdSQLiteStoreDoesNotDeadlock(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "vault.db")
	s, err := store.Open(ctx, dbPath, corestore.DefaultSQLiteDriver())
	require.NoError(t, err)
	candidate, _ := storetest.SeedDecidePersonCandidateWithPublishedFaceIndex(t, s, noopRenditionBlobReader{})
	require.NoError(t, s.Close())

	// Reopen a cold Store and immediately decide the named candidate with a
	// bounded context and a blob reader that returns ErrNotExist, proving
	// authorizedFaceCandidatesTx opened and read the published face index
	// inside the write transaction without deadlocking.
	reopened, err := store.Open(ctx, dbPath, corestore.DefaultSQLiteDriver())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	const coldDecideTimeout = 10 * time.Second
	decideCtx, cancel := context.WithTimeout(ctx, coldDecideTimeout)
	defer cancel()
	decided, err := reopened.DecidePersonCandidate(decideCtx, noopRenditionBlobReader{}, peoplestore.CandidateDecision{
		CandidateID:      candidate.CandidateID,
		ExpectedRevision: candidate.Revision,
		Action:           "reject",
		FaceOnly:         true,
	})
	require.NoError(t, err)
	require.Equal(t, "rejected", decided.State)
}
