package peoplestore_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

func checkDocumentPeopleFactsRetiredSender(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	for _, external := range []bool{false, true} {
		name := "email"
		if external {
			name = "external UID"
		}
		t.Run(name, func(t *testing.T) {
			s := newStore(t)
			ctx := t.Context()
			key := "email:sender@example.test"
			if external {
				person := storetest.MustPerson(t, s, "Synthetic Sender", "transfer")
				identity := peoplestore.PersonExternalIdentity{PersonID: person.PersonID, System: "msgvault", ArchiveID: "synthetic", UID: "person-1", UIDKind: "vcard_uid", UIDState: "current", DisplayNameSnapshot: person.DisplayName}
				_, err := s.LinkExternalIdentity(ctx, identity, person.Revision)
				require.NoError(t, err)
				key, err = document.ExternalPersonActorKey(identity.System, identity.ArchiveID, identity.UID)
				require.NoError(t, err)
			}
			version, target := storetest.IngestDocumentEventTarget(t, s, "retired-sender.txt", "d5")
			record := storetest.DocumentEventRecord(t, s.VaultID(), version.ID, "d5")
			record.Events[0].Actors = []document.DocumentEventActorV1{{
				Role: "sender", ActorKey: key, DisplayName: "Synthetic Sender", Claim: "Synthetic Sender",
			}}
			_, err := s.PublishDocumentEvents(ctx, target, querystore.DocumentEventsDeriverFingerprint, storetest.RequireDocumentEventInputsSHA256(t, s, target), storetest.MustMarshalDocumentEvents(t, record))
			require.NoError(t, err)
			input, err := s.PrepareDocumentPeopleInputs(ctx, version.ID)
			require.NoError(t, err)
			require.Len(t, input.Bindings[key], 1)
			person := input.Bindings[key][0]
			_, err = s.RetirePerson(ctx, person.PersonID, person.Revision)
			require.NoError(t, err)
			input, err = s.PrepareDocumentPeopleInputs(ctx, version.ID)
			require.NoError(t, err)
			_, err = s.PublishDocumentPeople(ctx, peoplestore.DocumentPeoplePublication{
				People:     document.DocumentPeopleV1{ContractVersion: document.PersonContractV1, ContentVersionID: version.ID, EventGenerationID: input.EventGenerationID, Edges: []document.DocumentPersonEdgeV1{}},
				Resolution: peoplestore.DocumentPeopleResolution{SuppressedActors: 1}, InputsSHA256: storetest.FakeHash("a5"), ResolverFingerprint: document.PersonResolverFingerprint(), NodeID: input.NodeID, BindingEpoch: input.BindingEpoch, AssertionRevisions: input.AssertionRevisions, NodeRevision: input.NodeRevision,
			})
			require.NoError(t, err)
			for _, safe := range []bool{true, false} {
				facts, err := s.DocumentPeopleFacts(ctx, version.ID, safe)
				require.NoError(t, err)
				require.Equal(t, "published", facts.State)
				require.Empty(t, facts.Edges)
				require.Empty(t, facts.Unresolved)
			}
		})
	}
}

func checkDocumentPeopleFactsMergeResolvesCandidate(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	s := newStore(t)
	ctx := t.Context()
	first := storetest.MustPerson(t, s, "First", "operator")
	second := storetest.MustPerson(t, s, "Second", "operator")
	for _, p := range []photostore.Person{first, second} {
		_, err := s.AddPersonIdentity(ctx, p.PersonID, p.Revision, peoplestore.PersonIdentity{Kind: "email", ValueDisplay: "shared@example.test", Origin: "operator", EvidenceKind: "operator_assertion", EvidenceID: p.PersonID, Confidence: "operator_asserted"})
		require.NoError(t, err)
	}
	version, target := storetest.IngestDocumentEventTarget(t, s, "candidates.txt", "d2")
	record := storetest.DocumentEventRecord(t, s.VaultID(), version.ID, "d2")
	record.Events[0].Actors = []document.DocumentEventActorV1{{Role: "sender", ActorKey: "email:shared@example.test", Address: "shared@example.test", Claim: "shared@example.test"}}
	_, err := s.PublishDocumentEvents(ctx, target, querystore.DocumentEventsDeriverFingerprint, storetest.RequireDocumentEventInputsSHA256(t, s, target), storetest.MustMarshalDocumentEvents(t, record))
	require.NoError(t, err)
	input, err := s.PrepareDocumentPeopleInputs(ctx, version.ID)
	require.NoError(t, err)
	_, err = s.PublishDocumentPeople(ctx, peoplestore.DocumentPeoplePublication{
		People:     document.DocumentPeopleV1{ContractVersion: document.PersonContractV1, ContentVersionID: version.ID, EventGenerationID: input.EventGenerationID, Edges: []document.DocumentPersonEdgeV1{}},
		Resolution: peoplestore.DocumentPeopleResolution{UnresolvedActors: 1}, InputsSHA256: storetest.FakeHash("a2"), ResolverFingerprint: document.PersonResolverFingerprint(), NodeID: input.NodeID, BindingEpoch: input.BindingEpoch, AssertionRevisions: input.AssertionRevisions, NodeRevision: input.NodeRevision,
	})
	require.NoError(t, err)
	facts, err := s.DocumentPeopleFacts(ctx, version.ID, false)
	require.NoError(t, err)
	open, _, err := s.PersonCandidates(ctx, "open", 10, 0)
	require.NoError(t, err)
	var candidateID string
	for _, candidate := range open {
		if candidate.SuggestedPersonID == first.PersonID {
			candidateID = candidate.CandidateID
		}
	}
	require.NotEmpty(t, candidateID)
	require.Len(t, facts.Unresolved, 1)
	require.Len(t, facts.Unresolved[0].CandidateIDs, 2)
	require.Contains(t, facts.Unresolved[0].CandidateIDs, candidateID)
	require.Equal(t, "metadata/d2", facts.Unresolved[0].EvidenceID)
	for _, candidate := range open {
		if candidate.SuggestedPersonID == second.PersonID {
			_, err = s.DecidePersonCandidate(ctx, nil, peoplestore.CandidateDecision{
				CandidateID: candidate.CandidateID, ExpectedRevision: candidate.Revision, Action: "reject",
			})
			require.NoError(t, err)
		}
	}
	input, err = s.PrepareDocumentPeopleInputs(ctx, version.ID)
	require.NoError(t, err)
	_, err = s.PublishDocumentPeople(ctx, peoplestore.DocumentPeoplePublication{
		People:     document.DocumentPeopleV1{ContractVersion: document.PersonContractV1, ContentVersionID: version.ID, EventGenerationID: input.EventGenerationID, Edges: []document.DocumentPersonEdgeV1{}},
		Resolution: peoplestore.DocumentPeopleResolution{UnresolvedActors: 1}, InputsSHA256: storetest.FakeHash("a4"), ResolverFingerprint: document.PersonResolverFingerprint(), NodeID: input.NodeID, BindingEpoch: input.BindingEpoch, AssertionRevisions: input.AssertionRevisions, NodeRevision: input.NodeRevision,
	})
	require.NoError(t, err)
	facts, err = s.DocumentPeopleFacts(ctx, version.ID, false)
	require.NoError(t, err)
	require.Len(t, facts.Unresolved, 1)
	require.Equal(t, []string{candidateID}, facts.Unresolved[0].CandidateIDs)

	first, _, err = s.PersonByID(ctx, first.PersonID)
	require.NoError(t, err)
	second, _, err = s.PersonByID(ctx, second.PersonID)
	require.NoError(t, err)
	_, err = s.MergePersons(ctx, first.PersonID, second.PersonID, "00000000-0000-4000-8000-000000000011", first.Revision, second.Revision)
	require.NoError(t, err)
	input, err = s.PrepareDocumentPeopleInputs(ctx, version.ID)
	require.NoError(t, err)
	_, err = s.PublishDocumentPeople(ctx, storetest.DocumentPeoplePublicationForInput(t, input))
	require.NoError(t, err)
	open, _, err = s.PersonCandidates(ctx, "open", 10, 0)
	require.NoError(t, err)
	var stillOpen bool
	for _, candidate := range open {
		stillOpen = stillOpen || candidate.CandidateID == candidateID
	}
	require.True(t, stillOpen)
	for _, safe := range []bool{true, false} {
		facts, err = s.DocumentPeopleFacts(ctx, version.ID, safe)
		require.NoError(t, err)
		require.Len(t, facts.Edges, 1)
		require.Equal(t, first.PersonID, facts.Edges[0].PersonID)
		require.Empty(t, facts.Unresolved)
	}
	_, err = s.AssertDocumentPerson(ctx, photostore.PersonDocumentAssertion{
		ContentVersionID: version.ID, PersonID: first.PersonID, Role: "sender", Action: "suppress", Revision: 1,
	})
	require.NoError(t, err)
	input, err = s.PrepareDocumentPeopleInputs(ctx, version.ID)
	require.NoError(t, err)
	require.Len(t, input.Bindings["email:shared@example.test"], 1)
	_, err = s.PublishDocumentPeople(ctx, peoplestore.DocumentPeoplePublication{
		People:       document.DocumentPeopleV1{ContractVersion: document.PersonContractV1, ContentVersionID: version.ID, EventGenerationID: input.EventGenerationID, Edges: []document.DocumentPersonEdgeV1{}},
		InputsSHA256: storetest.FakeHash("a3"), ResolverFingerprint: document.PersonResolverFingerprint(), NodeID: input.NodeID, BindingEpoch: input.BindingEpoch, AssertionRevisions: input.AssertionRevisions, NodeRevision: input.NodeRevision,
	})
	require.NoError(t, err)
	facts, err = s.DocumentPeopleFacts(ctx, version.ID, false)
	require.NoError(t, err)
	require.Equal(t, "published", facts.State)
	require.Empty(t, facts.Edges)
	require.Empty(t, facts.Unresolved)
}

func checkDocumentPeopleFactsRejectedCandidateKeepsName(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	s := newStore(t)
	ctx := t.Context()
	version, target := storetest.IngestDocumentEventTarget(t, s, "rejected-candidate.txt", "d6")
	record := storetest.DocumentEventRecord(t, s.VaultID(), version.ID, "d6")
	record.Events[0].Actors = []document.DocumentEventActorV1{{
		Role: "author", ActorKey: "name_alias:synthetic author", DisplayName: "Synthetic Author", Claim: "Synthetic Author",
	}}
	_, err := s.PublishDocumentEvents(ctx, target, querystore.DocumentEventsDeriverFingerprint, storetest.RequireDocumentEventInputsSHA256(t, s, target), storetest.MustMarshalDocumentEvents(t, record))
	require.NoError(t, err)
	_, err = s.PrepareDocumentPeopleInputs(ctx, version.ID)
	require.NoError(t, err)
	open, _, err := s.PersonCandidates(ctx, "open", 10, 0)
	require.NoError(t, err)
	require.Len(t, open, 1)
	_, err = s.DecidePersonCandidate(ctx, nil, peoplestore.CandidateDecision{
		CandidateID: open[0].CandidateID, ExpectedRevision: open[0].Revision, Action: "reject",
	})
	require.NoError(t, err)
	input, err := s.PrepareDocumentPeopleInputs(ctx, version.ID)
	require.NoError(t, err)
	_, err = s.PublishDocumentPeople(ctx, peoplestore.DocumentPeoplePublication{
		People: document.DocumentPeopleV1{
			ContractVersion: document.PersonContractV1, ContentVersionID: version.ID,
			EventGenerationID: input.EventGenerationID, Edges: []document.DocumentPersonEdgeV1{},
		},
		Resolution: peoplestore.DocumentPeopleResolution{UnresolvedActors: 1}, InputsSHA256: storetest.FakeHash("a6"),
		ResolverFingerprint: document.PersonResolverFingerprint(), NodeID: input.NodeID,
		BindingEpoch: input.BindingEpoch, AssertionRevisions: input.AssertionRevisions, NodeRevision: input.NodeRevision,
	})
	require.NoError(t, err)
	for _, safe := range []bool{true, false} {
		facts, err := s.DocumentPeopleFacts(ctx, version.ID, safe)
		require.NoError(t, err)
		require.Equal(t, "published", facts.State)
		require.Len(t, facts.Unresolved, 1)
		require.Equal(t, "Synthetic Author", facts.Unresolved[0].Label)
		require.Equal(t, "metadata/d6", facts.Unresolved[0].EvidenceID)
		require.Empty(t, facts.Unresolved[0].CandidateIDs)
	}
}

func checkDocumentPeopleFactsLinkedCandidateAfterMergeAndSplit(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	s := newStore(t)
	ctx := t.Context()
	const role = "author"
	const label = "Synthetic Author"
	version := storetest.SeedDocumentPeopleEvent(t, s, "linked-candidate.txt", "d7", []document.DocumentEventActorV1{{
		Role: role, ActorKey: "name_alias:synthetic author", DisplayName: label, Claim: label,
	}}, querystore.DocumentEventsDeriverFingerprint)
	original := storetest.MustPerson(t, s, "Original Author", "operator")
	survivor := storetest.MustPerson(t, s, "Surviving Author", "operator")
	_, err := s.PrepareDocumentPeopleInputs(ctx, version.ID)
	require.NoError(t, err)
	open, _, err := s.PersonCandidates(ctx, "open", 10, 0)
	require.NoError(t, err)
	require.Len(t, open, 1)
	_, err = s.DecidePersonCandidate(ctx, nil, peoplestore.CandidateDecision{
		CandidateID: open[0].CandidateID, ExpectedRevision: open[0].Revision, Action: "link", PersonID: original.PersonID,
	})
	require.NoError(t, err)
	assertions, err := s.DocumentPersonAssertions(ctx, version.ID)
	require.NoError(t, err)
	require.Len(t, assertions, 1)
	originalAssertion := assertions[0]

	publishAndCheck := func(assertionID, personID string, wantUnresolved bool) {
		t.Helper()
		input, err := s.PrepareDocumentPeopleInputs(ctx, version.ID)
		require.NoError(t, err)
		edges := make([]document.DocumentPersonEdgeV1, 0, len(input.Assertions))
		for _, assertion := range input.Assertions {
			edges = append(edges, document.DocumentPersonEdgeV1{
				PersonID: assertion.PersonID, Role: assertion.Role, EvidenceKind: "operator_assertion",
				EvidenceID: assertion.AssertionID, Basis: "operator_assigned", Confidence: "operator_asserted", ClaimCount: 1,
			})
		}
		_, err = s.PublishDocumentPeople(ctx, peoplestore.DocumentPeoplePublication{
			People: document.DocumentPeopleV1{
				ContractVersion: document.PersonContractV1, ContentVersionID: version.ID,
				EventGenerationID: input.EventGenerationID, Edges: edges,
			},
			InputsSHA256: storetest.FakeSHA256([]byte(assertionID + personID)), ResolverFingerprint: document.PersonResolverFingerprint(),
			NodeID: input.NodeID, BindingEpoch: input.BindingEpoch, AssertionRevisions: input.AssertionRevisions, NodeRevision: input.NodeRevision,
		})
		require.NoError(t, err)
		for _, safe := range []bool{true, false} {
			facts, err := s.DocumentPeopleFacts(ctx, version.ID, safe)
			require.NoError(t, err)
			require.Equal(t, "published", facts.State)
			require.Len(t, facts.Edges, 1)
			require.Equal(t, personID, facts.Edges[0].PersonID)
			require.Equal(t, assertionID, facts.Edges[0].EvidenceID)
			if wantUnresolved {
				require.Len(t, facts.Unresolved, 1)
				require.Equal(t, label, facts.Unresolved[0].Label)
				require.Equal(t, "metadata/d7", facts.Unresolved[0].EvidenceID)
				require.Empty(t, facts.Unresolved[0].CandidateIDs)
			} else {
				require.Empty(t, facts.Unresolved)
			}
		}
	}
	publishAndCheck(originalAssertion.AssertionID, original.PersonID, false)

	retained, err := s.AssertDocumentPerson(ctx, photostore.PersonDocumentAssertion{
		ContentVersionID: version.ID, PersonID: survivor.PersonID, Role: role, Action: "assert", Revision: 1,
	})
	require.NoError(t, err)
	original, _, err = s.PersonByID(ctx, original.PersonID)
	require.NoError(t, err)
	survivor, _, err = s.PersonByID(ctx, survivor.PersonID)
	require.NoError(t, err)
	merge, err := s.MergePersons(ctx, survivor.PersonID, original.PersonID, uuid.NewString(), survivor.Revision, original.Revision)
	require.NoError(t, err)
	publishAndCheck(retained.AssertionID, survivor.PersonID, false)

	split, err := s.SplitPerson(ctx, peoplestore.PersonSplitRequest{
		PersonID: survivor.PersonID, OperationID: uuid.NewString(), DisplayName: "Split Author",
		Revision: merge.SurvivorRevisionAfter, AssertionIDs: []string{retained.AssertionID},
	})
	require.NoError(t, err)
	// A moved assertion remains visible, but its new owner does not establish
	// which name-only occurrence the old candidate decision referred to.
	publishAndCheck(retained.AssertionID, split.NewPersonID, true)
}

func checkDocumentPeopleFactsAssertionsAndRetiredPerson(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	s := newStore(t)
	_, versionID := storetest.SeedPeopleVersion(t, s)
	person := storetest.MustPerson(t, s, "Synthetic Bcc", "operator")
	_, err := s.AssertDocumentPerson(t.Context(), photostore.PersonDocumentAssertion{ContentVersionID: versionID, PersonID: person.PersonID, Role: "blind_copy", Action: "assert", Revision: 1})
	require.NoError(t, err)
	safe, err := s.DocumentPeopleFacts(t.Context(), versionID, true)
	require.NoError(t, err)
	require.Empty(t, safe.Assertions)
	full, err := s.DocumentPeopleFacts(t.Context(), versionID, false)
	require.NoError(t, err)
	require.Len(t, full.Assertions, 1)
	visible := storetest.MustPerson(t, s, "Retired Author", "operator")
	_, err = s.AssertDocumentPerson(t.Context(), photostore.PersonDocumentAssertion{ContentVersionID: versionID, PersonID: visible.PersonID, Role: "author", Action: "assert", Revision: 1})
	require.NoError(t, err)
	_, err = s.RetirePerson(t.Context(), visible.PersonID, visible.Revision)
	require.NoError(t, err)
	safe, err = s.DocumentPeopleFacts(t.Context(), versionID, true)
	require.NoError(t, err)
	require.Len(t, safe.Assertions, 1)
	require.Equal(t, "Retired Author", safe.Persons[visible.PersonID].Person.DisplayName)
}

func checkDocumentDateFactsNeverReturnsStaleClaims(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	s := newStore(t)
	version, target := storetest.IngestDocumentEventTarget(t, s, "date.txt", "d3")
	facts, err := s.DocumentDateFacts(t.Context(), version.ID)
	require.NoError(t, err)
	require.Equal(t, "none", facts.State)
	require.Empty(t, facts.View.Events.Events)
	_, err = s.DocumentDateFacts(t.Context(), "00000000-0000-4000-8000-000000000000")
	require.ErrorIs(t, err, corestore.ErrNotFound)
	record := coverageDocumentEventRecord(t, s.VaultID(), version.ID, "d4", "created", false)
	digest := storetest.RequireDocumentEventInputsSHA256(t, s, target)
	_, err = s.PublishDocumentEvents(t.Context(), target, querystore.DocumentEventsDeriverFingerprint, digest, storetest.MustMarshalDocumentEvents(t, record))
	require.NoError(t, err)
	facts, err = s.DocumentDateFacts(t.Context(), version.ID)
	require.NoError(t, err)
	require.Equal(t, "published", facts.State)
	require.NotEmpty(t, facts.View.Events.Events)
	storetest.MustExec(t, s.DB, `INSERT INTO document_event_dirty(content_version_id,revision,reason) VALUES($1,1,'test') ON CONFLICT(content_version_id) DO UPDATE SET revision=document_event_dirty.revision+1`, version.ID)
	facts, err = s.DocumentDateFacts(t.Context(), version.ID)
	require.NoError(t, err)
	require.Equal(t, "pending", facts.State)
	require.Empty(t, facts.View.Events.Events)
	storetest.MustExec(t, s.DB, `UPDATE document_event_attempts SET input_revision=(SELECT revision FROM document_event_dirty WHERE content_version_id=$1),state='failed' WHERE content_version_id=$1`, version.ID)
	facts, err = s.DocumentDateFacts(t.Context(), version.ID)
	require.NoError(t, err)
	require.Equal(t, "failed", facts.State)
	require.Empty(t, facts.View.Events.Events)
	storetest.MustExec(t, s.DB, `UPDATE document_event_attempts SET state='unavailable' WHERE content_version_id=$1`, version.ID)
	facts, err = s.DocumentDateFacts(t.Context(), version.ID)
	require.NoError(t, err)
	require.Equal(t, "failed", facts.State)
	require.NoError(t, s.EnsureDocumentEventRecipe(t.Context(), storetest.FakeHash("ab")))
	facts, err = s.DocumentDateFacts(t.Context(), version.ID)
	require.NoError(t, err)
	require.Equal(t, "pending", facts.State)
	unattempted, _ := storetest.IngestDocumentEventTarget(t, s, "unattempted.txt", "d8")
	facts, err = s.DocumentDateFacts(t.Context(), unattempted.ID)
	require.NoError(t, err)
	require.Equal(t, "none", facts.State)
	require.Empty(t, facts.View.Events.Events)
}

func checkDocumentPeopleFactsSensitiveUnresolvedActor(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	s := newStore(t)
	actor := document.DocumentEventActorV1{ActorKey: "name_alias:private author", Claim: `"Private Author"`, DisplayName: "Private Author", Role: "recipient", Sensitive: true}
	version, target := storetest.IngestDocumentEventTarget(t, s, "sensitive.txt", "d9")
	record := storetest.DocumentEventRecord(t, s.VaultID(), version.ID, "d9")
	record.Sources = append(record.Sources, document.DocumentEventSourceV1{EvidenceKind: "source_metadata", EvidenceID: "metadata/second", EvidenceSHA256: storetest.FakeHash("da")})
	record.Events[0].Actors = []document.DocumentEventActorV1{actor,
		{ActorKey: "name_alias:public author", Claim: "Public Author", DisplayName: "Public Author", Role: "author"},
		{ActorKey: "name_alias:public author", Claim: "Public Author", DisplayName: "Public Author", Role: "author", Ordinal: 1, EvidenceKind: "source_metadata", EvidenceID: "metadata/second"},
		{ActorKey: "email:sender@example.test", Address: "sender@example.test", Claim: `"Private Name" <sender@example.test>`, DisplayName: "Private Name", Role: "blind_copy", Sensitive: true},
		{ActorKey: "email:sender@example.test", Address: "sender@example.test", Claim: `<sender@example.test>`, Role: "sender"}}
	raw, _, err := document.MarshalDocumentEventsV1(record)
	require.NoError(t, err)
	_, err = s.PublishDocumentEvents(t.Context(), target, querystore.DocumentEventsDeriverFingerprint, storetest.RequireDocumentEventInputsSHA256(t, s, target), raw)
	require.NoError(t, err)
	for _, name := range []string{"First Sender", "Second Sender"} {
		person := storetest.MustPerson(t, s, name, "operator")
		_, err = s.AddPersonIdentity(t.Context(), person.PersonID, person.Revision, peoplestore.PersonIdentity{Kind: "email", ValueDisplay: "sender@example.test", Origin: "operator", EvidenceKind: "operator_assertion", EvidenceID: person.PersonID, Confidence: "operator_asserted"})
		require.NoError(t, err)
	}
	input, err := s.PrepareDocumentPeopleInputs(t.Context(), version.ID)
	require.NoError(t, err)
	_, err = s.PublishDocumentPeople(t.Context(), peoplestore.DocumentPeoplePublication{
		People:     document.DocumentPeopleV1{ContractVersion: document.PersonContractV1, ContentVersionID: version.ID, EventGenerationID: input.EventGenerationID, Edges: []document.DocumentPersonEdgeV1{}},
		Resolution: peoplestore.DocumentPeopleResolution{UnresolvedActors: 3}, InputsSHA256: storetest.FakeHash("a4"), ResolverFingerprint: document.PersonResolverFingerprint(), NodeID: input.NodeID, BindingEpoch: input.BindingEpoch, AssertionRevisions: input.AssertionRevisions, NodeRevision: input.NodeRevision,
	})
	require.NoError(t, err)
	safe, err := s.DocumentPeopleFacts(t.Context(), version.ID, true)
	require.NoError(t, err)
	require.Equal(t, "published", safe.State)
	require.Len(t, safe.Unresolved, 3)
	var authorEvidence []string
	labels := map[string]string{}
	for _, o := range safe.Unresolved {
		labels[o.Role] = o.Label
		if o.Role == "author" {
			authorEvidence = append(authorEvidence, o.EvidenceID)
		}
		if o.Role == "sender" {
			require.Len(t, o.CandidateIDs, 2)
		}
	}
	require.Equal(t, map[string]string{"author": "Public Author", "sender": "sender@example.test"}, labels)
	require.Equal(t, []string{"metadata/d9", "metadata/second"}, authorEvidence)
	full, err := s.DocumentPeopleFacts(t.Context(), version.ID, false)
	require.NoError(t, err)
	require.Len(t, full.Unresolved, 5)
	labels = map[string]string{}
	for _, o := range full.Unresolved {
		labels[o.Role] = o.Label
		if o.ActorKey == "email:sender@example.test" {
			require.Len(t, o.CandidateIDs, 2)
		}
	}
	require.Equal(t, map[string]string{"author": "Public Author", "recipient": "Private Author", "blind_copy": "Private Name", "sender": "sender@example.test"}, labels)
}

func checkDocumentPeopleFactsCandidateQueueOverflow(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	s := newStore(t)
	ctx := t.Context()
	version, target := storetest.IngestDocumentEventTarget(t, s, "overflow.txt", "d4")
	fillFaceCandidateQueue(t, s, version.ID, photostore.MaxOpenPersonCandidates)
	record := storetest.DocumentEventRecord(t, s.VaultID(), version.ID, "d4")
	record.Events[0].Actors = []document.DocumentEventActorV1{{ActorKey: "name_alias:queue overflow", Claim: "Queue Overflow", DisplayName: "Queue Overflow", Role: "author"}}
	_, err := s.PublishDocumentEvents(ctx, target, querystore.DocumentEventsDeriverFingerprint, storetest.RequireDocumentEventInputsSHA256(t, s, target), storetest.MustMarshalDocumentEvents(t, record))
	require.NoError(t, err)
	input, err := s.PrepareDocumentPeopleInputs(ctx, version.ID)
	require.NoError(t, err)
	_, err = s.PublishDocumentPeople(ctx, peoplestore.DocumentPeoplePublication{
		People:     document.DocumentPeopleV1{ContractVersion: document.PersonContractV1, ContentVersionID: version.ID, EventGenerationID: input.EventGenerationID, Edges: []document.DocumentPersonEdgeV1{}},
		Resolution: peoplestore.DocumentPeopleResolution{UnresolvedActors: 1, CandidateOverflow: input.CandidateOverflow}, InputsSHA256: storetest.FakeHash("a3"), ResolverFingerprint: document.PersonResolverFingerprint(), NodeID: input.NodeID, BindingEpoch: input.BindingEpoch, AssertionRevisions: input.AssertionRevisions, NodeRevision: input.NodeRevision,
	})
	require.NoError(t, err)
	facts, err := s.DocumentPeopleFacts(ctx, version.ID, true)
	require.NoError(t, err)
	require.Equal(t, "published", facts.State)
	require.Len(t, facts.Unresolved, 1)
	require.Empty(t, facts.Unresolved[0].CandidateIDs)
	require.Equal(t, "Queue Overflow", facts.Unresolved[0].Label)
}

func checkDocumentPeopleFactsPublicationAndFailure(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	s := newStore(t)
	ctx := t.Context()
	version, target := storetest.IngestDocumentEventTarget(t, s, "precedence.txt", "d1")
	facts, err := s.DocumentPeopleFacts(ctx, version.ID, true)
	require.NoError(t, err)
	require.Equal(t, "none", facts.State)
	require.Empty(t, facts.Edges)
	person := storetest.MustPerson(t, s, "Assigned Author", "operator")
	assertion, err := s.AssertDocumentPerson(ctx, photostore.PersonDocumentAssertion{ContentVersionID: version.ID, PersonID: person.PersonID, Role: "author", Action: "assert", Revision: 1})
	require.NoError(t, err)
	digest := storetest.RequireDocumentEventInputsSHA256(t, s, target)
	record := storetest.DocumentEventRecord(t, s.VaultID(), version.ID, "d1")
	raw := storetest.MustMarshalDocumentEvents(t, record)
	_, err = s.PublishDocumentEvents(ctx, target, querystore.DocumentEventsDeriverFingerprint, digest, raw)
	require.NoError(t, err)
	publishPeople := func() {
		t.Helper()
		input, err := s.PrepareDocumentPeopleInputs(ctx, version.ID)
		require.NoError(t, err)
		_, err = s.PublishDocumentPeople(ctx, storetest.DocumentPeoplePublicationForInput(t, input))
		require.NoError(t, err)
	}
	check := func(state string, edges bool) {
		t.Helper()
		facts, err := s.DocumentPeopleFacts(ctx, version.ID, false)
		require.NoError(t, err)
		require.Equal(t, state, facts.State)
		require.Equal(t, []photostore.PersonDocumentAssertion{assertion}, facts.Assertions)
		if edges {
			require.NotEmpty(t, facts.Edges)
			require.Empty(t, facts.Unresolved)
		} else {
			require.Empty(t, facts.Edges)
			require.Empty(t, facts.Unresolved)
		}
	}
	check("pending", false)
	publishPeople()
	check("published", true)
	storetest.MustExec(t, s.DB, `UPDATE document_people_heads SET resolver_fingerprint=$1 WHERE content_version_id=$2`, "old-resolver", version.ID)
	check("pending", false)
	publishPeople()
	check("published", true)
	person, err = s.UpdatePerson(ctx, person.PersonID, person.Revision, "Renamed")
	require.NoError(t, err)
	check("published", true)
	storetest.MustAddIdentity(t, s, person.PersonID, person.Revision, peoplestore.PersonIdentity{Kind: "email", ValueDisplay: "assigned@example.test",
		Origin: "operator", EvidenceKind: "operator_assertion", EvidenceID: "address", Confidence: "operator_asserted"})
	person = storetest.MustPersonByID(t, s, person.PersonID)
	check("pending", false)
	_, err = s.StartDocumentEventRebuild(ctx, "00000000-0000-4000-8000-000000000001", peoplestore.DocumentEventRebuildRequestSHA256)
	require.NoError(t, err)
	check("pending", false)
	target = storetest.RequireDocumentEventTarget(t, s, version.ID)
	digest = storetest.RequireDocumentEventInputsSHA256(t, s, target)
	require.NoError(t, s.RecordDocumentEventAttempt(ctx, target, digest, "failed", []byte(`[]`)))
	check("failed", false)
	_, err = s.PublishDocumentEvents(ctx, target, querystore.DocumentEventsDeriverFingerprint, digest, raw)
	require.NoError(t, err)
	publishPeople()
	check("published", true)
	_, err = s.UpdatePerson(ctx, person.PersonID, person.Revision, "Renamed Again")
	require.NoError(t, err)
	input, err := s.PrepareDocumentPeopleInputs(ctx, version.ID)
	require.NoError(t, err)
	require.NoError(t, s.MarkDocumentPeopleFailed(ctx, input, "derivation_failed"))
	check("failed", false)
}

func checkDocumentPeopleFactsSafeHiddenVisibilityUsesCallerSession(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	s := newStore(t)
	ctx := t.Context()
	photo := storetest.BrowsePhotoNode(t, s, "hidden-facts.jpg", storetest.FakeHash("c2"), "image/jpeg")
	asset := storetest.MustAssetOf(t, s, photo.ID)
	require.NoError(t, s.SetupPhotoHidden(ctx, "synthetic-passcode"))
	storetest.MustHideAsset(t, s, asset.ID, asset.Revision, true)
	token, _, err := s.UnlockPhotoHidden(ctx, "synthetic-passcode")
	require.NoError(t, err)
	_, err = s.DocumentPeopleFacts(ctx, photo.CurrentVersionID, true)
	require.ErrorIs(t, err, corestore.ErrNotFound)
	_, err = s.DocumentPeopleFacts(photostore.WithPhotoHiddenToken(ctx, token), photo.CurrentVersionID, true)
	require.NoError(t, err)
}

func checkDocumentPeopleFactsFiltersSensitiveEdge(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	s := newStore(t)
	version, target := storetest.IngestDocumentEventTarget(t, s, "bcc.eml", "e4")
	record := storetest.DocumentEventRecord(t, s.VaultID(), version.ID, "e4")
	record.Events[0].Actors[0].Role = "author"
	record.Events[0].Actors[0].Sensitive = true
	_, err := s.PublishDocumentEvents(t.Context(), target, querystore.DocumentEventsDeriverFingerprint, storetest.RequireDocumentEventInputsSHA256(t, s, target), storetest.MustMarshalDocumentEvents(t, record))
	require.NoError(t, err)
	input, err := s.PrepareDocumentPeopleInputs(t.Context(), version.ID)
	require.NoError(t, err)
	publication := storetest.DocumentPeoplePublicationForInput(t, input)
	publication.People.Edges[0].Sensitive = true
	_, err = s.PublishDocumentPeople(t.Context(), publication)
	require.NoError(t, err)
	full, err := s.DocumentPeopleFacts(t.Context(), version.ID, false)
	require.NoError(t, err)
	require.Len(t, full.Edges, 1)
	require.Equal(t, "author", full.Edges[0].Role)
	require.True(t, full.Edges[0].Sensitive)
	safe, err := s.DocumentPeopleFacts(t.Context(), version.ID, true)
	require.NoError(t, err)
	require.Empty(t, safe.Edges)
}
