package api_test

import (
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/api"
)

func TestMissLogRecordingAndManagement(t *testing.T) {
	t.Parallel()
	ts, _ := newTestServer(t, func(d *api.Deps) { d.Cfg.MissLog.Enabled = true })
	var photoID string
	for i, receipt := range []api.MissLogRequest{
		{Query: "synthetic empty submission", RequestedMode: "hybrid", ActualMode: "lexical", Profile: "private"},
		{Query: "synthetic photo", RequestedMode: "lexical", ActualMode: "lexical", Filters: &api.MissLogFilters{Corpus: "photos", Syntax: "simple"}},
	} {
		resp, body := do(t, ts, http.MethodPost, "/api/v1/miss-log", nil, receipt)
		require.Equal(t, http.StatusNoContent, resp.StatusCode, body)
		resp, body = get(t, ts, "/api/v1/miss-log", nil)
		require.Equal(t, http.StatusOK, resp.StatusCode, body)
		require.Equal(t, "no-store", resp.Header.Get("Cache-Control"))
		var page api.MissLogPage
		require.NoError(t, json.Unmarshal([]byte(body), &page))
		require.Len(t, page.Items, i+1)
		index := slices.IndexFunc(page.Items, func(item api.MissLogReceipt) bool { return item.Query == receipt.Query })
		require.NotEqual(t, -1, index)
		require.Equal(t, receipt.Filters, page.Items[index].Filters)
		if receipt.Query == "synthetic photo" {
			photoID = page.Items[index].ID
		}
	}
	rows, err := listMisses(t, ts)
	require.NoError(t, err)
	require.Len(t, rows, 2)
	resp, body := do(t, ts, http.MethodDelete, "/api/v1/miss-log/"+photoID, nil, nil)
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
		"missing without expected":       {api.MissLogLabelRequest{Verdict: api.MissLogVerdictMissing}, http.StatusUnprocessableEntity},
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

func TestMissLogInputLimits(t *testing.T) {
	t.Parallel()
	ts, _ := newTestServer(t, func(d *api.Deps) { d.Cfg.MissLog.Enabled = true })
	for name, payload := range map[string]map[string]any{
		"profile over limit": {"query": "synthetic", "requested_mode": "lexical", "actual_mode": "lexical", "profile": strings.Repeat("x", 129)},
		"query over limit":   {"query": strings.Repeat("x", 32769), "requested_mode": "lexical", "actual_mode": "lexical"},
		"bad requested_mode": {"query": "synthetic", "requested_mode": "invalid", "actual_mode": "lexical"},
		"bad actual_mode":    {"query": "synthetic", "requested_mode": "lexical", "actual_mode": "invalid"},
	} {
		t.Run(name, func(t *testing.T) {
			resp, body := do(t, ts, http.MethodPost, "/api/v1/miss-log", nil, payload)
			assert.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode, body)
		})
	}
	resp, body := do(t, ts, http.MethodPost, "/api/v1/miss-log", nil, map[string]any{
		"query": strings.Repeat("x", 64<<10), "requested_mode": "lexical", "actual_mode": "lexical",
	})
	require.Equal(t, http.StatusRequestEntityTooLarge, resp.StatusCode, body)
}

func listMisses(t *testing.T, ts *httptest.Server) ([]api.MissLogReceipt, error) {
	t.Helper()
	resp, body := get(t, ts, "/api/v1/miss-log", nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	var page api.MissLogPage
	err := json.Unmarshal([]byte(body), &page)
	return page.Items, err
}
