package main

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/apiclient"
	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/home"
	"go.kenn.io/docbank/internal/processing"
	"go.kenn.io/docbank/internal/store"
	kitdaemon "go.kenn.io/kit/daemon"
	"go.kenn.io/kit/embedlocal"
)

func TestSavedLocalTextRevocationSkipsMigration(t *testing.T) {
	homeDir, root := t.TempDir(), t.TempDir()
	t.Setenv("HOME", homeDir)
	t.Setenv("USERPROFILE", homeDir)
	t.Setenv("DOCBANK_HOME", root)
	t.Setenv("DO_NOT_TRACK", "1")
	var requests atomic.Int64
	var embeddings atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.URL.Path == "/v1/embeddings" {
			embeddings.Add(1)
		}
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

	// Renewing consent indexes later imports without a restart.
	const text = "synthetic import"
	catalog, err = store.Open(t.Context(), layout.DBPath())
	require.NoError(t, err)
	rootID := catalog.RootID()
	require.NoError(t, catalog.Close())
	receipt, err := connection.Upload(t.Context(), rootID, "new.txt", "text/plain", fmt.Sprintf("%x", sha256.Sum256([]byte(text))), int64(len(text)), strings.NewReader(text))
	require.NoError(t, err)
	selector := api.ProcessingSelector{Profile: config.LocalTextProfile, NodeID: receipt.Node.ID, ContentVersionID: receipt.Node.CurrentVersionID}
	review, err := connection.API().PlanDocumentProcessing(t.Context(), &apiclient.PlanDocumentProcessingRequestOptions{Body: &api.ProcessingPlanRequest{Selector: selector}})
	require.NoError(t, err)
	_, err = connection.API().GrantDocumentProcessingConsent(t.Context(), &apiclient.GrantDocumentProcessingConsentRequestOptions{Body: &api.ProcessingConsentGrantRequest{Selector: selector, PlanFingerprint: review.Fingerprint}})
	require.NoError(t, err)
	settleDaemon(t)
	require.Positive(t, embeddings.Load(), "the import was never sent for indexing")
}
