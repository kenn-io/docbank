package store

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestFaceSuggestionQueueCleanupUndo(t *testing.T) {
	t.Parallel()
	checkFaceSuggestionQueueCleanupUndo(t, newTestStore)
}

func TestFaceSuggestionQueueCleanupUndoPostgres(t *testing.T) {
	t.Parallel()
	checkFaceSuggestionQueueCleanupUndo(t, newPostgresQueryStore)
}

func checkFaceSuggestionQueueCleanupUndo(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	for _, action := range []string{"dismiss", "name"} {
		t.Run(action, func(t *testing.T) {
			for _, escaped := range []bool{false, true} {
				name := "ordinary"
				if escaped {
					name = "escaped"
				}
				t.Run(name, func(t *testing.T) {
					checkFaceSuggestionQueueCleanupUndoReceipt(t, open, action, escaped)
				})
			}
		})
	}
}

func checkFaceSuggestionQueueCleanupUndoReceipt(t *testing.T, open func(*testing.T) *Store, action string, escapeID bool) {
	t.Helper()
	s := open(t)
	ctx := t.Context()
	group := faceCandidateGroup(t, s)
	candidate, err := NewFaceCandidate(group.faces[1:], "", "")
	require.NoError(t, err)
	require.NoError(t, s.ReplaceFaceSuggestions(ctx, faceMatchingSnapshot(t, s), []PersonMatchCandidate{candidate}))
	personID := ""
	if action == "name" {
		person, err := s.CreatePerson(ctx, "Synthetic person", "operator")
		require.NoError(t, err)
		personID = person.PersonID
	}
	receipt := decideFaceForTest(t, s, group.otherNodes[0], group.faces[2].FaceID, personID, action)
	require.NotEmpty(t, receipt.After.Candidates)
	id := ""
	for _, c := range receipt.After.Candidates {
		if c.State == "open" {
			id = c.CandidateID
		}
	}
	require.Len(t, id, 36)
	if escapeID {
		var before, after []byte
		err = s.db.QueryRowContext(ctx, `SELECT before_json,after_json FROM photo_change_receipts WHERE receipt_id=$1`, receipt.ReceiptID).Scan(&before, &after)
		require.NoError(t, err)
		escaped := strings.ReplaceAll(string(after), id, id[:4]+fmt.Sprintf(`\u%04x`, id[4])+id[5:])
		require.NotContains(t, escaped, id)
		require.True(t, json.Valid([]byte(escaped)))
		_, err = decodeFaceDecisionReceipt(before, []byte(escaped), receipt.ReceiptID)
		require.NoError(t, err)
		_, err = s.db.ExecContext(ctx, `UPDATE photo_change_receipts SET after_json=$1 WHERE receipt_id=$2`, escaped, receipt.ReceiptID)
		require.NoError(t, err)
	}
	s.SetMaxOpenPersonCandidatesForTest(1)
	_, err = s.FaceSuggestionQueueFull(ctx)
	require.NoError(t, err)
	_, err = s.UndoPhotoFaceDecision(ctx, receipt.ReceiptID)
	require.NoError(t, err)
	page, _, err := s.FaceCandidates(ctx, nil, 24, 0)
	require.NoError(t, err)
	require.Len(t, page, 1)
}
