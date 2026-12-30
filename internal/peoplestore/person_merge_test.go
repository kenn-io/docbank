package peoplestore_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

func TestSplitRequiresExplicitMembership(t *testing.T) {
	t.Parallel()
	request := peoplestore.PersonSplitRequest{PersonID: "00000000-0000-4000-8000-000000000001",
		OperationID: "00000000-0000-4000-8000-000000000002", Revision: 1}
	require.ErrorIs(t, peoplestore.ValidatePersonSplitRequest(request), photostore.ErrInvalidPerson)
	request.IdentityIDs = []string{"00000000-0000-4000-8000-000000000003"}
	require.NoError(t, peoplestore.ValidatePersonSplitRequest(request))
	request.IdentityIDs = append(request.IdentityIDs, request.IdentityIDs[0])
	require.Error(t, peoplestore.ValidatePersonSplitRequest(request))
}

func checkMergePersonsDeduplicatesAliasesAndReplaysReceipt(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	survivor := storetest.MustPerson(t, s, "Ada", "operator")
	absorbed := storetest.MustPerson(t, s, "A. Lovelace", "operator")
	survivor, _ = storetest.AddTestPersonIdentity(t, s, survivor, "name_alias", "Ada", "survivor-alias")
	absorbed, absorbedAlias := storetest.AddTestPersonIdentity(t, s, absorbed, "name_alias", "ADA", "absorbed-alias")
	operationID := uuid.NewString()
	receipt := mustMergePersons(t, s, survivor.PersonID, absorbed.PersonID, operationID, survivor.Revision, absorbed.Revision)
	require.Contains(t, receipt.Moved.IdentityIDs, absorbedAlias.IdentityID)
	require.Equal(t, []peoplestore.PersonMergeDeduplicatedIdentity{{
		IdentityID: absorbedAlias.IdentityID, Kind: "name_alias", ValueNormalized: "ada", ValueDisplay: "ADA",
		Normalization: "casefold", Origin: "operator", EvidenceKind: "operator_assertion",
		EvidenceID: "absorbed-alias", Confidence: "operator_asserted", RecordedAt: absorbedAlias.RecordedAt,
		RetainedIdentityID: survivorAliasID(t, s, survivor.PersonID),
	}}, receipt.Moved.DeduplicatedIdentities)
	resolved, through, err := s.PersonByID(t.Context(), absorbed.PersonID)
	require.NoError(t, err)
	require.Equal(t, survivor.PersonID, resolved.PersonID)
	require.Equal(t, absorbed.PersonID, through)
	replayed := mustMergePersons(t, s, survivor.PersonID, absorbed.PersonID, operationID, survivor.Revision, absorbed.Revision)
	require.Equal(t, receipt, replayed)
	_, err = s.MergePersons(t.Context(), survivor.PersonID, absorbed.PersonID, operationID, survivor.Revision+1, absorbed.Revision)
	require.ErrorIs(t, err, peoplestore.ErrPersonMergeConflict)
}

func TestMergePersonsPreservesDuplicateAssertionTimeAndRevision(t *testing.T) {
	t.Parallel()
	for _, evidence := range []string{"whole photo", "face"} {
		t.Run(evidence, func(t *testing.T) {
			s := storetest.New(t)
			ctx := t.Context()
			survivor := storetest.MustPerson(t, s, "Survivor", "operator")
			absorbed := storetest.MustPerson(t, s, "Absorbed", "operator")
			duplicate := storetest.BrowsePhotoNode(t, s, "duplicate.jpg", storetest.FakeHash("duplicate-evidence"), "image/jpeg")
			keptAssertion := storetest.MustMarkPerson(t, s, duplicate.CurrentVersionID, survivor.PersonID, "")
			absorbedAssertion := storetest.MustMarkPerson(t, s, duplicate.CurrentVersionID, absorbed.PersonID, "")
			for assertionID, recordedAt := range map[string]string{
				keptAssertion.AssertionID:     "2026-01-01T00:00:00.000000000Z",
				absorbedAssertion.AssertionID: "2026-03-01T00:00:00.000000000Z",
			} {
				storetest.MustExec(t, s.DB, `UPDATE person_document_assertions SET recorded_at=$1 WHERE assertion_id=$2`, recordedAt, assertionID)
			}
			var face processingstore.PhotoFace
			if evidence == "face" {
				face = storetest.MustPhotoFace(t, s, duplicate.CurrentVersionID, uuid.NewString(), document.FaceBox{Width: .2, Height: .2}, absorbed.PersonID)
			}
			mustMergePersons(t, s, survivor.PersonID, absorbed.PersonID, uuid.NewString(), survivor.Revision, absorbed.Revision)
			merged := storetest.MustAssertions(t, s, duplicate.CurrentVersionID)
			require.Len(t, merged, 1)
			require.Equal(t, "2026-01-01T00:00:00.000000000Z", merged[0].RecordedAt)
			require.Equal(t, keptAssertion.Revision, merged[0].Revision)
			after, _, err := s.PeopleByDisplayName(ctx, "Survivor", "", "", 10, true, peoplestore.PeopleSearchOptions{RecentFirst: true})
			require.NoError(t, err)
			require.Len(t, after, 1)
			require.Equal(t, "2026-01-01T00:00:00.000000000Z", after[0].RecentRank)
			if evidence == "face" {
				faces, _ := storetest.MustFacesOf(t, s, duplicate.CurrentVersionID)
				require.Len(t, faces, 1)
				require.Equal(t, face.FaceID, faces[0].FaceID)
				require.Equal(t, keptAssertion.AssertionID, faces[0].AssertionID)
			}
		})
	}
}

func checkMergePersonsRejectsMovedRecordsBeyondReceiptLimit(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	nodeID, versionID := storetest.SeedPeopleVersion(t, s)
	survivor := storetest.MustPerson(t, s, "Ada", "operator")
	absorbed := storetest.MustPerson(t, s, "A. Lovelace", "operator")
	// Each UUID-length assignment ID takes 38 receipt bytes with its quotes.
	storetest.MustExec(t, s.DB, `WITH RECURSIVE seq(value) AS (
		VALUES(1) UNION ALL SELECT value+1 FROM seq WHERE value<$1
	) INSERT INTO custodian_assignments(assignment_id,scope_kind,node_id,content_version_id,person_id,raw_label,raw_label_folded,rank,basis,source_ref,recorded_at)
	SELECT '00000000-0000-4000-8000-' || substr('000000000000' || CAST(value AS TEXT),length(CAST(value AS TEXT))+1,12),'document',$2,$3,$4,'Synthetic','synthetic','additional','operator_assigned','test',$5 FROM seq`,
		document.MaxPersonMergeMovedBytes/38+1, nodeID, versionID, absorbed.PersonID, corestore.NowRFC3339())
	operationID := uuid.NewString()
	_, err := s.MergePersons(t.Context(), survivor.PersonID, absorbed.PersonID, operationID, survivor.Revision, absorbed.Revision)
	require.ErrorIs(t, err, peoplestore.ErrPersonMergeTooLarge)
	resolved, through, err := s.PersonByID(t.Context(), absorbed.PersonID)
	require.NoError(t, err)
	require.Equal(t, absorbed.PersonID, resolved.PersonID)
	require.Empty(t, through, "a rejected merge leaves the absorbed person in place")
}

func checkMergeReceiptKeepsExternalTupleComponentsDistinct(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	survivor := storetest.MustPerson(t, s, "Survivor", "operator")
	absorbed := storetest.MustPerson(t, s, "Absorbed", "operator")
	mustLinkIdentity(t, s, peoplestore.PersonExternalIdentity{PersonID: absorbed.PersonID,
		System: "msgvault", ArchiveID: "archive/part", UID: "uid/part", UIDKind: "vcard_uid", UIDState: "current"}, absorbed.Revision)
	absorbed = storetest.MustPersonByID(t, s, absorbed.PersonID)
	operationID := uuid.NewString()
	receipt := mustMergePersons(t, s, survivor.PersonID, absorbed.PersonID, operationID, survivor.Revision, absorbed.Revision)
	require.Equal(t, []peoplestore.PersonExternalUID{{System: "msgvault", ArchiveID: "archive/part", UID: "uid/part"}}, receipt.Moved.ExternalUIDs)
}

func survivorAliasID(t *testing.T, s *store.Store, personID string) string {
	t.Helper()
	identities, err := s.PersonIdentities(t.Context(), personID)
	require.NoError(t, err)
	require.Len(t, identities, 1)
	return identities[0].IdentityID
}

func checkMergePersonsRejectsConflictingCurrentExternalUIDs(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	left := storetest.MustPerson(t, s, "Left", "operator")
	right := storetest.MustPerson(t, s, "Right", "operator")
	for person, uid := range map[photostore.Person]string{left: "left", right: "right"} {
		mustLinkIdentity(t, s, peoplestore.PersonExternalIdentity{PersonID: person.PersonID, System: "msgvault",
			ArchiveID: "synthetic", UID: uid, UIDKind: "vcard_uid", UIDState: "current"}, person.Revision)
	}
	left = storetest.MustPersonByID(t, s, left.PersonID)
	right = storetest.MustPersonByID(t, s, right.PersonID)
	operationID := uuid.NewString()
	_, err := s.MergePersons(t.Context(), left.PersonID, right.PersonID, operationID, left.Revision, right.Revision)
	require.ErrorIs(t, err, peoplestore.ErrPersonMergeConflict)
}

func checkMergePersonsPreservesExternalUIDTransitions(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	for _, test := range []struct {
		name, survivorUID, absorbedUID string
		multihop                       bool
	}{
		{"direct", "current", "retired", false},
		{"multihop to survivor", "current", "retired", true},
		{"multihop to absorbed", "retired", "current", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := newStore(t)
			survivor := storetest.MustPerson(t, s, "Ada", "operator")
			absorbed := storetest.MustPerson(t, s, "Ada Old", "operator")
			for person, uid := range map[photostore.Person]string{survivor: test.survivorUID, absorbed: test.absorbedUID} {
				mustLinkIdentity(t, s, peoplestore.PersonExternalIdentity{PersonID: person.PersonID, System: "msgvault",
					ArchiveID: "synthetic", UID: uid, UIDKind: "vcard_uid", UIDState: "current"}, person.Revision)
			}
			if test.multihop {
				require.NoError(t, s.RecordExternalUIDAliases(t.Context(), "msgvault", "synthetic", "middle", []string{"retired"}))
				require.NoError(t, s.RecordExternalUIDAliases(t.Context(), "msgvault", "synthetic", "current", []string{"middle"}))
			} else {
				require.NoError(t, s.RecordExternalUIDAliases(t.Context(), "msgvault", "synthetic", "current", []string{"retired"}))
			}
			survivor = storetest.MustPersonByID(t, s, survivor.PersonID)
			absorbed = storetest.MustPersonByID(t, s, absorbed.PersonID)
			operationID := uuid.NewString()
			mustMergePersons(t, s, survivor.PersonID, absorbed.PersonID, operationID, survivor.Revision, absorbed.Revision)
			identities, err := s.PersonExternalIdentities(t.Context(), survivor.PersonID)
			require.NoError(t, err)
			require.Len(t, identities, 2)
			states := map[string]string{}
			for _, identity := range identities {
				states[identity.UID] = identity.UIDState
			}
			require.Equal(t, "current", states["current"])
			require.Equal(t, "retired", states["retired"])
		})
	}
}

func checkMergePersonsRewritesAliasChainsToOneHop(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	first := storetest.MustPerson(t, s, "First", "operator")
	second := storetest.MustPerson(t, s, "Second", "operator")
	third := storetest.MustPerson(t, s, "Third", "operator")
	operationID := uuid.NewString()
	mustMergePersons(t, s, second.PersonID, first.PersonID, operationID, second.Revision, first.Revision)
	second = storetest.MustPersonByID(t, s, second.PersonID)
	operationID = uuid.NewString()
	mustMergePersons(t, s, third.PersonID, second.PersonID, operationID, third.Revision, second.Revision)
	resolved, through, err := s.PersonByID(t.Context(), first.PersonID)
	require.NoError(t, err)
	require.Equal(t, third.PersonID, resolved.PersonID)
	require.Equal(t, first.PersonID, through)
}

func checkSplitPersonMovesOnlyExplicitIdentitiesAndReplays(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	source := storetest.MustPerson(t, s, "Ada", "operator")
	source, first := storetest.AddTestPersonIdentity(t, s, source, "email", "Ada@example.test", "first")
	source, second := storetest.AddTestPersonIdentity(t, s, source, "email", "other@example.test", "second")
	operationID := uuid.NewString()
	request := peoplestore.PersonSplitRequest{PersonID: source.PersonID, OperationID: operationID, DisplayName: "Ada Two",
		Revision: source.Revision, IdentityIDs: []string{second.IdentityID}}
	receipt := storetest.MustSplitPerson(t, s, request)
	require.Equal(t, []string{second.IdentityID}, receipt.MovedIdentityIDs)
	remaining, err := s.PersonIdentities(t.Context(), source.PersonID)
	require.NoError(t, err)
	require.Len(t, remaining, 1)
	require.Equal(t, first.IdentityID, remaining[0].IdentityID)
	moved, err := s.PersonIdentities(t.Context(), receipt.NewPersonID)
	require.NoError(t, err)
	require.Len(t, moved, 1)
	replayed := storetest.MustSplitPerson(t, s, request)
	require.Equal(t, receipt, replayed)
	request.AssignmentIDs = []string{}
	request.External = []peoplestore.PersonExternalUID{}
	replayed = storetest.MustSplitPerson(t, s, request)
	require.Equal(t, receipt, replayed)
}

func checkSplitPersonMovesCustodianAndExternalUID(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	source := storetest.MustPerson(t, s, "Source", "operator")
	external := mustLinkIdentity(t, s, peoplestore.PersonExternalIdentity{PersonID: source.PersonID,
		System: "msgvault", ArchiveID: "example-archive", UID: "split-uid", UIDKind: "vcard_uid", UIDState: "current"}, source.Revision)
	nodeID, versionID := storetest.SeedPeopleVersion(t, s)
	assignment := mustSetCustodian(t, s, peoplestore.CustodianRequest{
		Scope:    peoplestore.CustodianScope{Kind: "document", NodeID: nodeID, ContentVersionID: versionID},
		PersonID: source.PersonID, RawLabel: "Source", Rank: "primary", Basis: "operator_assigned", IfMatchRevision: 1,
	})
	source = storetest.MustPersonByID(t, s, source.PersonID)
	operationID := uuid.NewString()
	request := peoplestore.PersonSplitRequest{PersonID: source.PersonID, OperationID: operationID, DisplayName: "Split",
		Revision: source.Revision, IdentityIDs: []string{}, AssignmentIDs: []string{assignment.AssignmentID}, External: []peoplestore.PersonExternalUID{{System: external.System, ArchiveID: external.ArchiveID, UID: external.UID}}}
	receipt := storetest.MustSplitPerson(t, s, request)
	resolved, err := s.ResolveExternalPersonUID(ctx, external.System, external.ArchiveID, external.UID)
	require.NoError(t, err)
	require.Equal(t, receipt.NewPersonID, resolved.PersonID)
	assignments, err := s.CustodiansForVersion(ctx, versionID)
	require.NoError(t, err)
	require.Len(t, assignments, 1)
	require.Equal(t, receipt.NewPersonID, *assignments[0].PersonID)
	require.ErrorIs(t, s.RetireCustodian(ctx, assignment.AssignmentID, assignment.Revision), corestore.ErrStaleRevision)
	// Rebuild the selector from the identity after its owner and timestamps changed.
	moved, err := s.PersonExternalIdentities(ctx, receipt.NewPersonID)
	require.NoError(t, err)
	require.Len(t, moved, 1)
	request.External = []peoplestore.PersonExternalUID{{System: moved[0].System, ArchiveID: moved[0].ArchiveID, UID: moved[0].UID}}
	replayed := storetest.MustSplitPerson(t, s, request)
	require.Equal(t, receipt, replayed)
	request.External[0].UID = "different-uid"
	_, err = s.SplitPerson(ctx, request)
	require.ErrorIs(t, err, peoplestore.ErrPersonMergeConflict)
	// Merging the split person back must fence the assignment a second time.
	source = storetest.MustPersonByID(t, s, source.PersonID)
	operationID = uuid.NewString()
	mustMergePersons(t, s, source.PersonID, receipt.NewPersonID, operationID, source.Revision, 1)
	require.ErrorIs(t, s.RetireCustodian(ctx, assignment.AssignmentID, assignments[0].Revision), corestore.ErrStaleRevision)
}

func checkPersonSplitMissingAssertion(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	p := storetest.MustPerson(t, s, "Ada", "operator")
	_, err := s.SplitPerson(t.Context(), peoplestore.PersonSplitRequest{PersonID: p.PersonID, OperationID: uuid.NewString(), DisplayName: "Grace", Revision: p.Revision, AssertionIDs: []string{uuid.NewString()}})
	require.ErrorIs(t, err, peoplestore.ErrPersonMergeConflict)
}

func checkMergePersonsPreservesKeyFace(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)

	survivor := storetest.MustPerson(t, s, "Survivor", "operator")
	absorbed := storetest.MustPerson(t, s, "Absorbed", "operator")
	node := storetest.BrowsePhotoNode(t, s, "portrait.jpg", storetest.FakeHash("portrait"), "image/jpeg")
	storetest.MustPhotoFace(t, s, node.CurrentVersionID, uuid.NewString(), document.FaceBox{X: .1, Width: .5, Height: .5}, survivor.PersonID)
	key := storetest.MustPhotoFace(t, s, node.CurrentVersionID, uuid.NewString(), document.FaceBox{X: .7, Width: .1, Height: .1}, absorbed.PersonID)
	absorbed = storetest.MustPersonByID(t, s, absorbed.PersonID)
	storetest.MustDecideFace(t, s, node.CurrentVersionID, photostore.PhotoFaceDecisionRequest{Action: "key", Revision: key.Revision, PersonID: absorbed.PersonID, PersonRevision: absorbed.Revision, FaceID: key.FaceID})
	absorbed = storetest.MustPersonByID(t, s, absorbed.PersonID)
	survivor = storetest.MustPersonByID(t, s, survivor.PersonID)
	mustMergePersons(t, s, survivor.PersonID, absorbed.PersonID, uuid.NewString(), survivor.Revision, absorbed.Revision)
	detail := storetest.MustPersonDetail(t, s, survivor.PersonID, photostore.PersonAssertionPage{})
	require.Equal(t, key.FaceID, detail.KeyFaceID)
}
