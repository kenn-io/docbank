package main

import "go.kenn.io/docbank/document"

const (
	// Contract identifies authenticated, idempotent uploaded-file processing.
	Contract = document.WorkerContract
	// ProviderID distinguishes replay-safe worker jobs from native Docling tasks.
	ProviderID = document.WorkerProviderID
	// DocumentAdapter identifies the worker's document evidence policy.
	DocumentAdapter = document.WorkerDocumentAdapter
	// ASRAdapter identifies the worker's qualified audio transcription policy.
	ASRAdapter = document.WorkerASRAdapter
	// ProtocolHeader must be present on every authenticated worker response.
	ProtocolHeader = document.WorkerProtocolHeader
	// BackendHopHeader prevents recursive forwarding through worker gateways.
	BackendHopHeader = document.WorkerBackendHopHeader
	// SourceSHA256Header binds accepted bytes to the client-verified digest.
	SourceSHA256Header = document.WorkerSourceSHA256Header
	// SubmitPath accepts exactly one fixed-format multipart source.
	SubmitPath = document.WorkerSubmitPath
	// PollPath prefixes the issued task identifier.
	PollPath = document.WorkerPollPath
	// ResultPath prefixes the issued task identifier for repeatable retrieval.
	ResultPath = document.WorkerResultPath
	// LookupPath recovers an accepted task before new-work readiness checks.
	LookupPath = document.WorkerLookupPath
	// ReadyPath reports readiness for previously unseen request keys.
	ReadyPath = document.WorkerReadyPath
)
