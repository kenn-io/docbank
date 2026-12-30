package daemonserver_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/store"
)

// storeFile writes content to blobs and files it under parentID.
func storeFile(t *testing.T, catalog *store.Store, blobs *blob.Store, parentID int64, name, content, mimeType string) corestore.Node {
	t.Helper()
	written, err := blobs.WriteDetailedContext(t.Context(), strings.NewReader(content))
	require.NoError(t, err)
	encoding, err := written.EncodingName()
	require.NoError(t, err)
	node, err := catalog.CreateFile(t.Context(), parentID, name, written.Hash, written.Size, mimeType,
		corestore.BlobPhysical{Encoding: encoding, StoredBytes: written.StoredSize})
	require.NoError(t, err)
	return node
}
