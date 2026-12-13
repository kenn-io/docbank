package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/home"
	"go.kenn.io/docbank/internal/processing"
	"go.kenn.io/docbank/internal/store"
	kitdaemon "go.kenn.io/kit/daemon"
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
	err = runLocalTextWithRetry(t.Context(), setup, true, true, &ready, slog.New(slog.DiscardHandler), func(context.Context) error { return failure })
	require.ErrorIs(t, err, failure)
	require.False(t, ready.Load())
	require.True(t, service.Building())
	service.SetBuilding(false)
	err = runLocalText(t.Context(), setup, true, false, &ready, slog.New(slog.DiscardHandler))
	require.ErrorIs(t, err, failure)
	require.False(t, service.Building(), "an unmanaged inherited server must not be gated")
	pending := false
	setup.RestartPending = func() bool { return pending }
	err = runLocalTextWithRetry(t.Context(), setup, true, true, &ready, slog.New(slog.DiscardHandler), func(context.Context) error { pending = true; return nil })
	require.NoError(t, err)
	require.False(t, service.Building())
	active, err := service.ProfileConsentActive(t.Context(), config.LocalTextProfile)
	require.NoError(t, err)
	require.False(t, active)
	setup.RestartPending = nil
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	attempts := 0
	setup.Startup = func(context.Context, bool, string) error {
		attempts++
		if attempts == 1 {
			return failure
		}
		return nil
	}
	setup.OnCovered = func(string) error { cancel(); return nil }
	err = runLocalTextWithRetry(ctx, setup, true, true, &ready, slog.New(slog.DiscardHandler), func(context.Context) error { return nil })
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 2, attempts)
	require.True(t, ready.Load())
	ready.Store(false)
	require.NoError(t, saveLocalText(root, config.LocalTextConfig{Profile: config.LocalTextProfile, Server: "local"}))
	_, err = service.RevokeConsent(t.Context())
	require.NoError(t, err)
	service.SetBuilding(true)
	err = runLocalText(t.Context(), setup, true, true, &ready, slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	require.False(t, service.Building(), "inactive consent should clear the startup gate")
	choice, err := readLocalText(root)
	require.NoError(t, err)
	require.Equal(t, config.LocalTextProfile, choice.Profile)
}

func TestSavedLocalTextRevocationSkipsMigration(t *testing.T) {
	homeDir, root := t.TempDir(), t.TempDir()
	t.Setenv("HOME", homeDir)
	t.Setenv("USERPROFILE", homeDir)
	t.Setenv("DOCBANK_HOME", root)
	t.Setenv("DO_NOT_TRACK", "1")
	var requests atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		localTextDiscoveryHandler(embedlocal.Granite30MModel).ServeHTTP(w, r)
	}))
	defer server.Close()
	dir, err := embedlocal.DefaultDir()
	require.NoError(t, err)
	endpoint, err := kitdaemon.ParseEndpoint(server.URL, kitdaemon.ParseEndpointOptions{TCPPolicy: kitdaemon.RequireLoopback})
	require.NoError(t, err)
	_, err = (kitdaemon.RuntimeStore{Dir: dir, Prefix: embedlocal.Service}).Write(kitdaemon.NewRuntimeRecord(embedlocal.Service, embedlocal.Version, endpoint))
	require.NoError(t, err)
	layout := home.Layout{Root: root}
	require.NoError(t, layout.Ensure())
	catalog, err := store.Open(t.Context(), layout.DBPath())
	require.NoError(t, err)
	blobs, err := blob.New(store.NewPackCatalog(catalog), layout.BlobsDir())
	require.NoError(t, err)
	cfg, err := localTextCandidate(config.Default(), "local", config.LocalTextProfile, embedlocal.TextModel)
	require.NoError(t, err)
	bundle, err := configureEmbeddingRuntimeBundle(cfg)
	require.NoError(t, err)
	profiles, err := executableProcessingProfiles(cfg, bundle)
	require.NoError(t, err)
	service, err := processing.NewService(t.Context(), processing.ServiceConfig{Catalog: catalog, Blobs: blobs, Gate: api.NewOperationGate(), Profiles: profiles, Principal: "daemon:operator", Scope: "document-processing", SpoolDirectory: layout.BlobTmpDir()})
	require.NoError(t, err)
	_, err = service.RevokeConsent(t.Context())
	require.NoError(t, err)
	service.Stop()
	require.NoError(t, blobs.Close())
	require.NoError(t, catalog.Close())
	require.NoError(t, saveLocalText(root, config.LocalTextConfig{Profile: config.LocalTextProfile, Server: "local"}))
	stop, _ := startServeReady(t)
	defer stop()
	settleDaemon(t)
	connection, err := daemonconn.Ensure(t.Context())
	require.NoError(t, err)
	defer func() { require.NoError(t, connection.Close()) }()
	status, err := connection.API().GetLocalTextStatus(t.Context())
	require.NoError(t, err)
	require.False(t, status.Active)
	require.Zero(t, requests.Load())
}
