package docling

import (
	"context"
	"encoding/json/v2"
	"errors"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/internal/providerutil"
	"go.kenn.io/docbank/internal/recordtime"
)

// The longest audio each path accepts.
const (
	maxNativeAudio = 24 * time.Hour
	maxWorkerAudio = time.Hour
)

// WorkerDocumentDescriptor declares the durable operator-network document pilot.
func WorkerDocumentDescriptor() (document.RenditionDescriptor, error) {
	return workerDocumentDescriptor()
}

// WorkerASRDescriptor binds qualified audio evidence and transcript limits.
func WorkerASRDescriptor(maxTranscriptChars int) (document.RenditionDescriptor, error) {
	fingerprint, err := asrPolicyFingerprint(maxTranscriptChars, document.WorkerASRAdapter)
	if err != nil {
		return document.RenditionDescriptor{}, err
	}
	return workerASRDescriptor(fingerprint)
}

// WorkerDisclosureFingerprint binds the explicit worker adapter to its deployment.
func WorkerDisclosureFingerprint(adapter string, descriptor document.RenditionDescriptor, endpoint, deployment string) string {
	return providerutil.RenditionDisclosureFingerprint(adapter, descriptor, endpoint, deployment)
}

// WorkerClient resumes issued gateway operations; native Docling stays separate.
type WorkerClient struct{ client *Client }

func (client *WorkerClient) Descriptor() document.RenditionDescriptor {
	if client == nil {
		return document.RenditionDescriptor{}
	}
	return client.client.Descriptor()
}

// WorkerASRClient resumes the locally proven audio projection without reopening it.
type WorkerASRClient struct{ *ASRClient }

// NewWorker constructs the explicit durable gateway document adapter.
func NewWorker(profile Profile, secrets SecretResolver, httpClient *http.Client) (*WorkerClient, error) {
	expected, err := WorkerDocumentDescriptor()
	if err != nil {
		return nil, err
	}
	if !reflect.DeepEqual(profile.Descriptor, expected) {
		return nil, errors.New("docling: worker document descriptor is not qualified")
	}
	if err := workerBounds(&profile); err != nil {
		return nil, err
	}
	client, err := newTransportClientFor(profile, secrets, httpClient, document.WorkerProviderID)
	if err != nil {
		return nil, err
	}
	return &WorkerClient{client}, nil
}

// NewWorkerASR constructs the explicit durable gateway WAV/MP3 adapter.
func NewWorkerASR(profile ASRProfile, secrets SecretResolver, httpClient *http.Client) (*WorkerASRClient, error) {
	expected, err := WorkerASRDescriptor(profile.MaxTranscriptChars)
	if err != nil {
		return nil, err
	}
	if !reflect.DeepEqual(profile.Descriptor, expected) {
		return nil, errors.New("docling: worker ASR descriptor is not qualified")
	}
	if err := workerBounds(&profile.Profile); err != nil {
		return nil, err
	}
	client, err := newASRFor(profile, secrets, httpClient, document.WorkerProviderID, document.WorkerASRAdapter)
	if err != nil {
		return nil, err
	}
	return &WorkerASRClient{client}, nil
}
func workerBounds(profile *Profile) error {
	if profile.MaxDocumentBytes == 0 {
		profile.MaxDocumentBytes = 64 << 20
	}
	if profile.MaxResponseBytes == 0 {
		profile.MaxResponseBytes = 64 << 20
	}
	if profile.MaxDocumentBytes < 1 || profile.MaxDocumentBytes > 100<<20 || profile.MaxResponseBytes < 1 || profile.MaxResponseBytes > 128<<20 || profile.SecretBinding == "" {
		return errors.New("docling: worker bounds and credential binding are required")
	}
	return nil
}

func (client *WorkerClient) Render(ctx context.Context, upload document.AuthorizedUpload, authorization document.RenditionAuthorization) (document.RenditionResult, error) {
	return client.RenderResumable(ctx, upload, authorization, nil, nil)
}
func (client *WorkerASRClient) Render(ctx context.Context, upload document.AuthorizedUpload, authorization document.RenditionAuthorization) (document.RenditionResult, error) {
	return client.RenderResumable(ctx, upload, authorization, nil, nil)
}

// RenderResumable checkpoints an issued ID before polling; resume consumes no source.
func (client *WorkerClient) RenderResumable(ctx context.Context, upload document.AuthorizedUpload, authorization document.RenditionAuthorization, resume *document.RenditionResumeHandle, checkpoint document.RenditionResumeCheckpoint) (document.RenditionResult, error) {
	if client == nil || client.client == nil {
		return document.RenditionResult{}, errors.New("docling: worker client is required")
	}
	fields := [][2]string{{"to_formats", "json"}, {"target_type", "inbody"}}
	if authorization.MaxProviderMarkdownBytes > 0 {
		fields = [][2]string{{"to_formats", "md"}, {"to_formats", "json"}, {"target_type", "inbody"}}
	}
	return client.client.renderWorker(ctx, upload, authorization, resume, checkpoint, 0, fields, func(run *rendering, task taskResponse, result doclingResult, _ int64) (document.RenditionResult, error) {
		return client.client.buildResult(run, task, result, 1, false)
	})
}

// RenderResumable retains only the initially verified ASR duration in its checkpoint.
func (client *WorkerASRClient) RenderResumable(ctx context.Context, upload document.AuthorizedUpload, authorization document.RenditionAuthorization, resume *document.RenditionResumeHandle, checkpoint document.RenditionResumeCheckpoint) (document.RenditionResult, error) {
	if client == nil || client.ASRClient == nil {
		return document.RenditionResult{}, errors.New("docling: worker ASR client is required")
	}
	if !providerutil.AllowsArtifact(authorization, document.EvidenceArtifactTranscript) {
		return document.RenditionResult{}, provider.Classified(document.RenditionErrorPolicyRejected, "worker transcript retention is required", nil)
	}
	var duration int64
	if resume == nil {
		if providerutil.IsNil(upload) {
			return document.RenditionResult{}, provider.Classified(document.RenditionErrorPolicyRejected, "worker source is required", nil)
		}
		var err error
		duration, err = client.inputDuration(upload, authorization)
		if err != nil {
			return document.RenditionResult{}, err
		}
		if duration > maxWorkerAudio.Milliseconds() {
			return document.RenditionResult{}, provider.Classified(document.RenditionErrorUnsupportedInput, "worker audio exceeds one hour", nil)
		}
	}
	return client.client.renderWorker(ctx, upload, authorization, resume, checkpoint, duration, [][2]string{{"from_formats", "audio"}, {"to_formats", "json"}, {"target_type", "inbody"}}, client.buildResult)
}

type workerResume struct {
	id, authorization, filenameSHA256 string
	started, accepted                 time.Time
	durationMS                        int64
	uploadSHA256                      string
	inputBytes                        int64
}

func (run *rendering) checkpointTask(id, fingerprint string, duration int64, checkpoint document.RenditionResumeCheckpoint) error {
	accepted := recordtime.Now().UTC()
	if err := run.operation.Check(); err != nil {
		return err
	}
	if run.workerProtocol {
		run.completed = accepted
	}
	if checkpoint == nil {
		return nil
	}
	handle := encodeWorkerResume(workerResume{id: id, authorization: fingerprint, started: run.started, accepted: accepted, filenameSHA256: run.expectedFilenameSHA256, durationMS: duration, uploadSHA256: run.uploadSHA256, inputBytes: run.inputBytes})
	return checkpoint(document.RenditionResumeHandle{Value: handle})
}

func encodeWorkerResume(value workerResume) string {
	handle := strings.Join([]string{"cw1", value.id, value.authorization, strconv.FormatInt(value.started.UnixNano(), 10), strconv.FormatInt(value.accepted.UnixNano(), 10), value.filenameSHA256, strconv.FormatInt(value.durationMS, 10)}, ".")
	if value.uploadSHA256 != "" {
		handle += "." + value.uploadSHA256 + "." + strconv.FormatInt(value.inputBytes, 10)
	}
	return handle
}
func parseTaskResume(value string, worker bool) (workerResume, error) {
	if len(value) > 512 {
		return workerResume{}, errors.New("worker handle exceeds bound")
	}
	parts := strings.Split(value, ".")
	if (len(parts) != 7 && (worker || len(parts) != 9)) || parts[0] != "cw1" || !workerHex(parts[2], 64) || !workerHex(parts[5], 64) {
		return workerResume{}, errors.New("worker handle identity is invalid")
	}
	if (worker && !workerHex(parts[1], 32)) || (!worker && providerutil.ValidateJobID(parts[1]) != nil) {
		return workerResume{}, errors.New("worker handle task ID is invalid")
	}
	numbers := make([]int64, 3)
	for i, index := range []int{3, 4, 6} {
		n, err := strconv.ParseInt(parts[index], 10, 64)
		if err != nil || strconv.FormatInt(n, 10) != parts[index] || n < 0 {
			return workerResume{}, errors.New("worker handle number is invalid")
		}
		numbers[i] = n
	}
	longest := maxNativeAudio
	if worker {
		longest = maxWorkerAudio
	}
	if numbers[0] <= 0 || numbers[1] < numbers[0] || numbers[2] > longest.Milliseconds() {
		return workerResume{}, errors.New("worker handle acceptance facts are invalid")
	}
	saved := workerResume{id: parts[1], authorization: parts[2], started: time.Unix(0, numbers[0]).UTC(), accepted: time.Unix(0, numbers[1]).UTC(), filenameSHA256: parts[5], durationMS: numbers[2]}
	if len(parts) == 9 {
		size, err := strconv.ParseInt(parts[8], 10, 64)
		if !workerHex(parts[7], 64) || err != nil || size <= 0 || strconv.FormatInt(size, 10) != parts[8] {
			return workerResume{}, errors.New("invalid decrypted upload")
		}
		saved.uploadSHA256, saved.inputBytes = parts[7], size
	}
	return saved, nil
}
func workerHex(value string, length int) bool {
	if len(value) != length {
		return false
	}
	for _, char := range value {
		if char >= '0' && char <= '9' || char >= 'a' && char <= 'f' {
			continue
		}
		return false
	}
	return true
}

func (client *Client) resumeRendering(ctx context.Context, upload document.AuthorizedUpload, authorization document.RenditionAuthorization, resume *document.RenditionResumeHandle, fingerprint string, worker bool) (*rendering, workerResume, error) {
	if !providerutil.IsNil(upload) {
		return nil, workerResume{}, provider.Classified(document.RenditionErrorPolicyRejected, "worker resume must not receive source", nil)
	}
	saved, err := parseTaskResume(resume.Value, worker)
	if err != nil {
		if !worker {
			return nil, workerResume{}, provider.Classified(document.RenditionErrorPolicyRejected, "invalid Docling task handle", err)
		}
		return nil, workerResume{}, provider.Classified(document.RenditionErrorUnknownJob, "worker handle is invalid", err)
	}
	start, startErr := time.Parse(providerutil.TimestampForm, authorization.AuthorizedAt)
	expiry, expiryErr := time.Parse(providerutil.TimestampForm, authorization.ExpiresAt)
	timed := authorization.MediaFamily == mediaFamilyAudio || authorization.MediaFamily == mediaFamilyVideo
	if saved.authorization != fingerprint || startErr != nil || expiryErr != nil || saved.started.Before(start) || !saved.accepted.Before(expiry) || timed != (saved.durationMS > 0) {
		return nil, workerResume{}, provider.Classified(document.RenditionErrorPolicyRejected, "worker resume authority changed", nil)
	}
	// These are the original adapter's acceptance facts, not a reconstructed capability.
	run := &rendering{operation: providerutil.NewResumedOperation(ctx, provider, client.totalTimeout), authorization: authorization, metadata: document.AuthorizedUploadMetadata{SHA256: authorization.SourceSHA256, ByteLength: authorization.SourceBytes, MediaType: authorization.MediaType, MediaFamily: authorization.MediaFamily, InputKind: authorization.InputKind}, started: saved.started, completed: saved.accepted, inputBytes: authorization.SourceBytes, expectedFilenameSHA256: saved.filenameSHA256, includeMarkdown: client.descriptor.ReturnsMarkdown && authorization.MaxProviderMarkdownBytes > 0, workerProtocol: worker}
	if saved.uploadSHA256 != "" {
		run.uploadSHA256, run.inputBytes = saved.uploadSHA256, saved.inputBytes
	}
	return run, saved, nil
}

// boundResume limits a resumed native wait as a first run was limited, by
// total_timeout and the upload authorization window, counted from when Docling
// accepted the task. An overdue task gets one check for a finished result, with
// its status request and download each limited by request_timeout alone.
func (client *Client) boundResume(ctx context.Context, run *rendering, accepted time.Time) *Client {
	// resumeRendering has already parsed both times.
	start, _ := time.Parse(providerutil.TimestampForm, run.authorization.AuthorizedAt)
	expiry, _ := time.Parse(providerutil.TimestampForm, run.authorization.ExpiresAt)
	bound := min(client.totalTimeout, expiry.Sub(start))
	left := bound - recordtime.Now().Sub(accepted)
	if left <= client.pollInterval {
		once := *client
		once.maxPollAttempts, once.pollInterval = 1, 0
		client, left = &once, 0 // no total limit
	}
	run.operation.Cancel()
	run.operation = providerutil.NewResumedOperation(ctx, provider, left)
	return client
}

type workerResultBuilder func(*rendering, taskResponse, doclingResult, int64) (document.RenditionResult, error)

func (client *Client) renderWorker(ctx context.Context, upload document.AuthorizedUpload, authorization document.RenditionAuthorization, resume *document.RenditionResumeHandle, checkpoint document.RenditionResumeCheckpoint, duration int64, fields [][2]string, build workerResultBuilder) (document.RenditionResult, error) {
	fingerprint, err := authorization.Fingerprint()
	if err != nil {
		return document.RenditionResult{}, provider.Classified(document.RenditionErrorPolicyRejected, "worker authority is invalid", err)
	}
	if authorization.ProviderID != client.descriptor.ID || authorization.DescriptorFingerprint != client.descriptor.Fingerprint || authorization.PolicyFingerprint != client.descriptor.PolicyFingerprint {
		return document.RenditionResult{}, provider.Classified(document.RenditionErrorPolicyRejected, "worker authority differs from descriptor", nil)
	}
	var run *rendering
	var task taskResponse
	checkpointed := resume != nil
	if resume != nil {
		var saved workerResume
		run, saved, err = client.resumeRendering(ctx, upload, authorization, resume, fingerprint, true)
		if err != nil {
			return document.RenditionResult{}, err
		}
		duration = saved.durationMS
		task = taskResponse{id: saved.id, status: "pending"}
	} else {
		if providerutil.IsNil(upload) {
			return document.RenditionResult{}, provider.Classified(document.RenditionErrorPolicyRejected, "worker source is required", nil)
		}
		if _, encrypted := document.UploadPDFPassword(upload); encrypted {
			return document.RenditionResult{}, provider.Classified(document.RenditionErrorUnsupportedInput, "worker pilot excludes password-decrypted PDFs", nil)
		}
		metadata := upload.Metadata()
		if !authorization.DiscloseFilename {
			metadata.Filename = ""
		}
		key, err := workerSubmissionKey(metadata, authorization, fields)
		if err != nil {
			return document.RenditionResult{}, provider.Classified(document.RenditionErrorPolicyRejected, "worker request identity is invalid", err)
		}
		run, err = client.newRendering(ctx, metadata, authorization)
		if err != nil {
			return document.RenditionResult{}, err
		}
		run.workerProtocol = true
		found, exists, lookupErr := client.lookupWorker(ctx, run, key)
		if lookupErr != nil {
			run.operation.Cancel()
			return document.RenditionResult{}, lookupErr
		}
		if exists && found.status == "failure" {
			if !found.retryable {
				run.operation.Cancel()
				return document.RenditionResult{}, taskStatusError(found.status)
			}
			exists = false
		}
		if !exists {
			if err := client.readyWorker(ctx, run); err != nil {
				run.operation.Cancel()
				return document.RenditionResult{}, err
			}
		}
		if err := client.readSource(run, upload); err != nil {
			run.operation.Cancel()
			return document.RenditionResult{}, err
		}
		if run.metadata.Filename == "" {
			run.metadata.Filename = workerFilename(metadata.MediaType)
		}
		if exists {
			task = found
		} else {
			run.headers = map[string]string{"Idempotency-Key": key, document.WorkerSourceSHA256Header: metadata.SHA256}
			task, err = client.submit(run, fields)
			if err != nil {
				run.operation.Cancel()
				clear(run.source)
				if classified, ok := errors.AsType[*document.RenditionProviderError](err); ok && classified.Code() == document.RenditionErrorAmbiguousSubmission {
					return document.RenditionResult{}, provider.Classified(document.RenditionErrorTransient, "worker submission can be reconciled by key", err)
				}
				return document.RenditionResult{}, err
			}
		}
		if err := run.checkpointTask(task.id, fingerprint, duration, checkpoint); err != nil {
			run.operation.Cancel()
			clear(run.source)
			return document.RenditionResult{}, err
		}
		checkpointed = checkpoint != nil
	}
	defer run.operation.Cancel()
	defer clear(run.source)
	task, err = client.awaitTask(run, task)
	if err != nil {
		if checkpointed && errors.Is(err, errWorkerCredentials) {
			return document.RenditionResult{}, provider.Classified(document.RenditionErrorTransient, "worker credentials can be corrected", err)
		}
		if checkpointed && task.retryable {
			return document.RenditionResult{}, provider.Malformed("worker task can be retried", document.ErrWorkerRetainedTaskFailed)
		}
		return document.RenditionResult{}, err
	}
	result, err := client.awaitResult(run, task.id)
	if err != nil {
		if checkpointed && errors.Is(err, errWorkerCredentials) {
			return document.RenditionResult{}, provider.Classified(document.RenditionErrorTransient, "worker credentials can be corrected", err)
		}
		return document.RenditionResult{}, err
	}
	if task.status == "success" && result.status == "success" && len(result.errors) > 0 {
		return document.RenditionResult{}, provider.Malformed("worker successful result contains errors", nil)
	}
	if authorization.DiscloseFilename && providerutil.SHA256Hex([]byte(result.filename)) != run.expectedFilenameSHA256 {
		return document.RenditionResult{}, provider.Classified(document.RenditionErrorPolicyRejected, "worker result filename differs from source", nil)
	}
	return build(run, task, result, duration)
}
func (client *Client) workerRequest(ctx context.Context, run *rendering, request providerutil.Request) (providerutil.Response, error) {
	if err := ctx.Err(); err != nil {
		return providerutil.Response{}, err
	}
	response, err := client.executor.Do(run.operation, &run.usage, request)
	if err != nil {
		return response, workerResponseError(run, request.Stage, response, err)
	}
	return response, validateWorkerResponse(run, response)
}
func validateWorkerResponse(run *rendering, response providerutil.Response) error {
	if run.workerProtocol && (len(response.Header.Values(document.WorkerProtocolHeader)) != 1 || response.Header.Get(document.WorkerProtocolHeader) != document.WorkerContract) {
		return provider.Classified(document.RenditionErrorPolicyRejected, "endpoint does not speak the durable worker protocol", nil)
	}
	return nil
}

var errWorkerCredentials = errors.New("worker credentials rejected")

func workerResponseError(run *rendering, stage providerutil.Stage, response providerutil.Response, err error) error {
	if run.workerProtocol && validateWorkerResponse(run, response) == nil {
		if response.Status == http.StatusUnauthorized {
			return provider.Classified(document.RenditionErrorTransient, "worker credentials can be corrected", errors.Join(errWorkerCredentials, err))
		}
		if stage == providerutil.StageSubmission && response.Status == http.StatusRequestEntityTooLarge {
			return provider.Classified(document.RenditionErrorTransient, "worker source limit can be corrected", err)
		}
	}
	return err
}

func doclingStatusError(run *rendering, stage providerutil.Stage, response providerutil.Response) error {
	err := provider.StatusError(stage, response.Status, response.RetryAfter, nil)
	return workerResponseError(run, stage, response, err)
}
func (client *Client) lookupWorker(ctx context.Context, run *rendering, key string) (taskResponse, bool, error) {
	response, err := client.workerRequest(ctx, run, providerutil.Request{Stage: providerutil.StageJob, Method: http.MethodGet, Path: document.WorkerLookupPath + key, MaxResponseBytes: 16 << 10})
	if response.Status == http.StatusNotFound && validateWorkerResponse(run, response) == nil {
		if checkErr := run.operation.Check(); checkErr != nil {
			return taskResponse{}, false, checkErr
		}
		return taskResponse{}, false, nil
	}
	if err != nil {
		return taskResponse{}, false, err
	}
	if response.Status != 200 {
		return taskResponse{}, false, doclingStatusError(run, providerutil.StageJob, response)
	}
	task, err := parseTaskForProtocol(response.Body, true)
	if err != nil {
		return taskResponse{}, false, provider.Malformed("worker lookup is invalid", err)
	}
	return task, true, nil
}

func (client *Client) readyWorker(ctx context.Context, run *rendering) error {
	response, err := client.workerRequest(ctx, run, providerutil.Request{Stage: providerutil.StageJob, Method: http.MethodGet, Path: document.WorkerReadyPath, MaxResponseBytes: 4096})
	if err != nil {
		return err
	}
	if response.Status != 200 {
		return doclingStatusError(run, providerutil.StageJob, response)
	}
	var ready struct {
		Protocol string `json:"protocol"`
	}
	if err := json.Unmarshal(response.Body, &ready); err != nil || ready.Protocol != document.WorkerContract {
		return provider.Malformed("worker readiness contract differs", err)
	}
	return nil
}
func workerFilename(mediaType string) string {
	extensions := map[string]string{"application/pdf": ".pdf", "application/vnd.openxmlformats-officedocument.presentationml.presentation": ".pptx", "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet": ".xlsx", "image/png": ".png", "image/jpeg": ".jpg", "audio/wav": ".wav", "audio/mpeg": ".mp3"}
	return "document" + extensions[mediaType]
}
