package api

import (
	"context"
	"net/http"
	"path/filepath"
	"testing"

	"github.com/danielgtaylor/huma/v2"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/store"
)

func vaultServiceDeps(t *testing.T, capabilities ...VaultCapability) VaultServiceDeps {
	t.Helper()
	root := t.TempDir()
	metadata, err := store.Open(t.Context(), filepath.Join(root, "docbank.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, metadata.Close()) })
	blobs, err := blob.New(store.NewPackCatalog(metadata), filepath.Join(root, "blobs"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, blobs.Close()) })
	return VaultServiceDeps{
		Store: metadata, Blobs: blobs, Capabilities: capabilities,
		Mutate:                  func(_ context.Context, fn func() error) error { return fn() },
		RemoveUncommittedUpload: func(context.Context, string) error { return nil },
	}
}

// A route added to a served group without a classification must stop the
// service from being built, so it cannot reach a host unreviewed.
func TestVaultServiceRefusesAnUnclassifiedRoute(t *testing.T) {
	t.Parallel()
	deps := vaultServiceDeps(t, VaultRead, VaultUpload)
	_, err := newVaultService(deps, func(api huma.API) {
		huma.Register(api, huma.Operation{
			OperationID: "newlyAdded", Method: http.MethodDelete, Path: "/api/v1/nodes/{id}",
		}, func(context.Context, *struct {
			ID int64 `path:"id"`
		}) (*struct{}, error) {
			return &struct{}{}, nil
		})
	})
	require.ErrorContains(t, err, "DELETE /api/v1/nodes/{id} has no capability classification")
}

// A route classified for a capability the host left out must not be served
// just because some group registered it.
func TestVaultServiceRefusesARouteOfADisabledCapability(t *testing.T) {
	t.Parallel()
	deps := vaultServiceDeps(t, VaultRead)
	_, err := newVaultService(deps, registerUploadOpenAPI)
	require.ErrorContains(t, err, `POST /api/v1/uploads needs capability "upload"`)
}
