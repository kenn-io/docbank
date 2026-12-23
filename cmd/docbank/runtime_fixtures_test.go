package main

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/processing"
	"go.kenn.io/docbank/internal/store"
	kitdaemon "go.kenn.io/kit/daemon"
	"go.kenn.io/kit/embedlocal"
)

// isolateUserHome points the user's home, where kit keeps shared local models
// and choices, at an empty directory and returns it.
func isolateUserHome(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	return dir
}

// registerLocalRuntime records origin as the running local embedding runtime.
func registerLocalRuntime(t *testing.T, origin string) {
	t.Helper()
	dir, err := embedlocal.DefaultDir()
	require.NoError(t, err)
	endpoint, err := kitdaemon.ParseEndpoint(origin, kitdaemon.ParseEndpointOptions{TCPPolicy: kitdaemon.RequireLoopback})
	require.NoError(t, err)
	_, err = (kitdaemon.RuntimeStore{Dir: dir, Prefix: embedlocal.Service}).Write(kitdaemon.NewRuntimeRecord(embedlocal.Service, embedlocal.Version, endpoint))
	require.NoError(t, err)
}

// runtimeProfiles builds the processing profiles the daemon would run for cfg.
func runtimeProfiles(t *testing.T, cfg config.Config) map[string]processing.ProfileConfig {
	t.Helper()
	bundle, err := configureEmbeddingRuntimeBundle(cfg)
	require.NoError(t, err)
	profiles, err := executableProcessingProfiles(cfg, bundle)
	require.NoError(t, err)
	return profiles
}

// storeFile writes content to blobs and files it under parentID.
func storeFile(t *testing.T, catalog *store.Store, blobs *blob.Store, parentID int64, name, content, mimeType string) store.Node {
	t.Helper()
	written, err := blobs.WriteDetailedContext(t.Context(), strings.NewReader(content))
	require.NoError(t, err)
	encoding, err := written.EncodingName()
	require.NoError(t, err)
	node, err := catalog.CreateFile(t.Context(), parentID, name, written.Hash, written.Size, mimeType,
		store.BlobPhysical{Encoding: encoding, StoredBytes: written.StoredSize})
	require.NoError(t, err)
	return node
}
