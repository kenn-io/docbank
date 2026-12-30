package peoplestore_test

import (
	"context"
	"database/sql"
	"strconv"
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

func checkBrowserMergeHiddenCustodian(t *testing.T, newStore func(*testing.T) *store.Store, scopeKinds []string) {
	t.Helper()
	t.Parallel()
	for _, scopeKind := range scopeKinds {
		for _, ownerRole := range []string{"absorbed", "survivor", "unrelated hidden"} {
			if ownerRole == "unrelated hidden" && (scopeKind == "package-snapshot" || scopeKind == "package-record") {
				continue
			}
			t.Run(scopeKind+"/"+ownerRole, func(t *testing.T) {
				t.Parallel()
				s := newStore(t)
				ctx := t.Context()
				survivor := storetest.MustPerson(t, s, "Ada", "operator")
				absorbed := storetest.MustPerson(t, s, "Grace", "operator")
				for _, person := range []photostore.Person{survivor, absorbed} {
					photo := storetest.BrowsePhotoNode(t, s, person.DisplayName+".jpg", storetest.FakeHash(person.DisplayName), "image/jpeg")
					storetest.MustMarkPerson(t, s, photo.CurrentVersionID, person.PersonID, "")
				}
				hidden := storetest.BrowsePhotoNode(t, s, "hidden.jpg", storetest.FakeHash("hidden"), "image/jpeg")
				scope := peoplestore.CustodianScope{Kind: "document", NodeID: hidden.ID, ContentVersionID: hidden.CurrentVersionID}
				switch scopeKind {
				case "collection":
					ingest := storetest.MustIngestRun(t, s, "cli", "Synthetic photos")
					storetest.AddCollectionMembership(t, s, ingest, hidden.ID, "hidden.jpg", nil)
					scope = peoplestore.CustodianScope{Kind: "collection", IngestID: ingest.ID()}
				case "package", "package-snapshot", "package-record":
					request, run, _ := storetest.PrepareReceivedPackage(t, s, "synthetic-custody")
					_, err := s.AdmitPackageImport(ctx, run, request, storetest.PackageImportJobRequest(t, s, request))
					require.NoError(t, err)
					hidden = storetest.MustIngestExact(t, s, run, s.RootID(), "package-hidden.jpg", storetest.FakeHash("abc123"), 20, "image/jpeg", "package-hidden.jpg", "")
					pkg, err := s.Package(ctx, request.PackageID)
					require.NoError(t, err)
					scope = peoplestore.CustodianScope{Kind: "package", PackageID: pkg.PackageID}
					if scopeKind != "package" {
						storetest.CommitReceivedLabel(t, s, pkg, hidden.CurrentVersionID, "PHOTO000001")
					}
					if scopeKind == "package-record" {
						scope.PackageRecordID, err = productionstore.PackageRecordKey("VOL001.dat", 1, "DOC-A")
						require.NoError(t, err)
						scope.HasPackageRecordID = true
					}
				}
				owner := absorbed
				if ownerRole == "survivor" {
					owner = survivor
				}
				assignment := mustSetCustodian(t, s, peoplestore.CustodianRequest{Scope: scope, PersonID: owner.PersonID,
					RawLabel: owner.DisplayName, Rank: "primary", Basis: "operator_assigned", IfMatchRevision: 1})
				if ownerRole == "unrelated hidden" {
					hidden = storetest.BrowsePhotoNode(t, s, "unrelated.jpg", storetest.FakeHash("unrelated"), "image/jpeg")
				}
				asset := storetest.MustAssetOf(t, s, hidden.ID)
				require.NoError(t, s.SetupPhotoHidden(ctx, "synthetic-passcode"))
				storetest.MustHideAsset(t, s, asset.ID, asset.Revision, true)
				require.NoError(t, s.LockPhotoHidden(ctx))
				operation := uuid.NewString()
				_, err := s.MergePersons(peoplestore.WithVisiblePeopleOnly(ctx), survivor.PersonID, absorbed.PersonID, operation, survivor.Revision, absorbed.Revision)
				if ownerRole == "unrelated hidden" {
					require.NoError(t, err)
					after, err := s.CustodianByID(ctx, assignment.AssignmentID)
					require.NoError(t, err)
					require.Equal(t, survivor.PersonID, *after.PersonID)
					require.Equal(t, assignment.Revision+1, after.Revision)
					return
				}
				require.ErrorIs(t, err, photostore.ErrHiddenLocked)
				after, err := s.CustodianByID(ctx, assignment.AssignmentID)
				require.NoError(t, err)
				require.Equal(t, assignment, after)
				for _, person := range []photostore.Person{survivor, absorbed} {
					after, through, err := s.PersonByID(ctx, person.PersonID)
					require.NoError(t, err)
					require.Empty(t, through)
					require.Equal(t, person, after)
				}
				_, err = s.MergePersons(peoplestore.WithVisiblePeopleOnly(storetest.UnlockedContext(ctx, t, s, "synthetic-passcode")), survivor.PersonID, absorbed.PersonID, operation, survivor.Revision, absorbed.Revision)
				require.NoError(t, err)
				after, err = s.CustodianByID(ctx, assignment.AssignmentID)
				require.NoError(t, err)
				require.Equal(t, survivor.PersonID, *after.PersonID)
				expectedRevision := assignment.Revision
				if ownerRole == "absorbed" {
					expectedRevision++
				}
				require.Equal(t, expectedRevision, after.Revision)
			})
		}
	}
}

func checkBrowserMergeRequiresHiddenUnlock(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	t.Run("assertion", func(t *testing.T) {
		t.Parallel()
		for _, hiddenSurvivor := range []bool{false, true} {
			t.Run(strconv.FormatBool(hiddenSurvivor), func(t *testing.T) {
				for _, client := range []string{"browser", "unlocked browser", "api key"} {
					t.Run(client, func(t *testing.T) {
						s := newStore(t)
						ctx := t.Context()
						left := storetest.MustPerson(t, s, "Ada", "operator")
						right := storetest.MustPerson(t, s, "Grace", "operator")
						for _, person := range []photostore.Person{left, right} {
							photo := storetest.BrowsePhotoNode(t, s, person.DisplayName+".jpg", storetest.FakeHash(person.DisplayName), "image/jpeg")
							storetest.MustMarkPerson(t, s, photo.CurrentVersionID, person.PersonID, "")
						}
						hidden := storetest.BrowsePhotoNode(t, s, "hidden.jpg", storetest.FakeHash("hidden"), "image/jpeg")
						owner := right
						if hiddenSurvivor {
							owner = left
						}
						storetest.MustMarkPerson(t, s, hidden.CurrentVersionID, owner.PersonID, "")
						asset := storetest.MustAssetOf(t, s, hidden.ID)
						require.NoError(t, s.SetupPhotoHidden(ctx, "synthetic-passcode"))
						storetest.MustHideAsset(t, s, asset.ID, asset.Revision, true)
						write := ctx
						if client != "api key" {
							write = peoplestore.WithVisiblePeopleOnly(ctx)
						}
						if client == "unlocked browser" {
							token, _, err := s.UnlockPhotoHidden(ctx, "synthetic-passcode")
							require.NoError(t, err)
							write = photostore.WithPhotoHiddenToken(write, token)
						}
						_, err := s.MergePersons(write, left.PersonID, right.PersonID, uuid.NewString(), left.Revision, right.Revision)
						if client == "browser" {
							require.ErrorIs(t, err, photostore.ErrHiddenLocked)
							require.ErrorContains(t, err, "unlock Hidden and retry the merge")
							assertions := storetest.MustAssertions(t, s, hidden.CurrentVersionID)
							require.Len(t, assertions, 1)
							require.Equal(t, owner.PersonID, assertions[0].PersonID)
							person := storetest.MustPersonByID(t, s, right.PersonID)
							require.Equal(t, right.Revision, person.Revision)
						} else {
							require.NoError(t, err)
							assertions := storetest.MustAssertions(t, s, hidden.CurrentVersionID)
							require.Equal(t, left.PersonID, assertions[0].PersonID)
						}
					})
				}
			})
		}
	})
	t.Run("rejection", func(t *testing.T) {
		t.Parallel()
		for _, rejectSurvivor := range []bool{false, true} {
			t.Run(strconv.FormatBool(rejectSurvivor), func(t *testing.T) {
				s := newStore(t)
				ctx := t.Context()
				left := storetest.MustPerson(t, s, "Ada", "operator")
				right := storetest.MustPerson(t, s, "Grace", "operator")
				for _, person := range []photostore.Person{left, right} {
					photo := storetest.BrowsePhotoNode(t, s, person.DisplayName+".jpg", storetest.FakeHash(person.DisplayName), "image/jpeg")
					storetest.MustMarkPerson(t, s, photo.CurrentVersionID, person.PersonID, "")
				}
				hidden, face := storetest.FaceForDecisionTest(t, s, "")
				rejected := right
				if rejectSurvivor {
					rejected = left
				}
				storetest.DecideFaceForTest(t, s, hidden, face.FaceID, rejected.PersonID, "reject")
				before, _ := storetest.MustFacesOf(t, s, hidden.CurrentVersionID)
				asset := storetest.MustAssetOf(t, s, hidden.ID)
				require.NoError(t, s.SetupPhotoHidden(ctx, "synthetic-passcode"))
				storetest.MustHideAsset(t, s, asset.ID, asset.Revision, true)
				_, err := s.MergePersons(peoplestore.WithVisiblePeopleOnly(ctx), left.PersonID, right.PersonID, uuid.NewString(), left.Revision, right.Revision)
				require.ErrorIs(t, err, photostore.ErrHiddenLocked)
				unlocked := storetest.UnlockedContext(ctx, t, s, "synthetic-passcode")
				after, _, _, err := storetest.PhotoFacePersonNames(unlocked, s, hidden.CurrentVersionID)
				require.NoError(t, err)
				require.Equal(t, before, after, "a refused merge preserves the rejection and face revision")
				_, err = s.MergePersons(peoplestore.WithVisiblePeopleOnly(unlocked), left.PersonID, right.PersonID, uuid.NewString(), left.Revision, right.Revision)
				require.NoError(t, err)
				after, _, _, err = storetest.PhotoFacePersonNames(unlocked, s, hidden.CurrentVersionID)
				require.NoError(t, err)
				require.Equal(t, []string{left.PersonID}, after[0].RejectedPersonIDs)
				require.Greater(t, after[0].Revision, before[0].Revision)
			})
		}
	})
}

func TestBrowserPersonWritesRequireVisibility(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	version := storetest.SeedDocumentPeopleEvent(t, s, "sensitive.txt", "c1", []document.DocumentEventActorV1{{
		ActorKey: "email:sensitive@example.test", Address: "sensitive@example.test", DisplayName: "Sensitive Only",
		Claim: "Sensitive Only", Role: "author", Sensitive: true,
	}})
	input := storetest.MustPeopleInputs(t, s, version.ID)
	publication := storetest.DocumentPeoplePublicationForInput(t, input)
	publication.People.Edges[0].Sensitive = true
	storetest.MustPublishPeople(t, s, publication)
	sensitiveID := publication.People.Edges[0].PersonID

	hiddenPhoto := storetest.BrowsePhotoNode(t, s, "hidden.jpg", storetest.FakeHash("c2"), "image/jpeg")
	asset := storetest.MustAssetOf(t, s, hiddenPhoto.ID)
	require.NoError(t, s.SetupPhotoHidden(ctx, "synthetic-passcode"))
	storetest.MustHideAsset(t, s, asset.ID, asset.Revision, true)
	unlocked := storetest.UnlockedContext(ctx, t, s, "synthetic-passcode")
	hiddenOnly := storetest.MustPerson(t, s, "Hidden Only", "operator")
	_, err := s.MarkPersonInPhoto(unlocked, hiddenPhoto.CurrentVersionID, hiddenOnly.PersonID, "")
	require.NoError(t, err)

	revision := func(id string) int64 {
		person := storetest.MustPersonByID(t, s, id)
		return person.Revision
	}
	visible := storetest.MustPerson(t, s, "Visible", "operator")
	browser := peoplestore.WithVisiblePeopleOnly(ctx)
	for _, concealed := range []string{sensitiveID, hiddenOnly.PersonID} {
		// A stale revision does not reveal that a concealed person exists.
		for _, stale := range []int64{0, 1} {
			_, err = s.UpdatePerson(browser, concealed, revision(concealed)+stale, "Renamed")
			require.ErrorIs(t, err, corestore.ErrNotFound)
		}
		_, err = s.MergePersons(browser, visible.PersonID, concealed, uuid.NewString(), revision(visible.PersonID), revision(concealed))
		require.ErrorIs(t, err, corestore.ErrNotFound)
		_, err = s.MergePersons(browser, concealed, visible.PersonID, uuid.NewString(), revision(concealed), revision(visible.PersonID))
		require.ErrorIs(t, err, corestore.ErrNotFound)
	}
	// API-key writes keep their full scope; unlocking restores Hidden-only people.
	_, err = s.UpdatePerson(ctx, sensitiveID, revision(sensitiveID), "Sensitive Renamed")
	require.NoError(t, err)
	_, err = s.UpdatePerson(peoplestore.WithVisiblePeopleOnly(unlocked), hiddenOnly.PersonID, revision(hiddenOnly.PersonID), "Hidden Renamed")
	require.NoError(t, err)

	t.Run("replays the receipt after the absorbed person retires", func(t *testing.T) {
		absorbed := storetest.MustPerson(t, s, "Absorbed", "operator")
		operation, survivorRevision := uuid.NewString(), revision(visible.PersonID)
		first, err := s.MergePersons(browser, visible.PersonID, absorbed.PersonID, operation, survivorRevision, absorbed.Revision)
		require.NoError(t, err)
		replayed, err := s.MergePersons(browser, visible.PersonID, absorbed.PersonID, operation, survivorRevision, absorbed.Revision)
		require.NoError(t, err)
		require.Equal(t, first.MergeID, replayed.MergeID)
		lin := storetest.MustPerson(t, s, "Lin", "operator")
		_, err = s.MergePersons(browser, lin.PersonID, visible.PersonID, uuid.NewString(), lin.Revision, first.SurvivorRevisionAfter)
		require.NoError(t, err)
		replayed, err = s.MergePersons(browser, visible.PersonID, absorbed.PersonID, operation, survivorRevision, absorbed.Revision)
		require.NoError(t, err)
		require.Equal(t, first, replayed)
		// Replay authorization follows Lin, while the receipt names the retired survivor.
		_, err = s.MarkPersonInPhoto(unlocked, hiddenPhoto.CurrentVersionID, lin.PersonID, "")
		require.NoError(t, err)
		_, err = s.MergePersons(browser, visible.PersonID, absorbed.PersonID, operation, survivorRevision, absorbed.Revision)
		require.ErrorIs(t, err, corestore.ErrNotFound)
		replayed, err = s.MergePersons(peoplestore.WithVisiblePeopleOnly(unlocked), visible.PersonID, absorbed.PersonID, operation, survivorRevision, absorbed.Revision)
		require.NoError(t, err)
		require.Equal(t, first, replayed)
	})
}

// The browser can edit exactly the people its list shows, across each evidence
// kind and both Hidden states.
func TestBrowserWriteFenceMatchesBrowserList(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	library := storetest.BrowsePhotoNode(t, s, "library.jpg", storetest.FakeHash("f1"), "image/jpeg")
	hidden := storetest.BrowsePhotoNode(t, s, "hidden.jpg", storetest.FakeHash("f2"), "image/jpeg")
	mail := storetest.BrowsePhotoNode(t, s, "mail.txt", storetest.FakeHash("f3"), "text/plain")
	asset, err := s.PhotoAssetForNode(ctx, hidden.ID)
	require.NoError(t, err)
	require.NoError(t, s.SetupPhotoHidden(ctx, "synthetic-passcode"))
	_, err = s.SetPhotoAssetHidden(ctx, asset.ID, asset.Revision, true)
	require.NoError(t, err)
	token, _, err := s.UnlockPhotoHidden(ctx, "synthetic-passcode")
	require.NoError(t, err)

	type evidence struct{ assertion, people, identity string }
	type visibility struct {
		name             string
		version          corestore.Node
		evidence         evidence
		locked, unlocked bool
	}
	cases := []visibility{
		{name: "No evidence", locked: true, unlocked: true},
		{name: "Library depicted", version: library, evidence: evidence{assertion: "depicted"}, locked: true, unlocked: true},
		{name: "Hidden depicted", version: hidden, evidence: evidence{assertion: "depicted"}, unlocked: true},
		{name: "Mail sender", version: mail, evidence: evidence{assertion: "sender"}, locked: true, unlocked: true},
		{name: "Blind copy", version: mail, evidence: evidence{assertion: "blind_copy"}},
		{name: "Open actor", version: mail, evidence: evidence{people: "0"}, locked: true, unlocked: true},
		{name: "Sensitive actor", version: mail, evidence: evidence{people: "1"}},
		{name: "Hidden actor", version: hidden, evidence: evidence{people: "0"}, unlocked: true},
		{name: "Exact identifier", evidence: evidence{identity: "exact_identifier"}},
		{name: "Supplied identifier", evidence: evidence{identity: "supplied_identity"}, locked: true, unlocked: true},
	}
	people := map[string]visibility{}
	for _, test := range cases {
		person, err := s.CreatePerson(ctx, test.name, "operator")
		require.NoError(t, err)
		people[person.PersonID] = test
		e := test.evidence
		if e.assertion != "" {
			_, err = s.DB.ExecContext(ctx, `INSERT INTO person_document_assertions(assertion_id,content_version_id,person_id,role,action,note,recorded_at) VALUES($1,$2,$3,$4,'assert','',$5)`,
				uuid.NewString(), test.version.CurrentVersionID, person.PersonID, e.assertion, corestore.NowRFC3339())
			require.NoError(t, err)
		}
		if e.people != "" {
			_, err = s.DB.ExecContext(ctx, `INSERT INTO document_people(content_version_id,node_id,person_id,generation_id,role,actor_key,evidence_kind,evidence_id,confidence,basis,raw_label,claim_count,sensitive) VALUES($1,$2,$3,'g','author','actor','header','e','exact','header',$4,1,$5)`,
				test.version.CurrentVersionID, test.version.ID, person.PersonID, test.name, e.people)
			require.NoError(t, err)
		}
		if e.identity != "" {
			_, err = s.DB.ExecContext(ctx, `INSERT INTO person_identities(identity_id,person_id,kind,value_normalized,value_display,scope_kind,scope_value,normalization,origin,evidence_kind,evidence_id,confidence,recorded_at) VALUES($1,$2,'email',$3,$4,'','','email_v1','derived','header','e',$5,$6)`,
				uuid.NewString(), person.PersonID, person.PersonID+"@example.test", person.PersonID+"@example.test", e.identity, corestore.NowRFC3339())
			require.NoError(t, err)
		}
	}
	for _, scope := range []struct {
		name     string
		ctx      context.Context
		unlocked bool
	}{{"locked", ctx, false}, {"unlocked", photostore.WithPhotoHiddenToken(ctx, token), true}} {
		t.Run(scope.name, func(t *testing.T) {
			listed, _, err := s.PeopleByDisplayName(scope.ctx, "", "", "", 251, true, peoplestore.PeopleSearchOptions{})
			require.NoError(t, err)
			shown := map[string]bool{}
			for _, person := range listed {
				shown[person.PersonID] = true
			}
			browser := peoplestore.WithVisiblePeopleOnly(scope.ctx)
			for id, test := range people {
				want := test.locked
				if scope.unlocked {
					want = test.unlocked
				}
				require.Equal(t, want, shown[id], "%s listed", test.name)
				err := s.WithLogicalTx(browser, func(tx *sql.Tx) error {
					return s.FenceVisiblePeopleTx(browser, tx, id)
				})
				if want {
					require.NoError(t, err, "%s editable", test.name)
				} else {
					require.ErrorIs(t, err, corestore.ErrNotFound, "%s concealed", test.name)
				}
			}
		})
	}
}
