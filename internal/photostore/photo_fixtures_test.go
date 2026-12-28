package photostore_test

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

func mustTrashAsset(tb testing.TB, s *store.Store, assetID string, revision int64) photostore.PhotoAsset {
	tb.Helper()
	asset, err := s.TrashPhotoAsset(tb.Context(), assetID, revision)
	require.NoError(tb, err)
	return asset
}

// mustExclude excludes an asset from the library.
func mustExclude(tb testing.TB, s *store.Store, assetID string, revision int64) photostore.PhotoAsset {
	tb.Helper()
	asset, err := s.SetPhotoAssetExcluded(tb.Context(), assetID, revision, true)
	require.NoError(tb, err)
	return asset
}

func mustSetPhotoSettings(tb testing.TB, s *store.Store, revision int64, update photostore.PhotoSettingsUpdate) photostore.PhotoSettings {
	tb.Helper()
	settings, err := s.SetPhotoSettings(tb.Context(), revision, update)
	require.NoError(tb, err)
	return settings
}

func mustUndoAuthored(tb testing.TB, s *store.Store, receiptID string) photostore.PhotoAuthoredReceipt {
	tb.Helper()
	receipt, err := s.UndoPhotoAuthored(tb.Context(), receiptID)
	require.NoError(tb, err)
	return receipt
}

func mustDecideStack(tb testing.TB, s *store.Store, request photostore.PhotoStackDecision) photostore.PhotoAuthoredReceipt {
	tb.Helper()
	receipt, err := s.DecidePhotoStack(tb.Context(), request)
	require.NoError(tb, err)
	return receipt
}

func mustCheckout(tb testing.TB, s *store.Store, selection photostore.PhotoCheckoutSelection, destination, identity string, byteLimit int64) photostore.PhotoCheckout {
	tb.Helper()
	checkout, _, _, err := s.CreatePhotoCheckout(tb.Context(), selection, destination, identity, byteLimit)
	require.NoError(tb, err)
	return checkout
}

func mustCheckoutEntries(tb testing.TB, s *store.Store, id string) []photostore.PhotoCheckoutEntry {
	tb.Helper()
	entries, err := s.PhotoCheckoutEntries(tb.Context(), id)
	require.NoError(tb, err)
	return entries
}

func mustCreatePhotoSet(tb testing.TB, s *store.Store, name string) photostore.PhotoSet {
	tb.Helper()
	set, err := s.CreatePhotoSet(tb.Context(), name)
	require.NoError(tb, err)
	return set
}

func mustChangeMembers(tb testing.TB, s *store.Store, id string, revision int64, add bool, selection photostore.PhotoSetSelection) photostore.PhotoSet {
	tb.Helper()
	set, err := s.ChangePhotoSetMembers(tb.Context(), id, revision, add, selection)
	require.NoError(tb, err)
	return set
}

func mustPhotoSet(tb testing.TB, s *store.Store, id, recipe string) photostore.PhotoSetSummary {
	tb.Helper()
	summary, err := s.PhotoSet(tb.Context(), id, recipe)
	require.NoError(tb, err)
	return summary
}

// restoredFromExport imports a store's metadata export into a new store.
func restoredFromExport(tb testing.TB, s *store.Store) *store.Store {
	tb.Helper()
	var backup bytes.Buffer
	require.NoError(tb, s.ExportMetadata(tb.Context(), &backup))
	restored := storetest.New(tb)
	require.NoError(tb, restored.ImportMetadata(tb.Context(), bytes.NewReader(backup.Bytes())))
	return restored
}

// mustSavedQuery saves a query without a description.
func mustSavedQuery(tb testing.TB, s *store.Store, name string, payload []byte) querystore.SavedQuery {
	tb.Helper()
	saved, err := s.CreateSavedQuery(tb.Context(), name, "", querystore.SavedQueryKindQuery, payload)
	require.NoError(tb, err)
	return saved
}

func mustEditAuthored(tb testing.TB, s *store.Store, targets []photostore.PhotoAuthoredTarget) photostore.PhotoAuthoredReceipt {
	tb.Helper()
	receipt, err := storetest.EditPhotoAuthored(tb.Context(), s, targets)
	require.NoError(tb, err)
	return receipt
}

func mustPhotoFile(tb testing.TB, s *store.Store, id string) photostore.PhotoFile {
	tb.Helper()
	file, err := photostore.PhotoFileByIDQuery(tb.Context(), s.DB, id)
	require.NoError(tb, err)
	return file
}

// metadataExport returns a store's metadata export, to show that a refused
// change left the catalog as it was.
func metadataExport(tb testing.TB, s *store.Store) string {
	tb.Helper()
	var export bytes.Buffer
	require.NoError(tb, s.ExportMetadata(tb.Context(), &export))
	return export.String()
}
