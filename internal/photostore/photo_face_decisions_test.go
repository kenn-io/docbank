package photostore_test

import (
	"bytes"
	"database/sql"
	"encoding/json/v2"
	"fmt"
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
			s := storetest.New(t)
			ctx := t.Context()
			node, face := storetest.FaceForDecisionTest(t, s, "")
			for i := range 12 {
				storetest.BuildFaceMatchCandidateForTest(t, s, node.CurrentVersionID, face.FaceID, i, 100)
			}
			storetest.BuildFaceMatchCandidateForTest(t, s, node.CurrentVersionID, face.FaceID, 12, tc.lastPadding)
			receipt, err := s.DecidePhotoFace(ctx, node.CurrentVersionID, photostore.PhotoFaceDecisionRequest{FaceID: face.FaceID, Action: "dismiss", Revision: face.Revision})
			if tc.refusedAsHuge {
				require.ErrorIs(t, err, processingstore.ErrInvalidPhotoFace)
			} else {
				require.NoError(t, err)
				storetest.MustUndoFace(t, s, receipt.ReceiptID)
			}
			require.NoError(t, s.ValidateMetadata(ctx))
		})
	}
}

func TestPhotoFaceDecisionKeyFaceAndSplit(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"split", "locked old key"} {
		t.Run(mode, func(t *testing.T) {
			s := storetest.New(t)
			ctx := t.Context()
			p := storetest.MustPerson(t, s, "Ada", "operator")
			node, face := storetest.FaceForDecisionTest(t, s, p.PersonID)
			storetest.MustDecideFace(t, s, node.CurrentVersionID, photostore.PhotoFaceDecisionRequest{FaceID: face.FaceID, PersonID: p.PersonID, Action: "key", Revision: face.Revision, PersonRevision: p.Revision})
			if mode == "locked old key" {
				asset := storetest.MustAssetOf(t, s, node.ID)
				require.NoError(t, s.SetupPhotoHidden(ctx, "synthetic-passcode"))
				storetest.MustHideAsset(t, s, asset.ID, asset.Revision, true)
				n := storetest.BrowsePhotoNode(t, s, "second.jpg", storetest.FakeHash("b2"), "image/jpeg")
				next := storetest.MustPhotoFace(t, s, n.CurrentVersionID, uuid.NewString(), document.FaceBox{Width: .2, Height: .2}, p.PersonID)
				receipt := storetest.MustDecideFace(t, s, n.CurrentVersionID, photostore.PhotoFaceDecisionRequest{FaceID: next.FaceID, PersonID: p.PersonID, Action: "key", Revision: 1, PersonRevision: 2})
				require.Equal(t, next.FaceID, storetest.PersonKeyFaceForTest(t, s, p.PersonID))
				detail := storetest.MustPersonDetail(t, s, p.PersonID, photostore.PersonAssertionPage{})
				require.Equal(t, next.FaceID, detail.KeyFaceID)
				storetest.MustUndoFace(t, s, receipt.ReceiptID)
				require.Equal(t, face.FaceID, storetest.PersonKeyFaceForTest(t, s, p.PersonID))
				detail = storetest.MustPersonDetail(t, s, p.PersonID, photostore.PersonAssertionPage{})
				require.Empty(t, detail.KeyFaceID)
				restored := restoredFromExport(t, s)
				require.Equal(t, face.FaceID, storetest.PersonKeyFaceForTest(t, restored, p.PersonID))
				require.NoError(t, restored.ValidateMetadata(ctx))
				return
			}
			detail := storetest.MustPersonDetail(t, s, p.PersonID, photostore.PersonAssertionPage{})
			require.Equal(t, face.FaceID, detail.KeyFaceID)
			require.Len(t, detail.Assertions, 1)
			_, err := s.DecidePhotoFace(ctx, node.CurrentVersionID, photostore.PhotoFaceDecisionRequest{PersonID: p.PersonID, Action: "key", PersonRevision: 1})
			require.ErrorIs(t, err, corestore.ErrStaleRevision)
			cleared := storetest.MustDecideFace(t, s, node.CurrentVersionID, photostore.PhotoFaceDecisionRequest{PersonID: p.PersonID, Action: "key", PersonRevision: 2})
			require.Empty(t, storetest.PersonKeyFaceForTest(t, s, p.PersonID))
			restored := storetest.MustUndoFace(t, s, cleared.ReceiptID)
			detail = storetest.MustPersonDetail(t, s, p.PersonID, photostore.PersonAssertionPage{})
			split := storetest.MustSplitPerson(t, s, peoplestore.PersonSplitRequest{PersonID: p.PersonID, OperationID: uuid.NewString(), DisplayName: "Grace", Revision: detail.Revision, AssertionIDs: []string{detail.Assertions[0].AssertionID}})
			require.Equal(t, []string{face.AssertionID}, split.MovedAssertionIDs)
			require.Empty(t, storetest.PersonKeyFaceForTest(t, s, p.PersonID))
			require.Equal(t, face.FaceID, storetest.PersonKeyFaceForTest(t, s, split.NewPersonID))
			moved := storetest.MustPersonDetail(t, s, split.NewPersonID, photostore.PersonAssertionPage{})
			require.Len(t, moved.Assertions, 1)
			require.Equal(t, split.NewPersonID, moved.Assertions[0].PersonID)
			_, err = s.UndoPhotoFaceDecision(ctx, restored.ReceiptID)
			require.ErrorIs(t, err, corestore.ErrStaleRevision)
			require.NoError(t, s.ValidateMetadata(ctx))
		})
	}
}

func TestPhotoFaceDecisionHiddenAndRestore(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	p := storetest.MustPerson(t, s, "Ada", "operator")
	node, face := storetest.FaceForDecisionTest(t, s, "")
	receipt := storetest.DecideFaceForTest(t, s, node, face.FaceID, p.PersonID, "name")
	asset := storetest.MustAssetOf(t, s, node.ID)
	require.NoError(t, s.SetupPhotoHidden(ctx, "synthetic-passcode"))
	storetest.MustHideAsset(t, s, asset.ID, asset.Revision, true)
	_, err := s.DecidePhotoFace(ctx, node.CurrentVersionID, photostore.PhotoFaceDecisionRequest{FaceID: face.FaceID, Action: "dismiss", Revision: 2})
	require.ErrorIs(t, err, photostore.ErrHiddenLocked)
	_, err = s.UndoPhotoFaceDecision(ctx, receipt.ReceiptID)
	require.ErrorIs(t, err, photostore.ErrHiddenLocked)
	restored := restoredFromExport(t, s)
	_, err = restored.UndoPhotoFaceDecision(storetest.UnlockedContext(ctx, t, restored, "synthetic-passcode"), receipt.ReceiptID)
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
			s := storetest.New(t)
			ctx := t.Context()
			a, err := s.CreatePerson(ctx, "Ada", "operator")
			require.NoError(t, err)
			b, err := s.CreatePerson(ctx, "Grace", "operator")
			require.NoError(t, err)
			n, f := storetest.FaceForDecisionTest(t, s, a.PersonID)
			storetest.DecideFaceForTest(t, s, n, f.FaceID, b.PersonID, "reject")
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
					storetest.DecideFaceForTest(t, s, n, extra.FaceID, b.PersonID, "reject")
				}
				hidden := storetest.BrowsePhotoNode(t, s, "hidden-portrait.jpg", storetest.FakeHash("b2"), "image/jpeg")
				face, _, err := s.CreatePhotoFace(ctx, hidden.CurrentVersionID, uuid.NewString(), document.FaceBox{Width: .2, Height: .2}, a.PersonID)
				require.NoError(t, err)
				storetest.DecideFaceForTest(t, s, hidden, face.FaceID, b.PersonID, "reject")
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
				_, _, err = s.ReplaceContent(ctx, n.ID, n.Revision, storetest.FakeHash("b2"), 20, "image/jpeg")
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
					ctx = storetest.UnlockedContext(ctx, t, s, "synthetic-passcode")
				}
				faces, _, _, err := storetest.PhotoFacePersonNames(ctx, s, n.CurrentVersionID)
				require.NoError(t, err)
				_, err = s.DecidePhotoFace(ctx, n.CurrentVersionID, photostore.PhotoFaceDecisionRequest{FaceID: f.FaceID, PersonID: rejectedPerson, Action: "withdraw_rejection", Revision: faces[0].Revision})
				require.NoError(t, err)
				_, err = s.MergePersons(ctx, a.PersonID, b.PersonID, uuid.NewString(), 1, 1)
				require.NoError(t, err)
				faces, assertions, _, err := storetest.PhotoFacePersonNames(ctx, s, n.CurrentVersionID)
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
				receipt := storetest.DecideFaceForTest(t, s, n, f.FaceID, b.PersonID, "withdraw_rejection")
				faces, _, _, err := storetest.PhotoFacePersonNames(ctx, s, n.CurrentVersionID)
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

func TestPhotoFaceDecisionReceiptRejectsInvalidShape(t *testing.T) {
	t.Parallel()
	t.Run("unrelated created person", func(t *testing.T) {
		s := storetest.New(t)

		node, face := storetest.FaceForDecisionTest(t, s, "")
		receipt := storetest.MustDecideFace(t, s, node.CurrentVersionID, photostore.PhotoFaceDecisionRequest{Action: "name", FaceID: face.FaceID, PersonName: "Grace", Revision: face.Revision, OperationID: uuid.NewString()})
		person := storetest.MustPerson(t, s, "Ada", "operator")
		receipt.CreatedPerson.PersonID = person.PersonID
		before, err := json.Marshal(receipt.Before)
		require.NoError(t, err)
		after, err := json.Marshal(photostore.PhotoFaceReceiptAfter{RequestSHA256: receipt.RequestSHA256, ReceiptID: receipt.ReceiptID, After: receipt.After, CreatedPerson: receipt.CreatedPerson})
		require.NoError(t, err)
		_, err = photostore.DecodeFaceDecisionReceipt(before, after, receipt.ReceiptID)
		require.ErrorIs(t, err, processingstore.ErrInvalidPhotoFace)
	})
	t.Run("face from another version", func(t *testing.T) {
		s := storetest.New(t)
		ctx := t.Context()
		node, face := storetest.FaceForDecisionTest(t, s, "")
		receipt := storetest.DecideFaceForTest(t, s, node, face.FaceID, "", "dismiss")
		receipt.After.Faces[0].ContentVersionID = uuid.NewString()
		raw, err := json.Marshal(photostore.PhotoFaceReceiptAfter{ReceiptID: receipt.ReceiptID, After: receipt.After})
		require.NoError(t, err)
		storetest.MustExec(t, s.DB, `UPDATE photo_change_receipts SET after_json=$1 WHERE receipt_id=$2`, string(raw), receipt.ReceiptID)
		_, err = s.UndoPhotoFaceDecision(ctx, receipt.ReceiptID)
		require.ErrorIs(t, err, processingstore.ErrInvalidPhotoFace)
		require.Error(t, s.ValidateMetadata(ctx))
	})
	for _, delta := range []string{"face", "assertion", "candidate", "person"} {
		t.Run("photo mark with "+delta, func(t *testing.T) {
			s := storetest.New(t)

			node, face := storetest.FaceForDecisionTest(t, s, "")
			person := storetest.MustPerson(t, s, "Ada", "operator")
			mark := storetest.MustMarkPerson(t, s, node.CurrentVersionID, person.PersonID, "")
			var receipt photostore.PhotoFaceDecisionReceipt
			if delta == "face" {
				receipt = storetest.DecideFaceForTest(t, s, node, face.FaceID, person.PersonID, "name")
			} else {
				receipt = storetest.MustDecideFace(t, s, node.CurrentVersionID, photostore.PhotoFaceDecisionRequest{AssertionID: mark.AssertionID, Action: "retract", Revision: mark.Revision})
			}
			switch delta {
			case "face":
				require.NoError(t, photostore.ValidateFaceDecisionReceipt(receipt, receipt.ReceiptID))
				receipt.After.Assertions[0].PhotoMark = false
			case "assertion":
				other := storetest.MustPerson(t, s, "Grace", "operator")
				storetest.DecideFaceForTest(t, s, node, face.FaceID, other.PersonID, "name")
				unrelated := storetest.DecideFaceForTest(t, s, node, face.FaceID, "", "dismiss")
				receipt.Before.Assertions = append(receipt.Before.Assertions, unrelated.Before.Assertions...)
				receipt.After.Assertions = append(receipt.After.Assertions, unrelated.After.Assertions...)
				if receipt.Before.Assertions[0].AssertionID > receipt.Before.Assertions[1].AssertionID {
					receipt.Before.Assertions[0], receipt.Before.Assertions[1] = receipt.Before.Assertions[1], receipt.Before.Assertions[0]
					receipt.After.Assertions[0], receipt.After.Assertions[1] = receipt.After.Assertions[1], receipt.After.Assertions[0]
				}
			case "candidate":
				storetest.BuildFaceMatchCandidateForTest(t, s, node.CurrentVersionID, face.FaceID, 99, 0)
				dismissed := storetest.DecideFaceForTest(t, s, node, face.FaceID, "", "dismiss")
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
			s := storetest.New(t)
			ctx := t.Context()
			p := storetest.MustPerson(t, s, "Ada", "operator")
			n, first := storetest.FaceForDecisionTest(t, s, "")
			second := storetest.MustPhotoFace(t, s, n.CurrentVersionID, uuid.NewString(), document.FaceBox{X: .5, Width: .2, Height: .2}, "")
			a := storetest.DecideFaceForTest(t, s, n, first.FaceID, p.PersonID, "name")
			b := storetest.DecideFaceForTest(t, s, n, second.FaceID, p.PersonID, "name")
			remaining := second
			if test.reverse {
				remaining, a, b = first, b, a
			}
			switch {
			case test.key:
				storetest.MustDecideFace(t, s, n.CurrentVersionID, photostore.PhotoFaceDecisionRequest{FaceID: remaining.FaceID, PersonID: p.PersonID, Action: "key", Revision: 2, PersonRevision: p.Revision})
				storetest.MustUndoFace(t, s, a.ReceiptID)
				require.Equal(t, remaining.FaceID, storetest.PersonKeyFaceForTest(t, s, p.PersonID))
			case test.undoBoth:
				storetest.MustUndoFace(t, s, a.ReceiptID)
				lastUndo := storetest.MustUndoFace(t, s, b.ReceiptID)
				faces, assertions := storetest.MustFacesOf(t, s, n.CurrentVersionID)
				for _, face := range faces {
					require.Empty(t, face.AssertionID)
				}
				require.Empty(t, assertions)
				require.NoError(t, s.ValidateMetadata(ctx))
				storetest.MustUndoFace(t, s, lastUndo.ReceiptID)
			case test.explicitWithdrawal:
				r := storetest.DecideFaceForTest(t, s, n, first.FaceID, "", "retract")
				assertions := storetest.MustAssertions(t, s, n.CurrentVersionID)
				assertion := assertions[0]
				assertion.Action = "withdrawn"
				storetest.MustAssertPerson(t, s, assertion)
				var before, after bytes.Buffer
				require.NoError(t, s.ExportMetadata(ctx, &before))
				_, err := s.UndoPhotoFaceDecision(ctx, r.ReceiptID)
				require.ErrorIs(t, err, corestore.ErrStaleRevision)
				require.NoError(t, s.ExportMetadata(ctx, &after))
				require.Equal(t, before.String(), after.String())
				return
			case test.roundTrip:
				const note = "Ada \"quoted\"\n雪"
				storetest.MustExec(t, s.DB, `UPDATE person_document_assertions SET note=$1 WHERE assertion_id=$2`, note, a.After.Faces[0].AssertionID)
				r := storetest.DecideFaceForTest(t, s, n, first.FaceID, "", "retract")
				storetest.DecideFaceForTest(t, s, n, second.FaceID, "", "retract")
				restored := restoredFromExport(t, s)
				s = restored
				var assetID string
				require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT asset_id FROM photo_change_receipts WHERE receipt_id=$1`, r.ReceiptID).Scan(&assetID))
				asset := storetest.MustAssetOf(t, s, n.ID)
				require.Equal(t, asset.ID, assetID)
				if test.moveAsset {
					targetNode := storetest.BrowsePhotoNode(t, s, "other-portrait.jpg", storetest.FakeHash("a2"), "image/jpeg")
					targetAsset := storetest.MustAssetOf(t, s, targetNode.ID)
					storetest.MustDetach(t, s, asset.ID, asset.Revision, asset.Files[0].ID, photostore.PhotoDetachOptions{})
					storetest.MustAttach(t, s, targetAsset.ID, targetAsset.Revision, n.ID, photostore.PhotoRoleImage, nil)
				}
				remaining = first
				undo := storetest.MustUndoFace(t, s, r.ReceiptID)
				faces, assertions := storetest.MustFacesOf(t, s, n.CurrentVersionID)
				require.Len(t, assertions, 1)
				require.Equal(t, note, assertions[0].Note)
				for _, face := range faces {
					if face.FaceID == remaining.FaceID {
						require.Equal(t, assertions[0].AssertionID, face.AssertionID)
					} else {
						require.Empty(t, face.AssertionID)
					}
				}
				storetest.MustUndoFace(t, s, undo.ReceiptID)
				require.NoError(t, s.ValidateMetadata(ctx))
				return
			}
			faces, assertions := storetest.MustFacesOf(t, s, n.CurrentVersionID)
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
	checkSuppression := func(shared bool) func(*testing.T, *store.Store, photostore.Person) {
		return func(t *testing.T, s *store.Store, p photostore.Person) {
			t.Helper()
			ctx := t.Context()
			n, f := storetest.FaceForDecisionTest(t, s, p.PersonID)
			if shared {
				storetest.MustPhotoFace(t, s, n.CurrentVersionID, uuid.NewString(), document.FaceBox{X: .5, Width: .2, Height: .2}, p.PersonID)
			}
			assertion := storetest.MustAssertions(t, s, n.CurrentVersionID)[0]
			assertion.Action = "suppress"
			storetest.MustAssertPerson(t, s, assertion)
			receipt := storetest.DecideFaceForTest(t, s, n, f.FaceID, "", "retract")
			rows := storetest.MustAssertions(t, s, n.CurrentVersionID)
			require.Equal(t, "suppress", rows[0].Action)
			undo := storetest.MustUndoFace(t, s, receipt.ReceiptID)
			faces, assertions := storetest.MustFacesOf(t, s, n.CurrentVersionID)
			require.Equal(t, "suppress", assertions[0].Action)
			for _, face := range faces {
				require.NotEmpty(t, face.AssertionID)
			}
			redone := storetest.MustUndoFace(t, s, undo.ReceiptID)
			assertion = storetest.MustAssertions(t, s, n.CurrentVersionID)[0]
			assertion.Action = "assert"
			storetest.MustAssertPerson(t, s, assertion)
			_, err := s.UndoPhotoFaceDecision(ctx, redone.ReceiptID)
			require.ErrorIs(t, err, corestore.ErrStaleRevision)
			require.NoError(t, s.ValidateMetadata(ctx))
		}
	}

	checkReactivation := func(existing bool) func(*testing.T, *store.Store, photostore.Person) {
		return func(t *testing.T, s *store.Store, p photostore.Person) {
			t.Helper()
			ctx := t.Context()
			n, first := storetest.FaceForDecisionTest(t, s, p.PersonID)
			personID := ""
			if existing {
				personID = p.PersonID
			}
			other := storetest.MustPhotoFace(t, s, n.CurrentVersionID, uuid.NewString(), document.FaceBox{X: .5, Width: .2, Height: .2}, personID)
			assertion := storetest.MustAssertions(t, s, n.CurrentVersionID)[0]
			assertion.Action = "withdrawn"
			storetest.MustAssertPerson(t, s, assertion)
			receipt := storetest.DecideFaceForTest(t, s, n, other.FaceID, p.PersonID, "name")
			require.Len(t, receipt.Before.Faces, 2)
			require.Len(t, receipt.After.Faces, 2)
			for i, face := range receipt.Before.Faces {
				require.Greater(t, receipt.After.Faces[i].Revision, face.Revision)
			}
			undo := storetest.MustUndoFace(t, s, receipt.ReceiptID)
			assertions := storetest.MustAssertions(t, s, n.CurrentVersionID)
			require.Equal(t, "withdrawn", assertions[0].Action)
			faces, _ := storetest.MustFacesOf(t, s, n.CurrentVersionID)
			for _, face := range faces {
				if face.FaceID == first.FaceID {
					require.Equal(t, first.AssertionID, face.AssertionID)
				}
				if face.FaceID == other.FaceID {
					require.Equal(t, other.AssertionID, face.AssertionID)
				}
			}
			redo := storetest.MustUndoFace(t, s, undo.ReceiptID)
			storetest.DecideFaceForTest(t, s, n, first.FaceID, "", "retract")
			_, err := s.UndoPhotoFaceDecision(ctx, redo.ReceiptID)
			require.ErrorIs(t, err, corestore.ErrStaleRevision)
			require.NoError(t, s.ValidateMetadata(ctx))
		}
	}

	for _, test := range []struct {
		name string
		run  func(*testing.T, *store.Store, photostore.Person)
	}{
		{"suppression/false", checkSuppression(false)},
		{"suppression/true", checkSuppression(true)},
		{"reactivation/false", checkReactivation(false)},
		{"reactivation/true", checkReactivation(true)},
		{"rename withdrawn", func(t *testing.T, s *store.Store, p photostore.Person) {
			t.Helper()
			ctx := t.Context()
			grace := storetest.MustPerson(t, s, "Grace", "operator")
			n, first := storetest.FaceForDecisionTest(t, s, p.PersonID)
			storetest.MustPhotoFace(t, s, n.CurrentVersionID, uuid.NewString(), document.FaceBox{X: .5, Width: .2, Height: .2}, p.PersonID)
			assertion := storetest.MustAssertions(t, s, n.CurrentVersionID)[0]
			assertion.Action = "withdrawn"
			storetest.MustAssertPerson(t, s, assertion)
			receipt := storetest.DecideFaceForTest(t, s, n, first.FaceID, grace.PersonID, "name")
			undo := storetest.MustUndoFace(t, s, receipt.ReceiptID)
			assertions := storetest.MustAssertions(t, s, n.CurrentVersionID)
			for _, assertion := range assertions {
				require.Equal(t, "withdrawn", assertion.Action)
			}
			redo := storetest.MustUndoFace(t, s, undo.ReceiptID)
			_, active := storetest.MustFacesOf(t, s, n.CurrentVersionID)
			require.Len(t, active, 2)
			for _, assertion := range active {
				if assertion.PersonID == grace.PersonID {
					require.Equal(t, "assert", assertion.Action)
				} else {
					require.Equal(t, "withdrawn", assertion.Action)
				}
			}
			storetest.MustUndoFace(t, s, redo.ReceiptID)
			require.NoError(t, s.ValidateMetadata(ctx))
		}},
		{"repeated naming with key", func(t *testing.T, s *store.Store, p photostore.Person) {
			t.Helper()
			ctx := t.Context()
			n, first := storetest.FaceForDecisionTest(t, s, "")
			named := storetest.DecideFaceForTest(t, s, n, first.FaceID, p.PersonID, "name")
			storetest.MustUndoFace(t, s, named.ReceiptID)
			repeated := storetest.DecideFaceForTest(t, s, n, first.FaceID, p.PersonID, "name")
			other := storetest.MustPhotoFace(t, s, n.CurrentVersionID, uuid.NewString(), document.FaceBox{X: .5, Width: .2, Height: .2}, "")
			otherNaming := storetest.DecideFaceForTest(t, s, n, other.FaceID, p.PersonID, "name")
			storetest.MustDecideFace(t, s, n.CurrentVersionID, photostore.PhotoFaceDecisionRequest{FaceID: other.FaceID, PersonID: p.PersonID, Action: "key", Revision: otherNaming.After.Faces[0].Revision, PersonRevision: p.Revision})
			var before, after bytes.Buffer
			require.NoError(t, s.ExportMetadata(ctx, &before))
			_, err := s.UndoPhotoFaceDecision(ctx, repeated.ReceiptID)
			require.ErrorIs(t, err, corestore.ErrStaleRevision)
			require.NoError(t, s.ExportMetadata(ctx, &after))
			require.Equal(t, before.String(), after.String())
			require.Equal(t, other.FaceID, storetest.PersonKeyFaceForTest(t, s, p.PersonID))
			require.NoError(t, s.ValidateMetadata(ctx))
		}},
		{"retraction after split", func(t *testing.T, s *store.Store, p photostore.Person) {
			t.Helper()
			ctx := t.Context()
			n, first := storetest.FaceForDecisionTest(t, s, p.PersonID)
			other := storetest.MustPhotoFace(t, s, n.CurrentVersionID, uuid.NewString(), document.FaceBox{X: .5, Width: .2, Height: .2}, p.PersonID)
			retracted := storetest.DecideFaceForTest(t, s, n, first.FaceID, "", "retract")
			split := storetest.MustSplitPerson(t, s, peoplestore.PersonSplitRequest{PersonID: p.PersonID, OperationID: uuid.NewString(), DisplayName: "Grace", Revision: p.Revision, AssertionIDs: []string{other.AssertionID}})
			before := metadataExport(t, s)
			_, err := s.UndoPhotoFaceDecision(ctx, retracted.ReceiptID)
			require.ErrorIs(t, err, corestore.ErrStaleRevision)
			require.Equal(t, before, metadataExport(t, s))
			detail := storetest.MustPersonDetail(t, s, split.NewPersonID, photostore.PersonAssertionPage{})
			require.Len(t, detail.Assertions, 1)
			require.Equal(t, split.NewPersonID, detail.Assertions[0].PersonID)
			require.NoError(t, s.ValidateMetadata(ctx))
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := storetest.New(t)
			p := storetest.MustPerson(t, s, "Ada", "operator")
			test.run(t, s, p)
		})
	}
}

func TestPhotoFaceDecisionUndoFencedByLaterWholePhotoClear(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	p := storetest.MustPerson(t, s, "Ada", "operator")
	n, first := storetest.FaceForDecisionTest(t, s, "")
	second := storetest.MustPhotoFace(t, s, n.CurrentVersionID, uuid.NewString(), document.FaceBox{X: .5, Width: .2, Height: .2}, "")
	storetest.DecideFaceForTest(t, s, n, first.FaceID, p.PersonID, "name")
	storetest.DecideFaceForTest(t, s, n, second.FaceID, p.PersonID, "name")
	older := storetest.DecideFaceForTest(t, s, n, first.FaceID, "", "retract")
	storetest.DecideFaceForTest(t, s, n, second.FaceID, "", "retract")
	mark := storetest.MustMarkPerson(t, s, n.CurrentVersionID, p.PersonID, "")
	storetest.MustDecideFace(t, s, n.CurrentVersionID, photostore.PhotoFaceDecisionRequest{AssertionID: mark.AssertionID, Action: "retract", Revision: mark.Revision})
	before := metadataExport(t, s)
	_, err := s.UndoPhotoFaceDecision(ctx, older.ReceiptID)
	require.ErrorIs(t, err, corestore.ErrStaleRevision)
	require.Equal(t, before, metadataExport(t, s))
	assertions := storetest.MustAssertions(t, s, n.CurrentVersionID)
	require.Len(t, assertions, 1)
	require.Equal(t, "withdrawn", assertions[0].Action)
}

func TestPhotoFaceDecisionPhotoMarkClearAndUndo(t *testing.T) {
	t.Parallel()
	for _, named := range []bool{false, true} {
		t.Run(fmt.Sprintf("named=%t", named), func(t *testing.T) {
			s := storetest.New(t)
			ctx := t.Context()
			p := storetest.MustPerson(t, s, "Ada", "operator")
			n, f := storetest.FaceForDecisionTest(t, s, "")
			mark := storetest.MustMarkPerson(t, s, n.CurrentVersionID, p.PersonID, "")
			if named {
				naming := storetest.DecideFaceForTest(t, s, n, f.FaceID, p.PersonID, "name")
				storetest.MustUndoFace(t, s, naming.ReceiptID)
				naming = storetest.DecideFaceForTest(t, s, n, f.FaceID, p.PersonID, "name")
				mark = naming.After.Assertions[0]
			}
			request := photostore.PhotoFaceDecisionRequest{AssertionID: mark.AssertionID, Action: "retract", Revision: mark.Revision - 1}
			_, err := s.DecidePhotoFace(ctx, n.CurrentVersionID, request)
			require.ErrorIs(t, err, corestore.ErrStaleRevision)
			request.Revision = mark.Revision
			retracted := storetest.MustDecideFace(t, s, n.CurrentVersionID, request)
			_, err = s.DecidePhotoFace(ctx, n.CurrentVersionID, request)
			require.ErrorIs(t, err, corestore.ErrStaleRevision)
			require.False(t, retracted.After.Assertions[0].PhotoMark)
			if named {
				require.Equal(t, "assert", retracted.After.Assertions[0].Action)
			} else {
				require.Equal(t, "withdrawn", retracted.After.Assertions[0].Action)
			}
			restored := restoredFromExport(t, s)
			undo := storetest.MustUndoFace(t, restored, retracted.ReceiptID)
			faces, assertions := storetest.MustFacesOf(t, restored, n.CurrentVersionID)
			require.True(t, assertions[0].PhotoMark)
			if !named {
				require.Len(t, faces, 1)
				require.Empty(t, faces[0].AssertionID)
			}
			if named {
				require.Equal(t, assertions[0].AssertionID, faces[0].AssertionID)
				storetest.DecideFaceForTest(t, restored, n, f.FaceID, "", "retract")
				require.Equal(t, []int64{n.ID}, storetest.PersonMatchNodeIDs(t, restored, storetest.CompilerQuery(t, "person:"+p.PersonID)))
			}
			storetest.MustUndoFace(t, restored, undo.ReceiptID)
			if named {
				assertions := storetest.MustAssertions(t, restored, n.CurrentVersionID)
				require.Len(t, assertions, 1)
				require.False(t, assertions[0].PhotoMark)
				require.Equal(t, "withdrawn", assertions[0].Action)
				faces, _ := storetest.MustFacesOf(t, restored, n.CurrentVersionID)
				require.Len(t, faces, 1)
				require.Empty(t, faces[0].AssertionID)
				require.Empty(t, storetest.PersonMatchNodeIDs(t, restored, storetest.CompilerQuery(t, "person:"+p.PersonID)))
			}
			require.NoError(t, restored.ValidateMetadata(ctx))
		})
	}
}

func TestPhotoFaceUndoRetiresUnusedCreatedPerson(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"untouched", "renamed", "second face"} {
		t.Run(mode, func(t *testing.T) {
			s := storetest.New(t)
			ctx := t.Context()
			node, face := storetest.FaceForDecisionTest(t, s, "")
			named := storetest.MustDecideFace(t, s, node.CurrentVersionID, photostore.PhotoFaceDecisionRequest{
				FaceID: face.FaceID, PersonName: "Zed", Action: "name", Revision: face.Revision,
			})
			personID := named.After.Assertions[0].PersonID
			switch mode {
			case "renamed":
				person := storetest.MustPersonByID(t, s, personID)
				_, err := s.UpdatePerson(ctx, personID, person.Revision, "Zed edited")
				require.NoError(t, err)
			case "second face":
				second := storetest.MustPhotoFace(t, s, node.CurrentVersionID, uuid.NewString(), document.FaceBox{X: .5, Width: .3, Height: .4}, "")
				storetest.DecideFaceForTest(t, s, node, second.FaceID, personID, "name")
			}
			undo := storetest.MustUndoFace(t, s, named.ReceiptID)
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

func TestPhotoFaceNamingPreservesPreparedMetadata(t *testing.T) {
	t.Parallel()
	for _, existing := range []bool{false, true} {
		for _, events := range []bool{false, true} {
			if existing && !events {
				continue
			}
			t.Run(fmt.Sprintf("existing=%t/events=%t", existing, events), func(t *testing.T) {
				s := storetest.New(t)
				ctx := t.Context()
				node, face := storetest.FaceForDecisionTest(t, s, "")
				request := photostore.PhotoFaceDecisionRequest{FaceID: face.FaceID, PersonName: "Grace", Action: "name", Revision: 1}
				if existing {
					person := storetest.MustPerson(t, s, "Grace", "operator")
					request.PersonName = ""
					request.PersonID = person.PersonID
				}
				var oldPublication peoplestore.DocumentPeoplePublication
				if events {
					version := storetest.MustVersion(t, s, node.CurrentVersionID)
					var inputRevision int64
					require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COALESCE((SELECT revision FROM document_event_dirty WHERE content_version_id=$1),0)`, version.ID).Scan(&inputRevision))
					target := peoplestore.DocumentEventTarget{ContentVersionID: version.ID, BlobHash: version.BlobHash, MIMEType: version.MimeType, RecordedAt: version.RecordedAt, NodeID: version.NodeID, Size: version.Size, InputEpoch: 1, InputRevision: inputRevision}
					record := storetest.DocumentEventRecord(t, s.VaultID(), version.ID, "f1")
					record.DocumentKind = "image"
					raw, _, err := document.MarshalDocumentEventsV1(record)
					require.NoError(t, err)
					_, err = s.PublishDocumentEvents(ctx, target, storetest.FakeHash("e0"), storetest.RequireDocumentEventInputsSHA256(t, s, target), raw)
					require.NoError(t, err)
					input := storetest.MustPeopleInputs(t, s, version.ID)
					oldPublication = storetest.DocumentPeoplePublicationForInput(t, input)
					storetest.MustPublishPeople(t, s, oldPublication)
				}
				asset := storetest.MustAssetOf(t, s, node.ID)
				targets := storetest.PreparedPhotoTargets(ctx, t, s, photostore.PhotoSetSelection{AssetIDs: []string{asset.ID}})
				tag := storetest.MustTag(t, s, "Portfolio")
				var revision int64
				var modified string
				var epoch int64
				require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT revision,modified_at FROM nodes WHERE id=$1`, node.ID).Scan(&revision, &modified))
				require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT binding_epoch FROM document_people_state WHERE singleton=1`).Scan(&epoch))
				storetest.MustDecideFace(t, s, node.CurrentVersionID, request)
				var afterRevision, afterEpoch int64
				var afterModified string
				require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT revision,modified_at FROM nodes WHERE id=$1`, node.ID).Scan(&afterRevision, &afterModified))
				require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT binding_epoch FROM document_people_state WHERE singleton=1`).Scan(&afterEpoch))
				require.Equal(t, epoch, afterEpoch)
				if events {
					_, err := s.PublishDocumentPeople(ctx, oldPublication)
					require.ErrorIs(t, err, peoplestore.ErrPeopleInputsChanged)
				}
				storetest.MustEditBatch(t, s, photostore.PhotoAuthoredBatch{Targets: targets, Keywords: []photostore.PhotoKeywordEdit{{TagID: tag.ID, Assign: true}}})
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
	s := storetest.New(t)
	s.PhotoFaceMaxRejections = rejectionLimit
	ctx := t.Context()
	p := storetest.MustPerson(t, s, "Ada", "operator")
	n, f := storetest.FaceForDecisionTest(t, s, "")
	raw, err := json.Marshal([]photostore.PersonCandidateOccurrence{{ContentVersionID: n.CurrentVersionID, Role: "depicted", EvidenceKind: "face", EvidenceID: f.FaceID}})
	require.NoError(t, err)
	c, err := photostore.NormalizePersonCandidate(photostore.PersonMatchCandidate{ActorKey: "face:" + f.FaceID, DisplayName: "Face", SuggestedPersonID: p.PersonID, Reason: "face_match", Evidence: raw})
	require.NoError(t, err)
	storetest.MustExec(t, s.DB, `WITH RECURSIVE slots(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM slots WHERE i<16) INSERT INTO persons(person_id,display_name,display_name_folded,origin,state,revision,created_at,updated_at) SELECT '00000000-0000-4000-8000-' || substr('000000000000' || CAST(i AS TEXT),length(CAST(i AS TEXT))+1,12),'Synthetic person','synthetic person','operator','curated',1,$1,$2 FROM slots`, corestore.NowRFC3339(), corestore.NowRFC3339())
	storetest.MustExec(t, s.DB, `INSERT INTO person_match_candidates(candidate_id,actor_key,display_name,suggested_person_id,reason,evidence_json,evidence_sha256,occurrence_count,revision,state,created_at,decided_at) SELECT person_id,$1,'Face',person_id,'face_match',$2,$3,1,1,'rejected',$4,$5 FROM persons WHERE person_id<>$6`, c.ActorKey, c.Evidence, c.EvidenceSHA256, corestore.NowRFC3339(), corestore.NowRFC3339(), p.PersonID)
	faces, _ := storetest.MustFacesOf(t, s, n.CurrentVersionID)
	require.Len(t, faces[0].RejectedPersonIDs, rejectionLimit)
	_, err = s.DecidePhotoFace(ctx, n.CurrentVersionID, photostore.PhotoFaceDecisionRequest{FaceID: f.FaceID, PersonID: p.PersonID, Action: "reject", Revision: f.Revision})
	require.ErrorIs(t, err, photostore.ErrPhotoFaceRejectionLimit)
	faces, _ = storetest.MustFacesOf(t, s, n.CurrentVersionID)
	require.Equal(t, f.Revision, faces[0].Revision)
	require.Len(t, faces[0].RejectedPersonIDs, rejectionLimit)
	var backup bytes.Buffer
	require.NoError(t, s.ExportMetadata(ctx, &backup))
	atLimitStore := storetest.New(t)
	atLimitStore.PhotoFaceMaxRejections = rejectionLimit
	require.NoError(t, atLimitStore.ImportMetadata(ctx, bytes.NewReader(backup.Bytes())))
	now := corestore.NowRFC3339()
	extra, err := json.Marshal(photostore.MetadataPersonMatchCandidate{Type: photostore.MetadataPersonCandidateType, CandidateID: uuid.NewString(), ActorKey: c.ActorKey, DisplayName: c.DisplayName, SuggestedPersonID: &p.PersonID, Reason: c.Reason, EvidenceJSON: c.Evidence, EvidenceSHA256: c.EvidenceSHA256, OccurrenceCount: 1, Revision: 1, State: "rejected", CreatedAt: now, DecidedAt: &now})
	require.NoError(t, err)
	backup.Write(extra)
	backup.WriteByte('\n')
	overLimitStore := storetest.New(t)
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
	updated, current := storetest.MustReplace(t, s, n.ID, n.Revision, storetest.FakeHash("b2"), 20, "image/jpeg")
	surviving := storetest.MustPhotoFace(t, s, current.ID, uuid.NewString(), document.FaceBox{Width: .2, Height: .2}, "")
	grouped := storetest.CandidateForTest(t, c.ActorKey, "Face", p.PersonID, []photostore.PersonCandidateOccurrence{
		{ContentVersionID: n.CurrentVersionID, Role: "depicted", EvidenceKind: "face", EvidenceID: f.FaceID},
		{ContentVersionID: current.ID, Role: "depicted", EvidenceKind: "face", EvidenceID: surviving.FaceID},
	})
	grouped.Reason = photostore.PersonCandidateReasonFaceMatch
	grouped = storetest.OpenCandidateForTest(t, s, grouped)
	storetest.MustPrune(t, s, n.ID, updated.Revision, store.VersionPruneSelector{AllPrior: true})
	decided := storetest.MustDecideCandidate(t, s, peoplestore.CandidateDecision{CandidateID: grouped.CandidateID, ExpectedRevision: grouped.Revision, Action: "reject"})
	require.Equal(t, photostore.PersonCandidateStateRejected, decided.State)
	backup.Reset()
	require.NoError(t, s.ExportMetadata(ctx, &backup))
	prunedStore := storetest.New(t)
	prunedStore.PhotoFaceMaxRejections = rejectionLimit
	require.NoError(t, prunedStore.ImportMetadata(ctx, &backup))
}

func TestPhotoFaceDecisionUndoRestoresLinkedCandidate(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	p := storetest.MustPerson(t, s, "Ada", "operator")
	n, f := storetest.FaceForDecisionTest(t, s, "")
	candidate := storetest.CandidateForTest(t, "face:"+f.FaceID, "Ada", p.PersonID, []photostore.PersonCandidateOccurrence{{ContentVersionID: n.CurrentVersionID, Role: "depicted", EvidenceKind: "face", EvidenceID: f.FaceID}})
	candidate.Reason = "face_match"
	c := storetest.OpenCandidateForTest(t, s, candidate)
	linked := storetest.MustDecideCandidate(t, s, peoplestore.CandidateDecision{CandidateID: c.CandidateID, ExpectedRevision: c.Revision, Action: "link", PersonID: p.PersonID})
	receipt := storetest.DecideFaceForTest(t, s, n, f.FaceID, p.PersonID, "reject")
	storetest.MustUndoFace(t, s, receipt.ReceiptID)
	rows, total, err := s.PersonCandidates(ctx, "linked", 10, 0)
	require.NoError(t, err)
	require.EqualValues(t, 1, total)
	require.Equal(t, linked.DecidedPersonID, rows[0].DecidedPersonID)
	require.Equal(t, linked.DecidedAt, rows[0].DecidedAt)
	require.NoError(t, s.ValidateMetadata(ctx))
}

func TestPhotoFaceCandidateRejectAssignedPersonIsAtomic(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	p := storetest.MustPerson(t, s, "Ada", "operator")
	n, first := storetest.FaceForDecisionTest(t, s, "")
	assigned := storetest.MustPhotoFace(t, s, n.CurrentVersionID, uuid.NewString(), document.FaceBox{X: .4, Width: .2, Height: .2}, p.PersonID)
	storetest.MustPhotoFace(t, s, n.CurrentVersionID, uuid.NewString(), document.FaceBox{X: .7, Width: .2, Height: .2}, p.PersonID)
	storetest.MustDecideFace(t, s, n.CurrentVersionID, photostore.PhotoFaceDecisionRequest{FaceID: assigned.FaceID, PersonID: p.PersonID, Action: "key", Revision: assigned.Revision, PersonRevision: p.Revision})
	candidate := storetest.CandidateForTest(t, "face:"+first.FaceID, "Ada", p.PersonID, []photostore.PersonCandidateOccurrence{{ContentVersionID: n.CurrentVersionID, Role: "depicted", EvidenceKind: "face", EvidenceID: first.FaceID}, {ContentVersionID: n.CurrentVersionID, Role: "depicted", EvidenceKind: "face", EvidenceID: assigned.FaceID}})
	candidate.Reason = "face_match"
	c := storetest.OpenCandidateForTest(t, s, candidate)
	before := metadataExport(t, s)
	_, err := s.DecidePersonCandidate(ctx, nil, peoplestore.CandidateDecision{CandidateID: c.CandidateID, ExpectedRevision: c.Revision, Action: "reject"})
	require.ErrorIs(t, err, photostore.ErrPersonIdentityConflict)
	require.Equal(t, before, metadataExport(t, s))
	require.Equal(t, assigned.FaceID, storetest.PersonKeyFaceForTest(t, s, p.PersonID))
}
