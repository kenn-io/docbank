package daemonconn_test

import (
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/daemonconn"
)

func TestListDocumentsUsesTypedDaemonCatalogRoute(t *testing.T) {
	requestSeen := make(chan *http.Request, 1)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		requestSeen <- request.Clone(request.Context())
		w.Header().Set("Content-Type", "application/json")
		_ = json.MarshalWrite(w, api.DocumentPage{
			PathPrefix: "/docs", Sort: "modified_at", Direction: "desc", PageSize: 2,
			Items: []api.DocumentSummary{{
				NodeID: 7, ContentVersionID: "11111111-1111-4111-8111-111111111111",
				Path: "/docs/report.pdf", Name: "report.pdf", MediaType: "application/pdf",
				Size: 42, ModifiedAt: "2026-08-28T10:00:00.000000000Z",
				LatestProcessingState: "completed",
				ActiveRenditions: []api.DocumentRenditionIdentity{{
					ProfileFingerprint: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
					AttachmentID:       "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
					BuildID:            "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc",
				}},
			}},
			NextCursor: "next-opaque", PreviousCursor: "previous-opaque",
		})
	}))
	t.Cleanup(ts.Close)

	c := daemonconn.New(ts.URL, "daemon-key")
	page, err := c.ListDocuments(t.Context(), api.DocumentQuery{
		PathPrefix: "/docs", Sort: "modified_at", Direction: "desc", PageSize: 2, Cursor: "cursor-opaque",
	})
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	assert.Equal(t, int64(7), page.Items[0].NodeID)
	assert.Equal(t, "completed", page.Items[0].LatestProcessingState)
	require.Len(t, page.Items[0].ActiveRenditions, 1)
	assert.Equal(t, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		page.Items[0].ActiveRenditions[0].AttachmentID)

	request := <-requestSeen
	assert.Equal(t, http.MethodGet, request.Method)
	assert.Equal(t, "/api/v1/documents", request.URL.Path)
	assert.Equal(t, "/docs", request.URL.Query().Get("path_prefix"))
	assert.Equal(t, "modified_at", request.URL.Query().Get("sort"))
	assert.Equal(t, "desc", request.URL.Query().Get("direction"))
	assert.Equal(t, "2", request.URL.Query().Get("page_size"))
	assert.Equal(t, "cursor-opaque", request.URL.Query().Get("cursor"))
	assert.Equal(t, "daemon-key", request.Header.Get("X-Api-Key"))
}

func TestListDocumentsUsesStoreUnicodePathNormalization(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		assert.Equal(t, "/Cafe\u0301", request.URL.Query().Get("path_prefix"))
		w.Header().Set("Content-Type", "application/json")
		_ = json.MarshalWrite(w, api.DocumentPage{
			PathPrefix: "/Café", Sort: "path", Direction: "asc", PageSize: 50,
			Items: []api.DocumentSummary{},
		})
	}))
	t.Cleanup(ts.Close)

	page, err := daemonconn.New(ts.URL, "daemon-key").ListDocuments(t.Context(), api.DocumentQuery{
		PathPrefix: "/Cafe\u0301",
	})
	require.NoError(t, err)
	assert.Equal(t, "/Café", page.PathPrefix)
}

func TestResolveDocumentSummariesRejectsDuplicateIdentity(t *testing.T) {
	identity := api.DocumentIdentity{NodeID: 7, ContentVersionID: "11111111-1111-4111-8111-111111111111", Path: "/report.txt"}
	_, err := daemonconn.New("http://127.0.0.1:1", "synthetic-key").ResolveDocumentSummaries(t.Context(),
		api.DocumentSummaryResolveRequest{Identities: []api.DocumentIdentity{identity, identity}})
	require.ErrorIs(t, err, corestore.ErrInvalidDocumentQuery)
}

func TestSourcePresentAndPDFFilterReadsRequireDaemonBinding(t *testing.T) {
	page := api.DocumentPage{PathPrefix: "/", Sort: "path", Direction: "asc", PageSize: 50, Items: []api.DocumentSummary{}}
	boundPage := page
	boundPage.SourcePresent = true
	report := api.SearchReport{Hits: []api.SearchHit{}, Limit: 10}
	boundSourceReport, boundPDFReport := report, report
	boundSourceReport.SourcePresent = true
	boundPDFReport.PDFFilter = "pdf_encrypted:true"
	for _, tc := range []struct {
		parameter, value string
		bound, unbound   any
		read             func(*daemonconn.Connection) error
		wantError        string
	}{
		{"source_present", "true", boundPage, page, func(c *daemonconn.Connection) error {
			_, err := c.ListDocuments(t.Context(), api.DocumentQuery{SourcePresent: true})
			return err
		}, "does not bind its query"},
		{"source_present", "true", boundSourceReport, report, func(c *daemonconn.Connection) error {
			_, err := c.SearchWithOptions(t.Context(), "draft", 10, daemonconn.SearchOptions{SourcePresent: true})
			return err
		}, "inconsistent filter authority"},
		{"pdf_filter", "pdf_encrypted:true", boundPDFReport, report, func(c *daemonconn.Connection) error {
			_, err := c.SearchWithOptions(t.Context(), "draft", 10, daemonconn.SearchOptions{PDFFilter: "pdf_encrypted:true"})
			return err
		}, "inconsistent filter authority"},
	} {
		for _, response := range []struct {
			body  any
			check func(error)
		}{
			{tc.bound, func(err error) { require.NoError(t, err) }},
			{tc.unbound, func(err error) { require.ErrorContains(t, err, tc.wantError) }},
		} {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
				assert.Equal(t, tc.value, request.URL.Query().Get(tc.parameter))
				w.Header().Set("Content-Type", "application/json")
				_ = json.MarshalWrite(w, response.body)
			}))
			err := tc.read(daemonconn.New(ts.URL, "daemon-key"))
			ts.Close()
			response.check(err)
		}
	}
}
