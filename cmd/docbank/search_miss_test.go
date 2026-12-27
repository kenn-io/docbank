package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/config"
)

func TestSubmittedSearchMissRecording(t *testing.T) {
	for _, tc := range []struct {
		name      string
		mode      string
		nameMatch bool
	}{
		{name: "lexical/empty", mode: "lexical"},
		{name: "lexical/name", mode: "lexical", nameMatch: true},
		{name: "fuzzy/empty", mode: "fuzzy"},
		{name: "filter-only/empty", mode: "filter-only"},
		{name: "oversized-filters/empty", mode: "oversized-filters"},
		{name: "fallback/empty", mode: "fallback"},
		{name: "explicit/empty", mode: "explicit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const vault = "11111111-1111-4111-8111-111111111111"
			longPathA := "/" + strings.Repeat("a", 600) + "-tail-a"
			longPathB := "/" + strings.Repeat("a", 600) + "-tail-b"
			longMIME := "application/vnd." + strings.Repeat("x", 130)
			longPDF := strings.TrimSpace(strings.Repeat("pdf_encrypted:true ", 20))
			var misses []api.MissLogRequest
			var rawMissBodies [][]byte
			setupFakeDaemonWithVaultHandler(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/api/v1/processing/profiles":
					assert.NoError(t, json.MarshalWrite(w, []api.ProcessingProfileSummary{{Name: "private", EmbeddingBindings: []string{"absent", "embed"}, QueryEmbeddingBindings: []string{"absent", "embed"}}}))
				case "/api/v1/vault":
					assert.NoError(t, json.MarshalWrite(w, api.VaultInfo{VaultID: vault}))
				case "/api/v1/search":
					if r.Method == http.MethodPost {
						if tc.mode == "fallback" {
							w.WriteHeader(http.StatusInternalServerError)
							_, _ = io.WriteString(w, `{"status":500,"code":"processing_failed","detail":"synthetic failure"}`)
							return
						}
						assert.NoError(t, json.MarshalWrite(w, api.DocumentSearchReport{RequestedMode: "hybrid", ActualMode: "hybrid", Coverage: api.DocumentSearchCoverage{State: "complete"}}))
					} else {
						report := api.SearchReport{Limit: 50}
						if tc.mode == "fuzzy" {
							report.MIMEType = "application/pdf"
							report.Fuzzy = &api.FuzzyReceipt{Status: "complete", Reasons: []string{}}
						}
						if tc.mode == "filter-only" {
							report.ModifiedSince = "2026-01-01T00:00:00.000000000Z"
							report.ModifiedBefore = "2026-02-01T00:00:00.000000000Z"
							report.PDFFilter = "pdf_encrypted:true"
							report.SourcePresent = true
						}
						if tc.mode == "oversized-filters" {
							report.UnderNodeID = 42
							report.UnderPath = r.URL.Query().Get("under_path")
							report.MIMEType = longMIME
							report.PDFFilter = longPDF
						}
						if tc.nameMatch {
							report.Hits = []api.SearchHit{{Node: api.Node{ID: 7, Kind: "dir"}, Path: "/match", Match: "name"}}
						}
						assert.NoError(t, json.MarshalWrite(w, report))
					}
				case "/api/v1/search/text-coverage":
					assert.NoError(t, json.MarshalWrite(w, api.SearchTextCoverage{Families: []string{}}))
				case "/api/v1/miss-log":
					body, err := io.ReadAll(r.Body)
					assert.NoError(t, err)
					rawMissBodies = append(rawMissBodies, body)
					var receipt api.MissLogRequest
					assert.NoError(t, json.Unmarshal(body, &receipt))
					misses = append(misses, receipt)
					w.WriteHeader(http.StatusNoContent)
				default:
					t.Errorf("unexpected request: %s", r.URL.Path)
					http.NotFound(w, r)
				}
			})
			defer func() { rootCmd.SetOut(nil); rootCmd.SetErr(nil); rootCmd.SetArgs(nil); resetFlags(rootCmd) }()
			resetFlags(rootCmd)
			rootCmd.SetOut(io.Discard)
			rootCmd.SetErr(io.Discard)
			args := []string{"search", "missing", "--json"}
			switch tc.mode {
			case "explicit":
				args = append(args, "--mode", "hybrid", "--profile", "private", "--binding", "embed", "--source-version", processingTestVersionID)
			case "lexical":
				args = append(args, "--mode", "lexical")
			case "fuzzy":
				args = append(args, "--fuzzy", "--mime-type", "Application/PDF")
			case "filter-only":
				args = []string{
					"search",
					"--modified-since", "2026-01-01T00:00:00Z",
					"--modified-before", "2026-02-01T00:00:00Z",
					"--pdf-filter", "pdf_encrypted:true",
					"--source-present",
					"--json",
				}
			case "oversized-filters":
				args = []string{
					"search",
					"--under", longPathA,
					"--mime-type", longMIME,
					"--pdf-filter", longPDF,
					"--json",
				}
			}
			rootCmd.SetArgs(args)
			require.NoError(t, rootCmd.ExecuteContext(context.Background()))
			if tc.nameMatch {
				require.Empty(t, misses)
				return
			}
			require.Len(t, misses, 1)
			if tc.mode == "filter-only" {
				require.Empty(t, misses[0].Query)
				require.NotNil(t, misses[0].Filters)
				require.Equal(t, "2026-01-01T00:00:00.000000000Z", misses[0].Filters.ModifiedSince)
				require.Equal(t, "2026-02-01T00:00:00.000000000Z", misses[0].Filters.ModifiedBefore)
				require.Equal(t, "pdf_encrypted:true", misses[0].Filters.PDFFilter)
				require.True(t, misses[0].Filters.SourcePresent)
				require.Equal(t, []string{"modified_before", "modified_since", "pdf_filter", "source_present"}, misses[0].Filters.ActiveFields)
				require.Regexp(t, `^sha256:[0-9a-f]{64}$`, misses[0].Filters.ScopeFingerprint)
				return
			}
			if tc.mode == "oversized-filters" {
				// Run a second oversized search differing only past the 512-rune path limit.
				resetFlags(rootCmd)
				rootCmd.SetArgs([]string{
					"search",
					"--under", longPathB,
					"--mime-type", longMIME,
					"--pdf-filter", longPDF,
					"--json",
				})
				require.NoError(t, rootCmd.ExecuteContext(context.Background()))
				require.Len(t, misses, 2)
				for _, m := range misses {
					require.Empty(t, m.Query)
					require.NotNil(t, m.Filters)
					require.Equal(t, int64(42), m.Filters.UnderNodeID)
					require.Equal(t, 512, utf8.RuneCountInString(m.Filters.UnderPath))
					require.Equal(t, 256, utf8.RuneCountInString(m.Filters.PDFFilter))
					require.Equal(t, 128, utf8.RuneCountInString(m.Filters.MIMEType))
					require.Equal(t, []string{"mime_type", "pdf_filter", "under_node_id", "under_path"}, m.Filters.ActiveFields)
					require.Regexp(t, `^sha256:[0-9a-f]{64}$`, m.Filters.ScopeFingerprint)
				}
				require.Equal(t, misses[0].Filters.UnderPath, misses[1].Filters.UnderPath)
				require.NotEqual(t, misses[0].Filters.ScopeFingerprint, misses[1].Filters.ScopeFingerprint)

				// Validate both captured payloads against the real Huma miss-log route and service.
				cfg := config.Default()
				cfg.Server.APIKey = "synthetic-cli-miss-key"
				cfg.MissLog.Enabled = true
				root := t.TempDir()
				svc := api.NewMissLogService(t.Context(), root, cfg.MissLog, nil)
				srv := api.NewServer(api.Deps{Cfg: cfg, VaultRoot: root, MissLog: svc})
				defer srv.Close()
				for _, body := range rawMissBodies {
					req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "http://127.0.0.1/api/v1/miss-log", bytes.NewReader(body))
					req.RemoteAddr = "127.0.0.1:1234"
					req.Header.Set("Content-Type", "application/json")
					req.Header.Set("Authorization", "Bearer "+cfg.Server.APIKey)
					rec := httptest.NewRecorder()
					srv.Handler().ServeHTTP(rec, req)
					require.Equal(t, http.StatusNoContent, rec.Code)
				}
				stored, _, err := svc.List(t.Context(), 10, "")
				require.NoError(t, err)
				require.Len(t, stored, 2)
				return
			}
			require.Equal(t, "missing", misses[0].Query)
			switch tc.mode {
			case "fuzzy":
				require.Equal(t, "fuzzy", misses[0].RequestedMode)
				require.Equal(t, "fuzzy", misses[0].ActualMode)
				require.NotNil(t, misses[0].Filters)
				require.Equal(t, "application/pdf", misses[0].Filters.MIMEType)
				require.Equal(t, []string{"mime_type"}, misses[0].Filters.ActiveFields)
				require.Regexp(t, `^sha256:[0-9a-f]{64}$`, misses[0].Filters.ScopeFingerprint)
			case "fallback":
				require.Equal(t, "private", misses[0].Profile)
				require.Equal(t, "hybrid", misses[0].RequestedMode)
				require.Equal(t, "lexical", misses[0].ActualMode)
			case "explicit":
				require.Equal(t, "private", misses[0].Profile)
				require.NotEmpty(t, misses[0].FenceFingerprint)
			}
		})
	}
}
