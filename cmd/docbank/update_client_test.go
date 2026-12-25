package main

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	kitdaemon "go.kenn.io/kit/daemon"
	"go.kenn.io/kit/selfupdate"

	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/releasetest"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/version"
)

// fakeReleaseServer serves a 9.9.9 release whose binary starts.
func fakeReleaseServer(t *testing.T) (ts *httptest.Server, checksum string) {
	t.Helper()
	return releasetest.Serve(t, "9.9.9", releasetest.Binary(t, "9.9.9"))
}

func newFakeClient(t *testing.T, ts *httptest.Server, currentVersion string) selfupdate.Client {
	t.Helper()
	c := newUpdateClient(t.TempDir())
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
func withoutDaemon(o updateOptions) updateOptions {
	o.WithLaunchLock = func(_ context.Context, _ string, fn func() error) error { return fn() }
	o.Stop = func(context.Context, string) (record *kitdaemon.RuntimeRecord, err error) { return }
	o.Start = func(context.Context, string, bool) error { return nil }
	return o
}

func TestUpdateInstallsFromFakeRelease(t *testing.T) {
	ts, sum := fakeReleaseServer(t)
	c := newFakeClient(t, ts, "0.0.1")

	dest := filepath.Join(t.TempDir(), "docbank")
	require.NoError(t, os.WriteFile(dest, []byte("old"), 0o755))

	var out strings.Builder
	err := runUpdate(t.Context(), &out, withoutDaemon(updateOptions{
		Yes: true, Client: &c, Root: t.TempDir(), Destination: dest,
	}))
	require.NoError(t, err, out.String())
	got, err := os.ReadFile(dest)
	require.NoError(t, err)
	assert.Contains(t, string(got), "9.9.9")
	assert.Contains(t, out.String(), "9.9.9")
	assert.Contains(t, out.String(), sum, "reported checksum must match the release's SHA256SUMS entry")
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
	ts, _ := fakeReleaseServer(t)
	c := newFakeClient(t, ts, "0.0.1")
	root := t.TempDir()
	dest := filepath.Join(t.TempDir(), "docbank")
	require.NoError(t, os.WriteFile(dest, []byte("old"), 0o755))
	destination := dest
	if installFails {
		destination = filepath.Join(dest, "docbank") // A file cannot be the staging directory.
	}

	var locked bool
	var order []string
	var out strings.Builder
	err := runUpdate(t.Context(), &out, updateOptions{
		Yes: true, Client: &c, Root: root, Destination: destination,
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
				require.Contains(t, string(got), "9.9.9", "restart should happen after install")
			}
			order = append(order, "start")
			if restartFails {
				return fmt.Errorf("move vault aside: %w", store.ErrUnsupportedDevelopmentSchema)
			}
			return nil
		},
	})
	if installFails {
		require.ErrorContains(t, err, "installing")
		assert.Contains(t, out.String(), "install failed; restarted previous daemon")
	} else if restartFails {
		require.ErrorIs(t, err, store.ErrUnsupportedDevelopmentSchema)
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
		options      updateOptions
		binary       string
		wantErr      string
		wantOut      []string
	}{
		{name: "new release cannot start", binary: "not a program", options: updateOptions{Yes: true}, wantErr: "new binary failed to run; kept the installed binary"},
		{name: "check only", options: updateOptions{CheckOnly: true}, wantOut: []string{"9.9.9"}},
		{name: "up to date", release: "1.0.0", current: "1.0.0", options: updateOptions{Yes: true}, wantOut: []string{"already up to date"}},
		{name: "dev build without force", current: "dev", options: updateOptions{Yes: true}, wantOut: []string{"pass --force"}},
		{name: "no confirmation available", wantErr: "confirmation required"},
		{name: "declined", options: updateOptions{Confirm: func(string) (bool, error) { return false, nil }}, wantOut: []string{"aborted"}},
		// A Homebrew-managed binary must not replace itself.
		{name: "package managed", distribution: "homebrew", options: updateOptions{Yes: true, Force: true}, wantErr: "brew upgrade docbank"},
		{name: "package managed check", distribution: "homebrew", options: updateOptions{CheckOnly: true}, wantOut: []string{"9.9.9", "brew upgrade docbank"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.distribution != "" {
				packagedBy(t, tc.distribution)
			}
			release := cmp.Or(tc.release, "9.9.9")
			binary := releasetest.Binary(t, release)
			if tc.binary != "" {
				binary = []byte(tc.binary)
			}
			ts, _ := releasetest.Serve(t, release, binary)
			c := newFakeClient(t, ts, cmp.Or(tc.current, "0.0.1"))
			dest := filepath.Join(t.TempDir(), "docbank")
			require.NoError(t, os.WriteFile(dest, []byte("old"), 0o755))
			options := tc.options
			options.Client, options.Root, options.Destination = &c, t.TempDir(), dest

			var out strings.Builder
			err := runUpdate(t.Context(), &out, withoutDaemon(options))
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
	ts, _ := fakeReleaseServer(t)
	cacheDir := t.TempDir()
	cache := struct {
		CheckedAt time.Time `json:"checked_at"`
		Version   string    `json:"version"`
	}{CheckedAt: time.Now().Add(-time.Minute), Version: "v9.9.9"}
	data, err := json.Marshal(cache)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(cacheDir, "update_check.json"), data, 0o600))

	c := newUpdateClient(cacheDir)
	c.GitHubWebBaseURL = ts.URL
	c.GitHubAPIBaseURL = ts.URL
	c.HTTPClient = ts.Client()
	c.CurrentVersion = "dev"

	dest := filepath.Join(t.TempDir(), "docbank")
	require.NoError(t, os.WriteFile(dest, []byte("old"), 0o755))

	var out strings.Builder
	err = runUpdate(t.Context(), &out, withoutDaemon(updateOptions{
		Yes: true, Force: true, Client: &c, Root: t.TempDir(), Destination: dest,
	}))
	require.NoError(t, err, out.String())
	assert.Contains(t, out.String(), "download:", "refetch must repopulate download metadata before install")
	got, err := os.ReadFile(dest)
	require.NoError(t, err)
	assert.Contains(t, string(got), "9.9.9")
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
	ts, _ := fakeReleaseServer(t)
	c := newFakeClient(t, ts, "0.0.1")

	dest := filepath.Join(t.TempDir(), "docbank")
	require.NoError(t, os.WriteFile(dest, []byte("old"), 0o755))

	var out strings.Builder
	err := runUpdate(t.Context(), &out, updateOptions{
		CheckOnly: true, Client: &c, Root: t.TempDir(), Destination: dest,
	})
	require.NoError(t, err)
	assert.Contains(t, out.String(), "9.9.9")
	assert.NotContains(t, out.String(), "manages this installation")

	out.Reset()
	err = runUpdate(t.Context(), &out, withoutDaemon(updateOptions{
		Yes: true, Client: &c, Root: t.TempDir(), Destination: dest,
	}))
	require.NoError(t, err, out.String())
	got, err := os.ReadFile(dest)
	require.NoError(t, err)
	assert.Contains(t, string(got), "9.9.9")
}
