package main

import (
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/daemonconn"
)

func TestSearchSimilarPlanWriteFailure(t *testing.T) {
	cmd, _ := processingTestCommand()
	cmd.SetOut(searchFailingWriter{})
	report := api.DocumentSimilarReport{State: "unavailable"}
	err := writeSimilarSearchReport(cmd, report, "docbank processing plan id:42 --profile private")
	require.ErrorContains(t, err, "writing processing plan command: output closed")
}

func TestSearchSimilarRejectsRerankingBeforeDaemon(t *testing.T) {
	t.Setenv("DOCBANK_HOME", t.TempDir())
	t.Cleanup(func() { resetFlags(rootCmd) })
	_, err := runCLI(t, "search", "--similar-to", "id:42", "--rerank")
	require.ErrorContains(t, err, "--similar-to cannot be combined with --rerank")
}

func TestSourcePresentAndPDFFilterRejectUnsupportedSearchModes(t *testing.T) {
	t.Setenv("DOCBANK_HOME", t.TempDir())
	t.Cleanup(func() { resetFlags(rootCmd) })
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"search", "--similar-to", "id:42", "--source-present"}, "--similar-to cannot be combined with --source-present"},
		{[]string{"search", "draft", "--mode", "semantic", "--source-present"}, "--mode search cannot be combined with --source-present"},
		{[]string{"search", "--similar-to", "id:42", "--pdf-filter", "pdf_encrypted:true"}, "--similar-to cannot be combined with --pdf-filter"},
		{[]string{"search", "draft", "--mode", "semantic", "--pdf-filter", "pdf_encrypted:true"}, "--mode search cannot be combined with --pdf-filter"},
	} {
		_, err := runCLI(t, tc.args...)
		require.ErrorContains(t, err, tc.want)
	}
}

func TestSearchSimilarUsesDaemonSelectorAnd4096Fence(t *testing.T) {
	vault := "22222222-2222-4222-8222-222222222222"
	versions := []string{processingTestVersionID}
	for len(versions) < 4096 {
		versions = append(versions, uuid.New().String())
	}
	calls := 0
	paired := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/nodes/42":
			assert.NoError(t, json.MarshalWrite(w, api.Node{ID: 42, Kind: "file", CurrentVersionID: processingTestVersionID}))
		case "/api/v1/processing/profiles":
			profile := api.ProcessingProfileSummary{Name: "private", EmbeddingBindings: []string{"semantic"}}
			if paired {
				profile.EmbeddingBindings = []string{"semantic", "fallback"}
				profile.MediaFallbackBindings = map[string]string{"semantic": "fallback"}
			}
			assert.NoError(t, json.MarshalWrite(w, []api.ProcessingProfileSummary{profile}))
		case "/api/v1/vault":
			assert.NoError(t, json.MarshalWrite(w, api.VaultIdentity{VaultID: vault}))
		case "/api/v1/search/similar":
			calls++
			var request api.DocumentSimilarRequest
			assert.NoError(t, json.UnmarshalRead(r.Body, &request))
			assert.Equal(t, versions, request.Fence.ContentVersionIDs)
			assert.Equal(t, int64(42), request.Selector.NodeID)
			assert.Equal(t, "private", request.Selector.Profile)
			assert.Equal(t, processingTestVersionID, request.Selector.ContentVersionID)
			if paired {
				assert.Empty(t, request.BindingID)
			}
			assert.NoError(t, json.MarshalWrite(w, api.DocumentSimilarReport{State: "unavailable", Source: api.DocumentSimilarSource{NodeID: 42, ContentVersionID: processingTestVersionID}, BindingID: "semantic",
				MissingCoverage: &api.DocumentMissingCoverage{Kind: "embedding", BindingID: "semantic", ProfileFingerprint: strings.Repeat("a", 64), ContentVersionID: processingTestVersionID}, Coverage: api.DocumentSearchCoverage{State: "unknown"}}))
		default:
			http.Error(w, "unexpected request", http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	selector, err := parseNodeSelector("id:42")
	require.NoError(t, err)
	command, output := processingTestCommand()
	options := documentSearchCLIOptions{Profile: "private", ContentVersionIDs: versions, Limit: 20}
	require.NoError(t, runSimilarSearch(command, daemonconn.New(server.URL, "key"), selector, "", options))
	assert.Contains(t, output.String(), "unavailable: no current embedding")
	assert.Contains(t, output.String(), "next: docbank processing plan id:42 --profile private\n")
	assert.Equal(t, 1, calls)
	options.Agent = true
	output.Reset()
	require.NoError(t, runSimilarSearch(command, daemonconn.New(server.URL, "key"), selector, "", options))
	assert.Contains(t, output.String(), "next=\"docbank processing plan id:42 --profile private\"")
	options.Agent = false
	options.JSON = true
	output.Reset()
	require.NoError(t, runSimilarSearch(command, daemonconn.New(server.URL, "key"), selector, processingTestVersionID, options))
	assert.Contains(t, output.String(), `"state":"unavailable"`)
	paired = true
	output.Reset()
	require.NoError(t, runSimilarSearch(command, daemonconn.New(server.URL, "key"), selector, processingTestVersionID, options))
	options.ContentVersionIDs = versions[1:]
	require.ErrorContains(t, runSimilarSearch(command, daemonconn.New(server.URL, "key"), selector, "", options), "selected version")
}

func TestSearchSimilarRequiresBindingForUnpairedProfiles(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/nodes/42":
			assert.NoError(t, json.MarshalWrite(w, api.Node{ID: 42, Kind: "file", CurrentVersionID: processingTestVersionID}))
		case "/api/v1/processing/profiles":
			assert.NoError(t, json.MarshalWrite(w, []api.ProcessingProfileSummary{{Name: "private", EmbeddingBindings: []string{"image", "semantic"}, QueryEmbeddingBindings: []string{"semantic"}}}))
		default:
			http.Error(w, "unexpected request", http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	selector, err := parseNodeSelector("id:42")
	require.NoError(t, err)
	cmd, _ := processingTestCommand()
	err = runSimilarSearch(cmd, daemonconn.New(server.URL, "key"), selector, "", documentSearchCLIOptions{Profile: "private", ContentVersionIDs: []string{processingTestVersionID}, Limit: 20})
	require.ErrorContains(t, err, "--binding")
}
