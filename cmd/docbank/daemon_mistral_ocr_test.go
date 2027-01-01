package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document/mistral/mistraltest"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/apiclient"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/daemonserver"
	"go.kenn.io/docbank/internal/daemonservertest"
	"go.kenn.io/docbank/internal/modelruntime"
	"go.kenn.io/docbank/internal/modelruntimetest"
	"go.kenn.io/docbank/internal/packagetest"
	"go.kenn.io/docbank/sqlite"
)

func startMistralOCRDaemon(t *testing.T, watches []config.WatchConfig, terminalFailure bool) (*daemonconn.Connection, *atomic.Int64, func()) {
	t.Helper()
	var attempts atomic.Int64
	var heldClock atomic.Int64
	previousClient := modelruntime.MistralOCRTestClient
	modelruntime.MistralOCRTestClient = func(client *http.Client) *http.Client {
		client.Transport = mistralProbeTransport(func(*http.Request) (*http.Response, error) {
			heldClock.CompareAndSwap(0, time.Now().UTC().UnixNano())
			attempts.Add(1)
			if terminalFailure {
				return &http.Response{StatusCode: http.StatusUnsupportedMediaType, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(""))}, nil
			}
			return nil, errors.New("synthetic provider failure")
		})
		return client
	}
	t.Cleanup(func() { modelruntime.MistralOCRTestClient = previousClient })
	// The synthetic provider fails immediately; a nanosecond cap keeps its
	// HTTP retries from waiting between attempts.
	previousRetryDelay := modelruntime.MistralMaxRetryDelay
	modelruntime.MistralMaxRetryDelay = time.Nanosecond
	t.Cleanup(func() { modelruntime.MistralMaxRetryDelay = previousRetryDelay })
	// Match the authorization clock until the provider is reached. Then hold
	// time still so the recorded retry cannot become due during assertions.
	previousClock := daemonserver.RenditionWorkerClock
	daemonserver.RenditionWorkerClock = func() time.Time {
		if held := heldClock.Load(); held != 0 {
			return time.Unix(0, held).UTC()
		}
		return time.Now().UTC()
	}
	t.Cleanup(func() { daemonserver.RenditionWorkerClock = previousClock })
	cfg, _ := modelruntimetest.MistralOCRProcessingConfig(t)
	providerRuntime := cfg.RenditionProfiles["documents"].Runtime
	providerRuntime.AllowedCIDRs = []string{"192.0.2.0/32"}
	providerRuntime.RequestTimeout = config.Duration(5 * time.Second)
	providerRuntime.ConnectTimeout = config.Duration(time.Nanosecond)
	providerRuntime.KeepAlive = config.Duration(time.Nanosecond)
	providerRuntime.TLSHandshakeTimeout = config.Duration(time.Nanosecond)
	require.NoError(t, cfg.Validate())
	cfg.Server.APIKey = "synthetic-mistral-daemon-key"
	t.Setenv("DOCBANK_TEST_MISTRAL_OCR_KEY", "synthetic-mistral-key")
	root := t.TempDir()
	cfg.Watches = watches
	require.NoError(t, modelruntimetest.WriteDaemonASRConfig(root, cfg))
	t.Setenv("DOCBANK_HOME", root)
	stop := daemonservertest.Start(t)
	runtime := daemonservertest.WaitFor(t, root)
	daemon := daemonconn.New("http://"+runtime.Address, cfg.Server.APIKey)
	t.Cleanup(func() { require.NoError(t, daemon.Close()) })
	return daemon, &attempts, stop
}

func TestDaemonMistralOCRProcessing(t *testing.T) {
	daemon, attempts, _ := startMistralOCRDaemon(t, nil, true)
	source := mistraltest.MinimalPDF("synthetic daemon OCR")
	profiles := cliJSON[[]api.ProcessingProfileSummary](t, "processing", "profiles", "--json")
	var names []string
	for _, profile := range profiles {
		names = append(names, profile.Name)
	}
	require.Contains(t, names, "documents")
	path := filepath.Join(t.TempDir(), "report.pdf")
	require.NoError(t, os.WriteFile(path, source, 0600))
	mustCLI(t, "add", path, "--dest", "/documents")
	node := daemonservertest.ResolveNode(t, daemon, "/documents/report.pdf")
	selector := api.ProcessingSelector{NodeID: node.ID, ContentVersionID: node.CurrentVersionID, Profile: "documents"}
	plan, err := daemon.API().PlanDocumentProcessing(t.Context(), &apiclient.PlanDocumentProcessingRequestOptions{Body: &api.ProcessingPlanRequest{Selector: selector}})
	require.NoError(t, err)
	require.Len(t, plan.Flow, 1)
	job, err := daemon.StartProcessing(t.Context(), api.StartProcessingRequest{Selector: selector, PlanFingerprint: plan.Fingerprint, Consent: true}, plan.ProfileFingerprint)
	require.Error(t, err)
	require.Equal(t, node.CurrentVersionID, job.ContentVersionID)
	// The stream ends after the provider rejects the input and the durable
	// job records the terminal failure.
	status, err := daemon.ProcessingStatus(t.Context(), job.ID)
	require.NoError(t, err)
	require.Equal(t, "failed", status.State, "%+v", status)
	require.Equal(t, "unsupported_input", status.FailureCode)
	require.Positive(t, attempts.Load(), "restart must resend OCR before the old lease expires")
}

func TestDaemonWatchProfileAdmitsImports(t *testing.T) {
	const child = "DOCBANK_TEST_INTERRUPT_MISTRAL"
	const interrupted = 42
	if os.Getenv(child) == "1" {
		modelruntime.MistralOCRTestClient = func(client *http.Client) *http.Client {
			client.Transport = mistralProbeTransport(func(*http.Request) (*http.Response, error) {
				// Exit inside the request, as a kill would.
				os.Exit(interrupted)
				return nil, errors.New("os.Exit returned unexpectedly")
			})
			return client
		}
		daemonservertest.Start(t)
		daemonservertest.Settle(t)
		t.Fatal("daemon never sent the OCR request")
	}

	inbox := t.TempDir()
	daemon, attempts, stop := startMistralOCRDaemon(t, []config.WatchConfig{{Name: "inbox", Source: inbox, Destination: "/inbox", Profile: "documents", CaptureOnChange: true, ScanInterval: config.Duration(time.Hour)}}, false)
	path := filepath.Join(t.TempDir(), "consent.pdf")
	require.NoError(t, os.WriteFile(path, mistraltest.MinimalPDF("consent source"), 0600))
	mustCLI(t, "add", path, "--dest", "/documents")
	node := daemonservertest.ResolveNode(t, daemon, "/documents/consent.pdf")
	selector := api.ProcessingSelector{NodeID: node.ID, ContentVersionID: node.CurrentVersionID, Profile: "documents"}
	plan, err := daemon.API().PlanDocumentProcessing(t.Context(), &apiclient.PlanDocumentProcessingRequestOptions{Body: &api.ProcessingPlanRequest{Selector: selector}})
	require.NoError(t, err)
	_, err = daemon.API().GrantDocumentProcessingConsent(t.Context(), &apiclient.GrantDocumentProcessingConsentRequestOptions{Body: &api.ProcessingConsentGrantRequest{Selector: selector, PlanFingerprint: plan.Fingerprint}})
	require.NoError(t, err)
	stop()
	require.NoError(t, os.WriteFile(filepath.Join(inbox, "watched.pdf"), mistraltest.MinimalPDF("interrupted OCR"), 0600))
	executable, err := os.Executable()
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), packagetest.DaemonStartTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, executable, "-test.run=^TestDaemonWatchProfileAdmitsImports$")
	cmd.Env = append(os.Environ(), child+"=1")
	output, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	require.ErrorAs(t, err, &exit, "%s", output)
	require.Equal(t, interrupted, exit.ExitCode(), "%s", output)

	stop = daemonservertest.Start(t)
	daemonservertest.Settle(t)
	watched := daemonservertest.ResolveNode(t, daemonservertest.Client(t), "/inbox/watched.pdf")
	stop()
	db, err := corestore.DefaultSQLiteDriver().Open(filepath.Join(os.Getenv("DOCBANK_HOME"), "docbank.db"),
		sqlite.OpenOptions{Access: sqlite.ReadOnlyImmutable, TransactionMode: sqlite.Deferred})
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()
	// The daemon watch callback queues the exact imported version. The
	// synthetic provider fails, so after the client's HTTP retries the worker
	// records a transient failure that waits to retry; the held worker clock
	// keeps that retry from coming due.
	// The latest document-wide status may belong to automatic PDF extraction.
	var state string
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT j.state FROM rendition_jobs j
		JOIN rendition_job_waiters w ON w.job_id=j.job_id
		WHERE w.content_version_id=? AND w.profile_fingerprint=?`, watched.CurrentVersionID, plan.ProfileFingerprint).Scan(&state))
	require.Equal(t, "retry_wait", state)
	require.Positive(t, attempts.Load(), "restart must resend OCR before the old lease expires")
}
