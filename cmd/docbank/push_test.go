package main

import (
	"bytes"
	"encoding/hex"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kit/safefileio"

	"go.kenn.io/docbank/internal/config"
)

func TestPushCommandValidatesBeforeContactingDaemon(t *testing.T) {
	t.Setenv("DOCBANK_API_KEY", "synthetic-key")
	for _, test := range []struct {
		name string
		args []string
		want string
	}{
		{"unsupported URL", []string{"folder", "--to", "file:///tmp/daemon", "--name", "laptop", "--dest", "/archive"}, "daemon origin"},
		{"credentials in URL", []string{"folder", "--to", "http://secret@127.0.0.1:7777", "--name", "laptop", "--dest", "/archive"}, "daemon origin"},
		{"invalid name", []string{"folder", "--to", "http://127.0.0.1:1", "--name", "Laptop", "--dest", "/archive"}, "lowercase"},
		{"relative destination", []string{"folder", "--to", "http://127.0.0.1:1", "--name", "laptop", "--dest", "archive"}, "absolute virtual path"},
		{"invalid settle", []string{"folder", "--to", "http://127.0.0.1:1", "--name", "laptop", "--dest", "/archive", "--settle-time", "0s"}, "must be positive"},
		{"capture requires watch", []string{"folder", "--to", "http://127.0.0.1:1", "--name", "laptop", "--dest", "/archive", "--capture-on-change"}, "--capture-on-change requires --watch"},
	} {
		t.Run(test.name, func(t *testing.T) {
			cmd := newPushCmd()
			cmd.SilenceErrors, cmd.SilenceUsage = true, true
			cmd.SetOut(&bytes.Buffer{})
			cmd.SetErr(&bytes.Buffer{})
			cmd.SetArgs(test.args)
			err := cmd.Execute()
			require.ErrorContains(t, err, test.want)
		})
	}
}

// writePushKey makes a key file that passes the secret-file rule under any umask.
func writePushKey(t *testing.T, dir, contents string) string {
	t.Helper()
	require.NoError(t, os.Chmod(dir, 0o700))
	path := filepath.Join(dir, "archive.key")
	file, err := safefileio.CreatePrivateFile(path)
	require.NoError(t, err)
	_, err = file.WriteString(contents)
	require.NoError(t, err)
	require.NoError(t, file.Close())
	return path
}

func TestReadPushKeyFile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	path := writePushKey(t, home, "synthetic-file-key\n")
	if runtime.GOOS != "windows" {
		require.NoError(t, os.Chmod(path, 0o644))
		_, err := readPushKey(path)
		require.ErrorContains(t, err, "trusted permissions")
		assert.NotContains(t, err.Error(), home)
		assert.NotContains(t, err.Error(), "synthetic-file-key")
		require.NoError(t, os.Chmod(path, 0o600))
	}
	for _, selector := range []string{path, "~/archive.key"} {
		key, err := readPushKey(selector)
		require.NoError(t, err)
		assert.Equal(t, "synthetic-file-key", key)
	}
	_, err := readPushKey(filepath.Join(home, "missing.key"))
	require.ErrorContains(t, err, "file is missing")
	assert.NotContains(t, err.Error(), home)
}

func TestPushCommandRequiresKey(t *testing.T) {
	t.Setenv("DOCBANK_API_KEY", "")
	cmd := newPushCmd()
	cmd.SetArgs([]string{t.TempDir(), "--to", "http://127.0.0.1:1", "--name", "laptop", "--dest", "/archive"})
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	require.ErrorContains(t, cmd.Execute(), "DOCBANK_API_KEY")
}

func TestPushConnectionRefusesRedirects(t *testing.T) {
	t.Setenv("DOCBANK_API_KEY", "synthetic-key")
	reached := false
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { reached = true; w.WriteHeader(http.StatusOK) }))
	defer target.Close()
	server := httptest.NewServer(keyChallenge("synthetic-key", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	})))
	defer server.Close()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "file.txt"), []byte("synthetic bytes"), 0600))
	cmd := newPushCmd()
	cmd.SetArgs([]string{dir, "--to", server.URL, "--name", "laptop", "--dest", "/archive"})
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	require.Error(t, cmd.Execute())
	assert.False(t, reached)
}

func TestPushCommandKeyFileOverridesEnvironment(t *testing.T) {
	t.Setenv("DOCBANK_API_KEY", "unused-environment-key")
	keyPath := writePushKey(t, t.TempDir(), "synthetic-file-key\n")
	var receivedKey string
	server := httptest.NewServer(keyChallenge("synthetic-file-key", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedKey = r.Header.Get("X-Api-Key")
		w.WriteHeader(http.StatusServiceUnavailable)
	})))
	defer server.Close()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "file.txt"), []byte("synthetic"), 0600))
	cmd := newPushCmd()
	cmd.SetArgs([]string{dir, "--to", server.URL, "--name", "laptop", "--dest", "/archive", "--api-key-file", keyPath})
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	require.Error(t, cmd.Execute())
	assert.Equal(t, "synthetic-file-key", receivedKey)
}

// keyChallenge answers the daemon's API key challenge for key and passes every
// other request to next.
func keyChallenge(key string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != config.DaemonKeyChallengePath {
			next.ServeHTTP(w, r)
			return
		}
		nonce, err := hex.DecodeString(r.URL.Query().Get("nonce"))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.MarshalWrite(w, map[string]string{"proof": config.DaemonKeyProof(key, nonce)})
	})
}

func TestPushCaptureOnChangeRejectsBeforeCredentialLookup(t *testing.T) {
	t.Setenv("DOCBANK_API_KEY", "")
	cmd := newPushCmd()
	cmd.SetArgs([]string{t.TempDir(), "--to", "http://127.0.0.1:1", "--name", "laptop", "--dest", "/archive", "--capture-on-change", "--api-key-file", filepath.Join(t.TempDir(), "missing.key")})
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	require.ErrorContains(t, cmd.Execute(), "--capture-on-change requires --watch")
}
