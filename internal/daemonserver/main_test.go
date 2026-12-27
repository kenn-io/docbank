package daemonserver_test

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"go.kenn.io/docbank/document/emailpdf"
	"go.kenn.io/docbank/internal/packagetest"
	"go.kenn.io/docbank/internal/pdfproduction"
	"go.kenn.io/docbank/internal/pdfstamp"
)

// TestMain lets the daemon start this test binary as its PDF workers, as it
// starts the docbank executable.
func TestMain(m *testing.M) {
	pdfproduction.ShareCompiledCodeFromEnv()
	if handled, err := runWorker(os.Args[1:]); handled {
		if err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(packagetest.RunShardsWithLockRegistry(m))
}

func runWorker(args []string) (handled bool, err error) {
	if len(args) == 0 {
		return false, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	switch args[0] {
	case "internal-email-pdf-worker":
		if len(args) != 4 {
			return true, fmt.Errorf("email PDF worker got %d arguments, want 3", len(args)-1)
		}
		return true, emailpdf.RunWorker(ctx, args[1], args[2], args[3])
	case "internal-pdfstamp-worker":
		return true, pdfstamp.RunWorker(context.WithoutCancel(ctx), os.Stdin, os.Stdout)
	}
	return false, nil
}
