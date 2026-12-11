package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/internal/daemonconn"
)

func webSessionClient(t *testing.T, token string) (*daemonconn.Connection, string) {
	t.Helper()
	const webOrigin = "http://docbank-0123456789abcdef0123456789abcdef.docbank.localhost:43211"
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/api/daemon/web-session", r.URL.Path)
		assert.Equal(t, "private key", r.Header.Get("X-Api-Key"))
		w.WriteHeader(http.StatusCreated)
		_ = json.MarshalWrite(w, map[string]string{
			"token":         token,
			"upload_secret": "AQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQE",
			"url":           webOrigin + "/",
		})
	}))
	t.Cleanup(ts.Close)
	return daemonconn.New(ts.URL, "private key"), webOrigin
}

func TestRunWebOpensReadOnlySessionWithoutPrintingMasterKey(t *testing.T) {
	c, webOrigin := webSessionClient(t, "read-only-session")
	var opened string
	var out bytes.Buffer
	root := t.TempDir()
	err := runWeb(t.Context(), &out, root, c, webOptions{}, func(_ context.Context, rawURL string) error {
		opened = rawURL
		return nil
	})
	require.NoError(t, err)
	assert.NotContains(t, out.String(), "private")
	assert.Contains(t, out.String(), "opened Docbank web application at "+webOrigin+"/")
	u, err := url.Parse(opened)
	require.NoError(t, err)
	assert.Equal(t, "file", u.Scheme)
	assert.Empty(t, u.Fragment)
	assert.NotContains(t, opened, "private key")
	path := filepath.FromSlash(u.Path)
	if runtime.GOOS == "windows" {
		path = strings.TrimPrefix(path, `\`)
	}
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Contains(t, string(raw), "web_session=read-only-session")
	assert.Contains(t, string(raw), "web_upload_secret=")
	assert.NotContains(t, string(raw), "private key")
}

func TestRunWebNoBrowserExplicitlyPrintsAuthenticatedURL(t *testing.T) {
	c, webOrigin := webSessionClient(t, "read-only-session")
	var out bytes.Buffer
	err := runWeb(t.Context(), &out, t.TempDir(), c, webOptions{noBrowser: true}, func(context.Context, string) error {
		return errors.New("must not open")
	})
	require.NoError(t, err)
	assert.Contains(t, out.String(), webOrigin+"/#")
	assert.Contains(t, out.String(), "#web_session=read-only-session")
	assert.Contains(t, out.String(), "web_upload_secret=")
	assert.NotContains(t, out.String(), "private key")
}

func TestRunWebBrowserFailureSuggestsNoBrowser(t *testing.T) {
	c, _ := webSessionClient(t, "browser-session")
	var out bytes.Buffer
	err := runWeb(t.Context(), &out, t.TempDir(), c, webOptions{}, func(context.Context, string) error {
		return &exec.Error{Name: "browser-opener", Err: exec.ErrNotFound}
	})
	require.ErrorContains(t, err, "opening Docbank web application")
	hinted, ok := errors.AsType[*hintedError](err)
	require.True(t, ok)
	assert.Contains(t, hinted.hint, "docbank web --no-browser")
	assert.Contains(t, hinted.hint, "browser credentials")
}

func TestValidateWebLaunchURLRejectsCredentialsAndRemoteURLs(t *testing.T) {
	for _, rawURL := range []string{
		"https://127.0.0.1:43210/#api_key=private",
		"http://example.com/#api_key=private",
		"http://127.0.0.1:43210/",
		"file:///tmp/launch.html#api_key=private",
		"file:///tmp/launch.html?api_key=private",
	} {
		require.Error(t, validateWebLaunchURL(rawURL), rawURL)
	}
	assert.NoError(t, validateWebLaunchURL("file:///tmp/docbank-web-launch.html"))
}

func TestRunWebRejectsNonLoopbackClientBeforeOpeningOrPrinting(t *testing.T) {
	c := daemonconn.New("http://example.com:43210", "private")
	var out bytes.Buffer
	called := false
	err := runWeb(t.Context(), &out, t.TempDir(), c, webOptions{}, func(context.Context, string) error {
		called = true
		return nil
	})
	require.Error(t, err)
	assert.False(t, called)
	assert.Empty(t, out.String())
}

func TestWebDisabledIgnoresUnrelatedDaemonConfig(t *testing.T) {
	root := t.TempDir()
	t.Setenv("DOCBANK_HOME", root)
	t.Setenv("DOCBANK_API_PORT", "invalid")
	require.NoError(t, os.WriteFile(filepath.Join(root, "config.toml"), []byte(`[web]
enabled=false
`), 0600))
	err := webCmd.RunE(webCmd, nil)
	require.EqualError(t, err, "the web application is disabled by [web] enabled = false")
}

func TestRunWebHostedProviderAndVaultTargets(t *testing.T) {
	const (
		webOrigin = "http://docbank-0123456789abcdef0123456789abcdef.docbank.localhost:43211"
		vaultA    = "11111111-1111-4111-8111-111111111111"
		vaultB    = "22222222-2222-4222-8222-222222222222"
	)

	newServer := func(basePath string, vaults []map[string]string, discoveryStatus int) (*daemonconn.Connection, *int) {
		discoverCalls := new(int)
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "private key", r.Header.Get("X-Api-Key"))
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/providers":
				_ = json.MarshalWrite(w, map[string]any{
					"providers": []map[string]string{
						{
							"name":            "work",
							"origin":          "https://vaults.example.test",
							"browser_origin":  "https://vaults.example.test",
							"config_revision": strings.Repeat("a", 64),
						},
					},
				})
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/providers/work/vaults":
				*discoverCalls++
				if discoveryStatus != 0 && discoveryStatus != http.StatusOK {
					w.WriteHeader(discoveryStatus)
					_ = json.MarshalWrite(w, map[string]any{
						"status": discoveryStatus,
						"code":   "sign_in_required",
						"detail": "Sign in to work",
					})
					return
				}
				_ = json.MarshalWrite(w, map[string]any{
					"provider":        "work",
					"config_revision": strings.Repeat("a", 64),
					"enabled":         true,
					"can_create":      true,
					"vaults":          vaults,
				})
			case r.Method == http.MethodPost && r.URL.Path == "/api/daemon/web-session":
				w.WriteHeader(http.StatusCreated)
				_ = json.MarshalWrite(w, map[string]string{
					"token":         "hosted-session",
					"upload_secret": "AQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQE",
					"url":           webOrigin + basePath + "/",
				})
			default:
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(ts.Close)
		return daemonconn.New(ts.URL, "private key"), discoverCalls
	}

	t.Run("vault without provider fails validation", func(t *testing.T) {
		c, _ := newServer("", nil, http.StatusOK)
		var out bytes.Buffer
		err := runWeb(t.Context(), &out, t.TempDir(), c, webOptions{noBrowser: true, vault: vaultA}, nil)
		require.ErrorContains(t, err, "--vault requires --provider")
	})

	t.Run("unknown or badly formed provider name lists the providers", func(t *testing.T) {
		c, _ := newServer("", nil, http.StatusOK)
		var out bytes.Buffer
		err := runWeb(t.Context(), &out, t.TempDir(), c, webOptions{noBrowser: true, provider: "Work"}, nil)
		require.EqualError(t, err, `no provider named "Work"; providers: "work"`)
	})

	t.Run("unknown vault name lists the vaults in order", func(t *testing.T) {
		c, _ := newServer("", []map[string]string{
			{"id": vaultA, "name": "Studio documents"},
			{"id": vaultB, "name": "Archive"},
		}, http.StatusOK)
		var out bytes.Buffer
		err := runWeb(t.Context(), &out, t.TempDir(), c, webOptions{noBrowser: true, provider: "work", vault: "x"}, nil)
		require.EqualError(t, err, `provider work has no vault "x"; vaults: "Archive" (ID `+vaultB+`), "Studio documents" (ID `+vaultA+`)`)
	})

	t.Run("unknown vault name on a provider without vaults says so", func(t *testing.T) {
		c, _ := newServer("", []map[string]string{}, http.StatusOK)
		var out bytes.Buffer
		err := runWeb(t.Context(), &out, t.TempDir(), c, webOptions{noBrowser: true, provider: "work", vault: "x"}, nil)
		require.EqualError(t, err, `provider work has no vault "x"; vaults: none`)
	})

	t.Run("canonical vault UUID opens hosted route under base_path when discovery fails", func(t *testing.T) {
		c, discoverCalls := newServer("/archive", nil, http.StatusForbidden)
		var out bytes.Buffer
		err := runWeb(t.Context(), &out, t.TempDir(), c, webOptions{
			noBrowser: true,
			provider:  "work",
			vault:     vaultA,
		}, nil)
		require.NoError(t, err)
		assert.Equal(t, 1, *discoverCalls)
		assert.True(t, strings.HasPrefix(strings.TrimSpace(out.String()), webOrigin+"/archive/vaults/work/"+vaultA+"#"))
		assert.Contains(t, out.String(), "web_session=hosted-session")
	})

	t.Run("mistyped canonical vault UUID lists the vaults when discovery works", func(t *testing.T) {
		c, _ := newServer("", []map[string]string{
			{"id": vaultA, "name": "Studio documents"},
		}, http.StatusOK)
		var out bytes.Buffer
		err := runWeb(t.Context(), &out, t.TempDir(), c, webOptions{noBrowser: true, provider: "work", vault: vaultB}, nil)
		require.EqualError(t, err, `provider work has no vault "`+vaultB+`"; vaults: "Studio documents" (ID `+vaultA+`)`)
		assert.Empty(t, out.String())
	})

	t.Run("vault named like a UUID resolves by name", func(t *testing.T) {
		c, _ := newServer("", []map[string]string{
			{"id": vaultA, "name": vaultB},
		}, http.StatusOK)
		var out bytes.Buffer
		err := runWeb(t.Context(), &out, t.TempDir(), c, webOptions{noBrowser: true, provider: "work", vault: vaultB}, nil)
		require.NoError(t, err)
		assert.True(t, strings.HasPrefix(strings.TrimSpace(out.String()), webOrigin+"/vaults/work/"+vaultA+"#"))
	})

	t.Run("vault display name resolves via daemon discovery", func(t *testing.T) {
		c, discoverCalls := newServer("", []map[string]string{
			{"id": vaultA, "name": "Studio documents"},
			{"id": vaultB, "name": "Archive"},
		}, http.StatusOK)
		var out bytes.Buffer
		err := runWeb(t.Context(), &out, t.TempDir(), c, webOptions{
			noBrowser: true,
			provider:  "work",
			vault:     "Studio documents",
		}, nil)
		require.NoError(t, err)
		assert.Equal(t, 1, *discoverCalls)
		assert.True(t, strings.HasPrefix(strings.TrimSpace(out.String()), webOrigin+"/vaults/work/"+vaultA+"#"))
	})

	t.Run("provider alone opens sole discovered vault directly", func(t *testing.T) {
		c, _ := newServer("", []map[string]string{
			{"id": vaultA, "name": "Studio documents"},
		}, http.StatusOK)
		var out bytes.Buffer
		err := runWeb(t.Context(), &out, t.TempDir(), c, webOptions{
			noBrowser: true,
			provider:  "work",
		}, nil)
		require.NoError(t, err)
		assert.True(t, strings.HasPrefix(strings.TrimSpace(out.String()), webOrigin+"/vaults/work/"+vaultA+"#"))
	})

	t.Run("provider alone with multiple vaults opens switcher via hosted_provider fragment", func(t *testing.T) {
		c, _ := newServer("", []map[string]string{
			{"id": vaultA, "name": "Studio documents"},
			{"id": vaultB, "name": "Archive"},
		}, http.StatusOK)
		var out bytes.Buffer
		err := runWeb(t.Context(), &out, t.TempDir(), c, webOptions{
			noBrowser: true,
			provider:  "work",
		}, nil)
		require.NoError(t, err)
		parsed, err := url.Parse(strings.TrimSpace(out.String()))
		require.NoError(t, err)
		assert.Equal(t, "/", parsed.Path)
		frag, err := url.ParseQuery(parsed.Fragment)
		require.NoError(t, err)
		assert.Equal(t, "work", frag.Get("hosted_provider"))
		assert.Equal(t, "hosted-session", frag.Get("web_session"))
	})

	t.Run("provider alone falls back to switcher when discovery needs sign-in", func(t *testing.T) {
		c, _ := newServer("", nil, http.StatusForbidden)
		var out bytes.Buffer
		err := runWeb(t.Context(), &out, t.TempDir(), c, webOptions{
			noBrowser: true,
			provider:  "work",
		}, nil)
		require.NoError(t, err)
		parsed, err := url.Parse(strings.TrimSpace(out.String()))
		require.NoError(t, err)
		assert.Equal(t, "/", parsed.Path)
		frag, err := url.ParseQuery(parsed.Fragment)
		require.NoError(t, err)
		assert.Equal(t, "work", frag.Get("hosted_provider"))
	})
}
