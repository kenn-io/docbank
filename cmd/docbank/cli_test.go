package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/backup"
	"go.kenn.io/kit/packstore"

	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/apiclient"
	"go.kenn.io/docbank/internal/backupapp"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/daemonserver"
	"go.kenn.io/docbank/internal/daemonservertest"
	kitdaemon "go.kenn.io/kit/daemon"
)

func TestSearchReportsInitialVaultFailure(t *testing.T) {
	for _, code := range []string{"vault_upgrade_failed", "vault_startup_failed"} {
		t.Run(code, func(t *testing.T) {
			var status daemonserver.DaemonStartupStatus
			status.Fail(code, errors.New("cutover failed"))
			setupFakeDaemonWithVaultHandler(t, func(w http.ResponseWriter, r *http.Request) {
				_, problemCode, detail := status.State()
				w.Header().Set("Content-Type", "application/problem+json")
				w.WriteHeader(http.StatusServiceUnavailable)
				assert.NoError(t, json.MarshalWrite(w, api.NewError(http.StatusServiceUnavailable, problemCode, detail)))
			})
			_, err := runCLI(t, "search", "receipt")
			require.ErrorContains(t, err, "upgrade did not finish; check the daemon logs for the cause: cutover failed")
		})
	}
}

func TestSearchReportsVaultUpgradeFailure(t *testing.T) {
	var probes atomic.Int32
	setupFakeDaemonWithVaultHandler(t, func(w http.ResponseWriter, r *http.Request) {
		// Close the probe connection so idle socket reads do not stall fake time.
		w.Header().Set("Connection", "close")
		assert.Equal(t, "/api/v1/vault", r.URL.Path)
		problem := api.NewError(http.StatusServiceUnavailable, "vault_upgrade_failed", "cutover failed")
		if probes.Add(1) == 1 {
			problem = api.NewError(http.StatusServiceUnavailable, api.ProblemVaultUpgrading, "upgrading")
		}
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(problem.Status)
		assert.NoError(t, json.MarshalWrite(w, problem))
	})

	synctest.Test(t, func(t *testing.T) {
		_, err := runCLI(t, "search", "receipt")
		require.ErrorContains(t, err, "upgrade did not finish; check the daemon logs")
	})
}

func setupFakeDaemon(t *testing.T, handler http.HandlerFunc) {
	t.Helper()
	setupFakeDaemonWithVaultHandler(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/api/v1/vault" {
			w.Header().Set("Content-Type", "application/json")
			assert.NoError(t, json.MarshalWrite(w, api.VaultIdentity{VaultID: inspectionTestVaultID}))
			return
		}
		handler(w, r)
	})
}

func setupFakeDaemonWithVaultHandler(t *testing.T, handler http.HandlerFunc) {
	t.Helper()
	vault := t.TempDir()
	t.Setenv("DOCBANK_HOME", vault)
	const token = "synthetic-proof-token"
	record := daemonconn.NewRecord("", "synthetic-key", token, "")
	server := httptest.NewServer(fakeDaemonHandler(t, &record, token, handler))
	t.Cleanup(server.Close)
	_, err := daemonconn.RuntimeStore(vault).Write(daemonconn.NewRecord(strings.TrimPrefix(server.URL, "http://"), "synthetic-key", token, ""))
	require.NoError(t, err)
}

func fakeDaemonHandler(t *testing.T, record *kitdaemon.RuntimeRecord, token string, handler http.HandlerFunc) http.HandlerFunc {
	t.Helper()
	return func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET " + kitdaemon.DefaultPingPath:
			assert.NoError(t, json.MarshalWrite(w, kitdaemon.PingInfo{OK: true, Service: record.Service, Version: record.Version, PID: record.PID}))
		case "GET " + config.DaemonChallengePath:
			nonce, err := hex.DecodeString(r.URL.Query().Get("nonce"))
			assert.NoError(t, err)
			assert.NoError(t, json.MarshalWrite(w, map[string]string{"proof": config.DaemonAuthProof(token, nonce)}))
		default:
			handler(w, r)
		}
	}
}

// withoutTimeLimit replaces a production time limit with a plain cancellable context until the
// test ends. A test that counts the requests a daemon received must wait for each request to
// finish, however slow the machine is.
func withoutTimeLimit(t *testing.T, limit *func(context.Context) (context.Context, context.CancelFunc)) {
	t.Helper()
	production := *limit
	*limit = context.WithCancel
	t.Cleanup(func() { *limit = production })
}

// runCLI executes the root command against a test vault (caller must have
// set DOCBANK_HOME via t.Setenv) and returns captured stdout and stderr.
//
// It must not pass t.Context(): cobra caches the first context on each
// subcommand (Command.ctx is only assigned when nil), so a later test would
// execute against an earlier test's canceled context.
func runCLI(t *testing.T, args ...string) (string, error) {
	t.Helper()
	resetFlags(rootCmd)
	var out bytes.Buffer
	rootCmd.SetOut(&out)
	rootCmd.SetErr(&out)
	rootCmd.SetArgs(args)
	err := rootCmd.ExecuteContext(context.Background())
	rootCmd.SetArgs(nil)
	return out.String(), err
}

// resetFlags restores every command's flags to their defaults. Package-level
// flag vars persist across in-process Execute calls, and a parse or argument
// validation failure exits before any command code could reset them, so the
// wrapper is the only reliable place.
func resetFlags(c *cobra.Command) {
	c.Flags().VisitAll(func(f *pflag.Flag) {
		if f.Changed {
			if values, ok := f.Value.(pflag.SliceValue); ok && f.DefValue == "[]" {
				_ = values.Replace(nil)
			} else {
				_ = f.Value.Set(f.DefValue)
			}
			f.Changed = false
		}
	})
	for _, sub := range c.Commands() {
		resetFlags(sub)
	}
}

func setupVaultHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	dir := t.TempDir()
	t.Setenv("DOCBANK_HOME", dir)
	startTestDaemon(t, dir)
	return dir
}

// startTestDaemon runs runServe in-process against dir and tears it down
// with the test. CLI commands discover it through the runtime record like
// production; no test-only transport exists.
func startTestDaemon(t *testing.T, dir string) {
	t.Helper()
	daemonservertest.Start(t)
	_, _, ok, err := daemonconn.Find(t.Context(), dir)
	require.NoError(t, err)
	require.True(t, ok, "CLI discovery must find the ready test daemon")
}

func writeSourceFile(t *testing.T, name, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	require.NoError(t, os.WriteFile(p, []byte(content), 0o644))
	return p
}

func TestVersionReportsInstalledProgram(t *testing.T) {
	out, err := runCLI(t, "version")
	require.NoError(t, err)
	assert.Equal(t, "docbank version dev (unknown)\n", out)

	_, err = runCLI(t, "--version")
	require.ErrorContains(t, err, "unknown flag: --version")

	_, err = runCLI(t, "version", "94ddbb2a-bf69-43d7-9236-c2ab9d27a79a")
	require.ErrorContains(t, err, "unknown command")

	_, err = runCLI(t, "versions", "/old-implicit-list")
	require.ErrorContains(t, err, "unknown command")
}

func TestAddLsTreeCat(t *testing.T) {
	_ = setupVaultHome(t)
	src := writeSourceFile(t, "notes.txt", "hello vault")

	out, err := runCLI(t, "add", src, "--dest", "/inbox")
	require.NoError(t, err)
	assert.Contains(t, out, "added: 1")

	out, err = runCLI(t, "ls", "/inbox")
	require.NoError(t, err)
	assert.Contains(t, out, "notes.txt")
	assert.Regexp(t, `\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}Z`, out)
	assert.NotRegexp(t, `T\d{2}:\d{2}:\d{2}\.\d+Z`, out)
	c, err := daemonconn.Ensure(context.Background())
	require.NoError(t, err)
	inbox, err := c.API().ResolvePath(context.Background(), &apiclient.ResolvePathRequestOptions{Query: &apiclient.ResolvePathQuery{Path: "/inbox"}})

	require.NoError(t, err)
	note, err := c.API().ResolvePath(context.Background(), &apiclient.ResolvePathRequestOptions{Query: &apiclient.ResolvePathQuery{Path: "/inbox/notes.txt"}})

	require.NoError(t, err)
	out, err = runCLI(t, "ls", "/inbox", "--json")
	require.NoError(t, err)
	var listing directoryListing
	require.NoError(t, json.Unmarshal([]byte(out), &listing))
	require.Len(t, listing.Items, 1)
	assert.Equal(t, note.ModifiedAt, listing.Items[0].ModifiedAt)
	out, err = runCLI(t, "ls", formatNodeSelector(inbox.ID))
	require.NoError(t, err)
	assert.Contains(t, out, formatNodeSelector(note.ID))

	out, err = runCLI(t, "tree", formatNodeSelector(1))
	require.NoError(t, err)
	assert.Contains(t, out, "inbox")
	assert.Contains(t, out, "notes.txt")
	assert.Contains(t, out, "["+formatNodeSelector(note.ID)+"]")

	out, err = runCLI(t, "cat", formatNodeSelector(note.ID))
	require.NoError(t, err)
	assert.Equal(t, "hello vault", out)

	out, err = runCLI(t, "versions", "list", "/inbox/notes.txt")
	require.NoError(t, err)
	assert.Contains(t, out, "content_create")
	versionID := regexp.MustCompile(`[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}`).
		FindString(out)
	require.NotEmpty(t, versionID)

	out, err = runCLI(t, "versions", "show", versionID, "--json")
	require.NoError(t, err)
	var version api.ContentVersion
	require.NoError(t, json.Unmarshal([]byte(out), &version))
	assert.Equal(t, versionID, version.ID)
	assert.Equal(t, "content_create", version.TransitionKind)

	out, err = runCLI(t, "versions", "cat", versionID)
	require.NoError(t, err)
	assert.Equal(t, "hello vault", out)
}

func TestAddReplaceVersionsExactDestination(t *testing.T) {
	_ = setupVaultHome(t)
	src := writeSourceFile(t, "notes.txt", "first draft")
	_, err := runCLI(t, "add", src, "--dest", "/inbox")
	require.NoError(t, err)
	c, err := daemonconn.Ensure(t.Context())
	require.NoError(t, err)
	before, err := c.API().ResolvePath(t.Context(), &apiclient.ResolvePathRequestOptions{Query: &apiclient.ResolvePathQuery{Path: "/inbox/notes.txt"}})

	require.NoError(t, err)
	require.NoError(t, os.WriteFile(src, []byte("second draft"), 0o644))

	_, err = runCLI(t, "add", src, "--dest", "/inbox", "--replace")
	require.NoError(t, err)
	after, err := c.API().ResolvePath(t.Context(), &apiclient.ResolvePathRequestOptions{Query: &apiclient.ResolvePathQuery{Path: "/inbox/notes.txt"}})

	require.NoError(t, err)
	assert.Equal(t, before.ID, after.ID)
	assert.Equal(t, before.Revision+2, after.Revision)
	_, err = c.API().ResolvePath(t.Context(), &apiclient.ResolvePathRequestOptions{Query: &apiclient.ResolvePathQuery{Path: "/inbox/notes (2).txt"}})

	assert.ErrorIs(t, err, corestore.ErrNotFound)
}

func TestAddReplaceRejectsPreflightBeforeEnsure(t *testing.T) {
	src := writeSourceFile(t, "notes.txt", "synthetic")
	_, err := runCLI(t, "add", src, "--preflight", "--replace")
	require.ErrorContains(t, err, "--replace cannot be used with --preflight")
}

func TestTreeBoundsAndReportsOmissions(t *testing.T) {
	_ = setupVaultHome(t)
	c, err := daemonconn.Ensure(context.Background())
	require.NoError(t, err)
	root, err := c.API().ResolvePath(context.Background(), &apiclient.ResolvePathRequestOptions{Query: &apiclient.ResolvePathQuery{Path: "/"}})

	require.NoError(t, err)

	parent := root
	for _, name := range []string{"one", "two", "three", "four", "five"} {
		parent, err = c.API().CreateNode(context.Background(), &apiclient.CreateNodeRequestOptions{Body: &apiclient.CreateNodeBody{ParentID: parent.ID, Name: name, Kind: "dir"}})

		require.NoError(t, err)
	}

	out, err := runCLI(t, "tree", "/", "--json")
	require.NoError(t, err)
	var listing treeListing
	require.NoError(t, json.Unmarshal([]byte(out), &listing))
	require.Len(t, listing.Items, defaultTreeDepth)
	assert.True(t, listing.Truncated)
	assert.Equal(t, []treeOmission{{
		Path: "/one/two/three/four", Reason: "depth_limit", DirectChildren: 1,
	}}, listing.Omissions)

	out, err = runCLI(t, "tree", "/", "--json", "--depth", "2")
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal([]byte(out), &listing))
	require.Len(t, listing.Items, 2)
	assert.Equal(t, "/one/two", listing.Items[1].Path)
	assert.Equal(t, []treeOmission{{
		Path: "/one/two", Reason: "depth_limit", DirectChildren: 1,
	}}, listing.Omissions)

	out, err = runCLI(t, "tree", "/", "--json", "--max-entries", "2")
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal([]byte(out), &listing))
	require.Len(t, listing.Items, 2)
	assert.Equal(t, []treeOmission{{
		Path: "/one/two", Reason: "entry_limit", DirectChildren: 1,
	}}, listing.Omissions)

	out, err = runCLI(t, "tree", "/", "--all", "--json")
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal([]byte(out), &listing))
	require.Len(t, listing.Items, 5)
	assert.False(t, listing.Truncated)
	assert.Empty(t, listing.Omissions)
	assert.Contains(t, out, `"omissions":[]`)

	out, err = runCLI(t, "tree", "/", "--depth", "2")
	require.NoError(t, err)
	assert.Contains(t, out, "... tree truncated at 1 boundary(s):")
	assert.Contains(t, out, "/one/two: 1 direct entry hidden by depth limit")
	assert.Contains(t, out, "use --all deliberately")

	for _, args := range [][]string{
		{"tree", "--depth", "0"},
		{"tree", "--max-entries", "0"},
		{"tree", "--all", "--depth", "2"},
	} {
		_, err = runCLI(t, args...)
		require.Error(t, err)
		var classified *exitError
		require.ErrorAs(t, err, &classified)
		assert.Equal(t, exitUsage, classified.code)
	}
}

func TestLegacyReadCommandsJSON(t *testing.T) {
	_ = setupVaultHome(t)

	out, err := runCLI(t, "ls", "/", "--json")
	require.NoError(t, err)
	var listed directoryListing
	require.NoError(t, json.Unmarshal([]byte(out), &listed))
	assert.Equal(t, "/", listed.Directory.Path)
	assert.Empty(t, listed.Items)
	assert.Contains(t, out, `"items":[]`)

	out, err = runCLI(t, "tree", "/", "--json")
	require.NoError(t, err)
	var tree treeListing
	require.NoError(t, json.Unmarshal([]byte(out), &tree))
	assert.Equal(t, "/", tree.Root.Path)
	assert.Empty(t, tree.Items)
	assert.Contains(t, out, `"items":[]`)
	assert.False(t, tree.Truncated)
	assert.Contains(t, out, `"omissions":[]`)

	src := writeSourceFile(t, "notes.txt", "searchable notes")
	_, err = runCLI(t, "add", src, "--dest", "/inbox")
	require.NoError(t, err)

	out, err = runCLI(t, "ls", "/inbox", "--json")
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal([]byte(out), &listed))
	require.Len(t, listed.Items, 1)
	assert.Equal(t, "notes.txt", listed.Items[0].Name)

	out, err = runCLI(t, "tree", "/", "--json")
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal([]byte(out), &tree))
	require.Len(t, tree.Items, 2)
	assert.Equal(t, "/inbox", tree.Items[0].Path)
	assert.Equal(t, 1, tree.Items[0].Depth)
	assert.Equal(t, "/inbox/notes.txt", tree.Items[1].Path)
	assert.Equal(t, 2, tree.Items[1].Depth)

	out, err = runCLI(t, "search", "notes", "--json")
	require.NoError(t, err)
	var search api.SearchReport
	require.NoError(t, json.Unmarshal([]byte(out), &search))
	require.Len(t, search.Hits, 1)
	assert.Equal(t, "/inbox/notes.txt", search.Hits[0].Path)

	_, err = runCLI(t, "rm", "/inbox/notes.txt")
	require.NoError(t, err)
	out, err = runCLI(t, "trash", "list", "--json")
	require.NoError(t, err)
	var trash trashListing
	require.NoError(t, json.Unmarshal([]byte(out), &trash))
	require.Len(t, trash.Items, 1)
	assert.Equal(t, "notes.txt", trash.Items[0].Name)

	out, err = runCLI(t, "trash", "empty", "--json")
	require.NoError(t, err)
	var empty api.TrashEmptyReport
	require.NoError(t, json.Unmarshal([]byte(out), &empty))
	assert.EqualValues(t, 1, empty.CandidateRoots)
	assert.False(t, empty.Run)
	assert.NotContains(t, out, "dry run")
}

func TestAuditEnableIsPreviewFirstAndReportsProtection(t *testing.T) {
	_ = setupVaultHome(t)
	source := writeSourceFile(t, "return.txt", "tax return")
	_, err := runCLI(t, "add", source, "--dest", "/Taxes")
	require.NoError(t, err)
	contractSource := writeSourceFile(t, "contract.txt", "signed agreement")
	_, err = runCLI(t, "add", contractSource, "--dest", "/Contracts")
	require.NoError(t, err)
	c, err := daemonconn.Ensure(context.Background())
	require.NoError(t, err)
	taxes, err := c.API().ResolvePath(context.Background(), &apiclient.ResolvePathRequestOptions{Query: &apiclient.ResolvePathQuery{Path: "/Taxes"}})

	require.NoError(t, err)
	returnNode, err := c.API().ResolvePath(context.Background(), &apiclient.ResolvePathRequestOptions{Query: &apiclient.ResolvePathQuery{Path: "/Taxes/return.txt"}})

	require.NoError(t, err)

	out, err := runCLI(t, "audit", "status", "--json")
	require.NoError(t, err, out)
	var dormant api.AuditStatus
	require.NoError(t, json.Unmarshal([]byte(out), &dormant))
	assert.False(t, dormant.Enabled)

	out, err = runCLI(t, "audit", "enable", formatNodeSelector(taxes.ID), "--json")
	require.NoError(t, err, out)
	var preview api.AuditEnrollmentPreview
	require.NoError(t, json.Unmarshal([]byte(out), &preview))
	assert.Equal(t, "/Taxes", preview.TargetPath)
	assert.Equal(t, 2, preview.MemberCount)
	assert.NotEmpty(t, preview.PreviewToken)
	humanPreview, err := runCLI(t, "audit", "enable", "/Taxes")
	require.NoError(t, err, humanPreview)
	assert.Contains(t, humanPreview, "Vault-wide permanent metadata:")
	const limits = "\n\nEnabling audit can't be undone.\n" +
		"This commitment permanently retains protected history plus names, topology, tags, assignments, ingests, provenance, photo decisions, captions, creators, and copyrights across the entire vault, including outside the selected scope.\n" +
		"Documents outside audited folders can't be added, changed, moved, or removed.\n" +
		"Everywhere, including audited folders, you can't import, hide, or unhide photos, add or change albums, people, photo files, or saved searches, or change or reset the Hidden passcode.\n" +
		"Full list: https://docbank.ai/docs/usage/audited-history/\n\nPreview expires: "
	assert.Contains(t, humanPreview, limits)

	_, err = runCLI(t, "audit", "enable", "--run", "--token", preview.PreviewToken)
	require.ErrorContains(t, err, "--acknowledge-permanent-retention")

	out, err = runCLI(t, "audit", "enable", "--run", "--token", preview.PreviewToken,
		"--acknowledge-permanent-retention", "--json")
	require.NoError(t, err, out)
	var status api.AuditStatus
	require.NoError(t, json.Unmarshal([]byte(out), &status))
	assert.True(t, status.Enabled)
	require.Len(t, status.Scopes, 1)
	assert.Equal(t, preview.ScopeID, status.Scopes[0].ID)

	out, err = runCLI(t, "audit", "enable", "/Contracts", "--json")
	require.NoError(t, err, out)
	var secondPreview api.AuditEnrollmentPreview
	require.NoError(t, json.Unmarshal([]byte(out), &secondPreview))
	assert.False(t, secondPreview.InitialAuthority)
	humanSecondPreview, err := runCLI(t, "audit", "enable", "/Contracts")
	require.NoError(t, err, humanSecondPreview)
	assert.Contains(t, humanSecondPreview, "this scope adds no second genesis")
	assert.Contains(t, humanSecondPreview, limits)
	out, err = runCLI(t, "audit", "enable", "--run", "--token", secondPreview.PreviewToken,
		"--acknowledge-permanent-retention", "--json")
	require.NoError(t, err, out)
	require.NoError(t, json.Unmarshal([]byte(out), &status))
	assert.Equal(t, secondPreview.ScopeID, status.EnabledScopeID)
	require.Len(t, status.Scopes, 2)

	out, err = runCLI(t, "audit", "status", formatNodeSelector(returnNode.ID))
	require.NoError(t, err, out)
	assert.Contains(t, out, `"/Taxes/return.txt" is permanently protected`)

	replacement := writeSourceFile(t, "replacement.txt", "amended return")
	_, err = runCLI(t, "put", replacement, "/Taxes/return.txt", "--progress", "plain")
	require.NoError(t, err)
	out, err = runCLI(t, "audit", "history", formatNodeSelector(returnNode.ID), "--json")
	require.NoError(t, err, out)
	var history api.AuditEventPage
	require.NoError(t, json.Unmarshal([]byte(out), &history))
	require.NotEmpty(t, history.Items)
	assert.Equal(t, "content_replace", history.Items[0].Kind)
	assert.Equal(t, "/Taxes/return.txt", history.Path)
	humanHistory, err := runCLI(t, "audit", "history", "/Taxes/return.txt")
	require.NoError(t, err, humanHistory)
	assert.Contains(t, humanHistory, "content_replace")
	assert.Contains(t, humanHistory, `audit history for "/Taxes/return.txt"`)

	out, err = runCLI(t, "audit", "history", "--scope", preview.ScopeID, "--json")
	require.NoError(t, err, out)
	var scopeHistory api.AuditScopeEventPage
	require.NoError(t, json.Unmarshal([]byte(out), &scopeHistory))
	assert.Equal(t, preview.ScopeID, scopeHistory.Scope.ID)
	assert.Equal(t, "/Taxes", scopeHistory.Scope.TargetPath)
	require.NotEmpty(t, scopeHistory.Items)
	humanScopeHistory, err := runCLI(t, "audit", "history", "--scope", preview.ScopeID)
	require.NoError(t, err, humanScopeHistory)
	assert.Contains(t, humanScopeHistory, "audit history for scope "+preview.ScopeID)
	assert.Contains(t, humanScopeHistory, formatNodeSelector(returnNode.ID))

	_, err = runCLI(t, "audit", "enable", "--run", "--token", preview.PreviewToken,
		"--acknowledge-permanent-retention")
	require.ErrorIs(t, err, corestore.ErrAuditPreviewStale)
}

func TestPutReplacesContentAndRetainsHistory(t *testing.T) {
	_ = setupVaultHome(t)
	initial := writeSourceFile(t, "document.txt", "initial content")
	_, err := runCLI(t, "add", initial, "--dest", "/inbox")
	require.NoError(t, err)
	c, err := daemonconn.Ensure(context.Background())
	require.NoError(t, err)
	document, err := c.API().ResolvePath(context.Background(), &apiclient.ResolvePathRequestOptions{Query: &apiclient.ResolvePathQuery{Path: "/inbox/document.txt"}})

	require.NoError(t, err)
	documentSelector := formatNodeSelector(document.ID)

	out, err := runCLI(t, "versions", "list", documentSelector, "--json")
	require.NoError(t, err)
	var initialPage api.ContentVersionPage
	require.NoError(t, json.Unmarshal([]byte(out), &initialPage))
	require.Len(t, initialPage.Items, 1)
	initialVersion := initialPage.Items[0].ID

	replacement := writeSourceFile(t, "replacement.bin", "replacement content")
	out, err = runCLI(t, "put", replacement, documentSelector,
		"--mime-type", "text/plain", "--progress", "plain")
	require.NoError(t, err, out)
	assert.Contains(t, out, "hash:")
	assert.Contains(t, out, "upload:")
	assert.Contains(t, out, "updated /inbox/document.txt to version")

	out, err = runCLI(t, "cat", "/inbox/document.txt")
	require.NoError(t, err)
	assert.Equal(t, "replacement content", out)
	out, err = runCLI(t, "versions", "cat", initialVersion)
	require.NoError(t, err)
	assert.Equal(t, "initial content", out, "put must retain the prior immutable bytes")
	out, err = runCLI(t, "versions", "list", "/inbox/document.txt")
	require.NoError(t, err)
	assert.Contains(t, out, "content_replace")
	assert.Contains(t, out, "content_create")

	again := writeSourceFile(t, "again.bin", "third version")
	out, err = runCLI(t, "put", again, "/inbox/document.txt",
		"--mime-type", "application/octet-stream", "--json")
	require.NoError(t, err, out)
	assert.NotContains(t, out, "hash:", "JSON output must not contain progress lines")
	assert.NotContains(t, out, "upload:", "JSON output must not contain progress lines")
	var receipt api.ContentReplacementReceipt
	require.NoError(t, json.Unmarshal([]byte(out), &receipt))
	assert.Equal(t, "content_replace", receipt.Version.TransitionKind)
	assert.Equal(t, int64(3), receipt.Node.Revision)
	assert.Equal(t, "application/octet-stream", receipt.Node.MimeType)

	out, err = runCLI(t, "revert", documentSelector, initialVersion)
	require.NoError(t, err, out)
	assert.Contains(t, out, "reverted /inbox/document.txt to source version "+initialVersion)
	out, err = runCLI(t, "cat", "/inbox/document.txt")
	require.NoError(t, err)
	assert.Equal(t, "initial content", out)

	// Selecting the same historical source again records another deliberate
	// revert rather than mutating or reusing the current history row.
	out, err = runCLI(t, "revert", "/inbox/document.txt", initialVersion, "--json")
	require.NoError(t, err, out)
	var reverted api.ContentReversionReceipt
	require.NoError(t, json.Unmarshal([]byte(out), &reverted))
	assert.Equal(t, initialVersion, reverted.SourceVersion.ID)
	assert.Equal(t, "content_revert", reverted.Version.TransitionKind)
	assert.Equal(t, int64(5), reverted.Node.Revision)
	out, err = runCLI(t, "versions", "show", reverted.Version.ID)
	require.NoError(t, err)
	assert.Contains(t, out, "Source version:  "+initialVersion)
}

func TestPutAutomaticMIMEUsesTheHashedSourceBytes(t *testing.T) {
	_ = setupVaultHome(t)
	initial := writeSourceFile(t, "document.txt", "initial content")
	_, err := runCLI(t, "add", initial, "--dest", "/inbox")
	require.NoError(t, err)
	c, err := daemonconn.Ensure(context.Background())
	require.NoError(t, err)
	document, err := c.API().ResolvePath(context.Background(), &apiclient.ResolvePathRequestOptions{
		Query: &apiclient.ResolvePathQuery{Path: "/inbox/document.txt"},
	})
	require.NoError(t, err)

	jpeg := []byte{0xff, 0xd8, 0xff, 0xe0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0x00}
	replacement := writeSourceFile(t, "replacement.txt", string(jpeg))
	out, err := runCLI(t, "put", replacement, formatNodeSelector(document.ID), "--json")
	require.NoError(t, err, out)
	var receipt api.ContentReplacementReceipt
	require.NoError(t, json.Unmarshal([]byte(out), &receipt))
	wantHash := sha256.Sum256(jpeg)
	assert.Equal(t, hex.EncodeToString(wantHash[:]), receipt.ComputedHash)
	assert.Equal(t, int64(len(jpeg)), receipt.ComputedSize)
	assert.Equal(t, "image/jpeg", receipt.Version.MimeType)
	assert.Equal(t, "image/jpeg", receipt.Node.MimeType)

	out, err = runCLI(t, "cat", formatNodeSelector(document.ID))
	require.NoError(t, err)
	assert.Equal(t, string(jpeg), out)
}

func TestVersionsPruneShowsCleanupWhenExtractedTextRetainsBlobs(t *testing.T) {
	var out bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&out)
	// Extracted text can keep the releasable blob count at zero until GC runs.
	writeVersionPruneReport(cmd, api.VersionPruneReport{
		Run: true, Changed: true, DeletedVersions: 1,
		Node: api.Node{ID: 1, Revision: 3, CurrentVersionID: "33333333-3333-4333-8333-333333333333"},
		Candidates: []api.ContentVersion{{
			ID: "11111111-1111-4111-8111-111111111111", NodeID: 1, NodeRevision: 1,
			IntroducedOperationID: "22222222-2222-4222-8222-222222222222", TransitionKind: "content_create",
			BlobHash: strings.Repeat("a", 64), Size: 31,
		}},
		LogicalBytes: 31, UniqueBlobs: 1, SharedBlobs: 1,
	})
	assert.Contains(t, out.String(), "leaves files on disk")
	assert.Contains(t, out.String(), "docbank vault gc --run")
}

func TestVersionsPruneIsPreviewFirstAndKeepsCurrentContent(t *testing.T) {
	_ = setupVaultHome(t)
	// Use NUL-prefixed .bin files so text extraction does not retain the blobs.
	initial := writeSourceFile(t, "document.bin", "\x00initial content")
	_, err := runCLI(t, "add", initial, "--dest", "/inbox")
	require.NoError(t, err)

	second := writeSourceFile(t, "second.bin", "\x00second content")
	_, err = runCLI(t, "put", second, "/inbox/document.bin", "--progress", "plain")
	require.NoError(t, err)
	third := writeSourceFile(t, "third.bin", "\x00current content")
	_, err = runCLI(t, "put", third, "/inbox/document.bin", "--progress", "plain")
	require.NoError(t, err)

	out, err := runCLI(t, "versions", "list", "/inbox/document.bin", "--json")
	require.NoError(t, err)
	var before api.ContentVersionPage
	require.NoError(t, json.Unmarshal([]byte(out), &before))
	require.Len(t, before.Items, 3)
	c, err := daemonconn.Ensure(context.Background())
	require.NoError(t, err)
	document, err := c.API().ResolvePath(context.Background(), &apiclient.ResolvePathRequestOptions{Query: &apiclient.ResolvePathQuery{Path: "/inbox/document.bin"}})

	require.NoError(t, err)
	documentSelector := formatNodeSelector(document.ID)
	_, err = runCLI(t, "versions", "prune", "/inbox/document.bin",
		"--version", before.Items[1].ID+","+before.Items[2].ID)
	require.ErrorContains(t, err, "canonical UUIDv4",
		"repeatable --version values must treat commas literally")
	_, err = runCLI(t, "versions", "prune", "/inbox/document.bin", "--keep-newest", "0")
	require.ErrorContains(t, err, "--keep-newest must be at least 1")

	out, err = runCLI(t, "versions", "prune", "/inbox/document.bin", "--keep-newest", "1")
	require.NoError(t, err, out)
	assert.Contains(t, out, "2 version(s) selected")
	for _, version := range before.Items[1:] {
		assert.Contains(t, out, "version: "+version.ID)
	}
	assert.Contains(t, out, "dry run")
	assert.Contains(t, out, "pending gc")
	out, err = runCLI(t, "versions", "list", "/inbox/document.bin", "--json")
	require.NoError(t, err)
	var afterPreview api.ContentVersionPage
	require.NoError(t, json.Unmarshal([]byte(out), &afterPreview))
	assert.Equal(t, 3, afterPreview.Total, "preview must retain history")

	out, err = runCLI(t, "versions", "prune", documentSelector,
		"--keep-newest", "1", "--run")
	require.NoError(t, err, out)
	assert.Contains(t, out, "pruned 2 version(s)")
	out, err = runCLI(t, "versions", "list", "/inbox/document.bin", "--json")
	require.NoError(t, err)
	var afterRun api.ContentVersionPage
	require.NoError(t, json.Unmarshal([]byte(out), &afterRun))
	require.Len(t, afterRun.Items, 1)
	assert.Equal(t, before.Items[0].ID, afterRun.Items[0].ID)
	out, err = runCLI(t, "versions", "prune", "/inbox/document.bin", "--all-prior", "--run")
	require.NoError(t, err, out)
	assert.Contains(t, out, "pruned 0 version(s); nothing to do")
	out, err = runCLI(t, "cat", "/inbox/document.bin")
	require.NoError(t, err)
	assert.Equal(t, "\x00current content", out)
}

func TestTagCLIOrganizesNodesByNameOrStableID(t *testing.T) {
	_ = setupVaultHome(t)
	source := writeSourceFile(t, "return.pdf", "tax return")
	_, err := runCLI(t, "add", source, "--dest", "/records")
	require.NoError(t, err)
	c, err := daemonconn.Ensure(context.Background())
	require.NoError(t, err)
	returnNode, err := c.API().ResolvePath(context.Background(), &apiclient.ResolvePathRequestOptions{Query: &apiclient.ResolvePathQuery{Path: "/records/return.pdf"}})

	require.NoError(t, err)

	out, err := runCLI(t, "tag", "list")
	require.NoError(t, err)
	assert.Equal(t, "no tags\n", out)

	out, err = runCLI(t, "tag", "create", "taxes", "--json")
	require.NoError(t, err, out)
	var tag api.Tag
	require.NoError(t, json.Unmarshal([]byte(out), &tag))
	assert.Equal(t, "taxes", tag.Name)
	assert.NotEmpty(t, tag.ID)
	out, err = runCLI(t, "tag", "list", "--offset", "100")
	require.NoError(t, err, out)
	assert.Equal(t, "no tags at offset 100 (1 total)\n", out)

	out, err = runCLI(t, "tag", "assign", "taxes", "/records/return.pdf")
	require.NoError(t, err, out)
	assert.Contains(t, out, `assigned tag "taxes" to /records/return.pdf`)
	out, err = runCLI(t, "tag", "assign", tag.ID, formatNodeSelector(returnNode.ID))
	require.NoError(t, err, out)
	assert.Contains(t, out, `already assigned tag "taxes"`)
	out, err = runCLI(t, "tag", "nodes", "taxes", "--offset", "100")
	require.NoError(t, err, out)
	assert.Equal(t, "no nodes for tag \"taxes\" at offset 100 (1 total)\n", out)

	out, err = runCLI(t, "tag", "list")
	require.NoError(t, err, out)
	assert.Contains(t, out, "ASSIGNMENTS")
	assert.Contains(t, out, "taxes")
	out, err = runCLI(t, "tag", "show", tag.ID, "--json")
	require.NoError(t, err, out)
	var shown api.Tag
	require.NoError(t, json.Unmarshal([]byte(out), &shown))
	assert.Equal(t, tag.ID, shown.ID)
	assert.Equal(t, 1, shown.AssignmentCount)

	out, err = runCLI(t, "tag", "nodes", "taxes", "--json")
	require.NoError(t, err, out)
	var nodes api.TaggedNodePage
	require.NoError(t, json.Unmarshal([]byte(out), &nodes))
	require.Len(t, nodes.Items, 1)
	assert.Equal(t, "/records/return.pdf", nodes.Items[0].Path)

	out, err = runCLI(t, "tag", "rename", "taxes", "tax archive")
	require.NoError(t, err, out)
	assert.Contains(t, out, `renamed tag "taxes" to "tax archive"`)
	out, err = runCLI(t, "tag", "delete", "tax archive", "--json")
	require.NoError(t, err, out)
	var deleted api.TagDeletionReceipt
	require.NoError(t, json.Unmarshal([]byte(out), &deleted))
	assert.Equal(t, 1, deleted.RemovedAssignments)

	out, err = runCLI(t, "tag", "list", "--json")
	require.NoError(t, err, out)
	var page api.TagPage
	require.NoError(t, json.Unmarshal([]byte(out), &page))
	assert.Zero(t, page.Total)
	assert.Empty(t, page.Items)

	// A UUID-shaped display name must never shadow the stable identity with that
	// UUID, including after the stable identity has been deleted.
	out, err = runCLI(t, "tag", "create", "identity target", "--json")
	require.NoError(t, err, out)
	var identityTarget api.Tag
	require.NoError(t, json.Unmarshal([]byte(out), &identityTarget))
	out, err = runCLI(t, "tag", "create", identityTarget.ID, "--json")
	require.NoError(t, err, out)
	var nameShadow api.Tag
	require.NoError(t, json.Unmarshal([]byte(out), &nameShadow))
	assert.NotEqual(t, identityTarget.ID, nameShadow.ID)

	out, err = runCLI(t, "tag", "delete", identityTarget.ID, "--json")
	require.NoError(t, err, out)
	require.NoError(t, json.Unmarshal([]byte(out), &deleted))
	assert.Equal(t, identityTarget.ID, deleted.Tag.ID)
	_, err = runCLI(t, "tag", "show", identityTarget.ID, "--json")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not found")
	out, err = runCLI(t, "tag", "show", nameShadow.ID, "--json")
	require.NoError(t, err, out)
	require.NoError(t, json.Unmarshal([]byte(out), &shown))
	assert.Equal(t, nameShadow.ID, shown.ID)
	assert.Equal(t, identityTarget.ID, shown.Name)

	// A Japanese name takes two screen cells a character; its row stays lined up.
	mustCLI(t, "tag", "create", "請求書の控え請求書の控え請求書の控え") // as wide as the UUID-named tag
	assert.Contains(t, mustCLI(t, "tag", "list"), "控え  1 ")
}

func TestRefsFindsCurrentHistoricalAndTrashedContent(t *testing.T) {
	_ = setupVaultHome(t)
	initialBytes := []byte("stable lookup content")
	initial := writeSourceFile(t, "lookup.txt", string(initialBytes))
	_, err := runCLI(t, "add", initial, "--dest", "/inbox")
	require.NoError(t, err)
	sum := sha256.Sum256(initialBytes)
	hash := hex.EncodeToString(sum[:])
	c, err := daemonconn.Ensure(t.Context())
	require.NoError(t, err)
	node, err := c.API().ResolvePath(t.Context(), &apiclient.ResolvePathRequestOptions{Query: &apiclient.ResolvePathQuery{Path: "/inbox/lookup.txt"}})

	require.NoError(t, err)

	out, err := runCLI(t, "refs", hash)
	require.NoError(t, err, out)
	assert.Contains(t, out, "CURRENT")
	assert.Contains(t, out, "NODE SELECTOR")
	assert.Contains(t, out, formatNodeSelector(node.ID))
	assert.Contains(t, out, "yes")
	assert.Contains(t, out, "live")
	assert.Contains(t, out, "/inbox/lookup.txt")

	replacement := writeSourceFile(t, "replacement.txt", "different bytes")
	_, err = runCLI(t, "put", replacement, "/inbox/lookup.txt", "--progress", "plain")
	require.NoError(t, err)
	out, err = runCLI(t, "refs", hash)
	require.NoError(t, err, out)
	assert.Contains(t, out, "no")
	assert.Contains(t, out, "/inbox/lookup.txt")

	_, err = runCLI(t, "rm", "/inbox/lookup.txt")
	require.NoError(t, err)
	out, err = runCLI(t, "refs", hash, "--json")
	require.NoError(t, err, out)
	var page api.ContentReferencePage
	require.NoError(t, json.Unmarshal([]byte(out), &page))
	assert.Equal(t, 1, page.Total)
	require.Len(t, page.Items, 1)
	assert.False(t, page.Items[0].IsCurrent)
	assert.NotEmpty(t, page.Items[0].Node.TrashedAt)
	assert.Empty(t, page.Items[0].Path)

	out, err = runCLI(t, "refs", strings.Repeat("f", 64))
	require.NoError(t, err, out)
	assert.Equal(t, "no document versions found for this content hash on this page\n", out)
	_, err = runCLI(t, "refs", "ABC")
	require.ErrorContains(t, err, "canonical lowercase SHA-256")
	_, err = runCLI(t, "refs", hash, "--limit", "0")
	require.ErrorContains(t, err, "--limit must be between 1 and 1000")
}

func TestJobsShowsDaemonStatus(t *testing.T) {
	_ = setupVaultHome(t)
	out, err := runCLI(t, "jobs")
	require.NoError(t, err)
	assert.Contains(t, out, "extract:plain-text")

	daemonservertest.Settle(t)
	got := daemonJobs(t)
	for _, job := range got.Items {
		assert.False(t, job.Status == "running" && job.Busy, "job %s is still busy after settling", job.Name)
	}
	assert.Equal(t, "completed", requireJob(t, got, "maintenance:auxiliary-checksums").Status)
	assert.Equal(t, "running", requireJob(t, got, "process:vector-indexes").Status)
	assert.Equal(t, "running", requireJob(t, got, "extract:plain-text").Status)
	assert.Equal(t, "running", requireJob(t, got, "extract:source-metadata").Status)
	assert.Equal(t, "running", requireJob(t, got, "extract:email").Status)
	assert.Equal(t, "running", requireJob(t, got, "process:renditions").Status)
}

func daemonJobs(t *testing.T) api.JobList {
	t.Helper()
	out, err := runCLI(t, "jobs", "--json")
	require.NoError(t, err)
	var got api.JobList
	require.NoError(t, json.Unmarshal([]byte(out), &got))
	return got
}

func jobNamed(list api.JobList, name string) (api.Job, bool) {
	for _, job := range list.Items {
		if job.Name == name {
			return job, true
		}
	}
	return api.Job{}, false
}

func requireJob(t *testing.T, list api.JobList, name string) api.Job {
	t.Helper()
	job, found := jobNamed(list, name)
	require.True(t, found, "job %s must be listed", name)
	return job
}

func TestIdleWatchArmedOnlyForAutomaticBackgroundDaemons(t *testing.T) {
	for _, tc := range []struct {
		name       string
		background bool
		persistent bool
	}{
		{name: "automatic", background: true},
		{name: "explicit", background: true, persistent: true},
		{name: "foreground"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("DOCBANK_HOME", home)
			if tc.background {
				t.Setenv(daemonconn.EnvBackgroundDaemon, "1")
			} else {
				t.Setenv(daemonconn.EnvBackgroundDaemon, "")
			}
			t.Setenv(daemonconn.EnvPersistentDaemon, strconv.FormatBool(tc.persistent))
			startTestDaemon(t, home)
			jobs := daemonJobs(t)
			_, watched := jobNamed(jobs, daemonservertest.IdleTimeoutJob)
			assert.Equal(t, tc.background && !tc.persistent, watched, "only automatic background daemons have an idle timeout")
			if tc.background && !tc.persistent {
				assert.Equal(t, "running", requireJob(t, jobs, daemonservertest.IdleTimeoutJob).Status)
			}
		})
	}
}

func TestConfiguredBackupsCaptureAndKeepDaemonAlive(t *testing.T) {
	home := t.TempDir()
	repository := filepath.Join(t.TempDir(), "repo")
	_, err := backup.Init(repository)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(
		"[backup]\nrepo = \""+filepath.ToSlash(repository)+"\"\ninterval = \"24h\"\nkeep_last = 2\n",
	), 0o600))
	t.Setenv("DOCBANK_HOME", home)
	t.Setenv(daemonconn.EnvBackgroundDaemon, "1")
	_, daemon := daemonservertest.StartReady(t)
	daemonservertest.Settle(t)
	// No request is in flight, so only the backup schedule can hold the
	// tracker that feeds the idle-shutdown watch.
	assert.Zero(t, daemon.Tracker.IdleFor(), "a backup schedule keeps the background daemon alive")
	assert.Equal(t, "running", requireJob(t, daemonJobs(t), daemonservertest.IdleTimeoutJob).Status)

	out, err := runCLI(t, "backup", "list", "--json")
	require.NoError(t, err)
	var points api.BackupSnapshotList
	require.NoError(t, json.Unmarshal([]byte(out), &points))
	assert.Len(t, points.Items, 1, "the schedule captures a first snapshot at startup")
}

func TestConfiguredAutomaticPackingPacksAndKeepsDaemonAlive(t *testing.T) {
	home := t.TempDir()
	// The interval only enables packing; Settle starts each pass.
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(
		"[storage]\npack_interval = \"24h\"\npack_max_bytes = 1048576\n",
	), 0o600))
	t.Setenv("DOCBANK_HOME", home)
	t.Setenv(daemonconn.EnvBackgroundDaemon, "1")
	startTestDaemon(t, home)
	daemonservertest.Settle(t)

	_, err := runCLI(t, "mkdir", "/agents")
	require.NoError(t, err)
	source := writeSourceFile(t, "session.jsonl", "{\"kind\":\"session\"}\n")
	_, err = runCLI(t, "add", source, "--dest", "/agents")
	require.NoError(t, err)
	daemonservertest.Settle(t)
	out, err := runCLI(t, "storage", "status", "--json")
	require.NoError(t, err)
	var status api.StorageStatus
	require.NoError(t, json.Unmarshal([]byte(out), &status))
	assert.Zero(t, status.LooseBlobs)
	assert.Equal(t, int64(1), status.PackedBlobs)
	out, err = runCLI(t, "cat", "/agents/session.jsonl")
	require.NoError(t, err)
	assert.JSONEq(t, "{\"kind\":\"session\"}\n", out)

	got := daemonJobs(t)
	assert.Equal(t, "running", requireJob(t, got, "process:vector-indexes").Status)
	assert.Equal(t, "running", requireJob(t, got, "storage:pack").Status)
	_, idleWatched := jobNamed(got, daemonservertest.IdleTimeoutJob)
	assert.False(t, idleWatched, "automatic packing keeps the background daemon alive")
}

func TestConfiguredWatchIngestsFilesAndRemainsObservable(t *testing.T) {
	home := t.TempDir()
	source := t.TempDir()
	sourcePath := filepath.Join(source, "session.jsonl")
	record := "{\"kind\":\"assistant-session\",\"topic\":\"quasararchive\"}\n"
	require.NoError(t, os.WriteFile(sourcePath, []byte(record), 0o600))
	// capture_on_change imports without waiting out settle_time, so the scan
	// that Settle starts imports the file. The other timings are only shown.
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(
		"[[watch]]\nname = \"sessions\"\nsource = \""+filepath.ToSlash(source)+"\"\n"+
			"destination = \"/agents\"\nsettle_time = \"45s\"\nscan_interval = \"1h\"\ncapture_on_change = true\n",
	), 0o600))
	t.Setenv("DOCBANK_HOME", home)
	t.Setenv(daemonconn.EnvBackgroundDaemon, "1")
	startTestDaemon(t, home)
	daemonservertest.Settle(t)

	out, err := runCLI(t, "cat", "/agents/session.jsonl")
	require.NoError(t, err)
	assert.Equal(t, record, out)
	out, err = runCLI(t, "search", "quasararchive", "--json")
	require.NoError(t, err)
	var report api.SearchReport
	require.NoError(t, json.Unmarshal([]byte(out), &report))
	require.Len(t, report.Hits, 1)
	assert.Equal(t, "/agents/session.jsonl", report.Hits[0].Path)
	assert.Equal(t, "content", report.Hits[0].Match)

	got := daemonJobs(t)
	assert.Equal(t, "running", requireJob(t, got, "process:vector-indexes").Status)
	assert.Equal(t, "running", requireJob(t, got, "extract:plain-text").Status)
	assert.Equal(t, "running", requireJob(t, got, "watch:sessions").Status)
	_, idleWatched := jobNamed(got, daemonservertest.IdleTimeoutJob)
	assert.False(t, idleWatched, "a configured watcher keeps the background daemon alive")

	out, err = runCLI(t, "watch", "list", "--json")
	require.NoError(t, err)
	var watches api.WatchedInboxList
	require.NoError(t, json.Unmarshal([]byte(out), &watches))
	require.Len(t, watches.Items, 1)
	assert.Equal(t, "sessions", watches.Items[0].Name)
	assert.Equal(t, source, watches.Items[0].Source)
	assert.Equal(t, "/agents", watches.Items[0].Destination)
	assert.Equal(t, "45s", watches.Items[0].SettleTime)
	assert.Equal(t, "0s", watches.Items[0].MinimumAge)
	assert.Equal(t, "1h0m0s", watches.Items[0].ScanInterval)
	require.NotNil(t, watches.Items[0].Job)
	assert.Equal(t, "running", watches.Items[0].Job.Status)

	sourceBytes, err := os.ReadFile(sourcePath)
	require.NoError(t, err)
	assert.Equal(t, record, string(sourceBytes))
}

func TestAddRerunReportsSkips(t *testing.T) {
	_ = setupVaultHome(t)
	src := writeSourceFile(t, "a.txt", "alpha")

	_, err := runCLI(t, "add", src, "--dest", "/inbox")
	require.NoError(t, err)
	out, err := runCLI(t, "add", src, "--dest", "/inbox")
	require.NoError(t, err)
	assert.Contains(t, out, "scan:")
	assert.Contains(t, out, "ingest:")
	assert.Contains(t, out, "skipped: 1")
}

func TestAddJSONSuppressesProgress(t *testing.T) {
	_ = setupVaultHome(t)
	src := writeSourceFile(t, "json.txt", "quiet automation")

	out, err := runCLI(t, "add", src, "--dest", "/inbox", "--json")
	require.NoError(t, err)
	var report api.IngestReport
	require.NoError(t, json.Unmarshal([]byte(out), &report), out)
	assert.Equal(t, 1, report.Added)
	assert.NotContains(t, out, "scan:")
	assert.NotContains(t, out, "ingest:")
}

func TestAddPreflightReportsWithoutImporting(t *testing.T) {
	_ = setupVaultHome(t)
	src := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(src, "session.jsonl"), []byte("{\"ok\":true}\n"), 0o600))
	require.NoError(t, os.MkdirAll(filepath.Join(src, ".git"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(src, ".git", "config"), []byte("ignored"), 0o600))

	out, err := runCLI(t, "add", src, "--preflight", "--exclude", ".git")
	require.NoError(t, err)
	assert.Contains(t, out, "files: 1")
	assert.Contains(t, out, "excluded: 1")
	assert.Contains(t, out, ".jsonl")

	_, err = runCLI(t, "ls", "/inbox")
	require.Error(t, err, "preflight must not create the destination")

	out, err = runCLI(t, "add", src, "--preflight", "--exclude", ".git", "--json")
	require.NoError(t, err)
	var report api.IngestPreflightReport
	require.NoError(t, json.Unmarshal([]byte(out), &report))
	assert.Equal(t, int64(1), report.Files)
	assert.Equal(t, int64(1), report.Excluded)

	out, err = runCLI(t, "add", src, "--exclude", ".git")
	require.NoError(t, err)
	assert.Contains(t, out, "added: 1")
	assert.Contains(t, out, "excluded: 1")

	out, err = runCLI(t, "tree", "/inbox")
	require.NoError(t, err)
	assert.Contains(t, out, "session.jsonl")
	assert.NotContains(t, out, ".git")
}

func TestAddExcludeCommaIsLiteral(t *testing.T) {
	_ = setupVaultHome(t)
	src := t.TempDir()
	for _, rel := range []string{"cache,tmp/ignored.txt", "cache/kept.txt", "tmp/kept.txt"} {
		path := filepath.Join(src, filepath.FromSlash(rel))
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
		require.NoError(t, os.WriteFile(path, []byte(rel), 0o600))
	}

	out, err := runCLI(t, "add", src, "--preflight", "--exclude", "cache,tmp", "--json")
	require.NoError(t, err)
	var report api.IngestPreflightReport
	require.NoError(t, json.Unmarshal([]byte(out), &report))
	assert.Equal(t, int64(2), report.Files,
		"comma-containing entry must be one literal rule; cache and tmp remain selected")
	assert.Equal(t, int64(1), report.Excluded)

	// The literal array flag appends repeated occurrences in production, but
	// in-process CLI executions must still reset it between invocations.
	out, err = runCLI(t, "add", src, "--preflight", "--json")
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal([]byte(out), &report))
	assert.Equal(t, int64(3), report.Files)
	assert.Zero(t, report.Excluded)
}

func TestAddIncludeUsesDaemonSelectionAndReportsCounts(t *testing.T) {
	_ = setupVaultHome(t)
	src := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(src, "keep.txt"), []byte("keep"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(src, "skip.txt"), []byte("skip"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(src, "skip.md"), []byte("skip"), 0o600))

	out, err := runCLI(t, "add", src, "--preflight", "--include", "*.txt", "--exclude", "skip.txt", "--json")
	require.NoError(t, err)
	var report api.IngestPreflightReport
	require.NoError(t, json.Unmarshal([]byte(out), &report))
	assert.Equal(t, int64(1), report.Files)
	assert.Equal(t, int64(2), report.Excluded)

	out, err = runCLI(t, "add", src, "--include", "*.txt", "--exclude", "skip.txt", "--json")
	require.NoError(t, err)
	var ingestReport api.IngestReport
	require.NoError(t, json.Unmarshal([]byte(out), &ingestReport))
	assert.Equal(t, 1, ingestReport.Added)
	assert.Equal(t, 2, ingestReport.Excluded)
}

func TestAddMissingSourceFails(t *testing.T) {
	_ = setupVaultHome(t)

	_, err := runCLI(t, "add", "/no/such/file", "--dest", "/x")
	require.Error(t, err)
}

func TestAddRejectsEmptySource(t *testing.T) {
	_ = setupVaultHome(t)
	file := writeSourceFile(t, "synthetic.txt", "synthetic")
	t.Chdir(filepath.Dir(file))

	for _, tc := range []struct {
		name string
		args []string
	}{
		{"preflight", []string{"", "--preflight", "--json"}},
		{"import", []string{"", "--json"}},
		{"batch", []string{file, "", "--json"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dest := "/empty-" + tc.name
			args := append([]string{"add"}, tc.args...)
			args = append(args, "--dest", dest)
			_, err := runCLI(t, args...)
			require.ErrorContains(t, err, "ingest source path must not be empty")
			assert.Equal(t, exitUsage, commandExitCode(err, true))
			_, err = runCLI(t, "ls", dest)
			require.Error(t, err, "invalid batch must not create its destination")
		})
	}

	out, err := runCLI(t, "add", ".", "--dest", "/intentional", "--json")
	require.NoError(t, err)
	var report api.IngestReport
	require.NoError(t, json.Unmarshal([]byte(out), &report))
	assert.Equal(t, 1, report.Added)
}

func TestAddRejectsInvalidUTF8SourceBeforeEncoding(t *testing.T) {
	_ = setupVaultHome(t)
	invalidPath := filepath.Join(t.TempDir(), string([]byte{'b', 'a', 'd', 0xff}))

	_, err := runCLI(t, "add", invalidPath)
	require.ErrorContains(t, err, "is not valid UTF-8")
}

func TestCatRejectsDirectory(t *testing.T) {
	_ = setupVaultHome(t)
	src := writeSourceFile(t, "a.txt", "alpha")
	_, err := runCLI(t, "add", src, "--dest", "/inbox")
	require.NoError(t, err)

	_, err = runCLI(t, "cat", "/inbox")
	require.Error(t, err)
}

func TestMvIntoDirAndRename(t *testing.T) {
	setupVaultHome(t)
	src := writeSourceFile(t, "a.txt", "alpha")
	_, err := runCLI(t, "add", src, "--dest", "/inbox")
	require.NoError(t, err)

	// Rename in place (dest is a non-existent name in an existing dir).
	_, err = runCLI(t, "mv", "/inbox/a.txt", "/inbox/b.txt")
	require.NoError(t, err)
	c, err := daemonconn.Ensure(context.Background())
	require.NoError(t, err)
	movedByID, err := c.API().ResolvePath(context.Background(), &apiclient.ResolvePathRequestOptions{Query: &apiclient.ResolvePathQuery{Path: "/inbox/b.txt"}})

	require.NoError(t, err)

	out, err := runCLI(t, "ls", "/inbox")
	require.NoError(t, err)
	assert.NotContains(t, out, "a.txt", "renamed source must be vacated")

	// Move into an existing directory, keeping the name.
	seed := writeSourceFile(t, "seed.txt", "s")
	_, err = runCLI(t, "add", seed, "--dest", "/filed")
	require.NoError(t, err)
	_, err = runCLI(t, "mv", formatNodeSelector(movedByID.ID), "/filed")
	require.NoError(t, err)

	out, err = runCLI(t, "ls", "/filed")
	require.NoError(t, err)
	assert.Contains(t, out, "b.txt")

	out, err = runCLI(t, "ls", "/inbox")
	require.NoError(t, err)
	assert.NotContains(t, out, "b.txt", "moved source must be vacated")
}

func TestMvBatchAppliesOnePlan(t *testing.T) {
	setupVaultHome(t)
	firstSource := writeSourceFile(t, "first.txt", "first")
	secondSource := writeSourceFile(t, "second.txt", "second")
	_, err := runCLI(t, "add", firstSource, "--dest", "/left")
	require.NoError(t, err)
	_, err = runCLI(t, "add", secondSource, "--dest", "/right")
	require.NoError(t, err)
	c, err := daemonconn.Ensure(context.Background())
	require.NoError(t, err)
	second, err := c.API().ResolvePath(context.Background(), &apiclient.ResolvePathRequestOptions{Query: &apiclient.ResolvePathQuery{Path: "/right/second.txt"}})

	require.NoError(t, err)
	plan := filepath.Join(t.TempDir(), "move-plan.json")
	planBody := fmt.Sprintf(`{"moves":[
		{"source":"/left/first.txt","destination":"/right/second.txt"},
		{"source":"id:%d","destination":"/left/first.txt"}
	]}`, second.ID)
	require.NoError(t, os.WriteFile(plan, []byte(planBody), 0o600))

	out, err := runCLI(t, "mv", "batch", plan)
	require.NoError(t, err)
	assert.Contains(t, out, `"/left/first.txt" -> "/right/second.txt"`)
	assert.Contains(t, out, `"/right/second.txt" -> "/left/first.txt"`)
	out, err = runCLI(t, "cat", "/right/second.txt")
	require.NoError(t, err)
	assert.Equal(t, "first", out)
	out, err = runCLI(t, "cat", "/left/first.txt")
	require.NoError(t, err)
	assert.Equal(t, "second", out)
}

func TestMvBatchRejectsUnknownPlanFieldsBeforeDaemonStart(t *testing.T) {
	home := t.TempDir()
	t.Setenv("DOCBANK_HOME", home)
	plan := filepath.Join(t.TempDir(), "move-plan.json")
	require.NoError(t, os.WriteFile(plan, []byte(
		`{"moves":[{"source":"/a","destination":"/b","surprise":true}]}`), 0o600))

	_, err := runCLI(t, "mv", "batch", plan)
	require.Error(t, err)
	var classified *exitError
	require.ErrorAs(t, err, &classified)
	assert.Equal(t, exitUsage, classified.code)
	records, listErr := daemonconn.RuntimeStore(home).List()
	require.NoError(t, listErr)
	assert.Empty(t, records)
}

func TestMvOntoSelfFails(t *testing.T) {
	setupVaultHome(t)
	src := writeSourceFile(t, "a.txt", "alpha")
	_, err := runCLI(t, "add", src, "--dest", "/inbox")
	require.NoError(t, err)

	_, err = runCLI(t, "mv", "/inbox/a.txt", "/inbox/a.txt")
	require.ErrorIs(t, err, corestore.ErrExists)
}

func TestRmRestoreRoundTrip(t *testing.T) {
	setupVaultHome(t)
	src := writeSourceFile(t, "a.txt", "alpha")
	_, err := runCLI(t, "add", src, "--dest", "/inbox")
	require.NoError(t, err)

	c, err := daemonconn.Ensure(context.Background())
	require.NoError(t, err)
	node, err := c.API().ResolvePath(context.Background(), &apiclient.ResolvePathRequestOptions{Query: &apiclient.ResolvePathQuery{Path: "/inbox/a.txt"}})

	require.NoError(t, err)

	// rm prints the same copyable selector accepted by restore.
	out, err := runCLI(t, "rm", formatNodeSelector(node.ID))
	require.NoError(t, err)
	assert.Contains(t, out, "trashed")
	m := regexp.MustCompile(`\[(id:\d+)\]`).FindStringSubmatch(out)
	require.Len(t, m, 2)

	out, err = runCLI(t, "trash", "list")
	require.NoError(t, err)
	assert.Contains(t, out, "a.txt")
	assert.Regexp(t, `\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}Z`, out)
	assert.NotRegexp(t, `T\d{2}:\d{2}:\d{2}\.\d+Z`, out)

	_, err = runCLI(t, "restore", m[1])
	require.NoError(t, err)
	out, err = runCLI(t, "ls", "/inbox")
	require.NoError(t, err)
	assert.Contains(t, out, "a.txt")
}

func TestTrashedIDSelectorsRespectLiveCommandBoundary(t *testing.T) {
	setupVaultHome(t)
	src := writeSourceFile(t, "record.txt", "retained while trashed")
	_, err := runCLI(t, "add", src, "--dest", "/archive")
	require.NoError(t, err)
	c, err := daemonconn.Ensure(t.Context())
	require.NoError(t, err)
	dir, err := c.API().ResolvePath(t.Context(), &apiclient.ResolvePathRequestOptions{Query: &apiclient.ResolvePathQuery{Path: "/archive"}})

	require.NoError(t, err)
	file, err := c.API().ResolvePath(t.Context(), &apiclient.ResolvePathRequestOptions{Query: &apiclient.ResolvePathQuery{Path: "/archive/record.txt"}})

	require.NoError(t, err)
	dirSelector := formatNodeSelector(dir.ID)
	fileSelector := formatNodeSelector(file.ID)

	_, err = runCLI(t, "rm", dirSelector)
	require.NoError(t, err)

	// Stable identity remains useful for read-only inspection in trash.
	out, err := runCLI(t, "cat", fileSelector)
	require.NoError(t, err, out)
	assert.Equal(t, "retained while trashed", out)
	out, err = runCLI(t, "versions", "list", fileSelector, "--json")
	require.NoError(t, err, out)
	var versions api.ContentVersionPage
	require.NoError(t, json.Unmarshal([]byte(out), &versions))
	assert.Equal(t, 1, versions.Total)

	_, err = runCLI(t, "tag", "create", "review")
	require.NoError(t, err)
	for _, args := range [][]string{
		{"ls", dirSelector},
		{"tree", dirSelector},
		{"mv", fileSelector, "/record.txt"},
		{"rm", fileSelector},
		{"edit", fileSelector, "--editor", "true"},
		{"tag", "assign", "review", fileSelector},
		{"versions", "prune", fileSelector, "--all-prior"},
	} {
		_, runErr := runCLI(t, args...)
		require.ErrorContains(t, runErr, "node is trashed", args)
		assert.Equal(t, exitNotFound, commandExitCode(runErr, true), args)
	}
}

func TestTreeMutationJSONReceipts(t *testing.T) {
	setupVaultHome(t)
	src := writeSourceFile(t, "a.txt", "alpha")
	_, err := runCLI(t, "add", src, "--dest", "/inbox")
	require.NoError(t, err)

	out, err := runCLI(t, "mv", "/inbox/a.txt", "/inbox/b.txt", "--json")
	require.NoError(t, err, out)
	var moved api.Node
	require.NoError(t, json.Unmarshal([]byte(out), &moved))
	assert.Equal(t, "/inbox/b.txt", moved.Path)
	assert.Equal(t, "b.txt", moved.Name)
	assert.Empty(t, moved.TrashedAt)

	out, err = runCLI(t, "rm", "/inbox/b.txt", "--json")
	require.NoError(t, err, out)
	var trashed api.Node
	require.NoError(t, json.Unmarshal([]byte(out), &trashed))
	assert.Equal(t, moved.ID, trashed.ID)
	assert.Equal(t, "/inbox/b.txt", trashed.Path, "trash receipt retains the pre-trash path")
	assert.NotEmpty(t, trashed.TrashedAt)
	assert.Greater(t, trashed.Revision, moved.Revision)

	out, err = runCLI(t, "restore", strconv.FormatInt(trashed.ID, 10), "--json")
	require.NoError(t, err, out)
	var restored api.Node
	require.NoError(t, json.Unmarshal([]byte(out), &restored))
	assert.Equal(t, moved.ID, restored.ID)
	assert.Equal(t, "/inbox/b.txt", restored.Path)
	assert.Empty(t, restored.TrashedAt)
	assert.Greater(t, restored.Revision, trashed.Revision)
}

func TestSearchCLI(t *testing.T) {
	setupVaultHome(t)
	src := writeSourceFile(t, "insurance-2026.txt", "policy")
	other := writeSourceFile(t, "insurance-draft.txt", "draft")
	archive := writeSourceFile(t, "insurance-archive.txt", "archive")
	_, err := runCLI(t, "add", src, other, "--dest", "/inbox")
	require.NoError(t, err)
	_, err = runCLI(t, "add", archive, "--dest", "/other")
	require.NoError(t, err)

	out, err := runCLI(t, "search", "insurance")
	require.NoError(t, err)
	assert.Contains(t, out, "/inbox/insurance-2026.txt")
	assert.Contains(t, out, "/inbox/insurance-draft.txt")

	out, err = runCLI(t, "tag", "create", "renewal", "--json")
	require.NoError(t, err, out)
	var tag api.Tag
	require.NoError(t, json.Unmarshal([]byte(out), &tag))
	_, err = runCLI(t, "tag", "assign", "renewal", "/inbox/insurance-2026.txt")
	require.NoError(t, err)

	out, err = runCLI(t, "search", "insurance", "--tag", "renewal")
	require.NoError(t, err, out)
	assert.Contains(t, out, "/inbox/insurance-2026.txt")
	assert.NotContains(t, out, "/inbox/insurance-draft.txt")
	out, err = runCLI(t, "search", "insurance", "--tag", tag.ID, "--json")
	require.NoError(t, err, out)
	var report api.SearchReport
	require.NoError(t, json.Unmarshal([]byte(out), &report))
	assert.Equal(t, tag.ID, report.TagID)
	require.Len(t, report.Hits, 1)
	assert.Equal(t, "/inbox/insurance-2026.txt", report.Hits[0].Path)
	out, err = runCLI(t, "search", "--tag", "renewal", "--json")
	require.NoError(t, err, out)
	require.NoError(t, json.Unmarshal([]byte(out), &report))
	require.Len(t, report.Hits, 1)
	assert.Equal(t, "filter", report.Hits[0].Match)

	out, err = runCLI(t, "search", "insurance", "--mime-type", "TEXT/PLAIN", "--json")
	require.NoError(t, err, out)
	require.NoError(t, json.Unmarshal([]byte(out), &report))
	assert.Equal(t, "text/plain", report.MIMEType)
	require.Len(t, report.Hits, 3)

	out, err = runCLI(t, "ls", "/inbox", "--json")
	require.NoError(t, err, out)
	var inbox directoryListing
	require.NoError(t, json.Unmarshal([]byte(out), &inbox))
	out, err = runCLI(t, "search", "insurance", "--under", "/inbox", "--json")
	require.NoError(t, err, out)
	require.NoError(t, json.Unmarshal([]byte(out), &report))
	assert.Equal(t, inbox.Directory.ID, report.UnderNodeID)
	require.Len(t, report.Hits, 2)
	for _, hit := range report.Hits {
		assert.Contains(t, hit.Path, "/inbox/")
	}
	out, err = runCLI(t, "search", "insurance", "--under",
		formatNodeSelector(inbox.Directory.ID))
	require.NoError(t, err, out)
	assert.NotContains(t, out, "/other/")

	out, err = runCLI(t, "search", "insurance",
		"--modified-since", "2000-01-01T00:00:00-05:00",
		"--modified-before", "2100-01-01T00:00:00Z", "--json")
	require.NoError(t, err, out)
	require.NoError(t, json.Unmarshal([]byte(out), &report))
	assert.Equal(t, "2000-01-01T05:00:00.000000000Z", report.ModifiedSince)
	assert.Equal(t, "2100-01-01T00:00:00.000000000Z", report.ModifiedBefore)
	require.Len(t, report.Hits, 3)
}

func TestSearchCLIReportsTruncation(t *testing.T) {
	setupVaultHome(t)
	srcA := writeSourceFile(t, "report-a.txt", "alpha")
	srcB := writeSourceFile(t, "report-b.txt", "bravo")
	_, err := runCLI(t, "add", srcA, srcB, "--dest", "/inbox")
	require.NoError(t, err)

	out, err := runCLI(t, "search", "report", "--limit", "1")
	require.NoError(t, err)
	assert.Contains(t, out, "more than 1 result")
	assert.Contains(t, out, "increase --limit")

	_, err = runCLI(t, "search", "report", "--limit", "0")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "between 1 and 1000")

	_, err = runCLI(t, "search")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "search query is required")
}

func TestSearchCLIAtTheMaximumLimitDoesNotAskForMore(t *testing.T) {
	command := &cobra.Command{}
	var out bytes.Buffer
	command.SetOut(&out)
	require.NoError(t, writeSearchReport(command, api.SearchReport{Limit: maxSearchLimit, Truncated: true,
		Hits: []api.SearchHit{{Node: api.Node{ID: 1}, Path: "/report.txt", Match: "name"}}}, "", ""))
	assert.Contains(t, out.String(), "narrow the query")
	assert.NotContains(t, out.String(), "increase --limit")
}

func TestTrashEmpty(t *testing.T) {
	setupVaultHome(t)
	src := writeSourceFile(t, "a.txt", "alpha")
	_, err := runCLI(t, "add", src, "--dest", "/inbox")
	require.NoError(t, err)
	_, err = runCLI(t, "rm", "/inbox/a.txt")
	require.NoError(t, err)

	out, err := runCLI(t, "trash", "empty")
	require.NoError(t, err)
	assert.Contains(t, out, "1 trashed root")
	assert.Contains(t, out, "dry run")

	// Dry run leaves the node in trash.
	out, err = runCLI(t, "trash", "list")
	require.NoError(t, err)
	assert.Contains(t, out, "a.txt")

	out, err = runCLI(t, "trash", "empty", "--run")
	require.NoError(t, err)
	assert.Contains(t, out, "deleted 1")

	out, err = runCLI(t, "trash", "list")
	require.NoError(t, err)
	assert.Contains(t, out, "trash is empty")
}

func TestTreeRejectsFileWithoutOutput(t *testing.T) {
	setupVaultHome(t)
	src := writeSourceFile(t, "a.txt", "alpha")
	_, err := runCLI(t, "add", src, "--dest", "/inbox")
	require.NoError(t, err)

	out, err := runCLI(t, "tree", "/inbox/a.txt")
	require.ErrorIs(t, err, corestore.ErrNotDir)
	assert.Empty(t, out, "tree must not emit partial output before failing")
}

func TestTrashEmptyRejectsNegativeAge(t *testing.T) {
	setupVaultHome(t)
	src := writeSourceFile(t, "a.txt", "alpha")
	_, err := runCLI(t, "add", src, "--dest", "/inbox")
	require.NoError(t, err)
	_, err = runCLI(t, "rm", "/inbox/a.txt")
	require.NoError(t, err)

	_, err = runCLI(t, "trash", "empty", "--older-than=-1h")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "negative")

	// Nothing was deleted.
	out, err := runCLI(t, "trash", "list")
	require.NoError(t, err)
	assert.Contains(t, out, "a.txt")
}

func TestGcReclaimsUnreachableBlobs(t *testing.T) {
	home := setupVaultHome(t)
	// Use NUL-prefixed .bin files so text extraction does not retain the blobs.
	src := writeSourceFile(t, "a.bin", "\x00alpha")
	_, err := runCLI(t, "add", src, "--dest", "/inbox")
	require.NoError(t, err)

	// Nothing to collect while the node is live.
	out, err := runCLI(t, "gc")
	require.NoError(t, err)
	assert.Contains(t, out, "0 candidate")

	_, err = runCLI(t, "rm", "/inbox/a.bin")
	require.NoError(t, err)
	_, err = runCLI(t, "trash", "empty", "--run")
	require.NoError(t, err)

	// Dry-run reports but does not delete.
	out, err = runCLI(t, "gc")
	require.NoError(t, err)
	assert.Contains(t, out, "1 candidate")
	blobFiles, err := filepath.Glob(filepath.Join(home, "blobs", "??", "*"))
	require.NoError(t, err)
	assert.Len(t, blobFiles, 1)

	// --run deletes file and rows.
	out, err = runCLI(t, "gc", "--run")
	require.NoError(t, err)
	assert.Contains(t, out, "reclaimed")
	blobFiles, err = filepath.Glob(filepath.Join(home, "blobs", "??", "*"))
	require.NoError(t, err)
	assert.Empty(t, blobFiles)

	// Re-run converges.
	out, err = runCLI(t, "gc")
	require.NoError(t, err)
	assert.Contains(t, out, "0 candidate")
}

func TestStorageStatusHumanAndJSON(t *testing.T) {
	_ = setupVaultHome(t)
	src := writeSourceFile(t, "a.txt", "alpha")
	_, err := runCLI(t, "add", src, "--dest", "/inbox")
	require.NoError(t, err)

	out, err := runCLI(t, "storage", "status")
	require.NoError(t, err)
	assert.Contains(t, out, "loose: 1 blob(s), 5 byte(s)")
	assert.Contains(t, out, "packed: 0 live blob(s) in 0 pack(s)")
	assert.Contains(t, out, `store "primary"`)
	assert.Contains(t, out, "1 object(s), 5 stored byte(s)")

	out, err = runCLI(t, "storage", "status", "--json")
	require.NoError(t, err)
	var status api.StorageStatus
	require.NoError(t, json.Unmarshal([]byte(out), &status))
	assert.Equal(t, 1, status.LooseBlobs)
	assert.Equal(t, int64(5), status.LooseBytes)
	require.Len(t, status.Stores, 1)
	assert.Equal(t, int64(1), status.Stores[0].SoleAuthorityObjects)
	assert.Equal(t, int64(1), status.Stores[0].AffectedDocuments)
}

func TestStorageAddListDetachAndUnregister(t *testing.T) {
	home := t.TempDir()
	namespace := filepath.Join(t.TempDir(), "archive")
	t.Setenv("DOCBANK_HOME", home)
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(
		"[store_bindings.archive_nas]\nkind = \"filesystem\"\npath = "+
			strconv.Quote(filepath.ToSlash(namespace))+"\npriority = 25\n",
	), 0o600))
	startTestDaemon(t, home)

	out, err := runCLI(t, "storage", "add", "archive",
		"--binding", "archive_nas", "--json")
	require.NoError(t, err)
	var preview api.BlobStorePreview
	require.NoError(t, json.Unmarshal([]byte(out), &preview))
	assert.Equal(t, "create", preview.MarkerAction)

	out, err = runCLI(t, "storage", "add", "--run", "--token", preview.PreviewToken)
	require.NoError(t, err)
	assert.Contains(t, out, `attached store "archive"`)

	out, err = runCLI(t, "storage", "list", "--refresh", "--json")
	require.NoError(t, err)
	var stores []api.BlobStore
	require.NoError(t, json.Unmarshal([]byte(out), &stores))
	require.Len(t, stores, 2)
	assert.Equal(t, "online", stores[1].State)

	_, err = runCLI(t, "storage", "detach", stores[1].ID)
	require.NoError(t, err)
	_, err = runCLI(t, "storage", "unregister", stores[1].ID)
	require.NoError(t, err)
}

func TestStoragePlacementPreviewRunAndDurableReceipt(t *testing.T) {
	home := t.TempDir()
	namespace := filepath.Join(t.TempDir(), "archive")
	t.Setenv("DOCBANK_HOME", home)
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(
		"[store_bindings.archive_nas]\nkind = \"filesystem\"\npath = "+
			strconv.Quote(filepath.ToSlash(namespace))+"\npriority = 25\n",
	), 0o600))
	startTestDaemon(t, home)
	out, err := runCLI(t, "storage", "add", "archive",
		"--binding", "archive_nas", "--json")
	require.NoError(t, err)
	var registration api.BlobStorePreview
	require.NoError(t, json.Unmarshal([]byte(out), &registration))
	_, err = runCLI(t, "storage", "add", "--run", "--token", registration.PreviewToken)
	require.NoError(t, err)

	src := writeSourceFile(t, "record.txt", "placed and still readable")
	_, err = runCLI(t, "add", src, "--dest", "/inbox")
	require.NoError(t, err)
	out, err = runCLI(t, "storage", "place", "/inbox/record.txt",
		"--to", "archive", "--json")
	require.NoError(t, err)
	var preview api.StoragePlacementPreview
	require.NoError(t, json.Unmarshal([]byte(out), &preview))
	assert.Equal(t, int64(1), preview.Objects)
	assert.Equal(t, int64(len("placed and still readable")), preview.TransferBytes)
	assert.Equal(t, preview.TransferBytes, preview.ReadBackBytes)
	assert.Zero(t, preview.RemoteEgressBytes)
	assert.Zero(t, preview.ScratchBytes)
	assert.Zero(t, preview.RetirableBytes)

	out, err = runCLI(t, "storage", "place", "--run", "--token",
		preview.PreviewToken, "--json")
	require.NoError(t, err)
	var started api.StorageOperation
	require.NoError(t, json.Unmarshal([]byte(out), &started))
	require.NoError(t, waitForStorageOperation(t, started.ID))

	out, err = runCLI(t, "jobs", "show", started.ID, "--json")
	require.NoError(t, err)
	var completed api.StorageOperation
	require.NoError(t, json.Unmarshal([]byte(out), &completed))
	assert.Equal(t, "completed", completed.State)
	assert.Equal(t, int64(1), completed.CompletedObjects)
	assert.Equal(t, int64(1), completed.CopiedObjects)

	contentHash := sha256.Sum256([]byte("placed and still readable"))
	hash := hex.EncodeToString(contentHash[:])
	layout, err := packstore.NewLayout(namespace, packstore.LayoutOptions{
		Staging: packstore.StagingStoreDirectory, StagingDir: "tmp",
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(
		layout.LoosePath(packstore.Hash(hash)), []byte("damaged"), 0o600,
	))
	out, err = runCLI(t, "storage", "repair", hash,
		"--store", "archive", "--json")
	require.NoError(t, err)
	var recovery api.StorageRecoveryPreview
	require.NoError(t, json.Unmarshal([]byte(out), &recovery))
	out, err = runCLI(t, "storage", "repair", "--run", "--token",
		recovery.PreviewToken, "--json")
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal([]byte(out), &started))
	require.NoError(t, waitForStorageOperation(t, started.ID))
	repaired, err := os.ReadFile(layout.LoosePath(packstore.Hash(hash)))
	require.NoError(t, err)
	assert.Equal(t, "placed and still readable", string(repaired))

	out, err = runCLI(t, "storage", "place", "/inbox/record.txt",
		"--to", "archive", "--move", "--json")
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal([]byte(out), &preview))
	assert.Zero(t, preview.TransferBytes)
	assert.Equal(t, int64(len("placed and still readable")), preview.RetirableBytes)
	out, err = runCLI(t, "storage", "place", "--run", "--token",
		preview.PreviewToken, "--json")
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal([]byte(out), &started))
	require.NoError(t, waitForStorageOperation(t, started.ID))

	outputPath := filepath.Join(t.TempDir(), "record.txt")
	_, err = runCLI(t, "get", "/inbox/record.txt", outputPath)
	require.NoError(t, err)
	got, err := os.ReadFile(outputPath)
	require.NoError(t, err)
	assert.Equal(t, "placed and still readable", string(got))

	out, err = runCLI(t, "storage", "evacuate", "archive", "--json")
	require.NoError(t, err)
	var evacuation api.StoragePlacementPreview
	require.NoError(t, json.Unmarshal([]byte(out), &evacuation))
	assert.Equal(t, int64(1), evacuation.Objects)
	assert.Equal(t, int64(len("placed and still readable")), evacuation.TransferBytes)
	out, err = runCLI(t, "storage", "evacuate", "--run", "--token",
		evacuation.PreviewToken, "--json")
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal([]byte(out), &started))
	require.NoError(t, waitForStorageOperation(t, started.ID))

	out, err = runCLI(t, "storage", "status", "archive", "--json")
	require.NoError(t, err)
	var evacuated api.BlobStore
	require.NoError(t, json.Unmarshal([]byte(out), &evacuated))
	assert.Equal(t, "detached", evacuated.Lifecycle)
	secondOutput := filepath.Join(t.TempDir(), "record.txt")
	_, err = runCLI(t, "get", "/inbox/record.txt", secondOutput)
	require.NoError(t, err)
}

func waitForStorageOperation(t *testing.T, id string) error {
	t.Helper()
	daemonservertest.Settle(t)
	out, err := runCLI(t, "jobs", "show", id, "--json")
	if err != nil {
		return err
	}
	var operation api.StorageOperation
	if err := json.Unmarshal([]byte(out), &operation); err != nil {
		return err
	}
	if operation.State != "completed" {
		return fmt.Errorf("storage operation ended %s: %s", operation.State, operation.Error)
	}
	return nil
}

func TestInfoHumanAndJSON(t *testing.T) {
	home := setupVaultHome(t)
	canonicalHome, err := filepath.EvalSymlinks(home)
	require.NoError(t, err)
	src := writeSourceFile(t, "identity.txt", "stable vault")
	_, err = runCLI(t, "add", src, "--dest", "/inbox")
	require.NoError(t, err)

	out, err := runCLI(t, "info")
	require.NoError(t, err)
	assert.Contains(t, out, "vault: ")
	assert.Contains(t, out, "home: "+strconv.Quote(canonicalHome))
	assert.Contains(t, out, "live: 1 file(s), 1 folder(s)")
	assert.Contains(t, out, "history: 1 version(s), 12 logical byte(s)")
	assert.Contains(t, out, "blob storage: 12 stored byte(s)")

	out, err = runCLI(t, "info", "--json")
	require.NoError(t, err)
	var info api.VaultInfo
	require.NoError(t, json.Unmarshal([]byte(out), &info))
	assert.Equal(t, canonicalHome, info.VaultPath)
	assert.NotEmpty(t, info.VaultID)
	assert.Equal(t, int64(1), info.LiveFiles)
	assert.Equal(t, int64(1), info.LiveDirectories)
	assert.Equal(t, int64(1), info.ContentVersions)
	assert.Equal(t, int64(1), info.TrackedBlobs)
	assert.Equal(t, 1, info.Storage.LooseBlobs)
}

func TestBackupInitCreateListVerifyCLI(t *testing.T) {
	home := t.TempDir()
	repoPath := filepath.Join(t.TempDir(), "repo")
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(
		"[backup]\nrepo = \""+filepath.ToSlash(repoPath)+"\"\n"), 0o600))
	t.Setenv("DOCBANK_HOME", home)
	startTestDaemon(t, home)

	out, err := runCLI(t, "backup", "init")
	require.NoError(t, err)
	assert.Contains(t, out, "initialized backup repository")

	src := writeSourceFile(t, "archive.txt", "durable backup")
	_, err = runCLI(t, "add", src, "--dest", "/inbox")
	require.NoError(t, err)
	out, err = runCLI(t, "backup", "create", "--tag", "first", "--jobs", "1")
	require.NoError(t, err)
	assert.Contains(t, out, "created snapshot")
	assert.Contains(t, out, "1 file(s), 1 blob(s)")
	assert.Contains(t, out, "0 photo asset(s), 0 photo file(s), 0 verified photo byte(s)")
	for _, stage := range []string{"freeze:", "metadata:", "attachments:", "seal:"} {
		assert.Contains(t, out, stage)
	}

	out, err = runCLI(t, "backup", "create", "--tag", "json", "--jobs", "1", "--json")
	require.NoError(t, err)
	var created api.BackupSnapshot
	require.NoError(t, json.Unmarshal([]byte(out), &created), "--json must contain no progress lines")
	assert.Equal(t, "json", created.Tag)

	out, err = runCLI(t, "backup", "list")
	require.NoError(t, err)
	assert.Contains(t, out, "SNAPSHOT")
	assert.Contains(t, out, "first")
	out, err = runCLI(t, "backup", "list", "--json")
	require.NoError(t, err)
	var listed api.BackupSnapshotList
	require.NoError(t, json.Unmarshal([]byte(out), &listed))
	require.Len(t, listed.Items, 2)
	assert.Equal(t, backupapp.MetadataFormat, listed.Items[0].MetadataFormat)

	out, err = runCLI(t, "backup", "verify", "--all", "--jobs", "1", "--progress", "plain")
	require.NoError(t, err)
	assert.Contains(t, out, "verify:")
	assert.Contains(t, out, "verified 2 snapshot(s)")
	assert.Contains(t, out, "0 problem(s)")

	out, err = runCLI(t, "backup", "verify", created.ID, "--quick", "--json")
	require.NoError(t, err)
	var verification api.BackupVerifyReport
	require.NoError(t, json.Unmarshal([]byte(out), &verification),
		"--json must contain no progress lines")
	assert.Equal(t, []string{created.ID}, verification.Snapshots)
	assert.Positive(t, verification.BytesRead, "quick verification still reads metadata")

	_, err = runCLI(t, "backup", "verify", created.ID, "--all")
	require.ErrorContains(t, err, "mutually exclusive")

	restoreTarget := filepath.Join(t.TempDir(), "human-restore")
	out, err = runCLI(t, "backup", "restore", created.ID, "--target", restoreTarget,
		"--jobs", "1", "--progress", "plain")
	require.NoError(t, err)
	for _, stage := range []string{
		"metadata:", "attachments:", "integrity:", "statistics:",
	} {
		assert.Contains(t, out, stage)
	}
	assert.Contains(t, out, "restored snapshot "+created.ID)
	assert.Contains(t, out, "1 packed in 1 pack(s), 0 loose")
	assert.Contains(t, out, "restored storage: 0 loose file(s), 1 live packed blob(s) in 1 pack(s)")
	assert.Contains(t, out, "pending repack:")
	assert.Contains(t, out, "proof: content verified, SQLite integrity ok, manifest stats match")

	jsonRestoreTarget := filepath.Join(t.TempDir(), "json-restore")
	out, err = runCLI(t, "backup", "restore", "--target", jsonRestoreTarget,
		"--jobs", "1", "--json")
	require.NoError(t, err)
	var restoreReport api.BackupRestoreReport
	require.NoError(t, json.Unmarshal([]byte(out), &restoreReport),
		"--json must contain no progress lines")
	assert.Equal(t, created.ID, restoreReport.SnapshotID)
	targetInfo, err := os.Stat(jsonRestoreTarget)
	require.NoError(t, err)
	reportedTargetInfo, err := os.Stat(restoreReport.Target)
	require.NoError(t, err)
	assert.True(t, os.SameFile(targetInfo, reportedTargetInfo),
		"report target must identify the requested directory")
	assert.True(t, restoreReport.Proof.ContentVerified)
	assert.True(t, restoreReport.Proof.SQLiteIntegrity)
	assert.True(t, restoreReport.Proof.ManifestStats)
	require.NotNil(t, restoreReport.Storage)
	assert.Positive(t, restoreReport.Storage.DeadPackedBytes)
	assert.Empty(t, restoreReport.StorageWarning)

	overwriteTarget := filepath.Join(t.TempDir(), "overwrite-restore")
	require.NoError(t, os.MkdirAll(overwriteTarget, 0o700))
	marker := filepath.Join(overwriteTarget, "keep.txt")
	require.NoError(t, os.WriteFile(marker, []byte("keep"), 0o600))
	_, err = runCLI(t, "backup", "restore", "--target", overwriteTarget, "--jobs", "1", "--json")
	require.ErrorContains(t, err, "not empty")
	markerBytes, err := os.ReadFile(marker)
	require.NoError(t, err)
	assert.Equal(t, "keep", string(markerBytes))
	out, err = runCLI(t, "backup", "restore", "--target", overwriteTarget,
		"--overwrite", "--jobs", "1", "--json")
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal([]byte(out), &restoreReport))
	markerBytes, err = os.ReadFile(marker)
	require.NoError(t, err)
	assert.Equal(t, "keep", string(markerBytes), "overwrite merges unrelated files")

	repo, err := backup.Open(repoPath)
	require.NoError(t, err)
	verified, err := backup.Verify(t.Context(), repo, backupapp.New("test"), backup.VerifyOptions{})
	require.NoError(t, err)
	assert.Empty(t, verified.Problems)

	manifests, err := repo.ListSnapshots()
	require.NoError(t, err)
	require.Len(t, manifests, 2)
	manifest := manifests[0]
	require.NotEmpty(t, manifest.NewPacks)
	packID := manifest.NewPacks[0]
	packPath := repo.Path("packs", packID[:2], packID+packstore.PackExt)
	packBytes, err := os.ReadFile(packPath)
	require.NoError(t, err)
	packBytes[len(packBytes)/3] ^= 1
	require.NoError(t, os.WriteFile(packPath, packBytes, 0o600))

	out, err = runCLI(t, "backup", "verify", manifest.SnapshotID, "--jobs", "1", "--json")
	require.ErrorContains(t, err, "found")
	require.NoError(t, json.Unmarshal([]byte(out), &verification),
		"failed JSON proof must remain one machine-readable report")
	assert.NotEmpty(t, verification.Problems)
	assert.Equal(t, manifest.SnapshotID, verification.Problems[0].SnapshotID)
}

func TestStoragePackBudgetAndJSON(t *testing.T) {
	_ = setupVaultHome(t)
	for name, content := range map[string]string{"a.txt": "alpha", "b.txt": "bravo"} {
		src := writeSourceFile(t, name, content)
		_, err := runCLI(t, "add", src, "--dest", "/inbox")
		require.NoError(t, err)
	}

	out, err := runCLI(t, "storage", "pack", "--max-bytes", "1")
	require.NoError(t, err)
	assert.Contains(t, out, "packed 1 blob(s)")
	assert.Contains(t, out, "byte budget exhausted")

	out, err = runCLI(t, "storage", "pack", "--json")
	require.NoError(t, err)
	var report api.StoragePackReport
	require.NoError(t, json.Unmarshal([]byte(out), &report))
	assert.Equal(t, 1, report.BlobsPacked)
	assert.False(t, report.BudgetExhausted)

	out, err = runCLI(t, "storage", "status", "--json")
	require.NoError(t, err)
	var status api.StorageStatus
	require.NoError(t, json.Unmarshal([]byte(out), &status))
	assert.Zero(t, status.LooseBlobs)
	assert.Equal(t, int64(2), status.PackedBlobs)
}

// measureRepackAgesAhead makes the in-process daemon's repacks measure pack
// ages a second ahead. A pack written moments earlier then passes
// --min-age 1ns without the test relying on the clock moving.
func measureRepackAgesAhead(t *testing.T) {
	t.Helper()
	previous := daemonserver.RepackNow
	daemonserver.RepackNow = func() time.Time { return time.Now().Add(time.Second) }
	t.Cleanup(func() { daemonserver.RepackNow = previous })
}

func TestStorageRepackJSON(t *testing.T) {
	_ = setupVaultHome(t)
	measureRepackAgesAhead(t)
	// Use NUL-prefixed .bin files so text extraction does not retain the blobs.
	for name, content := range map[string]string{
		"keep.bin": "\x00keep", "drop-a.bin": "\x00drop a", "drop-b.bin": "\x00drop b",
	} {
		src := writeSourceFile(t, name, content)
		_, err := runCLI(t, "add", src, "--dest", "/inbox")
		require.NoError(t, err)
	}
	_, err := runCLI(t, "storage", "pack")
	require.NoError(t, err)
	for _, path := range []string{"/inbox/drop-a.bin", "/inbox/drop-b.bin"} {
		_, err = runCLI(t, "rm", path)
		require.NoError(t, err)
	}
	_, err = runCLI(t, "trash", "empty", "--run")
	require.NoError(t, err)
	_, err = runCLI(t, "gc", "--run")
	require.NoError(t, err)

	out, err := runCLI(t, "storage", "repack", "--min-age", "1ns",
		"--min-dead-bytes", "1", "--json")
	require.NoError(t, err)
	var report api.StorageRepackReport
	require.NoError(t, json.Unmarshal([]byte(out), &report))
	assert.Equal(t, 1, report.PacksRewritten)
	assert.Equal(t, 1, report.PacksRemoved)
	assert.Equal(t, 1, report.BlobsRepacked)

	out, err = runCLI(t, "storage", "status", "--json")
	require.NoError(t, err)
	var status api.StorageStatus
	require.NoError(t, json.Unmarshal([]byte(out), &status))
	assert.Zero(t, status.DeadPackedBytes)
}

func TestVerifyDetectsMissingAndCorrupt(t *testing.T) {
	home := setupVaultHome(t)
	srcA := writeSourceFile(t, "a.txt", "alpha")
	srcB := writeSourceFile(t, "b.txt", "beta")
	_, err := runCLI(t, "add", srcA, srcB, "--dest", "/inbox")
	require.NoError(t, err)

	out, err := runCLI(t, "verify")
	require.NoError(t, err)
	assert.Contains(t, out, "2 blob(s) ok")

	alphaSum := sha256.Sum256([]byte("alpha"))
	alphaHash := hex.EncodeToString(alphaSum[:])
	betaSum := sha256.Sum256([]byte("beta"))
	betaHash := hex.EncodeToString(betaSum[:])

	// Blobs are hash-named; find each by its expected hash rather than
	// assuming Glob's return order matches insertion order.
	blobFiles, err := filepath.Glob(filepath.Join(home, "blobs", "??", "*"))
	require.NoError(t, err)
	require.Len(t, blobFiles, 2)
	var alphaPath, betaPath string
	for _, p := range blobFiles {
		switch filepath.Base(p) {
		case alphaHash:
			alphaPath = p
		case betaHash:
			betaPath = p
		}
	}
	require.NotEmpty(t, alphaPath, "alpha blob not found among %v", blobFiles)
	require.NotEmpty(t, betaPath, "beta blob not found among %v", blobFiles)

	// Tamper alpha's blob, delete beta's.
	require.NoError(t, os.WriteFile(alphaPath, []byte("tampered"), 0o600))
	require.NoError(t, os.Remove(betaPath))

	out, err = runCLI(t, "verify")
	require.Error(t, err)
	assert.Contains(t, out, "corrupt: "+alphaHash)
	assert.Contains(t, out, "missing: "+betaHash)

	var stdout, stderr bytes.Buffer
	code := runProcess([]string{"verify"}, &stdout, &stderr)
	assert.Equal(t, exitIntegrity, code)
	assert.Contains(t, stdout.String(), "2 problem(s)")
	assert.Contains(t, stderr.String(), "verify found 2 problem(s)")
}

// A validation failure exits before RunE, so nothing command-side can reset
// the parsed flag; the runCLI wrapper must prevent the stale --dest from
// leaking into the next invocation.
func TestAddDestDoesNotLeakAcrossValidationFailure(t *testing.T) {
	setupVaultHome(t)

	_, err := runCLI(t, "add", "--dest", "/leaked") // no sources: MinimumNArgs fails
	require.Error(t, err)

	src := writeSourceFile(t, "a.txt", "alpha")
	_, err = runCLI(t, "add", src) // no --dest: must use the default /inbox
	require.NoError(t, err)

	out, err := runCLI(t, "ls", "/inbox")
	require.NoError(t, err)
	assert.Contains(t, out, "a.txt")
	_, err = runCLI(t, "ls", "/leaked")
	require.ErrorIs(t, err, corestore.ErrNotFound)
}

func TestGcReclaimsUntrackedBlobFiles(t *testing.T) {
	home := setupVaultHome(t)
	src := writeSourceFile(t, "a.txt", "alpha")
	_, err := runCLI(t, "add", src, "--dest", "/inbox")
	require.NoError(t, err)

	// Manufacture the failed-transaction / crash shape: a durable blob file
	// with no blobs row. Row-based queries can never see it.
	content := []byte("orphaned bytes")
	sum := sha256.Sum256(content)
	hash := hex.EncodeToString(sum[:])
	shard := filepath.Join(home, "blobs", hash[:2])
	require.NoError(t, os.MkdirAll(shard, 0o700))
	orphan := filepath.Join(shard, hash)
	require.NoError(t, os.WriteFile(orphan, content, 0o600))

	// Dry run reports it without deleting.
	out, err := runCLI(t, "gc")
	require.NoError(t, err)
	assert.Contains(t, out, "1 untracked")
	assert.FileExists(t, orphan)

	out, err = runCLI(t, "gc", "--run")
	require.NoError(t, err)
	assert.Contains(t, out, "reclaimed")
	assert.NoFileExists(t, orphan)

	// The tracked, live blob is untouched.
	catOut, err := runCLI(t, "cat", "/inbox/a.txt")
	require.NoError(t, err)
	assert.Equal(t, "alpha", catOut)
}

func TestTrashEmptyReportsHeldRoots(t *testing.T) {
	setupFakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/trash/empty":
			assert.NoError(t, json.MarshalWrite(w, api.TrashEmptyReport{RetainedRoots: 1, HeldRoots: 2, Run: true}))
		default:
			http.NotFound(w, r)
		}
	})
	out, err := runCLI(t, "trash", "empty", "--run")
	require.NoError(t, err, out)
	assert.Contains(t, out, "retained 1 trashed root(s) still needed by")
	assert.Contains(t, out, "held 2 trashed root(s) whose photo companions are live, newer, or retained")
}
