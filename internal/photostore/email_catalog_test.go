package photostore_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

func checkEmailPDFAttachmentNotifiesOnce(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	storetest.SeedRenditionCatalogVersions(t, s)
	attachment := storetest.StageEmailPDFFixture(t, s)
	_, cursor, err := s.VaultChanges(t.Context(), "", 500)
	require.NoError(t, err)
	for range 2 {
		require.NoError(t, storetest.PublishAttachmentForTest(t, s, attachment))
	}
	receipt, err := s.EmailPDFReceipt(t.Context(), attachment.ContentVersionID, attachment.Profile.Fingerprint)
	require.NoError(t, err)
	require.Equal(t, attachment.ID, receipt.AttachmentID)
	require.Equal(t, attachment.ContentVersionID, receipt.Source.VersionID)
	require.Equal(t, storetest.CatalogEvidenceBlobHash, receipt.Output.PDFSHA256)
	require.Equal(t, int64(1), receipt.Output.Pages)
	receipts, err := s.EmailPDFReceipts(t.Context(), attachment.ContentVersionID)
	require.NoError(t, err)
	require.Equal(t, []photostore.EmailPDFReceipt{receipt}, receipts)
	changes, _, err := s.VaultChanges(t.Context(), cursor, 500)
	require.NoError(t, err)
	require.Len(t, changes, 1)
	require.Equal(t, "processed", changes[0].Kind)
	require.Equal(t, receipt.Source.NodeID, changes[0].NodeID)
}
