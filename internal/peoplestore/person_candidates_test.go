package peoplestore_test

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

func checkOpenPersonCandidateReplaysDecisionAndSeparatesNewEvidence(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	_, versionID := storetest.SeedPeopleVersion(t, s)
	firstInput := storetest.CandidateForTest(t, "name_alias:ada", "Ada", "", []photostore.PersonCandidateOccurrence{
		{ContentVersionID: versionID, Role: "sender", EvidenceKind: "email_generation", EvidenceID: "claim-b"},
		{ContentVersionID: versionID, Role: "author", EvidenceKind: "source_metadata", EvidenceID: "claim-a"},
		{ContentVersionID: versionID, Role: "author", EvidenceKind: "source_metadata", EvidenceID: "claim-a"},
	})
	first := storetest.OpenCandidateForTest(t, s, firstInput)
	require.EqualValues(t, 2, first.OccurrenceCount)

	decided := storetest.MustDecideCandidate(t, s, peoplestore.CandidateDecision{
		CandidateID: first.CandidateID, Action: "reject", ExpectedRevision: first.Revision,
	})
	require.Equal(t, "rejected", decided.State)

	replayed := storetest.OpenCandidateForTest(t, s, firstInput)
	require.Equal(t, decided.CandidateID, replayed.CandidateID)
	require.Equal(t, "rejected", replayed.State)
	require.EqualValues(t, 2, replayed.OccurrenceCount)

	secondInput := storetest.CandidateForTest(t, "name_alias:ada", "Ada", "", []photostore.PersonCandidateOccurrence{{
		ContentVersionID: versionID, Role: "author", EvidenceKind: "source_metadata", EvidenceID: "claim-new",
	}})
	second := storetest.OpenCandidateForTest(t, s, secondInput)
	require.NotEqual(t, first.CandidateID, second.CandidateID)
	require.NotEqual(t, first.EvidenceSHA256, second.EvidenceSHA256)
	require.Equal(t, "open", second.State)

	open, total, err := s.PersonCandidates(t.Context(), "open", 10, 0)
	require.NoError(t, err)
	require.EqualValues(t, 1, total)
	require.Equal(t, []string{second.CandidateID}, []string{open[0].CandidateID})
	rejected, total, err := s.PersonCandidates(t.Context(), "rejected", 10, 0)
	require.NoError(t, err)
	require.EqualValues(t, 1, total)
	require.Equal(t, []string{first.CandidateID}, []string{rejected[0].CandidateID})
}

func checkDecidePersonCandidateLinksOnlyCapturedOccurrences(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	_, capturedVersion := storetest.SeedPeopleVersion(t, s)
	_, unrelatedVersion := storetest.SeedPeopleVersion(t, s)
	person := storetest.MustPerson(t, s, "Ada Lovelace", "operator")
	candidate := storetest.OpenCandidateForTest(t, s, storetest.CandidateForTest(t, "name_alias:ada lovelace", "Ada Lovelace", person.PersonID, []photostore.PersonCandidateOccurrence{{
		ContentVersionID: capturedVersion, Role: "author", EvidenceKind: "source_metadata", EvidenceID: "author-claim",
	}}))

	decided := storetest.MustDecideCandidate(t, s, peoplestore.CandidateDecision{
		CandidateID: candidate.CandidateID, Action: "link", PersonID: person.PersonID,
		ExpectedRevision: candidate.Revision,
	})
	require.Equal(t, "linked", decided.State)
	require.Equal(t, person.PersonID, decided.DecidedPersonID)

	assertions := storetest.MustAssertions(t, s, capturedVersion)
	require.Len(t, assertions, 1)
	require.Equal(t, person.PersonID, assertions[0].PersonID)
	require.Equal(t, "author", assertions[0].Role)
	require.Equal(t, "assert", assertions[0].Action)
	unrelated := storetest.MustAssertions(t, s, unrelatedVersion)
	require.Empty(t, unrelated)

	_, err := s.DecidePersonCandidate(t.Context(), nil, peoplestore.CandidateDecision{
		CandidateID: candidate.CandidateID, Action: "reject", ExpectedRevision: candidate.Revision,
	})
	require.ErrorIs(t, err, peoplestore.ErrPersonCandidateDecided)
}

func TestDocumentCandidateLinkHonorsVisiblePeopleScope(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	_, version := storetest.SeedPeopleVersion(t, s)
	person := storetest.MustPerson(t, s, "Ada", "operator")
	photo := storetest.BrowsePhotoNode(t, s, "hidden.jpg", storetest.FakeHash("a1"), "image/jpeg")
	storetest.MustMarkPerson(t, s, photo.CurrentVersionID, person.PersonID, "")
	asset := storetest.MustAssetOf(t, s, photo.ID)
	require.NoError(t, s.SetupPhotoHidden(ctx, "synthetic-passcode"))
	storetest.MustHideAsset(t, s, asset.ID, asset.Revision, true)
	candidate := storetest.OpenCandidateForTest(t, s, storetest.CandidateForTest(t, "name_alias:ada", "Ada", "", []photostore.PersonCandidateOccurrence{{
		ContentVersionID: version, Role: "author", EvidenceKind: "source_metadata", EvidenceID: "author-claim",
	}}))
	decision := peoplestore.CandidateDecision{CandidateID: candidate.CandidateID, ExpectedRevision: candidate.Revision, Action: "link", PersonID: person.PersonID}
	_, err := s.DecidePersonCandidate(peoplestore.WithVisiblePeopleOnly(ctx), nil, decision)
	require.ErrorIs(t, err, corestore.ErrNotFound)
	assertions := storetest.MustAssertions(t, s, version)
	require.Empty(t, assertions)
	linked := storetest.MustDecideCandidate(t, s, decision)
	require.Equal(t, person.PersonID, linked.DecidedPersonID)
	assertions = storetest.MustAssertions(t, s, version)
	require.Len(t, assertions, 1)
	require.Equal(t, person.PersonID, assertions[0].PersonID)
}

func checkDecidePersonCandidateCreatesCuratedPersonAtomically(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	_, versionID := storetest.SeedPeopleVersion(t, s)
	candidate := storetest.OpenCandidateForTest(t, s, storetest.CandidateForTest(t, "name_alias:grace hopper", "Grace Hopper", "", []photostore.PersonCandidateOccurrence{{
		ContentVersionID: versionID, Role: "author", EvidenceKind: "source_metadata", EvidenceID: "author-claim",
	}}))

	_, err := s.DecidePersonCandidate(t.Context(), nil, peoplestore.CandidateDecision{
		CandidateID: candidate.CandidateID, Action: "new_person", ExpectedRevision: candidate.Revision + 1,
	})
	require.ErrorIs(t, err, corestore.ErrStaleRevision)

	decided := storetest.MustDecideCandidate(t, s, peoplestore.CandidateDecision{
		CandidateID: candidate.CandidateID, Action: "new_person", ExpectedRevision: candidate.Revision,
	})
	require.NotEmpty(t, decided.DecidedPersonID)
	person := storetest.MustPersonByID(t, s, decided.DecidedPersonID)
	require.Equal(t, "Grace Hopper", person.DisplayName)
	require.Equal(t, "operator", person.Origin)
	require.Equal(t, "curated", person.State)
	assertions := storetest.MustAssertions(t, s, versionID)
	require.Len(t, assertions, 1)
	require.Equal(t, person.PersonID, assertions[0].PersonID)
}

func checkCandidateDecisionsAdvanceBindingEpochEvenWithoutNewAssertions(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	t.Run("reject", func(t *testing.T) {
		s := newStore(t)
		_, versionID := storetest.SeedPeopleVersion(t, s)
		candidate := storetest.OpenCandidateForTest(t, s, storetest.CandidateForTest(t, "name_alias:rejected", "Rejected", "", []photostore.PersonCandidateOccurrence{{
			ContentVersionID: versionID, Role: "author", EvidenceKind: "source_metadata", EvidenceID: "rejected-claim",
		}}))
		var epochBefore int64
		require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT binding_epoch FROM document_people_state WHERE singleton=1`).Scan(&epochBefore))
		storetest.MustDecideCandidate(t, s, peoplestore.CandidateDecision{
			CandidateID: candidate.CandidateID, Action: "reject", ExpectedRevision: candidate.Revision,
		})
		assertCandidateDecisionEpoch(t, s, epochBefore)
	})

	t.Run("existing assertion", func(t *testing.T) {
		s := newStore(t)
		_, versionID := storetest.SeedPeopleVersion(t, s)
		person := storetest.MustPerson(t, s, "Existing Person", "operator")
		storetest.MustAssertPerson(t, s, photostore.PersonDocumentAssertion{
			ContentVersionID: versionID, PersonID: person.PersonID, Role: "author", Action: "assert", Revision: 1,
		})
		candidate := storetest.OpenCandidateForTest(t, s, storetest.CandidateForTest(t, "name_alias:existing", "Existing Person", person.PersonID, []photostore.PersonCandidateOccurrence{{
			ContentVersionID: versionID, Role: "author", EvidenceKind: "source_metadata", EvidenceID: "existing-claim",
		}}))
		var epochBefore int64
		require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT binding_epoch FROM document_people_state WHERE singleton=1`).Scan(&epochBefore))
		storetest.MustDecideCandidate(t, s, peoplestore.CandidateDecision{
			CandidateID: candidate.CandidateID, Action: "link", PersonID: person.PersonID,
			ExpectedRevision: candidate.Revision,
		})
		assertCandidateDecisionEpoch(t, s, epochBefore)
	})

	t.Run("pruned evidence", func(t *testing.T) {
		s := newStore(t)
		nodeID, versionID := storetest.SeedPeopleVersion(t, s)
		candidate := storetest.OpenCandidateForTest(t, s, storetest.CandidateForTest(t, "name_alias:pruned", "Pruned", "", []photostore.PersonCandidateOccurrence{{
			ContentVersionID: versionID, Role: "author", EvidenceKind: "source_metadata", EvidenceID: "pruned-claim",
		}}))
		storetest.MustExec(t, s.DB, `DELETE FROM nodes WHERE id=$1`, nodeID)
		var epochBefore int64
		require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT binding_epoch FROM document_people_state WHERE singleton=1`).Scan(&epochBefore))
		decided := storetest.MustDecideCandidate(t, s, peoplestore.CandidateDecision{
			CandidateID: candidate.CandidateID, Action: "reject", ExpectedRevision: candidate.Revision,
		})
		require.Equal(t, "rejected", decided.State)
		var epoch int64
		require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT binding_epoch FROM document_people_state WHERE singleton=1`).Scan(&epoch))
		require.Equal(t, epochBefore+1, epoch)
	})
}

func assertCandidateDecisionEpoch(t *testing.T, s *store.Store, epochBefore int64) {
	t.Helper()
	var epoch int64
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT binding_epoch FROM document_people_state WHERE singleton=1`).Scan(&epoch))
	require.Equal(t, epochBefore+1, epoch)
}

func checkAssertDocumentPersonUsesRevisionFence(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	_, versionID := storetest.SeedPeopleVersion(t, s)
	person := storetest.MustPerson(t, s, "Records Team", "operator")

	created := storetest.MustAssertPerson(t, s, photostore.PersonDocumentAssertion{
		ContentVersionID: versionID, PersonID: person.PersonID, Role: "custodian",
		Action: "assert", Note: "Reviewed source", Revision: 1,
	})
	require.NotEmpty(t, created.AssertionID)
	require.EqualValues(t, 1, created.Revision)

	updated := storetest.MustAssertPerson(t, s, photostore.PersonDocumentAssertion{
		AssertionID: created.AssertionID, ContentVersionID: versionID, PersonID: person.PersonID,
		Role: "custodian", Action: "suppress", Note: "Operator correction", Revision: created.Revision,
	})
	require.EqualValues(t, 2, updated.Revision)
	require.Equal(t, "suppress", updated.Action)
	_, err := s.AssertDocumentPerson(t.Context(), photostore.PersonDocumentAssertion{
		AssertionID: created.AssertionID, ContentVersionID: versionID, PersonID: person.PersonID,
		Role: "custodian", Action: "assert", Revision: created.Revision,
	})
	require.ErrorIs(t, err, corestore.ErrStaleRevision)
}

func checkOpenPersonCandidateReportsQueueCapacity(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	_, versionID := storetest.SeedPeopleVersion(t, s)
	fillFaceCandidateQueue(t, s, versionID, photostore.MaxOpenPersonCandidates)
	count, full, err := s.OpenPersonCandidateCount(t.Context())
	require.NoError(t, err)
	require.EqualValues(t, photostore.MaxOpenPersonCandidates, count)
	require.True(t, full)

	input := storetest.CandidateForTest(t, "name_alias:overflow", "Overflow", "", []photostore.PersonCandidateOccurrence{{
		ContentVersionID: versionID, Role: "author", EvidenceKind: "source_metadata", EvidenceID: "overflow",
	}})
	var retained bool
	err = s.WithLogicalTx(t.Context(), func(tx *sql.Tx) error {
		candidate, kept, openErr := s.OpenPersonCandidate(t.Context(), tx, input)
		retained = kept
		require.Empty(t, candidate.CandidateID)
		return openErr
	})
	require.NoError(t, err)
	require.False(t, retained)
}

func TestPersonCandidateAndAssertionValidation(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	_, versionID := storetest.SeedPeopleVersion(t, s)
	person := storetest.MustPerson(t, s, "Ada", "operator")
	bad := storetest.CandidateForTest(t, "name_alias:ada", "Ada", "", []photostore.PersonCandidateOccurrence{{
		ContentVersionID: versionID, Role: "author", EvidenceKind: "source_metadata", EvidenceID: "claim",
	}})
	bad.EvidenceSHA256 = strings.Repeat("f", 64)
	err := s.WithLogicalTx(t.Context(), func(tx *sql.Tx) error {
		_, _, openErr := s.OpenPersonCandidate(t.Context(), tx, bad)
		return openErr
	})
	require.ErrorIs(t, err, photostore.ErrInvalidPerson)
	depictedDocumentCandidate := storetest.CandidateForTest(t, "name_alias:ada", "Ada", "", []photostore.PersonCandidateOccurrence{{
		ContentVersionID: versionID, Role: "depicted", EvidenceKind: "source_metadata", EvidenceID: "claim",
	}})
	err = s.WithLogicalTx(t.Context(), func(tx *sql.Tx) error {
		_, _, openErr := s.OpenPersonCandidate(t.Context(), tx, depictedDocumentCandidate)
		return openErr
	})
	require.ErrorIs(t, err, photostore.ErrInvalidPerson)
	_, _, err = s.PersonCandidates(t.Context(), "open", 251, 0)
	require.ErrorIs(t, err, photostore.ErrInvalidPerson)
	_, err = s.AssertDocumentPerson(t.Context(), photostore.PersonDocumentAssertion{
		ContentVersionID: versionID, PersonID: person.PersonID, Role: "invented",
		Action: "assert", Revision: 1,
	})
	require.ErrorIs(t, err, photostore.ErrInvalidPerson)
	_, err = s.AssertDocumentPerson(t.Context(), photostore.PersonDocumentAssertion{
		ContentVersionID: versionID, PersonID: person.PersonID, Role: "author",
		Action: "assert", Note: strings.Repeat("x", photostore.MaxPersonAssertionNoteBytes+1), Revision: 1,
	})
	require.ErrorIs(t, err, photostore.ErrInvalidPerson)
}

func checkCandidateAuthoritySurvivesPersonMerge(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	_, version := storetest.SeedPeopleVersion(t, s)
	survivor := storetest.MustPerson(t, s, "Survivor", "operator")
	absorbed := storetest.MustPerson(t, s, "Absorbed", "operator")
	assertion := storetest.MustAssertPerson(t, s, photostore.PersonDocumentAssertion{
		ContentVersionID: version, PersonID: absorbed.PersonID, Role: "author", Action: "assert", Revision: 1,
	})
	candidate := storetest.OpenCandidateForTest(t, s, storetest.CandidateForTest(t, "name_alias:absorbed", "Absorbed", absorbed.PersonID, []photostore.PersonCandidateOccurrence{{
		ContentVersionID: version, Role: "author", EvidenceKind: "source_metadata", EvidenceID: "claim",
	}}))
	linked := storetest.OpenCandidateForTest(t, s, storetest.CandidateForTest(t, "name_alias:linked", "Absorbed", "", []photostore.PersonCandidateOccurrence{{
		ContentVersionID: version, Role: "author", EvidenceKind: "source_metadata", EvidenceID: "linked-claim",
	}}))
	storetest.MustDecideCandidate(t, s, peoplestore.CandidateDecision{CandidateID: linked.CandidateID, Action: "link", PersonID: absorbed.PersonID, ExpectedRevision: linked.Revision})
	operation := uuid.NewString()
	mustMergePersons(t, s, survivor.PersonID, absorbed.PersonID, operation, survivor.Revision, absorbed.Revision)
	assertions := storetest.MustAssertions(t, s, version)
	require.Len(t, assertions, 1)
	require.Equal(t, assertion.AssertionID, assertions[0].AssertionID)
	require.Equal(t, survivor.PersonID, assertions[0].PersonID)
	require.Equal(t, assertion.Revision+1, assertions[0].Revision)
	superseded, _, err := s.PersonCandidates(t.Context(), "superseded", 10, 0)
	require.NoError(t, err)
	require.Len(t, superseded, 1)
	require.Equal(t, candidate.CandidateID, superseded[0].CandidateID)
	linkedCandidates, _, err := s.PersonCandidates(t.Context(), "linked", 10, 0)
	require.NoError(t, err)
	require.Len(t, linkedCandidates, 1)
	require.Equal(t, survivor.PersonID, linkedCandidates[0].DecidedPersonID)
}

func checkCandidateRetirementPreservesAssertionsAndSupersedesSuggestions(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	_, version := storetest.SeedPeopleVersion(t, s)
	person := storetest.MustPerson(t, s, "Example Person", "operator")
	assertion := storetest.MustAssertPerson(t, s, photostore.PersonDocumentAssertion{
		ContentVersionID: version, PersonID: person.PersonID, Role: "speaker", Action: "assert", Revision: 1,
	})
	candidate := storetest.OpenCandidateForTest(t, s, storetest.CandidateForTest(t, "name_alias:example", "Example Person", person.PersonID, []photostore.PersonCandidateOccurrence{{
		ContentVersionID: version, Role: "author", EvidenceKind: "source_metadata", EvidenceID: "claim",
	}}))
	mustRetirePerson(t, s, person.PersonID, person.Revision)
	superseded, _, err := s.PersonCandidates(t.Context(), "superseded", 10, 0)
	require.NoError(t, err)
	require.Len(t, superseded, 1)
	require.Equal(t, candidate.CandidateID, superseded[0].CandidateID)
	assertions := storetest.MustAssertions(t, s, version)
	require.Equal(t, []photostore.PersonDocumentAssertion{assertion}, assertions)
	_, err = s.AssertDocumentPerson(t.Context(), photostore.PersonDocumentAssertion{
		ContentVersionID: version, PersonID: person.PersonID, Role: "author", Action: "assert", Revision: 1,
	})
	require.ErrorIs(t, err, corestore.ErrNotFound)
}

func checkCandidateAssertionsMergeMatchingActions(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	for _, actions := range [][2]string{{"assert", "assert"}, {"suppress", "suppress"}, {"assert", "suppress"}, {"suppress", "assert"}} {
		t.Run(actions[0]+"/"+actions[1], func(t *testing.T) {
			s := newStore(t)
			_, version := storetest.SeedPeopleVersion(t, s)
			left := storetest.MustPerson(t, s, "Left", "operator")
			right := storetest.MustPerson(t, s, "Right", "operator")
			var originals []photostore.PersonDocumentAssertion
			for i, person := range []photostore.Person{left, right} {
				assertion := storetest.MustAssertPerson(t, s, photostore.PersonDocumentAssertion{
					ContentVersionID: version, PersonID: person.PersonID, Role: "author", Action: actions[i], Note: person.DisplayName + " note", Revision: 1,
				})
				originals = append(originals, assertion)
			}
			operation := uuid.NewString()
			receipt, err := s.MergePersons(t.Context(), left.PersonID, right.PersonID, operation, left.Revision, right.Revision)
			if actions[0] != actions[1] {
				require.ErrorIs(t, err, peoplestore.ErrPersonMergeConflict)
				assertions := storetest.MustAssertions(t, s, version)
				require.ElementsMatch(t, originals, assertions)
				return
			}
			require.NoError(t, err)
			assertions := storetest.MustAssertions(t, s, version)
			require.Equal(t, []photostore.PersonDocumentAssertion{originals[0]}, assertions)
			require.Contains(t, receipt.Moved.AssertionIDs, originals[1].AssertionID)
			require.Equal(t, []peoplestore.PersonMergeDeduplicatedAssertion{{Assertion: originals[1], RetainedAssertionID: originals[0].AssertionID}}, receipt.Moved.DeduplicatedAssertions)
			replayed := mustMergePersons(t, s, left.PersonID, right.PersonID, operation, left.Revision, right.Revision)
			require.Equal(t, receipt, replayed)
		})
	}
}

func checkCandidateAuthorityPreventsMetadataImport(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	storetest.OpenCandidateForTest(t, s, storetest.CandidateForTest(t, "name_alias:example", "Example Person", "", []photostore.PersonCandidateOccurrence{{
		ContentVersionID: "00000000-0000-4000-8000-000000000001", Role: "author", EvidenceKind: "source_metadata", EvidenceID: "pruned-claim",
	}}))
	err := s.WithStorageTx(t.Context(), func(tx *sql.Tx) error {
		return store.RequirePristineMetadataTarget(t.Context(), tx, false)
	})
	require.ErrorContains(t, err, "not pristine")
}

func checkCandidateLinksSkipPrunedVersions(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	for _, test := range []struct {
		name, evidenceKind, action string
		allPruned                  bool
		wantErr                    error
	}{
		{name: "metadata link surviving", evidenceKind: "source_metadata", action: "link"},
		{name: "metadata link all pruned", evidenceKind: "source_metadata", action: "link", allPruned: true},
		{name: "metadata new person surviving", evidenceKind: "source_metadata", action: "new_person"},
		{name: "metadata new person all pruned", evidenceKind: "source_metadata", action: "new_person", allPruned: true},
		{name: "face link surviving", evidenceKind: "face", action: "link"},
		{name: "face reject surviving", evidenceKind: "face", action: "reject"},
		{name: "face reject all pruned", evidenceKind: "face", action: "reject", allPruned: true},
		{name: "face link all pruned", evidenceKind: "face", action: "link", allPruned: true, wantErr: corestore.ErrNotFound},
		{name: "face new person all pruned", evidenceKind: "face", action: "new_person", allPruned: true, wantErr: corestore.ErrNotFound},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := newStore(t)
			ctx := t.Context()
			person := storetest.MustPerson(t, s, "Ada", "operator")
			name, mimeType, role := "history.txt", "text/plain", "author"
			if test.evidenceKind == "face" {
				name, mimeType, role = "portrait.jpg", "image/jpeg", "depicted"
			}
			node := storetest.MustFile(t, s, s.RootID(), name, storetest.FakeHash("a1"), 10, mimeType)
			oldID, currentID := "old-claim", "current-claim"
			box := document.FaceBox{Width: .3, Height: .4}
			if test.evidenceKind == "face" {
				face := storetest.MustPhotoFace(t, s, node.CurrentVersionID, uuid.NewString(), box, "")
				oldID = face.FaceID
			}
			updated, current := storetest.MustReplace(t, s, node.ID, node.Revision, storetest.FakeHash("b2"), 20, mimeType)
			if test.evidenceKind == "face" {
				face := storetest.MustPhotoFace(t, s, current.ID, uuid.NewString(), box, "")
				currentID = face.FaceID
			}
			occurrences := []photostore.PersonCandidateOccurrence{{ContentVersionID: node.CurrentVersionID, Role: role, EvidenceKind: test.evidenceKind, EvidenceID: oldID}}
			actor, reason := "name_alias:ada", "name_only"
			if test.evidenceKind == "face" {
				actor, reason = "face:"+oldID, photostore.PersonCandidateReasonFaceMatch
			}

			if !test.allPruned {
				occurrences = append(occurrences, photostore.PersonCandidateOccurrence{ContentVersionID: current.ID, Role: role, EvidenceKind: test.evidenceKind, EvidenceID: currentID})
			}
			candidate := storetest.CandidateForTest(t, actor, "Ada", person.PersonID, occurrences)
			candidate.Reason = reason
			candidate = storetest.OpenCandidateForTest(t, s, candidate)
			pruned := storetest.MustPrune(t, s, node.ID, updated.Revision, store.VersionPruneSelector{AllPrior: true})
			require.Equal(t, 1, pruned.DeletedVersions)
			decision := peoplestore.CandidateDecision{CandidateID: candidate.CandidateID, Action: test.action, ExpectedRevision: candidate.Revision}
			if test.action == "link" {
				decision.PersonID = person.PersonID
			}
			decided, err := s.DecidePersonCandidate(ctx, nil, decision)
			if test.wantErr != nil {
				require.ErrorIs(t, err, test.wantErr)
				retained, _, err := s.PersonCandidates(ctx, photostore.PersonCandidateStateOpen, 10, 0)
				require.NoError(t, err)
				require.Equal(t, []photostore.PersonMatchCandidate{candidate}, retained)
				return
			}
			require.NoError(t, err)
			require.Equal(t, candidate.Evidence, decided.Evidence)
			require.Equal(t, candidate.EvidenceSHA256, decided.EvidenceSHA256)
			if test.action == "reject" {
				require.Equal(t, photostore.PersonCandidateStateRejected, decided.State)
				return
			}
			require.Equal(t, "linked", decided.State)
			assertions := storetest.MustAssertions(t, s, current.ID)
			if test.allPruned {
				require.Empty(t, assertions)
			} else {
				require.Len(t, assertions, 1)
				require.Equal(t, decided.DecidedPersonID, assertions[0].PersonID)
				if test.evidenceKind == "face" {
					faces, _ := storetest.MustFacesOf(t, s, current.ID)
					require.Equal(t, currentID, faces[0].FaceID)
					require.Equal(t, assertions[0].AssertionID, faces[0].AssertionID)
				}
			}
			_, err = s.AssertDocumentPerson(ctx, photostore.PersonDocumentAssertion{ContentVersionID: node.CurrentVersionID, PersonID: decided.DecidedPersonID, Role: role, Action: "assert", Revision: 1})
			require.ErrorIs(t, err, corestore.ErrNotFound)
		})
	}
}

func TestCandidateRejectsInvalidActorKeys(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	_, version := storetest.SeedPeopleVersion(t, s)
	for _, key := range []string{"missing-kind", "unknown:person", "name_alias:Not Folded", "external_uid:not-a-digest"} {
		t.Run(key, func(t *testing.T) {
			candidate := storetest.CandidateForTest(t, key, "Example Person", "", []photostore.PersonCandidateOccurrence{{
				ContentVersionID: version, Role: "author", EvidenceKind: "source_metadata", EvidenceID: "claim",
			}})
			err := s.WithLogicalTx(t.Context(), func(tx *sql.Tx) error {
				_, _, err := s.OpenPersonCandidate(t.Context(), tx, candidate)
				return err
			})
			require.ErrorIs(t, err, photostore.ErrInvalidPerson)
		})
	}
}

func checkPersonAssertionDeletionAdvancesBindingEpoch(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	for _, operation := range []string{"prune", "trash"} {
		for _, asserted := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/asserted=%t", operation, asserted), func(t *testing.T) {
				s := newStore(t)
				ctx := t.Context()
				folder := storetest.MustDir(t, s, s.RootID(), "records")
				original := storetest.MustFile(t, s, folder.ID, "history.txt", storetest.FakeHash("a1"), 10, "text/plain")
				current, _ := storetest.MustReplace(t, s, original.ID, original.Revision, storetest.FakeHash("b2"), 20, "text/plain")
				if asserted {
					person := storetest.MustPerson(t, s, "Example Person", "operator")
					storetest.MustAssertPerson(t, s, photostore.PersonDocumentAssertion{
						ContentVersionID: original.CurrentVersionID, PersonID: person.PersonID, Role: "author", Action: "assert", Revision: 1,
					})
				}
				if operation == "trash" {
					storetest.MustTrash(t, s, folder.ID, -1)
				}
				remove := func(run bool) error {
					if operation == "prune" {
						_, err := s.PruneContentVersions(ctx, current.ID, current.Revision, store.VersionPruneSelector{AllPrior: true}, run)
						return err
					}
					_, err := s.TrashEmpty(ctx, 0, run)
					return err
				}
				var before, preview, after int64
				require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT binding_epoch FROM document_people_state WHERE singleton=1`).Scan(&before))
				require.NoError(t, remove(false))
				require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT binding_epoch FROM document_people_state WHERE singleton=1`).Scan(&preview))
				require.Equal(t, before, preview)
				require.NoError(t, remove(true))
				assertions := storetest.MustAssertions(t, s, original.CurrentVersionID)
				require.Empty(t, assertions)
				require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT binding_epoch FROM document_people_state WHERE singleton=1`).Scan(&after))
				if asserted {
					require.Greater(t, after, before)
				} else {
					require.Equal(t, before, after)
				}
			})
		}
	}
}
