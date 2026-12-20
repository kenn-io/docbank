package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/docbank/provider/exampleservice"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/apiclient"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/packagetest"
	"go.kenn.io/docbank/internal/pdfproduction"
)

func TestEditCreatesVersionAndSkipsUnchangedContent(t *testing.T) {
	_ = setupVaultHome(t)
	initial := writeSourceFile(t, "notes.txt", "initial text")
	_, err := runCLI(t, "add", initial, "--dest", "/inbox")
	require.NoError(t, err)
	c, err := daemonconn.Ensure(t.Context())
	require.NoError(t, err)
	initialNode, err := c.API().ResolvePath(t.Context(), &apiclient.ResolvePathRequestOptions{Query: &apiclient.ResolvePathQuery{Path: "/inbox/notes.txt"}})

	require.NoError(t, err)
	initialVersion := initialNode.CurrentVersionID

	setEditHelper(t, "edited text")
	out, err := runCLI(t, "edit", formatNodeSelector(initialNode.ID), "--progress", "plain")
	require.NoError(t, err, out)
	assert.Contains(t, out, "download:")
	assert.Contains(t, out, "hash:")
	assert.Contains(t, out, "upload:")
	assert.Contains(t, out, "updated /inbox/notes.txt to version")

	out, err = runCLI(t, "cat", "/inbox/notes.txt")
	require.NoError(t, err)
	assert.Equal(t, "edited text", out)
	out, err = runCLI(t, "versions", "cat", initialVersion)
	require.NoError(t, err)
	assert.Equal(t, "initial text", out)
	out, err = runCLI(t, "versions", "list", "/inbox/notes.txt", "--json")
	require.NoError(t, err)
	var versions api.ContentVersionPage
	require.NoError(t, json.Unmarshal([]byte(out), &versions))
	require.Len(t, versions.Items, 2)
	assert.Equal(t, "content_replace", versions.Items[0].TransitionKind)
	assert.Equal(t, initialNode.MimeType, versions.Items[0].MimeType)

	setEditHelper(t, "edited text")
	out, err = runCLI(t, "edit", "/inbox/notes.txt", "--progress", "plain")
	require.NoError(t, err, out)
	assert.Contains(t, out, "unchanged /inbox/notes.txt (version ")
	assert.NotContains(t, out, "upload:")
	out, err = runCLI(t, "versions", "list", "/inbox/notes.txt", "--json")
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal([]byte(out), &versions))
	assert.Equal(t, 2, versions.Total)

	setEditHelper(t, "edited text")
	out, err = runCLI(t, "edit", "/inbox/notes.txt", "--mime-type", "application/x-notes",
		"--progress", "plain")
	require.NoError(t, err, out)
	assert.Contains(t, out, "updated /inbox/notes.txt to version")
	out, err = runCLI(t, "versions", "list", "/inbox/notes.txt", "--json")
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal([]byte(out), &versions))
	assert.Equal(t, 3, versions.Total)
	assert.Equal(t, "application/x-notes", versions.Items[0].MimeType)
}

func TestEditorCommandPrecedenceAndParsing(t *testing.T) {
	t.Setenv("VISUAL", "code --wait")
	t.Setenv("EDITOR", "nano")
	command, err := editorCommand("")
	require.NoError(t, err)
	assert.Equal(t, []string{"code", "--wait"}, command)

	command, err = editorCommand(`"custom editor" --block`)
	require.NoError(t, err)
	assert.Equal(t, []string{"custom editor", "--block"}, command)

	t.Setenv("VISUAL", "")
	command, err = editorCommand("")
	require.NoError(t, err)
	assert.Equal(t, []string{"nano"}, command)
}

func TestEditStagePatternUsesOnlySafeBoundedExtensions(t *testing.T) {
	tests := map[string]string{
		"notes.md":                    "document-*.md",
		"notes.tar.gz":                "document-*.gz",
		"notes.*":                     "document-*",
		"notes.bad:stream":            "document-*",
		"notes.question?":             "document-*",
		"notes.é":                     "document-*",
		"notes.abcdefghijklmnop":      "document-*.abcdefghijklmnop",
		"notes.abcdefghijklmnopq":     "document-*",
		"notes.non-ascii-extension-é": "document-*",
	}
	for name, expected := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, expected, editStagePattern(name))
		})
	}
}

func TestEditAuthorityMismatchIsIntegrityFailure(t *testing.T) {
	node := api.Node{BlobHash: strings.Repeat("a", 64), Size: 12}
	stream := &daemonconn.ContentStream{BlobHash: strings.Repeat("b", 64), Size: node.Size}
	err := validateEditStreamAuthority(stream, node)
	require.Error(t, err)
	assert.Equal(t, exitIntegrity, commandExitCode(err, true))

	stream.BlobHash = node.BlobHash
	require.NoError(t, validateEditStreamAuthority(stream, node))
}

func TestEditFailureAndConcurrentReplacementDoNotOverwrite(t *testing.T) {
	_ = setupVaultHome(t)
	initial := writeSourceFile(t, "notes.txt", "initial text")
	_, err := runCLI(t, "add", initial, "--dest", "/inbox")
	require.NoError(t, err)

	setEditHelper(t, "editor output")
	t.Setenv("DOCBANK_EDIT_TEST_FAIL", "1")
	_, err = runCLI(t, "edit", "/inbox/notes.txt", "--progress", "plain")
	require.ErrorContains(t, err, "editor")
	out, err := runCLI(t, "cat", "/inbox/notes.txt")
	require.NoError(t, err)
	assert.Equal(t, "initial text", out)
	t.Setenv("DOCBANK_EDIT_TEST_FAIL", "")

	setEditHelper(t, "stale editor output")
	editor := holdEditHelper(t)
	done := make(chan editResult, 1)
	go func() {
		got, runErr := runCLI(t, "edit", "/inbox/notes.txt", "--progress", "plain")
		done <- editResult{got, runErr}
	}()
	release := editor.started(t, done)

	c, err := daemonconn.Ensure(t.Context())
	require.NoError(t, err)
	node, err := c.API().ResolvePath(t.Context(), &apiclient.ResolvePathRequestOptions{Query: &apiclient.ResolvePathQuery{Path: "/inbox/notes.txt"}})

	require.NoError(t, err)
	concurrent := []byte("concurrent replacement")
	sum := sha256.Sum256(concurrent)
	_, err = c.ReplaceContent(t.Context(), node.ID, node.Revision, node.MimeType,
		hex.EncodeToString(sum[:]), int64(len(concurrent)), bytes.NewReader(concurrent))
	require.NoError(t, err)
	release()

	finished := <-done
	require.ErrorContains(t, finished.err, "revision mismatch", finished.out)
	code := commandExitCode(finished.err, true)
	require.Equal(t, exitStale, code)
	require.Equal(t, "hint: Local edits were discarded. Reopen the current vault version before editing again.",
		commandErrorHint(editCmd, finished.err, code, true))
	out, err = runCLI(t, "cat", "/inbox/notes.txt")
	require.NoError(t, err)
	assert.Equal(t, string(concurrent), out)
}

func TestEditRecoverConflict(t *testing.T) {
	for _, failure := range []string{"", "occupied", "missing-parent"} {
		t.Run(failure, func(t *testing.T) {
			tmp := t.TempDir()
			for _, key := range []string{"TMPDIR", "TMP", "TEMP"} {
				t.Setenv(key, tmp)
			}
			_ = setupVaultHome(t)
			initial := writeSourceFile(t, "notes.txt", "initial text")
			_, err := runCLI(t, "add", initial, "--dest", "/inbox")
			require.NoError(t, err)
			parent := filepath.Join(t.TempDir(), "destination")
			require.NoError(t, os.Mkdir(parent, 0o700))
			path := filepath.Join(parent, "draft.txt")
			setEditHelper(t, "my draft")
			editor := holdEditHelper(t)
			done := make(chan editResult, 1)
			go func() {
				out, err := runCLI(t, "edit", "/inbox/notes.txt", "--recover-to", path)
				done <- editResult{out, err}
			}()
			release := editor.started(t, done)
			c, err := daemonconn.Ensure(t.Context())
			require.NoError(t, err)
			node, err := c.API().ResolvePath(t.Context(), &apiclient.ResolvePathRequestOptions{Query: &apiclient.ResolvePathQuery{Path: "/inbox/notes.txt"}})
			require.NoError(t, err)
			content := []byte("other writer")
			sum := sha256.Sum256(content)
			_, err = c.ReplaceContent(t.Context(), node.ID, node.Revision, node.MimeType, hex.EncodeToString(sum[:]), int64(len(content)), bytes.NewReader(content))
			require.NoError(t, err)
			if failure == "occupied" {
				require.NoError(t, os.WriteFile(path, []byte("existing"), 0o600))
			} else if failure == "missing-parent" {
				require.NoError(t, os.Remove(parent))
			}
			release()
			result := <-done
			require.Equal(t, exitStale, commandExitCode(result.err, true))
			hint := commandErrorHint(editCmd, result.err, exitStale, true)
			if failure != "" {
				assert.Contains(t, hint, "The full draft is at")
				dirs, err := filepath.Glob(filepath.Join(tmp, "docbank-edit-*"))
				require.NoError(t, err)
				require.Len(t, dirs, 1)
				files, err := os.ReadDir(dirs[0])
				require.NoError(t, err)
				require.Len(t, files, 1)
				stage := filepath.Join(dirs[0], files[0].Name())
				assert.Contains(t, hint, strconv.Quote(stage))
				assert.Contains(t, hint, "Remove the directory "+strconv.Quote(dirs[0]))
				data, err := os.ReadFile(stage)
				require.NoError(t, err)
				assert.Equal(t, "my draft", string(data))
				require.NoError(t, os.RemoveAll(dirs[0]))
			} else {
				assert.Contains(t, hint, "Local edits were saved to "+strconv.Quote(path))
			}
			data, err := os.ReadFile(path)
			if failure == "missing-parent" {
				require.ErrorIs(t, err, os.ErrNotExist)
			} else if failure == "occupied" {
				require.NoError(t, err)
				assert.Equal(t, "existing", string(data))
			} else {
				require.NoError(t, err)
				assert.Equal(t, "my draft", string(data))
				assertRecoveryPrivate(t, path)
			}
			stages, err := filepath.Glob(filepath.Join(filepath.Dir(path), "docbank-recovery-*"))
			require.NoError(t, err)
			assert.Empty(t, stages)
			out, err := runCLI(t, "cat", "/inbox/notes.txt")
			require.NoError(t, err)
			assert.Equal(t, string(content), out)
		})
	}
}

func TestEditRecoverUploadConflict(t *testing.T) {
	const version = "11111111-1111-4111-8111-111111111111"
	content := []byte("initial text")
	sum := sha256.Sum256(content)
	node := api.Node{ID: 42, Name: "notes.txt", Kind: "file", Path: "/notes.txt", CurrentVersionID: version, BlobHash: hex.EncodeToString(sum[:]), Size: int64(len(content)), MimeType: "text/plain", Revision: 1}
	gets, uploads := 0, 0
	setupFakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /api/v1/nodes/42":
			gets++
			w.Header().Set("Content-Type", "application/json")
			assert.NoError(t, json.MarshalWrite(w, node))
		case "GET /api/v1/versions/" + version + "/content":
			w.Header().Set(api.ContentVersionHeader, version)
			w.Header().Set(api.BlobHashHeader, node.BlobHash)
			w.Header().Set(api.BlobSizeHeader, strconv.Itoa(len(content)))
			w.Header().Set("Trailer", "Content-Digest")
			_, _ = w.Write(content)
			w.Header().Set("Content-Digest", "sha-256=:"+base64.StdEncoding.EncodeToString(sum[:])+":")
		case "PUT /api/v1/nodes/42/content":
			uploads++
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusPreconditionFailed)
			assert.NoError(t, json.MarshalWrite(w, api.NewError(http.StatusPreconditionFailed, "stale_revision", "revision mismatch")))
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})
	path := filepath.Join(t.TempDir(), "draft.txt")
	setEditHelper(t, "my draft")
	out, err := runCLI(t, "edit", "id:42", "--recover-to", path)
	require.Equal(t, exitStale, commandExitCode(err, true), out)
	assert.Equal(t, 2, gets)
	assert.Equal(t, 1, uploads)
	assert.FileExists(t, path)
}

func TestEditRecoverDestinationValidation(t *testing.T) {
	_ = setupVaultHome(t)
	initial := writeSourceFile(t, "notes.txt", "initial text")
	_, err := runCLI(t, "add", initial, "--dest", "/inbox")
	require.NoError(t, err)
	dir := t.TempDir()
	existing := filepath.Join(dir, "existing")
	require.NoError(t, os.WriteFile(existing, []byte("keep"), 0o600))
	setEditHelper(t, "changed")
	for _, path := range []string{"", existing} {
		_, err := runCLI(t, "edit", "/inbox/notes.txt", "--recover-to", path)
		require.Error(t, err)
		assert.Equal(t, exitUsage, commandExitCode(err, true))
	}
	out, err := runCLI(t, "cat", "/inbox/notes.txt")
	require.NoError(t, err)
	assert.Equal(t, "initial text", out)
	path := filepath.Join(dir, "draft")
	t.Setenv("DOCBANK_EDIT_TEST_FAIL", "1")
	_, err = runCLI(t, "edit", "/inbox/notes.txt", "--recover-to", path)
	require.Error(t, err)
	_, err = os.Stat(path)
	require.ErrorIs(t, err, os.ErrNotExist)
	t.Setenv("DOCBANK_EDIT_TEST_FAIL", "")
	setEditHelper(t, "changed")
	_, err = runCLI(t, "edit", "/inbox/notes.txt", "--recover-to", path)
	require.NoError(t, err)
	_, err = os.Stat(path)
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func TestEditRecoverEditorFailureReportsDiscardedDraft(t *testing.T) {
	_ = setupVaultHome(t)
	initial := writeSourceFile(t, "notes.txt", "initial text")
	_, err := runCLI(t, "add", initial, "--dest", "/inbox")
	require.NoError(t, err)
	setEditHelper(t, "my draft")
	t.Setenv("DOCBANK_EDIT_TEST_FAIL_AFTER_WRITE", "1")
	_, err = runCLI(t, "edit", "/inbox/notes.txt", "--recover-to", filepath.Join(t.TempDir(), "draft"))
	require.ErrorContains(t, err, "editor")
	assert.Contains(t, commandErrorHint(editCmd, err, commandExitCode(err, true), true), "discarded")
}

func TestEditDoesNotWaitForEditorChildInheritingStderr(t *testing.T) {
	_ = setupVaultHome(t)
	initial := writeSourceFile(t, "notes.txt", "initial text")
	_, err := runCLI(t, "add", initial, "--dest", "/inbox")
	require.NoError(t, err)

	// The child holds this directory's stderr log open until it exits.
	childDir := t.TempDir()
	childInput, releaseChildInput, err := os.Pipe()
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = childInput.Close()
		_ = releaseChildInput.Close()
	})
	previousInput := editCmd.InOrStdin()
	editCmd.SetIn(childInput)
	t.Cleanup(func() { editCmd.SetIn(previousInput) })
	setEditHelper(t, "edited text")
	t.Setenv("DOCBANK_EDIT_TEST_FAIL", "1")
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	t.Setenv("DOCBANK_EDIT_TEST_ORPHAN_CONTROL", listener.Addr().String())
	orphans := make(chan net.Conn, 1)
	go func() {
		connection, acceptErr := listener.Accept()
		if acceptErr == nil {
			orphans <- connection
		}
	}()

	releasedChild := false
	releaseChild := func() {
		if releasedChild {
			return
		}
		releasedChild = true
		if _, writeErr := releaseChildInput.Write([]byte{1}); writeErr != nil {
			t.Errorf("releasing editor child: %v", writeErr)
		}
	}
	t.Cleanup(func() {
		releaseChild()
		// The child holds childDir's stderr log until it exits, and it closes
		// its connection when it does. The budgets only bound a hung child.
		select {
		case orphan := <-orphans:
			if err := orphan.SetReadDeadline(time.Now().Add(10 * time.Second)); err == nil {
				_, _ = io.Copy(io.Discard, orphan)
			}
			_ = orphan.Close()
		case <-time.After(10 * time.Second):
			t.Error("editor child never connected")
		}
	})

	type result struct {
		code int
		out  string
	}
	done := make(chan result, 1)
	stderr, err := os.Create(filepath.Join(childDir, "stderr.log"))
	require.NoError(t, err)
	defer func() { _ = stderr.Close() }()
	go func() {
		var stdout bytes.Buffer
		code := runProcess([]string{"document", "edit", "/inbox/notes.txt", "--progress", "plain"}, &stdout, stderr)
		done <- result{code: code, out: stdout.String()}
	}()

	// The child stays held until cleanup, so edit returns here only if it
	// does not wait for the child's stderr.
	var got result
	select {
	case got = <-done:
	case <-time.After(10 * time.Second):
		// Join edit before cleanup restores the shared command state. Releasing
		// the child lets a waiting edit return.
		releaseChild()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
		}
		t.Fatal("edit waited for the editor's background stderr child")
	}
	require.Equal(t, 1, got.code, got.out)
}

func TestEditUnchangedRejectsConcurrentReplacement(t *testing.T) {
	_ = setupVaultHome(t)
	initial := writeSourceFile(t, "notes.txt", "initial text")
	_, err := runCLI(t, "add", initial, "--dest", "/inbox")
	require.NoError(t, err)

	setEditHelper(t, "initial text")
	path := filepath.Join(t.TempDir(), "draft.txt")
	editor := holdEditHelper(t)
	done := make(chan editResult, 1)
	go func() {
		got, runErr := runCLI(t, "edit", "/inbox/notes.txt", "--progress", "plain", "--recover-to", path)
		done <- editResult{got, runErr}
	}()
	release := editor.started(t, done)

	c, err := daemonconn.Ensure(t.Context())
	require.NoError(t, err)
	node, err := c.API().ResolvePath(t.Context(), &apiclient.ResolvePathRequestOptions{Query: &apiclient.ResolvePathQuery{Path: "/inbox/notes.txt"}})

	require.NoError(t, err)
	concurrent := []byte("concurrent replacement")
	sum := sha256.Sum256(concurrent)
	_, err = c.ReplaceContent(t.Context(), node.ID, node.Revision, node.MimeType,
		hex.EncodeToString(sum[:]), int64(len(concurrent)), bytes.NewReader(concurrent))
	require.NoError(t, err)
	release()

	finished := <-done
	require.ErrorContains(t, finished.err, "revision mismatch", finished.out)
	_, err = os.Stat(path)
	require.ErrorIs(t, err, os.ErrNotExist)
	assert.NotContains(t, finished.out, "unchanged /inbox/notes.txt")
	out, err := runCLI(t, "cat", "/inbox/notes.txt")
	require.NoError(t, err)
	assert.Equal(t, string(concurrent), out)
}

func TestMain(m *testing.M) {
	pdfproduction.ShareCompiledCodeFromEnv()
	if os.Getenv("DOCBANK_EDIT_TEST_ORPHAN") == "1" {
		os.Exit(runEditTestOrphan())
	}
	if len(os.Args) > 1 && (os.Args[1] == "internal-email-pdf-worker" || os.Args[1] == "internal-pdfstamp-worker") {
		os.Exit(runProcess(os.Args[1:], os.Stdout, os.Stderr))
	}
	if os.Getenv("DOCBANK_EDIT_TEST_HELPER") == "1" {
		os.Exit(runEditHelper())
	}
	if len(os.Args) > 1 && os.Args[1] == providerExampleHelperArg {
		os.Exit(exampleservice.Run(os.Args[2:], os.Stdin, os.Stdout, os.Stderr))
	}
	if len(os.Args) > 2 && os.Args[1] == providerFaultyHelperArg {
		os.Exit(runFaultyExampleHelper(os.Args[2], os.Args[3:]))
	}
	if len(os.Args) > 3 && os.Args[1] == providerTestHelperArg {
		os.Exit(runProviderTestHelper(os.Args[2], os.Args[3]))
	}
	binaries := ""
	docbankBinaryDir = os.Getenv(docbankBinaryDirEnv)
	if docbankBinaryDir == "" {
		dir, err := os.MkdirTemp("", "docbank-test-binaries-")
		if err == nil {
			err = os.Setenv(docbankBinaryDirEnv, dir)
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "creating the test binary directory: %v\n", err)
			os.Exit(1)
		}
		binaries, docbankBinaryDir = dir, dir
	}
	code := packagetest.RunShardsWithLockRegistry(m)
	if binaries != "" {
		if err := os.RemoveAll(binaries); err != nil {
			fmt.Fprintln(os.Stderr, err)
		}
	}
	os.Exit(code)
}

func runEditHelper() int {
	path := os.Args[len(os.Args)-1]
	if address := os.Getenv("DOCBANK_EDIT_TEST_CONTROL"); address != "" {
		// Connecting tells the test the editor is open. The editor then waits
		// until the test writes a line or closes the connection.
		connection, err := (&net.Dialer{}).DialContext(context.Background(), "tcp", address)
		if err != nil {
			return 21
		}
		_, err = bufio.NewReader(connection).ReadString('\n')
		_ = connection.Close()
		if err != nil {
			return 22
		}
	}
	if control := os.Getenv("DOCBANK_EDIT_TEST_ORPHAN_CONTROL"); control != "" {
		testBinary, err := os.Executable()
		if err != nil {
			return 25
		}
		// The test releases this child through stdin after the editor helper exits.
		child := exec.CommandContext(context.Background(), testBinary, "-test.run=^TestMain$")
		child.Env = []string{
			"DOCBANK_EDIT_TEST_ORPHAN=1",
			"DOCBANK_EDIT_TEST_ORPHAN_CONTROL=" + control,
		}
		child.Stdin = os.Stdin
		child.Stderr = os.Stderr
		if err := child.Start(); err != nil {
			return 25
		}
	}
	if os.Getenv("DOCBANK_EDIT_TEST_FAIL") == "1" {
		return 23
	}
	if err := os.WriteFile(path, []byte(os.Getenv("DOCBANK_EDIT_TEST_CONTENT")), 0o600); err != nil {
		return 24
	}
	if os.Getenv("DOCBANK_EDIT_TEST_FAIL_AFTER_WRITE") == "1" {
		return 23
	}
	return 0
}

func runEditTestOrphan() int {
	// Connecting tells the test the child started. The child exits, closing
	// the connection, after the test releases it through stdin.
	connection, err := (&net.Dialer{}).DialContext(context.Background(), "tcp", os.Getenv("DOCBANK_EDIT_TEST_ORPHAN_CONTROL"))
	if err != nil {
		return 26
	}
	defer func() { _ = connection.Close() }()
	var releaseSignal [1]byte
	if _, err := io.ReadFull(os.Stdin, releaseSignal[:]); err != nil {
		return 27
	}
	return 0
}

func setEditHelper(t *testing.T, content string) {
	t.Helper()
	t.Setenv("DOCBANK_EDIT_TEST_HELPER", "1")
	t.Setenv("DOCBANK_EDIT_TEST_CONTENT", content)
	t.Setenv("DOCBANK_EDIT_TEST_FAIL", "")
	t.Setenv("DOCBANK_EDIT_TEST_CONTROL", "")
	t.Setenv("VISUAL", `"`+os.Args[0]+`"`)
	t.Setenv("EDITOR", "")
}

// editHelperControl holds the editor helper open until the test releases it.
type editHelperControl struct {
	connections chan net.Conn
}

// holdEditHelper makes the next editor helper connect to the test and wait.
func holdEditHelper(t *testing.T) editHelperControl {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	t.Setenv("DOCBANK_EDIT_TEST_CONTROL", listener.Addr().String())
	control := editHelperControl{connections: make(chan net.Conn, 1)}
	go func() {
		connection, acceptErr := listener.Accept()
		if acceptErr == nil {
			control.connections <- connection
		}
	}()
	return control
}

// started waits until the editor helper is open and returns a function that
// lets it finish. done reports an edit that ended before the editor opened.
func (control editHelperControl) started(t *testing.T, done <-chan editResult) func() {
	t.Helper()
	select {
	case connection := <-control.connections:
		t.Cleanup(func() { _ = connection.Close() })
		return func() {
			_, err := connection.Write([]byte("continue\n"))
			require.NoError(t, err)
			require.NoError(t, connection.Close())
		}
	case finished := <-done:
		require.FailNow(t, "edit ended before the editor opened", "%v: %s", finished.err, finished.out)
		return nil
	}
}

type editResult struct {
	out string
	err error
}
