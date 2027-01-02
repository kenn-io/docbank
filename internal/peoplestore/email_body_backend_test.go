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
	generation, err := s.PublishEmailBody(ctx, publication)
	require.NoError(t, err)

	pending, err := s.PendingTextExtractions(ctx, 10)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	require.Equal(t, failed, pending[0].BlobHash)
	profile, err := processingstore.LegacyPlainTextProfile()
	require.NoError(t, err)
	_, err = s.ActiveRendition(ctx, cached.CurrentVersionID, profile.Fingerprint)
	require.NoError(t, err)
	active, err := s.ActiveRendition(ctx, view.Version.ID, publication.RenditionAttachment.Profile.Fingerprint)
	require.NoError(t, err)
	require.Len(t, active.Build.LexicalSegments, 1)
	require.Equal(t, `Chosen synthetic body\.`, active.Build.LexicalSegments[0].Text)
	require.NotEqual(t, "2099-01-01T00:00:00.000000000Z", active.Build.CompletedAt)
	for term, version := range map[string]string{"legacyword": cached.CurrentVersionID, "chosen": view.Version.ID} {
		hits, _, err := s.SearchPage(ctx, term, 10)
		require.NoError(t, err)
		require.Len(t, hits, 1, term)
		require.Equal(t, version, hits[0].Node.CurrentVersionID)
	}

	replayed, err := s.PublishEmailBody(ctx, publication)
	require.NoError(t, err, "exact publication replay")
	require.Equal(t, generation, replayed, "a replay serves the body from the same generation")
	head, err := s.ActiveLexicalGeneration(ctx)
	require.NoError(t, err)
	require.Equal(t, generation, head)
	current, err := s.EmailMetadata(ctx, view.Version.ID)
	require.NoError(t, err)
	require.Equal(t, "available", current.BodySearch.State)
	require.Equal(t, publication.RenditionAttachment.BuildID, *current.BodySearch.RenditionBuildID)
	storetest.CheckRetentionMetadata(t, s)
	report, err := s.PurgeDerivatives(ctx, processingstore.PurgeRequest{BuildIDs: []string{publication.RenditionAttachment.BuildID}})
	require.NoError(t, err)
	require.Equal(t, 1, report.RemovedBuilds)
	_, err = s.PublishEmailBody(ctx, publication)
	require.ErrorIs(t, err, photostore.ErrEmailDerivativeSuppressed)
	storetest.CheckRetentionMetadata(t, s)
}
