package api_test

import (
	"image/color"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/document/media/mediatest"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/apiclient"
	"go.kenn.io/docbank/internal/corestore"
)

func supplyText(t *testing.T, ts *httptest.Server, node corestore.Node, provider, text string) string {
	t.Helper()
	receipt := doJSON[api.SuppliedDocumentTextReceipt](t, ts, http.MethodPut, "/api/v1/versions/"+node.CurrentVersionID+"/text", nil, api.SupplyDocumentTextBody{Provider: provider, Text: text}, http.StatusOK)
	require.Equal(t, node.CurrentVersionID, receipt.VersionID)
	require.NotEmpty(t, receipt.AttachmentID)
	return receipt.AttachmentID
}

func resolveText(t *testing.T, ts *httptest.Server, node corestore.Node, observed *apiclient.RenditionTextReceipt, exact bool) apiclient.RenditionTextReceipt {
	t.Helper()
	req := map[string]any{"node_id": node.ID, "revision": node.Revision, "version_id": node.CurrentVersionID, "blob_hash": node.BlobHash, "size": node.Size, "exact_rendition": exact}
	if observed != nil {
		req["observed"] = map[string]any{"configuration": "configured", "profile_fingerprint": observed.Profile.Fingerprint, "attachment_id": observed.AttachmentID, "build_id": observed.BuildID}
	}
	return doJSON[apiclient.RenditionTextReceipt](t, ts, http.MethodPost, "/api/v1/renditions/text", nil, req, http.StatusOK)
}

func readText(t *testing.T, ts *httptest.Server, node corestore.Node, r apiclient.RenditionTextReceipt) string {
	t.Helper()
	require.Equal(t, apiclient.Ready, r.State)
	require.NotNil(t, r.Artifact)
	params := url.Values{
		"node_id": {strconv.FormatInt(node.ID, 10)}, "revision": {strconv.FormatInt(node.Revision, 10)},
		"version_id": {node.CurrentVersionID}, "blob_hash": {node.BlobHash}, "size": {strconv.FormatInt(node.Size, 10)},
		"profile_fingerprint": {r.Profile.Fingerprint}, "generation_id": {r.GenerationID}, "attachment_id": {r.AttachmentID}, "build_id": {r.BuildID}, "artifact_id": {r.Artifact.ID},
	}
	resp, body := get(t, ts, "/api/v1/renditions/text/content?"+params.Encode(), nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	return body
}

func searchTextIDs(t *testing.T, ts *httptest.Server, phrase string) []int64 {
	t.Helper()
	report := getJSON[api.SearchReport](t, ts, "/api/v1/search?q="+url.QueryEscape(`"`+phrase+`"`))
	var ids []int64
	for _, hit := range report.Hits {
		ids = append(ids, hit.Node.ID)
	}
	return ids
}

func TestSupplyDocumentText(t *testing.T) {
	t.Parallel()
	pdf, err := os.ReadFile("../../document/testdata/scanassessment/image-only.pdf")
	require.NoError(t, err)
	for _, tc := range []struct {
		name, mime string
		data       []byte
	}{
		{"scan.pdf", "application/pdf", pdf},
		{"photo.jpg", "image/jpeg", mediatest.JPEG(64, 64, color.White)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ts, s := newTestServer(t, configureLoomManualTestService(t, nil))
			node := createStoredFile(t, s, s.RootID(), tc.name, string(tc.data), tc.mime)
			text := "Pet deposit\n<non-refundable> **$250**"
			first := supplyText(t, ts, node, "claude", text)
			require.Equal(t, []int64{node.ID}, searchTextIDs(t, ts, "pet deposit"))
			r := resolveText(t, ts, node, nil, false)
			require.Equal(t, first, r.AttachmentID)
			require.Equal(t, new("claude"), r.SuppliedBy)
			require.Contains(t, readText(t, ts, node, r), text)
			second := supplyText(t, ts, node, "adobe-scan", strings.Repeat("x ", 2045)+"replacementword revised terms")
			require.NotEqual(t, first, second)
			require.Empty(t, searchTextIDs(t, ts, "pet deposit"))
			require.Equal(t, []int64{node.ID}, searchTextIDs(t, ts, "replacementword revised terms"))
			r = resolveText(t, ts, node, &r, false)
			require.Equal(t, second, r.AttachmentID)
			require.Equal(t, new("adobe-scan"), r.SuppliedBy)
			exact := resolveText(t, ts, node, &r, true)
			require.Equal(t, second, exact.AttachmentID)
			require.Equal(t, r.SuppliedBy, exact.SuppliedBy)
		})
	}
}

func TestSuppliedTextExplicitProfile(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, func(d *api.Deps) {
		renditionTextConfig(d)
		configureLoomManualTestService(t, nil)(d)
	})
	node := createStoredFile(t, s, s.RootID(), "scan.pdf", "%PDF-1.4 scan", "application/pdf")
	attachment := supplyText(t, ts, node, "scanner", "Pet deposit")
	req := map[string]any{"node_id": node.ID, "revision": node.Revision, "version_id": node.CurrentVersionID, "blob_hash": node.BlobHash, "size": node.Size}
	for _, name := range []string{"archive", "supplied.text"} {
		req["profile"] = name
		result := doJSON[apiclient.RenditionTextReceipt](t, ts, http.MethodPost, "/api/v1/renditions/text", nil, req, http.StatusOK)
		require.Equal(t, attachment, result.AttachmentID)
	}
	req["profile"] = "archivve"
	resp, body := do(t, ts, http.MethodPost, "/api/v1/renditions/text", nil, req)
	require.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode, body)
	require.Contains(t, body, "invalid_profile")
}

func TestSupplyDocumentTextRefusals(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, configureLoomManualTestService(t, nil))
	node := createStoredFile(t, s, s.RootID(), "scan.pdf", "%PDF-1.4 scan", "application/pdf")
	other := createStoredFile(t, s, s.RootID(), "notes.txt", "notes", "text/plain")
	id := node.CurrentVersionID
	original := supplyText(t, ts, node, "scanner", "original text")
	for _, tc := range []struct {
		name, version, provider, text, detail string
		status                                int
	}{
		{"wrong type", other.CurrentVersionID, "scanner", "notes", "requires a PDF or image", 422},
		{"invalid name", id, "Adobe Scan", "notes", "a-z", 422},
		{"long name", id, strings.Repeat("a", 1025), "notes", "1,024", 422},
		{"empty", id, "scanner", "", "text must not be blank", 422},
		{"blank", id, "scanner", " \n ", "text must not be blank", 422},
		{"nul", id, "scanner", "a\x00b", "NUL", 422},
		{"too large", id, "scanner", strings.Repeat("a", 1_000_001), "at most 1,000,000 bytes", 422},
		{"fences", id, "scanner", strings.Repeat("`", 50_000) + strings.Repeat("x", 900_000), "1,048,576", 422},
		{"encoded result", id, "scanner", strings.Repeat("\x01", 600_000), "stored text", 422},
		{"missing", "11111111-1111-4111-8111-111111111111", "scanner", "notes", "", 404},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp, body := do(t, ts, http.MethodPut, "/api/v1/versions/"+tc.version+"/text", nil, api.SupplyDocumentTextBody{Provider: tc.provider, Text: tc.text})
			require.Equal(t, tc.status, resp.StatusCode, body)
			if tc.detail != "" {
				require.Contains(t, body, tc.detail)
			}
			require.Equal(t, original, resolveText(t, ts, node, nil, false).AttachmentID)
		})
	}
}
