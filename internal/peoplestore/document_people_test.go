package peoplestore_test

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/canonical"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

func TestDocumentPeopleDeleteUsesVersionIndexSQLite(t *testing.T) {
	t.Parallel()
	for _, existing := range []bool{false, true} {
		name := "new"
		if existing {
			name = "existing"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "docbank.db")
			if existing {
				s, err := store.Open(t.Context(), path)
				require.NoError(t, err)
				// Simulate a vault created before the people-generations version index existed.
				storetest.MustExec(t, s.DB, "DROP INDEX IF EXISTS document_people_generations_version")
				require.NoError(t, s.Close())
			}
			s, err := store.Open(t.Context(), path)
			require.NoError(t, err)
			defer func() { require.NoError(t, s.Close()) }()

			// Deleting a content version must find people generations through an index.
			plan := storetest.ExplainQueryPlan(t, s, "DELETE FROM content_versions WHERE version_id = ?", "version-1")
			require.Contains(t, plan, "SEARCH document_people_generations USING COVERING INDEX document_people_generations_version (content_version_id=?)")
		})
	}
}

func TestDocumentPeopleKeepsIndependentActorEvidenceAfterReopen(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "people.db")
	s, err := store.Open(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	version, target := storetest.IngestDocumentEventTarget(t, s, "undated.txt", "a1")
	storetest.MustExec(t, s.DB, `INSERT INTO document_event_state(singleton,contract_version,deriver_fingerprint,input_epoch,publication_epoch,updated_at) VALUES(1,?,?,?,?,?)`,
		document.DocumentEventsContractV1, storetest.FakeHash("e0"), 1, 1, corestore.NowRFC3339())
	record := storetest.DocumentEventRecord(t, s.VaultID(), version.ID, "a1")
	record.Events[0].Actors[0].EvidenceKind = "source_metadata"
	record.Events[0].Actors[0].EvidenceID = "undated-author"
	record.Sources = append(record.Sources, document.DocumentEventSourceV1{
		EvidenceKind: "source_metadata", EvidenceID: "undated-author", EvidenceSHA256: storetest.FakeHash("a2"),
	})
	raw, _, err := document.MarshalDocumentEventsV1(record)
	require.NoError(t, err)
	_, err = s.PublishDocumentEvents(t.Context(), target, storetest.FakeHash("e0"), storetest.RequireDocumentEventInputsSHA256(t, s, target), raw)
	require.NoError(t, err)
	input := storetest.MustPeopleInputs(t, s, version.ID)
	require.Len(t, input.Actors, 1)
	require.Equal(t, "undated-author", input.Actors[0].EvidenceID)
	require.Empty(t, input.Actors[0].AxisKey, "the event's date does not date independent actor evidence")
	want := storetest.DocumentPeoplePublicationForInput(t, input)
	storetest.MustPublishPeople(t, s, want)
	require.NoError(t, s.Close())
	s, err = store.Open(t.Context(), path)
	require.NoError(t, err)
	edges, head, err := s.DocumentPeopleForVersion(t.Context(), version.ID)
	require.NoError(t, err)
	require.Equal(t, want.People.Edges, edges)
	require.Equal(t, peoplestore.DocumentPeopleStatePublished, head.State)
}

func checkDocumentPeopleResolverInputsProvisionEligibleIdentityOnce(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	version := storetest.SeedDocumentPeopleEvent(t, s, "auto.txt", "d1", nil)

	first := storetest.MustPeopleInputs(t, s, version.ID)
	require.Len(t, first.Actors, 1)
	require.Len(t, first.Bindings["email:ada@example.test"], 1)
	require.Equal(t, "provisional", first.Bindings["email:ada@example.test"][0].State)
	require.Len(t, first.Persons, 1)

	second := storetest.MustPeopleInputs(t, s, version.ID)
	require.Equal(t, first.BindingEpoch, second.BindingEpoch)
	require.Equal(t, first.Bindings["email:ada@example.test"][0].PersonID,
		second.Bindings["email:ada@example.test"][0].PersonID)
	var people, identities int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT count(*) FROM persons`).Scan(&people))
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT count(*) FROM person_identities`).Scan(&identities))
	require.Equal(t, 1, people)
	require.Equal(t, 1, identities)
}

func checkDocumentPeopleBoundsDerivedLabelsWithoutChangingEvidence(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	longName := strings.Repeat("界", 67)
	longAddress := strings.Repeat("a", 192) + "@example.test"
	for _, tc := range []struct {
		name, key, display, address, want string
		candidate                         bool
	}{
		{name: "person name", key: "email:ada@example.test", display: longName, want: strings.Repeat("界", 66)},
		{name: "person address", key: "email:" + longAddress, address: longAddress, want: longAddress[:200]},
		{name: "candidate name", key: "name_alias:" + longName, display: longName, want: strings.Repeat("界", 66), candidate: true},
		{name: "candidate key", key: "name_alias:" + longName, want: strings.Repeat("界", 66), candidate: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newStore(t)
			version := storetest.SeedDocumentPeopleEvent(t, s, "long-label.txt", "d7", []document.DocumentEventActorV1{{
				Role: "author", ActorKey: tc.key, DisplayName: tc.display, Address: tc.address, Claim: `"author"`,
			}})
			input := storetest.MustPeopleInputs(t, s, version.ID)
			require.Len(t, input.Actors, 1)
			require.Equal(t, tc.key, input.Actors[0].ActorKey)
			require.Equal(t, tc.display, input.Actors[0].DisplayName)
			require.Equal(t, tc.address, input.Actors[0].Address)
			if tc.candidate {
				candidates, _, err := s.PersonCandidates(t.Context(), "open", 10, 0)
				require.NoError(t, err)
				require.Len(t, candidates, 1)
				require.Equal(t, tc.want, candidates[0].DisplayName)
				require.Equal(t, tc.key, candidates[0].ActorKey)
				return
			}
			require.Len(t, input.Bindings[tc.key], 1)
			person := input.Bindings[tc.key][0]
			require.Equal(t, tc.want, person.DisplayName)
			var identity string
			require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT kind || ':' || value_normalized FROM person_identities WHERE person_id=$1`, person.PersonID).Scan(&identity))
			require.Equal(t, tc.key, identity)
		})
	}
}

func checkDocumentPeopleProvisioningKeepsPublishedVersionsCurrent(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	for index, address := range []string{"ada@example.test", "grace@example.test"} {
		version := storetest.SeedDocumentPeopleEvent(t, s, address+".txt", storetest.FakeSHA256([]byte(address)), []document.DocumentEventActorV1{{
			Role: "sender", ActorKey: "email:" + address, Address: address, DisplayName: address, Claim: `"sender"`,
		}})
		input := storetest.MustPeopleInputs(t, s, version.ID)
		storetest.MustPublishPeople(t, s, storetest.DocumentPeoplePublicationForInput(t, input))
		targets, err := s.MissingDocumentPeopleTargetsAfter(t.Context(), document.PersonResolverFingerprint(), "", 100)
		require.NoError(t, err)
		require.Empty(t, targets, "provisioning another sender must not invalidate published versions")
		var generations int
		require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT count(*) FROM document_people_generations`).Scan(&generations))
		require.Equal(t, index+1, generations)
	}
}

func checkDocumentPeopleNameAliasIsOnlyASuggestion(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	person := storetest.MustPerson(t, s, "Ada", "operator")
	storetest.MustAddIdentity(t, s, person.PersonID, person.Revision, peoplestore.PersonIdentity{
		Kind: "name_alias", ValueDisplay: "Ada", Origin: "operator",
		EvidenceKind: "operator_assertion", EvidenceID: "alias-a", Confidence: "name_candidate",
	})
	version := storetest.SeedDocumentPeopleEvent(t, s, "alias.txt", "b1", []document.DocumentEventActorV1{{
		Role: "author", ActorKey: "name_alias:ada", DisplayName: "Ada", Claim: `"Ada"`,
	}})
	input := storetest.MustPeopleInputs(t, s, version.ID)
	require.Empty(t, input.Bindings["name_alias:ada"])
	var suggestion string
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT suggested_person_id FROM person_match_candidates WHERE reason='name_only'`).Scan(&suggestion))
	require.Equal(t, person.PersonID, suggestion)
}

func checkDocumentPeopleSkipsCandidateForControlCharacterAlias(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	for _, key := range []string{"name_alias:jane example\x00", "name_alias:jane example\x1ejohn example"} {
		s := newStore(t)
		if s.PostgresSchema != "" && strings.ContainsRune(key, 0) {
			continue // PostgreSQL text cannot store NUL, so only SQLite vaults hold such keys.
		}
		// Earlier document-events generations stored these keys from raw file metadata.
		version := storetest.SeedDocumentPeopleEvent(t, s, "control.pdf", storetest.FakeSHA256([]byte(key)), []document.DocumentEventActorV1{{
			Role: "author", ActorKey: key, DisplayName: strings.TrimPrefix(key, "name_alias:"), Claim: `"author"`,
		}})
		input, err := s.PrepareDocumentPeopleInputs(t.Context(), version.ID)
		require.NoError(t, err, "a stored key the candidate queue rejects must not fail the version")
		require.Len(t, input.Actors, 1)
		require.Empty(t, input.Bindings[key])
		require.Zero(t, input.CandidateOverflow)
		candidates, _, err := s.PersonCandidates(t.Context(), "open", 10, 0)
		require.NoError(t, err)
		require.Empty(t, candidates)

		raw, err := canonical.Marshal(input)
		require.NoError(t, err)
		head := storetest.MustPublishPeople(t, s, peoplestore.DocumentPeoplePublication{
			People: document.DocumentPeopleV1{ContractVersion: document.PersonContractV1,
				ContentVersionID: version.ID, EventGenerationID: input.EventGenerationID,
				Edges: []document.DocumentPersonEdgeV1{}},
			Resolution:   peoplestore.DocumentPeopleResolution{UnresolvedActors: 1},
			InputsSHA256: storetest.FakeSHA256(raw), ResolverFingerprint: document.PersonResolverFingerprint(),
			NodeID: input.NodeID, BindingEpoch: input.BindingEpoch, AssertionRevisions: input.AssertionRevisions, NodeRevision: input.NodeRevision,
		})
		require.Equal(t, peoplestore.DocumentPeopleStatePublished, head.State)
		targets, err := s.MissingDocumentPeopleTargetsAfter(t.Context(), document.PersonResolverFingerprint(), "", 10)
		require.NoError(t, err)
		require.Empty(t, targets, "the backfill must stop selecting the published version")
	}
}

func checkDocumentPeopleReusedIdentitySuggestsOnlyActiveOwner(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	old := storetest.MustPerson(t, s, "Previous Owner", "operator")
	identity := peoplestore.PersonIdentity{Kind: "email", ValueDisplay: "reused@example.test", Origin: "operator",
		EvidenceKind: "operator_assertion", EvidenceID: "reassigned-address", Confidence: "operator_asserted"}
	storetest.MustAddIdentity(t, s, old.PersonID, old.Revision, identity)
	old = storetest.MustPersonByID(t, s, old.PersonID)
	mustRetirePerson(t, s, old.PersonID, old.Revision)
	version := storetest.SeedDocumentPeopleEvent(t, s, "reused.txt", "b3", []document.DocumentEventActorV1{{
		Role: "sender", ActorKey: "email:reused@example.test", Address: "reused@example.test", Claim: `"Sender"`,
	}})
	input := storetest.MustPeopleInputs(t, s, version.ID)
	require.Len(t, input.Bindings["email:reused@example.test"], 1)
	require.Equal(t, "retired", input.Bindings["email:reused@example.test"][0].State)
	candidates, _, err := s.PersonCandidates(ctx, "open", 10, 0)
	require.NoError(t, err)
	require.Empty(t, candidates)

	current := storetest.MustPerson(t, s, "Current Owner", "operator")
	storetest.MustAddIdentity(t, s, current.PersonID, current.Revision, identity)
	input = storetest.MustPeopleInputs(t, s, version.ID)
	require.Len(t, input.Bindings["email:reused@example.test"], 2, "the reused identity must remain ambiguous")
	require.ElementsMatch(t, []string{old.PersonID, current.PersonID}, []string{
		input.Bindings["email:reused@example.test"][0].PersonID, input.Bindings["email:reused@example.test"][1].PersonID,
	})
	candidates, _, err = s.PersonCandidates(ctx, "open", 10, 0)
	require.NoError(t, err)
	require.Len(t, candidates, 1)
	require.Equal(t, current.PersonID, candidates[0].SuggestedPersonID)
}

func checkDocumentPeopleRetiredNameAliasKeepsUnassignedCandidate(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	person := storetest.MustPerson(t, s, "Former Author", "operator")
	storetest.MustAddIdentity(t, s, person.PersonID, person.Revision, peoplestore.PersonIdentity{
		Kind: "name_alias", ValueDisplay: "Former Author", Origin: "operator",
		EvidenceKind: "operator_assertion", EvidenceID: "retired-alias", Confidence: "name_candidate",
	})
	person = storetest.MustPersonByID(t, s, person.PersonID)
	mustRetirePerson(t, s, person.PersonID, person.Revision)
	version := storetest.SeedDocumentPeopleEvent(t, s, "retired-alias.txt", "b4", []document.DocumentEventActorV1{{
		Role: "author", ActorKey: "name_alias:former author", DisplayName: "Former Author", Claim: `"Former Author"`,
	}})
	input := storetest.MustPeopleInputs(t, s, version.ID)
	require.Empty(t, input.Bindings["name_alias:former author"])
	candidates, _, err := s.PersonCandidates(ctx, "open", 10, 0)
	require.NoError(t, err)
	require.Len(t, candidates, 1)
	require.Empty(t, candidates[0].SuggestedPersonID)
	require.Equal(t, "name_only", candidates[0].Reason)
}

func checkDocumentPeopleDisplayOnlyActorRemainsUnresolved(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	version := storetest.SeedDocumentPeopleEvent(t, s, "display-only.txt", "b2", []document.DocumentEventActorV1{{
		Role: "author", DisplayName: "An unnamed contributor", Claim: `"contributor"`,
	}})
	input := storetest.MustPeopleInputs(t, s, version.ID)
	require.Len(t, input.Actors, 1)
	require.Empty(t, input.Bindings)
	var candidates int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT count(*) FROM person_match_candidates`).Scan(&candidates))
	require.Zero(t, candidates)
}

func checkDocumentPeopleLoadFailureHasNoPublishableInputs(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	input, err := s.PrepareDocumentPeopleInputs(t.Context(), "00000000-0000-4000-8000-000000000099")
	require.ErrorIs(t, err, corestore.ErrNotFound)
	require.Empty(t, input.ContentVersionID)
}

func checkDocumentPeopleDerivationDoesNotMutateAuditedAuthority(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	version := storetest.SeedDocumentPeopleEvent(t, s, "audited.txt", "d7", nil)
	audited := storetest.MustDir(t, s, s.RootID(), "Audited")
	storetest.SeedInitialAuditAuthority(t, s, audited.ID)

	input := storetest.MustPeopleInputs(t, s, version.ID)
	require.Len(t, input.Actors, 1)
	require.Empty(t, input.Bindings["email:ada@example.test"])

	raw, err := canonical.Marshal(input)
	require.NoError(t, err)
	publication := peoplestore.DocumentPeoplePublication{
		People: document.DocumentPeopleV1{
			ContractVersion:   document.PersonContractV1,
			ContentVersionID:  version.ID,
			EventGenerationID: input.EventGenerationID,
			Edges:             []document.DocumentPersonEdgeV1{},
		},
		Resolution:   peoplestore.DocumentPeopleResolution{UnresolvedActors: 1},
		InputsSHA256: storetest.FakeSHA256(raw), ResolverFingerprint: document.PersonResolverFingerprint(),
		NodeID: input.NodeID, BindingEpoch: input.BindingEpoch, AssertionRevisions: input.AssertionRevisions, NodeRevision: input.NodeRevision,
	}
	head := storetest.MustPublishPeople(t, s, publication)
	require.Equal(t, peoplestore.DocumentPeopleStatePublished, head.State)
	require.Zero(t, head.EdgeCount)

	var people, identities, candidates int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT count(*) FROM persons`).Scan(&people))
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT count(*) FROM person_identities`).Scan(&identities))
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT count(*) FROM person_match_candidates`).Scan(&candidates))
	require.Zero(t, people)
	require.Zero(t, identities)
	require.Zero(t, candidates)
}

func checkDocumentPeopleResolverInputsOpensNameOnlyCandidate(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	actor := document.DocumentEventActorV1{ActorKey: "name_alias:ada lovelace", Claim: `"Ada Lovelace"`,
		DisplayName: "Ada Lovelace", Ordinal: 0, Role: "author"}
	secondActor := actor
	secondActor.Role = "last_saved_by"
	version := storetest.SeedDocumentPeopleEvent(t, s, "name.txt", "d2", []document.DocumentEventActorV1{actor, secondActor})

	input := storetest.MustPeopleInputs(t, s, version.ID)
	require.Empty(t, input.Bindings[actor.ActorKey])
	var people, candidates int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT count(*) FROM persons`).Scan(&people))
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT count(*) FROM person_match_candidates WHERE state='open' AND reason='name_only'`).Scan(&candidates))
	require.Zero(t, people)
	require.Equal(t, 1, candidates)
	var evidence []byte
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT evidence_json FROM person_match_candidates`).Scan(&evidence))
	occurrences, err := photostore.DecodeStoredCandidateEvidence(evidence)
	require.NoError(t, err)
	require.Len(t, occurrences, 2)

	storetest.MustPeopleInputs(t, s, version.ID)
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT count(*) FROM person_match_candidates`).Scan(&candidates))
	require.Equal(t, 1, candidates, "replay must reuse the evidence-keyed candidate")
}

func TestDocumentPeopleResolverInputsRejectsAuthorityBeyondAllocationBound(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	version := storetest.SeedDocumentPeopleEvent(t, s, "bounded.txt", "d6", nil)
	storetest.MustExec(t, s.DB, `WITH RECURSIVE seq(value) AS (
		VALUES(1) UNION ALL SELECT value+1 FROM seq WHERE value<=?
	) INSERT INTO custodian_assignments(assignment_id,scope_kind,node_id,content_version_id,raw_label,raw_label_folded,rank,basis,source_ref,recorded_at)
	SELECT printf('assignment-%05d',value),'document',?,?,'Synthetic','synthetic','additional','operator_assigned','test',? FROM seq`,
		document.MaxPersonEdgesPerVersion+1, version.NodeID, version.ID, corestore.NowRFC3339())
	input, err := s.PrepareDocumentPeopleInputs(t.Context(), version.ID)
	require.ErrorIs(t, err, peoplestore.ErrPeopleInputsTooLarge)
	require.Empty(t, input.Custodians)
	var people int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT count(*) FROM persons`).Scan(&people))
	require.Zero(t, people, "bounds are checked before identity provisioning")
	require.NoError(t, s.MarkDocumentPeopleFailed(t.Context(), input, "input_over_limit"))
	_, head, err := s.DocumentPeopleForVersion(t.Context(), version.ID)
	require.NoError(t, err)
	require.Equal(t, peoplestore.DocumentPeopleStateUnavailable, head.State)
}

func TestDocumentPeopleResolverInputsCountsCandidateQueueOverflow(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	storetest.MustExec(t, s.DB, `WITH RECURSIVE seq(value) AS (
		VALUES(1) UNION ALL SELECT value+1 FROM seq WHERE value<?
	) INSERT INTO person_match_candidates(candidate_id,actor_key,display_name,reason,evidence_json,evidence_sha256,occurrence_count,revision,state,created_at)
	SELECT printf('00000000-0000-4000-8000-%012x',value),printf('name_alias:synthetic-%d',value),'Synthetic','name_only','[]',printf('%064x',value),1,1,'open',? FROM seq`,
		photostore.MaxOpenPersonCandidates, corestore.NowRFC3339())
	actor := document.DocumentEventActorV1{ActorKey: "name_alias:queue overflow", Claim: `"Queue Overflow"`,
		DisplayName: "Queue Overflow", Ordinal: 0, Role: "author"}
	version := storetest.SeedDocumentPeopleEvent(t, s, "overflow.txt", "d4", []document.DocumentEventActorV1{actor})
	input := storetest.MustPeopleInputs(t, s, version.ID)
	require.EqualValues(t, 1, input.CandidateOverflow)
}

func checkDocumentPeopleResolverInputsHonorsExternalUIDUnlink(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	person := storetest.MustPerson(t, s, "Synthetic transfer person", "transfer")
	identity := peoplestore.PersonExternalIdentity{PersonID: person.PersonID, System: "msgvault", ArchiveID: "synthetic",
		UID: "person-1", UIDKind: "vcard_uid", UIDState: "current", DisplayNameSnapshot: person.DisplayName}
	mustLinkIdentity(t, s, identity, person.Revision)
	key, err := document.ExternalPersonActorKey(identity.System, identity.ArchiveID, identity.UID)
	require.NoError(t, err)
	version := storetest.SeedDocumentPeopleEvent(t, s, "external.txt", "d5", []document.DocumentEventActorV1{{
		Role: "sender", ActorKey: key, DisplayName: person.DisplayName, Claim: `"external sender"`,
	}})
	input := storetest.MustPeopleInputs(t, s, version.ID)
	require.Len(t, input.Bindings[key], 1)
	require.Equal(t, person.PersonID, input.Bindings[key][0].PersonID)
	require.NotEqual(t, "retired", input.Bindings[key][0].State)

	person = storetest.MustPersonByID(t, s, person.PersonID)
	require.NoError(t, s.UnlinkExternalIdentity(t.Context(), identity.System, identity.ArchiveID, identity.UID, person.Revision))
	input = storetest.MustPeopleInputs(t, s, version.ID)
	require.Len(t, input.Bindings[key], 1)
	require.Equal(t, "retired", input.Bindings[key][0].State)
	var candidates int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT count(*) FROM person_match_candidates`).Scan(&candidates))
	require.Zero(t, candidates, "an explicit unlink suppresses the transfer key instead of opening fallback review")
}

func checkPublishDocumentPeopleRejectsChangedInputsBeforeWriting(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	for _, test := range []struct {
		name   string
		mutate func(*testing.T, *store.Store, peoplestore.DocumentPeopleInputs)
	}{
		{"binding epoch", func(t *testing.T, s *store.Store, _ peoplestore.DocumentPeopleInputs) {
			t.Helper()
			person := storetest.MustPerson(t, s, "Another person", "operator")
			mustRetirePerson(t, s, person.PersonID, person.Revision)
		}},
		{"document assertion", func(t *testing.T, s *store.Store, input peoplestore.DocumentPeopleInputs) {
			t.Helper()
			person := storetest.MustPerson(t, s, "Another person", "operator")
			storetest.MustAssertPerson(t, s, photostore.PersonDocumentAssertion{ContentVersionID: input.ContentVersionID, PersonID: person.PersonID, Role: "author", Action: "assert", Revision: 1})
		}},
		{"event generation", func(t *testing.T, s *store.Store, input peoplestore.DocumentPeopleInputs) {
			t.Helper()
			require.NoError(t, s.EnsureDocumentEventRecipe(t.Context(), storetest.FakeHash("e1")))
			targets, err := s.MissingDocumentEventTargetsAfter(t.Context(), storetest.FakeHash("e1"), "", 100)
			require.NoError(t, err)
			target := storetest.ByTargetID(targets, input.ContentVersionID)
			require.Equal(t, input.ContentVersionID, target.ContentVersionID)
			record := storetest.DocumentEventRecord(t, s.VaultID(), input.ContentVersionID, "d4")
			_, err = s.PublishDocumentEvents(t.Context(), target, storetest.FakeHash("e1"),
				storetest.RequireDocumentEventInputsSHA256(t, s, target), storetest.MustMarshalDocumentEvents(t, record))
			require.NoError(t, err)
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := newStore(t)
			version := storetest.SeedDocumentPeopleEvent(t, s, "fence.txt", "d3", nil)
			input := storetest.MustPeopleInputs(t, s, version.ID)
			publication := storetest.DocumentPeoplePublicationForInput(t, input)
			test.mutate(t, s, input)

			_, err := s.PublishDocumentPeople(t.Context(), publication)
			require.ErrorIs(t, err, peoplestore.ErrPeopleInputsChanged)
			var generations int
			require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT count(*) FROM document_people_generations`).Scan(&generations))
			require.Zero(t, generations)
		})
	}
}

func checkPublishDocumentPeopleReplayInputIdentity(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	version := storetest.SeedDocumentPeopleEvent(t, s, "publish.txt", "e1", nil)
	input := storetest.MustPeopleInputs(t, s, version.ID)
	publication := storetest.DocumentPeoplePublicationForInput(t, input)

	_, cursor, err := s.VaultChanges(t.Context(), "", 500)
	require.NoError(t, err)
	first := storetest.MustPublishPeople(t, s, publication)
	require.Equal(t, peoplestore.DocumentPeopleStatePublished, first.State)
	require.EqualValues(t, 1, first.EdgeCount)
	var epoch int64
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT publication_epoch FROM document_people_state WHERE singleton=1`).Scan(&epoch))
	require.EqualValues(t, 2, epoch)

	second := storetest.MustPublishPeople(t, s, publication)
	require.Equal(t, first.GenerationID, second.GenerationID)
	require.Equal(t, first.PublishedAt, second.PublishedAt)
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT publication_epoch FROM document_people_state WHERE singleton=1`).Scan(&epoch))
	require.EqualValues(t, 2, epoch)

	publication.InputsSHA256 = storetest.FakeHash("ab")
	third := storetest.MustPublishPeople(t, s, publication)
	require.NotEqual(t, first.GenerationID, third.GenerationID)
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT publication_epoch FROM document_people_state WHERE singleton=1`).Scan(&epoch))
	require.EqualValues(t, 3, epoch)

	edges, head, err := s.DocumentPeopleForVersion(t.Context(), version.ID)
	require.NoError(t, err)
	require.Equal(t, third.GenerationID, head.GenerationID)
	require.Equal(t, publication.People.Edges, edges)
	changes, cursor, err := s.VaultChanges(t.Context(), cursor, 500)
	require.NoError(t, err)
	require.Len(t, changes, 1, "first publication emits; identical and input-only replays stay silent")
	require.Equal(t, "processed", changes[0].Kind)
	require.Equal(t, version.NodeID, changes[0].NodeID)
	moved := storetest.MustMove(t, s, version.NodeID, s.RootID(), "renamed.txt", publication.NodeRevision)
	publication.NodeRevision = moved.Revision
	storetest.MustPublishPeople(t, s, publication)
	changes, cursor, err = s.VaultChanges(t.Context(), cursor, 500)
	require.NoError(t, err)
	require.Len(t, changes, 1)
	require.Equal(t, "moved", changes[0].Kind, "same-checksum freshness repair stays silent")
	publication.People.Edges = []document.DocumentPersonEdgeV1{}
	for _, overLimit := range []bool{false, true, true} {
		publication.Resolution.OverLimit = overLimit
		storetest.MustPublishPeople(t, s, publication)
	}
	changes, _, err = s.VaultChanges(t.Context(), cursor, 500)
	require.NoError(t, err)
	require.Len(t, changes, 2, "changed checksum and changed state each emit; identical replay stays silent")
	for _, change := range changes {
		require.Equal(t, "processed", change.Kind)
		require.Equal(t, moved.Revision, change.Revision)
	}
}

func TestPublishDocumentPeopleDetectsCollisionAndRollsBackForeignKeyFailure(t *testing.T) {
	t.Parallel()
	t.Run("immutable collision", func(t *testing.T) {
		s := storetest.New(t)
		version := storetest.SeedDocumentPeopleEvent(t, s, "collision.txt", "e2", nil)
		input := storetest.MustPeopleInputs(t, s, version.ID)
		publication := storetest.DocumentPeoplePublicationForInput(t, input)
		raw, checksum, err := document.MarshalDocumentPeopleV1(publication.People)
		require.NoError(t, err)
		generationID, err := peoplestore.DocumentPeopleGenerationID(publication, checksum)
		require.NoError(t, err)
		storetest.MustExec(t, s.DB, `INSERT INTO document_people_generations(generation_id,content_version_id,inputs_sha256,resolver_fingerprint,canonical_json,checksum,created_at) VALUES(?,?,?,?,?,?,?)`,
			generationID, version.ID, publication.InputsSHA256, publication.ResolverFingerprint, append(raw, '\n'), checksum, corestore.NowRFC3339())
		_, err = s.PublishDocumentPeople(t.Context(), publication)
		require.ErrorIs(t, err, peoplestore.ErrDocumentPeopleCorrupt)
		var heads int
		require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT count(*) FROM document_people_heads`).Scan(&heads))
		require.Zero(t, heads)
	})

	t.Run("foreign key rollback", func(t *testing.T) {
		s := storetest.New(t)
		version := storetest.SeedDocumentPeopleEvent(t, s, "rollback.txt", "e3", nil)
		input := storetest.MustPeopleInputs(t, s, version.ID)
		publication := storetest.DocumentPeoplePublicationForInput(t, input)
		publication.People.Edges[0].PersonID = "00000000-0000-4000-8000-000000000099"
		_, checksum, err := document.MarshalDocumentPeopleV1(publication.People)
		require.NoError(t, err)
		generationID, err := peoplestore.DocumentPeopleGenerationID(publication, checksum)
		require.NoError(t, err)
		_, err = s.PublishDocumentPeople(t.Context(), publication)
		require.Error(t, err)
		var generations int
		require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT count(*) FROM document_people_generations WHERE generation_id=?`, generationID).Scan(&generations))
		require.Zero(t, generations)
	})
}

func checkDocumentPeopleFailureRemainsRetryableAndCannotEraseSuccess(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	version := storetest.SeedDocumentPeopleEvent(t, s, "retry.txt", "f1", nil)
	input := storetest.MustPeopleInputs(t, s, version.ID)
	require.NoError(t, s.MarkDocumentPeopleFailed(t.Context(), input, "derivation_failed"))
	targets, err := s.MissingDocumentPeopleTargetsAfter(t.Context(), document.PersonResolverFingerprint(), "", 100)
	require.NoError(t, err)
	require.Len(t, targets, 1)

	publication := storetest.DocumentPeoplePublicationForInput(t, input)
	head := storetest.MustPublishPeople(t, s, publication)
	require.Equal(t, peoplestore.DocumentPeopleStatePublished, head.State)
	require.NoError(t, s.MarkDocumentPeopleFailed(t.Context(), input, "derivation_failed"))
	_, current, err := s.DocumentPeopleForVersion(t.Context(), version.ID)
	require.NoError(t, err)
	require.Equal(t, peoplestore.DocumentPeopleStatePublished, current.State)
	require.Empty(t, current.FailureReason)
}

func checkDocumentPeopleFailureReplacesOlderSuccessfulCoverage(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	version := storetest.SeedDocumentPeopleEvent(t, s, "stale-failure.txt", "f2", nil)
	input := storetest.MustPeopleInputs(t, s, version.ID)
	storetest.MustPublishPeople(t, s, storetest.DocumentPeoplePublicationForInput(t, input))
	var publicationEpoch int64
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT publication_epoch FROM document_people_state WHERE singleton=1`).Scan(&publicationEpoch))
	require.EqualValues(t, 2, publicationEpoch)
	storetest.MustExec(t, s.DB, `UPDATE document_people_state SET binding_epoch=binding_epoch+1`)
	newer := storetest.MustPeopleInputs(t, s, version.ID)
	require.NoError(t, s.MarkDocumentPeopleFailed(t.Context(), newer, "derivation_failed"))
	_, head, err := s.DocumentPeopleForVersion(t.Context(), version.ID)
	require.NoError(t, err)
	require.Equal(t, peoplestore.DocumentPeopleStateFailed, head.State)
	require.Equal(t, "derivation_failed", head.FailureReason)
	require.Equal(t, newer.BindingEpoch, head.BindingEpoch)
	var edges int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT count(*) FROM document_people WHERE content_version_id=$1`, version.ID).Scan(&edges))
	require.Zero(t, edges)
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT publication_epoch FROM document_people_state WHERE singleton=1`).Scan(&publicationEpoch))
	require.EqualValues(t, 3, publicationEpoch)
}

func checkDocumentPeopleReadsWithholdStaleAttributionAndRetainHistory(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	for _, change := range []string{"person merge", "event evidence"} {
		t.Run(change, func(t *testing.T) {
			s := newStore(t)
			ctx := t.Context()
			survivor := storetest.MustPerson(t, s, "Synthetic survivor", "operator")
			version := storetest.SeedDocumentPeopleEvent(t, s, "freshness.txt", "b1", nil)
			before := storetest.MustPeopleInputs(t, s, version.ID)
			publication := storetest.DocumentPeoplePublicationForInput(t, before)
			original := storetest.MustPublishPeople(t, s, publication)
			originalJSON, _, err := document.MarshalDocumentPeopleV1(publication.People)
			require.NoError(t, err)

			if change == "person merge" {
				absorbed := before.Bindings[before.Actors[0].ActorKey][0]
				_, err = s.MergePersons(ctx, survivor.PersonID, absorbed.PersonID,
					"00000000-0000-4000-8000-000000000011", survivor.Revision, absorbed.Revision)
			} else {
				_, err = s.PublishSourceMetadata(ctx, version.BlobHash, storetest.FakeHash("c7"), mustSourceMetadata(t, "changed evidence"))
			}
			require.NoError(t, err)
			edges, _, err := s.DocumentPeopleForVersion(ctx, version.ID)
			require.ErrorIs(t, err, corestore.ErrNotFound)
			require.Empty(t, edges)

			if change == "event evidence" {
				targets, err := s.MissingDocumentEventTargetsAfter(ctx, storetest.FakeHash("e0"), "", 100)
				require.NoError(t, err)
				target := storetest.ByTargetID(targets, version.ID)
				record := storetest.DocumentEventRecord(t, s.VaultID(), version.ID, "b2")
				_, err = s.PublishDocumentEvents(ctx, target, storetest.FakeHash("e0"),
					storetest.RequireDocumentEventInputsSHA256(t, s, target), storetest.MustMarshalDocumentEvents(t, record))
				require.NoError(t, err)
				_, _, err = s.DocumentPeopleForVersion(ctx, version.ID)
				require.ErrorIs(t, err, corestore.ErrNotFound, "new events still require new person attribution")
			}
			after := storetest.MustPeopleInputs(t, s, version.ID)
			publication = storetest.DocumentPeoplePublicationForInput(t, after)
			storetest.MustPublishPeople(t, s, publication)
			edges, _, err = s.DocumentPeopleForVersion(ctx, version.ID)
			require.NoError(t, err)
			require.Equal(t, publication.People.Edges, edges)
			if change == "person merge" {
				require.Equal(t, survivor.PersonID, edges[0].PersonID)
			}
			var retainedJSON []byte
			require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT canonical_json FROM document_people_generations WHERE generation_id=$1`, original.GenerationID).Scan(&retainedJSON))
			require.JSONEq(t, string(originalJSON), string(retainedJSON))
		})
	}
}

func checkDocumentPeopleMembershipChangesInvalidateOnlyAffectedDocument(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	for _, change := range []string{"trash", "restore", "replace"} {
		t.Run(change, func(t *testing.T) {
			s := newStore(t)
			ctx := t.Context()
			version := storetest.SeedDocumentPeopleEvent(t, s, "membership.txt", "a1", nil)
			other := storetest.SeedDocumentPeopleEvent(t, s, "unrelated.txt", "a2", nil)
			var ingestID string
			require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT ingest_id FROM provenance WHERE node_id=$1`, version.NodeID).Scan(&ingestID))
			person := storetest.MustPerson(t, s, "Synthetic Custodian", "operator")
			mustSetCustodian(t, s, peoplestore.CustodianRequest{
				Scope: peoplestore.CustodianScope{Kind: "collection", IngestID: ingestID}, PersonID: person.PersonID,
				RawLabel: "Synthetic Custodian", Rank: "primary", Basis: "operator_assigned", IfMatchRevision: 1,
			})
			node := storetest.MustNode(t, s, version.NodeID)
			if change == "restore" {
				node = storetest.MustTrash(t, s, node.ID, node.Revision)
			}
			before := storetest.MustPeopleInputs(t, s, version.ID)
			storetest.MustPublishPeople(t, s, storetest.DocumentPeoplePublicationForInput(t, before))
			unrelated := storetest.MustPeopleInputs(t, s, other.ID)
			storetest.MustPublishPeople(t, s, storetest.DocumentPeoplePublicationForInput(t, unrelated))

			var err error
			switch change {
			case "trash":
				_, _, err = s.Trash(ctx, node.ID, node.Revision)
			case "restore":
				_, _, err = s.Restore(ctx, node.ID, node.Revision)
			case "replace":
				_, _, err = s.ReplaceContent(ctx, node.ID, node.Revision, storetest.FakeHash("a4"), 12, "text/plain")
			}
			require.NoError(t, err)
			edges, _, err := s.DocumentPeopleForVersion(ctx, version.ID)
			require.ErrorIs(t, err, corestore.ErrNotFound)
			require.Empty(t, edges)
			_, _, err = s.DocumentPeopleForVersion(ctx, other.ID)
			require.NoError(t, err, "unrelated attribution remains readable")
			after := storetest.MustPeopleInputs(t, s, version.ID)
			require.Equal(t, before.BindingEpoch, after.BindingEpoch)
			require.Equal(t, before.EventGenerationID, after.EventGenerationID)
			if change == "restore" {
				require.Empty(t, before.Custodians)
				require.Len(t, after.Custodians, 1)
			} else {
				require.Len(t, before.Custodians, 1)
				require.Empty(t, after.Custodians)
			}
			_, err = s.PublishDocumentPeople(ctx, storetest.DocumentPeoplePublicationForInput(t, before))
			require.ErrorIs(t, err, peoplestore.ErrPeopleInputsChanged)
			require.ErrorIs(t, s.MarkDocumentPeopleFailed(ctx, before, "derivation_failed"), peoplestore.ErrPeopleInputsChanged)
			targets, err := s.MissingDocumentPeopleTargetsAfter(ctx, document.PersonResolverFingerprint(), "", 100)
			require.NoError(t, err)
			require.Equal(t, []peoplestore.DocumentPeopleTarget{{ContentVersionID: version.ID, NodeID: version.NodeID, Reason: "stale"}}, targets)
			storetest.MustPublishPeople(t, s, storetest.DocumentPeoplePublicationForInput(t, after))
			_, current, err := s.DocumentPeopleForVersion(ctx, version.ID)
			require.NoError(t, err)
			require.Equal(t, after.NodeRevision, current.NodeRevision)
			targets, err = s.MissingDocumentPeopleTargetsAfter(ctx, document.PersonResolverFingerprint(), "", 100)
			require.NoError(t, err)
			require.Empty(t, targets)
		})
	}
}

// checkPersonEditsKeepOtherDocumentsCurrent requires each edit to leave stale only the
// documents whose people it can change.
func checkPersonEditsKeepOtherDocumentsCurrent(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	photo, face := storetest.FaceForDecisionTest(t, s, "")
	letter := storetest.SeedDocumentPeopleEvent(t, s, "letter.txt", "d5", nil, querystore.DocumentEventsDeriverFingerprint)
	target := storetest.RequireDocumentEventTarget(t, s, photo.CurrentVersionID)
	record := storetest.DocumentEventRecord(t, s.VaultID(), photo.CurrentVersionID, "f1")
	record.DocumentKind = querystore.DocumentEventKindForMIMEType(target.MIMEType)
	_, err := s.PublishDocumentEvents(ctx, target, querystore.DocumentEventsDeriverFingerprint,
		storetest.RequireDocumentEventInputsSHA256(t, s, target), storetest.MustMarshalDocumentEvents(t, record))
	require.NoError(t, err)
	stale := func() []string {
		t.Helper()
		targets, err := s.MissingDocumentPeopleTargetsAfter(ctx, document.PersonResolverFingerprint(), "", 10)
		require.NoError(t, err)
		names := []string{}
		for _, target := range targets {
			names = append(names, map[string]string{photo.CurrentVersionID: "photo", letter.ID: "letter"}[target.ContentVersionID])
		}
		return names
	}
	// Both documents name the same author, who gets a person record on first publication.
	author := storetest.MustPeopleInputs(t, s, letter.ID).Bindings["email:ada@example.test"][0]
	friend := storetest.MustPerson(t, s, "Grace", "operator")
	for _, edit := range []struct {
		name string
		do   func()
		want []string
	}{
		{"create a person", func() { storetest.MustPerson(t, s, "Lin", "operator") }, []string{}},
		{"rename a linked person", func() {
			_, err := s.UpdatePerson(ctx, author.PersonID, author.Revision, "Ada Lovelace")
			require.NoError(t, err)
		}, []string{}},
		{"tag a person in a photo", func() { storetest.MustMarkPerson(t, s, photo.CurrentVersionID, friend.PersonID, "") }, []string{"photo"}},
		{"name a face", func() { storetest.DecideFaceForTest(t, s, photo, face.FaceID, friend.PersonID, "name") }, []string{"photo"}},
		{"assign a person to a document", func() {
			storetest.MustAssertPerson(t, s, photostore.PersonDocumentAssertion{ContentVersionID: letter.ID, PersonID: friend.PersonID, Role: "recipient", Action: "assert", Revision: 1})
		}, []string{"letter"}},
		{"add an email address", func() {
			storetest.MustAddIdentity(t, s, friend.PersonID, storetest.MustPersonByID(t, s, friend.PersonID).Revision, peoplestore.PersonIdentity{Kind: "email", ValueDisplay: "grace@example.test",
				Origin: "operator", EvidenceKind: "operator_assertion", EvidenceID: "address", Confidence: "operator_asserted"})
		}, []string{"letter", "photo"}},
	} {
		for _, id := range []string{photo.CurrentVersionID, letter.ID} {
			storetest.MustPublishPeople(t, s, storetest.DocumentPeoplePublicationForInput(t, storetest.MustPeopleInputs(t, s, id)))
		}
		require.Empty(t, stale(), edit.name)
		edit.do()
		require.ElementsMatch(t, edit.want, stale(), edit.name)
	}
}

// checkFaceDecisionGivesQueueSpaceToWaitingDocument covers a document whose name match found
// the review queue full: deciding a face suggestion must let it in, and nothing else reprocess.
func checkFaceDecisionGivesQueueSpaceToWaitingDocument(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	for _, path := range []string{"suggestion", "face"} {
		t.Run(path, func(t *testing.T) { checkQueueSpaceAfterFaceDecision(t, newStore(t), path == "suggestion") })
	}
}

func checkQueueSpaceAfterFaceDecision(t *testing.T, s *store.Store, bySuggestion bool) {
	t.Helper()
	ctx := t.Context()
	faces := storetest.FaceCandidatePair(t, s)
	group, err := photostore.NewFaceCandidate(faces.Faces[:1], "", "")
	require.NoError(t, err)
	suggestion := storetest.OpenCandidateForTest(t, s, group)
	s.SetMaxOpenPersonCandidatesForTest(1)
	letter := storetest.SeedDocumentPeopleEvent(t, s, "letter.txt", "d5", nil, querystore.DocumentEventsDeriverFingerprint)
	waiting := storetest.SeedDocumentPeopleEvent(t, s, "waiting.txt", "d6", []document.DocumentEventActorV1{{
		Role: "author", ActorKey: "name_alias:lin", DisplayName: "Lin", Claim: "Lin",
	}}, querystore.DocumentEventsDeriverFingerprint)
	storetest.MustPublishPeople(t, s, storetest.DocumentPeoplePublicationForInput(t, storetest.MustPeopleInputs(t, s, letter.ID)))
	input := storetest.MustPeopleInputs(t, s, waiting.ID)
	require.EqualValues(t, 1, input.CandidateOverflow)
	digest, err := input.Digest()
	require.NoError(t, err)
	publication := peoplestore.DocumentPeoplePublication{
		People: document.DocumentPeopleV1{ContractVersion: document.PersonContractV1, ContentVersionID: waiting.ID,
			EventGenerationID: input.EventGenerationID, Edges: []document.DocumentPersonEdgeV1{}},
		Resolution:   peoplestore.DocumentPeopleResolution{UnresolvedActors: 1, CandidateOverflow: input.CandidateOverflow},
		InputsSHA256: digest, ResolverFingerprint: document.PersonResolverFingerprint(), NodeID: input.NodeID,
		NodeRevision: input.NodeRevision, BindingEpoch: input.BindingEpoch, AssertionRevisions: input.AssertionRevisions,
	}
	storetest.MustPublishPeople(t, s, publication)

	if bySuggestion {
		storetest.MustDecideCandidate(t, s, peoplestore.CandidateDecision{CandidateID: suggestion.CandidateID, ExpectedRevision: suggestion.Revision,
			Action: "new_person", DisplayName: "Grace"})
	} else {
		storetest.MustDecideFace(t, s, faces.Node.CurrentVersionID, photostore.PhotoFaceDecisionRequest{FaceID: faces.First.FaceID, PersonName: "Grace", Action: "name", Revision: faces.First.Revision})
	}
	targets, err := s.MissingDocumentPeopleTargetsAfter(ctx, document.PersonResolverFingerprint(), "", 10)
	require.NoError(t, err)
	require.Len(t, targets, 1)
	require.Equal(t, waiting.ID, targets[0].ContentVersionID)
	_, err = s.PublishDocumentPeople(ctx, publication)
	require.ErrorIs(t, err, peoplestore.ErrPeopleInputsChanged, "a result read while the queue was full must be read again")
	require.Zero(t, storetest.MustPeopleInputs(t, s, waiting.ID).CandidateOverflow)
}
