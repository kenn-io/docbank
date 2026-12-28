package querystore_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/canonical"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/query"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

func TestRoleSearchOperandSets(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	email := storetest.SeedCurrentRoleSearchEvent(t, s, "email.txt", "a1", nil)
	pdf := storetest.SeedCurrentRoleSearchEvent(t, s, "paper.pdf", "a2", nil)
	a, err := s.CreatePerson(ctx, "Aster Sender", "operator")
	require.NoError(t, err)
	b, err := s.CreatePerson(ctx, "Birch Recipient", "operator")
	require.NoError(t, err)
	c, err := s.CreatePerson(ctx, "Cedar Copy", "operator")
	require.NoError(t, err)
	d, err := s.CreatePerson(ctx, "Dahlia Blind", "operator")
	require.NoError(t, err)
	e, err := s.CreatePerson(ctx, "Elm Custodian", "operator")
	require.NoError(t, err)
	for _, edge := range []struct{ version, person, role string }{
		{email.ID, a.PersonID, "sender"}, {email.ID, b.PersonID, "recipient"}, {email.ID, c.PersonID, "copied"}, {email.ID, d.PersonID, "blind_copy"}, {pdf.ID, a.PersonID, "author"}, {pdf.ID, e.PersonID, "custodian"}, {email.ID, e.PersonID, "speaker"},
	} {
		_, err = s.AssertDocumentPerson(ctx, photostore.PersonDocumentAssertion{ContentVersionID: edge.version, PersonID: edge.person, Role: edge.role, Action: "assert", Revision: 1})
		require.NoError(t, err)
	}
	for _, tc := range []struct {
		text string
		want []string
	}{
		{`from:"Aster Sender"`, []string{"email.txt"}}, {`author:"Aster Sender"`, []string{"paper.pdf"}},
		{`to:"Cedar Copy"`, []string{"email.txt"}}, {`cc:"Birch Recipient"`, nil},
		{`bcc:"Dahlia Blind"`, []string{"email.txt"}}, {`between:("Aster Sender", "Birch Recipient")`, []string{"email.txt"}},
		{`between:("Aster Sender", "Elm Custodian")`, []string{"email.txt"}},
	} {
		t.Run(tc.text, func(t *testing.T) {
			q := storetest.SnapshotTestQuery(t, fmt.Sprintf(`{"syntax":"advanced","text":%q}`, tc.text))
			projection, err := s.MaterializeQuerySnapshot(ctx, querystore.SnapshotRequest{Query: q})
			require.NoError(t, err)
			var names []string
			for _, row := range projection.Rows {
				names = append(names, row.Name)
			}
			require.Equal(t, tc.want, names)
		})
	}
	structured := storetest.SnapshotTestQuery(t, fmt.Sprintf(`{"filters":{"people":[{"person_id":%q,"roles":["sender","organizer"]},{"person_id":%q,"roles":["recipient"]}]}}`, a.PersonID, b.PersonID))
	selected, err := s.MaterializeQuerySnapshot(ctx, querystore.SnapshotRequest{Query: structured})
	require.NoError(t, err)
	require.Len(t, selected.Rows, 1)
	require.Equal(t, "email.txt", selected.Rows[0].Name)
}

func checkRoleSearchMatchesAndPeopleFacet(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s := open(t)
	ctx := t.Context()
	version := storetest.SeedCurrentRoleSearchEvent(t, s, "message.txt", "b1", []document.DocumentEventActorV1{})
	person, err := s.CreatePerson(ctx, "Indigo Sender", "operator")
	require.NoError(t, err)
	for _, edge := range []struct{ id, role string }{{person.PersonID, "sender"}, {person.PersonID, "speaker"}} {
		_, err = s.AssertDocumentPerson(ctx, photostore.PersonDocumentAssertion{ContentVersionID: version.ID, PersonID: edge.id, Role: edge.role, Action: "assert", Revision: 1})
		require.NoError(t, err)
	}
	for _, role := range []string{"author", "last_saved_by", "custodian", "recipient", "copied", "organizer", "attendee", "participant", "blind_copy"} {
		_, err = s.AssertDocumentPerson(ctx, photostore.PersonDocumentAssertion{ContentVersionID: version.ID, PersonID: person.PersonID, Role: role, Action: "assert", Revision: 1})
		require.NoError(t, err)
	}
	photo := storetest.BrowsePhotoNode(t, s, "portrait.txt", storetest.FakeHash("fac1"), "text/plain")
	for _, role := range []string{"sender", "participant"} {
		_, err = s.AssertDocumentPerson(ctx, photostore.PersonDocumentAssertion{ContentVersionID: photo.CurrentVersionID, PersonID: person.PersonID, Role: role, Action: "assert", Revision: 1})
		require.NoError(t, err)
	}
	publishRoleFixtures(t, s)
	value := storetest.SnapshotTestQuery(t, `{"syntax":"advanced","text":"from:\"Indigo Sender\""}`)
	projection, err := s.MaterializeQuerySnapshot(ctx, querystore.SnapshotRequest{Query: value, Facets: []string{"person_role"}})
	require.NoError(t, err)
	require.Len(t, projection.Rows, 2)
	for _, row := range projection.Rows {
		switch row.Name {
		case "message.txt":
			require.Equal(t, []string{"organizer", "sender"}, row.MatchedRoles)
		case "portrait.txt":
			require.Equal(t, []string{"sender"}, row.MatchedRoles)
		default:
			t.Fatalf("unexpected row %q", row.Name)
		}
	}
	require.Len(t, projection.Facets, 1)
	require.True(t, projection.Facets[0].Available)
	require.Len(t, projection.Facets[0].Values, 1)
	require.Equal(t, person.PersonID, projection.Facets[0].Values[0].Key)
	require.ElementsMatch(t, []string{"author", "last_saved_by", "custodian", "sender", "recipient", "copied", "organizer", "attendee", "participant", "speaker"}, projection.Facets[0].Values[0].Roles)
	require.EqualValues(t, 2, projection.Facets[0].Values[0].Count)
}

func checkRoleSearchNegationWithPendingPeople(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s := open(t)
	ctx := t.Context()
	version := storetest.SeedCurrentRoleSearchEvent(t, s, "sender.txt", "a3", []document.DocumentEventActorV1{{
		Role: "sender", ActorKey: "email:sender@example.test", Address: "sender@example.test", DisplayName: "Sender Person", Claim: `"sender"`,
	}})
	input, err := s.PrepareDocumentPeopleInputs(ctx, version.ID)
	require.NoError(t, err)
	negative := storetest.SnapshotTestQuery(t, `{"syntax":"advanced","text":"NOT from:\"Sender Person\""}`)
	result, err := s.MaterializeQuerySnapshot(ctx, querystore.SnapshotRequest{Query: negative})
	require.NoError(t, err)
	require.Empty(t, result.Rows)
	orQuery := storetest.SnapshotTestQuery(t, `{"syntax":"advanced","text":"NOT from:\"Sender Person\" OR name:sender"}`)
	result, err = s.MaterializeQuerySnapshot(ctx, querystore.SnapshotRequest{Query: orQuery})
	require.NoError(t, err)
	require.Len(t, result.Rows, 1)
	_, err = s.CreateSavedQuery(ctx, "Pending role", "", querystore.SavedQueryKindQuery, []byte(`{"syntax":"advanced","text":"from:\"Sender Person\""}`))
	require.NoError(t, err)
	_, err = s.CreateSavedQuery(ctx, "Nested pending role", "", querystore.SavedQueryKindQuery, []byte(`{"syntax":"advanced","text":"saved:\"Pending role\""}`))
	require.NoError(t, err)
	result, err = s.MaterializeQuerySnapshot(ctx, querystore.SnapshotRequest{Query: storetest.SnapshotTestQuery(t, `{"syntax":"advanced","text":"NOT saved:\"Nested pending role\""}`)})
	require.NoError(t, err)
	require.Empty(t, result.Rows)
	_, err = s.CreateSavedQuery(ctx, "Collapsed sender", "", querystore.SavedQueryKindQuery, []byte(`{"syntax":"advanced","text":"from:\"Sender Person\"","filters":{"collapse_duplicates":true}}`))
	require.NoError(t, err)
	result, err = s.MaterializeQuerySnapshot(ctx, querystore.SnapshotRequest{Query: storetest.SnapshotTestQuery(t, `{"syntax":"advanced","text":"NOT saved:\"Collapsed sender\""}`)})
	require.NoError(t, err)
	require.Empty(t, result.Rows)
	person := input.Bindings[input.Actors[0].ActorKey][0]
	_, err = s.AssertDocumentPerson(ctx, photostore.PersonDocumentAssertion{ContentVersionID: version.ID, PersonID: person.PersonID, Role: "sender", Action: "assert", Revision: 1})
	require.NoError(t, err)
	result, err = s.MaterializeQuerySnapshot(ctx, querystore.SnapshotRequest{Query: storetest.SnapshotTestQuery(t, `{"syntax":"advanced","text":"from:\"Sender Person\""}`)})
	require.NoError(t, err)
	require.Len(t, result.Rows, 1)
	_, err = s.CreatePerson(ctx, "Absent Person", "operator")
	require.NoError(t, err)
	input, err = s.PrepareDocumentPeopleInputs(ctx, version.ID)
	require.NoError(t, err)
	_, err = s.PublishDocumentPeople(ctx, storetest.DocumentPeoplePublicationForInput(t, input))
	require.NoError(t, err)
	result, err = s.MaterializeQuerySnapshot(ctx, querystore.SnapshotRequest{Query: storetest.SnapshotTestQuery(t, `{"syntax":"advanced","text":"NOT from:\"Absent Person\""}`)})
	require.NoError(t, err)
	require.Len(t, result.Rows, 1)
}

func TestRoleSearchPeopleFacetIncomplete(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	version := storetest.SeedCurrentRoleSearchEvent(t, s, "pending.txt", "a5", []document.DocumentEventActorV1{})
	result, err := s.MaterializeQuerySnapshot(t.Context(), querystore.SnapshotRequest{Query: storetest.SnapshotTestQuery(t, `{}`), Facets: []string{"person_role"}})
	require.NoError(t, err)
	require.Len(t, result.Facets, 1)
	require.False(t, result.Facets[0].Available)
	require.Equal(t, "people_evidence_incomplete", result.Facets[0].Reason)
	require.Nil(t, result.Facets[0].Missing)
	person, err := s.CreatePerson(t.Context(), "Pending Person", "operator")
	require.NoError(t, err)
	query := storetest.SnapshotTestQuery(t, fmt.Sprintf(`{"filters":{"people":[{"person_id":%q,"roles":["author"]}]}}`, person.PersonID))
	selected, err := s.MaterializeQuerySnapshot(t.Context(), querystore.SnapshotRequest{Query: query, Facets: []string{"person_role"}})
	require.NoError(t, err)
	require.False(t, selected.Facets[0].Available)
	require.Len(t, selected.Facets[0].Values, 1)
	require.Equal(t, person.PersonID, selected.Facets[0].Values[0].Key)
	require.Equal(t, "Pending Person", selected.Facets[0].Values[0].Label)
	require.Equal(t, []string{person.PersonID}, selected.Facets[0].Values[0].SelectedPersonIDs)
	publishRoleFixtures(t, s)
	result, err = s.MaterializeQuerySnapshot(t.Context(), querystore.SnapshotRequest{Query: storetest.SnapshotTestQuery(t, `{}`), Facets: []string{"person_role"}})
	require.NoError(t, err)
	require.True(t, result.Facets[0].Available)
	_, err = s.DB.ExecContext(t.Context(), `UPDATE document_event_attempts SET state='failed' WHERE content_version_id=$1`, version.ID)
	require.NoError(t, err)
	result, err = s.MaterializeQuerySnapshot(t.Context(), querystore.SnapshotRequest{Query: storetest.SnapshotTestQuery(t, `{}`), Facets: []string{"person_role"}})
	require.NoError(t, err)
	require.False(t, result.Facets[0].Available)
	require.Equal(t, "people_evidence_incomplete", result.Facets[0].Reason)
}

func TestRoleSearchPeopleFacetRetainsExpressionAndPersonFilter(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()

	first := storetest.SeedCurrentRoleSearchEvent(t, s, "keep-one.txt", "f101", []document.DocumentEventActorV1{})
	second := storetest.SeedCurrentRoleSearchEvent(t, s, "keep-two.txt", "f102", []document.DocumentEventActorV1{})
	third := storetest.SeedCurrentRoleSearchEvent(t, s, "outside.txt", "f103", []document.DocumentEventActorV1{})
	fourth := storetest.SeedCurrentRoleSearchEvent(t, s, "keep-three.txt", "f104", []document.DocumentEventActorV1{})
	anchor, err := s.CreatePerson(ctx, "Facet Anchor", "operator")
	require.NoError(t, err)
	selected, err := s.CreatePerson(ctx, "Facet Selected", "operator")
	require.NoError(t, err)
	other, err := s.CreatePerson(ctx, "Facet Other", "operator")
	require.NoError(t, err)
	for _, edge := range []struct{ version, person, role string }{
		{first.ID, anchor.PersonID, "sender"}, {first.ID, other.PersonID, "recipient"},
		{second.ID, selected.PersonID, "author"}, {third.ID, anchor.PersonID, "sender"},
		{fourth.ID, anchor.PersonID, "sender"}, {fourth.ID, other.PersonID, "recipient"},
	} {
		_, err = s.AssertDocumentPerson(ctx, photostore.PersonDocumentAssertion{ContentVersionID: edge.version, PersonID: edge.person, Role: edge.role, Action: "assert", Revision: 1})
		require.NoError(t, err)
	}
	publishRoleFixtures(t, s)
	value := storetest.SnapshotTestQuery(t, fmt.Sprintf(`{"syntax":"advanced","text":"name:keep AND NOT path:/outside.txt","filters":{"person_ids":[%q],"people":[{"person_id":%q,"roles":["author"]}]}}`, anchor.PersonID, selected.PersonID))
	projection, err := s.MaterializeQuerySnapshot(ctx, querystore.SnapshotRequest{Query: value, Facets: []string{"person_role"}})
	require.NoError(t, err)
	require.Empty(t, projection.Rows)
	facet := storetest.FacetByDimension(t, projection, "person_role")
	require.EqualValues(t, 2, *facet.Total)
	require.EqualValues(t, 2, storetest.FacetCounts(facet)[anchor.PersonID])
	require.EqualValues(t, 2, storetest.FacetCounts(facet)[other.PersonID])
	for _, value := range facet.Values {
		if value.Key == selected.PersonID {
			require.True(t, value.Selected)
			require.Zero(t, value.Count)
			require.Equal(t, []string{"author"}, value.Roles)
			return
		}
	}
	t.Fatal("selected person missing from facet")
}

func TestRoleSearchBetweenCurrentVersionAndMergedPeople(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	old := storetest.SeedCurrentRoleSearchEvent(t, s, "versions.txt", "e1", nil)
	a, err := s.CreatePerson(ctx, "First Person", "operator")
	require.NoError(t, err)
	b, err := s.CreatePerson(ctx, "Second Person", "operator")
	require.NoError(t, err)
	_, err = s.AssertDocumentPerson(ctx, photostore.PersonDocumentAssertion{ContentVersionID: old.ID, PersonID: a.PersonID, Role: "sender", Action: "assert", Revision: 1})
	require.NoError(t, err)
	node, err := s.NodeByID(ctx, old.NodeID)
	require.NoError(t, err)
	_, current, err := s.ReplaceContent(ctx, node.ID, node.Revision, storetest.FakeHash("e2"), 20, "text/plain")
	require.NoError(t, err)
	_, err = s.AssertDocumentPerson(ctx, photostore.PersonDocumentAssertion{ContentVersionID: current.ID, PersonID: b.PersonID, Role: "recipient", Action: "assert", Revision: 1})
	require.NoError(t, err)
	value := storetest.SnapshotTestQuery(t, `{"syntax":"advanced","text":"between:(\"First Person\", \"Second Person\")"}`)
	result, err := s.MaterializeQuerySnapshot(ctx, querystore.SnapshotRequest{Query: value})
	require.NoError(t, err)
	require.Empty(t, result.Rows)
	_, err = s.MergePersons(ctx, a.PersonID, b.PersonID, "11111111-1111-4111-8111-111111111111", a.Revision, b.Revision)
	require.NoError(t, err)
	value = storetest.SnapshotTestQuery(t, fmt.Sprintf(`{"syntax":"advanced","text":"between:(%s,%s)"}`, a.PersonID, b.PersonID))
	_, err = s.MaterializeQuerySnapshot(ctx, querystore.SnapshotRequest{Query: value})
	require.ErrorContains(t, err, "between: needs two different people")
}

func TestPublishedBccActorQueryPrivacy(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	version := storetest.SeedCurrentRoleSearchEvent(t, s, "bcc.txt", "f1", []document.DocumentEventActorV1{{
		Role: "blind_copy", ActorKey: "email:bcc@example.test", Address: "bcc@example.test", DisplayName: "Bcc Person", Claim: `"recipient"`,
	}})
	input, err := s.PrepareDocumentPeopleInputs(ctx, version.ID)
	require.NoError(t, err)
	publication := storetest.DocumentPeoplePublicationForInput(t, input)
	publication.People.Edges[0].Sensitive = true // The processing resolver marks every blind-copy edge sensitive.
	_, err = s.PublishDocumentPeople(ctx, publication)
	require.NoError(t, err)
	id := publication.People.Edges[0].PersonID
	for _, operand := range []string{"person", "to", "bcc"} {
		value := storetest.SnapshotTestQuery(t, fmt.Sprintf(`{"syntax":"advanced","text":%q}`, operand+`:"Bcc Person"`))
		result, err := s.MaterializeQuerySnapshot(ctx, querystore.SnapshotRequest{Query: value})
		require.NoError(t, err)
		require.Len(t, result.Rows, 1)
		if operand != "person" {
			require.Equal(t, []string{"blind_copy"}, result.Rows[0].MatchedRoles)
		}
		safe, err := s.MaterializeQuerySnapshot(querystore.WithSafeRoleSearch(ctx), querystore.SnapshotRequest{Query: value})
		if operand == "bcc" {
			require.ErrorContains(t, err, "bcc searches are unavailable here")
		} else {
			require.NoError(t, err)
			if operand == "person" {
				require.Len(t, safe.Rows, 1)
			} else {
				require.Empty(t, safe.Rows)
			}
		}
	}

	sensitive := storetest.SeedCurrentRoleSearchEvent(t, s, "sensitive-author.txt", "f3", []document.DocumentEventActorV1{{
		Role: "author", ActorKey: "email:sensitive@example.test", Address: "sensitive@example.test", DisplayName: "Sensitive Author", Claim: "Sensitive Author", Sensitive: true,
	}})
	input, err = s.PrepareDocumentPeopleInputs(ctx, sensitive.ID)
	require.NoError(t, err)
	publication = storetest.DocumentPeoplePublicationForInput(t, input)
	publication.People.Edges[0].Sensitive = true
	_, err = s.PublishDocumentPeople(ctx, publication)
	require.NoError(t, err)
	sensitiveQuery := storetest.SnapshotTestQuery(t, `{"syntax":"advanced","text":"author:\"Sensitive Author\""}`)
	fullResult, err := s.MaterializeQuerySnapshot(ctx, querystore.SnapshotRequest{Query: sensitiveQuery})
	require.NoError(t, err)
	require.Len(t, fullResult.Rows, 1)
	safeResult, err := s.MaterializeQuerySnapshot(querystore.WithSafeRoleSearch(ctx), querystore.SnapshotRequest{Query: sensitiveQuery})
	require.NoError(t, err)
	require.Empty(t, safeResult.Rows)

	forbidden := storetest.SnapshotTestQuery(t, fmt.Sprintf(`{"filters":{"people":[{"person_id":%q,"roles":["blind_copy"]}]}}`, id))
	_, err = s.MaterializeQuerySnapshot(querystore.WithSafeRoleSearch(ctx), querystore.SnapshotRequest{Query: forbidden})
	require.ErrorContains(t, err, "Bcc searches are unavailable here.")
	_, err = s.CreateSavedQuery(ctx, "Forbidden role", "", querystore.SavedQueryKindQuery, fmt.Appendf(nil, `{"filters":{"people":[{"person_id":%q,"roles":["blind_copy"]}]}}`, id))
	require.NoError(t, err)
	saved := storetest.SnapshotTestQuery(t, `{"syntax":"advanced","text":"saved:\"Forbidden role\""}`)
	_, err = s.MaterializeQuerySnapshot(querystore.WithSafeRoleSearch(ctx), querystore.SnapshotRequest{Query: saved})
	require.ErrorContains(t, err, "Bcc searches are unavailable here.")
	other := storetest.SeedCurrentRoleSearchEvent(t, s, "visible.txt", "f4", []document.DocumentEventActorV1{})
	visible, err := s.CreatePerson(ctx, "Visible Person", "operator")
	require.NoError(t, err)
	for _, edge := range []struct{ version, role string }{{version.ID, "blind_copy"}, {other.ID, "sender"}} {
		_, err = s.AssertDocumentPerson(ctx, photostore.PersonDocumentAssertion{ContentVersionID: edge.version, PersonID: visible.PersonID, Role: edge.role, Action: "assert", Revision: 1})
		require.NoError(t, err)
	}
	publishRoleFixtures(t, s)
	value := storetest.SnapshotTestQuery(t, fmt.Sprintf(`{"syntax":"advanced","text":"name:bcc","filters":{"people":[{"person_id":%q,"roles":["blind_copy"]},{"person_id":%q,"roles":["blind_copy"]}]}}`, visible.PersonID, id))
	result, err := s.MaterializeQuerySnapshot(ctx, querystore.SnapshotRequest{Query: value, Facets: []string{"person_role"}})
	require.NoError(t, err)
	require.Len(t, result.Facets, 1)
	facet := result.Facets[0]
	require.True(t, facet.Available)
	require.EqualValues(t, 1, *facet.Total)
	require.EqualValues(t, 1, *facet.Missing)
	require.Zero(t, *facet.Other)
	require.Len(t, facet.Values, 1)
	require.Equal(t, visible.PersonID, facet.Values[0].Key)
	require.Equal(t, "Visible Person", facet.Values[0].Label)
	require.True(t, facet.Values[0].Selected)
	require.Zero(t, facet.Values[0].Count)
	require.Empty(t, facet.Values[0].Roles)
	_, err = s.AssertDocumentPerson(ctx, photostore.PersonDocumentAssertion{ContentVersionID: version.ID, PersonID: visible.PersonID, Role: "sender", Action: "assert", Revision: 1})
	require.NoError(t, err)
	publishRoleFixtures(t, s)
	betweenValue := storetest.SnapshotTestQuery(t, `{"syntax":"advanced","text":"between:(\"Bcc Person\", \"Visible Person\")"}`)
	betweenResult, err := s.MaterializeQuerySnapshot(ctx, querystore.SnapshotRequest{Query: betweenValue})
	require.NoError(t, err)
	require.Len(t, betweenResult.Rows, 1)
	betweenResult, err = s.MaterializeQuerySnapshot(querystore.WithSafeRoleSearch(ctx), querystore.SnapshotRequest{Query: betweenValue})
	require.NoError(t, err)
	require.Empty(t, betweenResult.Rows)
}

func checkRoleSearchSavedRunPreservesMergedDefinitionReceipt(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s := open(t)
	ctx := t.Context()
	version := storetest.SeedCurrentRoleSearchEvent(t, s, "saved-merged.txt", "f2", []document.DocumentEventActorV1{})
	absent := storetest.SeedCurrentRoleSearchEvent(t, s, "missing-role.txt", "f6", []document.DocumentEventActorV1{})
	survivor, err := s.CreatePerson(ctx, "Saved Survivor", "operator")
	require.NoError(t, err)
	retired, err := s.CreatePerson(ctx, "Saved Retired", "operator")
	require.NoError(t, err)
	_, err = s.AssertDocumentPerson(ctx, photostore.PersonDocumentAssertion{ContentVersionID: version.ID, PersonID: retired.PersonID, Role: "speaker", Action: "assert", Revision: 1})
	require.NoError(t, err)
	_, err = s.AssertDocumentPerson(ctx, photostore.PersonDocumentAssertion{ContentVersionID: version.ID, PersonID: retired.PersonID, Role: "author", Action: "assert", Revision: 1})
	require.NoError(t, err)
	payload := fmt.Appendf(nil, `{"filters":{"people":[{"person_id":%q,"roles":["speaker"]},{"person_id":%q,"roles":["author","sender"]},{"person_id":%q,"roles":["speaker"]}]}}`, retired.PersonID, retired.PersonID, survivor.PersonID)
	definition, err := s.CreateSavedQuery(ctx, "Merged person", "", querystore.SavedQueryKindQuery, payload)
	require.NoError(t, err)
	_, err = s.MergePersons(ctx, survivor.PersonID, retired.PersonID, "11111111-1111-4111-8111-111111111111", survivor.Revision, retired.Revision)
	require.NoError(t, err)
	_, err = s.AssertDocumentPerson(ctx, photostore.PersonDocumentAssertion{ContentVersionID: absent.ID, PersonID: survivor.PersonID, Role: "speaker", Action: "assert", Revision: 1})
	require.NoError(t, err)
	_, err = s.CreateSavedQuery(ctx, "Nested merged person", "", querystore.SavedQueryKindQuery, []byte(`{"syntax":"advanced","text":"saved:\"Merged person\""}`))
	require.NoError(t, err)
	negative := storetest.SnapshotTestQuery(t, `{"syntax":"advanced","text":"NOT saved:\"Nested merged person\""}`)
	pending, err := s.MaterializeQuerySnapshot(ctx, querystore.SnapshotRequest{Query: negative})
	require.NoError(t, err)
	require.Empty(t, pending.Rows)

	publishRoleFixtures(t, s)
	confirmed, err := s.MaterializeQuerySnapshot(ctx, querystore.SnapshotRequest{Query: negative})
	require.NoError(t, err)
	require.Len(t, confirmed.Rows, 1)
	require.Equal(t, absent.ID, confirmed.Rows[0].ContentVersionID)

	value := storetest.SnapshotTestQuery(t, string(payload))
	result, err := s.MaterializeQuerySnapshot(ctx, querystore.SnapshotRequest{Query: value, Facets: []string{"person_role"}})
	require.NoError(t, err)
	require.Len(t, result.Rows, 1)
	require.Equal(t, version.ID, result.Rows[0].ContentVersionID)
	require.Equal(t, value.Filters.People, result.Query.Filters.People)
	require.Equal(t, []string{"author", "speaker"}, result.Rows[0].MatchedRoles)
	require.Equal(t, survivor.PersonID, result.Facets[0].Values[0].Key)
	require.True(t, result.Facets[0].Values[0].Selected)
	wantIDs := []string{retired.PersonID, survivor.PersonID}
	slices.Sort(wantIDs)
	require.Equal(t, wantIDs, result.Facets[0].Values[0].SelectedPersonIDs)
	service := querystore.NewQuerySnapshotServiceWith(s.Query, querystore.QuerySnapshotServiceOptions{})
	t.Cleanup(func() { require.NoError(t, service.Close()) })
	run, page, err := service.RunSaved(ctx, "owner", definition.ID, definition.Revision, querystore.SnapshotRequest{Facets: []string{"person_role"}}, nil)
	require.NoError(t, err)
	require.Len(t, page.Rows, 1)
	require.Equal(t, version.ID, page.Rows[0].ContentVersionID)
	require.Equal(t, definition.Fingerprint, run.QueryFingerprint)
	fingerprint, err := query.Fingerprint(page.Query)
	require.NoError(t, err)
	require.Equal(t, fingerprint, page.QueryFingerprint)
	require.Equal(t, value.Filters.People, page.Query.Filters.People)
}

func TestRoleSearchSupports64PeopleFilters(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	version := storetest.SeedCurrentRoleSearchEvent(t, s, "capacity.txt", "ab3", nil)
	collection, err := s.BeginIngest(ctx, "cli", "Capacity collection")
	require.NoError(t, err)
	storetest.AddCollectionMembership(t, s, collection, version.NodeID, "/capacity.txt", nil)
	label := "Capacity collection"
	_, err = s.SetCollectionLabel(ctx, collection.ID(), 1, &label)
	require.NoError(t, err)
	_, err = s.CreateSavedQuery(ctx, "Capacity saved", "", querystore.SavedQueryKindQuery, []byte(`{"syntax":"advanced","text":"collection:\"Capacity collection\""}`))
	require.NoError(t, err)
	roles := `["author","last_saved_by","custodian","sender","recipient","copied","organizer","attendee","participant","speaker","depicted"]`
	entries := make([]string, 64)
	for i := range entries {
		person, err := s.CreatePerson(ctx, fmt.Sprintf("Capacity Person %02d", i), "operator")
		require.NoError(t, err)
		_, err = s.AssertDocumentPerson(ctx, photostore.PersonDocumentAssertion{ContentVersionID: version.ID, PersonID: person.PersonID, Role: "speaker", Action: "assert", Revision: 1})
		require.NoError(t, err)
		entries[i] = fmt.Sprintf(`{"person_id":%q,"roles":%s}`, person.PersonID, roles)
	}
	value := storetest.SnapshotTestQuery(t, `{"syntax":"advanced","text":"saved:\"Capacity saved\"","filters":{"people":[`+strings.Join(entries, ",")+`]}}`)
	result, err := s.MaterializeQuerySnapshot(ctx, querystore.SnapshotRequest{Query: value})
	require.NoError(t, err)
	require.Len(t, result.Rows, 1)
	require.Equal(t, []string{"speaker"}, result.Rows[0].MatchedRoles)
}

// The facet member budget bounds counts for one document with many people.
func TestRoleSearchPeopleFacetMembershipBudget(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	version := storetest.SeedCurrentRoleSearchEvent(t, s, "budget.txt", "aabb", []document.DocumentEventActorV1{})
	first, err := s.CreatePerson(ctx, "Budget First", "operator")
	require.NoError(t, err)
	second, err := s.CreatePerson(ctx, "Budget Second", "operator")
	require.NoError(t, err)
	for _, role := range []string{"author", "sender"} {
		_, err = s.AssertDocumentPerson(ctx, photostore.PersonDocumentAssertion{ContentVersionID: version.ID, PersonID: first.PersonID, Role: role, Action: "assert", Revision: 1})
		require.NoError(t, err)
	}
	publishRoleFixtures(t, s)
	request := querystore.SnapshotRequest{Query: storetest.SnapshotTestQuery(t, `{}`), Facets: []string{"person_role"}}
	one, err := s.BuildQuerySnapshot(ctx, request, querystore.SnapshotMaterializeOptions{FacetMemberLimit: 1})
	require.NoError(t, err)
	require.True(t, one.Facets[0].Available)
	_, err = s.AssertDocumentPerson(ctx, photostore.PersonDocumentAssertion{ContentVersionID: version.ID, PersonID: second.PersonID, Role: "recipient", Action: "assert", Revision: 1})
	require.NoError(t, err)
	publishRoleFixtures(t, s)
	request.Query = storetest.SnapshotTestQuery(t, fmt.Sprintf(`{"filters":{"people":[{"person_id":%q,"roles":["author"]}]}}`, first.PersonID))
	limited, err := s.BuildQuerySnapshot(ctx, request, querystore.SnapshotMaterializeOptions{FacetMemberLimit: 1})
	require.NoError(t, err)
	require.False(t, limited.Facets[0].Available)
	require.Equal(t, "member_budget_exceeded", limited.Facets[0].Reason)
	require.Len(t, limited.Facets[0].Values, 1)
	require.Equal(t, first.PersonID, limited.Facets[0].Values[0].Key)
	require.Equal(t, "Budget First", limited.Facets[0].Values[0].Label)
	require.Equal(t, []string{first.PersonID}, limited.Facets[0].Values[0].SelectedPersonIDs)
	exact, err := s.BuildQuerySnapshot(ctx, request, querystore.SnapshotMaterializeOptions{FacetMemberLimit: 2})
	require.NoError(t, err)
	require.True(t, exact.Facets[0].Available)
	require.EqualValues(t, 1, *exact.Facets[0].Total)
	require.Len(t, exact.Facets[0].Values, 2)
}

func TestRoleSearchChipsShowHeldRoles(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	first := storetest.SeedCurrentRoleSearchEvent(t, s, "branch-one.txt", "ccdd", []document.DocumentEventActorV1{})
	second := storetest.SeedCurrentRoleSearchEvent(t, s, "branch-two.txt", "ccdd", []document.DocumentEventActorV1{})
	a, err := s.CreatePerson(ctx, "Branch Alpha", "operator")
	require.NoError(t, err)
	b, err := s.CreatePerson(ctx, "Branch Beta", "operator")
	require.NoError(t, err)
	for _, edge := range []struct{ version, person, role string }{{first.ID, a.PersonID, "sender"}, {first.ID, b.PersonID, "recipient"}, {second.ID, b.PersonID, "recipient"}} {
		_, err = s.AssertDocumentPerson(ctx, photostore.PersonDocumentAssertion{ContentVersionID: edge.version, PersonID: edge.person, Role: edge.role, Action: "assert", Revision: 1})
		require.NoError(t, err)
	}
	_, err = s.CreateSavedQuery(ctx, "Branch saved", "", querystore.SavedQueryKindQuery, []byte(`{"syntax":"advanced","text":"from:\"Branch Alpha\""}`))
	require.NoError(t, err)
	_, err = s.CreateSavedQuery(ctx, "Branch outer", "", querystore.SavedQueryKindQuery, []byte(`{"syntax":"advanced","text":"saved:\"Branch saved\""}`))
	require.NoError(t, err)
	publishRoleFixtures(t, s)
	for _, tc := range []struct {
		text  string
		roles []string
	}{
		{`from:"Branch Alpha" OR to:"Branch Beta"`, []string{"sender", "recipient"}},
		{`(from:"Branch Alpha" AND name:missing) OR name:branch-two`, nil},
		{`saved:"Branch outer"`, []string{"sender"}},
		{`(saved:"Branch outer" AND name:missing) OR name:branch-one`, []string{"sender"}},
		{`NOT NOT from:"Branch Alpha"`, []string{"sender"}},
		{`NOT (NOT from:"Branch Alpha" OR to:"Branch Beta") OR name:branch-two`, nil},
		{`NOT NOT saved:"Branch saved" OR to:"Branch Beta"`, []string{"sender", "recipient"}},
		{`between:("Branch Alpha", "Branch Beta")`, []string{"sender", "recipient"}},
	} {
		t.Run(tc.text, func(t *testing.T) {
			value := storetest.SnapshotTestQuery(t, fmt.Sprintf(`{"syntax":"advanced","text":%q,"filters":{"collapse_duplicates":true}}`, tc.text))
			result, err := s.MaterializeQuerySnapshot(ctx, querystore.SnapshotRequest{Query: value})
			require.NoError(t, err)
			require.Len(t, result.Rows, 1)
			require.ElementsMatch(t, tc.roles, result.Rows[0].MatchedRoles)
		})
	}
}

func TestRoleSearchHiddenPersonScope(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	hidden := storetest.BrowsePhotoNode(t, s, "saved-hidden.jpg", storetest.FakeHash("saved-hidden"), "image/jpeg")
	person, err := s.CreatePerson(ctx, "Hidden Depicted", "operator")
	require.NoError(t, err)
	_, err = s.AssertDocumentPerson(ctx, photostore.PersonDocumentAssertion{ContentVersionID: hidden.CurrentVersionID, PersonID: person.PersonID, Role: "depicted", Action: "assert", Revision: 1})
	require.NoError(t, err)
	public := storetest.BrowsePhotoNode(t, s, "open.txt", storetest.FakeHash("open"), "text/plain")
	visible, err := s.CreatePerson(ctx, "Visible Sender", "operator")
	require.NoError(t, err)
	_, err = s.AssertDocumentPerson(ctx, photostore.PersonDocumentAssertion{ContentVersionID: public.CurrentVersionID, PersonID: visible.PersonID, Role: "sender", Action: "assert", Revision: 1})
	require.NoError(t, err)
	asset, err := s.PhotoAssetForNode(ctx, hidden.ID)
	require.NoError(t, err)
	require.NoError(t, s.SetupPhotoHidden(ctx, "synthetic-passcode"))
	_, err = s.SetPhotoAssetHidden(ctx, asset.ID, asset.Revision, true)
	require.NoError(t, err)
	publishRoleFixtures(t, s)
	structured, err := s.CreateSavedQuery(ctx, "Hidden structured", "", querystore.SavedQueryKindQuery, fmt.Appendf(nil, `{"filters":{"people":[{"person_id":%q,"roles":["depicted"]}]}}`, person.PersonID))
	require.NoError(t, err)
	nested, err := s.CreateSavedQuery(ctx, "Hidden nested", "", querystore.SavedQueryKindQuery, []byte(`{"syntax":"advanced","text":"saved:\"Hidden structured\""}`))
	require.NoError(t, err)
	service := querystore.NewQuerySnapshotServiceWith(s.Query, querystore.QuerySnapshotServiceOptions{})
	t.Cleanup(func() { require.NoError(t, service.Close()) })
	safe := querystore.WithSafeRoleSearch(ctx)
	value := storetest.SnapshotTestQuery(t, `{"syntax":"advanced","text":"from:\"Visible Sender\""}`)
	projection, err := s.MaterializeQuerySnapshot(safe, querystore.SnapshotRequest{Query: value, Facets: []string{"person_role"}})
	require.NoError(t, err)
	require.Len(t, projection.Rows, 1)
	require.Equal(t, public.ID, projection.Rows[0].NodeID)
	projection, err = s.MaterializeQuerySnapshot(safe, querystore.SnapshotRequest{Query: storetest.SnapshotTestQuery(t, `{}`), Facets: []string{"person_role"}})
	require.NoError(t, err)
	require.True(t, projection.Facets[0].Available)
	var facetPeople []string
	for _, facet := range projection.Facets[0].Values {
		facetPeople = append(facetPeople, facet.Key)
	}
	require.Contains(t, facetPeople, visible.PersonID)
	require.NotContains(t, facetPeople, person.PersonID)
	for _, saved := range []querystore.SavedQuery{structured, nested} {
		_, page, err := service.RunSaved(safe, "owner", saved.ID, saved.Revision, querystore.SnapshotRequest{}, nil)
		require.NoError(t, err)
		require.Empty(t, page.Rows)
		_, page, err = service.RunSaved(ctx, "owner", saved.ID, saved.Revision, querystore.SnapshotRequest{}, nil)
		require.NoError(t, err)
		require.Len(t, page.Rows, 1)
	}
}

func publishRoleFixtures(t *testing.T, s *store.Store) {
	t.Helper()
	ctx := t.Context()
	require.NoError(t, s.EnsureDocumentEventRecipe(ctx, querystore.DocumentEventsDeriverFingerprint))
	targets, err := s.MissingDocumentEventTargetsAfter(ctx, querystore.DocumentEventsDeriverFingerprint, "", 1000)
	require.NoError(t, err)
	for _, target := range targets {
		record := storetest.DocumentEventRecord(t, s.VaultID(), target.ContentVersionID, "aa")
		record.DocumentKind = querystore.DocumentEventKindForMIMEType(target.MIMEType)
		record.Events[0].Actors = nil
		raw, _, err := document.MarshalDocumentEventsV1(record)
		require.NoError(t, err)
		_, err = s.PublishDocumentEvents(ctx, target, querystore.DocumentEventsDeriverFingerprint, storetest.RequireDocumentEventInputsSHA256(t, s, target), raw)
		require.NoError(t, err)
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT version_id FROM content_versions`)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	var ids []string
	for rows.Next() {
		var id string
		require.NoError(t, rows.Scan(&id))
		ids = append(ids, id)
	}
	require.NoError(t, rows.Err())
	require.NoError(t, rows.Close())
	for _, id := range ids {
		input, err := s.PrepareDocumentPeopleInputs(ctx, id)
		require.NoError(t, err)
		if len(input.Actors) != 0 {
			require.Len(t, input.Actors, 1)
			publication := storetest.DocumentPeoplePublicationForInput(t, input)
			publication.People.Edges[0].Sensitive = input.Actors[0].Sensitive || input.Actors[0].Role == "blind_copy"
			_, err = s.PublishDocumentPeople(ctx, publication)
			require.NoError(t, err)
			continue
		}
		raw, err := canonical.Marshal(input)
		require.NoError(t, err)
		_, err = s.PublishDocumentPeople(ctx, peoplestore.DocumentPeoplePublication{People: document.DocumentPeopleV1{ContractVersion: document.PersonContractV1, ContentVersionID: id, EventGenerationID: input.EventGenerationID, Edges: []document.DocumentPersonEdgeV1{}}, InputsSHA256: storetest.FakeSHA256(raw), ResolverFingerprint: document.PersonResolverFingerprint(), NodeID: input.NodeID, NodeRevision: input.NodeRevision, BindingEpoch: input.BindingEpoch, AssertionRevisions: input.AssertionRevisions})
		require.NoError(t, err)
	}
}

func TestRoleSearchMentionsRequireDocumentContent(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	person, err := s.CreatePerson(ctx, "Linden Vale", "operator")
	require.NoError(t, err)
	_, _ = storetest.AddTestPersonIdentity(t, s, person, "name_alias", "Willow Finch", "willow-finch")
	for i, name := range []string{"Linden Vale.txt", "Willow Finch.txt"} {
		node, err := s.CreateFile(ctx, s.RootID(), name, storetest.TestSHA256([]byte(fmt.Sprintf("mention-name-%d", i))), 20, "text/plain")
		require.NoError(t, err)
		storetest.SeedCompiledLegacyText(t, s, node, "unrelated indexed body")
	}
	body, err := s.CreateFile(ctx, s.RootID(), "neutral.txt", storetest.FakeHash("ce03"), 20, "text/plain")
	require.NoError(t, err)
	storetest.SeedCompiledLegacyText(t, s, body, "A note for Willow Finch")
	value := storetest.SnapshotTestQuery(t, `{"syntax":"advanced","text":"mentions:\"Linden Vale\""}`)
	result, err := s.MaterializeQuerySnapshot(ctx, querystore.SnapshotRequest{Query: value})
	require.NoError(t, err)
	require.Len(t, result.Rows, 1)
	require.Equal(t, "neutral.txt", result.Rows[0].Name)
	require.Equal(t, []string{"mentioned"}, result.Rows[0].MatchedRoles)
	value = storetest.SnapshotTestQuery(t, `{"syntax":"advanced","text":"mentions:\"Linden Vale\" OR name:Vale"}`)
	result, err = s.MaterializeQuerySnapshot(ctx, querystore.SnapshotRequest{Query: value})
	require.NoError(t, err)
	require.Len(t, result.Rows, 2)
	for _, row := range result.Rows {
		if row.Name == "Linden Vale.txt" {
			require.Empty(t, row.MatchedRoles)
		} else {
			require.Equal(t, []string{"mentioned"}, row.MatchedRoles)
		}
	}
	person, err = s.CreatePerson(ctx, "Null\x00Name", "operator")
	require.NoError(t, err)
	_, _ = storetest.AddTestPersonIdentity(t, s, person, "name_alias", "Searchable Alias", "searchable-alias")
	file, err := s.CreateFile(ctx, s.RootID(), "alias.txt", storetest.FakeHash("ce06"), 12, "text/plain")
	require.NoError(t, err)
	storetest.SeedCompiledLegacyText(t, s, file, "Searchable Alias")
	file, err = s.CreateFile(ctx, s.RootID(), "fabricated.txt", storetest.FakeHash("ce07"), 12, "text/plain")
	require.NoError(t, err)
	storetest.SeedCompiledLegacyText(t, s, file, "Null Name")
	value = storetest.SnapshotTestQuery(t, fmt.Sprintf(`{"syntax":"advanced","text":"mentions:%s"}`, person.PersonID))
	result, err = s.MaterializeQuerySnapshot(ctx, querystore.SnapshotRequest{Query: value})
	require.NoError(t, err)
	require.Len(t, result.Rows, 1)
	require.Equal(t, "alias.txt", result.Rows[0].Name)
	person, err = s.CreatePerson(ctx, "Only\x00Null", "operator")
	require.NoError(t, err)
	value = storetest.SnapshotTestQuery(t, fmt.Sprintf(`{"syntax":"advanced","text":"mentions:%s"}`, person.PersonID))
	result, err = s.MaterializeQuerySnapshot(ctx, querystore.SnapshotRequest{Query: value})
	require.NoError(t, err)
	require.Empty(t, result.Rows)
	survivor, err := s.CreatePerson(ctx, "Merge Survivor", "operator")
	require.NoError(t, err)
	retired, err := s.CreatePerson(ctx, "Merge Retired", "operator")
	require.NoError(t, err)
	survivor, _ = storetest.AddTestPersonIdentity(t, s, survivor, "name_alias", "Survivor Alias", "survivor-alias")
	_, err = s.MergePersons(ctx, survivor.PersonID, retired.PersonID, "11111111-1111-4111-8111-111111111111", survivor.Revision, retired.Revision)
	require.NoError(t, err)
	for i, text := range []string{"Merge Retired", "Survivor Alias"} {
		file, err = s.CreateFile(ctx, s.RootID(), fmt.Sprintf("merged-%d.txt", i), storetest.FakeHash(fmt.Sprintf("ce1%d", i)), 12, "text/plain")
		require.NoError(t, err)
		storetest.SeedCompiledLegacyText(t, s, file, text)
	}
	value = storetest.SnapshotTestQuery(t, fmt.Sprintf(`{"syntax":"advanced","text":"mentions:%s"}`, retired.PersonID))
	result, err = s.MaterializeQuerySnapshot(ctx, querystore.SnapshotRequest{Query: value})
	require.NoError(t, err)
	require.Len(t, result.Rows, 2)
	require.ElementsMatch(t, []string{"merged-0.txt", "merged-1.txt"}, []string{result.Rows[0].Name, result.Rows[1].Name})
	person, err = s.CreatePerson(ctx, "Ｊory Pellham", "operator")
	require.NoError(t, err)
	person, _ = storetest.AddTestPersonIdentity(t, s, person, "name_alias", `A "OR" *`, "quoted-alias")
	_, err = s.AddPersonIdentity(ctx, person.PersonID, person.Revision, peoplestore.PersonIdentity{
		Kind: "name_alias", ValueDisplay: "Derived Alias", Origin: "derived",
		EvidenceKind: "source_metadata", EvidenceID: "derived-alias", Confidence: "name_candidate",
	})
	require.NoError(t, err)
	person, _, err = s.PersonByID(ctx, person.PersonID)
	require.NoError(t, err)
	for i := range 198 {
		name := fmt.Sprintf("Alias %02d", i)
		if i == 196 {
			name = "Jory Pellham"
		}
		person, _ = storetest.AddTestPersonIdentity(t, s, person, "name_alias", name, fmt.Sprintf("alias-%02d", i))
	}
	quoted, err := s.CreateFile(ctx, s.RootID(), "quoted.txt", storetest.FakeHash("ca01"), 20, "text/plain")
	require.NoError(t, err)
	storetest.SeedCompiledLegacyText(t, s, quoted, `A "OR" *`)
	last, err := s.CreateFile(ctx, s.RootID(), "last.txt", storetest.FakeHash("ca02"), 20, "text/plain")
	require.NoError(t, err)
	storetest.SeedCompiledLegacyText(t, s, last, "Alias 197")
	derived, err := s.CreateFile(ctx, s.RootID(), "derived.txt", storetest.FakeHash("ca03"), 20, "text/plain")
	require.NoError(t, err)
	storetest.SeedCompiledLegacyText(t, s, derived, "Derived Alias")
	ascii, err := s.CreateFile(ctx, s.RootID(), "ascii.txt", storetest.FakeHash("ca04"), 20, "text/plain")
	require.NoError(t, err)
	storetest.SeedCompiledLegacyText(t, s, ascii, "Jory Pellham")
	compiled, err := s.CompileQuery(ctx, storetest.CompilerQuery(t, `mentions:"Ｊory Pellham"`))
	require.NoError(t, err)
	require.ElementsMatch(t, []int64{quoted.ID, last.ID, derived.ID, ascii.ID}, storetest.CompiledFixtureIDs(t, s.DB, compiled, ""))
}

func checkRoleSearchMentionsSelectedRendition(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s := open(t)
	versions := storetest.SeedRenditionCatalogVersions(t, s)
	ctx := t.Context()
	person, err := s.CreatePerson(ctx, "Linden Vale", "operator")
	require.NoError(t, err)
	_, _ = storetest.AddTestPersonIdentity(t, s, person, "name_alias", "Willow Finch", "willow-finch")
	profile := storetest.CatalogProcessingProfile(t, false)
	build := storetest.LexicalSearchBuild(s, profile, storetest.CatalogBuildID, "A note for Willow Finch")
	require.NoError(t, s.StageRenditionBuild(ctx, build))
	generation, err := s.StageLexicalGeneration(ctx, storetest.FakeHash("ce04"))
	require.NoError(t, err)
	attachment := processingstore.RenditionAttachmentRecord{ID: storetest.CatalogAttachmentFirst, VaultID: s.VaultID(), ContentVersionID: versions[0], BuildID: build.ID, Profile: profile, AttachedAt: storetest.EmbeddingCatalogTime}
	require.NoError(t, s.PublishRenditionAndLexicalHeads(ctx, attachment, corestore.RenditionHeadRecord{ContentVersionID: versions[0], ProcessingProfileFingerprint: profile.Fingerprint, AttachmentID: attachment.ID, PublishedAt: storetest.EmbeddingCatalogTime}, generation.ID))
	value := storetest.SnapshotTestQuery(t, `{"syntax":"advanced","text":"mentions:\"Linden Vale\""}`)
	projection, err := s.MaterializeQuerySnapshot(ctx, querystore.SnapshotRequest{Query: value})
	require.NoError(t, err)
	require.Equal(t, generation.ID, projection.Generation.GenerationID)
	require.Len(t, projection.Rows, 1)
	require.Equal(t, versions[0], projection.Rows[0].ContentVersionID)
	require.Equal(t, []string{"mentioned"}, projection.Rows[0].MatchedRoles)
}
