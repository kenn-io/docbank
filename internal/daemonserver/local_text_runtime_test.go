package daemonserver_test

import (
	"bytes"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/apiclient"
	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/daemonservertest"
	"go.kenn.io/docbank/internal/home"
	"go.kenn.io/docbank/internal/ingest"
	"go.kenn.io/docbank/internal/localmodels"
	"go.kenn.io/docbank/internal/modelruntimetest"
	"go.kenn.io/docbank/internal/processing"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/kit/embedlocal"
)

func TestLocalTextSearchesSavedWebPages(t *testing.T) {
	modelruntimetest.IsolateUserHome(t)
	layout := home.Layout{Root: t.TempDir()}
	require.NoError(t, layout.Ensure())
	catalog, err := store.Open(t.Context(), layout.DBPath())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, catalog.Close()) })
	blobs, err := blob.New(store.NewPackCatalog(catalog), layout.BlobsDir())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, blobs.Close()) })
	cfg, err := config.Default().WithLocalText("")
	require.NoError(t, err)
	service, err := processing.NewService(t.Context(), processing.ServiceConfig{
		Catalog: catalog, Blobs: blobs, Gate: api.NewOperationGate(), SpoolDirectory: layout.BlobTmpDir(),
		Profiles: modelruntimetest.RuntimeProfiles(t, cfg), MeaningOff: true,
	})
	require.NoError(t, err)
	t.Cleanup(service.Stop)
	for _, tc := range []struct{ name, header, word string }{
		{"chrome.mhtml", "From: <Saved by Blink>", "apricot"},
		{"word.mht", "Subject: Saved page", "orchard"},
	} {
		body := tc.header + "\r\nMIME-Version: 1.0\r\nContent-Type: multipart/related; boundary=web\r\n\r\n" +
			"--web\r\nContent-Type: text/html\r\n\r\n<p>" + tc.word + "</p>\r\n--web--\r\n"
		node := storeFile(t, catalog, blobs, catalog.RootID(), tc.name, body, ingest.DetectMIME(tc.name, []byte(body)))
		selector := processing.Selector{Profile: config.LocalTextProfile, NodeID: node.ID, ContentVersionID: node.CurrentVersionID}
		plan, err := service.Plan(t.Context(), selector)
		require.NoError(t, err)
		require.Empty(t, plan.RenditionIneligibleReason, tc.name)
		_, err = service.Start(t.Context(), processing.StartRequest{Selector: selector, PlanFingerprint: plan.Fingerprint, Consent: true})
		require.NoError(t, err)
		report, err := service.Search(t.Context(), processing.SearchRequest{
			Profile: config.LocalTextProfile, Query: tc.word, Mode: "lexical", Limit: 10,
			Fence: processing.SourceFence{VaultUID: catalog.VaultID(), ContentVersionIDs: []string{node.CurrentVersionID}},
		})
		require.NoError(t, err)
		require.Len(t, report.Results, 1)
		require.Equal(t, node.CurrentVersionID, report.Results[0].Document.ContentVersionID)
	}
}

func TestLocalTextStaleSelectionLeavesDaemonAvailable(t *testing.T) {
	for _, tc := range []struct{ name, data string }{
		{"malformed", `{"version":1`},
		{"missing_profile", `{"version":1,"profile":"missing-profile","server":"auto"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("DOCBANK_HOME", root)
			modelruntimetest.IsolateUserHome(t)
			t.Setenv("DO_NOT_TRACK", "1")
			data := []byte(tc.data)
			require.NoError(t, os.WriteFile(filepath.Join(root, "local-text.json"), data, 0600))
			stop := daemonservertest.Start(t)
			defer stop()
			record := daemonservertest.WaitFor(t, root)
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+record.Address+"/api/v1/jobs", nil)
			require.NoError(t, err)
			req.Header.Set("X-Api-Key", record.Metadata["api_key"])
			response, err := http.DefaultClient.Do(req)
			require.NoError(t, err)
			defer func() { require.NoError(t, response.Body.Close()) }()
			var jobs bytes.Buffer
			_, err = jobs.ReadFrom(response.Body)
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, response.StatusCode, jobs.String())
			require.NotContains(t, jobs.String(), "embed:local-text")
			saved, err := os.ReadFile(filepath.Join(root, "local-text.json"))
			require.NoError(t, err)
			require.Equal(t, data, saved)
			connection := daemonservertest.Client(t)
			defer func() { require.NoError(t, connection.Close()) }()
			status, err := connection.API().GetLocalTextStatus(t.Context())
			require.NoError(t, err)
			require.False(t, status.Active)
			require.False(t, status.RestartRequired)
		})
	}
}

func TestLocalTextStartupActivatesAfterRestart(t *testing.T) {
	for _, shared := range []bool{false, true} {
		name := "explicit"
		if shared {
			name = "shared"
		}
		t.Run(name, func(t *testing.T) {
			modelruntimetest.IsolateUserHome(t)
			root := t.TempDir()
			t.Setenv("DOCBANK_HOME", root)
			t.Setenv("DO_NOT_TRACK", "1")
			if shared {
				require.NoError(t, embedlocal.RecordChoice())
			}
			var held atomic.Bool
			release := make(chan struct{})
			discovery := modelruntimetest.LocalTextDiscoveryHandler(embedlocal.Granite30MModel)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if held.Load() {
					select {
					case <-release:
					case <-r.Context().Done():
						return
					}
				}
				discovery.ServeHTTP(w, r)
			}))
			defer server.Close()
			modelruntimetest.RegisterLocalRuntime(t, server.URL)
			stop, _ := daemonservertest.StartReady(t)
			defer stop()
			if shared {
				daemonservertest.Settle(t)
			}
			connection := daemonservertest.Client(t)
			defer func() { require.NoError(t, connection.Close()) }()
			if !shared {
				plan, err := connection.API().PlanLocalText(t.Context(), &apiclient.PlanLocalTextRequestOptions{Body: &api.LocalTextPlanRequest{Server: "auto"}})
				require.NoError(t, err)
				_, err = connection.API().ApplyLocalText(t.Context(), &apiclient.ApplyLocalTextRequestOptions{Body: &api.LocalTextApplyRequest{Server: "auto", PlanFingerprint: plan.Fingerprint, Consent: true}})
				require.NoError(t, err)
				require.NoError(t, connection.Close())
				stop()
				daemonservertest.WaitForStop(t, root)
				stop, _ = daemonservertest.StartReady(t)
				defer stop()
				daemonservertest.Settle(t)
				connection = daemonservertest.Client(t)
			}
			status, err := connection.API().GetLocalTextStatus(t.Context())
			require.NoError(t, err)
			require.True(t, status.Active)
			require.Equal(t, "on", status.State)
			require.Equal(t, "local", status.Provider)
			if shared {
				require.NoFileExists(t, filepath.Join(root, "local-text.json"))
				return
			}

			// The index is finished; restart with the helper unable to answer.
			require.FileExists(t, filepath.Join(root, "local-text.covered"))
			require.NoError(t, connection.Close())
			stop()
			daemonservertest.WaitForStop(t, root)
			held.Store(true)
			stop, _ = daemonservertest.StartReady(t)
			defer stop()
			defer close(release)
			connection = daemonservertest.Client(t)
			defer func() { require.NoError(t, connection.Close()) }()
			status, err = connection.API().GetLocalTextStatus(t.Context())
			require.NoError(t, err)
			require.True(t, status.Active)
			require.False(t, status.Rebuilding)
		})
	}
}

func TestLocalTextSavedNomicGraniteBuild(t *testing.T) {
	homeDir, root := t.TempDir(), t.TempDir()
	t.Setenv("HOME", homeDir)
	t.Setenv("USERPROFILE", homeDir)
	t.Setenv("DOCBANK_HOME", root)
	t.Setenv("DO_NOT_TRACK", "1")
	started, release := make(chan struct{}), make(chan struct{})
	releaseRequest := sync.OnceFunc(func() { close(release) })
	var startedOnce sync.Once
	inputs := make(chan string, 20)
	discovery := modelruntimetest.LocalTextDiscoveryHandler(embedlocal.Granite30MModel)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/embeddings" {
			discovery.ServeHTTP(w, r)
			return
		}
		var req struct {
			Model string   `json:"model"`
			Input []string `json:"input"`
		}
		if !assert.NoError(t, json.UnmarshalRead(r.Body, &req)) {
			return
		}
		if req.Model == embedlocal.Granite30MModel {
			for _, input := range req.Input {
				inputs <- input
			}
			startedOnce.Do(func() { close(started) })
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		modelruntimetest.WriteLocalTextVectors(t, w, req.Model, len(req.Input))
	}))
	defer server.Close()
	defer releaseRequest()
	modelruntimetest.RegisterLocalRuntime(t, server.URL)
	layout := home.Layout{Root: root}
	require.NoError(t, layout.Ensure())
	catalog, err := store.Open(t.Context(), layout.DBPath())
	require.NoError(t, err)
	blobs, err := blob.New(store.NewPackCatalog(catalog), layout.BlobsDir())
	require.NoError(t, err)
	node := storeFile(t, catalog, blobs, catalog.RootID(), "needle.txt", "synthetic needle document", "text/plain")
	cfg, err := config.Default().WithLocalText(embedlocal.TextModel)
	require.NoError(t, err)
	configured := modelruntimetest.RuntimeProfiles(t, cfg)
	oldService, err := processing.NewService(t.Context(), processing.ServiceConfig{Catalog: catalog, Blobs: blobs, Gate: api.NewOperationGate(), Profiles: configured, Principal: "daemon:operator", Scope: "document-processing", SpoolDirectory: layout.BlobTmpDir()})
	require.NoError(t, err)
	selector := processing.Selector{Profile: config.LocalTextProfile, NodeID: node.ID, ContentVersionID: node.CurrentVersionID}
	plan, err := oldService.Plan(t.Context(), selector)
	require.NoError(t, err)
	_, err = oldService.Start(t.Context(), processing.StartRequest{Selector: selector, PlanFingerprint: plan.Fingerprint, Consent: true})
	require.NoError(t, err)
	oldService.Stop()
	require.NoError(t, blobs.Close())
	require.NoError(t, catalog.Close())
	require.NoError(t, localmodels.SaveTextChoice(root, config.LocalTextConfig{Profile: config.LocalTextProfile, Server: "local"}))
	stop, _ := daemonservertest.StartReady(t)
	defer stop()
	select {
	case <-started:
	case <-t.Context().Done():
		t.Fatal("test ended before Granite indexing started")
	}
	connection := daemonservertest.Client(t)
	defer func() { require.NoError(t, connection.Close()) }()
	_, err = connection.SearchDocuments(t.Context(), api.DocumentSearchRequest{Profile: config.LocalTextProfile, BindingID: config.LocalTextProfile, Query: "needle", Mode: "semantic", Limit: 10, Scope: &api.DocumentSearchScope{Kind: "all_live"}})
	require.Error(t, err)
	code, _ := daemonconn.ProblemCode(err)
	require.Equal(t, "semantic_unavailable", code)
	lexical, err := connection.SearchDocuments(t.Context(), api.DocumentSearchRequest{Profile: config.LocalTextProfile, Query: "needle", Mode: "lexical", Limit: 10, Scope: &api.DocumentSearchScope{Kind: "all_live"}})
	require.NoError(t, err)
	require.NotEmpty(t, lexical.Results)
	<-inputs
	releaseRequest()
	daemonservertest.Settle(t)
	for len(inputs) > 0 {
		<-inputs
	}
	result, err := connection.SearchDocuments(t.Context(), api.DocumentSearchRequest{Profile: config.LocalTextProfile, Query: "needle", Mode: "hybrid", Limit: 10, Scope: &api.DocumentSearchScope{Kind: "all_live"}})
	require.NoError(t, err)
	require.NotEmpty(t, result.Results)
	require.Equal(t, "hybrid", result.ActualMode)
	require.Equal(t, node.ID, result.Results[0].NodeID)
	queryInput := <-inputs
	info, _ := embedlocal.TextInfoFor(embedlocal.Granite30MModel)
	require.Equal(t, info.QueryPrefix+"needle", queryInput)
	retained, err := store.Open(t.Context(), layout.DBPath())
	require.NoError(t, err)
	oldVectors, err := retained.HasEmbeddingHeads(t.Context(), plan.ProfileFingerprint, config.LocalTextProfile)
	require.NoError(t, err)
	require.True(t, oldVectors, "the previous Nomic vectors remain retained")
	require.NoError(t, retained.Close())
	localPlan, err := connection.API().PlanLocalText(t.Context(), &apiclient.PlanLocalTextRequestOptions{Body: &api.LocalTextPlanRequest{Server: "local"}})
	require.NoError(t, err)
	require.Equal(t, config.LocalTextProfile, localPlan.Profile)
	require.Contains(t, localPlan.Models, embedlocal.Granite30MModel)
}
