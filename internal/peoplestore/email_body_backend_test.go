package peoplestore_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

func checkEmailBodyPublication(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s := open(t)
	f := storetest.NewEmailFixture(t, s, "body.eml")
	view, err := s.PublishEmailGeneration(t.Context(), f.Publication)
	require.NoError(t, err)
	publication := storetest.StageEmailBodyForTest(t, s, view)
	generation, err := s.PublishEmailBody(t.Context(), publication)
	require.NoError(t, err)
	replayed, err := s.PublishEmailBody(t.Context(), publication)
	require.NoError(t, err, "exact publication replay")
	require.Equal(t, generation, replayed, "a replay serves the body from the same generation")
	head, err := s.ActiveLexicalGeneration(t.Context())
	require.NoError(t, err)
	require.Equal(t, generation, head)
	current, err := s.EmailMetadata(t.Context(), view.Version.ID)
	require.NoError(t, err)
	require.Equal(t, "available", current.BodySearch.State)
	require.Equal(t, publication.RenditionAttachment.BuildID, *current.BodySearch.RenditionBuildID)
	active, err := s.ActiveRendition(t.Context(), view.Version.ID, publication.RenditionAttachment.Profile.Fingerprint)
	require.NoError(t, err)
	require.Len(t, active.Build.LexicalSegments, 1)
	require.Equal(t, `Chosen synthetic body\.`, active.Build.LexicalSegments[0].Text)
	require.NotEqual(t, "2099-01-01T00:00:00.000000000Z", active.Build.CompletedAt)
	storetest.CheckRetentionMetadata(t, s)
	report, err := s.PurgeDerivatives(t.Context(), processingstore.PurgeRequest{BuildIDs: []string{publication.RenditionAttachment.BuildID}})
	require.NoError(t, err)
	require.Equal(t, 1, report.RemovedBuilds)
	_, err = s.PublishEmailBody(t.Context(), publication)
	require.ErrorIs(t, err, photostore.ErrEmailDerivativeSuppressed)
	storetest.CheckRetentionMetadata(t, s)
}

func checkEmailBodyFirstPublicationMigratesLegacyText(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	ctx := t.Context()
	s := open(t)
	failed := storetest.SeedLegacyMigrationRow(t, s, "retry.txt", "75", peoplestore.ExtractionResult{
		Extractor: "plain-text", ExtractorVersion: 1,
		Status: processingstore.ExtractionFailed, Error: "synthetic failure",
	})
	cached := storetest.MustFile(t, s, s.RootID(), "notes.txt", storetest.FakeHash("76"), 32, "text/plain")
	storetest.SeedCachedPlainText(t, s, cached.BlobHash, "legacyword")

	f := storetest.NewEmailFixture(t, s, "body.eml")
	view, err := s.PublishEmailGeneration(ctx, f.Publication)
	require.NoError(t, err)
	publication := storetest.StageEmailBodyForTest(t, s, view)
	_, err = s.PublishEmailBody(ctx, publication)
	require.NoError(t, err)

	checkRetry := func() {
		t.Helper()
		pending, err := s.PendingTextExtractions(ctx, 10)
		require.NoError(t, err)
		require.Len(t, pending, 1)
		require.Equal(t, failed, pending[0].BlobHash)
	}
	checkRetry()
	profile, err := processingstore.LegacyPlainTextProfile()
	require.NoError(t, err)
	for _, tc := range []struct{ term, version, fingerprint string }{
		{"legacyword", cached.CurrentVersionID, profile.Fingerprint},
		{"chosen", view.Version.ID, publication.RenditionAttachment.Profile.Fingerprint},
	} {
		_, err := s.ActiveRendition(ctx, tc.version, tc.fingerprint)
		require.NoError(t, err)
		hits, _, err := s.SearchPage(ctx, tc.term, 10)
		require.NoError(t, err)
		require.Len(t, hits, 1, tc.term)
		require.Equal(t, tc.version, hits[0].Node.CurrentVersionID)
	}

	_, err = s.MigrateLegacyPlainText(ctx)
	require.NoError(t, err)
	checkRetry()
}

func TestEmailBodySearchUsesRenditionHeadKey(t *testing.T) {
	t.Parallel()
	plan := storetest.ExplainQueryPlan(t, storetest.New(t), photostore.EmailBodySearchSQL, "email", "rendition")
	require.Contains(t, plan, "content_version_id=? AND profile_fingerprint=?")
}
