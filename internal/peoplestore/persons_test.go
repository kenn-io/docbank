package peoplestore_test

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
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

func checkPersonRevisionFence(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	person := storetest.MustPerson(t, s, "Ada Lovelace", "operator")
	changed, err := s.UpdatePerson(ctx, person.PersonID, person.Revision, "Ada")
	require.NoError(t, err)
	require.Equal(t, person.Revision+1, changed.Revision)
	_, err = s.UpdatePerson(ctx, person.PersonID, person.Revision, "Stale overwrite")
	require.ErrorIs(t, err, corestore.ErrStaleRevision)
	read := storetest.MustPersonByID(t, s, person.PersonID)
	require.Equal(t, "Ada", read.DisplayName)
}

func checkPersonIdentityAuthorityAndSharedContactPoints(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	ada := storetest.MustPerson(t, s, "Ada Lovelace", "operator")
	identity := peoplestore.PersonIdentity{Kind: "email", ValueDisplay: "Ada@EXAMPLE.TEST", Origin: "operator",
		EvidenceKind: "operator_assertion", EvidenceID: "claim\x00\\evidence", Confidence: "operator_asserted"}
	added := storetest.MustAddIdentity(t, s, ada.PersonID, ada.Revision, identity)
	require.Equal(t, "ada@example.test", added.ValueNormalized)
	ada = storetest.MustPersonByID(t, s, ada.PersonID)
	_, err := s.AddPersonIdentity(ctx, ada.PersonID, ada.Revision, identity)
	require.ErrorIs(t, err, photostore.ErrPersonIdentityConflict)

	grace := storetest.MustPerson(t, s, "Grace Hopper", "derived")
	storetest.MustAddIdentity(t, s, grace.PersonID, grace.Revision, identity)
	identities, err := s.PersonIdentities(ctx, ada.PersonID)
	require.NoError(t, err)
	require.Len(t, identities, 1)
	require.Equal(t, added.IdentityID, identities[0].IdentityID)
	require.Equal(t, "claim\x00\\evidence", identities[0].EvidenceID)
	require.ErrorIs(t, s.RemovePersonIdentity(ctx, ada.PersonID, added.IdentityID, ada.Revision-1), corestore.ErrStaleRevision)
	require.NoError(t, s.RemovePersonIdentity(ctx, ada.PersonID, added.IdentityID, ada.Revision))
	identities, err = s.PersonIdentities(ctx, ada.PersonID)
	require.NoError(t, err)
	require.Empty(t, identities)
}

func checkRetiringAPersonAdvancesBindingEpoch(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	person := storetest.MustPerson(t, s, "Ada", "operator")
	var before, after int64
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT binding_epoch FROM document_people_state WHERE singleton=1`).Scan(&before))
	retired := mustRetirePerson(t, s, person.PersonID, person.Revision)
	require.Equal(t, "retired", retired.State)
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT binding_epoch FROM document_people_state WHERE singleton=1`).Scan(&after))
	require.Equal(t, before+1, after)
	_, err := s.UpdatePerson(t.Context(), person.PersonID, retired.Revision, "No")
	require.ErrorIs(t, err, photostore.ErrPersonRetired)
}

func TestPersonMutationReturnsCommittedRevision(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()

	// Keep the read pool's only connection occupied so a post-commit read cannot
	// race the caller's next edit. The write pool remains available to observe
	// and edit the committed row while the mutation is returning.
	s.DB.SetMaxOpenConns(1)
	readConn, err := s.DB.Conn(ctx)
	require.NoError(t, err)
	defer func() { _ = readConn.Close() }()

	type personResult struct {
		person photostore.Person
		err    error
	}
	createdCh := make(chan personResult, 1)
	waits := s.DB.Stats().WaitCount
	go func() {
		person, err := s.CreatePerson(ctx, "Synthetic", "operator")
		createdCh <- personResult{person, err}
	}()
	// The mutation either returns or queues a post-commit read on the
	// occupied read pool. Either way its row has committed.
	waitCtx, cancelWait := context.WithTimeout(ctx, storetest.PoolWaitBudget)
	createdResult, returned, err := storetest.WaitForPoolWaiter(waitCtx, s.DB, waits, createdCh)
	cancelWait()
	require.NoError(t, err)
	var createdRowID string
	require.NoError(t, s.WriteDB.QueryRowContext(ctx,
		`SELECT person_id FROM persons WHERE display_name=$1`, "Synthetic").Scan(&createdRowID))
	_, err = s.WriteDB.ExecContext(ctx,
		`UPDATE persons SET display_name=$1,display_name_folded=$2,revision=revision+1 WHERE person_id=$3`,
		"Later edit", "later edit", createdRowID)
	require.NoError(t, err)
	require.NoError(t, readConn.Close())
	if !returned {
		createdResult = <-createdCh
	}
	require.NoError(t, createdResult.err)
	require.Equal(t, "Synthetic", createdResult.person.DisplayName)
	require.Equal(t, int64(1), createdResult.person.Revision)

	initial := storetest.MustPerson(t, s, "Initial", "operator")
	readConn, err = s.DB.Conn(ctx)
	require.NoError(t, err)
	updatedCh := make(chan personResult, 1)
	waits = s.DB.Stats().WaitCount
	go func() {
		person, err := s.UpdatePerson(ctx, initial.PersonID, initial.Revision, "Committed rename")
		updatedCh <- personResult{person, err}
	}()
	waitCtx, cancelWait = context.WithTimeout(ctx, storetest.PoolWaitBudget)
	updatedResult, returned, err := storetest.WaitForPoolWaiter(waitCtx, s.DB, waits, updatedCh)
	cancelWait()
	require.NoError(t, err)
	var committedRevision int64
	require.NoError(t, s.WriteDB.QueryRowContext(ctx,
		`SELECT revision FROM persons WHERE person_id=$1`, initial.PersonID).Scan(&committedRevision))
	require.Equal(t, int64(2), committedRevision)
	_, err = s.WriteDB.ExecContext(ctx,
		`UPDATE persons SET display_name=$1,display_name_folded=$2,revision=revision+1 WHERE person_id=$3`,
		"Later edit", "later edit", initial.PersonID)
	require.NoError(t, err)
	require.NoError(t, readConn.Close())
	if !returned {
		updatedResult = <-updatedCh
	}
	require.NoError(t, updatedResult.err)
	require.Equal(t, "Committed rename", updatedResult.person.DisplayName)
	require.Equal(t, int64(2), updatedResult.person.Revision)
}

func checkPersonDetailResolvesAlias(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)

	survivor := storetest.MustPerson(t, s, "Ada", "operator")
	absorbed := storetest.MustPerson(t, s, "Ada old", "operator")
	absorbed, identity := storetest.AddTestPersonIdentity(t, s, absorbed, "name_alias", "Ada old", "synthetic-alias")
	operationID := uuid.NewString()
	mustMergePersons(t, s, survivor.PersonID, absorbed.PersonID, operationID, survivor.Revision, absorbed.Revision)
	detail := storetest.MustPersonDetail(t, s, absorbed.PersonID, photostore.PersonAssertionPage{})
	require.Equal(t, survivor.PersonID, detail.PersonID)
	require.Equal(t, absorbed.PersonID, detail.ReachedThrough)
	require.Len(t, detail.Identities, 1)
	require.Equal(t, identity.IdentityID, detail.Identities[0].IdentityID)
}

func TestPersonAuthorityRejectsInvalidInputs(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	_, err := s.CreatePerson(t.Context(), "", "operator")
	require.ErrorIs(t, err, photostore.ErrInvalidPerson)
	_, err = s.CreatePerson(t.Context(), "Ada", "filesystem")
	require.ErrorIs(t, err, photostore.ErrInvalidPerson)
	person := storetest.MustPerson(t, s, "Ada", "operator")
	_, err = s.AddPersonIdentity(t.Context(), person.PersonID, person.Revision, peoplestore.PersonIdentity{
		Kind: "email", ValueDisplay: "ada@example.test", Origin: "operator",
		EvidenceKind: "invented", EvidenceID: "claim", Confidence: "operator_asserted",
	})
	require.ErrorIs(t, err, photostore.ErrInvalidPerson)
}

func checkRetirePersonTombstonesResolution(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	person := storetest.MustPerson(t, s, "Retiring person", "transfer")
	mustLinkIdentity(t, s, peoplestore.PersonExternalIdentity{PersonID: person.PersonID, System: "msgvault",
		ArchiveID: "synthetic", UID: "retiring", UIDKind: "vcard_uid", UIDState: "current"}, person.Revision)
	person = storetest.MustPersonByID(t, s, person.PersonID)

	retired := mustRetirePerson(t, s, person.PersonID, person.Revision)
	require.Equal(t, "retired", retired.State)
	_, _, err := s.PersonByID(ctx, person.PersonID)
	require.ErrorIs(t, err, corestore.ErrNotFound)
	_, err = s.ResolveExternalPersonUID(ctx, "msgvault", "synthetic", "retiring")
	require.ErrorIs(t, err, corestore.ErrNotFound)
	var survivor, reason string
	var survivorValid bool
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COALESCE(surviving_person_id,''),surviving_person_id IS NOT NULL,reason FROM person_aliases WHERE retired_person_id=$1`, person.PersonID).Scan(&survivor, &survivorValid, &reason))
	require.Empty(t, survivor)
	require.False(t, survivorValid)
	require.Equal(t, "deleted", reason)
}

func checkRetirePersonCutsOffInboundMergeAliases(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	first := storetest.MustPerson(t, s, "First", "operator")
	second := storetest.MustPerson(t, s, "Second", "operator")
	second, _ = storetest.AddTestPersonIdentity(t, s, second, "email", "second@example.test", "second-email")
	operationID := uuid.NewString()
	mustMergePersons(t, s, second.PersonID, first.PersonID, operationID, second.Revision, first.Revision)
	second = storetest.MustPersonByID(t, s, second.PersonID)
	mustRetirePerson(t, s, second.PersonID, second.Revision)

	_, _, err := s.PersonByID(t.Context(), first.PersonID)
	require.ErrorIs(t, err, corestore.ErrNotFound)
	_, err = s.ActorKeysForPerson(t.Context(), peoplestore.PersonActorKeysRequest{PersonID: first.PersonID})
	require.ErrorIs(t, err, corestore.ErrNotFound)
	var survivorValid bool
	var reason string
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT surviving_person_id IS NOT NULL,reason FROM person_aliases WHERE retired_person_id=$1`, first.PersonID).Scan(&survivorValid, &reason))
	require.False(t, survivorValid)
	require.Equal(t, "deleted", reason)
}

func checkPeopleRecentFirstFollowsVisibleEvidence(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	people := map[string]photostore.Person{}
	for _, name := range []string{"Ada", "Bob", "Cy", "Zoe", "zoe"} {
		person, err := s.CreatePerson(ctx, name, "operator")
		require.NoError(t, err)
		people[name] = person
	}
	nodes := map[string]corestore.Node{}
	for name, recorded := range map[string]string{"Ada": "2026-01-01T00:00:00.000000000Z", "Bob": "2026-01-01T00:00:00.000000001Z", "Cy": "2026-01-15T00:00:00.000000000Z", "Zoe": "2026-03-01T00:00:00.000000000Z"} {
		node := storetest.BrowsePhotoNode(t, s, name+".jpg", storetest.FakeHash("recent-"+name), "image/jpeg")
		nodes[name] = node
		seedPeopleEvidenceAt(t, s, node.CurrentVersionID, people[name].PersonID, recorded)
	}
	// A suppressed assertion is not depicted evidence.
	_, err := s.AssertDocumentPerson(ctx, photostore.PersonDocumentAssertion{ContentVersionID: nodes["Cy"].CurrentVersionID, PersonID: people["Cy"].PersonID, Role: "depicted", Action: "suppress", Revision: 1})
	require.NoError(t, err)
	page := func(ctx context.Context, query string, options peoplestore.PeopleSearchOptions, limit int) []string {
		var ids []string
		afterName, afterID := "", ""
		for {
			rows, _, err := s.PeopleByDisplayName(ctx, query, afterName, afterID, limit, true, options)
			require.NoError(t, err)
			if len(rows) == 0 {
				return ids
			}
			for _, row := range rows {
				ids = append(ids, row.PersonID)
			}
			last := rows[len(rows)-1]
			afterName, afterID, options.AfterRecent = last.DisplayNameFolded, last.PersonID, last.RecentRank
		}
	}
	zoes := []string{people["Zoe"].PersonID, people["zoe"].PersonID}
	slices.Sort(zoes)
	// Namesakes share their group's newest evidence and stay adjacent across pages.
	recent := peoplestore.PeopleSearchOptions{RecentFirst: true}
	require.Equal(t, append(slices.Clone(zoes), people["Bob"].PersonID, people["Ada"].PersonID, people["Cy"].PersonID), page(ctx, "", recent, 1))

	// Locked Hidden evidence neither ranks nor reveals its person.
	asset, err := s.PhotoAssetForNode(ctx, nodes["Zoe"].ID)
	require.NoError(t, err)
	require.NoError(t, s.SetupPhotoHidden(ctx, "synthetic-passcode"))
	_, err = s.SetPhotoAssetHidden(ctx, asset.ID, asset.Revision, true)
	require.NoError(t, err)
	require.Equal(t, []string{people["Bob"].PersonID, people["Ada"].PersonID, people["Cy"].PersonID, people["zoe"].PersonID}, page(ctx, "", recent, 1))
	require.Equal(t, []string{people["zoe"].PersonID}, page(ctx, "Zo", recent, 1))
	full, _, err := s.PeopleByDisplayName(ctx, "", "", "", 100, false, recent)
	require.NoError(t, err)
	require.Equal(t, people["Bob"].PersonID, full[0].PersonID)
	require.Equal(t, people["Ada"].PersonID, full[1].PersonID)
	for _, person := range full[2:] {
		require.Empty(t, person.RecentRank)
	}
	unlocked := storetest.UnlockedContext(ctx, t, s, "synthetic-passcode")
	require.Equal(t, zoes, page(unlocked, "", recent, 1)[:2])
	// Equal timestamps use folded name and ID, including across a page boundary.
	tie := storetest.BrowsePhotoNode(t, s, "tie.jpg", storetest.FakeHash("tie"), "image/jpeg")
	seedPeopleEvidenceAt(t, s, tie.CurrentVersionID, people["Bob"].PersonID, "2026-03-01T00:00:00.000000000Z")
	for _, limit := range []int{1, 2, 3, 100} {
		require.Equal(t, append([]string{people["Bob"].PersonID}, append(slices.Clone(zoes), people["Ada"].PersonID, people["Cy"].PersonID)...), page(unlocked, "", recent, limit))
	}
	zora, err := s.CreatePerson(ctx, "Zora", "operator")
	require.NoError(t, err)
	for _, limit := range []int{1, 2, 3, 100} {
		require.Equal(t, append(slices.Clone(zoes), zora.PersonID), page(unlocked, "Zo", recent, limit))
	}
	// Retiring Zora clears the unranked tail; retiring Zoe checks that a retired namesake supplies no rank.
	_, err = s.RetirePerson(ctx, zora.PersonID, zora.Revision)
	require.NoError(t, err)
	_, err = s.RetirePerson(ctx, people["Zoe"].PersonID, people["Zoe"].Revision)
	require.NoError(t, err)
	remaining, _, err := s.PeopleByDisplayName(unlocked, "Zo", "", "", 100, false, recent)
	require.NoError(t, err)
	require.Len(t, remaining, 1)
	require.Equal(t, people["zoe"].PersonID, remaining[0].PersonID)
	require.Empty(t, remaining[0].RecentRank)
}

func checkPeopleRecentIgnoresUnavailablePhotoEvidence(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	for _, condition := range []string{"excluded", "trashed", "stale"} {
		t.Run(condition, func(t *testing.T) {
			s := newStore(t)
			ctx := t.Context()
			ada := storetest.MustPerson(t, s, "Ada", "operator")
			bob := storetest.MustPerson(t, s, "Bob", "operator")
			lapsed := storetest.MustPerson(t, s, "Lapsed", "operator")
			for index, person := range []photostore.Person{ada, bob, lapsed} {
				node := storetest.BrowsePhotoNode(t, s, person.DisplayName+".jpg", storetest.FakeHash(person.DisplayName), "image/jpeg")
				seedPeopleEvidenceAt(t, s, node.CurrentVersionID, person.PersonID, fmt.Sprintf("2026-0%d-01T00:00:00.000000000Z", index+1))
				if index > 0 {
					var err error
					switch condition {
					case "excluded":
						asset, assetErr := s.PhotoAssetForNode(ctx, node.ID)
						require.NoError(t, assetErr)
						_, err = s.SetPhotoAssetExcluded(ctx, asset.ID, asset.Revision, true)
					case "trashed":
						_, _, err = s.Trash(ctx, node.ID, node.Revision)
					case "stale":
						_, _, err = s.ReplaceContent(ctx, node.ID, node.Revision, storetest.FakeHash("d4"), 4, "image/jpeg")
					}
					require.NoError(t, err)
				}
			}
			rows, _, err := s.PeopleByDisplayName(ctx, "", "", "", 10, true, peoplestore.PeopleSearchOptions{RecentFirst: true})
			require.NoError(t, err)
			require.Equal(t, ada.PersonID, rows[0].PersonID)
			// Older readable evidence ranks Bob when his newest photo is unavailable.
			older := storetest.BrowsePhotoNode(t, s, "Bob-older.jpg", storetest.FakeHash("Bob-older"), "image/jpeg")
			seedPeopleEvidenceAt(t, s, older.CurrentVersionID, bob.PersonID, "2025-12-01T00:00:00.000000000Z")
			rows, _, err = s.PeopleByDisplayName(ctx, "", "", "", 10, true, peoplestore.PeopleSearchOptions{RecentFirst: true})
			require.NoError(t, err)
			require.Equal(t, bob.PersonID, rows[1].PersonID)
			require.Equal(t, "2025-12-01T00:00:00.000000000Z", rows[1].RecentRank)
			rows, _, err = s.PeopleByDisplayName(ctx, "Bo", "", "", 10, true, peoplestore.PeopleSearchOptions{RecentFirst: true})
			require.NoError(t, err)
			require.Equal(t, bob.PersonID, rows[0].PersonID)
			require.Equal(t, "2025-12-01T00:00:00.000000000Z", rows[0].RecentRank)
			// Only Bob's older photo remains eligible for his card.
			rows, _, err = s.PeopleByDisplayName(ctx, "Bo", "", "", 10, true, peoplestore.PeopleSearchOptions{PhotoSummary: true})
			require.NoError(t, err)
			require.Len(t, rows, 1)
			require.Equal(t, int64(1), rows[0].PhotoSummary.LibraryCount)
			rows, _, err = s.PeopleByDisplayName(ctx, "Lapsed", "", "", 10, true, peoplestore.PeopleSearchOptions{PhotoSummary: true})
			require.NoError(t, err)
			require.Empty(t, rows)
		})
	}
}

func checkPeopleRecentFirstAfterNaming(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	for _, action := range []string{"name face", "create face", "whole-photo mark", "candidate"} {
		t.Run(action, func(t *testing.T) {
			t.Parallel()
			s := newStore(t)
			ctx := t.Context()
			ada := storetest.MustPerson(t, s, "Ada", "operator")
			grace := storetest.MustPerson(t, s, "Grace", "operator")
			for i, person := range []photostore.Person{ada, grace} {
				node := storetest.BrowsePhotoNode(t, s, person.DisplayName+".jpg", storetest.FakeHash(person.DisplayName), "image/jpeg")
				seedPeopleEvidenceAt(t, s, node.CurrentVersionID, person.PersonID, fmt.Sprintf("200%d-01-01T00:00:00.000000000Z", i+1))
			}
			recent := peoplestore.PeopleSearchOptions{RecentFirst: true}
			rows, _, err := s.PeopleByDisplayName(ctx, "", "", "", 10, true, recent)
			require.NoError(t, err)
			require.Equal(t, grace.PersonID, rows[0].PersonID)

			// Naming Ada on a new photo records a new depicted assertion.
			node := storetest.BrowsePhotoNode(t, s, "new.jpg", storetest.FakeHash("new-recency"), "image/jpeg")
			switch action {
			case "create face":
				_, _, err = s.CreatePhotoFace(ctx, node.CurrentVersionID, uuid.NewString(), document.FaceBox{Width: .2, Height: .2}, ada.PersonID)
			case "whole-photo mark":
				_, err = s.MarkPersonInPhoto(ctx, node.CurrentVersionID, ada.PersonID, "")
			default:
				face, _, createErr := s.CreatePhotoFace(ctx, node.CurrentVersionID, uuid.NewString(), document.FaceBox{Width: .2, Height: .2}, "")
				require.NoError(t, createErr)
				if action == "candidate" {
					candidate := storetest.CandidateForTest(t, "face:"+face.FaceID, "Ada", ada.PersonID, []photostore.PersonCandidateOccurrence{{ContentVersionID: node.CurrentVersionID, Role: "depicted", EvidenceKind: "face", EvidenceID: face.FaceID}})
					candidate.Reason = "face_match"
					opened := storetest.OpenCandidateForTest(t, s, candidate)
					_, err = s.DecidePersonCandidate(ctx, nil, peoplestore.CandidateDecision{CandidateID: opened.CandidateID, ExpectedRevision: opened.Revision, Action: "link", PersonID: ada.PersonID})
				} else {
					_, err = s.DecidePhotoFace(ctx, node.CurrentVersionID, photostore.PhotoFaceDecisionRequest{Action: "name", FaceID: face.FaceID, Revision: face.Revision, PersonID: ada.PersonID})
				}
			}
			require.NoError(t, err)
			rows, _, err = s.PeopleByDisplayName(ctx, "", "", "", 10, true, recent)
			require.NoError(t, err)
			require.Equal(t, ada.PersonID, rows[0].PersonID)
			assertions := storetest.MustAssertions(t, s, node.CurrentVersionID)
			require.Len(t, assertions, 1)
			require.Equal(t, assertions[0].RecordedAt, rows[0].RecentRank)
		})
	}
}

func checkPeopleRecentPagingSkipsGroupsThatRiseAheadOfCursor(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	var people []photostore.Person
	for i, name := range []string{"Ada", "Bob", "bob", "Cy"} {
		person := storetest.MustPerson(t, s, name, "operator")
		people = append(people, person)
		if name == "bob" {
			continue // Namesakes share Bob's evidence rank.
		}
		node := storetest.BrowsePhotoNode(t, s, name+".jpg", storetest.FakeHash("paging-"+name), "image/jpeg")
		seedPeopleEvidenceAt(t, s, node.CurrentVersionID, person.PersonID, fmt.Sprintf("2026-01-%02dT00:00:00.000000000Z", 10-i))
	}
	options := peoplestore.PeopleSearchOptions{RecentFirst: true}
	first, _, err := s.PeopleByDisplayName(ctx, "", "", "", 1, true, options)
	require.NoError(t, err)
	require.Len(t, first, 1)
	require.Equal(t, people[0].PersonID, first[0].PersonID)
	// A new assertion raises Bob and his namesake above the saved Ada cursor.
	newPhoto := storetest.BrowsePhotoNode(t, s, "new-bob.jpg", storetest.FakeHash("paging-new-bob"), "image/jpeg")
	storetest.MustMarkPerson(t, s, newPhoto.CurrentVersionID, people[1].PersonID, "")
	options.AfterRecent = first[0].RecentRank
	rest, _, err := s.PeopleByDisplayName(ctx, "", first[0].DisplayNameFolded, first[0].PersonID, 10, true, options)
	require.NoError(t, err)
	require.Len(t, rest, 1)
	require.Equal(t, people[3].PersonID, rest[0].PersonID)
	// Bob's older assertion cannot bring either namesake back after the cursor.
	options.AfterRecent = ""
	restarted, _, err := s.PeopleByDisplayName(ctx, "", "", "", 10, true, options)
	require.NoError(t, err)
	require.Len(t, restarted, 4)
	bobIDs := []string{people[1].PersonID, people[2].PersonID}
	slices.Sort(bobIDs)
	require.Equal(t, []string{restarted[0].PersonID, restarted[1].PersonID}, bobIDs)
}

// Seed historical assertions with controlled ordering without changing their
// immutable recorded time after insertion.
func seedPeopleEvidenceAt(t *testing.T, s *store.Store, version, person, recorded string) {
	t.Helper()
	id := uuid.NewString()
	require.NoError(t, s.WithStorageTx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `INSERT INTO person_document_assertions(assertion_id,content_version_id,person_id,role,action,note,recorded_at,revision,photo_mark) VALUES($1,$2,$3,'depicted','assert','',$4,1,1)`, id, version, person, recorded)
		return err
	}))
}
