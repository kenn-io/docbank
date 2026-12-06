package document

import "errors"

// ErrWorkerRetainedTaskFailed identifies a gateway task that a user can resubmit.
var ErrWorkerRetainedTaskFailed = errors.New("retained worker task can be retried")

const (
	// WorkerContract identifies authenticated, idempotent uploaded-file processing.
	WorkerContract = "docbank-conversion-worker/v1"
	// WorkerProviderID distinguishes replay-safe worker jobs from native Docling tasks.
	WorkerProviderID = "docbank.conversion-worker-v1"
	// WorkerDocumentAdapter identifies the worker's document evidence policy.
	WorkerDocumentAdapter = "docbank-worker-document/v1"
	// WorkerASRAdapter identifies the worker's qualified audio transcription policy.
	WorkerASRAdapter = "docbank-worker-asr/v1"
	// WorkerProtocolHeader must be present on every authenticated worker response.
	WorkerProtocolHeader = "X-Docbank-Worker-Protocol"
	// WorkerBackendHopHeader prevents recursive forwarding through worker gateways.
	WorkerBackendHopHeader = "X-Docbank-Worker-Backend-Hop"
	// WorkerSourceSHA256Header binds accepted bytes to the client-verified digest.
	WorkerSourceSHA256Header = "X-Docbank-Source-Sha256"
	// WorkerSubmitPath accepts exactly one fixed-format multipart source.
	WorkerSubmitPath = "/v1/convert/file/async"
	// WorkerPollPath prefixes the issued task identifier.
	WorkerPollPath = "/v1/status/poll/"
	// WorkerResultPath prefixes the issued task identifier for repeatable retrieval.
	WorkerResultPath = "/v1/result/"
	// WorkerLookupPath recovers an accepted task before new-work readiness checks.
	WorkerLookupPath = "/v1/jobs/by-key/"
	// WorkerReadyPath reports readiness for previously unseen request keys.
	WorkerReadyPath = "/ready"
)
