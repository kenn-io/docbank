package api

import (
	"context"
	"encoding/json/v2"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/jobs"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/telemetry"
)

func observableJob(snapshot jobs.Snapshot) Job {
	job := Job{
		Name: snapshot.Name, Lane: snapshot.Name, Status: string(snapshot.Status),
		Busy: snapshot.Busy, Checking: snapshot.Checking,
		StartedAt: snapshot.StartedAt.Format(time.RFC3339Nano), Error: snapshot.Error,
	}
	if strings.HasPrefix(snapshot.Name, "process:browser:") {
		job.Lane = "process:renditions"
	}
	if snapshot.FinishedAt != nil {
		job.FinishedAt = snapshot.FinishedAt.Format(time.RFC3339Nano)
	}
	return job
}

func registerJobRoutes(api huma.API, d Deps) {
	applyControl := func(
		job *Job, controls map[string]processingstore.LaneControl, lane string, active bool,
	) {
		if !active {
			return
		}
		control, found := controls[lane]
		if !found {
			return
		}
		job.Controllable = true
		job.CanSetConcurrency = processingstore.LaneConcurrencyAdjustable(lane)
		job.Paused, job.Concurrency = control.Paused, control.Concurrency
		job.ControlRevision = control.Revision
	}
	type controlOutput struct {
		ETag string `header:"ETag"`
		Body LaneControl
	}
	controlResult := func(control processingstore.LaneControl) *controlOutput {
		return &controlOutput{ETag: revisionETag(control.Revision), Body: LaneControl{
			Lane: control.Lane, Paused: control.Paused, Concurrency: control.Concurrency,
			Revision:          control.Revision,
			CanSetConcurrency: processingstore.LaneConcurrencyAdjustable(control.Lane),
		}}
	}
	type output struct {
		Body JobList
	}
	huma.Register(api, huma.Operation{
		OperationID: "listJobs", Method: http.MethodGet, Path: "/api/v1/jobs",
		Summary: "List daemon background jobs and their current status",
	}, func(ctx context.Context, _ *struct{}) (*output, error) {
		out := &output{Body: JobList{Items: []Job{}, Lanes: []LaneControl{}}}
		redactErrors := browserSessionRequest(ctx)
		operationNames := make(map[string]struct{})
		var controls map[string]processingstore.LaneControl
		if d.Store != nil {
			var err error
			controls, err = d.Store.LaneControls(ctx)
			if err != nil {
				out.Body.LaneControlsError = err.Error()
				if redactErrors {
					out.Body.LaneControlsError = "lane controls are unavailable; inspect with the Docbank CLI for details"
				}
			}
			for _, control := range controls {
				out.Body.Lanes = append(out.Body.Lanes, controlResult(control).Body)
			}
			slices.SortFunc(out.Body.Lanes, func(a, b LaneControl) int { return strings.Compare(a.Lane, b.Lane) })
			operations, err := d.Store.StorageOperations(ctx, 1000)
			if err != nil {
				return nil, FromStoreError(err)
			}
			for _, operation := range operations {
				name := "storage:" + operation.ID
				operationNames[name] = struct{}{}
				errorDetail := operation.Error
				if redactErrors && errorDetail != "" {
					errorDetail = "storage operation failed; inspect with the Docbank CLI for details"
				}
				job := Job{
					Busy: operation.State == photostore.StorageOperationRunning,
					Lane: processingstore.StorageOperationLane(operation.Kind),
					Name: name, Status: string(operation.State),
					StartedAt:  operation.CreatedAt.Format(time.RFC3339Nano),
					FinishedAt: storageOperationAPI(operation).FinishedAt,
					Error:      errorDetail, OperationID: operation.ID, Kind: operation.Kind,
					CompletedObjects: operation.CompletedObjects,
					TotalObjects:     operation.TotalObjects,
					CancelRequested:  operation.CancelRequested,
				}
				var progress struct {
					HashedBytes int64            `json:"hashed_bytes"`
					TotalBytes  int64            `json:"total_bytes"`
					Results     map[string]int64 `json:"checkout_results"`
				}
				if strings.HasPrefix(operation.Kind, "photo_checkout_") {
					if err := json.Unmarshal([]byte(operation.ReceiptJSON), &progress); err == nil {
						job.ProcessedBytes, job.TotalBytes = progress.HashedBytes, progress.TotalBytes
						if operation.State != photostore.StorageOperationQueued && operation.State != photostore.StorageOperationRunning {
							job.CheckoutResults = progress.Results
						}
					}
				}
				job.CanCancel = operation.State == photostore.StorageOperationQueued ||
					operation.State == photostore.StorageOperationRunning
				applyControl(&job, controls, job.Lane, job.CanCancel)
				out.Body.Items = append(out.Body.Items, job)
			}
		}
		if d.Jobs != nil {
			for _, snapshot := range d.Jobs.Snapshot() {
				if snapshot.Name == telemetry.HeartbeatJobName {
					continue
				}
				if _, durable := operationNames[snapshot.Name]; durable {
					continue
				}
				if id, storage := strings.CutPrefix(snapshot.Name, "storage:"); storage && validPageJobPathID(id) && snapshot.Status != jobs.StatusRunning {
					continue
				}
				job := observableJob(snapshot)
				for _, watch := range d.Cfg.Watches {
					if snapshot.Name == "watch:"+watch.Name {
						job.Processing = watchProcessingStatus(ctx, d, watch.Profile)
						job.ProcessingRoutes = watchProcessingRoutes(ctx, d, watch.Profiles)
						job.Tags = slices.Clone(watch.Tags)
						job.TagError = watchTagError(ctx, d, watch.Tags)
						break
					}
				}
				applyControl(&job, controls, snapshot.Name, snapshot.Status == jobs.StatusRunning)
				if redactErrors && job.Error != "" {
					job.Error = snapshot.ErrorSummary
					if job.Error == "" {
						job.Error = "background job failed; inspect with the Docbank CLI for details"
					}
				}
				out.Body.Items = append(out.Body.Items, job)
			}
		}
		slices.SortFunc(out.Body.Items, func(a, b Job) int {
			return strings.Compare(a.Name, b.Name)
		})
		return out, nil
	})

	controlError := func(ctx context.Context, err error) error {
		if errors.Is(err, processingstore.ErrLaneControl) {
			return NewError(http.StatusBadRequest, "validation",
				"lane is read-only or concurrency is unsupported")
		}
		if browserSessionRequest(ctx) && !errors.Is(err, corestore.ErrStaleRevision) {
			return NewError(http.StatusInternalServerError, "internal", "lane control failed; inspect with the Docbank CLI for details")
		}
		if errors.Is(err, processingstore.ErrLaneControlsFile) {
			// Browser sessions return above, so only daemon callers see the file path.
			return NewError(http.StatusInternalServerError, "lane_controls_unreadable",
				err.Error()+"; repair or remove lane-controls.json")
		}
		return FromStoreError(err)
	}
	huma.Register(api, huma.Operation{
		OperationID: "getLaneControl", Method: http.MethodGet,
		Path: "/api/v1/jobs/lanes/{lane}", Summary: "Read durable lane controls",
	}, func(ctx context.Context, in *struct {
		Lane string `path:"lane"`
	}) (*controlOutput, error) {
		control, err := d.Store.LaneControl(ctx, in.Lane)
		if err != nil {
			return nil, controlError(ctx, err)
		}
		return controlResult(control), nil
	})
	huma.Register(api, huma.Operation{
		OperationID: "setLaneControl", Method: http.MethodPut,
		Path:    "/api/v1/jobs/lanes/{lane}",
		Summary: "Pause, resume, or set photo preview concurrency",
	}, func(ctx context.Context, in *struct {
		Lane    string `path:"lane"`
		IfMatch string `header:"If-Match"`
		Body    SetLaneControlRequest
	}) (*controlOutput, error) {
		revision, err := parseIfMatch(in.IfMatch)
		if err != nil {
			return nil, err
		}
		control, err := d.Store.SetLaneControl(ctx, processingstore.LaneControl{
			Lane: in.Lane, Paused: in.Body.Paused, Concurrency: in.Body.Concurrency,
		}, revision)
		if err != nil {
			return nil, controlError(ctx, err)
		}
		return controlResult(control), nil
	})

	type operationOutput struct{ Body StorageOperation }
	huma.Register(api, huma.Operation{
		OperationID: "getStorageOperation", Method: http.MethodGet,
		Path:    "/api/v1/jobs/{operation_id}",
		Summary: "Inspect one durable storage operation and its latest receipt",
	}, func(ctx context.Context, in *struct {
		OperationID string `path:"operation_id"`
	}) (*operationOutput, error) {
		operation, err := d.Store.StorageOperation(ctx, in.OperationID)
		if err != nil {
			return nil, FromStoreError(err)
		}
		return &operationOutput{Body: storageOperationAPI(operation)}, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "cancelStorageOperation", Method: http.MethodPost,
		Path:    "/api/v1/jobs/{operation_id}/cancel",
		Summary: "Request cancellation at the next durable object boundary",
	}, func(ctx context.Context, in *struct {
		OperationID string `path:"operation_id"`
	}) (*operationOutput, error) {
		if err := d.Store.RequestStorageOperationCancel(ctx, in.OperationID); err != nil {
			if errors.Is(err, corestore.ErrNotFound) {
				return nil, FromStoreError(err)
			}
			if errors.Is(err, corestore.ErrStorageOperationTerminal) {
				return nil, NewError(
					http.StatusConflict, "storage_operation_terminal", err.Error(),
				)
			}
			return nil, FromStoreError(err)
		}
		operation, err := d.Store.StorageOperation(ctx, in.OperationID)
		if err != nil {
			return nil, FromStoreError(err)
		}
		result := storageOperationAPI(operation)
		if browserSessionRequest(ctx) {
			// Receipts and raw errors can name daemon-host paths.
			result.Receipt = nil
			if result.Error != "" {
				result.Error = "storage operation failed; inspect with the Docbank CLI for details"
			}
		}
		return &operationOutput{Body: result}, nil
	})
}
