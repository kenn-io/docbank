package api

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"uuid"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/kit/embedlocal"

	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/jobs"
	"go.kenn.io/docbank/internal/processing"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/retrieval"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/vectorindex"
)

func registerProcessingRoutes(api huma.API, d Deps) {
	registerLocalTextRoutes(api, d)
	registerFaceSetupRoutes(api, d)
	registerImageReaderRoutes(api, d)
	registerTextCitationRoute(api, d)
	registerRedactionPreparationRoute(api, d)
	registerTextNavigationRoutes(api, d)
	registerEvidenceWindowRoute(api, d)
	registerResolveRenditionsRoute(api, d)
	type sourceFenceInput struct {
		Body DocumentSourceFenceResolveRequest
	}
	type sourceFenceOutput struct{ Body DocumentSourceFenceResolution }
	huma.Register(api, huma.Operation{
		OperationID: "resolveDocumentSourceFence", Method: http.MethodPost,
		Path:    "/api/v1/processing/source-fences/resolve",
		Summary: "Resolve exact current live document search authority",
	}, func(ctx context.Context, input *sourceFenceInput) (*sourceFenceOutput, error) {
		result, err := resolveDocumentSourceFence(ctx, d.Processing, input.Body)
		if err != nil {
			return nil, err
		}
		return &sourceFenceOutput{Body: result}, nil
	})

	type profilesOutput struct{ Body []ProcessingProfileSummary }
	huma.Register(api, huma.Operation{
		OperationID: "listDocumentProcessingProfiles", Method: http.MethodGet,
		Path: "/api/v1/processing/profiles", Summary: "List document-processing profiles",
	}, func(_ context.Context, in *struct {
		IncludeConfigured bool `query:"include_configured" doc:"Include configured profiles without an executable runtime"`
	}) (*profilesOutput, error) {
		if d.Processing == nil {
			return nil, processingUnavailable()
		}
		result := processingProfileSummaries(d.Processing)
		if in.IncludeConfigured {
			seen := make(map[string]bool, len(result))
			for _, profile := range result {
				seen[profile.Name] = true
			}
			for name := range d.Cfg.ProcessingProfiles {
				if seen[name] {
					continue
				}
				fingerprint, err := configuredProfileFingerprint(d.Cfg, name)
				if err != nil {
					return nil, err
				}
				result = append(result, ProcessingProfileSummary{Name: name, Fingerprint: fingerprint})
			}
			sort.Slice(result, func(i, j int) bool { return result[i].Name < result[j].Name })
		}
		return &profilesOutput{Body: result}, nil
	})

	type planInput struct{ Body ProcessingPlanRequest }
	type planOutput struct{ Body ProcessingPlan }
	huma.Register(api, huma.Operation{
		OperationID: "planDocumentProcessing", Method: http.MethodPost,
		Path: processingPlansPath, Summary: "Preview provider disclosure for one document version",
	}, func(ctx context.Context, input *planInput) (*planOutput, error) {
		if d.Processing == nil {
			return nil, processingUnavailable()
		}
		selector := processing.Selector{
			NodeID: input.Body.Selector.NodeID, ContentVersionID: input.Body.Selector.ContentVersionID,
			Profile: input.Body.Selector.Profile,
		}
		// timeoutMiddleware leaves this route's deadline to the handler. Inspecting
		// large streaming audio reads every source byte, so only the caller bounds it.
		bounded, cancel := context.WithTimeout(ctx, requestTimeout)
		defer cancel()
		planCtx := bounded
		if d.Processing.PlanStreamsLargeSource(bounded, selector) {
			if err := clearRequestReadDeadline(ctx); err != nil {
				return nil, fromProcessingError(err)
			}
			planCtx = ctx
		}
		plan, err := d.Processing.Plan(planCtx, selector)
		if err != nil {
			logPDFPasswordsFailure(ctx, d, err)
			return nil, fromProcessingError(err)
		}
		return &planOutput{Body: fromProcessingPlan(plan)}, nil
	})

	type startInput struct{ Body StartProcessingRequest }
	processingEventSchema := api.OpenAPI().Components.Schemas.Schema(
		reflect.TypeFor[ProcessingJobEvent](), true, "ProcessingJobEvent")
	huma.Register(api, huma.Operation{
		OperationID: "startDocumentProcessing", Method: http.MethodPost,
		Path: "/api/v1/processing/jobs", Summary: "Start the exact reviewed document-processing plan",
		Description: "Returns exactly one job event followed by one terminal status or status-read error event as newline-delimited JSON.",
		Responses: map[string]*huma.Response{"200": {Description: "Durable job identity and terminal status",
			Content: map[string]*huma.MediaType{"application/x-ndjson": {Schema: processingEventSchema}}}},
	}, func(ctx context.Context, input *startInput) (*huma.StreamResponse, error) {
		if d.Processing == nil {
			return nil, processingUnavailable()
		}
		request := processing.StartRequest{
			Selector: processing.Selector{NodeID: input.Body.Selector.NodeID,
				ContentVersionID: input.Body.Selector.ContentVersionID, Profile: input.Body.Selector.Profile},
			PlanFingerprint: input.Body.PlanFingerprint, Consent: input.Body.Consent, PDFPassword: input.Body.PDFPassword,
			AllowOfficeExternalReferences: input.Body.AllowOfficeExternalReferences,
			RetryUnknownOutcome:           input.Body.RetryUnknownOutcome,
		}
		started, done := make(chan processing.Job, 1), make(chan processingStartResult, 1)
		if err := startProcessingRun(ctx, d, request, started, done); err != nil {
			return nil, processingUnavailable()
		}
		var first processing.Job
		var completed *processingStartResult
		select {
		case first = <-started:
		case result := <-done:
			select {
			case first = <-started:
				completed = &result
			default:
				if result.err != nil {
					return nil, fromProcessingError(result.err)
				}
				first, completed = result.job, &result
			}
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return &huma.StreamResponse{Body: func(hctx huma.Context) {
			hctx.SetHeader("Content-Type", "application/x-ndjson")
			hctx.SetHeader("Cache-Control", "no-store")
			stream := newEventStreamWriter[ProcessingJobEvent](hctx.BodyWriter(), func() {})
			wireJob := fromProcessingJob(first)
			stream.send(ProcessingJobEvent{Sequence: 1, Type: "job", Job: &wireJob})
			var result processingStartResult
			if completed != nil {
				result = *completed
			} else {
				select {
				case result = <-done:
				case <-hctx.Context().Done():
					return
				}
			}
			status, statusErr := d.Processing.Status(hctx.Context(), first.ID)
			if result.job.ID == "" {
				result.job = first
			}
			stream.send(processingTerminalEvent(result.job, result.err, status, statusErr))
		}}, nil
	})

	type grantConsentInput struct{ Body ProcessingConsentGrantRequest }
	type grantConsentOutput struct{ Body ProcessingConsentGrant }
	huma.Register(api, huma.Operation{
		OperationID: "grantDocumentProcessingConsent", Method: http.MethodPost,
		Path: "/api/v1/processing/consent/grants", Summary: "Grant consent for one exact reviewed processing plan",
	}, func(ctx context.Context, input *grantConsentInput) (*grantConsentOutput, error) {
		if d.Processing == nil {
			return nil, processingUnavailable()
		}
		var expiresAt *time.Time
		if input.Body.ExpiresAt != "" {
			parsed, err := time.Parse(time.RFC3339Nano, input.Body.ExpiresAt)
			if err != nil {
				return nil, NewError(http.StatusUnprocessableEntity, "validation", "processing consent expiry is invalid")
			}
			expiresAt = &parsed
		}
		grant, err := d.Processing.GrantConsent(ctx, processing.ConsentGrantRequest{
			Selector: processing.Selector{NodeID: input.Body.Selector.NodeID,
				ContentVersionID: input.Body.Selector.ContentVersionID, Profile: input.Body.Selector.Profile},
			PlanFingerprint: input.Body.PlanFingerprint, ExpiresAt: expiresAt, WatchEmbeddings: input.Body.WatchEmbeddings})
		if err != nil {
			return nil, fromProcessingError(err)
		}
		result := ProcessingConsentGrant{PlanFingerprint: grant.PlanFingerprint,
			ProfileFingerprint: grant.ProfileFingerprint, WatchEmbeddings: grant.WatchEmbeddings}
		if grant.ExpiresAt != nil {
			result.ExpiresAt = grant.ExpiresAt.UTC().Format(time.RFC3339Nano)
		}
		return &grantConsentOutput{Body: result}, nil
	})

	type revokeConsentOutput struct{ Body ProcessingConsentRevocation }
	huma.Register(api, huma.Operation{
		OperationID: "revokeDocumentProcessingConsent", Method: http.MethodPost,
		Path: "/api/v1/processing/consent/revocations", Summary: "Revoke current operator processing consent",
	}, func(ctx context.Context, _ *struct{}) (*revokeConsentOutput, error) {
		if d.Processing == nil {
			return nil, processingUnavailable()
		}
		revocation, err := d.Processing.RevokeConsent(ctx)
		if err != nil {
			return nil, fromProcessingError(err)
		}
		return &revokeConsentOutput{Body: ProcessingConsentRevocation{
			RevokedAt: revocation.RevokedAt.UTC().Format(time.RFC3339Nano)}}, nil
	})

	type purgePlanInput struct{ Body DerivativePurgePlanRequest }
	type purgePlanOutput struct{ Body DerivativePurgePlan }
	huma.Register(api, huma.Operation{
		OperationID: "planDerivativePurge", Method: http.MethodPost,
		Path: "/api/v1/derivatives/purge-plans", Summary: "Preview one exact live derivative purge",
	}, func(ctx context.Context, input *purgePlanInput) (*purgePlanOutput, error) {
		if d.Processing == nil {
			return nil, processingUnavailable()
		}
		plan, err := d.Processing.PlanDerivativePurge(ctx, processing.DerivativePurgeRequest{
			ContentVersionIDs: input.Body.ContentVersionIDs, AttachmentIDs: input.Body.AttachmentIDs,
			BuildIDs: input.Body.BuildIDs, All: input.Body.All})
		if err != nil {
			return nil, fromProcessingError(err)
		}
		return &purgePlanOutput{Body: DerivativePurgePlan{Fingerprint: plan.Fingerprint,
			VaultUID: plan.VaultUID, ContentVersionIDs: plan.Request.ContentVersionIDs,
			AttachmentIDs: plan.Request.AttachmentIDs, BuildIDs: plan.Request.BuildIDs,
			All: plan.Request.All, ImmutableBackupCopiesUntouched: plan.ImmutableBackupCopiesUntouched}}, nil
	})

	type purgeJobInput struct{ Body DerivativePurgeJobRequest }
	purgeEventSchema := api.OpenAPI().Components.Schemas.Schema(
		reflect.TypeFor[DerivativePurgeEvent](), true, "DerivativePurgeEvent")
	huma.Register(api, huma.Operation{
		OperationID: "runDerivativePurge", Method: http.MethodPost,
		Path: "/api/v1/derivatives/purge-jobs", Summary: "Run one exact reviewed live derivative purge",
		Description: "Returns exactly one terminal receipt as newline-delimited JSON after the catalog purge commits. Partial or deferred cleanup includes an error alongside the receipt.",
		Responses: map[string]*huma.Response{"200": {Description: "Terminal bounded purge receipt",
			Content: map[string]*huma.MediaType{"application/x-ndjson": {Schema: purgeEventSchema}}}},
	}, func(ctx context.Context, input *purgeJobInput) (*huma.StreamResponse, error) {
		if d.Processing == nil {
			return nil, processingUnavailable()
		}
		receipt, err := d.Processing.RunDerivativePurge(ctx, processing.DerivativePurgeJobRequest{
			ContentVersionIDs: input.Body.ContentVersionIDs, AttachmentIDs: input.Body.AttachmentIDs,
			BuildIDs: input.Body.BuildIDs, All: input.Body.All,
			PlanFingerprint: input.Body.PlanFingerprint})
		if err != nil && receipt.ID == "" {
			if errors.Is(err, processing.ErrPurgePlanChanged) || errors.Is(err, processing.ErrInvalidPurgeRequest) {
				return nil, fromProcessingError(err)
			}
			return nil, FromMaintenanceError(err)
		}
		var problem *Error
		if err != nil {
			errors.As(FromMaintenanceError(err), &problem)
		}
		wireReceipt := DerivativePurgeReceipt{ID: receipt.ID, Outcome: receipt.Outcome,
			PlanFingerprint: receipt.PlanFingerprint, RemovedHeads: receipt.RemovedHeads,
			RemovedAttachments: receipt.RemovedAttachments, RemovedBuilds: receipt.RemovedBuilds,
			RemovedArtifacts: receipt.RemovedArtifacts, RemovedLexicalSegments: receipt.RemovedLexicalSegments,
			RemovedEmbeddingHeads: receipt.RemovedEmbeddingHeads, RemovedEmbeddingSets: receipt.RemovedEmbeddingSets,
			PhysicalDerivativeBlobsReclaimed: receipt.PhysicalDerivativeBlobsReclaimed,
			ReclaimedFiles:                   receipt.ReclaimedFiles,
			ImmutableBackupCopiesUntouched:   receipt.ImmutableBackupCopiesUntouched}
		return &huma.StreamResponse{Body: func(hctx huma.Context) {
			hctx.SetHeader("Content-Type", "application/x-ndjson")
			hctx.SetHeader("Cache-Control", "no-store")
			stream := newEventStreamWriter[DerivativePurgeEvent](hctx.BodyWriter(), func() {})
			stream.send(DerivativePurgeEvent{Sequence: 1, Type: "result", Receipt: &wireReceipt, Error: problem, Terminal: true})
		}}, nil
	})

	type statusOutput struct{ Body ProcessingStatus }
	huma.Register(api, huma.Operation{
		OperationID: "getDocumentProcessingJob", Method: http.MethodGet,
		Path: "/api/v1/processing/jobs/{id}", Summary: "Read aggregate document-processing status",
	}, func(ctx context.Context, input *struct {
		ID string `path:"id" pattern:"^[0-9a-f]{64}$"`
	}) (*statusOutput, error) {
		if d.Processing == nil {
			return nil, processingUnavailable()
		}
		status, err := d.Processing.Status(ctx, input.ID)
		if err != nil {
			return nil, fromProcessingError(err)
		}
		return &statusOutput{Body: fromProcessingStatus(status)}, nil
	})

	type renditionWindowInput struct{ Body RenditionWindowRequest }
	type renditionWindowOutput struct{ Body RenditionTextWindow }
	huma.Register(api, huma.Operation{
		OperationID: "readDocumentRenditionWindow", Method: http.MethodPost,
		Path: "/api/v1/renditions/windows", Summary: "Read one bounded Unicode rendition window",
	}, func(ctx context.Context, input *renditionWindowInput) (*renditionWindowOutput, error) {
		if d.Processing == nil {
			return nil, processingUnavailable()
		}
		window, err := d.Processing.RenditionTextWindow(ctx, processing.RenditionWindowRequest{
			VaultUID: input.Body.VaultID, NodeID: input.Body.NodeID,
			ContentVersionID: input.Body.ContentVersionID, AttachmentID: input.Body.AttachmentID,
			Offset: input.Body.Offset, MaxChars: input.Body.MaxChars,
		})
		if err != nil {
			return nil, fromProcessingError(err)
		}
		return &renditionWindowOutput{Body: RenditionTextWindow{
			VaultID: window.VaultUID, NodeID: window.NodeID, ContentVersionID: window.ContentVersionID,
			AttachmentID: window.AttachmentID, BuildID: window.BuildID,
			ProfileFingerprint: window.ProfileFingerprint, Text: window.Text,
			MediaType: window.MediaType, Checksum: window.Checksum,
			RequestedOffset: window.RequestedOffset, ActualStart: window.ActualStart,
			ActualEnd: window.ActualEnd, NextOffset: window.NextOffset,
			EOF: window.EOF, ResponseBytes: window.ResponseBytes,
		}}, nil
	})

	renditionHeaders := map[string]*huma.Param{}
	for _, name := range []string{RenditionAttachmentHeader, RenditionBuildHeader, RenditionArtifactHeader,
		RenditionProfileHeader, RenditionCompletenessHeader, RenditionWarningsHeader,
		ContentVersionHeader, BlobHashHeader, BlobSizeHeader, "Accept-Ranges", "Content-Range", "Trailer", "Content-Digest"} {
		renditionHeaders[name] = &huma.Param{Schema: &huma.Schema{Type: "string"}}
	}
	renditionResponse := &huma.Response{Description: "Sanitized Markdown bytes with immutable identity headers", Headers: renditionHeaders,
		Content: map[string]*huma.MediaType{"text/markdown": {Schema: &huma.Schema{Type: "string", Format: openAPIBinaryFormat}}}}
	huma.Register(api, huma.Operation{
		OperationID: "getDocumentRendition", Method: http.MethodGet,
		Responses: map[string]*huma.Response{"200": renditionResponse, "206": renditionResponse},
		Path:      "/api/v1/renditions/{attachment_id}", Summary: "Stream one exact active sanitized-Markdown rendition",
	}, func(ctx context.Context, input *struct {
		AttachmentID string `path:"attachment_id" pattern:"^[0-9a-f]{64}$"`
		MaxBytes     int64  `query:"max_bytes" default:"67108864" minimum:"1" maximum:"67108864"`
		Range        string `header:"Range"`
	}) (*huma.StreamResponse, error) {
		if d.Processing == nil {
			return nil, processingUnavailable()
		}
		rendition, err := d.Processing.RenditionByAttachment(ctx, input.AttachmentID, input.MaxBytes)
		if err != nil {
			return nil, fromProcessingError(err)
		}
		if input.Range != "" {
			return renditionRangeStream(rendition, input.Range)
		}
		return renditionStream(rendition), nil
	})

	type renditionSelectInput struct{ Body RenditionSelectorRequest }
	huma.Register(api, huma.Operation{
		OperationID: "readDocumentRenditionBySelector", Method: http.MethodPost,
		Responses: map[string]*huma.Response{"200": renditionResponse},
		Path:      "/api/v1/renditions/select", Summary: "Stream the active rendition for one exact source selector",
	}, func(ctx context.Context, input *renditionSelectInput) (*huma.StreamResponse, error) {
		if d.Processing == nil {
			return nil, processingUnavailable()
		}
		rendition, err := d.Processing.Rendition(ctx, processing.Selector{
			NodeID: input.Body.Selector.NodeID, ContentVersionID: input.Body.Selector.ContentVersionID,
			Profile: input.Body.Selector.Profile,
		}, input.Body.MaxBytes)
		if err != nil {
			return nil, fromProcessingError(err)
		}
		return renditionStream(rendition), nil
	})

	type coverageOutput struct{ Body CoverageReport }
	huma.Register(api, huma.Operation{
		OperationID: "getDocumentProcessingCoverage", Method: http.MethodGet,
		Path: "/api/v1/coverage", Summary: "Report rendition and embedding coverage for exact document versions",
	}, func(ctx context.Context, input *struct {
		Profile           string   `query:"profile" required:"true" minLength:"1" maxLength:"128" pattern:"^[a-z][a-z0-9_-]*$"`
		VaultUID          string   `query:"vault_uid" required:"true" format:"uuid"`
		ContentVersionIDs []string `query:"content_version_id,explode" required:"true" minItems:"1" maxItems:"4096"`
	}) (*coverageOutput, error) {
		if d.Processing == nil {
			return nil, processingUnavailable()
		}
		report, err := d.Processing.Coverage(ctx, input.Profile, processing.SourceFence{
			VaultUID: input.VaultUID, ContentVersionIDs: input.ContentVersionIDs})
		if err != nil {
			return nil, fromProcessingError(err)
		}
		return &coverageOutput{Body: fromProcessingCoverage(report)}, nil
	})

	type searchInput struct{ Body DocumentSearchRequest }
	type similarInput struct{ Body DocumentSimilarRequest }
	type similarOutput struct{ Body DocumentSimilarReport }
	huma.Register(api, huma.Operation{
		OperationID: "findSimilarDocuments", Method: http.MethodPost,
		Path: "/api/v1/search/similar", Summary: "Find similar documents using stored embeddings",
	}, func(ctx context.Context, input *similarInput) (*similarOutput, error) {
		if d.Processing == nil {
			return nil, processingUnavailable()
		}
		report, err := d.Processing.FindSimilar(ctx, processing.SimilarRequest{
			Selector:  processing.Selector{NodeID: input.Body.Selector.NodeID, ContentVersionID: input.Body.Selector.ContentVersionID, Profile: input.Body.Selector.Profile},
			BindingID: input.Body.BindingID, Limit: input.Body.Limit,
			Fence: processing.SourceFence{VaultUID: input.Body.Fence.VaultUID, ContentVersionIDs: input.Body.Fence.ContentVersionIDs}})
		if err != nil {
			return nil, fromProcessingError(err)
		}
		return &similarOutput{Body: fromDocumentSimilarReport(report)}, nil
	})
	type searchOutput struct{ Body DocumentSearchReport }
	type searchValidationInput struct {
		Body DocumentSearchValidationRequest
	}
	type searchValidationOutput struct{ Body DocumentSearchValidation }
	huma.Register(api, huma.Operation{
		OperationID: "validateDocumentSearch", Method: http.MethodPost,
		Path: "/api/v1/search/validate", Summary: "Validate document-search semantics without executing a search",
	}, func(ctx context.Context, input *searchValidationInput) (*searchValidationOutput, error) {
		if err := validateDocumentSearch(ctx, d.Processing, input.Body); err != nil {
			return nil, err
		}
		return &searchValidationOutput{Body: DocumentSearchValidation{Valid: true}}, nil
	})
	huma.Register(api, huma.Operation{
		OperationID: "searchDocuments", Method: http.MethodPost,
		Path: "/api/v1/search", Summary: "Search document versions by fence or live scope",
		MaxBodyBytes: 16 << 20,
	}, func(ctx context.Context, input *searchInput) (*searchOutput, error) {
		report, err := searchDocuments(ctx, d.Processing, input.Body)
		if err != nil {
			return nil, err
		}
		return &searchOutput{Body: report}, nil
	})
}

type processingStartResult struct {
	job processing.Job
	err error
}

func startProcessingRun(ctx context.Context, d Deps, request processing.StartRequest,
	started chan<- processing.Job, done chan<- processingStartResult,
) error {
	run := func(runCtx context.Context) error {
		jobs.ReportBusy(runCtx, false)
		runCtx, cancel := context.WithCancel(runCtx)
		defer cancel()
		stopRequest := context.AfterFunc(ctx, cancel)
		defer stopRequest()
		job, err := d.Processing.StartWithProgress(runCtx, request, func(job processing.Job) {
			// Accepted work belongs to the service even if the browser disconnects.
			stopRequest()
			select {
			case started <- job:
			default:
			}
		})
		logPDFPasswordsFailure(ctx, d, err)
		done <- processingStartResult{job: job, err: err}
		return err
	}
	if d.Jobs == nil {
		go func() { _ = run(ctx) }()
		return nil
	}
	return d.Jobs.StartTransient("process:browser:"+uuid.New().String(), run)
}

func logPDFPasswordsFailure(ctx context.Context, d Deps, err error) {
	if errors.Is(err, processing.ErrPDFPasswordsUnreadable) {
		d.Logger.InfoContext(ctx, "document processing refused", "error_code", "rendition_operator_required", "error", err)
	}
}

func processingTerminalEvent(job processing.Job, runErr error, status processing.Status, statusErr error) ProcessingJobEvent {
	if statusErr != nil {
		wireJob := fromProcessingJob(job)
		return ProcessingJobEvent{Sequence: 2, Type: "error", Job: &wireJob, Terminal: true,
			Error: NewError(http.StatusServiceUnavailable, "processing_status_unavailable",
				"document processing status is unavailable; check the job status")}
	}
	if runErr != nil {
		if status.State != "operator_required" {
			status.State = "failed"
		}
		if problem, ok := errors.AsType[*Error](fromProcessingError(runErr)); ok && (problem.Code != "rendition_failed" || slices.Contains([]string{"", "terminal", "stale_authority"}, status.FailureCode)) {
			status.FailureCode = problem.Code
		}
	}
	wireStatus := fromProcessingStatus(status)
	return ProcessingJobEvent{Sequence: 2, Type: "status", Status: &wireStatus, Terminal: true}
}

func processingUnavailable() error {
	return NewError(http.StatusServiceUnavailable, "processing_unavailable", "document processing is not configured")
}

func registerEvidenceWindowRoute(api huma.API, d Deps) {
	type evidenceWindowOutput struct {
		CacheControl string `header:"Cache-Control"`
		Body         EvidenceWindow
	}
	huma.Register(api, huma.Operation{
		OperationID: "readEvidenceWindow", Method: http.MethodPost, Path: "/api/v1/evidence/windows",
		Summary: "Read one exact current/live evidence window", MaxBodyBytes: 16 << 10,
		Errors: []int{400, 401, 404, 413, 416, 422, 500, 503},
	}, func(ctx context.Context, input *struct {
		Body    EvidenceWindowRequest
		RawBody []byte
	}) (*evidenceWindowOutput, error) {
		var request EvidenceWindowRequest
		if err := json.Unmarshal(input.RawBody, &request, json.RejectUnknownMembers(true)); err != nil {
			return nil, NewError(http.StatusBadRequest, "invalid_evidence_request", "evidence window request is invalid")
		}
		if d.Processing == nil {
			return nil, processingUnavailable()
		}
		window, err := d.Processing.ReadEvidenceWindow(ctx, processing.EvidenceWindowRequest{
			VaultUID: request.VaultUID, NodeID: request.NodeID, ContentVersionID: request.ContentVersionID, ContentSHA256: request.ContentSHA256,
			RenditionAttachmentID: request.RenditionAttachmentID, BuildID: request.BuildID, RenditionSHA256: request.RenditionSHA256,
			Offset: request.Offset, MaxChars: request.MaxChars,
		})
		if err != nil {
			return nil, fromEvidenceWindowError(err)
		}
		return &evidenceWindowOutput{CacheControl: "no-store", Body: EvidenceWindow{
			VaultUID: window.VaultUID, NodeID: window.NodeID, ContentVersionID: window.ContentVersionID, ContentSHA256: window.ContentSHA256,
			RenditionAttachmentID: window.AttachmentID, BuildID: window.BuildID, RenditionSHA256: window.Checksum, Text: window.Text,
			ActualStart: window.ActualStart, ActualEnd: window.ActualEnd, NextOffset: window.NextOffset, EOF: window.EOF, ResponseBytes: window.ResponseBytes, MediaType: window.MediaType,
		}}, nil
	})
}

func fromEvidenceWindowError(err error) error {
	switch {
	case errors.Is(err, processing.ErrInvalidEvidenceRequest):
		return NewError(http.StatusBadRequest, "invalid_evidence_request", "evidence window request is invalid")
	case errors.Is(err, processing.ErrEvidenceUnavailable):
		return NewError(http.StatusNotFound, "evidence_unavailable", "evidence is unavailable")
	case errors.Is(err, processing.ErrInvalidRenditionWindow), errors.Is(err, processing.ErrInvalidRenditionEncoding):
		return fromProcessingError(err)
	default:
		return FromStoreError(err)
	}
}

func renditionStream(rendition processing.Rendition) *huma.StreamResponse {
	return &huma.StreamResponse{Body: func(ctx huma.Context) {
		defer func() { _ = rendition.Reader.Close() }()
		ctx.SetHeader("Content-Type", "text/markdown; charset=utf-8")
		ctx.SetHeader("Cache-Control", "no-store")
		ctx.SetHeader("Accept-Ranges", "bytes")
		setRenditionHeaders(ctx, rendition)
		ctx.SetHeader("Trailer", "Content-Digest")
		hash := sha256.New()
		if _, err := io.Copy(ctx.BodyWriter(), io.TeeReader(rendition.Reader, hash)); err == nil {
			ctx.SetHeader("Content-Digest", "sha-256=:"+base64.StdEncoding.EncodeToString(hash.Sum(nil))+":")
		}
	}}
}

func renditionRangeStream(rendition processing.Rendition, requested string) (*huma.StreamResponse, error) {
	data, readErr := io.ReadAll(io.LimitReader(rendition.Reader, rendition.Size+1))
	verifyErr := rendition.Reader.Verify()
	closeErr := rendition.Reader.Close()
	if readErr != nil || verifyErr != nil || closeErr != nil || int64(len(data)) != rendition.Size {
		return nil, NewError(http.StatusInternalServerError, "processing_failed", "document processing failed")
	}
	start, end, err := parseByteRange(requested, rendition.Size)
	if err != nil {
		return nil, NewError(http.StatusRequestedRangeNotSatisfiable, "invalid_rendition_range",
			"rendition byte range is invalid or unsatisfiable")
	}
	selected := data[start:end]
	return &huma.StreamResponse{Body: func(ctx huma.Context) {
		ctx.SetHeader("Content-Type", "text/markdown; charset=utf-8")
		ctx.SetHeader("Cache-Control", "no-store")
		ctx.SetHeader("Accept-Ranges", "bytes")
		ctx.SetHeader("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end-1, rendition.Size))
		setRenditionHeaders(ctx, rendition)
		ctx.SetHeader("Trailer", "Content-Digest")
		ctx.SetStatus(http.StatusPartialContent)
		hash := sha256.Sum256(selected)
		_, _ = ctx.BodyWriter().Write(selected)
		ctx.SetHeader("Content-Digest", "sha-256=:"+base64.StdEncoding.EncodeToString(hash[:])+":")
	}}, nil
}

func setRenditionHeaders(ctx huma.Context, rendition processing.Rendition) {
	ctx.SetHeader(RenditionAttachmentHeader, rendition.AttachmentID)
	ctx.SetHeader(RenditionBuildHeader, rendition.BuildID)
	ctx.SetHeader(RenditionArtifactHeader, rendition.ArtifactID)
	ctx.SetHeader(RenditionProfileHeader, rendition.ProfileFingerprint)
	ctx.SetHeader(RenditionCompletenessHeader, rendition.Completeness)
	ctx.SetHeader(RenditionWarningsHeader, strings.Join(rendition.Warnings, ","))
	ctx.SetHeader(ContentVersionHeader, rendition.ContentVersionID)
	ctx.SetHeader(BlobHashHeader, rendition.SHA256)
	ctx.SetHeader(BlobSizeHeader, strconv.FormatInt(rendition.Size, 10))
}

func parseByteRange(value string, size int64) (int64, int64, error) {
	if size < 1 || !strings.HasPrefix(value, "bytes=") || strings.Contains(value, ",") {
		return 0, 0, errors.New("invalid byte range")
	}
	spec := strings.TrimPrefix(value, "bytes=")
	left, right, ok := strings.Cut(spec, "-")
	if !ok || (left == "" && right == "") {
		return 0, 0, errors.New("invalid byte range")
	}
	if left == "" {
		suffix, err := strconv.ParseInt(right, 10, 64)
		if err != nil || suffix < 1 {
			return 0, 0, errors.New("invalid byte range")
		}
		return max(int64(0), size-suffix), size, nil
	}
	start, err := strconv.ParseInt(left, 10, 64)
	if err != nil || start < 0 || start >= size {
		return 0, 0, errors.New("invalid byte range")
	}
	end := size
	if right != "" {
		inclusive, err := strconv.ParseInt(right, 10, 64)
		if err != nil || inclusive < start {
			return 0, 0, errors.New("invalid byte range")
		}
		if inclusive < size-1 {
			end = inclusive + 1
		}
	}
	return start, end, nil
}

func fromProcessingCoverage(report processing.Coverage) CoverageReport {
	result := CoverageReport{VaultUID: report.VaultUID, ProfileFingerprint: report.ProfileFingerprint, PageCoverage: report.PageCoverage, PageCoverageUnavailable: report.PageCoverageUnavailable,
		State: report.State, Renditions: fromProcessingCoverageClass(report.Renditions),
		Embeddings: make([]CoverageClass, len(report.Embeddings))}
	for _, gap := range report.PagesWithoutText {
		result.PagesWithoutText = append(result.PagesWithoutText, PageTextGap{ContentVersionID: gap.ContentVersionID, Pages: gap.Pages})
	}
	for index, item := range report.Embeddings {
		result.Embeddings[index] = fromProcessingCoverageClass(item)
	}
	return result
}

func fromProcessingStatus(status processing.Status) ProcessingStatus {
	return ProcessingStatus{JobID: status.JobID, State: status.State, Phase: status.Phase,
		FailureCode: status.FailureCode, EmbeddingJobIDs: status.EmbeddingJobIDs,
		FailureCharacters: status.FailureCharacters, FailureCharacterLimit: status.FailureCharacterLimit,
		CompletedBindings: status.CompletedBindings, ReusedRows: status.ReusedRows, ProviderCalls: status.ProviderCalls}
}

func fromProcessingJob(job processing.Job) ProcessingJob {
	return ProcessingJob{ID: job.ID, RenditionJobID: job.RenditionJobID,
		AttachmentID: job.AttachmentID, EmbeddingJobIDs: job.EmbeddingJobIDs,
		ProfileFingerprint: job.ProfileFingerprint, ContentVersionID: job.ContentVersionID}
}

func fromProcessingCoverageClass(item processing.CoverageClass) CoverageClass {
	return CoverageClass{Name: item.Name, Required: item.Required, State: item.State,
		Complete: item.Complete, Unavailable: item.Unavailable, Stale: item.Stale,
		Ineligible: item.Ineligible, Rebuilding: item.Rebuilding,
		PreviousGenerationServing: item.PreviousServing, Total: item.Total}
}

func toMediaSearchSources(sources []DocumentMediaSourceSelector) []retrieval.MediaSourceSelector {
	if sources == nil {
		return nil
	}
	result := make([]retrieval.MediaSourceSelector, len(sources))
	for i, source := range sources {
		result[i] = retrieval.MediaSourceSelector{SourceID: source.SourceID,
			SourceVersionID: source.SourceVersionID, ContentVersionID: source.ContentVersionID,
			SuppliedInputIDs: source.SuppliedInputIDs}
	}
	return result
}

func fromDocumentSearchReport(report processing.SearchReport, explain bool) DocumentSearchReport {
	result := DocumentSearchReport{RequestedMode: string(report.RequestedMode), ActualMode: string(report.ActualMode),
		MediaSourceSelection: report.MediaSourceSelection,
		Coverage: DocumentSearchCoverage{BindingRequired: report.Coverage.BindingRequired,
			ScopedDocuments: report.Coverage.ScopedDocuments, CompleteDocuments: report.Coverage.CompleteDocuments,
			State: string(report.Coverage.State)}, Truncated: report.Truncated,
		Results: make([]DocumentSearchResult, len(report.Results)), Degradations: make([]string, len(report.Degradations))}
	result.AsOf = report.AsOf
	if report.MediaSelections != nil {
		result.MediaSelections = make([]DocumentMediaSelection, len(report.MediaSelections))
		for i, selection := range report.MediaSelections {
			result.MediaSelections[i] = DocumentMediaSelection(selection)
		}
	}
	for index, degradation := range report.Degradations {
		result.Degradations[index] = string(degradation)
	}
	for index, item := range report.Results {
		converted := DocumentSearchResult{VaultUID: item.Document.VaultID, NodeID: item.Document.NodeID,
			ContentVersionID: item.Document.ContentVersionID, Rank: item.Rank, Score: item.Score,
			RerankRelevance: item.RerankRelevance, Path: item.Path, Excerpt: item.Excerpt, LexicalRank: item.LexicalRank,
			SemanticRank: item.SemanticRank, Evidence: make([]DocumentEvidenceReference, len(item.Evidence))}
		if v := item.Validity; v != nil {
			converted.Validity = &DocumentResultValidity{State: string(v.State), EffectiveFrom: v.EffectiveFrom, EffectiveTo: v.EffectiveTo, SupersededBy: make([]DocumentValiditySuccessor, 0, len(v.SupersededBy))}
			for _, next := range v.SupersededBy {
				converted.Validity.SupersededBy = append(converted.Validity.SupersededBy, DocumentValiditySuccessor{NodeID: next.NodeID, Path: next.Path, EffectiveFrom: next.EffectiveFrom})
			}
		}
		for evidenceIndex, evidence := range item.Evidence {
			convertedEvidence := DocumentEvidenceReference{Kind: evidence.Kind,
				BuildID: evidence.BuildID, SegmentID: evidence.SegmentID,
				VectorSpaceID: evidence.VectorSpaceID, EmbeddingSetID: evidence.EmbeddingSetID,
				InputGenerationID: evidence.InputGenerationID, InputID: evidence.InputID,
				InputKind: string(evidence.InputKind), SourceManifestChecksum: evidence.SourceManifestChecksum}
			for _, source := range evidence.MediaSources {
				convertedEvidence.MediaSources = append(convertedEvidence.MediaSources,
					DocumentMediaSource(source))
			}
			if evidence.TimeSpan != nil {
				convertedEvidence.TimeSpan = &MediaTimeSpan{
					StartMS: evidence.TimeSpan.StartMS, EndMS: evidence.TimeSpan.EndMS,
				}
			}
			converted.Evidence[evidenceIndex] = convertedEvidence
		}
		result.Results[index] = converted
	}
	for _, receipt := range report.Receipts {
		if receipt.Stage != retrieval.ProviderStageReranking {
			continue
		}
		converted := &DocumentSearchRerankingReceipt{CandidateCount: receipt.CandidateCount}
		switch receipt.Outcome {
		case retrieval.ProviderOutcomeApplied:
			converted.Outcome = "applied"
			converted.ProfileID = receipt.ProfileID
		case retrieval.ProviderOutcomeSkipped:
			converted.Outcome = "skipped"
		default:
			converted.Outcome = "degraded"
			converted.Cause = string(receipt.Outcome)
		}
		result.Reranking = converted
		break
	}
	if explain {
		result.Trace = make([]DocumentSearchTrace, len(report.Trace))
		for index, event := range report.Trace {
			result.Trace[index] = DocumentSearchTrace{Code: string(event.Code), Count: event.Count}
		}
	}
	return result
}

func fromDocumentSimilarReport(report retrieval.SimilarReport) DocumentSimilarReport {
	result := DocumentSimilarReport{State: "ready", Source: DocumentSimilarSource{NodeID: report.Source.NodeID, ContentVersionID: report.Source.ContentVersionID},
		BindingID: report.BindingID, Coverage: DocumentSearchCoverage{BindingRequired: report.Coverage.BindingRequired, State: string(report.Coverage.State),
			ScopedDocuments: report.Coverage.ScopedDocuments, CompleteDocuments: report.Coverage.CompleteDocuments}, Truncated: report.Truncated,
		Results: make([]DocumentSimilarResult, len(report.Results))}
	if missing := report.MissingCoverage; missing != nil {
		result.State = "unavailable"
		result.MissingCoverage = &DocumentMissingCoverage{Kind: missing.Kind, BindingID: missing.BindingID, ProfileFingerprint: missing.ProfileFingerprint, ContentVersionID: missing.ContentVersionID}
	}
	for i, item := range report.Results {
		evidence := make([]DocumentEvidenceReference, len(item.Evidence))
		for j, reference := range item.Evidence {
			evidence[j] = DocumentEvidenceReference{Kind: reference.Kind, BuildID: reference.BuildID, VectorSpaceID: reference.VectorSpaceID,
				EmbeddingSetID: reference.EmbeddingSetID, InputGenerationID: reference.InputGenerationID, InputID: reference.InputID,
				InputKind: string(reference.InputKind), SourceManifestChecksum: reference.SourceManifestChecksum}
		}
		result.Results[i] = DocumentSimilarResult{VaultUID: item.Document.VaultID, NodeID: item.Document.NodeID, ContentVersionID: item.Document.ContentVersionID,
			Rank: item.Rank, Score: item.Score, Path: item.Path, BlobHash: item.BlobHash, DuplicateCount: item.DuplicateCount, Evidence: evidence}
	}
	return result
}

func fromProcessingPlan(plan processing.Plan) ProcessingPlan {
	result := ProcessingPlan{Fingerprint: plan.Fingerprint, VaultUID: plan.VaultUID,
		Selector: ProcessingSelector{NodeID: plan.Selector.NodeID,
			ContentVersionID: plan.Selector.ContentVersionID, Profile: plan.Selector.Profile},
		ProfileFingerprint: plan.ProfileFingerprint, DisclosedClasses: plan.DisclosedClasses,
		RetainedClasses: plan.RetainedClasses, ConsentRequired: plan.ConsentRequired,
		ConsentState:              plan.ConsentState,
		BackupConsequence:         plan.BackupConsequence,
		RenditionIneligibleReason: plan.RenditionIneligibleReason,
		FailureCharacters:         plan.FailureCharacters, FailureCharacterLimit: plan.FailureCharacterLimit,
		Estimate: ProcessingEstimate{SourceBytes: plan.Estimate.SourceBytes,
			ProviderCalls: plan.Estimate.ProviderCalls, VectorSpaces: plan.Estimate.VectorSpaces,
			Scope: plan.Estimate.Scope},
		Flow: make([]ProcessingFlowHop, len(plan.Flow))}
	if watch := plan.WatchEmbeddingConsent; watch != nil {
		result.WatchEmbeddingConsent = &WatchEmbeddingConsentPlan{
			Fingerprint: watch.Fingerprint, State: watch.State, Scope: watch.Scope,
		}
	}
	for index, hop := range plan.Flow {
		result.Flow[index] = ProcessingFlowHop{Capability: hop.Capability,
			ProviderID: hop.ProviderID, TrustBoundary: hop.TrustBoundary,
			InputClasses: hop.InputClasses, DiscloseFilename: hop.DiscloseFilename, Filename: hop.Filename,
			RuntimeDisclosure: ProcessingRuntimeDisclosure{
				ImmediateProcessor: hop.RuntimeDisclosure.ImmediateProcessor,
				UltimateProcessor:  hop.RuntimeDisclosure.UltimateProcessor,
				Endpoint:           hop.RuntimeDisclosure.Endpoint, Deployment: hop.RuntimeDisclosure.Deployment,
				Model: hop.RuntimeDisclosure.Model, ModelRevision: hop.RuntimeDisclosure.ModelRevision,
				VectorSpace:           hop.RuntimeDisclosure.VectorSpace,
				MetadataClasses:       hop.RuntimeDisclosure.MetadataClasses,
				RetainedArtifactRoles: hop.RuntimeDisclosure.RetainedArtifactRoles}}
	}
	return result
}

// processingDetail adds what err knows about its cause to a fixed detail.
func processingDetail(err error, detail string) string {
	if failure, ok := errors.AsType[*processing.RuntimeUnavailableError](err); ok {
		return detail + ": " + failure.Cause.Error()
	}
	if failed, ok := errors.AsType[*processingstore.RenditionJobFailedError](err); ok && failed.CharacterLimit > 0 {
		return processing.CharacterLimitMessage(failed.Characters, failed.CharacterLimit) +
			"; then try again: in the web app, reopen it first (run docbank web, or sign in again if you use an API key); elsewhere, make a new plan first"
	}
	return detail
}

// withFailureSizes adds a stored failure's sizes, since a refused start has no job status to carry them.
func withFailureSizes(err error, problem *Error) *Error {
	if failed, ok := errors.AsType[*processingstore.RenditionJobFailedError](err); ok {
		problem.FailureCharacters, problem.FailureCharacterLimit = failed.Characters, failed.CharacterLimit
	}
	return problem
}

func fromProcessingError(err error) error {
	if restart, ok := errors.AsType[*embedlocal.RestartRequiredError](err); ok {
		return NewError(http.StatusConflict, "embedding_restart_required", restart.Error())
	}
	if errors.Is(err, processing.ErrBuiltInModelUnsupported) {
		return NewError(http.StatusServiceUnavailable, "embedding_runtime_unavailable", processing.ErrBuiltInModelUnsupported.Error())
	}
	if failure, ok := errors.AsType[*processing.LocalTextStartupError](err); ok {
		return NewError(http.StatusServiceUnavailable, "embedding_runtime_unavailable", failure.Summary())
	}
	if errors.Is(err, processing.ErrWatchEmbeddingsUnavailable) {
		return NewError(http.StatusUnprocessableEntity, "watch_embeddings_unavailable", processing.ErrWatchEmbeddingsUnavailable.Error())
	}
	if retained, ok := errors.AsType[*processing.LocalTextRetainedError](err); ok {
		return NewError(http.StatusUnprocessableEntity, "processing_profile_unavailable", retained.Error())
	}
	detailPrefix := ""
	if errors.Is(err, processing.ErrConsentSaved) {
		detailPrefix = "processing consent was saved: "
	}
	if imageSource, ok := errors.AsType[*processing.ImageSourceIneligibleError](err); ok {
		return NewError(http.StatusUnprocessableEntity, "rendition_source_ineligible", detailPrefix+imageSource.Error())
	}
	if pdfSource, ok := errors.AsType[*processing.PDFSourceIneligibleError](err); ok {
		problem := NewError(http.StatusUnprocessableEntity, "rendition_source_ineligible", detailPrefix+"source is not eligible for the rendition profile; see rendition_ineligible_reason")
		problem.RenditionIneligibleReason = string(pdfSource.Reason)
		return problem
	}
	for _, item := range []struct {
		target error
		status int
		code   string
		detail string
	}{
		{processing.ErrMediaSearchInvalid, http.StatusUnprocessableEntity, "invalid_media_search",
			"invalid media search request"},
		{processing.ErrRenditionRuntimeUnavailable, http.StatusServiceUnavailable, "rendition_runtime_unavailable", "the rendition provider is not ready"},
		{processing.ErrEmbeddingAccessRefused, http.StatusUnprocessableEntity, "embedding_access_refused", processing.ErrEmbeddingAccessRefused.Error()},
		{processing.ErrEmbeddingRuntimeUnavailable, http.StatusServiceUnavailable, "embedding_runtime_unavailable", "the embedding server is unavailable"},
		{processing.ErrEmbeddingAuthorizationHeld, http.StatusServiceUnavailable, "embedding_authorization_held", processing.ErrEmbeddingAuthorizationHeld.Error()},
		{processing.ErrConversionKeyRejected, http.StatusUnprocessableEntity, "rendition_failed", processing.ErrConversionKeyRejected.Error()},
		{processing.ErrSourceIneligible, http.StatusUnprocessableEntity, "rendition_source_ineligible",
			"source is not eligible for the rendition profile; see the plan's rendition_ineligible_reason"},
		{processing.ErrRenditionFailed, http.StatusUnprocessableEntity, "rendition_failed", "document rendition failed"},
		{processing.ErrPDFPasswordIncorrect, http.StatusUnprocessableEntity, "pdf_password_incorrect", "That password doesn't open this PDF."},
		{processing.ErrPDFPasswordsUnreadable, http.StatusConflict, "rendition_operator_required", processing.ErrPDFPasswordsUnreadable.Error()},
		{processing.ErrRenditionOperatorRequired, http.StatusConflict, "rendition_operator_required", "document rendition requires operator intervention"},
		{processing.ErrForeignVault, http.StatusUnprocessableEntity, "foreign_vault", "source fence belongs to another vault"},
		{processing.ErrNothingToMove, http.StatusUnprocessableEntity, "processing_profile_unavailable", processing.ErrNothingToMove.Error()},
		{processing.ErrProfileNotConfigured, http.StatusUnprocessableEntity, "processing_profile_unavailable", "processing profile is not configured"},
		{processing.ErrPlanChanged, http.StatusConflict, "processing_plan_changed", "processing plan changed after preview"},
		{processing.ErrRemoteEmbeddingSelected, http.StatusConflict, "embedding_server_selected", processing.ErrRemoteEmbeddingSelected.Error()},
		{processing.ErrRestartPending, http.StatusConflict, "restart_pending", processing.ErrRestartPending.Error()},
		{processing.ErrPurgePlanChanged, http.StatusConflict, "derivative_purge_plan_changed", "derivative purge plan changed after preview"},
		{processing.ErrInvalidPurgeRequest, http.StatusUnprocessableEntity, "invalid_derivative_purge", "derivative purge request is invalid"},
		{processing.ErrInvalidConsentExpiry, http.StatusUnprocessableEntity, "invalid_processing_consent_expiry", "processing consent expiry is invalid"},
		{processing.ErrSemanticNotReady, http.StatusUnprocessableEntity, "semantic_unavailable", "search by meaning isn't ready yet"},
		{processing.ErrSemanticUnavailable, http.StatusUnprocessableEntity, "semantic_unavailable", "search by meaning is off or not set up for this profile"},
		{processing.ErrRerankingUnavailable, http.StatusUnprocessableEntity, "reranking_unavailable", "reranking is not configured"},
		{retrieval.ErrRerankingFailed, http.StatusBadGateway, "reranking_failed", "document reranking failed"},
		{processingstore.ErrVectorIndexSourceStale, http.StatusConflict, "stale_index", "vector index source changed"},
		{processingstore.ErrVectorIndexBackendUnavailable, http.StatusConflict, "vector_backend_unavailable", "Semantic search requires pgvector 0.8.0 or later in PostgreSQL. Install pgvector, grant the application login USAGE on the pgvector extension schema if it is in a custom schema, and rerun owner setup and runtime grants."},
		{processingstore.ErrVectorIndexUnavailable, http.StatusConflict, "index_unavailable", "The search index needs building."},
		{store.ErrInvalidSupersession, http.StatusUnprocessableEntity, "invalid_supersession", "document validity input or authority is invalid"},
		{processingstore.ErrInvalidProcessingSourceFence, http.StatusUnprocessableEntity, "validation", "source fence request is invalid"},
		{processingstore.ErrProcessingSourceFenceStaleVersion, http.StatusConflict, "stale_version", "content version is not current and live"},
		{processingstore.ErrProcessingConsentRequired, http.StatusPreconditionRequired, "processing_consent_required", "processing consent is required"},
		{processingstore.ErrProcessingConsentExpired, http.StatusPreconditionFailed, "processing_consent_expired", "processing consent has expired"},
		{processingstore.ErrProcessingConsentRevoked, http.StatusPreconditionFailed, "processing_consent_revoked", "processing consent has been revoked"},
		{processing.ErrConsentRequired, http.StatusPreconditionRequired, "processing_consent_required", "processing consent is required"},
		{processing.ErrInvalidRenditionWindow, http.StatusRequestedRangeNotSatisfiable, "invalid_rendition_window", "rendition text window is invalid"},
		{processing.ErrInvalidRenditionEncoding, http.StatusUnprocessableEntity, "invalid_rendition_encoding", "rendition text is not valid UTF-8"},
		{vectorindex.ErrSimilarSearchScoringBudgetExceeded, http.StatusUnprocessableEntity, "similar_search_too_large", "similar search scope exceeds the scoring budget; narrow the source scope"},
	} {
		if errors.Is(err, item.target) {
			return withFailureSizes(err, NewError(item.status, item.code, detailPrefix+processingDetail(err, item.detail)))
		}
	}
	if scopeError, ok := errors.AsType[*processingstore.ProcessingSourceFenceScopeError](err); ok {
		result := NewError(http.StatusUnprocessableEntity, "scope_too_large",
			detailPrefix+"source scope exceeds 4096 current live content versions; narrow the source scope")
		result.ObservedScopeCount = scopeError.ObservedScopeCount
		return result
	}
	if errors.Is(err, corestore.ErrNotDir) || errors.Is(err, corestore.ErrNotFound) || errors.Is(err, corestore.ErrVersionNodeMismatch) || errors.Is(err, querystore.ErrSearchQueryRequired) {
		return FromStoreError(err)
	}
	return NewError(http.StatusInternalServerError, "processing_failed", detailPrefix+"document processing failed")
}

func resolveDocumentSourceFence(ctx context.Context, service *processing.Service, input DocumentSourceFenceResolveRequest) (DocumentSourceFenceResolution, error) {
	if service == nil {
		return DocumentSourceFenceResolution{}, processingUnavailable()
	}
	var filters *querystore.SearchOptions
	if input.Filters != nil {
		options := searchFilterOptions(input.Filters)
		filters = &options
	}
	resolved, err := service.ResolveSourceFence(ctx, processing.SourceFenceResolveRequest{
		ContentVersionIDs: input.ContentVersionIDs, Filters: filters,
	})
	if err != nil {
		return DocumentSourceFenceResolution{}, fromProcessingError(err)
	}
	return DocumentSourceFenceResolution{
		Fence: ResolvedDocumentSourceFence{VaultUID: resolved.Fence.VaultUID,
			ContentVersionIDs: resolved.Fence.ContentVersionIDs},
		FenceFingerprint: resolved.FenceFingerprint, ObservedScopeCount: resolved.ObservedScopeCount,
	}, nil
}

func validateDocumentSearch(ctx context.Context, service *processing.Service, input DocumentSearchValidationRequest) error {
	if service == nil {
		return processingUnavailable()
	}
	err := service.ValidateSearch(ctx, processing.SearchRequest{Query: input.Query,
		ContentFirst: input.ContentFirst,
		Mode:         input.Mode, Limit: input.Limit, Profile: input.Profile,
		BindingID: input.BindingID, Explain: input.Explain, Rerank: input.Rerank})
	if err != nil {
		return fromProcessingError(err)
	}
	return nil
}

func searchDocuments(ctx context.Context, service *processing.Service, input DocumentSearchRequest) (DocumentSearchReport, error) {
	if service == nil {
		return DocumentSearchReport{}, processingUnavailable()
	}
	var allLive *querystore.SearchOptions
	if input.Scope != nil {
		options := searchFilterOptions(input.Scope.Filters)
		allLive = &options
	}
	report, err := service.Search(ctx, processing.SearchRequest{Query: input.Query, AllLive: allLive,
		AsOf:         input.AsOf,
		ContentFirst: input.ContentFirst,
		Mode:         input.Mode, Limit: input.Limit, Profile: input.Profile,
		BindingID: input.BindingID, Explain: input.Explain,
		Rerank: input.Rerank, MediaSources: toMediaSearchSources(input.MediaSources),
		Fence: processing.SourceFence{VaultUID: input.Fence.VaultUID,
			ContentVersionIDs: input.Fence.ContentVersionIDs}})
	if err != nil {
		return DocumentSearchReport{}, fromProcessingError(err)
	}
	return fromDocumentSearchReport(report, input.Explain), nil
}

func searchFilterOptions(filters *DocumentSourceFenceFilters) querystore.SearchOptions {
	if filters == nil {
		return querystore.SearchOptions{}
	}
	return querystore.SearchOptions{SourcePresent: filters.SourcePresent, TagID: filters.TagID,
		MIMEType: filters.MIMEType, UnderNodeID: filters.UnderNodeID, UnderPath: filters.UnderPath,
		ModifiedSince: filters.ModifiedSince, ModifiedBefore: filters.ModifiedBefore}
}

func registerResolveRenditionsRoute(api huma.API, d Deps) {
	type output struct {
		CacheControl string `header:"Cache-Control"`
		Body         RenditionResolutionPage
	}
	huma.Register(api, huma.Operation{OperationID: "resolveRenditions", Method: http.MethodPost, Path: "/api/v1/renditions/resolve", Summary: "Find existing Markdown for an exact version or content hash and size", MaxBodyBytes: 16 << 10, Errors: []int{400, 401, 404, 409, 413, 422, 500, 503}}, func(ctx context.Context, input *struct{ Body ResolveRenditionsRequest }) (*output, error) {
		if d.Processing == nil {
			return nil, processingUnavailable()
		}
		page, err := d.Processing.ResolveRenditions(ctx, input.Body)
		if errors.Is(err, processing.ErrInvalidResolution) {
			return nil, NewError(http.StatusBadRequest, "invalid_resolution", err.Error())
		}
		if err != nil {
			return nil, fromProcessingError(err)
		}
		return &output{CacheControl: missLogCacheControlNoStore, Body: page}, nil
	})
}
