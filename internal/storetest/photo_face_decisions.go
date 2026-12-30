package storetest

import (
	"database/sql"
	"encoding/json/v2"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
)

// BuildFaceMatchCandidateForTest inserts an open face_match candidate linked
// to face through the native candidate writer, padded with extra occurrence
// entries so its evidence (and so the receipt that touches it) can be grown to
// a controlled size.
func BuildFaceMatchCandidateForTest(t *testing.T, s *store.Store, versionID, faceID string, slot, padOccurrences int) {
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

func FaceForDecisionTest(t *testing.T, s *store.Store, person string) (corestore.Node, processingstore.PhotoFace) {
	t.Helper()
	node := BrowsePhotoNode(t, s, "portrait.jpg", FakeHash("f1"), "image/jpeg")
	face := MustPhotoFace(t, s, node.CurrentVersionID, uuid.NewString(), document.FaceBox{Width: .3, Height: .4}, person)
	return node, face
}

func DecideFaceForTest(t *testing.T, s *store.Store, node corestore.Node, faceID, person, action string) photostore.PhotoFaceDecisionReceipt {
	t.Helper()
	faces, _ := MustFacesOf(t, s, node.CurrentVersionID)
	var rev int64
	for _, f := range faces {
		if f.FaceID == faceID {
			rev = f.Revision
		}
	}
	receipt := MustDecideFace(t, s, node.CurrentVersionID, photostore.PhotoFaceDecisionRequest{FaceID: faceID, PersonID: person, Action: action, Revision: rev})
	return receipt
}

func PersonKeyFaceForTest(t *testing.T, s *store.Store, id string) string {
	t.Helper()
	var key string
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COALESCE(key_face_id,'') FROM persons WHERE person_id=$1`, id).Scan(&key))
	return key
}
