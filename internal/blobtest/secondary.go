// Package blobtest provides shared fixtures for blob storage tests.
package blobtest

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/kit/packstore"
)

// Secondaries registers filesystem stores using the supplied blob backend constructors.
func Secondaries(t *testing.T, metadata *store.Store, root string, ensure func(string) error, open func(string, *packstore.Ownership) (*packstore.FilesystemBackend, error), names ...string) ([]corestore.BlobStore, map[string]config.StoreBindingConfig) {
	t.Helper()
	bindings := make(map[string]config.StoreBindingConfig, len(names))
	secondaries := make([]corestore.BlobStore, 0, len(names))
	for index, name := range names {
		secondary, err := metadata.PrepareSecondaryBlobStore(name, "filesystem", name)
		require.NoError(t, err)
		path := filepath.Join(root, name)
		require.NoError(t, ensure(path))
		backend, err := open(path, nil)
		require.NoError(t, err)
		require.NoError(t, backend.ReplaceOwnership(t.Context(), packstore.Ownership{
			Format: packstore.OwnershipFormatV1, Vault: metadata.VaultID(),
			Store: packstore.StoreID(secondary.ID), Epoch: secondary.OwnershipEpoch,
		}, nil))
		require.NoError(t, backend.Close())
		require.NoError(t, metadata.RegisterBlobStore(t.Context(), secondary))
		bindings[name] = config.StoreBindingConfig{Kind: "filesystem", Path: path, Priority: 20 + index}
		secondaries = append(secondaries, secondary)
	}
	return secondaries, bindings
}
