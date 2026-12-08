package misslog

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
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

const syntheticVersionID = "0193a8f0-0000-7000-8000-000000000001"

func newLabelService(t *testing.T, root string, enabled bool) *Service {
	t.Helper()
	cfg := config.Default().MissLog
	cfg.Enabled = enabled
	return New(t.Context(), root, "synthetic-vault", cfg, nil)
}

func receiptFields(t *testing.T, path string) map[string]jsontext.Value {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var fields map[string]jsontext.Value
	require.NoError(t, json.Unmarshal(data, &fields))
	return fields
}

func TestLabelRewritesVersionOneReceipt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		root := t.TempDir()
		svc := newLabelService(t, root, true)
		svc.Record(t.Context(), Request{Query: "older synthetic miss", RequestedMode: "lexical", ActualMode: "lexical"})
		time.Sleep(time.Second)
		svc.Record(t.Context(), Request{Query: "synthetic miss", RequestedMode: "hybrid", ActualMode: "lexical",
			Filters: map[string]any{"tag_id": "taxes", "size": 9007199254740993}, FenceFingerprint: "sha256:synthetic", DocumentCount: new(3)})
		path := filepath.Join(root, "miss-log", svc.files[1])
		before := receiptFields(t, path)
		require.JSONEq(t, "1", string(before["version"]))
		rows, err := svc.List(t.Context(), 10, 0)
		require.NoError(t, err)
		require.Nil(t, rows[0].Label)

		// Recording off still lets the operator review what was kept.
		svc = newLabelService(t, root, false)
		expected := &ExpectedDocument{NodeID: 42, ContentVersionID: syntheticVersionID}
		labeled, err := svc.SetLabel(t.Context(), rows[0].ID, Label{Verdict: VerdictMissing, Expected: expected})
		require.NoError(t, err)
		require.Equal(t, labeledReceiptVersion, labeled.Version)
		require.Equal(t, rows[0].CreatedAt, labeled.CreatedAt)

		after := receiptFields(t, path)
		require.JSONEq(t, "2", string(after["version"]))
		require.JSONEq(t, `{"verdict":"missing","expected":{"node_id":42,"content_version_id":"`+syntheticVersionID+`"}}`, string(after["label"]))
		delete(before, "version")
		delete(after, "version")
		delete(after, "label")
		require.Equal(t, before, after, "labeling rewrites only the version and label")
		if runtime.GOOS != "windows" {
			info, err := os.Stat(path)
			require.NoError(t, err)
			require.Zero(t, info.Mode().Perm()&0o077)
		}

		// A replacement label drops the earlier expectation.
		_, err = svc.SetLabel(t.Context(), rows[0].ID, Label{Verdict: VerdictMissing})
		require.NoError(t, err)
		reopened := newLabelService(t, root, false)
		relisted, err := reopened.List(t.Context(), 10, 0)
		require.NoError(t, err)
		require.Len(t, relisted, 2)
		require.Equal(t, rows[0].ID, relisted[0].ID, "labeling keeps listing order")
		require.Equal(t, rows[1].ID, relisted[1].ID)
		require.Equal(t, &Label{Verdict: VerdictMissing}, relisted[0].Label)
		require.Equal(t, rows[0].Filters, relisted[0].Filters)
		require.Nil(t, relisted[1].Label)
	})
}

func TestLabelRejectsInvalidCombinations(t *testing.T) {
	root := t.TempDir()
	svc := newLabelService(t, root, true)
	svc.Record(t.Context(), Request{Query: "synthetic miss"})
	rows, err := svc.List(t.Context(), 1, 0)
	require.NoError(t, err)
	path := filepath.Join(root, "miss-log", svc.files[0])
	original, err := os.ReadFile(path)
	require.NoError(t, err)
	for _, label := range []Label{
		{Verdict: "wrong"},
		{Verdict: ""},
		{Verdict: VerdictNoneInVault, Expected: &ExpectedDocument{NodeID: 42, ContentVersionID: syntheticVersionID}},
		{Verdict: VerdictMissing, Expected: &ExpectedDocument{NodeID: 0, ContentVersionID: syntheticVersionID}},
		{Verdict: VerdictMissing, Expected: &ExpectedDocument{NodeID: 42}},
	} {
		_, err := svc.SetLabel(t.Context(), rows[0].ID, label)
		require.ErrorIs(t, err, ErrInvalidLabel)
	}
	unchanged, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, original, unchanged)
}

func TestLabelLeavesNewerReceiptUntouched(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "miss-log")
	require.NoError(t, os.MkdirAll(dir, 0700))
	path := filepath.Join(dir, time.Now().UTC().Format(fileTimeLayout)+"-future.json")
	original := []byte(`{"version":3,"query":"synthetic secret","future":{"kept":true}}`)
	require.NoError(t, os.WriteFile(path, original, 0600))
	svc := newLabelService(t, root, false)
	_, err := svc.SetLabel(t.Context(), "future", Label{Verdict: VerdictNoneInVault})
	require.ErrorIs(t, err, ErrUnsupportedVersion)
	unchanged, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, original, unchanged)
}

func TestFailedLabelKeepsPriorReceipt(t *testing.T) {
	root := t.TempDir()
	svc := newLabelService(t, root, true)
	svc.Record(t.Context(), Request{Query: "synthetic miss"})
	rows, err := svc.List(t.Context(), 1, 0)
	require.NoError(t, err)
	_, err = svc.SetLabel(t.Context(), rows[0].ID, Label{Verdict: VerdictNoneInVault})
	require.NoError(t, err)
	path := filepath.Join(root, "miss-log", svc.files[0])
	prior, err := os.ReadFile(path)
	require.NoError(t, err)
	writeErr := errors.New("synthetic write failure")
	svc.writeFile = func(string, []byte, ...atomicfile.Option) error { return writeErr }
	_, err = svc.SetLabel(t.Context(), rows[0].ID, Label{Verdict: VerdictMissing})
	require.ErrorIs(t, err, writeErr)
	unchanged, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, prior, unchanged)
	rows, err = svc.List(t.Context(), 1, 0)
	require.NoError(t, err)
	require.Equal(t, &Label{Verdict: VerdictNoneInVault}, rows[0].Label)
}

func TestLabelNeverRecreatesReceipts(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "miss-log")
	svc := newLabelService(t, root, true)
	_, err := svc.SetLabel(t.Context(), "unknown", Label{Verdict: VerdictNoneInVault})
	require.ErrorIs(t, err, os.ErrNotExist)
	require.NoDirExists(t, dir)

	for _, remove := range []func(id string) error{
		func(id string) error { return svc.Delete(t.Context(), id) },
		func(string) error { return svc.Purge(t.Context()) },
	} {
		for range 20 {
			svc.Record(t.Context(), Request{Query: "synthetic miss"})
			rows, err := svc.List(t.Context(), 1, 0)
			require.NoError(t, err)
			var wg sync.WaitGroup
			wg.Go(func() {
				_, err := svc.SetLabel(t.Context(), rows[0].ID, Label{Verdict: VerdictNoneInVault})
				if err != nil {
					assert.ErrorIs(t, err, os.ErrNotExist)
				}
			})
			wg.Go(func() { assert.NoError(t, remove(rows[0].ID)) })
			wg.Wait()
			entries, err := os.ReadDir(dir)
			require.NoError(t, err)
			require.Empty(t, entries)
			_, err = svc.SetLabel(t.Context(), rows[0].ID, Label{Verdict: VerdictNoneInVault})
			require.ErrorIs(t, err, os.ErrNotExist)
		}
	}

	// A receipt removed outside the index stays gone.
	svc.Record(t.Context(), Request{Query: "synthetic miss"})
	rows, err := svc.List(t.Context(), 1, 0)
	require.NoError(t, err)
	require.NoError(t, os.Remove(filepath.Join(dir, svc.files[0])))
	_, err = svc.SetLabel(t.Context(), rows[0].ID, Label{Verdict: VerdictNoneInVault})
	require.ErrorIs(t, err, os.ErrNotExist)
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, entries)
}

func TestLabelDoesNotExtendRetention(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		root := t.TempDir()
		svc := newLabelService(t, root, true)
		svc.Record(t.Context(), Request{Query: "synthetic miss"})
		rows, err := svc.List(t.Context(), 1, 0)
		require.NoError(t, err)
		name := svc.files[0]
		// Label well after recording, so a label that restarted the
		// receipt's lifetime would keep it past the original expiry.
		time.Sleep(10 * 24 * time.Hour)
		_, err = svc.SetLabel(t.Context(), rows[0].ID, Label{Verdict: VerdictNoneInVault})
		require.NoError(t, err)
		require.Equal(t, []string{name}, svc.files)
		path := filepath.Join(root, "miss-log", name)
		labeled, err := os.ReadFile(path)
		require.NoError(t, err)
		relisted, err := svc.List(t.Context(), 1, 0)
		require.NoError(t, err)
		require.Equal(t, rows[0].CreatedAt, relisted[0].CreatedAt)

		// 91 days after recording, an idle daemon keeps the expired file
		// until its next prune, but neither lists nor labels it.
		time.Sleep(81 * 24 * time.Hour)
		_, err = svc.SetLabel(t.Context(), rows[0].ID, Label{Verdict: VerdictMissing})
		require.ErrorIs(t, err, os.ErrNotExist)
		unchanged, err := os.ReadFile(path)
		require.NoError(t, err)
		require.Equal(t, labeled, unchanged)
		rows, err = svc.List(t.Context(), 1, 0)
		require.NoError(t, err)
		require.Empty(t, rows)
		newLabelService(t, root, false)
		require.NoFileExists(t, path)
	})
}
