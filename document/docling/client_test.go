package docling

import (
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/netip"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf8"

	"github.com/pdfcpu/pdfcpu/pkg/api"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/internal/providerutil"
	"go.kenn.io/docbank/document/media/mediatest"
	"go.kenn.io/docbank/document/providerhttp"
)

//go:embed testdata/docling-pages.json
var recordedPagesResponse []byte

//go:embed testdata/docling-tables-pictures.json
var recordedTablesPicturesResponse []byte

//go:embed testdata/docling-task.json
var recordedTaskResponse []byte

//go:embed testdata/docling-schema-drift.json
var recordedSchemaDriftResponse []byte

type testUpload struct {
	io.Reader

	metadata document.AuthorizedUploadMetadata
	close    func() error
}

func (upload *testUpload) Close() error {
	if upload.close != nil {
		return upload.close()
	}
	return nil
}
func (upload *testUpload) Metadata() document.AuthorizedUploadMetadata { return upload.metadata }

func TestClientRendersDoclingPagesAndRequestsBothFormats(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fixture := newFixture(t, "pdf", "application/pdf", "report.pdf", []byte("synthetic PDF bytes"))
		var polls atomic.Int64
		origin, httpClient := inMemoryServer(t, http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
			switch {
			case request.Method == http.MethodPost && request.URL.Path == "/v1/convert/file/async":
				assert.Equal(t, "synthetic-secret", request.Header.Get("X-Api-Key"))
				assertDoclingSubmission(t, request, fixture.metadata, fixture.source, []string{"md", "json"}, nil)
				writeJSON(t, response, doclingTask("task-1", "pending"))
			case request.Method == http.MethodGet && request.URL.Path == "/v1/status/poll/task-1":
				if polls.Add(1) == 1 {
					writeJSON(t, response, doclingTask("task-1", "started"))
					return
				}
				writeJSON(t, response, doclingTask("task-1", "success"))
			case request.Method == http.MethodGet && request.URL.Path == "/v1/result/task-1":
				writeRecordedJSON(t, response, recordedPagesResponse)
			default:
				http.NotFound(response, request)
			}
		}))

		client := newClient(t, origin, fixture.descriptor, mediatest.Secrets{"docling-api": "synthetic-secret"}, httpClient)
		result := mustRender(t, client, fixture.upload(), fixture.authorization)
		require.Len(t, result.Evidence.Units, 2)
		assert.Equal(t, document.EvidenceComplete, result.Evidence.Completeness)
		assert.Equal(t, document.EvidenceUnitPage, result.Evidence.UnitKind)
		assert.Equal(t, "first page", result.Evidence.Units[0].Text)
		assert.Equal(t, int64(1), result.Evidence.Units[0].Locator.Start)
		assert.Equal(t, int64(1), result.Evidence.Units[0].Locator.End)
		assert.Equal(t, "second page", result.Evidence.Units[1].Text)
		assert.Equal(t, int64(2), result.Evidence.Units[1].Locator.Start)
		assert.Equal(t, int64(2), result.Evidence.Units[1].Locator.End)
		assert.Equal(t, "# Synthetic report\n", string(result.ProviderMarkdown))
		require.Len(t, result.Artifacts, 1)
		assert.Equal(t, document.EvidenceArtifactStructured, result.Artifacts[0].Role)
		assert.Equal(t, int64(2), polls.Load())
	})
}

// Docling picks its parser from the upload's file ending, so a withheld name
// takes one from its media type. The result may carry the provider's own name.
func TestClientWithholdsFilename(t *testing.T) {
	for _, tc := range []struct{ family, mediaType, filename, want string }{
		{"pdf", "application/pdf", "private-report.pdf", "document.pdf"},
		{"text", "text/markdown", "", "document.md"},
	} {
		t.Run(tc.want, func(t *testing.T) {
			fixture := newFixture(t, tc.family, tc.mediaType, tc.filename, []byte("synthetic bytes"))
			fixture.authorization.DiscloseFilename = false
			redactedMetadata := fixture.metadata
			redactedMetadata.Filename = tc.want
			server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
				switch request.URL.Path {
				case convertPath:
					assertDoclingSubmission(t, request, redactedMetadata, fixture.source, []string{"md", "json"}, nil)
					writeJSON(t, response, doclingTask("redacted", "success"))
				case resultPath + "redacted":
					writeJSON(t, response, doclingResultResponse("provider-generated.pdf", "# report\n", []any{
						map[string]any{"text": "page", "prov": []any{map[string]any{"page_no": 1}}},
					}))
				default:
					http.NotFound(response, request)
				}
			}))
			t.Cleanup(server.Close)

			client := newClient(t, server.URL, fixture.descriptor, nil, http.DefaultClient)
			mustRender(t, client, fixture.upload(), fixture.authorization)
		})
	}
}

func TestClientRejectsMultipartFilenameNewlinesBeforeSubmission(t *testing.T) {
	for _, testCase := range []struct{ name, filename string }{
		{name: "carriage return", filename: "report\r.pdf"},
		{name: "line feed", filename: "report\n.pdf"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			fixture := newFixture(t, "pdf", "application/pdf", testCase.filename, []byte("synthetic PDF bytes"))
			var requests atomic.Int64
			server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
				requests.Add(1)
			}))
			t.Cleanup(server.Close)

			client := newClient(t, server.URL, fixture.descriptor, nil, http.DefaultClient)
			_, err := document.RenderRendition(t.Context(), client, fixture.upload(), fixture.authorization)
			require.Error(t, err)
			providerErr, ok := errors.AsType[*document.RenditionProviderError](err)
			require.True(t, ok)
			assert.Equal(t, document.RenditionErrorPolicyRejected, providerErr.Code())
			assert.Zero(t, requests.Load())
		})
	}
}

func TestClientOmitsUnauthorizedProviderMarkdown(t *testing.T) {
	for _, testCase := range []struct {
		name            string
		returnsMarkdown bool
	}{
		{name: "authorization omits Markdown", returnsMarkdown: true},
		{name: "descriptor omits Markdown", returnsMarkdown: false},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			fixture := newFixture(t, "pdf", "application/pdf", "report.pdf", []byte("synthetic PDF bytes"))
			fixture.descriptor.ReturnsMarkdown = testCase.returnsMarkdown
			descriptor, err := document.NewRenditionDescriptor(fixture.descriptor)
			require.NoError(t, err)
			fixture.descriptor = descriptor
			fixture.authorization.DescriptorFingerprint = descriptor.Fingerprint
			fixture.authorization.MaxProviderMarkdownBytes = 0

			server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
				switch request.URL.Path {
				case convertPath:
					assertDoclingSubmission(t, request, fixture.metadata, fixture.source, []string{"json"}, nil)
					writeJSON(t, response, doclingTask("json-only", "success"))
				case resultPath + "json-only":
					writeJSON(t, response, doclingResultResponse(fixture.metadata.Filename, "# not authorized\n", []any{
						map[string]any{"text": "page", "prov": []any{map[string]any{"page_no": 1}}},
					}))
				default:
					http.NotFound(response, request)
				}
			}))
			t.Cleanup(server.Close)

			client := newClient(t, server.URL, fixture.descriptor, nil, http.DefaultClient)
			result := mustRender(t, client, fixture.upload(), fixture.authorization)
			assert.Empty(t, result.ProviderMarkdown)
		})
	}
}

func TestClientRequiresConvertTasksAndOfficialStatuses(t *testing.T) {
	task, err := parseTask(recordedTaskResponse)
	require.NoError(t, err)
	assert.Equal(t, taskResponse{id: "task-1", status: "pending"}, task)

	for _, testCase := range []struct {
		name string
		body string
	}{
		{name: "missing task type", body: `{"task_id":"task-1","task_status":"success"}`},
		{name: "wrong task type", body: `{"task_id":"task-1","task_type":"classify","task_status":"success"}`},
		{name: "undocumented running status", body: `{"task_id":"task-1","task_type":"convert","task_status":"running"}`},
		{name: "undocumented queued status", body: `{"task_id":"task-1","task_type":"convert","task_status":"queued"}`},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			_, err := parseTask([]byte(testCase.body))
			require.Error(t, err)
			providerErr, ok := errors.AsType[*document.RenditionProviderError](err)
			require.True(t, ok)
			assert.Equal(t, document.RenditionErrorMalformedEvidence, providerErr.Code())
		})
	}
}

func TestTaskIDsFitDocbankReceiptTokens(t *testing.T) {
	for _, taskID := range []string{"UPPER", ".", "..", strings.Repeat("a", 121)} {
		_, err := parseTask([]byte(`{"task_id":"` + taskID + `","task_type":"convert","task_status":"success"}`))
		require.Error(t, err, taskID)
	}
}

func TestMapEvidenceUsesContiguousPageRegistryAndNeverDropsText(t *testing.T) {
	for _, testCase := range []struct {
		name string
		raw  map[string]any
		want bool
	}{
		{name: "blank registered page", want: true, raw: map[string]any{"schema_name": "DoclingDocument", "version": "1.7.0", "pages": map[string]any{"1": map[string]any{}, "2": map[string]any{}}, "texts": []any{map[string]any{"text": "one", "prov": []any{map[string]any{"page_no": 1}}}}}},
		{name: "missing texts", want: false, raw: map[string]any{"schema_name": "DoclingDocument", "version": "1.7.0", "pages": map[string]any{"1": map[string]any{}}}},
		{name: "null texts", want: false, raw: map[string]any{"schema_name": "DoclingDocument", "version": "1.7.0", "pages": map[string]any{"1": map[string]any{}}, "texts": nil}},
		{name: "page gap", want: false, raw: map[string]any{"schema_name": "DoclingDocument", "version": "1.7.0", "pages": map[string]any{"1": map[string]any{}, "3": map[string]any{}}, "texts": []any{}}},
		{name: "aliased page", want: false, raw: map[string]any{"schema_name": "DoclingDocument", "version": "1.7.0", "pages": map[string]any{"1": map[string]any{}, "01": map[string]any{}}, "texts": []any{}}},
		{name: "unlocated text", want: false, raw: map[string]any{"schema_name": "DoclingDocument", "version": "1.7.0", "pages": map[string]any{"1": map[string]any{}}, "texts": []any{map[string]any{"text": "one"}}}},
		{name: "unlocated checkbox", want: false, raw: map[string]any{"schema_name": "DoclingDocument", "version": "1.7.0", "pages": map[string]any{"1": map[string]any{}, "2": map[string]any{}}, "texts": []any{map[string]any{"text": "one", "prov": []any{map[string]any{"page_no": 1}}}, map[string]any{"label": "checkbox_selected", "text": ""}}}},
		{name: "cross page provenance", want: false, raw: map[string]any{"schema_name": "DoclingDocument", "version": "1.7.0", "pages": map[string]any{"1": map[string]any{}, "2": map[string]any{}}, "texts": []any{map[string]any{"text": "one", "prov": []any{map[string]any{"page_no": 1}, map[string]any{"page_no": 2}}}}}},
		{name: "v2 drift", want: false, raw: map[string]any{"schema_name": "DoclingDocument", "version": "2.0.0", "pages": map[string]any{"1": map[string]any{}}, "texts": []any{}}},
		{name: "unknown top-level field", want: false, raw: map[string]any{"schema_name": "DoclingDocument", "version": "1.7.0", "pages": map[string]any{"1": map[string]any{}}, "texts": []any{}, "future_content": []any{map[string]any{"text": "not mapped"}}}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			raw, err := json.Marshal(testCase.raw)
			require.NoError(t, err)
			evidence, _, usable := mapEvidence(raw, "pdf", 1, false)
			assert.Equal(t, testCase.want, usable)
			if usable {
				require.Len(t, evidence.Units, 2)
				assert.Empty(t, evidence.Units[1].Text)
			}
		})
	}
}

// Item shapes follow Docling's published DoclingDocument schema: label and
// marker on a text, and a character span for each page in its provenance.
func TestMapEvidenceKeepsDoclingTextAsWritten(t *testing.T) {
	at := func(page, start, end int) map[string]any {
		return map[string]any{"page_no": page, "charspan": []int{start, end}}
	}
	item := func(label, marker, text string, provenance ...any) map[string]any {
		return map[string]any{"label": label, "marker": marker, "text": text, "prov": provenance}
	}
	for _, testCase := range []struct {
		name  string
		texts []any
		want  []string
	}{
		{name: "angle brackets and a leading hash", want: []string{`order \<invoice\-1729\>\, if a\<b and c\>d`, `\# 4 pallets`},
			texts: []any{item("text", "", "order <invoice-1729>, if a<b and c>d", at(1, 0, 37)), item("text", "", "# 4 pallets", at(2, 0, 11))}},
		{name: "clause numbers but not bullet glyphs", want: []string{"8\\. Payment is due\n\nPets are allowed", `b\. Garden only`},
			texts: []any{item("list_item", "8.", "Payment is due", at(1, 0, 14)), item("list_item", "•", "Pets are allowed", at(1, 0, 16)),
				item("list_item", "b.", "Garden only", at(2, 0, 11))}},
		{name: "checkbox states", want: []string{`\[x\] I accept`, "\\[ \\] Insurance\n\n\\[ \\]"},
			texts: []any{item("checkbox_selected", "", "I accept", at(1, 0, 8)), item("checkbox_unselected", "", "Insurance", at(2, 0, 9)),
				item("checkbox_unselected", "", "", at(2, 0, 0))}},
		{name: "code keeps its lines", want: []string{"```text\na <- 1\n  b <- 2\n```", "after"},
			texts: []any{item("code", "", "a <- 1\n  b <- 2", at(1, 0, 15)), item("text", "", "after", at(2, 0, 5))}},
		{name: "paragraph across a page break", want: []string{"starts here and", `ends there\.`},
			texts: []any{item("text", "", "starts here and ends there.", at(1, 0, 15), at(2, 16, 27))}},
		{name: "paragraph without spaces across a page break", want: []string{"甲乙", "丙丁"},
			texts: []any{item("text", "", "甲乙丙丁", at(1, 0, 2), at(2, 2, 4))}},
		// Docling's spans count the hyphen that it removed from "example".
		{name: "word hyphenated across a page break", want: []string{"an example", "of it"},
			texts: []any{item("text", "", "an example of it", at(1, 0, 7), at(2, 8, 17))}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			content := rangeContent([]int64{1, 2})
			content["texts"] = testCase.texts
			raw, err := json.Marshal(content)
			require.NoError(t, err)
			evidence, _, usable := mapEvidence(raw, "pdf", 1, false)
			require.True(t, usable)
			require.Len(t, evidence.Units, 2)
			assert.Equal(t, testCase.want, []string{evidence.Units[0].Text, evidence.Units[1].Text})
		})
	}
}

func TestClientKeepsTableCellLiteralsThroughRendition(t *testing.T) {
	content := rangeContent([]int64{1})
	content["tables"] = []any{map[string]any{
		"prov": []any{map[string]any{"page_no": 1}},
		"data": map[string]any{"grid": []any{[]any{
			map[string]any{"text": "Order <invoice-1729>"},
			map[string]any{"text": `C:\path\file`},
		}}},
	}}
	raw, err := json.Marshal(content)
	require.NoError(t, err)
	evidence, _, usable := mapEvidence(raw, "pdf", 1, false)
	require.True(t, usable)
	policy, err := document.NewEvidencePolicy(10000)
	require.NoError(t, err)
	normalized, err := document.NormalizeEvidenceV1(evidence, policy)
	require.NoError(t, err)
	renditionPolicy, err := document.NewRenditionPolicy(document.RenditionLimits{MaxDocumentChars: 10000, MaxUnitRunes: 10000, MaxSegmentRunes: 1000})
	require.NoError(t, err)
	rendition, err := document.BuildRenditionV1(normalized, renditionPolicy)
	require.NoError(t, err)
	assert.Equal(t, document.EvidenceComplete, rendition.Completeness)
	require.Len(t, rendition.Units, 1)
	assert.Contains(t, rendition.Units[0].Text, `Order \<invoice\-1729\>`)
	assert.Contains(t, rendition.Units[0].Text, `C\:\\path\\file`)
}

func TestClientMapsDoclingTablesAndPicturesToPages(t *testing.T) {
	fixture := newFixture(t, "pdf", "application/pdf", "agreement.pdf", []byte("synthetic PDF bytes"))
	fixture.authorization.MaxArtifactBytes = 1 << 20
	fixture.authorization.MaxTotalResultBytes = 1 << 20
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/v1/convert/file/async":
			writeJSON(t, response, doclingTask("tables", "success"))
		case "/v1/result/tables":
			writeRecordedJSON(t, response, recordedTablesPicturesResponse)
		default:
			http.NotFound(response, request)
		}
	}))
	t.Cleanup(server.Close)

	client := newClient(t, server.URL, fixture.descriptor, nil, http.DefaultClient)
	result := mustRender(t, client, fixture.upload(), fixture.authorization)
	assert.Equal(t, document.EvidenceComplete, result.Evidence.Completeness)
	assert.Empty(t, result.Evidence.Omissions)
	require.Len(t, result.Evidence.Units, 4)
	assert.Contains(t, result.Evidence.Units[0].Text, `Example Trading Co\.`)
	assert.Equal(t, int64(2), result.Evidence.Units[1].Locator.Start)
	assert.Equal(t, int64(2), result.Evidence.Units[1].Locator.End)
}

func TestMapEvidenceMapsDoclingTablesOnlyToOneRegisteredPage(t *testing.T) {
	located := func(pages ...int) []any {
		provenance := make([]any, 0, len(pages))
		for _, page := range pages {
			provenance = append(provenance, map[string]any{"page_no": page})
		}
		return provenance
	}
	grid := func(rows ...[]string) map[string]any {
		cells := make([]any, 0, len(rows))
		for _, row := range rows {
			values := make([]any, 0, len(row))
			for _, value := range row {
				values = append(values, map[string]any{"text": value})
			}
			cells = append(cells, values)
		}
		return map[string]any{"grid": cells}
	}
	table := func(provenance []any, data map[string]any) map[string]any {
		return map[string]any{"prov": provenance, "data": data, "annotations": []any{}, "meta": nil}
	}
	priceTable := grid([]string{"Item", "Price"}, []string{"Paper", "4.10"})
	const priceMarkdown = "| Item | Price |\n| --- | --- |\n| Paper | 4\\.10 |"
	for _, testCase := range []struct {
		name   string
		tables []any
		want   []string
		omits  bool
	}{
		{name: "one page", tables: []any{table(located(2), priceTable)}, want: []string{"one", "two\n\n" + priceMarkdown}},
		{name: "repeated provenance on one page", tables: []any{table(located(2, 2), priceTable)}, want: []string{"one", "two\n\n" + priceMarkdown}},
		{name: "spans pages", tables: []any{table(located(1, 2), priceTable)}, want: []string{"one", "two"}, omits: true},
		{name: "unlocated", tables: []any{table(nil, priceTable)}, want: []string{"one", "two"}, omits: true},
		{name: "unregistered page", tables: []any{table(located(3), priceTable)}, want: []string{"one", "two"}, omits: true},
		{name: "cells without grid", tables: []any{table(located(1), map[string]any{"table_cells": []any{map[string]any{"text": "cell"}}})}, want: []string{"one", "two"}, omits: true},
		{name: "rich grid cell", tables: []any{table(located(1), map[string]any{"grid": []any{[]any{map[string]any{"text": "cell", "ref": map[string]any{"$ref": "#/texts/0"}}}}})}, want: []string{"one", "two"}, omits: true},
		// A rich reference must stay unmapped even when its cell has no text.
		{name: "blank rich grid cell", tables: []any{table(located(1), map[string]any{"grid": []any{[]any{map[string]any{"ref": map[string]any{"$ref": "#/texts/0"}}}}})}, want: []string{"one", "two"}, omits: true},
		{name: "rich cell without grid", tables: []any{table(located(1), map[string]any{"table_cells": []any{map[string]any{"ref": map[string]any{"$ref": "#/texts/0"}}}})}, want: []string{"one", "two"}, omits: true},
		{name: "ragged grid", tables: []any{table(located(1), grid([]string{"a", "b"}, []string{"c"}))}, want: []string{"one", "two"}, omits: true},
		{name: "described", tables: []any{map[string]any{"prov": located(1), "data": priceTable, "meta": map[string]any{"summary": map[string]any{"text": "prices"}}}}, want: []string{"one\n\n" + priceMarkdown, "two"}, omits: true},
		{name: "blank and unlocated", tables: []any{table(nil, grid([]string{" ", ""})), table(nil, map[string]any{"table_cells": []any{}})}, want: []string{"one", "two"}},
		{name: "cell text normalized", tables: []any{table(located(1), grid([]string{"a|b", " c\n d "}))}, want: []string{"one\n\n| a\\|b | c d |\n| --- | --- |", "two"}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			raw, err := json.Marshal(map[string]any{
				"schema_name": "DoclingDocument", "version": "1.10.0",
				"pages": map[string]any{"1": map[string]any{}, "2": map[string]any{}},
				"texts": []any{
					pageText("one", 1),
					pageText("two", 2),
				},
				"tables": testCase.tables,
			})
			require.NoError(t, err)
			evidence, _, usable := mapEvidence(raw, "pdf", 1, false)
			require.True(t, usable)
			require.NoError(t, document.ValidateSourceEvidenceV1(evidence))
			require.Len(t, evidence.Units, len(testCase.want))
			for index, want := range testCase.want {
				assert.Equal(t, want, evidence.Units[index].Text)
			}
			if !testCase.omits {
				assert.Equal(t, document.EvidenceComplete, evidence.Completeness)
				assert.Empty(t, evidence.Omissions)
				return
			}
			assert.Equal(t, document.EvidencePartial, evidence.Completeness)
			assert.Equal(t, []document.SourceEvidenceOmissionV1{{
				Kind: document.EvidenceOmissionField, Field: "tables", Reason: "Docling structured content is not mapped",
			}}, evidence.Omissions)
		})
	}
}

func TestMapEvidenceOrdersDoclingTablesByReadingOrder(t *testing.T) {
	ref := func(path string) map[string]any { return map[string]any{"$ref": path} }
	table := func(value string) map[string]any {
		return map[string]any{
			"prov": []any{map[string]any{"page_no": 1}},
			"data": map[string]any{"grid": []any{[]any{map[string]any{"text": value}}}},
		}
	}
	for _, testCase := range []struct {
		name    string
		content map[string]any
		want    []string
	}{
		{
			name: "tables and groups",
			content: map[string]any{
				"schema_name": "DoclingDocument", "version": "1.10.0",
				"pages": map[string]any{"1": map[string]any{}},
				"body": map[string]any{"children": []any{
					ref("#/tables/1"), ref("#/tables/0"), ref("#/texts/0"), ref("#/groups/0"), ref("#/texts/1"),
				}},
				"groups": []any{map[string]any{"children": []any{ref("#/tables/2")}}},
				"texts":  []any{pageText("first", 1), pageText("second", 1)},
				"tables": []any{table("leading"), table("before leading"), table("grouped"), table("unreached")},
			},
			want: []string{"| before leading |\n| --- |\n\n| leading |\n| --- |\n\nfirst\n\n| grouped |\n| --- |\n\nsecond\n\n| unreached |\n| --- |"},
		},
		{
			name: "inserted texts and table-free page",
			content: map[string]any{
				"schema_name": "DoclingDocument", "version": "1.7.0",
				"origin": map[string]any{"filename": "range.pdf"},
				"pages":  map[string]any{"1": map[string]any{}, "2": map[string]any{}},
				"body": map[string]any{"children": []any{
					ref("#/texts/1"), ref("#/texts/2"), ref("#/tables/0"), ref("#/texts/0"), ref("#/texts/4"), ref("#/texts/3"),
				}},
				"texts": []any{
					pageText("after table", 1), pageText("first", 1), pageText("inserted before table", 1),
					pageText("array first", 2), pageText("tree first", 2),
				},
				"tables": []any{table("cell")},
			},
			want: []string{
				"first\n\ninserted before table\n\n| cell |\n| --- |\n\nafter table",
				"array first\n\ntree first",
			},
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			raw, err := json.Marshal(testCase.content)
			require.NoError(t, err)
			evidence, _, usable := mapEvidence(raw, "pdf", 1, false)
			require.True(t, usable)
			require.Len(t, evidence.Units, len(testCase.want))
			for index, want := range testCase.want {
				assert.Equal(t, want, evidence.Units[index].Text)
			}
			assert.Equal(t, document.EvidenceComplete, evidence.Completeness)
		})
	}
}

func TestMapEvidenceKeepsTableOnlyPages(t *testing.T) {
	raw, err := json.Marshal(map[string]any{
		"schema_name": "DoclingDocument", "version": "1.10.0",
		"pages": map[string]any{"1": map[string]any{}},
		"texts": []any{},
		"tables": []any{map[string]any{
			"prov": []any{map[string]any{"page_no": 1}},
			"data": map[string]any{"grid": []any{[]any{map[string]any{"text": "only cell"}}}},
		}},
	})
	require.NoError(t, err)
	evidence, _, usable := mapEvidence(raw, "pdf", 1, false)
	require.True(t, usable)
	require.Len(t, evidence.Units, 1)
	assert.Equal(t, "| only cell |\n| --- |", evidence.Units[0].Text)
}

func TestMapEvidenceKeepsDescribedTableGrid(t *testing.T) {
	content := rangeContent([]int64{1})
	content["tables"] = []any{map[string]any{
		"prov": []any{map[string]any{"page_no": 1}},
		"data": map[string]any{"grid": []any{[]any{map[string]any{"text": "only cell"}}}},
		"meta": map[string]any{"description": map[string]any{"text": "a described table"}},
	}}
	raw, err := json.Marshal(content)
	require.NoError(t, err)
	evidence, _, usable := mapEvidence(raw, "pdf", 1, false)
	require.True(t, usable)
	require.Len(t, evidence.Units, 1)
	assert.Equal(t, "| only cell |\n| --- |", evidence.Units[0].Text)
	assert.Equal(t, int64(1), evidence.Units[0].Locator.Start)
	assert.Equal(t, document.EvidencePartial, evidence.Completeness)
	assert.Equal(t, []document.SourceEvidenceOmissionV1{{
		Kind: document.EvidenceOmissionField, Field: "tables", Reason: "Docling structured content is not mapped",
	}}, evidence.Omissions)
}

func TestMapEvidenceNamesOnlyDescribedDoclingPictures(t *testing.T) {
	for _, testCase := range []struct {
		name    string
		picture map[string]any
		omits   bool
	}{
		{name: "plain", picture: map[string]any{"annotations": []any{}, "meta": nil}},
		{name: "empty metadata", picture: map[string]any{"meta": map[string]any{"description": nil, "classification": nil}}},
		{name: "annotated", omits: true, picture: map[string]any{"annotations": []any{map[string]any{"kind": "description", "text": "a chart"}}}},
		{name: "described", omits: true, picture: map[string]any{"meta": map[string]any{"description": map[string]any{"text": "a chart"}}}},
		{name: "classified", omits: true, picture: map[string]any{"meta": map[string]any{"classification": map[string]any{"predictions": []any{}}}}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			testCase.picture["prov"] = []any{map[string]any{"page_no": 1}}
			testCase.picture["children"] = []any{map[string]any{"$ref": "#/texts/0"}}
			raw, err := json.Marshal(map[string]any{
				"schema_name": "DoclingDocument", "version": "1.10.0",
				"pages":    map[string]any{"1": map[string]any{}},
				"body":     map[string]any{"children": []any{map[string]any{"$ref": "#/pictures/0"}}},
				"texts":    []any{map[string]any{"text": "text inside the picture", "prov": []any{map[string]any{"page_no": 1}}}},
				"pictures": []any{testCase.picture},
			})
			require.NoError(t, err)
			evidence, _, usable := mapEvidence(raw, "pdf", 1, false)
			require.True(t, usable)
			require.Len(t, evidence.Units, 1)
			assert.Equal(t, "text inside the picture", evidence.Units[0].Text)
			if !testCase.omits {
				assert.Equal(t, document.EvidenceComplete, evidence.Completeness)
				assert.Empty(t, evidence.Omissions)
				return
			}
			assert.Equal(t, document.EvidencePartial, evidence.Completeness)
			assert.Equal(t, []document.SourceEvidenceOmissionV1{{
				Kind: document.EvidenceOmissionField, Field: "pictures", Reason: "Docling structured content is not mapped",
			}}, evidence.Omissions)
		})
	}
}

func TestMapEvidenceNamesUnmappedDoclingContent(t *testing.T) {
	// Missing provenance and a missing grid must still report a table omission.
	raw, err := json.Marshal(map[string]any{
		"schema_name": "DoclingDocument", "version": "1.7.0",
		"pages":  map[string]any{"1": map[string]any{}},
		"texts":  []any{pageText("page text", 1)},
		"tables": []any{map[string]any{"data": map[string]any{"table_cells": []any{map[string]any{"text": "cell text"}}}}},
	})
	require.NoError(t, err)
	evidence, _, usable := mapEvidence(raw, "pdf", 1, false)
	require.True(t, usable)
	assert.Equal(t, document.EvidencePartial, evidence.Completeness)
	assert.Equal(t, []document.SourceEvidenceOmissionV1{{
		Kind: document.EvidenceOmissionField, Field: "tables", Reason: "Docling structured content is not mapped",
	}}, evidence.Omissions)
	require.NoError(t, document.ValidateSourceEvidenceV1(evidence))
}

func TestClientRejectsChangedTaskIDWhilePolling(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fixture := newFixture(t, "pdf", "application/pdf", "report.pdf", []byte("synthetic PDF bytes"))
		origin, httpClient := inMemoryServer(t, http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
			switch request.URL.Path {
			case convertPath:
				writeJSON(t, response, doclingTask("original", "pending"))
			case pollPath + "original":
				writeJSON(t, response, doclingTask("substituted", "success"))
			default:
				http.NotFound(response, request)
			}
		}))
		client := newClient(t, origin, fixture.descriptor, nil, httpClient)
		_, err := client.Render(t.Context(), fixture.upload(), fixture.authorization)
		require.Error(t, err)
		providerErr, ok := errors.AsType[*document.RenditionProviderError](err)
		require.True(t, ok)
		assert.Equal(t, document.RenditionErrorMalformedEvidence, providerErr.Code())
	})
}

func TestClientStopsAtAuthorizationExpiryBeforeEgress(t *testing.T) {
	fixture := newFixture(t, "pdf", "application/pdf", "expiry.pdf", []byte("synthetic PDF bytes"))
	now := time.Now()
	synctest.Test(t, func(t *testing.T) {
		time.Sleep(time.Until(now))
		var requests atomic.Int64
		client := newClient(t, "http://127.0.0.1", fixture.descriptor, nil, handlerClient(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
			requests.Add(1)
			http.NotFound(response, request)
		})))
		fixture.authorization.ExpiresAt = time.Now().UTC().Add(15 * time.Millisecond).Format(providerutil.TimestampForm)
		upload := slowUpload(fixture, 30*time.Millisecond)
		_, err := document.RenderRendition(t.Context(), client, upload, fixture.authorization)
		require.ErrorContains(t, err, "authorization is not current")
		assert.Zero(t, requests.Load())
	})
}

func TestClientTotalTimeoutInterruptsBlockedUpload(t *testing.T) {
	fixture := newFixture(t, "pdf", "application/pdf", "blocked.pdf", []byte("synthetic PDF bytes"))
	now := time.Now()
	synctest.Test(t, func(t *testing.T) {
		time.Sleep(time.Until(now))
		entered := make(chan struct{})
		released := make(chan struct{})
		var releaseOnce sync.Once
		upload := &testUpload{
			Reader: readerFunc(func([]byte) (int, error) {
				close(entered)
				<-released
				return 0, errors.New("synthetic interrupted read")
			}),
			metadata: fixture.metadata,
			close: func() error {
				releaseOnce.Do(func() { close(released) })
				return nil
			},
		}
		client := newClient(t, "http://127.0.0.1", fixture.descriptor, nil, http.DefaultClient)
		client.totalTimeout = 10 * time.Millisecond
		t.Cleanup(func() { require.NoError(t, upload.Close()) })
		done := make(chan error, 1)
		go func() {
			_, err := client.Render(t.Context(), upload, fixture.authorization)
			done <- err
		}()
		<-entered
		synctest.Wait()
		time.Sleep(client.totalTimeout)
		synctest.Wait()
		select {
		case err := <-done:
			providerErr, ok := errors.AsType[*document.RenditionProviderError](err)
			require.True(t, ok)
			assert.Equal(t, document.RenditionErrorCapacity, providerErr.Code())
		default:
			require.NoError(t, upload.Close())
			t.Fatalf("Client.Render did not interrupt the blocked upload; it returned %v after the upload closed", <-done)
		}
	})
}

func TestReadExactStopsOnCancellationAndNoProgress(t *testing.T) {
	fixture := newFixture(t, "pdf", "application/pdf", "report.pdf", []byte("synthetic PDF bytes"))
	t.Run("cancellation", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		reads := 0
		_, err := providerutil.ReadAuthorizedUpload(ctx, readerFunc(func([]byte) (int, error) {
			reads++
			if reads == 2 {
				cancel()
			}
			if reads == 200 {
				return 0, errors.New("synthetic terminal read failure")
			}
			return 0, nil
		}), fixture.metadata, "Docling")
		require.Error(t, err)
		providerErr, ok := errors.AsType[*document.RenditionProviderError](err)
		require.True(t, ok)
		assert.Equal(t, document.RenditionErrorCanceled, providerErr.Code())
		assert.Less(t, reads, 200)
	})
	t.Run("no progress", func(t *testing.T) {
		reads := 0
		_, err := providerutil.ReadAuthorizedUpload(t.Context(), readerFunc(func([]byte) (int, error) {
			reads++
			if reads == 101 {
				return 0, errors.New("synthetic terminal read failure")
			}
			return 0, nil
		}), fixture.metadata, "Docling")
		require.Error(t, err)
		require.ErrorIs(t, err, io.ErrNoProgress)
		assert.Equal(t, 100, reads)
	})
}

func TestClientStopsAtAuthorizationExpiryBeforeFollowupEgress(t *testing.T) {
	fixture := newFixture(t, "pdf", "application/pdf", "expiry.pdf", []byte("synthetic PDF bytes"))
	now := time.Now()
	synctest.Test(t, func(t *testing.T) {
		time.Sleep(time.Until(now))
		var submits, polls atomic.Int64
		client := newClient(t, "http://127.0.0.1", fixture.descriptor, nil, handlerClient(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
			switch request.URL.Path {
			case convertPath:
				submits.Add(1)
				time.Sleep(30 * time.Millisecond)
				writeJSON(t, response, doclingTask("expiry", "pending"))
			case pollPath + "expiry":
				polls.Add(1)
				writeJSON(t, response, doclingTask("expiry", "success"))
			default:
				http.NotFound(response, request)
			}
		})))
		fixture.authorization.ExpiresAt = time.Now().UTC().Add(15 * time.Millisecond).Format(providerutil.TimestampForm)
		_, err := document.RenderRendition(t.Context(), client, fixture.upload(), fixture.authorization)
		require.ErrorContains(t, err, "authorization is not current")
		assert.Equal(t, int64(1), submits.Load())
		assert.Zero(t, polls.Load())
	})
}

func TestClientClassifiesHTTPStatusByOperationBeforeContentType(t *testing.T) {
	for _, testCase := range []struct {
		name      string
		operation string
		status    int
		want      document.RenditionErrorCode
		maxBytes  int64
	}{
		{name: "submit 401", operation: "submit", status: http.StatusUnauthorized, want: document.RenditionErrorAuthentication},
		{name: "submit 429", operation: "submit", status: http.StatusTooManyRequests, want: document.RenditionErrorRateLimited},
		{name: "submit 408", operation: "submit", status: http.StatusRequestTimeout, want: document.RenditionErrorAmbiguousSubmission},
		{name: "submit 503", operation: "submit", status: http.StatusServiceUnavailable, want: document.RenditionErrorAmbiguousSubmission},
		{name: "submit 404", operation: "submit", status: http.StatusNotFound, want: document.RenditionErrorMalformedEvidence},
		{name: "submit 400", operation: "submit", status: http.StatusBadRequest, want: document.RenditionErrorPolicyRejected},
		{name: "submit 413", operation: "submit", status: http.StatusRequestEntityTooLarge, want: document.RenditionErrorPolicyRejected},
		{name: "submit 415", operation: "submit", status: http.StatusUnsupportedMediaType, want: document.RenditionErrorUnsupportedInput},
		{name: "submit 422", operation: "submit", status: http.StatusUnprocessableEntity, want: document.RenditionErrorPolicyRejected},
		{name: "poll 404", operation: "poll", status: http.StatusNotFound, want: document.RenditionErrorUnknownJob},
		{name: "poll 410", operation: "poll", status: http.StatusGone, want: document.RenditionErrorUnknownJob},
		{name: "result 404", operation: "result", status: http.StatusNotFound, want: document.RenditionErrorUnknownJob},
		{name: "result 410", operation: "result", status: http.StatusGone, want: document.RenditionErrorUnknownJob},
		{name: "oversized submit 401", operation: "submit", status: http.StatusUnauthorized, want: document.RenditionErrorAuthentication, maxBytes: 8},
		{name: "oversized submit 429", operation: "submit", status: http.StatusTooManyRequests, want: document.RenditionErrorRateLimited, maxBytes: 8},
		{name: "oversized submit 503", operation: "submit", status: http.StatusServiceUnavailable, want: document.RenditionErrorAmbiguousSubmission, maxBytes: 8},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				fixture := newFixture(t, "pdf", "application/pdf", "status.pdf", []byte("synthetic PDF bytes"))
				origin, httpClient := inMemoryServer(t, http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
					if testCase.operation == "submit" && request.URL.Path == convertPath ||
						testCase.operation == "poll" && request.URL.Path == pollPath+"status" ||
						testCase.operation == "result" && request.URL.Path == resultPath+"status" {
						response.Header().Set("Content-Type", "text/html")
						response.WriteHeader(testCase.status)
						_, err := io.WriteString(response, "provider-private-body")
						assert.NoError(t, err)
						return
					}
					switch request.URL.Path {
					case convertPath:
						if testCase.operation == "poll" {
							writeJSON(t, response, doclingTask("status", "pending"))
						} else {
							writeJSON(t, response, doclingTask("status", "success"))
						}
					default:
						http.NotFound(response, request)
					}
				}))
				client := newClient(t, origin, fixture.descriptor, nil, httpClient)
				if testCase.maxBytes != 0 {
					client = newClientWithBounds(t, origin, fixture.descriptor, nil, httpClient, testCase.maxBytes)
				}
				_, err := document.RenderRendition(t.Context(), client, fixture.upload(), fixture.authorization)
				require.Error(t, err)
				providerErr, ok := errors.AsType[*document.RenditionProviderError](err)
				require.True(t, ok)
				assert.Equal(t, testCase.want, providerErr.Code())
				assert.NotContains(t, err.Error(), "provider-private-body")
			})
		})
	}
}

type offlineResolver struct{}

func (offlineResolver) LookupNetIP(context.Context, string, string) ([]netip.Addr, error) {
	return nil, &net.DNSError{Err: "lookup failed", IsTemporary: true}
}

func TestClientRetriesUnsentUpload(t *testing.T) {
	transport, err := providerhttp.NewTransport(providerhttp.EgressPolicy{
		Scheme: "https", Host: "offline.invalid", Port: 443, ProxyMode: providerhttp.ProxyDisabled,
		AllowedCIDRs: []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")},
	}, offlineResolver{})
	require.NoError(t, err)
	fixture := newFixture(t, "pdf", "application/pdf", "offline.pdf", []byte("synthetic PDF bytes"))
	client := newClient(t, "https://offline.invalid", fixture.descriptor, nil, &http.Client{Transport: transport})
	_, err = document.RenderRendition(t.Context(), client, fixture.upload(), fixture.authorization)
	var failure *document.RenditionProviderError
	require.ErrorAs(t, err, &failure)
	assert.Equal(t, document.RenditionErrorCapacity, failure.Code())
}

func TestClientRetriesUnsentUploadWithDefaultTransport(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	server.Close()
	fixture := newFixture(t, "pdf", "application/pdf", "offline.pdf", []byte("synthetic PDF bytes"))
	client := newClient(t, server.URL, fixture.descriptor, nil, &http.Client{})
	_, err := document.RenderRendition(t.Context(), client, fixture.upload(), fixture.authorization)
	var failure *document.RenditionProviderError
	require.ErrorAs(t, err, &failure)
	assert.Equal(t, document.RenditionErrorCapacity, failure.Code())
}

func TestClientTreatsLostUploadReplyAsAmbiguousSubmission(t *testing.T) {
	fixture := newFixture(t, "pdf", "application/pdf", "ambiguous.pdf", []byte("synthetic PDF bytes"))
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, request *http.Request) {
		_, err := io.Copy(io.Discard, request.Body)
		assert.NoError(t, err)
		panic(http.ErrAbortHandler)
	}))
	defer server.Close()
	client := newClient(t, server.URL, fixture.descriptor, nil, server.Client())
	_, err := document.RenderRendition(t.Context(), client, fixture.upload(), fixture.authorization)
	var failure *document.RenditionProviderError
	require.ErrorAs(t, err, &failure)
	assert.Equal(t, document.RenditionErrorAmbiguousSubmission, failure.Code())
}

func TestClientTreatsFailedUploadTransportAsAmbiguousSubmission(t *testing.T) {
	fixture := newFixture(t, "pdf", "application/pdf", "ambiguous.pdf", []byte("synthetic PDF bytes"))
	var consumed atomic.Bool
	client := newClient(t, "http://127.0.0.1", fixture.descriptor, nil, &http.Client{Transport: mediatest.RoundTripFunc(func(request *http.Request) (*http.Response, error) {
		_, err := io.Copy(io.Discard, request.Body)
		require.NoError(t, err)
		consumed.Store(true)
		return nil, errors.New("synthetic upload transport failure")
	})})
	_, err := document.RenderRendition(t.Context(), client, fixture.upload(), fixture.authorization)
	require.Error(t, err)
	providerErr, ok := errors.AsType[*document.RenditionProviderError](err)
	require.True(t, ok)
	assert.Equal(t, document.RenditionErrorAmbiguousSubmission, providerErr.Code())
	assert.True(t, consumed.Load())
}

func TestClientTreatsInFlightSubmissionDeadlinesAsAmbiguous(t *testing.T) {
	for _, testCase := range []struct {
		name               string
		authorizationLimit bool
	}{
		{name: "operation timeout"},
		{name: "authorization expiry", authorizationLimit: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			fixture := newFixture(t, "pdf", "application/pdf", "ambiguous.pdf", []byte("synthetic PDF bytes"))
			now := time.Now()
			synctest.Test(t, func(t *testing.T) {
				time.Sleep(time.Until(now))
				client := newClient(t, "http://127.0.0.1", fixture.descriptor, nil, &http.Client{Transport: mediatest.RoundTripFunc(func(request *http.Request) (*http.Response, error) {
					_, err := io.Copy(io.Discard, request.Body)
					require.NoError(t, err)
					<-request.Context().Done()
					return nil, request.Context().Err()
				})})
				if testCase.authorizationLimit {
					fixture.authorization.ExpiresAt = time.Now().UTC().Add(25 * time.Millisecond).Format(providerutil.TimestampForm)
				} else {
					client.totalTimeout = 25 * time.Millisecond
				}

				_, err := client.Render(t.Context(), fixture.upload(), fixture.authorization)
				require.Error(t, err)
				providerErr, ok := errors.AsType[*document.RenditionProviderError](err)
				require.True(t, ok)
				assert.Equal(t, document.RenditionErrorAmbiguousSubmission, providerErr.Code())
			})
		})
	}
}

func TestClientClassifiesTotalTimeoutBySubmissionState(t *testing.T) {
	t.Run("before submission", func(t *testing.T) {
		fixture := newFixture(t, "pdf", "application/pdf", "timeout.pdf", []byte("synthetic PDF bytes"))
		now := time.Now()
		synctest.Test(t, func(t *testing.T) {
			time.Sleep(time.Until(now))
			var requests atomic.Int64
			client := newClient(t, "http://127.0.0.1", fixture.descriptor, nil, handlerClient(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
				requests.Add(1)
			})))
			client.totalTimeout = 25 * time.Millisecond
			upload := slowUpload(fixture, 50*time.Millisecond)

			_, err := client.Render(t.Context(), upload, fixture.authorization)
			require.Error(t, err)
			providerErr, ok := errors.AsType[*document.RenditionProviderError](err)
			require.True(t, ok)
			assert.Equal(t, document.RenditionErrorCapacity, providerErr.Code())
			assert.Zero(t, requests.Load())
		})
	})

	t.Run("after submission", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			fixture := newFixture(t, "pdf", "application/pdf", "timeout.pdf", []byte("synthetic PDF bytes"))
			var submits, polls atomic.Int64
			origin, httpClient := inMemoryServer(t, http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
				switch request.URL.Path {
				case convertPath:
					submits.Add(1)
					writeJSON(t, response, doclingTask("timeout", "pending"))
				case pollPath + "timeout":
					polls.Add(1)
				default:
					http.NotFound(response, request)
				}
			}))
			client := newClient(t, origin, fixture.descriptor, nil, httpClient)
			client.totalTimeout = 25 * time.Millisecond
			client.pollInterval = 50 * time.Millisecond

			_, err := client.Render(t.Context(), fixture.upload(), fixture.authorization)
			require.Error(t, err)
			providerErr, ok := errors.AsType[*document.RenditionProviderError](err)
			require.True(t, ok)
			assert.Equal(t, document.RenditionErrorAmbiguousSubmission, providerErr.Code())
			assert.Equal(t, int64(1), submits.Load())
			assert.Zero(t, polls.Load())
		})
	})
}

func TestClientTreatsUnreadableSuccessfulSubmissionAsAmbiguous(t *testing.T) {
	fixture := newFixture(t, "pdf", "application/pdf", "ambiguous.pdf", []byte("synthetic PDF bytes"))
	for _, testCase := range []struct {
		name        string
		contentType string
		body        string
	}{
		{name: "invalid content type", contentType: "text/plain", body: "accepted"},
		{name: "malformed task", contentType: "application/json", body: "{"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, _ *http.Request) {
				response.Header().Set("Content-Type", testCase.contentType)
				response.WriteHeader(http.StatusAccepted)
				_, err := io.WriteString(response, testCase.body)
				assert.NoError(t, err)
			}))
			t.Cleanup(server.Close)

			client := newClient(t, server.URL, fixture.descriptor, nil, http.DefaultClient)
			_, err := document.RenderRendition(t.Context(), client, fixture.upload(), fixture.authorization)
			require.Error(t, err)
			providerErr, ok := errors.AsType[*document.RenditionProviderError](err)
			require.True(t, ok)
			assert.Equal(t, document.RenditionErrorAmbiguousSubmission, providerErr.Code())
			causeErr, ok := errors.AsType[*document.RenditionProviderError](errors.Unwrap(providerErr))
			require.True(t, ok)
			assert.Equal(t, document.RenditionErrorMalformedEvidence, causeErr.Code())
		})
	}
}

func TestClientRecoversKnownTaskWithoutResubmitting(t *testing.T) {
	for _, testCase := range []struct {
		name string
		path string
	}{
		{name: "poll", path: pollPath + "recovery"},
		{name: "result", path: resultPath + "recovery"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				fixture := newFixture(t, "pdf", "application/pdf", "recovery.pdf", []byte("synthetic PDF bytes"))
				var submits, failures atomic.Int64
				origin, httpClient := inMemoryServer(t, http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
					switch request.URL.Path {
					case convertPath:
						submits.Add(1)
						if testCase.name == "poll" {
							writeJSON(t, response, doclingTask("recovery", "pending"))
						} else {
							writeJSON(t, response, doclingTask("recovery", "success"))
						}
					case testCase.path:
						if failures.Add(1) == 1 {
							response.WriteHeader(http.StatusServiceUnavailable)
							return
						}
						if testCase.name == "poll" {
							writeJSON(t, response, doclingTask("recovery", "success"))
						} else {
							writeJSON(t, response, doclingResultResponse(fixture.metadata.Filename, "# recovery\n", []any{
								map[string]any{"text": "page", "prov": []any{map[string]any{"page_no": 1}}},
							}))
						}
					case resultPath + "recovery":
						writeJSON(t, response, doclingResultResponse(fixture.metadata.Filename, "# recovery\n", []any{
							map[string]any{"text": "page", "prov": []any{map[string]any{"page_no": 1}}},
						}))
					default:
						http.NotFound(response, request)
					}
				}))
				client := newClient(t, origin, fixture.descriptor, nil, httpClient)
				mustRender(t, client, fixture.upload(), fixture.authorization)
				assert.Equal(t, int64(1), submits.Load())
				assert.Equal(t, int64(2), failures.Load())
			})
		})
	}
}

func TestClientReturnsAmbiguousSubmissionWhenKnownTaskRecoveryExhausts(t *testing.T) {
	for _, testCase := range []struct {
		name       string
		pollStatus int
	}{
		{name: "transient failures", pollStatus: http.StatusServiceUnavailable},
		{name: "still pending", pollStatus: http.StatusOK},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				fixture := newFixture(t, "pdf", "application/pdf", "recovery.pdf", []byte("synthetic PDF bytes"))
				origin, httpClient := inMemoryServer(t, http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
					switch request.URL.Path {
					case convertPath:
						writeJSON(t, response, doclingTask("recovery", "pending"))
					case pollPath + "recovery":
						if testCase.pollStatus == http.StatusOK {
							writeJSON(t, response, doclingTask("recovery", "pending"))
						} else {
							response.WriteHeader(testCase.pollStatus)
						}
					default:
						http.NotFound(response, request)
					}
				}))
				client := newClient(t, origin, fixture.descriptor, nil, httpClient)
				_, err := document.RenderRendition(t.Context(), client, fixture.upload(), fixture.authorization)
				require.Error(t, err)
				providerErr, ok := errors.AsType[*document.RenditionProviderError](err)
				require.True(t, ok)
				assert.Equal(t, document.RenditionErrorAmbiguousSubmission, providerErr.Code())
			})
		})
	}
}

func TestClientReceiptCountsEveryResponseBodyAndRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fixture := newFixture(t, "pdf", "application/pdf", "usage.pdf", []byte("synthetic PDF bytes"))
		var outputBytes atomic.Int64
		var polls atomic.Int64
		writeCountedJSON := func(t *testing.T, response http.ResponseWriter, value any) {
			t.Helper()
			body, err := json.Marshal(value)
			require.NoError(t, err)
			body = append(body, '\n')
			outputBytes.Add(int64(len(body)))
			response.Header().Set("Content-Type", "application/json")
			_, err = response.Write(body)
			require.NoError(t, err)
		}
		origin, httpClient := inMemoryServer(t, http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
			switch request.URL.Path {
			case convertPath:
				writeCountedJSON(t, response, doclingTask("usage", "pending"))
			case pollPath + "usage":
				if polls.Add(1) == 1 {
					body := []byte("temporary provider body")
					outputBytes.Add(int64(len(body)))
					response.WriteHeader(http.StatusServiceUnavailable)
					_, err := response.Write(body)
					assert.NoError(t, err)
					return
				}
				writeCountedJSON(t, response, doclingTask("usage", "success"))
			case resultPath + "usage":
				writeCountedJSON(t, response, doclingResultResponse(fixture.metadata.Filename, "# usage\n", []any{
					map[string]any{"text": "page", "prov": []any{map[string]any{"page_no": 1}}},
				}))
			default:
				http.NotFound(response, request)
			}
		}))
		client := newClient(t, origin, fixture.descriptor, nil, httpClient)
		result := mustRender(t, client, fixture.upload(), fixture.authorization)
		assert.Equal(t, int64(4), result.Receipt.Usage.Requests)
		assert.Equal(t, int64(1), result.Receipt.Usage.Retries)
		assert.Equal(t, outputBytes.Load(), result.Receipt.Usage.OutputBytes)
	})
}

type readerFunc func([]byte) (int, error)

func (function readerFunc) Read(buffer []byte) (int, error) {
	return function(buffer)
}

// slowUpload delays each read until delay passes or the client interrupts the
// upload by closing it. The upload holds its lock across a read, so a read
// that ignored the interrupt would keep a synctest bubble from ever idling.
func slowUpload(fixture fixture, delay time.Duration) *testUpload {
	source := bytes.NewReader(fixture.source)
	interrupted := make(chan struct{})
	var interruptOnce sync.Once
	return &testUpload{
		Reader: readerFunc(func(buffer []byte) (int, error) {
			select {
			case <-time.After(delay):
				return source.Read(buffer)
			case <-interrupted:
				return 0, errors.New("synthetic interrupted read")
			}
		}),
		metadata: fixture.metadata,
		close: func() error {
			interruptOnce.Do(func() { close(interrupted) })
			return nil
		},
	}
}

// inMemoryServer serves handler on Go's in-memory test network. Inside a
// synctest bubble, poll intervals, retry delays, and deadlines then elapse on
// the bubble's fake clock instead of the real one.
func inMemoryServer(t *testing.T, handler http.Handler) (string, *http.Client) {
	t.Helper()
	server := httptest.NewTestServer(t, handler)
	client := server.Client()
	return server.URL, client
}

// handlerClient serves requests in memory, so a test can run in a synctest
// bubble that a real listener would never let go idle.
func handlerClient(handler http.Handler) *http.Client {
	return &http.Client{Transport: mediatest.RoundTripFunc(func(request *http.Request) (*http.Response, error) {
		if request.Body != nil {
			if _, err := io.Copy(io.Discard, request.Body); err != nil {
				return nil, fmt.Errorf("draining synthetic request: %w", err)
			}
			if err := request.Body.Close(); err != nil {
				return nil, fmt.Errorf("closing synthetic request: %w", err)
			}
		}
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)
		return recorder.Result(), nil
	})}
}

func TestClientHandlesPartialSuccessAndSanitizesTerminalFailures(t *testing.T) {
	fixture := newFixture(t, "pdf", "application/pdf", "report.pdf", []byte("synthetic PDF bytes"))
	t.Run("partial success", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
			switch request.URL.Path {
			case convertPath:
				writeJSON(t, response, doclingTask("partial", "partial_success"))
			case resultPath + "partial":
				writeJSON(t, response, doclingResultResponse(fixture.metadata.Filename, "# report\n", []any{
					map[string]any{"text": "page", "prov": []any{map[string]any{"page_no": 1}}},
				}, withResultErrors([]any{map[string]any{"page_no": 1}})))
			default:
				http.NotFound(response, request)
			}
		}))
		t.Cleanup(server.Close)
		client := newClient(t, server.URL, fixture.descriptor, nil, http.DefaultClient)
		result := mustRender(t, client, fixture.upload(), fixture.authorization)
		assert.Equal(t, document.EvidencePartial, result.Evidence.Completeness)
		assert.Contains(t, result.Receipt.Warnings, "partial_success")
		require.NotEmpty(t, result.Evidence.Units[0].Omissions)
	})
	t.Run("partial success result wrapper", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
			switch request.URL.Path {
			case convertPath:
				writeJSON(t, response, doclingTask("wrapper-partial", "success"))
			case resultPath + "wrapper-partial":
				writeJSON(t, response, doclingResultResponse("report.pdf", "# report\n", []any{
					map[string]any{"text": "page", "prov": []any{map[string]any{"page_no": 1}}},
				}, withResultStatus("partial_success"), withResultErrors([]any{map[string]any{"page_no": 1}})))
			default:
				http.NotFound(response, request)
			}
		}))
		t.Cleanup(server.Close)
		client := newClient(t, server.URL, fixture.descriptor, nil, http.DefaultClient)
		result := mustRender(t, client, fixture.upload(), fixture.authorization)
		assert.Equal(t, document.EvidencePartial, result.Evidence.Completeness)
		assert.Contains(t, result.Receipt.Warnings, "partial_success")
		require.NotEmpty(t, result.Evidence.Units[0].Omissions)
	})
	for _, testCase := range []struct {
		status string
		want   document.RenditionErrorCode
	}{
		{status: "failure", want: document.RenditionErrorMalformedEvidence},
		{status: "skipped", want: document.RenditionErrorUnsupportedInput},
	} {
		t.Run(testCase.status, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
				writeJSON(t, response, map[string]any{
					"task_id": "terminal", "task_type": "convert", "task_status": testCase.status,
					"errors": []string{"provider-body-secret"},
				})
			}))
			t.Cleanup(server.Close)
			client := newClient(t, server.URL, fixture.descriptor, nil, http.DefaultClient)
			_, err := client.Render(t.Context(), fixture.upload(), fixture.authorization)
			require.Error(t, err)
			providerErr, ok := errors.AsType[*document.RenditionProviderError](err)
			require.True(t, ok)
			assert.Equal(t, testCase.want, providerErr.Code())
			assert.NotContains(t, err.Error(), "provider-body-secret")
		})
	}
}

func TestClientPublishesPartialEvidenceOnlyForExactPDFPageOmissions(t *testing.T) {
	fixture := newFixture(t, "pdf", "application/pdf", "partial.pdf", []byte("synthetic PDF bytes"))
	for _, testCase := range []struct {
		name    string
		family  string
		errors  []any
		wantErr bool
	}{
		{name: "exact page omission", errors: []any{map[string]any{"page_no": 1, "message": "private"}, map[string]any{"page_no": 1}}},
		{name: "no errors", wantErr: true},
		{name: "document scoped error", errors: []any{map[string]any{"message": "private"}}, wantErr: true},
		{name: "unknown page", errors: []any{map[string]any{"page_no": 3}}, wantErr: true},
		{name: "non PDF", family: "text", errors: []any{map[string]any{"page_no": 1}}, wantErr: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			candidate := fixture
			if testCase.family != "" {
				candidate = newFixture(t, testCase.family, "text/plain", "partial.txt", []byte("synthetic text bytes"))
			}
			server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
				switch request.URL.Path {
				case convertPath:
					writeJSON(t, response, doclingTask("partial", "partial_success"))
				case resultPath + "partial":
					writeJSON(t, response, doclingResultResponse(candidate.metadata.Filename, "# partial\n", []any{
						map[string]any{"text": "one", "prov": []any{map[string]any{"page_no": 1}}},
					}, withResultErrors(testCase.errors)))
				default:
					http.NotFound(response, request)
				}
			}))
			t.Cleanup(server.Close)
			client := newClient(t, server.URL, candidate.descriptor, nil, http.DefaultClient)
			result, err := document.RenderRendition(t.Context(), client, candidate.upload(), candidate.authorization)
			if testCase.wantErr {
				require.Error(t, err)
				providerErr, ok := errors.AsType[*document.RenditionProviderError](err)
				require.True(t, ok)
				assert.Equal(t, document.RenditionErrorMalformedEvidence, providerErr.Code())
				return
			}
			require.NoError(t, err)
			assert.Equal(t, document.EvidencePartial, result.Evidence.Completeness)
			assert.Empty(t, result.Evidence.Omissions)
			require.Len(t, result.Evidence.Units[0].Omissions, 1)
			assert.Equal(t, "provider_output", result.Evidence.Units[0].Omissions[0].Field)
			assert.Empty(t, result.Evidence.Units[1].Omissions)
		})
	}
}

func TestClientRejectsResultWrapperIdentityAndStatusFailures(t *testing.T) {
	fixture := newFixture(t, "pdf", "application/pdf", "report.pdf", []byte("synthetic PDF bytes"))
	for _, testCase := range []struct {
		name   string
		result map[string]any
		want   document.RenditionErrorCode
	}{
		{name: "missing wrapper filename", result: doclingResultResponse("", "# report\n", nil), want: document.RenditionErrorPolicyRejected},
		{name: "conflicting inner filename", result: doclingResultResponseWithInnerFilename("report.pdf", "other.pdf", "# report\n", nil), want: document.RenditionErrorPolicyRejected},
		{name: "failed wrapper status", result: doclingResultResponse("report.pdf", "# report\n", nil, withResultStatus("failure")), want: document.RenditionErrorMalformedEvidence},
		{name: "success with errors", result: doclingResultResponse("report.pdf", "# report\n", nil, withResultErrors([]any{map[string]any{"message": "private"}})), want: document.RenditionErrorMalformedEvidence},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
				switch request.URL.Path {
				case convertPath:
					writeJSON(t, response, doclingTask("wrapper", "success"))
				case resultPath + "wrapper":
					writeJSON(t, response, testCase.result)
				default:
					http.NotFound(response, request)
				}
			}))
			t.Cleanup(server.Close)
			client := newClient(t, server.URL, fixture.descriptor, nil, http.DefaultClient)
			_, err := client.Render(t.Context(), fixture.upload(), fixture.authorization)
			require.Error(t, err)
			providerErr, ok := errors.AsType[*document.RenditionProviderError](err)
			require.True(t, ok)
			assert.Equal(t, testCase.want, providerErr.Code())
		})
	}
}

func TestClientRejectsInvalidUTF8ResultJSON(t *testing.T) {
	fixture := newFixture(t, "pdf", "application/pdf", "report.pdf", []byte("synthetic PDF bytes"))
	result := doclingResultResponse(fixture.metadata.Filename, "# report\n", []any{
		map[string]any{"text": "invalid-marker", "prov": []any{map[string]any{"page_no": 1}}},
	})
	body, err := json.Marshal(result)
	require.NoError(t, err)
	body = bytes.Replace(body, []byte("invalid-marker"), []byte{'i', 'n', 'v', 'a', 'l', 'i', 'd', 0xff}, 1)
	require.False(t, utf8.Valid(body))

	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case convertPath:
			writeJSON(t, response, doclingTask("invalid-utf8", "success"))
		case resultPath + "invalid-utf8":
			response.Header().Set("Content-Type", "application/json")
			_, writeErr := response.Write(body)
			assert.NoError(t, writeErr)
		default:
			http.NotFound(response, request)
		}
	}))
	t.Cleanup(server.Close)
	client := newClient(t, server.URL, fixture.descriptor, nil, http.DefaultClient)

	_, err = document.RenderRendition(t.Context(), client, fixture.upload(), fixture.authorization)
	require.Error(t, err)
	providerErr, ok := errors.AsType[*document.RenditionProviderError](err)
	require.True(t, ok)
	assert.Equal(t, document.RenditionErrorMalformedEvidence, providerErr.Code())
}

func TestMapEvidenceOnlyClaimsEstablishedNaturalProvenance(t *testing.T) {
	raw, err := json.Marshal(map[string]any{
		"schema_name": "DoclingDocument", "version": "1.7.0",
		"pages": map[string]any{"1": map[string]any{}},
		"texts": []any{map[string]any{"text": "one", "prov": []any{map[string]any{"page_no": 1}}}},
	})
	require.NoError(t, err)
	for _, testCase := range []struct {
		family string
		usable bool
		kind   document.EvidenceUnitKind
	}{
		{family: "pdf", usable: true, kind: document.EvidenceUnitPage},
		{family: "word"}, {family: "presentation"}, {family: "spreadsheet"},
		{family: "ebook"}, {family: "structured"}, {family: "source"}, {family: "text"}, {family: "mail"},
	} {
		t.Run(testCase.family, func(t *testing.T) {
			evidence, _, usable := mapEvidence(raw, testCase.family, 1, false)
			assert.Equal(t, testCase.usable, usable)
			if usable {
				assert.Equal(t, testCase.kind, evidence.UnitKind)
				assert.Equal(t, document.EvidenceLocatorPage, evidence.Units[0].Locator.Kind)
			}
		})
	}
}

func TestClientPreservesPartialPageEvidence(t *testing.T) {
	fixture := newFixture(t, "pdf", "application/pdf", "partial.pdf", []byte("synthetic PDF bytes"))
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/v1/convert/file/async":
			writeJSON(t, response, doclingTask("partial", "success"))
		case "/v1/result/partial":
			writeJSON(t, response, doclingResultResponse(fixture.metadata.Filename, "# partial\n", []any{
				map[string]any{"text": "page one", "prov": []any{map[string]any{"page_no": 1}}},
				map[string]any{"text": "unlocated"},
			}))
		default:
			http.NotFound(response, request)
		}
	}))
	t.Cleanup(server.Close)

	client := newClient(t, server.URL, fixture.descriptor, nil, http.DefaultClient)
	result := mustRender(t, client, fixture.upload(), fixture.authorization)
	assert.Equal(t, document.EvidenceDegradedProvenance, result.Evidence.Completeness)
	require.Len(t, result.Evidence.Omissions, 1)
}

func TestClientRejectsReservedDocbankFrontmatter(t *testing.T) {
	fixture := newFixture(t, "word", "application/vnd.openxmlformats-officedocument.wordprocessingml.document", "notes.docx", []byte("synthetic DOCX bytes"))
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/v1/convert/file/async":
			writeJSON(t, response, doclingTask("drift", "success"))
		case "/v1/result/drift":
			writeRecordedJSON(t, response, recordedSchemaDriftResponse)
		default:
			http.NotFound(response, request)
		}
	}))
	t.Cleanup(server.Close)

	client := newClient(t, server.URL, fixture.descriptor, nil, http.DefaultClient)
	_, err := document.RenderRendition(t.Context(), client, fixture.upload(), fixture.authorization)
	require.Error(t, err)
	providerErr, ok := errors.AsType[*document.RenditionProviderError](err)
	require.True(t, ok)
	assert.Equal(t, document.RenditionErrorMalformedEvidence, providerErr.Code())
}

func TestClientFallsBackToDegradedMarkdownWhenStructuredTextIsBlank(t *testing.T) {
	fixture := newFixture(t, "pdf", "application/pdf", "blank.pdf", []byte("synthetic PDF bytes"))
	response := doclingResultResponse(fixture.metadata.Filename, "# Table only\n", []any{})
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case convertPath:
			writeJSON(t, writer, doclingTask("blank", "success"))
		case resultPath + "blank":
			writeJSON(t, writer, response)
		default:
			http.NotFound(writer, request)
		}
	}))
	t.Cleanup(server.Close)

	client := newClient(t, server.URL, fixture.descriptor, nil, http.DefaultClient)
	result := mustRender(t, client, fixture.upload(), fixture.authorization)
	assert.Equal(t, document.EvidenceDegradedProvenance, result.Evidence.Completeness)
	assert.Equal(t, document.EvidenceUnitGeneric, result.Evidence.UnitKind)
	assert.Equal(t, "# Table only\n", result.Evidence.Units[0].Text)
	assert.Empty(t, result.Artifacts)
}

func TestClientRejectsMismatchedReturnedFilenameAndOversizedResult(t *testing.T) {
	fixture := newFixture(t, "pdf", "application/pdf", "identity.pdf", []byte("synthetic PDF bytes"))
	for _, testCase := range []struct {
		name   string
		result any
		want   document.RenditionErrorCode
	}{
		{
			name: "returned filename", result: doclingResultResponse("substituted.pdf", "# report\n", []any{
				map[string]any{"text": "page", "prov": []any{map[string]any{"page_no": 1}}},
			}), want: document.RenditionErrorPolicyRejected,
		},
		{
			name: "oversized response", result: strings.Repeat("x", 4097), want: document.RenditionErrorMalformedEvidence,
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
				switch request.URL.Path {
				case "/v1/convert/file/async":
					writeJSON(t, response, doclingTask("bad", "success"))
				case "/v1/result/bad":
					if body, ok := testCase.result.(string); ok {
						response.Header().Set("Content-Type", "application/json")
						_, err := io.WriteString(response, body)
						assert.NoError(t, err)
						return
					}
					writeJSON(t, response, testCase.result)
				default:
					http.NotFound(response, request)
				}
			}))
			t.Cleanup(server.Close)
			client := newClientWithBounds(t, server.URL, fixture.descriptor, nil, http.DefaultClient, 4096)
			_, err := client.Render(t.Context(), fixture.upload(), fixture.authorization)
			require.Error(t, err)
			providerErr, ok := errors.AsType[*document.RenditionProviderError](err)
			require.True(t, ok)
			assert.Equal(t, testCase.want, providerErr.Code())
		})
	}
}

func TestClientBoundsResultResponseByAuthorization(t *testing.T) {
	fixture := newFixture(t, "pdf", "application/pdf", "bounded.pdf", []byte("synthetic PDF bytes"))
	fixture.authorization.MaxTotalResultBytes = 4096
	result := doclingResultResponse(fixture.metadata.Filename, "# report\n", []any{
		map[string]any{"text": "page", "prov": []any{map[string]any{"page_no": 1}}},
	})
	documentResult, ok := result["document"].(map[string]any)
	require.True(t, ok)
	documentResult["html_content"] = strings.Repeat("x", 4096)
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case convertPath:
			writeJSON(t, response, doclingTask("bounded", "success"))
		case resultPath + "bounded":
			writeJSON(t, response, result)
		default:
			http.NotFound(response, request)
		}
	}))
	t.Cleanup(server.Close)

	client := newClientWithBounds(t, server.URL, fixture.descriptor, nil, http.DefaultClient, 8192)
	_, err := document.RenderRendition(t.Context(), client, fixture.upload(), fixture.authorization)
	require.Error(t, err)
	providerErr, ok := errors.AsType[*document.RenditionProviderError](err)
	require.True(t, ok)
	assert.Equal(t, document.RenditionErrorMalformedEvidence, providerErr.Code())
}

func TestClientClonesHTTPClientAndRefusesRedirects(t *testing.T) {
	fixture := newFixture(t, "pdf", "application/pdf", "redirect.pdf", []byte("synthetic PDF bytes"))
	jar, err := cookiejar.New(nil)
	require.NoError(t, err)
	base := &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return nil }}
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/v1/convert/file/async" {
			http.Redirect(response, request, "/elsewhere", http.StatusFound)
			return
		}
		http.NotFound(response, request)
	}))
	t.Cleanup(server.Close)

	client := newClient(t, server.URL, fixture.descriptor, nil, base)
	assert.Nil(t, client.executor.HTTP.Jar)
	_, err = client.Render(t.Context(), fixture.upload(), fixture.authorization)
	require.Error(t, err)
	providerErr, ok := errors.AsType[*document.RenditionProviderError](err)
	require.True(t, ok)
	assert.Equal(t, document.RenditionErrorMalformedEvidence, providerErr.Code())
}

func TestClientAcceptanceSyntheticUpload(t *testing.T) {
	fixture := newFixture(t, "text", "text/plain", "synthetic-acceptance.txt", []byte("Synthetic Docling acceptance document.\n"))
	client := acceptanceClient(t, fixture)
	result := mustRender(t, client, fixture.upload(), fixture.authorization)
	assert.Equal(t, fixture.authorization.SourceSHA256, result.Receipt.SourceSHA256)
	assert.NotEmpty(t, result.Evidence.Units)
}

// TestClientAcceptancePageRange checks the Docling Serve behavior page ranges
// rely on: repeated page_range form fields select pages, results keep original
// page numbers, and a range past the last page is not silently truncated.
func TestClientAcceptancePageRange(t *testing.T) {
	var source bytes.Buffer
	offsets := []int{}
	object := func(body string) {
		offsets = append(offsets, source.Len())
		fmt.Fprintf(&source, "%d 0 obj\n%s\nendobj\n", len(offsets), body)
	}
	source.WriteString("%PDF-1.4\n")
	object("<< /Type /Catalog /Pages 2 0 R >>")
	object("<< /Type /Pages /Kids [4 0 R 6 0 R 8 0 R] /Count 3 >>")
	object("<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>")
	for page := 1; page <= 3; page++ {
		object(fmt.Sprintf("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 3 0 R >> >> /Contents %d 0 R >>", len(offsets)+2))
		content := fmt.Sprintf("BT /F1 24 Tf 72 720 Td (Synthetic range page %d) Tj ET", page)
		object(fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(content), content))
	}
	xref := source.Len()
	fmt.Fprintf(&source, "xref\n0 %d\n0000000000 65535 f \n", len(offsets)+1)
	for _, offset := range offsets {
		fmt.Fprintf(&source, "%010d 00000 n \n", offset)
	}
	fmt.Fprintf(&source, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(offsets)+1, xref)

	fixture := newFixture(t, "pdf", "application/pdf", "synthetic-range.pdf", source.Bytes())
	fixture.authorization.MaxArtifactBytes = 1 << 20
	fixture.authorization.MaxProviderMarkdownBytes = 1 << 20
	fixture.authorization.MaxTotalResultBytes = 4 << 20
	client := acceptanceClient(t, fixture)

	result, err := client.RenderPageRange(t.Context(), fixture.upload(), fixture.authorization, PageRange{First: 2, Last: 3})
	require.NoError(t, err)
	assert.Equal(t, document.EvidencePartial, result.Evidence.Completeness)
	require.Len(t, result.Evidence.Units, 2)
	for index, page := range []int64{2, 3} {
		unit := result.Evidence.Units[index]
		assert.Equal(t, page, unit.Locator.Start)
		assert.Equal(t, page, unit.Locator.End)
		assert.Contains(t, unit.Text, fmt.Sprintf("Synthetic range page %d", page))
	}
	assert.NotContains(t, string(result.ProviderMarkdown), "Synthetic range page 1")

	_, err = client.RenderPageRange(t.Context(), fixture.upload(), fixture.authorization, PageRange{First: 2, Last: 4})
	require.Error(t, err)
	assert.False(t, document.IsRenditionProviderErrorRetryable(err))
}

// acceptanceClient connects to the operator-controlled Docling Serve endpoint
// named by DOCLING_ACCEPTANCE_URL, skipping the test when it is unset.
func acceptanceClient(t *testing.T, fixture fixture) *Client {
	t.Helper()
	origin := os.Getenv("DOCLING_ACCEPTANCE_URL")
	if origin == "" {
		t.Skip("set DOCLING_ACCEPTANCE_URL to run against an operator-controlled Docling Serve endpoint")
	}
	var secrets SecretResolver
	if apiKey := os.Getenv("DOCLING_ACCEPTANCE_API_KEY"); apiKey != "" {
		secrets = mediatest.Secrets{"docling-api": apiKey}
	}
	binding := ""
	if secrets != nil {
		binding = "docling-api"
	}
	client, err := New(Profile{
		Origin: origin, Descriptor: fixture.descriptor, SecretBinding: binding,
		RequestTimeout: 30 * time.Second, TotalTimeout: 10 * time.Minute, PollInterval: time.Second,
		MaxPollAttempts: 300, MaxResponseBytes: 64 << 20, MaxDocumentBytes: 1 << 20,
	}, secrets, http.DefaultClient)
	require.NoError(t, err)
	return client
}

type fixture struct {
	descriptor    document.RenditionDescriptor
	metadata      document.AuthorizedUploadMetadata
	authorization document.RenditionAuthorization
	source        []byte
}

func newFixture(t *testing.T, family, mediaType, filename string, source []byte) fixture {
	t.Helper()
	descriptor, err := document.NewRenditionDescriptor(document.RenditionDescriptor{
		ID: "docling.serve-v1", ContractVersion: document.RenditionProviderContractVersion,
		PolicyFingerprint: strings.Repeat("1", 64), TrustBoundary: document.RenditionTrustOperatorNetwork,
		SupportedFormats: []document.RenditionFormatCapability{
			{MediaFamily: "pdf", MediaType: "application/pdf", InputKind: document.RenditionInputOriginalFile},
			{MediaFamily: "text", MediaType: "text/plain", InputKind: document.RenditionInputOriginalFile},
			{MediaFamily: "text", MediaType: "text/markdown", InputKind: document.RenditionInputOriginalFile},
			{MediaFamily: "word", MediaType: "application/vnd.openxmlformats-officedocument.wordprocessingml.document", InputKind: document.RenditionInputOriginalFile},
		},
		ReturnsMarkdown: true, ReturnsStructured: true,
		ArtifactRoles: []document.EvidenceArtifactRole{document.EvidenceArtifactStructured},
	})
	require.NoError(t, err)
	digest := sha256.Sum256(source)
	metadata := document.AuthorizedUploadMetadata{
		Filename: filename, MediaFamily: family, MediaType: mediaType, ByteLength: int64(len(source)), SHA256: hex.EncodeToString(digest[:]),
		CapabilityRecordChecksum: strings.Repeat("2", 64), ProviderMetadataChecksum: strings.Repeat("3", 64), InputKind: document.RenditionInputOriginalFile,
	}
	started := time.Now().UTC().Add(-time.Minute)
	return fixture{descriptor: descriptor, metadata: metadata, source: source, authorization: document.RenditionAuthorization{
		ProviderID: descriptor.ID, DescriptorFingerprint: descriptor.Fingerprint, PolicyFingerprint: descriptor.PolicyFingerprint,
		RenditionRequestFingerprint: strings.Repeat("4", 64), SourceSHA256: metadata.SHA256, SourceBytes: metadata.ByteLength,
		CapabilityRecordChecksum: metadata.CapabilityRecordChecksum, ProviderMetadataChecksum: metadata.ProviderMetadataChecksum,
		MediaFamily: family, MediaType: mediaType, InputKind: document.RenditionInputOriginalFile,
		DiscloseFilename:     true,
		AllowedArtifactRoles: []document.EvidenceArtifactRole{document.EvidenceArtifactStructured}, MaxProviderMarkdownBytes: 4096,
		MaxArtifactBytes: 4096, MaxArtifacts: 1, MaxTotalResultBytes: 16384,
		AuthorizedAt: started.Format("2006-01-02T15:04:05.000000000Z"), ExpiresAt: started.Add(10 * time.Minute).Format("2006-01-02T15:04:05.000000000Z"),
	}}
}

func (fixture fixture) upload() document.AuthorizedUpload {
	return &testUpload{Reader: bytes.NewReader(fixture.source), metadata: fixture.metadata}
}

func newClient(t *testing.T, origin string, descriptor document.RenditionDescriptor, secrets SecretResolver, httpClient *http.Client) *Client {
	t.Helper()
	return newClientWithBounds(t, origin, descriptor, secrets, httpClient, 1<<20)
}

func newClientWithBounds(t *testing.T, origin string, descriptor document.RenditionDescriptor, secrets SecretResolver, httpClient *http.Client, maxResponseBytes int64) *Client {
	t.Helper()
	binding := ""
	if secrets != nil {
		binding = "docling-api"
	}
	// Timeout tests override these normal deadlines explicitly. Tests that
	// poll or retry run in a synctest bubble, so the default poll interval
	// elapses on fake time.
	client, err := New(Profile{
		Origin: origin, Descriptor: descriptor, SecretBinding: binding,
		MaxPollAttempts: 4, MaxResponseBytes: maxResponseBytes,
	}, secrets, httpClient)
	require.NoError(t, err)
	return client
}

func assertDoclingSubmission(
	t *testing.T, request *http.Request, metadata document.AuthorizedUploadMetadata, source []byte,
	wantFormats, wantRange []string,
) {
	t.Helper()
	mediaType, params, err := mime.ParseMediaType(request.Header.Get("Content-Type"))
	require.NoError(t, err)
	require.Equal(t, "multipart/form-data", mediaType)
	reader := multipart.NewReader(request.Body, params["boundary"])
	file, err := reader.NextPart()
	require.NoError(t, err)
	assert.Equal(t, "files", file.FormName())
	assert.Equal(t, metadata.Filename, file.FileName())
	gotSource, err := io.ReadAll(file)
	require.NoError(t, err)
	assert.Equal(t, source, gotSource)
	fields := map[string][]string{}
	for {
		part, partErr := reader.NextPart()
		if errors.Is(partErr, io.EOF) {
			break
		}
		require.NoError(t, partErr)
		value, readErr := io.ReadAll(part)
		require.NoError(t, readErr)
		fields[part.FormName()] = append(fields[part.FormName()], string(value))
	}
	want := map[string][]string{"to_formats": wantFormats, "target_type": {"inbody"}}
	if wantRange != nil {
		want["page_range"] = wantRange
	}
	assert.Equal(t, want, fields)
}

type resultOption func(map[string]any)

func withResultStatus(status string) resultOption {
	return func(result map[string]any) { result["status"] = status }
}

func withResultErrors(errors []any) resultOption {
	return func(result map[string]any) { result["errors"] = errors }
}

func doclingTask(taskID, status string) map[string]any {
	return map[string]any{"task_id": taskID, "task_type": "convert", "task_status": status}
}

func doclingResultResponse(filename, markdown string, texts []any, options ...resultOption) map[string]any {
	return doclingResultResponseWithInnerFilename(filename, filename, markdown, texts, options...)
}

func doclingDocumentContent(filename string, texts []any, pages map[string]any) map[string]any {
	content := map[string]any{
		"schema_name": "DoclingDocument", "version": "1.7.0",
		"origin": map[string]any{"filename": filename}, "texts": texts,
	}
	if pages != nil {
		content["pages"] = pages
	}
	return content
}

func doclingResultResponseWithInnerFilename(
	filename, innerFilename, markdown string, texts []any, options ...resultOption,
) map[string]any {
	result := map[string]any{
		"status": "success", "processing_time": 0.01, "errors": []string{},
		"document": map[string]any{
			"filename": filename, "md_content": markdown,
			"json_content": doclingDocumentContent(innerFilename, texts, map[string]any{"1": map[string]any{}, "2": map[string]any{}}),
			"html_content": "", "text_content": "",
		},
	}
	for _, option := range options {
		option(result)
	}
	return result
}

func writeJSON(t *testing.T, response http.ResponseWriter, value any) {
	t.Helper()
	response.Header().Set("Content-Type", "application/json")
	require.NoError(t, json.NewEncoder(response).Encode(value))
}

func writeRecordedJSON(t *testing.T, response http.ResponseWriter, value []byte) {
	t.Helper()
	response.Header().Set("Content-Type", "application/json")
	_, err := response.Write(value)
	require.NoError(t, err)
}

func TestDoclingUnlocksPDF(t *testing.T) {
	source, err := mediatest.EncryptedPDF(t.Context(), "open", "owner", 128)
	require.NoError(t, err)
	fixture := newFixture(t, "pdf", "application/pdf", "report.pdf", source)

	sealed := mediatest.AuthorizePDF(t, source, fixture.metadata, &fixture.authorization)
	var sent []byte

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/convert/file/async":
			reader, err := r.MultipartReader()
			if !assert.NoError(t, err) {
				return
			}
			for {
				part, err := reader.NextPart()
				if errors.Is(err, io.EOF) {
					break
				}
				if !assert.NoError(t, err) {
					return
				}
				if part.FileName() != "" {
					sent, err = io.ReadAll(part)
					if !assert.NoError(t, err) {
						return
					}
				}
			}
			pdf, err := api.ReadAndValidate(r.Context(), bytes.NewReader(sent), &model.Configuration{
				Reader15: true, ValidationMode: model.ValidationRelaxed, Offline: true,
				Limits: model.DefaultResourceLimits(),
			})
			if !assert.NoError(t, err) {
				http.Error(w, "upload must open without a password", http.StatusBadRequest)
				return
			}
			if !assert.Nil(t, pdf.Encrypt) {
				http.Error(w, "upload must be decrypted", http.StatusBadRequest)
				return
			}
			writeJSON(t, w, doclingTask("task-1", "success"))
		case "/v1/status/poll/task-1":
			writeJSON(t, w, doclingTask("task-1", "success"))
		case "/v1/result/task-1":
			writeRecordedJSON(t, w, recordedPagesResponse)
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	client := newClient(t, server.URL, fixture.descriptor, mediatest.Secrets{"docling-api": "synthetic-secret"}, server.Client())
	var handle document.RenditionResumeHandle
	result, err := document.RenderRenditionWithResume(t.Context(), client, sealed, fixture.authorization, nil, func(h document.RenditionResumeHandle) error { handle = h; return nil })
	require.NoError(t, err)
	resumed, err := client.RenderResumable(t.Context(), nil, fixture.authorization, &handle, nil)
	require.NoError(t, err)
	require.Equal(t, result.Receipt.UploadSHA256, resumed.Receipt.UploadSHA256)
	require.Equal(t, result.Receipt.Usage.InputBytes, resumed.Receipt.Usage.InputBytes)
	require.NotEqual(t, source, sent)
	digest := sha256.Sum256(sent)
	require.Equal(t, fixture.metadata.SHA256, result.Receipt.SourceSHA256)
	require.Equal(t, hex.EncodeToString(digest[:]), result.Receipt.UploadSHA256)
	require.Equal(t, int64(len(sent)), result.Receipt.Usage.InputBytes)
}

// testSecrets is the shared fake under the name asr_test.go uses.
type testSecrets = mediatest.Secrets

func TestClientResumesSavedTask(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fixture := newFixture(t, "pdf", "application/pdf", "report.pdf", []byte("synthetic PDF"))
		var uploads, polls atomic.Int32
		origin, httpClient := inMemoryServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v1/convert/file/async":
				uploads.Add(1)
				writeJSON(t, w, doclingTask("task-1", "pending"))
			case "/v1/status/poll/task-1":
				polls.Add(1)
				writeJSON(t, w, doclingTask("task-1", "success"))
			case "/v1/result/task-1":
				time.Sleep(15 * time.Second) // a large result takes a while to download
				writeRecordedJSON(t, w, recordedPagesResponse)
			default:
				t.Errorf("unexpected request %s", r.URL.Path)
			}
		}))
		fresh := func() *Client {
			return newClient(t, origin, fixture.descriptor, mediatest.Secrets{"docling-api": "synthetic-secret"}, httpClient)
		}
		var handle document.RenditionResumeHandle
		stopped := errors.New("interrupted")
		_, err := fresh().RenderResumable(t.Context(), fixture.upload(), fixture.authorization, nil, func(h document.RenditionResumeHandle) error { handle = h; return stopped })
		require.ErrorIs(t, err, stopped)
		require.Zero(t, polls.Load())
		time.Sleep(time.Hour) // overdue, but finished: one check still collects it
		resumed := fresh()
		resumed.pollInterval = 15 * time.Minute
		resumed.totalTimeout = 10 * time.Second // the download outlasts it
		result, err := resumed.RenderResumable(t.Context(), nil, fixture.authorization, &handle, nil)
		require.NoError(t, err)
		require.Len(t, result.Evidence.Units, 2)
		var failure *document.RenditionProviderError
		changed := fixture.authorization
		changed.MaxTotalResultBytes++
		_, err = fresh().RenderResumable(t.Context(), nil, changed, &handle, nil)
		require.ErrorAs(t, err, &failure)
		require.Equal(t, document.RenditionErrorPolicyRejected, failure.Code())
		require.EqualValues(t, 1, uploads.Load())
	})
}
