package store

import (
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
			s.SetMaxOpenPersonCandidatesForTest(1)
			_, err = s.FaceSuggestionQueueFull(ctx)
			require.NoError(t, err)
			_, err = s.UndoPhotoFaceDecision(ctx, receipt.ReceiptID)
			require.NoError(t, err)
			page, _, err := s.FaceCandidates(ctx, nil, 24, 0)
			require.NoError(t, err)
			require.Len(t, page, 1)
		})
	}
}
