package api_test

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json/v2"
	"fmt"
	"image"
	"image/png"
	"io"
	"mime"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
	_ "time/tzdata"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/bundle"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/apiclient"
	"go.kenn.io/docbank/internal/backupapp"
	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/processing"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/kit/backup"
	"uuid"
)

// Pause exactly at the source-open gate so maintenance can acquire its real
// exclusive barrier without a large payload or timing-dependent disk fixture.
type pausedExportGate struct {
	gate        *api.OperationGate
	calls       atomic.Int32
	opening     chan struct{}
	resume      chan struct{}
	interrupted chan struct{}
}

func (g *pausedExportGate) MutateContext(ctx context.Context, fn func() error) error {
	if g.calls.Add(1) == 2 {
		close(g.opening)
		select {
		case <-g.resume:
		case <-ctx.Done():
		}
		err := g.gate.MutateContext(ctx, fn)
		if ctx.Err() != nil {
			close(g.interrupted)
		}
		return err
	}
	return g.gate.MutateContext(ctx, fn)
}

func TestExportRevocationInterruptsActiveWorkBehindMaintenance(t *testing.T) {
	t.Parallel()
	now := time.Now()
	synctest.Test(t, func(t *testing.T) {
		// Export deadlines are wall-clock timestamps; start the fake clock at now.
		time.Sleep(time.Until(now))
		gate := api.NewOperationGate()
		paused := &pausedExportGate{gate: gate, opening: make(chan struct{}), resume: make(chan struct{}), interrupted: make(chan struct{})}
		var worker *processing.ExportWorker
		s, key := newTestAPIServer(t, func(d *api.Deps) {
			d.Gate = gate
			var err error
			worker, err = processing.NewExportWorker(d.Store, d.Blobs, d.VaultRoot, paused)
			require.NoError(t, err)
			d.Exports = worker
		})
		handler := s.Server.Handler()
		issued := serveLoopback(t.Context(), handler, http.MethodPost, "/api/daemon/web-session", map[string]string{"X-Api-Key": key}, nil)
		require.Equal(t, http.StatusCreated, issued.Code, issued.Body.String())
		var session struct {
			Token string `json:"token"`
		}
		require.NoError(t, json.Unmarshal(issued.Body.Bytes(), &session))
		token := session.Token
		owner := fmt.Sprintf("%x", sha256.Sum256([]byte(token)))
		hash, size, err := s.Blobs.WriteContext(t.Context(), bytes.NewReader([]byte("synthetic cancellation payload")))
		require.NoError(t, err)
		n, err := s.CreateFile(t.Context(), s.RootID(), "cancel.txt", hash, size, "text/plain")
		require.NoError(t, err)
		source, err := s.CreateExportSource(t.Context(), owner, bundle.SourceRequest{OperationID: uuid.New().String(), Kind: "explicit", Members: []bundle.Member{{NodeID: n.ID, VersionID: n.CurrentVersionID, SHA256: hash, Size: size}}}, nil)
		require.NoError(t, err)
		plan, err := s.CreateExportPlan(t.Context(), owner, bundle.PlanRequest{OperationID: uuid.New().String(), SourceID: source.ID, MemberHash: source.MemberHash, Roles: []bundle.RolePolicy{{Role: "original"}}})
		require.NoError(t, err)
		job, err := s.QueueExportJob(t.Context(), owner, bundle.JobRequest{OperationID: uuid.New().String(), PlanID: plan.ID, Fingerprint: plan.Fingerprint})
		require.NoError(t, err)
		finished := make(chan error, 1)
		go func() { _, err := worker.RunOne(t.Context()); finished <- err }()
		select {
		case <-paused.opening:
		case err := <-finished:
			t.Fatalf("worker finished before reaching the source gate: %v", err)
		}
		held, release := make(chan struct{}), make(chan struct{})
		maintenanceDone := make(chan error, 1)
		go func() {
			maintenanceDone <- gate.MaintainContext(t.Context(), func() error { close(held); <-release; return nil })
		}()
		<-held
		close(paused.resume)
		revoked := make(chan int, 1)
		go func() {
			response := serveLoopback(t.Context(), handler, http.MethodDelete, "/api/daemon/web-session", map[string]string{api.WebSessionHeader: token}, nil)
			revoked <- response.Code
		}()
		// Revocation cancels the active export at once, then waits behind
		// maintenance to record the cancellation durably.
		synctest.Wait()
		select {
		case <-paused.interrupted:
		default:
			t.Fatal("revocation did not interrupt active export while maintenance blocked durable cancellation")
		}
		// No timeout may abandon the durable mutation, however long maintenance runs.
		time.Sleep(time.Hour)
		select {
		case <-revoked:
			t.Fatal("revocation abandoned blocked durable cancellation")
		default:
		}
		close(release)
		require.NoError(t, <-maintenanceDone)
		require.Equal(t, http.StatusNoContent, <-revoked)
		require.NoError(t, <-finished)
		_, err = s.ExportJob(t.Context(), owner, job.ID)
		require.ErrorIs(t, err, store.ErrNotFound)
	})
}

func TestExportAPIWorkerVerifiedTicketPreservesRetainedArchive(t *testing.T) {
	t.Parallel()
	var worker *processing.ExportWorker
	ts, s := newTestServer(t, func(d *api.Deps) {
		var err error
		d.Gate = api.NewOperationGate()
		worker, err = processing.NewExportWorker(d.Store, d.Blobs, d.VaultRoot, d.Gate)
		require.NoError(t, err)
		d.Exports = worker
	})
	n := createFileWithContent(t, ts, s, "/synthetic.txt", "synthetic original\n")
	client := daemonconn.New(ts.URL, testAPIKey).API()
	source, err := client.CreateExportSource(t.Context(), &apiclient.CreateExportSourceRequestOptions{Body: &bundle.SourceRequest{OperationID: uuid.New().String(), Kind: "explicit", Members: []bundle.Member{{NodeID: n.ID, VersionID: n.CurrentVersionID, SHA256: n.BlobHash, Size: n.Size}}}})
	require.NoError(t, err)
	plan, err := client.CreateExportPlan(t.Context(), &apiclient.CreateExportPlanRequestOptions{Body: &bundle.PlanRequest{OperationID: uuid.New().String(), SourceID: source.ID, MemberHash: source.MemberHash, Roles: []bundle.RolePolicy{{Role: "original"}}}})
	require.NoError(t, err)
	job, err := client.CreateExportJob(t.Context(), &apiclient.CreateExportJobRequestOptions{Body: &bundle.JobRequest{OperationID: uuid.New().String(), PlanID: plan.ID, Fingerprint: plan.Fingerprint}})
	require.NoError(t, err)
	processed, err := worker.RunOne(t.Context())
	require.NoError(t, err)
	require.True(t, processed)
	job, err = client.GetExportJob(t.Context(), &apiclient.GetExportJobRequestOptions{PathParams: &apiclient.GetExportJobPath{ID: job.ID}})
	require.NoError(t, err)
	require.Equal(t, "completed", job.State)
	progress := s.Server.API().OpenAPI().Paths["/api/v1/exports/jobs/{id}/events"]
	require.NotNil(t, progress, "progress stream must be discoverable from OpenAPI")
	require.NotNil(t, progress.Get.Responses["200"].Content["application/x-ndjson"])
	response, body := do(t, ts, http.MethodGet, "/api/v1/exports/jobs/"+job.ID+"/events?after=1", nil, nil)
	require.Equal(t, http.StatusOK, response.StatusCode, body)
	var event struct {
		Delivery       string     `json:"delivery"`
		RequestedAfter int64      `json:"requested_after"`
		Job            bundle.Job `json:"job"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &event))
	require.Equal(t, "current_state", event.Delivery)
	require.Equal(t, int64(1), event.RequestedAfter)
	require.Equal(t, *job, event.Job)
	// Invalid names fail before leasing, so a bad request cannot consume or
	// damage the retained archive. Unknown destination fields are rejected too.
	for _, tc := range []struct {
		request any
		status  int
	}{{bundle.DownloadRequest{Basename: "../unsafe.zip"}, http.StatusBadRequest}, {map[string]string{"destination": "/unsafe.zip"}, http.StatusUnprocessableEntity}} {
		response, body = do(t, ts, http.MethodPost, "/api/v1/exports/jobs/"+job.ID+"/download", nil, tc.request)
		require.Equal(t, tc.status, response.StatusCode, body)
	}
	for _, name := range []string{"", "Review 2026.zip"} {
		ticket, err := client.DownloadExportArchive(t.Context(), &apiclient.DownloadExportArchiveRequestOptions{PathParams: &apiclient.DownloadExportArchivePath{ID: job.ID}, Body: &bundle.DownloadRequest{Basename: name}})
		require.NoError(t, err)
		require.Equal(t, job.Receipt, &ticket.Receipt)
		// Finish the handler and its lease cleanup before later removing the
		// archive. Reading the HTTP body alone does not wait for server defers.
		request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+ticket.URL, nil)
		request.RemoteAddr = "127.0.0.1:12345"
		recorder := httptest.NewRecorder()
		s.Server.Handler().ServeHTTP(recorder, request)
		resp := recorder.Result()
		_, params, err := mime.ParseMediaType(resp.Header.Get("Content-Disposition"))
		require.NoError(t, err)
		if name == "" {
			name = "docbank-bundle.zip"
		}
		require.Equal(t, name, params["filename"])
		require.Equal(t, http.StatusOK, resp.StatusCode)
		archive, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		z, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
		require.NoError(t, err)
		require.Len(t, z.File, 4)
		request, err = http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+ticket.URL, nil)
		require.NoError(t, err)
		resp, err = ts.Client().Do(request)
		require.NoError(t, err)
		require.Equal(t, http.StatusNotFound, resp.StatusCode)
		require.NoError(t, resp.Body.Close())
	}
	ticket, err := client.DownloadExportArchive(t.Context(), &apiclient.DownloadExportArchiveRequestOptions{
		PathParams: &apiclient.DownloadExportArchivePath{ID: job.ID}, Body: &bundle.DownloadRequest{},
	})
	require.NoError(t, err)
	response, body = do(t, ts, http.MethodDelete, "/api/v1/exports/jobs/"+job.ID, nil, nil)
	require.Equal(t, http.StatusConflict, response.StatusCode, body)
	require.Contains(t, body, "export_retained")
	request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+ticket.URL, nil)
	request.RemoteAddr = "127.0.0.1:12345"
	recorder := httptest.NewRecorder()
	s.Server.Handler().ServeHTTP(recorder, request)
	resp := recorder.Result()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_, err = io.Copy(io.Discard, resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	// Cancellation after unlink rolls back the row. Download must explain how
	// to recover that retained job, rather than report an unexplained 500.
	releaseCtx, cancel := context.WithCancel(t.Context())
	defer cancel()
	err = s.ReleaseExportJob(releaseCtx, "master", job.ID, func() error {
		archive := filepath.Join(filepath.Dir(s.DBPath), "export-archives", job.ID+".zip")
		if err := os.Remove(archive); err != nil {
			return err
		}
		cancel()
		return nil
	})
	require.ErrorIs(t, err, context.Canceled)
	response, body = do(t, ts, http.MethodPost,
		"/api/v1/exports/jobs/"+job.ID+"/download", nil, bundle.DownloadRequest{})
	require.Equal(t, http.StatusGone, response.StatusCode, body)
	require.Contains(t, body, "export_expired")
	require.Contains(t, body, "retry release")
	response, body = do(t, ts, http.MethodDelete, "/api/v1/exports/jobs/"+job.ID, nil, nil)
	require.Equal(t, http.StatusNoContent, response.StatusCode, body)
	_, err = client.GetExportJob(t.Context(), &apiclient.GetExportJobRequestOptions{PathParams: &apiclient.GetExportJobPath{ID: job.ID}})
	require.ErrorIs(t, err, store.ErrNotFound)
}

func TestExportOversizedSourceStillReturnsLimit(t *testing.T) {
	t.Parallel()
	ts, _ := newTestServer(t, nil)
	response, body := do(t, ts, http.MethodPost, "/api/v1/exports/sources", nil, bundle.SourceRequest{
		OperationID: uuid.New().String(), Kind: "explicit", Members: []bundle.Member{{
			NodeID: 1, VersionID: uuid.New().String(), SHA256: strings.Repeat("a", 64), Size: bundle.MaxRoleBytes + 1,
		}},
	})
	require.Equal(t, http.StatusRequestEntityTooLarge, response.StatusCode, body)
	require.Equal(t, "export_limit", decodeProblem(t, body).Code)
}

func TestExportRejectsSavedPhotoSnapshot(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, nil)
	saved, err := s.CreateSavedQuery(t.Context(), "Photos", "", store.SavedQueryKindQuery, []byte(`{}`))
	require.NoError(t, err)
	response, body := do(t, ts, http.MethodPost, "/api/v1/saved-queries/"+saved.ID+"/runs",
		map[string]string{"If-Match": `"1"`}, map[string]any{"photos": true})
	result := decodeReply[api.SavedQueryRunResult](t, http.StatusOK, response, body)
	response, body = do(t, ts, http.MethodPost, "/api/v1/exports/sources", nil,
		bundle.SourceRequest{OperationID: uuid.New().String(), Kind: "snapshot", SnapshotID: result.Snapshot.SnapshotID, MemberHash: result.Snapshot.MemberHash})
	require.Equal(t, http.StatusUnprocessableEntity, response.StatusCode, body)
	require.Equal(t, "photo_snapshot_export_unsupported", decodeProblem(t, body).Code)
}

func TestExportSavedQueryRetryDoesNotRerunChangedDefinition(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, nil)
	n := createFileWithContent(t, ts, s, "/first.txt", "first synthetic")
	saved, err := s.CreateSavedQuery(t.Context(), "All synthetic", "", store.SavedQueryKindQuery, []byte(`{}`))
	require.NoError(t, err)
	request := bundle.SourceRequest{OperationID: uuid.New().String(), Kind: "saved_query", SavedQueryID: saved.ID, SavedQueryRevision: saved.Revision}
	response, body := do(t, ts, http.MethodPost, "/api/v1/exports/sources", nil, request)
	first := decodeReply[bundle.Source](t, http.StatusOK, response, body)
	require.Equal(t, 1, first.Total)
	_, err = s.UpdateSavedQuery(t.Context(), saved.ID, saved.Revision, store.SavedQueryPatch{Payload: new([]byte(`{"text":"nothingmatches"}`))})
	require.NoError(t, err)
	createFileWithContent(t, ts, s, "/second.txt", "second synthetic")
	response, body = do(t, ts, http.MethodPost, "/api/v1/exports/sources", nil, request)
	retry := decodeReply[bundle.Source](t, http.StatusOK, response, body)
	require.Equal(t, first, retry)
	var backup bytes.Buffer
	require.NoError(t, s.ExportMetadata(t.Context(), &backup))
	require.Equal(t, 1, strings.Count(backup.String(), `"type":"saved_query_run"`),
		"the retry must not write a second run receipt")
	response, body = rawJSONRequest(t, ts.URL, http.MethodPost, "/api/v1/exports/sources", map[string]string{"X-Api-Key": testAPIKey}, fmt.Sprintf(`{"operation_id":%q,"kind":"nodes","node_ids":[%d],"destination":"/arbitrary"}`, uuid.New().String(), n.ID))
	require.True(t, response.StatusCode == http.StatusBadRequest || response.StatusCode == http.StatusUnprocessableEntity, body)
}

func TestExportBrowserOwnersReleaseAndRevocationFenceJobs(t *testing.T) {
	t.Parallel()
	var worker *processing.ExportWorker
	ts, s := newTestServer(t, func(d *api.Deps) {
		d.Gate = api.NewOperationGate()
		var err error
		worker, err = processing.NewExportWorker(d.Store, d.Blobs, d.VaultRoot, d.Gate)
		require.NoError(t, err)
		d.Exports = worker
	})
	n := createFileWithContent(t, ts, s, "/synthetic.txt", "synthetic")
	first, second := issueWebSession(t, ts), issueWebSession(t, ts)
	headers := map[string]string{"X-Api-Key": "", api.WebSessionHeader: first}
	response, body := do(t, ts, http.MethodPost, "/api/v1/exports/sources", headers, bundle.SourceRequest{OperationID: uuid.New().String(), Kind: "nodes", NodeIDs: []int64{n.ID}})
	source := decodeReply[bundle.Source](t, http.StatusOK, response, body)
	response, body = do(t, ts, http.MethodPost, "/api/v1/exports/plans", headers, bundle.PlanRequest{OperationID: uuid.New().String(), SourceID: source.ID, MemberHash: source.MemberHash, Roles: []bundle.RolePolicy{{Role: "original"}}})
	plan := decodeReply[bundle.Plan](t, http.StatusOK, response, body)
	for _, suffix := range []string{"", "/problems"} {
		path := "/api/v1/exports/plans/" + plan.ID + suffix
		response, body = do(t, ts, http.MethodGet, path, headers, nil)
		require.Equal(t, http.StatusOK, response.StatusCode, body)
		response, body = do(t, ts, http.MethodGet, path,
			map[string]string{"X-Api-Key": "", api.WebSessionHeader: second}, nil)
		require.Equal(t, http.StatusNotFound, response.StatusCode, body)
		// API-key clients share master ownership, not this browser's ownership.
		response, body = do(t, ts, http.MethodGet, path, nil, nil)
		require.Equal(t, http.StatusNotFound, response.StatusCode, body)
	}
	response, body = do(t, ts, http.MethodPost, "/api/v1/exports/jobs", headers, bundle.JobRequest{OperationID: uuid.New().String(), PlanID: plan.ID, Fingerprint: plan.Fingerprint})
	job := decodeReply[bundle.Job](t, http.StatusOK, response, body)
	processed, err := worker.RunOne(t.Context())
	require.NoError(t, err)
	require.True(t, processed)
	jobPath := "/api/v1/exports/jobs/" + job.ID
	response, body = do(t, ts, http.MethodDelete, jobPath,
		map[string]string{"X-Api-Key": "", api.WebSessionHeader: second}, nil)
	require.Equal(t, http.StatusNotFound, response.StatusCode, body)
	for _, path := range []string{
		jobPath + "?unexpected=1",
		"/api/v1/exports/plans/" + plan.ID,
		"/api/v1/exports/sources/" + source.ID,
	} {
		response, body = do(t, ts, http.MethodDelete, path, headers, nil)
		require.Equal(t, http.StatusForbidden, response.StatusCode, body)
	}
	response, body = do(t, ts, http.MethodDelete, jobPath, headers, nil)
	require.Equal(t, http.StatusNoContent, response.StatusCode, body)
	response, body = do(t, ts, http.MethodGet, jobPath, headers, nil)
	require.Equal(t, http.StatusNotFound, response.StatusCode, body)
	response, body = do(t, ts, http.MethodPost, "/api/v1/exports/jobs", headers, bundle.JobRequest{
		OperationID: uuid.New().String(), PlanID: plan.ID, Fingerprint: plan.Fingerprint,
	})
	require.Equal(t, http.StatusOK, response.StatusCode, body)
	claim, err := s.ClaimExportJob(t.Context())
	require.NoError(t, err)
	response, body = do(t, ts, http.MethodDelete, "/api/daemon/web-session", headers, nil)
	require.Equal(t, http.StatusNoContent, response.StatusCode, body)
	require.ErrorIs(t, s.CheckExportClaim(t.Context(), claim), bundle.ErrFenced)
	response, body = do(t, ts, http.MethodPost, "/api/v1/exports/jobs/arbitrary/path", map[string]string{"X-Api-Key": "", api.WebSessionHeader: second}, struct{}{})
	require.Equal(t, http.StatusForbidden, response.StatusCode, body)
}

func TestExportDerivedRolesFreezeReceiptsAcrossHeadReplacement(t *testing.T) {
	t.Parallel()
	var worker *processing.ExportWorker
	var cfg config.Config
	ts, s := newTestServer(t, func(d *api.Deps) {
		renditionTextConfig(d)
		cfg = d.Cfg
		d.Gate = api.NewOperationGate()
		var err error
		worker, err = processing.NewExportWorker(d.Store, d.Blobs, d.VaultRoot, d.Gate)
		require.NoError(t, err)
		d.Exports = worker
	})
	node := createFileWithContent(t, ts, s, "/synthetic.pdf", "%PDF-1.4 synthetic source")
	fixture := publishRenditionTextFixture(t, s, cfg, node)
	n := fixture.node
	selected := document.PageSource{VersionID: n.CurrentVersionID, SHA256: n.BlobHash, Size: n.Size}
	request := store.PageJobRequest{NodeID: n.ID, Revision: n.Revision, Source: selected, Pages: []int{1}, DPI: 72, RuntimeFingerprint: testHash("synthetic-page-runtime")}
	_, err := s.QueuePageJob(t.Context(), uuid.New().String(), request)
	require.NoError(t, err)
	claim, err := s.ClaimPageJob(t.Context())
	require.NoError(t, err)
	frame, err := document.NewPDFPageFrame(selected, 1, [4]float64{0, 0, 72, 72}, [4]float64{0, 0, 72, 72}, 0)
	require.NoError(t, err)
	require.NoError(t, s.PublishPageFrames(t.Context(), claim, []document.PageFrameV1{frame}))
	recipe := document.PageRecipeV1{Contract: document.PageImageContractV1, DPI: 72, Format: "png", RendererIdentity: document.PageRendererIdentity{Executable: "synthetic-renderer", Version: "1", Options: []string{"crop-visible"}}}
	_, frameHash, err := document.MarshalPageFrameV1(frame)
	require.NoError(t, err)
	_, recipeHash, err := document.MarshalPageRecipeV1(recipe)
	require.NoError(t, err)
	var pixels bytes.Buffer
	require.NoError(t, png.Encode(&pixels, image.NewRGBA(image.Rect(0, 0, 72, 72))))
	imageHash, imageSize, err := s.Blobs.WriteContext(t.Context(), bytes.NewReader(pixels.Bytes()))
	require.NoError(t, err)
	require.NoError(t, s.PublishPageImage(t.Context(), claim, document.PageImageV1{Contract: document.PageImageContractV1, Source: selected, Page: 1, FrameSHA256: frameHash, RecipeSHA256: recipeHash, SHA256: imageHash, Size: imageSize, Width: 72, Height: 72}, recipe, &store.BlobPhysical{Encoding: "raw", StoredBytes: imageSize}))
	require.NoError(t, s.FinishPageJob(t.Context(), claim, "completed", ""))
	source, err := s.CreateExportSource(t.Context(), "master", bundle.SourceRequest{OperationID: uuid.New().String(), Kind: "explicit", Members: []bundle.Member{{NodeID: n.ID, VersionID: n.CurrentVersionID, SHA256: n.BlobHash, Size: n.Size}}}, nil)
	require.NoError(t, err)
	plan, err := s.CreateExportPlan(t.Context(), "master", bundle.PlanRequest{OperationID: uuid.New().String(), SourceID: source.ID, MemberHash: source.MemberHash, Roles: []bundle.RolePolicy{{Role: "original"}, {Role: "text", ProfileFingerprint: fixture.profile.Fingerprint}, {Role: "pages", RecipeSHA256: recipeHash}}})
	require.NoError(t, err)
	require.Equal(t, 3, plan.RoleEntries)
	_, err = s.PurgeDerivatives(t.Context(), store.PurgeRequest{ContentVersionIDs: []string{n.CurrentVersionID}})
	require.ErrorIs(t, err, bundle.ErrRetained)
	newHash, newSize, err := s.Blobs.WriteContext(t.Context(), bytes.NewReader([]byte("new synthetic head")))
	require.NoError(t, err)
	_, _, err = s.ReplaceContent(t.Context(), n.ID, n.Revision, newHash, newSize, "text/plain")
	require.NoError(t, err)
	job, err := s.QueueExportJob(t.Context(), "master", bundle.JobRequest{OperationID: uuid.New().String(), PlanID: plan.ID, Fingerprint: plan.Fingerprint})
	require.NoError(t, err)
	processed, err := worker.RunOne(t.Context())
	require.NoError(t, err)
	require.True(t, processed)
	response, body := do(t, ts, http.MethodPost, "/api/v1/exports/jobs/"+job.ID+"/download", nil, struct{}{})
	require.Equal(t, http.StatusOK, response.StatusCode, body)
	var ticket struct {
		URL     string         `json:"url"`
		Receipt bundle.Receipt `json:"receipt"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &ticket))
	httpRequest, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+ticket.URL, nil)
	require.NoError(t, err)
	resp, err := ts.Client().Do(httpRequest)
	require.NoError(t, err)
	archive, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, ticket.Receipt.Size, int64(len(archive)))
	z, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
	require.NoError(t, err)
	require.Len(t, z.File, 6)
	// Portable backup retains the frozen role authority, but never restores
	// runnable owner handles, private archives, or tickets.
	repository, err := backup.Init(filepath.Join(t.TempDir(), "backup"))
	require.NoError(t, err)
	_, err = backupapp.Create(t.Context(), repository, "synthetic-export-test", s.Store, s.Blobs, backup.CreateOptions{Jobs: 1})
	require.NoError(t, err)
	restoredRoot := filepath.Join(t.TempDir(), "restored")
	_, err = backupapp.Restore(t.Context(), repository, "synthetic-export-test", backup.RestoreOptions{TargetDir: restoredRoot, Jobs: 1})
	require.NoError(t, err)
	restored, err := store.OpenForRestore(t.Context(), filepath.Join(restoredRoot, "docbank.db"), store.DefaultSQLiteDriver())
	require.NoError(t, err)
	defer func() { require.NoError(t, restored.Close()) }()
	restoredBlobs, err := blob.New(store.NewPackCatalog(restored), filepath.Join(restoredRoot, "blobs"))
	require.NoError(t, err)
	defer func() { require.NoError(t, restoredBlobs.Close()) }()
	_, err = restored.ExportPlan(t.Context(), "master", plan.ID)
	require.ErrorIs(t, err, store.ErrNotFound)
	roleCount := 0
	require.NoError(t, restored.WalkExportDocuments(t.Context(), plan.ID, func(doc bundle.Document) error {
		for _, role := range doc.Roles {
			reader, size, err := restoredBlobs.OpenStreamContext(t.Context(), role.SHA256)
			require.NoError(t, err)
			require.Equal(t, role.Size, size)
			n, err := io.Copy(io.Discard, reader)
			require.NoError(t, err)
			require.Equal(t, role.Size, n)
			require.True(t, reader.Verified())
			require.NoError(t, reader.Close())
			roleCount++
		}
		return nil
	}))
	require.Equal(t, 3, roleCount)
	if target := os.Getenv("DOCBANK_EXPORT_PROOF"); target != "" {
		require.NoError(t, os.WriteFile(target, archive, 0600))
		t.Logf("proof_sha256=%s proof_size=%d plan=%s", ticket.Receipt.SHA256, ticket.Receipt.Size, plan.Fingerprint)
	}
}

func TestSavedSearchDateErrorKeepsCodeOutOfMessage(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, nil)
	_, err := s.CreateSavedQuery(t.Context(), "broken", "", store.SavedQueryKindQuery, []byte(`{"syntax":"advanced","text":"date:2025-07"}`))
	require.NoError(t, err)
	_, err = s.CreateSavedQuery(t.Context(), "skipped day", "", store.SavedQueryKindQuery, []byte(`{"syntax":"advanced","text":"date:2011-12-30","timezone":"Pacific/Apia"}`))
	require.NoError(t, err)
	for _, tc := range []struct{ text, code string }{
		{"saved:broken", "invalid_date"},
		{`saved:"skipped day"`, "date_not_in_zone"},
	} {
		payload := map[string]any{"query": map[string]any{"syntax": "advanced", "text": tc.text, "timezone": "Pacific/Apia"}}
		resp, body := do(t, ts, http.MethodPost, "/api/v1/workspace/queries", map[string]string{"X-Api-Key": testAPIKey}, payload)
		problem := decodeProblem(t, body)
		require.NotContains(t, problem.Detail, tc.code)
		require.Equal(t, http.StatusBadRequest, resp.StatusCode, body)
		require.Equal(t, tc.code, problem.Code)
		require.Equal(t, &api.ErrorPosition{Offset: len("saved:"), End: len(tc.text)}, problem.Position)
	}
}

func TestDocumentDateHTTPErrorMapping(t *testing.T) {
	t.Parallel()
	ts, _ := newTestServer(t, nil)
	const exportSources = "/api/v1/exports/sources"
	const structured = `"timezone":"Pacific/Apia","filters":{"document_date":{"from":"2011-12-30","to":"2011-12-30"}}`
	const queryHeader = `"v":1,"syntax":"advanced","mode":"lexical","sort":{"field":"name","direction":"asc"}`
	for _, tc := range []struct {
		name, path, payload, code string
		positioned                bool
	}{
		{"workspace control", "/api/v1/workspace/queries", `{"query":{` + structured + `}}`, "date_not_in_zone", false},
		{
			"query export structured", exportSources,
			`{"operation_id":"11111111-1111-4111-8111-111111111111","kind":"query","query":{` +
				queryHeader + `,"text":"",` + structured + `}}`,
			"date_not_in_zone", false,
		},
		{
			"query export positioned control", exportSources,
			`{"operation_id":"22222222-2222-4222-8222-222222222222","kind":"query","query":{` +
				queryHeader + `,"filters":{},"timezone":"Pacific/Apia","text":"date:2011-12-30"}}`,
			"date_not_in_zone", true,
		},
		{"photo browse parse", "/api/v1/photos/assets/query", `{"query":{"timezone":"EST"}}`, "invalid_timezone", false},
		{
			"photo export parse", exportSources,
			`{"operation_id":"33333333-3333-4333-8333-333333333333","kind":"photos","photos":{"hidden":false,"query":{` +
				queryHeader + `,"text":"","filters":{},"timezone":"EST"}}}`,
			"invalid_timezone", false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp, body := rawJSONRequest(t, ts.URL, http.MethodPost, tc.path, map[string]string{"X-Api-Key": testAPIKey}, tc.payload)
			require.Equal(t, http.StatusBadRequest, resp.StatusCode, body)
			problem := decodeProblem(t, body)
			require.Equal(t, tc.code, problem.Code)
			if tc.positioned {
				require.NotNil(t, problem.Position)
			} else {
				require.Nil(t, problem.Position)
			}
		})
	}
}

type exportDownloadRecorder struct {
	*httptest.ResponseRecorder
	onStart func()
}

func (r *exportDownloadRecorder) WriteHeader(status int) {
	r.ResponseRecorder.WriteHeader(status)
	r.onStart()
}

type exportTicketBody struct {
	io.Reader
	beforeRead func()
}

func (b *exportTicketBody) Read(p []byte) (int, error) {
	if b.beforeRead != nil {
		b.beforeRead()
		b.beforeRead = nil
	}
	return b.Reader.Read(p)
}

func TestExportBrowserSlotRecovery(t *testing.T) {
	for _, scenario := range []string{"ninth browser", "CLI skips ticket", "blocked ZIP", "session ends before ticket issuance", "session ends during download", "session ends after completion"} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			var worker *processing.ExportWorker
			ts, s := newTestServer(t, func(d *api.Deps) {
				d.Gate = api.NewOperationGate()
				var err error
				worker, err = processing.NewExportWorker(d.Store, d.Blobs, d.VaultRoot, d.Gate)
				require.NoError(t, err)
				d.Exports = worker
			})
			n := createFileWithContent(t, ts, s, "/synthetic.txt", "synthetic")
			browser := func() map[string]string {
				return map[string]string{"X-Api-Key": "", api.WebSessionHeader: issueWebSession(t, ts)}
			}
			queue := func(headers map[string]string, status int) bundle.Job {
				t.Helper()
				source := doJSON[bundle.Source](t, ts, http.MethodPost, "/api/v1/exports/sources", headers, bundle.SourceRequest{OperationID: uuid.New().String(), Kind: "nodes", NodeIDs: []int64{n.ID}}, http.StatusOK)
				plan := doJSON[bundle.Plan](t, ts, http.MethodPost, "/api/v1/exports/plans", headers, bundle.PlanRequest{OperationID: uuid.New().String(), SourceID: source.ID, MemberHash: source.MemberHash, Roles: []bundle.RolePolicy{{Role: "original"}}}, http.StatusOK)
				resp, body := do(t, ts, http.MethodPost, "/api/v1/exports/jobs", headers, bundle.JobRequest{OperationID: uuid.New().String(), PlanID: plan.ID, Fingerprint: plan.Fingerprint})
				if status == http.StatusConflict {
					require.Equal(t, status, resp.StatusCode, body)
					require.Contains(t, body, "export_capacity")
					return bundle.Job{}
				}
				job := decodeReply[bundle.Job](t, status, resp, body)
				processed, err := worker.RunOne(t.Context())
				require.NoError(t, err)
				require.True(t, processed)
				return job
			}
			archive := func(job bundle.Job) string {
				return filepath.Join(filepath.Dir(s.DBPath), processing.ExportArchiveDirectory, job.ID+".zip")
			}
			first := browser()
			oldest := queue(first, http.StatusOK)
			require.FileExists(t, archive(oldest))
			signOut := func() {
				resp, body := do(t, ts, http.MethodDelete, "/api/daemon/web-session", first, nil)
				require.Equal(t, http.StatusNoContent, resp.StatusCode, body)
			}
			download := func(beforeGET, onStart func()) {
				t.Helper()
				ticket := doJSON[struct {
					URL string `json:"url"`
				}](t, ts, http.MethodPost, "/api/v1/exports/jobs/"+oldest.ID+"/download", first, bundle.DownloadRequest{}, http.StatusOK)
				beforeGET()
				req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+ticket.URL, nil)
				req.RemoteAddr = "127.0.0.1:12345"
				rec := &exportDownloadRecorder{httptest.NewRecorder(), onStart}
				s.Server.Handler().ServeHTTP(rec, req)
				require.Equal(t, http.StatusOK, rec.Code)
				_, err := zip.NewReader(bytes.NewReader(rec.Body.Bytes()), int64(rec.Body.Len()))
				require.NoError(t, err)
			}
			switch scenario {
			case "ninth browser", "CLI skips ticket", "blocked ZIP":
				jobs := []bundle.Job{oldest}
				for range 6 {
					jobs = append(jobs, queue(browser(), http.StatusOK))
				}
				victim := 0
				if scenario != "CLI skips ticket" {
					if scenario == "blocked ZIP" {
						path := archive(oldest)
						require.NoError(t, os.Remove(path))
						require.NoError(t, os.Mkdir(path, 0o700))
						require.NoError(t, os.WriteFile(filepath.Join(path, "keep"), nil, 0o600))
						victim = 1
					}
					jobs = append(jobs, queue(browser(), http.StatusOK))
					queue(browser(), http.StatusOK)
				} else {
					jobs = append(jobs, queue(first, http.StatusOK))
					queue(first, http.StatusConflict)
					for _, job := range jobs {
						require.FileExists(t, archive(job))
					}
					victim = 1
					download(func() { queue(nil, http.StatusOK) }, func() {})
				}
				for i, job := range jobs {
					if scenario == "blocked ZIP" && i == 0 {
						require.DirExists(t, archive(job))
					} else if i == victim {
						require.NoFileExists(t, archive(job))
					} else {
						require.FileExists(t, archive(job))
					}
				}
			case "session ends before ticket issuance":
				jobs, err := s.FinishedBrowserExportJobs(t.Context(), "")
				require.NoError(t, err)
				require.Len(t, jobs, 1)
				// Pin the ZIP through sign-out after authentication, before the route issues its ticket.
				_, _, release, err := worker.Lease(t.Context(), jobs[0].Owner, oldest.ID)
				require.NoError(t, err)
				defer release()
				body := &exportTicketBody{strings.NewReader("{}"), func() {
					signOut()
					require.FileExists(t, archive(oldest))
					release()
				}}
				req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, ts.URL+"/api/v1/exports/jobs/"+oldest.ID+"/download", body)
				req.RemoteAddr = "127.0.0.1:12345"
				req.Header.Set(api.WebSessionHeader, first[api.WebSessionHeader])
				req.Header.Set("Content-Type", "application/json")
				rec := httptest.NewRecorder()
				s.Server.Handler().ServeHTTP(rec, req)
				require.Equal(t, http.StatusRequestTimeout, rec.Code, rec.Body.String())
				require.NoFileExists(t, archive(oldest))
			case "session ends during download":
				download(func() {}, func() { signOut(); require.FileExists(t, archive(oldest)) })
				require.NoFileExists(t, archive(oldest))
			case "session ends after completion":
				cli := queue(nil, http.StatusOK)
				signOut()
				require.NoFileExists(t, archive(oldest))
				require.FileExists(t, archive(cli))
				require.FileExists(t, archive(queue(nil, http.StatusOK)))
			}
			remaining, err := s.FinishedBrowserExportJobs(t.Context(), "")
			require.NoError(t, err)
			want := map[string]int{"blocked ZIP": 8, "ninth browser": 8, "CLI skips ticket": 7}
			require.Len(t, remaining, want[scenario])
		})
	}
}
