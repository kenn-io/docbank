package peoplestore_test

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/storetest"
)

func checkRoleSearchCurrentPersonRelation(t *testing.T) {
	t.Helper()
	s := storetest.New(t)
	ctx := t.Context()
	version := storetest.SeedCurrentRoleSearchEvent(t, s, "relation.txt", "c1", nil)
	direct, err := s.CreatePerson(ctx, "Direct Relation", "operator")
	require.NoError(t, err)
	for _, role := range []string{"blind_copy", "speaker"} {
		_, err = s.AssertDocumentPerson(ctx, photostore.PersonDocumentAssertion{ContentVersionID: version.ID, PersonID: direct.PersonID, Role: role, Action: "assert", Revision: 1})
		require.NoError(t, err)
	}
	input, err := s.PrepareDocumentPeopleInputs(ctx, version.ID)
	require.NoError(t, err)
	publication := storetest.DocumentPeoplePublicationForInput(t, input)
	_, err = s.PublishDocumentPeople(ctx, publication)
	require.NoError(t, err)
	check := func(safe bool, person, role string, want bool) {
		relation := querystore.CurrentDocumentPersonEdgesSQL("cv.version_id", safe)
		statement := `SELECT EXISTS(SELECT 1 FROM ` + relation + ` edge WHERE edge.person_id=? AND edge.role=?) FROM nodes n JOIN content_versions cv ON cv.version_id=n.current_version_id WHERE n.id=?`
		var found bool
		state, err := querystore.EffectiveDocumentEventState(ctx, s.DB, querystore.DocumentEventsDeriverFingerprint)
		require.NoError(t, err)
		err = s.DB.QueryRowContext(ctx, statement, document.PersonResolverFingerprint(), state.InputEpoch, state.ContractVersion, state.DeriverFingerprint, person, role, version.NodeID).Scan(&found)
		require.NoError(t, err)
		require.Equal(t, want, found)
	}
	published := publication.People.Edges[0]
	checkQueries := func(positive, negative int) {
		for _, tc := range []struct {
			prefix string
			want   int
		}{{"", positive}, {"NOT ", negative}} {
			value := storetest.SnapshotTestQuery(t, fmt.Sprintf(`{"syntax":"advanced","text":%q}`, tc.prefix+"author:Ada"))
			result, err := s.MaterializeQuerySnapshot(ctx, querystore.SnapshotRequest{Query: value})
			require.NoError(t, err)
			require.Len(t, result.Rows, tc.want)
		}
	}
	checkQueries(1, 0)
	check(false, published.PersonID, published.Role, true)
	check(false, direct.PersonID, "blind_copy", true)
	check(true, direct.PersonID, "blind_copy", false)
	check(true, direct.PersonID, "speaker", true)
	_, err = s.DB.ExecContext(ctx, `UPDATE document_event_state SET input_epoch=input_epoch+1`)
	require.NoError(t, err)
	check(false, published.PersonID, published.Role, false)
	checkQueries(0, 0)
	check(false, direct.PersonID, "blind_copy", true)
	_, err = s.DB.ExecContext(ctx, `UPDATE document_event_state SET input_epoch=input_epoch-1`)
	require.NoError(t, err)
	check(false, published.PersonID, published.Role, true)
	_, err = s.DB.ExecContext(ctx, `UPDATE document_event_attempts SET state='failed' WHERE content_version_id=$1`, version.ID)
	require.NoError(t, err)
	check(false, published.PersonID, published.Role, false)
	checkQueries(0, 0)
	check(false, direct.PersonID, "blind_copy", true)
	_, err = s.DB.ExecContext(ctx, `UPDATE document_event_attempts SET state='indexed' WHERE content_version_id=$1`, version.ID)
	require.NoError(t, err)
	_, err = s.DB.ExecContext(ctx, `UPDATE document_people_state SET binding_epoch=binding_epoch+1`)
	require.NoError(t, err)
	check(false, published.PersonID, published.Role, false)
	check(false, direct.PersonID, "blind_copy", true)
	check(true, direct.PersonID, "speaker", true)
}
