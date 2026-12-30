package peoplestore_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

func TestDocumentPeopleCoverageTracksRetainedLifecycle(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	version := storetest.SeedDocumentPeopleEvent(t, s, "lifecycle.txt", "a5", nil)
	person := publishLifecycleDocumentPeople(t, s, version.ID)
	coverage, err := s.DocumentPeopleCoverage(t.Context())
	require.NoError(t, err)
	require.EqualValues(t, 1, coverage.Published)

	trashed := storetest.MustTrash(t, s, version.NodeID, corestore.UnconditionalRev)
	coverage, err = s.DocumentPeopleCoverage(t.Context())
	require.NoError(t, err)
	require.Zero(t, coverage.Published)
	require.EqualValues(t, 1, coverage.Pending, "coverage includes retained files in trash")
	_, _, err = s.DocumentPeopleForVersion(t.Context(), version.ID)
	require.ErrorIs(t, err, corestore.ErrNotFound, "the old publication cannot bypass the node revision fence")

	restored, _, err := s.Restore(t.Context(), trashed.ID, trashed.Revision)
	require.NoError(t, err)
	publishLifecycleDocumentPeople(t, s, version.ID)
	coverage, err = s.DocumentPeopleCoverage(t.Context())
	require.NoError(t, err)
	require.EqualValues(t, 1, coverage.Published)

	updated, _ := storetest.MustReplace(t, s, restored.ID, restored.Revision, storetest.FakeHash("a8"), 1, "text/plain")
	coverage, err = s.DocumentPeopleCoverage(t.Context())
	require.NoError(t, err)
	require.Zero(t, coverage.Published)
	require.EqualValues(t, 1, coverage.Pending, "the old version does not count as current coverage")

	receipt := storetest.MustPrune(t, s, updated.ID, updated.Revision,
		store.VersionPruneSelector{VersionIDs: []string{version.ID}})
	require.Equal(t, 1, receipt.DeletedVersions)
	var edges int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT count(*) FROM document_people WHERE content_version_id=?`, version.ID).Scan(&edges))
	require.Zero(t, edges)
	_, _, err = s.PersonByID(t.Context(), person.PersonID)
	require.NoError(t, err, "pruning derived links retains person authority")

	storetest.MustTrash(t, s, receipt.Node.ID, receipt.Node.Revision)
	_, err = s.TrashEmpty(t.Context(), 0, true)
	require.NoError(t, err)
	coverage, err = s.DocumentPeopleCoverage(t.Context())
	require.NoError(t, err)
	require.Zero(t, coverage.Published+coverage.Pending+coverage.Failed+coverage.Unavailable)
}

func TestChangedSourceEvidenceRemovesDocumentPeople(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	version := storetest.SeedDocumentPeopleEvent(t, s, "changed.txt", "a6", nil)
	person := publishLifecycleDocumentPeople(t, s, version.ID)
	before, err := s.DocumentPeopleCoverage(t.Context())
	require.NoError(t, err)

	storetest.MustPublishMetadata(t, s, version.BlobHash, storetest.FakeHash("a7"), mustSourceMetadata(t, "changed"))
	_, _, err = s.DocumentPeopleForVersion(t.Context(), version.ID)
	require.ErrorIs(t, err, corestore.ErrNotFound)
	var edges int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT count(*) FROM document_people WHERE content_version_id=?`, version.ID).Scan(&edges))
	require.Zero(t, edges)
	after, err := s.DocumentPeopleCoverage(t.Context())
	require.NoError(t, err)
	require.Greater(t, after.PublicationEpoch, before.PublicationEpoch)
	require.Zero(t, after.Published)
	require.EqualValues(t, 1, after.Pending)
	storetest.MustPersonByID(t, s, person.PersonID)
}

func TestEmailDerivativePurgeInvalidatesPeopleAndPreservesManualAuthority(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	email := storetest.NewEmailFixture(t, s, "synthetic-message.eml")
	published, err := s.PublishEmailGeneration(t.Context(), email.Publication)
	require.NoError(t, err)
	target := storetest.RequireDocumentEventTarget(t, s, published.Version.ID)
	record := storetest.DocumentEventRecord(t, s.VaultID(), published.Version.ID, "a9")
	record.DocumentKind = "email"
	_, err = s.PublishDocumentEvents(t.Context(), target, querystore.DocumentEventsDeriverFingerprint,
		storetest.RequireDocumentEventInputsSHA256(t, s, target), storetest.MustMarshalDocumentEvents(t, record))
	require.NoError(t, err)
	person := publishLifecycleDocumentPeople(t, s, published.Version.ID)
	assertion := storetest.MustAssertPerson(t, s, photostore.PersonDocumentAssertion{
		ContentVersionID: published.Version.ID, PersonID: person.PersonID,
		Role: "author", Action: "assert", Note: "Synthetic operator assignment", Revision: 1,
	})
	publishLifecycleDocumentPeople(t, s, published.Version.ID)

	_, err = s.PurgeDerivatives(t.Context(), processingstore.PurgeRequest{ContentVersionIDs: []string{published.Version.ID}})
	require.NoError(t, err)
	_, _, err = s.DocumentPeopleForVersion(t.Context(), published.Version.ID)
	require.ErrorIs(t, err, corestore.ErrNotFound)
	var projected, heads, dirty, assertions int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT count(*) FROM document_people WHERE content_version_id=?`, published.Version.ID).Scan(&projected))
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT count(*) FROM document_people_heads WHERE content_version_id=?`, published.Version.ID).Scan(&heads))
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT count(*) FROM document_event_dirty WHERE content_version_id=?`, published.Version.ID).Scan(&dirty))
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT count(*) FROM person_document_assertions WHERE assertion_id=?`, assertion.AssertionID).Scan(&assertions))
	require.Zero(t, projected)
	require.Zero(t, heads)
	require.Equal(t, 1, dirty)
	require.Equal(t, 1, assertions, "derivative purge retains explicit person authority")
	_, err = s.PublishEmailGeneration(t.Context(), email.Publication)
	require.ErrorIs(t, err, photostore.ErrEmailDerivativeSuppressed)
}

func publishLifecycleDocumentPeople(t *testing.T, s *store.Store, versionID string) photostore.Person {
	t.Helper()
	input := storetest.MustPeopleInputs(t, s, versionID)
	storetest.MustPublishPeople(t, s, storetest.DocumentPeoplePublicationForInput(t, input))
	edges, _, err := s.DocumentPeopleForVersion(t.Context(), versionID)
	require.NoError(t, err)
	require.NotEmpty(t, edges)
	return input.Bindings[input.Actors[0].ActorKey][0]
}
