// Package docling implements the fixed uploaded-file Docling Serve rendition flow.
package docling

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/cenkalti/backoff/v7"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/internal/providerutil"
	"go.kenn.io/docbank/document/providerhttp"
	"go.kenn.io/docbank/internal/recordtime"
)

const (
	providerID = document.DoclingProviderID
	provider   = providerutil.Provider("Docling")

	convertPath = "/v1/convert/file/async"
	pollPath    = "/v1/status/poll/"
	resultPath  = "/v1/result/"

	defaultRequestTimeout   = 30 * time.Second
	defaultTotalTimeout     = 10 * time.Minute
	defaultPollInterval     = time.Second
	defaultMaxPollAttempts  = 300
	defaultMaxResponseBytes = int64(512 << 20)
	defaultMaxDocumentBytes = int64(64 << 20)
	maxTimeout              = 24 * time.Hour
	// resumeLimit is how long after acceptance a saved task may stay unfinished.
	// It equals the longest total_timeout, so a younger task may still be
	// converting within one permitted wait.
	resumeLimit     = maxTimeout
	maxPollAttempts = 10_000
	// MaxResponseBytes is the largest response body accepted by Docling clients.
	MaxResponseBytes = int64(512 << 20)
	// MaxDocumentBytes is the largest document upload accepted by Docling clients.
	MaxDocumentBytes = int64(1 << 30)
	// PageRangeOmissionField names the field omission carried by every page-range result.
	PageRangeOmissionField = "page_range"
)

var _ document.RenditionProvider = (*Client)(nil)

// SecretResolver resolves the one profile-bound Docling API-key binding.
type SecretResolver = providerutil.SecretResolver

// Profile fixes one Docling origin, descriptor, credential binding, and every
// network/result bound used by a client instance.
type Profile struct {
	Origin           string
	Descriptor       document.RenditionDescriptor
	SecretBinding    string
	RequestTimeout   time.Duration
	TotalTimeout     time.Duration
	PollInterval     time.Duration
	MaxPollAttempts  int
	MaxResponseBytes int64
	MaxDocumentBytes int64
}

// Client renders exact authorized uploads through fixed Docling Serve routes.
type Client struct {
	executor         providerutil.Executor
	descriptor       document.RenditionDescriptor
	totalTimeout     time.Duration
	pollInterval     time.Duration
	maxPollAttempts  int
	maxDocumentBytes int64
}

// rendering carries the state of one Render call between its stages.
type rendering struct {
	operation              *providerutil.Operation
	usage                  providerutil.Usage
	metadata               document.AuthorizedUploadMetadata
	authorization          document.RenditionAuthorization
	source                 []byte
	uploadSHA256           string
	includeMarkdown        bool
	started                time.Time
	completed              time.Time
	inputBytes             int64
	expectedFilenameSHA256 string
	workerProtocol         bool
	headers                map[string]string
}

// New validates a fixed profile and isolates the supplied HTTP client from
// ambient cookies and redirect behavior.
func New(profile Profile, secrets SecretResolver, httpClient *http.Client) (*Client, error) {
	if slices.Contains(profile.Descriptor.ArtifactRoles, document.EvidenceArtifactTranscript) {
		return nil, errors.New("docling: transcript descriptors require NewASR")
	}
	return newTransportClient(profile, secrets, httpClient)
}

func newTransportClient(profile Profile, secrets SecretResolver, httpClient *http.Client) (*Client, error) {
	return newTransportClientFor(profile, secrets, httpClient, providerID)
}

func newTransportClientFor(profile Profile, secrets SecretResolver, httpClient *http.Client, expectedID string) (*Client, error) {
	origin, err := provider.ValidateOrigin(profile.Origin, profile.Descriptor.TrustBoundary)
	if err != nil {
		return nil, err
	}
	descriptor, err := provider.CanonicalDescriptor(profile.Descriptor)
	if err != nil {
		return nil, err
	}
	if descriptor.ID != expectedID {
		return nil, errors.New("docling: descriptor ID differs from adapter")
	}
	credential := providerutil.APIKeyCredential("X-Api-Key", profile.SecretBinding, secrets)
	if err := credential.Validate(provider); err != nil {
		return nil, err
	}
	if httpClient == nil {
		return nil, errors.New("docling: HTTP client is required")
	}
	if !providerutil.Bounded(&profile.RequestTimeout, defaultRequestTimeout, maxTimeout) ||
		!providerutil.Bounded(&profile.TotalTimeout, defaultTotalTimeout, maxTimeout) ||
		!providerutil.Bounded(&profile.PollInterval, defaultPollInterval, profile.TotalTimeout) ||
		!providerutil.Bounded(&profile.MaxPollAttempts, defaultMaxPollAttempts, maxPollAttempts) ||
		!providerutil.Bounded(&profile.MaxResponseBytes, defaultMaxResponseBytes, MaxResponseBytes) ||
		!providerutil.Bounded(&profile.MaxDocumentBytes, defaultMaxDocumentBytes, MaxDocumentBytes) {
		return nil, errors.New("docling: execution bounds are invalid")
	}
	return &Client{
		executor: providerutil.Executor{
			Provider: provider, HTTP: providerhttp.IsolateClient(httpClient), Origin: origin,
			RequestTimeout: profile.RequestTimeout, MaxResponseBytes: profile.MaxResponseBytes,
			Credential: credential,
		},
		descriptor: descriptor, totalTimeout: profile.TotalTimeout, pollInterval: profile.PollInterval,
		maxPollAttempts: profile.MaxPollAttempts, maxDocumentBytes: profile.MaxDocumentBytes,
	}, nil
}

// Descriptor returns an immutable copy of the configured identity.
func (client *Client) Descriptor() document.RenditionDescriptor {
	if client == nil {
		return document.RenditionDescriptor{}
	}
	return providerutil.CloneDescriptor(client.descriptor)
}

// Render verifies the sealed bytes before they cross the provider boundary,
// then submits, polls, and fetches only fixed same-origin Docling routes.
func (client *Client) Render(
	ctx context.Context, upload document.AuthorizedUpload, authorization document.RenditionAuthorization,
) (document.RenditionResult, error) {
	return client.RenderResumable(ctx, upload, authorization, nil, nil)
}

// RenderResumable saves the accepted task before polling or resumes it without an upload.
func (client *Client) RenderResumable(ctx context.Context, upload document.AuthorizedUpload, authorization document.RenditionAuthorization, resume *document.RenditionResumeHandle, checkpoint document.RenditionResumeCheckpoint) (document.RenditionResult, error) {
	if resume == nil {
		return client.render(ctx, upload, authorization, PageRange{}, checkpoint)
	}
	return client.resume(ctx, upload, authorization, resume)
}

// resume collects a saved task's result, or gives up on an overdue one.
func (client *Client) resume(ctx context.Context, upload document.AuthorizedUpload, authorization document.RenditionAuthorization, resume *document.RenditionResumeHandle) (document.RenditionResult, error) {
	fingerprint, err := authorization.Fingerprint()
	if err != nil {
		return document.RenditionResult{}, provider.Classified(document.RenditionErrorPolicyRejected, "invalid Docling authorization", err)
	}
	run, saved, err := client.resumeRendering(ctx, upload, authorization, resume, fingerprint, false)
	if err != nil {
		return document.RenditionResult{}, err
	}
	defer run.operation.Cancel()
	task, result, err := client.finish(run, taskResponse{id: saved.id, status: "pending"})
	if err != nil {
		return document.RenditionResult{}, overdueError(ctx, saved.accepted, err)
	}
	return client.buildResult(run, task, result, 1, false)
}

// overdueError ends the wait for a task past resumeLimit that would otherwise be
// resumed again. It runs after a poll, so a finished result is still collected.
func overdueError(ctx context.Context, accepted time.Time, err error) error {
	if ctx.Err() != nil || recordtime.Now().Sub(accepted) < resumeLimit {
		return err
	}
	failure, classified := err.(*document.RenditionProviderError) //nolint:errorlint // only the top-level safe error decides retries
	if classified && failure.Code() != document.RenditionErrorAmbiguousSubmission && !document.IsRenditionProviderErrorRetryable(err) {
		return err
	}
	return provider.AmbiguousJob(fmt.Errorf("%w: %w", document.ErrRenditionTaskOverdue, err))
}

// PageRange selects inclusive, one-based PDF pages. Last must not exceed the
// caller's inspected page count.
type PageRange struct{ First, Last int64 }

// RenderPageRange renders the selected PDF pages through document.RenderRendition,
// consuming upload. Units keep their original page locators, and the evidence
// always carries a PageRangeOmissionField omission because it is never the
// whole document.
func (client *Client) RenderPageRange(
	ctx context.Context, upload document.AuthorizedUpload, authorization document.RenditionAuthorization,
	pages PageRange,
) (document.RenditionResult, error) {
	return document.RenderRendition(ctx, pageRangeProvider{Client: client, pages: pages}, upload, authorization)
}

type pageRangeProvider struct {
	*Client

	pages PageRange
}

func (ranged pageRangeProvider) Render(
	ctx context.Context, upload document.AuthorizedUpload, authorization document.RenditionAuthorization,
) (document.RenditionResult, error) {
	if ranged.pages.First < 1 || ranged.pages.Last < ranged.pages.First || authorization.MediaFamily != "pdf" {
		return document.RenditionResult{}, provider.Classified(document.RenditionErrorPolicyRejected,
			"Docling page ranges require ordered positive bounds on a PDF", nil)
	}
	return ranged.render(ctx, upload, authorization, ranged.pages, nil)
}

// render runs one Docling job; a zero PageRange converts the whole document.
func (client *Client) render(
	ctx context.Context, upload document.AuthorizedUpload, authorization document.RenditionAuthorization,
	pages PageRange, checkpoint document.RenditionResumeCheckpoint,
) (document.RenditionResult, error) {
	run, err := client.startRender(ctx, upload, authorization)
	if err != nil {
		return document.RenditionResult{}, err
	}
	defer run.operation.Cancel()
	defer clear(run.source)
	fields := [][2]string{{"to_formats", "json"}, {"target_type", "inbody"}}
	if run.includeMarkdown {
		fields = [][2]string{{"to_formats", "md"}, {"to_formats", "json"}, {"target_type", "inbody"}}
	}
	if pages != (PageRange{}) {
		fields = append(fields, [2]string{"page_range", strconv.FormatInt(pages.First, 10)},
			[2]string{"page_range", strconv.FormatInt(pages.Last, 10)})
	}
	task, result, err := client.convert(run, fields, checkpoint)
	if err != nil {
		return document.RenditionResult{}, err
	}
	if pages == (PageRange{}) {
		return client.buildResult(run, task, result, 1, false)
	}
	return client.buildPageRangeResult(run, task, result, pages)
}

// buildPageRangeResult verifies that the output stays inside the selection,
// builds it exactly like Render, then marks it as a partial selection.
func (client *Client) buildPageRangeResult(
	run *rendering, task taskResponse, result doclingResult, pages PageRange,
) (document.RenditionResult, error) {
	if err := checkSelection(result.document, pages); err != nil {
		return document.RenditionResult{}, err
	}
	rendition, err := client.buildResult(run, task, result, pages.First, true)
	if err != nil {
		return document.RenditionResult{}, err
	}
	evidence := &rendition.Evidence
	evidence.Omissions = append(evidence.Omissions, document.SourceEvidenceOmissionV1{
		Kind: document.EvidenceOmissionField, Field: PageRangeOmissionField,
		Reason: "selected pages " + strconv.FormatInt(pages.First, 10) + ".." + strconv.FormatInt(pages.Last, 10),
	})
	if evidence.UnitKind == document.EvidenceUnitPage && pages.First > 1 {
		// Partial page evidence must name the locator gap before its first unit.
		evidence.Omissions = append(evidence.Omissions, document.SourceEvidenceOmissionV1{
			Kind: document.EvidenceOmissionUnit, Reason: "pages precede the requested range",
			Locator: &document.SourceEvidenceLocatorV1{
				Kind: document.EvidenceLocatorPage, IndexOrigin: document.EvidenceIndexOriginOne, Start: 1, End: pages.First - 1,
			},
		})
	}
	if evidence.Completeness == document.EvidenceComplete {
		evidence.Completeness = document.EvidencePartial
	}
	return rendition, nil
}

// checkSelection rejects a page registry that is not exactly the selection and
// any text provenance outside it, so no fallback hides a contradictory result.
// Only recognized Docling 1.x documents can establish the selected page bounds;
// the header is checked before relying on fields whose shape may change across majors.
func checkSelection(raw jsontext.Value, pages PageRange) error {
	var wire struct {
		SchemaName string                    `json:"schema_name"`
		Version    string                    `json:"version"`
		Pages      map[string]jsontext.Value `json:"pages"`
		Texts      []doclingText             `json:"texts"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &wire) != nil ||
		wire.SchemaName != "DoclingDocument" || !supportedDoclingMajor(wire.Version) {
		return provider.Malformed("Docling page range result requires a supported document schema", nil)
	}
	if wire.Pages != nil && int64(len(wire.Pages)) != pages.Last-pages.First+1 {
		return provider.Malformed("Docling page registry does not match the selected range", nil)
	}
	for key := range wire.Pages {
		page, err := strconv.ParseInt(key, 10, 64)
		if err != nil || page < pages.First || page > pages.Last || strconv.FormatInt(page, 10) != key {
			return provider.Malformed("Docling page registry does not match the selected range", nil)
		}
	}
	for _, text := range wire.Texts {
		for _, provenance := range text.Prov {
			if strings.TrimSpace(text.Text) != "" && (provenance.PageNo < pages.First || provenance.PageNo > pages.Last) {
				return provider.Malformed("Docling text provenance is outside the selected range", nil)
			}
		}
	}
	return nil
}

func (client *Client) startRender(ctx context.Context, upload document.AuthorizedUpload, authorization document.RenditionAuthorization) (*rendering, error) {
	run, err := client.newRendering(ctx, upload.Metadata(), authorization)
	if err != nil {
		return nil, err
	}
	if err := client.readSource(run, upload); err != nil {
		run.operation.Cancel()
		return nil, err
	}
	return run, nil
}
func (client *Client) newRendering(ctx context.Context, metadata document.AuthorizedUploadMetadata, authorization document.RenditionAuthorization) (*rendering, error) {
	if client == nil {
		return nil, errors.New("docling: client is required")
	}
	if metadata.ByteLength > client.maxDocumentBytes {
		return nil, provider.Classified(document.RenditionErrorPolicyRejected, "input exceeds the Docling byte limit", nil)
	}
	operation, err := providerutil.NewOperation(ctx, provider, authorization.ExpiresAt, client.totalTimeout)
	if err != nil {
		return nil, err
	}
	return &rendering{operation: operation, metadata: metadata, expectedFilenameSHA256: providerutil.SHA256Hex([]byte(metadata.Filename)), authorization: authorization, includeMarkdown: client.descriptor.ReturnsMarkdown && authorization.MaxProviderMarkdownBytes > 0, started: recordtime.Now().UTC()}, nil
}
func (client *Client) readSource(run *rendering, upload document.AuthorizedUpload) error {
	source, err := run.operation.ReadUpload(upload)
	if err != nil {
		return err
	}
	original := source
	source, uploadSHA256, err := providerutil.DecryptUpload(run.operation.Context(), provider, upload, source, client.maxDocumentBytes)
	if uploadSHA256 != "" || err != nil {
		clear(original)
	}
	if err != nil {
		if operationErr := run.operation.Check(); operationErr != nil {
			err = operationErr
		}
		return err
	}
	run.source = source
	run.inputBytes = int64(len(source))
	run.uploadSHA256 = uploadSHA256
	return nil
}
func (run *rendering) completedAt() time.Time {
	if !run.completed.IsZero() {
		return run.completed
	}
	return recordtime.Now().UTC()
}

func (client *Client) convert(run *rendering, fields [][2]string, checkpoint document.RenditionResumeCheckpoint) (taskResponse, doclingResult, error) {
	task, err := client.submit(run, fields)
	if err != nil {
		return taskResponse{}, doclingResult{}, err
	}
	if checkpoint != nil {
		fingerprint, err := run.authorization.Fingerprint()
		if err != nil {
			return taskResponse{}, doclingResult{}, err
		}
		if err := run.checkpointTask(task.id, fingerprint, 0, checkpoint); err != nil {
			return taskResponse{}, doclingResult{}, err
		}
	}
	return client.finish(run, task)
}

func (client *Client) finish(run *rendering, task taskResponse) (taskResponse, doclingResult, error) {
	task, err := client.awaitTask(run, task)
	if err != nil {
		return taskResponse{}, doclingResult{}, err
	}
	result, err := client.awaitResult(run, task.id)
	if err != nil {
		return taskResponse{}, doclingResult{}, err
	}
	if task.status == "success" && result.status == "success" && len(result.errors) != 0 {
		return taskResponse{}, doclingResult{}, provider.Malformed("Docling successful result contains errors", nil)
	}
	if run.authorization.DiscloseFilename && providerutil.SHA256Hex([]byte(result.filename)) != run.expectedFilenameSHA256 {
		return taskResponse{}, doclingResult{}, provider.Classified(document.RenditionErrorPolicyRejected,
			"Docling result source identity does not match upload", nil)
	}
	return task, result, nil
}

type taskResponse struct {
	id, status string
	retryable  bool
}

type doclingResult struct {
	markdown []byte
	document jsontext.Value
	filename string
	status   string
	errors   []jsontext.Value
}

func (client *Client) submit(run *rendering, fields [][2]string) (taskResponse, error) {
	filename := run.metadata.Filename
	if filename == "" {
		filename = "document"
		if extensions, _ := mime.ExtensionsByType(run.metadata.MediaType); len(extensions) != 0 {
			filename += extensions[0]
		}
	}
	if strings.ContainsAny(filename, "\r\n") {
		return taskResponse{}, provider.Classified(document.RenditionErrorPolicyRejected,
			"Docling upload filename contains a newline", nil)
	}
	response, err := client.executor.Do(run.operation, &run.usage, providerutil.Request{
		Stage: providerutil.StageSubmission, Method: http.MethodPost, Path: convertPath, Headers: run.headers, NoReplay: run.workerProtocol,
		Upload: &providerutil.MultipartUpload{
			FieldName: "files", Filename: filename, MediaType: run.metadata.MediaType,
			Source: bytes.NewReader(run.source), Length: int64(len(run.source)), Fields: fields,
		},
	})
	if err != nil {
		return taskResponse{}, workerResponseError(run, providerutil.StageSubmission, response, err)
	}
	if err := validateWorkerResponse(run, response); err != nil {
		return taskResponse{}, err
	}
	if response.Status != http.StatusOK && response.Status != http.StatusAccepted {
		return taskResponse{}, doclingStatusError(run, providerutil.StageSubmission, response)
	}
	task, err := parseTaskForProtocol(response.Body, run.workerProtocol)
	if err != nil {
		return taskResponse{}, provider.AmbiguousSubmission(err)
	}
	return task, nil
}

// awaitTask polls a known task until Docling reports a terminal status.
func (client *Client) awaitTask(run *rendering, task taskResponse) (taskResponse, error) {
	pollAttempts := 0
	delay := client.pollInterval
	for task.status != "success" && task.status != "partial_success" {
		if task.status != "pending" && task.status != "started" {
			return task, taskStatusError(task.status)
		}
		if pollAttempts >= client.maxPollAttempts {
			return taskResponse{}, provider.AmbiguousJob(provider.Classified(
				document.RenditionErrorCapacity, "Docling polling limit reached", nil))
		}
		if err := run.operation.Wait(delay); err != nil {
			return taskResponse{}, provider.KnownJobError(err)
		}
		delay = client.pollInterval
		nextTask, err := client.poll(run, task.id)
		pollAttempts++
		if err != nil {
			if operationErr := run.operation.Check(); operationErr != nil {
				return taskResponse{}, provider.KnownJobError(operationErr)
			}
			if !document.IsRenditionProviderErrorRetryable(err) {
				return taskResponse{}, err
			}
			if pollAttempts >= client.maxPollAttempts {
				return taskResponse{}, provider.AmbiguousJob(err)
			}
			run.usage.Retries++
			delay = providerutil.RetryDelay(err, client.pollInterval)
			continue
		}
		task = nextTask
	}
	return task, nil
}

// awaitResult fetches the completed result, retrying transient failures.
func (client *Client) awaitResult(run *rendering, taskID string) (doclingResult, error) {
	result, err := backoff.Retry(run.operation.Context(), func() (doclingResult, error) {
		result, err := client.result(run, taskID)
		if err == nil {
			return result, nil
		}
		if operationErr := run.operation.Check(); operationErr != nil {
			return doclingResult{}, backoff.Permanent(provider.KnownJobError(operationErr))
		}
		if !document.IsRenditionProviderErrorRetryable(err) {
			return doclingResult{}, backoff.Permanent(err)
		}
		return doclingResult{}, backoff.RetryAfter(providerutil.RetryDelay(err, client.pollInterval), err)
	}, backoff.WithBackOff(backoff.NewConstantBackOff(client.pollInterval)), backoff.WithMaxTries(uint(client.maxPollAttempts)), backoff.WithMaxElapsedTime(0),
		backoff.WithNotify(func(error, time.Duration) { run.usage.Retries++ }))
	if err == nil {
		return result, nil
	}
	retryErr := backoff.AsRetryError(err)
	if errors.Is(retryErr.Cause, backoff.ErrExhausted) {
		return doclingResult{}, provider.AmbiguousJob(retryErr.LastErr)
	}
	if !errors.Is(retryErr.Cause, backoff.ErrPermanent) {
		if operationErr := run.operation.Check(); operationErr != nil {
			return doclingResult{}, provider.KnownJobError(operationErr)
		}
	}
	return doclingResult{}, retryErr.LastErr
}

func (client *Client) buildResult(
	run *rendering, task taskResponse, result doclingResult, first int64, allowBlankRange bool,
) (document.RenditionResult, error) {
	partialSuccess := task.status == "partial_success" || result.status == "partial_success"
	providerMarkdown := result.markdown
	if !run.includeMarkdown {
		providerMarkdown = nil
	}
	if providerutil.InjectsDocbankFrontmatter(providerMarkdown) {
		return document.RenditionResult{}, provider.Malformed(
			"Docling provider Markdown attempts Docbank frontmatter injection", nil)
	}
	evidence, structured, usable := mapEvidence(result.document, run.authorization.MediaFamily, first, allowBlankRange && len(bytes.TrimSpace(providerMarkdown)) == 0)
	if !usable {
		if len(providerMarkdown) == 0 || len(providerMarkdown) > run.authorization.MaxProviderMarkdownBytes {
			return document.RenditionResult{}, provider.Malformed("Docling result has no usable bounded evidence", nil)
		}
		evidence = providerutil.DegradedEvidence(run.authorization.MediaFamily, string(providerMarkdown),
			"Docling structured evidence is unavailable")
		structured = nil
	}
	if partialSuccess {
		partialPages, err := parsePartialPages(result.errors)
		if err != nil {
			return document.RenditionResult{}, err
		}
		evidence, err = partialSuccessEvidence(evidence, run.authorization.MediaFamily, partialPages)
		if err != nil {
			return document.RenditionResult{}, err
		}
	}
	if len(providerMarkdown) > run.authorization.MaxProviderMarkdownBytes {
		return document.RenditionResult{}, provider.Malformed("Docling Markdown exceeds authorization", nil)
	}
	artifacts := make([]document.RenditionArtifact, 0, 1)
	if len(structured) != 0 && providerutil.AllowsStructured(run.authorization) {
		if len(structured) > run.authorization.MaxArtifactBytes {
			return document.RenditionResult{}, provider.Malformed("Docling structured output exceeds authorization", nil)
		}
		digest := providerutil.SHA256Hex(structured)
		artifacts = append(artifacts, document.RenditionArtifact{
			Role: document.EvidenceArtifactStructured, MediaType: "application/json", Payload: structured, SHA256: digest,
		})
		evidence.Artifacts = []document.SourceEvidenceArtifactV1{{
			ProviderID: "docling-document", Pointer: "document", Role: document.EvidenceArtifactStructured, SHA256: digest,
		}}
	}
	receipt, err := providerutil.NewReceipt(provider, providerutil.Receipt{
		Descriptor: client.descriptor, Authorization: run.authorization, SourceSHA256: run.metadata.SHA256,
		UploadSHA256: run.uploadSHA256,
		OperationID:  "docling-" + task.id, StartedAt: run.started, CompletedAt: run.completedAt(),
		Warnings: partialSuccessWarnings(partialSuccess),
		Usage:    run.usage.Rendition(run.inputBytes, int64(len(evidence.Units))),
	})
	if err != nil {
		return document.RenditionResult{}, err
	}
	return document.RenditionResult{
		Evidence: evidence, ProviderMarkdown: append([]byte(nil), providerMarkdown...), Artifacts: artifacts,
		Receipt: receipt,
	}, nil
}

func (client *Client) poll(run *rendering, taskID string) (taskResponse, error) {
	response, err := client.executor.Do(run.operation, &run.usage, providerutil.Request{
		Stage: providerutil.StageJob, Method: http.MethodGet, Path: pollPath + taskID,
	})
	if err != nil {
		return taskResponse{}, workerResponseError(run, providerutil.StageJob, response, err)
	}
	if err := validateWorkerResponse(run, response); err != nil {
		return taskResponse{}, err
	}
	if response.Status != http.StatusOK && response.Status != http.StatusAccepted {
		return taskResponse{}, doclingStatusError(run, providerutil.StageJob, response)
	}
	task, err := parseTaskForProtocol(response.Body, run.workerProtocol)
	if err != nil {
		return taskResponse{}, err
	}
	if task.id != taskID {
		return taskResponse{}, provider.Malformed("Docling task identity changed while polling", nil)
	}
	return task, nil
}

func (client *Client) result(run *rendering, taskID string) (doclingResult, error) {
	response, err := client.executor.Do(run.operation, &run.usage, providerutil.Request{
		Stage: providerutil.StageJob, Method: http.MethodGet, Path: resultPath + taskID,
		MaxResponseBytes: int64(run.authorization.MaxTotalResultBytes),
	})
	if err != nil {
		return doclingResult{}, workerResponseError(run, providerutil.StageJob, response, err)
	}
	if err := validateWorkerResponse(run, response); err != nil {
		return doclingResult{}, err
	}
	if response.Status != http.StatusOK {
		return doclingResult{}, doclingStatusError(run, providerutil.StageJob, response)
	}
	return parseResult(response.Body)
}

func parseResult(body []byte) (doclingResult, error) {
	var wire struct {
		Status   string           `json:"status"`
		Document jsontext.Value   `json:"document"`
		Errors   []jsontext.Value `json:"errors"`
	}
	if err := json.Unmarshal(body, &wire); err != nil {
		return doclingResult{}, provider.Malformed("Docling result JSON is invalid", err)
	}
	if wire.Status != "success" && wire.Status != "partial_success" {
		return doclingResult{}, taskStatusError(wire.Status)
	}
	var documentWire struct {
		Filename    string         `json:"filename"`
		Markdown    string         `json:"md_content"`
		JSONContent jsontext.Value `json:"json_content"`
	}
	if len(wire.Document) == 0 || json.Unmarshal(wire.Document, &documentWire) != nil || documentWire.Filename == "" {
		return doclingResult{}, provider.Classified(document.RenditionErrorPolicyRejected,
			"Docling result source identity is missing", nil)
	}
	if len(documentWire.JSONContent) != 0 && string(documentWire.JSONContent) != "null" {
		var identity struct {
			Origin struct {
				Filename string `json:"filename"`
			} `json:"origin"`
		}
		if json.Unmarshal(documentWire.JSONContent, &identity) == nil && identity.Origin.Filename != "" &&
			identity.Origin.Filename != documentWire.Filename {
			return doclingResult{}, provider.Classified(document.RenditionErrorPolicyRejected,
				"Docling result source identity is inconsistent", nil)
		}
	}
	return doclingResult{markdown: []byte(documentWire.Markdown),
		document: append([]byte(nil), documentWire.JSONContent...), filename: documentWire.Filename,
		status: wire.Status, errors: append([]jsontext.Value(nil), wire.Errors...)}, nil
}

func parseTask(body []byte) (taskResponse, error) {
	return parseTaskForProtocol(body, false)
}

// The durable gateway has no task_type field. Native Docling keeps its
// required convert discriminator; worker IDs additionally have a fixed shape.
func parseTaskForProtocol(body []byte, worker bool) (taskResponse, error) {
	var wire struct {
		ID            string `json:"task_id"`
		Type          string `json:"task_type"`
		Status        string `json:"task_status"`
		BackendStatus string `json:"backend_task_status"`
		Retryable     bool   `json:"retryable"`
	}
	if err := json.Unmarshal(body, &wire); err != nil {
		return taskResponse{}, provider.Malformed("Docling task response JSON is invalid", err)
	}
	if err := providerutil.ValidateJobID(wire.ID); err != nil {
		return taskResponse{}, provider.Malformed("Docling task ID is invalid", err)
	}
	if wire.Type != "convert" && (!worker || wire.Type != "") {
		return taskResponse{}, provider.Malformed("Docling task type is invalid", nil)
	}
	if worker && !workerHex(wire.ID, 32) {
		return taskResponse{}, provider.Malformed("worker task ID is invalid", nil)
	}
	if !officialTaskStatus(wire.Status) {
		return taskResponse{}, provider.Malformed("Docling task status is invalid", nil)
	}
	if worker && wire.BackendStatus != "" {
		if wire.Status != "success" || (wire.BackendStatus != "success" && wire.BackendStatus != "partial_success") {
			return taskResponse{}, provider.Malformed("worker backend task status is invalid", nil)
		}
		// Gateway success means the result is retained, not that conversion was complete.
		wire.Status = wire.BackendStatus
	}
	return taskResponse{id: wire.ID, status: wire.Status, retryable: wire.Retryable}, nil
}

func mapEvidence(raw jsontext.Value, family string, first int64, allowBlankRange bool) (document.SourceEvidenceV1, []byte, bool) {
	var topLevel map[string]jsontext.Value
	if json.Unmarshal(raw, &topLevel) != nil {
		return document.SourceEvidenceV1{}, nil, false
	}
	texts, ok := topLevel["texts"]
	if !ok || bytes.Equal(bytes.TrimSpace(texts), []byte("null")) {
		return document.SourceEvidenceV1{}, nil, false
	}
	for field := range topLevel {
		switch field {
		case "schema_name", "version", "name", "origin", "furniture", "body", "groups", "texts", "pictures", "tables",
			"key_value_items", "form_items", "field_regions", "field_items", "pages":
		default:
			return document.SourceEvidenceV1{}, nil, false
		}
	}
	var wire doclingDocument
	if len(raw) == 0 || json.Unmarshal(raw, &wire) != nil || wire.SchemaName != "DoclingDocument" ||
		!supportedDoclingMajor(wire.Version) || len(wire.Pages) == 0 || family != "pdf" {
		return document.SourceEvidenceV1{}, nil, false
	}
	kind, locatorKind, natural := providerutil.NaturalUnit(family)
	if !natural {
		return document.SourceEvidenceV1{}, nil, false
	}
	indexes, pages, unmappedTables, ok := doclingPageTexts(&wire, first, allowBlankRange)
	if !ok {
		return document.SourceEvidenceV1{}, nil, false
	}
	// Text inside pictures and their captions are texts with their own
	// provenance, so only Docling's descriptions and classifications stay
	// unmapped.
	describedPictures := 0
	for _, picture := range wire.Pictures {
		if picture.describes() {
			describedPictures++
		}
	}
	evidence := document.SourceEvidenceV1{
		ContractVersion: document.SourceEvidenceContractV1, Completeness: document.EvidenceComplete,
		Family: family, UnitKind: kind, Units: make([]document.SourceEvidenceUnitV1, 0, len(indexes)),
	}
	for order, page := range indexes {
		evidence.Units = append(evidence.Units, document.SourceEvidenceUnitV1{
			Order: order, Text: strings.Join(pages[page], "\n\n"),
			Locator: document.SourceEvidenceLocatorV1{Kind: locatorKind, IndexOrigin: document.EvidenceIndexOriginOne, Start: page, End: page},
		})
	}
	for _, field := range []struct {
		name     string
		unmapped int
	}{
		{name: "tables", unmapped: unmappedTables},
		{name: "pictures", unmapped: describedPictures},
		{name: "key_value_items", unmapped: len(wire.KeyValueItems)},
		{name: "form_items", unmapped: len(wire.FormItems)},
		{name: "field_regions", unmapped: len(wire.FieldRegions)},
		{name: "field_items", unmapped: len(wire.FieldItems)},
	} {
		if field.unmapped == 0 {
			continue
		}
		evidence.Omissions = append(evidence.Omissions, document.SourceEvidenceOmissionV1{
			Kind: document.EvidenceOmissionField, Field: field.name, Reason: "Docling structured content is not mapped",
		})
	}
	if len(evidence.Omissions) != 0 {
		evidence.Completeness = document.EvidencePartial
	}
	return evidence, append([]byte(nil), raw...), true
}

// doclingDocument is the part of a DoclingDocument 1.x that page evidence
// reads. The tree fields order texts and tables on pages with mapped tables.
type doclingDocument struct {
	SchemaName    string                    `json:"schema_name"`
	Version       string                    `json:"version"`
	Pages         map[string]jsontext.Value `json:"pages"`
	Body          doclingItem               `json:"body"`
	Furniture     doclingItem               `json:"furniture"`
	Texts         []doclingText             `json:"texts"`
	Tables        []doclingTable            `json:"tables"`
	Groups        []doclingItem             `json:"groups"`
	Pictures      []doclingItem             `json:"pictures"`
	KeyValueItems []doclingItem             `json:"key_value_items"`
	FormItems     []doclingItem             `json:"form_items"`
	FieldRegions  []jsontext.Value          `json:"field_regions"`
	FieldItems    []jsontext.Value          `json:"field_items"`
}

type doclingProvenance struct {
	PageNo int64 `json:"page_no"`
}

type doclingRef struct {
	Ref string `json:"$ref"`
}

type doclingText struct {
	Text     string              `json:"text"`
	Prov     []doclingProvenance `json:"prov"`
	Children []doclingRef        `json:"children"`
}

// doclingItem is any node whose own content is not text: the body and
// furniture roots, groups, pictures, and key-value or form regions.
type doclingItem struct {
	Children    []doclingRef     `json:"children"`
	Annotations []jsontext.Value `json:"annotations"`
	Meta        jsontext.Value   `json:"meta"`
}

// describes reports whether Docling attached descriptions, classifications,
// or other enrichment that no text item carries.
func (item doclingItem) describes() bool {
	if len(item.Annotations) != 0 {
		return true
	}
	if len(item.Meta) == 0 {
		return false
	}
	var fields map[string]jsontext.Value
	if json.Unmarshal(item.Meta, &fields) != nil {
		return true
	}
	for _, value := range fields {
		if value.Kind() != 'n' {
			return true
		}
	}
	return false
}

type doclingTable struct {
	doclingItem `json:",inline"`

	Prov []doclingProvenance `json:"prov"`
	Data struct {
		Grid       [][]doclingCell `json:"grid"`
		TableCells []doclingCell   `json:"table_cells"`
	} `json:"data"`
}

type doclingCell struct {
	Text string      `json:"text"`
	Ref  *doclingRef `json:"ref"`
}

// markdown renders the table grid as a GitHub-flavored Markdown table, with
// the first row as its header like Docling's own Markdown. Docling repeats a
// spanning cell's text in every grid position it covers, so the output stays
// proportional to the grid it received. It reports false when the grid is
// missing for nonblank cells, is not rectangular, or contains rich cells.
func (table doclingTable) markdown() (string, bool) {
	rich := func(cells []doclingCell) bool {
		return slices.ContainsFunc(cells, func(cell doclingCell) bool { return cell.Ref != nil })
	}
	if rich(table.Data.TableCells) || slices.ContainsFunc(table.Data.Grid, rich) {
		return "", false
	}
	nonblank := func(cells []doclingCell) bool {
		return slices.ContainsFunc(cells, func(cell doclingCell) bool { return strings.TrimSpace(cell.Text) != "" })
	}
	grid := table.Data.Grid
	if !slices.ContainsFunc(grid, nonblank) {
		return "", !nonblank(table.Data.TableCells)
	}
	rows := make([][]string, len(grid))
	for index, row := range grid {
		if len(row) != len(grid[0]) {
			return "", false
		}
		rows[index] = make([]string, len(row))
		for column, cell := range row {
			rows[index][column] = strings.Join(strings.Fields(cell.Text), " ")
		}
	}
	return document.MarkdownTable(rows), true
}

// doclingPageTexts builds the page registry contiguous from first and assigns
// every non-blank text to the single page its provenance names. Blank pages
// are usable only inside an explicit page range. A table joins its page as
// Markdown, after the text that Docling's reading order puts before it, when
// its provenance names one registered page; other tables with content are
// counted as unmapped instead of being attached to a guessed page.
func doclingPageTexts(
	wire *doclingDocument, first int64, allowBlankRange bool,
) ([]int64, map[int64][]string, int, bool) {
	pages := make(map[int64][]pageItem, len(wire.Pages))
	for key := range wire.Pages {
		page, err := strconv.ParseInt(key, 10, 64)
		if err != nil || page < 1 || strconv.FormatInt(page, 10) != key {
			return nil, nil, 0, false
		}
		pages[page] = nil
	}
	indexes := make([]int64, 0, len(pages))
	for page := range pages {
		indexes = append(indexes, page)
	}
	slices.Sort(indexes)
	for index, page := range indexes {
		if page != first+int64(index) {
			return nil, nil, 0, false
		}
	}
	ranks := wire.readingRanks()
	hasTable := make(map[int64]bool)
	hasMappedText := false
	for index, text := range wire.Texts {
		if strings.TrimSpace(text.Text) == "" {
			continue
		}
		page, ok := singlePage(text.Prov)
		if !ok {
			return nil, nil, 0, false
		}
		if _, ok := pages[page]; !ok {
			return nil, nil, 0, false
		}
		pages[page] = append(pages[page], pageItem{text: text.Text, rank: ranks["#/texts/"+strconv.Itoa(index)], order: index})
		hasMappedText = true
	}
	unmappedTables := 0
	for index, table := range wire.Tables {
		text, ok := table.markdown()
		described := table.describes()
		if ok && text == "" && !described {
			continue
		}
		page, located := singlePage(table.Prov)
		if _, registered := pages[page]; !ok || !located || !registered {
			unmappedTables++
			continue
		}
		if described {
			unmappedTables++
		}
		if text == "" {
			continue
		}
		pages[page] = append(pages[page], pageItem{text: text, rank: ranks["#/tables/"+strconv.Itoa(index)], order: len(wire.Texts) + index})
		hasTable[page] = true
		hasMappedText = true
	}
	texts := make(map[int64][]string, len(pages))
	for page, items := range pages {
		slices.SortFunc(items, func(left, right pageItem) int {
			if hasTable[page] {
				return cmp.Compare(left.rank, right.rank)
			}
			return cmp.Compare(left.order, right.order)
		})
		for _, item := range items {
			texts[page] = append(texts[page], item.text)
		}
	}
	return indexes, texts, unmappedTables, hasMappedText || allowBlankRange
}

// pageItem carries tree rank and collection order so table-free pages keep
// their original text order.
type pageItem struct {
	text        string
	rank, order int
}

// singlePage returns the one page every provenance entry names.
func singlePage(provenance []doclingProvenance) (int64, bool) {
	if len(provenance) == 0 || provenance[0].PageNo < 1 {
		return 0, false
	}
	for _, entry := range provenance[1:] {
		if entry.PageNo != provenance[0].PageNo {
			return 0, false
		}
	}
	return provenance[0].PageNo, true
}

// readingRanks walks Docling's reading order from the body, then the
// furniture. Unreached texts, then tables, follow in collection order.
// Each canonical reference is visited once, including cyclic references.
func (wire *doclingDocument) readingRanks() map[string]int {
	type node struct {
		children []doclingRef
		ranked   bool
	}
	nodes := map[string]node{
		"#/body":      {children: wire.Body.Children},
		"#/furniture": {children: wire.Furniture.Children},
	}
	for index, text := range wire.Texts {
		nodes["#/texts/"+strconv.Itoa(index)] = node{children: text.Children, ranked: true}
	}
	for index, table := range wire.Tables {
		nodes["#/tables/"+strconv.Itoa(index)] = node{children: table.Children, ranked: true}
	}
	for _, collection := range []struct {
		name  string
		items []doclingItem
	}{
		{"groups", wire.Groups}, {"pictures", wire.Pictures},
		{"key_value_items", wire.KeyValueItems}, {"form_items", wire.FormItems},
	} {
		for index, item := range collection.items {
			nodes["#/"+collection.name+"/"+strconv.Itoa(index)] = node{children: item.Children}
		}
	}
	ranks := make(map[string]int, len(wire.Texts)+len(wire.Tables))
	visited := make(map[string]struct{})
	stack := []string{"#/furniture", "#/body"}
	for len(stack) != 0 {
		ref := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		node, ok := nodes[ref]
		if !ok {
			continue
		}
		if _, seen := visited[ref]; seen {
			continue
		}
		visited[ref] = struct{}{}
		if node.ranked {
			ranks[ref] = len(ranks)
		}
		for _, child := range slices.Backward(node.children) {
			stack = append(stack, child.Ref)
		}
	}
	for _, collection := range []struct {
		name  string
		count int
	}{{"texts", len(wire.Texts)}, {"tables", len(wire.Tables)}} {
		for index := range collection.count {
			ref := "#/" + collection.name + "/" + strconv.Itoa(index)
			if _, reached := ranks[ref]; !reached {
				ranks[ref] = len(ranks)
			}
		}
	}
	return ranks
}

func supportedDoclingMajor(version string) bool {
	major, _, ok := strings.Cut(version, ".")
	return ok && major == "1"
}

func taskStatusError(status string) error {
	switch status {
	case "failure":
		return provider.Malformed("Docling task failed", nil)
	case "skipped":
		return provider.Classified(document.RenditionErrorPolicyRejected, "Docling task was skipped", nil)
	default:
		return provider.Malformed("Docling task status is unsupported", nil)
	}
}

func officialTaskStatus(status string) bool {
	switch status {
	case "pending", "started", "success", "failure", "partial_success", "skipped":
		return true
	default:
		return false
	}
}

func parsePartialPages(raw []jsontext.Value) ([]int64, error) {
	if len(raw) == 0 {
		return nil, provider.Malformed("Docling partial result has no page omissions", nil)
	}
	pages := make([]int64, 0, len(raw))
	seen := make(map[int64]struct{}, len(raw))
	for _, value := range raw {
		var omission struct {
			PageNo *int64 `json:"page_no"`
		}
		if json.Unmarshal(value, &omission) != nil || omission.PageNo == nil || *omission.PageNo < 1 {
			return nil, provider.Malformed("Docling partial result has an unlocated omission", nil)
		}
		if _, ok := seen[*omission.PageNo]; ok {
			continue
		}
		seen[*omission.PageNo] = struct{}{}
		pages = append(pages, *omission.PageNo)
	}
	return pages, nil
}

func partialSuccessEvidence(
	evidence document.SourceEvidenceV1, family string, pages []int64,
) (document.SourceEvidenceV1, error) {
	if family != "pdf" ||
		(evidence.Completeness != document.EvidenceComplete && evidence.Completeness != document.EvidencePartial) ||
		len(pages) == 0 {
		return document.SourceEvidenceV1{}, provider.Malformed("Docling partial result lacks exact PDF page evidence", nil)
	}
	unitByPage := make(map[int64]int, len(evidence.Units))
	for index := range evidence.Units {
		unitByPage[evidence.Units[index].Locator.Start] = index
	}
	for _, page := range pages {
		index, ok := unitByPage[page]
		if !ok {
			return document.SourceEvidenceV1{}, provider.Malformed("Docling partial result names an unknown page", nil)
		}
		unit := &evidence.Units[index]
		unit.Omissions = append(unit.Omissions, document.SourceEvidenceOmissionV1{
			Kind: document.EvidenceOmissionField, Field: "provider_output", Reason: "Docling reported partial success", UnitOrder: unit.Order,
		})
	}
	evidence.Completeness = document.EvidencePartial
	return evidence, nil
}

func partialSuccessWarnings(partial bool) []string {
	if !partial {
		return nil
	}
	return []string{"partial_success"}
}
