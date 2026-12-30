package ingest

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/gabriel-vasile/mimetype"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/canonical"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/kit/packstore"

	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/store"
	docsqlite "go.kenn.io/docbank/sqlite"
	"go.kenn.io/docbank/sqlite/modernc"
)

func newTestIngester(t *testing.T) *Ingester {
	t.Helper()
	return newTestIngesterWithOptions(t, blob.Options{})
}

func newTestIngesterWithOptions(t *testing.T, options blob.Options) *Ingester {
	t.Helper()
	return newTestIngesterFixture(t, options).Ingester
}

type ingesterTestFixture struct {
	*Ingester

	home, staging string
}

func newTestIngesterFixture(t *testing.T, options blob.Options) ingesterTestFixture {
	t.Helper()
	home := t.TempDir()
	s, err := store.Open(t.Context(), filepath.Join(home, "docbank.db"))
	require.NoError(t, err)
	return ingesterFixtureWithStore(t, s, home, options)
}

func ingesterFixtureWithStore(t *testing.T, s *store.Store, home string, options blob.Options) ingesterTestFixture {
	t.Helper()
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	blobsDir := filepath.Join(home, "blobs")
	require.NoError(t, os.MkdirAll(filepath.Join(blobsDir, "tmp"), 0o700))
	blobs, err := blob.NewWithOptions(store.NewPackCatalog(s), blobsDir, options)
	require.NoError(t, err)
	t.Cleanup(func() { _ = blobs.Close() })
	return ingesterTestFixture{Ingester: &Ingester{Store: s, Blobs: blobs}, home: home, staging: filepath.Join(blobsDir, "tmp")}
}

// blockStaging makes every blob staging write fail until the returned
// function restores the directory.
func blockStaging(t *testing.T, staging string) (restore func()) {
	t.Helper()
	require.NoError(t, os.RemoveAll(staging))
	require.NoError(t, os.WriteFile(staging, []byte("not a directory"), 0o600))
	return func() {
		require.NoError(t, os.Remove(staging))
		require.NoError(t, os.Mkdir(staging, 0o700))
	}
}

type ingesterFixtureFactory func(*testing.T, blob.Options) *Ingester

// stagingFixtureFactory opens an ingester and exposes its staging directory.
type stagingFixtureFactory func(*testing.T, blob.Options) ingesterTestFixture

func TestAddRecordsCompressedLooseAuthority(t *testing.T) {
	checkAddRecordsCompressedLooseAuthority(t, newTestIngesterWithOptions)
}

func checkAddRecordsCompressedLooseAuthority(t *testing.T, open ingesterFixtureFactory) {
	t.Helper()
	ing := open(t, blob.ManagedOptions())
	content := strings.Repeat("compressible local document\n", 512)
	src := writeTree(t, map[string]string{"document.txt": content})

	report, err := ing.AddPaths(
		t.Context(), []string{filepath.Join(src, "document.txt")}, "/inbox",
	)
	require.NoError(t, err)
	require.Equal(t, 1, report.Added)
	node, err := ing.Store.NodeByPath(t.Context(), "/inbox/document.txt")
	require.NoError(t, err)
	physical, err := ing.Store.PhysicalContent(t.Context(), node.BlobHash)
	require.NoError(t, err)
	assert.Equal(t, "loose", physical.Kind)
	assert.Equal(t, "zstd", physical.Encoding)
	assert.Equal(t, int64(len(content)), physical.LogicalBytes)
	assert.Less(t, physical.StoredBytes, physical.LogicalBytes)
}

// writeTree creates a synthetic source tree and returns its root.
func writeTree(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for rel, content := range files {
		p := filepath.Join(root, filepath.FromSlash(rel))
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.WriteFile(p, []byte(content), 0o644))
	}
	return root
}

func TestAddSingleFile(t *testing.T) {
	checkAddSingleFile(t, newTestIngesterWithOptions)
}

func checkAddSingleFile(t *testing.T, open ingesterFixtureFactory) {
	t.Helper()
	ing := open(t, blob.Options{})
	ctx := t.Context()
	src := writeTree(t, map[string]string{"notes.txt": "hello"})

	rep, err := ing.AddPaths(ctx, []string{filepath.Join(src, "notes.txt")}, "/inbox")
	require.NoError(t, err)
	assert.Equal(t, 1, rep.Added)
	assert.Equal(t, 0, rep.Skipped)
	assert.Empty(t, rep.Failed)

	n, err := ing.Store.NodeByPath(ctx, "/inbox/notes.txt")
	require.NoError(t, err)
	assert.Equal(t, "text/plain; charset=utf-8", n.MimeType)

	ok, err := ing.Blobs.Exists(t.Context(), n.BlobHash)
	require.NoError(t, err)
	assert.True(t, ok)

	// Source untouched.
	_, err = os.Stat(filepath.Join(src, "notes.txt"))
	require.NoError(t, err)
}

func TestAddRFC822HeuristicKeepsTextMIMEAndQueuesExtraction(t *testing.T) {
	ing := newTestIngester(t)
	ctx := t.Context()
	raw := []byte("From: planning\nTo: engineering\n\nMeeting notes")
	path := filepath.Join(t.TempDir(), "notes.txt")
	require.NoError(t, os.WriteFile(path, raw, 0o644))

	report, err := ing.AddPaths(ctx, []string{path}, "/inbox")
	require.NoError(t, err)
	require.Equal(t, 1, report.Added)
	node, err := ing.Store.NodeByPath(ctx, "/inbox/notes.txt")
	require.NoError(t, err)
	require.Equal(t, "text/plain; charset=utf-8", node.MimeType)
	versions, total, err := ing.Store.ContentVersions(ctx, node.ID, 10, 0)
	require.NoError(t, err)
	require.Equal(t, 1, total)
	require.Equal(t, "text/plain; charset=utf-8", versions[0].MimeType)
	pending, err := ing.Store.PendingTextExtractions(ctx, 10)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	require.Equal(t, node.BlobHash, pending[0].BlobHash)
}

func TestAddEMLDeclaresMessageRFC822WithoutChangingSource(t *testing.T) {
	for _, name := range []string{"message.eml", "message.EML", "message.EmL"} {
		t.Run(name, func(t *testing.T) {
			ing := newTestIngester(t)
			raw := []byte("Subject: Synthetic\r\nContent-Type: text/plain; charset=iso-8859-1\r\n\r\nlegacy-caf\xe9")
			root := t.TempDir()
			path := filepath.Join(root, name)
			require.NoError(t, os.WriteFile(path, raw, 0o600))
			report, err := ing.AddPaths(t.Context(), []string{path}, "/inbox")
			require.NoError(t, err)
			require.Equal(t, 1, report.Added)
			node, err := ing.Store.NodeByPath(t.Context(), "/inbox/"+name)
			require.NoError(t, err)
			require.Equal(t, "message/rfc822", node.MimeType)
			sum := sha256.Sum256(raw)
			require.Equal(t, hex.EncodeToString(sum[:]), node.BlobHash)
			require.Equal(t, int64(len(raw)), node.Size)
		})
	}
}

func TestDetectMimeDeclaresEMLBeforeHostRegistry(t *testing.T) {
	for _, name := range []string{"message.eml", "message.EML", "message.EmL"} {
		t.Run(name, func(t *testing.T) {
			called := false
			got := detectMimeWithExtension(name, []byte("not sniffable"), func(string) string {
				called = true
				return "application/x-host-dependent"
			})
			require.Equal(t, "message/rfc822", got)
			require.False(t, called)
		})
	}
}

func TestDetectMimeUsesRecognizedSignatureOverHostExtension(t *testing.T) {
	tests := []struct {
		name string
		path string
		head []byte
		want string
	}{
		{name: "polluted-jpg", path: "photo.jpg", head: []byte{0xff, 0xd8, 0xff}, want: "image/jpeg"},
		{name: "jpeg-dng", path: "photo.dng", head: []byte{0xff, 0xd8, 0xff}, want: "image/jpeg"},
		{name: "png", path: "photo.jpg", head: []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a}, want: "image/png"},
		{name: "gif", path: "photo.jpg", head: []byte("GIF89a"), want: "image/gif"},
		{name: "webp", path: "photo.jpg", head: []byte("RIFF\x00\x00\x00\x00WEBPVP8 "), want: "image/webp"},
		{name: "pdf", path: "photo.jpg", head: []byte("%PDF-"), want: "application/pdf"},
		{name: "postscript", path: "photo.jpg", head: []byte("%!PS-Adobe-"), want: "application/postscript"},
		{name: "wasm", path: "photo.jpg", head: []byte{0x00, 0x61, 0x73, 0x6d}, want: "application/wasm"},
		{name: "heic", path: "photo.jpg", head: []byte("\x00\x00\x00\x18ftypheic"), want: "image/heic"},
		{name: "heif", path: "photo.jpg", head: []byte("\x00\x00\x00\x18ftypmif1"), want: "image/heif"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			called := false
			got := detectMimeWithExtension(tc.path, tc.head, func(string) string {
				called = true
				return "application/x-host-dependent"
			})
			require.Equal(t, tc.want, got)
			require.False(t, called)
		})
	}
}

func TestDetectMimeUsesCompatibleExtensionRelationships(t *testing.T) {
	ole := make([]byte, 512)
	copy(ole, []byte{0xd0, 0xcf, 0x11, 0xe0, 0xa1, 0xb1, 0x1a, 0xe1})
	webm := []byte("\x1aE\xdf\xa3\x01\x00\x00\x00\x00\x00\x00\x1fB\x86\x81\x01B\xf7\x81\x01B\xf2\x81\x04B\xf3\x81\x08B\x82\x84webm")
	ogg := []byte("OggS\x00")
	for _, tc := range []struct {
		name      string
		path      string
		head      []byte
		resolver  string
		want      string
		detected  string
		wantCalls bool
	}{
		{
			name: "same node keeps parameters", path: "archive.zip", head: []byte("PK\x03\x04"),
			resolver: "application/zip; version=1", want: "application/zip; version=1",
			detected: "application/zip", wantCalls: true,
		},
		{
			name: "downward office descendant", path: "document.docx", head: []byte("PK\x03\x04"),
			resolver: "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
			want:     "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
			detected: "application/zip", wantCalls: true,
		},
		{
			name: "ole word descendant", path: "document.doc", head: ole,
			resolver: "application/msword", want: "application/msword",
			detected: "application/x-ole-storage", wantCalls: true,
		},
		{
			name: "ole outlook descendant", path: "message.msg", head: ole,
			resolver: "application/vnd.ms-outlook", want: "application/vnd.ms-outlook",
			detected: "application/x-ole-storage", wantCalls: true,
		},
		{
			name: "bounded text ancestor", path: "notes.txt",
			head:     []byte("From: planning\nTo: engineering\n\nMeeting notes"),
			resolver: "text/plain; charset=utf-8", want: "text/plain; charset=utf-8",
			detected: "message/rfc822", wantCalls: true,
		},
		{
			name: "bounded text same node parameters", path: "document.svg",
			head:     []byte(`<?xml version="1.0"?><svg xmlns="http://www.w3.org/2000/svg"></svg>`),
			resolver: "image/svg+xml; profile=full", want: "image/svg+xml; profile=full",
			detected: "image/svg+xml", wantCalls: true,
		},
		{
			name: "webm alias", path: "recording.weba", head: webm,
			resolver: "audio/webm", want: "audio/webm", detected: "video/webm", wantCalls: true,
		},
		{
			name: "mp4 descendant", path: "recording.m4a",
			head: []byte("\x00\x00\x00\x18ftyp0000"), resolver: "audio/x-m4a", want: "audio/x-m4a",
			detected: "video/mp4", wantCalls: true,
		},
		{
			name: "ogg descendant", path: "recording.oga", head: ogg,
			resolver: "audio/ogg", want: "audio/ogg", detected: "application/ogg", wantCalls: true,
		},
		{
			name: "gzip alias", path: "archive.gz", head: []byte{0x1f, 0x8b},
			resolver: "application/x-gzip", want: "application/x-gzip", detected: "application/gzip", wantCalls: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.detected, mimetype.Detect(tc.head).String())
			called := false
			got := detectMimeWithExtension(tc.path, tc.head, func(string) string {
				called = true
				return tc.resolver
			})
			require.Equal(t, tc.want, got)
			require.Equal(t, tc.wantCalls, called)
		})
	}
}

func TestDetectMimeRejectsIncompatibleExtension(t *testing.T) {
	for _, tc := range []struct {
		name      string
		path      string
		head      []byte
		resolver  string
		want      string
		wantCalls bool
	}{
		{
			name: "jpeg plus octet stream", path: "photo.jpg", head: []byte{0xff, 0xd8, 0xff},
			resolver: "application/octet-stream", want: "image/jpeg",
		},
		{
			name: "heic plus video ancestor", path: "photo.heic",
			head: []byte("\x00\x00\x00\x18ftypheic"), resolver: "video/mp4", want: "image/heic",
		},
		{
			name: "zip plus octet stream", path: "archive.zip", head: []byte("PK\x03\x04"),
			resolver: "application/octet-stream", want: "application/zip", wantCalls: true,
		},
		{
			name: "zip plus unrelated value", path: "archive.zip", head: []byte("PK\x03\x04"),
			resolver: "application/pdf", want: "application/zip", wantCalls: true,
		},
		{
			name: "jpeg plus unrelated value", path: "photo.jpg", head: []byte{0xff, 0xd8, 0xff},
			resolver: "application/x-host-dependent", want: "image/jpeg",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			called := false
			got := detectMimeWithExtension(tc.path, tc.head, func(string) string {
				called = true
				return tc.resolver
			})
			require.Equal(t, tc.want, got)
			require.Equal(t, tc.wantCalls, called)
		})
	}
}

func TestDetectMimeUsesClosedSuffixRefinements(t *testing.T) {
	const pngHeader = "\x89PNG\r\n\x1a\n"
	makeAPNG := func(offset int) []byte {
		data := make([]byte, offset+4)
		copy(data, pngHeader)
		copy(data[offset:], "acTL")
		return data
	}
	matroska := []byte("\x1a\x45\xdf\xa3\x01\x00\x00\x00\x00\x00\x00\x23\x42\x86\x81\x01\x42\xf7\x81\x01\x42\xf2\x81\x04\x42\xf3\x81\x08\x42\x82\x88matroska")
	xmp := []byte(`<?xml version="1.0"?><x:xmpmeta xmlns:x="adobe:ns:meta/"><rdf:RDF xmlns:rdf="http://www.w3.org/1999/02/22-rdf-syntax-ns#"></rdf:RDF></x:xmpmeta>`)
	xmpWithoutDeclaration := []byte(`<x:xmpmeta xmlns:x="adobe:ns:meta/"><rdf:RDF xmlns:rdf="http://www.w3.org/1999/02/22-rdf-syntax-ns#"></rdf:RDF></x:xmpmeta>`)
	for _, tc := range []struct {
		name      string
		path      string
		head      []byte
		resolver  string
		want      string
		wantCalls bool
	}{
		{name: "sony raw", path: "camera.arw", head: []byte{0x49, 0x49, 0x2a, 0x00}, resolver: "application/pdf", want: "image/x-sony-arw"},
		{name: "adobe raw", path: "camera.dng", head: []byte{0x49, 0x49, 0x2a, 0x00}, resolver: "application/pdf", want: "image/x-adobe-dng"},
		{name: "canon raw", path: "camera.cr2", head: []byte{0x49, 0x49, 0x2a, 0x00}, resolver: "application/pdf", want: "image/x-canon-cr2"},
		{name: "nikon raw", path: "camera.nef", head: []byte{0x49, 0x49, 0x2a, 0x00}, resolver: "application/pdf", want: "image/x-nikon-nef"},
		{name: "actual apng", path: "animation.apng", head: makeAPNG(37), resolver: "application/pdf", want: "image/png"},
		{name: "actual apng with png suffix", path: "animation.png", head: makeAPNG(37), resolver: "application/pdf", want: "image/png"},
		{name: "apng beyond prefix", path: "animation.apng", head: makeAPNG(513)[:512], resolver: "application/pdf", want: "image/png"},
		{name: "generic png suffix", path: "animation.apng", head: []byte(pngHeader), resolver: "application/pdf", want: "image/png"},
		{name: "epub container", path: "book.epub", head: []byte("PK\x03\x04\x14\x00\x00\x00\x00\x00"), resolver: "application/pdf", want: "application/epub+zip"},
		{name: "matroska audio", path: "audio.mka", head: matroska, resolver: "application/pdf", want: "audio/x-matroska"},
		{name: "xmp sidecar", path: "sidecar.xmp", head: xmp, resolver: "application/pdf", want: "application/rdf+xml"},
		{name: "xmp packet without xml declaration", path: "sidecar.xmp", head: xmpWithoutDeclaration, resolver: "application/pdf", want: "application/rdf+xml"},
		{name: "go source", path: "source.go", head: []byte("package sample\nfunc add(a, b int) int { return a + b }\n"), resolver: "application/pdf", want: "text/x-go"},
		{name: "restructured text", path: "notes.rst", head: []byte("Title\n=====\n\nText.\n"), resolver: "application/pdf", want: "text/x-rst"},
		{name: "yaml", path: "config.yaml", head: []byte("name: docbank\n"), resolver: "application/pdf", want: "application/yaml"},
		{name: "yaml short suffix", path: "config.YML", head: []byte("name: docbank\n"), resolver: "application/pdf", want: "application/yaml"},
		{name: "tex source", path: "paper.tex", head: []byte("\\documentclass{article}\n\\begin{document}Text\\end{document}\n"), resolver: "application/pdf", want: "application/x-tex"},
		{name: "markdown", path: "notes.md", head: []byte("# Meeting notes\n\nA short paragraph.\n"), resolver: "application/pdf", want: "text/markdown"},
		{name: "markdown long suffix", path: "notes.MARKDOWN", head: []byte("# Meeting notes\n\nA short paragraph.\n"), resolver: "application/pdf", want: "text/markdown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			called := false
			got := detectMimeWithExtension(tc.path, tc.head, func(string) string {
				called = true
				return tc.resolver
			})
			require.Equal(t, tc.want, got)
			require.Equal(t, tc.wantCalls, called)
		})
	}
}

func TestDetectMimePreservesRecognizedZIPContainersWithEPUBSuffix(t *testing.T) {
	const ods = "application/vnd.oasis.opendocument.spreadsheet"
	const docx = "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
	type member struct{ name, content string }
	for _, tc := range []struct {
		name, want string
		members    []member
	}{
		{"spreadsheet", ods, []member{{"mimetype", ods}, {"content.xml", "<spreadsheet/>"}}},
		{"document", docx, []member{{"[Content_Types].xml", "<Types/>"}, {"word/document.xml", "<document/>"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var content bytes.Buffer
			archive := zip.NewWriter(&content)
			for _, entry := range tc.members {
				file, err := archive.CreateHeader(&zip.FileHeader{Name: entry.name, Method: zip.Store})
				require.NoError(t, err)
				_, err = io.WriteString(file, entry.content)
				require.NoError(t, err)
			}
			require.NoError(t, archive.Close())
			require.Equal(t, tc.want, DetectMIME(tc.name+".epub", content.Bytes()))
		})
	}
}

func TestDetectMimeUsesExtensionForUnknownBytes(t *testing.T) {
	for _, tc := range []struct {
		name      string
		path      string
		resolver  string
		want      string
		wantCalls bool
	}{
		{name: "known extension", path: "document.custom", resolver: "application/x-host-dependent; version=1", want: "application/x-host-dependent; version=1", wantCalls: true},
		{name: "fuji raw suffix", path: "camera.raf", resolver: "application/pdf", want: "image/x-fuji-raf", wantCalls: false},
		{name: "empty extension", path: "document", resolver: "", want: "application/octet-stream", wantCalls: true},
		{name: "invalid extension value", path: "document.custom", resolver: "not a media type", want: "application/octet-stream", wantCalls: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			called := false
			got := detectMimeWithExtension(tc.path, []byte{0x01, 0x02, 0x03}, func(string) string {
				called = true
				return tc.resolver
			})
			require.Equal(t, tc.want, got)
			require.Equal(t, tc.wantCalls, called)
		})
	}
}

func TestDetectMimeUsesExtensionForEmptyBytes(t *testing.T) {
	called := false
	got := detectMimeWithExtension("report.pdf", []byte{}, func(extension string) string {
		called = true
		require.Equal(t, ".pdf", extension)
		return "application/pdf"
	})
	require.Equal(t, "application/pdf", got)
	require.True(t, called)
}

func TestDetectMimeUsesFujiTypeForEmptyRAF(t *testing.T) {
	called := false
	got := detectMimeWithExtension("camera.raf", nil, func(string) string {
		called = true
		return "application/pdf"
	})
	require.Equal(t, "image/x-fuji-raf", got)
	require.False(t, called)
}

func TestAddByteFirstMIMEKeepsYAMLAndTeXSearchable(t *testing.T) {
	ing := newTestIngester(t)
	root := writeTree(t, map[string]string{
		"config.yaml": "name: yamlsearchmarker\n",
		"paper.tex":   "\\documentclass{article}\n\\begin{document} texsearchmarker \\end{document}\n",
	})

	report, err := ing.AddPaths(t.Context(), []string{
		filepath.Join(root, "config.yaml"), filepath.Join(root, "paper.tex"),
	}, "/inbox")
	require.NoError(t, err)
	require.Equal(t, 2, report.Added)
	require.Empty(t, report.Failed)

	for _, tc := range []struct {
		path, mimeType, marker string
	}{
		{path: "/inbox/config.yaml", mimeType: "application/yaml", marker: "yamlsearchmarker"},
		{path: "/inbox/paper.tex", mimeType: "application/x-tex", marker: "texsearchmarker"},
	} {
		node, nodeErr := ing.Store.NodeByPath(t.Context(), tc.path)
		require.NoError(t, nodeErr)
		require.Equal(t, tc.mimeType, node.MimeType)
		pending, pendingErr := ing.Store.PendingTextExtractions(t.Context(), 10)
		require.NoError(t, pendingErr)
		require.Contains(t, pending, peoplestore.ExtractionCandidate{BlobHash: node.BlobHash, Size: node.Size})
		require.NoError(t, ing.Store.RecordExtraction(t.Context(), peoplestore.ExtractionResult{
			BlobHash: node.BlobHash, Extractor: "mime-search-test", ExtractorVersion: 1,
			Status: processingstore.ExtractionOK, Text: tc.marker,
		}))
		hits, _, searchErr := ing.Store.SearchPage(t.Context(), tc.marker, 10)
		require.NoError(t, searchErr)
		require.Len(t, hits, 1)
		require.Equal(t, querystore.SearchMatchContent, hits[0].Match)
		require.Equal(t, node.ID, hits[0].Node.ID)
	}
}

func TestDetectMimeUsesNativeWindowsJPEGRegistry(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("native registry proof runs on Windows")
	}
	extensionMIME := mime.TypeByExtension(".jpg")
	registry, err := exec.CommandContext(t.Context(), "reg", "query", `HKCR\.jpg`, "/v", "Content Type").CombinedOutput()
	require.NoError(t, err, string(registry))
	t.Logf("registry: %s; Go lookup: %s", strings.TrimSpace(string(registry)), extensionMIME)
	if extensionMIME != "application/jpg" {
		t.Skipf("native .jpg mapping is %q; polluted association is not present", extensionMIME)
	}
	require.Contains(t, string(registry), "application/jpg")
	got := detectMime("photo.jpg", []byte{0xff, 0xd8, 0xff})
	require.Equal(t, "image/jpeg", got)
}

func TestPrepareUploadRetainsOriginalBytesForEveryCatalogFormat(t *testing.T) {
	ing := newTestIngester(t)
	for _, format := range document.FormatMetadataCatalog() {
		t.Run(format.ID, func(t *testing.T) {
			content := []byte("synthetic retained original for " + format.ID)
			digest := sha256.Sum256(content)
			hash := hex.EncodeToString(digest[:])
			prepared, err := ing.PrepareUpload(t.Context(), ing.Store.RootID(), format.ID+".synthetic",
				format.MediaType, bytes.NewReader(content), hash, int64(len(content)))
			require.NoError(t, err)
			result, err := prepared.Commit(t.Context())
			require.NoError(t, err)
			reader, err := ing.Blobs.OpenContext(t.Context(), result.Node.BlobHash)
			require.NoError(t, err)
			retained, readErr := io.ReadAll(reader)
			require.NoError(t, errors.Join(readErr, reader.Close()))
			assert.Equal(t, content, retained)

			_, qualified := canonical.LookupFormatQualification(canonical.FormatQualificationQuery{
				CatalogID: format.ID, Capability: canonical.FormatCapabilityRetain,
				Evidence:         "TestPrepareUploadRetainsOriginalBytesForEveryCatalogFormat",
				ImplementationID: OriginalRetentionImplementationID,
				InputKind:        canonical.FormatInputOriginalFile,
			})
			assert.True(t, qualified, "executed retention format %s is absent from the qualification manifest", format.ID)
		})
	}
}

func TestAddPathsRejectsNonUTF8ExplicitSourceWithoutPoisoningMetadata(t *testing.T) {
	ing := newTestIngester(t)
	invalid := filepath.Join(t.TempDir(), "invalid-"+string([]byte{0xff})+".txt")
	require.False(t, utf8.ValidString(invalid))

	preflight, err := Preflight(t.Context(), []string{invalid}, Options{})
	require.NoError(t, err)
	assert.Equal(t, int64(1), preflight.Errors)
	require.Len(t, preflight.Findings, 1)
	assert.Equal(t, strconv.QuoteToASCII(invalid), preflight.Findings[0].Path)

	rep, err := ing.AddPaths(t.Context(), []string{invalid}, "/inbox")
	require.NoError(t, err)
	assert.Zero(t, rep.Added)
	require.Len(t, rep.Failed, 1)
	assert.Equal(t, strconv.QuoteToASCII(invalid), rep.Failed[0].Path)
	require.ErrorContains(t, rep.Failed[0].Err, "is not valid UTF-8")
	var metadata bytes.Buffer
	require.NoError(t, ing.Store.ExportMetadata(t.Context(), &metadata))
	assert.True(t, utf8.Valid(metadata.Bytes()))
}

func TestAddProgressReportsBytesAndFinalOutcome(t *testing.T) {
	ing := newTestIngester(t)
	src := writeTree(t, map[string]string{"a.txt": "alpha", "b.txt": "beta"})
	paths := []string{filepath.Join(src, "a.txt"), filepath.Join(src, "b.txt")}
	var events []ProgressEvent
	// A failure that is not a scanned file must not count as a finished file.
	paths = append(paths, filepath.Join(src, "missing.txt"))

	rep, err := ing.AddPathsWithOptions(t.Context(), paths, "/inbox", Options{
		Progress: func(event ProgressEvent) { events = append(events, event) },
	})
	require.NoError(t, err)
	assert.Equal(t, 2, rep.Added)
	require.NotEmpty(t, events)
	assert.Zero(t, events[0].FilesDone)
	assert.False(t, events[0].Final)
	last := events[len(events)-1]
	assert.True(t, last.Final)
	assert.Equal(t, int64(2), last.FilesDone)
	assert.Equal(t, int64(len("alpha")+len("beta")), last.BytesRead)
	assert.Equal(t, 2, last.Added)
	assert.Equal(t, 1, last.Failed)
}

func TestAddCancellationDoesNotAuthorizeIncompleteFile(t *testing.T) {
	ing := newTestIngester(t)
	src := filepath.Join(t.TempDir(), "large.bin")
	f, err := os.Create(src)
	require.NoError(t, err)
	require.NoError(t, f.Truncate(progressByteInterval*2))
	require.NoError(t, f.Close())

	ctx, cancel := context.WithCancel(t.Context())
	var events []ProgressEvent
	_, err = ing.AddPathsWithOptions(ctx, []string{src}, "/inbox", Options{
		Progress: func(event ProgressEvent) {
			events = append(events, event)
			if event.BytesRead >= progressByteInterval {
				cancel()
			}
		},
	})
	require.Error(t, err)
	require.ErrorIs(t, err, context.Canceled, err)
	require.NotEmpty(t, events)
	assert.False(t, events[len(events)-1].Final)
	_, err = ing.Store.NodeByPath(t.Context(), "/inbox/large.bin")
	assert.ErrorIs(t, err, corestore.ErrNotFound,
		"cancellation during blob reading must not grant node authority")
}

func rewriteSource(t *testing.T, path string, content []byte) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, content, 0o644))
}

func fakeIngestHash(seed string) string {
	return strings.Repeat("0", 64-len(seed)) + seed
}

func TestAddReplaceVersionsDestinationWithoutSuffix(t *testing.T) {
	checkAddReplaceVersionsDestinationWithoutSuffix(t, newTestIngesterWithOptions)
}

func checkAddReplaceVersionsDestinationWithoutSuffix(t *testing.T, open ingesterFixtureFactory) {
	t.Helper()
	ing := open(t, blob.Options{})
	ctx := t.Context()
	src := writeTree(t, map[string]string{"notes.txt": "first draft"})
	path := filepath.Join(src, "notes.txt")

	rep, err := ing.AddPaths(ctx, []string{path}, "/inbox")
	require.NoError(t, err)
	require.Equal(t, 1, rep.Added)
	original, err := ing.Store.NodeByPath(ctx, "/inbox/notes.txt")
	require.NoError(t, err)
	rewriteSource(t, path, []byte("second draft"))

	rep, err = ing.AddPathsWithOptions(ctx, []string{path}, "/inbox", Options{Replace: true})
	require.NoError(t, err)
	assert.Equal(t, 1, rep.Added)
	require.NotEmpty(t, rep.IngestID)
	assert.Empty(t, rep.Failed)
	updated, err := ing.Store.NodeByPath(ctx, "/inbox/notes.txt")
	require.NoError(t, err)
	assert.Equal(t, original.ID, updated.ID)
	assert.Equal(t, original.Revision+2, updated.Revision)
	_, err = ing.Store.NodeByPath(ctx, "/inbox/notes (2).txt")
	require.ErrorIs(t, err, corestore.ErrNotFound)
	versions, total, err := ing.Store.ContentVersions(ctx, original.ID, 10, 0)
	require.NoError(t, err)
	assert.Equal(t, 2, total)
	assert.Equal(t, "content_replace", versions[0].TransitionKind)
	collection, err := ing.Store.CollectionByID(ctx, rep.IngestID)
	require.NoError(t, err)
	assert.Equal(t, int64(1), collection.FileCount)
}

func TestAddWithoutReplaceStillSuffixesChangedContent(t *testing.T) {
	checkAddWithoutReplaceStillSuffixesChangedContent(t, newTestIngesterWithOptions)
}

func checkAddWithoutReplaceStillSuffixesChangedContent(t *testing.T, open ingesterFixtureFactory) {
	t.Helper()
	ing := open(t, blob.Options{})
	ctx := t.Context()
	src := writeTree(t, map[string]string{"notes.txt": "first draft"})
	path := filepath.Join(src, "notes.txt")

	_, err := ing.AddPaths(ctx, []string{path}, "/inbox")
	require.NoError(t, err)
	rewriteSource(t, path, []byte("second draft"))
	rep, err := ing.AddPaths(ctx, []string{path}, "/inbox")
	require.NoError(t, err)
	assert.Equal(t, 1, rep.Added)
	_, err = ing.Store.NodeByPath(ctx, "/inbox/notes (2).txt")
	require.NoError(t, err)
}

func TestAddReplaceSkipsUnchangedBytesAndStoredMIME(t *testing.T) {
	checkAddReplaceSkipsUnchangedBytesAndStoredMIME(t, newTestIngesterWithOptions)
}

func checkAddReplaceSkipsUnchangedBytesAndStoredMIME(t *testing.T, open ingesterFixtureFactory) {
	t.Helper()
	ing := open(t, blob.Options{})
	ctx := t.Context()
	content := []byte("same bytes")
	src := filepath.Join(t.TempDir(), "notes.txt")
	require.NoError(t, os.WriteFile(src, content, 0o644))
	written, err := ing.Blobs.WriteDetailedContext(ctx, bytes.NewReader(content))
	require.NoError(t, err)
	original, err := ing.Store.CreateFile(ctx, ing.Store.RootID(), "notes.txt",
		written.Hash, written.Size, "application/octet-stream")
	require.NoError(t, err)

	rep, err := ing.AddPathsWithOptions(ctx, []string{src}, "/", Options{Replace: true})
	require.NoError(t, err)
	assert.Zero(t, rep.Added)
	assert.Equal(t, 1, rep.Skipped)
	require.NotEmpty(t, rep.IngestID)
	assert.Empty(t, rep.Failed)
	unchanged, err := ing.Store.NodeByID(ctx, original.ID)
	require.NoError(t, err)
	assert.Equal(t, original.Revision+1, unchanged.Revision)
	assert.Equal(t, "application/octet-stream", unchanged.MimeType)
	_, total, err := ing.Store.ContentVersions(ctx, original.ID, 10, 0)
	require.NoError(t, err)
	assert.Equal(t, 1, total)
	collection, err := ing.Store.CollectionByID(ctx, rep.IngestID)
	require.NoError(t, err)
	assert.Equal(t, int64(1), collection.FileCount)
}

func TestAddPathsRecordsSignatureMediaType(t *testing.T) {
	ing := newTestIngester(t)
	ctx := t.Context()
	source := filepath.Join(t.TempDir(), "photo.jpg")
	jpeg := []byte{0xff, 0xd8, 0xff, 0xe0, 0x00, 0x10}
	png := []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0x00}
	require.NoError(t, os.WriteFile(source, jpeg, 0o644))

	report, err := ing.AddPaths(ctx, []string{source}, "/inbox")
	require.NoError(t, err)
	require.Equal(t, 1, report.Added)
	created, err := ing.Store.NodeByPath(ctx, "/inbox/photo.jpg")
	require.NoError(t, err)
	require.Equal(t, "image/jpeg", created.MimeType)
	createdVersions, total, err := ing.Store.ContentVersions(ctx, created.ID, 10, 0)
	require.NoError(t, err)
	require.Equal(t, 1, total)
	require.Equal(t, created.CurrentVersionID, createdVersions[0].ID)
	require.Equal(t, "image/jpeg", createdVersions[0].MimeType)
	stored, err := ing.Blobs.OpenContext(t.Context(), created.BlobHash)
	require.NoError(t, err)
	storedBytes, readErr := io.ReadAll(stored)
	require.NoError(t, errors.Join(readErr, stored.Close()))
	require.Equal(t, jpeg, storedBytes)

	rewriteSource(t, source, png)
	report, err = ing.AddPathsWithOptions(ctx, []string{source}, "/inbox", Options{Replace: true})
	require.NoError(t, err)
	require.Equal(t, 1, report.Added)
	updated, err := ing.Store.NodeByPath(ctx, "/inbox/photo.jpg")
	require.NoError(t, err)
	require.Equal(t, created.ID, updated.ID)
	require.Equal(t, "image/png", updated.MimeType)
	versions, total, err := ing.Store.ContentVersions(ctx, updated.ID, 10, 0)
	require.NoError(t, err)
	require.Equal(t, 2, total)
	require.Len(t, versions, 2)
	require.Equal(t, "image/png", versions[0].MimeType)
	require.Equal(t, "content_replace", versions[0].TransitionKind)
	require.Equal(t, "image/jpeg", versions[1].MimeType)
	require.Equal(t, created.CurrentVersionID, versions[1].ID)
	require.Equal(t, created.BlobHash, versions[1].BlobHash)
	stored, err = ing.Blobs.OpenContext(t.Context(), updated.BlobHash)
	require.NoError(t, err)
	storedBytes, readErr = io.ReadAll(stored)
	require.NoError(t, errors.Join(readErr, stored.Close()))
	require.Equal(t, png, storedBytes)
	stored, err = ing.Blobs.OpenContext(t.Context(), versions[1].BlobHash)
	require.NoError(t, err)
	storedBytes, readErr = io.ReadAll(stored)
	require.NoError(t, errors.Join(readErr, stored.Close()))
	require.Equal(t, jpeg, storedBytes)
}

func TestAddReplaceKeepsStoredMIMEForUnchangedSignatureBytes(t *testing.T) {
	ing := newTestIngester(t)
	ctx := t.Context()
	jpeg := []byte{0xff, 0xd8, 0xff, 0xe0, 0x00, 0x10}
	source := filepath.Join(t.TempDir(), "photo.jpg")
	require.NoError(t, os.WriteFile(source, jpeg, 0o644))
	written, err := ing.Blobs.WriteDetailedContext(ctx, bytes.NewReader(jpeg))
	require.NoError(t, err)
	created, err := ing.Store.CreateFile(ctx, ing.Store.RootID(), "photo.jpg",
		written.Hash, written.Size, "application/jpg")
	require.NoError(t, err)

	report, err := ing.AddPathsWithOptions(ctx, []string{source}, "/", Options{Replace: true})
	require.NoError(t, err)
	require.Zero(t, report.Added)
	require.Equal(t, 1, report.Skipped)
	unchanged, err := ing.Store.NodeByID(ctx, created.ID)
	require.NoError(t, err)
	require.Equal(t, "application/jpg", unchanged.MimeType)
	require.Equal(t, created.CurrentVersionID, unchanged.CurrentVersionID)
	versions, total, err := ing.Store.ContentVersions(ctx, created.ID, 10, 0)
	require.NoError(t, err)
	require.Equal(t, 1, total)
	require.Len(t, versions, 1)
	require.Equal(t, "application/jpg", versions[0].MimeType)
}

func TestLabeledEmptyTreeCreatesDirectoriesWithoutReceipt(t *testing.T) {
	ing := newTestIngester(t)
	ctx := t.Context()
	source := filepath.Join(t.TempDir(), "empty-source")
	require.NoError(t, os.MkdirAll(filepath.Join(source, "nested", "empty"), 0o755))
	label := "Empty tree"

	rep, err := ing.AddPathsWithOptions(ctx, []string{source}, "/new/inbox", Options{
		CollectionLabel: &label,
	})
	require.NoError(t, err)
	assert.Empty(t, rep.IngestID)
	assert.Zero(t, rep.Added)
	assert.Empty(t, rep.Failed)
	_, err = ing.Store.NodeByPath(ctx, "/new/inbox/empty-source/nested/empty")
	require.NoError(t, err)
	var metadata bytes.Buffer
	require.NoError(t, ing.Store.ExportMetadata(ctx, &metadata))
	assert.NotContains(t, metadata.String(), `"type":"collection_label"`)
	assert.NotContains(t, metadata.String(), `"source_desc":`)
}

func TestLabeledEmptyTreeAdmissionFailureLeavesNoDirectories(t *testing.T) {
	for _, test := range []struct {
		name  string
		setup func(*testing.T, *Ingester, *string)
		want  error
	}{
		{
			name: "label collision",
			setup: func(t *testing.T, ing *Ingester, label *string) {
				t.Helper()
				run, err := ing.Store.BeginIngestWithLabel(t.Context(), "cli", "winner", label)
				require.NoError(t, err)
				_, _, err = ing.Store.IngestFileWithMembership(
					t.Context(), run, ing.Store.RootID(), "winner.txt", fakeIngestHash("a1"), 1,
					"text/plain", "/synthetic/winner.txt", "",
				)
				require.NoError(t, err)
			},
			want: corestore.ErrExists,
		},
		{
			name: "active audit",
			setup: func(t *testing.T, ing *Ingester, _ *string) {
				t.Helper()
				plan, err := ing.Store.PreviewInitialAudit(t.Context(), ing.Store.RootID(), "api", nil)
				require.NoError(t, err)
				_, err = ing.Store.EnableInitialAudit(t.Context(), plan)
				require.NoError(t, err)
			},
			want: corestore.ErrAuditMutationUnsupported,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			ing := newTestIngester(t)
			label := "Empty rejection"
			test.setup(t, ing, &label)
			source := filepath.Join(t.TempDir(), "empty-source")
			require.NoError(t, os.MkdirAll(filepath.Join(source, "nested"), 0o755))

			rep, err := ing.AddPathsWithOptions(
				t.Context(), []string{source}, "/new/inbox", Options{CollectionLabel: &label},
			)
			require.NoError(t, err)
			assert.Empty(t, rep.IngestID)
			require.Len(t, rep.Failed, 1)
			require.ErrorIs(t, rep.Failed[0].Err, test.want)
			assert.Equal(t, "/new/inbox", rep.Failed[0].Path)
			_, err = ing.Store.NodeByPath(t.Context(), "/new")
			require.ErrorIs(t, err, corestore.ErrNotFound)
		})
	}
}

func TestFinalizeDirectoriesReportsTheFailingSource(t *testing.T) {
	ing := newTestIngester(t)
	ctx := t.Context()
	first, err := ing.Store.Mkdir(ctx, ing.Store.RootID(), "first")
	require.NoError(t, err)
	later, err := ing.Store.Mkdir(ctx, ing.Store.RootID(), "later")
	require.NoError(t, err)
	destination, err := ing.Store.PrepareIngestDirectory(ctx, "/")
	require.NoError(t, err)
	run, err := ing.Store.BeginIngestWithLabel(ctx, "cli", "empty trees", new("Empty trees"))
	require.NoError(t, err)
	planned := &filesystemIngest{
		ing: ing, run: run,
		destination: &ingestDirectory{sourcePath: "/", plan: &destination},
	}
	planned.directories = append(planned.directories, planned.destination)
	_, err = planned.prepareSourceDirectory(ctx, planned.destination, first.Name, "/synthetic/first")
	require.NoError(t, err)
	_, err = planned.prepareSourceDirectory(ctx, planned.destination, later.Name, "/synthetic/later")
	require.NoError(t, err)
	_, _, err = ing.Store.Trash(ctx, later.ID, later.Revision)
	require.NoError(t, err)

	var rep Report
	require.NoError(t, planned.finalize(ctx, &rep, nil))
	require.Len(t, rep.Failed, 1)
	require.ErrorIs(t, rep.Failed[0].Err, corestore.ErrNotFound)
	assert.Equal(t, "/synthetic/later", rep.Failed[0].Path)
}

func TestAddReplaceFailsBeforeSourceReadForDirectory(t *testing.T) {
	ing := newTestIngester(t)
	ctx := t.Context()
	_, err := ing.Store.Mkdir(ctx, ing.Store.RootID(), "notes.txt")
	require.NoError(t, err)
	run, err := ing.Store.BeginIngest(ctx, "cli", "test")
	require.NoError(t, err)
	files := &filesystemIngest{ing: ing, run: run}
	var report Report
	require.NoError(t, files.addOne(ctx, &report, &ingestDirectory{id: ing.Store.RootID()},
		filepath.Join(t.TempDir(), "missing"), "/synthetic/missing/notes.txt", true, nil))
	require.NoError(t, files.flush(ctx, &report, nil))
	require.Len(t, report.Failed, 1)
	assert.ErrorIs(t, report.Failed[0].Err, corestore.ErrNotFile)
}

func TestAddReplaceReusesTrashOnlyName(t *testing.T) {
	ing := newTestIngester(t)
	ctx := t.Context()
	trashed, err := ing.Store.CreateFile(ctx, ing.Store.RootID(), "notes.txt",
		fakeIngestHash("trash-name"), 1, "text/plain")
	require.NoError(t, err)
	_, _, err = ing.Store.Trash(ctx, trashed.ID, trashed.Revision)
	require.NoError(t, err)
	src := writeTree(t, map[string]string{"notes.txt": "new bytes"})

	rep, err := ing.AddPathsWithOptions(ctx, []string{filepath.Join(src, "notes.txt")}, "/",
		Options{Replace: true})
	require.NoError(t, err)
	assert.Equal(t, 1, rep.Added)
	live, err := ing.Store.NodeByPath(ctx, "/notes.txt")
	require.NoError(t, err)
	assert.NotEqual(t, trashed.ID, live.ID)
	trashed, err = ing.Store.NodeByID(ctx, trashed.ID)
	require.NoError(t, err)
	assert.NotNil(t, trashed.TrashedAt)
	page, err := ing.Store.NodeProvenance(ctx, live.ID, 10, 0)
	require.NoError(t, err)
	assert.Len(t, page.Items, 1)
}

func TestAddReplaceRejectsRacesAgainstObservedRevisionAndExactCreate(t *testing.T) {
	tests := []struct {
		name  string
		claim func(t *testing.T, ing *Ingester, node corestore.Node, parentID int64, name string)
		check func(t *testing.T, ing *Ingester, node corestore.Node)
	}{
		{
			name: "changed live file",
			claim: func(t *testing.T, ing *Ingester, node corestore.Node, _ int64, _ string) {
				t.Helper()
				_, _, err := ing.Store.ReplaceContent(t.Context(), node.ID, node.Revision,
					fakeIngestHash("concurrent"), 11, "text/plain")
				require.NoError(t, err)
			},
			check: func(t *testing.T, ing *Ingester, node corestore.Node) {
				t.Helper()
				current, err := ing.Store.NodeByID(t.Context(), node.ID)
				require.NoError(t, err)
				assert.Equal(t, fakeIngestHash("concurrent"), current.BlobHash)
			},
		},
		{
			name: "unchanged bytes with changed MIME",
			claim: func(t *testing.T, ing *Ingester, node corestore.Node, _ int64, _ string) {
				t.Helper()
				_, _, err := ing.Store.ReplaceContent(t.Context(), node.ID, node.Revision,
					node.BlobHash, node.Size, "application/octet-stream")
				require.NoError(t, err)
			},
			check: func(t *testing.T, ing *Ingester, node corestore.Node) {
				t.Helper()
				current, err := ing.Store.NodeByID(t.Context(), node.ID)
				require.NoError(t, err)
				assert.Equal(t, "application/octet-stream", current.MimeType)
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ing := newTestIngester(t)
			ctx := t.Context()
			large := bytes.Repeat([]byte("r"), progressByteInterval+1)
			src := filepath.Join(t.TempDir(), "race.txt")
			require.NoError(t, os.WriteFile(src, large, 0o644))
			initial, err := ing.AddPathsWithOptions(ctx, []string{src}, "/", Options{})
			require.NoError(t, err)
			require.Equal(t, 1, initial.Added)
			node, err := ing.Store.NodeByPath(ctx, "/race.txt")
			require.NoError(t, err)
			var claimed bool
			rep, err := ing.AddPathsWithOptions(ctx, []string{src}, "/", Options{
				Replace: true,
				Progress: func(event ProgressEvent) {
					if !claimed && event.BytesRead >= progressByteInterval {
						claimed = true
						tc.claim(t, ing, node, ing.Store.RootID(), "race.txt")
					}
				},
			})
			require.NoError(t, err)
			assert.True(t, claimed)
			require.Len(t, rep.Failed, 1)
			require.ErrorIs(t, rep.Failed[0].Err, corestore.ErrStaleRevision)
			_, err = ing.Store.NodeByPath(ctx, "/race (2).txt")
			require.ErrorIs(t, err, corestore.ErrNotFound)
			tc.check(t, ing, node)
		})
	}
}

func TestAddReplaceRejectsAbsentFileAndDirectoryClaims(t *testing.T) {
	for _, directory := range []bool{false, true} {
		t.Run(map[bool]string{false: "file", true: "directory"}[directory], func(t *testing.T) {
			ing := newTestIngester(t)
			ctx := t.Context()
			large := bytes.Repeat([]byte("a"), progressByteInterval+1)
			src := filepath.Join(t.TempDir(), "claimed.txt")
			require.NoError(t, os.WriteFile(src, large, 0o644))
			var claimed bool
			rep, err := ing.AddPathsWithOptions(ctx, []string{src}, "/", Options{
				Replace: true,
				Progress: func(event ProgressEvent) {
					if claimed || event.BytesRead < progressByteInterval {
						return
					}
					claimed = true
					if directory {
						_, claimErr := ing.Store.Mkdir(ctx, ing.Store.RootID(), "claimed.txt")
						require.NoError(t, claimErr)
					} else {
						_, claimErr := ing.Store.CreateFile(ctx, ing.Store.RootID(), "claimed.txt",
							fakeIngestHash("claim"), 1, "text/plain")
						require.NoError(t, claimErr)
					}
				},
			})
			require.NoError(t, err)
			assert.True(t, claimed)
			require.Len(t, rep.Failed, 1)
			require.ErrorIs(t, rep.Failed[0].Err, corestore.ErrExists)
			_, err = ing.Store.NodeByPath(ctx, "/claimed (2).txt")
			require.ErrorIs(t, err, corestore.ErrNotFound)
			claimant, err := ing.Store.NodeByPath(ctx, "/claimed.txt")
			require.NoError(t, err)
			if directory {
				assert.True(t, claimant.IsDir())
			} else {
				assert.Equal(t, fakeIngestHash("claim"), claimant.BlobHash)
				assert.Equal(t, int64(1), claimant.Size)
			}
		})
	}
}

type cancelingContentReader struct {
	cancel context.CancelFunc
	sent   bool
}

func (r *cancelingContentReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if r.sent {
		return 0, context.Canceled
	}
	r.sent = true
	p[0] = 'x'
	r.cancel()
	return 1, nil
}

func TestReplaceContentCancellationLeavesCurrentAuthorityUntouched(t *testing.T) {
	ing := newTestIngester(t)
	var created corestore.Node
	require.NoError(t, ing.Blobs.WithMutation(t.Context(), func() error {
		hash, size, err := ing.Blobs.WriteContext(t.Context(), strings.NewReader("current"))
		if err != nil {
			return err
		}
		created, err = ing.Store.CreateFile(
			t.Context(), ing.Store.RootID(), "current.txt", hash, size, "text/plain",
		)
		return err
	}))

	ctx, cancel := context.WithCancel(t.Context())
	_, err := ing.ReplaceContent(ctx, created.ID, created.Revision, "text/plain",
		&cancelingContentReader{cancel: cancel}, strings.Repeat("0", 64), 2)
	require.ErrorIs(t, err, context.Canceled)
	unchanged, err := ing.Store.NodeByID(t.Context(), created.ID)
	require.NoError(t, err)
	assert.Equal(t, created.Revision, unchanged.Revision)
	assert.Equal(t, created.CurrentVersionID, unchanged.CurrentVersionID)
	versions, total, err := ing.Store.ContentVersions(t.Context(), created.ID, 10, 0)
	require.NoError(t, err)
	assert.Equal(t, 1, total)
	require.Len(t, versions, 1)
}

func TestAddProgressBatchesManySmallFiles(t *testing.T) {
	ing := newTestIngester(t)
	files := make(map[string]string, 130)
	for i := range 130 {
		files[fmt.Sprintf("%03d.txt", i)] = "x"
	}
	src := writeTree(t, files)
	var events []ProgressEvent

	rep, err := ing.AddPathsWithOptions(t.Context(), []string{src}, "/inbox", Options{
		Progress: func(event ProgressEvent) { events = append(events, event) },
	})
	require.NoError(t, err)
	assert.Equal(t, 130, rep.Added)
	require.GreaterOrEqual(t, len(events), 4, "initial, two batches, and final")
	assert.Less(t, len(events), rep.Added, "progress must not emit one event per small file")
	assert.True(t, events[len(events)-1].Final)
	assert.Equal(t, int64(130), events[len(events)-1].FilesDone)
}

func TestAddCancellationStopsExcludedDirectoryWalk(t *testing.T) {
	ing := newTestIngester(t)
	src := t.TempDir()
	for i := range 130 {
		require.NoError(t, os.MkdirAll(
			filepath.Join(src, fmt.Sprintf("%03d", i), "skip"), 0o700))
	}

	ctx, cancel := context.WithCancel(t.Context())
	var events []ProgressEvent
	_, err := ing.AddPathsWithOptions(ctx, []string{src}, "/inbox", Options{
		Exclude: []string{"skip"},
		Progress: func(event ProgressEvent) {
			events = append(events, event)
			if event.Excluded >= progressFileInterval {
				cancel()
			}
		},
	})
	require.ErrorIs(t, err, context.Canceled)
	require.NotEmpty(t, events)
	assert.False(t, events[len(events)-1].Final)
	assert.Less(t, events[len(events)-1].Excluded, 130,
		"the walk must stop instead of traversing every excluded directory")
}

func TestAddDirectoryPreservesStructure(t *testing.T) {
	checkAddDirectoryPreservesStructure(t, newTestIngesterWithOptions)
}

func checkAddDirectoryPreservesStructure(t *testing.T, open ingesterFixtureFactory) {
	t.Helper()
	ing := open(t, blob.Options{})
	ctx := t.Context()
	src := writeTree(t, map[string]string{
		"taxes/2024/return.txt": "2024 return",
		"taxes/2025/return.txt": "2025 return",
		"taxes/readme.txt":      "readme",
	})

	rep, err := ing.AddPaths(ctx, []string{filepath.Join(src, "taxes")}, "/archive")
	require.NoError(t, err)
	assert.Equal(t, 3, rep.Added)

	for _, p := range []string{
		"/archive/taxes/2024/return.txt",
		"/archive/taxes/2025/return.txt",
		"/archive/taxes/readme.txt",
	} {
		_, err := ing.Store.NodeByPath(ctx, p)
		assert.NoError(t, err, p)
	}
}

func TestAddRerunConverges(t *testing.T) {
	checkAddRerunConverges(t, newTestIngesterWithOptions)
}

func checkAddRerunConverges(t *testing.T, open ingesterFixtureFactory) {
	t.Helper()
	for _, replace := range []bool{false, true} {
		for _, name := range []string{"", "a-new.txt", "z-new.txt"} {
			t.Run(fmt.Sprintf("replace=%t/new=%s", replace, name), func(t *testing.T) {
				ing := open(t, blob.Options{})
				ctx := t.Context()
				paths := map[string]string{}
				for folder := range 5 {
					for file := range 14 {
						paths[fmt.Sprintf("m-folder%d/file%d.txt", folder, file)] = fmt.Sprintf("file %d %d", folder, file)
					}
				}
				src := writeTree(t, paths)
				first, err := ing.AddPaths(ctx, []string{src}, "/archive")
				require.NoError(t, err)
				require.Equal(t, 70, first.Added)
				revisions := map[string]int64{}
				for path := range paths {
					node, err := ing.Store.NodeByPath(ctx, "/archive/"+filepath.Base(src)+"/"+path)
					require.NoError(t, err)
					revisions[path] = node.Revision
				}
				before := ing.Store.WriteRevision()
				_, collectionsBefore, err := ing.Store.Collections(ctx, 10, 0)
				require.NoError(t, err)
				if name != "" {
					require.NoError(t, os.WriteFile(filepath.Join(src, name), []byte("new"), 0o600))
				}
				report, err := ing.AddPathsWithOptions(ctx, []string{src}, "/archive", Options{Replace: replace})
				require.NoError(t, err)
				require.Empty(t, report.Failed)
				assert.Equal(t, 70, report.Skipped)
				if name == "" {
					assert.Empty(t, report.IngestID)
					assert.Zero(t, report.Added)
					assert.Equal(t, before, ing.Store.WriteRevision())
					_, collectionsAfter, err := ing.Store.Collections(ctx, 10, 0)
					require.NoError(t, err)
					assert.Equal(t, collectionsBefore, collectionsAfter)
					return
				}
				assert.Equal(t, 1, report.Added)
				for path, revision := range revisions {
					node, err := ing.Store.NodeByPath(ctx, "/archive/"+filepath.Base(src)+"/"+path)
					require.NoError(t, err)
					assert.Equal(t, revision, node.Revision)
				}
				collection, err := ing.Store.CollectionByID(ctx, report.IngestID)
				require.NoError(t, err)
				assert.Equal(t, int64(1), collection.FileCount)
			})
		}
	}
	t.Run("failure with and without new file", func(t *testing.T) {
		ing := open(t, blob.Options{})
		ctx := t.Context()
		src := writeTree(t, map[string]string{"old.txt": "old"})
		_, err := ing.AddPaths(ctx, []string{src}, "/archive")
		require.NoError(t, err)
		require.NoError(t, os.Symlink(filepath.Join(src, "missing"), filepath.Join(src, "dangling")))
		before := ing.Store.WriteRevision()
		report, err := ing.AddPaths(ctx, []string{src}, "/archive")
		require.NoError(t, err)
		require.Len(t, report.Failed, 1)
		assert.Empty(t, report.IngestID)
		assert.Equal(t, before, ing.Store.WriteRevision())
		require.NoError(t, os.WriteFile(filepath.Join(src, "new.txt"), []byte("new"), 0o600))
		report, err = ing.AddPaths(ctx, []string{src}, "/archive")
		require.NoError(t, err)
		require.Len(t, report.Failed, 1)
		assert.Equal(t, 1, report.Added)
		assert.Equal(t, 1, report.Skipped)
		collection, err := ing.Store.CollectionByID(ctx, report.IngestID)
		require.NoError(t, err)
		assert.Equal(t, int64(1), collection.FileCount)
	})
	for _, publish := range []bool{false, true} {
		t.Run(fmt.Sprintf("cancel after publish=%t", publish), func(t *testing.T) {
			ing := open(t, blob.Options{})
			paths := map[string]string{}
			for i := range 70 {
				paths[fmt.Sprintf("%03d.txt", i)] = fmt.Sprintf("content %d", i)
			}
			src := writeTree(t, paths)
			_, err := ing.AddPaths(t.Context(), []string{src}, "/archive")
			require.NoError(t, err)
			name := "z-new.txt"
			if publish {
				name = "001-new.txt"
			}
			require.NoError(t, os.WriteFile(filepath.Join(src, name), []byte("new"), 0o600))
			before := ing.Store.WriteRevision()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			// Leave at least progressFileInterval unchanged files after the
			// cancel condition becomes true so a 1s time-based progress update
			// cannot push the next file-count update past the last file.
			report, err := ing.AddPathsWithOptions(ctx, []string{src}, "/archive", Options{Progress: func(event ProgressEvent) {
				if !publish && event.Skipped > 0 || publish && event.Added == 1 && event.Skipped >= 2 {
					cancel()
				}
			}})
			require.ErrorIs(t, err, context.Canceled)
			if !publish {
				assert.Positive(t, report.Skipped)
				assert.Zero(t, report.Added)
				assert.Empty(t, report.IngestID)
				assert.Equal(t, before, ing.Store.WriteRevision())
				return
			}
			assert.Equal(t, 1, report.Added)
			assert.GreaterOrEqual(t, report.Skipped, 2)
			collection, err := ing.Store.CollectionByID(t.Context(), report.IngestID)
			require.NoError(t, err)
			assert.Equal(t, int64(report.Added), collection.FileCount)
		})
	}
}

func TestPackedDuplicateIngestRemovesLooseCopy(t *testing.T) {
	checkPackedDuplicateIngestRemovesLooseCopy(t, newTestIngesterWithOptions)
}

func checkPackedDuplicateIngestRemovesLooseCopy(t *testing.T, open ingesterFixtureFactory) {
	t.Helper()
	ing := open(t, blob.ManagedOptions())
	content := strings.Repeat("packed duplicate content\n", 512)
	src := writeTree(t, map[string]string{"document.txt": content})
	path := filepath.Join(src, "document.txt")

	first, err := ing.AddPaths(t.Context(), []string{path}, "/inbox")
	require.NoError(t, err)
	require.Equal(t, 1, first.Added)
	packed, err := ing.Blobs.Maintainer().Pack(t.Context(), packstore.PackOptions{})
	require.NoError(t, err)
	require.Equal(t, 1, packed.BlobsPacked)
	loose, err := ing.Blobs.List(t.Context())
	require.NoError(t, err)
	require.Empty(t, loose)

	second, err := ing.AddPaths(t.Context(), []string{path}, "/inbox")
	require.NoError(t, err)
	assert.Equal(t, 1, second.Skipped)
	loose, err = ing.Blobs.List(t.Context())
	require.NoError(t, err)
	assert.Empty(t, loose)
}

func TestIdempotentUploadAdoptsVerifiedPrimaryAuthority(t *testing.T) {
	ing := newTestIngesterWithOptions(t, blob.ManagedOptions())
	content := []byte(strings.Repeat("missing packed authority\n", 512))
	sum := sha256.Sum256(content)
	hash := hex.EncodeToString(sum[:])
	prepared, err := ing.PrepareUpload(
		t.Context(), ing.Store.RootID(), "document.txt", "text/plain",
		bytes.NewReader(content), hash, int64(len(content)),
	)
	require.NoError(t, err)
	first, err := prepared.Commit(t.Context())
	require.NoError(t, err)
	packed, err := ing.Blobs.Maintainer().Pack(t.Context(), packstore.PackOptions{})
	require.NoError(t, err)
	require.Equal(t, 1, packed.BlobsPacked)
	parsed, err := packstore.ParseHash(hash)
	require.NoError(t, err)
	require.NoError(t, store.NewPackCatalog(ing.Store).DeleteIndexEntry(t.Context(), parsed))

	retry, err := ing.PrepareUpload(
		t.Context(), ing.Store.RootID(), "document.txt", "text/plain",
		bytes.NewReader(content), hash, int64(len(content)),
	)
	require.NoError(t, err)
	retried, err := retry.Commit(t.Context())
	require.NoError(t, err)
	require.False(t, retried.Added)
	unchanged, err := ing.Store.NodeByID(t.Context(), first.Node.ID)
	require.NoError(t, err)
	assert.Equal(t, first.Node.Revision, unchanged.Revision)
	physical, err := ing.Store.PhysicalContent(t.Context(), hash)
	require.NoError(t, err)
	assert.Equal(t, "loose", physical.Kind)
}

func TestRejectedUploadPreservesAuthorityFreeAndRemovesPackedDuplicateLooseFiles(t *testing.T) {
	content := []byte(strings.Repeat("rejected upload content\n", 512))
	sum := sha256.Sum256(content)
	hash := hex.EncodeToString(sum[:])
	wrong := strings.Repeat("0", 64)

	t.Run("authority free waits for GC", func(t *testing.T) {
		ing := newTestIngesterWithOptions(t, blob.ManagedOptions())
		_, err := ing.PrepareUpload(
			t.Context(), ing.Store.RootID(), "rejected.txt", "text/plain",
			bytes.NewReader(content), wrong, int64(len(content)),
		)
		require.ErrorIs(t, err, ErrUploadDigestMismatch)
		loose, err := ing.Blobs.List(t.Context())
		require.NoError(t, err)
		assert.Len(t, loose, 1)
		assert.Contains(t, loose, hash)
	})

	t.Run("prepared envelope abandoned", func(t *testing.T) {
		ing := newTestIngesterWithOptions(t, blob.ManagedOptions())
		prepared, err := ing.PrepareUpload(
			t.Context(), ing.Store.RootID(), "abandoned.txt", "text/plain",
			bytes.NewReader(content), hash, int64(len(content)),
		)
		require.NoError(t, err)
		require.NoError(t, prepared.Discard(t.Context()))
		loose, err := ing.Blobs.List(t.Context())
		require.NoError(t, err)
		assert.Len(t, loose, 1)
		assert.Contains(t, loose, hash)
	})

	t.Run("packed duplicate", func(t *testing.T) {
		ing := newTestIngesterWithOptions(t, blob.ManagedOptions())
		prepared, err := ing.PrepareUpload(
			t.Context(), ing.Store.RootID(), "packed.txt", "text/plain",
			bytes.NewReader(content), hash, int64(len(content)),
		)
		require.NoError(t, err)
		_, err = prepared.Commit(t.Context())
		require.NoError(t, err)
		packed, err := ing.Blobs.Maintainer().Pack(t.Context(), packstore.PackOptions{})
		require.NoError(t, err)
		require.Equal(t, 1, packed.BlobsPacked)

		_, err = ing.PrepareUpload(
			t.Context(), ing.Store.RootID(), "rejected.txt", "text/plain",
			bytes.NewReader(content), wrong, int64(len(content)),
		)
		require.ErrorIs(t, err, ErrUploadDigestMismatch)
		loose, err := ing.Blobs.List(t.Context())
		require.NoError(t, err)
		assert.Empty(t, loose)
	})
}

func TestRejectedUploadCannotDeleteAnotherPreparedUpload(t *testing.T) {
	ing := newTestIngesterWithOptions(t, blob.ManagedOptions())
	content := []byte(strings.Repeat("shared in-flight content\n", 512))
	sum := sha256.Sum256(content)
	hash := hex.EncodeToString(sum[:])

	valid, err := ing.PrepareUpload(
		t.Context(), ing.Store.RootID(), "valid.txt", "text/plain",
		bytes.NewReader(content), hash, int64(len(content)),
	)
	require.NoError(t, err)
	_, err = ing.PrepareUpload(
		t.Context(), ing.Store.RootID(), "rejected.txt", "text/plain",
		bytes.NewReader(content), strings.Repeat("0", 64), int64(len(content)),
	)
	require.ErrorIs(t, err, ErrUploadDigestMismatch)

	result, err := valid.Commit(t.Context())
	require.NoError(t, err)
	assert.True(t, result.Added)
	assert.Equal(t, hash, result.Node.BlobHash)
	contentReader, err := ing.Blobs.OpenContext(t.Context(), hash)
	require.NoError(t, err)
	defer func() { require.NoError(t, contentReader.Close()) }()
	got, err := io.ReadAll(contentReader)
	require.NoError(t, err)
	assert.Equal(t, content, got)
}

func TestMutationCleanupNeverMasksCommittedSuccess(t *testing.T) {
	cleanupErr := errors.New("cleanup failed")
	require.NoError(t, mutationCleanupResult(nil, cleanupErr))
	mutationErr := errors.New("mutation failed")
	require.ErrorIs(t, mutationCleanupResult(mutationErr, cleanupErr), mutationErr)
	assert.ErrorIs(t, mutationCleanupResult(mutationErr, cleanupErr), cleanupErr)
}

func TestAddContinuesPastFailures(t *testing.T) {
	ing := newTestIngester(t)
	ctx := t.Context()
	src := writeTree(t, map[string]string{"good.txt": "fine"})
	// A dangling symlink inside the tree must be reported, not fatal.
	require.NoError(t, os.Symlink(
		filepath.Join(src, "nope"), filepath.Join(src, "dangling")))

	rep, err := ing.AddPaths(ctx, []string{src}, "/inbox")
	require.NoError(t, err)
	assert.Equal(t, 1, rep.Added)
	require.Len(t, rep.Failed, 1)
	assert.Contains(t, rep.Failed[0].Path, "dangling")
}

// TestAddContinuesPastDirCollision covers a dir-creation failure mid-tree:
// a WalkDir callback error must not abort the whole AddPaths batch. Only
// the colliding subtree should be skipped; sibling sources still import.
func TestAddContinuesPastDirCollision(t *testing.T) {
	checkAddContinuesPastDirCollision(t, newTestIngesterWithOptions)
}

func checkAddContinuesPastDirCollision(t *testing.T, open ingesterFixtureFactory) {
	t.Helper()
	ing := open(t, blob.Options{})
	ctx := t.Context()

	srcB := writeTree(t, map[string]string{"sub/b.txt": "beta"})
	srcA := writeTree(t, map[string]string{"a.txt": "alpha"})
	srcBBase := filepath.Base(srcB)

	// Pre-create a FILE node at the exact virtual path srcB's "sub"
	// subdirectory will later need ("/inbox/<srcBBase>/sub"), so that
	// MkdirAll for it collides with ErrNotDir during the real import.
	collision := writeTree(t, map[string]string{"sub": "not a directory"})
	_, err := ing.AddPaths(ctx, []string{filepath.Join(collision, "sub")}, "/inbox/"+srcBBase)
	require.NoError(t, err)

	rep, err := ing.AddPaths(ctx, []string{srcB, srcA}, "/inbox")
	require.NoError(t, err)

	require.NotEmpty(t, rep.Failed)
	found := false
	for _, f := range rep.Failed {
		if strings.Contains(f.Path, "sub") || strings.Contains(f.Err.Error(), "sub") {
			found = true
		}
	}
	assert.True(t, found, "expected a recorded failure for the colliding dir, got %+v", rep.Failed)

	assert.Equal(t, 1, rep.Added)
	_, err = ing.Store.NodeByPath(ctx, "/inbox/"+filepath.Base(srcA)+"/a.txt")
	require.NoError(t, err)
}

// A non-clean source argument ("docs/") must import like the clean spelling:
// WalkDir hands the root back as given while children are Join-cleaned, so
// without normalization the dirIDs lookup misses and the import aborts.
func TestAddDirectoryTrailingSlash(t *testing.T) {
	checkAddDirectoryTrailingSlash(t, newTestIngesterWithOptions)
}

func checkAddDirectoryTrailingSlash(t *testing.T, open ingesterFixtureFactory) {
	t.Helper()
	ing := open(t, blob.Options{})
	ctx := t.Context()
	src := writeTree(t, map[string]string{"docs/notes.txt": "hello"})

	rep, err := ing.AddPaths(ctx,
		[]string{filepath.Join(src, "docs") + string(os.PathSeparator)}, "/inbox")
	require.NoError(t, err)
	assert.Equal(t, 1, rep.Added)
	assert.Empty(t, rep.Failed)

	_, err = ing.Store.NodeByPath(ctx, "/inbox/docs/notes.txt")
	require.NoError(t, err)
}

func TestAddDotDotSourceStaysUnderDest(t *testing.T) {
	ing := newTestIngester(t)
	ctx := t.Context()
	src := writeTree(t, map[string]string{"sub/a.txt": "hello"})
	t.Chdir(filepath.Join(src, "sub"))

	// A source spelled ".." must import under its real basename, not climb
	// out of the destination via Join(dest, "..", rel).
	rep, err := ing.AddPaths(ctx, []string{".."}, "/inbox")
	require.NoError(t, err)
	assert.Equal(t, 1, rep.Added)
	assert.Empty(t, rep.Failed)

	top := filepath.Base(src)
	_, err = ing.Store.NodeByPath(ctx, "/inbox/"+top+"/sub/a.txt")
	require.NoError(t, err)

	// Nothing escaped to the tree root: it holds exactly the dest dir.
	kids, err := ing.Store.Children(ctx, ing.Store.RootID())
	require.NoError(t, err)
	require.Len(t, kids, 1)
	assert.Equal(t, "inbox", kids[0].Name)
}

func TestAddDotSourceUsesRealBasename(t *testing.T) {
	ing := newTestIngester(t)
	ctx := t.Context()
	src := writeTree(t, map[string]string{"a.txt": "hello"})
	t.Chdir(src)

	rep, err := ing.AddPaths(ctx, []string{"."}, "/inbox")
	require.NoError(t, err)
	assert.Equal(t, 1, rep.Added)

	_, err = ing.Store.NodeByPath(ctx, "/inbox/"+filepath.Base(src)+"/a.txt")
	require.NoError(t, err)
}

func TestAddTreeStaleDestinationIsNotResurrected(t *testing.T) {
	checkAddTreeStaleDestinationIsNotResurrected(t, newTestIngesterWithOptions)
}

func checkAddTreeStaleDestinationIsNotResurrected(t *testing.T, open ingesterFixtureFactory) {
	t.Helper()
	ing := open(t, blob.Options{})
	ctx := t.Context()
	src := writeTree(t, map[string]string{"sub/a.txt": "x"})

	dest, err := ing.Store.MkdirAll(ctx, "/inbox")
	require.NoError(t, err)
	// The destination is trashed after the command resolved its id —
	// the concurrent-trash shape. Import must fail per-directory, not
	// re-create a live /inbox from the stale path and fill it.
	_, _, err = ing.Store.Trash(ctx, dest.ID, corestore.UnconditionalRev)
	require.NoError(t, err)

	ingestID, err := ing.Store.BeginIngest(ctx, "cli", "test")
	require.NoError(t, err)
	var rep Report
	selection, err := compileSourceSelection(Options{Include: []string{"*.txt"}})
	require.NoError(t, err)
	files := &filesystemIngest{ing: ing, run: ingestID, destination: &ingestDirectory{id: dest.ID}}
	require.NoError(t, files.addTree(ctx, &rep, src, src, selection, false, nil))
	assert.NotEmpty(t, rep.Failed)
	assert.Zero(t, rep.Added)

	_, err = ing.Store.NodeByPath(ctx, "/inbox")
	assert.ErrorIs(t, err, corestore.ErrNotFound, "trashed destination must stay trashed")
}

func TestAddTreeStaleDestinationDefaultSelectionDoesNotResurrect(t *testing.T) {
	checkAddTreeStaleDestinationDefaultSelectionDoesNotResurrect(t, newTestIngesterWithOptions)
}

func checkAddTreeStaleDestinationDefaultSelectionDoesNotResurrect(t *testing.T, open ingesterFixtureFactory) {
	t.Helper()
	ing := open(t, blob.Options{})
	ctx := t.Context()
	src := writeTree(t, map[string]string{"sub/a.txt": "x"})

	dest, err := ing.Store.MkdirAll(ctx, "/inbox")
	require.NoError(t, err)
	_, _, err = ing.Store.Trash(ctx, dest.ID, corestore.UnconditionalRev)
	require.NoError(t, err)
	ingestID, err := ing.Store.BeginIngest(ctx, "cli", "test")
	require.NoError(t, err)
	var rep Report
	files := &filesystemIngest{ing: ing, run: ingestID, destination: &ingestDirectory{id: dest.ID}}
	require.NoError(t, files.addTree(ctx, &rep, src, src, sourceSelection{}, false, nil))
	assert.NotEmpty(t, rep.Failed)
	assert.Zero(t, rep.Added)
	_, err = ing.Store.NodeByPath(ctx, "/inbox")
	assert.ErrorIs(t, err, corestore.ErrNotFound, "trashed destination must stay trashed")
}

func TestEnsureSourceDirRejectsPathOutsideWalkRoot(t *testing.T) {
	const childEnv = "DOCBANK_TEST_ENSURE_SOURCE_DIR_OUTSIDE_ROOT"
	if os.Getenv(childEnv) == "1" {
		ing := newTestIngester(t)
		walkRoot := filepath.Join(t.TempDir(), "root")
		dirPath := filepath.Join(filepath.Dir(walkRoot), "outside", "nested")
		files := &filesystemIngest{ing: ing, destination: &ingestDirectory{id: ing.Store.RootID()}}
		_, err := files.ensureSourceDirectory(
			t.Context(), map[string]*ingestDirectory{}, map[string]error{},
			"source", walkRoot, walkRoot, dirPath,
		)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "outside traversal root")
		return
	}

	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestEnsureSourceDirRejectsPathOutsideWalkRoot$", "-test.count=1") //nolint:gosec // os.Args[0] is the trusted current test executable.
	cmd.Env = append(os.Environ(), childEnv+"=1")
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, string(output))
}

func TestIncludeSkipsNonRegularEntries(t *testing.T) {
	ing := newTestIngester(t)
	ctx := t.Context()
	src := writeTree(t, map[string]string{"keep.txt": "keep", "target.bin": "target"})
	if err := os.Symlink(filepath.Join(src, "keep.txt"), filepath.Join(src, "skip.link")); err != nil {
		t.Skipf("creating a symlink requires additional platform permission: %v", err)
	}

	preflight, err := Preflight(ctx, []string{src}, Options{Include: []string{"*.txt"}})
	require.NoError(t, err)
	assert.Equal(t, int64(1), preflight.Files)
	assert.Equal(t, int64(2), preflight.Excluded)
	assert.Zero(t, preflight.Skipped)

	report, err := ing.AddPathsWithOptions(ctx, []string{src}, "/inbox", Options{Include: []string{"*.txt"}})
	require.NoError(t, err)
	assert.Equal(t, 1, report.Added)
	assert.Equal(t, 2, report.Excluded)
	assert.Empty(t, report.Failed)

	explicit, err := Preflight(ctx, []string{filepath.Join(src, "target.bin")}, Options{Include: []string{"*.txt"}})
	require.NoError(t, err)
	assert.Equal(t, int64(1), explicit.Excluded)
	require.Len(t, explicit.Findings, 1)
	assert.Equal(t, "excluded", explicit.Findings[0].Kind)
}

func TestPreflightInventoriesWithoutMutatingVault(t *testing.T) {
	ing := newTestIngester(t)
	src := writeTree(t, map[string]string{
		"keep/report.PDF":        "report",
		"keep/readme":            "read me",
		".git/config":            "secret-ish metadata",
		"project/cache/data.bin": "cache",
		"project/data.jsonl":     "{\"ok\":true}\n",
	})

	report, err := Preflight(t.Context(), []string{src}, Options{
		Exclude: []string{".git", "project/cache"},
	})
	require.NoError(t, err)
	assert.Equal(t, int64(3), report.Files)
	assert.Equal(t, int64(len("report")+len("read me")+len("{\"ok\":true}\n")), report.LogicalBytes)
	assert.Equal(t, int64(3), report.PackEligible.Files)
	assert.Zero(t, report.LooseOnly.Files)
	assert.Zero(t, report.Rejected.Files)
	assert.Equal(t, int64(2), report.Excluded)
	assert.Zero(t, report.Errors)
	require.Len(t, report.FileTypes, 3)
	assert.Equal(t, ".jsonl", report.FileTypes[0].Extension)
	assert.Empty(t, report.FileTypes[1].Extension)
	assert.Equal(t, ".pdf", report.FileTypes[2].Extension)

	_, err = ing.Store.NodeByPath(t.Context(), "/inbox")
	require.ErrorIs(t, err, corestore.ErrNotFound, "preflight must not create a destination or ingest rows")
}

func TestPreflightSizePolicyBoundaries(t *testing.T) {
	var report PreflightReport
	types := make(map[string]FileType)
	report.addFile("packed.bin", blob.MaxPackedBlobBytes, false, types)
	report.addFile("loose.bin", blob.MaxPackedBlobBytes+1, false, types)
	report.addFile("large.bin", int64(4<<30)+1, false, types)
	report.addFile("limit.bin", blob.MaxIngestBytes, false, types)
	report.addFile("rejected.bin", blob.MaxIngestBytes+1, false, types)

	assert.Equal(t, int64(1), report.PackEligible.Files)
	assert.Equal(t, int64(3), report.LooseOnly.Files)
	assert.Equal(t, int64(1), report.Rejected.Files)
	assert.Equal(t, int64(0), report.CloudPlaceholders.Files)
}

// A cloud placeholder is counted separately and still belongs to its size
// class: the report describes the same file from two angles.
func TestPreflightCountsCloudPlaceholders(t *testing.T) {
	var report PreflightReport
	types := make(map[string]FileType)
	report.addFile("local.bin", 1024, false, types)
	report.addFile("dataless.bin", 4096, true, types)

	assert.Equal(t, int64(2), report.Files)
	assert.Equal(t, int64(2), report.PackEligible.Files)
	assert.Equal(t, int64(1), report.CloudPlaceholders.Files)
	assert.Equal(t, int64(4096), report.CloudPlaceholders.Bytes)
}

func TestAddPathsHonorsPreflightExclusions(t *testing.T) {
	checkAddPathsHonorsPreflightExclusions(t, newTestIngesterWithOptions)
}

func checkAddPathsHonorsPreflightExclusions(t *testing.T, open ingesterFixtureFactory) {
	t.Helper()
	ing := open(t, blob.Options{})
	src := writeTree(t, map[string]string{
		"keep.txt":               "keep",
		".git/config":            "exclude",
		"project/cache/data.bin": "exclude",
		"project/session.jsonl":  "keep",
	})

	report, err := ing.AddPathsWithOptions(t.Context(), []string{src}, "/inbox", Options{
		Exclude: []string{".git", "project/cache"},
	})
	require.NoError(t, err)
	assert.Equal(t, 2, report.Added)
	assert.Equal(t, 2, report.Excluded)
	assert.Empty(t, report.Failed)

	top := "/inbox/" + filepath.Base(src)
	_, err = ing.Store.NodeByPath(t.Context(), top+"/keep.txt")
	require.NoError(t, err)
	_, err = ing.Store.NodeByPath(t.Context(), top+"/project/session.jsonl")
	require.NoError(t, err)
	_, err = ing.Store.NodeByPath(t.Context(), top+"/.git")
	require.ErrorIs(t, err, corestore.ErrNotFound)
	_, err = ing.Store.NodeByPath(t.Context(), top+"/project/cache")
	require.ErrorIs(t, err, corestore.ErrNotFound)
}

func TestPreflightAndImportShareGlobSelection(t *testing.T) {
	ing := newTestIngester(t)
	src := writeTree(t, map[string]string{
		"docs/keep.txt":  "keep",
		"docs/skip.txt":  "skip",
		"docs/skip.md":   "skip",
		"empty/skip.bin": "skip",
		"root.txt":       "root",
	})
	opts := Options{Include: []string{"docs/*.txt"}, Exclude: []string{"docs/skip.txt"}}

	preflight, err := Preflight(t.Context(), []string{src}, opts)
	require.NoError(t, err)
	assert.Equal(t, int64(1), preflight.Files)
	assert.Equal(t, int64(4), preflight.Excluded)
	assert.Equal(t, int64(2), preflight.Directories)

	report, err := ing.AddPathsWithOptions(t.Context(), []string{src}, "/inbox", opts)
	require.NoError(t, err)
	assert.Equal(t, 1, report.Added)
	assert.Equal(t, 4, report.Excluded)
	assert.Empty(t, report.Failed)
	_, err = ing.Store.NodeByPath(t.Context(), "/inbox/"+filepath.Base(src)+"/docs/keep.txt")
	require.NoError(t, err)
	_, err = ing.Store.NodeByPath(t.Context(), "/inbox/"+filepath.Base(src)+"/empty")
	assert.ErrorIs(t, err, corestore.ErrNotFound)
}

// The vault holds its own API key, so it stays out however the walk reaches it.
func TestImportLeavesOutTheVault(t *testing.T) {
	ing := newTestIngester(t)
	src := writeTree(t, map[string]string{"notes.txt": "keep", "vault/config.toml": "api_key", "vault/blobs/ab": "blob"})
	vault := filepath.Join(src, "vault")
	selection, err := CompileSelection(Options{})
	require.NoError(t, err)
	selection, err = selection.KeepOut(vault)
	require.NoError(t, err)
	sources := []string{src, vault, filepath.Join(vault, "config.toml")}

	preflight, err := PreflightWithSelection(t.Context(), sources, selection)
	require.NoError(t, err)
	assert.Equal(t, int64(1), preflight.Files)
	assert.Equal(t, int64(1), preflight.Excluded)
	assert.Equal(t, int64(2), preflight.Errors)

	report, err := ing.AddPathsWithSelection(t.Context(), sources, "/inbox", Options{}, selection)
	require.NoError(t, err)
	assert.Equal(t, 1, report.Added)
	assert.Equal(t, 1, report.Excluded)
	require.Len(t, report.Failed, 2)
	for i, failed := range report.Failed {
		assert.Equal(t, sources[i+1], failed.Path)
		require.ErrorIs(t, failed.Err, errVaultSource)
	}
}

func TestPreflightIncludeDoesNotHideLaterErrors(t *testing.T) {
	root := t.TempDir()
	for i := range maxPreflightFindings + 10 {
		path := filepath.Join(root, fmt.Sprintf("skip-%03d.txt", i))
		require.NoError(t, os.WriteFile(path, []byte("skip"), 0o600))
	}
	report, err := Preflight(t.Context(), []string{root, filepath.Join(root, "missing")}, Options{
		Include: []string{"*.pdf"},
	})
	require.NoError(t, err)
	assert.Equal(t, int64(maxPreflightFindings+10), report.Excluded)
	assert.Equal(t, int64(1), report.Errors)
	require.Len(t, report.Findings, 1)
	assert.Equal(t, "error", report.Findings[0].Kind)
}

func TestPreflightRejectsUnsafeExclusionRules(t *testing.T) {
	for _, rule := range []string{
		"", ".", "..", "../outside", "inside/../other", string(filepath.Separator) + "absolute",
	} {
		t.Run(rule, func(t *testing.T) {
			_, err := Preflight(t.Context(), nil, Options{Exclude: []string{rule}})
			require.Error(t, err)
		})
	}
}

func TestPreflightPreservesPathFormExclusions(t *testing.T) {
	src := writeTree(t, map[string]string{
		"cache/root.bin":           "root cache",
		"project/cache/nested.bin": "nested cache",
		"keep.bin":                 "keep",
	})
	for _, rule := range []string{"cache/", "./cache"} {
		t.Run(rule, func(t *testing.T) {
			report, err := Preflight(t.Context(), []string{src}, Options{Exclude: []string{rule}})
			require.NoError(t, err)
			assert.Equal(t, int64(2), report.Files,
				"path-form rule must not become a basename match at every depth")
			assert.Equal(t, int64(1), report.Excluded)
			require.Len(t, report.Findings, 1)
			assert.Equal(t, filepath.Join(src, "cache"), report.Findings[0].Path)
		})
	}
}

func TestAddMissingSourceIsReportedNotFatal(t *testing.T) {
	checkAddMissingSourceIsReportedNotFatal(t, newTestIngesterWithOptions)
}

func checkAddMissingSourceIsReportedNotFatal(t *testing.T, open ingesterFixtureFactory) {
	t.Helper()
	ing := open(t, blob.Options{})
	ctx := t.Context()
	src := writeTree(t, map[string]string{"good.txt": "hello"})

	// A missing top-level source is a per-file failure like any other:
	// the good file's import must complete and be reported, not vanish
	// behind an early error return.
	rep, err := ing.AddPaths(ctx,
		[]string{filepath.Join(src, "good.txt"), filepath.Join(src, "missing.txt")}, "/inbox")
	require.NoError(t, err)
	assert.Equal(t, 1, rep.Added)
	require.Len(t, rep.Failed, 1)
	assert.Equal(t, filepath.Join(src, "missing.txt"), rep.Failed[0].Path)

	_, err = ing.Store.NodeByPath(ctx, "/inbox/good.txt")
	require.NoError(t, err)
}

func TestUnchangedDuplicateRootsWriteNothing(t *testing.T) {
	t.Parallel()
	for _, replace := range []bool{false, true} {
		t.Run(fmt.Sprintf("replace=%t", replace), func(t *testing.T) {
			ing := newTestIngester(t)
			ctx := t.Context()
			root := writeTree(t, map[string]string{"a/note.txt": "same", "b/note.txt": "same"})
			a, b := filepath.Join(root, "a", "note.txt"), filepath.Join(root, "b", "note.txt")
			first, err := ing.AddPathsWithOptions(ctx, []string{a, b}, "/", Options{Replace: replace})
			require.NoError(t, err)
			require.Empty(t, first.Failed)
			var before, after bytes.Buffer
			require.NoError(t, ing.Store.ExportMetadata(ctx, &before))
			report, err := ing.AddPathsWithOptions(ctx, []string{b, a}, "/", Options{Replace: replace})
			require.NoError(t, err)
			require.Empty(t, report.Failed)
			require.Empty(t, report.IngestID)
			require.Equal(t, 2, report.Skipped)
			require.NoError(t, ing.Store.ExportMetadata(ctx, &after))
			require.Equal(t, before.Bytes(), after.Bytes())
		})
	}
}

func randomTree(t *testing.T, count, size int) (string, []string) {
	t.Helper()
	files := make(map[string]string, count)
	for i := range count {
		data := make([]byte, size)
		_, err := rand.Read(data)
		require.NoError(t, err)
		files[fmt.Sprintf("video-%d.bin", i)] = string(data)
	}
	src := writeTree(t, files)
	paths := make([]string, 0, count)
	for name := range files {
		paths = append(paths, filepath.Join(src, name))
	}
	return src, paths
}

func TestRerunDoesNotStageHeldContent(t *testing.T) {
	checkRerunDoesNotStageHeldContent(t, newTestIngesterFixture)
	t.Run("secondary", func(t *testing.T) {
		fixture, secondary := secondaryIngester(t)
		src, paths := randomTree(t, 5, 128<<10)
		first, err := fixture.AddPaths(t.Context(), []string{src}, "/inbox")
		require.NoError(t, err)
		require.Equal(t, len(paths), first.Added)
		node, err := fixture.Store.NodeByPath(t.Context(), "/inbox/"+filepath.Base(src))
		require.NoError(t, err)
		moveToSecondary(t, fixture.Ingester, secondary, node.ID)
		blockStaging(t, fixture.staging)
		second, err := fixture.AddPaths(t.Context(), []string{src}, "/inbox")
		require.NoError(t, err)
		require.Empty(t, second.Failed)
		require.Equal(t, len(paths), second.Skipped)
	})
}

// A rerun over files the vault already holds reads and hashes them but
// writes no staging copy, for raw, compressed, packed, and replaced content.
func checkRerunDoesNotStageHeldContent(t *testing.T, open stagingFixtureFactory) {
	t.Helper()
	for _, tc := range []struct {
		name         string
		options      blob.Options
		count, size  int
		compressible bool
		pack         bool
		replace      bool
		collision    bool
		rename       bool
	}{
		{name: "raw", count: 5, size: 8 << 20},
		{name: "compressed", options: blob.ManagedOptions(), count: 1, compressible: true},
		{name: "packed", options: blob.ManagedOptions(), count: 2, size: 256 << 10, pack: true},
		{name: "replace", count: 2, size: 256 << 10, replace: true},
		{name: "collision", count: 1, size: 256 << 10, collision: true},
		{name: "renamed", count: 1, size: 256 << 10, collision: true, rename: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := open(t, tc.options)
			ing := fixture.Ingester
			var src string
			var paths []string
			blockedTemp := ""
			if tc.compressible {
				src = writeTree(t, map[string]string{"video-0.bin": strings.Repeat("compressible line\n", 64<<10)})
				paths = []string{filepath.Join(src, "video-0.bin")}
				// A seekable compressed-content probe would spill into TMPDIR.
				blockedTemp = filepath.Join(t.TempDir(), "blocked")
				require.NoError(t, os.WriteFile(blockedTemp, nil, 0o600))
			} else {
				src, paths = randomTree(t, tc.count, tc.size)
			}
			first, err := ing.AddPaths(t.Context(), []string{src}, "/inbox")
			require.NoError(t, err)
			require.Empty(t, first.Failed)
			require.Equal(t, len(paths), first.Added)
			if tc.collision {
				edited := make([]byte, tc.size)
				_, err := rand.Read(edited)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(paths[0], edited, 0o644))
				added, err := ing.AddPaths(t.Context(), []string{src}, "/inbox")
				require.NoError(t, err)
				require.Equal(t, 1, added.Added)
				if tc.rename {
					parent, err := ing.Store.NodeByPath(t.Context(), "/inbox/"+filepath.Base(src))
					require.NoError(t, err)
					node, err := ing.Store.ChildByName(t.Context(), parent.ID, "video-0 (2).bin")
					require.NoError(t, err)
					_, _, err = ing.Store.Move(t.Context(), node.ID, parent.ID, "renamed.bin", node.Revision)
					require.NoError(t, err)
				}
			}
			if tc.pack {
				packed, err := ing.Blobs.Maintainer().Pack(t.Context(), packstore.PackOptions{})
				require.NoError(t, err)
				require.Equal(t, len(paths), packed.BlobsPacked)
			}

			if blockedTemp != "" {
				t.Setenv("TMPDIR", blockedTemp)
			}
			blockStaging(t, fixture.staging)
			second, err := ing.AddPathsWithOptions(t.Context(), []string{src}, "/inbox", Options{Replace: tc.replace})
			require.NoError(t, err)
			require.Empty(t, second.Failed)
			assert.Equal(t, 0, second.Added)
			assert.Equal(t, len(paths), second.Skipped)
		})
	}
}

func TestRerunImportsSameSizeEditWithRestoredModTime(t *testing.T) {
	checkRerunImportsSameSizeEditWithRestoredModTime(t, newTestIngesterWithOptions)
}

// An edit that keeps the size and modified time still imports its new bytes.
func checkRerunImportsSameSizeEditWithRestoredModTime(t *testing.T, open ingesterFixtureFactory) {
	t.Helper()
	ing := open(t, blob.Options{})
	src := writeTree(t, map[string]string{"report.txt": strings.Repeat("a", 128<<10)})
	path := filepath.Join(src, "report.txt")
	first, err := ing.AddPaths(t.Context(), []string{src}, "/inbox")
	require.NoError(t, err)
	require.Equal(t, 1, first.Added)
	info, err := os.Stat(path)
	require.NoError(t, err)

	edited := strings.Repeat("b", 128<<10)
	require.NoError(t, os.WriteFile(path, []byte(edited), 0o644))
	require.NoError(t, os.Chtimes(path, info.ModTime(), info.ModTime()))
	second, err := ing.AddPaths(t.Context(), []string{src}, "/inbox")
	require.NoError(t, err)
	require.Empty(t, second.Failed)
	assert.Equal(t, 1, second.Added)

	parent, err := ing.Store.NodeByPath(t.Context(), "/inbox/"+filepath.Base(src))
	require.NoError(t, err)
	children, err := ing.Store.Children(t.Context(), parent.ID)
	require.NoError(t, err)
	require.Len(t, children, 2)
	node, err := ing.Store.ChildByName(t.Context(), parent.ID, "report (2).txt")
	require.NoError(t, err)
	reader, err := ing.Blobs.OpenContext(t.Context(), node.BlobHash)
	require.NoError(t, err)
	data, err := io.ReadAll(reader)
	require.NoError(t, err)
	require.NoError(t, reader.Close())
	assert.Equal(t, edited, string(data))
}

func TestRerunRestagesMissingHeldContent(t *testing.T) {
	checkRerunRestagesMissingHeldContent(t, newTestIngesterWithOptions)
}

func checkRerunRestagesMissingHeldContent(t *testing.T, open ingesterFixtureFactory) {
	t.Helper()
	ing := open(t, blob.Options{})
	content := "synthetic missing held content"
	src := writeTree(t, map[string]string{"report.txt": content})
	first, err := ing.AddPaths(t.Context(), []string{src}, "/inbox")
	require.NoError(t, err)
	require.Empty(t, first.Failed)
	node, err := ing.Store.NodeByPath(t.Context(), "/inbox/"+filepath.Base(src)+"/report.txt")
	require.NoError(t, err)
	require.NoError(t, ing.Blobs.Remove(node.BlobHash))
	_, err = ing.Store.HeldPhysical(t.Context(), node.BlobHash)
	require.NoError(t, err)
	second, err := ing.AddPaths(t.Context(), []string{src}, "/inbox")
	require.NoError(t, err)
	require.Empty(t, second.Failed)
	require.Equal(t, 1, second.Skipped)
	reader, err := ing.Blobs.OpenContext(t.Context(), node.BlobHash)
	require.NoError(t, err)
	data, err := io.ReadAll(reader)
	require.NoError(t, err)
	require.NoError(t, reader.Close())
	require.Equal(t, content, string(data))
}

func TestRerunRestoresMissingMD5(t *testing.T) {
	fixture := newTestIngesterFixture(t, blob.Options{})
	ing := fixture.Ingester
	src := writeTree(t, map[string]string{"report.txt": strings.Repeat("content", 10000)})
	first, err := ing.AddPaths(t.Context(), []string{src}, "/inbox")
	require.NoError(t, err)
	require.Equal(t, 1, first.Added)
	node, err := ing.Store.NodeByPath(t.Context(), "/inbox/"+filepath.Base(src)+"/report.txt")
	require.NoError(t, err)
	db, err := (modernc.Driver{}).Open(filepath.Join(fixture.home, "docbank.db"), docsqlite.OpenOptions{Access: docsqlite.ReadWriteExisting})
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `DELETE FROM blob_checksums WHERE blob_sha256 = ?`, node.BlobHash)
	require.NoError(t, err)
	require.NoError(t, db.Close())
	second, err := ing.AddPaths(t.Context(), []string{src}, "/inbox")
	require.NoError(t, err)
	require.Empty(t, second.Failed)
	versions, _, err := ing.Store.ContentVersions(t.Context(), node.ID, 10, 0)
	require.NoError(t, err)
	require.Len(t, versions, 1)
	assert.Equal(t, node.MD5, versions[0].MD5)
	assert.NotEmpty(t, versions[0].MD5)
}
