package api_test

import (
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/api"
)

const queryParsePath = "/api/v1/queries/parse"
const queryHighlightsPath = "/api/v1/queries/highlights"

func TestQueryCompilePreviewRetainsIntentAndDependencies(t *testing.T) {
	t.Parallel()
	ts, _ := newTestServer(t, nil)
	saved, _ := createSavedQuery(t, ts.URL, "Choice", `{"syntax":"advanced","text":"alpha OR beta"}`)
	resp, body := rawJSONRequest(t, ts.URL, http.MethodPost, queryParsePath,
		map[string]string{"X-Api-Key": testAPIKey},
		`{"syntax":"advanced","text":"  name:gamma OR saved:Choice  ","filters":{"size_min":7}}`)
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	var preview struct {
		Query struct {
			Text    string         `json:"text"`
			Filters map[string]any `json:"filters"`
		} `json:"query"`
		Fingerprint  string `json:"query_fingerprint"`
		Dependencies []struct {
			Kind     string `json:"kind"`
			ID       string `json:"id"`
			Revision int64  `json:"revision"`
		} `json:"dependencies"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &preview))
	require.Equal(t, "  name:gamma OR saved:Choice  ", preview.Query.Text)
	require.Len(t, preview.Query.Filters, 1)
	require.InDelta(t, float64(7), preview.Query.Filters["size_min"], 0)
	require.True(t, strings.HasPrefix(preview.Fingerprint, "sha256:"))
	require.Len(t, preview.Dependencies, 1)
	require.Equal(t, saved.ID, preview.Dependencies[0].ID)
	require.Equal(t, int64(1), preview.Dependencies[0].Revision)
	require.Equal(t, "saved", preview.Dependencies[0].Kind)
	require.NotContains(t, body, "SELECT ")
}

func TestQueryCompilePreviewErrorsAndAuthentication(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, nil)
	resp, body := rawJSONRequest(t, ts.URL, http.MethodPost, queryParsePath, nil, `{}`)
	require.Equal(t, http.StatusUnauthorized, resp.StatusCode, body)
	for _, text := range []string{`{"syntax":"advanced","text":"😀 AND"}`, `{"syntax":"advanced","text":"unevaluated:false"}`, `{"syntax":"advanced","text":"unevaluated:\"false\""}`, `{"syntax":"advanced","text":"unevaluated:(true OR false)"}`} {
		resp, body = rawJSONRequest(t, ts.URL, http.MethodPost, queryParsePath,
			map[string]string{"X-Api-Key": testAPIKey}, text)
		require.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode, body)
		var problem struct {
			Code     string `json:"code"`
			Position *struct {
				Offset int `json:"offset"`
				End    int `json:"end"`
			} `json:"position"`
		}
		require.NoError(t, json.Unmarshal([]byte(body), &problem))
		require.Equal(t, "invalid_query", problem.Code)
		require.NotNil(t, problem.Position)
		require.Greater(t, problem.Position.End, problem.Position.Offset)
		if strings.Contains(text, "😀") {
			require.Equal(t, 5, problem.Position.Offset)
			require.Equal(t, 8, problem.Position.End)
		}
	}
	for _, input := range []string{`{"text":"a","text":"b"}`, `{"filters":{"invented":true}}`} {
		resp, body = rawJSONRequest(t, ts.URL, http.MethodPost, queryParsePath,
			map[string]string{"X-Api-Key": testAPIKey}, input)
		require.GreaterOrEqual(t, resp.StatusCode, 400, body)
		require.Less(t, resp.StatusCode, 500, body)
	}
	resp, body = rawJSONRequest(t, ts.URL, http.MethodPost, queryParsePath,
		map[string]string{"X-Api-Key": testAPIKey}, "{"+strings.Repeat(" ", 128<<10)+"}")
	require.GreaterOrEqual(t, resp.StatusCode, 400, body)
	require.Less(t, resp.StatusCode, 500, body)
	require.NoError(t, s.Close())
	resp, body = rawJSONRequest(t, ts.URL, http.MethodPost, queryParsePath,
		map[string]string{"X-Api-Key": testAPIKey}, `{"syntax":"advanced","text":"tag:known"}`)
	require.Equal(t, http.StatusInternalServerError, resp.StatusCode, body)
	require.Equal(t, "internal", decodeProblem(t, body).Code)
}

func TestQueryReferenceErrors(t *testing.T) {
	t.Parallel()
	ts, _ := newTestServer(t, nil)
	const payload = `{"v":1,"mode":"lexical","filters":{},"sort":{"field":"name","direction":"asc"},"syntax":"advanced","text":"NOT tag:missing"}`
	for _, tc := range []struct{ path, body string }{
		{queryParsePath, payload},
		{queryHighlightsPath, payload},
		{"/api/v1/search-exports", `{"version":1,"all_documents":true,"timezone":"UTC","coverage_mode":"available_only","terms":[{"number":1,"expression":"NOT tag:missing","syntax":"advanced","dates":{"start":"2026-01-01","end":"2026-12-31"}}]}`},
		{"/api/v1/workspace/queries", `{"query":` + payload + `}`},
		{"/api/v1/exports/sources", `{"operation_id":"11111111-1111-4111-8111-111111111111","kind":"query","query":` + payload + `}`},
	} {
		t.Run(tc.path, func(t *testing.T) {
			resp, body := rawJSONRequest(t, ts.URL, http.MethodPost, tc.path, map[string]string{"X-Api-Key": testAPIKey}, tc.body)
			require.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode, body)
			problem := decodeProblem(t, body)
			require.Equal(t, "unknown_query_reference", problem.Code, body)
			require.NotNil(t, problem.Position)
			require.Equal(t, 8, problem.Position.Offset)
			require.Equal(t, 15, problem.Position.End)
		})
	}
}

func TestQueryCompilePreviewFilterErrorsHaveNoExpressionPosition(t *testing.T) {
	t.Parallel()
	ts, _ := newTestServer(t, nil)
	for _, field := range []string{"tag_ids", "exclude_tag_ids", "collection_ids", "exclude_collection_ids"} {
		for _, text := range []string{"alpha", ""} {
			t.Run(field+"/"+text, func(t *testing.T) {
				resp, body := rawJSONRequest(t, ts.URL, http.MethodPost, queryParsePath,
					map[string]string{"X-Api-Key": testAPIKey}, fmt.Sprintf(
						`{"text":%q,"filters":{%q:["11111111-1111-4111-8111-111111111111"]}}`, text, field))
				require.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode, body)
				var problem api.Error
				require.NoError(t, json.Unmarshal([]byte(body), &problem))
				require.Equal(t, "unknown_query_reference", problem.Code)
				require.Nil(t, problem.Position, body)
			})
		}
	}
}

func TestQueryCompilePreviewBrowserCapability(t *testing.T) {
	t.Parallel()
	ts, _ := newTestServer(t, nil)
	resp, body := do(t, ts, http.MethodPost, "/api/daemon/web-session", nil, nil)
	require.Equal(t, http.StatusCreated, resp.StatusCode, body)
	var session struct {
		Token string `json:"token"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &session))
	headers := map[string]string{api.WebSessionHeader: session.Token}
	resp, body = rawJSONRequest(t, ts.URL, http.MethodPost, queryParsePath, headers, `{"text":"alpha"}`)
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	resp, body = rawJSONRequest(t, ts.URL, http.MethodPost, queryParsePath+"?unrecognized=1", headers, `{}`)
	require.Equal(t, http.StatusForbidden, resp.StatusCode, body)
}

func TestQueryHighlightPreviewReturnsOnlyCompilerDerivedPositiveTextTerms(t *testing.T) {
	t.Parallel()
	ts, _ := newTestServer(t, nil)
	saved, _ := createSavedQuery(t, ts.URL, "Choice",
		`{"syntax":"advanced","text":"nested OR NOT excluded OR name:caption"}`)
	resp, body := rawJSONRequest(t, ts.URL, http.MethodPost, queryHighlightsPath,
		map[string]string{"X-Api-Key": testAPIKey},
		`{"syntax":"advanced","text":"alpha AND NOT hidden AND extension:pdf AND saved:Choice"}`)
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	var preview struct {
		QueryFingerprint string `json:"query_fingerprint"`
		Dependencies     []struct {
			Kind     string `json:"kind"`
			ID       string `json:"id"`
			Revision int64  `json:"revision"`
		} `json:"dependencies"`
		Terms []string `json:"terms"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &preview))
	require.True(t, strings.HasPrefix(preview.QueryFingerprint, "sha256:"))
	require.Equal(t, []string{"alpha", "nested"}, preview.Terms)
	require.Len(t, preview.Dependencies, 1)
	require.Equal(t, saved.ID, preview.Dependencies[0].ID)
	require.Equal(t, int64(1), preview.Dependencies[0].Revision)
	require.Equal(t, "saved", preview.Dependencies[0].Kind)
	require.NotContains(t, body, "hidden")
	require.NotContains(t, body, "caption")
}

func TestQueryHighlightPreviewIsAvailableToBoundedBrowserSessions(t *testing.T) {
	t.Parallel()
	ts, _ := newTestServer(t, nil)
	resp, body := do(t, ts, http.MethodPost, "/api/daemon/web-session", nil, nil)
	require.Equal(t, http.StatusCreated, resp.StatusCode, body)
	var session struct {
		Token string `json:"token"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &session))

	headers := map[string]string{api.WebSessionHeader: session.Token}
	resp, body = rawJSONRequest(t, ts.URL, http.MethodPost, queryHighlightsPath,
		headers, `{"text":"alpha beta"}`)
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	resp, body = rawJSONRequest(t, ts.URL, http.MethodPost,
		queryHighlightsPath+"?unrecognized=1", headers, `{}`)
	require.Equal(t, http.StatusForbidden, resp.StatusCode, body)
}

func TestSearchHighlightsUseTheNaturalSearchAnalyzer(t *testing.T) {
	t.Parallel()
	ts, _ := newTestServer(t, nil)
	resp, body := do(t, ts, http.MethodPost, "/api/daemon/web-session", nil, nil)
	require.Equal(t, http.StatusCreated, resp.StatusCode, body)
	var session struct {
		Token string `json:"token"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &session))
	headers := map[string]string{api.WebSessionHeader: session.Token}

	many := make([]string, 70)
	for i := range many {
		many[i] = fmt.Sprintf("word%02d", i)
	}
	for _, tc := range []struct {
		name, query string
		terms       []string
	}{
		{"quoted phrase", `"tax return"`, []string{"tax return"}},
		{"words and phrase", `"tax return" absent`, []string{"absent", "tax return"}},
		{"unbalanced quote", `"the invoices`, []string{"the", "invoices"}},
		{"unbalanced opening smart quote", `“the invoices`, []string{"the", "invoices"}},
		{"unbalanced closing smart quote", `the” invoices`, []string{"the", "invoices"}},
		{"unbalanced low smart quote", `„the invoices`, []string{"the", "invoices"}},
		{"guillemets beside an unbalanced quote", `«the» "invoices`, []string{"the", "invoices"}},
		{"balanced smart quote", `“tax return” absent`, []string{"absent", "tax return"}},
		{"balanced low smart quote", `„tax return”`, []string{"tax return"}},
		// Equal only once the phrase quotes are trimmed, so the route's dedupe decides.
		{"repeated term", `"tax" tax`, []string{"tax"}},
		{"blank", "  ", []string{}},
		{"term count bound", strings.Join(many, " "), many[:64]},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp, body := rawJSONRequest(t, ts.URL, http.MethodGet,
				"/api/v1/search/highlights?q="+url.QueryEscape(tc.query), headers, "")
			require.Equal(t, http.StatusOK, resp.StatusCode, body)
			var got struct {
				Terms []string `json:"terms"`
			}
			require.NoError(t, json.Unmarshal([]byte(body), &got))
			require.Equal(t, tc.terms, got.Terms)
		})
	}
}
