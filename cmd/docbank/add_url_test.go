package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/modelruntimetest"
)

func TestAddURLImportsEvidence(t *testing.T) {
	home := t.TempDir()
	t.Setenv("DOCBANK_HOME", home)
	binary := buildDocbank(t)
	t.Cleanup(func() { _, _ = daemonconn.Stop(context.Background(), home) })
	content := "synthetic filing\n"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "synthetic-token", r.URL.Query().Get("signature"))
		// Stop the daemon the CLI started before downloading, so the upload must start a new one.
		stopped, err := daemonconn.Stop(r.Context(), home)
		assert.NoError(t, err)
		assert.NotNil(t, stopped, "the daemon should be running when the download starts")
		_, _ = io.WriteString(w, content)
	}))
	defer server.Close()
	requested := server.URL + "/filing.txt?signature=synthetic-token"
	command := exec.CommandContext(t.Context(), binary, "document", "add", requested, "--allow-http", "--dest", "/cases/filings", "--json")
	out, err := command.CombinedOutput()
	require.NoError(t, err, string(out))
	var report api.IngestReport
	require.NoError(t, json.Unmarshal(out, &report))
	assert.Equal(t, 1, report.Added)
	require.NotEmpty(t, report.IngestID)
	ingestID := report.IngestID
	evidence, err := exec.CommandContext(t.Context(), binary, "document", "provenance", "/cases/filings/filing.txt", "--json").CombinedOutput()
	require.NoError(t, err)
	var page api.ProvenancePage
	require.NoError(t, json.Unmarshal(evidence, &page))
	require.Len(t, page.Items, 1)
	assert.Equal(t, ingestID, page.Items[0].IngestID)
	require.NotNil(t, page.Items[0].URLFetch)
	assert.Equal(t, server.URL+"/filing.txt", page.Items[0].OriginalPath)
	assert.NotContains(t, string(evidence), "synthetic-token")
}

func checkURLSpoolCleanup(t *testing.T) {
	t.Helper()
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	t.Setenv("TMP", tmp)
	t.Setenv("TEMP", tmp)
	t.Cleanup(func() {
		files, err := filepath.Glob(filepath.Join(tmp, "docbank-url-*"))
		require.NoError(t, err)
		assert.Empty(t, files)
	})
}

func TestFetchURLBoundsSchemesNamesAndCleanup(t *testing.T) {
	for _, tc := range []struct {
		name, disposition, target, finalTarget, want, message string
		etag, lastModified                                    string
		declared, bytes, cap, status                          int
		chunked                                               bool
	}{
		{name: "boundary", target: "/files/report%20one.txt?q=1", bytes: 4, cap: 4, want: "report one.txt"},
		{name: "redirect evidence", target: "/download?id=7", finalTarget: "/files/filing.txt?signature=private", bytes: 4, cap: 4, want: "filing.txt", etag: "W/\"edition-\xff\"", lastModified: "Wed, 21 Oct 2015 07:28:00 GMT"},
		{name: "disposition", disposition: `attachment; filename="server.txt"`, target: "/", bytes: 4, cap: 4, want: "server.txt"},
		{name: "newline path", target: "/report%0Aone.txt", bytes: 4, cap: 4, want: "download"},
		{name: "backslash path", target: "/report%5Cone.txt", bytes: 4, cap: 4, want: "download"},
		{name: "DEL path", target: "/report%7Fone.txt", bytes: 4, cap: 4, want: "download"},
		{name: "drive disposition", disposition: `attachment; filename="a:b.txt"`, target: "/header-name.txt", bytes: 4, cap: 4, want: "header-name.txt"},
		{name: "chunked", chunked: true, bytes: 5, cap: 4, message: "download exceeds"},
		{name: "interrupted", declared: 5, bytes: 2, cap: 5, message: "downloading:"},
		{name: "HTTP error", status: http.StatusNotFound, cap: 4, message: "fetch returned HTTP 404"},
		{name: "invalid maximum", cap: 0, message: "--max-bytes must be between"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.cap == 0 {
				_, err := fetchURL(t.Context(), http.Client{}, "https://example.com/filing.txt", false, 0)
				require.ErrorContains(t, err, tc.message)
				return
			}
			checkURLSpoolCleanup(t)
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "identity", r.Header.Get("Accept-Encoding"))
				if tc.finalTarget != "" && r.URL.Path == "/download" {
					http.Redirect(w, r, tc.finalTarget, http.StatusFound)
					return
				}
				w.Header().Set("ETag", tc.etag)
				w.Header().Set("Last-Modified", tc.lastModified)
				w.Header().Set("Content-Disposition", tc.disposition)
				if tc.status != 0 {
					w.WriteHeader(tc.status)
				}
				if tc.declared > 0 {
					w.Header().Set("Content-Length", strconv.Itoa(tc.declared))
				}
				if tc.chunked {
					assert.NoError(t, http.NewResponseController(w).Flush())
				}
				_, _ = io.WriteString(w, strings.Repeat("x", tc.bytes))
			}))
			defer server.Close()
			download, err := fetchURL(t.Context(), *server.Client(), server.URL+tc.target, false, int64(tc.cap))
			if tc.message != "" {
				require.ErrorContains(t, err, tc.message)
				assert.Nil(t, download)
			} else {
				require.NoError(t, err)
				assert.EqualValues(t, tc.bytes, download.size)
				assert.Equal(t, tc.want, download.name)
				assert.Equal(t, server.URL+strings.Split(tc.target, "?")[0], download.fetch.RequestedURL)
				final := tc.target
				if tc.finalTarget != "" {
					final = tc.finalTarget
					assert.Equal(t, []byte(tc.etag), download.fetch.ETag)
					assert.Equal(t, []byte(tc.lastModified), download.fetch.LastModified)
					assert.NotEmpty(t, download.fetch.FetchedAt)
				}
				assert.Equal(t, server.URL+strings.Split(final, "?")[0], download.fetch.FinalURL)
				require.NoError(t, download.file.Close())
				require.NoError(t, os.Remove(download.file.Name()))
			}
		})
	}
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "ok") }))
	defer plain.Close()
	credentialURL := strings.Replace(plain.URL, "://", "://user:password@", 1)
	download, err := fetchURL(t.Context(), *plain.Client(), credentialURL, true, 4)
	if download != nil {
		_ = download.file.Close()
		_ = os.Remove(download.file.Name())
	}
	require.ErrorContains(t, err, "credentials")
	redirect := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, plain.URL, http.StatusFound) }))
	defer redirect.Close()
	for _, raw := range []string{plain.URL, redirect.URL} {
		_, err := fetchURL(t.Context(), *redirect.Client(), raw, false, 4)
		require.ErrorContains(t, err, "--allow-http")
		download, err := fetchURL(t.Context(), *redirect.Client(), raw, true, 4)
		require.NoError(t, err)
		_ = download.file.Close()
		_ = os.Remove(download.file.Name())
	}
}

func TestAddURLValidatesBeforeVaultProbe(t *testing.T) {
	setupFakeDaemonWithVaultHandler(t, func(w http.ResponseWriter, r *http.Request) {
		assert.NotEqual(t, "/api/v1/vault", r.URL.Path)
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	_, err := runCLI(t, "document", "add", "http://example.com/filing.txt")
	require.ErrorContains(t, err, "--allow-http")
	_, err = runCLI(t, "document", "add", "https://example.com/filing.txt", "--max-bytes", "0")
	require.ErrorContains(t, err, "--max-bytes must be between")
}

func TestAddURLValidatesUsage(t *testing.T) {
	t.Setenv("DOCBANK_HOME", t.TempDir())
	local := writeSourceFile(t, "local.txt", "local")
	for _, tc := range []struct {
		args    []string
		message string
	}{
		{[]string{"https://example.com/filing.txt", "local.txt", "--allow-http"}, "URL import requires one URL"},
		{[]string{local, "https://example.com/filing.txt", "--allow-http"}, "URL import requires one URL"},
		{[]string{"https://example.com/filing.txt", "--allow-http", "--preflight"}, "URL import requires one URL"},
		{[]string{"https://example.com/filing.txt", "--allow-http", "--replace"}, "URL import requires one URL"},
		{[]string{"https://example.com/filing.txt", "--allow-http", "--include", "*.pdf"}, "URL import requires one URL"},
		{[]string{"https://example.com/filing.txt", "--allow-http", "--progress", "typo"}, "invalid --progress"},
	} {
		_, err := runCLI(t, append([]string{"document", "add"}, tc.args...)...)
		require.ErrorContains(t, err, tc.message)
	}
}

func TestAddURLInterruptRemovesSpool(t *testing.T) {
	if raw := os.Getenv("DOCBANK_TEST_URL_INTERRUPT"); raw != "" {
		rootCmd.SetArgs([]string{"document", "add", raw, "--allow-http"})
		if err := rootCmd.Execute(); !errors.Is(err, context.Canceled) {
			os.Exit(1)
		}
		return
	}
	if runtime.GOOS == "windows" {
		t.Skip("os.Process.Signal cannot deliver os.Interrupt on Windows")
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "prefix")
		assert.NoError(t, http.NewResponseController(w).Flush())
		<-r.Context().Done()
	}))
	defer server.Close()
	executable, err := os.Executable()
	require.NoError(t, err)
	setupFakeDaemonWithVaultHandler(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/vault" {
			assert.NoError(t, json.MarshalWrite(w, api.VaultInfo{VaultID: "test"}))
			return
		}
		http.NotFound(w, r)
	})
	tmp, home := t.TempDir(), os.Getenv("DOCBANK_HOME")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	watcher, err := fsnotify.NewWatcher()
	require.NoError(t, err)
	defer func() { _ = watcher.Close() }()
	require.NoError(t, watcher.Add(tmp))
	child := exec.CommandContext(ctx, executable, "-test.run=^TestAddURLInterruptRemovesSpool$")
	child.Env = append(os.Environ(), "DOCBANK_TEST_URL_INTERRUPT="+server.URL, "DOCBANK_HOME="+home, "TMPDIR="+tmp, "TMP="+tmp, "TEMP="+tmp)
	require.NoError(t, child.Start())
	t.Cleanup(func() { _ = child.Process.Kill() })
	// The spool appears only after the response headers arrive, so wait for its creation.
	for spooled := false; !spooled; {
		select {
		case event := <-watcher.Events:
			matched, _ := filepath.Match("docbank-url-*", filepath.Base(event.Name))
			spooled = matched && event.Has(fsnotify.Create)
		case err := <-watcher.Errors:
			require.NoError(t, err)
		case <-ctx.Done():
			require.FailNow(t, "the download never created its spool")
		}
	}
	require.NoError(t, child.Process.Signal(os.Interrupt))
	require.NoError(t, child.Wait())
	entries, err := os.ReadDir(tmp)
	require.NoError(t, err)
	assert.Empty(t, entries)
}

func TestIsURLSourcePreservesLocalColonFile(t *testing.T) {
	assert.False(t, isURLSource("https:2026.txt"))
}

func TestFetchURLContentEncoding(t *testing.T) {
	plain := bytes.Repeat([]byte("name,count\napple,3\n"), 64)
	var buf bytes.Buffer
	writer := gzip.NewWriter(&buf)
	_, err := writer.Write(plain)
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	compressed := buf.Bytes()
	limit := int64(len(plain))
	require.Less(t, int64(len(compressed)), limit)
	var empty bytes.Buffer
	writer.Reset(&empty)
	require.NoError(t, writer.Close())
	emptyMember := empty.Bytes()

	for _, tc := range []struct {
		name, filename string
		headers        []string
		body           []byte
		maxBytes       int64
		want           []byte
		message        string
	}{
		{"csv", "data.csv", []string{"gzip"}, compressed, limit, plain, ""},
		{"alias", "data.csv", []string{"identity, X-GZip"}, compressed, limit, plain, ""},
		{"gzip file", "data.csv.gz", []string{"gzip"}, compressed, limit, compressed, ""},
		{"archive", "data.TGZ", []string{"gzip"}, compressed, limit, compressed, ""},
		{"compressed SVG", "logo.svgz", []string{"gzip"}, compressed, limit, compressed, ""},
		{"long gzip extension", "data.gzip", []string{"gzip"}, compressed, limit, compressed, ""},
		{"taz archive", "data.taz", []string{"gzip"}, compressed, limit, compressed, ""},
		{"compressed EMF", "drawing.emz", []string{"gzip"}, compressed, limit, compressed, ""},
		{"compressed WMF", "drawing.wmz", []string{"gzip"}, compressed, limit, compressed, ""},
		{"compressed VGM", "track.vgz", []string{"gzip"}, compressed, limit, compressed, ""},
		{"brotli file", "asset.data.br", []string{"br"}, plain, limit, plain, ""},
		{"zstd file", "asset.zst", []string{"zstd"}, plain, limit, plain, ""},
		{"empty gzip", "data.csv", []string{"gzip"}, nil, limit, nil, "could not be decompressed"},
		{"unsupported", "data.csv", []string{"identity", "br"}, plain, limit, nil, "unsupported Content-Encoding \"br\""},
		{"compressed size", "data.csv", []string{"gzip"}, bytes.Repeat(emptyMember, 2), int64(len(emptyMember)), nil, fmt.Sprintf("download exceeds %d bytes", len(emptyMember))},
		{"compressed header size", "data.csv", []string{"gzip"}, compressed, 5, nil, "download exceeds 5 bytes"},
		{"decoded size", "data.csv", []string{"gzip"}, compressed, limit - 1, nil, "download exceeds"},
		{"truncated", "data.csv", []string{"gzip"}, compressed[:len(compressed)-1], limit, nil, "downloading:"},
		{"bad header", "data.csv", []string{"gzip"}, plain, limit, nil, "downloading:"},
		{"stacked", "data.csv", []string{"gzip", "br"}, compressed, limit, nil, "gzip, br"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkURLSpoolCleanup(t)
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				for _, header := range tc.headers {
					w.Header().Add("Content-Encoding", header)
				}
				_, _ = w.Write(tc.body)
			}))
			defer server.Close()
			download, err := fetchURL(t.Context(), *server.Client(), server.URL+"/"+tc.filename, false, tc.maxBytes)
			if tc.message != "" {
				require.ErrorContains(t, err, tc.message)
				assert.Nil(t, download)
				return
			}
			require.NoError(t, err)
			got, err := io.ReadAll(download.file)
			require.NoError(t, download.file.Close())
			require.NoError(t, os.Remove(download.file.Name()))
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
			assert.EqualValues(t, len(tc.want), download.size)
			assert.Equal(t, modelruntimetest.SHA256HexBytes(tc.want), download.digest)
		})
	}
}
