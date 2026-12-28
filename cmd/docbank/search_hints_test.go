package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/daemonconn"
	kitdaemon "go.kenn.io/kit/daemon"
)

func TestEmptySearchHints(t *testing.T) {
	for _, tc := range []struct {
		name, query, hintTerms                                               string
		flags                                                                []string
		hybrid, fileHit, nonempty, filterOnly, unavailable, folder, filtered bool
		pending                                                              int
		everyWord, fuzzyNotRun                                               bool
	}{
		{name: "human", pending: 1},
		{name: "JSON", flags: []string{"--json"}, pending: 1, everyWord: true},
		{name: "tag", filtered: true, flags: []string{"--tag", processingTestVersionID}},
		{name: "under path", filtered: true, flags: []string{"--under", "/cases"}},
		{name: "under", filtered: true, flags: []string{"--under", "id:42"}},
		{name: "MIME", filtered: true, flags: []string{"--mime-type", "application/pdf"}},
		{name: "since", filtered: true, flags: []string{"--modified-since", "2000-01-01T00:00:00Z"}},
		{name: "before", filtered: true, flags: []string{"--modified-before", "2000-01-01T00:00:00Z"}},
		{name: "source", filtered: true, flags: []string{"--source-present"}},
		{name: "PDF", filtered: true, flags: []string{"--pdf-filter", "pdf_has_javascript:true"}},
		{name: "agent", flags: []string{"--agent"}, pending: 1},
		{name: "fuzzy", flags: []string{"--fuzzy"}, pending: 1},
		{name: "quoted fuzzy human", query: `"the +" and`, flags: []string{"--fuzzy"}, pending: 1, fuzzyNotRun: true, hintTerms: `and, "the +"`},
		{name: "quoted fuzzy JSON", query: `"the +" and`, flags: []string{"--fuzzy", "--json"}, pending: 1, fuzzyNotRun: true, everyWord: true, hintTerms: `and, "the +"`},
		{name: "hybrid agent with lexical file", flags: []string{"--agent"}, hybrid: true, fileHit: true, pending: 1},
		{name: "hybrid JSON", flags: []string{"--json"}, hybrid: true, pending: 1},
		{name: "nonempty", nonempty: true},
		{name: "hybrid nonempty", hybrid: true, nonempty: true},
		{name: "filter only", filterOnly: true},
		{name: "hybrid folder", hybrid: true, folder: true},
		{name: "single word", query: "lease"},
		{name: "coverage unavailable", unavailable: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			query := cmp.Or(tc.query, "lease renewal")
			if tc.filterOnly {
				query = ""
			}
			base := automaticSearchCase{query: query, limit: 50, empty: !tc.nonempty}
			if tc.hybrid {
				base.profiles = []api.ProcessingProfileSummary{{Name: "alpha", EmbeddingBindings: []string{"a"}, QueryEmbeddingBindings: []string{"a"}}}
				base.wantSearch = 1
			}
			var record kitdaemon.RuntimeRecord
			var profileCalls, searchCalls, coverageCalls int
			var lexicalFilters url.Values
			fallback := automaticSearchDaemon(t, base, &record, &profileCalls, &searchCalls)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/api/v1/search/text-coverage":
					coverageCalls++
					if tc.filtered {
						assert.NotEmpty(t, lexicalFilters)
						for key, values := range lexicalFilters {
							if key == "under_path" {
								assert.NotContains(t, r.URL.Query(), "under_path")
								assert.Equal(t, "42", r.URL.Query().Get("under_node_id"))
								continue
							}
							assert.Equal(t, values, r.URL.Query()[key], key)
						}
					}
					if tc.unavailable {
						http.Error(w, "unavailable", http.StatusServiceUnavailable)
						return
					}
					assert.NoError(t, json.MarshalWrite(w, api.SearchTextCoverage{PDFsWithoutText: 1, PagesWithoutText: 2, Pending: tc.pending}))
				case "/api/v1/tags/" + processingTestVersionID:
					w.Header().Set("ETag", `"1"`)
					assert.NoError(t, json.MarshalWrite(w, api.Tag{ID: processingTestVersionID, Name: "urgent", Revision: 1}))
				case "/api/v1/search":
					if r.Method != http.MethodGet {
						fallback(w, r)
						return
					}
					report := api.SearchReport{Limit: 50, Hits: []api.SearchHit{}}
					if tc.filtered {
						params := r.URL.Query()
						if tc.name == "under path" {
							assert.Equal(t, "/cases", params.Get("under_path"))
							assert.NotContains(t, params, "under_node_id")
						}
						lexicalFilters = params
						for _, key := range []string{"q", "limit", "fuzzy"} {
							lexicalFilters.Del(key)
						}
						report.UnderPath = params.Get("under_path")
						report.TagID, report.MIMEType = params.Get("tag_id"), params.Get("mime_type")
						report.PDFFilter, report.SourcePresent = params.Get("pdf_filter"), params.Get("source_present") == "true"
						report.ModifiedSince, report.ModifiedBefore = params.Get("modified_since"), params.Get("modified_before")
						var err error
						report.UnderNodeID, err = strconv.ParseInt(cmp.Or(params.Get("under_node_id"), "0"), 10, 64)
						assert.NoError(t, err)
						if report.UnderPath != "" {
							report.UnderNodeID = 42
						}
					}
					if tc.nonempty || tc.fileHit || tc.folder {
						report.Hits = []api.SearchHit{{Node: api.Node{ID: 42, Kind: "file", Name: "lease.txt"}, Path: "/lease.txt", Match: "name"}}
					}
					if tc.folder {
						report.Hits[0].Node.Kind = "dir"
					}
					if slices.Contains(tc.flags, "--fuzzy") {
						report.Fuzzy = &api.FuzzyReceipt{Status: "complete", Reasons: []string{}}
						if tc.fuzzyNotRun {
							report.Fuzzy = &api.FuzzyReceipt{Status: "not_run", Reasons: []string{"query_ineligible"}}
						}
					}
					if tc.filterOnly {
						report.ModifiedSince = "2000-01-01T00:00:00.000000000Z"
					}
					assert.NoError(t, json.MarshalWrite(w, report))
				default:
					fallback(w, r)
				}
			}))
			defer server.Close()
			root := t.TempDir()
			t.Setenv("DOCBANK_HOME", root)
			record = daemonconn.NewRecord(strings.TrimPrefix(server.URL, "http://"), "key", "synthetic-token", "")
			_, err := daemonconn.RuntimeStore(root).Write(record)
			require.NoError(t, err)
			resetFlags(rootCmd)
			defer resetFlags(rootCmd)
			var stdout, stderr bytes.Buffer
			rootCmd.SetOut(&stdout)
			rootCmd.SetErr(&stderr)
			args := []string{"search"}
			if query != "" {
				args = append(args, tc.flags...)
				args = append(args, "--", query)
			} else {
				args = append(args, "--modified-since", "2000-01-01T00:00:00Z")
			}
			rootCmd.SetArgs(args)
			defer rootCmd.SetArgs(nil)
			require.NoError(t, rootCmd.ExecuteContext(context.Background()))
			if tc.nonempty || tc.filterOnly || tc.folder {
				require.Zero(t, coverageCalls)
				require.Empty(t, stderr.String())
				return
			}
			require.Equal(t, 1, coverageCalls)
			terms := cmp.Or(tc.hintTerms, "lease, renewal")
			if slices.Contains(tc.flags, "--json") {
				var report struct {
					Hints []searchHint `json:"hints"`
				}
				require.NoError(t, json.Unmarshal(stdout.Bytes(), &report))
				require.Equal(t, "needs_ocr", report.Hints[0].Code)
				require.Equal(t, "indexing_pending", report.Hints[1].Code)
				if tc.everyWord {
					require.Equal(t, searchHint{
						Code:    "every_word_required",
						Message: "no name or text segment matches all required terms (" + terms + "); try fewer terms if some match",
					}, report.Hints[2])
				}
				require.Empty(t, stderr.String())
			} else {
				if tc.unavailable {
					require.Equal(t, 1, strings.Count(stderr.String(), "Hint:"))
				} else {
					require.Contains(t, stderr.String(), "Hint: 1 PDF has 2 pages with no text layer")
				}
				if tc.pending > 0 {
					require.Contains(t, stderr.String(), "Hint: 1 file is still being indexed; search again later")
				} else {
					require.NotContains(t, stderr.String(), "still being indexed")
				}
				if tc.hybrid || query == "lease" || slices.Contains(tc.flags, "--fuzzy") && !tc.fuzzyNotRun {
					require.NotContains(t, stderr.String(), "matches all required terms")
				} else if tc.filtered {
					require.Contains(t, stderr.String(), "no name or text segment in this search scope matches all required terms (lease, renewal); try fewer terms if some match")
				} else {
					require.Contains(t, stderr.String(), "no name or text segment matches all required terms ("+terms+"); try fewer terms if some match")
				}
				if slices.Contains(tc.flags, "--agent") {
					mode := "lexical"
					if tc.hybrid {
						mode = "hybrid"
					}
					require.True(t, strings.HasPrefix(stdout.String(), "OK search count=0 query=\"lease renewal\" mode="+mode+" degraded=false truncated=false"))
				} else if tc.filtered {
					require.True(t, strings.HasPrefix(stdout.String(), "no matches"))
				} else if !tc.hybrid && !slices.Contains(tc.flags, "--fuzzy") {
					require.Equal(t, "no matches\n", stdout.String())
				}
			}
		})
	}
}

func TestEmptySearchHintsCoverageGuidance(t *testing.T) {
	for _, tc := range []struct {
		name     string
		coverage api.SearchTextCoverage
		want     []searchHint
	}{
		{"office and pdf gaps", api.SearchTextCoverage{NoText: 1, PDFsWithoutText: 1, PagesWithoutText: 2, Families: []string{"office"}}, []searchHint{
			{"needs_ocr", "1 PDF has 2 pages with no text layer; if they are scans, OCR can read them. See https://docbank.ai/docs/usage/document-processing/#ocr"},
			{"no_searchable_text", "1 file (Office) has no searchable text, only its name; use or set up a profile that can extract these files; build it; choose another profile if a build returns no text; list profiles with docbank processing profiles"},
		}},
		{"unavailable pdf", api.SearchTextCoverage{NoText: 1, PDFPageCoverageUnavailable: 1, Families: []string{"pdf"}}, []searchHint{
			{"pdf_page_coverage_unavailable", "PDF page coverage is unavailable; some pages may lack searchable text."},
			{"no_searchable_text", "1 file (PDF) has no searchable text, only its name; use or set up a profile that can extract these files; build it; choose another profile if a build returns no text; list profiles with docbank processing profiles"},
		}},
		{"text files not indexed", api.SearchTextCoverage{TextTooLarge: 1, TextUnreadable: 2}, []searchHint{
			{"text_too_large", "1 text file is too large to index (over 16 MiB), so only its name can match; split a file to search its text"},
			{"text_unreadable", "2 text files could not be read as text, so only their names can match; add a copy saved as plain UTF-8 text"},
		}},
		{"partial pdf", api.SearchTextCoverage{PDFsWithoutText: 2, PagesWithoutText: 3, PDFPageCoveragePartial: true}, []searchHint{
			{"pdf_page_coverage_partial", "PDF page coverage is incomplete; narrow the search scope to inspect more PDFs."},
			{"needs_ocr", "at least 2 PDFs have at least 3 pages with no text layer; if they are scans, OCR can read them. See https://docbank.ai/docs/usage/document-processing/#ocr"},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hints := emptySearchHints("missing", tc.coverage, true, false, false)
			require.Equal(t, tc.want, hints)
		})
	}
}
