package querystore_test

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/pgtest"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/store/pgschema"
	"go.kenn.io/docbank/internal/storetest"
	"go.kenn.io/docbank/report"
)

func checkTermReportHistoryRetainsReusableRequestAcrossMetadataRoundTrip(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	ctx := t.Context()
	s := open(t)
	now := time.Date(2026, 9, 20, 15, 30, 0, 0, time.UTC)
	request := report.Request{Version: 1, AllDocuments: true, Timezone: "UTC", CoverageMode: "strict",
		Terms: []report.Term{{Number: 1, Expression: "alpha", Syntax: "simple",
			Dates: report.DateRange{Start: "2024-01-01", End: "2099-12-31"}}}}
	item := querystore.TermReportHistory{Request: request, Summary: report.Summary{
		ID: strings.Repeat("a", 48), State: report.StateComplete, ObservedAt: now, ExpiresAt: now.Add(30 * time.Minute),
		Terms: request.Terms, Counts: []report.Counts{{Hits: 2}},
	}}
	require.NoError(t, s.SaveTermReportHistory(ctx, item))
	page, err := s.ListTermReportHistory(ctx, 0, 50)
	require.NoError(t, err)
	require.Equal(t, 1, page.Total)
	require.Equal(t, item, page.Items[0])

	for index, name := range []string{"removed-alpha.txt", "live-alpha.txt"} {
		node := storetest.MustFile(t, s, s.RootID(), name, storetest.TestSHA256([]byte(name)), 10, "text/plain")
		receipt := item
		receipt.Request.AllDocuments = false
		receipt.Request.CoverageMode = "available_only"
		receipt.Request.SelectedDocuments = &report.SelectedDocuments{Documents: []report.Identity{{NodeID: node.ID, VersionID: node.CurrentVersionID, SHA256: node.BlobHash}}}
		receipt.Summary.ID = fmt.Sprintf("%048x", index+1)
		receipt.Summary.ObservedAt = now.Add(time.Duration(index+1) * time.Second)
		receipt.Summary.ExpiresAt = receipt.Summary.ObservedAt.Add(30 * time.Minute)
		require.NoError(t, s.SaveTermReportHistory(ctx, receipt))
		if index == 0 {
			storetest.MustTrash(t, s, node.ID, node.Revision)
			deleted, err := s.TrashEmpty(ctx, 0, true)
			require.NoError(t, err)
			require.Equal(t, int64(1), deleted.Deleted)
		}
	}
	page, err = s.ListTermReportHistory(ctx, 0, 50)
	require.NoError(t, err)
	require.Equal(t, 3, page.Total)

	exported := storetest.ExportMetadata(t, s)
	require.Contains(t, string(exported), `"type":"term_report_history"`)
	restored := restoreTermReportHistory(t, s.PostgresSchema != "", exported)
	restoredPage, err := restored.ListTermReportHistory(ctx, 0, 50)
	require.NoError(t, err)
	require.Equal(t, page, restoredPage)
	budget := report.NewBudget(8 << 20)
	defer func() { _ = budget.Close() }()
	for _, receipt := range restoredPage.Items {
		if receipt.Request.SelectedDocuments == nil {
			continue
		}
		frame, err := restored.MaterializeTermReportFrame(ctx, receipt.Request, report.CoverageSelection{Configuration: "unconfigured"}, budget, budget)
		if receipt.Summary.ID == fmt.Sprintf("%048x", 1) {
			require.ErrorIs(t, err, querystore.ErrReportSelectionChanged)
		} else {
			require.NoError(t, err)
			require.Len(t, frame.Members, 1)
			require.Equal(t, receipt.Request.SelectedDocuments.Documents[0], frame.Members[0].Identity)
		}
	}
}

func checkTermReportHistoryBoundsRetentionAcrossRestore(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	ctx := t.Context()
	s := open(t)
	request := report.Request{Version: 1, AllDocuments: true, Timezone: "UTC", CoverageMode: "strict",
		Terms: []report.Term{{Number: 1, Expression: "synthetic", Syntax: "simple",
			Dates: report.DateRange{Start: "2024-01-01", End: "2099-12-31"}}}}
	start := time.Date(2026, 9, 20, 15, 0, 0, 0, time.UTC)
	for i := range 101 {
		now := start.Add(time.Duration(i) * time.Second)
		receipt := querystore.TermReportHistory{Request: request, Summary: report.Summary{
			ID: fmt.Sprintf("%048x", i+1), State: report.StateComplete, ObservedAt: now,
			ExpiresAt: now.Add(30 * time.Minute), Terms: request.Terms,
		}}
		require.NoError(t, s.SaveTermReportHistory(ctx, receipt))
	}
	page, err := s.ListTermReportHistory(ctx, 0, 50)
	require.NoError(t, err)
	require.Equal(t, 100, page.Total)
	require.Len(t, page.Items, 50)
	require.Equal(t, fmt.Sprintf("%048x", 101), page.Items[0].Summary.ID)
	last, err := s.ListTermReportHistory(ctx, 50, 50)
	require.NoError(t, err)
	require.Len(t, last.Items, 50)
	require.Equal(t, fmt.Sprintf("%048x", 2), last.Items[49].Summary.ID)
	// The bounded request and receipt list is portable metadata.
	exported := storetest.ExportMetadata(t, s)
	restored := restoreTermReportHistory(t, s.PostgresSchema != "", exported)
	restoredPage, err := restored.ListTermReportHistory(ctx, 0, 50)
	require.NoError(t, err)
	require.Equal(t, page, restoredPage)
}

func TestTermReportHistoryAcceptsMaximumValidTermText(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	request := report.Request{Version: 1, AllDocuments: true, Timezone: "UTC", CoverageMode: "strict"}
	for number := 1; number <= 128; number++ {
		request.Terms = append(request.Terms, report.Term{Number: number,
			Expression: strings.Repeat("🧪", 8192), Syntax: "simple",
			Dates: report.DateRange{Start: "2024-01-01", End: "2099-12-31"}})
	}
	_, err := report.NormalizeRequest(request)
	require.NoError(t, err)
	now := time.Date(2026, 9, 20, 16, 0, 0, 0, time.UTC)
	item := querystore.TermReportHistory{Request: request, Summary: report.Summary{
		ID: strings.Repeat("b", 48), State: report.StateComplete, ObservedAt: now,
		ExpiresAt: now.Add(30 * time.Minute), Terms: request.Terms,
	}}
	require.NoError(t, s.SaveTermReportHistory(t.Context(), item))
	page, err := s.ListTermReportHistory(t.Context(), 0, 1)
	require.NoError(t, err)
	require.Equal(t, item, page.Items[0])
	second := item
	second.Summary.ID = strings.Repeat("c", 48)
	second.Summary.ObservedAt = now.Add(time.Second)
	second.Summary.ExpiresAt = second.Summary.ObservedAt.Add(30 * time.Minute)
	require.NoError(t, s.SaveTermReportHistory(t.Context(), second))
	page, err = s.ListTermReportHistory(t.Context(), 0, 2)
	require.NoError(t, err)
	require.Equal(t, 2, page.Total)
	require.Equal(t, []querystore.TermReportHistory{second}, page.Items)
	page, err = s.ListTermReportHistory(t.Context(), 1, 2)
	require.NoError(t, err)
	require.Equal(t, []querystore.TermReportHistory{item}, page.Items)
}

func restoreTermReportHistory(t *testing.T, postgres bool, exported []byte) *store.Store {
	t.Helper()
	ctx := t.Context()
	if postgres {
		setup, owner := pgtest.NewDatabase(t)
		cfg := pgschema.Config{Schema: "reports", SchemaOwner: owner}
		release := pgtest.ReserveSchemaInstall(t)
		err := store.ImportPostgresMetadata(ctx, setup, cfg, bytes.NewReader(exported))
		release()
		require.NoError(t, err)
		return storetest.NewPostgresSchemaStore(t, setup, cfg)
	}
	restored := storetest.RestoreMetadata(t, exported)
	return restored
}
