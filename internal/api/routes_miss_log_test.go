package api_test

import (
	"encoding/json/v2"
	"maps"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/api"
)

func TestDocumentSearchMissUsesKnownDocumentCounts(t *testing.T) {
	t.Parallel()
	allLive := api.DocumentSearchRequest{Scope: &api.DocumentSearchScope{Kind: "all_live"}}
	unknown := api.DocumentSearchReport{Coverage: api.DocumentSearchCoverage{State: "unknown"}}
	assert.Nil(t, api.DocumentSearchMiss("synthetic question", "private", allLive, unknown).DocumentCount)

	known := api.DocumentSearchReport{
		Coverage:  api.DocumentSearchCoverage{BindingRequired: true, ScopedDocuments: 3, CompleteDocuments: 1, State: "incomplete"},
		Truncated: true, Degradations: []string{"synthetic degradation"},
		Reranking: &api.DocumentSearchRerankingReceipt{Outcome: "applied", Cause: "synthetic cause", CandidateCount: 2},
	}
	knownMiss := api.DocumentSearchMiss("synthetic question", "private", allLive, known)
	require.NotNil(t, knownMiss.DocumentCount)
	assert.Equal(t, 3, *knownMiss.DocumentCount)
	assert.Equal(t, map[string]any{"binding_required": true, "scoped_documents": 3, "complete_documents": 1, "state": "incomplete"}, knownMiss.Coverage)
	assert.True(t, knownMiss.Truncated)
	assert.Equal(t, []string{"synthetic degradation"}, knownMiss.Degradations)
	assert.Equal(t, map[string]any{"outcome": "applied", "cause": "synthetic cause", "candidate_count": 2}, knownMiss.Reranking)

	emptyFence := api.DocumentSearchRequest{Fence: api.DocumentSourceFence{VaultUID: "synthetic-vault"}}
	emptyFenceMiss := api.DocumentSearchMiss("synthetic question", "private", emptyFence, unknown)
	require.NotNil(t, emptyFenceMiss.DocumentCount)
	assert.Zero(t, *emptyFenceMiss.DocumentCount)
}

func TestMissLogRecordingAndManagement(t *testing.T) {
	t.Parallel()
	ts, _ := newTestServer(t, func(d *api.Deps) { d.Cfg.MissLog.Enabled = true })
	filters := map[string]any{"corpus": "photos", "syntax": "simple", "hidden": false}
	for i, receipt := range []api.MissLogRequest{
		{Query: "synthetic empty submission", RequestedMode: "hybrid", ActualMode: "lexical", DocumentCount: new(0)},
		{Query: "synthetic photo", RequestedMode: "lexical", ActualMode: "lexical", Filters: filters, Coverage: map[string]any{"coverage_incomplete": false}},
	} {
		resp, body := do(t, ts, http.MethodPost, "/api/v1/miss-log", nil, receipt)
		require.Equal(t, http.StatusNoContent, resp.StatusCode, body)
		resp, body = get(t, ts, "/api/v1/miss-log", nil)
		require.Equal(t, http.StatusOK, resp.StatusCode, body)
		require.Equal(t, "no-store", resp.Header.Get("Cache-Control"))
		var page api.MissLogPage
		require.NoError(t, json.Unmarshal([]byte(body), &page))
		require.Len(t, page.Items, i+1)
		require.Equal(t, receipt.Query, page.Items[0].Query)
		require.Equal(t, receipt.Filters, page.Items[0].Filters)
		require.Equal(t, receipt.Coverage, page.Items[0].Coverage)
	}
	rows, err := listMisses(t, ts)
	require.NoError(t, err)
	require.Len(t, rows, 2)
	resp, body := do(t, ts, http.MethodDelete, "/api/v1/miss-log/"+rows[0].ID, nil, nil)
	require.Equal(t, http.StatusNoContent, resp.StatusCode, body)
	rows, err = listMisses(t, ts)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, "synthetic empty submission", rows[0].Query)
	resp, body = do(t, ts, http.MethodDelete, "/api/v1/miss-log/missing", nil, nil)
	require.Equal(t, http.StatusNotFound, resp.StatusCode, body)
	resp, body = do(t, ts, http.MethodDelete, "/api/v1/miss-log", nil, nil)
	require.Equal(t, http.StatusNoContent, resp.StatusCode, body)
	rows, err = listMisses(t, ts)
	require.NoError(t, err)
	require.Empty(t, rows)
}

func TestMissLogSubmittedLexicalTextCoverage(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, func(d *api.Deps) { d.Cfg.MissLog.Enabled = true })
	pdf, err := s.CreateFile(t.Context(), s.RootID(), "contract.pdf", testHash("pdf"), 3, "application/pdf")
	require.NoError(t, err)
	_, err = s.CreateFile(t.Context(), s.RootID(), "notes.txt", testHash("notes"), 5, "text/plain")
	require.NoError(t, err)
	tag, err := s.CreateTag(t.Context(), "selected")
	require.NoError(t, err)
	_, err = s.AssignTag(t.Context(), tag.ID, pdf.ID, pdf.Revision)
	require.NoError(t, err)

	for _, tc := range []struct {
		name     string
		query    string
		mode     string
		filters  map[string]any
		coverage map[string]any
		wantText any
		count    *int
		fence    string
	}{
		{name: "web and TUI", query: "lease renewal", mode: "lexical", wantText: map[string]any{"no_text": float64(1), "families": []any{"pdf"}, "pending": float64(1), "pdfs_without_text": float64(0), "pages_without_text": float64(0), "pdf_page_coverage_unavailable": float64(0), "pdf_page_coverage_partial": false}},
		{name: "selected tag", query: "lease renewal", mode: "lexical", filters: map[string]any{"tag_id": tag.ID}, wantText: map[string]any{"no_text": float64(1), "families": []any{"pdf"}, "pending": float64(0), "pdfs_without_text": float64(0), "pages_without_text": float64(0), "pdf_page_coverage_unavailable": float64(0), "pdf_page_coverage_partial": false}},
		{name: "preserve client coverage", query: "lease renewal", mode: "lexical", coverage: map[string]any{"text": map[string]any{"pending": float64(9)}, "fuzzy": "not_run"}, wantText: map[string]any{"pending": float64(9)}},
		{name: "nonlexical", query: "lease renewal", mode: "semantic"},
		{name: "filter only", query: " \t ", mode: "lexical", filters: map[string]any{"tag_id": tag.ID}},
		{name: "advanced documents", query: "lease renewal", mode: "lexical", filters: map[string]any{"v": float64(1), "syntax": "simple", "mode": "lexical", "filters": map[string]any{"mime_types": []any{"text/plain"}}}, coverage: map[string]any{"configuration": "unconfigured"}},
		{name: "empty fence", query: "lease renewal", mode: "lexical", count: new(0), coverage: map[string]any{"state": "complete", "scoped_documents": float64(0)}},
		{name: "unrecognized fence", query: "lease renewal", mode: "lexical", fence: "sha256:synthetic"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp, body := do(t, ts, http.MethodPost, "/api/v1/miss-log", nil, api.MissLogRequest{
				Query: tc.query, RequestedMode: tc.mode, ActualMode: tc.mode, Filters: tc.filters, Coverage: tc.coverage,
				DocumentCount: tc.count, FenceFingerprint: tc.fence,
			})
			require.Equal(t, http.StatusNoContent, resp.StatusCode, body)
			rows, err := listMisses(t, ts)
			require.NoError(t, err)
			require.NotEmpty(t, rows)
			require.Equal(t, tc.wantText, rows[0].Coverage["text"])
		})
	}
}

func TestMissLogCountsUnqueuedPDFAsPending(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, func(d *api.Deps) {
		d.Cfg.MissLog.Enabled = true
		configureAutomaticPDFText(t, d)
	})
	_, err := s.CreateFile(t.Context(), s.RootID(), "contract.pdf", testHash("pdf"), 3, "application/pdf")
	require.NoError(t, err)
	resp, body := do(t, ts, http.MethodPost, "/api/v1/miss-log", nil, api.MissLogRequest{Query: "lease renewal", RequestedMode: "lexical", ActualMode: "lexical"})
	require.Equal(t, http.StatusNoContent, resp.StatusCode, body)
	rows, err := listMisses(t, ts)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	text, ok := rows[0].Coverage["text"].(map[string]any)
	require.True(t, ok, rows[0].Coverage)
	assert.InDelta(t, 1, text["pending"], 0)
	assert.InDelta(t, 0, text["no_text"], 0)
}

func TestMissLogBrowserMayRecordButCannotManage(t *testing.T) {
	t.Parallel()
	ts, _ := newTestServer(t, func(d *api.Deps) { d.Cfg.MissLog.Enabled = true })
	resp, body := do(t, ts, http.MethodPost, "/api/daemon/web-session", nil, nil)
	require.Equal(t, http.StatusCreated, resp.StatusCode, body)
	var issued struct {
		Token string `json:"token"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &issued))
	browser := map[string]string{"X-Api-Key": "", api.WebSessionHeader: issued.Token}
	resp, body = do(t, ts, http.MethodPost, "/api/v1/miss-log", browser, api.MissLogRequest{Query: "synthetic browser miss", RequestedMode: "lexical", ActualMode: "lexical"})
	require.Equal(t, http.StatusNoContent, resp.StatusCode, body)
	rows, err := listMisses(t, ts)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	for _, entry := range []struct{ method, path string }{
		{"GET", "/api/v1/miss-log"},
		{"DELETE", "/api/v1/miss-log/" + rows[0].ID},
		{"DELETE", "/api/v1/miss-log"},
		{"PUT", "/api/v1/miss-log/" + rows[0].ID + "/label"},
	} {
		resp, body = do(t, ts, entry.method, entry.path, browser, api.MissLogLabelRequest{Verdict: api.MissLogVerdictNoneInVault})
		require.Equal(t, http.StatusForbidden, resp.StatusCode, body)
	}
}

func TestMissLogLabelPinsExpectedFile(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, func(d *api.Deps) { d.Cfg.MissLog.Enabled = true })
	file, err := s.CreateFile(t.Context(), s.RootID(), "receipt.txt", testHash("receipt"), 7, "text/plain")
	require.NoError(t, err)
	trashed, err := s.CreateFile(t.Context(), s.RootID(), "old.txt", testHash("old"), 3, "text/plain")
	require.NoError(t, err)
	_, _, err = s.Trash(t.Context(), trashed.ID, trashed.Revision)
	require.NoError(t, err)
	folder, err := s.MkdirAll(t.Context(), "/folder")
	require.NoError(t, err)
	resp, body := do(t, ts, http.MethodPost, "/api/v1/miss-log", nil, api.MissLogRequest{Query: "synthetic receipt", RequestedMode: "lexical", ActualMode: "lexical"})
	require.Equal(t, http.StatusNoContent, resp.StatusCode, body)
	rows, err := listMisses(t, ts)
	require.NoError(t, err)
	labelPath := "/api/v1/miss-log/" + rows[0].ID + "/label"

	resp, body = do(t, ts, http.MethodPut, labelPath, nil, api.MissLogLabelRequest{Verdict: api.MissLogVerdictMissing, ExpectedNodeID: &file.ID})
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	want := api.MissLogLabel{Verdict: api.MissLogVerdictMissing, Expected: &api.MissLogExpectedDocument{NodeID: file.ID, ContentVersionID: file.CurrentVersionID}}
	var stored api.MissLogLabel
	require.NoError(t, json.Unmarshal([]byte(body), &stored))
	require.Equal(t, want, stored)
	rows, err = listMisses(t, ts)
	require.NoError(t, err)
	require.Equal(t, &want, rows[0].Label)

	for name, tc := range map[string]struct {
		request api.MissLogLabelRequest
		status  int
	}{
		"expectation with none_in_vault": {api.MissLogLabelRequest{Verdict: api.MissLogVerdictNoneInVault, ExpectedNodeID: &file.ID}, http.StatusUnprocessableEntity},
		"unknown verdict":                {api.MissLogLabelRequest{Verdict: "wrong"}, http.StatusUnprocessableEntity},
		"trashed file":                   {api.MissLogLabelRequest{Verdict: api.MissLogVerdictMissing, ExpectedNodeID: &trashed.ID}, http.StatusUnprocessableEntity},
		"folder":                         {api.MissLogLabelRequest{Verdict: api.MissLogVerdictMissing, ExpectedNodeID: &folder.ID}, http.StatusUnprocessableEntity},
		"unknown node":                   {api.MissLogLabelRequest{Verdict: api.MissLogVerdictMissing, ExpectedNodeID: new(int64(999999))}, http.StatusUnprocessableEntity},
	} {
		resp, body := do(t, ts, http.MethodPut, labelPath, nil, tc.request)
		require.Equal(t, tc.status, resp.StatusCode, "%s: %s", name, body)
	}
	resp, body = do(t, ts, http.MethodPut, "/api/v1/miss-log/missing/label", nil, api.MissLogLabelRequest{Verdict: api.MissLogVerdictNoneInVault})
	require.Equal(t, http.StatusNotFound, resp.StatusCode, body)
	rows, err = listMisses(t, ts)
	require.NoError(t, err)
	require.Equal(t, &want, rows[0].Label, "rejected labels leave the stored label")

	resp, body = do(t, ts, http.MethodPut, labelPath, nil, api.MissLogLabelRequest{Verdict: api.MissLogVerdictNoneInVault})
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	rows, err = listMisses(t, ts)
	require.NoError(t, err)
	require.Equal(t, &api.MissLogLabel{Verdict: api.MissLogVerdictNoneInVault}, rows[0].Label)
}

func TestMissLogBodyAndInputLimits(t *testing.T) {
	t.Parallel()
	ts, _ := newTestServer(t, func(d *api.Deps) { d.Cfg.MissLog.Enabled = true })
	request := api.MissLogRequest{Query: "synthetic miss", RequestedMode: "lexical", ActualMode: "lexical", Filters: map[string]any{"value": ""}}
	encoded, err := json.Marshal(request)
	require.NoError(t, err)
	request.Filters["value"] = strings.Repeat("x", 65471-len(encoded))
	resp, body := do(t, ts, http.MethodPost, "/api/v1/miss-log", nil, request)
	require.Equal(t, http.StatusNoContent, resp.StatusCode, body)
	rows, err := listMisses(t, ts)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	resp, body = do(t, ts, http.MethodPut, "/api/v1/miss-log/"+rows[0].ID+"/label", nil, api.MissLogLabelRequest{Verdict: api.MissLogVerdictNoneInVault})
	require.Equal(t, http.StatusOK, resp.StatusCode, body)

	resp, body = do(t, ts, http.MethodPost, "/api/v1/miss-log", nil, api.MissLogRequest{
		Query: "large", RequestedMode: "lexical", ActualMode: "lexical", Filters: map[string]any{"value": strings.Repeat("x", 64<<10)},
	})
	require.Equal(t, http.StatusRequestEntityTooLarge, resp.StatusCode, body)

	for name, overrides := range map[string]map[string]any{
		"profile over limit":    {"profile": strings.Repeat("x", 129)},
		"binding_id over limit": {"binding_id": strings.Repeat("x", 129)},
		"query over limit":      {"query": strings.Repeat("x", 32769)},
		"bad requested_mode":    {"requested_mode": "invalid"},
		"bad actual_mode":       {"actual_mode": "invalid"},
		"coverage over limit":   {"coverage": numberedProps(33)},
		"reranking over limit":  {"reranking": numberedProps(9)},
	} {
		t.Run(name, func(t *testing.T) {
			payload := map[string]any{"query": "synthetic miss", "requested_mode": "lexical", "actual_mode": "lexical", "truncated": false}
			maps.Copy(payload, overrides)
			resp, body := do(t, ts, http.MethodPost, "/api/v1/miss-log", nil, payload)
			assert.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode, body)
		})
	}
}

func numberedProps(count int) map[string]any {
	properties := make(map[string]any, count)
	for i := range count {
		properties[strconv.Itoa(i)] = true
	}
	return properties
}

func listMisses(t *testing.T, ts *httptest.Server) ([]api.MissLogReceipt, error) {
	t.Helper()
	resp, body := get(t, ts, "/api/v1/miss-log", nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	var page api.MissLogPage
	err := json.Unmarshal([]byte(body), &page)
	return page.Items, err
}
