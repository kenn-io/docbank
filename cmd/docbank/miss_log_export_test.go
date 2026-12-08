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
	"go.kenn.io/docbank/internal/misslog"
)

const (
	exportVersionOne = "0193a8f0-0000-7000-8000-000000000001"
	exportVersionTwo = "0193a8f0-0000-7000-8000-000000000002"
	exportQuestion   = "=synthetic, \"quoted\"\nquestion"
)

// exportFixture holds receipts newest first, as the daemon lists them: enough
// unlabeled ones to push the reviewed examples onto the second page.
func exportFixture() []misslog.Receipt {
	receipts := []misslog.Receipt{}
	for i := range 120 {
		receipts = append(receipts, misslog.Receipt{ID: fmt.Sprintf("unlabeled-%03d", i), Query: "synthetic unlabeled"})
	}
	pinned := func(node int64) *misslog.Label {
		return &misslog.Label{Verdict: misslog.VerdictMissing, Expected: &misslog.ExpectedDocument{NodeID: node, ContentVersionID: exportVersionOne}}
	}
	return append(receipts,
		misslog.Receipt{ID: "negative", Version: 2, Label: &misslog.Label{Verdict: misslog.VerdictNoneInVault},
			Query: exportQuestion, FenceFingerprint: "sha256:synthetic-fence", Filters: map[string]any{"under_path": "/synthetic/private"}},
		misslog.Receipt{ID: "positive", Version: 2, Label: pinned(7), Query: "synthetic positive",
			Filters: map[string]any{"tag_id": "synthetic-tag"}, Coverage: map[string]any{"state": "complete"}},
		misslog.Receipt{ID: "changed", Version: 2, Label: pinned(8), Query: "synthetic changed"},
		misslog.Receipt{ID: "gone", Version: 2, Label: pinned(9), Query: "synthetic gone"},
		misslog.Receipt{ID: "trashed", Version: 2, Label: pinned(10), Query: "synthetic trashed"},
		misslog.Receipt{ID: "unpinned", Version: 2, Label: &misslog.Label{Verdict: misslog.VerdictMissing}, Query: "synthetic unpinned"},
		misslog.Receipt{ID: "blank", Version: 2, Label: &misslog.Label{Verdict: misslog.VerdictNoneInVault}, Query: " ", Filters: map[string]any{"tag_id": "synthetic-tag"}},
	)
}

// serveExportFixture serves receipts in pages, continuing from a cursor as
// the daemon does. beforePage runs before each numbered page, can change the
// stored receipts, and fails the page by returning false.
func serveExportFixture(t *testing.T, receipts []misslog.Receipt, beforePage func(page int, receipts *[]misslog.Receipt) bool) {
	t.Helper()
	nodes := map[string]api.Node{
		"7":  {ID: 7, Kind: "file", CurrentVersionID: exportVersionOne, Path: "/synthetic/positive.txt"},
		"8":  {ID: 8, Kind: "file", CurrentVersionID: exportVersionTwo, Path: "/synthetic/changed.txt"},
		"10": {ID: 10, Kind: "file", CurrentVersionID: exportVersionOne, TrashedAt: "2026-01-01T00:00:00Z"},
	}
	cursors := map[string]string{} // Receipt ID to a cursor that sorts newest last.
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
			page := api.MissLogPage{Items: []misslog.Receipt{}, Limit: limit}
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
skipped unlabeled: 120
`

func TestMissLogExportEvalCSV(t *testing.T) {
	// Deleting a receipt the export already read hides no later receipt.
	serveExportFixture(t, exportFixture(), func(page int, receipts *[]misslog.Receipt) bool {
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

// requireExportPrivate checks that the file is owner-only and carries no
// filter payloads, paths, search context, or unexported receipts.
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
	serveExportFixture(t, exportFixture(), func(page int, _ *[]misslog.Receipt) bool { return page != 1 })
	out, err := runCLI(t, "miss-log", "export", "eval", target)
	require.Error(t, err, out)
	require.NotContains(t, out, "synthetic")
	entries, err := os.ReadDir(directory)
	require.NoError(t, err)
	require.Empty(t, entries, "a later-page failure publishes nothing and removes its stage")

	race := filepath.Join(directory, "raced.csv")
	serveExportFixture(t, exportFixture(), func(page int, _ *[]misslog.Receipt) bool {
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
