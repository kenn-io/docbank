package api_test

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json/v2"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/packstore"

	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/store"
)

const zipTextPath = "notes/a+b & c.txt"

func zipFixture(t *testing.T, text string) []byte {
	t.Helper()
	return zipFixtureNames(t, text, zipTextPath, "notes/", "../duplicate", "duplicate", "empty.txt", "nested.zip")
}

func zipFixtureNames(t *testing.T, text string, names ...string) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	for _, name := range names {
		f, err := w.Create(name)
		require.NoError(t, err)
		switch name {
		case zipTextPath:
			_, err = io.WriteString(f, text)
		case "nested.zip":
			_, err = f.Write([]byte("PK\x03\x04\x00\x00\x00\x00"))
		}
		require.NoError(t, err)
	}
	require.NoError(t, w.Close())
	return buf.Bytes()
}

func TestVersionZIPEntries(t *testing.T) {
	t.Parallel()
	for _, storage := range []string{"loose", "packed"} {
		t.Run(storage, func(t *testing.T) {
			ts, s := newTestServer(t, nil)
			const text = "project notes\n"
			n := createFileWithChecksum(t, s, "notes.zip", string(zipFixture(t, text)))
			if storage == "packed" {
				result, err := s.Blobs.Maintainer().Pack(t.Context(), packstore.PackOptions{})
				require.NoError(t, err)
				require.Equal(t, 1, result.BlobsPacked)
			}
			route := "/api/v1/versions/" + n.CurrentVersionID + "/zip-entries"
			resp, body := get(t, ts, route+"?limit=2&offset=1", nil)
			require.Equal(t, http.StatusOK, resp.StatusCode, body)
			var page api.ZIPEntryPage
			require.NoError(t, json.Unmarshal([]byte(body), &page))
			require.Equal(t, 6, page.Total)
			require.Equal(t, 2, page.Limit)
			require.Equal(t, 1, page.Offset)
			require.Len(t, page.Items, 2)
			require.True(t, page.Items[0].Directory)
			require.True(t, page.Items[1].Ambiguous)
			require.Equal(t, "duplicate", page.Items[1].Path)
			if storage == "loose" {
				resp, body = get(t, ts, route+"?offset=1000", nil)
				require.Equal(t, http.StatusOK, resp.StatusCode)
				require.Contains(t, body, `"items":[]`)
				resp, _ = get(t, ts, route+"?limit=1001", nil)
				require.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode)
			}
			paths := map[string]string{zipTextPath: text}
			if storage == "loose" {
				paths["empty.txt"] = ""
			}
			for path, want := range paths {
				resp, body = get(t, ts, route+"/content?path="+url.QueryEscape(path), nil)
				require.Equal(t, http.StatusOK, resp.StatusCode, body)
				require.Equal(t, want, body)
				require.Equal(t, n.CurrentVersionID, resp.Header.Get(api.ContentVersionHeader))
				require.Equal(t, n.BlobHash, resp.Header.Get(api.BlobHashHeader))
				require.Equal(t, strconv.FormatInt(n.Size, 10), resp.Header.Get(api.BlobSizeHeader))
				require.Empty(t, resp.Header.Get("Content-Length"))
				digest := sha256.Sum256([]byte(want))
				require.Equal(t, "sha-256=:"+base64.StdEncoding.EncodeToString(digest[:])+":", resp.Trailer.Get("Content-Digest"))
			}
			if storage == "packed" {
				return
			}
			for _, tc := range []struct {
				path   string
				status int
				code   string
			}{
				{"missing", 404, "zip_entry_not_found"},
				{"duplicate", 409, "zip_entry_ambiguous"},
				{"notes", 422, "zip_entry_unsupported"},
			} {
				resp, body = get(t, ts, route+"/content?path="+tc.path, nil)
				require.Equal(t, tc.status, resp.StatusCode)
				require.Contains(t, body, tc.code)
			}
		})
	}
}

func TestZIPDirectoryCacheRequiresRetainedVersion(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, nil)
	ctx := t.Context()
	raw := zipFixture(t, "original")
	n := createFileWithChecksum(t, s, "first.zip", string(raw))
	other := createFileWithChecksum(t, s, "second.zip", string(raw))
	route := "/api/v1/versions/" + n.CurrentVersionID + "/zip-entries"
	otherRoute := "/api/v1/versions/" + other.CurrentVersionID + "/zip-entries"
	loose := filepath.Join(s.BlobsDir, n.BlobHash[:2], n.BlobHash)
	corrupt := bytes.Clone(raw)
	corrupt[len(corrupt)-1] ^= 1
	require.NoError(t, os.WriteFile(loose, corrupt, 0o600))
	resp, _ := get(t, ts, route, nil)
	require.Equal(t, http.StatusInternalServerError, resp.StatusCode)
	require.NoError(t, os.WriteFile(loose, raw, 0o600))
	resp, _ = get(t, ts, route, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)

	// A different version of the same hash must hit the verified directory,
	// even when the physical source can no longer pass a second hash check.
	require.NoError(t, os.WriteFile(loose, corrupt, 0o600))
	_, _, err := s.Trash(ctx, other.ID, other.Revision)
	require.NoError(t, err)
	resp, body := get(t, ts, otherRoute+"?limit=1", nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	require.Contains(t, body, zipTextPath)
	require.NoError(t, os.WriteFile(loose, raw, 0o600))
	hash, size, err := s.Blobs.WriteContext(ctx, strings.NewReader("replacement"))
	require.NoError(t, err)
	replaced, _, err := s.ReplaceContent(ctx, n.ID, n.Revision, hash, size, "text/plain")
	require.NoError(t, err)
	_, err = s.PruneContentVersions(ctx, n.ID, replaced.Revision, store.VersionPruneSelector{VersionIDs: []string{n.CurrentVersionID}}, true)
	require.NoError(t, err)
	for _, suffix := range []string{"", "/content?path=empty.txt"} {
		resp, _ = get(t, ts, route+suffix, nil)
		require.Equal(t, http.StatusNotFound, resp.StatusCode)
		resp, _ = get(t, ts, otherRoute+suffix, nil)
		require.Equal(t, http.StatusOK, resp.StatusCode)
	}
}

func TestZIPEntryAbortsWithoutDigest(t *testing.T) {
	t.Parallel()
	for _, fault := range []string{"crc", "archive tail"} {
		t.Run(fault, func(t *testing.T) {
			ts, s := newTestServer(t, nil)
			raw := zipFixtureNames(t, strings.Repeat("record\n", 4096), zipTextPath)
			if fault == "crc" {
				central := bytes.Index(raw, []byte("PK\x01\x02"))
				binary.LittleEndian.PutUint32(raw[central+16:], 0)
			}
			n := createFileWithChecksum(t, s, "bad.zip", string(raw))
			route := "/api/v1/versions/" + n.CurrentVersionID + "/zip-entries"
			resp, body := get(t, ts, route, nil)
			require.Equal(t, http.StatusOK, resp.StatusCode, body)
			if fault == "archive tail" {
				raw[len(raw)-1] ^= 1
				require.NoError(t, os.WriteFile(filepath.Join(s.BlobsDir, n.BlobHash[:2], n.BlobHash), raw, 0o600))
			}
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+route+"/content?path="+url.QueryEscape(zipTextPath), nil)
			require.NoError(t, err)
			resp, err = ts.Client().Do(req)
			require.NoError(t, err)
			defer func() { _ = resp.Body.Close() }()
			require.Equal(t, http.StatusOK, resp.StatusCode)
			_, err = io.ReadAll(resp.Body)
			require.Error(t, err)
			require.Empty(t, resp.Trailer.Get("Content-Digest"))
		})
	}
}

func TestZIPDirectoryErrors(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, nil)
	raw := zipFixture(t, "")
	binary.LittleEndian.PutUint32(raw[len(raw)-10:], 9<<20)
	for _, tc := range []struct {
		data, code string
		status     int
	}{
		{"plain text", "zip_invalid", 422},
		{string(raw), "zip_limit", 413},
	} {
		n := createFileWithChecksum(t, s, tc.code+".zip", tc.data)
		resp, body := get(t, ts, "/api/v1/versions/"+n.CurrentVersionID+"/zip-entries", nil)
		require.Equal(t, tc.status, resp.StatusCode, body)
		require.Contains(t, body, tc.code)
	}
}
