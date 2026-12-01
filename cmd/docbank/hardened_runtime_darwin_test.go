//go:build darwin

package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// hardenedPDFTextChild is the in-process daemon test each signed copy runs.
// It adds a PDF and waits until its body text is searchable, so PDFium has to
// compile and run.
const hardenedPDFTextChild = "TestDaemonAutomaticPDFText"

var codeDirectoryFlags = regexp.MustCompile(`flags=0x[0-9a-f]+\(([^)]*)\)`)

// TestHardenedRuntimePDFText signs two copies of this test binary ad hoc
// with the hardened runtime, one with docbank.entitlements and one without,
// and runs the same PDF text workflow in each. The entitled copy must extract
// the text. The unentitled copy must be killed by macOS, which shows that the
// entitlement is still needed. Both copies run identical code on identical
// input, so only the signature can explain a difference.
func TestHardenedRuntimePDFText(t *testing.T) {
	executable, err := os.Executable()
	require.NoError(t, err)
	// Run the entitled copy first, so a broken harness fails there and is not
	// mistaken for the expected kill.
	if !t.Run("entitled", func(t *testing.T) {
		output, err := runHardenedPDFText(t, executable, "docbank.entitlements")
		require.NoError(t, err, "the entitled copy failed")
		require.Contains(t, output, "--- PASS: "+hardenedPDFTextChild+"/import")
	}) {
		return
	}
	t.Run("unentitled", func(t *testing.T) {
		output, err := runHardenedPDFText(t, executable, "")
		var exit *exec.ExitError
		require.ErrorAs(t, err, &exit,
			"hardened-runtime negative control did not reproduce: the unentitled copy extracted PDF text. "+
				"Re-examine whether docbank.entitlements is still needed")
		status, ok := exit.Sys().(syscall.WaitStatus)
		require.True(t, ok && status.Signaled() && status.Signal() == syscall.SIGKILL,
			"the unentitled copy must be killed with SIGKILL, got %v", exit)
		require.Contains(t, output, "=== RUN   "+hardenedPDFTextChild+"/import", "the copy died before the PDF test started")
		require.NotContains(t, output, "--- PASS: "+hardenedPDFTextChild+"/import")
	})
}

// runHardenedPDFText signs a copy of executable with the hardened runtime and
// the given entitlements file ("" for none), checks the signature, and runs
// the PDF text test in it. It returns the child's output and exit error.
func runHardenedPDFText(t *testing.T, executable, entitlements string) (string, error) {
	t.Helper()
	signed := filepath.Join(t.TempDir(), "docbank.test")
	copyExecutable(t, executable, signed)
	args := []string{"--force", "--sign", "-", "--options", "runtime"}
	if entitlements != "" {
		args = append(args, "--entitlements", entitlements)
	}
	codesign(t, append(args, signed)...)
	codesign(t, "--verify", "--strict", signed)

	_, details := codesign(t, "-dv", "--verbose=4", signed)
	flags := codeDirectoryFlags.FindStringSubmatch(details)
	require.NotNil(t, flags, "codesign printed no CodeDirectory flags:\n%s", details)
	require.Subset(t, strings.Split(flags[1], ","), []string{"adhoc", "runtime"})

	granted, _ := codesign(t, "-d", "--entitlements", "-", "--xml", signed)
	if entitlements == "" {
		require.Empty(t, strings.TrimSpace(granted), "the unentitled copy carries entitlements")
	} else {
		got, err := parseBooleanPlist([]byte(granted))
		require.NoError(t, err, granted)
		require.Equal(t, map[string]bool{unsignedExecutableMemory: true}, got)
	}

	// Bound a hang; the daemon test's own settle waits drive completion.
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	command := exec.CommandContext(ctx, signed, "-test.run=^"+hardenedPDFTextChild+"$/^import$", "-test.v")
	command.Env = hardenedChildEnv()
	output, err := command.CombinedOutput()
	t.Log(string(output))
	// CommandContext kills with SIGKILL too; a timeout must not pass as the expected kill.
	require.NoError(t, ctx.Err(), "the signed copy did not finish in time")
	require.NotContains(t, string(output), "[no tests to run]")
	return string(output), err
}

// hardenedChildEnv selects the PDF text test in the child and drops the run's
// shared compiled-code directory, so each copy compiles PDFium itself and a
// killed copy cannot leave partial code for other test processes.
func hardenedChildEnv() []string {
	env := []string{pdfTextRuntimeWorkerEnv + "=" + hardenedPDFTextChild}
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		if name != "DOCBANK_TEST_WASM_CACHE_DIR" && name != pdfTextRuntimeWorkerEnv {
			env = append(env, entry)
		}
	}
	return env
}

func copyExecutable(t *testing.T, source, destination string) {
	t.Helper()
	in, err := os.Open(source)
	require.NoError(t, err)
	defer func() { require.NoError(t, in.Close()) }()
	out, err := os.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o700)
	require.NoError(t, err)
	_, err = io.Copy(out, in)
	require.NoError(t, errors.Join(err, out.Close()))
}

// codesign runs codesign and returns its stdout and stderr. codesign -d
// writes signature details to stderr and entitlements to stdout.
func codesign(t *testing.T, args ...string) (stdout, stderr string) {
	t.Helper()
	var out, errOut bytes.Buffer
	command := exec.CommandContext(t.Context(), "codesign", args...)
	command.Stdout, command.Stderr = &out, &errOut
	require.NoError(t, command.Run(), "codesign %s: %s", strings.Join(args, " "), errOut.String())
	return out.String(), errOut.String()
}
