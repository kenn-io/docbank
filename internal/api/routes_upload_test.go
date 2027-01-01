package api_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/ingest"
)

type uploadRequest struct {
	urlFetch     string
	name         string
	filename     string
	content      []byte
	expectedHash string
	expectedSize int64
	extraPart    bool
	pushName     string
	sourceRef    string
	runID        string
	parentPath   string
	cursor       string
	modifiedAt   string
}

func sendUpload(
	t *testing.T, tsURL string, client *http.Client, parentID int64, in uploadRequest,
) (*http.Response, string) {
	t.Helper()
	if in.filename == "" {
		in.filename = in.name
	}
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	header := make(textproto.MIMEHeader)
	header.Set("Content-Disposition", multipart.FileContentDisposition("file", in.filename))
	header.Set("Content-Type", "text/plain; charset=utf-8")
	part, err := writer.CreatePart(header)
	require.NoError(t, err)
	_, err = part.Write(in.content)
	require.NoError(t, err)
	if in.extraPart {
		require.NoError(t, writer.WriteField("extra", "not allowed"))
	}
	require.NoError(t, writer.Close())

	query := url.Values{"parent_id": {strconv.FormatInt(parentID, 10)}, "name": {in.name}}
	if in.parentPath != "" {
		query.Del("parent_id")
		query.Set("parent_path", in.parentPath)
	}
	if in.modifiedAt != "" {
		query.Set("modified_at", in.modifiedAt)
	}
	route := "/api/v1/uploads"
	if in.pushName != "" {
		route = "/api/v1/push/uploads"
		query.Del("parent_id")
		query.Set("parent_path", in.parentPath)
		if in.parentPath == "" {
			query.Set("parent_path", "/")
		}
		query.Set("push_name", in.pushName)
		query.Set("source_ref", in.sourceRef)
		query.Set("previous_cursor", in.cursor)
		query.Set("run_id", in.runID)
		if in.runID == "" {
			query.Set("run_id", uuid.NewV4().String())
		}
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, tsURL+route+"?"+query.Encode(), &body)
	require.NoError(t, err)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	if in.urlFetch != "" {
		req.Header.Set("X-Docbank-Url-Fetch", in.urlFetch)
	}
	req.Header.Set(api.BlobHashHeader, in.expectedHash)
	req.Header.Set(api.BlobSizeHeader, strconv.FormatInt(in.expectedSize, 10))
	resp, err := client.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	var response bytes.Buffer
	_, err = response.ReadFrom(resp.Body)
	require.NoError(t, err)
	return resp, response.String()
}

func uploadIdentity(content []byte) string {
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:])
}

func TestUploadCreatesReceiptAndIdempotentRetry(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, nil)
	content := []byte("remote upload")
	in := uploadRequest{
		name: "report.txt", content: content,
		expectedHash: uploadIdentity(content), expectedSize: int64(len(content)),
	}

	resp, body := sendUpload(t, ts.URL, ts.Client(), s.RootID(), in)
	require.Equal(t, http.StatusCreated, resp.StatusCode, body)
	var added api.UploadReceipt
	require.NoError(t, json.Unmarshal([]byte(body), &added))
	assert.NotEmpty(t, added.IngestID)
	assert.Equal(t, "added", added.Status)
	assert.Equal(t, in.expectedHash, added.ComputedHash)
	assert.Equal(t, in.expectedSize, added.ComputedSize)
	assert.Equal(t, in.expectedHash, added.Node.BlobHash)
	assert.Equal(t, "text/plain; charset=utf-8", added.Node.MimeType)

	stored, err := s.NodeByPath(t.Context(), "/report.txt")
	require.NoError(t, err)
	assert.Equal(t, added.Node.ID, stored.ID)

	resp, body = sendUpload(t, ts.URL, ts.Client(), s.RootID(), in)
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	var skipped api.UploadReceipt
	require.NoError(t, json.Unmarshal([]byte(body), &skipped))
	assert.NotContains(t, body, `"ingest_id"`)
	assert.Equal(t, "skipped", skipped.Status)
	assert.Equal(t, added.Node.ID, skipped.Node.ID)
	assert.Equal(t, added.Node.Revision, skipped.Node.Revision)

	changed := []byte("changed content")
	in.content = changed
	in.expectedHash = uploadIdentity(changed)
	in.expectedSize = int64(len(changed))
	resp, body = sendUpload(t, ts.URL, ts.Client(), s.RootID(), in)
	require.Equal(t, http.StatusCreated, resp.StatusCode, body)
	var suffixed api.UploadReceipt
	require.NoError(t, json.Unmarshal([]byte(body), &suffixed))
	assert.Equal(t, "report (2).txt", suffixed.Node.Name)
}

func TestUploadRecordsModifiedAt(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, modifiedAt string
		want             *string
	}{
		{"offset is stored as UTC", "2020-02-02T12:00:00+02:00", new("2020-02-02T10:00:00Z")},
		{"unreadable value does not refuse the upload", "yesterday", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ts, s := newTestServer(t, nil)
			content := []byte("scan")
			resp, body := sendUpload(t, ts.URL, ts.Client(), s.RootID(), uploadRequest{
				name: "scan.txt", content: content, modifiedAt: tc.modifiedAt,
				expectedHash: uploadIdentity(content), expectedSize: int64(len(content)),
			})
			require.Equal(t, http.StatusCreated, resp.StatusCode, body)
			var receipt api.UploadReceipt
			require.NoError(t, json.Unmarshal([]byte(body), &receipt))
			page := getJSON[api.ProvenancePage](t, ts, fmt.Sprintf("/api/v1/nodes/%d/provenance?limit=1&offset=0", receipt.Node.ID))
			require.Len(t, page.Items, 1)
			assert.Equal(t, tc.want, page.Items[0].OriginalMTime)
		})
	}
}

func TestUploadAcceptsEmptyFile(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, nil)
	content := []byte{}
	in := uploadRequest{name: "empty.txt", content: content,
		expectedHash: uploadIdentity(content), expectedSize: 0}
	resp, body := sendUpload(t, ts.URL, ts.Client(), s.RootID(), in)
	require.Equal(t, http.StatusCreated, resp.StatusCode, body)
	var receipt api.UploadReceipt
	require.NoError(t, json.Unmarshal([]byte(body), &receipt))
	assert.Zero(t, receipt.ComputedSize)
	assert.Equal(t, in.expectedHash, receipt.ComputedHash)
}

func TestUploadRejectsDeclaredSizeAboveIngestLimit(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, nil)
	content := []byte("small envelope")
	in := uploadRequest{name: "too-large.bin", content: content,
		expectedHash: uploadIdentity(content), expectedSize: blob.MaxIngestBytes + 1}
	resp, body := sendUpload(t, ts.URL, ts.Client(), s.RootID(), in)
	assert.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode, body)
	assert.Contains(t, body, strconv.FormatInt(blob.MaxIngestBytes, 10))
	_, err := s.NodeByPath(t.Context(), "/too-large.bin")
	require.ErrorIs(t, err, corestore.ErrNotFound)
}

func TestUploadRejectsMismatchedEvidenceWithoutAuthority(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		mutate     func(*uploadRequest)
		wantCode   string
		wantStatus int
	}{
		{name: "digest", mutate: func(in *uploadRequest) {
			in.expectedHash = uploadIdentity([]byte("other"))
			in.parentPath = "/missing/nested"
		},
			wantCode: "digest_mismatch", wantStatus: http.StatusUnprocessableEntity},
		{name: "short size", mutate: func(in *uploadRequest) { in.expectedSize-- },
			wantCode: "size_mismatch", wantStatus: http.StatusUnprocessableEntity},
		{name: "long size", mutate: func(in *uploadRequest) { in.expectedSize++ },
			wantCode: "size_mismatch", wantStatus: http.StatusUnprocessableEntity},
		{name: "extra part", mutate: func(in *uploadRequest) { in.extraPart = true },
			wantCode: "validation", wantStatus: http.StatusUnprocessableEntity},
		{name: "different filename", mutate: func(in *uploadRequest) { in.filename = "other.txt" },
			wantCode: "validation", wantStatus: http.StatusUnprocessableEntity},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ts, s := newTestServer(t, nil)
			content := []byte("remote upload")
			in := uploadRequest{name: "rejected.txt", content: content,
				expectedHash: uploadIdentity(content), expectedSize: int64(len(content))}
			tt.mutate(&in)
			resp, body := sendUpload(t, ts.URL, ts.Client(), s.RootID(), in)
			assert.Equal(t, tt.wantStatus, resp.StatusCode, body)
			assert.Contains(t, body, fmt.Sprintf(`"code":%q`, tt.wantCode))
			_, err := s.NodeByPath(t.Context(), "/rejected.txt")
			require.ErrorIs(t, err, corestore.ErrNotFound)
			if in.parentPath != "" {
				_, err := s.NodeByPath(t.Context(), "/missing")
				require.ErrorIs(t, err, corestore.ErrNotFound)
			}
			blobs, err := s.AllBlobs(t.Context())
			require.NoError(t, err)
			assert.Empty(t, blobs, "failed upload must grant no blob authority")
		})
	}
}

func TestUploadRejectsNonDirectoryBeforeReadingContent(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, nil)
	parent := createFileWithContent(t, ts, s, "/not-a-dir", "existing")
	content := []byte("remote upload")
	in := uploadRequest{name: "child.txt", content: content,
		expectedHash: uploadIdentity(content), expectedSize: int64(len(content))}
	resp, body := sendUpload(t, ts.URL, ts.Client(), parent.ID, in)
	assert.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode, body)
	assert.Contains(t, body, `"code":"not_dir"`)
}

func TestUploadRejectsTruncatedMultipartAsValidation(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, nil)
	content := "truncated"
	boundary := "missing-closing-boundary"
	body := fmt.Sprintf("--%s\r\nContent-Disposition: form-data; name=\"file\"; filename=\"bad.txt\"\r\n"+
		"Content-Type: text/plain\r\n\r\n%s", boundary, content)
	query := url.Values{"parent_id": {strconv.FormatInt(s.RootID(), 10)}, "name": {"bad.txt"}}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, ts.URL+"/api/v1/uploads?"+query.Encode(), bytes.NewBufferString(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "multipart/form-data; boundary="+boundary)
	req.Header.Set(api.BlobHashHeader, uploadIdentity([]byte(content)))
	req.Header.Set(api.BlobSizeHeader, strconv.Itoa(len(content)))
	resp, err := ts.Client().Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	var response bytes.Buffer
	_, err = response.ReadFrom(resp.Body)
	require.NoError(t, err)
	assert.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode, response.String())
	assert.Contains(t, response.String(), `"code":"validation"`)
	_, err = s.NodeByPath(t.Context(), "/bad.txt")
	require.ErrorIs(t, err, corestore.ErrNotFound)
	blobs, err := s.AllBlobs(t.Context())
	require.NoError(t, err)
	assert.Empty(t, blobs)
}

func TestPushUploadIdentityVersionsAndIdempotence(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, nil)
	in := uploadRequest{name: "report.txt", pushName: "laptop", sourceRef: "report.txt", content: []byte("first")}
	in.expectedHash, in.expectedSize = uploadIdentity(in.content), int64(len(in.content))
	resp, body := sendUpload(t, ts.URL, ts.Client(), s.RootID(), in)
	require.Equal(t, http.StatusCreated, resp.StatusCode, body)
	var first api.PushUploadReceipt
	require.NoError(t, json.Unmarshal([]byte(body), &first))
	in.cursor = strings.Repeat("é", 64)
	resp, body = sendUpload(t, ts.URL, ts.Client(), s.RootID(), in)
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	var repeated api.PushUploadReceipt
	require.NoError(t, json.Unmarshal([]byte(body), &repeated))
	assert.Equal(t, first.Node.ID, repeated.Node.ID)
	assert.Equal(t, first.Node.Revision, repeated.Node.Revision)
	in.cursor += "é"
	resp, body = sendUpload(t, ts.URL, ts.Client(), s.RootID(), in)
	assert.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode, body)
	assert.Contains(t, body, `"code":"validation"`)
	in.cursor = ""
	in.content = []byte("second")
	in.expectedHash, in.expectedSize = uploadIdentity(in.content), int64(len(in.content))
	resp, body = sendUpload(t, ts.URL, ts.Client(), s.RootID(), in)
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	var changed api.PushUploadReceipt
	require.NoError(t, json.Unmarshal([]byte(body), &changed))
	assert.Equal(t, "updated", changed.Status)
	assert.Equal(t, first.Node.ID, changed.Node.ID)
	assert.NotEqual(t, first.Node.CurrentVersionID, changed.Node.CurrentVersionID)
}

// A multipart header writes CR and LF as %0D and %0A, and a name may also
// really contain that text.
func TestUploadKeepsNamesWithLineBreaks(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, nil)
	content := []byte("icon")
	for i, name := range []string{"Icon\r", "two\nlines.txt", "literal%0D"} {
		in := uploadRequest{name: name, content: content,
			expectedHash: uploadIdentity(content), expectedSize: int64(len(content))}
		if i == 0 {
			in.pushName, in.sourceRef = "laptop", name
		}
		resp, body := sendUpload(t, ts.URL, ts.Client(), s.RootID(), in)
		require.Equal(t, http.StatusCreated, resp.StatusCode, body)
		_, err := s.NodeByPath(t.Context(), "/"+name)
		require.NoError(t, err)
	}
	resp, body := sendUpload(t, ts.URL, ts.Client(), s.RootID(), uploadRequest{
		name: "other\r", filename: "other\n", content: content,
		expectedHash: uploadIdentity(content), expectedSize: int64(len(content)),
	})
	assert.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode, body)
}

func TestPushUploadGivesIdenticalSourcesSeparateNodesInOneRun(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, nil)
	runID := uuid.NewV4().String()
	nodes := map[int64]bool{}
	for _, name := range []string{"first.txt", "second.txt"} {
		in := uploadRequest{name: name, pushName: "laptop", sourceRef: name, runID: runID, content: []byte("same bytes")}
		in.expectedHash, in.expectedSize = uploadIdentity(in.content), int64(len(in.content))
		resp, body := sendUpload(t, ts.URL, ts.Client(), 0, in)
		require.Equal(t, http.StatusCreated, resp.StatusCode, body)
		var receipt api.PushUploadReceipt
		require.NoError(t, json.Unmarshal([]byte(body), &receipt))
		assert.Equal(t, "added", receipt.Status)
		nodes[receipt.Node.ID] = true
	}
	assert.Len(t, nodes, 2, "identical bytes from two sources make two documents")
	_, total, err := s.Collections(t.Context(), 100, 0)
	require.NoError(t, err)
	assert.Equal(t, 1, total, "one run is one collection")

	in := uploadRequest{name: "third.txt", pushName: "desktop", sourceRef: "third.txt", runID: runID, content: []byte("other")}
	in.expectedHash, in.expectedSize = uploadIdentity(in.content), int64(len(in.content))
	resp, body := sendUpload(t, ts.URL, ts.Client(), 0, in)
	assert.Equal(t, http.StatusConflict, resp.StatusCode, body)
	in.runID = "not-a-uuid"
	resp, body = sendUpload(t, ts.URL, ts.Client(), 0, in)
	assert.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode, body)
	assert.Contains(t, body, "push run ID")
}

func TestPushSourcesPageThroughCursors(t *testing.T) {
	t.Parallel()
	ts, _ := newTestServer(t, nil)
	runID := uuid.NewV4().String()
	for _, name := range []string{"c.txt", "a.txt", "b.txt"} {
		in := uploadRequest{name: name, pushName: "laptop", sourceRef: name, runID: runID, content: []byte(name)}
		in.expectedHash, in.expectedSize = uploadIdentity(in.content), int64(len(in.content))
		resp, body := sendUpload(t, ts.URL, ts.Client(), 0, in)
		require.Equal(t, http.StatusCreated, resp.StatusCode, body)
	}
	var refs []string
	after := ""
	for range 3 {
		resp, body := get(t, ts, "/api/v1/push/sources?push_name=laptop&limit=2&after="+url.QueryEscape(after), nil)
		require.Equal(t, http.StatusOK, resp.StatusCode, body)
		var page api.PushSourcePage
		require.NoError(t, json.Unmarshal([]byte(body), &page))
		for _, cursor := range page.Items {
			refs = append(refs, cursor.SourceRef)
			assert.Equal(t, uploadIdentity([]byte(cursor.SourceRef)), cursor.Hash)
		}
		if page.Next == "" {
			break
		}
		after = page.Next
	}
	assert.Equal(t, []string{"a.txt", "b.txt", "c.txt"}, refs)
	resp, body := get(t, ts, "/api/v1/push/sources?push_name=Laptop", nil)
	assert.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode, body)
}

func TestPushUploadMismatchGrantsNoSourceAuthority(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, nil)
	in := uploadRequest{name: "bad.txt", pushName: "laptop", sourceRef: "bad.txt", content: []byte("bytes"), expectedHash: uploadIdentity([]byte("other")), expectedSize: 5}
	resp, body := sendUpload(t, ts.URL, ts.Client(), s.RootID(), in)
	assert.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode, body)
	assert.Contains(t, body, "digest_mismatch")
	blobs, err := s.AllBlobs(t.Context())
	require.NoError(t, err)
	assert.Empty(t, blobs)
}

func TestPushUploadCreatesItsDestinationOnlyForANewNode(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, nil)
	in := uploadRequest{name: "notes.txt", pushName: "laptop", sourceRef: "a/notes.txt", parentPath: "/archive/a", content: []byte("first")}
	in.expectedHash, in.expectedSize = uploadIdentity(in.content), int64(len(in.content))
	resp, body := sendUpload(t, ts.URL, ts.Client(), 0, in)
	require.Equal(t, http.StatusCreated, resp.StatusCode, body)
	created, err := s.NodeByPath(t.Context(), "/archive/a/notes.txt")
	require.NoError(t, err)

	moved, err := s.MkdirAll(t.Context(), "/moved")
	require.NoError(t, err)
	_, _, err = s.Move(t.Context(), created.ID, moved.ID, "notes.txt", corestore.UnconditionalRev)
	require.NoError(t, err)
	archive, err := s.NodeByPath(t.Context(), "/archive")
	require.NoError(t, err)
	_, _, err = s.Trash(t.Context(), archive.ID, archive.Revision)
	require.NoError(t, err)
	in.content = []byte("second")
	in.expectedHash, in.expectedSize = uploadIdentity(in.content), int64(len(in.content))
	resp, body = sendUpload(t, ts.URL, ts.Client(), 0, in)
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	var receipt api.PushUploadReceipt
	require.NoError(t, json.Unmarshal([]byte(body), &receipt))
	assert.Equal(t, "updated", receipt.Status)
	assert.Equal(t, created.ID, receipt.Node.ID)
	_, err = s.NodeByPath(t.Context(), "/archive")
	require.ErrorIs(t, err, corestore.ErrNotFound, "a stale destination is neither required nor recreated")

	in.parentPath = "relative"
	in.sourceRef = "other.txt"
	in.name = "other.txt"
	resp, body = sendUpload(t, ts.URL, ts.Client(), 0, in)
	assert.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode, body)
	assert.Contains(t, body, "absolute virtual path")
}

func TestPushRoutesRefuseTheNameOfAConfiguredWatch(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, func(d *api.Deps) {
		d.Cfg.Watches = []config.WatchConfig{{Name: "laptop", Source: t.TempDir(), Destination: "/watched"}}
	})
	resp, body := get(t, ts, "/api/v1/push/sources?push_name=laptop", nil)
	assert.Equal(t, http.StatusConflict, resp.StatusCode, body)
	assert.Contains(t, body, "push_name_in_use")
	in := uploadRequest{name: "notes.txt", pushName: "laptop", sourceRef: "notes.txt", content: []byte("bytes")}
	in.expectedHash, in.expectedSize = uploadIdentity(in.content), int64(len(in.content))
	resp, body = sendUpload(t, ts.URL, ts.Client(), 0, in)
	assert.Equal(t, http.StatusConflict, resp.StatusCode, body)
	assert.Contains(t, body, "push_name_in_use")
	resp, body = get(t, ts, "/api/v1/push/sources?push_name=desktop", nil)
	assert.Equal(t, http.StatusOK, resp.StatusCode, body)
	blobs, err := s.AllBlobs(t.Context())
	require.NoError(t, err)
	assert.Empty(t, blobs)
}

func TestUploadURLMapsFetchEvidence(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, nil)
	content := []byte("URL evidence")
	fetch := `{"version":1,"requested_url":"https://example.com/download?q=1","final_url":"https://example.com/filing.txt","fetched_at":"2026-10-01T12:34:56.123Z","etag":"V/8=","last_modified":"c2VydmVyIHN1cHBsaWVkIHRleHQ="}`
	in := uploadRequest{name: "filing.txt", content: content, expectedHash: uploadIdentity(content), expectedSize: int64(len(content)), urlFetch: fetch, parentPath: "/missing/nested"}
	rejected := in
	rejected.urlFetch = strings.Replace(fetch, `"version":1`, `"version":2`, 1)
	resp, body := sendUpload(t, ts.URL, ts.Client(), s.RootID(), rejected)
	require.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode, body)
	resp, body = sendUpload(t, ts.URL, ts.Client(), s.RootID(), in)
	require.Equal(t, http.StatusCreated, resp.StatusCode, body)
	var receipt api.UploadReceipt
	require.NoError(t, json.Unmarshal([]byte(body), &receipt))
	resp, body = get(t, ts, fmt.Sprintf("/api/v1/nodes/%d/provenance", receipt.Node.ID), nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	var page api.ProvenancePage
	require.NoError(t, json.Unmarshal([]byte(body), &page))
	require.Len(t, page.Items, 1)
	safe := strings.Replace(fetch, "?q=1", "", 1)
	assert.JSONEq(t, safe, page.Items[0].SourceDescription)
	expected := &ingest.URLFetch{Version: 1, RequestedURL: "https://example.com/download", FinalURL: "https://example.com/filing.txt", FetchedAt: "2026-10-01T12:34:56.123Z", ETag: []byte{'W', 0xff}, LastModified: []byte("server supplied text")}
	assert.Equal(t, expected.RequestedURL, page.Items[0].OriginalPath)
	assert.Equal(t, expected, page.Items[0].URLFetch)
	resp, body = get(t, ts, "/api/v1/collections", nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	var collections api.CollectionPage
	require.NoError(t, json.Unmarshal([]byte(body), &collections))
	require.Len(t, collections.Items, 1)
	assert.JSONEq(t, safe, collections.Items[0].SourceDescription)
	assert.Equal(t, expected, collections.Items[0].URLFetch)
	assert.Equal(t, receipt.IngestID, collections.Items[0].ID)
}

func TestHistoricalURLFetchRedactsCredentials(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, nil)
	const original = "https://name:synthetic@example.com/download?token=first#section"
	const fetch = `{"version":1,"requested_url":"` + original + `","final_url":"https://name:synthetic@example.com/report.txt?token=second","fetched_at":"2026-10-01T12:34:56Z"}`
	content := []byte("earlier URL import")
	run, err := s.BeginIngest(t.Context(), "url", fetch)
	require.NoError(t, err)
	node, _, err := s.IngestFile(t.Context(), run, s.RootID(), "earlier.txt", uploadIdentity(content), int64(len(content)), "text/plain", original, "")
	require.NoError(t, err)
	resp, body := sendUpload(t, ts.URL, ts.Client(), s.RootID(), uploadRequest{name: "new.txt", content: content, expectedHash: uploadIdentity(content), expectedSize: int64(len(content)), urlFetch: fetch})
	require.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode, body)
	facts := getJSON[api.ProvenancePage](t, ts, fmt.Sprintf("/api/v1/nodes/%d/provenance", node.ID))
	collections := getJSON[api.CollectionPage](t, ts, "/api/v1/collections")
	require.Len(t, facts.Items, 1)
	require.Len(t, collections.Items, 1)
	for _, evidence := range []*ingest.URLFetch{facts.Items[0].URLFetch, collections.Items[0].URLFetch} {
		require.NotNil(t, evidence)
		require.Equal(t, "https://example.com/download", evidence.RequestedURL)
		require.Equal(t, "https://example.com/report.txt", evidence.FinalURL)
	}
	require.Equal(t, "https://example.com/download", facts.Items[0].OriginalPath)
	for _, desc := range []string{facts.Items[0].SourceDescription, collections.Items[0].SourceDescription} {
		require.NotContains(t, desc, "synthetic")
		require.NotContains(t, desc, "token=")
	}
	stored, err := s.NodeProvenance(t.Context(), node.ID, 1, 0)
	require.NoError(t, err)
	require.Equal(t, original, stored.Items[0].OriginalPath)
	require.JSONEq(t, fetch, stored.Items[0].SourceDescription)

	canonical, _, err := document.MarshalSourceMetadataV1(document.SourceMetadataV1{ContractVersion: document.SourceMetadataContractV1})
	require.NoError(t, err)
	_, err = s.PublishSourceMetadata(t.Context(), node.BlobHash, testHash("extractor"), canonical)
	require.NoError(t, err)
	checkAttachment := func(node corestore.Node, want string) {
		t.Helper()
		detail := getJSON[api.Node](t, ts, fmt.Sprintf("/api/v1/nodes/%d", node.ID))
		version := getJSON[api.ContentVersion](t, ts, "/api/v1/versions/"+node.CurrentVersionID)
		require.NotNil(t, detail.SourceMetadata)
		require.NotNil(t, version.SourceMetadata)
		assert.Equal(t, want, detail.SourceMetadata.Attachment.SourcePath)
		assert.Equal(t, want, version.SourceMetadata.Attachment.SourcePath)
	}
	checkAttachment(node, "https://example.com/download")
	caller, err := s.CreateFile(t.Context(), s.RootID(), "caller.txt", node.BlobHash, node.Size, node.MimeType)
	require.NoError(t, err)
	_, err = s.AppendNodeProvenance(t.Context(), corestore.ProvenanceAppendInput{
		NodeID: caller.ID, IfRevision: caller.Revision,
		SourceKind: "url", SourceDescription: "opaque", OriginalPath: original,
	})
	require.NoError(t, err)
	checkAttachment(caller, original)
}

func TestUploadURLRetryMatchesEarlierProvenance(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	ts, s := newTestServer(t, nil)
	content := []byte("synthetic URL import")
	const original = "https://example.com/download?signature=first#page"
	const fetch = `{"version":1,"requested_url":"` + original + `","final_url":"https://example.com/report.txt","fetched_at":"2026-10-01T12:34:56Z"}`
	// Earlier imports stored the entire requested URL.
	run, err := s.BeginIngest(ctx, "url", fetch)
	require.NoError(t, err)
	node, added, err := s.IngestFile(ctx, run, s.RootID(), "earlier.txt", uploadIdentity(content), int64(len(content)), "text/plain", original, "")
	require.NoError(t, err)
	require.True(t, added)
	before, err := s.NodeProvenance(ctx, node.ID, 100, 0)
	require.NoError(t, err)
	require.Len(t, before.Items, 1)
	require.Equal(t, original, before.Items[0].OriginalPath)

	upload := func(requested string, data []byte, status int) api.UploadReceipt {
		t.Helper()
		resp, body := sendUpload(t, ts.URL, ts.Client(), s.RootID(), uploadRequest{
			name: "report.txt", content: data, expectedHash: uploadIdentity(data), expectedSize: int64(len(data)),
			urlFetch: strings.Replace(fetch, original, requested, 1),
		})
		require.Equal(t, status, resp.StatusCode, body)
		var receipt api.UploadReceipt
		require.NoError(t, json.Unmarshal([]byte(body), &receipt))
		return receipt
	}
	for _, requested := range []string{original, "https://example.com/download?signature=second", "https://example.com/download"} {
		skipped := upload(requested, content, http.StatusOK)
		require.Empty(t, skipped.IngestID)
		require.Equal(t, node.ID, skipped.Node.ID)
		require.Equal(t, node.Revision, skipped.Node.Revision)
	}
	after, err := s.NodeProvenance(ctx, node.ID, 100, 0)
	require.NoError(t, err)
	require.Equal(t, before.Items, after.Items)

	other := upload("https://example.com/other?signature=third", content, http.StatusCreated)
	page := getJSON[api.ProvenancePage](t, ts, fmt.Sprintf("/api/v1/nodes/%d/provenance", other.Node.ID))
	require.Len(t, page.Items, 1)
	require.Equal(t, "https://example.com/other", page.Items[0].OriginalPath)
	require.NotContains(t, page.Items[0].SourceDescription, "signature")
	require.Equal(t, other.Node.ID, upload("https://example.com/other#fragment", content, http.StatusOK).Node.ID)
	upload(original, []byte("changed content"), http.StatusCreated)
}

func TestUploadRequiresOneDestination(t *testing.T) {
	t.Parallel()
	ts, _ := newTestServer(t, nil)
	for _, query := range []string{"parent_id=1&parent_path=/", "parent_path=relative", "parent_id=0", ""} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, ts.URL+"/api/v1/uploads?name=filing.txt&"+query, strings.NewReader(""))
		require.NoError(t, err)
		req.Header.Set(api.BlobHashHeader, uploadIdentity(nil))
		req.Header.Set(api.BlobSizeHeader, "0")
		resp, err := ts.Client().Do(req)
		require.NoError(t, err)
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		_ = resp.Body.Close()
		assert.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode, query)
		if query == "parent_path=relative" {
			assert.Contains(t, string(body), "valid absolute virtual path without dot segments")
		}
	}
}
