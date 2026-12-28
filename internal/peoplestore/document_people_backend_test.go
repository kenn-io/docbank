package peoplestore_test

import (
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

func checkDocumentPeopleAuthorityInputs(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)

	version := storetest.SeedDocumentPeopleEvent(t, s, "authority.txt", "a1", nil)
	person := storetest.MustPerson(t, s, "Records Team", "operator")
	assignment := mustSetCustodian(t, s, peoplestore.CustodianRequest{
		Scope:    peoplestore.CustodianScope{Kind: "document", NodeID: version.NodeID, ContentVersionID: version.ID},
		PersonID: person.PersonID, RawLabel: "Records Team", Rank: "primary", Basis: "operator_assigned", IfMatchRevision: 1,
	})
	assertion := storetest.MustAssertPerson(t, s, photostore.PersonDocumentAssertion{
		ContentVersionID: version.ID, PersonID: person.PersonID, Role: "author", Action: "suppress", Revision: 1,
	})
	input := storetest.MustPeopleInputs(t, s, version.ID)
	require.Equal(t, []peoplestore.CustodianAssignment{assignment}, input.Custodians)
	require.Equal(t, []photostore.PersonDocumentAssertion{assertion}, input.Assertions)
	require.Equal(t, person, input.Persons[person.PersonID])
}

func checkDocumentPeopleEvidenceIDs(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	person := storetest.MustPerson(t, s, "Ada", "operator")
	storetest.MustAddIdentity(t, s, person.PersonID, person.Revision, peoplestore.PersonIdentity{
		Kind: "email", ValueDisplay: "ada@example.test", Origin: "operator",
		EvidenceKind: "operator_assertion", EvidenceID: "known-address", Confidence: "operator_asserted",
	})
	version, target := storetest.IngestDocumentEventTarget(t, s, "evidence.txt", "a1")
	storetest.MustExec(t, s.DB, `INSERT INTO document_event_state(singleton,contract_version,deriver_fingerprint,input_epoch,publication_epoch,updated_at) VALUES(1,$1,$2,1,1,$3)`,
		document.DocumentEventsContractV1, storetest.FakeHash("e0"), corestore.NowRFC3339())
	record := storetest.DocumentEventRecord(t, s.VaultID(), version.ID, "a1")
	record.Events[0].EvidenceID = "metadata/\x00\\claim"
	record.Sources[0].EvidenceID = "metadata/\x00\\claim"
	raw := storetest.MustMarshalDocumentEvents(t, record)
	_, err := s.PublishDocumentEvents(ctx, target, storetest.FakeHash("e0"), storetest.RequireDocumentEventInputsSHA256(t, s, target), raw)
	require.NoError(t, err)
	input := storetest.MustPeopleInputs(t, s, version.ID)
	require.Len(t, input.Actors, 1)
	require.Equal(t, "metadata/\x00\\claim", input.Actors[0].EvidenceID)
	require.Len(t, input.Bindings["email:ada@example.test"], 1)
	require.Equal(t, person.PersonID, input.Bindings["email:ada@example.test"][0].PersonID)
	storetest.MustPublishPeople(t, s, storetest.DocumentPeoplePublicationForInput(t, input))
	edges, head, err := s.DocumentPeopleForVersion(ctx, version.ID)
	require.NoError(t, err)
	require.Equal(t, peoplestore.DocumentPeopleStatePublished, head.State)
	require.Len(t, edges, 1)
	require.Equal(t, person.PersonID, edges[0].PersonID)
	require.Equal(t, "metadata/\x00\\claim", edges[0].EvidenceID)
	var evidenceID string
	require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT evidence_id FROM document_people WHERE content_version_id=$1`, version.ID).Scan(&evidenceID))
	require.Equal(t, "metadata/\x00\\claim", evidenceID)
}

func checkDocumentPeopleSnapshotsPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	t.Run("version attribution", func(t *testing.T) {
		t.Parallel()
		s := storetest.NewPostgresQueryStore(t)
		ctx := t.Context()
		version := storetest.SeedDocumentPeopleEvent(t, s, "snapshot.txt", "a1", nil)
		input := storetest.MustPeopleInputs(t, s, version.ID)
		publication := storetest.DocumentPeoplePublicationForInput(t, input)
		before := storetest.MustPublishPeople(t, s, publication)
		var writeErr error
		reader := storetest.PostgresSnapshotReader(t, s, func() {
			_, writeErr = s.RebuildDocumentPeople(ctx, "00000000-0000-4000-8000-000000000001")
		})
		edges, during, err := reader.DocumentPeopleForVersion(ctx, version.ID)
		require.NoError(t, writeErr)
		require.NoError(t, err)
		require.Equal(t, before, during)
		require.Equal(t, publication.People.Edges, edges)
		_, _, err = s.DocumentPeopleForVersion(ctx, version.ID)
		require.ErrorIs(t, err, corestore.ErrNotFound, "the next read must withhold stale attribution")
	})
	t.Run("coverage", func(t *testing.T) {
		t.Parallel()
		s := storetest.NewPostgresQueryStore(t)
		ctx := t.Context()
		version := storetest.SeedDocumentPeopleEvent(t, s, "coverage.txt", "a1", nil)
		input := storetest.MustPeopleInputs(t, s, version.ID)
		publication := storetest.DocumentPeoplePublicationForInput(t, input)
		storetest.MustPublishPeople(t, s, publication)
		before, err := s.DocumentPeopleCoverage(ctx)
		require.NoError(t, err)
		publication.Resolution.OverLimit = true
		publication.People.Edges = []document.DocumentPersonEdgeV1{}
		var writeErr error
		reader := storetest.PostgresSnapshotReader(t, s, func() {
			_, writeErr = s.PublishDocumentPeople(ctx, publication)
		})
		during, err := reader.DocumentPeopleCoverage(ctx)
		require.NoError(t, writeErr)
		require.NoError(t, err)
		require.Equal(t, before, during)
		after, err := s.DocumentPeopleCoverage(ctx)
		require.NoError(t, err)
		require.Zero(t, after.Published)
		require.EqualValues(t, 1, after.Unavailable)
		require.Greater(t, after.PublicationEpoch, before.PublicationEpoch)
	})
}

func checkDocumentPeopleRollbackPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	for _, operation := range []string{"provision", "publish", "rebuild"} {
		t.Run(operation, func(t *testing.T) {
			t.Parallel()
			setup, owner, login := storetest.NewTemplateDatabase(t)
			s := storetest.OpenPostgresStore(t, owner, login)
			ctx := t.Context()
			version := storetest.SeedDocumentPeopleEvent(t, s, "rollback.txt", "a1", nil)
			var publication peoplestore.DocumentPeoplePublication
			var original peoplestore.DocumentPeopleHead
			if operation == "publish" {
				input := storetest.MustPeopleInputs(t, s, version.ID)
				publication = storetest.DocumentPeoplePublicationForInput(t, input)
				original = storetest.MustPublishPeople(t, s, publication)
			}
			before, err := s.DocumentPeopleCoverage(ctx)
			require.NoError(t, err)
			_, cursor, err := s.VaultChanges(ctx, "", 500)
			require.NoError(t, err)
			var role string
			require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT current_user`).Scan(&role))
			table := map[string]string{"provision": "person_identities", "publish": "document_people_heads", "rebuild": "document_people_builds"}[operation]
			_, err = setup.ExecContext(ctx, "REVOKE INSERT ON documents."+table+" FROM "+pgx.Identifier{role}.Sanitize())
			require.NoError(t, err)
			switch operation {
			case "provision":
				input, err := s.PrepareDocumentPeopleInputs(ctx, version.ID)
				require.ErrorContains(t, err, "permission denied for table "+table)
				require.Empty(t, input.ContentVersionID)
				for _, table := range []string{"persons", "person_identities"} {
					var count int
					require.NoError(t, s.DB.QueryRowContext(ctx, "SELECT count(*) FROM "+table).Scan(&count))
					require.Zero(t, count)
				}
			case "publish":
				replacement := publication
				replacement.People.Edges = []document.DocumentPersonEdgeV1{}
				_, err := s.PublishDocumentPeople(ctx, replacement)
				require.ErrorContains(t, err, "permission denied for table "+table)
				edges, head, err := s.DocumentPeopleForVersion(ctx, version.ID)
				require.NoError(t, err)
				require.Equal(t, original, head)
				require.Equal(t, publication.People.Edges, edges)
				var generations, retainedEdges int
				require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT count(*) FROM document_people_generations`).Scan(&generations))
				require.Equal(t, 1, generations)
				require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT count(*) FROM document_people`).Scan(&retainedEdges))
				require.Equal(t, 1, retainedEdges)
			case "rebuild":
				const operationID = "00000000-0000-4000-8000-000000000001"
				_, err := s.RebuildDocumentPeople(ctx, operationID)
				require.ErrorContains(t, err, "permission denied for table "+table)
				_, err = s.DocumentPeopleBuild(ctx, operationID)
				require.ErrorIs(t, err, corestore.ErrNotFound)
			}
			after, err := s.DocumentPeopleCoverage(ctx)
			require.NoError(t, err)
			require.Equal(t, before, after)
			changes, _, err := s.VaultChanges(ctx, cursor, 500)
			require.NoError(t, err)
			require.Empty(t, changes)
		})
	}
}
