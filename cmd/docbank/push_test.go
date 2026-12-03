package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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
	keyPath := filepath.Join(t.TempDir(), "archive.key")
	require.NoError(t, os.WriteFile(keyPath, []byte("synthetic-file-key\n"), 0600))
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

type pushTestWriter struct {
	bytes.Buffer

	onWrite func(string)
}

func (w *pushTestWriter) Write(p []byte) (int, error) {
	n, err := w.Buffer.Write(p)
	if err != nil {
		return n, fmt.Errorf("writing test output: %w", err)
	}
	if w.onWrite != nil {
		w.onWrite(string(p))
	}
	return n, nil
}

func TestPushWatchCommandReportsOutageAndWaiting(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f := newFixture(t)
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "a.txt"), []byte("first"), 0600))
		f.unavailable.Store(1)
		opts := options(dir)
		opts.Watch = true
		opts.Folder.SettleTime = config.Duration(100 * time.Millisecond)
		opts.Folder.ScanInterval = config.Duration(20 * time.Millisecond)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		cmd := newPushCmd()
		cmd.SetContext(ctx)
		out, stderr := &pushTestWriter{}, &bytes.Buffer{}
		out.onWrite = func(s string) {
			if strings.HasPrefix(s, "added \"a.txt\"") {
				hook := func() { cancel() }
				f.onUpload.Store(&hook)
				if err := os.WriteFile(filepath.Join(dir, "b.txt"), []byte("second"), 0600); err != nil {
					t.Error(err)
					cancel()
				}
			}
		}
		cmd.SetOut(out)
		cmd.SetErr(stderr)
		err := runPushWithContext(ctx, cmd, f.connection, opts)
		require.ErrorIs(t, err, context.Canceled)
		assert.Contains(t, stderr.String(), "push temporarily unavailable:")
		assert.Contains(t, stderr.String(), "503")
		assert.Equal(t, 1, strings.Count(stderr.String(), "push recovered\n"))
		assert.Contains(t, out.String(), "added 1, updated 0, unchanged 0, failed 0, waiting 1\n")
	})
}
