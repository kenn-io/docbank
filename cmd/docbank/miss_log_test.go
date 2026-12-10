package main

import (
	"bufio"
	"bytes"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/daemonconn"
)

const exportVersionOne = "0193a8f0-0000-7000-8000-000000000001"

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
	require.Equal(t, &api.MissLogLabel{Verdict: api.MissLogVerdictNoneInVault}, reread[0].Label)
	out, err = runCLI(t, "miss-log", "label", rows[0].ID, "--verdict", "missing")
	require.Error(t, err, out, "missing verdict requires --expected")
}

func TestMissLogExportJSONL(t *testing.T) {
	prev := missLogExportPageSize
	missLogExportPageSize = 2
	t.Cleanup(func() { missLogExportPageSize = prev })

	receipts := []api.MissLogReceipt{
		{ID: "unlabeled", Query: "synthetic unlabeled"},
		{ID: "blank", Label: &api.MissLogLabel{Verdict: api.MissLogVerdictNoneInVault}, Query: "  "},
		{ID: "negative", Label: &api.MissLogLabel{Verdict: api.MissLogVerdictNoneInVault}, Query: "synthetic negative"},
		{
			ID: "positive",
			Label: &api.MissLogLabel{
				Verdict:  api.MissLogVerdictMissing,
				Expected: &api.MissLogExpectedDocument{NodeID: 7, ContentVersionID: exportVersionOne},
			},
			Query: "synthetic positive",
		},
	}
	serve := func(failPage int, deleteOnPage1 bool) {
		items := append([]api.MissLogReceipt(nil), receipts...)
		cursors := map[string]string{}
		for i, r := range items {
			cursors[r.ID] = fmt.Sprintf("%06d", len(items)-i)
		}
		pages := 0
		setupFakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.Method != http.MethodGet || r.URL.Path != "/api/v1/miss-log" {
				t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
				http.NotFound(w, r)
				return
			}
			if pages == failPage {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"status":500,"code":"miss_log_unavailable","detail":"failed"}`))
				return
			}
			if deleteOnPage1 && pages == 1 {
				items = items[1:]
			}
			pages++
			limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
			before := r.URL.Query().Get("before")
			page := api.MissLogPage{Items: []api.MissLogReceipt{}, Limit: limit}
			for _, rec := range items {
				if len(page.Items) < limit && (before == "" || cursors[rec.ID] < before) {
					page.Items = append(page.Items, rec)
				}
			}
			if len(page.Items) == limit {
				page.NextBefore = cursors[page.Items[limit-1].ID]
			}
			assert.NoError(t, json.MarshalWrite(w, page))
		})
	}

	dir := t.TempDir()
	target := filepath.Join(dir, "reviewed.jsonl")
	serve(-1, true)
	out, err := runCLI(t, "miss-log", "export", target)
	require.NoError(t, err, out)
	require.Equal(t, "exported: 2\nskipped: 2\n", out)

	data, err := os.ReadFile(target)
	require.NoError(t, err)
	var lines []map[string]any
	scanner := bufio.NewScanner(bytes.NewReader(data))
	for scanner.Scan() {
		var line map[string]any
		require.NoError(t, json.Unmarshal(scanner.Bytes(), &line))
		lines = append(lines, line)
	}
	require.NoError(t, scanner.Err())
	require.Equal(t, []map[string]any{
		{"source_record_id": "negative", "question": "synthetic negative", "verdict": "none_in_vault"},
		{"source_record_id": "positive", "question": "synthetic positive", "verdict": "missing",
			"expected": map[string]any{"node_id": float64(7), "content_version_id": exportVersionOne}},
	}, lines)
	if runtime.GOOS != "windows" {
		info, err := os.Stat(target)
		require.NoError(t, err)
		require.Zero(t, info.Mode().Perm()&0o077)
	}

	// Refuses to overwrite an existing destination and leaves no partial file on page failure.
	out, err = runCLI(t, "miss-log", "export", target)
	require.Error(t, err, out)
	failedTarget := filepath.Join(dir, "failed.jsonl")
	serve(1, false)
	out, err = runCLI(t, "miss-log", "export", failedTarget)
	require.Error(t, err, out)
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 1, "failed export cleans up its stage")
}
