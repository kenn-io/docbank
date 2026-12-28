package scripts

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"golang.org/x/mod/modfile"
)

type installerFixture struct {
	mu        sync.RWMutex
	archive   []byte
	checksums string
}

func (f *installerFixture) serveHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	switch path.Base(r.URL.Path) {
	case "SHA256SUMS":
		_, _ = fmt.Fprint(w, f.checksums)
	default:
		if strings.HasSuffix(r.URL.Path, ".tar.gz") || strings.HasSuffix(r.URL.Path, ".zip") {
			_, _ = w.Write(f.archive)
			return
		}
		http.NotFound(w, r)
	}
}

func (f *installerFixture) set(archive []byte, checksums string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.archive = archive
	f.checksums = checksums
}

func TestInstallerVerifiesBeforeReplacingBinary(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" && runtime.GOOS != "windows" {
		t.Skip("no installer for this platform")
	}
	if runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64" {
		t.Skip("no installer for this architecture")
	}

	const version = "9.9.9"
	extension := ".tar.gz"
	binaryName := "docbank"
	newBinary := []byte("#!/bin/sh\nexit 0\n")
	if runtime.GOOS == "windows" {
		extension = ".zip"
		binaryName += ".exe"
		// The Go test executable accepts --help.
		exe, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		newBinary, err = os.ReadFile(exe)
		if err != nil {
			t.Fatal(err)
		}
	}
	archiveName := fmt.Sprintf("docbank_%s_%s_%s%s", version, runtime.GOOS, runtime.GOARCH, extension)
	installDir := t.TempDir()
	destination := filepath.Join(installDir, binaryName)

	fixture := &installerFixture{}
	server := httptest.NewServer(http.HandlerFunc(fixture.serveHTTP))
	t.Cleanup(server.Close)

	for _, layout := range []struct {
		name           string
		includeNotices bool
	}{
		{name: "legacy binary only"},
		{name: "current license and notice", includeNotices: true},
	} {
		t.Run(layout.name, func(t *testing.T) {
			archive := installerArchive(t, binaryName, newBinary, layout.includeNotices, false)
			hash := fmt.Sprintf("%x", sha256.Sum256(archive))
			fixture.set(archive, fmt.Sprintf("%s  %s\n", hash, archiveName))
			if runtime.GOOS == "windows" && layout.includeNotices {
				manual := filepath.Join(installDir, ".docbank-install-manual.old")
				if err := os.WriteFile(manual, []byte("manual backup"), 0o600); err != nil {
					t.Fatal(err)
				}
				// Keep a real executable mapped until the installer returns.
				shell, err := os.ReadFile(os.Getenv("ComSpec"))
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(destination, shell, 0o755); err != nil {
					t.Fatal(err)
				}
				cmd := exec.CommandContext(t.Context(), destination, "/d", "/q")
				stdin, err := cmd.StdinPipe()
				if err != nil {
					t.Fatal(err)
				}
				if err := cmd.Start(); err != nil {
					t.Fatal(err)
				}
				defer func() {
					_, writeErr := fmt.Fprintln(stdin, "exit 0")
					_ = stdin.Close()
					if err := cmd.Wait(); err != nil || writeErr != nil {
						t.Fatalf("running binary did not survive upgrade: write: %v, wait: %v", writeErr, err)
					}
					assertContent(t, manual, "manual backup")
				}()
			} else {
				writeExisting(t, destination)
			}
			output, err := runInstaller(t, server.URL, installDir)
			if err != nil {
				t.Fatalf("installing verified fixture: %v\n%s", err, output)
			}
			if runtime.GOOS == "windows" && !strings.Contains(output, "Checksum verified") {
				t.Fatalf("installer did not report checksum verification:\n%s", output)
			}
			assertContent(t, destination, string(newBinary))
		})
	}

	goodArchive := installerArchive(t, binaryName, newBinary, true, false)
	goodHash := fmt.Sprintf("%x", sha256.Sum256(goodArchive))

	fixture.set(goodArchive, fmt.Sprintf("%s  %s\n", goodHash, archiveName))
	t.Run("directory at destination", func(t *testing.T) {
		dir := t.TempDir()
		dest := filepath.Join(dir, binaryName)
		if err := os.Mkdir(dest, 0o755); err != nil {
			t.Fatal(err)
		}
		output, err := runInstaller(t, server.URL, dir)
		if err == nil || !strings.Contains(output, "is a directory") {
			t.Fatalf("expected a directory error, got %v:\n%s", err, output)
		}
		if files, err := os.ReadDir(dest); err != nil || len(files) != 0 {
			t.Fatalf("destination changed: %v, %v", files, err)
		}
	})
	if runtime.GOOS != "windows" {
		t.Run("new bash terminal", func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("SHELL", "/bin/bash")
			script, err := filepath.Abs("install.sh")
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(script, filepath.Join(home, "install.sh")); err != nil {
				t.Fatal(err)
			}
			t.Chdir(home)
			const dir = "Local Apps/bin"
			output, err := runInstaller(t, server.URL, dir, "DOCBANK_NO_MODIFY_PATH=0")
			if err != nil {
				t.Fatalf("install: %v\n%s", err, output)
			}
			_, instructions, ok := strings.Cut(output, "To use docbank in this terminal, run:\n")
			if !ok {
				t.Fatalf("missing PATH instructions:\n%s", output)
			}
			line, _, _ := strings.Cut(instructions, "\n")
			for _, setup := range []string{"source ~/.bashrc", line} {
				cmd := exec.CommandContext(t.Context(), "bash", "-c", "PATH=/usr/bin:/bin\n"+setup+"\ncommand -v docbank")
				cmd.Dir = t.TempDir()
				if got, err := cmd.CombinedOutput(); err != nil || strings.TrimSpace(string(got)) != filepath.Join(home, dir, binaryName) {
					t.Fatalf("lookup after %q: %v: %s\n%s", setup, err, got, output)
				}
			}
		})
	}

	tests := []struct {
		name      string
		archive   []byte
		checksums string
		wantError string
	}{
		{
			name:      "download cannot run",
			archive:   installerArchive(t, binaryName, []byte("#!/bin/sh\nexit 1\n"), true, false),
			wantError: "cannot run",
		},
		{
			name:      "checksum mismatch",
			archive:   goodArchive,
			checksums: fmt.Sprintf("%064d  %s\n", 0, archiveName),
			wantError: "checksum mismatch",
		},
		{
			name:      "duplicate checksum",
			archive:   goodArchive,
			checksums: fmt.Sprintf("%s  %s\n%s  %s\n", goodHash, archiveName, goodHash, archiveName),
			wantError: "one entry",
		},
		{
			name:      "unexpected archive entry",
			archive:   installerArchive(t, binaryName, newBinary, true, true),
			wantError: "only",
		},
	}
	for i := range tests {
		t.Run(tests[i].name, func(t *testing.T) {
			test := tests[i]
			if test.checksums == "" {
				hash := fmt.Sprintf("%x", sha256.Sum256(test.archive))
				test.checksums = fmt.Sprintf("%s  %s\n", hash, archiveName)
			}
			fixture.set(test.archive, test.checksums)
			writeExisting(t, destination)
			output, err := runInstaller(t, server.URL, installDir)
			if err == nil {
				t.Fatalf("installer accepted invalid release:\n%s", output)
			}
			if !strings.Contains(strings.ToLower(output), strings.ToLower(test.wantError)) {
				t.Fatalf("error does not explain %q:\n%s", test.wantError, output)
			}
			assertContent(t, destination, "old docbank\n")
		})
	}
}

func TestReleaseNoticesIdentifyDistributedDependencies(t *testing.T) {
	notice, err := os.ReadFile("../NOTICE")
	if err != nil {
		t.Fatal(err)
	}
	// Git may check this text file out with CRLF on Windows.
	notice = bytes.ReplaceAll(notice, []byte("\r\n"), []byte("\n"))
	// Versions come from the build and the qualified-asset record, so a
	// dependency update fails here until NOTICE names what ships.
	goMod, err := os.ReadFile("../go.mod")
	if err != nil {
		t.Fatal(err)
	}
	module, err := modfile.ParseLax("go.mod", goMod, nil)
	if err != nil {
		t.Fatal(err)
	}
	required := make(map[string]string, len(module.Require))
	for _, requirement := range module.Require {
		required[requirement.Mod.Path] = requirement.Mod.Version
	}
	record, err := os.ReadFile("../internal/pdfproduction/dependencies.json")
	if err != nil {
		t.Fatal(err)
	}
	var assets struct {
		WASM struct {
			PDFiumVersion string `json:"pdfium_version"`
		} `json:"wasm"`
	}
	if err := json.Unmarshal(record, &assets); err != nil {
		t.Fatal(err)
	}
	goPDFium := required["github.com/klippa-app/go-pdfium"]
	wazero := required["github.com/tetratelabs/wazero"]
	if goPDFium == "" || wazero == "" || assets.WASM.PDFiumVersion == "" {
		t.Fatalf("go.mod or dependencies.json lacks a distributed dependency: go-pdfium=%q wazero=%q pdfium=%q",
			goPDFium, wazero, assets.WASM.PDFiumVersion)
	}
	ordered := [][]byte{
		[]byte("go-pdfium " + goPDFium + "\n\nMIT License\n\nCopyright (c) 2022 Klippa App BV"),
		[]byte("wazero " + wazero + "\n\nwazero\nCopyright 2020-2023 wazero authors"),
		[]byte("The complete Apache License 2.0 terms for wazero are provided in the bundled root LICENSE."),
		[]byte("PDFium " + assets.WASM.PDFiumVersion + " and third-party notices"),
	}
	position := 0
	for _, fragment := range ordered {
		index := bytes.Index(notice[position:], fragment)
		if index < 0 {
			t.Fatalf("NOTICE does not identify distributed dependency with %q", fragment)
		}
		position += index + len(fragment)
	}
}

func runInstaller(t *testing.T, baseURL, installDir string, env ...string) (string, error) {
	t.Helper()
	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.CommandContext(t.Context(), "powershell.exe", "-NoProfile", "-ExecutionPolicy", "Bypass", "-File", "install.ps1")
	} else {
		cmd = exec.CommandContext(t.Context(), "sh", "install.sh")
	}
	cmd.Env = append(os.Environ(),
		"DOCBANK_VERSION=v9.9.9",
		"DOCBANK_RELEASE_BASE_URL="+baseURL,
		"DOCBANK_INSTALL_DIR="+installDir,
		"DOCBANK_NO_MODIFY_PATH=1",
	)
	cmd.Env = append(cmd.Env, env...)
	output, err := cmd.CombinedOutput()
	return string(output), err
}

func writeExisting(t *testing.T, destination string) {
	t.Helper()
	if err := os.WriteFile(destination, []byte("old docbank\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

func assertContent(t *testing.T, destination, want string) {
	t.Helper()
	got, err := os.ReadFile(destination)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Fatalf("unexpected content in %s", destination)
	}
}

func installerArchive(t *testing.T, binaryName string, content []byte, includeNotices, extra bool) []byte {
	t.Helper()
	var buf bytes.Buffer
	if runtime.GOOS == "windows" {
		zw := zip.NewWriter(&buf)
		writeZipEntry(t, zw, binaryName, content)
		if includeNotices {
			writeZipEntry(t, zw, "LICENSE", []byte("synthetic license\n"))
			writeZipEntry(t, zw, "NOTICE", []byte("synthetic dependency notice\n"))
		}
		if extra {
			writeZipEntry(t, zw, "unexpected.txt", []byte("unexpected\n"))
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}

	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)
	writeTarEntry(t, tw, binaryName, content)
	if includeNotices {
		writeTarEntry(t, tw, "LICENSE", []byte("synthetic license\n"))
		writeTarEntry(t, tw, "NOTICE", []byte("synthetic dependency notice\n"))
	}
	if extra {
		writeTarEntry(t, tw, "unexpected.txt", []byte("unexpected\n"))
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func writeZipEntry(t *testing.T, zw *zip.Writer, name string, content []byte) {
	t.Helper()
	w, err := zw.Create(name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(content); err != nil {
		t.Fatal(err)
	}
}

func writeTarEntry(t *testing.T, tw *tar.Writer, name string, content []byte) {
	t.Helper()
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(content))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(content); err != nil {
		t.Fatal(err)
	}
}
