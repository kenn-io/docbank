package processing

import (
	"bytes"
	"context"
	"encoding/base64"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	_ "time/tzdata"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/loadfile"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/reporting"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/report"
)

func TestPackageTermReport(t *testing.T) {
	t.Parallel()
	checkPackageTermReport(t, sqlitePackageImportCatalog)
}

func postgresPackageReportCatalog(t *testing.T, _ string) *store.Store {
	t.Helper()
	return postgresProcessingStore(t)
}

func TestPackageTermReportPostgres(t *testing.T) {
	t.Parallel()
	checkPackageTermReport(t, postgresPackageReportCatalog)
}

func importReportRecords(t *testing.T, open openPackageImportCatalog, families ...loadfile.Family) *packageImportTestEnv {
	t.Helper()
	return importReportRecordsDated(t, open, packageReportDates, families...)
}

func importReportRecordsDated(t *testing.T, open openPackageImportCatalog, dates func([]loadfile.Record, *loadfile.Mapping), families ...loadfile.Family) *packageImportTestEnv {
	t.Helper()
	env := buildPackageImportPages(t, open, 3, false, 0, true, "", nil, dates, families...)
	worker, err := NewPackageImportWorker(env.config())
	require.NoError(t, err)
	_, err = worker.ProcessOnce(t.Context())
	require.NoError(t, err)
	require.Equal(t, "complete", mustPackage(t, env).State)
	for i, content := range env.Contents {
		for _, data := range [][]byte{content, []byte("Synthetic supplied text " + string(rune('A'+i)) + "\n")} {
			require.NoError(t, env.Catalog.RecordExtraction(t.Context(), peoplestore.ExtractionResult{BlobHash: packageImportTestHash(data), Extractor: "plain-text", ExtractorVersion: 1, Status: processingstore.ExtractionOK, Text: string(data)}))
		}
	}
	_, err = env.Catalog.MigrateLegacyPlainText(t.Context())
	require.NoError(t, err)
	return env
}

func packageReportRequest(term string) report.Request {
	return report.Request{Version: 1, AllDocuments: true, Timezone: "UTC", CoverageMode: "available_only", Terms: []report.Term{{Number: 1, Expression: term, Syntax: "simple", Dates: report.DateRange{Start: "1900-01-01", End: "2099-12-31"}}}}
}

func packageReport(t *testing.T, env *packageImportTestEnv, req report.Request) report.Result {
	t.Helper()
	ctx := t.Context()
	budget := report.NewBudget(32 << 20)
	defer func() { _ = budget.Close() }()
	svc := reporting.ReportService{Source: env.Catalog, Budget: budget, Text: reporting.CapturedReportTextReader{Open: env.Blobs.OpenStreamContext}}
	frame, err := svc.Prepare(ctx, req)
	require.NoError(t, err)
	result, err := svc.Finalize(ctx, frame, nil)
	require.NoError(t, err)
	packet, err := report.BuildBundle(ctx, budget, result)
	require.NoError(t, err)
	check, err := report.VerifyBundle(ctx, budget, bytes.NewReader(packet), int64(len(packet)))
	require.NoError(t, err)
	require.True(t, check.InternallyConsistent)
	return result
}

func checkPackageTermReport(t *testing.T, open openPackageImportCatalog) {
	t.Helper()
	env := importReportRecords(t, open)
	req := packageReportRequest("synthetic")
	all := packageReport(t, env, req)
	require.Len(t, all.Frame.Members, 6)
	require.Len(t, all.Frame.Texts, 6)
	for _, m := range all.Frame.Members {
		require.True(t, m.Hits[0])
		require.NotEmpty(t, m.RecordID)
	}
	checkPackageReportTextsApart(t, env)
	counts := all.Counts[0]
	require.Equal(t, int64(3), counts.Hits)
	require.Equal(t, int64(3), counts.UniqueHits)
	require.Equal(t, int64(3), counts.UniqueFamilies)
	req.SourceTimezone = "America/New_York"
	req.Terms[0].Dates = report.DateRange{Start: "2024-03-01", End: "2024-03-31"}
	require.Equal(t, int64(3), packageReport(t, env, req).Counts[0].Hits)
	req.AllDocuments = false
	req.CollectionIDs = []string{mustPackage(t, env).IngestID}
	req.Terms[0].Expression = "supplied"
	march := packageReport(t, env, req)
	require.Equal(t, int64(3), march.Counts[0].Hits)
	for _, m := range march.Frame.Members {
		for _, c := range m.Candidates {
			require.NotContains(t, c.SourceField, "PRIVATE")
		}
	}
	req.Timezone = "America/New_York"
	require.Equal(t, int64(2), packageReport(t, env, req).Counts[0].Hits)
	req.SourceTimezone = "UTC"
	require.Equal(t, int64(1), packageReport(t, env, req).Counts[0].Hits)
	req = packageReportRequest("synthetic")
	req.AllDocuments = false
	nodes, err := env.Catalog.Children(t.Context(), env.Catalog.RootID())
	require.NoError(t, err)
	require.Len(t, nodes, 1)
	nodes, err = env.Catalog.Children(t.Context(), nodes[0].ID)
	require.NoError(t, err)
	require.Len(t, nodes, 6)
	req.CollectionIDs = nil
	req.SelectedDocuments = &report.SelectedDocuments{}
	for _, n := range nodes {
		req.SelectedDocuments.Documents = append(req.SelectedDocuments.Documents, report.Identity{NodeID: n.ID, VersionID: n.CurrentVersionID, SHA256: n.BlobHash})
	}
	req.Terms[0].Expression = "synthetic"
	require.Equal(t, int64(6), packageReport(t, env, req).Counts[0].Hits)

	budget := recordingBudget{Budget: report.NewBudget(32 << 20), reserved: map[int64]int{}}
	defer func() { _ = budget.Close() }()
	text := budget.Child()
	defer func() { _ = text.Close() }()
	frame, err := env.Catalog.MaterializeTermReportFrame(t.Context(), packageReportRequest("synthetic"), report.CoverageSelection{}, budget, text)
	require.NoError(t, err)
	loaded := 0
	for _, f := range frame.RawDateFields {
		if f.Namespace != "loadfile" {
			continue
		}
		size := int64(1024 + len(f.Raw) + len(f.Normalized))
		require.Positive(t, budget.reserved[size], "unreserved %s", f.SourceField)
		budget.reserved[size]--
		loaded++
	}
	require.Positive(t, loaded)
}

// Each native file holds "document" in its own text and "supplied" in the
// sender's text of the same version, so no single text holds both words.
func checkPackageReportTextsApart(t *testing.T, env *packageImportTestEnv) {
	t.Helper()
	// A date operand keeps an aggregate subquery inside the saved search.
	_, err := env.Catalog.CreateSavedQuery(t.Context(), "own", "", "query",
		[]byte(`{"v":1,"text":"document OR date:2099-01-01","syntax":"advanced","mode":"lexical","filters":{"collapse_duplicates":true}}`))
	require.NoError(t, err)
	for expression, hits := range map[string]int64{
		"document AND supplied":      0,
		"document AND NOT supplied":  3,
		"document OR supplied":       3,
		"saved:own AND supplied":     0,
		"saved:own AND NOT supplied": 3,
	} {
		req := packageReportRequest(expression)
		req.Terms[0].Syntax = "advanced"
		result := packageReport(t, env, req)
		require.Equal(t, hits, result.Counts[0].Hits, expression)
		listed := slices.ContainsFunc(result.Frame.Members, func(m report.Member) bool { return m.Hits[0] })
		require.Equal(t, hits > 0, listed, expression)
	}
}

func packageReportDates(records []loadfile.Record, mapping *loadfile.Mapping) {
	for i := range records {
		add := func(column, key, value string, ordinal int) {
			claim, _ := loadfile.ParseTimeClaim(value, loadfile.Profile{})
			records[i].Fields = append(records[i].Fields, loadfile.Field{Column: column, Canonical: key, Ordinal: ordinal, Raw: value, Value: loadfile.Value{Kind: "time", Time: &claim}})
		}
		dates := []string{"2024-03-01T00:30:00Z", "2024-03-01", "2024-03-01T00:30:00"}
		add("DATESENT", "loadfile.date.sent", dates[i], 1)
		add("PRIVATE_DATE", "loadfile.date.document", "2020-01-01", 2)
		add("DATESENT", "loadfile.date.sent", dates[i], 3)
	}
	mapping.Columns = []loadfile.MappingColumn{
		{Source: "PRIVATE_DATE", SourceOrdinal: new(2), Canonical: new("loadfile.date.document"), Sensitive: true},
	}
}

func TestPackageTermReportFamilies(t *testing.T) {
	t.Parallel()
	checkPackageReportFamilies(t, sqlitePackageImportCatalog)
}

func TestPackageTermReportFamiliesPostgres(t *testing.T) {
	t.Parallel()
	checkPackageReportFamilies(t, postgresPackageReportCatalog)
}

func checkPackageReportFamilies(t *testing.T, open openPackageImportCatalog) {
	t.Helper()
	child, group := loadfile.Family{ParentDocID: "DOC-A"}, loadfile.Family{GroupID: "family-one"}
	for name, tc := range map[string]struct {
		families []loadfile.Family
		parents  int
	}{
		"parent links": {[]loadfile.Family{{}, child, child}, 2},
		"family ID":    {[]loadfile.Family{group, group, group}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			checkPackageReportFamily(t, importReportRecords(t, open, tc.families...), tc.parents)
		})
	}
}

func declaredParents(relations []report.Relation) (count int) {
	for _, relation := range relations {
		if !relation.SharedFamily {
			count++
		}
	}
	return count
}

func checkPackageReportFamily(t *testing.T, env *packageImportTestEnv, parents int) {
	t.Helper()
	ctx := t.Context()
	members, err := env.Catalog.SnapshotMembers(ctx, mustPackage(t, env).SnapshotID, 0, 10)
	require.NoError(t, err)
	require.Len(t, members, 3)
	dirs, err := env.Catalog.Children(ctx, env.Catalog.RootID())
	require.NoError(t, err)
	nodes, err := env.Catalog.Children(ctx, dirs[0].ID)
	require.NoError(t, err)
	files := make(map[string]corestore.Node)
	for _, n := range nodes {
		files[n.CurrentVersionID] = n
	}
	var records [3][]report.Identity
	for i, m := range members {
		for _, rep := range m.Representations {
			if rep.ContentVersionID == "" {
				continue
			}
			n := files[rep.ContentVersionID]
			records[i] = append(records[i], report.Identity{NodeID: n.ID, VersionID: n.CurrentVersionID, SHA256: n.BlobHash})
		}
		require.Len(t, records[i], 2)
	}
	req := packageReportRequest(`"document B"`)
	result := packageReport(t, env, req)
	require.Equal(t, int64(1), result.Counts[0].Hits)
	require.Equal(t, int64(3), result.Counts[0].HitsPlusFamily)
	require.Len(t, result.Frame.Relations, 2)
	require.Equal(t, parents, declaredParents(result.Frame.Relations))
	req.AllDocuments = false
	req.CollectionIDs = []string{mustPackage(t, env).IngestID}
	require.Equal(t, int64(3), packageReport(t, env, req).Counts[0].HitsPlusFamily)
	req.CollectionIDs = nil
	for _, selection := range [][]report.Identity{{records[0][0], records[1][0]}, {records[1][0], records[2][0]}, records[1]} {
		req.SelectedDocuments = &report.SelectedDocuments{Documents: selection}
		result = packageReport(t, env, req)
		require.Equal(t, int64(2), result.Counts[0].HitsPlusFamily)
		require.Zero(t, result.Frame.Coverage.IncompleteFamilies)
	}
	// The first record goes first, so the other two must stay one family.
	for i, record := range []int{0, 2} {
		for _, id := range records[record] {
			_, _, err := env.Catalog.Trash(ctx, id.NodeID, files[id.VersionID].Revision)
			require.NoError(t, err)
		}
		result = packageReport(t, env, packageReportRequest(`"document B"`))
		require.Equal(t, int64(2-i), result.Frame.Coverage.IncompleteFamilies)
		require.Equal(t, int64(2-i), result.Counts[0].HitsPlusFamily)
		require.Len(t, result.Frame.Relations, 1-i)
		require.Zero(t, declaredParents(result.Frame.Relations))
		result = packageReport(t, env, req)
		require.Equal(t, int64(2), result.Frame.Coverage.IncompleteFamilies)
	}
}

type recordingBudget struct {
	report.Budget

	reserved map[int64]int
}

func (b recordingBudget) Reserve(ctx context.Context, bytes int64) (func(), error) {
	b.reserved[bytes]++
	return b.Budget.Reserve(ctx, bytes)
}

func TestPackageTermReportRequiresEveryImagePage(t *testing.T) {
	t.Parallel()
	env := buildPackageImportPages(t, sqlitePackageImportCatalog, 1, false, 2, false, "", nil, func(records []loadfile.Record, _ *loadfile.Mapping) {
		records[0].Files = nil
	})
	worker, err := NewPackageImportWorker(env.config())
	require.NoError(t, err)
	_, err = worker.ProcessOnce(t.Context())
	require.NoError(t, err)
	frame := packageReport(t, env, packageReportRequest("synthetic")).Frame
	require.Len(t, frame.Members, 2)
	for _, page := range frame.Members {
		require.True(t, page.RequiredText)
	}
}

func TestPackageTermReportSharedPDF(t *testing.T) {
	t.Parallel()
	pdf, err := os.ReadFile("../../document/testdata/scanassessment/blank.pdf")
	require.NoError(t, err)
	env := buildPackageImportPages(t, sqlitePackageImportCatalog, 1, false, 0, false, "A.pdf", pdf, func(records []loadfile.Record, mapping *loadfile.Mapping) {
		packageReportDates(records, mapping)
		produced := records[0].Files[0]
		produced.Role = "produced_pdf"
		records[0].Files = append(records[0].Files, produced)
	})
	worker, err := NewPackageImportWorker(env.config())
	require.NoError(t, err)
	_, err = worker.ProcessOnce(t.Context())
	require.NoError(t, err)
	require.Equal(t, "complete", mustPackage(t, env).State)
	dirs, err := env.Catalog.Children(t.Context(), env.Catalog.RootID())
	require.NoError(t, err)
	files, err := env.Catalog.Children(t.Context(), dirs[0].ID)
	require.NoError(t, err)
	require.Len(t, files, 1)
	n := files[0]
	t.Run("grouped", func(t *testing.T) {
		packageReport(t, env, packageReportRequest("synthetic"))
	})
	t.Run("selected", func(t *testing.T) {
		req := packageReportRequest("synthetic")
		req.AllDocuments = false
		req.SelectedDocuments = &report.SelectedDocuments{Documents: []report.Identity{{NodeID: n.ID, VersionID: n.CurrentVersionID, SHA256: n.BlobHash}}}
		packageReport(t, env, req)
	})
}

func TestPackageTermReportFirstNative(t *testing.T) {
	t.Parallel()
	env := importReportRecordsDated(t, sqlitePackageImportCatalog, func(records []loadfile.Record, mapping *loadfile.Mapping) {
		packageReportDates(records, mapping)
		records[0].Files[1].Role = "native"
	})
	members, err := env.Catalog.SnapshotMembers(t.Context(), mustPackage(t, env).SnapshotID, 0, 10)
	require.NoError(t, err)
	main := members[0].ContentVersionID
	result := packageReport(t, env, packageReportRequest("synthetic"))
	for _, m := range result.Frame.Members {
		if m.Identity.VersionID == main {
			require.Equal(t, main, m.RecordID)
			for _, candidate := range m.Candidates {
				if candidate.SourceNamespace == "loadfile" {
					require.Equal(t, main, candidate.Document.VersionID)
					return
				}
			}
			t.Fatal("missing load file date on first native")
		}
	}
	t.Fatal("main native missing from report")
}

func TestPackageTermReportRequiresPagesWithUnreadNative(t *testing.T) {
	t.Parallel()
	env := buildPackageImportPages(t, sqlitePackageImportCatalog, 1, false, 2, false, "", nil, nil)
	worker, err := NewPackageImportWorker(env.config())
	require.NoError(t, err)
	_, err = worker.ProcessOnce(t.Context())
	require.NoError(t, err)
	frame := packageReport(t, env, packageReportRequest("synthetic")).Frame
	require.Len(t, frame.Members, 3)
	for _, member := range frame.Members {
		require.True(t, member.RequiredText)
	}
}

func TestReportReleasesPrivateMetadata(t *testing.T) {
	t.Parallel()
	retained := func(size int) int64 {
		env := importReportRecordsDated(t, sqlitePackageImportCatalog, func(records []loadfile.Record, m *loadfile.Mapping) {
			packageReportDates(records, m)
			for i := range records {
				for j, f := range records[i].Fields {
					if f.Column == "PRIVATE_DATE" {
						records[i].Fields[j].Raw = strings.Repeat("x", size)
					}
				}
			}
		})
		b := report.NewBudget(32 << 20)
		defer func() { _ = b.Close() }()
		_, err := env.Catalog.MaterializeTermReportFrame(t.Context(), packageReportRequest("synthetic"), report.CoverageSelection{Configuration: "unconfigured"}, b, b)
		require.NoError(t, err)
		return b.Used()
	}
	require.InDelta(t, retained(10), retained(8192), 1024)
}

func TestPackageTermReportLinkedEmailParents(t *testing.T) {
	t.Parallel()
	checkPackageReportLinkedEmailParents(t, sqlitePackageImportCatalog)
}

func TestPackageTermReportLinkedEmailParentsPostgres(t *testing.T) {
	t.Parallel()
	checkPackageReportLinkedEmailParents(t, postgresPackageReportCatalog)
}

func checkPackageReportLinkedEmailParents(t *testing.T, open openPackageImportCatalog) {
	t.Helper()
	env := buildPackageImportFixture(t, open, 2, false, false, false, "", nil, loadfile.Family{}, loadfile.Family{ParentDocID: "DOC-A"})
	worker, err := NewPackageImportWorker(env.config())
	require.NoError(t, err)
	_, err = worker.ProcessOnce(t.Context())
	require.NoError(t, err)
	require.Equal(t, "complete", mustPackage(t, env).State)
	dirs, err := env.Catalog.Children(t.Context(), env.Catalog.RootID())
	require.NoError(t, err)
	files, err := env.Catalog.Children(t.Context(), dirs[0].ID)
	require.NoError(t, err)
	require.Len(t, files, 2)

	spool, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	f := emailPipelineFixture{catalog: env.Catalog, blobs: env.Blobs, spool: spool}
	req := packageReportRequest("firstmarker")
	req.AllDocuments = false
	req.SelectedDocuments = &report.SelectedDocuments{}
	for i, n := range files {
		content := env.Contents[0]
		if n.BlobHash != packageImportTestHash(content) {
			content = env.Contents[1]
		}
		subject := []string{"firstmarker", "secondmarker"}[i]
		source := strings.Replace(emailPipelineSource, "Synthetic message", subject, 1)
		source = strings.Replace(source, "Content-Disposition: attachment", "Content-Transfer-Encoding: base64\r\nContent-Disposition: attachment", 1)
		source = strings.Replace(source, "attachmentonlymarker", base64.StdEncoding.EncodeToString(content), 1)
		target := f.add(t, subject+".eml", source, "message/rfc822")
		view := mustEmailTarget(t, f.catalog, f.blobs, f.spool, target)
		pub := pipelineDocumentRequest(t, f, view, subject)
		child := document.EmailDocumentIdentity{NodeID: n.ID, VersionID: n.CurrentVersionID, SHA256: n.BlobHash, Size: n.Size}
		pub.Reuse = []document.EmailDocumentReuse{{PartPath: "1.2", Child: child, Revision: n.Revision}}
		mustPublishEmail(t, f.catalog, f.blobs, pub)
		req.SelectedDocuments.Documents = append(req.SelectedDocuments.Documents, report.Identity{NodeID: pub.Parent.NodeID, VersionID: pub.Parent.VersionID, SHA256: pub.Parent.SHA256})
	}
	result := packageReport(t, env, req)
	require.Equal(t, int64(1), result.Counts[0].Hits)
	require.Equal(t, int64(2), result.Counts[0].HitsPlusFamily)
}
