package updater

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	kitdaemon "go.kenn.io/kit/daemon"
	"go.kenn.io/kit/selfupdate"

	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/version"
)

// buildRelease returns an archive containing a fake docbank binary and its
// sha256, using kit's DefaultAssetName so naming matches production. The
// asset targets the test's own runtime.GOOS/GOARCH: Options exposes no
// CheckOptions override, so Check() always resolves the platform from
// runtime.GOOS/GOARCH, and the fake asset must match whatever machine runs
// the test — including kit's platform conventions of a .zip archive and a
// "docbank.exe" entry on Windows (tar.gz + "docbank" everywhere else).
func runnableReleaseBinary(t *testing.T) []byte {
	t.Helper()
	self, err := os.Executable()
	require.NoError(t, err)
	content, err := os.ReadFile(self)
	require.NoError(t, err)
	return content
}

func buildRelease(t *testing.T, version, binary string) (assetName string, archive []byte, sum string) {
	t.Helper()
	// Install runs the new binary before replacing the installed one.
	content := []byte(binary)
	if binary == "" {
		content = runnableReleaseBinary(t)
	}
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

// fakeReleaseServer serves a single kenn-io/docbank release at the given
// version over the exact URL shapes kit's selfupdate client requests: the
// "latest" redirect, the tag landing page it lands on (fetchLatestReleaseFromWeb
// requires a 200 there), a HEAD+GET download asset, and a SHA256SUMS file.
// It must be TLS: kit's AllowUnsignedChecksums path requires https base URLs.
// An empty binary releases one that runs.
func fakeReleaseServer(t *testing.T, version, binary string) (ts *httptest.Server, checksum string) {
	t.Helper()
	asset, archive, sum := buildRelease(t, version, binary)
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

func newFakeClient(t *testing.T, ts *httptest.Server, currentVersion string) selfupdate.Client {
	t.Helper()
	c := newClient(t.TempDir())
	c.GitHubWebBaseURL = ts.URL
	c.GitHubAPIBaseURL = ts.URL // fallback never used; keep it off the real network
	c.HTTPClient = ts.Client()  // trusts the test server's TLS certificate
	c.CurrentVersion = currentVersion
	return c
}

// withoutDaemon replaces the real daemon-coordination hooks with no-ops for
// tests that exercise the check/download/verify/swap path itself. The real
// hooks are unix-only by design (Windows CI runs these tests), and the
// coordination wiring has its own test with fakes
// (TestUpdateCoordinatesDaemonUnderLaunchLock).
func withoutDaemon(o Options) Options {
	o.WithLaunchLock = func(_ context.Context, _ string, fn func() error) error { return fn() }
	o.Stop = func(context.Context, string) (record *kitdaemon.RuntimeRecord, err error) { return }
	o.Start = func(context.Context, string, bool) error { return nil }
	return o
}

func TestUpdateInstallsFromFakeRelease(t *testing.T) {
	ts, sum := fakeReleaseServer(t, "9.9.9", "")
	c := newFakeClient(t, ts, "0.0.1")

	dest := filepath.Join(t.TempDir(), "docbank")
	require.NoError(t, os.WriteFile(dest, []byte("old"), 0o755))

	var out strings.Builder
	err := Run(t.Context(), &out, withoutDaemon(Options{
		Yes: true, Client: &c, Root: t.TempDir(), Destination: dest,
	}))
	require.NoError(t, err, out.String())
	got, err := os.ReadFile(dest)
	require.NoError(t, err)
	assert.Equal(t, runnableReleaseBinary(t), got)
	assert.Contains(t, out.String(), "9.9.9")
	assert.Contains(t, out.String(), sum, "reported checksum must match the release's SHA256SUMS entry")
}

func TestUpdateThroughALinkReplacesTheProgram(t *testing.T) {
	ts, _ := fakeReleaseServer(t, "9.9.9", "")
	c := newFakeClient(t, ts, "0.0.1")
	dir := t.TempDir()
	program, link := filepath.Join(dir, "program"), filepath.Join(dir, "docbank")
	require.NoError(t, os.WriteFile(program, []byte("old"), 0o755))
	if err := os.Symlink(program, link); err != nil {
		t.Skipf("cannot create a symbolic link: %v", err)
	}

	var out strings.Builder
	require.NoError(t, Run(t.Context(), &out, withoutDaemon(Options{
		Yes: true, Client: &c, Root: t.TempDir(), Destination: link,
	})), out.String())
	got, err := os.ReadFile(program)
	require.NoError(t, err)
	assert.True(t, bytes.Equal(runnableReleaseBinary(t), got), "the linked program must be replaced")
	target, err := os.Readlink(link)
	require.NoError(t, err, "the link must stay a link")
	assert.Equal(t, program, target)
}

func TestUpdateCoordinatesDaemonUnderLaunchLock(t *testing.T) {
	for _, explicit := range []bool{false, true} {
		for _, installFails := range []bool{false, true} {
			t.Run(fmt.Sprintf("explicit=%t/installFails=%t", explicit, installFails), func(t *testing.T) { coordinateDaemonUpdate(t, explicit, installFails, false) })
		}
	}
	t.Run("restart fails on development schema", func(t *testing.T) { coordinateDaemonUpdate(t, false, false, true) })
}

func coordinateDaemonUpdate(t *testing.T, explicit, installFails, restartFails bool) {
	t.Helper()
	release := ""
	if installFails {
		release = "not a program"
	}
	ts, _ := fakeReleaseServer(t, "9.9.9", release)
	c := newFakeClient(t, ts, "0.0.1")
	root := t.TempDir()
	dest := filepath.Join(t.TempDir(), "docbank")
	require.NoError(t, os.WriteFile(dest, []byte("old"), 0o755))

	var locked bool
	var order []string
	var out strings.Builder
	err := Run(t.Context(), &out, Options{
		Yes: true, Client: &c, Root: root, Destination: dest,
		WithLaunchLock: func(_ context.Context, gotRoot string, fn func() error) error {
			require.Equal(t, root, gotRoot)
			order = append(order, "lock")
			locked = true
			err := fn()
			locked = false
			order = append(order, "unlock")
			return err
		},
		Stop: func(_ context.Context, gotRoot string) (*kitdaemon.RuntimeRecord, error) {
			require.True(t, locked, "stop must happen while the launch lock is held")
			require.Equal(t, root, gotRoot)
			order = append(order, "stop")
			return &kitdaemon.RuntimeRecord{Metadata: map[string]string{daemonconn.MetaExplicitStart: strconv.FormatBool(explicit)}}, nil
		},
		Start: func(_ context.Context, gotRoot string, persistent bool) error {
			require.True(t, locked, "restart must happen while the launch lock is held")
			require.Equal(t, root, gotRoot)
			assert.Equal(t, explicit, persistent, "restart keeps the stopped daemon's lifetime")
			if !installFails {
				got, err := os.ReadFile(dest)
				require.NoError(t, err)
				require.Equal(t, runnableReleaseBinary(t), got, "restart should happen after install")
			}
			order = append(order, "start")
			if restartFails {
				return fmt.Errorf("move vault aside: %w", corestore.ErrUnsupportedDevelopmentSchema)
			}
			return nil
		},
	})
	if installFails {
		require.ErrorContains(t, err, "installing")
		assert.Contains(t, out.String(), "install failed; restarted previous daemon")
	} else if restartFails {
		require.ErrorIs(t, err, corestore.ErrUnsupportedDevelopmentSchema)
		assert.NotContains(t, err.Error(), "docbank daemon start")
	} else {
		require.NoError(t, err, out.String())
		assert.Contains(t, out.String(), "daemon restarted")
	}
	assert.Equal(t, []string{"lock", "stop", "start", "unlock"}, order)
}

func TestUpdateLeavesTheInstalledBinary(t *testing.T) {
	for _, tc := range []struct {
		name         string
		release      string
		current      string
		distribution string
		options      Options
		binary       string
		wantErr      string
		wantOut      []string
	}{
		{name: "new release cannot start", binary: "not a program", options: Options{Yes: true}, wantErr: "new binary failed to run; kept the installed binary"},
		{name: "check only", options: Options{CheckOnly: true}, wantOut: []string{"9.9.9"}},
		{name: "up to date", release: "1.0.0", current: "1.0.0", options: Options{Yes: true}, wantOut: []string{"already up to date"}},
		{name: "dev build without force", current: "dev", options: Options{Yes: true}, wantOut: []string{"pass --force"}},
		{name: "no confirmation available", wantErr: "confirmation required"},
		{name: "declined", options: Options{Confirm: func(string) (bool, error) { return false, nil }}, wantOut: []string{"aborted"}},
		// A Homebrew-managed binary must not replace itself.
		{name: "package managed", distribution: "homebrew", options: Options{Yes: true, Force: true}, wantErr: "brew upgrade docbank"},
		{name: "package managed check", distribution: "homebrew", options: Options{CheckOnly: true}, wantOut: []string{"9.9.9", "brew upgrade docbank"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.distribution != "" {
				packagedBy(t, tc.distribution)
			}
			ts, _ := fakeReleaseServer(t, cmp.Or(tc.release, "9.9.9"), tc.binary)
			c := newFakeClient(t, ts, cmp.Or(tc.current, "0.0.1"))
			dest := filepath.Join(t.TempDir(), "docbank")
			require.NoError(t, os.WriteFile(dest, []byte("old"), 0o755))
			options := tc.options
			options.Client, options.Root, options.Destination = &c, t.TempDir(), dest

			var out strings.Builder
			err := Run(t.Context(), &out, withoutDaemon(options))
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
			} else {
				require.NoError(t, err, out.String())
			}
			if tc.binary != "" {
				// The reason text is the OS's own, so match it through the chain.
				var startErr *os.PathError
				require.ErrorAs(t, err, &startErr)
				assert.Contains(t, err.Error(), startErr.Err.Error())
			}
			for _, want := range tc.wantOut {
				assert.Contains(t, out.String(), want)
			}
			got, err := os.ReadFile(dest)
			require.NoError(t, err)
			assert.Equal(t, "old", string(got), "this run must not install")
		})
	}
}

// TestUpdateForcedDevBuildInstall verifies that --force on a dev build
// installs the latest release with complete download metadata even when a
// stale check cache is present: kit's Check bypasses the cache under Force,
// so the primed cache file must not short-circuit the install.
func TestUpdateForcedDevBuildInstall(t *testing.T) {
	ts, _ := fakeReleaseServer(t, "9.9.9", "")
	cacheDir := t.TempDir()
	cache := struct {
		CheckedAt time.Time `json:"checked_at"`
		Version   string    `json:"version"`
	}{CheckedAt: time.Now().Add(-time.Minute), Version: "v9.9.9"}
	data, err := json.Marshal(cache)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(cacheDir, "update_check.json"), data, 0o600))

	c := newClient(cacheDir)
	c.GitHubWebBaseURL = ts.URL
	c.GitHubAPIBaseURL = ts.URL
	c.HTTPClient = ts.Client()
	c.CurrentVersion = "dev"

	dest := filepath.Join(t.TempDir(), "docbank")
	require.NoError(t, os.WriteFile(dest, []byte("old"), 0o755))

	var out strings.Builder
	err = Run(t.Context(), &out, withoutDaemon(Options{
		Yes: true, Force: true, Client: &c, Root: t.TempDir(), Destination: dest,
	}))
	require.NoError(t, err, out.String())
	assert.Contains(t, out.String(), "download:", "refetch must repopulate download metadata before install")
	got, err := os.ReadFile(dest)
	require.NoError(t, err)
	assert.Equal(t, runnableReleaseBinary(t), got)
}

// packagedBy stamps the build as owned by a package manager, as the
// Distribution ldflag does, for the rest of the test.
func packagedBy(t *testing.T, distribution string) {
	t.Helper()
	prev := version.Distribution
	version.Distribution = distribution
	t.Cleanup(func() { version.Distribution = prev })
}

// Official direct downloads are stamped "kenn" and must keep updating
// themselves exactly like an unstamped build.
func TestUpdateOfficialDownloadStillSelfUpdates(t *testing.T) {
	packagedBy(t, "kenn")
	ts, _ := fakeReleaseServer(t, "9.9.9", "")
	c := newFakeClient(t, ts, "0.0.1")

	dest := filepath.Join(t.TempDir(), "docbank")
	require.NoError(t, os.WriteFile(dest, []byte("old"), 0o755))

	var out strings.Builder
	err := Run(t.Context(), &out, Options{
		CheckOnly: true, Client: &c, Root: t.TempDir(), Destination: dest,
	})
	require.NoError(t, err)
	assert.Contains(t, out.String(), "9.9.9")
	assert.NotContains(t, out.String(), "manages this installation")

	out.Reset()
	err = Run(t.Context(), &out, withoutDaemon(Options{
		Yes: true, Client: &c, Root: t.TempDir(), Destination: dest,
	}))
	require.NoError(t, err, out.String())
	got, err := os.ReadFile(dest)
	require.NoError(t, err)
	assert.Equal(t, runnableReleaseBinary(t), got)
}
