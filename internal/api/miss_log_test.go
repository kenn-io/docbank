package api

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/kit/atomicfile"
)

const syntheticMissLogVersionID = "0193a8f0-0000-7000-8000-000000000001"

func newTestMissLogService(t *testing.T, root string, enabled bool) *MissLogService {
	t.Helper()
	cfg := config.Default().MissLog
	cfg.Enabled = enabled
	return NewMissLogService(t.Context(), root, "synthetic-vault", cfg, nil)
}

func missLogReceiptFields(t *testing.T, path string) map[string]jsontext.Value {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var fields map[string]jsontext.Value
	require.NoError(t, json.Unmarshal(data, &fields))
	return fields
}

func TestMissLogRecordingOptInAndPersistence(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	disabled := newTestMissLogService(t, root, false)
	disabled.Record(t.Context(), MissLogRequest{Query: "synthetic secret"})
	rows, _, err := disabled.List(t.Context(), 10, 0, "")
	require.NoError(t, err)
	require.Empty(t, rows)

	svc := newTestMissLogService(t, root, true)
	svc.Record(t.Context(), MissLogRequest{Query: " \n\t"})
	svc.Record(t.Context(), MissLogRequest{RequestedMode: "lexical", ActualMode: "lexical", Filters: map[string]any{"tag_id": "taxes", "set_ids": []any{"synthetic-set"}}})
	svc.Record(t.Context(), MissLogRequest{
		Query: "synthetic secret", RequestedMode: "hybrid", ActualMode: "lexical",
		Filters:          map[string]any{"syntax": "literal", "filters": map[string]any{"tag_ids": []any{"synthetic-tag"}}},
		DocumentCount:    new(0),
		FenceFingerprint: "sha256:synthetic",
		Coverage:         map[string]any{"state": "complete"},
		Truncated:        true,
		Degradations:     []string{"reranking_degraded"},
		Reranking:        map[string]any{"outcome": "degraded"},
	})

	reopened := newTestMissLogService(t, root, true)
	rows, _, err = reopened.List(t.Context(), 10, 0, "")
	require.NoError(t, err)
	require.Len(t, rows, 2)
	var receipt MissLogReceipt
	for _, row := range rows {
		if row.Query == "synthetic secret" {
			receipt = row
		}
	}
	require.Equal(t, "synthetic-vault", receipt.VaultUID)
	require.Equal(t, missLogReceiptVersion, receipt.Version)
	require.NotEmpty(t, receipt.ID)
	require.Equal(t, "hybrid", receipt.RequestedMode)
	require.Equal(t, "lexical", receipt.ActualMode)
	require.Equal(t, map[string]any{"syntax": "literal", "filters": map[string]any{"tag_ids": []any{"synthetic-tag"}}}, receipt.Filters)
	require.Equal(t, new(0), receipt.DocumentCount)
	require.Equal(t, "sha256:synthetic", receipt.FenceFingerprint)
	require.True(t, receipt.Truncated)
	require.Equal(t, "complete", receipt.Coverage["state"])
	require.Equal(t, []string{"reranking_degraded"}, receipt.Degradations)
	require.Equal(t, "degraded", receipt.Reranking["outcome"])

	require.NoError(t, reopened.Delete(t.Context(), receipt.ID))
	rows, _, err = reopened.List(t.Context(), 1, 0, "")
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, map[string]any{"tag_id": "taxes", "set_ids": []any{"synthetic-set"}}, rows[0].Filters)
}

func TestMissLogAssetScopeFingerprintingAndEmptyScopes(t *testing.T) {
	t.Parallel()
	for _, nested := range []bool{false, true} {
		t.Run(map[bool]string{false: "flat", true: "nested"}[nested], func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			svc := newTestMissLogService(t, root, true)
			for _, ids := range [][]any{{"synthetic-b", "synthetic-a"}, {"synthetic-c", "synthetic-d"}, {"synthetic-a", "synthetic-b"}} {
				filters := map[string]any{"asset_ids": ids, "tag_id": "synthetic-tag"}
				wantFilters := map[string]any{"asset_ids": slices.Clone(ids), "tag_id": "synthetic-tag"}
				if nested {
					filters = map[string]any{"filters": filters}
					wantFilters = map[string]any{"filters": wantFilters}
				}
				svc.Record(t.Context(), MissLogRequest{Filters: filters})
				require.Equal(t, wantFilters, filters)
			}
			rows, _, err := newTestMissLogService(t, root, true).List(t.Context(), 10, 0, "")
			require.NoError(t, err)
			require.Len(t, rows, 3)
			scopes := make([]map[string]any, len(rows))
			for i, row := range rows {
				scopes[i] = row.Filters
				if nested {
					var ok bool
					scopes[i], ok = row.Filters["filters"].(map[string]any)
					require.True(t, ok)
				}
				require.NotContains(t, scopes[i], "asset_ids")
				require.InDelta(t, 2, scopes[i]["asset_count"], 0)
			}
			require.Equal(t, "sha256:f97ef24088afcccfd22da4774be2c496a25e2f81f41b762c64e1c7986e79101b", scopes[0]["asset_fingerprint"])
			require.Equal(t, scopes[0], scopes[2])
			require.NotEqual(t, scopes[0], scopes[1])
		})
	}

	for name, filters := range map[string]map[string]any{
		"empty list":     {"asset_ids": []any{}},
		"null list":      {"asset_ids": nil},
		"invalid list":   {"asset_ids": "synthetic-asset"},
		"nested empty":   {"filters": map[string]any{"asset_ids": []any{}}},
		"nested invalid": {"filters": map[string]any{"asset_ids": []any{42}}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			svc := newTestMissLogService(t, root, true)
			svc.Record(t.Context(), MissLogRequest{Query: " \n\t", Filters: filters})
			rows, _, err := newTestMissLogService(t, root, true).List(t.Context(), 10, 0, "")
			require.NoError(t, err)
			require.Empty(t, rows)
		})
	}
}

func TestMissLogRetentionBoundsCursorAndMissingFiles(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		root := t.TempDir()
		cfg := config.Default().MissLog
		cfg.Enabled, cfg.MaxRecords = true, 4
		svc := NewMissLogService(t.Context(), root, "synthetic-vault", cfg, nil)
		for _, query := range []string{"first", "second", "third", "fourth", "fifth"} {
			svc.Record(t.Context(), MissLogRequest{Query: query})
			time.Sleep(time.Second)
		}
		// Cursor pagination stays stable even when an already-read receipt is deleted.
		page, next, err := svc.List(t.Context(), 2, 0, "")
		require.NoError(t, err)
		require.Equal(t, []string{"fifth", "fourth"}, []string{page[0].Query, page[1].Query})
		require.NotEmpty(t, next)
		require.NoError(t, svc.Delete(t.Context(), page[0].ID))
		page, next, err = svc.List(t.Context(), 2, 0, next)
		require.NoError(t, err)
		require.Equal(t, []string{"third", "second"}, []string{page[0].Query, page[1].Query})
		page, next, err = svc.List(t.Context(), 2, 0, next)
		require.NoError(t, err)
		require.Empty(t, page)
		require.Empty(t, next)

		// Removing a file externally does not break List or Delete.
		require.NoError(t, os.Remove(filepath.Join(root, "miss-log", svc.files[0])))
		rows, _, err := svc.List(t.Context(), 10, 0, "")
		require.NoError(t, err)
		require.Len(t, rows, 2)

		// Disabled startup still removes staging files and enforces bounds and expiry.
		cfg.Enabled, cfg.MaxRecords = false, 1
		stagingPath := filepath.Join(root, "miss-log", ".receipt.json.tmp-interrupted")
		require.NoError(t, os.WriteFile(stagingPath, []byte("synthetic query bytes"), 0o600))
		disabled := NewMissLogService(t.Context(), root, "synthetic-vault", cfg, nil)
		require.NoFileExists(t, stagingPath)
		rows, _, err = disabled.List(t.Context(), 10, 0, "")
		require.NoError(t, err)
		require.Len(t, rows, 1)
		require.Equal(t, "fourth", rows[0].Query)

		time.Sleep(91 * 24 * time.Hour)
		rows, _, err = disabled.List(t.Context(), 10, 0, "")
		require.NoError(t, err)
		require.Empty(t, rows)
		NewMissLogService(t.Context(), root, "synthetic-vault", cfg, nil)
		entries, err := os.ReadDir(filepath.Join(root, "miss-log"))
		require.NoError(t, err)
		require.Empty(t, entries)
	})
}

func TestMissLogSanitizesFailuresAndPrunesCancelledPublish(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	cfg := config.Default().MissLog
	cfg.Enabled, cfg.MaxRecords = true, 1
	svc := NewMissLogService(t.Context(), root, "synthetic-vault", cfg, logger)

	query := "another private secret"
	writeErr := errors.New("write failed for query: " + query)
	svc.writeFile = func(string, []byte, ...atomicfile.Option) error { return writeErr }
	svc.Record(t.Context(), MissLogRequest{Query: query})
	require.NotContains(t, logs.String(), query)
	require.NotContains(t, logs.String(), writeErr.Error())
	require.Contains(t, logs.String(), "miss_log_write_failed")

	svc.writeFile = atomicfile.WriteFile
	svc.Record(t.Context(), MissLogRequest{Query: "first"})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	svc.writeFile = func(path string, data []byte, opts ...atomicfile.Option) error {
		if err := atomicfile.WriteFile(path, data, opts...); err != nil {
			return err
		}
		cancel()
		return errors.Join(atomicfile.ErrNotDurable, errors.New("directory sync failed"))
	}
	svc.Record(ctx, MissLogRequest{Query: "second"})
	entries, err := os.ReadDir(filepath.Join(root, "miss-log"))
	require.NoError(t, err)
	require.Len(t, entries, 1)
	rows, _, err := svc.List(t.Context(), 10, 0, "")
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, "second", rows[0].Query)
}

func TestMissLogPurgeRemovesUnindexedFiles(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	svc := newTestMissLogService(t, root, true)
	svc.Record(t.Context(), MissLogRequest{Query: "indexed secret"})
	dir := filepath.Join(root, "miss-log")
	for _, name := range []string{".receipt.json.tmp-interrupted", "unindexed.json"} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte("synthetic query bytes"), 0o600))
	}
	require.NoError(t, svc.Purge(t.Context()))
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, entries)
	rows, _, err := svc.List(t.Context(), 10, 0, "")
	require.NoError(t, err)
	require.Empty(t, rows)
}

func TestMissLogLabelRewritesInPlaceAndPreservesRetention(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		root := t.TempDir()
		svc := newTestMissLogService(t, root, true)
		svc.Record(t.Context(), MissLogRequest{Query: "older synthetic miss", RequestedMode: "lexical", ActualMode: "lexical"})
		time.Sleep(time.Second)
		svc.Record(t.Context(), MissLogRequest{
			Query: "synthetic miss", RequestedMode: "hybrid", ActualMode: "lexical",
			Filters: map[string]any{"tag_id": "taxes", "size": 9007199254740993}, FenceFingerprint: "sha256:synthetic", DocumentCount: new(3),
		})
		path := filepath.Join(root, "miss-log", svc.files[1])
		before := missLogReceiptFields(t, path)
		rows, _, err := svc.List(t.Context(), 10, 0, "")
		require.NoError(t, err)
		require.Nil(t, rows[0].Label)

		// Recording off still lets the operator review what was kept.
		time.Sleep(10 * 24 * time.Hour)
		svc = newTestMissLogService(t, root, false)
		expected := &MissLogExpectedDocument{NodeID: 42, ContentVersionID: syntheticMissLogVersionID}
		labeled, err := svc.SetLabel(t.Context(), rows[0].ID, MissLogLabel{Verdict: MissLogVerdictMissing, Expected: expected})
		require.NoError(t, err)
		require.Equal(t, missLogReceiptVersion, labeled.Version)
		require.Equal(t, rows[0].CreatedAt, labeled.CreatedAt)

		after := missLogReceiptFields(t, path)
		require.JSONEq(t, `{"verdict":"missing","expected":{"node_id":42,"content_version_id":"`+syntheticMissLogVersionID+`"}}`, string(after["label"]))
		delete(after, "label")
		require.Equal(t, before, after, "labeling rewrites only the label")
		if runtime.GOOS != "windows" {
			info, err := os.Stat(path)
			require.NoError(t, err)
			require.Zero(t, info.Mode().Perm()&0o077)
		}

		// A replacement label drops the earlier expectation and preserves order.
		_, err = svc.SetLabel(t.Context(), rows[0].ID, MissLogLabel{Verdict: MissLogVerdictMissing})
		require.NoError(t, err)
		relisted, _, err := newTestMissLogService(t, root, false).List(t.Context(), 10, 0, "")
		require.NoError(t, err)
		require.Len(t, relisted, 2)
		require.Equal(t, rows[0].ID, relisted[0].ID)
		require.Equal(t, &MissLogLabel{Verdict: MissLogVerdictMissing}, relisted[0].Label)
		require.Nil(t, relisted[1].Label)

		// Labeling does not extend retention past the original 90-day cutoff.
		time.Sleep(81 * 24 * time.Hour)
		_, err = svc.SetLabel(t.Context(), rows[0].ID, MissLogLabel{Verdict: MissLogVerdictNoneInVault})
		require.ErrorIs(t, err, os.ErrNotExist)
		rows, _, err = svc.List(t.Context(), 10, 0, "")
		require.NoError(t, err)
		require.Empty(t, rows)
	})
}

func TestMissLogLabelRejectsInvalidFutureAndDeletedReceipts(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	svc := newTestMissLogService(t, root, true)
	svc.Record(t.Context(), MissLogRequest{Query: "synthetic miss"})
	rows, _, err := svc.List(t.Context(), 1, 0, "")
	require.NoError(t, err)
	for _, label := range []MissLogLabel{
		{Verdict: "wrong"},
		{Verdict: ""},
		{Verdict: MissLogVerdictNoneInVault, Expected: &MissLogExpectedDocument{NodeID: 42, ContentVersionID: syntheticMissLogVersionID}},
		{Verdict: MissLogVerdictMissing, Expected: &MissLogExpectedDocument{NodeID: 0, ContentVersionID: syntheticMissLogVersionID}},
		{Verdict: MissLogVerdictMissing, Expected: &MissLogExpectedDocument{NodeID: 42}},
	} {
		_, err := svc.SetLabel(t.Context(), rows[0].ID, label)
		require.ErrorIs(t, err, ErrInvalidMissLogLabel)
	}

	// Failed atomic write preserves the prior receipt.
	writeErr := errors.New("synthetic write failure")
	svc.writeFile = func(string, []byte, ...atomicfile.Option) error { return writeErr }
	_, err = svc.SetLabel(t.Context(), rows[0].ID, MissLogLabel{Verdict: MissLogVerdictMissing})
	require.ErrorIs(t, err, writeErr)
	svc.writeFile = atomicfile.WriteFile

	// Concurrent label and delete/purge never recreate removed receipts.
	require.NoError(t, svc.Purge(t.Context()))
	dir := filepath.Join(root, "miss-log")
	for _, remove := range []func(id string) error{
		func(id string) error { return svc.Delete(t.Context(), id) },
		func(string) error { return svc.Purge(t.Context()) },
	} {
		for range 10 {
			svc.Record(t.Context(), MissLogRequest{Query: "synthetic miss"})
			rows, _, err := svc.List(t.Context(), 1, 0, "")
			require.NoError(t, err)
			var wg sync.WaitGroup
			wg.Go(func() {
				_, err := svc.SetLabel(t.Context(), rows[0].ID, MissLogLabel{Verdict: MissLogVerdictNoneInVault})
				if err != nil {
					assert.ErrorIs(t, err, os.ErrNotExist)
				}
			})
			wg.Go(func() { assert.NoError(t, remove(rows[0].ID)) })
			wg.Wait()
			entries, err := os.ReadDir(dir)
			require.NoError(t, err)
			require.Empty(t, entries)
		}
	}

	// Future format versions are refused by List and SetLabel, but can be deleted.
	futurePath := filepath.Join(dir, time.Now().UTC().Format(missLogFileTimeLayout)+"-future.json")
	original := []byte(`{"version":2,"query":"synthetic secret"}`)
	require.NoError(t, os.WriteFile(futurePath, original, 0o600))
	reopened := newTestMissLogService(t, root, false)
	_, _, err = reopened.List(t.Context(), 10, 0, "")
	require.ErrorIs(t, err, ErrUnsupportedMissLogVersion)
	_, err = reopened.SetLabel(t.Context(), "future", MissLogLabel{Verdict: MissLogVerdictNoneInVault})
	require.ErrorIs(t, err, ErrUnsupportedMissLogVersion)
	unchanged, err := os.ReadFile(futurePath)
	require.NoError(t, err)
	require.Equal(t, original, unchanged)
	require.NoError(t, reopened.Delete(t.Context(), "future"))
	require.NoFileExists(t, futurePath)
}

func TestMissLogEvalCSVEscapesFormulas(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	writer := csv.NewWriter(&out)
	inputs := []string{"=HYPERLINK(\"x\")", "+1", "-1", "@SUM(A1)", "\tsynthetic", "\rsynthetic", " =1", "\u00a0 +1", "\x01@x", "plain question", " plain", "a=b", ""}
	examples := make([]MissLogReviewedExample, 0, len(inputs))
	for _, text := range inputs {
		examples = append(examples, MissLogReviewedExample{SourceRecordID: "synthetic", Question: text, Verdict: MissLogVerdictNoneInVault, ScopeFingerprint: text})
	}
	require.NoError(t, WriteMissLogEvalCSV(writer, examples))
	rows, err := csv.NewReader(&out).ReadAll()
	require.NoError(t, err)
	want := []string{"'=HYPERLINK(\"x\")", "'+1", "'-1", "'@SUM(A1)", "'\tsynthetic", "'\rsynthetic", "' =1", "'\u00a0 +1", "'\x01@x", "plain question", " plain", "a=b", ""}
	require.Len(t, rows, len(want))
	for i, row := range rows {
		require.Equal(t, want[i], row[1])
		require.Equal(t, want[i], row[5])
	}
}
