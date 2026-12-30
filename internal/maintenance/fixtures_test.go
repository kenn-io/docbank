package maintenance

import (
	"io"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/packstore"

	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/store"
)

func mustWriteBlob(tb testing.TB, target *blob.Store, r io.Reader) blob.WriteReceipt {
	tb.Helper()
	result, err := target.WriteDetailedContext(tb.Context(), r)
	require.NoError(tb, err)
	return result
}

func mustFile(tb testing.TB, target *store.Store, parentID int64, name string, blobHash string, size int64, physical ...corestore.BlobPhysical) corestore.Node {
	tb.Helper()
	result, err := target.CreateFile(tb.Context(), parentID, name, blobHash, size, "text/plain", physical...)
	require.NoError(tb, err)
	return result
}

func mustReplace(tb testing.TB, target *store.Store, nodeID int64, ifRev int64, blobHash string, size int64, mimeType string) (corestore.Node, corestore.ContentVersion) {
	tb.Helper()
	node, version, err := target.ReplaceContent(tb.Context(), nodeID, ifRev, blobHash, size, mimeType)
	require.NoError(tb, err)
	return node, version
}

func mustBlobs(tb testing.TB, catalog packstore.Catalog, blobsDir string) *blob.Store {
	tb.Helper()
	result, err := blob.New(catalog, blobsDir)
	require.NoError(tb, err)
	return result
}

func mustOpenStore(tb testing.TB, path string) *store.Store {
	tb.Helper()
	result, err := store.Open(tb.Context(), path)
	require.NoError(tb, err)
	return result
}
