package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/document/emailpdf"
	"go.kenn.io/docbank/document/pagerender"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/apiclient"
	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/home"
	"go.kenn.io/docbank/internal/processing"
	"go.kenn.io/docbank/internal/redactiontest"
	"go.kenn.io/docbank/internal/store"
	docsqlite "go.kenn.io/docbank/sqlite"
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
	dir := t.TempDir()
	t.Setenv("DOCBANK_HOME", dir)
	watchDir := filepath.Join(t.TempDir(), "inbox")
	require.NoError(t, os.MkdirAll(watchDir, 0o700))
	cfgText := fmt.Sprintf("[[watch]]\nname = \"inbox\"\nsource = %q\ndestination = \"/inbox\"\nprofile = \"missing-profile\"\n", watchDir)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), []byte(cfgText), 0o600))

	ctx, cancel := context.WithTimeout(t.Context(), daemonStartTimeout)
	defer cancel()
	err := runServe(ctx)
	require.ErrorContains(t, err, "missing-profile")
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

	startServe(t)
	rec := waitForDaemon(t, dir)
	settleDaemon(t)

	client := daemonconn.New("http://"+rec.Address, rec.Metadata["api_key"])
	t.Cleanup(func() { _ = client.Close() })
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

	stop := startServe(t)
	rec := waitForDaemon(t, dir)
	settleDaemon(t)

	client := daemonconn.New("http://"+rec.Address, rec.Metadata["api_key"])
	t.Cleanup(func() { _ = client.Close() })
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
