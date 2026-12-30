package peoplestore_test

import (
	"database/sql"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/productionstore"
	"go.kenn.io/docbank/internal/storetest"
)

func checkPeopleSnapshotsPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	t.Run("person detail", func(t *testing.T) {
		t.Parallel()
		s := storetest.NewPostgresQueryStore(t)
		ctx := t.Context()
		person := storetest.MustPerson(t, s, "Ada", "operator")
		person, identity := storetest.AddTestPersonIdentity(t, s, person, "email", "ada@example.test", "synthetic-email")
		before := storetest.MustPersonDetail(t, s, person.PersonID, photostore.PersonAssertionPage{})
		var writeErr error
		reader := storetest.PostgresSnapshotReader(t, s, func() {
			writeErr = s.RemovePersonIdentity(ctx, person.PersonID, identity.IdentityID, person.Revision)
		})
		during, err := reader.PersonDetailPage(ctx, person.PersonID, photostore.PersonAssertionPage{})
		require.NoError(t, writeErr)
		require.NoError(t, err)
		require.Equal(t, before, during)
		after := storetest.MustPersonDetail(t, s, person.PersonID, photostore.PersonAssertionPage{})
		require.Empty(t, after.Identities)
		require.Greater(t, after.Revision, before.Revision)
	})
	t.Run("candidate count and page", func(t *testing.T) {
		t.Parallel()
		s := storetest.NewPostgresQueryStore(t)
		ctx := t.Context()
		_, version := storetest.SeedPeopleVersion(t, s)
		candidate := storetest.OpenCandidateForTest(t, s, storetest.CandidateForTest(t, "name_alias:ada", "Ada", "", []photostore.PersonCandidateOccurrence{{ContentVersionID: version, Role: "author", EvidenceKind: "source_metadata", EvidenceID: "synthetic-author"}}))
		var writeErr error
		reader := storetest.PostgresSnapshotReader(t, s, func() {
			_, writeErr = s.DecidePersonCandidate(ctx, nil, peoplestore.CandidateDecision{CandidateID: candidate.CandidateID, Action: "reject", ExpectedRevision: candidate.Revision})
		})
		items, total, err := reader.PersonCandidates(ctx, "open", 10, 0)
		require.NoError(t, writeErr)
		require.NoError(t, err)
		require.EqualValues(t, 1, total)
		require.Equal(t, []photostore.PersonMatchCandidate{candidate}, items)
		items, total, err = s.PersonCandidates(ctx, "open", 10, 0)
		require.NoError(t, err)
		require.Zero(t, total)
		require.Empty(t, items)
	})
	t.Run("custodian count and page", func(t *testing.T) {
		t.Parallel()
		s := storetest.NewPostgresQueryStore(t)
		ctx := t.Context()
		node, version := storetest.SeedPeopleVersion(t, s)
		scope := peoplestore.CustodianScope{Kind: "document", NodeID: node, ContentVersionID: version}
		assignment := mustSetCustodian(t, s, peoplestore.CustodianRequest{Scope: scope, RawLabel: "Records Team", Rank: "primary", Basis: "operator_assigned", IfMatchRevision: 1})
		var writeErr error
		reader := storetest.PostgresSnapshotReader(t, s, func() { writeErr = s.RetireCustodian(ctx, assignment.AssignmentID, assignment.Revision) })
		items, total, err := reader.Custodians(ctx, scope, false, 10, 0)
		require.NoError(t, writeErr)
		require.NoError(t, err)
		require.EqualValues(t, 1, total)
		require.Equal(t, []peoplestore.CustodianAssignment{assignment}, items)
		items, total, err = s.Custodians(ctx, scope, false, 10, 0)
		require.NoError(t, err)
		require.Zero(t, total)
		require.Empty(t, items)
	})
	t.Run("external alias resolution", func(t *testing.T) {
		t.Parallel()
		s := storetest.NewPostgresQueryStore(t)
		ctx := t.Context()
		for _, uid := range []string{"old", "new"} {
			person := storetest.MustPerson(t, s, uid, "operator")
			mustLinkIdentity(t, s, peoplestore.PersonExternalIdentity{PersonID: person.PersonID, System: "msgvault", ArchiveID: "synthetic", UID: uid, UIDKind: "vcard_uid", UIDState: "current"}, person.Revision)
		}
		before, err := s.ResolveExternalPersonUID(ctx, "msgvault", "synthetic", "old")
		require.NoError(t, err)
		var writeErr error
		reader := storetest.PostgresSnapshotReader(t, s, func() {
			writeErr = s.RecordExternalUIDAliases(ctx, "msgvault", "synthetic", "new", []string{"old"})
		})
		during, err := reader.ResolveExternalPersonUID(ctx, "msgvault", "synthetic", "old")
		require.NoError(t, writeErr)
		require.NoError(t, err)
		require.Equal(t, before, during)
		after, err := s.ResolveExternalPersonUID(ctx, "msgvault", "synthetic", "old")
		require.NoError(t, err)
		require.True(t, after.Forwarded)
		require.Equal(t, "new", after.ResolvedUID)
		require.NotEqual(t, before.PersonID, after.PersonID)
	})
	t.Run("actor keys", func(t *testing.T) {
		t.Parallel()
		s := storetest.NewPostgresQueryStore(t)
		ctx := t.Context()
		person := storetest.MustPerson(t, s, "Ada", "operator")
		request := peoplestore.PersonActorKeysRequest{PersonID: person.PersonID}
		before, err := s.ActorKeysForPerson(ctx, request)
		require.NoError(t, err)
		var writeErr error
		reader := storetest.PostgresSnapshotReader(t, s, func() {
			_, writeErr = s.AddPersonIdentity(ctx, person.PersonID, person.Revision, peoplestore.PersonIdentity{Kind: "email", ValueDisplay: "ada@example.test", Origin: "operator", EvidenceKind: "operator_assertion", EvidenceID: "synthetic-email", Confidence: "operator_asserted"})
		})
		during, err := reader.ActorKeysForPerson(ctx, request)
		require.NoError(t, writeErr)
		require.NoError(t, err)
		require.Equal(t, before, during)
		after, err := s.ActorKeysForPerson(ctx, request)
		require.NoError(t, err)
		require.Contains(t, after.Items, "email:ada@example.test")
		require.Greater(t, after.Total, before.Total)
	})
}

func checkPeopleRollbackPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	for _, operation := range []string{"name", "undo", "merge", "split", "candidate"} {
		t.Run(operation, func(t *testing.T) {
			t.Parallel()
			setup, owner, login := storetest.NewTemplateDatabase(t)
			s := storetest.OpenPostgresStore(t, owner, login)
			ctx := t.Context()
			person := storetest.MustPerson(t, s, "Ada", "operator")
			person, identity := storetest.AddTestPersonIdentity(t, s, person, "email", "ada@example.test", "synthetic-email")
			other := storetest.MustPerson(t, s, "Ada old", "operator")
			node, face := storetest.FaceForDecisionTest(t, s, "")
			var undoID string
			if operation == "undo" {
				undoID = storetest.DecideFaceForTest(t, s, node, face.FaceID, person.PersonID, "name").ReceiptID
			}
			detail := storetest.MustPersonDetail(t, s, person.PersonID, photostore.PersonAssertionPage{})
			faces, assertions, photoNames, err := storetest.PhotoFacePersonNames(ctx, s, node.CurrentVersionID)
			require.NoError(t, err)
			var epoch, receipts, people int64
			require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT binding_epoch FROM document_people_state WHERE singleton=1`).Scan(&epoch))
			require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM photo_change_receipts`).Scan(&receipts))
			require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM persons`).Scan(&people))
			table := "photo_change_receipts"
			switch operation {
			case "merge":
				table = "person_merges"
			case "split":
				table = "person_splits"
			case "candidate":
				table = "person_candidate_faces"
			}
			var role string
			require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT current_user`).Scan(&role))
			_, err = setup.ExecContext(ctx, "REVOKE INSERT ON documents."+table+" FROM "+pgx.Identifier{role}.Sanitize())
			require.NoError(t, err)
			switch operation {
			case "name":
				_, err = s.DecidePhotoFace(ctx, node.CurrentVersionID, photostore.PhotoFaceDecisionRequest{FaceID: face.FaceID, PersonID: person.PersonID, Action: "name", Revision: face.Revision})
			case "undo":
				_, err = s.UndoPhotoFaceDecision(ctx, undoID)
			case "merge":
				_, err = s.MergePersons(ctx, other.PersonID, person.PersonID, uuid.NewString(), other.Revision, detail.Revision)
			case "split":
				_, err = s.SplitPerson(ctx, peoplestore.PersonSplitRequest{PersonID: person.PersonID, OperationID: uuid.NewString(), DisplayName: "Separate person", Revision: detail.Revision, IdentityIDs: []string{identity.IdentityID}})
			case "candidate":
				input := storetest.CandidateForTest(t, "face:"+face.FaceID, "Ada", person.PersonID, []photostore.PersonCandidateOccurrence{{ContentVersionID: node.CurrentVersionID, Role: "depicted", EvidenceKind: "face", EvidenceID: face.FaceID}})
				input.Reason = photostore.PersonCandidateReasonFaceMatch
				err = s.WithLogicalTx(ctx, func(tx *sql.Tx) error { _, _, err := s.OpenPersonCandidate(ctx, tx, input); return err })
			}
			require.ErrorContains(t, err, "permission denied for table "+table)
			afterDetail := storetest.MustPersonDetail(t, s, person.PersonID, photostore.PersonAssertionPage{})
			require.Equal(t, detail, afterDetail)
			afterOther, through, err := s.PersonByID(ctx, other.PersonID)
			require.NoError(t, err)
			require.Empty(t, through)
			require.Equal(t, other, afterOther)
			afterFaces, afterAssertions, afterNames, err := storetest.PhotoFacePersonNames(ctx, s, node.CurrentVersionID)
			require.NoError(t, err)
			require.Equal(t, faces, afterFaces)
			require.Equal(t, assertions, afterAssertions)
			require.Equal(t, photoNames, afterNames)
			for query, want := range map[string]int64{
				`SELECT binding_epoch FROM document_people_state WHERE singleton=1`: epoch,
				`SELECT COUNT(*) FROM photo_change_receipts`:                        receipts,
				`SELECT COUNT(*) FROM persons`:                                      people,
				`SELECT COUNT(*) FROM person_match_candidates`:                      0,
				`SELECT COUNT(*) FROM person_candidate_faces`:                       0,
				`SELECT COUNT(*) FROM person_merges`:                                0,
				`SELECT COUNT(*) FROM person_splits`:                                0,
			} {
				var got int64
				require.NoError(t, s.DB.QueryRowContext(ctx, query).Scan(&got))
				require.Equal(t, want, got, query)
			}
			storetest.CheckRetentionMetadata(t, s)
		})
	}
}

func checkPeopleRetainedPackageCustodyPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	setup, owner, login := storetest.NewTemplateDatabase(t)
	s := storetest.OpenPostgresStore(t, owner, login)
	source := storetest.New(t)
	source.Vault = s.Vault
	ctx := t.Context()
	_, err := source.WriteDB.ExecContext(ctx, `UPDATE vault_metadata SET vault_uid=$1`, source.Vault)
	require.NoError(t, err)
	pkg, node := storetest.SeedReceivedPackage(t, source, "synthetic-package")
	storetest.CommitReceivedLabel(t, source, pkg, node.CurrentVersionID, "SYN000001")
	// Package production remains SQLite-only. Exercise native custody writes
	// against the validated retained catalog, not against fabricated package rows.
	storetest.CopyStoreCatalogFixture(t, source, setup, storetest.PostgresEnrollmentCatalogs)
	person := storetest.MustPerson(t, s, "Ada", "operator")
	key, err := productionstore.PackageRecordKey("VOL001.dat", 1, "DOC-A")
	require.NoError(t, err)
	scope := peoplestore.CustodianScope{Kind: "package", PackageID: pkg.PackageID}
	def := mustSetCustodian(t, s, peoplestore.CustodianRequest{Scope: scope, RawLabel: "Default owner", Rank: "primary", Basis: "package_column", SourceRef: "Custodian", IfMatchRevision: 1})
	scope.PackageRecordID, scope.HasPackageRecordID = key, true
	record := mustSetCustodian(t, s, peoplestore.CustodianRequest{Scope: scope, RawLabel: "Sender claim", Rank: "primary", Basis: "package_column", SourceRef: "Custodian", IfMatchRevision: 1})
	alias := storetest.MustPerson(t, s, "Former name", "operator")
	mustMergePersons(t, s, person.PersonID, alias.PersonID, uuid.NewString(), person.Revision, alias.Revision)
	resolved, err := s.ResolveCustodian(ctx, record.AssignmentID, alias.PersonID, record.Revision)
	require.NoError(t, err)
	require.Equal(t, record.AssignmentID, resolved.AssignmentID)
	require.NotNil(t, resolved.PersonID)
	require.Equal(t, person.PersonID, *resolved.PersonID)
	require.EqualValues(t, 2, resolved.Revision)
	require.Equal(t, "Sender claim", resolved.RawLabel)
	require.Equal(t, "primary", resolved.Rank)
	require.Equal(t, "package_column", resolved.Basis)
	require.Equal(t, "Custodian", resolved.SourceRef)
	_, err = s.ResolveCustodian(ctx, record.AssignmentID, person.PersonID, record.Revision)
	require.ErrorIs(t, err, corestore.ErrStaleRevision)
	record = resolved
	rows, total, err := s.Custodians(ctx, scope, false, 10, 0)
	require.NoError(t, err)
	require.EqualValues(t, 1, total)
	require.Equal(t, []peoplestore.CustodianAssignment{record}, rows)
	_, err = s.SetOperatorPackageCustodian(ctx, peoplestore.CustodianRequest{Scope: scope, RawLabel: "Operator owner", Rank: "primary", Basis: "operator_assigned", IfMatchRevision: 1})
	require.ErrorIs(t, err, peoplestore.ErrCustodianConflict)
	scope.PackageRecordID, scope.HasPackageRecordID = "", false
	all, total, err := s.Custodians(ctx, scope, false, 10, 0)
	require.NoError(t, err)
	require.EqualValues(t, 2, total)
	require.ElementsMatch(t, []peoplestore.CustodianAssignment{def, record}, all)
	require.NoError(t, s.RetireCustodian(ctx, record.AssignmentID, record.Revision))
	all, total, err = s.Custodians(ctx, scope, false, 10, 0)
	require.NoError(t, err)
	require.EqualValues(t, 1, total)
	require.Equal(t, []peoplestore.CustodianAssignment{def}, all)
	storetest.CheckRetentionMetadata(t, s)
}
