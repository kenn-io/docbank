package api

import (
	"bytes"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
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
	return NewMissLogService(t.Context(), root, cfg, nil)
}

func TestMissLogRecordingOptInAndPersistence(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	disabled := newTestMissLogService(t, root, false)
	disabled.Record(t.Context(), MissLogRequest{Query: "synthetic secret"})
	rows, _, err := disabled.List(t.Context(), 10, "")
	require.NoError(t, err)
	require.Empty(t, rows)

	svc := newTestMissLogService(t, root, true)
	svc.Record(t.Context(), MissLogRequest{Query: " \n\t"})
	svc.Record(t.Context(), MissLogRequest{Query: " \n\t", Filters: &MissLogFilters{}})
	svc.Record(t.Context(), MissLogRequest{Query: " \n\t", Filters: &MissLogFilters{Corpus: "photos", Syntax: "simple"}})
	svc.Record(t.Context(), MissLogRequest{RequestedMode: "lexical", ActualMode: "lexical", Filters: &MissLogFilters{TagID: "taxes"}})
	svc.Record(t.Context(), MissLogRequest{
		Query: "synthetic secret", RequestedMode: "hybrid", ActualMode: "lexical",
		Profile: "private", FenceFingerprint: "sha256:synthetic",
		Filters: &MissLogFilters{MIMEType: "application/pdf", Syntax: "advanced"},
	})

	reopened := newTestMissLogService(t, root, true)
	rows, _, err = reopened.List(t.Context(), 10, "")
	require.NoError(t, err)
	require.Len(t, rows, 2)
	var receipt MissLogReceipt
	for _, row := range rows {
		if row.Query == "synthetic secret" {
			receipt = row
		}
	}
	require.NotEmpty(t, receipt.ID)
	require.Equal(t, "hybrid", receipt.RequestedMode)
	require.Equal(t, "lexical", receipt.ActualMode)
	require.Equal(t, "private", receipt.Profile)
	require.Equal(t, "sha256:synthetic", receipt.FenceFingerprint)
	require.Equal(t, &MissLogFilters{MIMEType: "application/pdf", Syntax: "advanced"}, receipt.Filters)

	require.NoError(t, reopened.Delete(t.Context(), receipt.ID))
	rows, _, err = reopened.List(t.Context(), 1, "")
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, &MissLogFilters{TagID: "taxes"}, rows[0].Filters)

	for _, filters := range []*MissLogFilters{
		{ModifiedSince: "2026-01-01T00:00:00.000000000Z"},
		{ModifiedBefore: "2026-02-01T00:00:00.000000000Z"},
		{PDFFilter: "pdf_encrypted:true"},
		{SourcePresent: true},
		{AsOf: "2026-01-15"},
		{Corpus: "photos", Syntax: "simple", ActiveFields: []string{"cameras"}, ScopeFingerprint: "sha256:synthetic"},
	} {
		require.NoError(t, reopened.Purge(t.Context()))
		reopened.Record(t.Context(), MissLogRequest{RequestedMode: "lexical", ActualMode: "lexical", Filters: filters})
		rows, _, err = reopened.List(t.Context(), 10, "")
		require.NoError(t, err)
		require.Len(t, rows, 1)
		require.Equal(t, filters, rows[0].Filters)
	}
}

func TestMissLogRetentionCursorAndLabelExemptionFromCountPrune(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		root := t.TempDir()
		cfg := config.Default().MissLog
		cfg.Enabled, cfg.MaxRecords = true, 2
		svc := NewMissLogService(t.Context(), root, cfg, nil)

		// Record and label the oldest miss; subsequent flood must not evict it.
		svc.Record(t.Context(), MissLogRequest{Query: "reviewed", RequestedMode: "lexical", ActualMode: "lexical"})
		rows, _, err := svc.List(t.Context(), 10, "")
		require.NoError(t, err)
		reviewedID := rows[0].ID
		_, err = svc.SetLabel(t.Context(), reviewedID, MissLogLabel{Verdict: MissLogVerdictNoneInVault})
		require.NoError(t, err)

		for _, query := range []string{"flood-1", "flood-2", "flood-3", "flood-4"} {
			time.Sleep(time.Second)
			svc.Record(t.Context(), MissLogRequest{Query: query, RequestedMode: "lexical", ActualMode: "lexical"})
		}

		// Reopening still preserves the labeled receipt and keeps MaxRecords unlabeled ones.
		reopened := NewMissLogService(t.Context(), root, cfg, nil)
		page, next, err := reopened.List(t.Context(), 2, "")
		require.NoError(t, err)
		require.Equal(t, []string{"flood-4", "flood-3"}, []string{page[0].Query, page[1].Query})
		require.NotEmpty(t, next)

		// Deleting an already-read receipt leaves the next cursor page intact.
		require.NoError(t, reopened.Delete(t.Context(), page[0].ID))
		page, next, err = reopened.List(t.Context(), 2, next)
		require.NoError(t, err)
		require.Len(t, page, 1)
		require.Equal(t, reviewedID, page[0].ID)
		require.Equal(t, &MissLogLabel{Verdict: MissLogVerdictNoneInVault}, page[0].Label)
		require.Empty(t, next)

		// Age retention still expires labeled receipts after RetentionDays.
		time.Sleep(91 * 24 * time.Hour)
		_, err = reopened.SetLabel(t.Context(), reviewedID, MissLogLabel{Verdict: MissLogVerdictNoneInVault})
		require.ErrorIs(t, err, os.ErrNotExist)
		rows, _, err = reopened.List(t.Context(), 10, "")
		require.NoError(t, err)
		require.Empty(t, rows)
		entries, err := os.ReadDir(filepath.Join(root, "miss-log"))
		require.NoError(t, err)
		require.Empty(t, entries)
	})
}

func TestMissLogCountPrunePreservesUnlabeledQuotaWithNewerLabel(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		root := t.TempDir()
		cfg := config.Default().MissLog
		cfg.Enabled, cfg.MaxRecords = true, 2
		svc := NewMissLogService(t.Context(), root, cfg, nil)

		svc.Record(t.Context(), MissLogRequest{Query: "A", RequestedMode: "lexical", ActualMode: "lexical"})
		time.Sleep(time.Second)
		svc.Record(t.Context(), MissLogRequest{Query: "B", RequestedMode: "lexical", ActualMode: "lexical"})
		rows, _, err := svc.List(t.Context(), 10, "")
		require.NoError(t, err)
		require.Equal(t, "B", rows[0].Query)
		_, err = svc.SetLabel(t.Context(), rows[0].ID, MissLogLabel{Verdict: MissLogVerdictNoneInVault})
		require.NoError(t, err)

		// Recording C leaves 2 unreviewed (A, C) plus labeled B: A must not be pruned.
		time.Sleep(time.Second)
		svc.Record(t.Context(), MissLogRequest{Query: "C", RequestedMode: "lexical", ActualMode: "lexical"})
		rows, _, err = svc.List(t.Context(), 10, "")
		require.NoError(t, err)
		require.Equal(t, []string{"C", "B", "A"}, []string{rows[0].Query, rows[1].Query, rows[2].Query})

		// Recording D pushes unreviewed count to 3: oldest unreviewed A is pruned, B stays.
		time.Sleep(time.Second)
		svc.Record(t.Context(), MissLogRequest{Query: "D", RequestedMode: "lexical", ActualMode: "lexical"})
		rows, _, err = svc.List(t.Context(), 10, "")
		require.NoError(t, err)
		require.Equal(t, []string{"D", "C", "B"}, []string{rows[0].Query, rows[1].Query, rows[2].Query})
	})
}

func TestMissLogIdleDaemonPrunesExpiredFilesWhenDisabled(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		root := t.TempDir()
		svc := newTestMissLogService(t, root, true)
		svc.Record(t.Context(), MissLogRequest{Query: "private expired query", RequestedMode: "lexical", ActualMode: "lexical"})
		dir := filepath.Join(root, "miss-log")
		entries, err := os.ReadDir(dir)
		require.NoError(t, err)
		require.Len(t, entries, 1)
		path := filepath.Join(dir, entries[0].Name())

		// Reopen with recording disabled and run the server's background pruner.
		cfg := config.Default()
		cfg.Server.APIKey = "synthetic-test-key"
		cfg.MissLog.Enabled = false
		srv := NewServer(Deps{
			Cfg:       cfg,
			VaultRoot: root,
			MissLog:   NewMissLogService(t.Context(), root, cfg.MissLog, nil),
		})
		defer srv.Close()

		// Advance past retention without recording, listing, or restarting.
		time.Sleep(90*24*time.Hour + missLogPruneInterval)
		synctest.Wait()
		require.NoFileExists(t, path)
	})
}

func TestMissLogSanitizesFailuresAndPurgesAllFiles(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	cfg := config.Default().MissLog
	cfg.Enabled = true
	svc := NewMissLogService(t.Context(), root, cfg, logger)

	query := "another private secret"
	writeErr := errors.New("write failed for query: " + query)
	svc.writeFile = func(string, []byte, ...atomicfile.Option) error { return writeErr }
	svc.Record(t.Context(), MissLogRequest{Query: query})
	require.NotContains(t, logs.String(), query)
	require.NotContains(t, logs.String(), writeErr.Error())
	require.Contains(t, logs.String(), "miss_log_write_failed")

	svc.writeFile = atomicfile.WriteFile
	svc.Record(t.Context(), MissLogRequest{Query: "indexed secret"})
	dir := filepath.Join(root, "miss-log")
	for _, name := range []string{".receipt.json.tmp-interrupted", "unindexed.json"} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte("synthetic query bytes"), 0o600))
	}
	require.NoError(t, svc.Purge(t.Context()))
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, entries)
	rows, _, err := svc.List(t.Context(), 10, "")
	require.NoError(t, err)
	require.Empty(t, rows)
}

func TestMissLogLabelValidationPermissionsAndConcurrency(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	svc := newTestMissLogService(t, root, true)
	svc.Record(t.Context(), MissLogRequest{Query: "synthetic miss", RequestedMode: "lexical", ActualMode: "lexical"})
	rows, _, err := svc.List(t.Context(), 1, "")
	require.NoError(t, err)

	for _, invalid := range []MissLogLabel{
		{Verdict: ""},
		{Verdict: "wrong"},
		{Verdict: MissLogVerdictMissing},
		{Verdict: MissLogVerdictMissing, Expected: &MissLogExpectedDocument{NodeID: 0, ContentVersionID: syntheticMissLogVersionID}},
		{Verdict: MissLogVerdictMissing, Expected: &MissLogExpectedDocument{NodeID: 42}},
		{Verdict: MissLogVerdictNoneInVault, Expected: &MissLogExpectedDocument{NodeID: 42, ContentVersionID: syntheticMissLogVersionID}},
	} {
		_, err := svc.SetLabel(t.Context(), rows[0].ID, invalid)
		require.ErrorIs(t, err, ErrInvalidMissLogLabel)
	}

	// Recording off still lets the operator label retained receipts with private permissions.
	disabled := newTestMissLogService(t, root, false)
	expected := &MissLogExpectedDocument{NodeID: 42, ContentVersionID: syntheticMissLogVersionID}
	labeled, err := disabled.SetLabel(t.Context(), rows[0].ID, MissLogLabel{Verdict: MissLogVerdictMissing, Expected: expected})
	require.NoError(t, err)
	require.Equal(t, rows[0].CreatedAt, labeled.CreatedAt)
	if runtime.GOOS != "windows" {
		info, err := os.Stat(filepath.Join(root, "miss-log", disabled.files[0]))
		require.NoError(t, err)
		require.Zero(t, info.Mode().Perm()&0o077)
	}

	// Concurrent label and delete/purge never recreate removed receipts.
	require.NoError(t, svc.Purge(t.Context()))
	dir := filepath.Join(root, "miss-log")
	for _, remove := range []func(id string) error{
		func(id string) error { return svc.Delete(t.Context(), id) },
		func(string) error { return svc.Purge(t.Context()) },
	} {
		for range 10 {
			svc.Record(t.Context(), MissLogRequest{Query: "synthetic miss"})
			rows, _, err := svc.List(t.Context(), 1, "")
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
}
