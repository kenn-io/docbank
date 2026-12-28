package store

import (
	"bytes"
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
)

// buildFaceMatchCandidateForTest inserts an open face_match candidate linked
// to face through the native candidate writer, padded with extra occurrence
// entries so its evidence (and so the receipt that touches it) can be grown to
// a controlled size.
func buildFaceMatchCandidateForTest(t *testing.T, s *Store, versionID, faceID string, slot, padOccurrences int) {
	t.Helper()
	occ := []photostore.PersonCandidateOccurrence{{ContentVersionID: versionID, Role: "depicted", EvidenceKind: "face", EvidenceID: faceID}}
	for j := range padOccurrences {
		occ = append(occ, photostore.PersonCandidateOccurrence{ContentVersionID: versionID, Role: "depicted", EvidenceKind: "face", EvidenceID: fmt.Sprintf("00000000-0000-4000-9001-%03d%09d", slot, j)})
	}
	raw, err := json.Marshal(occ)
	require.NoError(t, err)
	normalized, err := photostore.NormalizePersonCandidate(photostore.PersonMatchCandidate{ActorKey: "face:" + faceID, DisplayName: "Face", Reason: photostore.PersonCandidateReasonFaceMatch, Evidence: raw})
	require.NoError(t, err)
	normalized.CandidateID = fmt.Sprintf("00000000-0000-4000-9000-%012d", slot)
	require.NoError(t, s.WithLogicalTx(t.Context(), func(tx *sql.Tx) error {
		_, retained, err := s.OpenPersonCandidate(t.Context(), tx, normalized)
		require.True(t, retained)
		return err
	}))
}

// TestPhotoFaceDecisionDismissReservesUndoBudget covers a dismiss whose own
// receipt fits the 1 MiB limit by a handful of bytes, but whose undo -- which
// adds undo_of and advances every touched revision -- would not have. Before
// reserving that headroom, such a dismiss would have been accepted and then
// stuck: no undo could ever be written for it. The same shape of dismiss, sized
// so its reserved budget still fits, is not blocked and can be undone.
func TestPhotoFaceDecisionDismissReservesUndoBudget(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name          string
		lastPadding   int
		refusedAsHuge bool
	}{{"over the reserved budget", 25, true}, {"near the limit", 15, false}} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestStore(t)
			ctx := t.Context()
			node, face := faceForDecisionTest(t, s, "")
			for i := range 12 {
				buildFaceMatchCandidateForTest(t, s, node.CurrentVersionID, face.FaceID, i, 100)
			}
			buildFaceMatchCandidateForTest(t, s, node.CurrentVersionID, face.FaceID, 12, tc.lastPadding)
			receipt, err := s.DecidePhotoFace(ctx, node.CurrentVersionID, photostore.PhotoFaceDecisionRequest{FaceID: face.FaceID, Action: "dismiss", Revision: face.Revision})
			if tc.refusedAsHuge {
				require.ErrorIs(t, err, processingstore.ErrInvalidPhotoFace)
			} else {
				require.NoError(t, err)
				mustUndoFace(t, s, receipt.ReceiptID)
			}
			require.NoError(t, s.ValidateMetadata(ctx))
		})
	}
}

func faceForDecisionTest(t *testing.T, s *Store, person string) (corestore.Node, processingstore.PhotoFace) {
	t.Helper()
	node := browsePhotoNode(t, s, "portrait.jpg", fakeHash("f1"), "image/jpeg")
	face := mustPhotoFace(t, s, node.CurrentVersionID, uuid.NewString(), document.FaceBox{Width: .3, Height: .4}, person)
	return node, face
}

func decideFaceForTest(t *testing.T, s *Store, node corestore.Node, faceID, person, action string) photostore.PhotoFaceDecisionReceipt {
	t.Helper()
	faces, _ := mustFacesOf(t, s, node.CurrentVersionID)
	var rev int64
	for _, f := range faces {
		if f.FaceID == faceID {
			rev = f.Revision
		}
	}
	receipt := mustDecideFace(t, s, node.CurrentVersionID, photostore.PhotoFaceDecisionRequest{FaceID: faceID, PersonID: person, Action: action, Revision: rev})
	return receipt
}

func checkPhotoFaceDecisionNameRetractUndo(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	p := mustPerson(t, s, "Ada", "operator")
	node, face := faceForDecisionTest(t, s, "")
	named := decideFaceForTest(t, s, node, face.FaceID, p.PersonID, "name")
	require.NotEmpty(t, named.ReceiptID)
	faces, assertions := mustFacesOf(t, s, node.CurrentVersionID)
	require.Equal(t, int64(2), faces[0].Revision)
	require.Equal(t, p.PersonID, assertions[0].PersonID)
	_, err := s.DecidePhotoFace(ctx, node.CurrentVersionID, photostore.PhotoFaceDecisionRequest{FaceID: face.FaceID, Action: "retract", Revision: 1})
	require.ErrorIs(t, err, corestore.ErrStaleRevision)
	undo := mustUndoFace(t, s, named.ReceiptID)
	faces, _ = mustFacesOf(t, s, node.CurrentVersionID)
	require.Empty(t, faces[0].AssertionID)
	_, err = s.UndoPhotoFaceDecision(ctx, named.ReceiptID)
	require.ErrorIs(t, err, corestore.ErrStaleRevision)
	mustUndoFace(t, s, undo.ReceiptID)
	faces, _ = mustFacesOf(t, s, node.CurrentVersionID)
	require.NotEmpty(t, faces[0].AssertionID)
	retracted := decideFaceForTest(t, s, node, face.FaceID, "", "retract")
	faces, assertions = mustFacesOf(t, s, node.CurrentVersionID)
	require.Empty(t, faces[0].AssertionID)
	require.Empty(t, assertions)
	mustUndoFace(t, s, retracted.ReceiptID)
	checkRetentionMetadata(t, s)
}

func checkPhotoFaceDecisionRejectDismissRename(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)

	ada := mustPerson(t, s, "Ada", "operator")
	grace := mustPerson(t, s, "Grace", "operator")
	node, face := faceForDecisionTest(t, s, ada.PersonID)
	rejected := decideFaceForTest(t, s, node, face.FaceID, ada.PersonID, "reject")
	faces, assertions := mustFacesOf(t, s, node.CurrentVersionID)
	require.Empty(t, faces[0].AssertionID)
	require.Empty(t, assertions)
	require.Equal(t, []string{ada.PersonID}, faces[0].RejectedPersonIDs)
	mustUndoFace(t, s, rejected.ReceiptID)
	decideFaceForTest(t, s, node, face.FaceID, grace.PersonID, "name")
	_, assertions = mustFacesOf(t, s, node.CurrentVersionID)
	require.Equal(t, grace.PersonID, assertions[0].PersonID)
	decideFaceForTest(t, s, node, face.FaceID, ada.PersonID, "reject")
	faces, assertions = mustFacesOf(t, s, node.CurrentVersionID)
	require.NotEmpty(t, faces[0].AssertionID)
	require.Equal(t, grace.PersonID, assertions[0].PersonID)
	dismissed := decideFaceForTest(t, s, node, face.FaceID, "", "dismiss")
	faces, _ = mustFacesOf(t, s, node.CurrentVersionID)
	require.True(t, faces[0].Dismissed)
	mustUndoFace(t, s, dismissed.ReceiptID)
	decideFaceForTest(t, s, node, face.FaceID, ada.PersonID, "name")
	faces, _ = mustFacesOf(t, s, node.CurrentVersionID)
	require.Empty(t, faces[0].RejectedPersonIDs)
	require.False(t, faces[0].Dismissed)
	decideFaceForTest(t, s, node, face.FaceID, "", "dismiss")
	receipt := decideFaceForTest(t, s, node, face.FaceID, ada.PersonID, "reject")
	faces, _ = mustFacesOf(t, s, node.CurrentVersionID)
	require.True(t, faces[0].Dismissed)
	require.Equal(t, []string{ada.PersonID}, faces[0].RejectedPersonIDs)
	mustUndoFace(t, s, receipt.ReceiptID)
	faces, _ = mustFacesOf(t, s, node.CurrentVersionID)
	require.True(t, faces[0].Dismissed)
	require.Empty(t, faces[0].RejectedPersonIDs)
	decideFaceForTest(t, s, node, face.FaceID, ada.PersonID, "name")
	faces, assertions = mustFacesOf(t, s, node.CurrentVersionID)
	require.False(t, faces[0].Dismissed)
	require.Equal(t, assertions[0].AssertionID, faces[0].AssertionID)
	require.Equal(t, ada.PersonID, assertions[0].PersonID)
	checkRetentionMetadata(t, s)
}

func TestPhotoFaceDecisionKeyFaceAndSplit(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"split", "locked old key"} {
		t.Run(mode, func(t *testing.T) {
			s := newTestStore(t)
			ctx := t.Context()
			p := mustPerson(t, s, "Ada", "operator")
			node, face := faceForDecisionTest(t, s, p.PersonID)
			mustDecideFace(t, s, node.CurrentVersionID, photostore.PhotoFaceDecisionRequest{FaceID: face.FaceID, PersonID: p.PersonID, Action: "key", Revision: face.Revision, PersonRevision: p.Revision})
			if mode == "locked old key" {
				asset := mustAssetOf(t, s, node.ID)
				require.NoError(t, s.SetupPhotoHidden(ctx, "synthetic-passcode"))
				mustHideAsset(t, s, asset.ID, asset.Revision, true)
				n := browsePhotoNode(t, s, "second.jpg", fakeHash("b2"), "image/jpeg")
				next := mustPhotoFace(t, s, n.CurrentVersionID, uuid.NewString(), document.FaceBox{Width: .2, Height: .2}, p.PersonID)
				receipt := mustDecideFace(t, s, n.CurrentVersionID, photostore.PhotoFaceDecisionRequest{FaceID: next.FaceID, PersonID: p.PersonID, Action: "key", Revision: 1, PersonRevision: 2})
				require.Equal(t, next.FaceID, personKeyFaceForTest(t, s, p.PersonID))
				detail := mustPersonDetail(t, s, p.PersonID, photostore.PersonAssertionPage{})
				require.Equal(t, next.FaceID, detail.KeyFaceID)
				mustUndoFace(t, s, receipt.ReceiptID)
				require.Equal(t, face.FaceID, personKeyFaceForTest(t, s, p.PersonID))
				detail = mustPersonDetail(t, s, p.PersonID, photostore.PersonAssertionPage{})
				require.Empty(t, detail.KeyFaceID)
				restored := restoredFromExport(t, s)
				require.Equal(t, face.FaceID, personKeyFaceForTest(t, restored, p.PersonID))
				require.NoError(t, restored.ValidateMetadata(ctx))
				return
			}
			detail := mustPersonDetail(t, s, p.PersonID, photostore.PersonAssertionPage{})
			require.Equal(t, face.FaceID, detail.KeyFaceID)
			require.Len(t, detail.Assertions, 1)
			_, err := s.DecidePhotoFace(ctx, node.CurrentVersionID, photostore.PhotoFaceDecisionRequest{PersonID: p.PersonID, Action: "key", PersonRevision: 1})
			require.ErrorIs(t, err, corestore.ErrStaleRevision)
			cleared := mustDecideFace(t, s, node.CurrentVersionID, photostore.PhotoFaceDecisionRequest{PersonID: p.PersonID, Action: "key", PersonRevision: 2})
			require.Empty(t, personKeyFaceForTest(t, s, p.PersonID))
			restored := mustUndoFace(t, s, cleared.ReceiptID)
			detail = mustPersonDetail(t, s, p.PersonID, photostore.PersonAssertionPage{})
			split := mustSplitPerson(t, s, peoplestore.PersonSplitRequest{PersonID: p.PersonID, OperationID: uuid.NewString(), DisplayName: "Grace", Revision: detail.Revision, AssertionIDs: []string{detail.Assertions[0].AssertionID}})
			require.Equal(t, []string{face.AssertionID}, split.MovedAssertionIDs)
			require.Empty(t, personKeyFaceForTest(t, s, p.PersonID))
			require.Equal(t, face.FaceID, personKeyFaceForTest(t, s, split.NewPersonID))
			moved := mustPersonDetail(t, s, split.NewPersonID, photostore.PersonAssertionPage{})
			require.Len(t, moved.Assertions, 1)
			require.Equal(t, split.NewPersonID, moved.Assertions[0].PersonID)
			_, err = s.UndoPhotoFaceDecision(ctx, restored.ReceiptID)
			require.ErrorIs(t, err, corestore.ErrStaleRevision)
			require.NoError(t, s.ValidateMetadata(ctx))
		})
	}
}

func checkPhotoFaceDecisionUndoFencesChangedRecords(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	for _, record := range []string{"face", "assertion", "candidate", "person"} {
		t.Run(record, func(t *testing.T) {
			s := newStore(t)
			ctx := t.Context()
			p := mustPerson(t, s, "Ada", "operator")
			node, face := faceForDecisionTest(t, s, "")
			decideFaceForTest(t, s, node, face.FaceID, p.PersonID, "reject")
			receipt := decideFaceForTest(t, s, node, face.FaceID, p.PersonID, "name")
			queries := map[string]string{"face": `UPDATE photo_faces SET revision=revision+1`, "assertion": `UPDATE person_document_assertions SET revision=revision+1`, "candidate": `UPDATE person_match_candidates SET revision=revision+1`, "person": `UPDATE persons SET revision=revision+1`}
			mustExec(t, s.DB, queries[record])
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

		a := mustPerson(t, s, "Ada", "operator")
		n, f := faceForDecisionTest(t, s, "")
		other := mustPhotoFace(t, s, n.CurrentVersionID, uuid.NewString(), document.FaceBox{X: .5, Width: .2, Height: .2}, "")
		r := decideFaceForTest(t, s, n, f.FaceID, a.PersonID, "name")
		require.Len(t, r.Before.Faces, 1)
		require.Empty(t, r.Before.People)
		decideFaceForTest(t, s, n, other.FaceID, "", "dismiss")
		mustUndoFace(t, s, r.ReceiptID)
	})
}

func TestPhotoFaceDecisionHiddenAndRestore(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	p := mustPerson(t, s, "Ada", "operator")
	node, face := faceForDecisionTest(t, s, "")
	receipt := decideFaceForTest(t, s, node, face.FaceID, p.PersonID, "name")
	asset := mustAssetOf(t, s, node.ID)
	require.NoError(t, s.SetupPhotoHidden(ctx, "synthetic-passcode"))
	mustHideAsset(t, s, asset.ID, asset.Revision, true)
	_, err := s.DecidePhotoFace(ctx, node.CurrentVersionID, photostore.PhotoFaceDecisionRequest{FaceID: face.FaceID, Action: "dismiss", Revision: 2})
	require.ErrorIs(t, err, photostore.ErrHiddenLocked)
	_, err = s.UndoPhotoFaceDecision(ctx, receipt.ReceiptID)
	require.ErrorIs(t, err, photostore.ErrHiddenLocked)
	restored := restoredFromExport(t, s)
	_, err = restored.UndoPhotoFaceDecision(unlockedContext(ctx, t, restored, "synthetic-passcode"), receipt.ReceiptID)
	require.NoError(t, err)
	require.NoError(t, restored.ValidateMetadata(ctx))
}

func TestPhotoFaceMergeReviewsContradictions(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name                                                               string
		reverse, hidden, excluded, trashed, retained, bounded, reactivated bool
		visible                                                            int
		hiddenConflict, inaccessible, more                                 bool
	}{
		{name: "forward", visible: 1},
		{name: "reverse", reverse: true, visible: 1},
		{name: "hidden-only", hidden: true, hiddenConflict: true},
		{name: "excluded", excluded: true, inaccessible: true},
		{name: "trashed", trashed: true, inaccessible: true},
		{name: "retained", retained: true, visible: 1},
		{name: "bounded", bounded: true, visible: 20, hiddenConflict: true, more: true},
		{name: "reactivated", reactivated: true, visible: 1},
		{name: "reactivated reverse", reactivated: true, reverse: true, visible: 1},
		{name: "reactivated hidden", reactivated: true, hidden: true, hiddenConflict: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := newTestStore(t)
			ctx := t.Context()
			a, err := s.CreatePerson(ctx, "Ada", "operator")
			require.NoError(t, err)
			b, err := s.CreatePerson(ctx, "Grace", "operator")
			require.NoError(t, err)
			n, f := faceForDecisionTest(t, s, a.PersonID)
			decideFaceForTest(t, s, n, f.FaceID, b.PersonID, "reject")
			rejectedPerson := b.PersonID
			if test.reactivated {
				assertions, err := s.DocumentPersonAssertions(ctx, n.CurrentVersionID)
				require.NoError(t, err)
				assertion := assertions[0]
				assertion.Action = "withdrawn"
				_, err = s.AssertDocumentPerson(ctx, assertion)
				require.NoError(t, err)
				_, err = s.MarkPersonInPhoto(ctx, n.CurrentVersionID, b.PersonID, "")
				require.NoError(t, err)
			}
			var hiddenFaceID string
			if test.bounded {
				for range 20 {
					extra, _, err := s.CreatePhotoFace(ctx, n.CurrentVersionID, uuid.NewString(), document.FaceBox{Width: .2, Height: .2}, a.PersonID)
					require.NoError(t, err)
					decideFaceForTest(t, s, n, extra.FaceID, b.PersonID, "reject")
				}
				hidden := browsePhotoNode(t, s, "hidden-portrait.jpg", fakeHash("b2"), "image/jpeg")
				face, _, err := s.CreatePhotoFace(ctx, hidden.CurrentVersionID, uuid.NewString(), document.FaceBox{Width: .2, Height: .2}, a.PersonID)
				require.NoError(t, err)
				decideFaceForTest(t, s, hidden, face.FaceID, b.PersonID, "reject")
				asset, err := s.PhotoAssetForNode(ctx, hidden.ID)
				require.NoError(t, err)
				require.NoError(t, s.SetupPhotoHidden(ctx, "synthetic-passcode"))
				_, err = s.SetPhotoAssetHidden(ctx, asset.ID, asset.Revision, true)
				require.NoError(t, err)
				hiddenFaceID = face.FaceID
			}
			asset, err := s.PhotoAssetForNode(ctx, n.ID)
			require.NoError(t, err)
			switch {
			case test.reverse:
				a, b = b, a
			case test.hidden:
				require.NoError(t, s.SetupPhotoHidden(ctx, "synthetic-passcode"))
				_, err = s.SetPhotoAssetHidden(ctx, asset.ID, asset.Revision, true)
				hiddenFaceID = f.FaceID
			case test.excluded:
				asset, err = s.SetPhotoAssetExcluded(ctx, asset.ID, asset.Revision, true)
			case test.trashed:
				asset, err = s.TrashPhotoAsset(ctx, asset.ID, asset.Revision)
			case test.retained:
				_, _, err = s.ReplaceContent(ctx, n.ID, n.Revision, fakeHash("b2"), 20, "image/jpeg")
			}
			require.NoError(t, err)
			_, err = s.MergePersons(ctx, a.PersonID, b.PersonID, uuid.NewString(), 1, 1)
			var conflict *peoplestore.PersonFaceMergeConflictError
			require.ErrorAs(t, err, &conflict)
			require.Equal(t, test.hiddenConflict, conflict.HiddenConflict)
			if hiddenFaceID != "" {
				for _, face := range conflict.Faces {
					require.NotEqual(t, hiddenFaceID, face.FaceID)
				}
				require.NotContains(t, err.Error(), hiddenFaceID)
			}
			require.Len(t, conflict.Faces, test.visible)
			require.Equal(t, test.more, conflict.More)
			if test.more {
				require.Contains(t, err.Error(), "more faces also conflict")
			}
			require.Equal(t, test.inaccessible, conflict.InaccessibleConflict)
			if test.visible == 1 {
				// A retained conflict names the replaced version, not the current one.
				require.Equal(t, []peoplestore.PersonFaceMergeConflict{{FaceID: f.FaceID, ContentVersionID: n.CurrentVersionID}}, conflict.Faces)
				require.Contains(t, err.Error(), "face "+f.FaceID+" on version "+n.CurrentVersionID)
			}
			if test.inaccessible {
				require.NotContains(t, err.Error(), f.FaceID)
				if test.excluded {
					_, err = s.SetPhotoAssetExcluded(ctx, asset.ID, asset.Revision, false)
				} else {
					node, e := s.NodeByID(ctx, n.ID)
					require.NoError(t, e)
					_, _, err = s.Restore(ctx, node.ID, node.Revision)
				}
				require.NoError(t, err)
				_, err = s.MergePersons(ctx, a.PersonID, b.PersonID, uuid.NewString(), 1, 1)
				require.ErrorAs(t, err, &conflict)
				require.Equal(t, []peoplestore.PersonFaceMergeConflict{{FaceID: f.FaceID, ContentVersionID: n.CurrentVersionID}}, conflict.Faces)
			}

			if test.reactivated {
				if test.hidden {
					ctx = unlockedContext(ctx, t, s, "synthetic-passcode")
				}
				faces, _, _, err := s.PhotoFacePersonNames(ctx, n.CurrentVersionID)
				require.NoError(t, err)
				_, err = s.DecidePhotoFace(ctx, n.CurrentVersionID, photostore.PhotoFaceDecisionRequest{FaceID: f.FaceID, PersonID: rejectedPerson, Action: "withdraw_rejection", Revision: faces[0].Revision})
				require.NoError(t, err)
				_, err = s.MergePersons(ctx, a.PersonID, b.PersonID, uuid.NewString(), 1, 1)
				require.NoError(t, err)
				faces, assertions, _, err := s.PhotoFacePersonNames(ctx, n.CurrentVersionID)
				require.NoError(t, err)
				require.Len(t, assertions, 1)
				require.Equal(t, "assert", assertions[0].Action)
				require.Equal(t, assertions[0].AssertionID, faces[0].AssertionID)
				require.Empty(t, faces[0].RejectedPersonIDs)
				require.NoError(t, s.ValidateMetadata(ctx))
			}
			if test.excluded || test.trashed || test.retained {
				if test.retained {
					detail, err := s.PersonDetailPage(ctx, a.PersonID, photostore.PersonAssertionPage{})
					require.NoError(t, err)
					require.Len(t, detail.Assertions, 1)
				}
				receipt := decideFaceForTest(t, s, n, f.FaceID, b.PersonID, "withdraw_rejection")
				faces, _, _, err := s.PhotoFacePersonNames(ctx, n.CurrentVersionID)
				require.NoError(t, err)
				require.NotEmpty(t, faces[0].AssertionID)
				require.Empty(t, faces[0].RejectedPersonIDs)
				_, err = s.MergePersons(ctx, a.PersonID, b.PersonID, uuid.NewString(), 1, 1)
				require.NoError(t, err)
				if test.retained {
					_, err = s.UndoPhotoFaceDecision(ctx, receipt.ReceiptID)
					require.ErrorIs(t, err, corestore.ErrStaleRevision)
				}
			}
		})
	}
}

func checkPhotoFaceDecisionGroupedRejection(t *testing.T, newStore func(*testing.T) *Store) {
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
			p := mustPerson(t, s, "Ada", "operator")
			node, face := faceForDecisionTest(t, s, "")
			other := mustPhotoFace(t, s, node.CurrentVersionID, uuid.NewString(), document.FaceBox{X: .5, Width: .2, Height: .2}, "")
			c := candidateForTest(t, "face:"+face.FaceID, "Ada", p.PersonID, []photostore.PersonCandidateOccurrence{{ContentVersionID: node.CurrentVersionID, Role: "depicted", EvidenceKind: "face", EvidenceID: face.FaceID}, {ContentVersionID: node.CurrentVersionID, Role: "depicted", EvidenceKind: "face", EvidenceID: other.FaceID}})
			c.Reason = photostore.PersonCandidateReasonFaceMatch
			c = openCandidateForTest(t, s, c)
			mustDecideCandidate(t, s, peoplestore.CandidateDecision{CandidateID: c.CandidateID, ExpectedRevision: c.Revision, Action: "reject"})
			if test.retired {
				mustRetirePerson(t, s, p.PersonID, p.Revision)
			}
			receipt := decideFaceForTest(t, s, node, face.FaceID, p.PersonID, test.action)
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
			faces, _ := mustFacesOf(t, s, node.CurrentVersionID)
			for _, f := range faces {
				require.Empty(t, f.RejectedPersonIDs, "an exact group rejection cannot mask either member")
			}
			mustUndoFace(t, s, receipt.ReceiptID)
			checkRetentionMetadata(t, s)
		})
	}
}

func checkPhotoFaceDecisionUndoRejectsReusedPreviousKeyFace(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	person := mustPerson(t, s, "Ada", "operator")
	previousNode, previousFace := faceForDecisionTest(t, s, person.PersonID)
	mustDecideFace(t, s, previousNode.CurrentVersionID, photostore.PhotoFaceDecisionRequest{
		FaceID: previousFace.FaceID, PersonID: person.PersonID, Action: "key",
		Revision: previousFace.Revision, PersonRevision: person.Revision,
	})

	currentNode := browsePhotoNode(t, s, "second.jpg", fakeHash("c1"), "image/jpeg")
	currentFace := mustPhotoFace(t, s, currentNode.CurrentVersionID, uuid.NewString(), document.FaceBox{Width: .2, Height: .2}, person.PersonID)
	personDetail := mustPersonDetail(t, s, person.PersonID, photostore.PersonAssertionPage{})
	changed := mustDecideFace(t, s, currentNode.CurrentVersionID, photostore.PhotoFaceDecisionRequest{
		FaceID: currentFace.FaceID, PersonID: person.PersonID, Action: "key",
		Revision: currentFace.Revision, PersonRevision: personDetail.Revision,
	})
	require.Equal(t, previousNode.CurrentVersionID, changed.Before.People[0].KeyFaceContentVersionID)
	require.Equal(t, currentNode.CurrentVersionID, changed.After.People[0].KeyFaceContentVersionID)

	updated, replacementVersion := mustReplace(t, s, previousNode.ID, previousNode.Revision, fakeHash("b2"), 20, "image/jpeg")
	mustPrune(t, s, previousNode.ID, updated.Revision, VersionPruneSelector{AllPrior: true})
	mustPhotoFace(t, s, replacementVersion.ID, previousFace.FaceID, previousFace.Box, person.PersonID)

	_, err := s.UndoPhotoFaceDecision(ctx, changed.ReceiptID)
	require.ErrorIs(t, err, corestore.ErrStaleRevision)
	require.Equal(t, currentFace.FaceID, personKeyFaceForTest(t, s, person.PersonID))
	checkRetentionMetadata(t, s)
}

func TestPhotoFaceDecisionReceiptRejectsInvalidShape(t *testing.T) {
	t.Parallel()
	t.Run("unrelated created person", func(t *testing.T) {
		s := newTestStore(t)

		node, face := faceForDecisionTest(t, s, "")
		receipt := mustDecideFace(t, s, node.CurrentVersionID, photostore.PhotoFaceDecisionRequest{Action: "name", FaceID: face.FaceID, PersonName: "Grace", Revision: face.Revision, OperationID: uuid.NewString()})
		person := mustPerson(t, s, "Ada", "operator")
		receipt.CreatedPerson.PersonID = person.PersonID
		before, err := json.Marshal(receipt.Before)
		require.NoError(t, err)
		after, err := json.Marshal(photostore.PhotoFaceReceiptAfter{RequestSHA256: receipt.RequestSHA256, ReceiptID: receipt.ReceiptID, After: receipt.After, CreatedPerson: receipt.CreatedPerson})
		require.NoError(t, err)
		_, err = photostore.DecodeFaceDecisionReceipt(before, after, receipt.ReceiptID)
		require.ErrorIs(t, err, processingstore.ErrInvalidPhotoFace)
	})
	t.Run("face from another version", func(t *testing.T) {
		s := newTestStore(t)
		ctx := t.Context()
		node, face := faceForDecisionTest(t, s, "")
		receipt := decideFaceForTest(t, s, node, face.FaceID, "", "dismiss")
		receipt.After.Faces[0].ContentVersionID = uuid.NewString()
		raw, err := json.Marshal(photostore.PhotoFaceReceiptAfter{ReceiptID: receipt.ReceiptID, After: receipt.After})
		require.NoError(t, err)
		mustExec(t, s.DB, `UPDATE photo_change_receipts SET after_json=$1 WHERE receipt_id=$2`, string(raw), receipt.ReceiptID)
		_, err = s.UndoPhotoFaceDecision(ctx, receipt.ReceiptID)
		require.ErrorIs(t, err, processingstore.ErrInvalidPhotoFace)
		require.Error(t, s.ValidateMetadata(ctx))
	})
	for _, delta := range []string{"face", "assertion", "candidate", "person"} {
		t.Run("photo mark with "+delta, func(t *testing.T) {
			s := newTestStore(t)

			node, face := faceForDecisionTest(t, s, "")
			person := mustPerson(t, s, "Ada", "operator")
			mark := mustMarkPerson(t, s, node.CurrentVersionID, person.PersonID, "")
			var receipt photostore.PhotoFaceDecisionReceipt
			if delta == "face" {
				receipt = decideFaceForTest(t, s, node, face.FaceID, person.PersonID, "name")
			} else {
				receipt = mustDecideFace(t, s, node.CurrentVersionID, photostore.PhotoFaceDecisionRequest{AssertionID: mark.AssertionID, Action: "retract", Revision: mark.Revision})
			}
			switch delta {
			case "face":
				require.NoError(t, photostore.ValidateFaceDecisionReceipt(receipt, receipt.ReceiptID))
				receipt.After.Assertions[0].PhotoMark = false
			case "assertion":
				other := mustPerson(t, s, "Grace", "operator")
				decideFaceForTest(t, s, node, face.FaceID, other.PersonID, "name")
				unrelated := decideFaceForTest(t, s, node, face.FaceID, "", "dismiss")
				receipt.Before.Assertions = append(receipt.Before.Assertions, unrelated.Before.Assertions...)
				receipt.After.Assertions = append(receipt.After.Assertions, unrelated.After.Assertions...)
				if receipt.Before.Assertions[0].AssertionID > receipt.Before.Assertions[1].AssertionID {
					receipt.Before.Assertions[0], receipt.Before.Assertions[1] = receipt.Before.Assertions[1], receipt.Before.Assertions[0]
					receipt.After.Assertions[0], receipt.After.Assertions[1] = receipt.After.Assertions[1], receipt.After.Assertions[0]
				}
			case "candidate":
				buildFaceMatchCandidateForTest(t, s, node.CurrentVersionID, face.FaceID, 99, 0)
				dismissed := decideFaceForTest(t, s, node, face.FaceID, "", "dismiss")
				receipt.Before.Candidates, receipt.After.Candidates = dismissed.Before.Candidates, dismissed.After.Candidates
			case "person":
				receipt.Before.People = []photostore.FaceDecisionPerson{{PersonID: person.PersonID, Revision: 1}}
				receipt.After.People = []photostore.FaceDecisionPerson{{PersonID: person.PersonID, Revision: 2}}
			}
			before, err := json.Marshal(receipt.Before)
			require.NoError(t, err)
			after, err := json.Marshal(photostore.PhotoFaceReceiptAfter{RequestSHA256: receipt.RequestSHA256, ReceiptID: receipt.ReceiptID, After: receipt.After})
			require.NoError(t, err)
			_, err = photostore.DecodeFaceDecisionReceipt(before, after, receipt.ReceiptID)
			require.ErrorIs(t, err, processingstore.ErrInvalidPhotoFace)
		})
	}
}

func personKeyFaceForTest(t *testing.T, s *Store, id string) string {
	t.Helper()
	var key string
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COALESCE(key_face_id,'') FROM persons WHERE person_id=$1`, id).Scan(&key))
	return key
}

func checkPhotoFaceDecisionWithdrawalMerge(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)

	a := mustPerson(t, s, "Ada", "operator")
	b := mustPerson(t, s, "Duplicate", "operator")
	n, f := faceForDecisionTest(t, s, "")
	r := decideFaceForTest(t, s, n, f.FaceID, a.PersonID, "name")
	mustUndoFace(t, s, r.ReceiptID)
	assertions := mustAssertions(t, s, n.CurrentVersionID)
	require.Equal(t, "withdrawn", assertions[0].Action)
	mustPhotoFace(t, s, n.CurrentVersionID, uuid.NewString(), document.FaceBox{X: .5, Width: .2, Height: .2}, b.PersonID)
	mustMergePersons(t, s, a.PersonID, b.PersonID, uuid.NewString(), 1, 1)
	checkRetentionMetadata(t, s)
	decideFaceForTest(t, s, n, f.FaceID, a.PersonID, "name")
}

func TestPhotoFaceDecisionUndoSharedAssertion(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name                                                             string
		reverse, key, undoBoth, explicitWithdrawal, roundTrip, moveAsset bool
	}{
		{name: "first with key", key: true},
		{name: "second with key", reverse: true, key: true},
		{name: "first then second", undoBoth: true},
		{name: "second then first", reverse: true, undoBoth: true},
		{name: "earlier retraction", roundTrip: true},
		{name: "earlier retraction after asset move", roundTrip: true, moveAsset: true},
		{name: "explicit withdrawal", explicitWithdrawal: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := newTestStore(t)
			ctx := t.Context()
			p := mustPerson(t, s, "Ada", "operator")
			n, first := faceForDecisionTest(t, s, "")
			second := mustPhotoFace(t, s, n.CurrentVersionID, uuid.NewString(), document.FaceBox{X: .5, Width: .2, Height: .2}, "")
			a := decideFaceForTest(t, s, n, first.FaceID, p.PersonID, "name")
			b := decideFaceForTest(t, s, n, second.FaceID, p.PersonID, "name")
			remaining := second
			if test.reverse {
				remaining, a, b = first, b, a
			}
			switch {
			case test.key:
				mustDecideFace(t, s, n.CurrentVersionID, photostore.PhotoFaceDecisionRequest{FaceID: remaining.FaceID, PersonID: p.PersonID, Action: "key", Revision: 2, PersonRevision: p.Revision})
				mustUndoFace(t, s, a.ReceiptID)
				require.Equal(t, remaining.FaceID, personKeyFaceForTest(t, s, p.PersonID))
			case test.undoBoth:
				mustUndoFace(t, s, a.ReceiptID)
				lastUndo := mustUndoFace(t, s, b.ReceiptID)
				faces, assertions := mustFacesOf(t, s, n.CurrentVersionID)
				for _, face := range faces {
					require.Empty(t, face.AssertionID)
				}
				require.Empty(t, assertions)
				require.NoError(t, s.ValidateMetadata(ctx))
				mustUndoFace(t, s, lastUndo.ReceiptID)
			case test.explicitWithdrawal:
				r := decideFaceForTest(t, s, n, first.FaceID, "", "retract")
				assertions := mustAssertions(t, s, n.CurrentVersionID)
				assertion := assertions[0]
				assertion.Action = "withdrawn"
				mustAssertPerson(t, s, assertion)
				var before, after bytes.Buffer
				require.NoError(t, s.ExportMetadata(ctx, &before))
				_, err := s.UndoPhotoFaceDecision(ctx, r.ReceiptID)
				require.ErrorIs(t, err, corestore.ErrStaleRevision)
				require.NoError(t, s.ExportMetadata(ctx, &after))
				require.Equal(t, before.String(), after.String())
				return
			case test.roundTrip:
				const note = "Ada \"quoted\"\n雪"
				mustExec(t, s.DB, `UPDATE person_document_assertions SET note=$1 WHERE assertion_id=$2`, note, a.After.Faces[0].AssertionID)
				r := decideFaceForTest(t, s, n, first.FaceID, "", "retract")
				decideFaceForTest(t, s, n, second.FaceID, "", "retract")
				restored := restoredFromExport(t, s)
				s = restored
				var assetID string
				require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT asset_id FROM photo_change_receipts WHERE receipt_id=$1`, r.ReceiptID).Scan(&assetID))
				asset := mustAssetOf(t, s, n.ID)
				require.Equal(t, asset.ID, assetID)
				if test.moveAsset {
					targetNode := browsePhotoNode(t, s, "other-portrait.jpg", fakeHash("a2"), "image/jpeg")
					targetAsset := mustAssetOf(t, s, targetNode.ID)
					mustDetach(t, s, asset.ID, asset.Revision, asset.Files[0].ID, photostore.PhotoDetachOptions{})
					mustAttach(t, s, targetAsset.ID, targetAsset.Revision, n.ID, photostore.PhotoRoleImage, nil)
				}
				remaining = first
				undo := mustUndoFace(t, s, r.ReceiptID)
				faces, assertions := mustFacesOf(t, s, n.CurrentVersionID)
				require.Len(t, assertions, 1)
				require.Equal(t, note, assertions[0].Note)
				for _, face := range faces {
					if face.FaceID == remaining.FaceID {
						require.Equal(t, assertions[0].AssertionID, face.AssertionID)
					} else {
						require.Empty(t, face.AssertionID)
					}
				}
				mustUndoFace(t, s, undo.ReceiptID)
				require.NoError(t, s.ValidateMetadata(ctx))
				return
			}
			faces, assertions := mustFacesOf(t, s, n.CurrentVersionID)
			require.Len(t, assertions, 1)
			for _, face := range faces {
				if face.FaceID == remaining.FaceID {
					require.Equal(t, assertions[0].AssertionID, face.AssertionID)
				} else {
					require.Empty(t, face.AssertionID)
				}
			}
			require.NoError(t, s.ValidateMetadata(ctx))
		})
	}
	checkSuppression := func(shared bool) func(*testing.T, *Store, photostore.Person) {
		return func(t *testing.T, s *Store, p photostore.Person) {
			t.Helper()
			ctx := t.Context()
			n, f := faceForDecisionTest(t, s, p.PersonID)
			if shared {
				mustPhotoFace(t, s, n.CurrentVersionID, uuid.NewString(), document.FaceBox{X: .5, Width: .2, Height: .2}, p.PersonID)
			}
			assertion := mustAssertions(t, s, n.CurrentVersionID)[0]
			assertion.Action = "suppress"
			mustAssertPerson(t, s, assertion)
			receipt := decideFaceForTest(t, s, n, f.FaceID, "", "retract")
			rows := mustAssertions(t, s, n.CurrentVersionID)
			require.Equal(t, "suppress", rows[0].Action)
			undo := mustUndoFace(t, s, receipt.ReceiptID)
			faces, assertions := mustFacesOf(t, s, n.CurrentVersionID)
			require.Equal(t, "suppress", assertions[0].Action)
			for _, face := range faces {
				require.NotEmpty(t, face.AssertionID)
			}
			redone := mustUndoFace(t, s, undo.ReceiptID)
			assertion = mustAssertions(t, s, n.CurrentVersionID)[0]
			assertion.Action = "assert"
			mustAssertPerson(t, s, assertion)
			_, err := s.UndoPhotoFaceDecision(ctx, redone.ReceiptID)
			require.ErrorIs(t, err, corestore.ErrStaleRevision)
			require.NoError(t, s.ValidateMetadata(ctx))
		}
	}

	checkReactivation := func(existing bool) func(*testing.T, *Store, photostore.Person) {
		return func(t *testing.T, s *Store, p photostore.Person) {
			t.Helper()
			ctx := t.Context()
			n, first := faceForDecisionTest(t, s, p.PersonID)
			personID := ""
			if existing {
				personID = p.PersonID
			}
			other := mustPhotoFace(t, s, n.CurrentVersionID, uuid.NewString(), document.FaceBox{X: .5, Width: .2, Height: .2}, personID)
			assertion := mustAssertions(t, s, n.CurrentVersionID)[0]
			assertion.Action = "withdrawn"
			mustAssertPerson(t, s, assertion)
			receipt := decideFaceForTest(t, s, n, other.FaceID, p.PersonID, "name")
			require.Len(t, receipt.Before.Faces, 2)
			require.Len(t, receipt.After.Faces, 2)
			for i, face := range receipt.Before.Faces {
				require.Greater(t, receipt.After.Faces[i].Revision, face.Revision)
			}
			undo := mustUndoFace(t, s, receipt.ReceiptID)
			assertions := mustAssertions(t, s, n.CurrentVersionID)
			require.Equal(t, "withdrawn", assertions[0].Action)
			faces, _ := mustFacesOf(t, s, n.CurrentVersionID)
			for _, face := range faces {
				if face.FaceID == first.FaceID {
					require.Equal(t, first.AssertionID, face.AssertionID)
				}
				if face.FaceID == other.FaceID {
					require.Equal(t, other.AssertionID, face.AssertionID)
				}
			}
			redo := mustUndoFace(t, s, undo.ReceiptID)
			decideFaceForTest(t, s, n, first.FaceID, "", "retract")
			_, err := s.UndoPhotoFaceDecision(ctx, redo.ReceiptID)
			require.ErrorIs(t, err, corestore.ErrStaleRevision)
			require.NoError(t, s.ValidateMetadata(ctx))
		}
	}

	for _, test := range []struct {
		name string
		run  func(*testing.T, *Store, photostore.Person)
	}{
		{"suppression/false", checkSuppression(false)},
		{"suppression/true", checkSuppression(true)},
		{"reactivation/false", checkReactivation(false)},
		{"reactivation/true", checkReactivation(true)},
		{"rename withdrawn", func(t *testing.T, s *Store, p photostore.Person) {
			t.Helper()
			ctx := t.Context()
			grace := mustPerson(t, s, "Grace", "operator")
			n, first := faceForDecisionTest(t, s, p.PersonID)
			mustPhotoFace(t, s, n.CurrentVersionID, uuid.NewString(), document.FaceBox{X: .5, Width: .2, Height: .2}, p.PersonID)
			assertion := mustAssertions(t, s, n.CurrentVersionID)[0]
			assertion.Action = "withdrawn"
			mustAssertPerson(t, s, assertion)
			receipt := decideFaceForTest(t, s, n, first.FaceID, grace.PersonID, "name")
			undo := mustUndoFace(t, s, receipt.ReceiptID)
			assertions := mustAssertions(t, s, n.CurrentVersionID)
			for _, assertion := range assertions {
				require.Equal(t, "withdrawn", assertion.Action)
			}
			redo := mustUndoFace(t, s, undo.ReceiptID)
			_, active := mustFacesOf(t, s, n.CurrentVersionID)
			require.Len(t, active, 2)
			for _, assertion := range active {
				if assertion.PersonID == grace.PersonID {
					require.Equal(t, "assert", assertion.Action)
				} else {
					require.Equal(t, "withdrawn", assertion.Action)
				}
			}
			mustUndoFace(t, s, redo.ReceiptID)
			require.NoError(t, s.ValidateMetadata(ctx))
		}},
		{"repeated naming with key", func(t *testing.T, s *Store, p photostore.Person) {
			t.Helper()
			ctx := t.Context()
			n, first := faceForDecisionTest(t, s, "")
			named := decideFaceForTest(t, s, n, first.FaceID, p.PersonID, "name")
			mustUndoFace(t, s, named.ReceiptID)
			repeated := decideFaceForTest(t, s, n, first.FaceID, p.PersonID, "name")
			other := mustPhotoFace(t, s, n.CurrentVersionID, uuid.NewString(), document.FaceBox{X: .5, Width: .2, Height: .2}, "")
			otherNaming := decideFaceForTest(t, s, n, other.FaceID, p.PersonID, "name")
			mustDecideFace(t, s, n.CurrentVersionID, photostore.PhotoFaceDecisionRequest{FaceID: other.FaceID, PersonID: p.PersonID, Action: "key", Revision: otherNaming.After.Faces[0].Revision, PersonRevision: p.Revision})
			var before, after bytes.Buffer
			require.NoError(t, s.ExportMetadata(ctx, &before))
			_, err := s.UndoPhotoFaceDecision(ctx, repeated.ReceiptID)
			require.ErrorIs(t, err, corestore.ErrStaleRevision)
			require.NoError(t, s.ExportMetadata(ctx, &after))
			require.Equal(t, before.String(), after.String())
			require.Equal(t, other.FaceID, personKeyFaceForTest(t, s, p.PersonID))
			require.NoError(t, s.ValidateMetadata(ctx))
		}},
		{"retraction after split", func(t *testing.T, s *Store, p photostore.Person) {
			t.Helper()
			ctx := t.Context()
			n, first := faceForDecisionTest(t, s, p.PersonID)
			other := mustPhotoFace(t, s, n.CurrentVersionID, uuid.NewString(), document.FaceBox{X: .5, Width: .2, Height: .2}, p.PersonID)
			retracted := decideFaceForTest(t, s, n, first.FaceID, "", "retract")
			split := mustSplitPerson(t, s, peoplestore.PersonSplitRequest{PersonID: p.PersonID, OperationID: uuid.NewString(), DisplayName: "Grace", Revision: p.Revision, AssertionIDs: []string{other.AssertionID}})
			before := metadataExport(t, s)
			_, err := s.UndoPhotoFaceDecision(ctx, retracted.ReceiptID)
			require.ErrorIs(t, err, corestore.ErrStaleRevision)
			require.Equal(t, before, metadataExport(t, s))
			detail := mustPersonDetail(t, s, split.NewPersonID, photostore.PersonAssertionPage{})
			require.Len(t, detail.Assertions, 1)
			require.Equal(t, split.NewPersonID, detail.Assertions[0].PersonID)
			require.NoError(t, s.ValidateMetadata(ctx))
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := newTestStore(t)
			p := mustPerson(t, s, "Ada", "operator")
			test.run(t, s, p)
		})
	}
}

func TestPhotoFaceDecisionUndoFencedByLaterWholePhotoClear(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	p := mustPerson(t, s, "Ada", "operator")
	n, first := faceForDecisionTest(t, s, "")
	second := mustPhotoFace(t, s, n.CurrentVersionID, uuid.NewString(), document.FaceBox{X: .5, Width: .2, Height: .2}, "")
	decideFaceForTest(t, s, n, first.FaceID, p.PersonID, "name")
	decideFaceForTest(t, s, n, second.FaceID, p.PersonID, "name")
	older := decideFaceForTest(t, s, n, first.FaceID, "", "retract")
	decideFaceForTest(t, s, n, second.FaceID, "", "retract")
	mark := mustMarkPerson(t, s, n.CurrentVersionID, p.PersonID, "")
	mustDecideFace(t, s, n.CurrentVersionID, photostore.PhotoFaceDecisionRequest{AssertionID: mark.AssertionID, Action: "retract", Revision: mark.Revision})
	before := metadataExport(t, s)
	_, err := s.UndoPhotoFaceDecision(ctx, older.ReceiptID)
	require.ErrorIs(t, err, corestore.ErrStaleRevision)
	require.Equal(t, before, metadataExport(t, s))
	assertions := mustAssertions(t, s, n.CurrentVersionID)
	require.Len(t, assertions, 1)
	require.Equal(t, "withdrawn", assertions[0].Action)
}

func checkPhotoFaceDecisionPhotoMarkMerge(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)

	p := mustPerson(t, s, "Ada", "operator")
	n, f := faceForDecisionTest(t, s, p.PersonID)
	b := mustPerson(t, s, "Grace", "operator")
	other := mustPhotoFace(t, s, n.CurrentVersionID, uuid.NewString(), document.FaceBox{X: .5, Width: .2, Height: .2}, b.PersonID)
	mustMarkPerson(t, s, n.CurrentVersionID, b.PersonID, "")
	mustMergePersons(t, s, p.PersonID, b.PersonID, uuid.NewString(), 1, 1)
	decideFaceForTest(t, s, n, other.FaceID, "", "retract")
	decideFaceForTest(t, s, n, f.FaceID, "", "retract")
	faces, assertions := mustFacesOf(t, s, n.CurrentVersionID)
	for _, face := range faces {
		require.Empty(t, face.AssertionID)
	}
	require.Len(t, assertions, 1)
	require.True(t, assertions[0].PhotoMark)
	require.Equal(t, p.PersonID, assertions[0].PersonID)
	checkRetentionMetadata(t, s)
}

func TestPhotoFaceDecisionPhotoMarkClearAndUndo(t *testing.T) {
	t.Parallel()
	for _, named := range []bool{false, true} {
		t.Run(fmt.Sprintf("named=%t", named), func(t *testing.T) {
			s := newTestStore(t)
			ctx := t.Context()
			p := mustPerson(t, s, "Ada", "operator")
			n, f := faceForDecisionTest(t, s, "")
			mark := mustMarkPerson(t, s, n.CurrentVersionID, p.PersonID, "")
			if named {
				naming := decideFaceForTest(t, s, n, f.FaceID, p.PersonID, "name")
				mustUndoFace(t, s, naming.ReceiptID)
				naming = decideFaceForTest(t, s, n, f.FaceID, p.PersonID, "name")
				mark = naming.After.Assertions[0]
			}
			request := photostore.PhotoFaceDecisionRequest{AssertionID: mark.AssertionID, Action: "retract", Revision: mark.Revision - 1}
			_, err := s.DecidePhotoFace(ctx, n.CurrentVersionID, request)
			require.ErrorIs(t, err, corestore.ErrStaleRevision)
			request.Revision = mark.Revision
			retracted := mustDecideFace(t, s, n.CurrentVersionID, request)
			_, err = s.DecidePhotoFace(ctx, n.CurrentVersionID, request)
			require.ErrorIs(t, err, corestore.ErrStaleRevision)
			require.False(t, retracted.After.Assertions[0].PhotoMark)
			if named {
				require.Equal(t, "assert", retracted.After.Assertions[0].Action)
			} else {
				require.Equal(t, "withdrawn", retracted.After.Assertions[0].Action)
			}
			restored := restoredFromExport(t, s)
			undo := mustUndoFace(t, restored, retracted.ReceiptID)
			faces, assertions := mustFacesOf(t, restored, n.CurrentVersionID)
			require.True(t, assertions[0].PhotoMark)
			if !named {
				require.Len(t, faces, 1)
				require.Empty(t, faces[0].AssertionID)
			}
			if named {
				require.Equal(t, assertions[0].AssertionID, faces[0].AssertionID)
				decideFaceForTest(t, restored, n, f.FaceID, "", "retract")
				require.Equal(t, []int64{n.ID}, personMatchNodeIDs(t, restored, compilerQuery(t, "person:"+p.PersonID)))
			}
			mustUndoFace(t, restored, undo.ReceiptID)
			if named {
				assertions := mustAssertions(t, restored, n.CurrentVersionID)
				require.Len(t, assertions, 1)
				require.False(t, assertions[0].PhotoMark)
				require.Equal(t, "withdrawn", assertions[0].Action)
				faces, _ := mustFacesOf(t, restored, n.CurrentVersionID)
				require.Len(t, faces, 1)
				require.Empty(t, faces[0].AssertionID)
				require.Empty(t, personMatchNodeIDs(t, restored, compilerQuery(t, "person:"+p.PersonID)))
			}
			require.NoError(t, restored.ValidateMetadata(ctx))
		})
	}
}

func checkPhotoFaceDecisionUndoClearRefusesRetiredPerson(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	for _, mode := range []string{"unnamed photo clear", "named photo clear", "face retract"} {
		t.Run(mode, func(t *testing.T) {
			s := newStore(t)
			ctx := t.Context()
			p := mustPerson(t, s, "Ada", "operator")
			n := browsePhotoNode(t, s, "portrait.jpg", fakeHash("b2"), "image/jpeg")
			var face processingstore.PhotoFace
			if mode != "unnamed photo clear" {
				face = mustPhotoFace(t, s, n.CurrentVersionID, uuid.NewString(), document.FaceBox{Width: .2, Height: .2}, p.PersonID)
			}
			var cleared photostore.PhotoFaceDecisionReceipt
			if mode == "face retract" {
				cleared = decideFaceForTest(t, s, n, face.FaceID, "", "retract")
			} else {
				mark := mustMarkPerson(t, s, n.CurrentVersionID, p.PersonID, "")
				cleared = mustDecideFace(t, s, n.CurrentVersionID, photostore.PhotoFaceDecisionRequest{AssertionID: mark.AssertionID, Action: "retract", Revision: mark.Revision})
			}
			mustRetirePerson(t, s, p.PersonID, p.Revision)
			_, err := s.UndoPhotoFaceDecision(ctx, cleared.ReceiptID)
			require.ErrorIs(t, err, corestore.ErrNotFound)
			assertions := mustAssertions(t, s, n.CurrentVersionID)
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

func TestPhotoFaceUndoRetiresUnusedCreatedPerson(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"untouched", "renamed", "second face"} {
		t.Run(mode, func(t *testing.T) {
			s := newTestStore(t)
			ctx := t.Context()
			node, face := faceForDecisionTest(t, s, "")
			named := mustDecideFace(t, s, node.CurrentVersionID, photostore.PhotoFaceDecisionRequest{
				FaceID: face.FaceID, PersonName: "Zed", Action: "name", Revision: face.Revision,
			})
			personID := named.After.Assertions[0].PersonID
			switch mode {
			case "renamed":
				person := mustPersonByID(t, s, personID)
				_, err := s.UpdatePerson(ctx, personID, person.Revision, "Zed edited")
				require.NoError(t, err)
			case "second face":
				second := mustPhotoFace(t, s, node.CurrentVersionID, uuid.NewString(), document.FaceBox{X: .5, Width: .3, Height: .4}, "")
				decideFaceForTest(t, s, node, second.FaceID, personID, "name")
			}
			undo := mustUndoFace(t, s, named.ReceiptID)
			var state string
			require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT state FROM persons WHERE person_id=$1`, personID).Scan(&state))
			if mode == "untouched" {
				require.Equal(t, "retired", state)
				people, _, err := s.PeopleByDisplayName(ctx, "Zed", "", "", 10, false, peoplestore.PeopleSearchOptions{})
				require.NoError(t, err)
				require.Empty(t, people)
				_, err = s.UndoPhotoFaceDecision(ctx, undo.ReceiptID)
				require.ErrorIs(t, err, corestore.ErrNotFound)
			} else {
				require.NotEqual(t, "retired", state)
				if mode == "second face" {
					var action string
					require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT action FROM person_document_assertions WHERE person_id=$1 AND content_version_id=$2`, personID, node.CurrentVersionID).Scan(&action))
					require.Equal(t, "assert", action)
				}
			}
			require.NoError(t, s.ValidateMetadata(ctx))
		})
	}
}

func checkPhotoFaceNamingPreservesReplayDigestsAndClearedPeople(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	for _, mode := range []string{"existing person", "new person"} {
		t.Run(mode, func(t *testing.T) {
			newName := mode == "new person"
			s := newStore(t)
			ctx := t.Context()
			p := mustPerson(t, s, "Ada", "operator")
			n, f := faceForDecisionTest(t, s, "")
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
			first := mustDecideFace(t, s, n.CurrentVersionID, request)
			if !newName {
				legacyDigest, err := photostore.RequestDigest([]any{n.CurrentVersionID, map[string]any{
					"operation_id": request.OperationID, "face_id": f.FaceID, "person_id": p.PersonID, "action": "name", "revision": 1,
				}})
				require.NoError(t, err)
				require.Equal(t, legacyDigest, first.RequestSHA256)
			}
			replayed := mustDecideFace(t, s, n.CurrentVersionID, request)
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
			checkRetentionMetadata(t, s)
		})
	}
}

func TestPhotoFaceNamingPreservesPreparedMetadata(t *testing.T) {
	t.Parallel()
	for _, existing := range []bool{false, true} {
		for _, events := range []bool{false, true} {
			if existing && !events {
				continue
			}
			t.Run(fmt.Sprintf("existing=%t/events=%t", existing, events), func(t *testing.T) {
				s := newTestStore(t)
				ctx := t.Context()
				node, face := faceForDecisionTest(t, s, "")
				request := photostore.PhotoFaceDecisionRequest{FaceID: face.FaceID, PersonName: "Grace", Action: "name", Revision: 1}
				if existing {
					person := mustPerson(t, s, "Grace", "operator")
					request.PersonName = ""
					request.PersonID = person.PersonID
				}
				var oldPublication peoplestore.DocumentPeoplePublication
				if events {
					version := mustVersion(t, s, node.CurrentVersionID)
					var inputRevision int64
					require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COALESCE((SELECT revision FROM document_event_dirty WHERE content_version_id=$1),0)`, version.ID).Scan(&inputRevision))
					target := peoplestore.DocumentEventTarget{ContentVersionID: version.ID, BlobHash: version.BlobHash, MIMEType: version.MimeType, RecordedAt: version.RecordedAt, NodeID: version.NodeID, Size: version.Size, InputEpoch: 1, InputRevision: inputRevision}
					record := documentEventRecord(t, s.VaultID(), version.ID, "f1")
					record.DocumentKind = "image"
					raw, _, err := document.MarshalDocumentEventsV1(record)
					require.NoError(t, err)
					_, err = s.PublishDocumentEvents(ctx, target, fakeHash("e0"), requireDocumentEventInputsSHA256(t, s, target), raw)
					require.NoError(t, err)
					input := mustPeopleInputs(t, s, version.ID)
					oldPublication = documentPeoplePublicationForInput(t, input)
					mustPublishPeople(t, s, oldPublication)
				}
				asset := mustAssetOf(t, s, node.ID)
				targets := preparedPhotoTargets(ctx, t, s, photostore.PhotoSetSelection{AssetIDs: []string{asset.ID}})
				tag := mustTag(t, s, "Portfolio")
				var revision int64
				var modified string
				var epoch int64
				require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT revision,modified_at FROM nodes WHERE id=$1`, node.ID).Scan(&revision, &modified))
				require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT binding_epoch FROM document_people_state WHERE singleton=1`).Scan(&epoch))
				mustDecideFace(t, s, node.CurrentVersionID, request)
				var afterRevision, afterEpoch int64
				var afterModified string
				require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT revision,modified_at FROM nodes WHERE id=$1`, node.ID).Scan(&afterRevision, &afterModified))
				require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT binding_epoch FROM document_people_state WHERE singleton=1`).Scan(&afterEpoch))
				require.Equal(t, epoch, afterEpoch)
				if events {
					_, err := s.PublishDocumentPeople(ctx, oldPublication)
					require.ErrorIs(t, err, peoplestore.ErrPeopleInputsChanged)
				}
				mustEditBatch(t, s, photostore.PhotoAuthoredBatch{Targets: targets, Keywords: []photostore.PhotoKeywordEdit{{TagID: tag.ID, Assign: true}}})
				require.Equal(t, revision, afterRevision)
				require.Equal(t, modified, afterModified)
				var count int
				require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM node_tags WHERE node_id=$1 AND tag_id=$2`, node.ID, tag.ID).Scan(&count))
				require.Equal(t, 1, count)
			})
		}
	}
}

func TestPhotoFaceDecisionRejectionBound(t *testing.T) {
	t.Parallel()
	const rejectionLimit = 16
	s := newTestStore(t)
	s.PhotoFaceMaxRejections = rejectionLimit
	ctx := t.Context()
	p := mustPerson(t, s, "Ada", "operator")
	n, f := faceForDecisionTest(t, s, "")
	raw, err := json.Marshal([]photostore.PersonCandidateOccurrence{{ContentVersionID: n.CurrentVersionID, Role: "depicted", EvidenceKind: "face", EvidenceID: f.FaceID}})
	require.NoError(t, err)
	c, err := photostore.NormalizePersonCandidate(photostore.PersonMatchCandidate{ActorKey: "face:" + f.FaceID, DisplayName: "Face", SuggestedPersonID: p.PersonID, Reason: "face_match", Evidence: raw})
	require.NoError(t, err)
	mustExec(t, s.DB, `WITH RECURSIVE slots(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM slots WHERE i<16) INSERT INTO persons(person_id,display_name,display_name_folded,origin,state,revision,created_at,updated_at) SELECT '00000000-0000-4000-8000-' || substr('000000000000' || CAST(i AS TEXT),length(CAST(i AS TEXT))+1,12),'Synthetic person','synthetic person','operator','curated',1,$1,$2 FROM slots`, corestore.NowRFC3339(), corestore.NowRFC3339())
	mustExec(t, s.DB, `INSERT INTO person_match_candidates(candidate_id,actor_key,display_name,suggested_person_id,reason,evidence_json,evidence_sha256,occurrence_count,revision,state,created_at,decided_at) SELECT person_id,$1,'Face',person_id,'face_match',$2,$3,1,1,'rejected',$4,$5 FROM persons WHERE person_id<>$6`, c.ActorKey, c.Evidence, c.EvidenceSHA256, corestore.NowRFC3339(), corestore.NowRFC3339(), p.PersonID)
	faces, _ := mustFacesOf(t, s, n.CurrentVersionID)
	require.Len(t, faces[0].RejectedPersonIDs, rejectionLimit)
	_, err = s.DecidePhotoFace(ctx, n.CurrentVersionID, photostore.PhotoFaceDecisionRequest{FaceID: f.FaceID, PersonID: p.PersonID, Action: "reject", Revision: f.Revision})
	require.ErrorIs(t, err, photostore.ErrPhotoFaceRejectionLimit)
	faces, _ = mustFacesOf(t, s, n.CurrentVersionID)
	require.Equal(t, f.Revision, faces[0].Revision)
	require.Len(t, faces[0].RejectedPersonIDs, rejectionLimit)
	var backup bytes.Buffer
	require.NoError(t, s.ExportMetadata(ctx, &backup))
	atLimitStore := newTestStore(t)
	atLimitStore.PhotoFaceMaxRejections = rejectionLimit
	require.NoError(t, atLimitStore.ImportMetadata(ctx, bytes.NewReader(backup.Bytes())))
	now := corestore.NowRFC3339()
	extra, err := json.Marshal(photostore.MetadataPersonMatchCandidate{Type: photostore.MetadataPersonCandidateType, CandidateID: uuid.NewString(), ActorKey: c.ActorKey, DisplayName: c.DisplayName, SuggestedPersonID: &p.PersonID, Reason: c.Reason, EvidenceJSON: c.Evidence, EvidenceSHA256: c.EvidenceSHA256, OccurrenceCount: 1, Revision: 1, State: "rejected", CreatedAt: now, DecidedAt: &now})
	require.NoError(t, err)
	backup.Write(extra)
	backup.WriteByte('\n')
	overLimitStore := newTestStore(t)
	overLimitStore.PhotoFaceMaxRejections = rejectionLimit
	require.ErrorIs(t, overLimitStore.ImportMetadata(ctx, &backup), processingstore.ErrInvalidPhotoFace)
	var open photostore.PersonMatchCandidate
	require.NoError(t, s.WithLogicalTx(ctx, func(tx *sql.Tx) error {
		var e error
		open, _, e = s.OpenPersonCandidate(ctx, tx, c)
		return e
	}))
	_, err = s.DecidePersonCandidate(ctx, nil, peoplestore.CandidateDecision{CandidateID: open.CandidateID, ExpectedRevision: open.Revision, Action: "reject"})
	require.ErrorIs(t, err, photostore.ErrPhotoFaceRejectionLimit)
	updated, current := mustReplace(t, s, n.ID, n.Revision, fakeHash("b2"), 20, "image/jpeg")
	surviving := mustPhotoFace(t, s, current.ID, uuid.NewString(), document.FaceBox{Width: .2, Height: .2}, "")
	grouped := candidateForTest(t, c.ActorKey, "Face", p.PersonID, []photostore.PersonCandidateOccurrence{
		{ContentVersionID: n.CurrentVersionID, Role: "depicted", EvidenceKind: "face", EvidenceID: f.FaceID},
		{ContentVersionID: current.ID, Role: "depicted", EvidenceKind: "face", EvidenceID: surviving.FaceID},
	})
	grouped.Reason = photostore.PersonCandidateReasonFaceMatch
	grouped = openCandidateForTest(t, s, grouped)
	mustPrune(t, s, n.ID, updated.Revision, VersionPruneSelector{AllPrior: true})
	decided := mustDecideCandidate(t, s, peoplestore.CandidateDecision{CandidateID: grouped.CandidateID, ExpectedRevision: grouped.Revision, Action: "reject"})
	require.Equal(t, photostore.PersonCandidateStateRejected, decided.State)
	backup.Reset()
	require.NoError(t, s.ExportMetadata(ctx, &backup))
	prunedStore := newTestStore(t)
	prunedStore.PhotoFaceMaxRejections = rejectionLimit
	require.NoError(t, prunedStore.ImportMetadata(ctx, &backup))
}

func checkPhotoFaceCandidateAcceptanceClearsDecisions(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)

	p := mustPerson(t, s, "Ada", "operator")
	n, f := faceForDecisionTest(t, s, "")
	decideFaceForTest(t, s, n, f.FaceID, "", "dismiss")
	decideFaceForTest(t, s, n, f.FaceID, p.PersonID, "reject")
	candidate := candidateForTest(t, "face:"+f.FaceID, "Ada", p.PersonID, []photostore.PersonCandidateOccurrence{{ContentVersionID: n.CurrentVersionID, Role: "depicted", EvidenceKind: "face", EvidenceID: f.FaceID}})
	candidate.Reason = "face_match"
	// A grouped suggestion coexists with the single-face rejection.
	var occurrences []photostore.PersonCandidateOccurrence
	require.NoError(t, json.Unmarshal(candidate.Evidence, &occurrences))
	other := mustPhotoFace(t, s, n.CurrentVersionID, uuid.NewString(), document.FaceBox{X: .5, Width: .2, Height: .2}, "")
	occurrences = append(occurrences, photostore.PersonCandidateOccurrence{ContentVersionID: n.CurrentVersionID, Role: "depicted", EvidenceKind: "face", EvidenceID: other.FaceID})
	var err error
	candidate.Evidence, err = json.Marshal(occurrences)
	require.NoError(t, err)
	c := openCandidateForTest(t, s, candidate)
	mustDecideCandidate(t, s, peoplestore.CandidateDecision{CandidateID: c.CandidateID, ExpectedRevision: c.Revision, Action: "link", PersonID: p.PersonID})
	faces, _ := mustFacesOf(t, s, n.CurrentVersionID)
	for _, face := range faces {
		require.NotEmpty(t, face.AssertionID)
		require.False(t, face.Dismissed)
		require.Empty(t, face.RejectedPersonIDs)
	}
	checkRetentionMetadata(t, s)
}

func checkPhotoFaceDecisionWithdrawalPreservesOpenSuggestion(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	p := mustPerson(t, s, "Ada", "operator")
	n, f := faceForDecisionTest(t, s, "")
	decideFaceForTest(t, s, n, f.FaceID, "", "dismiss")
	c := candidateForTest(t, "face:"+f.FaceID, "Ada", p.PersonID, []photostore.PersonCandidateOccurrence{{ContentVersionID: n.CurrentVersionID, Role: "depicted", EvidenceKind: "face", EvidenceID: f.FaceID}})
	c.Reason = photostore.PersonCandidateReasonFaceMatch
	c = openCandidateForTest(t, s, c)
	decideFaceForTest(t, s, n, f.FaceID, p.PersonID, "withdraw_rejection")
	faces, _ := mustFacesOf(t, s, n.CurrentVersionID)
	require.True(t, faces[0].Dismissed)
	var state string
	require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT state FROM person_match_candidates WHERE candidate_id=$1`, c.CandidateID).Scan(&state))
	require.Equal(t, "open", state)
}

func checkPersonAssertionSelectorsFilterBeforePaging(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	p := mustPerson(t, s, "Ada", "operator")
	doc := browsePhotoNode(t, s, "selectors.txt", fakeHash("ac"), "text/plain")
	version := doc.CurrentVersionID
	require.NoError(t, s.SetupPhotoHidden(ctx, "synthetic-passcode"))
	for group := range 3 {
		photo := browsePhotoNode(t, s, "selector-"+strconv.Itoa(group)+".jpg", fmt.Sprintf("%064x", group+10000), "image/jpeg")
		mustAssertPerson(t, s, photostore.PersonDocumentAssertion{AssertionID: fmt.Sprintf("20000000-0000-4000-8000-%012d", group+1), ContentVersionID: photo.CurrentVersionID, PersonID: p.PersonID, Role: "depicted", Action: "assert", Revision: 1})
		asset := mustAssetOf(t, s, photo.ID)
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
	checkRetentionMetadata(t, s)
	first := "f0000000-0000-4000-8000-000000000001"
	second := "f0000000-0000-4000-8000-000000000002"
	for i, id := range []string{first, second} {
		mustAssertPerson(t, s, photostore.PersonDocumentAssertion{AssertionID: id, ContentVersionID: version, PersonID: p.PersonID, Role: []string{"author", "recipient"}[i], Action: "assert", Revision: 1})
	}
	page := mustPersonDetail(t, s, p.PersonID, photostore.PersonAssertionPage{Limit: 1})
	require.Len(t, page.Assertions, 1)
	require.Equal(t, first, page.Assertions[0].AssertionID)
	require.Equal(t, first, page.AssertionsNextCursor)
	page = mustPersonDetail(t, s, p.PersonID, photostore.PersonAssertionPage{After: page.AssertionsNextCursor, Limit: 1})
	require.Len(t, page.Assertions, 1)
	require.Equal(t, second, page.Assertions[0].AssertionID)
	require.Empty(t, page.AssertionsNextCursor)
}

func checkPhotoFaceCandidateReadsAndDecisionsRequireHiddenAccess(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	p, err := s.CreatePerson(ctx, "Ada", "operator")
	require.NoError(t, err)
	n, f := faceForDecisionTest(t, s, "")
	candidate := candidateForTest(t, "face:"+f.FaceID, "Ada", p.PersonID, []photostore.PersonCandidateOccurrence{{ContentVersionID: n.CurrentVersionID, Role: "depicted", EvidenceKind: "face", EvidenceID: f.FaceID}})
	candidate.Reason = photostore.PersonCandidateReasonFaceMatch
	candidate = openCandidateForTest(t, s, candidate)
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
	ctx = unlockedContext(ctx, t, s, "synthetic-passcode")
	candidates, total, err = s.PersonCandidates(ctx, "open", 10, 0)
	require.NoError(t, err)
	require.Len(t, candidates, 1)
	require.EqualValues(t, 1, total)
	_, err = s.DecidePersonCandidate(ctx, nil, peoplestore.CandidateDecision{CandidateID: candidate.CandidateID, ExpectedRevision: candidate.Revision, Action: "reject"})
	require.NoError(t, err)
}

func TestPhotoFaceDecisionUndoRestoresLinkedCandidate(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	p := mustPerson(t, s, "Ada", "operator")
	n, f := faceForDecisionTest(t, s, "")
	candidate := candidateForTest(t, "face:"+f.FaceID, "Ada", p.PersonID, []photostore.PersonCandidateOccurrence{{ContentVersionID: n.CurrentVersionID, Role: "depicted", EvidenceKind: "face", EvidenceID: f.FaceID}})
	candidate.Reason = "face_match"
	c := openCandidateForTest(t, s, candidate)
	linked := mustDecideCandidate(t, s, peoplestore.CandidateDecision{CandidateID: c.CandidateID, ExpectedRevision: c.Revision, Action: "link", PersonID: p.PersonID})
	receipt := decideFaceForTest(t, s, n, f.FaceID, p.PersonID, "reject")
	mustUndoFace(t, s, receipt.ReceiptID)
	rows, total, err := s.PersonCandidates(ctx, "linked", 10, 0)
	require.NoError(t, err)
	require.EqualValues(t, 1, total)
	require.Equal(t, linked.DecidedPersonID, rows[0].DecidedPersonID)
	require.Equal(t, linked.DecidedAt, rows[0].DecidedAt)
	require.NoError(t, s.ValidateMetadata(ctx))
}

func checkPhotoFaceDecisionCandidateCapacity(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	for _, action := range []string{photostore.FaceDecisionName, "dismiss"} {
		t.Run(action, func(t *testing.T) {
			s := newStore(t)
			ctx := t.Context()
			p := mustPerson(t, s, "Ada", "operator")
			n, f := faceForDecisionTest(t, s, "")
			candidate := candidateForTest(t, "face:"+f.FaceID, "Ada", p.PersonID, []photostore.PersonCandidateOccurrence{{ContentVersionID: n.CurrentVersionID, Role: "depicted", EvidenceKind: "face", EvidenceID: f.FaceID}})
			candidate.Reason = "face_match"
			openCandidateForTest(t, s, candidate)
			personID := p.PersonID
			if action == "dismiss" {
				personID = ""
			}
			receipt := decideFaceForTest(t, s, n, f.FaceID, personID, action)
			fillFaceCandidateQueue(t, s, n.CurrentVersionID, 10000)
			_, err := s.UndoPhotoFaceDecision(ctx, receipt.ReceiptID)
			require.ErrorIs(t, err, processingstore.ErrInvalidPhotoFace)
			count, full, err := s.OpenPersonCandidateCount(ctx)
			require.NoError(t, err)
			require.True(t, full)
			require.EqualValues(t, 10000, count)
			checkRetentionMetadata(t, s)
		})
	}
	t.Run("terminal decisions", func(t *testing.T) {
		s := newStore(t)

		p := mustPerson(t, s, "Ada", "operator")
		n, f := faceForDecisionTest(t, s, "")
		fillFaceCandidateQueue(t, s, n.CurrentVersionID, 10000)
		decideFaceForTest(t, s, n, f.FaceID, p.PersonID, "reject")
		decideFaceForTest(t, s, n, f.FaceID, "", "dismiss")
		decideFaceForTest(t, s, n, f.FaceID, p.PersonID, "withdraw_rejection")
		faces, _ := mustFacesOf(t, s, n.CurrentVersionID)
		require.True(t, faces[0].Dismissed)
		require.Empty(t, faces[0].RejectedPersonIDs)
	})
}

func checkPhotoFaceDecisionRepeatedGroupedDismissal(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	for _, terminal := range []string{"", "linked", "rejected"} {
		t.Run("remainder="+terminal, func(t *testing.T) {
			s := newStore(t)
			ctx := t.Context()
			p := mustPerson(t, s, "Ada", "operator")
			n, first := faceForDecisionTest(t, s, "")
			other := mustPhotoFace(t, s, n.CurrentVersionID, uuid.NewString(), document.FaceBox{X: .5, Width: .2, Height: .2}, "")
			remainder := candidateForTest(t, "face:"+other.FaceID, "Ada", p.PersonID, []photostore.PersonCandidateOccurrence{{ContentVersionID: n.CurrentVersionID, Role: "depicted", EvidenceKind: "face", EvidenceID: other.FaceID}})
			remainder.Reason = "face_match"
			if terminal != "" {
				c := openCandidateForTest(t, s, remainder)
				decision := peoplestore.CandidateDecision{CandidateID: c.CandidateID, ExpectedRevision: c.Revision, Action: "reject"}
				if terminal == "linked" {
					decision.Action = "link"
					decision.PersonID = p.PersonID
				}
				mustDecideCandidate(t, s, decision)
			}
			group := candidateForTest(t, "face:"+first.FaceID, "Ada", p.PersonID, []photostore.PersonCandidateOccurrence{{ContentVersionID: n.CurrentVersionID, Role: "depicted", EvidenceKind: "face", EvidenceID: first.FaceID}, {ContentVersionID: n.CurrentVersionID, Role: "depicted", EvidenceKind: "face", EvidenceID: other.FaceID}})
			group.Reason = "face_match"
			openCandidateForTest(t, s, group)
			if terminal == "" {
				fillFaceCandidateQueue(t, s, n.CurrentVersionID, 9999)
			}
			for range 2 {
				receipt := decideFaceForTest(t, s, n, first.FaceID, "", "dismiss")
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
				mustUndoFace(t, s, receipt.ReceiptID)
			}
			checkRetentionMetadata(t, s)
		})
	}
}

func TestPhotoFaceCandidateRejectAssignedPersonIsAtomic(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	p := mustPerson(t, s, "Ada", "operator")
	n, first := faceForDecisionTest(t, s, "")
	assigned := mustPhotoFace(t, s, n.CurrentVersionID, uuid.NewString(), document.FaceBox{X: .4, Width: .2, Height: .2}, p.PersonID)
	mustPhotoFace(t, s, n.CurrentVersionID, uuid.NewString(), document.FaceBox{X: .7, Width: .2, Height: .2}, p.PersonID)
	mustDecideFace(t, s, n.CurrentVersionID, photostore.PhotoFaceDecisionRequest{FaceID: assigned.FaceID, PersonID: p.PersonID, Action: "key", Revision: assigned.Revision, PersonRevision: p.Revision})
	candidate := candidateForTest(t, "face:"+first.FaceID, "Ada", p.PersonID, []photostore.PersonCandidateOccurrence{{ContentVersionID: n.CurrentVersionID, Role: "depicted", EvidenceKind: "face", EvidenceID: first.FaceID}, {ContentVersionID: n.CurrentVersionID, Role: "depicted", EvidenceKind: "face", EvidenceID: assigned.FaceID}})
	candidate.Reason = "face_match"
	c := openCandidateForTest(t, s, candidate)
	before := metadataExport(t, s)
	_, err := s.DecidePersonCandidate(ctx, nil, peoplestore.CandidateDecision{CandidateID: c.CandidateID, ExpectedRevision: c.Revision, Action: "reject"})
	require.ErrorIs(t, err, photostore.ErrPersonIdentityConflict)
	require.Equal(t, before, metadataExport(t, s))
	require.Equal(t, assigned.FaceID, personKeyFaceForTest(t, s, p.PersonID))
}

func checkPersonMergeBumpsAffectedFaceOnce(t *testing.T, newStore func(*testing.T) *Store) {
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
			a := mustPerson(t, s, "Ada", "operator")
			b := mustPerson(t, s, "Grace", "operator")
			personID := a.PersonID
			if test.moved {
				personID = b.PersonID
			}
			node, face := faceForDecisionTest(t, s, personID)
			unrelated := mustPhotoFace(t, s, node.CurrentVersionID, uuid.NewString(), document.FaceBox{X: .5, Width: .2, Height: .2}, "")
			if !test.moved {
				candidate := candidateForTest(t, "face:"+face.FaceID, b.DisplayName, b.PersonID, []photostore.PersonCandidateOccurrence{{ContentVersionID: node.CurrentVersionID, Role: "depicted", EvidenceKind: "face", EvidenceID: face.FaceID}})
				candidate.Reason = photostore.PersonCandidateReasonFaceMatch
				openCandidateForTest(t, s, candidate)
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

func fillFaceCandidateQueue(t *testing.T, s *Store, version string, count int) {
	t.Helper()
	raw, err := json.Marshal([]photostore.PersonCandidateOccurrence{{ContentVersionID: version, Role: "author", EvidenceKind: "content_version", EvidenceID: version}})
	require.NoError(t, err)
	queued, err := photostore.NormalizePersonCandidate(photostore.PersonMatchCandidate{ActorKey: "name_alias:queued", DisplayName: "Queued", Reason: "name_only", Evidence: raw})
	require.NoError(t, err)
	mustExec(t, s.DB, `WITH RECURSIVE slots(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM slots WHERE i<$1) INSERT INTO person_match_candidates(candidate_id,actor_key,display_name,reason,evidence_json,evidence_sha256,occurrence_count,revision,state,created_at) SELECT '00000000-0000-4000-8000-' || substr('000000000000' || CAST(i AS TEXT),length(CAST(i AS TEXT))+1,12),'name_alias:queued-' || CAST(i AS TEXT),'Queued','name_only',$2,$3,1,1,'open',$4 FROM slots`, count, queued.Evidence, queued.EvidenceSHA256, corestore.NowRFC3339())
}

func checkPhotoFaceMergeUnionsRejections(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)

	a := mustPerson(t, s, "Ada", "operator")
	b := mustPerson(t, s, "Grace", "operator")
	n, f := faceForDecisionTest(t, s, "")
	decideFaceForTest(t, s, n, f.FaceID, b.PersonID, "reject")

	decideFaceForTest(t, s, n, f.FaceID, a.PersonID, "reject")
	moved := mustMergePersons(t, s, a.PersonID, b.PersonID, uuid.NewString(), 1, 1)
	require.Len(t, moved.Moved.FaceCandidates, 1)
	faces, _ := mustFacesOf(t, s, n.CurrentVersionID)
	require.Equal(t, []string{a.PersonID}, faces[0].RejectedPersonIDs)
	checkRetentionMetadata(t, s)
}

func checkPhotoFaceCandidateHistoryDoesNotFollowReusedFaceID(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	for _, action := range []string{"dismiss", "reject"} {
		t.Run(action, func(t *testing.T) {
			t.Parallel()
			s := newStore(t)
			ctx := t.Context()
			oldPerson := mustPerson(t, s, "Old suggestion", "operator")
			newPerson := mustPerson(t, s, "New name", "operator")
			node, face := faceForDecisionTest(t, s, "")
			personID := ""
			if action == "reject" {
				personID = oldPerson.PersonID
			}
			decision := decideFaceForTest(t, s, node, face.FaceID, personID, action)
			require.Len(t, decision.After.Candidates, 1)
			oldCandidate := decision.After.Candidates[0]

			updated, current := mustReplace(t, s, node.ID, node.Revision, fakeHash("b2"), 20, "image/jpeg")
			mustPrune(t, s, node.ID, updated.Revision, VersionPruneSelector{AllPrior: true})
			mustPhotoFace(t, s, current.ID, face.FaceID, face.Box, "")
			faces, _ := mustFacesOf(t, s, current.ID)
			require.Len(t, faces, 1)
			require.False(t, faces[0].Dismissed)
			require.Empty(t, faces[0].RejectedPersonIDs)

			decideFaceForTest(t, s, updated, face.FaceID, newPerson.PersonID, "name")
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

func checkFaceCandidateRetainsMembershipForReusedFaceID(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)

	person := mustPerson(t, s, "Ada", "operator")
	node, face := faceForDecisionTest(t, s, "")
	// This missing UUID sorts first, like a pruned version during candidate normalization.
	const staleVersionID = "00000000-0000-4000-8000-000000000000"
	require.NotEqual(t, staleVersionID, node.CurrentVersionID)

	candidate := candidateForTest(t, "face:"+face.FaceID, "Face", person.PersonID, []photostore.PersonCandidateOccurrence{
		{ContentVersionID: staleVersionID, Role: "depicted", EvidenceKind: "face", EvidenceID: face.FaceID},
		{ContentVersionID: node.CurrentVersionID, Role: "depicted", EvidenceKind: "face", EvidenceID: face.FaceID},
	})
	candidate.Reason = photostore.PersonCandidateReasonFaceMatch
	candidate = openCandidateForTest(t, s, candidate)
	mustDecideCandidate(t, s, peoplestore.CandidateDecision{CandidateID: candidate.CandidateID, ExpectedRevision: candidate.Revision, Action: "reject"})

	faces, _ := mustFacesOf(t, s, node.CurrentVersionID)
	require.Empty(t, faces[0].RejectedPersonIDs, "missing evidence does not turn a group rejection into a face rejection")
}

func checkPersonMergeIgnoresCandidateFromPrunedFaceVersion(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)

	survivor := mustPerson(t, s, "Ada", "operator")
	absorbed := mustPerson(t, s, "Grace", "operator")
	node, face := faceForDecisionTest(t, s, "")
	decideFaceForTest(t, s, node, face.FaceID, absorbed.PersonID, "reject")
	updated, current := mustReplace(t, s, node.ID, node.Revision, fakeHash("b2"), 20, "image/jpeg")
	mustPrune(t, s, node.ID, updated.Revision, VersionPruneSelector{AllPrior: true})
	mustPhotoFace(t, s, current.ID, face.FaceID, face.Box, survivor.PersonID)
	survivor = mustPersonByID(t, s, survivor.PersonID)
	absorbed = mustPersonByID(t, s, absorbed.PersonID)
	mustMergePersons(t, s, survivor.PersonID, absorbed.PersonID, uuid.NewString(), survivor.Revision, absorbed.Revision)
	faces, _ := mustFacesOf(t, s, current.ID)
	require.Len(t, faces, 1)
	require.Empty(t, faces[0].RejectedPersonIDs)
	checkRetentionMetadata(t, s)
}

func checkPhotoFaceMergeKeepsSurvivorSuggestion(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	survivor := mustPerson(t, s, "Ada", "operator")
	absorbed := mustPerson(t, s, "Ada duplicate", "operator")
	n, f := faceForDecisionTest(t, s, "")
	occurrence := []photostore.PersonCandidateOccurrence{{ContentVersionID: n.CurrentVersionID, Role: "depicted", EvidenceKind: "face", EvidenceID: f.FaceID}}
	var suggestions []photostore.PersonMatchCandidate
	for _, p := range []photostore.Person{survivor, absorbed} {
		c := candidateForTest(t, "face:"+f.FaceID, "Face", p.PersonID, occurrence)
		c.Reason = photostore.PersonCandidateReasonFaceMatch
		suggestions = append(suggestions, openCandidateForTest(t, s, c))
	}
	mustMergePersons(t, s, survivor.PersonID, absorbed.PersonID, uuid.NewString(), survivor.Revision, absorbed.Revision)
	open, _, err := s.PersonCandidates(ctx, "open", 250, 0)
	require.NoError(t, err)
	require.Len(t, open, 1)
	require.Equal(t, suggestions[0].CandidateID, open[0].CandidateID)
	require.Equal(t, survivor.PersonID, open[0].SuggestedPersonID)
	checkRetentionMetadata(t, s)
}

func checkPhotoFaceNamingSupersedesOtherSuggestions(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	for _, decision := range []string{"name", "link"} {
		t.Run(decision, func(t *testing.T) {
			t.Parallel()
			s := newStore(t)
			ctx := t.Context()
			named := mustPerson(t, s, "Ada", "operator")
			other := mustPerson(t, s, "Grace", "operator")
			n, f := faceForDecisionTest(t, s, "")
			suggest := func(personID string) photostore.PersonMatchCandidate {
				c := candidateForTest(t, "face:"+f.FaceID, "Face", personID, []photostore.PersonCandidateOccurrence{{ContentVersionID: n.CurrentVersionID, Role: "depicted", EvidenceKind: "face", EvidenceID: f.FaceID}})
				c.Reason = photostore.PersonCandidateReasonFaceMatch
				return openCandidateForTest(t, s, c)
			}
			stale := suggest(other.PersonID)
			var receipt photostore.PhotoFaceDecisionReceipt
			if decision == "name" {
				receipt = decideFaceForTest(t, s, n, f.FaceID, named.PersonID, "name")
			} else {
				chosen := suggest(named.PersonID)
				mustDecideCandidate(t, s, peoplestore.CandidateDecision{CandidateID: chosen.CandidateID, ExpectedRevision: chosen.Revision, Action: "link", PersonID: named.PersonID})
			}
			open, _, err := s.PersonCandidates(ctx, "open", 250, 0)
			require.NoError(t, err)
			require.Empty(t, open)
			checkRetentionMetadata(t, s)
			if decision == "name" {
				mustUndoFace(t, s, receipt.ReceiptID)
				open, _, err = s.PersonCandidates(ctx, "open", 250, 0)
				require.NoError(t, err)
				require.Len(t, open, 1)
				require.Equal(t, stale.CandidateID, open[0].CandidateID)
			}
		})
	}
}

func checkPhotoFaceWithdrawalUndoFencedByLaterRejection(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	p := mustPerson(t, s, "Ada", "operator")
	q := mustPerson(t, s, "Grace", "operator")
	n, f := faceForDecisionTest(t, s, "")
	raw, err := json.Marshal([]photostore.PersonCandidateOccurrence{{ContentVersionID: n.CurrentVersionID, Role: "depicted", EvidenceKind: "face", EvidenceID: f.FaceID}})
	require.NoError(t, err)
	c, err := photostore.NormalizePersonCandidate(photostore.PersonMatchCandidate{ActorKey: "face:" + f.FaceID, DisplayName: "Face", SuggestedPersonID: p.PersonID, Reason: "face_match", Evidence: raw})
	require.NoError(t, err)
	mustExec(t, s.DB, `WITH RECURSIVE slots(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM slots WHERE i<999) INSERT INTO persons(person_id,display_name,display_name_folded,origin,state,revision,created_at,updated_at) SELECT '00000000-0000-4000-8000-' || substr('000000000000' || CAST(i AS TEXT),length(CAST(i AS TEXT))+1,12),'Synthetic person','synthetic person','operator','curated',1,$1,$2 FROM slots`, corestore.NowRFC3339(), corestore.NowRFC3339())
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
	decideFaceForTest(t, s, n, f.FaceID, p.PersonID, "reject")
	withdrawn := decideFaceForTest(t, s, n, f.FaceID, p.PersonID, "withdraw_rejection")
	decideFaceForTest(t, s, n, f.FaceID, q.PersonID, "reject")
	_, err = s.UndoPhotoFaceDecision(ctx, withdrawn.ReceiptID)
	require.ErrorIs(t, err, corestore.ErrStaleRevision)
	faces, _ := mustFacesOf(t, s, n.CurrentVersionID)
	require.Len(t, faces[0].RejectedPersonIDs, 1000)
	checkRetentionMetadata(t, s)
}

func checkPhotoFaceClearedKeyUndoIgnoresRequestPhoto(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)

	p := mustPerson(t, s, "Ada", "operator")
	n, f := faceForDecisionTest(t, s, p.PersonID)
	mustDecideFace(t, s, n.CurrentVersionID, photostore.PhotoFaceDecisionRequest{FaceID: f.FaceID, PersonID: p.PersonID, Action: "key", Revision: f.Revision, PersonRevision: p.Revision})
	unrelated := browsePhotoNode(t, s, "unrelated.jpg", fakeHash("c1"), "image/jpeg")
	cleared := mustDecideFace(t, s, unrelated.CurrentVersionID, photostore.PhotoFaceDecisionRequest{PersonID: p.PersonID, Action: "key", PersonRevision: p.Revision + 1})
	require.Empty(t, personKeyFaceForTest(t, s, p.PersonID))
	mustTrash(t, s, unrelated.ID, unrelated.Revision)
	mustUndoFace(t, s, cleared.ReceiptID)
	require.Equal(t, f.FaceID, personKeyFaceForTest(t, s, p.PersonID))
	checkRetentionMetadata(t, s)
}
