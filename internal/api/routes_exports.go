package api

import (
	"context"
	"encoding/json/v2"
	"errors"
	"net/http"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/docbank/document/bundle"
	"go.kenn.io/docbank/internal/processing"
	"go.kenn.io/docbank/internal/productionstore"
	"go.kenn.io/docbank/internal/query"
	"go.kenn.io/docbank/internal/querystore"
)

func exportOwner(ctx context.Context) (string, error) {
	owner, ok := workspaceSnapshotOwner(ctx)
	if !ok {
		return "", NewError(401, "unauthorized", "authenticated export owner required")
	}
	if !browserSessionRequest(ctx) {
		owner = "master"
	}
	return owner, nil
}
func exportProblem(err error) *Error {
	if problem := dateQueryError(err); problem != nil {
		return problem
	}
	switch {
	case errors.Is(err, querystore.ErrPhotoSnapshotExportUnsupported):
		return NewError(http.StatusUnprocessableEntity, "photo_snapshot_export_unsupported", err.Error())
	case errors.Is(err, context.DeadlineExceeded):
		return NewError(http.StatusGatewayTimeout, "export_timeout", "export operation timed out")
	case errors.Is(err, context.Canceled):
		return NewError(http.StatusRequestTimeout, "export_canceled", "export request canceled")
	case errors.Is(err, bundle.ErrRetained):
		return NewError(409, "export_retained", err.Error())
	case errors.Is(err, productionstore.ErrExportJobCapacity):
		return NewError(http.StatusConflict, "export_capacity", "No export job slot is available.")
	case errors.Is(err, bundle.ErrLimit), errors.Is(err, querystore.ErrQuerySnapshotTooLarge):
		return NewError(413, "export_limit", err.Error())
	case errors.Is(err, bundle.ErrExpired), errors.Is(err, querystore.ErrSnapshotGone):
		return NewError(410, "export_expired", err.Error())
	case errors.Is(err, bundle.ErrConflict), errors.Is(err, bundle.ErrFenced):
		return NewError(409, "export_conflict", err.Error())
	case errors.Is(err, bundle.ErrUnavailable):
		return NewError(422, "export_role_unavailable", err.Error())
	default:
		var problem *Error
		if errors.As(FromStoreError(err), &problem) && problem.Status < 500 {
			return problem
		}
		return NewError(500, "export_failed", "export operation failed")
	}
}

// ExportJobList holds every export job that takes up one of the caller's slots.
type ExportJobList struct {
	Items []bundle.Job `json:"items"`
}

type ExportProgressEvent struct {
	Delivery       string     `json:"delivery"`
	RequestedAfter int64      `json:"requested_after"`
	Job            bundle.Job `json:"job"`
}

func registerExportRoutes(mux *http.ServeMux, api huma.API, d Deps, g *OperationGate, snapshots *querystore.QuerySnapshotService, downloads *webDownloadRegistry, sessions *webSessionRegistry) {
	type sourceOutput struct{ Body bundle.Source }
	huma.Register(api, huma.Operation{OperationID: "createExportSource", Method: http.MethodPost, Path: "/api/v1/exports/sources", Summary: "Freeze exact export membership or begin a chunk upload", MaxBodyBytes: 1 << 20}, func(ctx context.Context, in *struct {
		Body    bundle.SourceRequest
		RawBody []byte
	}) (*sourceOutput, error) {
		ctx = browserRoleSearchScope(ctx)
		owner, err := exportOwner(ctx)
		if err != nil {
			return nil, err
		}
		var request bundle.SourceRequest
		if err = json.Unmarshal(in.RawBody, &request, json.RejectUnknownMembers(true)); err != nil {
			return nil, NewError(400, "validation", "invalid export source fields")
		}
		var resolver func(context.Context) ([]bundle.Member, error)
		var queryFingerprint string
		if request.Kind == "photos" && request.Photos != nil {
			resolver = func(ctx context.Context) ([]bundle.Member, error) {
				members, identity, err := d.Store.ResolvePhotoExportMembers(ctx, *request.Photos)
				queryFingerprint = identity
				return members, err
			}
		}
		if request.Kind == "mailbox_collection" {
			// Mailbox imports are vault-scoped and already readable by this
			// authenticated session. The resulting source/plan remains private
			// to the export session; do not reuse the mailbox owner for it.
			resolver = func(ctx context.Context) ([]bundle.Member, error) {
				return d.Store.ExportMailboxCollectionMembers(ctx, mailboxOwner(d), request.CollectionID)
			}
		}
		if request.Kind == "query" || request.Kind == "saved_query" || request.Kind == "snapshot" {
			resolver = func(ctx context.Context) ([]bundle.Member, error) {
				snapshotOwner, _ := workspaceSnapshotOwner(ctx)
				id, hash := request.SnapshotID, request.MemberHash
				if request.Kind != "snapshot" {
					ctx = querystore.WithSafeDocumentDateSearch(ctx)
					var page querystore.SnapshotPage
					var err error
					if request.Kind == "query" && request.Query != nil {
						page, err = snapshots.Create(ctx, snapshotOwner, querystore.SnapshotRequest{Query: *request.Query})
					} else {
						// Source resolution already holds the operation gate below.
						_, page, err = snapshots.RunSaved(ctx, snapshotOwner, request.SavedQueryID, request.SavedQueryRevision, querystore.SnapshotRequest{}, nil)
					}
					if err != nil {
						return nil, err
					}
					id, hash = page.SnapshotID, page.MemberHash
					queryFingerprint = page.QueryFingerprint
				}
				members, err := snapshots.CopyExportMembersBounded(ctx, snapshotOwner, id, hash, bundle.MaxMembers)
				if err != nil {
					return nil, err
				}
				out := make([]bundle.Member, len(members))
				for i, m := range members {
					out[i] = bundle.Member{NodeID: m.NodeID, VersionID: m.ContentVersionID, SHA256: m.BlobHash, Size: m.Size}
				}
				return out, nil
			}
		}
		var source bundle.Source
		err = g.MutateContext(ctx, func() error {
			var err error
			if resolver == nil {
				source, err = d.Store.CreateExportSource(ctx, owner, request, nil)
			} else {
				source, err = d.Store.CreateResolvedExportSource(ctx, owner, request, func(ctx context.Context) ([]bundle.Member, string, error) {
					members, err := resolver(ctx)
					return members, queryFingerprint, err
				})
			}
			return err
		})
		if err != nil {
			if _, ok := errors.AsType[*query.ExpressionError](err); ok {
				return nil, workspaceQueryError(err)
			}
			return nil, exportProblem(err)
		}
		return &sourceOutput{Body: source}, nil
	})
	huma.Register(api, huma.Operation{OperationID: "putExportChunk", Method: http.MethodPut, Path: "/api/v1/exports/sources/{id}/chunks/{index}", Summary: "Upload one idempotent exact-member chunk", MaxBodyBytes: 1 << 20}, func(ctx context.Context, in *struct {
		ID    string `path:"id"`
		Index int    `path:"index"`
		Body  struct {
			Members []bundle.Member `json:"members"`
		}
		RawBody []byte
	}) (*struct{}, error) {
		owner, err := exportOwner(ctx)
		if err != nil {
			return nil, err
		}
		if err = json.Unmarshal(in.RawBody, &in.Body, json.RejectUnknownMembers(true)); err != nil {
			return nil, NewError(400, "validation", "invalid export chunk")
		}
		err = g.MutateContext(ctx, func() error { return d.Store.PutExportChunk(ctx, owner, in.ID, in.Index, in.Body.Members) })
		if err != nil {
			return nil, exportProblem(err)
		}
		return &struct{}{}, nil
	})
	huma.Register(api, huma.Operation{OperationID: "sealExportSource", Method: http.MethodPost, Path: "/api/v1/exports/sources/{id}/seal", Summary: "Verify and seal the complete uploaded membership", MaxBodyBytes: 1024}, func(ctx context.Context, in *struct {
		ID   string `path:"id"`
		Body struct{}
	}) (*sourceOutput, error) {
		owner, err := exportOwner(ctx)
		if err != nil {
			return nil, err
		}
		var source bundle.Source
		err = g.MutateContext(ctx, func() error { var err error; source, err = d.Store.SealExportSource(ctx, owner, in.ID); return err })
		if err != nil {
			return nil, exportProblem(err)
		}
		return &sourceOutput{Body: source}, nil
	})
	type planOutput struct{ Body bundle.Plan }
	huma.Register(api, huma.Operation{OperationID: "createExportPlan", Method: http.MethodPost, Path: "/api/v1/exports/plans", Summary: "Freeze role availability and exact archive paths", MaxBodyBytes: 1 << 20}, func(ctx context.Context, in *struct {
		Body    bundle.PlanRequest
		RawBody []byte
	}) (*planOutput, error) {
		owner, err := exportOwner(ctx)
		if err != nil {
			return nil, err
		}
		if err = json.Unmarshal(in.RawBody, &in.Body, json.RejectUnknownMembers(true)); err != nil {
			return nil, NewError(400, "validation", "invalid export plan")
		}
		var p bundle.Plan
		if in.Body.PhotoRender != nil {
			p, err = processing.PreparePhotoExportPlan(ctx, d.Store, d.Blobs, filepath.Join(d.VaultRoot, processing.ExportArchiveDirectory), owner, in.Body, g.MutateContext)
		} else {
			err = g.MutateContext(ctx, func() error { var e error; p, e = d.Store.CreateExportPlan(ctx, owner, in.Body); return e })
		}

		if err != nil {
			if readErr, ok := errors.AsType[*processing.PhotoSourceReadError](err); ok {
				d.Logger.ErrorContext(ctx, "photo export source read failed", "plan", in.Body.OperationID, "error", err, "cause", readErr.Cause())
			}
			return nil, exportProblem(err)
		}
		return &planOutput{Body: p}, nil
	})
	huma.Register(api, huma.Operation{OperationID: "getExportPlan", Method: http.MethodGet, Path: "/api/v1/exports/plans/{id}", Summary: "Read an immutable export plan header"}, func(ctx context.Context, in *struct {
		ID string `path:"id"`
	}) (*planOutput, error) {
		owner, err := exportOwner(ctx)
		if err != nil {
			return nil, err
		}
		p, err := d.Store.ExportPlan(ctx, owner, in.ID)
		if err != nil {
			return nil, exportProblem(err)
		}
		return &planOutput{Body: p}, nil
	})
	type jobOutput struct{ Body bundle.Job }
	type recipesOutput struct{ Body bundle.EmailPDFRecipes }
	huma.Register(api, huma.Operation{OperationID: "getExportEmailPDFRecipes", Method: http.MethodGet, Path: "/api/v1/exports/sources/{id}/email-pdf-recipes", Summary: "Discover qualified retained body PDF recipes for a sealed source"}, func(ctx context.Context, in *struct {
		ID string `path:"id"`
	}) (*recipesOutput, error) {
		owner, err := exportOwner(ctx)
		if err != nil {
			return nil, err
		}
		choices, err := d.Store.ExportEmailPDFRecipes(ctx, owner, in.ID)
		if err != nil {
			return nil, exportProblem(err)
		}
		return &recipesOutput{Body: choices}, nil
	})
	type publicationsOutput struct{ Body bundle.AttachmentPublications }
	huma.Register(api, huma.Operation{OperationID: "getExportAttachmentPublications", Method: http.MethodGet, Path: "/api/v1/exports/sources/{id}/attachment-publications", Summary: "List attachment sets that need an explicit choice"}, func(ctx context.Context, in *struct {
		ID    string `path:"id"`
		After int    `query:"after" minimum:"0" maximum:"300000"`
	}) (*publicationsOutput, error) {
		owner, err := exportOwner(ctx)
		if err != nil {
			return nil, err
		}
		choices, err := d.Store.ExportAttachmentPublications(ctx, owner, in.ID, in.After)
		if err != nil {
			return nil, exportProblem(err)
		}
		return &publicationsOutput{Body: choices}, nil
	})
	type problemsOutput struct{ Body bundle.OutputProblems }
	huma.Register(api, huma.Operation{OperationID: "getExportOutputProblems", Method: http.MethodGet, Path: "/api/v1/exports/plans/{id}/problems", Summary: "Read one bounded page of frozen unavailable output details"}, func(ctx context.Context, in *struct {
		ID    string `path:"id"`
		After int    `query:"after" minimum:"0" maximum:"2600000"`
	}) (*problemsOutput, error) {
		owner, err := exportOwner(ctx)
		if err != nil {
			return nil, err
		}
		problems, err := d.Store.ExportOutputProblems(ctx, owner, in.ID, in.After)
		if err != nil {
			return nil, exportProblem(err)
		}
		return &problemsOutput{Body: problems}, nil
	})
	type previewOutput struct{ Body bundle.PlanPreview }
	huma.Register(api, huma.Operation{OperationID: "getExportPlanPreview", Method: http.MethodGet, Path: "/api/v1/exports/plans/{id}/preview", Summary: "Summarize frozen export role availability"}, func(ctx context.Context, in *struct {
		ID string `path:"id"`
	}) (*previewOutput, error) {
		owner, err := exportOwner(ctx)
		if err != nil {
			return nil, err
		}
		p, err := d.Store.ExportPlanPreview(ctx, owner, in.ID)
		if err != nil {
			return nil, exportProblem(err)
		}
		return &previewOutput{Body: p}, nil
	})
	huma.Register(api, huma.Operation{OperationID: "createExportJob", Method: http.MethodPost, Path: "/api/v1/exports/jobs", Summary: "Admit a durable verified export job", MaxBodyBytes: 4096}, func(ctx context.Context, in *struct {
		Body    bundle.JobRequest
		RawBody []byte
	}) (*jobOutput, error) {
		if d.Exports == nil {
			return nil, NewError(503, "export_unavailable", "export worker unavailable")
		}
		owner, err := exportOwner(ctx)
		if err != nil {
			return nil, err
		}
		if err = json.Unmarshal(in.RawBody, &in.Body, json.RejectUnknownMembers(true)); err != nil {
			return nil, NewError(400, "validation", "invalid export job")
		}
		var job bundle.Job
		queue := func() error {
			return g.MutateContext(ctx, func() error { var err error; job, err = d.Store.QueueExportJob(ctx, owner, in.Body); return err })
		}
		admit := func() error {
			if !browserSessionRequest(ctx) {
				return queue()
			}
			active, err := sessions.withActiveOwner(owner, queue)
			if !active && err == nil {
				return bundle.ErrExpired
			}
			return err
		}
		err = admit()
		// Release takes the worker lock before the gate, outside the session lock.
		if errors.Is(err, productionstore.ErrExportJobsFull) {
			released, e := d.Exports.ReleaseBrowserExports(ctx, "", 1)
			if e != nil {
				return nil, exportProblem(e)
			}
			if released > 0 {
				err = admit()
			}
		}
		if err != nil {
			return nil, exportProblem(err)
		}
		return &jobOutput{Body: job}, nil
	})
	type jobsOutput struct{ Body ExportJobList }
	huma.Register(api, huma.Operation{OperationID: "listExportJobs", Method: http.MethodGet, Path: "/api/v1/exports/jobs", Summary: "List the caller's retained export jobs"}, func(ctx context.Context, _ *struct{}) (*jobsOutput, error) {
		owner, err := exportOwner(ctx)
		if err != nil {
			return nil, err
		}
		jobs, err := d.Store.ExportJobs(ctx, owner)
		if err != nil {
			return nil, exportProblem(err)
		}
		return &jobsOutput{Body: ExportJobList{Items: jobs}}, nil
	})
	huma.Register(api, huma.Operation{OperationID: "getExportJob", Method: http.MethodGet, Path: "/api/v1/exports/jobs/{id}", Summary: "Read current durable export progress and receipt"}, func(ctx context.Context, in *struct {
		ID string `path:"id"`
	}) (*jobOutput, error) {
		owner, err := exportOwner(ctx)
		if err != nil {
			return nil, err
		}
		j, err := d.Store.ExportJob(ctx, owner, in.ID)
		if err != nil {
			return nil, exportProblem(err)
		}
		return &jobOutput{Body: j}, nil
	})
	huma.Register(api, huma.Operation{
		OperationID: "releaseExportJob", Method: http.MethodDelete, Path: "/api/v1/exports/jobs/{id}",
		Summary: "Release a finished export and its retained archive", DefaultStatus: http.StatusNoContent,
	}, func(ctx context.Context, in *struct {
		ID string `path:"id"`
	}) (*struct{}, error) {
		owner, err := exportOwner(ctx)
		if err != nil {
			return nil, err
		}
		if d.Exports == nil {
			return nil, NewError(503, "export_unavailable", "export worker unavailable")
		}
		if err := d.Exports.Release(ctx, owner, in.ID); err != nil {
			return nil, exportProblem(err)
		}
		return &struct{}{}, nil
	})
	huma.Register(api, huma.Operation{OperationID: "cancelExportJob", Method: http.MethodPost, Path: "/api/v1/exports/jobs/{id}/cancel", Summary: "Cancel and fence a running export", MaxBodyBytes: 1024}, func(ctx context.Context, in *struct {
		ID   string `path:"id"`
		Body struct{}
	}) (*struct{}, error) {
		owner, err := exportOwner(ctx)
		if err != nil {
			return nil, err
		}
		if err = g.MutateContext(ctx, func() error { return d.Store.CancelExportJob(ctx, owner, in.ID) }); err != nil {
			return nil, exportProblem(err)
		}
		return &struct{}{}, nil
	})
	type ticketOutput struct {
		Body struct {
			URL     string         `json:"url"`
			Receipt bundle.Receipt `json:"receipt"`
		}
	}
	huma.Register(api, huma.Operation{OperationID: "downloadExportArchive", Method: http.MethodPost, Path: "/api/v1/exports/jobs/{id}/download", Summary: "Issue a one-use ticket for a reverified archive", MaxBodyBytes: 1024}, func(ctx context.Context, in *struct {
		ID      string `path:"id"`
		Body    bundle.DownloadRequest
		RawBody []byte
	}) (*ticketOutput, error) {
		if d.Exports == nil {
			return nil, NewError(503, "export_unavailable", "export worker unavailable")
		}
		owner, err := exportOwner(ctx)
		if err != nil {
			return nil, err
		}
		if err = json.Unmarshal(in.RawBody, &in.Body, json.RejectUnknownMembers(true)); err != nil {
			return nil, NewError(400, "validation", "invalid export download fields")
		}
		name, err := bundle.DownloadBasename(in.Body.Basename)
		if err != nil {
			return nil, NewError(400, "validation", err.Error())
		}
		file, receipt, release, err := d.Exports.Lease(ctx, owner, in.ID)
		if err != nil {
			return nil, exportProblem(err)
		}
		ticket := webDownloadTicket{name: name, mediaType: "application/zip", blobHash: receipt.SHA256, size: receipt.Size, owner: owner, archiveFile: file, releaseArchive: release, planFingerprint: receipt.PlanFingerprint}
		var token string
		if browserSessionRequest(ctx) {
			active, e := sessions.withActiveOwner(owner, func() error { var e error; token, e = downloads.issue(ticket); return e })
			err = e
			if !active && err == nil {
				err = bundle.ErrExpired
			}
		} else {
			token, err = downloads.issue(ticket)
		}
		if err != nil {
			release()
			return nil, exportProblem(err)
		}
		out := &ticketOutput{}
		out.Body.URL = webDownloadFilePath + "?ticket=" + token
		out.Body.Receipt = receipt
		return out, nil
	})
	registry := api.OpenAPI().Components.Schemas
	api.OpenAPI().AddOperation(&huma.Operation{
		OperationID: "getExportJobEvents", Method: http.MethodGet, Path: "/api/v1/exports/jobs/{id}/events",
		Summary: "Stream current export progress for up to 30 seconds",
		Parameters: []*huma.Param{
			{Name: "id", In: openAPIPathLocation, Required: true, Schema: &huma.Schema{Type: openAPIStringType}},
			{Name: "after", In: openAPIQueryLocation, Description: "Last observed sequence; deliveries report current state, not replayed events", Schema: &huma.Schema{Type: "integer", Format: "int64", Minimum: new(float64(0))}},
		},
		Responses: map[string]*huma.Response{
			"200": {Description: "Newline-delimited current-state progress", Content: map[string]*huma.MediaType{
				"application/x-ndjson": {Schema: huma.SchemaFromType(registry, reflect.TypeFor[ExportProgressEvent]())},
			}},
			"default": {Description: "Export request failed", Content: map[string]*huma.MediaType{
				"application/problem+json": {Schema: huma.SchemaFromType(registry, reflect.TypeFor[Error]())},
			}},
		},
	})
	mux.HandleFunc("GET /api/v1/exports/jobs/{id}/events", func(w http.ResponseWriter, r *http.Request) {
		owner, err := exportOwner(r.Context())
		if err != nil {
			writeError(w, NewError(401, "unauthorized", "authenticated export owner required"))
			return
		}
		id := r.PathValue("id")
		job, err := d.Store.ExportJob(r.Context(), owner, id)
		if err != nil {
			writeError(w, exportProblem(err))
			return
		}
		after := int64(0)
		if value := r.URL.Query().Get("after"); value != "" {
			after, err = strconv.ParseInt(value, 10, 64)
			if err != nil || after < 0 {
				writeError(w, NewError(400, "validation", "invalid progress sequence"))
				return
			}
		}
		w.Header().Set("Content-Type", "application/x-ndjson")
		w.Header().Set("Cache-Control", "no-store")
		flusher, _ := w.(http.Flusher)
		report := func(j bundle.Job) error {
			err := json.MarshalWrite(w, ExportProgressEvent{Delivery: "current_state", RequestedAfter: after, Job: j})
			if err == nil {
				_, err = w.Write([]byte{'\n'})
			}
			if flusher != nil {
				flusher.Flush()
			}
			return err
		}
		if report(job) != nil {
			return
		}
		timer := time.NewTimer(30 * time.Second)
		defer timer.Stop()
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for job.State == "queued" || job.State == "running" {
			select {
			case <-r.Context().Done():
				return
			case <-timer.C:
				return
			case <-ticker.C:
				next, err := d.Store.ExportJob(r.Context(), owner, id)
				if err != nil {
					return
				}
				if next.Sequence != job.Sequence {
					if report(next) != nil {
						return
					}
					job = next
				}
			}
		}
	})
}

func exportBrowserRouteAllowed(r *http.Request) bool {
	path := strings.TrimPrefix(r.URL.Path, "/api/v1/exports/")
	parts := strings.Split(path, "/")
	if len(parts) == 1 {
		return r.URL.RawQuery == "" && r.Method == http.MethodPost && (parts[0] == "sources" || parts[0] == "plans" || parts[0] == "jobs")
	}
	if len(parts) < 2 || !validPageJobPathID(parts[1]) {
		return false
	}
	if len(parts) == 2 {
		return r.URL.RawQuery == "" &&
			(r.Method == http.MethodGet && (parts[0] == "plans" || parts[0] == "jobs") ||
				r.Method == http.MethodDelete && parts[0] == "jobs")
	}
	if len(parts) == 3 {
		if parts[0] == "sources" && parts[2] == "email-pdf-recipes" {
			return r.Method == http.MethodGet && r.URL.RawQuery == ""
		}
		if parts[0] == "plans" && parts[2] == "problems" || parts[0] == "sources" && parts[2] == "attachment-publications" {
			q := r.URL.Query()
			return r.Method == http.MethodGet && (r.URL.RawQuery == "" || len(q) == 1 && len(q["after"]) == 1)
		}
		if parts[0] == "plans" && parts[2] == "preview" {
			return r.Method == http.MethodGet && r.URL.RawQuery == ""
		}
		if parts[0] == "sources" && parts[2] == "seal" {
			return r.Method == http.MethodPost && r.URL.RawQuery == ""
		}
		if parts[0] == "jobs" {
			if parts[2] == "events" {
				q := r.URL.Query()
				return r.Method == http.MethodGet && (r.URL.RawQuery == "" || len(q) == 1 && len(q["after"]) == 1)
			}
			return r.Method == http.MethodPost && r.URL.RawQuery == "" && (parts[2] == "cancel" || parts[2] == "download")
		}
	}
	if len(parts) == 4 && parts[0] == "sources" && parts[2] == "chunks" {
		index, err := strconv.Atoi(parts[3])
		return err == nil && index >= 0 && index < 100 && r.Method == http.MethodPut && r.URL.RawQuery == ""
	}
	return false
}
