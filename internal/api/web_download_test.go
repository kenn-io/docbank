package api_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"hash/crc32"
	"image"
	"io"
	"mime"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/document/media/mediatest"
	"go.kenn.io/docbank/internal/api"
)

func TestWebDownloadVerifiesBeforeOneUseBrowserHandoff(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, nil)
	const content = "synthetic quarterly report\n"
	document := createFileWithContent(t, ts, s, "/quarterly-report.txt", content)

	sessionRequest, err := http.NewRequestWithContext(t.Context(),
		http.MethodPost, ts.URL+"/api/daemon/web-session", nil,
	)
	require.NoError(t, err)
	sessionResponse, err := ts.Client().Do(sessionRequest)
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, sessionResponse.StatusCode)
	var session struct {
		Token string `json:"token"`
	}
	require.NoError(t, json.UnmarshalRead(sessionResponse.Body, &session))
	require.NoError(t, sessionResponse.Body.Close())

	requestBody, err := json.Marshal(map[string]any{
		"node_id": document.ID, "revision": document.Revision,
		"version_id": document.CurrentVersionID, "blob_hash": document.BlobHash,
		"size": document.Size,
	})
	require.NoError(t, err)
	prepareRequest, err := http.NewRequestWithContext(t.Context(),
		http.MethodPost, ts.URL+"/api/daemon/web-download", bytes.NewReader(requestBody),
	)
	require.NoError(t, err)
	prepareRequest.Header["X-Api-Key"] = []string{""}
	prepareRequest.Header.Set(api.WebSessionHeader, session.Token)
	prepareRequest.Header.Set("Content-Type", "application/json")
	prepareResponse, err := ts.Client().Do(prepareRequest)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, prepareResponse.StatusCode)
	assert.Equal(t, "application/x-ndjson", prepareResponse.Header.Get("Content-Type"))

	var events []struct {
		Phase     string `json:"phase"`
		Received  int64  `json:"received"`
		Total     int64  `json:"total"`
		URL       string `json:"url"`
		Name      string `json:"name"`
		VersionID string `json:"version_id"`
		BlobHash  string `json:"blob_hash"`
	}
	decoder := jsontext.NewDecoder(prepareResponse.Body)
	for {
		var event struct {
			Phase     string `json:"phase"`
			Received  int64  `json:"received"`
			Total     int64  `json:"total"`
			URL       string `json:"url"`
			Name      string `json:"name"`
			VersionID string `json:"version_id"`
			BlobHash  string `json:"blob_hash"`
		}
		err := json.UnmarshalDecode(decoder, &event)
		if errors.Is(err, io.EOF) {
			break
		}
		require.NoError(t, err)
		events = append(events, event)
	}
	require.NoError(t, prepareResponse.Body.Close())
	require.GreaterOrEqual(t, len(events), 2)
	assert.Equal(t, "progress", events[0].Phase)
	ready := events[len(events)-1]
	assert.Equal(t, "ready", ready.Phase)
	assert.Equal(t, document.Size, ready.Received)
	assert.Equal(t, document.Size, ready.Total)
	assert.Equal(t, document.Name, ready.Name)
	assert.Equal(t, document.CurrentVersionID, ready.VersionID)
	assert.Equal(t, document.BlobHash, ready.BlobHash)
	require.Contains(t, ready.URL, "?ticket=")

	downloadRequest, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+ready.URL, nil)
	require.NoError(t, err)
	downloadRequest.Header["X-Api-Key"] = []string{""}
	downloadResponse, err := ts.Client().Do(downloadRequest)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, downloadResponse.StatusCode)
	downloaded, err := io.ReadAll(downloadResponse.Body)
	require.NoError(t, err)
	require.NoError(t, downloadResponse.Body.Close())
	assert.Equal(t, content, string(downloaded))
	assert.Equal(t, strconv.FormatInt(document.Size, 10),
		downloadResponse.Header.Get("Content-Length"))
	assert.Equal(t, document.CurrentVersionID,
		downloadResponse.Header.Get(api.ContentVersionHeader))
	assert.Equal(t, document.BlobHash, downloadResponse.Header.Get(api.BlobHashHeader))
	sum := sha256.Sum256([]byte(content))
	assert.Equal(t, "sha-256=:"+base64.StdEncoding.EncodeToString(sum[:])+":",
		downloadResponse.Header.Get("Content-Digest"))
	disposition, params, err := mime.ParseMediaType(
		downloadResponse.Header.Get("Content-Disposition"),
	)
	require.NoError(t, err)
	assert.Equal(t, "attachment", disposition)
	assert.Equal(t, document.Name, params["filename"])

	reusedRequest, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+ready.URL, nil)
	require.NoError(t, err)
	reusedRequest.Header["X-Api-Key"] = []string{""}
	reusedResponse, err := ts.Client().Do(reusedRequest)
	require.NoError(t, err)
	assert.Equal(t, http.StatusNotFound, reusedResponse.StatusCode)
	require.NoError(t, reusedResponse.Body.Close())
}

func TestWebDownloadPreparesOneRetainedVersion(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, nil)
	const historicalContent = "synthetic first edition\n"
	document := createFileWithContent(t, ts, s, "/report.txt", historicalContent)
	historical, err := s.ContentVersionByID(t.Context(), document.CurrentVersionID)
	require.NoError(t, err)
	replacementHash, replacementSize, err := s.Blobs.WriteContext(t.Context(), strings.NewReader("second edition\n"))
	require.NoError(t, err)
	document, _, err = s.ReplaceContent(
		t.Context(), document.ID, document.Revision,
		replacementHash, replacementSize, "text/plain",
	)
	require.NoError(t, err)

	requestBody, err := json.Marshal(map[string]any{
		"node_id": document.ID, "revision": document.Revision,
		"version_id": historical.ID, "blob_hash": historical.BlobHash,
		"size": historical.Size,
	})
	require.NoError(t, err)
	request, err := http.NewRequestWithContext(t.Context(),
		http.MethodPost, ts.URL+"/api/daemon/web-download", bytes.NewReader(requestBody),
	)
	require.NoError(t, err)
	request.Header.Set("Content-Type", "application/json")
	response, err := ts.Client().Do(request)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, response.StatusCode)

	var ready struct {
		Phase     string `json:"phase"`
		URL       string `json:"url"`
		VersionID string `json:"version_id"`
		BlobHash  string `json:"blob_hash"`
	}
	decoder := jsontext.NewDecoder(response.Body)
	for {
		var event struct {
			Phase     string `json:"phase"`
			URL       string `json:"url"`
			VersionID string `json:"version_id"`
			BlobHash  string `json:"blob_hash"`
		}
		err := json.UnmarshalDecode(decoder, &event)
		if errors.Is(err, io.EOF) {
			break
		}
		require.NoError(t, err)
		if event.Phase == "ready" {
			ready = event
		}
	}
	require.NoError(t, response.Body.Close())
	require.NotEmpty(t, ready.URL)
	assert.Equal(t, historical.ID, ready.VersionID)
	assert.Equal(t, historical.BlobHash, ready.BlobHash)

	request, err = http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+ready.URL, nil)
	require.NoError(t, err)
	download, err := ts.Client().Do(request)
	require.NoError(t, err)
	body, err := io.ReadAll(download.Body)
	require.NoError(t, err)
	require.NoError(t, download.Body.Close())
	require.Equal(t, http.StatusOK, download.StatusCode)
	assert.Equal(t, historicalContent, string(body))
	assert.Equal(t, historical.ID, download.Header.Get(api.ContentVersionHeader))
	assert.Equal(t, historical.BlobHash, download.Header.Get(api.BlobHashHeader))
}

func TestWebDownloadRejectsAStaleSelectionBeforeStaging(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, nil)
	document := createFileWithContent(t, ts, s, "/report.txt", "report")

	requestBody, err := json.Marshal(map[string]any{
		"node_id": document.ID, "revision": document.Revision + 1,
		"version_id": document.CurrentVersionID, "blob_hash": document.BlobHash,
		"size": document.Size,
	})
	require.NoError(t, err)
	request, err := http.NewRequestWithContext(t.Context(),
		http.MethodPost, ts.URL+"/api/daemon/web-download", bytes.NewReader(requestBody),
	)
	require.NoError(t, err)
	request.Header.Set("Content-Type", "application/json")
	response, err := ts.Client().Do(request)
	require.NoError(t, err)
	assert.Equal(t, http.StatusConflict, response.StatusCode)
	var problem struct {
		Code string `json:"code"`
	}
	require.NoError(t, json.UnmarshalRead(response.Body, &problem))
	require.NoError(t, response.Body.Close())
	assert.Equal(t, "download_selection_stale", problem.Code)
}

func TestWebPreviewRejectsIneligibleAndOversizedSourcesBeforeStaging(t *testing.T) {
	t.Parallel()
	t.Run("active document MIME", func(t *testing.T) {
		ts, s := newTestServer(t, nil)
		hash, size, err := s.Blobs.WriteContext(t.Context(), strings.NewReader("<script>top.location='https://example.invalid'</script>"))
		require.NoError(t, err)
		document, err := s.CreateFile(t.Context(), s.RootID(), "hostile.html", hash, size, "text/html")
		require.NoError(t, err)

		response := prepareWebDownload(t, ts, "", map[string]any{
			"node_id": document.ID, "revision": document.Revision,
			"version_id": document.CurrentVersionID, "blob_hash": document.BlobHash,
			"size": document.Size, "purpose": "preview",
		})
		assert.Equal(t, http.StatusUnprocessableEntity, response.StatusCode)
		var problem struct {
			Code string `json:"code"`
		}
		require.NoError(t, json.UnmarshalRead(response.Body, &problem))
		require.NoError(t, response.Body.Close())
		assert.Equal(t, "preview_unsupported", problem.Code)
	})

	t.Run("text larger than sixteen MiB", func(t *testing.T) {
		ts, s := newTestServer(t, nil)
		document := createFileWithContent(t, ts, s, "/oversized.txt", strings.Repeat("x", (16<<20)+1))

		response := prepareWebDownload(t, ts, "", map[string]any{
			"node_id": document.ID, "revision": document.Revision,
			"version_id": document.CurrentVersionID, "blob_hash": document.BlobHash,
			"size": document.Size, "purpose": "preview",
		})
		assert.Equal(t, http.StatusRequestEntityTooLarge, response.StatusCode)
		var problem struct {
			Code string `json:"code"`
		}
		require.NoError(t, json.UnmarshalRead(response.Body, &problem))
		require.NoError(t, response.Body.Close())
		assert.Equal(t, "preview_too_large", problem.Code)
	})
}

func TestWebPreviewDetectedTextMediaTypes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		fileName string
		mimeType string
		content  string
	}{
		{name: "ndjson", fileName: "events.jsonl", mimeType: "application/x-ndjson", content: "{\"seq\":1}\n"},
		{name: "jsonl", fileName: "legacy.jsonl", mimeType: "application/jsonl", content: "{\"seq\":1}\n"},
		{name: "xml", fileName: "feed.xml", mimeType: "application/xml", content: "<?xml version=\"1.0\"?><root/>\n"},
		{name: "yaml", fileName: "config.yaml", mimeType: "application/yaml", content: "name: studio\n"},
		{name: "tex", fileName: "paper.tex", mimeType: "application/x-tex", content: "\\documentclass{article}\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts, s := newTestServer(t, nil)
			hash, size, err := s.Blobs.WriteContext(t.Context(), strings.NewReader(tc.content))
			require.NoError(t, err)
			document, err := s.CreateFile(t.Context(), s.RootID(), tc.fileName, hash, size, tc.mimeType)
			require.NoError(t, err)

			response := prepareWebDownload(t, ts, "", map[string]any{
				"node_id": document.ID, "revision": document.Revision,
				"version_id": document.CurrentVersionID, "blob_hash": document.BlobHash,
				"size": document.Size, "purpose": "preview",
			})
			require.Equal(t, http.StatusOK, response.StatusCode)
			previewURL := readyWebDownloadURL(t, response)
			request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+previewURL, nil)
			require.NoError(t, err)
			preview, err := ts.Client().Do(request)
			require.NoError(t, err)
			defer func() { require.NoError(t, preview.Body.Close()) }()
			require.Equal(t, http.StatusOK, preview.StatusCode)
			assert.Equal(t, tc.mimeType, preview.Header.Get("Content-Type"))
			data, err := io.ReadAll(preview.Body)
			require.NoError(t, err)
			assert.Equal(t, tc.content, string(data))
		})
	}

	t.Run("unsupported charset on detected text media type", func(t *testing.T) {
		ts, s := newTestServer(t, nil)
		hash, size, err := s.Blobs.WriteContext(t.Context(), strings.NewReader("name: studio\n"))
		require.NoError(t, err)
		document, err := s.CreateFile(t.Context(), s.RootID(), "config.yaml", hash, size, "application/yaml; charset=latin1")
		require.NoError(t, err)

		response := prepareWebDownload(t, ts, "", map[string]any{
			"node_id": document.ID, "revision": document.Revision,
			"version_id": document.CurrentVersionID, "blob_hash": document.BlobHash,
			"size": document.Size, "purpose": "preview",
		})
		assert.Equal(t, http.StatusUnprocessableEntity, response.StatusCode)
		var problem struct {
			Code string `json:"code"`
		}
		require.NoError(t, json.UnmarshalRead(response.Body, &problem))
		require.NoError(t, response.Body.Close())
		assert.Equal(t, "preview_unsupported", problem.Code)
	})
}

func TestWebPreviewPDF(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, nil)
	content := "%PDF-1.7\nsynthetic PDF download bytes\n%%EOF\n"
	hash, size, err := s.Blobs.WriteContext(t.Context(), strings.NewReader(content))
	require.NoError(t, err)
	document, err := s.CreateFile(t.Context(), s.RootID(), "report.pdf", hash, size, "application/pdf")
	require.NoError(t, err)
	response := prepareWebDownload(t, ts, "", map[string]any{
		"node_id": document.ID, "revision": document.Revision,
		"version_id": document.CurrentVersionID, "blob_hash": document.BlobHash,
		"size": document.Size, "purpose": "preview",
	})
	require.Equal(t, http.StatusOK, response.StatusCode)
	previewURL := readyWebDownloadURL(t, response)
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+previewURL, nil)
	require.NoError(t, err)
	preview, err := ts.Client().Do(request)
	require.NoError(t, err)
	defer func() { require.NoError(t, preview.Body.Close()) }()
	require.Equal(t, http.StatusOK, preview.StatusCode)
	assert.Equal(t, "application/pdf", preview.Header.Get("Content-Type"))
	data, err := io.ReadAll(preview.Body)
	require.NoError(t, err)
	assert.Equal(t, content, string(data))
}

func TestWebPreviewTicketCancellationIsOwnerScopedAndSessionRevoked(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, nil)
	document := createFileWithContent(t, ts, s, "/report.txt", "selected preview\n")
	firstSession := issueWebSession(t, ts)
	otherSession := issueWebSession(t, ts)
	authority := map[string]any{
		"node_id": document.ID, "revision": document.Revision,
		"version_id": document.CurrentVersionID, "blob_hash": document.BlobHash,
		"size": document.Size, "purpose": "preview",
	}

	firstURL := readyWebDownloadURL(t, prepareWebDownload(t, ts, firstSession, authority))
	response := cancelWebDownload(t, ts, otherSession, firstURL)
	assert.Equal(t, http.StatusNotFound, response.StatusCode)
	require.NoError(t, response.Body.Close())
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+firstURL, nil)
	require.NoError(t, err)
	response, err = ts.Client().Do(request)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, response.StatusCode)
	require.NoError(t, response.Body.Close())

	// Serving a file consumes its ticket before the browser receives the body.
	// Closing that preview can still send a cancellation for the same ticket.
	response = cancelWebDownload(t, ts, firstSession, firstURL)
	assert.Equal(t, http.StatusNoContent, response.StatusCode)
	require.NoError(t, response.Body.Close())

	cancelledURL := readyWebDownloadURL(t, prepareWebDownload(t, ts, firstSession, authority))
	response = cancelWebDownload(t, ts, firstSession, cancelledURL)
	assert.Equal(t, http.StatusNoContent, response.StatusCode)
	require.NoError(t, response.Body.Close())
	request, err = http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+cancelledURL, nil)
	require.NoError(t, err)
	response, err = ts.Client().Do(request)
	require.NoError(t, err)
	assert.Equal(t, http.StatusNotFound, response.StatusCode)
	require.NoError(t, response.Body.Close())

	response = cancelWebDownload(t, ts, firstSession, cancelledURL)
	assert.Equal(t, http.StatusNoContent, response.StatusCode)
	require.NoError(t, response.Body.Close())

	revokedURL := readyWebDownloadURL(t, prepareWebDownload(t, ts, firstSession, authority))
	revoke, err := http.NewRequestWithContext(t.Context(), http.MethodDelete, ts.URL+"/api/daemon/web-session", nil)
	require.NoError(t, err)
	revoke.Header.Set(api.WebSessionHeader, firstSession)
	response, err = ts.Client().Do(revoke)
	require.NoError(t, err)
	assert.Equal(t, http.StatusNoContent, response.StatusCode)
	require.NoError(t, response.Body.Close())
	request, err = http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+revokedURL, nil)
	require.NoError(t, err)
	response, err = ts.Client().Do(request)
	require.NoError(t, err)
	assert.Equal(t, http.StatusNotFound, response.StatusCode)
	require.NoError(t, response.Body.Close())
}

func TestWebPreviewRejectsRasterDimensionsBeforePublishingTicket(t *testing.T) {
	t.Parallel()
	valid, err := os.ReadFile(filepath.Join("..", "processing", "testdata", "visual-preview-sized.webp"))
	require.NoError(t, err)
	config, _, err := image.DecodeConfig(bytes.NewReader(valid))
	require.NoError(t, err)
	for _, test := range []struct {
		name, mime string
		data       []byte
		ready      bool
	}{
		{"oversized.png", "image/png", oversizedPNGHeader(100_000, 100_000), false},
		{"valid.webp", "image/webp", valid, true},
		{"animated.webp", "image/webp", webPreviewAnimatedWebP(valid, config.Width, config.Height), true},
		{"oversized-dimension.webp", "image/webp", mediatest.WebP(16_385, 1), false},
		{"oversized-pixels.webp", "image/webp", mediatest.WebP(8_000, 8_000), false},
		{"malformed.webp", "image/webp", []byte("bad WebP"), false},
	} {
		t.Run(test.name, func(t *testing.T) {
			ts, s := newTestServer(t, nil)
			hash, size, err := s.Blobs.WriteContext(t.Context(), bytes.NewReader(test.data))
			require.NoError(t, err)
			node, err := s.CreateFile(t.Context(), s.RootID(), test.name, hash, size, test.mime)
			require.NoError(t, err)
			response := prepareWebDownload(t, ts, "", map[string]any{"node_id": node.ID, "revision": node.Revision, "version_id": node.CurrentVersionID, "blob_hash": node.BlobHash, "size": node.Size, "purpose": "preview"})
			if test.ready {
				previewURL := readyWebDownloadURL(t, response)
				request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+previewURL, nil)
				require.NoError(t, err)
				preview, err := ts.Client().Do(request)
				require.NoError(t, err)
				require.Equal(t, http.StatusOK, preview.StatusCode)
				content, err := io.ReadAll(preview.Body)
				require.NoError(t, err)
				require.NoError(t, preview.Body.Close())
				require.Equal(t, test.data, content)
				return
			}
			data, err := io.ReadAll(response.Body)
			require.NoError(t, err)
			require.NoError(t, response.Body.Close())
			require.Equal(t, http.StatusOK, response.StatusCode)
			require.Contains(t, string(data), `"phase":"error"`)
			require.NotContains(t, string(data), `"phase":"ready"`)
			if strings.HasPrefix(test.name, "oversized") {
				require.Contains(t, string(data), "dimensions exceed the safe preview limit")
			}
		})
	}
}

func webPreviewAnimatedWebP(source []byte, width, height int) []byte {
	chunk := func(kind string, payload []byte) []byte {
		out := append([]byte(kind), binary.LittleEndian.AppendUint32(nil, uint32(len(payload)))...)
		out = append(out, payload...)
		if len(payload)%2 != 0 {
			out = append(out, 0)
		}
		return out
	}
	put24 := func(target []byte, value int) {
		target[0], target[1], target[2] = byte(value), byte(value>>8), byte(value>>16)
	}
	header := make([]byte, 10)
	put24(header[4:7], width-1)
	put24(header[7:10], height-1)
	header[0] = 2
	body := chunk("VP8X", header)
	body = append(body, chunk("ANIM", make([]byte, 6))...)
	frame := make([]byte, 16+len(source)-12)
	put24(frame[6:9], width-1)
	put24(frame[9:12], height-1)
	put24(frame[12:15], 100)
	copy(frame[16:], source[12:])
	for range 2 {
		body = append(body, chunk("ANMF", frame)...)
	}
	result := append([]byte("RIFF"), binary.LittleEndian.AppendUint32(nil, uint32(len(body)+4))...)
	result = append(result, []byte("WEBP")...)
	return append(result, body...)
}

func oversizedPNGHeader(width, height uint32) []byte {
	var out bytes.Buffer
	out.Write([]byte{137, 80, 78, 71, 13, 10, 26, 10})
	ihdr := make([]byte, 13)
	binary.BigEndian.PutUint32(ihdr[0:4], width)
	binary.BigEndian.PutUint32(ihdr[4:8], height)
	ihdr[8], ihdr[9], ihdr[10], ihdr[11], ihdr[12] = 8, 2, 0, 0, 0
	writePNGChunk(&out, "IHDR", ihdr)
	writePNGChunk(&out, "IEND", nil)
	return out.Bytes()
}

func writePNGChunk(out *bytes.Buffer, kind string, payload []byte) {
	_ = binary.Write(out, binary.BigEndian, uint32(len(payload)))
	_, _ = out.WriteString(kind)
	_, _ = out.Write(payload)
	crc := crc32.NewIEEE()
	_, _ = crc.Write([]byte(kind))
	_, _ = crc.Write(payload)
	_ = binary.Write(out, binary.BigEndian, crc.Sum32())
}

func issueWebSession(t *testing.T, ts *httptest.Server) string {
	t.Helper()
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, ts.URL+"/api/daemon/web-session", nil)
	require.NoError(t, err)
	request.Header.Set("Content-Type", "")
	response, err := ts.Client().Do(request)
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, response.StatusCode)
	var session struct {
		Token string `json:"token"`
	}
	require.NoError(t, json.UnmarshalRead(response.Body, &session))
	require.NoError(t, response.Body.Close())
	return session.Token
}

func prepareWebDownload(
	t *testing.T, ts *httptest.Server, session string, authority map[string]any,
) *http.Response {
	t.Helper()
	body, err := json.Marshal(authority)
	require.NoError(t, err)
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, ts.URL+"/api/daemon/web-download", bytes.NewReader(body))
	require.NoError(t, err)
	request.Header.Set("Content-Type", "application/json")
	if session != "" {
		request.Header["X-Api-Key"] = []string{""}
		request.Header.Set(api.WebSessionHeader, session)
	}
	response, err := ts.Client().Do(request)
	require.NoError(t, err)
	return response
}

func readyWebDownloadURL(t *testing.T, response *http.Response) string {
	t.Helper()
	require.Equal(t, http.StatusOK, response.StatusCode)
	decoder := jsontext.NewDecoder(response.Body)
	var readyURL string
	for {
		var event struct {
			Phase string `json:"phase"`
			URL   string `json:"url"`
		}
		err := json.UnmarshalDecode(decoder, &event)
		if errors.Is(err, io.EOF) {
			break
		}
		require.NoError(t, err)
		if event.Phase == "ready" {
			readyURL = event.URL
		}
	}
	require.NoError(t, response.Body.Close())
	require.NotEmpty(t, readyURL)
	return readyURL
}

func cancelWebDownload(
	t *testing.T, ts *httptest.Server, session, readyURL string,
) *http.Response {
	t.Helper()
	ticket := strings.TrimPrefix(readyURL, "/api/daemon/web-download/file?ticket=")
	require.NotEqual(t, readyURL, ticket)
	request, err := http.NewRequestWithContext(t.Context(),
		http.MethodDelete, ts.URL+"/api/daemon/web-download?ticket="+ticket, nil,
	)
	require.NoError(t, err)
	request.Header["X-Api-Key"] = []string{""}
	request.Header.Set(api.WebSessionHeader, session)
	response, err := ts.Client().Do(request)
	require.NoError(t, err)
	return response
}

func TestWebZIPEntryPreview(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, nil)
	const text = "synthetic meeting notes\n"
	n := createFileWithChecksum(t, s, "preview.zip", string(zipFixture(t, text)))
	session := issueWebSession(t, ts)
	route := "/api/v1/versions/" + n.CurrentVersionID + "/zip-entries"
	headers := map[string]string{"X-Api-Key": "", api.WebSessionHeader: session}
	resp, body := get(t, ts, route+"?limit=1&offset=0", headers)
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	require.Contains(t, body, zipTextPath)
	for _, suffix := range []string{"/content?path=empty.txt", "?other=1", "?limit=1&limit=2"} {
		resp, _ = get(t, ts, route+suffix, headers)
		require.Equal(t, http.StatusForbidden, resp.StatusCode, suffix)
	}

	request := map[string]any{
		"node_id": n.ID, "revision": n.Revision, "version_id": n.CurrentVersionID,
		"blob_hash": n.BlobHash, "size": n.Size, "purpose": "preview", "zip_entry": zipTextPath,
	}
	resp = prepareWebDownload(t, ts, session, request)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	decoder := jsontext.NewDecoder(resp.Body)
	var ready struct {
		Phase     string `json:"phase"`
		Received  int64  `json:"received"`
		Total     int64  `json:"total"`
		URL       string `json:"url"`
		Name      string `json:"name"`
		VersionID string `json:"version_id"`
		BlobHash  string `json:"blob_hash"`
	}
	for {
		require.NoError(t, json.UnmarshalDecode(decoder, &ready))
		require.Equal(t, int64(len(text)), ready.Total)
		if ready.Phase != "progress" {
			break
		}
	}
	require.NoError(t, resp.Body.Close())
	require.Equal(t, "ready", ready.Phase)
	require.Equal(t, "a+b & c.txt", ready.Name)
	require.Equal(t, n.CurrentVersionID, ready.VersionID)
	require.Equal(t, ready.Total, ready.Received)
	sum := sha256.Sum256([]byte(text))
	require.Equal(t, hex.EncodeToString(sum[:]), ready.BlobHash)
	resp, body = get(t, ts, ready.URL, map[string]string{"X-Api-Key": ""})
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, text, body)
	require.Equal(t, ready.BlobHash, resp.Header.Get(api.BlobHashHeader))
	require.Equal(t, ready.VersionID, resp.Header.Get(api.ContentVersionHeader))
	require.Equal(t, strconv.Itoa(len(text)), resp.Header.Get(api.BlobSizeHeader))
	require.Equal(t, "sha-256=:"+base64.StdEncoding.EncodeToString(sum[:])+":", resp.Header.Get("Content-Digest"))
	require.Contains(t, resp.Header.Get("Content-Type"), "text/plain")
	resp, _ = get(t, ts, ready.URL, nil)
	require.Equal(t, http.StatusNotFound, resp.StatusCode)

	request["zip_entry"] = "nested.zip"
	resp = prepareWebDownload(t, ts, session, request)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	data, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Contains(t, string(data), `"code":"preview_unsupported"`)
	require.NotContains(t, string(data), `"phase":"ready"`)
}

func TestWebZIPEntryRefusals(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, nil)
	raw := zipFixtureNames(t, "data", zipTextPath)
	central := bytes.Index(raw, []byte("PK\x01\x02"))
	binary.LittleEndian.PutUint32(raw[central+24:], (64<<20)+1)
	n := createFileWithChecksum(t, s, "large.zip", string(raw))
	request := map[string]any{
		"node_id": n.ID, "revision": n.Revision, "version_id": n.CurrentVersionID,
		"blob_hash": n.BlobHash, "size": n.Size, "purpose": "preview", "zip_entry": zipTextPath,
	}
	check := func(status int, code string) {
		t.Helper()
		resp := prepareWebDownload(t, ts, "", request)
		defer func() { _ = resp.Body.Close() }()
		var problem api.Error
		require.NoError(t, json.UnmarshalRead(resp.Body, &problem))
		require.Equal(t, status, resp.StatusCode, problem.Detail)
		require.Equal(t, code, problem.Code)
	}
	check(413, "preview_too_large")
	request["provider"] = "hosted"
	check(422, "validation")
	delete(request, "provider")
	request["purpose"] = ""
	check(422, "validation")
	request["purpose"] = "preview"
	request["revision"] = n.Revision + 1
	check(409, "download_selection_stale")
	request["revision"] = n.Revision
	request["size"] = n.Size + 1
	check(409, "download_selection_stale")
	request["size"] = n.Size
	_, _, err := s.Trash(t.Context(), n.ID, n.Revision)
	require.NoError(t, err)
	check(404, "not_found")
	require.NoDirExists(t, filepath.Join(filepath.Dir(s.DBPath), "web-downloads"))
}

func TestWebZIPEntryVerificationFailure(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, nil)
	raw := zipFixtureNames(t, "data", zipTextPath)
	central := bytes.Index(raw, []byte("PK\x01\x02"))
	binary.LittleEndian.PutUint32(raw[central+16:], 0)
	n := createFileWithChecksum(t, s, "bad-crc.zip", string(raw))
	resp := prepareWebDownload(t, ts, "", map[string]any{
		"node_id": n.ID, "revision": n.Revision, "version_id": n.CurrentVersionID,
		"blob_hash": n.BlobHash, "size": n.Size, "purpose": "preview", "zip_entry": zipTextPath,
	})
	require.Equal(t, http.StatusOK, resp.StatusCode)
	data, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Contains(t, string(data), `"phase":"error"`)
	require.Contains(t, string(data), `"code":"zip_entry_damaged"`)
	require.NotContains(t, string(data), "run docbank verify")
	require.NotContains(t, string(data), `"phase":"ready"`)
	files, err := os.ReadDir(filepath.Join(filepath.Dir(s.DBPath), "web-downloads"))
	require.NoError(t, err)
	require.Empty(t, files)
}
