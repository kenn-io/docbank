package main

import (
	"bufio"
	"bytes"
	"encoding/csv"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/daemonconn"
)

const (
	exportVersionOne = "0193a8f0-0000-7000-8000-000000000001"
	exportVersionTwo = "0193a8f0-0000-7000-8000-000000000002"
	exportQuestion   = "=synthetic, \"quoted\"\nquestion"
)

func TestMissLogLabelSurvivesRestart(t *testing.T) {
	home := t.TempDir()
	t.Setenv("DOCBANK_HOME", home)
	configure := func(enabled bool) {
		require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), fmt.Appendf(nil, "[miss_log]\nenabled = %t\n", enabled), 0o600))
	}
	list := func() []api.MissLogReceipt {
		out, err := runCLI(t, "miss-log", "list")
		require.NoError(t, err, out)
		var page api.MissLogPage
		require.NoError(t, json.Unmarshal([]byte(out), &page))
		return page.Items
	}

	configure(true)
	stop := startServe(t)
	out, err := runCLI(t, "search", "synthetic absent question", "--mode", "lexical", "--json")
	require.NoError(t, err, out)
	record := waitForDaemon(t, home)
	connection := daemonconn.New("http://"+record.Address, record.Metadata["api_key"])
	defer func() { _ = connection.Close() }()
	_, err = connection.Search(t.Context(), "synthetic bare api question", 20)
	require.NoError(t, err)
	rows := list()
	require.Len(t, rows, 1, "only the CLI's submitted empty search records a receipt")
	require.Nil(t, rows[0].Label)
	out, err = runCLI(t, "miss-log", "label", rows[0].ID, "--verdict", "none_in_vault")
	require.NoError(t, err, out)
	require.JSONEq(t, `{"verdict":"none_in_vault"}`, out)
	stop()

	// Recording off: the kept receipt and its label remain manageable.
	configure(false)
	stop = startServe(t)
	defer stop()
	_, err = runCLI(t, "search", "second synthetic absent question", "--mode", "lexical", "--json")
	require.NoError(t, err)
	reread := list()
	require.Len(t, reread, 1)
	require.Equal(t, rows[0].ID, reread[0].ID)
	require.Equal(t, rows[0].Query, reread[0].Query)
	require.Equal(t, &api.MissLogLabel{Verdict: api.MissLogVerdictNoneInVault}, reread[0].Label)
	out, err = runCLI(t, "miss-log", "label", rows[0].ID, "--verdict", "none_in_vault", "--expected", "1")
	require.Error(t, err, out)
	out, err = runCLI(t, "miss-log", "label", rows[0].ID, "--verdict", "missing")
	require.NoError(t, err, out)
	require.Equal(t, &api.MissLogLabel{Verdict: api.MissLogVerdictMissing}, list()[0].Label)
}

func withSmallMissLogExportPageSize(t *testing.T, size int) {
	t.Helper()
	prev := missLogExportPageSize
	missLogExportPageSize = size
	t.Cleanup(func() { missLogExportPageSize = prev })
}

func exportFixture() []api.MissLogReceipt {
	pinned := func(node int64) *api.MissLogLabel {
		return &api.MissLogLabel{Verdict: api.MissLogVerdictMissing, Expected: &api.MissLogExpectedDocument{NodeID: node, ContentVersionID: exportVersionOne}}
	}
	return []api.MissLogReceipt{
		{ID: "unlabeled-0", Version: 1, Query: "synthetic unlabeled"},
		{ID: "unlabeled-1", Version: 1, Query: "synthetic unlabeled"},
		{ID: "unlabeled-2", Version: 1, Query: "synthetic unlabeled"},
		{
			ID: "negative", Version: 1, Label: &api.MissLogLabel{Verdict: api.MissLogVerdictNoneInVault},
			Query: exportQuestion, FenceFingerprint: "sha256:synthetic-fence", Filters: map[string]any{"under_path": "/synthetic/private"},
		},
		{
			ID: "positive", Version: 1, Label: pinned(7),
			Query: "synthetic positive", Filters: map[string]any{"tag_id": "synthetic-tag"}, Coverage: map[string]any{"state": "complete"},
		},
		{ID: "changed", Version: 1, Label: pinned(8), Query: "synthetic changed"},
		{ID: "gone", Version: 1, Label: pinned(9), Query: "synthetic gone"},
		{ID: "trashed", Version: 1, Label: pinned(10), Query: "synthetic trashed"},
		{ID: "unpinned", Version: 1, Label: &api.MissLogLabel{Verdict: api.MissLogVerdictMissing}, Query: "synthetic unpinned"},
		{ID: "blank", Version: 1, Label: &api.MissLogLabel{Verdict: api.MissLogVerdictNoneInVault}, Query: " ", Filters: map[string]any{"tag_id": "synthetic-tag"}},
	}
}

func serveExportFixture(t *testing.T, receipts []api.MissLogReceipt, beforePage func(page int, receipts *[]api.MissLogReceipt) bool) {
	t.Helper()
	withSmallMissLogExportPageSize(t, 3)
	nodes := map[string]api.Node{
		"7":  {ID: 7, Kind: "file", CurrentVersionID: exportVersionOne, Path: "/synthetic/positive.txt"},
		"8":  {ID: 8, Kind: "file", CurrentVersionID: exportVersionTwo, Path: "/synthetic/changed.txt"},
		"10": {ID: 10, Kind: "file", CurrentVersionID: exportVersionOne, TrashedAt: "2026-01-01T00:00:00Z"},
	}
	cursors := map[string]string{}
	for i, receipt := range receipts {
		cursors[receipt.ID] = fmt.Sprintf("%06d", len(receipts)-i)
	}
	pages := 0
	setupFakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/miss-log":
			limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
			before := r.URL.Query().Get("before")
			if beforePage != nil && !beforePage(pages, &receipts) {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"status":500,"code":"miss_log_unavailable","detail":"miss log operation failed"}`))
				return
			}
			pages++
			page := api.MissLogPage{Items: []api.MissLogReceipt{}, Limit: limit}
			for _, receipt := range receipts {
				if len(page.Items) < limit && (before == "" || cursors[receipt.ID] < before) {
					page.Items = append(page.Items, receipt)
				}
			}
			if len(page.Items) == limit {
				page.NextBefore = cursors[page.Items[limit-1].ID]
			}
			assert.NoError(t, json.MarshalWrite(w, page))
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/nodes/"):
			node, ok := nodes[strings.TrimPrefix(r.URL.Path, "/api/v1/nodes/")]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"status":404,"code":"not_found","detail":"not found"}`))
				return
			}
			assert.NoError(t, json.MarshalWrite(w, node))
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	})
}

const exportSummary = `exported: 2
skipped empty_question: 1
skipped expected_changed: 1
skipped expected_unavailable: 2
skipped missing_expectation: 1
skipped unlabeled: 3
`

func TestMissLogExportEvalCSV(t *testing.T) {
	// Deleting a receipt the export already read hides no later receipt.
	serveExportFixture(t, exportFixture(), func(page int, receipts *[]api.MissLogReceipt) bool {
		if page == 1 {
			*receipts = (*receipts)[1:]
		}
		return true
	})
	target := filepath.Join(t.TempDir(), "reviewed.csv")
	out, err := runCLI(t, "miss-log", "export", "eval", target)
	require.NoError(t, err, out)
	require.Equal(t, exportSummary, out)
	data, err := os.ReadFile(target)
	require.NoError(t, err)
	rows, err := csv.NewReader(bytes.NewReader(data)).ReadAll()
	require.NoError(t, err)
	require.Equal(t, [][]string{
		{"source_record_id", "question", "verdict", "expected_node_id", "expected_content_version_id", "scope_fingerprint"},
		{"negative", "'" + exportQuestion, "none_in_vault", "", "", "sha256:synthetic-fence"},
		{"positive", "synthetic positive", "missing", "7", exportVersionOne, ""},
	}, rows)
	requireExportPrivate(t, target, data)
}

func TestMissLogExportCardsJSONL(t *testing.T) {
	serveExportFixture(t, exportFixture(), nil)
	target := filepath.Join(t.TempDir(), "intake.jsonl")
	out, err := runCLI(t, "miss-log", "export", "cards", target)
	require.NoError(t, err, out)
	require.Equal(t, exportSummary, out)
	data, err := os.ReadFile(target)
	require.NoError(t, err)
	lines := []map[string]any{}
	scanner := bufio.NewScanner(bytes.NewReader(data))
	for scanner.Scan() {
		var line map[string]any
		require.NoError(t, json.Unmarshal(scanner.Bytes(), &line))
		lines = append(lines, line)
	}
	require.NoError(t, scanner.Err())
	require.Equal(t, []map[string]any{
		{"source_record_id": "negative", "question": exportQuestion, "verdict": "none_in_vault"},
		{"source_record_id": "positive", "question": "synthetic positive", "verdict": "missing",
			"expected": map[string]any{"node_id": float64(7), "content_version_id": exportVersionOne}},
	}, lines)
	requireExportPrivate(t, target, data)
}

func requireExportPrivate(t *testing.T, target string, data []byte) {
	t.Helper()
	if runtime.GOOS != "windows" {
		info, err := os.Stat(target)
		require.NoError(t, err)
		require.Zero(t, info.Mode().Perm()&0o077)
	}
	for _, absent := range []string{"/synthetic", "synthetic-tag", "under_path", "complete", "synthetic unlabeled", "synthetic changed", "synthetic gone", "synthetic-key"} {
		require.NotContains(t, string(data), absent)
	}
	entries, err := os.ReadDir(filepath.Dir(target))
	require.NoError(t, err)
	require.Len(t, entries, 1, "only the published file remains")
}

func TestMissLogExportNeverLeavesPartialFiles(t *testing.T) {
	directory := t.TempDir()
	target := filepath.Join(directory, "reviewed.csv")
	existing := []byte("synthetic existing file")
	serveExportFixture(t, exportFixture(), func(page int, _ *[]api.MissLogReceipt) bool { return page != 1 })
	out, err := runCLI(t, "miss-log", "export", "eval", target)
	require.Error(t, err, out)
	require.NotContains(t, out, "synthetic")
	entries, err := os.ReadDir(directory)
	require.NoError(t, err)
	require.Empty(t, entries, "a later-page failure publishes nothing and removes its stage")

	race := filepath.Join(directory, "raced.csv")
	serveExportFixture(t, exportFixture(), func(page int, _ *[]api.MissLogReceipt) bool {
		if page == 1 {
			assert.NoError(t, os.WriteFile(race, existing, 0o600))
		}
		return true
	})
	out, err = runCLI(t, "miss-log", "export", "eval", race)
	require.Error(t, err, out)
	data, err := os.ReadFile(race)
	require.NoError(t, err)
	require.Equal(t, existing, data, "a destination created during export is never replaced")

	require.NoError(t, os.WriteFile(target, existing, 0o600))
	for _, format := range []string{"eval", "cards"} {
		out, err = runCLI(t, "miss-log", "export", format, target)
		require.Error(t, err, out)
		data, err := os.ReadFile(target)
		require.NoError(t, err)
		require.Equal(t, existing, data)
	}
	entries, err = os.ReadDir(directory)
	require.NoError(t, err)
	require.Len(t, entries, 2)
}
