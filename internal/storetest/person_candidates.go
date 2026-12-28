package storetest

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/canonical"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/store"
)

func CandidateForTest(t *testing.T, actorKey, displayName, suggestedPersonID string, occurrences []photostore.PersonCandidateOccurrence) photostore.PersonMatchCandidate {
	t.Helper()
	raw, err := canonical.Marshal(occurrences)
	require.NoError(t, err)
	return photostore.PersonMatchCandidate{
		ActorKey: actorKey, DisplayName: displayName, SuggestedPersonID: suggestedPersonID,
		Reason: "name_only", Evidence: raw, OccurrenceCount: int64(len(occurrences)),
	}
}

func OpenCandidateForTest(t *testing.T, s *store.Store, candidate photostore.PersonMatchCandidate) photostore.PersonMatchCandidate {
	t.Helper()
	var opened photostore.PersonMatchCandidate
	var retained bool
	err := s.WithLogicalTx(t.Context(), func(tx *sql.Tx) error {
		var openErr error
		opened, retained, openErr = s.OpenPersonCandidate(t.Context(), tx, candidate)
		return openErr
	})
	require.NoError(t, err)
	require.True(t, retained)
	return opened
}
