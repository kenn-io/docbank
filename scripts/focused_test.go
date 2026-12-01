package scripts

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestFocusedMakeTest(t *testing.T) {
	if marker := os.Getenv("DOCBANK_FOCUSED_TEST_MARKER"); marker != "" {
		t.Run("O'Brien", func(t *testing.T) {
			if err := os.WriteFile(marker, []byte(os.Getenv("TMPDIR")), 0600); err != nil {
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
			if string(got) != tmp {
				t.Fatalf("selected subtest saw %q, want TMPDIR %q", got, tmp)
			}
		})
	}
}

func TestTestTmpdirPreservesExplicitEmpty(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test wrapper uses a shell script")
	}
	cmd := exec.CommandContext(t.Context(), "bash", "with-test-tmpdir.sh", "bash", "-c", `printf '%s:%s' "${TMPDIR+x}" "$TMPDIR"`)
	cmd.Env = append(os.Environ(), "TMPDIR=")
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("test wrapper: %v\n%s", err, output)
	}
	if string(output) != "x:" {
		t.Fatalf("test wrapper passed TMPDIR %q, want it set and empty", output)
	}
}
