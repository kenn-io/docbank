package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/fx"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/bundle"
	"go.kenn.io/docbank/document/emailpdf"
	"go.kenn.io/docbank/document/pagerender"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/apiclient"
	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/components"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/home"
	"go.kenn.io/docbank/internal/jobs"
	"go.kenn.io/docbank/internal/processing"
	"go.kenn.io/docbank/internal/redactiontest"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/telemetry"
	docsqlite "go.kenn.io/docbank/sqlite"
	"go.kenn.io/kit/lifecycle"
)

func seedReleasedV090Vault(t *testing.T, root string) string {
	t.Helper()
	layout := home.Layout{Root: root}
	require.NoError(t, layout.Ensure())
	schemaBytes, err := os.ReadFile(filepath.Join("..", "..", "internal", "store", "testdata", "schema-v0.9.0.sql"))
	require.NoError(t, err)
	db, err := store.DefaultSQLiteDriver().Open(layout.DBPath(), docsqlite.OpenOptions{
		Access: docsqlite.Create, TransactionMode: docsqlite.Immediate,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	_, err = db.ExecContext(t.Context(), string(schemaBytes))
	require.NoError(t, err)

	const (
		ts        = "2026-07-19T12:00:00.000000000Z"
		vid       = "10000000-0000-4000-8000-000000000001"
		verID     = "20000000-0000-4000-8000-000000000001"
		opID      = "30000000-0000-4000-8000-000000000001"
		looseHash = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	)
	tx, err := db.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	_, err = tx.ExecContext(t.Context(), `PRAGMA defer_foreign_keys = ON`)
	require.NoError(t, err)
	for _, stmt := range []struct {
		query string
		args  []any
	}{
		{`INSERT INTO vault_metadata(singleton, vault_id) VALUES(1, ?)`, []any{vid}},
		{`INSERT INTO blobs(hash, size, created_at) VALUES(?, 5, ?)`, []any{looseHash, ts}},
		{`INSERT INTO nodes(id, parent_id, name, kind, current_version_id, revision, created_at, modified_at) VALUES(1, NULL, '', 'dir', NULL, 1, ?, ?)`, []any{ts, ts}},
		{`INSERT INTO nodes(id, parent_id, name, kind, current_version_id, revision, created_at, modified_at) VALUES(2, 1, 'hello.txt', 'file', ?, 1, ?, ?)`, []any{verID, ts, ts}},
		{`INSERT INTO content_versions(version_id, node_id, blob_hash, size, mime_type, recorded_at, node_revision, introduced_operation_id, transition_kind) VALUES(?, 2, ?, 5, 'text/plain', ?, 1, ?, 'content_create')`, []any{verID, looseHash, ts, opID}},
	} {
		_, err = tx.ExecContext(t.Context(), stmt.query, stmt.args...)
		require.NoError(t, err)
	}
	require.NoError(t, tx.Commit())
	require.NoError(t, db.Close())
	return vid
}

func TestDaemonRealReleasedSchemaUpgradeDoesNotBlockReadiness(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("DOCBANK_HOME", dir)
	wantVaultID := seedReleasedV090Vault(t, dir)

	upgradeStarted := make(chan struct{})
	releaseUpgrade := make(chan struct{})
	origPrepare := prepareReleasedSchemaUpgradeFunc
	t.Cleanup(func() {
		prepareReleasedSchemaUpgradeFunc = origPrepare
	})
	prepareReleasedSchemaUpgradeFunc = func(ctx context.Context, path string) error {
		close(upgradeStarted)
		select {
		case <-releaseUpgrade:
			return origPrepare(ctx, path)
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	// Real InspectReleasedSchemaUpgrade detects the v0.9.0 database without stubbing.
	startServe(t)
	<-upgradeStarted
	rec := waitForDaemon(t, dir)

	// Discovery (ping + ownership challenge) must succeed while cutover runs.
	foundRec, ping, ok, err := daemonconn.Find(t.Context(), dir)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, rec.Address, foundRec.Address)
	assert.Equal(t, "docbank", ping.Service)

	// Unauthenticated requests to /api/v1/jobs remain fail-closed.
	unauthReq, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+rec.Address+"/api/v1/jobs", nil)
	require.NoError(t, err)
	unauthResp, err := http.DefaultClient.Do(unauthReq)
	require.NoError(t, err)
	_ = unauthResp.Body.Close()
	assert.Equal(t, http.StatusUnauthorized, unauthResp.StatusCode)

	// Authenticated /api/v1/jobs reports maintenance:schema-upgrade running.
	client := daemonconn.New("http://"+rec.Address, rec.Metadata["api_key"])
	t.Cleanup(func() { _ = client.Close() })
	list, err := client.API().ListJobs(t.Context())
	require.NoError(t, err)
	var upgradeJob *api.Job
	for i := range list.Items {
		if list.Items[i].Name == "maintenance:schema-upgrade" {
			upgradeJob = &list.Items[i]
			break
		}
	}
	require.NotNil(t, upgradeJob)
	assert.Equal(t, "running", upgradeJob.Status)
	assert.True(t, upgradeJob.Busy)

	// Vault data routes return 503 vault_upgrading while cutover runs.
	infoReq, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+rec.Address+"/api/v1/info", nil)
	require.NoError(t, err)
	infoReq.Header.Set("X-Api-Key", rec.Metadata["api_key"])
	infoResp, err := http.DefaultClient.Do(infoReq)
	require.NoError(t, err)
	infoBody, err := io.ReadAll(infoResp.Body)
	require.NoError(t, err)
	require.NoError(t, infoResp.Body.Close())
	assert.Equal(t, http.StatusServiceUnavailable, infoResp.StatusCode)
	assert.Contains(t, string(infoBody), "vault_upgrading")
	assert.NotEmpty(t, infoResp.Header.Get("Retry-After"))

	// Release real cutover and confirm the daemon swaps atomically to the upgraded vault.
	close(releaseUpgrade)
	settleDaemon(t)

	info, err := client.API().VaultInfo(t.Context())
	require.NoError(t, err)
	assert.Equal(t, wantVaultID, info.VaultID)
	assert.Equal(t, int64(1), info.LiveFiles)

	resolved, err := client.API().ResolvePath(t.Context(), &apiclient.ResolvePathRequestOptions{
		Query: &apiclient.ResolvePathQuery{Path: "/hello.txt"},
	})
	require.NoError(t, err)
	assert.Equal(t, "hello.txt", resolved.Name)

	list, err = client.API().ListJobs(t.Context())
	require.NoError(t, err)
	upgradeJob = nil
	for i := range list.Items {
		if list.Items[i].Name == "maintenance:schema-upgrade" {
			upgradeJob = &list.Items[i]
			break
		}
	}
	require.NotNil(t, upgradeJob)
	assert.Equal(t, "completed", upgradeJob.Status)
}

func TestDaemonReleasedSchemaUpgradeFailureExitsNonZero(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("DOCBANK_HOME", dir)
	seedReleasedV090Vault(t, dir)

	origPrepare := prepareReleasedSchemaUpgradeFunc
	t.Cleanup(func() {
		prepareReleasedSchemaUpgradeFunc = origPrepare
	})
	prepareReleasedSchemaUpgradeFunc = func(context.Context, string) error {
		return errors.New("synthetic cutover failure")
	}

	ctx, cancel := context.WithTimeout(t.Context(), daemonStartTimeout)
	defer cancel()
	err := serveDaemon(ctx, nil)
	require.ErrorContains(t, err, "synthetic cutover failure")

	// Runtime record must be removed and the vault lock released.
	recs, listErr := daemonconn.RuntimeStore(dir).List()
	require.NoError(t, listErr)
	assert.Empty(t, recs)
	lock, lockErr := (home.Layout{Root: dir}).TryLockExclusive()
	require.NoError(t, lockErr)
	require.NoError(t, lock.Release())
}

func TestDaemonShutdownDuringReleasedSchemaUpgrade(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("DOCBANK_HOME", dir)
	seedReleasedV090Vault(t, dir)

	upgradeStarted := make(chan struct{})
	upgradeCanceled := make(chan struct{})
	origPrepare := prepareReleasedSchemaUpgradeFunc
	t.Cleanup(func() {
		prepareReleasedSchemaUpgradeFunc = origPrepare
	})
	prepareReleasedSchemaUpgradeFunc = func(ctx context.Context, _ string) error {
		close(upgradeStarted)
		<-ctx.Done()
		close(upgradeCanceled)
		return ctx.Err()
	}

	ctx, cancel := context.WithTimeout(t.Context(), daemonStartTimeout)
	defer cancel()
	done := make(chan error, 1)
	ready := make(chan serveReady, 1)
	go func() { done <- serveDaemon(ctx, func(r serveReady) { ready <- r }) }()

	<-ready
	<-upgradeStarted
	rec := waitForDaemon(t, dir)

	// API-initiated shutdown must cancel the in-progress upgrade and exit cleanly.
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://"+rec.Address+"/api/daemon/shutdown", nil)
	require.NoError(t, err)
	req.Header.Set("X-Api-Key", rec.Metadata["api_key"])
	req.Header.Set("X-Docbank-Daemon-Token", rec.Metadata["shutdown_token"])
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusAccepted, resp.StatusCode)

	select {
	case <-upgradeCanceled:
	case <-time.After(daemonShutdownTimeout):
		require.FailNow(t, "upgrade job did not observe shutdown cancellation")
	}
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(daemonShutdownTimeout):
		require.FailNow(t, "daemon did not exit after shutdown during upgrade")
	}
}

func TestDaemonFailedInitDoesNotCloseStoreUnderRunningJobs(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	layout := home.Layout{Root: dir}
	require.NoError(t, layout.Ensure())

	cfg, _ := mistralOCRProcessingConfig(t)
	profile := cfg.RenditionProfiles["documents"]
	profile.Runtime = nil
	cfg.RenditionProfiles["documents"] = profile
	cfg.Watches = []config.WatchConfig{{
		Name:            "inbox",
		Source:          t.TempDir(),
		Destination:     "/inbox",
		Profile:         "documents",
		CaptureOnChange: true,
		SettleTime:      config.Duration(time.Second),
		ScanInterval:    config.Duration(time.Second),
	}}
	// Configuration validation must pass so that building the vault opens the
	// store and reaches the executable-runtime check.
	require.NoError(t, cfg.Validate())

	supervisor := jobs.New(t.Context(), nil)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), daemonShutdownTimeout)
		defer cancel()
		_ = supervisor.Shutdown(ctx)
	})
	logger := slog.New(slog.DiscardHandler)
	reporter := telemetry.New(telemetry.Options{Dir: layout.Root, Logger: logger})
	t.Cleanup(func() { require.NoError(t, reporter.Close()) })
	var vault *daemonVault
	_, err = lifecycle.New(t.Context(), nil,
		fx.Supply(
			&components.Lifetime{Build: t.Context(), Run: t.Context(), Cancel: func() {}},
			daemonVaultDir{layout}, components.Root{}, daemonLoadedConfig{cfg}, logger, reporter,
			components.Spool{Directory: layout.BlobTmpDir(), EmailParent: layout.BlobTmpDir()},
			supervisor, api.NewActivityTracker(),
			daemonServing{startedAt: time.Now(), shutdownToken: "test-token", stop: func() {}, apiAddress: "127.0.0.1:0"},
		),
		daemonVaultComponents,
		fx.Populate(&vault),
	)
	require.ErrorContains(t, err, `watch "inbox" profile "documents" has no executable runtime`)
	assert.Nil(t, vault, "a vault that failed to build must not be handed to the daemon")

	// The store was created while the vault was built and closed on failure.
	reopened, err := store.Open(t.Context(), layout.DBPath())
	require.NoError(t, err)
	require.NoError(t, reopened.Close())
}

func TestDaemonBackgroundProbesDoNotBlockReadiness(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("email PDF background probe runs on Linux")
	}
	dir := t.TempDir()
	t.Setenv("DOCBANK_HOME", dir)

	bundle, fonts := t.TempDir(), t.TempDir()
	chromium := filepath.Join(bundle, "chrome")
	binDir := t.TempDir()
	inspector := filepath.Join(binDir, "inspector")
	renderer := filepath.Join(binDir, "pdftoppm")
	limiter := filepath.Join(binDir, "prlimit")
	pin := strings.Repeat("a", 64)
	cfgText := fmt.Sprintf(`[email_pdf]
chromium = %q
bundle = %q
bundle_sha256 = %q
version = "synthetic"
fonts = %q
fonts_sha256 = %q

[page_runtime]
deployment_identity = "synthetic-test"
[page_runtime.inspector]
path = %q
sha256 = %q
[page_runtime.renderer]
path = %q
sha256 = %q
[page_runtime.limiter]
path = %q
sha256 = %q
`, chromium, bundle, pin, fonts, pin, inspector, pin, renderer, pin, limiter, pin)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), []byte(cfgText), 0o600))

	emailProbeStarted := make(chan struct{})
	releaseEmailProbe := make(chan struct{})
	pageProbeStarted := make(chan struct{})
	releasePageProbe := make(chan struct{})

	origEmailQualify := emailPDFQualifyFunc
	origPageQualify := pageRuntimeQualifyFunc
	t.Cleanup(func() {
		emailPDFQualifyFunc = origEmailQualify
		pageRuntimeQualifyFunc = origPageQualify
	})
	emailPDFQualifyFunc = func(ctx context.Context, _ config.Config, _ *store.Store, _ *blob.Store, _, _ string, _ *processing.RenditionRuntimeRegistry) (*processing.EmailPDFRuntime, error) {
		close(emailProbeStarted)
		select {
		case <-releaseEmailProbe:
			return nil, fmt.Errorf("%w: synthetic probe failure", emailpdf.ErrUnavailable)
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	pageRuntimeQualifyFunc = func(ctx context.Context, _ pagerender.Profile) (*pagerender.Runtime, error) {
		close(pageProbeStarted)
		select {
		case <-releasePageProbe:
			return nil, pagerender.ErrUnavailable
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	startServe(t)
	rec := waitForDaemon(t, dir)
	<-emailProbeStarted
	<-pageProbeStarted

	// Readiness and ordinary vault routes work immediately while both probes are blocked.
	client := daemonconn.New("http://"+rec.Address, rec.Metadata["api_key"])
	t.Cleanup(func() { _ = client.Close() })
	info, err := client.API().VaultInfo(t.Context())
	require.NoError(t, err)
	assert.NotEmpty(t, info.VaultID)

	list, err := client.API().ListJobs(t.Context())
	require.NoError(t, err)
	jobStatus := map[string]string{}
	for _, job := range list.Items {
		jobStatus[job.Name] = job.Status
	}
	assert.Equal(t, "running", jobStatus["probe:email-pdf"])
	assert.Equal(t, "running", jobStatus["probe:page-runtime"])

	// Email PDF requests report in-progress unavailability while the probe runs.
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://"+rec.Address+"/api/v1/email-pdfs", strings.NewReader(`{"paper":"A4"}`))
	require.NoError(t, err)
	req.Header.Set("X-Api-Key", rec.Metadata["api_key"])
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
	assert.Contains(t, string(body), "email_pdf_unavailable")

	close(releaseEmailProbe)
	close(releasePageProbe)
	settleDaemon(t)

	list, err = client.API().ListJobs(t.Context())
	require.NoError(t, err)
	jobStatus = map[string]string{}
	for _, job := range list.Items {
		jobStatus[job.Name] = job.Status
	}
	assert.Equal(t, "failed", jobStatus["probe:email-pdf"])
	assert.Equal(t, "failed", jobStatus["probe:page-runtime"])
}

func TestDaemonPageRuntimeProbeSuccessActivatesPagesWorkerAndAPI(t *testing.T) {
	if !pagerender.SupportedPlatform() {
		t.Skip("page runtime requires Linux amd64")
	}
	dir := t.TempDir()
	t.Setenv("DOCBANK_HOME", dir)
	profile := redactiontest.PageProfile(t)
	cfgText := fmt.Sprintf(`[page_runtime]
deployment_identity = %q
[page_runtime.inspector]
path = %q
sha256 = %q
[page_runtime.renderer]
path = %q
sha256 = %q
[page_runtime.limiter]
path = %q
sha256 = %q
`, profile.DeploymentIdentity,
		profile.Inspector.Path, profile.Inspector.SHA256,
		profile.Renderer.Path, profile.Renderer.SHA256,
		profile.Limiter.Path, profile.Limiter.SHA256)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), []byte(cfgText), 0o600))

	layout := home.Layout{Root: dir}
	require.NoError(t, layout.Ensure())
	seedStore, err := store.Open(t.Context(), layout.DBPath())
	require.NoError(t, err)
	seedBlobs, err := blob.New(store.NewPackCatalog(seedStore), layout.BlobsDir())
	require.NoError(t, err)
	pdfBytes := redactiontest.PDF(t, []string{"CONFIDENTIAL"}, "")
	pdfHash, pdfSize, err := seedBlobs.WriteContext(t.Context(), bytes.NewReader(pdfBytes))
	require.NoError(t, err)
	pdfNode, err := seedStore.CreateFile(t.Context(), seedStore.RootID(), "secret.pdf", pdfHash, pdfSize, "application/pdf")
	require.NoError(t, err)
	require.NoError(t, seedBlobs.Close())
	require.NoError(t, seedStore.Close())

	origPageQualify := pageRuntimeQualifyFunc
	probeStarted := make(chan struct{})
	releaseProbe := make(chan struct{})
	t.Cleanup(func() { pageRuntimeQualifyFunc = origPageQualify })
	pageRuntimeQualifyFunc = func(ctx context.Context, p pagerender.Profile) (*pagerender.Runtime, error) {
		close(probeStarted)
		select {
		case <-releaseProbe:
			return origPageQualify(ctx, p)
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	startServe(t)
	rec := waitForDaemon(t, dir)
	<-probeStarted

	client := daemonconn.New("http://"+rec.Address, rec.Metadata["api_key"])
	t.Cleanup(func() { _ = client.Close() })

	// Ordinary routes respond immediately while the page runtime probe is still running.
	info, err := client.API().VaultInfo(t.Context())
	require.NoError(t, err)
	assert.NotEmpty(t, info.VaultID)

	// Immediately issue a redaction prepare request while the probe is still in
	// flight; the route must wait for qualification rather than returning 503.
	prepareReqBody, err := json.Marshal(processing.RedactionPreparationRequest{
		Selection: store.PageBinding{
			NodeID:   pdfNode.ID,
			Revision: pdfNode.Revision,
			Source: document.PageSource{
				VersionID: pdfNode.CurrentVersionID,
				SHA256:    pdfHash,
				Size:      pdfSize,
			},
		},
	})
	require.NoError(t, err)
	type prepareOutcome struct {
		status int
		body   string
		err    error
	}
	origWaitHook := pageRuntimeWaitHook
	requestWaiting := make(chan struct{})
	var signalWaiting sync.Once
	t.Cleanup(func() { pageRuntimeWaitHook = origWaitHook })
	pageRuntimeWaitHook = func() {
		signalWaiting.Do(func() { close(requestWaiting) })
	}

	prepareDone := make(chan prepareOutcome, 1)
	go func() {
		req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://"+rec.Address+"/api/v1/redaction/prepare", bytes.NewReader(prepareReqBody))
		if reqErr != nil {
			prepareDone <- prepareOutcome{err: reqErr}
			return
		}
		req.Header.Set("X-Api-Key", rec.Metadata["api_key"])
		req.Header.Set("Content-Type", "application/json")
		resp, doErr := http.DefaultClient.Do(req)
		if doErr != nil {
			prepareDone <- prepareOutcome{err: doErr}
			return
		}
		raw, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		prepareDone <- prepareOutcome{status: resp.StatusCode, body: string(raw), err: readErr}
	}()

	// Confirm the prepare request entered Wait() while the probe is still
	// running before releasing qualification.
	select {
	case <-requestWaiting:
	case outcome := <-prepareDone:
		require.FailNowf(t, "redaction prepare returned before waiting for probe", "status=%d body=%s err=%v", outcome.status, outcome.body, outcome.err)
	}
	close(releaseProbe)
	outcome := <-prepareDone
	require.NoError(t, outcome.err)
	require.Equal(t, http.StatusOK, outcome.status, outcome.body)

	settleDaemon(t)
	list, err := client.API().ListJobs(t.Context())
	require.NoError(t, err)
	jobStatus := map[string]string{}
	for _, job := range list.Items {
		jobStatus[job.Name] = job.Status
	}
	assert.Equal(t, "completed", jobStatus["probe:page-runtime"])
	assert.Equal(t, "running", jobStatus["pages:render"])
}

func TestDaemonDeferredStoreMaintenanceRunsInBackground(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("DOCBANK_HOME", dir)
	layout := home.Layout{Root: dir}
	require.NoError(t, layout.Ensure())

	// Seed a current-schema database with a dropped deferrable index, pending
	// legacy plain-text migration, stale photo projection recipe, and a stale
	// upgrade staging file before starting the daemon.
	s, err := store.Open(t.Context(), layout.DBPath())
	require.NoError(t, err)
	legacyHash := strings.Repeat("c", 64)
	_, err = s.CreateFile(t.Context(), s.RootID(), "legacy.txt", legacyHash, 11, "text/plain")
	require.NoError(t, err)
	require.NoError(t, s.Close())
	db, err := store.DefaultSQLiteDriver().Open(layout.DBPath(), docsqlite.OpenOptions{
		Access: docsqlite.ReadWriteExisting, TransactionMode: docsqlite.Immediate,
	})
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `DROP INDEX nodes_parent`)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `UPDATE photo_technical_metadata_state SET projection_recipe='photo-technical/v0'`)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `INSERT INTO extracted_text(
		blob_hash,extractor,extractor_version,status,error,attempts,text,extracted_at
	) VALUES(?, 'plain-text', 1, 'ok', NULL, 1, 'legacy body', '2026-08-22T12:00:00.000000000Z')`, legacyHash)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `DELETE FROM rendition_lexical_heads`)
	require.NoError(t, err)
	require.NoError(t, db.Close())
	staleStage := layout.DBPath() + ".upgrade-v1-staging"
	require.NoError(t, os.WriteFile(staleStage, []byte("stale"), 0o600))

	// Hold the SQLite writer connection inside maintenance:indexes to verify
	// runtime record publication and readiness complete before maintenance runs.
	origEnsure := ensureNonUniqueIndexesFunc
	maintenanceHoldingWriter := make(chan struct{})
	releaseMaintenance := make(chan struct{})
	runtimePublishedBeforeMaintenance := make(chan bool, 1)
	t.Cleanup(func() { ensureNonUniqueIndexesFunc = origEnsure })
	ensureNonUniqueIndexesFunc = func(s *store.Store, ctx context.Context, mutate func(context.Context, func() error) error) (int, error) {
		recs, listErr := daemonconn.RuntimeStore(dir).List()
		runtimePublishedBeforeMaintenance <- (listErr == nil && len(recs) > 0)
		if err := mutate(ctx, func() error {
			lockDB, openErr := store.DefaultSQLiteDriver().Open(layout.DBPath(), docsqlite.OpenOptions{
				Access: docsqlite.ReadWriteExisting, TransactionMode: docsqlite.Immediate,
			})
			if openErr != nil {
				return openErr
			}
			defer func() { _ = lockDB.Close() }()
			tx, txErr := lockDB.BeginTx(ctx, nil)
			if txErr != nil {
				return txErr
			}
			defer func() { _ = tx.Rollback() }()
			close(maintenanceHoldingWriter)
			select {
			case <-releaseMaintenance:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}); err != nil {
			return 0, err
		}
		return origEnsure(s, ctx, mutate)
	}

	stop := startServe(t)
	rec := waitForDaemon(t, dir)
	<-maintenanceHoldingWriter
	assert.True(t, <-runtimePublishedBeforeMaintenance, "runtime record must be published before deferred store maintenance starts")

	// Readiness, discovery, and jobs must respond immediately while maintenance
	// holds both the mutation gate and the SQLite writer lock.
	_, ping, ok, err := daemonconn.Find(t.Context(), dir)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, "docbank", ping.Service)

	client := daemonconn.New("http://"+rec.Address, rec.Metadata["api_key"])
	t.Cleanup(func() { _ = client.Close() })
	duringList, err := client.API().ListJobs(t.Context())
	require.NoError(t, err)
	var indexJob *api.Job
	for i := range duringList.Items {
		if duringList.Items[i].Name == "maintenance:indexes" {
			indexJob = &duringList.Items[i]
			break
		}
	}
	require.NotNil(t, indexJob)
	assert.Equal(t, "running", indexJob.Status)
	assert.True(t, indexJob.Busy)

	close(releaseMaintenance)
	settleDaemon(t)

	list, err := client.API().ListJobs(t.Context())
	require.NoError(t, err)
	statuses := map[string]string{}
	for _, job := range list.Items {
		statuses[job.Name] = job.Status
	}
	assert.Equal(t, "completed", statuses["maintenance:indexes"])
	assert.Equal(t, "completed", statuses["maintenance:legacy-plain-text"])
	assert.Equal(t, "completed", statuses["maintenance:photo-metadata"])
	stop()

	_, err = os.Stat(staleStage)
	require.ErrorIs(t, err, os.ErrNotExist, "maintenance:indexes must clean stale upgrade staging files")

	reopened, err := store.OpenWithOptions(t.Context(), layout.DBPath(), store.OpenOptions{DeferBackgroundMaintenance: true})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	missing, err := reopened.MissingNonUniqueIndexes(t.Context())
	require.NoError(t, err)
	assert.Empty(t, missing)
	needsRefresh, err := reopened.PhotoTechnicalMetadataNeedsRefresh(t.Context())
	require.NoError(t, err)
	assert.False(t, needsRefresh)
	legacyPending, err := reopened.LegacyPlainTextPending(t.Context())
	require.NoError(t, err)
	assert.False(t, legacyPending)
}

// Resuming durable work writes to the catalog, and store maintenance is a
// declared job that can hold the SQLite writer for as long as an index build
// takes.
func TestVaultResumesDurableWorkBeforeItsDeclaredJobsStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		supervisor := jobs.New(t.Context(), slog.New(slog.DiscardHandler))
		var resumed atomic.Bool
		startedAfterResume := make(chan bool, 1)
		host := &daemonVaultHost{jobs: supervisor, vault: &daemonVault{
			jobs: []jobs.Job{jobs.Worker("synthetic.maintenance", func(ctx context.Context) error {
				startedAfterResume <- resumed.Load()
				<-ctx.Done()
				return ctx.Err()
			})},
			resume: func(context.Context, *jobs.Supervisor) error {
				// A job that was started already runs now, before the resume ends.
				synctest.Wait()
				resumed.Store(true)
				return nil
			},
		}}

		require.NoError(t, host.startJobs(t.Context()))

		assert.True(t, <-startedAfterResume, "a declared job ran while durable work was still being resumed")
		supervisor.Stop()
		require.NoError(t, supervisor.Shutdown(t.Context()))
	})
}

// endedSessionExport makes a vault in a fresh DOCBANK_HOME that holds one
// queued export of a browser session that ended with its daemon.
func endedSessionExport(t *testing.T) (layout home.Layout, owner, jobID string) {
	t.Helper()
	// The upload directory refuses a path through a symbolic link, and the
	// macOS temporary directory is one.
	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	t.Setenv("DOCBANK_HOME", dir)
	layout = home.Layout{Root: dir}
	require.NoError(t, layout.Ensure())
	owner = "ended-browser-session"
	s, err := store.Open(t.Context(), layout.DBPath())
	require.NoError(t, err)
	node, err := s.CreateFile(t.Context(), s.RootID(), "synthetic.txt", strings.Repeat("e", 64), 12, "text/plain")
	require.NoError(t, err)
	source, err := s.CreateExportSource(t.Context(), owner, bundle.SourceRequest{OperationID: uuid.New().String(), Kind: "nodes", NodeIDs: []int64{node.ID}}, nil)
	require.NoError(t, err)
	plan, err := s.CreateExportPlan(t.Context(), owner, bundle.PlanRequest{
		OperationID: uuid.New().String(), SourceID: source.ID, MemberHash: source.MemberHash, Roles: []bundle.RolePolicy{{Role: "original"}},
	})
	require.NoError(t, err)
	job, err := s.QueueExportJob(t.Context(), owner, bundle.JobRequest{OperationID: uuid.New().String(), PlanID: plan.ID, Fingerprint: plan.Fingerprint})
	require.NoError(t, err)
	require.NoError(t, s.Close())
	return layout, owner, job.ID
}

// A browser session ends with its daemon, so nothing can collect an export it
// left behind. The next daemon cancels it while it opens the vault, before it
// takes a request, while no new session's export can be mistaken for it.
func TestOpeningTheVaultCancelsTheExportsOfEndedBrowserSessions(t *testing.T) {
	layout, owner, jobID := endedSessionExport(t)
	logger := slog.New(slog.DiscardHandler)
	supervisor := jobs.New(t.Context(), logger)
	reporter := telemetry.New(telemetry.Options{Dir: layout.Root, Logger: logger})
	t.Cleanup(func() { require.NoError(t, reporter.Close()) })
	cfg := config.Default()
	cfg.Server.APIKey = "synthetic-api-key"

	// The vault is built and never started: no request is served and no job
	// runs, the export worker included.
	// fx builds only what is asked for, so the test asks for the whole vault,
	// as the daemon does.
	var catalog *store.Store
	var vault *daemonVault
	app, err := lifecycle.New(t.Context(), nil,
		fx.Supply(
			&components.Lifetime{Build: t.Context(), Run: t.Context(), Cancel: func() {}},
			daemonVaultDir{layout}, components.Root{}, daemonLoadedConfig{cfg}, logger, reporter,
			components.Spool{Directory: layout.BlobTmpDir(), EmailParent: layout.BlobTmpDir()},
			supervisor, api.NewActivityTracker(),
			daemonServing{startedAt: time.Now(), shutdownToken: "test-token", stop: func() {}, apiAddress: "127.0.0.1:0"},
		),
		daemonVaultComponents,
		fx.Populate(&catalog, &vault),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, app.Stop(context.WithoutCancel(t.Context()))) })

	stored, err := catalog.ExportJob(t.Context(), owner, jobID)
	require.NoError(t, err)
	assert.Equal(t, "canceled", stored.State)
	assert.Empty(t, supervisor.Snapshot(), "no job may have run")
}

// One export record that cannot be read must not cost the user every
// document: before the daemon canceled these exports while it opened the
// vault, such a record failed only the export job.
func TestDaemonStartsWhenAnEndedSessionsExportCannotBeCanceled(t *testing.T) {
	layout, _, jobID := endedSessionExport(t)
	db, err := store.DefaultSQLiteDriver().Open(layout.DBPath(), docsqlite.OpenOptions{
		Access: docsqlite.ReadWriteExisting, TransactionMode: docsqlite.Immediate,
	})
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `UPDATE export_jobs SET canonical_json='{"synthetic_unknown_member":true}' WHERE id=?`, jobID)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	// startServe fails the test when the daemon exits before it is ready.
	startServe(t)
}
