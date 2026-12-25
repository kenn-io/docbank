// Package releasetest fakes a published docbank release for self-update tests.
package releasetest

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/selfupdate"
)

// runnableProgram builds, once per test process, a program that exits at once.
var runnableProgram = sync.OnceValues(func() ([]byte, error) {
	dir, err := os.MkdirTemp("", "docbank-fake-release-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	source, binary := filepath.Join(dir, "main.go"), filepath.Join(dir, "main.exe")
	if err := os.WriteFile(source, []byte("package main\n\nfunc main() {}\n"), 0o600); err != nil {
		return nil, err
	}
	build := exec.CommandContext(context.Background(), "go", "build", "-o", "main.exe", "main.go")
	build.Dir = dir
	if out, err := build.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("%w: %s", err, out)
	}
	return os.ReadFile(binary)
})

// Binary returns a new release's program. Install runs it before the swap,
// so it must start on the test machine. Windows cannot run a script, so there
// the version is appended to a compiled program.
func Binary(t *testing.T, version string) []byte {
	t.Helper()
	if runtime.GOOS != "windows" {
		return []byte("#!/bin/sh\necho docbank " + version + "\n")
	}
	program, err := runnableProgram()
	require.NoError(t, err)
	return append(slices.Clip(program), "docbank "+version...)
}

// buildRelease returns an archive containing content as the docbank binary and its
// sha256, using kit's DefaultAssetName so naming matches production. The
// asset targets the test's own runtime.GOOS/GOARCH: Options exposes no
// CheckOptions override, so Check() always resolves the platform from
// runtime.GOOS/GOARCH, and the fake asset must match whatever machine runs
// the test — including kit's platform conventions of a .zip archive and a
// "docbank.exe" entry on Windows (tar.gz + "docbank" everywhere else).
func buildRelease(t *testing.T, version string, content []byte) (assetName string, archive []byte, sum string) {
	t.Helper()
	var buf bytes.Buffer
	ext := ".tar.gz"
	if runtime.GOOS == "windows" {
		ext = ".zip"
		zw := zip.NewWriter(&buf)
		f, err := zw.Create("docbank.exe")
		require.NoError(t, err)
		_, err = f.Write(content)
		require.NoError(t, err)
		require.NoError(t, zw.Close())
	} else {
		gz := gzip.NewWriter(&buf)
		tw := tar.NewWriter(gz)
		require.NoError(t, tw.WriteHeader(&tar.Header{Name: "docbank", Mode: 0o755, Size: int64(len(content))}))
		_, err := tw.Write(content)
		require.NoError(t, err)
		require.NoError(t, tw.Close())
		require.NoError(t, gz.Close())
	}
	name := selfupdate.DefaultAssetName(selfupdate.AssetRequest{
		BinaryName: "docbank", Version: version, GOOS: runtime.GOOS, GOARCH: runtime.GOARCH, Extension: ext,
	})
	h := sha256.Sum256(buf.Bytes())
	return name, buf.Bytes(), hex.EncodeToString(h[:])
}

// Serve serves a single kenn-io/docbank release at version, with content as its
// binary, over the exact URL shapes kit's selfupdate client requests: the
// "latest" redirect, the tag landing page it lands on (fetchLatestReleaseFromWeb
// requires a 200 there), a HEAD+GET download asset, and a SHA256SUMS file.
// It must be TLS: kit's AllowUnsignedChecksums path requires https base URLs.
func Serve(t *testing.T, version string, content []byte) (ts *httptest.Server, checksum string) {
	t.Helper()
	asset, archive, sum := buildRelease(t, version, content)
	tag := "v" + version
	mux := http.NewServeMux()
	mux.HandleFunc("/kenn-io/docbank/releases/latest", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/kenn-io/docbank/releases/tag/"+tag, http.StatusFound)
	})
	mux.HandleFunc("/kenn-io/docbank/releases/tag/"+tag, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/kenn-io/docbank/releases/download/"+tag+"/"+asset, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(archive)))
		if r.Method == http.MethodHead {
			return
		}
		_, _ = w.Write(archive)
	})
	mux.HandleFunc("/kenn-io/docbank/releases/download/"+tag+"/SHA256SUMS",
		func(w http.ResponseWriter, _ *http.Request) {
			_, _ = fmt.Fprintf(w, "%s  %s\n", sum, asset)
		})
	ts = httptest.NewTLSServer(mux)
	t.Cleanup(ts.Close)
	return ts, sum
}
