package daemonserver_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/kenn-io/kennembed/embedserver"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/apiclient"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/daemonservertest"
	"go.kenn.io/docbank/internal/home"
	"go.kenn.io/docbank/internal/localmodels"
	"go.kenn.io/docbank/internal/modelruntimetest"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/kit/embedlocal"
)

func TestSharedEmbeddingServer(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", os.Getenv("HOME"))
	t.Setenv("DO_NOT_TRACK", "1")
	root := t.TempDir()
	t.Setenv("DOCBANK_HOME", root)
	var mu sync.Mutex
	models := map[string]int{}
	handler := embedserver.Handler(modelruntimetest.ServerTestBackend{}, []string{"text-model", "text-model-2"})
	server := httptest.NewServer(http.StripPrefix("/api/v1/servers/alpha", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
			http.Error(w, "failed to read request body", http.StatusBadRequest)
			return
		}
		var request struct {
			Model string `json:"model"`
		}
		if json.Unmarshal(body, &request) == nil && request.Model != "" {
			mu.Lock()
			models[request.Model]++
			mu.Unlock()
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		handler.ServeHTTP(w, r)
	})))
	t.Cleanup(server.Close)
	record := func(model string, apps ...string) {
		t.Helper()
		current, _, err := embedlocal.ServerFor(localmodels.SharedChoiceApp)
		require.NoError(t, err)
		current.URL, current.Model, current.Dimensions, current.Apps = server.URL+"/api/v1/servers/alpha", model, 2, apps
		require.NoError(t, embedlocal.RecordServer(t.Context(), current))
	}
	var connection *daemonconn.Connection
	var stop func()
	start := func() {
		t.Helper()
		var err error
		stop, _ = daemonservertest.StartReady(t)
		connection, err = daemonconn.Ensure(t.Context())
		require.NoError(t, err)
		daemonservertest.Settle(t)
	}
	restart := func() {
		t.Helper()
		require.NoError(t, connection.Close())
		stop()
		daemonservertest.WaitForStop(t, root)
		start()
	}
	status := func() api.LocalTextStatus {
		t.Helper()
		status, err := connection.API().GetLocalTextStatus(t.Context())
		require.NoError(t, err)
		return *status
	}

	start()
	layout, err := home.Resolve()
	require.NoError(t, err)
	catalog, err := store.Open(t.Context(), layout.DBPath())
	require.NoError(t, err)
	rootID := catalog.RootID()
	require.NoError(t, catalog.Close())
	text := "lease renewal document"
	receipt, err := connection.Upload(t.Context(), rootID, "lease.txt", "text/plain", fmt.Sprintf("%x", sha256.Sum256([]byte(text))), int64(len(text)), strings.NewReader(text))
	require.NoError(t, err)
	daemonservertest.Settle(t)
	found := func() bool {
		t.Helper()
		results, err := connection.SearchDocuments(t.Context(), api.DocumentSearchRequest{Profile: config.LocalTextProfile, Query: "lease renewal", Mode: "semantic", Limit: 5, Scope: &api.DocumentSearchScope{Kind: "all_live"}})
		require.NoError(t, err)
		return slices.ContainsFunc(results.Results, func(result api.DocumentSearchResult) bool { return result.NodeID == receipt.Node.ID })
	}

	record("text-model", "other-app")
	restart()
	require.False(t, status().Active, "a server that doesn't list Docbank is ignored")

	record("text-model", localmodels.SharedChoiceApp)
	restart()
	got := status()
	require.True(t, got.Active)
	require.Equal(t, strings.TrimPrefix(server.URL, "http://")+"/api/v1/servers/alpha", got.Server)
	require.NoFileExists(t, filepath.Join(root, "local-text.json"))
	require.True(t, found(), "the existing document is embedded after restart")

	record("text-model-2", localmodels.SharedChoiceApp)
	restart()
	defer func() { require.NoError(t, connection.Close()); stop() }()
	require.True(t, status().Active)
	require.True(t, found(), "the existing document is embedded with the new model")
	mu.Lock()
	newModel := models["text-model-2"]
	mu.Unlock()
	require.Positive(t, newModel)

	setMeaning(t, connection, false)
	restart()
	require.Equal(t, "turned_off", status().Reason)
	_, err = connection.API().PlanLocalText(t.Context(), &apiclient.PlanLocalTextRequestOptions{Body: &api.LocalTextPlanRequest{Server: "local"}})
	code, _ := daemonconn.ProblemCode(err)
	require.Equal(t, "embedding_server_selected", code)
	record("text-model", "other-app")
	restart()
	record("text-model", localmodels.SharedChoiceApp)
	got = status()
	require.Equal(t, "off", got.State)
	require.False(t, got.RestartRequired)
	setMeaning(t, connection, true)
	restart()
	require.NoFileExists(t, filepath.Join(root, "local-text.json"))
	require.True(t, found())
	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, newModel, models["text-model-2"])
}
