package peoplestore_test

import (
	"testing"

	"github.com/stretchr/testify/require"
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
