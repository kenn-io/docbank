package peoplestore_test

import (
	"fmt"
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

func checkRecordExternalUIDAliasesPreservesExistingHopBound(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	person := storetest.MustPerson(t, s, "Example Person", "operator")
	mustLinkIdentity(t, s, peoplestore.PersonExternalIdentity{PersonID: person.PersonID,
		System: "msgvault", ArchiveID: "example-archive", UID: "uid-32", UIDKind: "vcard_uid", UIDState: "current"}, person.Revision)
	for index := range 32 {
		require.NoError(t, s.RecordExternalUIDAliases(ctx, "msgvault", "example-archive",
			fmt.Sprintf("uid-%d", index+1), []string{fmt.Sprintf("uid-%d", index)}))
	}
	_, err := s.ResolveExternalPersonUID(ctx, "msgvault", "example-archive", "uid-0")
	require.NoError(t, err)
	err = s.RecordExternalUIDAliases(ctx, "msgvault", "example-archive", "uid-33", []string{"uid-32"})
	require.ErrorContains(t, err, "hop limit")
	resolved, err := s.ResolveExternalPersonUID(ctx, "msgvault", "example-archive", "uid-0")
	require.NoError(t, err)
	require.Equal(t, person.PersonID, resolved.PersonID)
	require.Equal(t, "uid-32", resolved.ResolvedUID)
}

func checkPersonExternalIdentityLimitRejectsNewAndAllowsExistingUpdate(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	person := storetest.MustPerson(t, s, "Ada", "operator")
	for index := range document.MaxPersonExternalIdentities {
		uid := fmt.Sprintf("uid-%02d", index)
		storetest.MustExec(t, s.DB, `INSERT INTO person_external_identities(person_id,system,archive_id,uid,uid_kind,uid_state,display_name_snapshot,linked_at,updated_at) VALUES($1,'msgvault','synthetic',$2,'vcard_uid','retired','','2026-09-12T00:00:00Z','2026-09-12T00:00:00Z')`, person.PersonID, uid)
	}
	identity := peoplestore.PersonExternalIdentity{PersonID: person.PersonID, System: "msgvault", ArchiveID: "synthetic",
		UID: "overflow", UIDKind: "vcard_uid", UIDState: "retired"}
	_, err := s.LinkExternalIdentity(t.Context(), identity, person.Revision)
	require.ErrorIs(t, err, photostore.ErrPersonIdentityConflict)
	identity.UID = "uid-00"
	identity.DisplayNameSnapshot = "Ada updated"
	updated := mustLinkIdentity(t, s, identity, person.Revision)
	require.Equal(t, "Ada updated", updated.DisplayNameSnapshot)
}

func checkPersonExternalIdentityForwardsAndHonorsUnlinkedTombstone(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	person := storetest.MustPerson(t, s, "Ada", "transfer")
	oldIdentity := peoplestore.PersonExternalIdentity{PersonID: person.PersonID, System: "msgvault", ArchiveID: "synthetic",
		UID: "old", UIDKind: "vcard_uid", UIDState: "current", DisplayNameSnapshot: "Ada"}
	mustLinkIdentity(t, s, oldIdentity, person.Revision)
	person = storetest.MustPersonByID(t, s, person.PersonID)
	require.NoError(t, s.RecordExternalUIDAliases(ctx, "msgvault", "synthetic", "middle", []string{"old"}))
	require.NoError(t, s.RecordExternalUIDAliases(ctx, "msgvault", "synthetic", "new", []string{"middle"}))
	person = storetest.MustPersonByID(t, s, person.PersonID)
	newIdentity := oldIdentity
	newIdentity.UID = "new"
	mustLinkIdentity(t, s, newIdentity, person.Revision)
	resolved, err := s.ResolveExternalPersonUID(ctx, "msgvault", "synthetic", "old")
	require.NoError(t, err)
	require.Equal(t, person.PersonID, resolved.PersonID)
	require.Equal(t, "new", resolved.ResolvedUID)
	require.True(t, resolved.Forwarded)

	person = storetest.MustPersonByID(t, s, person.PersonID)
	require.NoError(t, s.UnlinkExternalIdentity(ctx, "msgvault", "synthetic", "new", person.Revision))
	_, err = s.ResolveExternalPersonUID(ctx, "msgvault", "synthetic", "old")
	require.ErrorIs(t, err, corestore.ErrNotFound)
}

func checkRecordExternalUIDAliasesRetiresCurrentIdentity(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	for _, targetExists := range []bool{false, true} {
		t.Run(fmt.Sprintf("target exists=%t", targetExists), func(t *testing.T) {
			s := newStore(t)
			ctx := t.Context()
			owner := storetest.MustPerson(t, s, "Original owner", "operator")
			identity := peoplestore.PersonExternalIdentity{PersonID: owner.PersonID, System: "msgvault", ArchiveID: "synthetic",
				UID: "old", UIDKind: "vcard_uid", UIDState: "current"}
			mustLinkIdentity(t, s, identity, owner.Revision)
			owner = storetest.MustPersonByID(t, s, owner.PersonID)
			var target photostore.Person
			if targetExists {
				target = storetest.MustPerson(t, s, "Surviving owner", "operator")
				mustLinkIdentity(t, s, peoplestore.PersonExternalIdentity{PersonID: target.PersonID, System: "msgvault", ArchiveID: "synthetic",
					UID: "new", UIDKind: "vcard_uid", UIDState: "current"}, target.Revision)
			}
			require.NoError(t, s.RecordExternalUIDAliases(ctx, "msgvault", "synthetic", "new", []string{"old"}))
			identities, err := s.PersonExternalIdentities(ctx, owner.PersonID)
			require.NoError(t, err)
			require.Len(t, identities, 1)
			require.Equal(t, "retired", identities[0].UIDState)
			keys, err := s.ActorKeysForPerson(ctx, peoplestore.PersonActorKeysRequest{PersonID: owner.PersonID})
			require.NoError(t, err)
			require.Empty(t, keys.Items)
			changed := storetest.MustPersonByID(t, s, owner.PersonID)
			require.Equal(t, owner.Revision+1, changed.Revision)
			_, err = s.LinkExternalIdentity(ctx, identity, owner.Revision)
			require.ErrorIs(t, err, corestore.ErrStaleRevision)
			_, err = s.LinkExternalIdentity(ctx, identity, changed.Revision)
			require.ErrorIs(t, err, photostore.ErrPersonIdentityConflict)
			resolved, err := s.ResolveExternalPersonUID(ctx, "msgvault", "synthetic", "old")
			if targetExists {
				require.NoError(t, err)
				require.Equal(t, target.PersonID, resolved.PersonID)
			} else {
				require.ErrorIs(t, err, corestore.ErrNotFound)
			}
		})
	}
}

func checkLinkExternalIdentityRejectsCurrentAlias(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	person := storetest.MustPerson(t, s, "Example Person", "operator")
	require.NoError(t, s.RecordExternalUIDAliases(ctx, "msgvault", "synthetic", "new", []string{"old"}))
	_, err := s.LinkExternalIdentity(ctx, peoplestore.PersonExternalIdentity{PersonID: person.PersonID, System: "msgvault", ArchiveID: "synthetic",
		UID: "old", UIDKind: "vcard_uid", UIDState: "current"}, person.Revision)
	require.ErrorIs(t, err, photostore.ErrPersonIdentityConflict)
	identities, err := s.PersonExternalIdentities(ctx, person.PersonID)
	require.NoError(t, err)
	require.Empty(t, identities)
}

func checkPersonExternalCurrentIdentityRequiresAliasTransition(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	person := storetest.MustPerson(t, s, "Ada", "operator")
	identity := peoplestore.PersonExternalIdentity{PersonID: person.PersonID, System: "msgvault", ArchiveID: "synthetic",
		UID: "one", UIDKind: "vcard_uid", UIDState: "current"}
	mustLinkIdentity(t, s, identity, person.Revision)
	person = storetest.MustPersonByID(t, s, person.PersonID)
	identity.UID = "two"
	_, err := s.LinkExternalIdentity(t.Context(), identity, person.Revision)
	require.ErrorIs(t, err, photostore.ErrPersonIdentityConflict)
	identities, err := s.PersonExternalIdentities(t.Context(), person.PersonID)
	require.NoError(t, err)
	require.Len(t, identities, 1)
	require.Equal(t, "one", identities[0].UID)
	require.Equal(t, "current", identities[0].UIDState)
}

func checkPersonExternalIdentityCannotBeLinkedToAnotherPerson(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	owner := storetest.MustPerson(t, s, "Owner", "operator")
	other := storetest.MustPerson(t, s, "Other", "operator")
	identity := peoplestore.PersonExternalIdentity{PersonID: owner.PersonID, System: "msgvault", ArchiveID: "synthetic",
		UID: "shared", UIDKind: "vcard_uid", UIDState: "current"}
	mustLinkIdentity(t, s, identity, owner.Revision)
	identity.PersonID = other.PersonID
	_, err := s.LinkExternalIdentity(t.Context(), identity, other.Revision)
	require.ErrorIs(t, err, photostore.ErrPersonIdentityConflict)
	resolved, err := s.ResolveExternalPersonUID(t.Context(), "msgvault", "synthetic", "shared")
	require.NoError(t, err)
	require.Equal(t, owner.PersonID, resolved.PersonID)
	unchanged := storetest.MustPersonByID(t, s, other.PersonID)
	require.Equal(t, other.Revision, unchanged.Revision)
}

func checkRecordExternalUIDAliasesRetargetsAfterSplit(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	var people []photostore.Person
	for _, uid := range []string{"survivor", "split"} {
		person := storetest.MustPerson(t, s, uid, "transfer")
		mustLinkIdentity(t, s, peoplestore.PersonExternalIdentity{
			PersonID: person.PersonID, System: "msgvault", ArchiveID: "synthetic",
			UID: uid, UIDKind: "vcard_uid", UIDState: "current",
		}, person.Revision)
		people = append(people, person)
	}
	require.NoError(t, s.RecordExternalUIDAliases(t.Context(), "msgvault", "synthetic", "survivor", []string{"retired"}))
	resolved, err := s.ResolveExternalPersonUID(t.Context(), "msgvault", "synthetic", "retired")
	require.NoError(t, err)
	require.Equal(t, people[0].PersonID, resolved.PersonID)

	require.NoError(t, s.RecordExternalUIDAliases(t.Context(), "msgvault", "synthetic", "split", []string{"retired"}))
	resolved, err = s.ResolveExternalPersonUID(t.Context(), "msgvault", "synthetic", "retired")
	require.NoError(t, err)
	require.Equal(t, people[1].PersonID, resolved.PersonID)
	require.Equal(t, "split", resolved.ResolvedUID)
}

func checkPersonActorKeysPaginationValidatesCursor(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	person := storetest.MustPerson(t, s, "Ada", "operator")
	for index, address := range []string{"Ada@example.test", "Grace@example.test"} {
		storetest.MustAddIdentity(t, s, person.PersonID, person.Revision, peoplestore.PersonIdentity{
			Kind: "email", ValueDisplay: address, Origin: "operator", EvidenceKind: "operator_assertion",
			EvidenceID: "claim-" + string(rune('a'+index)), Confidence: "operator_asserted",
		})
		person = storetest.MustPersonByID(t, s, person.PersonID)
	}
	first, err := s.ActorKeysForPerson(t.Context(), peoplestore.PersonActorKeysRequest{PersonID: person.PersonID, Limit: 1})
	require.NoError(t, err)
	require.Equal(t, []string{"email:ada@example.test"}, first.Items)
	require.EqualValues(t, 2, first.Total)
	require.NotEmpty(t, first.NextCursor)
	second, err := s.ActorKeysForPerson(t.Context(), peoplestore.PersonActorKeysRequest{PersonID: person.PersonID, Limit: 1, Cursor: first.NextCursor})
	require.NoError(t, err)
	require.Equal(t, []string{"email:grace@example.test"}, second.Items)
	require.Empty(t, second.NextCursor)
	_, err = s.ActorKeysForPerson(t.Context(), peoplestore.PersonActorKeysRequest{PersonID: person.PersonID, Limit: 1, Cursor: first.NextCursor + "?"})
	require.ErrorIs(t, err, photostore.ErrInvalidPerson)
	other := storetest.MustPerson(t, s, "Other", "operator")
	_, err = s.ActorKeysForPerson(t.Context(), peoplestore.PersonActorKeysRequest{PersonID: other.PersonID, Cursor: first.NextCursor})
	require.ErrorIs(t, err, photostore.ErrInvalidPerson)
}

func checkRecordExternalUIDAliasesRejectsCycleAtomically(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	person := storetest.MustPerson(t, s, "Example Person", "operator")
	mustLinkIdentity(t, s, peoplestore.PersonExternalIdentity{PersonID: person.PersonID,
		System: "msgvault", ArchiveID: "synthetic", UID: "extra", UIDKind: "vcard_uid", UIDState: "current"}, person.Revision)
	person = storetest.MustPersonByID(t, s, person.PersonID)
	require.NoError(t, s.RecordExternalUIDAliases(t.Context(), "msgvault", "synthetic", "b", []string{"a"}))
	require.NoError(t, s.RecordExternalUIDAliases(t.Context(), "msgvault", "synthetic", "a", []string{"c"}))
	var epoch int64
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT binding_epoch FROM document_people_state WHERE singleton=1`).Scan(&epoch))
	err := s.RecordExternalUIDAliases(t.Context(), "msgvault", "synthetic", "c", []string{"extra", "a"})
	require.ErrorContains(t, err, "cycle")
	var count int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM person_external_uid_aliases WHERE retired_uid='extra'`).Scan(&count))
	require.Zero(t, count)
	var target string
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT surviving_uid FROM person_external_uid_aliases WHERE retired_uid='a'`).Scan(&target))
	require.Equal(t, "b", target)
	var unchangedEpoch int64
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT binding_epoch FROM document_people_state WHERE singleton=1`).Scan(&unchangedEpoch))
	require.Equal(t, epoch, unchangedEpoch)
	identities, err := s.PersonExternalIdentities(t.Context(), person.PersonID)
	require.NoError(t, err)
	require.Len(t, identities, 1)
	require.Equal(t, "current", identities[0].UIDState)
	unchanged := storetest.MustPersonByID(t, s, person.PersonID)
	require.Equal(t, person.Revision, unchanged.Revision)
}

func checkActorKeysForPersonForwardsMergedPersonID(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	survivor := storetest.MustPerson(t, s, "Survivor", "operator")
	absorbed := storetest.MustPerson(t, s, "Absorbed", "operator")
	absorbed, _ = storetest.AddTestPersonIdentity(t, s, absorbed, "email", "absorbed@example.test", "absorbed-email")
	operationID := uuid.NewString()
	mustMergePersons(t, s, survivor.PersonID, absorbed.PersonID, operationID, survivor.Revision, absorbed.Revision)
	page, err := s.ActorKeysForPerson(t.Context(), peoplestore.PersonActorKeysRequest{PersonID: absorbed.PersonID, Limit: 10})
	require.NoError(t, err)
	require.Equal(t, []string{"email:absorbed@example.test"}, page.Items)
}
