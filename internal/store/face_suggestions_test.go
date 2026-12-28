package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json/v2"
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
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/kit/packstore"
)

func TestFaceCandidateRejectionAfterSourceUnavailable(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"named", "unnamed"} {
		for _, change := range []string{"excluded", "replaced", "trashed"} {
			for _, restore := range []bool{false, true} {
				t.Run(kind+"/"+change+"/restored="+strconv.FormatBool(restore), func(t *testing.T) {
					t.Parallel()
					s := newTestStore(t)
					ctx := t.Context()
					var nodes []corestore.Node
					var faces []photostore.FaceSuggestionFace
					for _, name := range []string{"a.jpg", "b.jpg", "c.jpg", "d.jpg"} {
						node := browsePhotoNode(t, s, name, fakeHash("a1"), "image/jpeg")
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
					require.NoError(t, s.ReplaceFaceSuggestions(ctx, faceMatchingSnapshot(t, s), []photostore.PersonMatchCandidate{group}))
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
						_, _, err = s.ReplaceContent(ctx, nodes[0].ID, nodes[0].Revision, fakeHash("b2"), 8, "image/jpeg")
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
						catalog = newTestStore(t)
						require.NoError(t, catalog.ImportMetadata(ctx, &backup))
					}
					remaining, err := photostore.NewFaceCandidate(faces[1:], personID, name)
					require.NoError(t, err)
					require.NoError(t, catalog.ReplaceFaceSuggestions(ctx, faceMatchingSnapshot(t, catalog), []photostore.PersonMatchCandidate{remaining}))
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
	s := newTestStore(t)
	ctx := t.Context()
	nodes := []corestore.Node{browsePhotoNode(t, s, "a.jpg", fakeHash("a1"), "image/jpeg"), browsePhotoNode(t, s, "b.jpg", fakeHash("b2"), "image/jpeg"), browsePhotoNode(t, s, "c.jpg", fakeHash("c3"), "image/jpeg"), browsePhotoNode(t, s, "d.jpg", fakeHash("d4"), "image/jpeg")}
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
	require.NoError(t, s.ReplaceFaceSuggestions(ctx, faceMatchingSnapshot(t, s), []photostore.PersonMatchCandidate{group}))
	decideFaceForTest(t, s, nodes[3], faces[0].FaceID, "", "dismiss")
	page, _, err := s.FaceCandidates(ctx, nil, 24, 0)
	require.NoError(t, err)
	require.Len(t, page, 1)
	_, err = s.DecidePersonCandidate(ctx, nil, peoplestore.CandidateDecision{CandidateID: page[0].CandidateID, ExpectedRevision: page[0].Revision, Action: "reject", FaceOnly: true})
	require.NoError(t, err)
	remaining, err := photostore.NewFaceCandidate(faces[1:], "", "")
	require.NoError(t, err)
	require.NoError(t, s.ReplaceFaceSuggestions(ctx, faceMatchingSnapshot(t, s), []photostore.PersonMatchCandidate{remaining}))
	page, _, err = s.FaceCandidates(ctx, nil, 24, 0)
	require.NoError(t, err)
	require.Empty(t, page)
}

type faceCandidateGroupFixture struct {
	node          corestore.Node
	first, second processingstore.PhotoFace
	otherNodes    []corestore.Node
	faces         []photostore.FaceSuggestionFace
	group         photostore.PersonMatchCandidate
}

func faceCandidatePair(t *testing.T, s *Store) faceCandidateGroupFixture {
	t.Helper()
	node, first := faceForDecisionTest(t, s, "")
	second, _, err := s.CreatePhotoFace(t.Context(), node.CurrentVersionID, uuid.New().String(), document.FaceBox{X: .5, Width: .2, Height: .2}, "")
	require.NoError(t, err)
	return faceCandidateGroupFixture{node: node, first: first, second: second, faces: []photostore.FaceSuggestionFace{{PhotoFace: first}, {PhotoFace: second}}}
}

func faceCandidateGroup(t *testing.T, s *Store) faceCandidateGroupFixture {
	t.Helper()
	pair := faceCandidatePair(t, s)
	var err error
	for _, name := range []string{"second.jpg", "third.jpg"} {
		other := browsePhotoNode(t, s, name, fakeHash("b2"), "image/jpeg")
		face, _, err := s.CreatePhotoFace(t.Context(), other.CurrentVersionID, uuid.New().String(), document.FaceBox{Width: .2, Height: .2}, "")
		require.NoError(t, err)
		pair.otherNodes = append(pair.otherNodes, other)
		pair.faces = append(pair.faces, photostore.FaceSuggestionFace{PhotoFace: face})
	}
	pair.group, err = photostore.NewFaceCandidate(pair.faces, "", "")
	require.NoError(t, err)
	return pair
}

func TestFaceConfirmedGroupReturnsAfterRetraction(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	pair := faceCandidateGroup(t, s)
	node, first, second, group := pair.node, pair.first, pair.second, pair.group
	require.NoError(t, s.ReplaceFaceSuggestions(ctx, faceMatchingSnapshot(t, s), []photostore.PersonMatchCandidate{group}))
	page, _, err := s.FaceCandidates(ctx, nil, 24, 0)
	require.NoError(t, err)
	require.Len(t, page, 1)
	_, err = s.DecidePersonCandidate(ctx, nil, peoplestore.CandidateDecision{CandidateID: page[0].CandidateID, ExpectedRevision: page[0].Revision, Action: "new_person", DisplayName: "Ada", FaceOnly: true})
	require.NoError(t, err)
	decideFaceForTest(t, s, node, first.FaceID, "", "retract")
	decideFaceForTest(t, s, node, second.FaceID, "", "retract")
	for i, other := range pair.otherNodes {
		decideFaceForTest(t, s, other, pair.faces[i+2].FaceID, "", "retract")
	}
	require.NoError(t, s.ReplaceFaceSuggestions(ctx, faceMatchingSnapshot(t, s), []photostore.PersonMatchCandidate{group}))
	page, _, err = s.FaceCandidates(ctx, nil, 24, 0)
	require.NoError(t, err)
	require.Len(t, page, 1)
	require.NoError(t, s.ValidateMetadata(ctx))
}

func TestFaceSuggestionsAtomicNameAndRejection(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"new person", "existing", "reject"} {
		t.Run(mode, func(t *testing.T) {
			s := newTestStore(t)
			ctx := t.Context()
			pair := faceCandidateGroup(t, s)
			node, input := pair.node, pair.group
			require.NoError(t, s.ReplaceFaceSuggestions(ctx, faceMatchingSnapshot(t, s), []photostore.PersonMatchCandidate{input}))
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
			faces, assertions, _, err := s.PhotoFacePersonNames(ctx, node.CurrentVersionID)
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
	s := newTestStore(t)
	ctx := t.Context()
	group := faceCandidateGroup(t, s).group
	signature := faceMatchingSignature(t, s)
	_, err := s.CreateFile(ctx, s.RootID(), "unrelated.txt", fakeHash("e1"), 12, "text/plain")
	require.NoError(t, err)
	require.Equal(t, signature, faceMatchingSignature(t, s))
	require.NoError(t, s.ReplaceFaceSuggestions(ctx, faceMatchingSnapshot(t, s), []photostore.PersonMatchCandidate{group}))
	require.Equal(t, signature, faceMatchingSignature(t, s))
	page, _, err := s.FaceCandidates(ctx, nil, 24, 0)
	require.NoError(t, err)
	require.Len(t, page, 1)
	captured := faceMatchingSnapshot(t, s)
	signature = captured.Signature
	decided, err := s.DecidePersonCandidate(ctx, nil, peoplestore.CandidateDecision{CandidateID: page[0].CandidateID, ExpectedRevision: page[0].Revision, Action: "reject", FaceOnly: true})
	require.NoError(t, err)
	require.NotEqual(t, signature, faceMatchingSignature(t, s))
	require.ErrorIs(t, s.ReplaceFaceSuggestions(ctx, captured, nil), corestore.ErrStaleRevision)
	require.NoError(t, s.ReplaceFaceSuggestions(ctx, faceMatchingSnapshot(t, s), []photostore.PersonMatchCandidate{group}))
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
			s := newTestStore(t)
			ctx := t.Context()
			pair := faceCandidatePair(t, s)
			person, err := s.CreatePerson(ctx, "Ada", "operator")
			require.NoError(t, err)
			group, err := photostore.NewFaceCandidate([]photostore.FaceSuggestionFace{{PhotoFace: pair.first}, {PhotoFace: pair.second}}, person.PersonID, person.DisplayName)
			require.NoError(t, err)
			require.NoError(t, s.ReplaceFaceSuggestions(ctx, faceMatchingSnapshot(t, s), []photostore.PersonMatchCandidate{group}))
			decisionPerson := person.PersonID
			if action == "dismiss" {
				decisionPerson = ""
			}
			decideFaceForTest(t, s, pair.node, pair.first.FaceID, decisionPerson, action)
			page, _, err := s.FaceCandidates(ctx, nil, 24, 0)
			require.NoError(t, err)
			require.Len(t, page, 1)
			require.Len(t, page[0].Faces, 1)
			decision := peoplestore.CandidateDecision{CandidateID: page[0].CandidateID, ExpectedRevision: page[0].Revision, FaceOnly: true, Action: "link", PersonID: person.PersonID}
			_, err = s.DecidePersonCandidate(ctx, nil, decision)
			require.NoError(t, err)
			faces, _, _, err := s.PhotoFacePersonNames(ctx, pair.node.CurrentVersionID)
			require.NoError(t, err)
			for _, face := range faces {
				if face.FaceID == pair.first.FaceID {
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
	s := newTestStore(t)
	ctx := t.Context()
	pair := faceCandidateGroup(t, s)
	node, first, second, group := pair.node, pair.first, pair.second, pair.group
	require.NoError(t, s.ReplaceFaceSuggestions(ctx, faceMatchingSnapshot(t, s), []photostore.PersonMatchCandidate{group}))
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
	require.NoError(t, s.ReplaceFaceSuggestions(ctx, faceMatchingSnapshot(t, s), []photostore.PersonMatchCandidate{group}))
	retained, _, err := s.PersonCandidates(ctx, "linked", 24, 0)
	require.NoError(t, err)
	require.Len(t, retained, 1)
	require.Equal(t, saved.Revision, retained[0].Revision)
	require.Equal(t, saved.DecidedPersonID, retained[0].DecidedPersonID)
	faces, assertions, _, err := s.PhotoFacePersonNames(ctx, node.CurrentVersionID)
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
	s := newTestStore(t)
	ctx := t.Context()
	person, err := s.CreatePerson(ctx, "Old Name", "operator")
	require.NoError(t, err)
	hidden, _ := faceForDecisionTest(t, s, person.PersonID)
	visible := browsePhotoNode(t, s, "library.jpg", fakeHash("f2"), "image/jpeg")
	face, _, err := s.CreatePhotoFace(ctx, visible.CurrentVersionID, uuid.New().String(), document.FaceBox{Width: .2, Height: .2}, "")
	require.NoError(t, err)
	candidate, err := photostore.NewFaceCandidate([]photostore.FaceSuggestionFace{{PhotoFace: face}}, person.PersonID, person.DisplayName)
	require.NoError(t, err)
	require.NoError(t, s.ReplaceFaceSuggestions(ctx, faceMatchingSnapshot(t, s), []photostore.PersonMatchCandidate{candidate}))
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
	require.NoError(t, s.ReplaceFaceSuggestions(ctx, faceMatchingSnapshot(t, s), []photostore.PersonMatchCandidate{candidate}))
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
	require.NoError(t, s.ReplaceFaceSuggestions(ctx, faceMatchingSnapshot(t, s), []photostore.PersonMatchCandidate{merged}))
	rows, _, err = s.FaceCandidates(unlocked, nil, 24, 0)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, survivor.PersonID, rows[0].SuggestedPersonID)
	require.Equal(t, survivor.DisplayName, rows[0].DisplayName)
}

func checkFaceCandidateCatalogReads(t *testing.T, postgres bool) {
	t.Helper()
	var s *Store
	if postgres {
		s = newPostgresQueryStore(t)
	} else {
		s = newTestStore(t)
	}
	ctx := t.Context()
	pair := faceCandidateGroup(t, s)
	node := pair.node
	require.NoError(t, s.ReplaceFaceSuggestions(ctx, faceMatchingSnapshot(t, s), []photostore.PersonMatchCandidate{pair.group}))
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
	for _, gone := range []corestore.Node{node, pair.otherNodes[0]} {
		_, _, err = s.Trash(ctx, gone.ID, corestore.UnconditionalRev)
		require.NoError(t, err)
	}
	page, total, err = s.FaceCandidates(ctx, nil, 24, 0)
	require.NoError(t, err)
	require.Empty(t, page)
	require.Zero(t, total)
}

func faceMatchingSignature(t *testing.T, s *Store) string {
	t.Helper()
	return faceMatchingSnapshot(t, s).Signature
}

func faceMatchingSnapshot(t *testing.T, s *Store) photostore.FaceMatchingSnapshot {
	t.Helper()
	snapshot, err := s.FaceMatchingInputs(t.Context())
	require.NoError(t, err)
	return snapshot
}

func TestFaceCandidateCover(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	person, err := s.CreatePerson(ctx, "Ada", "operator")
	require.NoError(t, err)
	var faces []photostore.FaceSuggestionFace
	for i, name := range []string{"small.jpg", "large.jpg", "medium.jpg"} {
		node := browsePhotoNode(t, s, name, fakeHash("a1"), "image/jpeg")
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
	require.NoError(t, s.ReplaceFaceSuggestions(ctx, faceMatchingSnapshot(t, s), []photostore.PersonMatchCandidate{unnamed, named}))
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
	s := newTestStore(t)
	ctx := t.Context()
	var faces []photostore.FaceSuggestionFace
	for i := range 4 {
		node := browsePhotoNode(t, s, strconv.Itoa(i)+".jpg", fakeHash("a1"), "image/jpeg")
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
	require.NoError(t, s.ReplaceFaceSuggestions(ctx, faceMatchingSnapshot(t, s), pairs))
	full, err := photostore.NewFaceCandidate(faces, "", "")
	require.NoError(t, err)
	require.NoError(t, s.ReplaceFaceSuggestions(ctx, faceMatchingSnapshot(t, s), []photostore.PersonMatchCandidate{full}))
	page, _, err := s.FaceCandidates(ctx, nil, 24, 0)
	require.NoError(t, err)
	require.True(t, slices.ContainsFunc(page, func(card photostore.FaceCandidate) bool { return len(card.Faces) == 4 }))
}

func checkHiddenFaceCardCoverage(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	require.NoError(t, s.SetupPhotoHidden(ctx, "synthetic-passcode"))
	var faces []photostore.FaceSuggestionFace
	var hiddenNodeID int64
	for i := range 4 {
		node := browsePhotoNode(t, s, strconv.Itoa(i)+".jpg", fakeHash("a1"), "image/jpeg")
		face, _, err := s.CreatePhotoFace(ctx, node.CurrentVersionID, uuid.New().String(), document.FaceBox{Width: .2, Height: .2}, "")
		require.NoError(t, err)
		faces = append(faces, photostore.FaceSuggestionFace{PhotoFace: face})
		hiddenNodeID = node.ID
	}
	full, err := photostore.NewFaceCandidate(faces, "", "")
	require.NoError(t, err)
	require.NoError(t, s.ReplaceFaceSuggestions(ctx, faceMatchingSnapshot(t, s), []photostore.PersonMatchCandidate{full}))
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

func TestFaceSuggestionsRegroupAfterExclusions(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	var faces []photostore.FaceSuggestionFace
	var exclude []int64
	for i := range 9 {
		node := browsePhotoNode(t, s, strconv.Itoa(i)+".jpg", fakeHash("a1"), "image/jpeg")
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
	require.NoError(t, s.ReplaceFaceSuggestions(ctx, faceMatchingSnapshot(t, s), original))
	for _, id := range exclude {
		asset, err := s.PhotoAssetForNode(ctx, id)
		require.NoError(t, err)
		_, err = s.SetPhotoAssetExcluded(ctx, asset.ID, asset.Revision, true)
		require.NoError(t, err)
	}
	card, err := photostore.NewFaceCandidate([]photostore.FaceSuggestionFace{faces[0], faces[3], faces[6]}, "", "")
	require.NoError(t, err)
	require.NoError(t, s.ReplaceFaceSuggestions(ctx, faceMatchingSnapshot(t, s), []photostore.PersonMatchCandidate{card}))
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
			s := newTestStore(t)
			ctx := t.Context()
			pair := faceCandidateGroup(t, s)
			require.NoError(t, s.ReplaceFaceSuggestions(ctx, faceMatchingSnapshot(t, s), []photostore.PersonMatchCandidate{pair.group}))
			personID := ""
			if action == "name" {
				person, err := s.CreatePerson(ctx, "Synthetic person", "operator")
				require.NoError(t, err)
				personID = person.PersonID
			}
			decideFaceForTest(t, s, pair.otherNodes[0], pair.faces[2].FaceID, personID, action)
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
	s := newTestStore(t)
	ctx := t.Context()
	pair := faceCandidateGroup(t, s)
	person, err := s.CreatePerson(ctx, "Ada", "operator")
	require.NoError(t, err)
	face, _, err := s.CreatePhotoFace(ctx, pair.node.CurrentVersionID, uuid.New().String(), document.FaceBox{Y: .5, Width: .2, Height: .2}, "")
	require.NoError(t, err)
	named, err := photostore.NewFaceCandidate([]photostore.FaceSuggestionFace{{PhotoFace: face}}, person.PersonID, person.DisplayName)
	require.NoError(t, err)
	_, err = s.RetirePerson(ctx, person.PersonID, person.Revision)
	require.NoError(t, err)
	require.NoError(t, s.ReplaceFaceSuggestions(ctx, faceMatchingSnapshot(t, s), []photostore.PersonMatchCandidate{named, pair.group}))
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
			s := newTestStore(t)
			ctx := t.Context()
			firstNode, first := faceForDecisionTest(t, s, "")
			secondNode := browsePhotoNode(t, s, "survivor.jpg", fakeHash("b2"), "image/jpeg")
			second, _, err := s.CreatePhotoFace(ctx, secondNode.CurrentVersionID, uuid.New().String(), document.FaceBox{Width: .2, Height: .2}, "")
			require.NoError(t, err)
			personID, name := "", ""
			if named {
				person, err := s.CreatePerson(ctx, "Ada", "operator")
				require.NoError(t, err)
				personID, name = person.PersonID, person.DisplayName
			}
			thirdNode := browsePhotoNode(t, s, "third.jpg", fakeHash("d4"), "image/jpeg")
			third, _, err := s.CreatePhotoFace(ctx, thirdNode.CurrentVersionID, uuid.New().String(), document.FaceBox{Width: .2, Height: .2}, "")
			require.NoError(t, err)
			group, err := photostore.NewFaceCandidate([]photostore.FaceSuggestionFace{{PhotoFace: first}, {PhotoFace: second}, {PhotoFace: third}}, personID, name)
			require.NoError(t, err)
			require.NoError(t, s.ReplaceFaceSuggestions(ctx, faceMatchingSnapshot(t, s), []photostore.PersonMatchCandidate{group}))
			page, _, err := s.FaceCandidates(ctx, nil, 24, 0)
			require.NoError(t, err)
			require.Len(t, page, 1)
			rejected, err := s.DecidePersonCandidate(ctx, nil, peoplestore.CandidateDecision{CandidateID: page[0].CandidateID, ExpectedRevision: page[0].Revision, Action: "reject", FaceOnly: true})
			require.NoError(t, err)
			updated, _, err := s.ReplaceContent(ctx, firstNode.ID, firstNode.Revision, fakeHash("c3"), 20, "image/jpeg")
			require.NoError(t, err)
			pruned, err := s.PruneContentVersions(ctx, firstNode.ID, updated.Revision, VersionPruneSelector{AllPrior: true}, true)
			require.NoError(t, err)
			require.Equal(t, 1, pruned.DeletedVersions)
			faces, _, _, err := s.PhotoFacePersonNames(ctx, secondNode.CurrentVersionID)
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
	s := newTestStore(t)
	ctx := t.Context()
	pair := faceCandidatePair(t, s)
	ada, err := s.CreatePerson(ctx, "Ada", "operator")
	require.NoError(t, err)
	beth, err := s.CreatePerson(ctx, "Beth", "operator")
	require.NoError(t, err)
	group, err := photostore.NewFaceCandidate([]photostore.FaceSuggestionFace{{PhotoFace: pair.first}, {PhotoFace: pair.second}}, ada.PersonID, ada.DisplayName)
	require.NoError(t, err)
	require.NoError(t, s.ReplaceFaceSuggestions(ctx, faceMatchingSnapshot(t, s), []photostore.PersonMatchCandidate{group}))
	page, _, err := s.FaceCandidates(ctx, nil, 24, 0)
	require.NoError(t, err)
	require.Len(t, page, 1)
	_, err = s.DecidePersonCandidate(ctx, nil, peoplestore.CandidateDecision{CandidateID: page[0].CandidateID, ExpectedRevision: page[0].Revision, Action: "reject", FaceOnly: true})
	require.NoError(t, err)
	decideFaceForTest(t, s, pair.node, pair.first.FaceID, beth.PersonID, "name")
	_, err = s.MergePersons(ctx, ada.PersonID, beth.PersonID, uuid.New().String(), ada.Revision, beth.Revision)
	require.NoError(t, err, "rejecting a pair for Ada does not reject an individual member for Ada")
}

func checkFaceCandidateCurrentScope(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	pair := faceCandidateGroup(t, s)
	person, err := s.CreatePerson(ctx, "Ada", "operator")
	require.NoError(t, err)
	visible := browsePhotoNode(t, s, "visible-reference.jpg", fakeHash("a3"), "image/jpeg")
	_, err = s.MarkPersonInPhoto(ctx, visible.CurrentVersionID, person.PersonID, "")
	require.NoError(t, err)
	reference := browsePhotoNode(t, s, "hidden-reference.jpg", fakeHash("b3"), "image/jpeg")
	_, _, err = s.CreatePhotoFace(ctx, reference.CurrentVersionID, uuid.New().String(), document.FaceBox{Width: .2, Height: .2}, person.PersonID)
	require.NoError(t, err)
	faces := []photostore.FaceSuggestionFace{{PhotoFace: pair.first}, {PhotoFace: pair.second}}
	named, err := photostore.NewFaceCandidate(faces, person.PersonID, person.DisplayName)
	require.NoError(t, err)
	require.NoError(t, s.ReplaceFaceSuggestions(ctx, faceMatchingSnapshot(t, s), []photostore.PersonMatchCandidate{named, pair.group}))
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
	for _, decision := range []peoplestore.CandidateDecision{{Action: "reject"}, {Action: "link", PersonID: person.PersonID, FaceIDs: []string{pair.second.FaceID}}} {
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

type noopRenditionBlobReader struct{}

func (noopRenditionBlobReader) OpenStreamContext(context.Context, string) (packstore.VerifiedReadCloser, int64, error) {
	return nil, 0, os.ErrNotExist
}

type memoryRenditionBlobReader map[string][]byte

func (m memoryRenditionBlobReader) OpenStreamContext(_ context.Context, hash string) (packstore.VerifiedReadCloser, int64, error) {
	payload, ok := m[hash]
	if !ok {
		return nil, 0, os.ErrNotExist
	}
	return &visualPreviewVerifiedReader{Reader: bytes.NewReader(payload)}, int64(len(payload)), nil
}

func seedDecidePersonCandidateWithPublishedFaceIndex(t *testing.T, s *Store, reader processingstore.RenditionBlobReader) (photostore.FaceCandidate, memoryRenditionBlobReader) {
	t.Helper()
	ctx := t.Context()
	s, _, profile, _ := seedEmbeddingCatalog(t, s)
	storedBlobs := memoryRenditionBlobReader{}

	person, err := s.CreatePerson(ctx, "Ada", "operator")
	require.NoError(t, err)
	require.NoError(t, s.SetupPhotoHidden(ctx, "synthetic-passcode"))
	hiddenNode := browsePhotoNode(t, s, "hidden-ref.jpg", fakeHash("c9"), "image/jpeg")
	hiddenAsset, err := s.PhotoAssetForNode(ctx, hiddenNode.ID)
	require.NoError(t, err)
	_, err = s.SetPhotoAssetHidden(ctx, hiddenAsset.ID, hiddenAsset.Revision, true)
	require.NoError(t, err)

	namedNode := browsePhotoNode(t, s, "named-ref.jpg", fakeHash("a1"), "image/jpeg")
	namedFace, _, err := s.CreatePhotoFace(ctx, namedNode.CurrentVersionID, uuid.New().String(), document.FaceBox{Width: .2, Height: .2}, person.PersonID)
	require.NoError(t, err)
	candNode := browsePhotoNode(t, s, "candidate.jpg", fakeHash("b2"), "image/jpeg")
	candFace, _, err := s.CreatePhotoFace(ctx, candNode.CurrentVersionID, uuid.New().String(), document.FaceBox{Width: .2, Height: .2}, "")
	require.NoError(t, err)

	// Publish real face embeddings for both visible photos and build a face
	// vector index so authorizedFaceCandidatesTx must open and read the face
	// index to authorize the named candidate without falling back to blobs.
	recipe, err := document.BuiltInVisualPreviewRecipe("grid")
	require.NoError(t, err)
	descriptor := embeddingCatalogDescriptor()
	descriptor.InputKinds = []document.EmbeddingInputKind{document.EmbeddingInputFace}
	descriptor, err = document.NewEmbeddingDescriptor(descriptor)
	require.NoError(t, err)
	var portable document.ProcessingProfileV1
	require.NoError(t, json.Unmarshal(profile.CanonicalProfile, &portable))
	const faceBindingID = "optional"
	for i := range portable.Embeddings {
		if portable.Embeddings[i].Name == faceBindingID {
			portable.Embeddings[i].InputKind = document.EmbeddingInputFace
			portable.Embeddings[i].Descriptor.Fingerprint = descriptor.Fingerprint
		}
	}
	canonicalProfile, fingerprints, err := document.CanonicalProfile(portable)
	require.NoError(t, err)
	profile.CanonicalProfile, profile.Fingerprint = canonicalProfile, fingerprints.Profile
	profile.RenditionRequestFingerprint = fingerprints.RenditionRequest
	profile.EvidenceLexicalFingerprint = fingerprints.EvidenceLexical
	profile.RetentionDisclosureFingerprint = fingerprints.RetentionDisclosure
	require.NoError(t, s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		return processingstore.EnsureProcessingProfileTx(ctx, tx, profile, s.PostgresSchema != "")
	}))

	faceSpace := fingerprints.VectorSpace[faceBindingID]
	faceVectors := map[string][][]float32{}
	for i, item := range []struct {
		node corestore.Node
		face processingstore.PhotoFace
	}{{namedNode, namedFace}, {candNode, candFace}} {
		preview, err := s.PublishVisualPreview(ctx, item.node.CurrentVersionID,
			readyVisualPreviewWithRecipe(t, item.node.BlobHash, fakeHash(strconv.Itoa(10+i)), 9, recipe),
			&corestore.BlobPhysical{Encoding: corestore.LooseEncodingRaw, StoredBytes: 9})
		require.NoError(t, err)
		gen := processingstore.EmbeddingInputGenerationRecord{
			SourceVersionID:              item.node.CurrentVersionID,
			ProcessingProfileFingerprint: profile.Fingerprint,
			EvidenceFingerprint:          preview.Checksum,
			TokenizerFingerprint:         testSHA256([]byte("face-tok")),
			ChunkPolicyFingerprint:       processingstore.FaceEmbeddingPolicyFingerprint(),
			FormatterFingerprint:         testSHA256([]byte("face-fmt")),
			GenerationChecksum:           preview.Preview.Output.BlobSHA256,
			Inputs: []processingstore.EmbeddingInputReference{{
				ID:               item.face.FaceID,
				RenderedChecksum: processingstore.FaceEmbeddingChecksum(preview.Preview.Output.BlobSHA256, item.face),
			}},
			CreatedAt: embeddingCatalogTime,
		}
		gen.ID = processingstore.FaceEmbeddingGenerationID(gen, faceBindingID)
		vecSet, err := document.NewVectorSetV1(document.VectorSetV1Input{
			VectorSpaceFingerprint: faceSpace,
			Metric:                 descriptor.Metric,
			Normalization:          descriptor.Normalization,
			Dimension:              8,
			InputKeys:              []string{item.face.FaceID},
			InputChecksums:         []string{gen.Inputs[0].RenderedChecksum},
			Values:                 [][]float64{{1, 0, 0, 0, 0, 0, 0, 0}},
		})
		require.NoError(t, err)
		payload, setID, err := document.EncodeVectorSetV1(vecSet)
		require.NoError(t, err)
		payloadHash := testSHA256(payload)
		storedBlobs[payloadHash] = payload
		require.NoError(t, s.WithStorageTx(ctx, func(tx *sql.Tx) error {
			return s.EnsureBlobTx(ctx, tx, payloadHash, int64(len(payload)))
		}))
		record := processingstore.EmbeddingSetRecord{
			ID: testSHA256([]byte("face-embed-set-" + item.face.FaceID)), VaultID: s.VaultID(),
			BindingID: faceBindingID, InputKind: document.EmbeddingInputFace,
			ContentVersionID: item.node.CurrentVersionID, ProcessingProfileFingerprint: profile.Fingerprint,
			EmbeddingInputFingerprint: fingerprints.EmbeddingInput[faceBindingID],
			VectorSpace: processingstore.EmbeddingVectorSpaceRecord{
				ID: faceSpace, ContractVersion: processingstore.EmbeddingVectorSpaceContractV1, Descriptor: descriptor,
			},
			InputGeneration: gen,
			VectorSet: processingstore.EmbeddingVectorSetRecord{
				ID: setID, ContractVersion: processingstore.EmbeddingVectorSetContractV1, VectorSpaceID: faceSpace,
				PayloadBlobHash: payloadHash, PayloadChecksum: setID, Payload: payload,
			},
			CreatedAt: embeddingCatalogTime,
		}
		require.NoError(t, s.StageEmbeddingSet(ctx, record))
		require.NoError(t, s.PublishEmbeddingHead(ctx, processingstore.EmbeddingHeadRecord{
			FencingToken: 1,
			Key:          processingstore.EmbeddingHeadKey{ContentVersionID: item.node.CurrentVersionID, BindingID: faceBindingID, InputKind: document.EmbeddingInputFace},
			SetID:        record.ID, VectorSpaceID: faceSpace,
			ProcessingProfileFingerprint: profile.Fingerprint, PublishedAt: embeddingCatalogTime,
		}))
		faceVectors[setID] = [][]float32{{1, 0, 0, 0, 0, 0, 0, 0}}
	}
	publishVectorIndexForTest(t, s, faceSpace, time.Now().UTC(), vectorIndexPublish{Vectors: faceVectors})

	group, err := photostore.NewFaceCandidate([]photostore.FaceSuggestionFace{{PhotoFace: candFace}}, person.PersonID, person.DisplayName)
	require.NoError(t, err)
	require.NoError(t, s.ReplaceFaceSuggestions(ctx, faceMatchingSnapshot(t, s), []photostore.PersonMatchCandidate{group}))
	if reader == nil {
		reader = storedBlobs
	}
	page, total, err := s.FaceCandidates(ctx, reader, 24, 0)
	require.NoError(t, err)
	require.EqualValues(t, 1, total)
	require.Len(t, page, 1)
	require.Equal(t, person.PersonID, page[0].SuggestedPersonID)
	return page[0], storedBlobs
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
	s, err := Open(ctx, dbPath, corestore.DefaultSQLiteDriver())
	require.NoError(t, err)
	candidate, _ := seedDecidePersonCandidateWithPublishedFaceIndex(t, s, noopRenditionBlobReader{})
	require.NoError(t, s.Close())

	// Reopen a cold Store and immediately decide the named candidate with a
	// bounded context and a blob reader that returns ErrNotExist, proving
	// authorizedFaceCandidatesTx opened and read the published face index
	// inside the write transaction without deadlocking.
	reopened, err := Open(ctx, dbPath, corestore.DefaultSQLiteDriver())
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

// checkDecidePersonCandidatePublishedFaceIndexPostgres verifies that deciding
// a named face candidate inside DecidePersonCandidate's PostgreSQL write
// transaction with locked hidden photos and a published face index does not
// self-deadlock on the advisory writer lock.
func checkDecidePersonCandidatePublishedFaceIndexPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	s := newPostgresQueryStore(t)
	candidate, blobs := seedDecidePersonCandidateWithPublishedFaceIndex(t, s, nil)
	decideCtx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	decided, err := s.DecidePersonCandidate(decideCtx, blobs, peoplestore.CandidateDecision{
		CandidateID:      candidate.CandidateID,
		ExpectedRevision: candidate.Revision,
		Action:           "reject",
		FaceOnly:         true,
	})
	require.NoError(t, err)
	require.Equal(t, "rejected", decided.State)
}
