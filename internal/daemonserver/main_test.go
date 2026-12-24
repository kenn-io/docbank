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
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "internal-email-pdf-worker":
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			exitWorker(emailpdf.RunWorker(ctx, os.Args[2], os.Args[3], os.Args[4]))
		case "internal-pdfstamp-worker":
			exitWorker(pdfstamp.RunWorker(context.Background(), os.Stdin, os.Stdout))
		}
	}
	os.Exit(packagetest.RunShardsWithLockRegistry(m))
}

func exitWorker(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
	os.Exit(0)
}
