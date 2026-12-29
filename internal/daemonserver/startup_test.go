package daemonserver_test

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/emailpdf"
	"go.kenn.io/docbank/document/pagerender"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/daemonserver"
	"go.kenn.io/docbank/internal/daemonservertest"
	"go.kenn.io/docbank/internal/home"
	"go.kenn.io/docbank/internal/packagetest"
	"go.kenn.io/docbank/internal/processing"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/redactiontest"
	"go.kenn.io/docbank/internal/store"
	docsqlite "go.kenn.io/docbank/sqlite"
)

func TestDaemonRecoversInterruptedUpgradePublication(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("DOCBANK_HOME", dir)
	daemonservertest.SeedReleasedV090Vault(t, dir)
	path := (home.Layout{Root: dir}).DBPath()
	require.NoError(t, store.PrepareReleasedSchemaUpgrade(t.Context(), path))

	// Recreate the gap between moving the source aside and publishing the stage.
	stage := store.UpgradeStagePath(path, 1)
	require.NoError(t, os.Rename(path, stage))
	if runtime.GOOS != "windows" {
		require.NoError(t, os.Chmod(stage, 0o644))
	}
	daemonservertest.Start(t)
	daemonservertest.Settle(t)
	require.NoFileExists(t, stage)
	require.FileExists(t, path+store.V090BackupSuffix)
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		require.NoError(t, err)
		require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	}
	daemonservertest.ResolveNode(t, daemonservertest.Client(t), "/hello.txt")
}

func TestDaemonShutdownDuringReleasedSchemaUpgrade(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("DOCBANK_HOME", dir)
	daemonservertest.SeedReleasedV090Vault(t, dir)

	upgradeStarted := make(chan struct{})
	upgradeCanceled := make(chan struct{})
	origPrepare := daemonserver.PrepareReleasedSchemaUpgradeFunc
	t.Cleanup(func() {
		daemonserver.PrepareReleasedSchemaUpgradeFunc = origPrepare
	})
	daemonserver.PrepareReleasedSchemaUpgradeFunc = func(ctx context.Context, _ string) error {
		close(upgradeStarted)
		<-ctx.Done()
		close(upgradeCanceled)
		return ctx.Err()
	}

	ctx, cancel := context.WithTimeout(t.Context(), packagetest.DaemonStartTimeout)
	defer cancel()
	done := make(chan error, 1)
	ready := make(chan daemonserver.Ready, 1)
	go func() { done <- daemonserver.Serve(ctx, func(r daemonserver.Ready) { ready <- r }) }()

	<-ready
	<-upgradeStarted
	rec := daemonservertest.WaitFor(t, dir)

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
	case <-time.After(packagetest.DaemonShutdownTimeout):
		require.FailNow(t, "upgrade job did not observe shutdown cancellation")
	}
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(packagetest.DaemonShutdownTimeout):
		require.FailNow(t, "daemon did not exit after shutdown during upgrade")
	}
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

	origEmailQualify := daemonserver.EmailPDFQualifyFunc
	origPageQualify := daemonserver.PageRuntimeQualifyFunc
	t.Cleanup(func() {
		daemonserver.EmailPDFQualifyFunc = origEmailQualify
		daemonserver.PageRuntimeQualifyFunc = origPageQualify
	})
	daemonserver.EmailPDFQualifyFunc = func(ctx context.Context, _ config.Config, _ *store.Store, _ *blob.Store, _, _ string, _ *processing.RenditionRuntimeRegistry) (*processing.EmailPDFRuntime, error) {
		close(emailProbeStarted)
		select {
		case <-releaseEmailProbe:
			return nil, fmt.Errorf("%w: synthetic probe failure", emailpdf.ErrUnavailable)
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	daemonserver.PageRuntimeQualifyFunc = func(ctx context.Context, _ pagerender.Profile) (*pagerender.Runtime, error) {
		close(pageProbeStarted)
		select {
		case <-releasePageProbe:
			return nil, pagerender.ErrUnavailable
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	daemonservertest.Start(t)
	rec := daemonservertest.WaitFor(t, dir)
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
	daemonservertest.Settle(t)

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

	origPageQualify := daemonserver.PageRuntimeQualifyFunc
	probeStarted := make(chan struct{})
	releaseProbe := make(chan struct{})
	t.Cleanup(func() { daemonserver.PageRuntimeQualifyFunc = origPageQualify })
	daemonserver.PageRuntimeQualifyFunc = func(ctx context.Context, p pagerender.Profile) (*pagerender.Runtime, error) {
		close(probeStarted)
		select {
		case <-releaseProbe:
			return origPageQualify(ctx, p)
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	daemonservertest.Start(t)
	rec := daemonservertest.WaitFor(t, dir)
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
		Selection: processingstore.PageBinding{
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
	origWaitHook := daemonserver.PageRuntimeWaitHook
	requestWaiting := make(chan struct{})
	var signalWaiting sync.Once
	t.Cleanup(func() { daemonserver.PageRuntimeWaitHook = origWaitHook })
	daemonserver.PageRuntimeWaitHook = func() {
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

	daemonservertest.Settle(t)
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
	db, err := corestore.DefaultSQLiteDriver().Open(layout.DBPath(), docsqlite.OpenOptions{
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
	origEnsure := daemonserver.EnsureNonUniqueIndexesFunc
	maintenanceHoldingWriter := make(chan struct{})
	releaseMaintenance := make(chan struct{})
	runtimePublishedBeforeMaintenance := make(chan bool, 1)
	t.Cleanup(func() { daemonserver.EnsureNonUniqueIndexesFunc = origEnsure })
	daemonserver.EnsureNonUniqueIndexesFunc = func(s *store.Store, ctx context.Context, mutate func(context.Context, func() error) error) (int, error) {
		recs, listErr := daemonconn.RuntimeStore(dir).List()
		runtimePublishedBeforeMaintenance <- (listErr == nil && len(recs) > 0)
		if err := mutate(ctx, func() error {
			lockDB, openErr := corestore.DefaultSQLiteDriver().Open(layout.DBPath(), docsqlite.OpenOptions{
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

	stop := daemonservertest.Start(t)
	rec := daemonservertest.WaitFor(t, dir)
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
	daemonservertest.Settle(t)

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
