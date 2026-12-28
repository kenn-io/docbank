package peoplestore_test

import (
	"bytes"
	"database/sql"
	"io"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/canonical"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/productionstore"
	"go.kenn.io/docbank/internal/storetest"
	"go.kenn.io/docbank/internal/vaultrecord"
)

func TestExternalIdentityWritesRemainExportable(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		revision *int64
		snapshot string
	}{
		{name: "negative revision", revision: new(int64(-1)), snapshot: "Example Person"},
		{name: "invalid UTF-8 snapshot", snapshot: "Example\xff"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := storetest.New(t)
			person := storetest.MustPerson(t, s, "Example Person", "operator")
			identity := peoplestore.PersonExternalIdentity{PersonID: person.PersonID,
				System: "msgvault", ArchiveID: "synthetic", UID: "uid-one", UIDKind: "vcard_uid", UIDState: "current",
				LastSeenRevision: tc.revision, DisplayNameSnapshot: tc.snapshot}
			_, err := s.LinkExternalIdentity(t.Context(), identity, person.Revision)
			require.ErrorIs(t, err, photostore.ErrInvalidPerson)
			require.NoError(t, s.ExportMetadata(t.Context(), io.Discard))

			identity.LastSeenRevision = new(int64(0))
			identity.DisplayNameSnapshot = "Renée Example"
			mustLinkIdentity(t, s, identity, person.Revision)
			require.NoError(t, s.ExportMetadata(t.Context(), io.Discard))
		})
	}
}

func TestCustodianWritesRemainExportable(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	version := storetest.SeedDocumentPeopleEvent(t, s, "custodian.txt", "a1", nil)
	request := peoplestore.CustodianRequest{Scope: peoplestore.CustodianScope{Kind: "document", NodeID: version.NodeID, ContentVersionID: version.ID},
		RawLabel: "Records Team", Rank: "primary", Basis: "operator_assigned", SourceRef: "receipt\xff", IfMatchRevision: 1}
	_, err := s.SetCustodian(t.Context(), request)
	require.ErrorIs(t, err, photostore.ErrInvalidPerson)
	require.NoError(t, s.ExportMetadata(t.Context(), io.Discard))

	request.SourceRef = "receipt-é"
	mustSetCustodian(t, s, request)
	require.NoError(t, s.ExportMetadata(t.Context(), io.Discard))
}

func TestPersonMetadataRoundTrip(t *testing.T) {
	t.Parallel()
	source := storetest.New(t)
	person := storetest.MustPerson(t, source, "Ada", "derived")
	person, err := source.UpdatePerson(t.Context(), person.PersonID, person.Revision, "Ada Lovelace")
	require.NoError(t, err)
	require.Equal(t, "curated", person.State)
	identity := storetest.MustAddIdentity(t, source, person.PersonID, person.Revision, peoplestore.PersonIdentity{
		Kind: "email", ValueDisplay: "ada@example.test", Origin: "operator",
		EvidenceKind: "operator_assertion", EvidenceID: "identity-1", Confidence: "operator_asserted",
	})
	person = storetest.MustPersonByID(t, source, person.PersonID)
	require.NoError(t, source.RecordExternalUIDAliases(t.Context(), "msgvault", "synthetic", "person-current", []string{"person-retired"}))
	mustLinkIdentity(t, source, peoplestore.PersonExternalIdentity{
		PersonID: person.PersonID, System: "msgvault", ArchiveID: "synthetic", UID: "person-current",
		UIDKind: "vcard_uid", UIDState: "current", DisplayNameSnapshot: person.DisplayName,
	}, person.Revision)
	person = storetest.MustPersonByID(t, source, person.PersonID)
	version := storetest.SeedDocumentPeopleEvent(t, source, "metadata.txt", "a1", nil)
	assignment := mustSetCustodian(t, source, peoplestore.CustodianRequest{Scope: peoplestore.CustodianScope{Kind: "document", NodeID: version.NodeID, ContentVersionID: version.ID},
		PersonID: person.PersonID, RawLabel: person.DisplayName, Rank: "primary", Basis: "operator_assigned", SourceRef: "synthetic", IfMatchRevision: 1})
	storetest.MustAssertPerson(t, source, photostore.PersonDocumentAssertion{ContentVersionID: version.ID,
		PersonID: person.PersonID, Role: "author", Action: "assert", Note: "synthetic", Revision: 1})
	evidence, err := canonical.Marshal([]photostore.PersonCandidateOccurrence{{ContentVersionID: version.ID, Role: "author", EvidenceKind: "source_metadata", EvidenceID: "claim-1"}})
	require.NoError(t, err)
	require.NoError(t, source.WithLogicalTx(t.Context(), func(tx *sql.Tx) error {
		_, _, err := source.OpenPersonCandidate(t.Context(), tx, photostore.PersonMatchCandidate{ActorKey: "name_alias:ada lovelace",
			DisplayName: person.DisplayName, SuggestedPersonID: person.PersonID, Reason: "name_only", Evidence: evidence})
		return err
	}))
	absorbed := storetest.MustPerson(t, source, "Grace Hopper", "operator")
	storetest.MustAssertPerson(t, source, photostore.PersonDocumentAssertion{ContentVersionID: version.ID,
		PersonID: absorbed.PersonID, Role: "author", Action: "assert", Note: "merged decision", Revision: 1})
	mergeOperation := uuid.NewString()
	mustMergePersons(t, source, person.PersonID, absorbed.PersonID, mergeOperation, person.Revision, absorbed.Revision)
	person = storetest.MustPersonByID(t, source, person.PersonID)
	splitOperation := uuid.NewString()
	split := storetest.MustSplitPerson(t, source, peoplestore.PersonSplitRequest{PersonID: person.PersonID, OperationID: splitOperation,
		DisplayName: "Ada Byron", Revision: person.Revision, IdentityIDs: []string{identity.IdentityID}, AssignmentIDs: []string{assignment.AssignmentID}})
	person = storetest.MustPersonByID(t, source, person.PersonID)
	var data bytes.Buffer
	require.NoError(t, source.ExportMetadata(t.Context(), &data))
	for _, recordType := range []string{"person", "person_identity", "person_external_identity", "person_external_uid_alias",
		"person_alias", "person_merge", "person_split", "custodian_assignment", "person_document_assertion", "person_match_candidate"} {
		require.Contains(t, data.String(), `"type":"`+recordType+`"`)
	}
	require.Equal(t, 1, strings.Count(data.String(), `"type":"person_external_identity"`))
	snapshot, err := source.BeginMetadataSnapshot(t.Context())
	require.NoError(t, err)
	var backupData bytes.Buffer
	require.NoError(t, snapshot.ExportBackup(t.Context(), &backupData))
	require.NoError(t, snapshot.Close())
	for _, recordType := range []string{"person", "person_identity", "person_external_identity", "person_external_uid_alias",
		"person_alias", "person_merge", "person_split", "custodian_assignment", "person_document_assertion", "person_match_candidate"} {
		require.Contains(t, backupData.String(), `"type":"`+recordType+`"`)
	}
	var repeated bytes.Buffer
	require.NoError(t, source.ExportMetadata(t.Context(), &repeated))
	require.Equal(t, data.Bytes(), repeated.Bytes())
	target := storetest.New(t)
	require.NoError(t, target.ImportMetadata(t.Context(), bytes.NewReader(data.Bytes())))
	restored := storetest.MustPersonByID(t, target, person.PersonID)
	require.Equal(t, person, restored)
	var restoredData bytes.Buffer
	require.NoError(t, target.ExportMetadata(t.Context(), &restoredData))
	require.Equal(t, data.Bytes(), restoredData.Bytes())
	require.ErrorContains(t, target.ImportMetadata(t.Context(), bytes.NewReader(data.Bytes())), "not pristine")
	for _, edit := range []string{"remove split identity", "merge survivor again", "merge split person", "retire survivor", "empty trash"} {
		t.Run(edit, func(t *testing.T) {
			s := storetest.New(t)
			require.NoError(t, s.ImportMetadata(t.Context(), bytes.NewReader(data.Bytes())))
			personID := person.PersonID
			if edit == "remove split identity" || edit == "merge split person" {
				personID = split.NewPersonID
			}
			current := storetest.MustPersonByID(t, s, personID)
			switch edit {
			case "empty trash":
				storetest.MustTrash(t, s, version.NodeID, -1)
				_, err = s.TrashEmpty(t.Context(), 0, true)
				require.NoError(t, err)
			case "remove split identity":
				require.NoError(t, s.RemovePersonIdentity(t.Context(), personID, identity.IdentityID, current.Revision))
			case "retire survivor":
				require.Equal(t, "retired", mustRetirePerson(t, s, personID, current.Revision).State)
				var aliasReason string
				require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT reason FROM person_aliases WHERE retired_person_id=?`, personID).Scan(&aliasReason))
				require.Equal(t, "deleted", aliasReason)
			default:
				survivor := storetest.MustPerson(t, s, "Later Survivor", "operator")
				operationID := uuid.NewString()
				mustMergePersons(t, s, survivor.PersonID, personID, operationID, survivor.Revision, current.Revision)
			}
			var edited bytes.Buffer
			require.NoError(t, s.ExportMetadata(t.Context(), &edited))
			if edit == "empty trash" {
				snapshot, err := s.BeginMetadataSnapshot(t.Context())
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, snapshot.Close()) })
				var backup bytes.Buffer
				require.NoError(t, snapshot.ExportBackup(t.Context(), &backup))
				require.Contains(t, backup.String(), `"type":"person_match_candidate"`)
			}
			restored := storetest.New(t)
			require.NoError(t, restored.ImportMetadata(t.Context(), bytes.NewReader(edited.Bytes())))
			var roundtrip bytes.Buffer
			require.NoError(t, restored.ExportMetadata(t.Context(), &roundtrip))
			require.Equal(t, edited.String(), roundtrip.String())
		})
	}
}

func TestMetadataCustodianScopeRequiresNullUnusedCoordinates(t *testing.T) {
	t.Parallel()
	const id = "80000000-0000-4000-8000-000000000001"
	for _, scope := range []peoplestore.MetadataCustodianAssignment{
		{ScopeKind: "document", NodeID: new(int64(2)), ContentVersionID: new(id), IngestID: new("")},
		{ScopeKind: "collection", IngestID: new(id), NodeID: new(int64(0))},
		{ScopeKind: "collection", IngestID: new(id), ContentVersionID: new("")},
	} {
		scope.Type, scope.AssignmentID, scope.Revision = peoplestore.MetadataCustodianAssignmentType, id, 1
		scope.RawLabel, scope.RawLabelFolded = "Synthetic", "synthetic"
		scope.Rank, scope.Basis = "primary", "operator_assigned"
		scope.RecordedAt = "2024-01-02T03:04:05.000000000Z"
		require.ErrorContains(t, peoplestore.ValidateMetadataCustodianAssignment(scope), "scope coordinates")
	}
}

func TestPersonMetadataRejectsDuplicateCorruptAndMismatchedAuthority(t *testing.T) {
	t.Parallel()
	source := storetest.New(t)
	person := storetest.MustPerson(t, source, "Synthetic Person", "operator")
	version, _ := storetest.IngestDocumentEventTarget(t, source, "authority.txt", "b1")
	var exported bytes.Buffer
	require.NoError(t, source.ExportMetadata(t.Context(), &exported))

	duplicate := peoplestore.MetadataPerson{Type: peoplestore.MetadataPersonType, PersonID: person.PersonID,
		DisplayName: person.DisplayName, DisplayNameFolded: person.DisplayNameFolded, Origin: person.Origin,
		State: person.State, Revision: person.Revision, CreatedAt: person.CreatedAt, UpdatedAt: person.UpdatedAt}
	corruptID := uuid.NewString()
	corrupt := duplicate
	corrupt.PersonID, corrupt.DisplayNameFolded = corruptID, "wrong fold"
	wrongNode := version.NodeID + 1000
	personID := person.PersonID
	wrongScope := peoplestore.MetadataCustodianAssignment{Type: peoplestore.MetadataCustodianAssignmentType,
		AssignmentID: "80000000-0000-4000-8000-000000000001", ScopeKind: "document",
		NodeID: &wrongNode, ContentVersionID: &version.ID, PersonID: &personID,
		RawLabel: person.DisplayName, RawLabelFolded: person.DisplayNameFolded,
		Rank: "primary", Basis: "operator_assigned", SourceRef: "synthetic", Revision: 1,
		RecordedAt: person.UpdatedAt}

	for name, input := range map[string][]byte{
		"duplicate":   storetest.AppendMetadataRecords(t, exported.Bytes(), duplicate),
		"corrupt":     storetest.AppendMetadataRecords(t, exported.Bytes(), corrupt),
		"wrong scope": storetest.AppendMetadataRecords(t, exported.Bytes(), wrongScope),
	} {
		t.Run(name, func(t *testing.T) {
			target := storetest.New(t)
			require.Error(t, target.ImportMetadata(t.Context(), bytes.NewReader(input)))
			require.NoError(t, target.ImportMetadata(t.Context(), bytes.NewReader(exported.Bytes())))
		})
	}
}

func TestPersonMetadataRejectsInvalidCandidateAndAliasBounds(t *testing.T) {
	t.Parallel()
	t.Run("superseded candidate decision", func(t *testing.T) {
		source := storetest.New(t)
		person := storetest.MustPerson(t, source, "Synthetic Person", "operator")
		version, _ := storetest.IngestDocumentEventTarget(t, source, "candidate.txt", "c1")
		occurrences := []photostore.PersonCandidateOccurrence{{ContentVersionID: version.ID, Role: "author",
			EvidenceKind: "source_metadata", EvidenceID: "claim-1"}}
		evidence, err := canonical.Marshal(occurrences)
		require.NoError(t, err)
		digest := storetest.FakeSHA256(evidence)
		candidate := photostore.MetadataPersonMatchCandidate{
			Type: photostore.MetadataPersonCandidateType, CandidateID: "80000000-0000-4000-8000-000000000001",
			ActorKey: "name_alias:synthetic person", DisplayName: person.DisplayName, Reason: "name_only",
			EvidenceJSON: evidence, EvidenceSHA256: digest, OccurrenceCount: 1, Revision: 1,
			State: "superseded", DecidedPersonID: &person.PersonID, CreatedAt: person.CreatedAt,
		}
		var exported bytes.Buffer
		require.NoError(t, source.ExportMetadata(t.Context(), &exported))
		target := storetest.New(t)
		err = target.ImportMetadata(t.Context(), bytes.NewReader(storetest.AppendMetadataRecords(t, exported.Bytes(), candidate)))
		require.ErrorContains(t, err, "candidate decision state")
	})

	t.Run("open candidate queue", func(t *testing.T) {
		s := storetest.New(t)
		version, _ := storetest.IngestDocumentEventTarget(t, s, "queue.txt", "c2")
		occurrences := []photostore.PersonCandidateOccurrence{{ContentVersionID: version.ID, Role: "author",
			EvidenceKind: "source_metadata", EvidenceID: "claim-2"}}
		evidence, err := canonical.Marshal(occurrences)
		require.NoError(t, err)
		digest := storetest.FakeSHA256(evidence)
		storetest.MustExec(t, s.DB, `WITH RECURSIVE seq(value) AS (
			VALUES(1) UNION ALL SELECT value+1 FROM seq WHERE value<?
		) INSERT INTO person_match_candidates(candidate_id,actor_key,display_name,reason,evidence_json,evidence_sha256,occurrence_count,revision,state,created_at)
		SELECT printf('80000000-0000-4000-8000-%012x',value),printf('name_alias:synthetic-%d',value),'Synthetic','name_only',?,?,1,1,'open',? FROM seq`,
			photostore.MaxOpenPersonCandidates+1, evidence, digest, corestore.NowRFC3339())
		require.ErrorContains(t, peoplestore.ValidatePersonMetadataState(t.Context(), s.DB, vaultrecord.CurrentStorageSchemaVersion), "candidate queue")
	})

	t.Run("external UID alias hop limit", func(t *testing.T) {
		s := storetest.New(t)
		storetest.MustExec(t, s.DB, `WITH RECURSIVE seq(value) AS (
			VALUES(0) UNION ALL SELECT value+1 FROM seq WHERE value<32
		) INSERT INTO person_external_uid_aliases(system,archive_id,retired_uid,surviving_uid,observed_at)
		SELECT 'msgvault','synthetic',printf('uid-%02d',value),printf('uid-%02d',value+1),? FROM seq`, corestore.NowRFC3339())
		require.ErrorContains(t, peoplestore.ValidatePersonMetadataState(t.Context(), s.DB, vaultrecord.CurrentStorageSchemaVersion), "hop limit")
	})
}

func TestPersonAndPackageCustodiansMetadataRoundTrip(t *testing.T) {
	t.Parallel()
	source := storetest.New(t)
	ctx := t.Context()
	pkg, node := storetest.SeedReceivedPackage(t, source, "person-restore")
	storetest.CommitReceivedLabel(t, source, pkg, node.CurrentVersionID, "PER000001")
	recordKey, err := productionstore.PackageRecordKey("VOL001.dat", 1, "DOC-A")
	require.NoError(t, err)
	person := storetest.MustPerson(t, source, "Synthetic Custodian", "operator")
	for _, scope := range []peoplestore.CustodianScope{
		{Kind: "package", PackageID: pkg.PackageID},
		{Kind: "package", PackageID: pkg.PackageID, PackageRecordID: recordKey, HasPackageRecordID: true},
	} {
		mustSetCustodian(t, source, peoplestore.CustodianRequest{Scope: scope, PersonID: person.PersonID,
			RawLabel: person.DisplayName, Rank: "primary", Basis: "package_column", SourceRef: "Custodian", IfMatchRevision: 1})
	}
	var exported bytes.Buffer
	require.NoError(t, source.ExportMetadata(ctx, &exported))
	require.Contains(t, exported.String(), `"type":"person"`)
	require.Contains(t, exported.String(), `"type":"custodian_assignment"`)
	backup, err := source.BeginMetadataSnapshot(ctx)
	require.NoError(t, err)
	var backupData bytes.Buffer
	require.NoError(t, backup.ExportBackup(ctx, &backupData))
	require.NoError(t, backup.Close())
	require.Contains(t, backupData.String(), `"type":"custodian_assignment"`)
	malformed := bytes.Replace(exported.Bytes(), []byte(`"package_record_id":""`), []byte(`"package_record_id":null`), 1)
	require.NotEqual(t, exported.Bytes(), malformed)
	corruptTarget := storetest.New(t)
	require.ErrorContains(t, corruptTarget.ImportMetadata(ctx, bytes.NewReader(malformed)), "invalid custodian scope coordinates")

	target := storetest.New(t)
	require.NoError(t, target.ImportMetadata(ctx, bytes.NewReader(exported.Bytes())))
	got := storetest.MustPersonByID(t, target, person.PersonID)
	require.Equal(t, person, got)
	for _, scope := range []peoplestore.CustodianScope{
		{Kind: "package", PackageID: pkg.PackageID, HasPackageRecordID: true},
		{Kind: "package", PackageID: pkg.PackageID, PackageRecordID: recordKey, HasPackageRecordID: true},
	} {
		assignments, total, err := target.Custodians(ctx, scope, false, 10, 0)
		require.NoError(t, err)
		require.EqualValues(t, 1, total)
		require.Equal(t, person.PersonID, *assignments[0].PersonID)
	}
	var repeated bytes.Buffer
	require.NoError(t, target.ExportMetadata(ctx, &repeated))
	require.Equal(t, exported.Bytes(), repeated.Bytes())
	storetest.MustExec(t, target.DB, `UPDATE custodian_assignments SET package_record_id='missing' WHERE package_record_id=?`, recordKey)
	require.ErrorContains(t, target.ExportMetadata(ctx, &bytes.Buffer{}), "custodian scope authority")
}

func TestCustodianPackageScopeRequiresExplicitExistingRecord(t *testing.T) {
	t.Parallel()
	require.Error(t, peoplestore.ValidateCustodianScope(peoplestore.CustodianScope{Kind: "package", PackageID: "package-a", PackageRecordID: "record-a"}))
	s := storetest.New(t)
	request := peoplestore.CustodianRequest{Scope: peoplestore.CustodianScope{Kind: "package", PackageID: "missing"},
		RawLabel: "Synthetic", Rank: "primary", Basis: "package_column", IfMatchRevision: 1}
	_, err := s.SetCustodian(t.Context(), request)
	require.ErrorIs(t, err, corestore.ErrNotFound)
	pkg, _ := storetest.SeedReceivedPackage(t, s, "scope-validation")
	request.Scope.PackageID = pkg.PackageID
	request.Scope.PackageRecordID = "missing"
	request.Scope.HasPackageRecordID = true
	_, err = s.SetCustodian(t.Context(), request)
	require.ErrorIs(t, err, corestore.ErrNotFound)
}
