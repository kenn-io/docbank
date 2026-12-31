package main

import (
	"bytes"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/backup"
	"go.kenn.io/kit/packstore"

	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/backupapp"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/home"
	"go.kenn.io/docbank/internal/kataevidence"
	"go.kenn.io/docbank/internal/querystore"
)

func TestQueryProblemExitCode(t *testing.T) {
	setupVaultHome(t)
	c, err := daemonconn.Ensure(t.Context())
	require.NoError(t, err)
	queryError := func(payload, wantCode string) error {
		t.Helper()
		_, err := c.CreateWorkspaceQuery(t.Context(), api.WorkspaceQueryCreateRequest{Query: api.QueryPayload(payload), PageSize: 50})
		code, _ := daemonconn.ProblemCode(err)
		require.Equal(t, wantCode, code, "%v", err)
		return err
	}

	invalid := queryError(`{"mode":"semantic","text":"sunset"}`, "invalid_query")
	assert.Equal(t, exitUsage, commandExitCode(invalid, true))

	missing := queryError(`{"syntax":"advanced","text":"path:/missing"}`, "unknown_query_reference")
	assert.Equal(t, exitNotFound, commandExitCode(missing, true))
	assert.Equal(t, "hint: check names with docbank tag list and paths in the document tree", commandErrorHint(searchCmd, missing, exitNotFound, true))
}

func TestKataProblemExitCodeAndHint(t *testing.T) {
	for _, tc := range []struct {
		name, code string
		status     int
		exit       int
		hint       bool
	}{
		{"wrong_range", "invalid_kata_evidence", 422, exitUsage, true},
		{"unreachable", "kata_request_failed", 502, exitGeneral, false},
		{"timeout", "kata_timeout", 504, exitGeneral, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/problem+json")
				w.WriteHeader(tc.status)
				_, _ = fmt.Fprintf(w, `{"status":%d,"code":%q,"detail":"synthetic"}`, tc.status, tc.code)
			}))
			defer server.Close()
			_, err := daemonconn.New(server.URL, "key").KataContext(t.Context(), kataevidence.ContextRequest{Issue: "docbank#abcd"})
			require.Error(t, err)
			assert.Equal(t, tc.exit, commandExitCode(err, true))
			assert.Equal(t, tc.hint, commandErrorHint(searchCmd, err, tc.exit, true) != "")
		})
	}
}

func TestCommandExitCode(t *testing.T) {
	tests := []struct {
		name    string
		err     error
		started bool
		want    int
	}{
		{name: "success", want: exitSuccess},
		{name: "general", err: errors.New("failed"), started: true, want: exitGeneral},
		{name: "cobra usage", err: errors.New("unknown flag"), want: exitUsage},
		{name: "search query required", err: querystore.ErrSearchQueryRequired, started: true, want: exitUsage},
		{name: "semantic usage", err: usageError(errors.New("bad limit")), started: true, want: exitUsage},
		{name: "not found", err: fmt.Errorf("lookup: %w", corestore.ErrNotFound), started: true, want: exitNotFound},
		{name: "stale revision", err: corestore.ErrStaleRevision, started: true, want: exitStale},
		{name: "stale preview", err: corestore.ErrAuditPreviewStale, started: true, want: exitStale},
		{name: "backup owner conflict", err: fmt.Errorf("capture: %w", backupapp.ErrRepositoryOwnerConflict), started: true, want: exitUsage},
		{name: "backup claim required", err: fmt.Errorf("capture: %w", backupapp.ErrRepositoryClaimRequired), started: true, want: exitClaim},
		{name: "backup claim changed", err: fmt.Errorf("claim: %w", backupapp.ErrRepositoryClaimChanged), started: true, want: exitStale},
		{name: "vault busy", err: home.ErrVaultLocked, started: true, want: exitBusy},
		{name: "repository busy", err: backup.ErrRepoLocked, started: true, want: exitBusy},
		{name: "retirement busy", err: packstore.ErrPackRetirementDeferred, started: true, want: exitBusy},
		{name: "maintenance busy", err: daemonconn.ErrMaintenanceBusy, started: true, want: exitBusy},
		{name: "content integrity", err: daemonconn.ErrIntegrity, started: true, want: exitIntegrity},
		{name: "reported integrity", err: integrityError(errors.New("problems")), started: true, want: exitIntegrity},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, commandExitCode(tt.err, tt.started))
		})
	}
}

func TestRunProcessDistinguishesUsageAndMissingNodes(t *testing.T) {
	_ = setupVaultHome(t)

	var stdout, stderr bytes.Buffer
	run := func(args ...string) int {
		resetFlags(rootCmd)
		stdout.Reset()
		stderr.Reset()
		return runProcess(args, &stdout, &stderr)
	}

	code := run("search", "term", "--limit", "0")
	assert.Equal(t, exitUsage, code)
	assert.Contains(t, stderr.String(), "--limit must be between")

	code = run("search")
	assert.Equal(t, exitUsage, code)
	assert.Contains(t, stderr.String(), "search query is required")

	code = run("search", "--under", "/")
	assert.Equal(t, exitUsage, code)
	assert.Contains(t, stderr.String(), "search query is required")

	code = run("search", "--mime-type", "text/plain")
	assert.Equal(t, exitUsage, code)
	assert.Contains(t, stderr.String(), "search query is required")

	code = run("search", "term", "--mime-type", "text/plain; charset=utf-8")
	assert.Equal(t, exitUsage, code)
	assert.Contains(t, stderr.String(), "must not include parameters")

	code = run("search", "term", "--under", "relative")
	assert.Equal(t, exitUsage, code)
	assert.Contains(t, stderr.String(), "absolute virtual path or id:")

	code = run("search", "term", "--under", "/missing")
	assert.Equal(t, exitNotFound, code, stderr.String())

	code = run("search", "term", "--modified-since", "yesterday")
	assert.Equal(t, exitUsage, code)
	assert.Contains(t, stderr.String(), "absolute RFC3339 timestamp")

	code = run("storage", "pack", "--max-bytes", "-1")
	assert.Equal(t, exitUsage, code)
	assert.Contains(t, stderr.String(), "validation")

	code = run("ls", "/missing")
	assert.Equal(t, exitNotFound, code)
	assert.Contains(t, stderr.String(), "not found")

	code = run("backup", "restore")
	assert.Equal(t, exitUsage, code)
	assert.Contains(t, stderr.String(), "--target is required")

	code = run("audit", "status", "/", "--node-id", "0")
	assert.Equal(t, exitUsage, code)
	assert.Contains(t, stderr.String(), "either a path or --node-id")

	code = run("audit", "status", "--node-id", "0")
	assert.Equal(t, exitUsage, code)
	assert.Contains(t, stderr.String(), "--node-id must be positive")

	code = run("audit", "enable", "--node-id", "0")
	assert.Equal(t, exitUsage, code)
	assert.Contains(t, stderr.String(), "--node-id must be positive")

	code = run("audit", "enable", "--run", "--node-id", "0")
	assert.Equal(t, exitUsage, code)
	assert.Contains(t, stderr.String(), "uses only the reviewed preview token")

	code = run("audit", "history", "--node-id", "0")
	assert.Equal(t, exitUsage, code)
	assert.Contains(t, stderr.String(), "--node-id must be positive")

	code = run("tag", "assign", "work", "relative/path")
	assert.Equal(t, exitUsage, code)
	assert.Contains(t, stderr.String(), "absolute virtual path or id:<positive-decimal>")

	code = run("revert", "/document", "not-a-version-id")
	assert.Equal(t, exitUsage, code)
	assert.Contains(t, stderr.String(), "must be a canonical UUIDv4")

	code = run("versions", "show", "not-a-version-id")
	assert.Equal(t, exitUsage, code)
	assert.Contains(t, stderr.String(), "must be a canonical UUIDv4")

	code = run("versions", "cat", "not-a-version-id")
	assert.Equal(t, exitUsage, code)
	assert.Contains(t, stderr.String(), "must be a canonical UUIDv4")

	invalidSource := string([]byte{'b', 'a', 'd', 0xff})
	code = run("put", invalidSource, "/document")
	assert.Equal(t, exitUsage, code)
	assert.Contains(t, stderr.String(), "is not valid UTF-8")

	code = run("--not-a-real-flag")
	require.Equal(t, exitUsage, code)
	assert.Contains(t, stderr.String(), "unknown flag")

	code = run("--version")
	require.Equal(t, exitUsage, code)
	assert.Contains(t, stderr.String(), "unknown flag: --version")
}

// A mistaken argument is refused with the documented exit code and changes nothing.
func TestRunProcessRefusesMistakenArguments(t *testing.T) {
	_ = setupVaultHome(t)
	repo, target := filepath.Join(t.TempDir(), "repo"), filepath.Join(t.TempDir(), "restored")
	transfer := func(body string) []string {
		email := writeSourceFile(t, "message.eml", "Subject: Synthetic\nContent-Type: text/plain\n\n"+body+"\n")
		return []string{"email", "mailbox", "transfer", email, "--archive", "synthetic", "--reference", "one"}
	}
	for _, args := range [][]string{
		{"backup", "init", "--repo", repo},
		{"email", "mailbox", "register", "synthetic", "Synthetic archive"},
		transfer("first"),
		{"document", "add", writeSourceFile(t, "keep.txt", "first"), writeSourceFile(t, "old.txt", "old")},
		{"document", "put", writeSourceFile(t, "second.txt", "second"), "/inbox/keep.txt"},
		{"document", "remove", "/inbox/old.txt"},
	} {
		_, err := runCLI(t, args...)
		require.NoError(t, err, args)
	}
	state := func(t *testing.T) string {
		t.Helper()
		var all strings.Builder
		for _, args := range [][]string{
			{"document", "tree", "/"},
			{"document", "versions", "list", "/inbox/keep.txt", "--json"},
			{"trash", "list", "--json"},
		} {
			out, err := runCLI(t, args...)
			require.NoError(t, err, args)
			all.WriteString(out)
		}
		return all.String()
	}
	before := state(t)
	require.Contains(t, before, "old.txt")

	for _, tc := range []struct {
		args []string
		code int
	}{
		{[]string{"trash", "empty", "--older-than", "", "--run"}, exitUsage},
		{[]string{"document", "versions", "prune", "/inbox/keep.txt", "--older-than", "", "--keep-newest", "1", "--run"}, exitUsage},
		{[]string{"document", "move", "/inbox/keep.txt", "/2027/"}, exitNotFound},
		{[]string{"document", "move", "id:3", "/inbox/2027/"}, exitNotFound},
		{[]string{"search", "first", "--mime-type", "pdf"}, exitUsage},
		{[]string{"agent", "setup", "--agent", "codx"}, exitUsage},
		{[]string{"storage", "status", "nope"}, exitNotFound},
		{[]string{"mcp", "config", "--client", "cursor"}, exitUsage},
		{[]string{"mcp", "--transport", "sse"}, exitUsage},
		{[]string{"mcp", "--listen", "127.0.0.1:0"}, exitUsage},
		{[]string{"push", ".", "--to", "http://127.0.0.1:1", "--name", "laptop", "--dest", "/archive", "--capture-on-change"}, exitUsage},
		{[]string{"document", "add", "http://example.invalid/report.pdf"}, exitUsage},
		{[]string{"cards", "match", "hello", "--limit", "99"}, exitUsage},
		{[]string{"formats", "--family", "images"}, exitUsage},
		{[]string{"backup", "verify", "nope", "--repo", repo}, exitNotFound},
		{[]string{"backup", "restore", "nope", "--repo", repo, "--target", target}, exitNotFound},
		{[]string{"backup", "forget", "nope", "--repo", repo}, exitNotFound},
		{append(transfer("changed"), "--if-rev", "999"), exitStale},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			resetFlags(rootCmd)
			var out, diag bytes.Buffer
			assert.Equal(t, tc.code, runProcess(tc.args, &out, &diag), diag.String())
			assert.Equal(t, before, state(t))
		})
	}
}

func TestRunProcessRequiredFlagErrorsAreUsage(t *testing.T) {
	var stdout, stderr bytes.Buffer
	resetFlags(rootCmd)

	code := runProcess([]string{"people", "rename", "id:5", "New Name"}, &stdout, &stderr)

	assert.Equal(t, exitUsage, code, "stderr:\n%s", stderr.String())
	assert.Contains(t, stderr.String(), `error: required flag(s) "revision" not set`)
	assert.Contains(t, stderr.String(), "hint: usage: docbank people rename <person-id> <display-name>")
	assert.Empty(t, stdout.String())
}

func TestRunProcessBackupClaimConfirmation(t *testing.T) {
	_ = setupVaultHome(t)
	path := filepath.Join(t.TempDir(), "repo")
	_, err := backup.Init(path)
	require.NoError(t, err)
	t.Cleanup(func() { rootCmd.SetIn(nil) })
	for _, tc := range []struct {
		name string
		yes  bool
		code int
	}{
		{name: "piped confirmation", code: 2},
		{name: "explicit confirmation", yes: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetFlags(rootCmd)
			rootCmd.SetIn(strings.NewReader("y\n"))
			var stdout, stderr bytes.Buffer
			args := []string{"backup", "claim", "--repo", path, "--json"}
			if tc.yes {
				args = append(args, "--yes")
			}
			require.Equal(t, tc.code, runProcess(args, &stdout, &stderr))
			if tc.yes {
				var claim backupapp.RepositoryClaim
				require.NoError(t, json.Unmarshal(stdout.Bytes(), &claim))
				require.True(t, claim.Owned)
			} else {
				_, err := os.Stat(filepath.Join(path, "docbank-owner"))
				require.ErrorIs(t, err, os.ErrNotExist)
				require.Contains(t, stderr.String(), "requires confirmation")
				require.Empty(t, stdout.String())
			}
		})
	}
}

func TestRunProcessErrorHints(t *testing.T) {
	_ = setupVaultHome(t)
	var stdout, stderr bytes.Buffer
	run := func(args ...string) int {
		resetFlags(rootCmd)
		stdout.Reset()
		stderr.Reset()
		return runProcess(args, &stdout, &stderr)
	}
	assert.Equal(t, exitUsage, run("get", "id:1"))
	assert.Contains(t, stderr.String(), "\nerror: accepts 2 arg(s), received 1\n")
	assert.Contains(t, stderr.String(), "hint: usage: docbank document get <path-or-id> <local-file>")
	assert.Equal(t, 1, strings.Count(stderr.String(), "hint:"))
	assert.Empty(t, stdout.String())
	assert.Equal(t, exitNotFound, run("ls", "/missing"))
	assert.True(t, strings.HasPrefix(stderr.String(), "Command \"ls\" is deprecated"))
	assert.Contains(t, stderr.String(), "\nerror: ")
	assert.Contains(t, stderr.String(), `hint: list paths with "docbank document tree" or find by name with "docbank search <name>"`)
	assert.Equal(t, exitNotFound, run("stat", "id:999"))
	assert.Contains(t, stderr.String(), "docbank trash list")
	assert.Equal(t, exitSuccess, run("mkdir", "/gone"))
	assert.Equal(t, exitSuccess, run("stat", "/gone", "--json"))
	var gone struct {
		ID int64 `json:"id"`
	}
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &gone))
	assert.Equal(t, exitSuccess, run("rm", "/gone"))
	assert.Equal(t, exitNotFound, run("ls", formatNodeSelector(gone.ID)))
	assert.Contains(t, stderr.String(), "node is trashed")
	assert.Contains(t, stderr.String(), `hint: list restorable nodes with "docbank trash list"`)
	assert.Equal(t, exitNotFound, run("tag", "show", "urgent"))
	assert.Contains(t, stderr.String(), `hint: list tags with "docbank tag list"`)
	assert.Equal(t, exitUsage, run("processing", "status", "abc"))
	assert.Contains(t, stderr.String(), `job ID must be lowercase SHA-256; the job ID is printed by "docbank processing build"`)
	for _, args := range [][]string{{"rendition", "window", "id:1", "--version", "abc", "--profile", "supplied-captions"}, {"processing", "coverage", "abc", "--profile", "supplied-captions"}} {
		assert.Equal(t, exitUsage, run(args...))
		assert.Contains(t, stderr.String(), `version must be a canonical lowercase UUIDv4; use current_version_id from "docbank document stat <path-or-id> --json"`)
	}
	assert.Equal(t, exitUsage, run("processing", "plan", "id:1"))
	assert.Contains(t, stderr.String(), `list profiles with "docbank processing profiles"`)
	assert.Equal(t, exitUsage, run("search", "term", "--mode", "hybrid"))
	assert.Contains(t, stderr.String(), `list profiles with "docbank processing profiles"`)
	assert.Equal(t, exitUsage, run("search", "term", "--mode", "lexical", "--profile", "supplied-captions"))
	assert.Contains(t, stderr.String(), `use current_version_id from "docbank document stat <path-or-id> --json"`)
	assert.Equal(t, exitUsage, run("stta"))
	assert.Contains(t, stderr.String(), "Did you mean")
	assert.NotContains(t, stderr.String(), "hint:")
}

func TestCommandErrorHint(t *testing.T) {
	multiline := &cobra.Command{Use: "sample <value>\n<other>", Run: func(*cobra.Command, []string) {}}
	tests := []struct {
		name    string
		cmd     *cobra.Command
		err     error
		code    int
		started bool
		want    string
	}{
		{"arity", getCmd, errors.New("accepts 2 arg(s), received 1"), exitUsage, false, "hint: usage: docbank document get <path-or-id> <local-file> [flags]; run \"docbank document get --help\" for flags and examples"},
		{"root flag", rootCmd, errors.New("unknown flag"), exitUsage, false, `hint: run "docbank --help"`},
		{"unknown command", nil, errors.New("unknown command"), exitUsage, false, `hint: run "docbank --help"`},
		{"suggestion", rootCmd, errors.New("unknown command\nDid you mean stat?"), exitUsage, false, ""},
		{"multiline", multiline, errors.New("bad argument"), exitUsage, false, `hint: run "sample --help"`},
		{"started usage", searchCmd, usageError(errors.New("bad limit")), exitUsage, true, `hint: run "docbank search --help" for flags and examples`},
		{"missing job", jobsShowCmd, fmt.Errorf(`showing operation "unknown": %w`, corestore.ErrNotFound), exitNotFound, true, `hint: check the requested identity; run "docbank jobs show --help" for flags and examples`},
		{"unclassified missing resource", lsCmd, corestore.ErrNotFound, exitNotFound, true, `hint: check the requested identity; run "docbank document list --help" for flags and examples`},
		{"wrapped hint", lsCmd, fmt.Errorf("listing: %w", withHint(corestore.ErrNotFound, "try this")), exitNotFound, true, "hint: try this"},
		{"vault locked", jobsCmd, home.ErrVaultLocked, exitBusy, true, `hint: wait for the resource owner to finish; inspect "docbank daemon status" before retrying`},
		{"backup repository locked", backupCreateCmd, backup.ErrRepoLocked, exitBusy, true, `hint: wait for the backup repository owner; use --force-unlock only when its owner is known to be gone`},
		{"pack retirement deferred", storageRepackCmd, packstore.ErrPackRetirementDeferred, exitBusy, true, `hint: wait for the resource owner to finish; inspect "docbank daemon status" before retrying`},
		{"maintenance busy", jobsCmd, daemonconn.ErrMaintenanceBusy, exitBusy, true, `hint: wait and retry; "docbank jobs" shows active work`},
		{"stale", rmCmd, corestore.ErrStaleRevision, exitStale, true, `hint: re-read the affected object and review any fresh preview before retrying with its current revision; run "docbank document remove --help" for flags and examples`},
		{"integrity", verifyCmd, daemonconn.ErrIntegrity, exitIntegrity, true, `hint: run "docbank vault verify" for a full report; do not trust affected bytes or retry writes until resolved`},
		{"config", infoCmd, daemonconn.ErrDaemonConfigInvalid, exitGeneral, true, `hint: fix $DOCBANK_HOME/config.toml or its startup environment overrides, then retry; see "docbank daemon start --help"`},
		{"development schema", processingBuildCmd, corestore.ErrUnsupportedDevelopmentSchema, exitGeneral, true, ""},
		{"processing unavailable", processingPlanCmd, daemonconn.ErrProcessingUnavailable, exitGeneral, true, `hint: inspect "docbank processing profiles" and configure an available profile before planning again`},
		{"processing consent", processingBuildCmd, daemonconn.ErrProcessingConsent, exitGeneral, true, `hint: review a fresh "docbank processing plan <path-or-id> --profile <profile>"; build only with its --plan-fingerprint and --consent`},
		{"media retry consent", mediaRetryCmd, daemonconn.ErrProcessingConsent, exitGeneral, true, `hint: get the recording's node ID with "docbank document versions show <content-version-id>", using content_version_id from "docbank media status <source-id>"; run "docbank processing plan id:<node-id> --profile <profile>", then "docbank processing build id:<node-id> --profile <profile> --plan-fingerprint <fingerprint> --consent", and last "docbank media retry <source-id> --processing-profile <profile> --operation-id <new-uuid>"`},
		{"media submit consent", mediaSubmitCmd, daemonconn.ErrProcessingConsent, exitGeneral, true, `hint: submit without --processing-profile, then get the recording's node ID with "docbank document versions show <content-version-id>", using content_version_id from "docbank media status <source-id>"; run "docbank processing plan id:<node-id> --profile <profile>", then "docbank processing build id:<node-id> --profile <profile> --plan-fingerprint <fingerprint> --consent", and last "docbank media retry <source-id> --processing-profile <profile> --operation-id <new-uuid>"`},
		{"processing plan changed", processingBuildCmd, daemonconn.ErrProcessingPlanChanged, exitGeneral, true, `hint: review a fresh "docbank processing plan <path-or-id> --profile <profile>"; build only with its --plan-fingerprint and --consent`},
		{"processing job outcome", processingBuildCmd, errors.New("processing job interrupted"), exitGeneral, true, `hint: if a job id was returned, inspect "docbank processing status <job-id> --json" before starting more work; otherwise inspect "docbank jobs" for an accepted job before retrying`},
		{"general", verifyCmd, errors.New("failed"), exitGeneral, true, `hint: run "docbank vault verify --help" for flags and examples; inspect "docbank daemon status" before deciding whether to retry`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) { assert.Equal(t, tt.want, commandErrorHint(tt.cmd, tt.err, tt.code, tt.started)) })
	}
	// A build would process the newest input instead of the chosen one.
	mediaInputID = "older-input"
	t.Cleanup(func() { mediaInputID = "" })
	for _, cmd := range []*cobra.Command{mediaRetryCmd, mediaSubmitCmd} {
		selected := commandErrorHint(cmd, daemonconn.ErrProcessingConsent, exitGeneral, true)
		assert.Contains(t, selected, "/api/v1/processing/consent/grants")
		assert.NotContains(t, selected, "docbank processing build")
		assert.Contains(t, selected, "media retry <source-id> --processing-profile <profile> --supplied-input-id older-input --operation-id <new-uuid>")
	}
}
