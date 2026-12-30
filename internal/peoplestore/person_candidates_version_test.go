package peoplestore_test

import (
	"database/sql"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/pgtest"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/store/pgschema"
	"go.kenn.io/docbank/internal/storetest"
)

func checkOpenCandidatesForVersionScopesOccurrences(t *testing.T, postgres bool) {
	t.Helper()
	var s *store.Store
	var setup *sql.DB
	table := "person_match_candidates"
	if postgres {
		var owner string
		setup, owner = pgtest.NewDatabase(t)
		s = storetest.NewPostgresSchemaStore(t, setup, pgschema.Config{Schema: "documents", SchemaOwner: owner})
		table = "documents.person_match_candidates"
	} else {
		s = storetest.New(t)
		setup = s.DB
	}
	_, first := storetest.SeedPeopleVersion(t, s)
	_, second := storetest.SeedPeopleVersion(t, s)
	candidate := storetest.OpenCandidateForTest(t, s, storetest.CandidateForTest(t, "name_alias:example", "Example", "", []photostore.PersonCandidateOccurrence{
		{ContentVersionID: first, Role: "author", EvidenceKind: "source_metadata", EvidenceID: "first"},
		{ContentVersionID: second, Role: "blind_copy", EvidenceKind: "email_generation", EvidenceID: "second"},
	}))
	person := storetest.MustPerson(t, s, "Suggested", "operator")
	suggested := storetest.OpenCandidateForTest(t, s, storetest.CandidateForTest(t, "name_alias:example", "Example", person.PersonID, []photostore.PersonCandidateOccurrence{{ContentVersionID: first, Role: "author", EvidenceKind: "source_metadata", EvidenceID: "suggested"}}))
	storetest.OpenCandidateForTest(t, s, storetest.CandidateForTest(t, "name_alias:example", "Example", "", []photostore.PersonCandidateOccurrence{{ContentVersionID: second, Role: "author", EvidenceKind: "source_metadata", EvidenceID: "second-only"}}))
	storetest.OpenCandidateForTest(t, s, storetest.CandidateForTest(t, "name_alias:other", "Other", "", []photostore.PersonCandidateOccurrence{{ContentVersionID: first, Role: "author", EvidenceKind: "source_metadata", EvidenceID: "other"}}))
	third := storetest.OpenCandidateForTest(t, s, storetest.CandidateForTest(t, "name_alias:third", "Third", "", []photostore.PersonCandidateOccurrence{{ContentVersionID: first, Role: "author", EvidenceKind: "source_metadata", EvidenceID: "third"}}))
	for i, id := range []string{candidate.CandidateID, suggested.CandidateID, third.CandidateID} {
		_, err := setup.ExecContext(t.Context(), `UPDATE `+table+` SET created_at=$1 WHERE candidate_id=$2`, fmt.Sprintf("2026-01-0%dT00:00:00Z", 3-i), id)
		require.NoError(t, err)
	}
	keys := []string{"name_alias:example"}
	for i := range 400 {
		keys = append(keys, fmt.Sprintf("name_alias:unused%d", i))
	}
	keys = append(keys, "name_alias:example", "name_alias:third")
	got, err := s.PeopleCandidatesForVersion(t.Context(), s.DB, first, keys)
	require.NoError(t, err)
	require.Len(t, got, 3)
	require.Equal(t, third.CandidateID, got[0].CandidateID)
	require.Equal(t, suggested.CandidateID, got[1].CandidateID)
	require.Equal(t, candidate.CandidateID, got[2].CandidateID)
	require.Equal(t, []photostore.PersonCandidateOccurrence{{ContentVersionID: first, Role: "author", EvidenceKind: "source_metadata", EvidenceID: "first"}}, got[2].Occurrences)
	empty, err := s.PeopleCandidatesForVersion(t.Context(), s.DB, first, nil)
	require.NoError(t, err)
	require.Empty(t, empty)
}
