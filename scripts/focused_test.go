package scripts

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestFocusedMakeTest(t *testing.T) {
	if marker := os.Getenv("DOCBANK_FOCUSED_TEST_MARKER"); marker != "" {
		t.Run("O'Brien", func(t *testing.T) {
			if err := os.WriteFile(marker, []byte("selected"), 0600); err != nil {
				t.Fatal(err)
			}
		})
		t.Run("Other", func(t *testing.T) {
			if err := os.WriteFile(marker, []byte("unexpected subtest"), 0600); err != nil {
				t.Fatal(err)
			}
		})
		return
	}
	if runtime.GOOS == "windows" {
		t.Skip("make test uses a shell script")
	}
	if _, err := exec.LookPath("make"); err != nil {
		t.Skip("make is not installed")
	}
	for _, target := range []string{"test", "test-v"} {
		t.Run(target, func(t *testing.T) {
			tmp := t.TempDir()
			marker := filepath.Join(tmp, "selected")
			cmd := exec.CommandContext(t.Context(), "make", target, "TEST_PACKAGES=./scripts", "TEST_RUN=^TestFocusedMakeTest$/^O'Brien$")
			cmd.Dir = ".."
			cmd.Env = append(os.Environ(), "TMPDIR="+tmp, "DOCBANK_FOCUSED_TEST_MARKER="+marker)
			output, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("make %s: %v\n%s", target, err, output)
			}
			if strings.Contains(string(output), "go.kenn.io/docbank/internal/") {
				t.Fatalf("make %s ran an unselected package:\n%s", target, output)
			}
			got, err := os.ReadFile(marker)
			if err != nil {
				t.Fatalf("selected subtest did not run: %v", err)
			}
			if string(got) != "selected" {
				t.Fatalf("marker contains %q, want selected", got)
			}
		})
	}
}

func TestTestTmpdirPreservesCallerValue(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test wrapper uses a shell script")
	}
	env := slices.DeleteFunc(os.Environ(), func(entry string) bool { return strings.HasPrefix(entry, "TMPDIR=") })
	probe := exec.CommandContext(t.Context(), "bash", "with-test-tmpdir.sh", "bash", "-c", `printf '%s' "${TMPDIR-}"`)
	probe.Env = env
	output, err := probe.Output()
	if err != nil {
		t.Fatalf("probe test wrapper: %v", err)
	}
	if len(output) == 0 {
		t.Skip("test wrapper cannot use /dev/shm on this host")
	}
	for _, tc := range []struct{ name, value string }{
		{"directory", t.TempDir()},
		{"empty", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.CommandContext(t.Context(), "bash", "with-test-tmpdir.sh", "bash", "-c", `printf '%s:%s' "${TMPDIR+x}" "$TMPDIR"`)
			cmd.Env = append(env, "TMPDIR="+tc.value)
			output, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("test wrapper: %v\n%s", err, output)
			}
			if string(output) != "x:"+tc.value {
				t.Fatalf("test wrapper passed TMPDIR %q, want %q", output, "x:"+tc.value)
			}
		})
	}
}
