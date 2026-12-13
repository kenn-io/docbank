package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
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
	err = runLocalTextWithRetry(t.Context(), setup, true, true, &ready, slog.New(slog.DiscardHandler), func(context.Context) error { return failure }, setup.Backfill)
	require.ErrorIs(t, err, failure)
	require.False(t, ready.Load())
	require.True(t, service.Building())
	service.SetBuilding(false)
	err = runLocalText(t.Context(), setup, true, false, &ready, slog.New(slog.DiscardHandler))
	require.ErrorIs(t, err, failure)
	require.False(t, service.Building(), "an unmanaged inherited server must not be gated")
	pending := false
	setup.RestartPending = func() bool { return pending }
	waits := 0
	err = runLocalTextWithRetry(t.Context(), setup, true, true, &ready, slog.New(slog.DiscardHandler), func(context.Context) error {
		waits++
		pending = true
		if waits == 2 {
			return failure
		}
		return nil
	}, setup.Backfill)
	require.ErrorIs(t, err, failure)
	require.Equal(t, 2, waits)
	require.True(t, service.Building(), "inactive consent must retain the helper failure gate")
	active, err := service.ProfileConsentActive(t.Context(), config.LocalTextProfile)
	require.NoError(t, err)
	require.False(t, active)
	setup.RestartPending = nil
	service.SetBuilding(true)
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
	err = runLocalTextWithRetry(ctx, setup, true, true, &ready, slog.New(slog.DiscardHandler), func(context.Context) error { return nil }, setup.Backfill)
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 2, attempts)
	require.True(t, ready.Load())
	ready.Store(false)
	require.NoError(t, saveLocalText(root, config.LocalTextConfig{Profile: config.LocalTextProfile, Server: "local"}))
	_, err = service.RevokeConsent(t.Context())
	require.NoError(t, err)
	service.SetBuilding(true)
	err = runLocalTextWithRetry(t.Context(), setup, true, true, &ready, slog.New(slog.DiscardHandler), func(context.Context) error { return failure }, setup.Backfill)
	require.ErrorIs(t, err, failure)
	require.True(t, service.Building(), "inactive consent must retain the incomplete index gate")
	choice, err := readLocalText(root)
	require.NoError(t, err)
	require.Equal(t, config.LocalTextProfile, choice.Profile)

	ctx, cancel = context.WithCancel(t.Context())
	defer cancel()
	setup.Startup = func(context.Context, bool, string) error { return nil }
	setup.OnCovered = nil
	service.SetBuilding(true)
	waits = 0
	done := make(chan error, 1)
	waiting := make(chan struct{})
	backfilling := make(chan struct{})
	resume := make(chan struct{})
	go func() {
		done <- runLocalTextWithRetry(ctx, setup, true, true, &ready, slog.New(slog.DiscardHandler), func(ctx context.Context) error {
			waits++
			close(waiting)
			select {
			case <-resume:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}, func(ctx context.Context, _ *slog.Logger) error {
			close(backfilling)
			<-ctx.Done()
			return ctx.Err()
		})
	}()
	<-waiting
	written, err := blobs.WriteDetailedContext(t.Context(), strings.NewReader("synthetic document"))
	require.NoError(t, err)
	encoding, err := written.EncodingName()
	require.NoError(t, err)
	node, err := catalog.CreateFile(t.Context(), catalog.RootID(), "document.txt", written.Hash, written.Size, "text/plain", store.BlobPhysical{Encoding: encoding, StoredBytes: written.StoredSize})
	require.NoError(t, err)
	selector := processing.Selector{Profile: config.LocalTextProfile, NodeID: node.ID, ContentVersionID: node.CurrentVersionID}
	plan, err := service.Plan(t.Context(), selector)
	require.NoError(t, err)
	_, err = service.GrantConsent(ctx, processing.ConsentGrantRequest{Selector: selector, PlanFingerprint: plan.Fingerprint})
	require.NoError(t, err)
	request := processing.SearchRequest{Profile: config.LocalTextProfile, Query: "synthetic", Mode: "semantic", AllLive: &store.SearchOptions{}}
	require.ErrorIs(t, service.ValidateSearch(ctx, request), processing.ErrSemanticUnavailable)
	close(resume)
	<-backfilling
	require.True(t, ready.Load())
	require.True(t, service.Building(), "renewal must retain an incomplete index gate")
	cancel()
	err = <-done
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 1, waits)
	require.True(t, ready.Load())

	for _, building := range []bool{false, true} {
		service.SetBuilding(building)
		ready.Store(false)
		ctx, cancel := context.WithCancel(t.Context())
		attempts := 0
		started := make(chan struct{})
		release := make(chan struct{})
		backfilling := make(chan struct{})
		setup.Startup = func(ctx context.Context, _ bool, _ string) error {
			attempts++
			if attempts == 1 {
				return failure
			}
			close(started)
			<-release
			return nil
		}
		done := make(chan error, 1)
		go func() {
			done <- runLocalTextWithRetry(ctx, setup, true, true, &ready, slog.New(slog.DiscardHandler), func(ctx context.Context) error {
				return ctx.Err()
			}, func(ctx context.Context, _ *slog.Logger) error {
				close(backfilling)
				<-ctx.Done()
				return ctx.Err()
			})
		}()
		<-started
		require.True(t, service.Building())
		close(release)
		<-backfilling
		require.True(t, ready.Load())
		if !building {
			require.False(t, service.Building(), "helper recovery must restore completed coverage")
			require.NoError(t, service.ValidateSearch(ctx, request))
		}
		cancel()
		err = <-done
		require.ErrorIs(t, err, context.Canceled)
		require.Equal(t, 2, attempts)
		require.True(t, ready.Load())
	}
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
