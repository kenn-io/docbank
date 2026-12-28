package peoplestore_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/productionstore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

func TestCustodianScopeRejectsMixedCoordinates(t *testing.T) {
	t.Parallel()
	require.NoError(t, peoplestore.ValidateCustodianScope(peoplestore.CustodianScope{Kind: "collection", IngestID: "ingest-a"}))
	require.Error(t, peoplestore.ValidateCustodianScope(peoplestore.CustodianScope{Kind: "collection", IngestID: "ingest-a", ContentVersionID: "version-a"}))
	require.Error(t, peoplestore.ValidateCustodianScope(peoplestore.CustodianScope{Kind: "document", ContentVersionID: "version-a"}))
	require.NoError(t, peoplestore.ValidateCustodianScope(peoplestore.CustodianScope{Kind: "document", ContentVersionID: "version-a", NodeID: 2}))
	require.NoError(t, peoplestore.ValidateCustodianScope(peoplestore.CustodianScope{Kind: "package", PackageID: "package-a"}))
	require.Error(t, peoplestore.ValidateCustodianScope(peoplestore.CustodianScope{Kind: "package", PackageID: "package-a", PackageRecordID: "record-a"}))
	require.NoError(t, peoplestore.ValidateCustodianScope(peoplestore.CustodianScope{Kind: "package", PackageID: "package-a", PackageRecordID: "record-a", HasPackageRecordID: true}))
	require.Error(t, peoplestore.ValidateCustodianScope(peoplestore.CustodianScope{Kind: "package", PackageRecordID: "record-a"}))
	require.Error(t, peoplestore.ValidateCustodianScope(peoplestore.CustodianScope{Kind: "package", PackageID: "package-a", IngestID: "ingest-a"}))
	require.Error(t, peoplestore.ValidateCustodianScope(peoplestore.CustodianScope{Kind: "document", ContentVersionID: "version-a", NodeID: 2, PackageID: "package-a"}))
}

func checkCustodianPackageScopeKeepsDefaultAndRecordsSeparate(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	pkg, node := storetest.SeedReceivedPackage(t, s, "custodian-package")
	storetest.CommitReceivedLabel(t, s, pkg, node.CurrentVersionID, "CUS000001")
	otherRequest := pkg.PackageRequest
	otherID := uuid.NewString()
	otherRequest.PackageID = otherID
	otherRequest.PackageName = "other-custodian-package"
	run, err := s.PackageIngestRun(ctx, pkg.PackageID)
	require.NoError(t, err)
	_, err = s.AdmitPackageImport(ctx, run, otherRequest, storetest.PackageImportJobRequest(t, s, otherRequest))
	require.NoError(t, err)
	otherPackage, err := s.Package(ctx, otherID)
	require.NoError(t, err)
	storetest.CommitReceivedLabel(t, s, otherPackage, node.CurrentVersionID, "OTH000001")
	packageID := pkg.PackageID
	recordID, err := productionstore.PackageRecordKey("VOL001.dat", 1, "DOC-A")
	require.NoError(t, err)
	defaultScope := peoplestore.CustodianScope{Kind: "package", PackageID: packageID}
	recordScope := peoplestore.CustodianScope{Kind: "package", PackageID: packageID, PackageRecordID: recordID, HasPackageRecordID: true}
	otherScope := peoplestore.CustodianScope{Kind: "package", PackageID: otherPackage.PackageID, PackageRecordID: recordID, HasPackageRecordID: true}
	set := func(scope peoplestore.CustodianScope, label string) peoplestore.CustodianAssignment {
		t.Helper()
		assignment := mustSetCustodian(t, s, peoplestore.CustodianRequest{Scope: scope, RawLabel: label,
			Rank: "primary", Basis: "package_column", SourceRef: "Custodian", IfMatchRevision: 1})
		return assignment
	}
	def := set(defaultScope, "Default owner")
	record := set(recordScope, "Record owner")
	other := set(otherScope, "Other sender")
	require.Nil(t, record.IngestID)
	require.Nil(t, record.NodeID)
	require.Nil(t, record.ContentVersionID)
	require.Equal(t, packageID, *record.PackageID)
	require.Equal(t, recordID, *record.PackageRecordID)
	require.Empty(t, *def.PackageRecordID)

	all, total, err := s.Custodians(ctx, peoplestore.CustodianScope{Kind: "package", PackageID: packageID}, false, 10, 0)
	require.NoError(t, err)
	require.EqualValues(t, 2, total)
	require.Len(t, all, 2)
	defaults, total, err := s.Custodians(ctx, peoplestore.CustodianScope{Kind: "package", PackageID: packageID, HasPackageRecordID: true}, false, 10, 0)
	require.NoError(t, err)
	require.EqualValues(t, 1, total)
	require.Equal(t, def.AssignmentID, defaults[0].AssignmentID)
	records, total, err := s.Custodians(ctx, recordScope, false, 10, 0)
	require.NoError(t, err)
	require.EqualValues(t, 1, total)
	require.Equal(t, record.AssignmentID, records[0].AssignmentID)
	others, total, err := s.Custodians(ctx, otherScope, false, 10, 0)
	require.NoError(t, err)
	require.EqualValues(t, 1, total)
	require.Equal(t, other.AssignmentID, others[0].AssignmentID)
}

func checkCustodianAssignmentUsesRealVersion(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	node, version := storetest.SeedPeopleVersion(t, s)
	mustSetCustodian(t, s, peoplestore.CustodianRequest{Scope: peoplestore.CustodianScope{
		Kind: "document", NodeID: node, ContentVersionID: version}, RawLabel: "Records Team",
		Rank: "primary", Basis: "operator_assigned", IfMatchRevision: 1})
	rows, err := s.CustodiansForVersion(t.Context(), version)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, "Records Team", rows[0].RawLabel)
	require.Nil(t, rows[0].PersonID)
}

func checkCustodianAdditionalRejectsDuplicateClaim(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	node, version := storetest.SeedPeopleVersion(t, s)
	request := peoplestore.CustodianRequest{Scope: peoplestore.CustodianScope{Kind: "document", NodeID: node, ContentVersionID: version},
		RawLabel: "Records Team", Rank: "additional", Basis: "transfer_record", SourceRef: "receipt-a", IfMatchRevision: 1}
	mustSetCustodian(t, s, request)
	request.RawLabel = "RECORDS TEAM"
	_, err := s.SetCustodian(ctx, request)
	require.ErrorIs(t, err, peoplestore.ErrCustodianConflict)
	rows, err := s.CustodiansForVersion(ctx, version)
	require.NoError(t, err)
	require.Len(t, rows, 1)

	request.SourceRef = "receipt-b"
	mustSetCustodian(t, s, request)
	rows, err = s.CustodiansForVersion(ctx, version)
	require.NoError(t, err)
	require.Len(t, rows, 2)
}

func checkCustodianCollectionAppliesOnlyToMembers(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	_, unrelatedVersion := storetest.SeedPeopleVersion(t, s)
	run := storetest.MustIngestRun(t, s, "cli", "Synthetic custodian collection")
	var versions []string
	for i := range 2 {
		name := fmt.Sprintf("record-%d.txt", i)
		node, _, err := s.IngestFile(ctx, run, s.RootID(), name, storetest.FakeHash(fmt.Sprintf("c%d", i)),
			4, "text/plain", "/synthetic/"+name, "")
		require.NoError(t, err)
		versions = append(versions, node.CurrentVersionID)
	}
	request := peoplestore.CustodianRequest{Scope: peoplestore.CustodianScope{Kind: "collection", IngestID: run.ID()},
		RawLabel: "Collection owner", Rank: "primary", Basis: "operator_assigned", IfMatchRevision: 1}
	assignment := mustSetCustodian(t, s, request)
	for _, version := range versions {
		rows, err := s.CustodiansForVersion(ctx, version)
		require.NoError(t, err)
		require.Len(t, rows, 1)
		require.Equal(t, assignment.AssignmentID, rows[0].AssignmentID)
	}
	rows, err := s.CustodiansForVersion(ctx, unrelatedVersion)
	require.NoError(t, err)
	require.Empty(t, rows)
}

func checkCustodianCollectionRejectsCallerSuppliedProvenance(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	run, err := s.BeginCallerSuppliedIngest(ctx, "cli", "Synthetic source assertion")
	require.NoError(t, err)
	_, _, err = s.IngestFile(ctx, run, s.RootID(), "record.txt", storetest.FakeHash("c1"),
		4, "text/plain", "/synthetic/record.txt", "")
	require.NoError(t, err)
	_, err = s.SetCustodian(ctx, peoplestore.CustodianRequest{Scope: peoplestore.CustodianScope{Kind: "collection", IngestID: run.ID()},
		RawLabel: "Collection owner", Rank: "primary", Basis: "operator_assigned", IfMatchRevision: 1})
	require.ErrorIs(t, err, corestore.ErrNotFound)
}

func checkCustodiansIncludesRetiredPersonAsUnresolved(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	node, version := storetest.SeedPeopleVersion(t, s)
	person := storetest.MustPerson(t, s, "Records owner", "operator")
	assignment := mustSetCustodian(t, s, peoplestore.CustodianRequest{
		Scope: peoplestore.CustodianScope{Kind: "document", NodeID: node, ContentVersionID: version}, PersonID: person.PersonID,
		RawLabel: "Records owner", Rank: "primary", Basis: "operator_assigned", IfMatchRevision: 1})
	mustRetirePerson(t, s, person.PersonID, person.Revision)
	unresolved, total, err := s.Custodians(ctx, peoplestore.CustodianScope{}, true, 100, 0)
	require.NoError(t, err)
	require.EqualValues(t, 1, total)
	require.Len(t, unresolved, 1)
	require.Equal(t, assignment.AssignmentID, unresolved[0].AssignmentID)
	require.Equal(t, assignment.RawLabel, unresolved[0].RawLabel)
	require.Nil(t, unresolved[0].PersonID)
}

func checkCustodianMutationUsesRevisionFenceAndNullableCoordinates(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	node, version := storetest.SeedPeopleVersion(t, s)
	first := storetest.MustPerson(t, s, "Ada Lovelace", "operator")
	second := storetest.MustPerson(t, s, "Grace Hopper", "operator")
	scope := peoplestore.CustodianScope{Kind: "document", NodeID: node, ContentVersionID: version}
	var epochBefore int64
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT binding_epoch FROM document_people_state WHERE singleton=1`).Scan(&epochBefore))

	assignment := mustSetCustodian(t, s, peoplestore.CustodianRequest{Scope: scope, PersonID: first.PersonID,
		RawLabel: "Ada Lovelace", Rank: "primary", Basis: "operator_assigned", SourceRef: "operator", IfMatchRevision: 1})
	require.EqualValues(t, 1, assignment.Revision)
	require.Nil(t, assignment.IngestID)
	require.NotNil(t, assignment.NodeID)
	require.Equal(t, node, *assignment.NodeID)
	require.NotNil(t, assignment.ContentVersionID)
	require.Equal(t, version, *assignment.ContentVersionID)
	require.NotNil(t, assignment.PersonID)
	require.Equal(t, first.PersonID, *assignment.PersonID)
	var folded string
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT raw_label_folded FROM custodian_assignments WHERE assignment_id=$1`, assignment.AssignmentID).Scan(&folded))
	require.Equal(t, "ada lovelace", folded)

	_, err := s.SetCustodian(ctx, peoplestore.CustodianRequest{Scope: scope, PersonID: second.PersonID,
		RawLabel: "Grace Hopper", Rank: "primary", Basis: "operator_assigned", IfMatchRevision: 2})
	require.ErrorIs(t, err, corestore.ErrStaleRevision)
	updated := mustSetCustodian(t, s, peoplestore.CustodianRequest{Scope: scope, PersonID: second.PersonID,
		RawLabel: "Grace Hopper", Rank: "primary", Basis: "operator_assigned", IfMatchRevision: 1})
	require.Equal(t, assignment.AssignmentID, updated.AssignmentID)
	require.EqualValues(t, 2, updated.Revision)

	require.ErrorIs(t, s.RetireCustodian(ctx, updated.AssignmentID, 1), corestore.ErrStaleRevision)
	require.NoError(t, s.RetireCustodian(ctx, updated.AssignmentID, 2))
	rows, err := s.CustodiansForVersion(ctx, version)
	require.NoError(t, err)
	require.Empty(t, rows)
	var epoch int64
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT binding_epoch FROM document_people_state WHERE singleton=1`).Scan(&epoch))
	require.Equal(t, epochBefore+3, epoch)
}

func checkCustodiansForVersionOrdersDocumentBeforeCollectionClaims(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	run := storetest.MustIngestRun(t, s, "cli", "Synthetic custodian collection")
	node, added, err := s.IngestFile(ctx, run, s.RootID(), "record.txt", storetest.FakeHash("c1"),
		4, "text/plain", "/synthetic/record.txt", "")
	require.NoError(t, err)
	require.True(t, added)
	collection := mustSetCustodian(t, s, peoplestore.CustodianRequest{Scope: peoplestore.CustodianScope{Kind: "collection", IngestID: run.ID()},
		RawLabel: "Collection owner", Rank: "primary", Basis: "operator_assigned", IfMatchRevision: 1})
	transfer := mustSetCustodian(t, s, peoplestore.CustodianRequest{Scope: peoplestore.CustodianScope{Kind: "document", NodeID: node.ID, ContentVersionID: node.CurrentVersionID},
		RawLabel: "Transferred owner", Rank: "additional", Basis: "transfer_record", IfMatchRevision: 1})
	operator := mustSetCustodian(t, s, peoplestore.CustodianRequest{Scope: peoplestore.CustodianScope{Kind: "document", NodeID: node.ID, ContentVersionID: node.CurrentVersionID},
		RawLabel: "Operator owner", Rank: "primary", Basis: "operator_assigned", IfMatchRevision: 1})

	rows, err := s.CustodiansForVersion(ctx, node.CurrentVersionID)
	require.NoError(t, err)
	require.Equal(t, []string{operator.AssignmentID, transfer.AssignmentID, collection.AssignmentID}, []string{
		rows[0].AssignmentID, rows[1].AssignmentID, rows[2].AssignmentID,
	})
}

func TestCustodianAuthorityRejectsInvalidValuesAndReferences(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	node, version := storetest.SeedPeopleVersion(t, s)
	scope := peoplestore.CustodianScope{Kind: "document", NodeID: node, ContentVersionID: version}
	request := peoplestore.CustodianRequest{Scope: scope, RawLabel: "Owner", Rank: "primary", Basis: "operator_assigned", IfMatchRevision: 1}

	invalid := request
	invalid.RawLabel = strings.Repeat("x", 201)
	_, err := s.SetCustodian(ctx, invalid)
	require.ErrorIs(t, err, photostore.ErrInvalidPerson)
	invalid = request
	invalid.SourceRef = strings.Repeat("x", 513)
	_, err = s.SetCustodian(ctx, invalid)
	require.ErrorIs(t, err, photostore.ErrInvalidPerson)
	invalid = request
	invalid.Rank = "owner"
	_, err = s.SetCustodian(ctx, invalid)
	require.ErrorIs(t, err, photostore.ErrInvalidPerson)
	invalid = request
	invalid.Basis = "filesystem_owner"
	_, err = s.SetCustodian(ctx, invalid)
	require.ErrorIs(t, err, photostore.ErrInvalidPerson)
	invalid = request
	invalid.Scope.NodeID++
	_, err = s.SetCustodian(ctx, invalid)
	require.ErrorIs(t, err, corestore.ErrNotFound)
	invalid = request
	invalid.PersonID = "00000000-0000-4000-8000-000000000000"
	_, err = s.SetCustodian(ctx, invalid)
	require.ErrorIs(t, err, corestore.ErrNotFound)
	person := storetest.MustPerson(t, s, "Retired owner", "operator")
	mustRetirePerson(t, s, person.PersonID, person.Revision)
	invalid = request
	invalid.PersonID = person.PersonID
	_, err = s.SetCustodian(ctx, invalid)
	require.ErrorIs(t, err, photostore.ErrPersonRetired)
	_, _, err = s.Custodians(ctx, peoplestore.CustodianScope{}, false, 251, 0)
	require.ErrorIs(t, err, photostore.ErrInvalidPerson)
}

func checkResolveCustodianPreservesSenderClaimAndResolvesAlias(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	pkg, node := storetest.SeedReceivedPackage(t, s, "resolve-custodian")
	storetest.CommitReceivedLabel(t, s, pkg, node.CurrentVersionID, "CUS000010")
	recordID, err := productionstore.PackageRecordKey("VOL001.dat", 1, "DOC-A")
	require.NoError(t, err)
	assignment := mustSetCustodian(t, s, peoplestore.CustodianRequest{Scope: peoplestore.CustodianScope{Kind: "package", PackageID: pkg.PackageID,
		PackageRecordID: recordID, HasPackageRecordID: true}, RawLabel: "Sender Label", Rank: "primary",
		Basis: "package_column", SourceRef: "CUSTODIAN", IfMatchRevision: 1})
	survivor := storetest.MustPerson(t, s, "Canonical Person", "operator")
	alias := storetest.MustPerson(t, s, "Old Person", "operator")
	mustMergePersons(t, s, survivor.PersonID, alias.PersonID, "11111111-1111-4111-8111-111111111111", survivor.Revision, alias.Revision)

	resolved, err := s.ResolveCustodian(ctx, assignment.AssignmentID, alias.PersonID, assignment.Revision)
	require.NoError(t, err)
	require.Equal(t, assignment.AssignmentID, resolved.AssignmentID)
	require.Equal(t, assignment.RawLabel, resolved.RawLabel)
	require.Equal(t, assignment.Rank, resolved.Rank)
	require.Equal(t, assignment.Basis, resolved.Basis)
	require.Equal(t, assignment.SourceRef, resolved.SourceRef)
	require.Equal(t, survivor.PersonID, *resolved.PersonID)
	require.EqualValues(t, 2, resolved.Revision)
	_, err = s.ResolveCustodian(ctx, assignment.AssignmentID, survivor.PersonID, 1)
	require.ErrorIs(t, err, corestore.ErrStaleRevision)
}

func checkOperatorPackageCustodianDoesNotReplaceSenderPrimary(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	pkg, node := storetest.SeedReceivedPackage(t, s, "operator-custodian")
	storetest.CommitReceivedLabel(t, s, pkg, node.CurrentVersionID, "CUS000020")
	scope := peoplestore.CustodianScope{Kind: "package", PackageID: pkg.PackageID}
	mustSetCustodian(t, s, peoplestore.CustodianRequest{Scope: scope, RawLabel: "Sender Owner", Rank: "primary",
		Basis: "package_column", SourceRef: "CUSTODIAN", IfMatchRevision: 1})
	_, err := s.SetOperatorPackageCustodian(ctx, peoplestore.CustodianRequest{Scope: scope, RawLabel: "Operator Owner",
		Rank: "primary", Basis: "operator_assigned", SourceRef: "operator", IfMatchRevision: 1})
	require.ErrorIs(t, err, peoplestore.ErrCustodianConflict)
}

func checkPeopleByDisplayNameEvidenceVisibility(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	hidden := storetest.BrowsePhotoNode(t, s, "hidden.jpg", storetest.FakeHash("search-hidden"), "image/jpeg")
	asset := storetest.MustAssetOf(t, s, hidden.ID)
	require.NoError(t, s.SetupPhotoHidden(ctx, "synthetic-passcode"))
	storetest.MustHideAsset(t, s, asset.ID, asset.Revision, true)
	unlocked := storetest.UnlockedContext(ctx, t, s, "synthetic-passcode")
	t.Run("suppression retains visible non-blind-copy evidence", func(t *testing.T) {
		visible := storetest.BrowsePhotoNode(t, s, "suppressed-visible.jpg", storetest.FakeHash("suppressed-visible"), "image/jpeg")
		for _, tc := range []struct {
			name, role, version string
			visible             bool
		}{
			{"Visible Sender", "sender", visible.CurrentVersionID, true},
			{"Hidden Sender", "sender", hidden.CurrentVersionID, false},
			{"Blind Copy", "blind_copy", visible.CurrentVersionID, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				person := storetest.MustPerson(t, s, tc.name, "operator")
				_, err := s.AssertDocumentPerson(unlocked, photostore.PersonDocumentAssertion{ContentVersionID: tc.version, PersonID: person.PersonID, Role: tc.role, Action: "suppress", Revision: 1})
				require.NoError(t, err)
				people, _, err := s.PeopleByDisplayName(ctx, tc.name, "", "", 10, true, peoplestore.PeopleSearchOptions{})
				require.NoError(t, err)
				if !tc.visible {
					require.Empty(t, people)
					return
				}
				require.Len(t, people, 1)
				require.Equal(t, person.PersonID, people[0].PersonID)
			})
		}
	})
	t.Run("hidden-only people are skipped while paging", func(t *testing.T) {
		visible := storetest.BrowsePhotoNode(t, s, "visible.jpg", storetest.FakeHash("search-visible"), "image/jpeg")
		var hiddenOnlyID string
		var visibleIDs []string
		for _, action := range []string{"assert", "suppress", "withdrawn"} {
			for _, version := range []string{hidden.CurrentVersionID, visible.CurrentVersionID} {
				prefix := "Alex Z"
				if version == hidden.CurrentVersionID {
					prefix = "Alex A"
				}
				p := storetest.MustPerson(t, s, prefix+action+version, "operator")
				_, err := s.AssertDocumentPerson(unlocked, photostore.PersonDocumentAssertion{ContentVersionID: version, PersonID: p.PersonID, Role: "depicted", Action: action, Revision: 1})
				require.NoError(t, err)
				if version == hidden.CurrentVersionID {
					if action == "assert" {
						hiddenOnlyID = p.PersonID
					}
				} else {
					visibleIDs = append(visibleIDs, p.PersonID)
				}
			}
		}
		afterName, afterID := "", ""
		for _, id := range visibleIDs {
			page, _, err := s.PeopleByDisplayName(ctx, "Alex", afterName, afterID, 1, true, peoplestore.PeopleSearchOptions{})
			require.NoError(t, err)
			require.Len(t, page, 1)
			require.Equal(t, id, page[0].PersonID)
			afterName, afterID = page[0].DisplayNameFolded, page[0].PersonID
		}
		withHiddenPhoto, _, err := s.PeopleByDisplayName(unlocked, "Alex", "", "", 1, true, peoplestore.PeopleSearchOptions{})
		require.NoError(t, err)
		require.Len(t, withHiddenPhoto, 1)
		require.Equal(t, hiddenOnlyID, withHiddenPhoto[0].PersonID)
	})
	t.Run("visible evidence retains a hidden person", func(t *testing.T) {
		retainedHidden := storetest.MustPerson(t, s, "Hidden Ada", "operator")
		mark, err := s.MarkPersonInPhoto(unlocked, hidden.CurrentVersionID, retainedHidden.PersonID, "")
		require.NoError(t, err)
		retainedHidden = storetest.MustPersonByID(t, s, retainedHidden.PersonID)
		storetest.MustAddIdentity(t, s, retainedHidden.PersonID, retainedHidden.Revision, peoplestore.PersonIdentity{
			Kind: "email", ValueDisplay: "ada@example.test", Origin: "operator",
			EvidenceKind: "operator_assertion", EvidenceID: "visible-derived-author", Confidence: "operator_asserted",
		})
		derivedVersion := storetest.SeedDocumentPeopleEvent(t, s, "visible-person-author.txt", "d9", nil)
		derived := publishLifecycleDocumentPeople(t, s, derivedVersion.ID)
		require.Equal(t, retainedHidden.PersonID, derived.PersonID)
		locked, _, err := s.PeopleByDisplayName(ctx, "Hidden Ada", "", "", 100, true, peoplestore.PeopleSearchOptions{})
		require.NoError(t, err)
		personIDs := func(people []peoplestore.PersonSearchResult) []string {
			ids := make([]string, 0, len(people))
			for _, person := range people {
				ids = append(ids, person.PersonID)
			}
			return ids
		}
		require.Equal(t, []string{retainedHidden.PersonID}, personIDs(locked))
		all, _, err := s.PeopleByDisplayName(ctx, "Hidden Ada", "", "", 100, false, peoplestore.PeopleSearchOptions{})
		require.NoError(t, err)
		require.Equal(t, []string{retainedHidden.PersonID}, personIDs(all))
		withAccess, _, err := s.PeopleByDisplayName(unlocked, "Hidden Ada", "", "", 100, true, peoplestore.PeopleSearchOptions{})
		require.NoError(t, err)
		require.Equal(t, personIDs(locked), personIDs(withAccess))
		for _, action := range []string{"suppress", "withdrawn"} {
			mark.Action = action
			mark, err = s.AssertDocumentPerson(unlocked, mark)
			require.NoError(t, err)
			visibleDerived, _, err := s.PeopleByDisplayName(ctx, "Hidden Ada", "", "", 10, true, peoplestore.PeopleSearchOptions{})
			require.NoError(t, err)
			require.Len(t, visibleDerived, 1)
			require.Equal(t, retainedHidden.PersonID, visibleDerived[0].PersonID)
		}
	})
	for _, state := range []string{"stale", "trashed"} {
		t.Run(state, func(t *testing.T) {
			s := newStore(t)
			ctx := t.Context()
			version := storetest.SeedDocumentPeopleEvent(t, s, "retained-person.txt", "d9", nil)
			person := publishLifecycleDocumentPeople(t, s, version.ID)
			if state == "stale" {
				storetest.MustReplace(t, s, version.NodeID, corestore.UnconditionalRev, storetest.FakeHash("e9"), 1, "text/plain")
			} else {
				storetest.MustTrash(t, s, version.NodeID, corestore.UnconditionalRev)
			}
			var retained int
			require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT count(*) FROM document_people WHERE person_id=$1`, person.PersonID).Scan(&retained))
			require.Positive(t, retained)
			all, _, err := s.PeopleByDisplayName(ctx, person.DisplayName, "", "", 10, false, peoplestore.PeopleSearchOptions{})
			require.NoError(t, err)
			require.Len(t, all, 1)
			retainedVisible, _, err := s.PeopleByDisplayName(ctx, person.DisplayName, "", "", 10, true, peoplestore.PeopleSearchOptions{})
			require.NoError(t, err)
			require.Equal(t, all, retainedVisible)
		})
	}
	t.Run("document publication stages", func(t *testing.T) {
		var sensitiveID, visibleID string
		var versions []string
		for _, sensitive := range []bool{true, false} {
			address, name, seed := "visible@example.test", "Published Visible", "d1"
			if sensitive {
				address, name, seed = "sensitive@example.test", "Published Sensitive", "d2"
			}
			version := storetest.SeedDocumentPeopleEvent(t, s, seed+".txt", seed, []document.DocumentEventActorV1{{
				ActorKey: "email:" + address, Address: address, DisplayName: name,
				Claim: name, Role: "author", Sensitive: sensitive,
			}})
			input := storetest.MustPeopleInputs(t, s, version.ID)
			require.Len(t, input.Actors, 1)
			require.Equal(t, sensitive, input.Actors[0].Sensitive)
			versions = append(versions, version.ID)
		}
		for _, stage := range []string{"pending", "failed", "published"} {
			for _, versionID := range versions {
				input := storetest.MustPeopleInputs(t, s, versionID)
				switch stage {
				case "failed":
					require.NoError(t, s.MarkDocumentPeopleFailed(ctx, input, "derivation_failed"))
				case "published":
					publication := storetest.DocumentPeoplePublicationForInput(t, input)
					publication.People.Edges[0].Sensitive = input.Actors[0].Sensitive
					storetest.MustPublishPeople(t, s, publication)
					if input.Actors[0].Sensitive {
						sensitiveID = publication.People.Edges[0].PersonID
					} else {
						visibleID = publication.People.Edges[0].PersonID
					}
				}
			}
			t.Run(stage, func(t *testing.T) {
				global, _, err := s.PeopleByDisplayName(ctx, "Published", "", "", 10, false, peoplestore.PeopleSearchOptions{})
				require.NoError(t, err)
				require.Len(t, global, 2)
				browser, _, err := s.PeopleByDisplayName(ctx, "Published", "", "", 10, true, peoplestore.PeopleSearchOptions{})
				require.NoError(t, err)
				if stage != "published" {
					require.Empty(t, browser)
					return
				}
				require.Equal(t, sensitiveID, global[0].PersonID)
				require.Equal(t, "Published Sensitive", global[0].DisplayName)
				require.Equal(t, visibleID, global[1].PersonID)
				require.Len(t, browser, 1)
				require.Equal(t, visibleID, browser[0].PersonID)
			})
		}
	})
}

func checkPeopleByDisplayNameOperatorCandidateAcceptance(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	version := storetest.SeedDocumentPeopleEvent(t, s, "candidate.txt", "b2", []document.DocumentEventActorV1{{ActorKey: "name_alias:alex sensitive", DisplayName: "Alex Sensitive", Claim: "Alex Sensitive", Role: "author", Sensitive: true}})
	storetest.MustPeopleInputs(t, s, version.ID)
	candidates, _, err := s.PersonCandidates(ctx, "open", 10, 0)
	require.NoError(t, err)
	require.Len(t, candidates, 1)
	decided := storetest.MustDecideCandidate(t, s, peoplestore.CandidateDecision{CandidateID: candidates[0].CandidateID, Action: "new_person", ExpectedRevision: candidates[0].Revision})
	assertions := storetest.MustAssertions(t, s, version.ID)
	require.Len(t, assertions, 1)
	require.Equal(t, "author", assertions[0].Role)
	browser, _, err := s.PeopleByDisplayName(ctx, "Alex Sensitive", "", "", 10, true, peoplestore.PeopleSearchOptions{})
	require.NoError(t, err)
	require.Len(t, browser, 1)
	require.Equal(t, decided.DecidedPersonID, browser[0].PersonID)
}

func checkPeopleByDisplayNameMatchesWordPrefixes(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	for _, name := range []string{"John Smith", "Smith Jones", "Alice Smith", "Grace Hopper", "GRACE Murray Hopper", "Straße", "STRASSE", "Rate %_One"} {
		storetest.MustPerson(t, s, name, "operator")
	}
	page, _, err := s.PeopleByDisplayName(ctx, "Smith", "", "", 1, false, peoplestore.PeopleSearchOptions{})
	require.NoError(t, err)
	require.Equal(t, "Alice Smith", page[0].DisplayName)
	next, _, err := s.PeopleByDisplayName(ctx, "Smith", page[0].DisplayNameFolded, page[0].PersonID, 10, false, peoplestore.PeopleSearchOptions{})
	require.NoError(t, err)
	require.Equal(t, []string{"John Smith", "Smith Jones"}, []string{next[0].DisplayName, next[1].DisplayName})
	literal, _, err := s.PeopleByDisplayName(ctx, "%_", "", "", 10, false, peoplestore.PeopleSearchOptions{})
	require.NoError(t, err)
	require.Len(t, literal, 1)
	require.Equal(t, "Rate %_One", literal[0].DisplayName)
	for _, query := range []string{"grace", "strasse"} {
		first, _, err := s.PeopleByDisplayName(ctx, query, "", "", 1, false, peoplestore.PeopleSearchOptions{})
		require.NoError(t, err)
		require.Len(t, first, 1)
		second, _, err := s.PeopleByDisplayName(ctx, query, first[0].DisplayNameFolded, first[0].PersonID, 10, false, peoplestore.PeopleSearchOptions{})
		require.NoError(t, err)
		require.Len(t, second, 1)
		if query == "grace" {
			require.Equal(t, "Grace Hopper", first[0].DisplayName)
			require.Equal(t, "GRACE Murray Hopper", second[0].DisplayName)
		} else {
			require.Equal(t, "strasse", first[0].DisplayNameFolded)
			require.Equal(t, "strasse", second[0].DisplayNameFolded)
			require.ElementsMatch(t, []string{"Straße", "STRASSE"}, []string{first[0].DisplayName, second[0].DisplayName})
		}
	}
}

func checkPeopleSearchIdentityLabelsRespectEvidenceVisibility(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	visible := storetest.BrowsePhotoNode(t, s, "identity-visible.jpg", storetest.FakeHash("identity-visible"), "image/jpeg")
	hidden := storetest.BrowsePhotoNode(t, s, "identity-hidden.jpg", storetest.FakeHash("identity-hidden"), "image/jpeg")
	require.NoError(t, s.SetupPhotoHidden(ctx, "synthetic-passcode"))
	asset := storetest.MustAssetOf(t, s, hidden.ID)
	storetest.MustHideAsset(t, s, asset.ID, asset.Revision, true)
	unlocked := storetest.UnlockedContext(ctx, t, s, "synthetic-passcode")
	for index, test := range []struct {
		name, kind, value, origin, scopeKind, scopeValue, expected string
		sensitive, hidden                                          bool
		additional                                                 []peoplestore.PersonIdentity
	}{
		{name: "identity order", kind: "phone", value: "+12025550123", origin: "operator", expected: "a@example.test", additional: []peoplestore.PersonIdentity{
			{Kind: "email", ValueDisplay: "z@example.test", Origin: "operator", EvidenceKind: "operator_assertion", EvidenceID: "label-order", Confidence: "operator_asserted"},
			{Kind: "email", ValueDisplay: "a@example.test", Origin: "operator", EvidenceKind: "operator_assertion", EvidenceID: "label-order", Confidence: "operator_asserted"},
		}},
		{name: "visible", kind: "email", value: "visible@example.test", origin: "derived", expected: "visible@example.test"},
		{name: "unsupported", kind: "email", value: "unsupported@example.test", origin: "derived"},
		{name: "sensitive", kind: "email", value: "sensitive@example.test", origin: "derived", sensitive: true},
		{name: "hidden", kind: "email", value: "hidden@example.test", origin: "derived", hidden: true},
		{name: "phone", kind: "phone", value: "+12025550123", origin: "operator", expected: "+12025550123"},
		{name: "handle", kind: "handle", value: "chat/user-a", origin: "operator", scopeKind: "workspace", scopeValue: "example", expected: "chat/user-a (workspace: example)"},
		{name: "unscoped", kind: "handle", value: "chat/user-a", origin: "operator"},
	} {
		t.Run(test.name, func(t *testing.T) {
			person := storetest.MustPerson(t, s, "Alex "+test.name, "operator")
			storetest.MustAssertPerson(t, s, photostore.PersonDocumentAssertion{ContentVersionID: visible.CurrentVersionID, PersonID: person.PersonID, Role: "depicted", Action: "assert", Revision: 1})
			person = storetest.MustPersonByID(t, s, person.PersonID)
			storetest.MustAddIdentity(t, s, person.PersonID, person.Revision, peoplestore.PersonIdentity{
				Kind: test.kind, ValueDisplay: test.value, Origin: test.origin, ScopeKind: test.scopeKind, ScopeValue: test.scopeValue,
				EvidenceKind: "source_metadata", EvidenceID: "identity-source", Confidence: "exact_identifier",
			})
			for _, identity := range test.additional {
				person.Revision++
				storetest.MustAddIdentity(t, s, person.PersonID, person.Revision, identity)
			}
			if test.name != "unsupported" && test.origin != "operator" {
				version := storetest.SeedDocumentPeopleEvent(t, s, test.name+".txt", fmt.Sprintf("d%x", index), []document.DocumentEventActorV1{{
					ActorKey: test.kind + ":" + test.value, Address: test.value, DisplayName: person.DisplayName,
					Claim: person.DisplayName, Role: "author", Sensitive: test.sensitive,
				}})
				if test.hidden {
					asset, err := s.PhotoAssetForNode(unlocked, hidden.ID)
					require.NoError(t, err)
					_, err = s.AttachPhotoFile(unlocked, asset.ID, asset.Revision, version.NodeID, photostore.PhotoRoleSidecar, &asset.Files[0].ID)
					require.NoError(t, err)
				}
				if test.sensitive {
					storetest.MustAssertPerson(t, s, photostore.PersonDocumentAssertion{ContentVersionID: version.ID, PersonID: person.PersonID, Role: "recipient", Action: "assert", Revision: 1})
				}
				input := storetest.MustPeopleInputs(t, s, version.ID)
				publication := storetest.DocumentPeoplePublicationForInput(t, input)
				publication.People.Edges[0].Sensitive = test.sensitive
				if test.sensitive {
					assertion := input.Assertions[0]
					publication.People.Edges = append(publication.People.Edges, document.DocumentPersonEdgeV1{
						PersonID: person.PersonID, Role: assertion.Role, EvidenceKind: "operator_assertion", EvidenceID: assertion.AssertionID,
						Basis: "operator_assigned", Confidence: "operator_asserted", ClaimCount: 1,
					})
				}
				storetest.MustPublishPeople(t, s, publication)
			}
			for _, options := range []peoplestore.PeopleSearchOptions{{}, {PhotoSummary: true}, {RecentFirst: true}, {PhotoSummary: true, RecentFirst: true}} {
				page, _, err := s.PeopleByDisplayName(ctx, person.DisplayName, "", "", 10, true, options)
				require.NoError(t, err)
				require.Len(t, page, 1)
				require.Equal(t, test.expected, page[0].IdentityLabel)
				if test.hidden {
					page, _, err = s.PeopleByDisplayName(unlocked, person.DisplayName, "", "", 10, true, options)
					require.NoError(t, err)
					require.Equal(t, test.value, page[0].IdentityLabel)
				}
			}
		})
	}
}
