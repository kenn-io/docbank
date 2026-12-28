package peoplestore_test

import (
	"database/sql"
	"encoding/json/v2"
	"fmt"
	"strconv"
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
)

func checkPhotoFaceDecisionNameRetractUndo(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	p := storetest.MustPerson(t, s, "Ada", "operator")
	node, face := storetest.FaceForDecisionTest(t, s, "")
	named := storetest.DecideFaceForTest(t, s, node, face.FaceID, p.PersonID, "name")
	require.NotEmpty(t, named.ReceiptID)
	faces, assertions := storetest.MustFacesOf(t, s, node.CurrentVersionID)
	require.Equal(t, int64(2), faces[0].Revision)
	require.Equal(t, p.PersonID, assertions[0].PersonID)
	_, err := s.DecidePhotoFace(ctx, node.CurrentVersionID, photostore.PhotoFaceDecisionRequest{FaceID: face.FaceID, Action: "retract", Revision: 1})
	require.ErrorIs(t, err, corestore.ErrStaleRevision)
	undo := storetest.MustUndoFace(t, s, named.ReceiptID)
	faces, _ = storetest.MustFacesOf(t, s, node.CurrentVersionID)
	require.Empty(t, faces[0].AssertionID)
	_, err = s.UndoPhotoFaceDecision(ctx, named.ReceiptID)
	require.ErrorIs(t, err, corestore.ErrStaleRevision)
	storetest.MustUndoFace(t, s, undo.ReceiptID)
	faces, _ = storetest.MustFacesOf(t, s, node.CurrentVersionID)
	require.NotEmpty(t, faces[0].AssertionID)
	retracted := storetest.DecideFaceForTest(t, s, node, face.FaceID, "", "retract")
	faces, assertions = storetest.MustFacesOf(t, s, node.CurrentVersionID)
	require.Empty(t, faces[0].AssertionID)
	require.Empty(t, assertions)
	storetest.MustUndoFace(t, s, retracted.ReceiptID)
	storetest.CheckRetentionMetadata(t, s)
}

func checkPhotoFaceDecisionRejectDismissRename(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)

	ada := storetest.MustPerson(t, s, "Ada", "operator")
	grace := storetest.MustPerson(t, s, "Grace", "operator")
	node, face := storetest.FaceForDecisionTest(t, s, ada.PersonID)
	rejected := storetest.DecideFaceForTest(t, s, node, face.FaceID, ada.PersonID, "reject")
	faces, assertions := storetest.MustFacesOf(t, s, node.CurrentVersionID)
	require.Empty(t, faces[0].AssertionID)
	require.Empty(t, assertions)
	require.Equal(t, []string{ada.PersonID}, faces[0].RejectedPersonIDs)
	storetest.MustUndoFace(t, s, rejected.ReceiptID)
	storetest.DecideFaceForTest(t, s, node, face.FaceID, grace.PersonID, "name")
	_, assertions = storetest.MustFacesOf(t, s, node.CurrentVersionID)
	require.Equal(t, grace.PersonID, assertions[0].PersonID)
	storetest.DecideFaceForTest(t, s, node, face.FaceID, ada.PersonID, "reject")
	faces, assertions = storetest.MustFacesOf(t, s, node.CurrentVersionID)
	require.NotEmpty(t, faces[0].AssertionID)
	require.Equal(t, grace.PersonID, assertions[0].PersonID)
	dismissed := storetest.DecideFaceForTest(t, s, node, face.FaceID, "", "dismiss")
	faces, _ = storetest.MustFacesOf(t, s, node.CurrentVersionID)
	require.True(t, faces[0].Dismissed)
	storetest.MustUndoFace(t, s, dismissed.ReceiptID)
	storetest.DecideFaceForTest(t, s, node, face.FaceID, ada.PersonID, "name")
	faces, _ = storetest.MustFacesOf(t, s, node.CurrentVersionID)
	require.Empty(t, faces[0].RejectedPersonIDs)
	require.False(t, faces[0].Dismissed)
	storetest.DecideFaceForTest(t, s, node, face.FaceID, "", "dismiss")
	receipt := storetest.DecideFaceForTest(t, s, node, face.FaceID, ada.PersonID, "reject")
	faces, _ = storetest.MustFacesOf(t, s, node.CurrentVersionID)
	require.True(t, faces[0].Dismissed)
	require.Equal(t, []string{ada.PersonID}, faces[0].RejectedPersonIDs)
	storetest.MustUndoFace(t, s, receipt.ReceiptID)
	faces, _ = storetest.MustFacesOf(t, s, node.CurrentVersionID)
	require.True(t, faces[0].Dismissed)
	require.Empty(t, faces[0].RejectedPersonIDs)
	storetest.DecideFaceForTest(t, s, node, face.FaceID, ada.PersonID, "name")
	faces, assertions = storetest.MustFacesOf(t, s, node.CurrentVersionID)
	require.False(t, faces[0].Dismissed)
	require.Equal(t, assertions[0].AssertionID, faces[0].AssertionID)
	require.Equal(t, ada.PersonID, assertions[0].PersonID)
	storetest.CheckRetentionMetadata(t, s)
}

func checkPhotoFaceDecisionUndoFencesChangedRecords(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	for _, record := range []string{"face", "assertion", "candidate", "person"} {
		t.Run(record, func(t *testing.T) {
			s := newStore(t)
			ctx := t.Context()
			p := storetest.MustPerson(t, s, "Ada", "operator")
			node, face := storetest.FaceForDecisionTest(t, s, "")
			storetest.DecideFaceForTest(t, s, node, face.FaceID, p.PersonID, "reject")
			receipt := storetest.DecideFaceForTest(t, s, node, face.FaceID, p.PersonID, "name")
			queries := map[string]string{"face": `UPDATE photo_faces SET revision=revision+1`, "assertion": `UPDATE person_document_assertions SET revision=revision+1`, "candidate": `UPDATE person_match_candidates SET revision=revision+1`, "person": `UPDATE persons SET revision=revision+1`}
			storetest.MustExec(t, s.DB, queries[record])
			_, err := s.UndoPhotoFaceDecision(ctx, receipt.ReceiptID)
			if record == "person" {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, corestore.ErrStaleRevision)
			}
		})
	}
	t.Run("unchanged rows", func(t *testing.T) {
		s := newStore(t)

		a := storetest.MustPerson(t, s, "Ada", "operator")
		n, f := storetest.FaceForDecisionTest(t, s, "")
		other := storetest.MustPhotoFace(t, s, n.CurrentVersionID, uuid.NewString(), document.FaceBox{X: .5, Width: .2, Height: .2}, "")
		r := storetest.DecideFaceForTest(t, s, n, f.FaceID, a.PersonID, "name")
		require.Len(t, r.Before.Faces, 1)
		require.Empty(t, r.Before.People)
		storetest.DecideFaceForTest(t, s, n, other.FaceID, "", "dismiss")
		storetest.MustUndoFace(t, s, r.ReceiptID)
	})
}

func checkPhotoFaceDecisionGroupedRejection(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	for _, test := range []struct {
		name, action string
		retired      bool
	}{
		{name: "name", action: "name"}, {name: "withdraw retired rejection", action: "withdraw_rejection", retired: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := newStore(t)
			ctx := t.Context()
			p := storetest.MustPerson(t, s, "Ada", "operator")
			node, face := storetest.FaceForDecisionTest(t, s, "")
			other := storetest.MustPhotoFace(t, s, node.CurrentVersionID, uuid.NewString(), document.FaceBox{X: .5, Width: .2, Height: .2}, "")
			c := storetest.CandidateForTest(t, "face:"+face.FaceID, "Ada", p.PersonID, []photostore.PersonCandidateOccurrence{{ContentVersionID: node.CurrentVersionID, Role: "depicted", EvidenceKind: "face", EvidenceID: face.FaceID}, {ContentVersionID: node.CurrentVersionID, Role: "depicted", EvidenceKind: "face", EvidenceID: other.FaceID}})
			c.Reason = photostore.PersonCandidateReasonFaceMatch
			c = storetest.OpenCandidateForTest(t, s, c)
			storetest.MustDecideCandidate(t, s, peoplestore.CandidateDecision{CandidateID: c.CandidateID, ExpectedRevision: c.Revision, Action: "reject"})
			if test.retired {
				mustRetirePerson(t, s, p.PersonID, p.Revision)
			}
			receipt := storetest.DecideFaceForTest(t, s, node, face.FaceID, p.PersonID, test.action)
			if !test.retired {
				require.NoError(t, s.WithLogicalTx(ctx, func(tx *sql.Tx) error {
					original, e := photostore.PersonCandidateByIDTx(ctx, tx, c.CandidateID)
					require.NoError(t, e)
					require.Equal(t, c.Evidence, original.Evidence)
					require.Equal(t, c.EvidenceSHA256, original.EvidenceSHA256)
					require.Equal(t, "rejected", original.State)
					replay, kept, e := s.OpenPersonCandidate(ctx, tx, photostore.PersonMatchCandidate{ActorKey: c.ActorKey, DisplayName: c.DisplayName, SuggestedPersonID: c.SuggestedPersonID, Reason: c.Reason, Evidence: c.Evidence})
					require.NoError(t, e)
					require.True(t, kept)
					require.Equal(t, c.CandidateID, replay.CandidateID)
					require.Equal(t, "rejected", replay.State)
					return nil
				}))
			}
			faces, _ := storetest.MustFacesOf(t, s, node.CurrentVersionID)
			for _, f := range faces {
				require.Empty(t, f.RejectedPersonIDs, "an exact group rejection cannot mask either member")
			}
			storetest.MustUndoFace(t, s, receipt.ReceiptID)
			storetest.CheckRetentionMetadata(t, s)
		})
	}
}

func checkPhotoFaceDecisionUndoRejectsReusedPreviousKeyFace(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	person := storetest.MustPerson(t, s, "Ada", "operator")
	previousNode, previousFace := storetest.FaceForDecisionTest(t, s, person.PersonID)
	storetest.MustDecideFace(t, s, previousNode.CurrentVersionID, photostore.PhotoFaceDecisionRequest{
		FaceID: previousFace.FaceID, PersonID: person.PersonID, Action: "key",
		Revision: previousFace.Revision, PersonRevision: person.Revision,
	})

	currentNode := storetest.BrowsePhotoNode(t, s, "second.jpg", storetest.FakeHash("c1"), "image/jpeg")
	currentFace := storetest.MustPhotoFace(t, s, currentNode.CurrentVersionID, uuid.NewString(), document.FaceBox{Width: .2, Height: .2}, person.PersonID)
	personDetail := storetest.MustPersonDetail(t, s, person.PersonID, photostore.PersonAssertionPage{})
	changed := storetest.MustDecideFace(t, s, currentNode.CurrentVersionID, photostore.PhotoFaceDecisionRequest{
		FaceID: currentFace.FaceID, PersonID: person.PersonID, Action: "key",
		Revision: currentFace.Revision, PersonRevision: personDetail.Revision,
	})
	require.Equal(t, previousNode.CurrentVersionID, changed.Before.People[0].KeyFaceContentVersionID)
	require.Equal(t, currentNode.CurrentVersionID, changed.After.People[0].KeyFaceContentVersionID)

	updated, replacementVersion := storetest.MustReplace(t, s, previousNode.ID, previousNode.Revision, storetest.FakeHash("b2"), 20, "image/jpeg")
	storetest.MustPrune(t, s, previousNode.ID, updated.Revision, store.VersionPruneSelector{AllPrior: true})
	storetest.MustPhotoFace(t, s, replacementVersion.ID, previousFace.FaceID, previousFace.Box, person.PersonID)

	_, err := s.UndoPhotoFaceDecision(ctx, changed.ReceiptID)
	require.ErrorIs(t, err, corestore.ErrStaleRevision)
	require.Equal(t, currentFace.FaceID, storetest.PersonKeyFaceForTest(t, s, person.PersonID))
	storetest.CheckRetentionMetadata(t, s)
}

func checkPhotoFaceDecisionWithdrawalMerge(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)

	a := storetest.MustPerson(t, s, "Ada", "operator")
	b := storetest.MustPerson(t, s, "Duplicate", "operator")
	n, f := storetest.FaceForDecisionTest(t, s, "")
	r := storetest.DecideFaceForTest(t, s, n, f.FaceID, a.PersonID, "name")
	storetest.MustUndoFace(t, s, r.ReceiptID)
	assertions := storetest.MustAssertions(t, s, n.CurrentVersionID)
	require.Equal(t, "withdrawn", assertions[0].Action)
	storetest.MustPhotoFace(t, s, n.CurrentVersionID, uuid.NewString(), document.FaceBox{X: .5, Width: .2, Height: .2}, b.PersonID)
	mustMergePersons(t, s, a.PersonID, b.PersonID, uuid.NewString(), 1, 1)
	storetest.CheckRetentionMetadata(t, s)
	storetest.DecideFaceForTest(t, s, n, f.FaceID, a.PersonID, "name")
}

func checkPhotoFaceDecisionPhotoMarkMerge(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)

	p := storetest.MustPerson(t, s, "Ada", "operator")
	n, f := storetest.FaceForDecisionTest(t, s, p.PersonID)
	b := storetest.MustPerson(t, s, "Grace", "operator")
	other := storetest.MustPhotoFace(t, s, n.CurrentVersionID, uuid.NewString(), document.FaceBox{X: .5, Width: .2, Height: .2}, b.PersonID)
	storetest.MustMarkPerson(t, s, n.CurrentVersionID, b.PersonID, "")
	mustMergePersons(t, s, p.PersonID, b.PersonID, uuid.NewString(), 1, 1)
	storetest.DecideFaceForTest(t, s, n, other.FaceID, "", "retract")
	storetest.DecideFaceForTest(t, s, n, f.FaceID, "", "retract")
	faces, assertions := storetest.MustFacesOf(t, s, n.CurrentVersionID)
	for _, face := range faces {
		require.Empty(t, face.AssertionID)
	}
	require.Len(t, assertions, 1)
	require.True(t, assertions[0].PhotoMark)
	require.Equal(t, p.PersonID, assertions[0].PersonID)
	storetest.CheckRetentionMetadata(t, s)
}

func checkPhotoFaceDecisionUndoClearRefusesRetiredPerson(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	for _, mode := range []string{"unnamed photo clear", "named photo clear", "face retract"} {
		t.Run(mode, func(t *testing.T) {
			s := newStore(t)
			ctx := t.Context()
			p := storetest.MustPerson(t, s, "Ada", "operator")
			n := storetest.BrowsePhotoNode(t, s, "portrait.jpg", storetest.FakeHash("b2"), "image/jpeg")
			var face processingstore.PhotoFace
			if mode != "unnamed photo clear" {
				face = storetest.MustPhotoFace(t, s, n.CurrentVersionID, uuid.NewString(), document.FaceBox{Width: .2, Height: .2}, p.PersonID)
			}
			var cleared photostore.PhotoFaceDecisionReceipt
			if mode == "face retract" {
				cleared = storetest.DecideFaceForTest(t, s, n, face.FaceID, "", "retract")
			} else {
				mark := storetest.MustMarkPerson(t, s, n.CurrentVersionID, p.PersonID, "")
				cleared = storetest.MustDecideFace(t, s, n.CurrentVersionID, photostore.PhotoFaceDecisionRequest{AssertionID: mark.AssertionID, Action: "retract", Revision: mark.Revision})
			}
			mustRetirePerson(t, s, p.PersonID, p.Revision)
			_, err := s.UndoPhotoFaceDecision(ctx, cleared.ReceiptID)
			require.ErrorIs(t, err, corestore.ErrNotFound)
			assertions := storetest.MustAssertions(t, s, n.CurrentVersionID)
			require.Equal(t, cleared.After.Assertions, assertions)
			if mode != "face retract" {
				require.False(t, assertions[0].PhotoMark)
			}
			if mode == "unnamed photo clear" {
				require.Equal(t, "withdrawn", assertions[0].Action)
			}
		})
	}
}

func checkPhotoFaceNamingPreservesReplayDigestsAndClearedPeople(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	for _, mode := range []string{"existing person", "new person"} {
		t.Run(mode, func(t *testing.T) {
			newName := mode == "new person"
			s := newStore(t)
			ctx := t.Context()
			p := storetest.MustPerson(t, s, "Ada", "operator")
			n, f := storetest.FaceForDecisionTest(t, s, "")
			request := photostore.PhotoFaceDecisionRequest{OperationID: uuid.NewString(), FaceID: f.FaceID, PersonID: p.PersonID, Action: "name", Revision: 1}
			if newName {
				for _, invalid := range []photostore.PhotoFaceDecisionRequest{
					{Action: "name", FaceID: f.FaceID, PersonID: p.PersonID, PersonName: "Grace", Revision: 1},
					{Action: "name", FaceID: f.FaceID, PersonName: " ", Revision: 1},
					{Action: "retract", FaceID: f.FaceID, PersonName: "Grace", Revision: 1},
				} {
					_, err := s.DecidePhotoFace(ctx, n.CurrentVersionID, invalid)
					require.ErrorIs(t, err, processingstore.ErrInvalidPhotoFace)
				}
				request.PersonID = ""
				request.PersonName = "Grace"
			}
			first := storetest.MustDecideFace(t, s, n.CurrentVersionID, request)
			if !newName {
				legacyDigest, err := photostore.RequestDigest([]any{n.CurrentVersionID, map[string]any{
					"operation_id": request.OperationID, "face_id": f.FaceID, "person_id": p.PersonID, "action": "name", "revision": 1,
				}})
				require.NoError(t, err)
				require.Equal(t, legacyDigest, first.RequestSHA256)
			}
			replayed := storetest.MustDecideFace(t, s, n.CurrentVersionID, request)
			require.Equal(t, first.ReceiptID, replayed.ReceiptID)
			require.Equal(t, first.RequestSHA256, replayed.RequestSHA256)
			if newName {
				require.Equal(t, first.Before.People, first.After.People)
				stale := request
				stale.OperationID = uuid.NewString()
				_, err := s.DecidePhotoFace(ctx, n.CurrentVersionID, stale)
				require.ErrorIs(t, err, corestore.ErrStaleRevision)
				var count int
				require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM persons WHERE display_name='Grace'`).Scan(&count))
				require.Equal(t, 1, count)
			}
			request.PersonName = ""
			request.PersonID = p.PersonID
			request.Action = "reject"
			_, err := s.DecidePhotoFace(ctx, n.CurrentVersionID, request)
			require.ErrorIs(t, err, corestore.ErrExists)
			operationID := uuid.NewString()
			undo, err := s.UndoPhotoFaceDecisionWithOperationID(ctx, first.ReceiptID, operationID)
			require.NoError(t, err)
			replayed, err = s.UndoPhotoFaceDecisionWithOperationID(ctx, first.ReceiptID, operationID)
			require.NoError(t, err)
			require.Equal(t, undo.ReceiptID, replayed.ReceiptID)
			require.Equal(t, undo.After.Faces, replayed.After.Faces)
			storetest.CheckRetentionMetadata(t, s)
		})
	}
}

func checkPhotoFaceCandidateAcceptanceClearsDecisions(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)

	p := storetest.MustPerson(t, s, "Ada", "operator")
	n, f := storetest.FaceForDecisionTest(t, s, "")
	storetest.DecideFaceForTest(t, s, n, f.FaceID, "", "dismiss")
	storetest.DecideFaceForTest(t, s, n, f.FaceID, p.PersonID, "reject")
	candidate := storetest.CandidateForTest(t, "face:"+f.FaceID, "Ada", p.PersonID, []photostore.PersonCandidateOccurrence{{ContentVersionID: n.CurrentVersionID, Role: "depicted", EvidenceKind: "face", EvidenceID: f.FaceID}})
	candidate.Reason = "face_match"
	// A grouped suggestion coexists with the single-face rejection.
	var occurrences []photostore.PersonCandidateOccurrence
	require.NoError(t, json.Unmarshal(candidate.Evidence, &occurrences))
	other := storetest.MustPhotoFace(t, s, n.CurrentVersionID, uuid.NewString(), document.FaceBox{X: .5, Width: .2, Height: .2}, "")
	occurrences = append(occurrences, photostore.PersonCandidateOccurrence{ContentVersionID: n.CurrentVersionID, Role: "depicted", EvidenceKind: "face", EvidenceID: other.FaceID})
	var err error
	candidate.Evidence, err = json.Marshal(occurrences)
	require.NoError(t, err)
	c := storetest.OpenCandidateForTest(t, s, candidate)
	storetest.MustDecideCandidate(t, s, peoplestore.CandidateDecision{CandidateID: c.CandidateID, ExpectedRevision: c.Revision, Action: "link", PersonID: p.PersonID})
	faces, _ := storetest.MustFacesOf(t, s, n.CurrentVersionID)
	for _, face := range faces {
		require.NotEmpty(t, face.AssertionID)
		require.False(t, face.Dismissed)
		require.Empty(t, face.RejectedPersonIDs)
	}
	storetest.CheckRetentionMetadata(t, s)
}

func checkPhotoFaceDecisionWithdrawalPreservesOpenSuggestion(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	p := storetest.MustPerson(t, s, "Ada", "operator")
	n, f := storetest.FaceForDecisionTest(t, s, "")
	storetest.DecideFaceForTest(t, s, n, f.FaceID, "", "dismiss")
	c := storetest.CandidateForTest(t, "face:"+f.FaceID, "Ada", p.PersonID, []photostore.PersonCandidateOccurrence{{ContentVersionID: n.CurrentVersionID, Role: "depicted", EvidenceKind: "face", EvidenceID: f.FaceID}})
	c.Reason = photostore.PersonCandidateReasonFaceMatch
	c = storetest.OpenCandidateForTest(t, s, c)
	storetest.DecideFaceForTest(t, s, n, f.FaceID, p.PersonID, "withdraw_rejection")
	faces, _ := storetest.MustFacesOf(t, s, n.CurrentVersionID)
	require.True(t, faces[0].Dismissed)
	var state string
	require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT state FROM person_match_candidates WHERE candidate_id=$1`, c.CandidateID).Scan(&state))
	require.Equal(t, "open", state)
}

func checkPersonAssertionSelectorsFilterBeforePaging(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	p := storetest.MustPerson(t, s, "Ada", "operator")
	doc := storetest.BrowsePhotoNode(t, s, "selectors.txt", storetest.FakeHash("ac"), "text/plain")
	version := doc.CurrentVersionID
	require.NoError(t, s.SetupPhotoHidden(ctx, "synthetic-passcode"))
	for group := range 3 {
		photo := storetest.BrowsePhotoNode(t, s, "selector-"+strconv.Itoa(group)+".jpg", fmt.Sprintf("%064x", group+10000), "image/jpeg")
		storetest.MustAssertPerson(t, s, photostore.PersonDocumentAssertion{AssertionID: fmt.Sprintf("20000000-0000-4000-8000-%012d", group+1), ContentVersionID: photo.CurrentVersionID, PersonID: p.PersonID, Role: "depicted", Action: "assert", Revision: 1})
		asset := storetest.MustAssetOf(t, s, photo.ID)
		var err error
		switch group {
		case 0:
			_, err = s.SetPhotoAssetHidden(ctx, asset.ID, asset.Revision, true)
		case 1:
			_, err = s.SetPhotoAssetExcluded(ctx, asset.ID, asset.Revision, true)
		case 2:
			_, err = s.TrashPhotoAsset(ctx, asset.ID, asset.Revision)
		}
		require.NoError(t, err)
	}
	storetest.CheckRetentionMetadata(t, s)
	first := "f0000000-0000-4000-8000-000000000001"
	second := "f0000000-0000-4000-8000-000000000002"
	for i, id := range []string{first, second} {
		storetest.MustAssertPerson(t, s, photostore.PersonDocumentAssertion{AssertionID: id, ContentVersionID: version, PersonID: p.PersonID, Role: []string{"author", "recipient"}[i], Action: "assert", Revision: 1})
	}
	page := storetest.MustPersonDetail(t, s, p.PersonID, photostore.PersonAssertionPage{Limit: 1})
	require.Len(t, page.Assertions, 1)
	require.Equal(t, first, page.Assertions[0].AssertionID)
	require.Equal(t, first, page.AssertionsNextCursor)
	page = storetest.MustPersonDetail(t, s, p.PersonID, photostore.PersonAssertionPage{After: page.AssertionsNextCursor, Limit: 1})
	require.Len(t, page.Assertions, 1)
	require.Equal(t, second, page.Assertions[0].AssertionID)
	require.Empty(t, page.AssertionsNextCursor)
}

func checkPhotoFaceCandidateReadsAndDecisionsRequireHiddenAccess(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	p, err := s.CreatePerson(ctx, "Ada", "operator")
	require.NoError(t, err)
	n, f := storetest.FaceForDecisionTest(t, s, "")
	candidate := storetest.CandidateForTest(t, "face:"+f.FaceID, "Ada", p.PersonID, []photostore.PersonCandidateOccurrence{{ContentVersionID: n.CurrentVersionID, Role: "depicted", EvidenceKind: "face", EvidenceID: f.FaceID}})
	candidate.Reason = photostore.PersonCandidateReasonFaceMatch
	candidate = storetest.OpenCandidateForTest(t, s, candidate)
	asset, err := s.PhotoAssetForNode(ctx, n.ID)
	require.NoError(t, err)
	require.NoError(t, s.SetupPhotoHidden(ctx, "synthetic-passcode"))
	_, err = s.SetPhotoAssetHidden(ctx, asset.ID, asset.Revision, true)
	require.NoError(t, err)
	candidates, total, err := s.PersonCandidates(ctx, "open", 10, 0)
	require.NoError(t, err)
	require.Empty(t, candidates)
	require.Zero(t, total)
	count, _, err := s.OpenPersonCandidateCount(ctx)
	require.NoError(t, err)
	require.Zero(t, count)
	_, err = s.DecidePersonCandidate(ctx, nil, peoplestore.CandidateDecision{CandidateID: candidate.CandidateID, ExpectedRevision: candidate.Revision, Action: "reject"})
	require.ErrorIs(t, err, photostore.ErrHiddenLocked)
	ctx = storetest.UnlockedContext(ctx, t, s, "synthetic-passcode")
	candidates, total, err = s.PersonCandidates(ctx, "open", 10, 0)
	require.NoError(t, err)
	require.Len(t, candidates, 1)
	require.EqualValues(t, 1, total)
	_, err = s.DecidePersonCandidate(ctx, nil, peoplestore.CandidateDecision{CandidateID: candidate.CandidateID, ExpectedRevision: candidate.Revision, Action: "reject"})
	require.NoError(t, err)
}

func checkPhotoFaceDecisionCandidateCapacity(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	for _, action := range []string{photostore.FaceDecisionName, "dismiss"} {
		t.Run(action, func(t *testing.T) {
			s := newStore(t)
			ctx := t.Context()
			p := storetest.MustPerson(t, s, "Ada", "operator")
			n, f := storetest.FaceForDecisionTest(t, s, "")
			candidate := storetest.CandidateForTest(t, "face:"+f.FaceID, "Ada", p.PersonID, []photostore.PersonCandidateOccurrence{{ContentVersionID: n.CurrentVersionID, Role: "depicted", EvidenceKind: "face", EvidenceID: f.FaceID}})
			candidate.Reason = "face_match"
			storetest.OpenCandidateForTest(t, s, candidate)
			personID := p.PersonID
			if action == "dismiss" {
				personID = ""
			}
			receipt := storetest.DecideFaceForTest(t, s, n, f.FaceID, personID, action)
			fillFaceCandidateQueue(t, s, n.CurrentVersionID, 10000)
			_, err := s.UndoPhotoFaceDecision(ctx, receipt.ReceiptID)
			require.ErrorIs(t, err, processingstore.ErrInvalidPhotoFace)
			count, full, err := s.OpenPersonCandidateCount(ctx)
			require.NoError(t, err)
			require.True(t, full)
			require.EqualValues(t, 10000, count)
			storetest.CheckRetentionMetadata(t, s)
		})
	}
	t.Run("terminal decisions", func(t *testing.T) {
		s := newStore(t)

		p := storetest.MustPerson(t, s, "Ada", "operator")
		n, f := storetest.FaceForDecisionTest(t, s, "")
		fillFaceCandidateQueue(t, s, n.CurrentVersionID, 10000)
		storetest.DecideFaceForTest(t, s, n, f.FaceID, p.PersonID, "reject")
		storetest.DecideFaceForTest(t, s, n, f.FaceID, "", "dismiss")
		storetest.DecideFaceForTest(t, s, n, f.FaceID, p.PersonID, "withdraw_rejection")
		faces, _ := storetest.MustFacesOf(t, s, n.CurrentVersionID)
		require.True(t, faces[0].Dismissed)
		require.Empty(t, faces[0].RejectedPersonIDs)
	})
}

func checkPhotoFaceDecisionRepeatedGroupedDismissal(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	for _, terminal := range []string{"", "linked", "rejected"} {
		t.Run("remainder="+terminal, func(t *testing.T) {
			s := newStore(t)
			ctx := t.Context()
			p := storetest.MustPerson(t, s, "Ada", "operator")
			n, first := storetest.FaceForDecisionTest(t, s, "")
			other := storetest.MustPhotoFace(t, s, n.CurrentVersionID, uuid.NewString(), document.FaceBox{X: .5, Width: .2, Height: .2}, "")
			remainder := storetest.CandidateForTest(t, "face:"+other.FaceID, "Ada", p.PersonID, []photostore.PersonCandidateOccurrence{{ContentVersionID: n.CurrentVersionID, Role: "depicted", EvidenceKind: "face", EvidenceID: other.FaceID}})
			remainder.Reason = "face_match"
			if terminal != "" {
				c := storetest.OpenCandidateForTest(t, s, remainder)
				decision := peoplestore.CandidateDecision{CandidateID: c.CandidateID, ExpectedRevision: c.Revision, Action: "reject"}
				if terminal == "linked" {
					decision.Action = "link"
					decision.PersonID = p.PersonID
				}
				storetest.MustDecideCandidate(t, s, decision)
			}
			group := storetest.CandidateForTest(t, "face:"+first.FaceID, "Ada", p.PersonID, []photostore.PersonCandidateOccurrence{{ContentVersionID: n.CurrentVersionID, Role: "depicted", EvidenceKind: "face", EvidenceID: first.FaceID}, {ContentVersionID: n.CurrentVersionID, Role: "depicted", EvidenceKind: "face", EvidenceID: other.FaceID}})
			group.Reason = "face_match"
			storetest.OpenCandidateForTest(t, s, group)
			if terminal == "" {
				fillFaceCandidateQueue(t, s, n.CurrentVersionID, 9999)
			}
			for range 2 {
				receipt := storetest.DecideFaceForTest(t, s, n, first.FaceID, "", "dismiss")
				var retained photostore.PersonMatchCandidate
				require.NoError(t, s.WithLogicalTx(ctx, func(tx *sql.Tx) error {
					normalized, err := photostore.NormalizePersonCandidate(remainder)
					if err != nil {
						return err
					}
					retained, err = photostore.PersonCandidateByIdentityTx(ctx, tx, normalized)
					return err
				}))
				expected := terminal
				if expected == "" {
					expected = "open"
				}
				require.Equal(t, expected, retained.State)
				normalized, err := photostore.NormalizePersonCandidate(remainder)
				require.NoError(t, err)
				require.Equal(t, normalized.Evidence, retained.Evidence)
				require.Equal(t, normalized.EvidenceSHA256, retained.EvidenceSHA256)
				if terminal == "" {
					count, full, err := s.OpenPersonCandidateCount(ctx)
					require.NoError(t, err)
					require.True(t, full)
					require.EqualValues(t, 10000, count)
				}
				storetest.MustUndoFace(t, s, receipt.ReceiptID)
			}
			storetest.CheckRetentionMetadata(t, s)
		})
	}
}

func checkPersonMergeBumpsAffectedFaceOnce(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	for _, test := range []struct {
		name  string
		moved bool
	}{
		{name: "assignment and candidate"}, {name: "moved assignment", moved: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := newStore(t)
			ctx := t.Context()
			a := storetest.MustPerson(t, s, "Ada", "operator")
			b := storetest.MustPerson(t, s, "Grace", "operator")
			personID := a.PersonID
			if test.moved {
				personID = b.PersonID
			}
			node, face := storetest.FaceForDecisionTest(t, s, personID)
			unrelated := storetest.MustPhotoFace(t, s, node.CurrentVersionID, uuid.NewString(), document.FaceBox{X: .5, Width: .2, Height: .2}, "")
			if !test.moved {
				candidate := storetest.CandidateForTest(t, "face:"+face.FaceID, b.DisplayName, b.PersonID, []photostore.PersonCandidateOccurrence{{ContentVersionID: node.CurrentVersionID, Role: "depicted", EvidenceKind: "face", EvidenceID: face.FaceID}})
				candidate.Reason = photostore.PersonCandidateReasonFaceMatch
				storetest.OpenCandidateForTest(t, s, candidate)
			}
			mustMergePersons(t, s, a.PersonID, b.PersonID, uuid.NewString(), a.Revision, b.Revision)
			var revision int64
			require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT revision FROM photo_faces WHERE face_id=$1`, face.FaceID).Scan(&revision))
			require.Equal(t, face.Revision+1, revision)
			require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT revision FROM photo_faces WHERE face_id=$1`, unrelated.FaceID).Scan(&revision))
			require.Equal(t, unrelated.Revision, revision)
			_, err := s.DecidePhotoFace(ctx, node.CurrentVersionID, photostore.PhotoFaceDecisionRequest{FaceID: face.FaceID, Action: "retract", Revision: face.Revision})
			require.ErrorIs(t, err, corestore.ErrStaleRevision)
		})
	}
}

func fillFaceCandidateQueue(t *testing.T, s *store.Store, version string, count int) {
	t.Helper()
	raw, err := json.Marshal([]photostore.PersonCandidateOccurrence{{ContentVersionID: version, Role: "author", EvidenceKind: "content_version", EvidenceID: version}})
	require.NoError(t, err)
	queued, err := photostore.NormalizePersonCandidate(photostore.PersonMatchCandidate{ActorKey: "name_alias:queued", DisplayName: "Queued", Reason: "name_only", Evidence: raw})
	require.NoError(t, err)
	storetest.MustExec(t, s.DB, `WITH RECURSIVE slots(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM slots WHERE i<$1) INSERT INTO person_match_candidates(candidate_id,actor_key,display_name,reason,evidence_json,evidence_sha256,occurrence_count,revision,state,created_at) SELECT '00000000-0000-4000-8000-' || substr('000000000000' || CAST(i AS TEXT),length(CAST(i AS TEXT))+1,12),'name_alias:queued-' || CAST(i AS TEXT),'Queued','name_only',$2,$3,1,1,'open',$4 FROM slots`, count, queued.Evidence, queued.EvidenceSHA256, corestore.NowRFC3339())
}

func checkPhotoFaceMergeUnionsRejections(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)

	a := storetest.MustPerson(t, s, "Ada", "operator")
	b := storetest.MustPerson(t, s, "Grace", "operator")
	n, f := storetest.FaceForDecisionTest(t, s, "")
	storetest.DecideFaceForTest(t, s, n, f.FaceID, b.PersonID, "reject")

	storetest.DecideFaceForTest(t, s, n, f.FaceID, a.PersonID, "reject")
	moved := mustMergePersons(t, s, a.PersonID, b.PersonID, uuid.NewString(), 1, 1)
	require.Len(t, moved.Moved.FaceCandidates, 1)
	faces, _ := storetest.MustFacesOf(t, s, n.CurrentVersionID)
	require.Equal(t, []string{a.PersonID}, faces[0].RejectedPersonIDs)
	storetest.CheckRetentionMetadata(t, s)
}

func checkPhotoFaceCandidateHistoryDoesNotFollowReusedFaceID(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	for _, action := range []string{"dismiss", "reject"} {
		t.Run(action, func(t *testing.T) {
			t.Parallel()
			s := newStore(t)
			ctx := t.Context()
			oldPerson := storetest.MustPerson(t, s, "Old suggestion", "operator")
			newPerson := storetest.MustPerson(t, s, "New name", "operator")
			node, face := storetest.FaceForDecisionTest(t, s, "")
			personID := ""
			if action == "reject" {
				personID = oldPerson.PersonID
			}
			decision := storetest.DecideFaceForTest(t, s, node, face.FaceID, personID, action)
			require.Len(t, decision.After.Candidates, 1)
			oldCandidate := decision.After.Candidates[0]

			updated, current := storetest.MustReplace(t, s, node.ID, node.Revision, storetest.FakeHash("b2"), 20, "image/jpeg")
			storetest.MustPrune(t, s, node.ID, updated.Revision, store.VersionPruneSelector{AllPrior: true})
			storetest.MustPhotoFace(t, s, current.ID, face.FaceID, face.Box, "")
			faces, _ := storetest.MustFacesOf(t, s, current.ID)
			require.Len(t, faces, 1)
			require.False(t, faces[0].Dismissed)
			require.Empty(t, faces[0].RejectedPersonIDs)

			storetest.DecideFaceForTest(t, s, updated, face.FaceID, newPerson.PersonID, "name")
			var afterCandidate photostore.PersonMatchCandidate
			require.NoError(t, s.WithLogicalTx(ctx, func(tx *sql.Tx) error {
				var err error
				afterCandidate, err = photostore.PersonCandidateByIDTx(ctx, tx, oldCandidate.CandidateID)
				return err
			}))
			require.Equal(t, oldCandidate.State, afterCandidate.State)
			require.Equal(t, oldCandidate.Revision, afterCandidate.Revision)
			require.Equal(t, oldCandidate.Evidence, afterCandidate.Evidence)
		})
	}
}

func checkFaceCandidateRetainsMembershipForReusedFaceID(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)

	person := storetest.MustPerson(t, s, "Ada", "operator")
	node, face := storetest.FaceForDecisionTest(t, s, "")
	// This missing UUID sorts first, like a pruned version during candidate normalization.
	const staleVersionID = "00000000-0000-4000-8000-000000000000"
	require.NotEqual(t, staleVersionID, node.CurrentVersionID)

	candidate := storetest.CandidateForTest(t, "face:"+face.FaceID, "Face", person.PersonID, []photostore.PersonCandidateOccurrence{
		{ContentVersionID: staleVersionID, Role: "depicted", EvidenceKind: "face", EvidenceID: face.FaceID},
		{ContentVersionID: node.CurrentVersionID, Role: "depicted", EvidenceKind: "face", EvidenceID: face.FaceID},
	})
	candidate.Reason = photostore.PersonCandidateReasonFaceMatch
	candidate = storetest.OpenCandidateForTest(t, s, candidate)
	storetest.MustDecideCandidate(t, s, peoplestore.CandidateDecision{CandidateID: candidate.CandidateID, ExpectedRevision: candidate.Revision, Action: "reject"})

	faces, _ := storetest.MustFacesOf(t, s, node.CurrentVersionID)
	require.Empty(t, faces[0].RejectedPersonIDs, "missing evidence does not turn a group rejection into a face rejection")
}

func checkPersonMergeIgnoresCandidateFromPrunedFaceVersion(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)

	survivor := storetest.MustPerson(t, s, "Ada", "operator")
	absorbed := storetest.MustPerson(t, s, "Grace", "operator")
	node, face := storetest.FaceForDecisionTest(t, s, "")
	storetest.DecideFaceForTest(t, s, node, face.FaceID, absorbed.PersonID, "reject")
	updated, current := storetest.MustReplace(t, s, node.ID, node.Revision, storetest.FakeHash("b2"), 20, "image/jpeg")
	storetest.MustPrune(t, s, node.ID, updated.Revision, store.VersionPruneSelector{AllPrior: true})
	storetest.MustPhotoFace(t, s, current.ID, face.FaceID, face.Box, survivor.PersonID)
	survivor = storetest.MustPersonByID(t, s, survivor.PersonID)
	absorbed = storetest.MustPersonByID(t, s, absorbed.PersonID)
	mustMergePersons(t, s, survivor.PersonID, absorbed.PersonID, uuid.NewString(), survivor.Revision, absorbed.Revision)
	faces, _ := storetest.MustFacesOf(t, s, current.ID)
	require.Len(t, faces, 1)
	require.Empty(t, faces[0].RejectedPersonIDs)
	storetest.CheckRetentionMetadata(t, s)
}

func checkPhotoFaceMergeKeepsSurvivorSuggestion(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	survivor := storetest.MustPerson(t, s, "Ada", "operator")
	absorbed := storetest.MustPerson(t, s, "Ada duplicate", "operator")
	n, f := storetest.FaceForDecisionTest(t, s, "")
	occurrence := []photostore.PersonCandidateOccurrence{{ContentVersionID: n.CurrentVersionID, Role: "depicted", EvidenceKind: "face", EvidenceID: f.FaceID}}
	var suggestions []photostore.PersonMatchCandidate
	for _, p := range []photostore.Person{survivor, absorbed} {
		c := storetest.CandidateForTest(t, "face:"+f.FaceID, "Face", p.PersonID, occurrence)
		c.Reason = photostore.PersonCandidateReasonFaceMatch
		suggestions = append(suggestions, storetest.OpenCandidateForTest(t, s, c))
	}
	mustMergePersons(t, s, survivor.PersonID, absorbed.PersonID, uuid.NewString(), survivor.Revision, absorbed.Revision)
	open, _, err := s.PersonCandidates(ctx, "open", 250, 0)
	require.NoError(t, err)
	require.Len(t, open, 1)
	require.Equal(t, suggestions[0].CandidateID, open[0].CandidateID)
	require.Equal(t, survivor.PersonID, open[0].SuggestedPersonID)
	storetest.CheckRetentionMetadata(t, s)
}

func checkPhotoFaceNamingSupersedesOtherSuggestions(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	for _, decision := range []string{"name", "link"} {
		t.Run(decision, func(t *testing.T) {
			t.Parallel()
			s := newStore(t)
			ctx := t.Context()
			named := storetest.MustPerson(t, s, "Ada", "operator")
			other := storetest.MustPerson(t, s, "Grace", "operator")
			n, f := storetest.FaceForDecisionTest(t, s, "")
			suggest := func(personID string) photostore.PersonMatchCandidate {
				c := storetest.CandidateForTest(t, "face:"+f.FaceID, "Face", personID, []photostore.PersonCandidateOccurrence{{ContentVersionID: n.CurrentVersionID, Role: "depicted", EvidenceKind: "face", EvidenceID: f.FaceID}})
				c.Reason = photostore.PersonCandidateReasonFaceMatch
				return storetest.OpenCandidateForTest(t, s, c)
			}
			stale := suggest(other.PersonID)
			var receipt photostore.PhotoFaceDecisionReceipt
			if decision == "name" {
				receipt = storetest.DecideFaceForTest(t, s, n, f.FaceID, named.PersonID, "name")
			} else {
				chosen := suggest(named.PersonID)
				storetest.MustDecideCandidate(t, s, peoplestore.CandidateDecision{CandidateID: chosen.CandidateID, ExpectedRevision: chosen.Revision, Action: "link", PersonID: named.PersonID})
			}
			open, _, err := s.PersonCandidates(ctx, "open", 250, 0)
			require.NoError(t, err)
			require.Empty(t, open)
			storetest.CheckRetentionMetadata(t, s)
			if decision == "name" {
				storetest.MustUndoFace(t, s, receipt.ReceiptID)
				open, _, err = s.PersonCandidates(ctx, "open", 250, 0)
				require.NoError(t, err)
				require.Len(t, open, 1)
				require.Equal(t, stale.CandidateID, open[0].CandidateID)
			}
		})
	}
}

func checkPhotoFaceWithdrawalUndoFencedByLaterRejection(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	p := storetest.MustPerson(t, s, "Ada", "operator")
	q := storetest.MustPerson(t, s, "Grace", "operator")
	n, f := storetest.FaceForDecisionTest(t, s, "")
	raw, err := json.Marshal([]photostore.PersonCandidateOccurrence{{ContentVersionID: n.CurrentVersionID, Role: "depicted", EvidenceKind: "face", EvidenceID: f.FaceID}})
	require.NoError(t, err)
	c, err := photostore.NormalizePersonCandidate(photostore.PersonMatchCandidate{ActorKey: "face:" + f.FaceID, DisplayName: "Face", SuggestedPersonID: p.PersonID, Reason: "face_match", Evidence: raw})
	require.NoError(t, err)
	storetest.MustExec(t, s.DB, `WITH RECURSIVE slots(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM slots WHERE i<999) INSERT INTO persons(person_id,display_name,display_name_folded,origin,state,revision,created_at,updated_at) SELECT '00000000-0000-4000-8000-' || substr('000000000000' || CAST(i AS TEXT),length(CAST(i AS TEXT))+1,12),'Synthetic person','synthetic person','operator','curated',1,$1,$2 FROM slots`, corestore.NowRFC3339(), corestore.NowRFC3339())
	require.NoError(t, s.WithLogicalTx(ctx, func(tx *sql.Tx) error {
		for i := 1; i <= 999; i++ {
			input := c
			input.SuggestedPersonID = fmt.Sprintf("00000000-0000-4000-8000-%012d", i)
			if _, _, err := s.RetainPersonCandidate(ctx, tx, input, true); err != nil {
				return err
			}
		}
		_, err := tx.ExecContext(ctx, `UPDATE person_match_candidates SET state='rejected',decided_at=$1`, corestore.NowRFC3339())
		return err
	}))
	storetest.DecideFaceForTest(t, s, n, f.FaceID, p.PersonID, "reject")
	withdrawn := storetest.DecideFaceForTest(t, s, n, f.FaceID, p.PersonID, "withdraw_rejection")
	storetest.DecideFaceForTest(t, s, n, f.FaceID, q.PersonID, "reject")
	_, err = s.UndoPhotoFaceDecision(ctx, withdrawn.ReceiptID)
	require.ErrorIs(t, err, corestore.ErrStaleRevision)
	faces, _ := storetest.MustFacesOf(t, s, n.CurrentVersionID)
	require.Len(t, faces[0].RejectedPersonIDs, 1000)
	storetest.CheckRetentionMetadata(t, s)
}

func checkPhotoFaceClearedKeyUndoIgnoresRequestPhoto(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)

	p := storetest.MustPerson(t, s, "Ada", "operator")
	n, f := storetest.FaceForDecisionTest(t, s, p.PersonID)
	storetest.MustDecideFace(t, s, n.CurrentVersionID, photostore.PhotoFaceDecisionRequest{FaceID: f.FaceID, PersonID: p.PersonID, Action: "key", Revision: f.Revision, PersonRevision: p.Revision})
	unrelated := storetest.BrowsePhotoNode(t, s, "unrelated.jpg", storetest.FakeHash("c1"), "image/jpeg")
	cleared := storetest.MustDecideFace(t, s, unrelated.CurrentVersionID, photostore.PhotoFaceDecisionRequest{PersonID: p.PersonID, Action: "key", PersonRevision: p.Revision + 1})
	require.Empty(t, storetest.PersonKeyFaceForTest(t, s, p.PersonID))
	storetest.MustTrash(t, s, unrelated.ID, unrelated.Revision)
	storetest.MustUndoFace(t, s, cleared.ReceiptID)
	require.Equal(t, f.FaceID, storetest.PersonKeyFaceForTest(t, s, p.PersonID))
	storetest.CheckRetentionMetadata(t, s)
}
