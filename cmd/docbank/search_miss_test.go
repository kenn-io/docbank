package main

import (
	"context"
	"encoding/json/v2"
	"io"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/api"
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
		{name: "fallback/empty", mode: "fallback"},
		{name: "explicit/empty", mode: "explicit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const vault = "11111111-1111-4111-8111-111111111111"
			var misses []api.MissLogRequest
			setupFakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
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
						if tc.nameMatch {
							report.Hits = []api.SearchHit{{Node: api.Node{ID: 7, Kind: "dir"}, Path: "/match", Match: "name"}}
						}
						assert.NoError(t, json.MarshalWrite(w, report))
					}
				case "/api/v1/search/text-coverage":
					assert.NoError(t, json.MarshalWrite(w, api.SearchTextCoverage{Families: []string{}}))
				case "/api/v1/miss-log":
					var receipt api.MissLogRequest
					assert.NoError(t, json.UnmarshalRead(r.Body, &receipt))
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
				require.Equal(t, &api.MissLogFilters{
					ModifiedSince:  "2026-01-01T00:00:00.000000000Z",
					ModifiedBefore: "2026-02-01T00:00:00.000000000Z",
					PDFFilter:      "pdf_encrypted:true",
					SourcePresent:  true,
				}, misses[0].Filters)
				return
			}
			require.Equal(t, "missing", misses[0].Query)
			switch tc.mode {
			case "fuzzy":
				require.Equal(t, "fuzzy", misses[0].RequestedMode)
				require.Equal(t, "fuzzy", misses[0].ActualMode)
				require.Equal(t, &api.MissLogFilters{MIMEType: "application/pdf"}, misses[0].Filters)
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
