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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/document/emailpdf"
	"go.kenn.io/docbank/document/pagerender"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/home"
	"go.kenn.io/docbank/internal/processing"
	"go.kenn.io/docbank/internal/store"
	docsqlite "go.kenn.io/docbank/sqlite"
)

func TestDaemonReleasedSchemaUpgradeDoesNotBlockReadiness(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("DOCBANK_HOME", dir)

	upgradeStarted := make(chan struct{})
	releaseUpgrade := make(chan struct{})
	origInspect := inspectReleasedSchemaUpgradeFunc
	origPrepare := prepareReleasedSchemaUpgradeFunc
	t.Cleanup(func() {
		inspectReleasedSchemaUpgradeFunc = origInspect
		prepareReleasedSchemaUpgradeFunc = origPrepare
	})
	inspectReleasedSchemaUpgradeFunc = func(context.Context, string, ...docsqlite.Driver) (store.ReleasedSchemaUpgradeStatus, error) {
		return store.ReleasedSchemaUpgradeStatus{Needed: true, SourceVersion: 1, SourceRelease: "v0.9.0"}, nil
	}
	prepareReleasedSchemaUpgradeFunc = func(ctx context.Context, path string) error {
		close(upgradeStarted)
		select {
		case <-releaseUpgrade:
			return origPrepare(ctx, path)
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	startServe(t)
	<-upgradeStarted
	rec := waitForDaemon(t, dir)

	// Discovery (ping + ownership challenge) must succeed while upgrade runs.
	foundRec, ping, ok, err := daemonconn.Find(t.Context(), dir)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, rec.Address, foundRec.Address)
	assert.Equal(t, "docbank", ping.Service)

	// Unauthenticated requests to /api/v1/jobs must remain fail-closed.
	unauthReq, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+rec.Address+"/api/v1/jobs", nil)
	require.NoError(t, err)
	unauthResp, err := http.DefaultClient.Do(unauthReq)
	require.NoError(t, err)
	_ = unauthResp.Body.Close()
	assert.Equal(t, http.StatusUnauthorized, unauthResp.StatusCode)

	// Authenticated /api/v1/jobs must report maintenance:schema-upgrade running.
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

	// Vault data routes must return 503 vault_upgrading while upgrade is active.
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

	// Release upgrade and confirm the daemon transitions atomically to serving the vault.
	close(releaseUpgrade)
	settleDaemon(t)

	info, err := client.API().VaultInfo(t.Context())
	require.NoError(t, err)
	assert.NotEmpty(t, info.VaultID)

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

func TestDaemonReleasedSchemaUpgradeFailureReportsJobAnd503(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("DOCBANK_HOME", dir)

	origInspect := inspectReleasedSchemaUpgradeFunc
	origPrepare := prepareReleasedSchemaUpgradeFunc
	t.Cleanup(func() {
		inspectReleasedSchemaUpgradeFunc = origInspect
		prepareReleasedSchemaUpgradeFunc = origPrepare
	})
	inspectReleasedSchemaUpgradeFunc = func(context.Context, string, ...docsqlite.Driver) (store.ReleasedSchemaUpgradeStatus, error) {
		return store.ReleasedSchemaUpgradeStatus{Needed: true, SourceVersion: 1, SourceRelease: "v0.9.0"}, nil
	}
	prepareReleasedSchemaUpgradeFunc = func(context.Context, string) error {
		return errors.New("synthetic cutover failure")
	}

	startServe(t)
	rec := waitForDaemon(t, dir)
	settleDaemon(t)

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
	assert.Equal(t, "failed", upgradeJob.Status)
	assert.Contains(t, upgradeJob.Error, "synthetic cutover failure")

	infoReq, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+rec.Address+"/api/v1/info", nil)
	require.NoError(t, err)
	infoReq.Header.Set("X-Api-Key", rec.Metadata["api_key"])
	infoResp, err := http.DefaultClient.Do(infoReq)
	require.NoError(t, err)
	infoBody, err := io.ReadAll(infoResp.Body)
	require.NoError(t, err)
	require.NoError(t, infoResp.Body.Close())
	assert.Equal(t, http.StatusServiceUnavailable, infoResp.StatusCode)
	assert.Contains(t, string(infoBody), "vault_upgrade_failed")
	assert.Contains(t, string(infoBody), "synthetic cutover failure")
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

func TestDaemonDeferredStoreMaintenanceRunsInBackground(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("DOCBANK_HOME", dir)
	layout := home.Layout{Root: dir}
	require.NoError(t, layout.Ensure())

	// Seed a current-schema database with a dropped non-unique index and a
	// stale photo projection recipe before starting the daemon.
	s, err := store.Open(t.Context(), layout.DBPath())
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
	require.NoError(t, db.Close())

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

	reopened, err := store.OpenWithOptions(t.Context(), layout.DBPath(), store.OpenOptions{DeferBackgroundMaintenance: true})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	missing, err := reopened.MissingNonUniqueIndexes(t.Context())
	require.NoError(t, err)
	assert.Empty(t, missing)
	needsRefresh, err := reopened.PhotoTechnicalMetadataNeedsRefresh(t.Context())
	require.NoError(t, err)
	assert.False(t, needsRefresh)
}
