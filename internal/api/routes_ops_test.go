package api_test

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/pack"
	"go.kenn.io/kit/packstore"

	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/maintenance"
	"go.kenn.io/docbank/internal/store"
	docsqlite "go.kenn.io/docbank/sqlite"
)

func TestIngestEndpoint(t *testing.T) {
	t.Parallel()
	ts, _ := newTestServer(t, nil)
	src := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(src, "a.txt"), []byte("hello"), 0o600))

	resp, body := do(t, ts, http.MethodPost, "/api/v1/ingest", nil,
		map[string]any{"paths": []string{filepath.Join(src, "a.txt")}, "dest": "/inbox"})
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	var rep api.IngestReport
	require.NoError(t, json.Unmarshal([]byte(body), &rep))
	assert.Equal(t, 1, rep.Added)

	// Relative paths are rejected: the daemon's cwd is meaningless.
	resp, body = do(t, ts, http.MethodPost, "/api/v1/ingest", nil,
		map[string]any{"paths": []string{"relative/x.txt"}, "dest": "/inbox"})
	assert.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode)
	assert.Contains(t, body, `"code":"validation"`)

	// A missing source is a per-path failure, not a request failure.
	resp, body = do(t, ts, http.MethodPost, "/api/v1/ingest", nil,
		map[string]any{"paths": []string{filepath.Join(src, "gone.txt")}, "dest": "/inbox"})
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.NoError(t, json.Unmarshal([]byte(body), &rep))
	assert.Len(t, rep.Failed, 1)

	// A relative dest is rejected, not silently rooted at /.
	resp, body = do(t, ts, http.MethodPost, "/api/v1/ingest", nil,
		map[string]any{"paths": []string{filepath.Join(src, "a.txt")}, "dest": "inbox"})
	assert.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode)
	assert.Contains(t, body, `"code":"validation"`)

	// An explicit empty dest gets the same /inbox default as an absent one
	// (the schema default only covers absence) — never the vault root.
	require.NoError(t, os.WriteFile(filepath.Join(src, "b.txt"), []byte("empty dest"), 0o600))
	resp, body = do(t, ts, http.MethodPost, "/api/v1/ingest", nil,
		map[string]any{"paths": []string{filepath.Join(src, "b.txt")}, "dest": ""})
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	require.NoError(t, json.Unmarshal([]byte(body), &rep))
	assert.Equal(t, 1, rep.Added)
	resp, body = do(t, ts, http.MethodGet, "/api/v1/path?path=/inbox/b.txt", nil, nil)
	assert.Equal(t, http.StatusOK, resp.StatusCode, body)
}

func TestIngestProgressStreamEndsWithResult(t *testing.T) {
	t.Parallel()
	ts, _ := newTestServer(t, nil)
	src := filepath.Join(t.TempDir(), "progress.txt")
	content := []byte("stream this import")
	require.NoError(t, os.WriteFile(src, content, 0o600))

	resp, body := do(t, ts, http.MethodPost, "/api/v1/ingest/stream", nil,
		map[string]any{"paths": []string{src}, "dest": "/inbox"})
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	assert.Contains(t, resp.Header.Get("Content-Type"), "application/x-ndjson")

	lines := strings.Split(strings.TrimSpace(body), "\n")
	require.GreaterOrEqual(t, len(lines), 5)
	var events []api.IngestEvent
	for _, line := range lines {
		var event api.IngestEvent
		require.NoError(t, json.Unmarshal([]byte(line), &event), line)
		events = append(events, event)
	}
	for i, event := range events[:len(events)-1] {
		assert.Equal(t, "progress", event.Type, "event %d", i)
		require.NotNil(t, event.Progress)
	}
	terminal := events[len(events)-1]
	assert.Equal(t, "result", terminal.Type)
	require.NotNil(t, terminal.Report)
	assert.Equal(t, 1, terminal.Report.Added)
	assert.Nil(t, terminal.Progress)
	assert.Nil(t, terminal.Error)

	finalStages := map[string]api.IngestProgress{}
	for _, event := range events {
		if event.Progress != nil && event.Progress.Final {
			finalStages[event.Progress.Stage] = *event.Progress
		}
	}
	require.Contains(t, finalStages, "scan")
	require.Contains(t, finalStages, "ingest")
	assert.Equal(t, int64(1), finalStages["scan"].Total)
	assert.Equal(t, int64(len(content)), finalStages["scan"].BytesTotal)
	assert.Equal(t, int64(1), finalStages["ingest"].Done)
	assert.Equal(t, int64(len(content)), finalStages["ingest"].BytesDone)
}

func TestIngestPreflightIsReadOnlyAndSharesExclusions(t *testing.T) {
	t.Parallel()
	ts, _ := newTestServer(t, nil)
	src := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(src, "keep.jsonl"), []byte("{\"ok\":true}\n"), 0o600))
	require.NoError(t, os.MkdirAll(filepath.Join(src, ".git"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(src, ".git", "config"), []byte("ignored"), 0o600))

	request := map[string]any{"paths": []string{src}, "exclude": []string{".git"}}
	resp, body := do(t, ts, http.MethodPost, "/api/v1/ingest/preflight", nil, request)
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	var report api.IngestPreflightReport
	require.NoError(t, json.Unmarshal([]byte(body), &report))
	assert.Equal(t, int64(1), report.Files)
	assert.Equal(t, int64(1), report.Excluded)
	assert.Equal(t, int64(len("{\"ok\":true}\n")), report.LogicalBytes)
	assert.Equal(t, int64(1), report.PackEligible.Files)
	assert.Zero(t, report.Errors)
	require.Len(t, report.FileTypes, 1)
	assert.Equal(t, ".jsonl", report.FileTypes[0].Extension)

	resp, body = get(t, ts, "/api/v1/path?path=/inbox", nil)
	assert.Equal(t, http.StatusNotFound, resp.StatusCode, body)

	resp, body = do(t, ts, http.MethodPost, "/api/v1/ingest", nil,
		map[string]any{"paths": []string{src}, "dest": "/inbox", "exclude": []string{".git"}})
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	var ingested api.IngestReport
	require.NoError(t, json.Unmarshal([]byte(body), &ingested))
	assert.Equal(t, 1, ingested.Added)
	assert.Equal(t, 1, ingested.Excluded)

	resp, body = do(t, ts, http.MethodPost, "/api/v1/ingest/preflight", nil,
		map[string]any{"paths": []string{src}, "exclude": []string{"../outside"}})
	assert.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode, body)
	assert.Contains(t, body, `"code":"validation"`)
}

func TestIngestRoutesCarryIncludeAndExcludeSelection(t *testing.T) {
	t.Parallel()
	source := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(source, "keep.txt"), []byte("keep"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(source, "skip.txt"), []byte("skip"), 0o600))
	require.NoError(t, os.MkdirAll(filepath.Join(source, "nested"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(source, "nested", "note.md"), []byte("note"), 0o600))

	for _, route := range []string{
		"/api/v1/ingest/preflight", "/api/v1/ingest", "/api/v1/ingest/stream",
	} {
		t.Run(route, func(t *testing.T) {
			ts, s := newTestServer(t, nil)
			request := map[string]any{
				"paths": []string{source}, "include": []string{"*.txt"},
				"exclude": []string{"skip.txt"},
			}
			if route != "/api/v1/ingest/preflight" {
				request["dest"] = "/inbox"
			}
			resp, body := do(t, ts, http.MethodPost, route, nil, request)
			require.Equal(t, http.StatusOK, resp.StatusCode, body)
			if route == "/api/v1/ingest/preflight" {
				var report api.IngestPreflightReport
				require.NoError(t, json.Unmarshal([]byte(body), &report))
				assert.Equal(t, int64(1), report.Files)
				assert.Equal(t, int64(2), report.Excluded)
				_, err := s.NodeByPath(t.Context(), "/inbox")
				require.ErrorIs(t, err, corestore.ErrNotFound)
				return
			}
			if route == "/api/v1/ingest/stream" {
				lines := strings.Split(strings.TrimSpace(body), "\n")
				var event api.IngestEvent
				require.NoError(t, json.Unmarshal([]byte(lines[len(lines)-1]), &event))
				require.NotNil(t, event.Report)
				assert.Equal(t, 1, event.Report.Added)
				assert.Equal(t, 2, event.Report.Excluded)
				return
			}
			var report api.IngestReport
			require.NoError(t, json.Unmarshal([]byte(body), &report))
			assert.Equal(t, 1, report.Added)
			assert.Equal(t, 2, report.Excluded)
		})
	}
}

func TestIngestRejectsNonLoopback(t *testing.T) {
	t.Parallel()
	// httptest.NewRequest-style direct handler invocation with a non-loopback
	// RemoteAddr proves the middleware fence without real remote networking.
	// Deps are built directly (not via newTestServer) to mirror its internals:
	// a real store and blob dir under a temp directory.
	dir := t.TempDir()
	s, err := store.Open(t.Context(), filepath.Join(dir, "docbank.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	blobsDir := filepath.Join(dir, "blobs")
	require.NoError(t, os.MkdirAll(filepath.Join(blobsDir, "tmp"), 0o700))
	blobs, err := blob.New(store.NewPackCatalog(s), blobsDir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = blobs.Close() })

	cfg := config.Default()
	cfg.Server.APIKey = "test-key"
	srv := api.NewServer(api.Deps{Store: s, Blobs: blobs, VaultRoot: dir, Cfg: cfg})
	for _, path := range []string{"/api/v1/ingest", "/api/v1/ingest/stream", "/api/v1/ingest/preflight", "/api/v1/packages/preflights"} {
		t.Run(path, func(t *testing.T) {
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "http://localhost"+path, strings.NewReader(`{"paths":["/x"],"dest":"/inbox"}`))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Api-Key", "test-key")
			req.RemoteAddr = "192.0.2.1:4444"
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)
			assert.Equal(t, http.StatusForbidden, rec.Code)
			assert.Contains(t, rec.Body.String(), `"code":"loopback_only"`)
		})
	}
}

func TestIngestRoutesRejectInvalidJSONTextBeforeDecoding(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, nil)
	replacementName := "bad\ufffd.txt"
	replacementPath := filepath.Join(t.TempDir(), replacementName)
	require.NoError(t, os.WriteFile(replacementPath, []byte("must not be imported"), 0o600))
	validBody, err := json.Marshal(map[string]any{
		"paths": []string{replacementPath}, "dest": "/inbox",
	})
	require.NoError(t, err)
	tests := []struct {
		name string
		body []byte
	}{
		{name: "invalid UTF-8", body: bytes.Replace(validBody, []byte("\ufffd"), []byte{0xff}, 1)},
		{name: "lone high surrogate", body: bytes.Replace(validBody, []byte("\ufffd"), []byte(`\ud800`), 1)},
		{name: "lone low surrogate", body: bytes.Replace(validBody, []byte("\ufffd"), []byte(`\udc00`), 1)},
	}

	for _, tt := range tests {
		require.NotEqual(t, validBody, tt.body, "fixture must replace the path's U+FFFD bytes")
		t.Run(tt.name, func(t *testing.T) {
			for _, route := range []string{
				"/api/v1/ingest", "/api/v1/ingest/stream", "/api/v1/ingest/preflight",
			} {
				t.Run(route, func(t *testing.T) {
					req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodPost, ts.URL+route, bytes.NewReader(tt.body))
					require.NoError(t, reqErr)
					req.Header.Set("Content-Type", "application/json")
					resp, reqErr := ts.Client().Do(req)
					require.NoError(t, reqErr)
					body, readErr := io.ReadAll(resp.Body)
					require.NoError(t, readErr)
					require.NoError(t, resp.Body.Close())
					assert.Equal(t, http.StatusBadRequest, resp.StatusCode, string(body))
					assert.Contains(t, string(body), `"code":"validation"`)
					_, lookupErr := s.NodeByPath(t.Context(), "/inbox/"+replacementName)
					require.ErrorIs(t, lookupErr, corestore.ErrNotFound,
						"malformed text must not retarget the replacement-character source")
				})
			}
		})
	}
}

func TestIngestRoutesAcceptPairedSurrogatePath(t *testing.T) {
	t.Parallel()
	for _, route := range []string{
		"/api/v1/ingest", "/api/v1/ingest/stream", "/api/v1/ingest/preflight",
	} {
		t.Run(route, func(t *testing.T) {
			ts, s := newTestServer(t, nil)
			const sourceName = "valid-\U0001f600.txt"
			sourcePath := filepath.Join(t.TempDir(), sourceName)
			require.NoError(t, os.WriteFile(sourcePath, []byte("valid pair"), 0o600))
			request := map[string]any{"paths": []string{sourcePath}}
			if route != "/api/v1/ingest/preflight" {
				request["dest"] = "/inbox"
			}
			body, err := json.Marshal(request)
			require.NoError(t, err)
			body = bytes.Replace(body, []byte("\U0001f600"), []byte(`\ud83d\ude00`), 1)
			require.Contains(t, string(body), `\ud83d\ude00`)

			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, ts.URL+route, bytes.NewReader(body))
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/json")
			resp, err := ts.Client().Do(req)
			require.NoError(t, err)
			responseBody, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			require.NoError(t, resp.Body.Close())
			require.Equal(t, http.StatusOK, resp.StatusCode, string(responseBody))

			if route == "/api/v1/ingest/preflight" {
				var report api.IngestPreflightReport
				require.NoError(t, json.Unmarshal(responseBody, &report))
				assert.Equal(t, int64(1), report.Files)
				_, err = s.NodeByPath(t.Context(), "/inbox/"+sourceName)
				require.ErrorIs(t, err, corestore.ErrNotFound)
				return
			}
			if route == "/api/v1/ingest/stream" {
				lines := strings.Split(strings.TrimSpace(string(responseBody)), "\n")
				var terminal api.IngestEvent
				require.NoError(t, json.Unmarshal([]byte(lines[len(lines)-1]), &terminal))
				require.NotNil(t, terminal.Report)
				assert.Equal(t, 1, terminal.Report.Added)
			} else {
				var report api.IngestReport
				require.NoError(t, json.Unmarshal(responseBody, &report))
				assert.Equal(t, 1, report.Added)
			}
			_, err = s.NodeByPath(t.Context(), "/inbox/"+sourceName)
			require.NoError(t, err)
		})
	}
}

func TestTrashListAndEmpty(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, nil)
	f := createFileWithContent(t, ts, s, "/old.txt", "x")
	_, etag := etagOf(t, ts, f.ID)
	resp, _ := do(t, ts, http.MethodPost, fmt.Sprintf("/api/v1/nodes/%d/trash", f.ID),
		map[string]string{"If-Match": etag}, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)

	resp, body := get(t, ts, "/api/v1/trash", nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var trash api.TrashPage
	require.NoError(t, json.Unmarshal([]byte(body), &trash))
	require.Len(t, trash.Items, 1)
	assert.Equal(t, "old.txt", trash.Items[0].Name)
	assert.Equal(t, 1, trash.Total)
	assert.Zero(t, trash.Limit)
	assert.Zero(t, trash.Offset)

	resp, body = get(t, ts, "/api/v1/trash?limit=1&offset=0", nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.NoError(t, json.Unmarshal([]byte(body), &trash))
	assert.Equal(t, 1, trash.Total)
	assert.Equal(t, 1, trash.Limit)

	assert.Empty(t, trash.NextTrashedAt)
	for _, query := range []string{
		"?limit=1&offset=0&after_trashed_at=2026-01-01T00:00:00.000000000Z&after_id=1",
		"?limit=1&offset=&after_trashed_at=2026-01-01T00:00:00.000000000Z&after_id=1",
		"?limit=1&after_id=1",
		"?limit=1&after_trashed_at=2026-01-01T00:00:00.000000000Z",
		"?limit=1&after_trashed_at=&after_id=",
		"?limit=1&after_trashed_at=&after_id=0",
		"?limit=1&after_trashed_at=2026-01-01T00:00:00.000000000Z&after_id=0",
		"?limit=1&after_trashed_at=2026-01-01T00:00:00Z&after_id=1",
		"?limit=1&after_trashed_at=invalid&after_id=1",
		"?after_trashed_at=2026-01-01T00:00:00.000000000Z&after_id=1",
	} {
		resp, _ = get(t, ts, "/api/v1/trash"+query, nil)
		assert.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode, query)
	}

	// An empty age is not "no age": it must not select everything.
	resp, _ = do(t, ts, http.MethodPost, "/api/v1/trash/empty", nil,
		map[string]any{"older_than": "", "run": true})
	assert.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode)

	resp, body = do(t, ts, http.MethodPost, "/api/v1/trash/empty", nil,
		map[string]any{})
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var out api.TrashEmptyReport
	require.NoError(t, json.Unmarshal([]byte(body), &out))
	assert.Equal(t, int64(1), out.CandidateRoots)
	assert.Zero(t, out.Deleted)
	assert.False(t, out.Run)

	// Dry run leaves the node restorable; run performs the deletion.
	resp, body = get(t, ts, "/api/v1/trash", nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Contains(t, body, "old.txt")
	resp, body = do(t, ts, http.MethodPost, "/api/v1/trash/empty", nil,
		map[string]any{"run": true})
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.NoError(t, json.Unmarshal([]byte(body), &out))
	assert.Equal(t, int64(1), out.Deleted)
	assert.True(t, out.Run)

	// Bad age string → 422.
	resp, _ = do(t, ts, http.MethodPost, "/api/v1/trash/empty", nil,
		map[string]any{"older_than": "-3d"})
	assert.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode)
}

func TestTrashCursor(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, nil)
	for _, name := range []string{"one.txt", "two.txt", "three.txt"} {
		f := createFileWithContent(t, ts, s, "/"+name, "x")
		_, etag := etagOf(t, ts, f.ID)
		resp, _ := do(t, ts, http.MethodPost, fmt.Sprintf("/api/v1/nodes/%d/trash", f.ID), map[string]string{"If-Match": etag}, nil)
		require.Equal(t, http.StatusOK, resp.StatusCode)
	}
	resp, body := get(t, ts, "/api/v1/trash?limit=2", nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var first api.TrashPage
	require.NoError(t, json.Unmarshal([]byte(body), &first))
	require.Len(t, first.Items, 2)
	require.NotEmpty(t, first.NextTrashedAt)
	require.NotZero(t, first.NextID)
	query := url.Values{"limit": {"2"}, "after_trashed_at": {first.NextTrashedAt}, "after_id": {strconv.FormatInt(first.NextID, 10)}}
	resp, body = get(t, ts, "/api/v1/trash?"+query.Encode(), nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var last api.TrashPage
	require.NoError(t, json.Unmarshal([]byte(body), &last))
	require.Len(t, last.Items, 1)
	assert.Equal(t, "one.txt", last.Items[0].Name)
	assert.Empty(t, last.NextTrashedAt)
	assert.Zero(t, last.NextID)
}

func TestStorageStatusReportsLooseAndPackedUsage(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, nil)
	createFileWithContent(t, ts, s, "/packed.txt", "packed storage status")

	resp, body := get(t, ts, "/api/v1/storage", nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	var status api.StorageStatus
	require.NoError(t, json.Unmarshal([]byte(body), &status))
	assert.Equal(t, 1, status.LooseBlobs)
	assert.Equal(t, int64(len("packed storage status")), status.LooseBytes)
	assert.Zero(t, status.Packs)
	require.Len(t, status.Stores, 1)
	assert.Equal(t, "primary", status.Stores[0].Role)
	assert.Equal(t, "online", status.Stores[0].State)
	assert.Equal(t, int64(1), status.Stores[0].SoleAuthorityObjects)
	assert.Equal(t, int64(1), status.Stores[0].AffectedDocuments)
	assert.Zero(t, status.Stores[0].UnreadableObjects)

	packed, err := s.Blobs.Maintainer().Pack(t.Context(), packstore.PackOptions{})
	require.NoError(t, err)
	require.Equal(t, 1, packed.BlobsPacked)
	resp, body = get(t, ts, "/api/v1/storage", nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	require.NoError(t, json.Unmarshal([]byte(body), &status))
	assert.Zero(t, status.LooseBlobs)
	assert.Equal(t, 1, status.Packs)
	assert.Equal(t, int64(1), status.PackedBlobs)
	assert.Equal(t, int64(len("packed storage status")), status.PackedRawBytes)
	assert.Positive(t, status.PackedStoredBytes)
	assert.Equal(t, status.PackedStoredBytes, status.PackStoredBytes)
	assert.Zero(t, status.DeadPackedBytes)
}

// TestStorageReportsClassifyEndedContexts covers the three storage report
// routes. Each route's first step observes the ended context, so the step in
// the problem differs by route: /storage starts with the loose-blob walk, and
// the other two start with a catalog query.
func TestStorageReportsClassifyEndedContexts(t *testing.T) {
	t.Parallel()
	s, key := newTestAPIServer(t, nil)
	handler := s.Server.Handler()
	firstSteps := map[string]string{
		"/api/v1/info":           "reading vault summary",
		"/api/v1/storage":        "measuring physical storage",
		"/api/v1/storage/stores": "reading blob-store status",
	}
	// A caller deadline that already passed stands in for any shorter
	// deadline the caller set. It needs no wait on the clock.
	expired, cancelExpired := context.WithDeadline(t.Context(), time.Unix(1, 0))
	t.Cleanup(cancelExpired)
	canceled, cancel := context.WithCancel(t.Context())
	cancel()

	for path, step := range firstSteps {
		t.Run(path, func(t *testing.T) {
			response := serveLoopback(expired, handler, http.MethodGet, path,
				map[string]string{"X-Api-Key": key}, nil)
			problem := decodeStorageReportProblem(t, response)
			assert.Equal(t, http.StatusGatewayTimeout, problem.Status)
			assert.Equal(t, "storage_report_timeout", problem.Code)
			assert.Contains(t, problem.Detail, "timed out while "+step)

			response = serveLoopback(canceled, handler, http.MethodGet, path,
				map[string]string{"X-Api-Key": key}, nil)
			problem = decodeStorageReportProblem(t, response)
			assert.Equal(t, http.StatusRequestTimeout, problem.Status)
			assert.Equal(t, "storage_report_canceled", problem.Code)
			assert.Contains(t, problem.Detail, "canceled while "+step)
		})
	}

	t.Run("other failures keep their store mapping", func(t *testing.T) {
		s, key := newTestAPIServer(t, nil)
		require.NoError(t, os.RemoveAll(s.BlobsDir))
		response := serveLoopback(t.Context(), s.Server.Handler(), http.MethodGet,
			"/api/v1/storage", map[string]string{"X-Api-Key": key}, nil)
		problem := decodeStorageReportProblem(t, response)
		assert.Equal(t, http.StatusInternalServerError, problem.Status)
		assert.Equal(t, "internal", problem.Code)
		assert.Contains(t, problem.Detail, "reading blob dir")
	})
}

func decodeStorageReportProblem(t *testing.T, response *httptest.ResponseRecorder) api.Error {
	t.Helper()
	var problem api.Error
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &problem), response.Body.String())
	require.Equal(t, response.Code, problem.Status, response.Body.String())
	return problem
}

func TestInventoryReadsDuringPacking(t *testing.T) {
	t.Parallel()
	gate := api.NewOperationGate()
	ts, s := newTestServer(t, func(d *api.Deps) { d.Gate = gate })
	const documents = 32
	for i := range documents {
		createFileWithContent(t, ts, s,
			fmt.Sprintf("/record-%d.txt", i), fmt.Sprintf("synthetic record %d", i))
	}

	ctx, cancel := context.WithCancel(t.Context())
	inMaintenance := make(chan struct{})
	releaseMaintenance := make(chan struct{})
	done := make(chan struct{})
	var packErr error
	go func() {
		defer close(done)
		packErr = gate.MaintainContext(ctx, func() error {
			close(inMaintenance)
			_, err := maintenance.Pack(ctx, s.Store, s.Blobs, 0)
			select {
			case <-releaseMaintenance:
			case <-ctx.Done():
			}
			return err
		})
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})

	<-inMaintenance
	for _, path := range []string{"/api/v1/info", "/api/v1/storage"} {
		resp, body := get(t, ts, path, nil)
		assert.Equal(t, http.StatusOK, resp.StatusCode, "%s: %s", path, body)
	}
	close(releaseMaintenance)
	<-done
	require.NoError(t, packErr)
	stats, err := s.Blobs.Stats(t.Context())
	require.NoError(t, err)
	assert.EqualValues(t, documents, stats.PackedBlobs)
	assert.Zero(t, stats.LooseBlobs)
}

func TestVaultIdentityReportsSelectedVault(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, nil)
	resp, body := get(t, ts, "/api/v1/vault", nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	var identity api.VaultIdentity
	require.NoError(t, json.Unmarshal([]byte(body), &identity))
	assert.Equal(t, s.VaultID(), identity.VaultID)
}

func TestVaultInfoIdentifiesRootAndSummarizesContents(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, nil)
	docs, err := s.Mkdir(t.Context(), s.RootID(), "docs")
	require.NoError(t, err)
	content := "vault inventory"
	hash, size, err := s.Blobs.WriteContext(t.Context(), strings.NewReader(content))
	require.NoError(t, err)
	file, err := s.CreateFile(t.Context(), docs.ID, "record.txt", hash, size, "text/plain")
	require.NoError(t, err)
	_, _, err = s.Trash(t.Context(), file.ID, -1)
	require.NoError(t, err)

	resp, body := get(t, ts, "/api/v1/info", nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	var info api.VaultInfo
	require.NoError(t, json.Unmarshal([]byte(body), &info))
	assert.Equal(t, s.VaultID(), info.VaultID)
	assert.Equal(t, filepath.Dir(s.DBPath), info.VaultPath)
	assert.Zero(t, info.LiveFiles)
	assert.Equal(t, int64(1), info.LiveDirectories)
	assert.Equal(t, int64(1), info.TrashedNodes)
	assert.Equal(t, int64(1), info.ContentVersions)
	assert.Equal(t, int64(len(content)), info.LogicalVersionBytes)
	assert.Equal(t, int64(1), info.TrackedBlobs)
	assert.Equal(t, int64(len(content)), info.TrackedBlobBytes)
	assert.Equal(t, 1, info.Storage.LooseBlobs)
	assert.Equal(t, int64(len(content)), info.Storage.LooseBytes)
	require.Len(t, info.Storage.Stores, 1)
	assert.Equal(t, int64(1), info.Storage.Stores[0].SoleAuthorityObjects)
	assert.Zero(t, info.Storage.Stores[0].AffectedDocuments,
		"the sole blob belongs only to a trashed document")
}

func TestStoragePackHonorsBudgetAndConverges(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, nil)
	createFileWithContent(t, ts, s, "/one.txt", "one")
	createFileWithContent(t, ts, s, "/two.txt", "two")

	resp, body := do(t, ts, http.MethodPost, "/api/v1/storage/pack", nil,
		map[string]any{"max_bytes": 1})
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	var report api.StoragePackReport
	require.NoError(t, json.Unmarshal([]byte(body), &report))
	assert.Equal(t, 1, report.BlobsPacked)
	assert.Equal(t, 1, report.PacksSealed)
	assert.True(t, report.BudgetExhausted)
	assert.True(t, report.More)

	statusResp, statusBody := get(t, ts, "/api/v1/storage", nil)
	require.Equal(t, http.StatusOK, statusResp.StatusCode, statusBody)
	var status api.StorageStatus
	require.NoError(t, json.Unmarshal([]byte(statusBody), &status))
	assert.Equal(t, 1, status.LooseBlobs)
	assert.Equal(t, int64(1), status.PackedBlobs)

	resp, body = do(t, ts, http.MethodPost, "/api/v1/storage/pack", nil,
		map[string]any{"max_bytes": 0})
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	require.NoError(t, json.Unmarshal([]byte(body), &report))
	assert.Equal(t, 1, report.BlobsPacked)
	assert.False(t, report.BudgetExhausted)
	assert.False(t, report.More)

	statusResp, statusBody = get(t, ts, "/api/v1/storage", nil)
	require.Equal(t, http.StatusOK, statusResp.StatusCode, statusBody)
	require.NoError(t, json.Unmarshal([]byte(statusBody), &status))
	assert.Zero(t, status.LooseBlobs)
	assert.Equal(t, int64(2), status.PackedBlobs)

	resp, body = do(t, ts, http.MethodPost, "/api/v1/storage/pack", nil,
		map[string]any{"max_bytes": -1})
	assert.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode, body)
}

func TestStorageRepackReclaimsSparsePack(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, nil)
	files := []corestore.Node{
		createFileWithContent(t, ts, s, "/one.txt", "one"),
		createFileWithContent(t, ts, s, "/two.txt", "two"),
		createFileWithContent(t, ts, s, "/three.txt", "three"),
	}
	resp, body := do(t, ts, http.MethodPost, "/api/v1/storage/pack", nil,
		map[string]any{"max_bytes": 0})
	require.Equal(t, http.StatusOK, resp.StatusCode, body)

	for _, file := range files[:2] {
		_, etag := etagOf(t, ts, file.ID)
		resp, body = do(t, ts, http.MethodPost, fmt.Sprintf("/api/v1/nodes/%d/trash", file.ID),
			map[string]string{"If-Match": etag}, nil)
		require.Equal(t, http.StatusOK, resp.StatusCode, body)
	}
	resp, body = do(t, ts, http.MethodPost, "/api/v1/trash/empty", nil,
		map[string]any{"run": true})
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	resp, body = do(t, ts, http.MethodPost, "/api/v1/gc", nil, map[string]any{"run": true})
	require.Equal(t, http.StatusOK, resp.StatusCode, body)

	statusResp, statusBody := get(t, ts, "/api/v1/storage", nil)
	require.Equal(t, http.StatusOK, statusResp.StatusCode, statusBody)
	var before api.StorageStatus
	require.NoError(t, json.Unmarshal([]byte(statusBody), &before))
	assert.Positive(t, before.DeadPackedBytes)

	resp, body = do(t, ts, http.MethodPost, "/api/v1/storage/repack", nil,
		map[string]any{"min_age": "1ns", "min_dead_bytes": 1, "max_bytes": 0})
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	var report api.StorageRepackReport
	require.NoError(t, json.Unmarshal([]byte(body), &report))
	assert.Equal(t, 1, report.PacksSelected)
	assert.Equal(t, 1, report.PacksRewritten)
	assert.Equal(t, 1, report.PacksRemoved)
	assert.Equal(t, 1, report.BlobsRepacked)
	assert.Equal(t, int64(len("three")), report.BytesRepacked)

	statusResp, statusBody = get(t, ts, "/api/v1/storage", nil)
	require.Equal(t, http.StatusOK, statusResp.StatusCode, statusBody)
	require.NoError(t, json.Unmarshal([]byte(statusBody), &before))
	assert.Zero(t, before.DeadPackedBytes)
	assert.Equal(t, int64(1), before.PackedBlobs)

	resp, body = do(t, ts, http.MethodPost, "/api/v1/storage/repack", nil,
		map[string]any{"min_age": "-1h", "min_dead_bytes": 1})
	assert.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode, body)
	resp, body = do(t, ts, http.MethodPost, "/api/v1/storage/repack", nil,
		map[string]any{"min_age": "1ns", "min_dead_bytes": -1})
	assert.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode, body)
}

func TestStorageRepackContinuesFromEmptyMappingHighWater(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, func(deps *api.Deps) {
		deps.RepackPage = func(
			ctx context.Context, metadata *store.Store, blobs *blob.Store,
			opts maintenance.RepackOptions,
		) (maintenance.RepackReport, error) {
			opts.Budget.MaxObjects = 1
			return maintenance.Repack(ctx, metadata, blobs, opts)
		}
	})
	db, err := s.SQLiteDriver().Open(s.DBPath, docsqlite.OpenOptions{
		Access: docsqlite.ReadWriteExisting, TransactionMode: docsqlite.Immediate,
	})
	require.NoError(t, err)
	packID := pack.NewPackID()
	primary, err := s.PrimaryBlobStore(t.Context())
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `
		INSERT INTO blob_packs (store_id, pack_id, entry_count, stored_bytes, created_at)
		VALUES (?, ?, 2, 10, ?)`,
		primary.ID, packID, "2026-01-01T00:00:00.000000000Z")
	require.NoError(t, err)
	for i, hash := range []string{
		"",
		"ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff",
	} {
		_, err = db.ExecContext(t.Context(), `
			INSERT INTO blob_pack_entries
				(blob_hash, store_id, pack_id, pack_offset, stored_len, raw_len, flags, crc32c)
			VALUES (?, ?, ?, ?, 5, 1, 0, 0)`, hash, primary.ID, packID,
			pack.MinEntryOffset+int64(i)*32)
		require.NoError(t, err)
	}
	require.NoError(t, db.Close())

	resp, body := do(t, ts, http.MethodPost, "/api/v1/storage/repack", nil,
		map[string]any{"max_bytes": 0})
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	var report api.StorageRepackReport
	require.NoError(t, json.Unmarshal([]byte(body), &report))
	assert.Equal(t, int64(2), report.MappingsPruned)
}

func TestGCRevokesPackedBlobAuthority(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, nil)
	file := createFileWithContent(t, ts, s, "/packed.txt", "packed gc content")
	packed, err := s.Blobs.Maintainer().Pack(t.Context(), packstore.PackOptions{})
	require.NoError(t, err)
	require.Equal(t, 1, packed.BlobsPacked)

	_, etag := etagOf(t, ts, file.ID)
	resp, body := do(t, ts, http.MethodPost, fmt.Sprintf("/api/v1/nodes/%d/trash", file.ID),
		map[string]string{"If-Match": etag}, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	resp, body = do(t, ts, http.MethodPost, "/api/v1/trash/empty", nil,
		map[string]any{"run": true})
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	resp, body = do(t, ts, http.MethodPost, "/api/v1/gc", nil,
		map[string]any{"run": true})
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	var gcReport api.GCReport
	require.NoError(t, json.Unmarshal([]byte(body), &gcReport))
	assert.Zero(t, gcReport.ReclaimableBytes)
	assert.Equal(t, 1, gcReport.PendingPackedBlobs)
	assert.Positive(t, gcReport.PendingPackedBytes)
	assert.Zero(t, gcReport.ReclaimedFiles)
	assert.Equal(t, 1, gcReport.RemovedBlobs)

	_, err = s.Blobs.OpenContext(t.Context(), file.BlobHash)
	require.ErrorIs(t, err, os.ErrNotExist)
	entries, err := store.NewPackCatalog(s.Store).ListIndexed(t.Context())
	require.NoError(t, err)
	require.Len(t, entries, 1,
		"GC preserves dead pack accounting until reader-safe retirement")
	assert.Equal(t, file.BlobHash, entries[0].Hash.String())
	records, err := store.NewPackCatalog(s.Store).ListPackRecords(t.Context())
	require.NoError(t, err)
	require.Len(t, records, 1, "physical inventory remains until reader-safe retirement")
	resp, body = get(t, ts, "/api/v1/storage", nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	var status api.StorageStatus
	require.NoError(t, json.Unmarshal([]byte(body), &status))
	assert.Zero(t, status.PackedBlobs)
	assert.Positive(t, status.DeadPackedBytes)
	assert.Equal(t, status.PackStoredBytes, status.DeadPackedBytes)

	repacked, err := s.Blobs.Maintainer().Repack(t.Context(), packstore.RepackOptions{})
	require.NoError(t, err)
	assert.Equal(t, 1, repacked.PacksRemoved)
}

func TestGCReconcilesCrashRetainedLooseCopiesAfterPackedAuthorityRemoval(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, nil)
	content := strings.Repeat("packed content with two crash-retained loose representations\n", 128)
	file := createFileWithContent(t, ts, s, "/packed-duplicates.txt", content)
	packed, err := s.Blobs.Maintainer().Pack(t.Context(), packstore.PackOptions{})
	require.NoError(t, err)
	require.Equal(t, 1, packed.BlobsPacked)

	receipt, err := s.Blobs.RepairContextWithEncoding(
		t.Context(), file.BlobHash, int64(len(content)), strings.NewReader(content),
		packstore.LooseEncodingZstd,
	)
	require.NoError(t, err)
	rawPath := filepath.Join(s.BlobsDir, file.BlobHash[:2], file.BlobHash)
	zstdPath := rawPath + ".zst"
	require.NoError(t, os.WriteFile(rawPath, []byte(content), 0o600))
	require.FileExists(t, rawPath)
	require.FileExists(t, zstdPath)
	wantLooseBytes := int64(len(content)) + receipt.StoredSize

	_, etag := etagOf(t, ts, file.ID)
	resp, body := do(t, ts, http.MethodPost,
		fmt.Sprintf("/api/v1/nodes/%d/trash", file.ID),
		map[string]string{"If-Match": etag}, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	resp, body = do(t, ts, http.MethodPost, "/api/v1/trash/empty", nil,
		map[string]any{"run": true})
	require.Equal(t, http.StatusOK, resp.StatusCode, body)

	resp, body = do(t, ts, http.MethodPost, "/api/v1/gc", nil,
		map[string]any{"run": false})
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	var dry api.GCReport
	require.NoError(t, json.Unmarshal([]byte(body), &dry))
	assert.Equal(t, 1, dry.CandidateBlobs)
	assert.Equal(t, 2, dry.UntrackedFiles)
	assert.Equal(t, wantLooseBytes, dry.ReclaimableBytes)
	assert.Zero(t, dry.ReclaimedFiles)
	require.FileExists(t, rawPath)
	require.FileExists(t, zstdPath)

	resp, body = do(t, ts, http.MethodPost, "/api/v1/gc", nil,
		map[string]any{"run": true})
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	var report api.GCReport
	require.NoError(t, json.Unmarshal([]byte(body), &report))
	assert.Equal(t, 1, report.CandidateBlobs)
	assert.Equal(t, 2, report.UntrackedFiles)
	assert.Equal(t, wantLooseBytes, report.ReclaimableBytes)
	assert.Equal(t, 2, report.ReclaimedFiles)
	assert.Equal(t, 1, report.RemovedBlobs)
	assert.Equal(t, 1, report.Removed, "the logical blob is removed exactly once")
	assert.NoFileExists(t, rawPath)
	assert.NoFileExists(t, zstdPath)
}

// A GC page that only drains loose retirements left by an interrupted run
// must still hand back a resumable cursor, or the route reports a false
// "no progress" failure while candidates remain.
func TestGCRunResumesAfterLeftoverRetirementDrain(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, nil)
	first := createFileWithContent(t, ts, s, "/leftover.txt", "leftover retirement bytes")
	second := createFileWithContent(t, ts, s, "/candidate.txt", "still a gc candidate")
	for _, file := range []corestore.Node{first, second} {
		_, etag := etagOf(t, ts, file.ID)
		resp, body := do(t, ts, http.MethodPost,
			fmt.Sprintf("/api/v1/nodes/%d/trash", file.ID),
			map[string]string{"If-Match": etag}, nil)
		require.Equal(t, http.StatusOK, resp.StatusCode, body)
	}
	resp, body := do(t, ts, http.MethodPost, "/api/v1/trash/empty", nil,
		map[string]any{"run": true})
	require.Equal(t, http.StatusOK, resp.StatusCode, body)

	primary, err := s.PrimaryBlobStore(t.Context())
	require.NoError(t, err)
	require.NoError(t, s.DeleteBlobRowsWithGCRetirements(t.Context(), []string{first.BlobHash},
		[]store.GCLooseRetirement{{
			StoreID: primary.ID, Hash: packstore.Hash(first.BlobHash),
			Encoding: packstore.LooseEncodingRaw,
		}}, nil))

	resp, body = do(t, ts, http.MethodPost, "/api/v1/gc", nil, map[string]any{"run": true})
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	var report api.GCReport
	require.NoError(t, json.Unmarshal([]byte(body), &report))
	assert.Equal(t, 1, report.CandidateBlobs, "the remaining candidate is still collected")
	assert.Equal(t, 1, report.RemovedBlobs)
	assert.Equal(t, 2, report.ReclaimedFiles, "the leftover retirement and the candidate file")
	assert.NoFileExists(t, filepath.Join(s.BlobsDir, first.BlobHash[:2], first.BlobHash))
	assert.NoFileExists(t, filepath.Join(s.BlobsDir, second.BlobHash[:2], second.BlobHash))
}

func TestGCDryRunAndRun(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, nil)
	f := createFileWithContent(t, ts, s, "/g.txt", "gc-me")
	_, etag := etagOf(t, ts, f.ID)
	_, _ = do(t, ts, http.MethodPost, fmt.Sprintf("/api/v1/nodes/%d/trash", f.ID),
		map[string]string{"If-Match": etag}, nil)
	_, _ = do(t, ts, http.MethodPost, "/api/v1/trash/empty", nil, map[string]any{"run": true})

	resp, body := do(t, ts, http.MethodPost, "/api/v1/gc", nil, map[string]any{"run": false})
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var rep api.GCReport
	require.NoError(t, json.Unmarshal([]byte(body), &rep))
	assert.Equal(t, 1, rep.CandidateBlobs)
	assert.Equal(t, int64(len("gc-me")), rep.ReclaimableBytes)
	assert.Zero(t, rep.PendingPackedBytes)
	assert.False(t, rep.Run)

	resp, body = do(t, ts, http.MethodPost, "/api/v1/gc", nil, map[string]any{"run": true})
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.NoError(t, json.Unmarshal([]byte(body), &rep))
	assert.Equal(t, 1, rep.Removed)
	assert.Equal(t, 1, rep.RemovedBlobs)
	assert.Equal(t, 1, rep.ReclaimedFiles)
	assert.Equal(t, int64(len("gc-me")), rep.ReclaimableBytes)
}

// Extracted text names its document's bytes. Without this the bytes stay on disk
// and in every new backup after the document is permanently deleted.
func TestGCRemovesDeletedDocumentWithItsText(t *testing.T) {
	t.Parallel()
	for _, packed := range []bool{false, true} {
		t.Run(fmt.Sprintf("packed=%t", packed), func(t *testing.T) { checkGCRemovesDeletedDocument(t, packed) })
	}
}

func checkGCRemovesDeletedDocument(t *testing.T, packed bool) {
	t.Helper()
	t.Parallel()
	var cfg config.Config
	ts, s := newTestServer(t, func(d *api.Deps) { renditionTextConfig(d); cfg = d.Cfg })
	kept := publishRenditionTextFixture(t, s, cfg, createFileWithContent(t, ts, s, "/kept.pdf", "kept bytes"))
	deleted := publishRenditionTextSourceFixture(t, s, cfg,
		createFileWithContent(t, ts, s, "/deleted.pdf", "deleted bytes"), "text of the deleted document")
	staged, size, err := s.Blobs.WriteContext(t.Context(), strings.NewReader("staged by a running job"))
	require.NoError(t, err)
	require.NoError(t, s.RecordRenditionBlob(t.Context(), staged, size,
		corestore.BlobPhysical{Encoding: "raw", StoredBytes: size, Created: true}))

	packs := func() []packstore.PackRecord {
		t.Helper()
		records, err := store.NewPackCatalog(s.Store).ListPackRecords(t.Context())
		require.NoError(t, err)
		return records
	}
	if packed {
		_, err = s.Blobs.Maintainer().Pack(t.Context(), packstore.PackOptions{})
		require.NoError(t, err)
		require.Len(t, packs(), 1)
	}
	resp, body := rawJSONRequest(t, ts.URL, http.MethodPost, "/api/v1/workspace/queries", map[string]string{"X-Api-Key": testAPIKey},
		`{"query":{"syntax":"advanced","text":"deleted"},"page_size":50}`)
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	require.NotEmpty(t, s.LeasedLexicalGenerationRoots(), "the search holds the index with the text")
	_, etag := etagOf(t, ts, deleted.node.ID)
	resp, body = do(t, ts, http.MethodPost, fmt.Sprintf("/api/v1/nodes/%d/trash", deleted.node.ID),
		map[string]string{"If-Match": etag}, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	gc := func(run bool) api.GCReport {
		t.Helper()
		resp, body := do(t, ts, http.MethodPost, "/api/v1/gc", nil, map[string]any{"run": run})
		require.Equal(t, http.StatusOK, resp.StatusCode, body)
		var report api.GCReport
		require.NoError(t, json.Unmarshal([]byte(body), &report))
		return report
	}
	require.Zero(t, gc(true).UnattachedTexts, "a trashed document keeps its text")
	resp, body = do(t, ts, http.MethodPost, "/api/v1/trash/empty", nil, map[string]any{"run": true})
	require.Equal(t, http.StatusOK, resp.StatusCode, body)

	// A backup made now, before any garbage collection, must already leave out
	// the document and its text, even while an earlier search is still cached.
	markdown := func(f renditionTextFixture) string { return testHash(string(f.markdown)) }
	backedUp := func(hash string) bool {
		t.Helper()
		var found bool
		require.NoError(t, s.DB.QueryRowContext(t.Context(), corestore.BackupBlobAuthorityCTE()+
			`SELECT EXISTS(SELECT 1 FROM backup_authorized_blobs WHERE hash=$1)`, hash).Scan(&found))
		return found
	}
	require.False(t, backedUp(deleted.node.BlobHash))
	require.False(t, backedUp(markdown(deleted)))
	require.True(t, backedUp(kept.node.BlobHash))
	require.True(t, backedUp(markdown(kept)))

	preview := gc(false)
	require.Zero(t, preview.UnattachedTexts)
	exists, err := s.HasBlob(t.Context(), deleted.node.BlobHash)
	require.NoError(t, err)
	require.True(t, exists, "emptying the trash leaves the document's bytes to garbage collection")
	before := packs()
	removed := gc(true)
	require.Equal(t, packed, removed.PendingPackedBlobs > 0)
	require.Equal(t, removed.CandidateBlobs, preview.CandidateBlobs)
	require.Equal(t, removed.ReclaimableBytes, preview.ReclaimableBytes)
	require.Equal(t, removed.PendingPackedBlobs, preview.PendingPackedBlobs)
	require.Equal(t, removed.PendingPackedBytes, preview.PendingPackedBytes)
	require.Equal(t, before, packs(), "rewriting packs is left to storage repack")

	for _, blob := range []struct {
		name, hash string
		stays      bool
	}{
		{"deleted original", deleted.node.BlobHash, false}, {"deleted text", markdown(deleted), false},
		{"kept original", kept.node.BlobHash, true}, {"kept text", markdown(kept), true},
		{"staged bytes", staged, true},
	} {
		reader, err := s.Blobs.OpenContext(t.Context(), blob.hash)
		if !blob.stays {
			require.ErrorIs(t, err, os.ErrNotExist, blob.name)
			continue
		}
		require.NoError(t, err, blob.name)
		require.NoError(t, reader.Close())
	}
	require.Zero(t, gc(true).UnattachedTexts)
}

func TestGCEndpointAdvancesPastLiveOnlyRawPage(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, nil)
	target := createFileWithContent(t, ts, s, "/bounded-gc.txt", "bounded gc target")
	_, etag := etagOf(t, ts, target.ID)
	resp, body := do(t, ts, http.MethodPost,
		fmt.Sprintf("/api/v1/nodes/%d/trash", target.ID),
		map[string]string{"If-Match": etag}, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	resp, body = do(t, ts, http.MethodPost, "/api/v1/trash/empty", nil,
		map[string]any{"run": true})
	require.Equal(t, http.StatusOK, resp.StatusCode, body)

	for i := range maintenance.DefaultMaintenanceMaxObjects {
		_, err := s.CreateFile(t.Context(), s.RootID(), fmt.Sprintf("live-gc-%03d", i),
			fmt.Sprintf("!live-gc-%03d", i), 1, "application/octet-stream")
		require.NoError(t, err)
	}

	resp, body = do(t, ts, http.MethodPost, "/api/v1/gc", nil, map[string]any{"run": true})
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	var report api.GCReport
	require.NoError(t, json.Unmarshal([]byte(body), &report))
	assert.Equal(t, 1, report.CandidateBlobs)
	assert.Equal(t, 1, report.RemovedBlobs)
}

func TestGCEndpointRetainsFullPhysicalOrphanReconciliation(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, nil)
	hash, size, err := s.Blobs.WriteContext(t.Context(), strings.NewReader("untracked physical content"))
	require.NoError(t, err)
	path := filepath.Join(s.BlobsDir, hash[:2], hash)
	require.FileExists(t, path)

	resp, body := do(t, ts, http.MethodPost, "/api/v1/gc", nil, map[string]any{"run": false})
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	var report api.GCReport
	require.NoError(t, json.Unmarshal([]byte(body), &report))
	assert.Equal(t, 1, report.UntrackedFiles)
	assert.Equal(t, size, report.ReclaimableBytes)
	assert.Zero(t, report.ReclaimedFiles)
	require.FileExists(t, path)

	resp, body = do(t, ts, http.MethodPost, "/api/v1/gc", nil, map[string]any{"run": true})
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	require.NoError(t, json.Unmarshal([]byte(body), &report))
	assert.Equal(t, 1, report.UntrackedFiles)
	assert.Equal(t, 1, report.ReclaimedFiles)
	assert.Equal(t, 1, report.Removed)
	assert.NoFileExists(t, path)
}

func TestGCEndpointReclaimsPublishedRemoteOnlyRestoreFiles(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, nil)
	content := "remote-only restored content"
	file := createFileWithContent(t, ts, s, "/remote-only.txt", content)
	path := filepath.Join(s.BlobsDir, file.BlobHash[:2], file.BlobHash)
	require.FileExists(t, path)

	secondary, err := s.PrepareSecondaryBlobStore("archive", "filesystem", "archive")
	require.NoError(t, err)
	require.NoError(t, s.RegisterBlobStore(t.Context(), secondary))
	require.NoError(t, s.AddRestoredBlobLocation(
		t.Context(), file.BlobHash, packstore.ReadLocation{
			StoreID:    packstore.StoreID(secondary.ID),
			Generation: "30000000-0000-4000-8000-000000000003",
			Loose: &packstore.LooseLocation{
				Encoding:    packstore.LooseEncodingRaw,
				LogicalSize: file.Size, StoredSize: file.Size,
			},
		},
	))
	retired, err := s.RetireRestoredPrimary(t.Context(), file.BlobHash, false)
	require.NoError(t, err)
	require.True(t, retired)
	require.FileExists(t, path, "catalog retirement precedes physical cleanup")

	resp, body := do(t, ts, http.MethodPost, "/api/v1/gc", nil,
		map[string]any{"run": false})
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	var preview api.GCReport
	require.NoError(t, json.Unmarshal([]byte(body), &preview))
	assert.Equal(t, 1, preview.UntrackedFiles)
	assert.Equal(t, int64(len(content)), preview.ReclaimableBytes)
	require.FileExists(t, path)

	resp, body = do(t, ts, http.MethodPost, "/api/v1/gc", nil,
		map[string]any{"run": true})
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	var report api.GCReport
	require.NoError(t, json.Unmarshal([]byte(body), &report))
	assert.Equal(t, 1, report.UntrackedFiles)
	assert.Equal(t, 1, report.ReclaimedFiles)
	assert.NoFileExists(t, path)
	recorded, err := s.HasBlob(t.Context(), file.BlobHash)
	require.NoError(t, err)
	assert.True(t, recorded, "physical cleanup must preserve remote logical membership")
}

func TestVerifyEndpoint(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, nil)
	createFileWithContent(t, ts, s, "/ok.txt", "fine")
	resp, body := do(t, ts, http.MethodPost, "/api/v1/verify", nil, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var rep api.VerifyReport
	require.NoError(t, json.Unmarshal([]byte(body), &rep))
	assert.Equal(t, 1, rep.OK)
	assert.Empty(t, rep.Problems)
	assert.Empty(t, rep.MetadataProblems)
}

func TestVerifyEndpointContinuesPastMalformedHashAtPageBoundary(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, nil)
	db, err := s.SQLiteDriver().Open(s.DBPath, docsqlite.OpenOptions{
		Access: docsqlite.ReadWriteExisting, TransactionMode: docsqlite.Immediate,
	})
	require.NoError(t, err)
	for i := range maintenance.DefaultMaintenanceMaxObjects - 1 {
		_, err = db.ExecContext(t.Context(),
			`INSERT INTO blobs (hash, size, created_at) VALUES (?, 1, ?)`,
			fmt.Sprintf("%064x", i), "2026-07-21T00:00:00.000000000Z")
		require.NoError(t, err)
	}
	for _, hash := range []string{
		"1-malformed-page-boundary",
		"ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff",
	} {
		_, err = db.ExecContext(t.Context(),
			`INSERT INTO blobs (hash, size, created_at) VALUES (?, 1, ?)`,
			hash, "2026-07-21T00:00:00.000000000Z")
		require.NoError(t, err)
	}
	require.NoError(t, db.Close())

	resp, body := do(t, ts, http.MethodPost, "/api/v1/verify", nil, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	var report api.VerifyReport
	require.NoError(t, json.Unmarshal([]byte(body), &report))
	require.Len(t, report.MetadataProblems, 1)
	assert.Contains(t, report.MetadataProblems[0], "invalid blob hash")
	require.Len(t, report.Problems, maintenance.DefaultMaintenanceMaxObjects+1)
	assert.Equal(t, "ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff",
		report.Problems[len(report.Problems)-1].Hash)
}

func TestVerifyEndpointReportsMalformedBlobMetadata(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, nil)
	created := createFileWithContent(t, ts, s, "/malformed.txt", "still verifiable")

	db, err := s.SQLiteDriver().Open(s.DBPath, docsqlite.OpenOptions{
		Access: docsqlite.ReadWriteExisting, TransactionMode: docsqlite.Immediate,
	})
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `
		UPDATE content_versions SET recorded_at='not-a-timestamp' WHERE blob_hash=?`,
		created.BlobHash)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	resp, body := do(t, ts, http.MethodPost, "/api/v1/verify", nil, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	var rep api.VerifyReport
	require.NoError(t, json.Unmarshal([]byte(body), &rep))
	assert.Equal(t, 1, rep.OK)
	assert.Empty(t, rep.Problems)
	require.Len(t, rep.MetadataProblems, 1)
	assert.Contains(t, rep.MetadataProblems[0], "creation")
}

func TestVerifyEndpointReportsBlobInventoryFailureAlongsideMetadataFailure(t *testing.T) {
	t.Parallel()
	sentinel := errors.New("blob inventory unavailable")
	var calls int
	ts, s := newTestServer(t, func(deps *api.Deps) {
		deps.VerifyPage = func(
			_ context.Context, metadata *store.Store, blobs *blob.Store,
			opts maintenance.VerifyOptions,
		) (maintenance.VerifyReport, error) {
			calls++
			assert.NotNil(t, metadata)
			assert.NotNil(t, blobs)
			assert.Empty(t, opts.Budget.Cursor)
			return maintenance.VerifyReport{}, sentinel
		}
	})
	created := createFileWithContent(t, ts, s, "/malformed-and-faulted.txt", "content")
	db, err := s.SQLiteDriver().Open(s.DBPath, docsqlite.OpenOptions{
		Access: docsqlite.ReadWriteExisting, TransactionMode: docsqlite.Immediate,
	})
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `UPDATE blobs SET size='not-an-integer' WHERE hash=?`,
		created.BlobHash)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	resp, body := do(t, ts, http.MethodPost, "/api/v1/verify", nil, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	var report api.VerifyReport
	require.NoError(t, json.Unmarshal([]byte(body), &report))
	assert.Zero(t, report.OK)
	assert.Empty(t, report.Problems)
	assert.Equal(t, 1, calls)
	require.Len(t, report.MetadataProblems, 2,
		"the blob inventory failure must append to the earlier metadata report")
	assert.Contains(t, report.MetadataProblems[0], "size")
	assert.Contains(t, report.MetadataProblems[1], sentinel.Error())
}

func TestMaintenanceGateReportsBusyToMutations(t *testing.T) {
	t.Parallel()
	gate := api.NewOperationGate()
	maintenanceEntered := make(chan struct{})
	releaseMaintenance := make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-releaseMaintenance:
		default:
			close(releaseMaintenance)
		}
	})
	ts, s := newTestServer(t, func(d *api.Deps) {
		d.Gate = gate
		d.VerifyPage = func(
			context.Context, *store.Store, *blob.Store, maintenance.VerifyOptions,
		) (maintenance.VerifyReport, error) {
			close(maintenanceEntered)
			<-releaseMaintenance
			return maintenance.VerifyReport{}, nil
		}
	})
	created := createFileWithContent(t, ts, s, "/existing.txt", "old content")

	verifyDone := make(chan error, 1)
	go func() {
		resp, body, err := try(t, ts, http.MethodPost, "/api/v1/verify", nil, nil)
		if err == nil && resp.StatusCode != http.StatusOK {
			err = fmt.Errorf("verify: %d %s", resp.StatusCode, body)
		}
		verifyDone <- err
	}()
	<-maintenanceEntered

	resp, body := do(t, ts, http.MethodPost, "/api/v1/nodes", nil,
		map[string]any{"parent_id": s.RootID(), "name": "during-maintenance", "kind": "dir"})
	assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode, body)
	assert.Contains(t, body, `"code":"maintenance_busy"`)

	upload := []byte("new upload")
	resp, body = sendUpload(t, ts.URL, ts.Client(), s.RootID(), uploadRequest{
		name: "upload.txt", content: upload,
		expectedHash: uploadIdentity(upload), expectedSize: int64(len(upload)),
	})
	assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode, body)
	assert.Contains(t, body, `"code":"maintenance_busy"`)

	replacement := []byte("replacement")
	contentResp, contentBody := sendContentReplacement(t, ts.URL, ts.Client(),
		created.ID, created.Revision, replacement, uploadIdentity(replacement),
		int64(len(replacement)), "text/plain")
	assert.Equal(t, http.StatusServiceUnavailable, contentResp.StatusCode, string(contentBody))
	assert.Contains(t, string(contentBody), `"code":"maintenance_busy"`)

	close(releaseMaintenance)
	require.NoError(t, <-verifyDone)
	resp, body = do(t, ts, http.MethodPost, "/api/v1/nodes", nil,
		map[string]any{"parent_id": s.RootID(), "name": "after-maintenance", "kind": "dir"})
	assert.Equal(t, http.StatusCreated, resp.StatusCode, body)
}

func TestGCRemovesSourceHeldByEarlierRelease(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	ts, s := newTestServer(t, configureProcessingTestServiceWithProvider(t, newUncertainUploadProvider(t)))
	node := createFileWithContent(t, ts, s, "/source.txt", "lost upload")
	selector := api.ProcessingSelector{NodeID: node.ID, ContentVersionID: node.CurrentVersionID, Profile: "private"}
	plan := doJSON[api.ProcessingPlan](t, ts, http.MethodPost, "/api/v1/processing/plans", nil, api.ProcessingPlanRequest{Selector: selector}, http.StatusOK)
	request := api.StartProcessingRequest{Selector: selector, PlanFingerprint: plan.Fingerprint, Consent: true}
	resp, body := do(t, ts, http.MethodPost, "/api/v1/processing/jobs", nil, request)
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	require.Contains(t, body, "rendition_operator_required")

	// Earlier releases deleted the document but kept the job and its roots.
	db, err := s.SQLiteDriver().Open(s.DBPath, docsqlite.OpenOptions{Access: docsqlite.ReadWriteExisting})
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()
	_, err = db.ExecContext(ctx, `CREATE TRIGGER keep_job BEFORE DELETE ON rendition_jobs BEGIN SELECT RAISE(IGNORE); END;
		CREATE TRIGGER keep_roots BEFORE DELETE ON current_rendition_roots BEGIN SELECT RAISE(IGNORE); END`)
	require.NoError(t, err)
	_, _, err = s.Trash(ctx, node.ID, -1)
	require.NoError(t, err)
	_, err = s.TrashEmpty(ctx, 0, true)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `DROP TRIGGER keep_job; DROP TRIGGER keep_roots`)
	require.NoError(t, err)

	run := doJSON[api.GCReport](t, ts, http.MethodPost, "/api/v1/gc", nil, map[string]bool{"run": true}, http.StatusOK)
	require.Equal(t, 1, run.RemovedBlobs)
}
