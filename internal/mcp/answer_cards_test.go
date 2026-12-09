package mcp

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/answercard"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/daemonconn"
)

func makeMCPTestCard(t *testing.T, quote, answer, stateLine string) (answercard.Card, []byte) {
	t.Helper()
	d := strings.Repeat("a", 64)
	raw := fmt.Sprintf("---\ndocbank_answer_card: 1\nquestion: When does the policy renew?\ncitations:\n  - version: 1\n    vault_uid: %s\n    node_id: 42\n    content_version_id: %s\n    content_sha256: %s\n    rendition_attachment_id: %s\n    build_id: %s\n    rendition_sha256: %s\n    start: 0\n    end: %d\n    quote: %s\nstate: draft\n---\n%s\n",
		testVaultID, testVersionID, d, d, d, d, len([]rune(quote)), strconv.Quote(quote), answer)
	card, err := answercard.Parse([]byte(raw))
	require.NoError(t, err)
	if stateLine == "" {
		stateLine = "state: approved\napproved_hash: " + card.Hash()
	}
	return card, []byte(strings.Replace(raw, "state: draft", stateLine, 1))
}

func startMCPCardDaemon(t *testing.T, card answercard.Card, raw []byte, count int) *httptest.Server {
	t.Helper()
	hash := sha256.Sum256(raw)
	contentHash := hex.EncodeToString(hash[:])
	items := make([]api.DocumentSummary, count)
	for i := range count {
		p := fmt.Sprintf("/answer-cards/policy-%02d.md", i+1)
		items[i] = api.DocumentSummary{
			NodeID: int64(7 + i), ContentVersionID: fmt.Sprintf("33333333-3333-4333-8333-%012d", i+1),
			Path: p, Name: p[strings.LastIndex(p, "/")+1:], MediaType: "text/markdown",
			Size: int64(len(raw)), ModifiedAt: "2026-10-27T00:00:00Z",
		}
	}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/info":
			_ = json.NewEncoder(w).Encode(map[string]any{"vault_id": testVaultID})
		case "/api/v1/documents":
			_ = json.NewEncoder(w).Encode(api.DocumentPage{PathPrefix: "/answer-cards", Sort: "path", Direction: "asc", PageSize: 250, Items: items})
		case "/api/v1/nodes/42":
			_ = json.NewEncoder(w).Encode(api.Node{ID: 42, Kind: "file", Path: "/sources/policy.md", CurrentVersionID: testVersionID, BlobHash: strings.Repeat("a", 64)})
		case "/api/v1/text-citations/resolve":
			q := card.Citations[0].Quote
			sum := sha256.Sum256([]byte(q))
			_ = json.NewEncoder(w).Encode(document.ResolvedTextCitation{Citation: card.Citations[0].TextCitation(), Text: q, TextBytes: len(q), TextSHA256: hex.EncodeToString(sum[:])})
		default:
			if idStr, ok := strings.CutPrefix(r.URL.Path, "/api/v1/nodes/"); ok {
				if id, err := strconv.ParseInt(idStr, 10, 64); err == nil && id >= 7 && int(id-7) < len(items) {
					it := items[id-7]
					_ = json.NewEncoder(w).Encode(api.Node{ID: it.NodeID, Kind: "file", Path: it.Path, CurrentVersionID: it.ContentVersionID, BlobHash: contentHash, Size: it.Size})
					return
				}
			}
			if version, ok := strings.CutPrefix(r.URL.Path, "/api/v1/versions/"); ok && strings.HasSuffix(version, "/content") {
				w.Header().Set(api.ContentVersionHeader, strings.TrimSuffix(version, "/content"))
				w.Header().Set(api.BlobHashHeader, contentHash)
				w.Header().Set(api.BlobSizeHeader, strconv.Itoa(len(raw)))
				w.Header().Set("Trailer", "Content-Digest")
				_, _ = w.Write(raw)
				w.Header().Set("Content-Digest", "sha-256=:"+base64.StdEncoding.EncodeToString(hash[:])+":")
				return
			}
			t.Errorf("unexpected route %s", r.URL.Path)
			http.Error(w, "unexpected", http.StatusInternalServerError)
		}
	}))
	t.Cleanup(s.Close)
	return s
}

func TestMatchAnswerCardsDefaultReadTool(t *testing.T) {
	tool := catalogMap(toolCatalog(ServerOptions{}))["match_answer_cards"]
	require.NotNil(t, tool)
	require.True(t, tool.Annotations.ReadOnlyHint)
	assertSchemaContract(t, tool.InputSchema)
	assertSchemaContract(t, tool.OutputSchema)
	input := mustResolveSchema(tool.InputSchema)
	require.NoError(t, input.Validate(map[string]any{"question": "library hours"}))
	require.Error(t, input.Validate(map[string]any{"question": "library hours", "approve": true}))
	require.Error(t, input.Validate(map[string]any{"question": "library hours", "limit": 11}))

	flood, pages := false, 0
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/info" {
			_ = json.NewEncoder(w).Encode(map[string]any{"vault_id": testVaultID})
			return
		}
		assert.Equal(t, "/api/v1/documents", r.URL.Path)
		assert.Equal(t, "/answer-cards", r.URL.Query().Get("path_prefix"))
		if flood {
			pages++
			items := make([]api.DocumentSummary, 250)
			for i := range items {
				items[i] = api.DocumentSummary{NodeID: int64(i + 1), ContentVersionID: testVersionID, Path: "/answer-cards/file.pdf", Name: "file.pdf", MediaType: "application/pdf", ModifiedAt: "2026-10-27T00:00:00Z"}
			}
			_ = json.NewEncoder(w).Encode(api.DocumentPage{PathPrefix: "/answer-cards", Sort: "path", Direction: "asc", PageSize: 250, Items: items, NextCursor: strconv.Itoa(pages)})
			return
		}
		_ = json.NewEncoder(w).Encode(api.DocumentPage{PathPrefix: "/answer-cards", Sort: "path", Direction: "asc", PageSize: 250, Items: []api.DocumentSummary{}})
	}))
	defer s.Close()
	lease := newDaemonLeaseWith(func(context.Context) (*daemonconn.Connection, error) {
		return daemonconn.New(s.URL, "synthetic-key"), nil
	}, func(*daemonconn.Connection) error { return nil })

	result, err := executeReadTool(t.Context(), lease, nil, "match_answer_cards", mustResolveSchema(tool.OutputSchema), []byte(`{"question":"library hours"}`))
	require.NoError(t, err)
	encoded, err := json.Marshal(result.StructuredContent)
	require.NoError(t, err)
	require.Contains(t, string(encoded), `"status":"no_match"`)
	require.Contains(t, string(encoded), `"cacheScope":"private"`)

	flood = true
	result, err = executeReadTool(t.Context(), lease, nil, "match_answer_cards", mustResolveSchema(tool.OutputSchema), []byte(`{"question":"library hours"}`))
	require.Nil(t, result)
	require.ErrorIs(t, err, answercard.ErrCardLimit)
	failure, ok := domainToolError(err)
	require.True(t, ok)
	encoded, err = json.Marshal(failure.StructuredContent)
	require.NoError(t, err)
	require.Contains(t, string(encoded), `"code":"card_limit"`)

	// Blank questions and traversal roots must fail argument validation before
	// acquiring or calling the daemon.
	uncalledLease := newDaemonLeaseWith(func(context.Context) (*daemonconn.Connection, error) {
		t.Fatal("daemon should not be acquired for invalid arguments")
		return nil, errors.New("unexpected daemon acquisition")
	}, func(*daemonconn.Connection) error { return nil })
	for _, raw := range []string{
		`{"question":"   \t\n  "}`,
		`{"question":"policy renewal","root":"/a/../b"}`,
	} {
		res, err := executeReadTool(t.Context(), uncalledLease, nil, "match_answer_cards", mustResolveSchema(tool.OutputSchema), []byte(raw))
		require.Nil(t, res)
		rpcErr, ok := errors.AsType[*jsonrpc.Error](err)
		require.True(t, ok, "expected jsonrpc.Error for %s, got %T: %v", raw, err, err)
		require.Equal(t, int64(jsonrpc.CodeInvalidParams), rpcErr.Code)
	}
}

func TestMatchAnswerCardsPopulatedAndEnvelopeLimit(t *testing.T) {
	tool := catalogMap(toolCatalog(ServerOptions{}))["match_answer_cards"]
	outSchema := mustResolveSchema(tool.OutputSchema)
	for _, tc := range []struct {
		name, reason                        string
		wantMatches, wantStale, wantInvalid int
	}{
		{name: "approved", wantMatches: 1},
		{name: "stale", reason: "new_version", wantStale: 1},
		{name: "Unicode reason boundary", reason: strings.Repeat("界", 300), wantStale: 1},
		{name: "oversized reason", reason: strings.Repeat("界", 301), wantInvalid: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stateLine := ""
			if tc.reason != "" {
				stateLine = "state: stale\nstale:\n  reason: " + tc.reason + "\n  citation: 0"
			}
			card, raw := makeMCPTestCard(t, "test", "The policy renews annually.", stateLine)
			s := startMCPCardDaemon(t, card, raw, 1)
			lease := newDaemonLeaseWith(func(context.Context) (*daemonconn.Connection, error) {
				return daemonconn.New(s.URL, "synthetic-key"), nil
			}, func(*daemonconn.Connection) error { return nil })
			result, err := executeReadTool(t.Context(), lease, nil, "match_answer_cards", outSchema, []byte(`{"question":"When does the policy renew?"}`))
			require.NoError(t, err)
			encoded, err := json.Marshal(result.StructuredContent)
			require.NoError(t, err)
			var got answercard.MatchResult
			require.NoError(t, json.Unmarshal(encoded, &got))
			require.Len(t, got.Matches, tc.wantMatches)
			require.Len(t, got.StaleCards, tc.wantStale)
			require.Equal(t, tc.wantInvalid, got.Excluded.Invalid)
			if tc.wantMatches > 0 {
				require.Equal(t, "matched", got.Status)
				require.Equal(t, card.Citations, got.Matches[0].Citations)
			}
			if tc.wantStale > 0 {
				require.Equal(t, tc.reason, got.StaleCards[0].Reason)
			}
		})
	}

	t.Run("rejects oversized MCP envelope", func(t *testing.T) {
		card, raw := makeMCPTestCard(t, strings.Repeat(`"`, 16_000), strings.Repeat(`"`, 4_000), "")
		s := startMCPCardDaemon(t, card, raw, 10)
		matched, err := answercard.Match(t.Context(), daemonconn.New(s.URL, "synthetic-key"), "When does the policy renew?", "/answer-cards", 10)
		require.NoError(t, err)
		require.Len(t, matched.Matches, 10)
		lease := newDaemonLeaseWith(func(context.Context) (*daemonconn.Connection, error) {
			return daemonconn.New(s.URL, "synthetic-key"), nil
		}, func(*daemonconn.Connection) error { return nil })
		result, err := executeReadTool(t.Context(), lease, nil, "match_answer_cards", outSchema, []byte(`{"question":"When does the policy renew?","limit":10}`))
		require.Nil(t, result)
		require.ErrorIs(t, err, answercard.ErrCardLimit)
	})
}
