package storetest

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/store"
)

// DriveDocumentEventWorker does what the daemon's document event backfill
// does on each pass: install the recipe, derive every missing target, and
// refresh running receipts.
func DriveDocumentEventWorker(t *testing.T, s *store.Store) {
	t.Helper()
	ctx := t.Context()
	require.NoError(t, s.EnsureDocumentEventRecipe(ctx, querystore.DocumentEventsDeriverFingerprint))
	targets, err := s.MissingDocumentEventTargetsAfter(ctx, querystore.DocumentEventsDeriverFingerprint, "", 100)
	require.NoError(t, err)
	for _, target := range targets {
		_, err := s.PublishDocumentEvents(ctx, target, querystore.DocumentEventsDeriverFingerprint,
			RequireDocumentEventInputsSHA256(t, s, target),
			MustMarshalDocumentEvents(t, DocumentEventRecord(t, s.VaultID(), target.ContentVersionID, "e")))
		require.NoError(t, err)
	}
	require.NoError(t, s.RefreshDocumentEventBuilds(ctx))
}
