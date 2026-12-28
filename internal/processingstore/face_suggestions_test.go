package processingstore_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/storetest"
)

// checkDecidePersonCandidatePublishedFaceIndexPostgres verifies that deciding
// a named face candidate inside DecidePersonCandidate's PostgreSQL write
// transaction with locked hidden photos and a published face index does not
// self-deadlock on the advisory writer lock.
func checkDecidePersonCandidatePublishedFaceIndexPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	s := storetest.NewPostgresQueryStore(t)
	candidate, blobs := storetest.SeedDecidePersonCandidateWithPublishedFaceIndex(t, s, nil)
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
