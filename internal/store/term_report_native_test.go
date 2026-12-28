package store

import (
	"context"
	"database/sql"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/report"
)

type recordingMetadataQuerier struct {
	next    corestore.MetadataQuerier
	queries []string
}

func (r *recordingMetadataQuerier) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	r.queries = append(r.queries, query)
	return r.next.QueryContext(ctx, query, args...)
}

func (r *recordingMetadataQuerier) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	r.queries = append(r.queries, query)
	return r.next.QueryRowContext(ctx, query, args...)
}

func TestTermReportNativeTextRejectsBeforeLoading(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		runes      int
		textBudget int64
		wantErr    error
	}{
		{"byte limit", (16<<20)/2 + 1, 32 << 20, report.ErrReportLimit},
		{"budget denial", 1024, 0, report.ErrBudgetExhausted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := newTestStore(t)
			text := strings.Repeat("é", tc.runes)
			hash := testSHA256([]byte(text))
			node := mustFile(t, s, s.RootID(), "native.txt", hash, int64(len(text)), "text/plain")
			require.NoError(t, s.RecordExtraction(t.Context(), peoplestore.ExtractionResult{
				BlobHash: hash, Extractor: "synthetic-native", ExtractorVersion: 1,
				Status: processingstore.ExtractionOK, Text: text,
			}))
			identity := report.Identity{NodeID: node.ID, VersionID: node.CurrentVersionID, SHA256: hash}
			frame := report.Frame{Members: []report.Member{{Identity: identity}}}
			budget := report.NewBudget(1024)
			defer func() { _ = budget.Close() }()
			textBudget := report.NewBudget(tc.textBudget)
			defer func() { _ = textBudget.Close() }()
			var recorded recordingMetadataQuerier
			err := s.WithLexicalGenerationRead(t.Context(), func(q corestore.MetadataQuerier, _ processingstore.LexicalGeneration) error {
				recorded.next = q
				return querystore.ReadTermReportNativeText(t.Context(), &recorded, querystore.TermReportVersion{Identity: identity}, 0,
					budget, textBudget, &frame, s.PostgresSchema != "")
			})
			require.ErrorIs(t, err, tc.wantErr)
			require.Len(t, recorded.queries, 1, "rejected native text must not run the payload SELECT query")
			require.NotContains(t, recorded.queries[0], "SELECT text FROM extracted_text")
			require.Zero(t, textBudget.Used())
			require.Empty(t, frame.Texts)
		})
	}
}

func BenchmarkTermReportNativeTextRejectsBeforeLoading(b *testing.B) {
	for _, tc := range []struct {
		name       string
		runes      int
		textBudget int64
		wantErr    error
	}{
		{"byte_limit", 9 << 20, 32 << 20, report.ErrReportLimit},
		{"budget_denial", 4 << 20, 0, report.ErrBudgetExhausted},
	} {
		b.Run(tc.name, func(b *testing.B) {
			s := newTestStore(b)
			text := strings.Repeat("é", tc.runes)
			hash := testSHA256([]byte(text))
			node := mustFile(b, s, s.RootID(), "native.txt", hash, int64(len(text)), "text/plain")
			require.NoError(b, s.RecordExtraction(b.Context(), peoplestore.ExtractionResult{
				BlobHash: hash, Extractor: "synthetic-native", ExtractorVersion: 1,
				Status: processingstore.ExtractionOK, Text: text,
			}))
			identity := report.Identity{NodeID: node.ID, VersionID: node.CurrentVersionID, SHA256: hash}
			b.ReportAllocs()
			for b.Loop() {
				frame := report.Frame{Members: []report.Member{{Identity: identity}}}
				budget := report.NewBudget(1024)
				textBudget := report.NewBudget(tc.textBudget)
				err := s.WithLexicalGenerationRead(b.Context(), func(q corestore.MetadataQuerier, _ processingstore.LexicalGeneration) error {
					return querystore.ReadTermReportNativeText(b.Context(), q, querystore.TermReportVersion{Identity: identity}, 0,
						budget, textBudget, &frame, s.PostgresSchema != "")
				})
				_ = budget.Close()
				_ = textBudget.Close()
				require.ErrorIs(b, err, tc.wantErr)
				require.Zero(b, textBudget.Used())
				require.Empty(b, frame.Texts)
			}
		})
	}
}

func checkTermReportNativeTextBindsSelectedRow(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	s := open(t)
	const text = "dated 2024-05-06 café"
	hash := testSHA256([]byte(text))
	node := mustFile(t, s, s.RootID(), "native.txt", hash, int64(len(text)), "text/plain")
	for _, result := range []peoplestore.ExtractionResult{
		{Extractor: "older", Status: processingstore.ExtractionOK, Text: "other text"},
		{Extractor: "selected", Status: processingstore.ExtractionOK, Text: text},
		{Extractor: "failed", Status: processingstore.ExtractionFailed, Error: "synthetic failure"},
	} {
		result.BlobHash, result.ExtractorVersion = hash, 1
		require.NoError(t, s.RecordExtraction(t.Context(), result))
	}
	identity := report.Identity{NodeID: node.ID, VersionID: node.CurrentVersionID, SHA256: hash}
	frame := report.Frame{Members: []report.Member{{Identity: identity}}}
	budget := report.NewBudget(1024)
	defer func() { _ = budget.Close() }()
	textBudget := report.NewBudget(int64(len(text)))
	defer func() { _ = textBudget.Close() }()
	require.NoError(t, s.WithLexicalGenerationRead(t.Context(), func(q corestore.MetadataQuerier, _ processingstore.LexicalGeneration) error {
		return querystore.ReadTermReportNativeText(t.Context(), q, querystore.TermReportVersion{Identity: identity}, 0,
			budget, textBudget, &frame, s.PostgresSchema != "")
	}))
	require.Len(t, frame.Texts, 1)
	require.Equal(t, "selected", frame.Texts[0].Native.ExtractorID)
	require.Equal(t, text, string(frame.Texts[0].Native.Text))
	require.Equal(t, int64(len(text)), textBudget.Used())
}
