package main

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/home"
	"go.kenn.io/docbank/internal/processing"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/kit/embedlocal"
)

func TestInheritedLocalTextHelperFailureKeepsSearchUnavailable(t *testing.T) {
	root := t.TempDir()
	layout := home.Layout{Root: root}
	require.NoError(t, layout.Ensure())
	catalog, err := store.Open(t.Context(), layout.DBPath())
	require.NoError(t, err)
	defer func() { require.NoError(t, catalog.Close()) }()
	blobs, err := blob.New(store.NewPackCatalog(catalog), layout.BlobsDir())
	require.NoError(t, err)
	defer func() { require.NoError(t, blobs.Close()) }()
	cfg, err := localTextCandidate(config.Default(), "local", config.LocalTextProfile, embedlocal.Granite30MModel)
	require.NoError(t, err)
	bundle, err := configureEmbeddingRuntimeBundle(cfg)
	require.NoError(t, err)
	profiles, err := executableProcessingProfiles(cfg, bundle)
	require.NoError(t, err)
	service, err := processing.NewService(t.Context(), processing.ServiceConfig{Catalog: catalog, Blobs: blobs, Gate: api.NewOperationGate(), Profiles: profiles, Principal: "daemon:operator", Scope: "document-processing", SpoolDirectory: layout.BlobTmpDir()})
	require.NoError(t, err)
	defer service.Stop()
	failure := errors.New("synthetic helper startup failure")
	setup := &processing.LocalTextSetup{Service: service, Selected: config.LocalTextProfile, Startup: func(context.Context, bool, string) error { return failure }}
	var ready atomic.Bool
	err = runLocalText(t.Context(), setup, true, true, &ready, slog.New(slog.DiscardHandler))
	require.ErrorIs(t, err, failure)
	require.False(t, ready.Load())
	require.True(t, service.Building())
	service.SetBuilding(false)
	err = runLocalText(t.Context(), setup, true, false, &ready, slog.New(slog.DiscardHandler))
	require.ErrorIs(t, err, failure)
	require.False(t, service.Building(), "an unmanaged inherited server must not be gated")
	_, err = service.RevokeConsent(t.Context())
	require.NoError(t, err)
	service.SetBuilding(true)
	err = runLocalText(t.Context(), setup, true, true, &ready, slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	require.False(t, service.Building(), "inactive consent should clear the startup gate")
}
