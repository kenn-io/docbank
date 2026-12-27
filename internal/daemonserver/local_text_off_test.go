package daemonserver_test

import (
	"crypto/sha256"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/apiclient"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/daemonservertest"
	"go.kenn.io/docbank/internal/modelruntimetest"
	"go.kenn.io/kit/embedlocal"
)

func setMeaning(t *testing.T, c *daemonconn.Connection, enabled bool) {
	t.Helper()
	result, err := c.API().SetLocalTextEnabled(t.Context(), &apiclient.SetLocalTextEnabledRequestOptions{Body: &api.LocalTextEnabledRequest{Enabled: enabled}})
	require.NoError(t, err)
	require.True(t, result.RestartRequired)
	status, err := c.API().GetLocalTextStatus(t.Context())
	require.NoError(t, err)
	require.True(t, status.RestartRequired)
}

func TestLocalTextTurnOff(t *testing.T) {
	for _, provider := range []string{"local", "configured"} {
		t.Run(provider, func(t *testing.T) {
			modelruntimetest.IsolateUserHome(t)
			root := t.TempDir()
			t.Setenv("DOCBANK_HOME", root)
			t.Setenv("DO_NOT_TRACK", "1")
			var requests, original atomic.Int64
			discovery := modelruntimetest.LocalTextDiscoveryHandler(embedlocal.Granite30MModel)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/embeddings" {
					discovery.ServeHTTP(w, r)
					return
				}
				requests.Add(1)
				var req struct {
					Model string   `json:"model"`
					Input []string `json:"input"`
				}
				if !assert.NoError(t, json.UnmarshalRead(r.Body, &req)) {
					return
				}
				for _, input := range req.Input {
					if strings.Contains(input, "original document") {
						original.Add(1)
					}
				}
				modelruntimetest.WriteLocalTextVectors(t, w, req.Model, len(req.Input))
			}))
			t.Cleanup(server.Close)
			inbox := t.TempDir()
			file := filepath.Join(root, "config.toml")
			var before []byte
			profile := config.LocalTextProfile
			if provider == "configured" {
				const key = "DOCBANK_TEST_EMBED_KEY"
				t.Setenv(key, "synthetic-key")
				cfg := modelruntimetest.LocalTextSourceConfig(t, server.URL, "synthetic", "prefix-free", key)
				p := cfg.EmbeddingProfiles["semantic"]
				p.Activation = string(document.EmbeddingRequired)
				cfg.EmbeddingProfiles["semantic"] = p
				profile = "archive"
				cfg.Watches = []config.WatchConfig{{Name: "inbox", Source: inbox, Destination: "/inbox", Profile: profile, CaptureOnChange: true, ScanInterval: config.Duration(time.Hour)}}
				daemonservertest.WriteEmbeddingConfig(t, root, cfg)
				var err error
				before, err = os.ReadFile(file)
				require.NoError(t, err)
			} else {
				modelruntimetest.RegisterLocalRuntime(t, server.URL)
			}
			require.NoError(t, embedlocal.RecordChoice())
			var c *daemonconn.Connection
			var stop func()
			restart := func() {
				t.Helper()
				if c != nil {
					require.NoError(t, c.Close())
					stop()
					daemonservertest.WaitForStop(t, root)
				}
				stop, _ = daemonservertest.StartReady(t)
				c = daemonservertest.Client(t)
				daemonservertest.Settle(t)
			}
			restart()
			defer func() { require.NoError(t, c.Close()); stop() }()
			rootID := daemonservertest.ResolveNode(t, c, "/").ID
			upload := func(name, text string) api.Node {
				t.Helper()
				receipt, err := c.Upload(t.Context(), rootID, name, "text/plain", fmt.Sprintf("%x", sha256.Sum256([]byte(text))), int64(len(text)), strings.NewReader(text))
				require.NoError(t, err)
				daemonservertest.Settle(t)
				return receipt.Node
			}
			convert := func(node api.Node) {
				t.Helper()
				selector := api.ProcessingSelector{Profile: profile, NodeID: node.ID, ContentVersionID: node.CurrentVersionID}
				plan, err := c.API().PlanDocumentProcessing(t.Context(), &apiclient.PlanDocumentProcessingRequestOptions{Body: &api.ProcessingPlanRequest{Selector: selector}})
				require.NoError(t, err)
				job, err := c.StartProcessing(t.Context(), api.StartProcessingRequest{Selector: selector, PlanFingerprint: plan.Fingerprint, Consent: true}, plan.ProfileFingerprint)
				require.NoError(t, err)
				status := daemonservertest.SettledProcessingStatus(t, c, job.ID)
				require.Equal(t, "completed", status.State, "%+v", status)
			}
			first := upload("first.txt", "original document about leases")
			if provider == "configured" {
				convert(first)
			}
			search := func(mode string) error {
				t.Helper()
				results, err := c.SearchDocuments(t.Context(), api.DocumentSearchRequest{Profile: profile, Query: "leases", Mode: mode, Limit: 5, Scope: &api.DocumentSearchScope{Kind: "all_live"}})
				if err == nil {
					require.True(t, slices.ContainsFunc(results.Results, func(r api.DocumentSearchResult) bool { return r.NodeID == first.ID }))
				}
				return err
			}
			require.NoError(t, search("semantic"))
			require.EqualValues(t, 1, original.Load())
			setMeaning(t, c, false)
			count := requests.Load()
			for i := range 2 {
				restart()
				status, err := c.API().GetLocalTextStatus(t.Context())
				require.NoError(t, err)
				require.Equal(t, "turned_off", status.Reason)
				require.Equal(t, provider, status.Provider)
				require.False(t, status.Active)
				require.False(t, status.RestartRequired)
				require.NoError(t, search("auto"))
				code, _ := daemonconn.ProblemCode(search("semantic"))
				require.Equal(t, "semantic_unavailable", code)
				if i == 0 {
					second := upload("second.txt", "another document")
					if provider == "configured" {
						plan, err := c.API().PlanLocalText(t.Context(), &apiclient.PlanLocalTextRequestOptions{Body: &api.LocalTextPlanRequest{Server: "local"}})
						require.NoError(t, err)
						require.Equal(t, profile, plan.Profile)
						require.Contains(t, plan.VectorEffect, "Keep existing index")
						convert(second)
						require.NoError(t, os.WriteFile(filepath.Join(inbox, "watched.txt"), []byte("watched text"), 0600))
					} else {
						stream, err := c.RenditionForSelector(t.Context(), api.ProcessingSelector{Profile: profile, NodeID: second.ID, ContentVersionID: second.CurrentVersionID}, 1<<20)
						require.NoError(t, err)
						require.NoError(t, stream.Close())
					}
				} else if provider == "configured" {
					daemonservertest.ResolveNode(t, c, "/inbox/watched.txt")
				}
				require.Equal(t, count, requests.Load())
			}
			setMeaning(t, c, true)
			restart()
			require.NoError(t, search("semantic"))
			require.Greater(t, requests.Load(), count)
			require.EqualValues(t, 1, original.Load())
			setMeaning(t, c, false)
			restart()
			_, err := c.API().RevokeDocumentProcessingConsent(t.Context())
			require.NoError(t, err)
			status, err := c.API().GetLocalTextStatus(t.Context())
			require.NoError(t, err)
			require.Equal(t, "consent_withdrawn", status.Reason)
			plan, err := c.API().PlanLocalText(t.Context(), &apiclient.PlanLocalTextRequestOptions{Body: &api.LocalTextPlanRequest{Server: "auto"}})
			require.NoError(t, err)
			require.Equal(t, profile, plan.Profile)
			_, err = c.API().ApplyLocalText(t.Context(), &apiclient.ApplyLocalTextRequestOptions{Body: &api.LocalTextApplyRequest{Server: "auto", PlanFingerprint: plan.Fingerprint, Consent: true}})
			require.NoError(t, err)
			restart()
			require.NoError(t, search("semantic"))
			setMeaning(t, c, false)
			restart()
			status, err = c.API().GetLocalTextStatus(t.Context())
			require.NoError(t, err)
			require.Equal(t, "turned_off", status.Reason)
			if provider == "configured" {
				after, err := os.ReadFile(file)
				require.NoError(t, err)
				require.Equal(t, before, after)
			}
		})
	}
}
