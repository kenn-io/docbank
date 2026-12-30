package api

import (
	"bytes"
	"encoding/json/v2"
	"errors"
	"strings"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/backupapp"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/ingest"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/vaultrecord"
)

const (
	openAPIStringType   = "string"
	openAPIBinaryFormat = "binary"
	openAPIUUIDFormat   = "uuid"
)
const openAPIQueryLocation = "query"
const openAPIPathLocation = "path"

const (
	// BlobHashHeader carries docbank's canonical lowercase SHA-256 identity.
	BlobHashHeader = "X-Docbank-Blob-Hash"
	// BlobSizeHeader carries the catalog's expected raw byte length. Content
	// streams use it instead of Content-Length so HTTP/1.1 can carry a digest
	// trailer computed while streaming without a second physical read.
	BlobSizeHeader = "X-Docbank-Blob-Size"
	// ContentVersionHeader carries the stable version identity whose immutable
	// bytes are being streamed.
	ContentVersionHeader        = "X-Docbank-Content-Version"
	RenditionAttachmentHeader   = "X-Docbank-Rendition-Attachment"
	RenditionBuildHeader        = "X-Docbank-Rendition-Build"
	RenditionArtifactHeader     = "X-Docbank-Rendition-Artifact"
	RenditionProfileHeader      = "X-Docbank-Rendition-Profile"
	RenditionCompletenessHeader = "X-Docbank-Rendition-Completeness"
	RenditionWarningsHeader     = "X-Docbank-Rendition-Warnings"
)

// ProcessingSelector binds provider work to one exact immutable document
// version and one named deployment profile.
type ProcessingSelector struct {
	NodeID           int64  `json:"node_id" minimum:"1"`
	ContentVersionID string `json:"content_version_id" format:"uuid"`
	Profile          string `json:"profile" minLength:"1" maxLength:"128" pattern:"^[a-z][a-z0-9_-]*$"`
}

// ProcessingProfileSummary is one executable or configured deployment profile.
type ProcessingProfileSummary struct {
	Name                   string   `json:"name"`
	Fingerprint            string   `json:"fingerprint" pattern:"^[0-9a-f]{64}$"`
	Rendition              bool     `json:"rendition"`
	TextSkipsPDFs          bool     `json:"text_skips_pdfs,omitzero" doc:"The profile has no text reader that can read PDFs"`
	PDFSkippingBindings    []string `json:"pdf_skipping_bindings,omitzero" doc:"Embedding bindings that never see a PDF"`
	EmbeddingBindings      []string `json:"embedding_bindings"`
	QueryEmbeddingBindings []string `json:"query_embedding_bindings"`
	RerankingAvailable     bool     `json:"reranking_available,omitzero"`

	MediaFallbackBindings map[string]string `json:"media_fallback_bindings,omitzero"`
}

type ProcessingPlanRequest struct {
	Selector ProcessingSelector `json:"selector"`
}

type ProcessingFlowHop struct {
	Capability        string                      `json:"capability"`
	ProviderID        string                      `json:"provider_id"`
	TrustBoundary     string                      `json:"trust_boundary"`
	InputClasses      []string                    `json:"input_classes"`
	DiscloseFilename  bool                        `json:"disclose_filename"`
	Filename          string                      `json:"filename,omitzero"`
	RuntimeDisclosure ProcessingRuntimeDisclosure `json:"runtime_disclosure"`
}

type ProcessingRuntimeDisclosure struct {
	ImmediateProcessor    string   `json:"immediate_processor" minLength:"1" maxLength:"1024"`
	UltimateProcessor     string   `json:"ultimate_processor" minLength:"1" maxLength:"1024"`
	Endpoint              string   `json:"endpoint" minLength:"1" maxLength:"1024"`
	Deployment            string   `json:"deployment" minLength:"1" maxLength:"1024"`
	Model                 string   `json:"model,omitzero" maxLength:"1024"`
	ModelRevision         string   `json:"model_revision,omitzero" maxLength:"1024"`
	VectorSpace           string   `json:"vector_space,omitzero" maxLength:"1024"`
	MetadataClasses       []string `json:"metadata_classes" maxItems:"64" uniqueItems:"true"`
	RetainedArtifactRoles []string `json:"retained_artifact_roles" maxItems:"64" uniqueItems:"true"`
}

type ProcessingEstimate struct {
	SourceBytes   int64  `json:"source_bytes" minimum:"0"`
	ProviderCalls int    `json:"provider_calls" minimum:"0"`
	VectorSpaces  int    `json:"vector_spaces" minimum:"0"`
	Scope         string `json:"scope,omitzero" maxLength:"256" doc:"Work beyond the selected source that consent starts."`
}

// ProcessingPlan is the complete reviewed disclosure. Its fingerprint must
// be supplied unchanged when starting work.
type ProcessingPlan struct {
	Fingerprint        string              `json:"fingerprint" pattern:"^[0-9a-f]{64}$"`
	VaultUID           string              `json:"vault_uid" format:"uuid"`
	Selector           ProcessingSelector  `json:"selector"`
	ProfileFingerprint string              `json:"profile_fingerprint" pattern:"^[0-9a-f]{64}$"`
	Flow               []ProcessingFlowHop `json:"flow"`
	DisclosedClasses   []string            `json:"disclosed_classes"`
	RetainedClasses    []string            `json:"retained_classes"`
	Estimate           ProcessingEstimate  `json:"estimate"`
	ConsentRequired    bool                `json:"consent_required"`
	ConsentState       string              `json:"consent_state" enum:"active,required,expired,revoked"`
	BackupConsequence  string              `json:"backup_consequence"`
	// RenditionIneligibleReason is set when local inspection refuses to send
	// this source to the rendition provider; starting the plan then fails.
	RenditionIneligibleReason string                     `json:"rendition_ineligible_reason,omitzero"`
	FailureCharacters         int                        `json:"failure_characters,omitzero" minimum:"0"`
	FailureCharacterLimit     int                        `json:"failure_character_limit,omitzero" minimum:"0"`
	WatchEmbeddingConsent     *WatchEmbeddingConsentPlan `json:"watch_embedding_consent,omitzero"`
}

type WatchEmbeddingConsentPlan struct {
	Fingerprint string `json:"fingerprint" pattern:"^[0-9a-f]{64}$"`
	State       string `json:"state" enum:"active,required,expired,revoked"`
	Scope       string `json:"scope"`
}

type StartProcessingRequest struct {
	AllowOfficeExternalReferences bool               `json:"allow_office_external_references,omitzero" doc:"Process this version with external Office relationships that the converter may follow. Requires separate provider consent."`
	Selector                      ProcessingSelector `json:"selector"`
	PlanFingerprint               string             `json:"plan_fingerprint" pattern:"^[0-9a-f]{64}$"`
	Consent                       bool               `json:"consent"`
	PDFPassword                   string             `json:"pdf_password,omitempty" maxLength:"1024"`
	RetryUnknownOutcome           bool               `json:"retry_unknown_outcome,omitzero" doc:"A person asks to upload again if an earlier upload's outcome is unknown. The provider may process the file twice."`
}

type ProcessingConsentGrantRequest struct {
	Selector        ProcessingSelector `json:"selector"`
	PlanFingerprint string             `json:"plan_fingerprint" pattern:"^[0-9a-f]{64}$"`
	ExpiresAt       string             `json:"expires_at,omitzero" format:"date-time"`
	WatchEmbeddings bool               `json:"watch_embeddings,omitzero" doc:"Grant automatic watch text-chunk embedding consent using the watch embedding consent fingerprint."`
}

type ProcessingConsentGrant struct {
	PlanFingerprint    string `json:"plan_fingerprint" pattern:"^[0-9a-f]{64}$"`
	ProfileFingerprint string `json:"profile_fingerprint" pattern:"^[0-9a-f]{64}$"`
	ExpiresAt          string `json:"expires_at,omitzero" format:"date-time"`
	WatchEmbeddings    bool   `json:"watch_embeddings,omitzero"`
}

type ProcessingConsentRevocation struct {
	RevokedAt string `json:"revoked_at" format:"date-time"`
}

type DerivativePurgePlanRequest struct {
	ContentVersionIDs []string `json:"content_version_ids,omitzero" maxItems:"1000" uniqueItems:"true" format:"uuid" pattern:"^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$"`
	AttachmentIDs     []string `json:"attachment_ids,omitzero" maxItems:"1000" uniqueItems:"true"`
	BuildIDs          []string `json:"build_ids,omitzero" maxItems:"1000" uniqueItems:"true"`
	All               bool     `json:"all,omitzero"`
}

type DerivativePurgePlan struct {
	Fingerprint                    string   `json:"fingerprint" pattern:"^[0-9a-f]{64}$"`
	VaultUID                       string   `json:"vault_uid" format:"uuid"`
	ContentVersionIDs              []string `json:"content_version_ids"`
	AttachmentIDs                  []string `json:"attachment_ids"`
	BuildIDs                       []string `json:"build_ids"`
	All                            bool     `json:"all"`
	ImmutableBackupCopiesUntouched bool     `json:"immutable_backup_copies_untouched"`
}

type DerivativePurgeJobRequest struct {
	ContentVersionIDs []string `json:"content_version_ids,omitzero" maxItems:"1000" uniqueItems:"true" format:"uuid" pattern:"^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$"`
	AttachmentIDs     []string `json:"attachment_ids,omitzero" maxItems:"1000" uniqueItems:"true"`
	BuildIDs          []string `json:"build_ids,omitzero" maxItems:"1000" uniqueItems:"true"`
	All               bool     `json:"all,omitzero"`
	PlanFingerprint   string   `json:"plan_fingerprint" pattern:"^[0-9a-f]{64}$"`
}

type DerivativePurgeReceipt struct {
	Outcome                          string `json:"outcome" enum:"completed,partial,deferred"`
	ID                               string `json:"id" pattern:"^[0-9a-f]{64}$"`
	PlanFingerprint                  string `json:"plan_fingerprint" pattern:"^[0-9a-f]{64}$"`
	RemovedHeads                     int    `json:"removed_heads" minimum:"0"`
	RemovedAttachments               int    `json:"removed_attachments" minimum:"0"`
	RemovedBuilds                    int    `json:"removed_builds" minimum:"0"`
	RemovedArtifacts                 int    `json:"removed_artifacts" minimum:"0"`
	RemovedLexicalSegments           int    `json:"removed_lexical_segments" minimum:"0"`
	RemovedEmbeddingHeads            int    `json:"removed_embedding_heads" minimum:"0"`
	RemovedEmbeddingSets             int    `json:"removed_embedding_sets" minimum:"0"`
	PhysicalDerivativeBlobsReclaimed int    `json:"physical_derivative_blobs_reclaimed" minimum:"0"`
	ReclaimedFiles                   int    `json:"reclaimed_files" minimum:"0"`
	ImmutableBackupCopiesUntouched   bool   `json:"immutable_backup_copies_untouched"`
}

type DerivativePurgeEvent struct {
	Error    *Error                  `json:"error,omitzero"`
	Sequence int                     `json:"sequence" minimum:"1" maximum:"1"`
	Type     string                  `json:"type" enum:"result"`
	Receipt  *DerivativePurgeReceipt `json:"receipt"`
	Terminal bool                    `json:"terminal"`
}

type ProcessingJob struct {
	ID                 string   `json:"id" pattern:"^[0-9a-f]{64}$"`
	RenditionJobID     string   `json:"rendition_job_id,omitzero" pattern:"^[0-9a-f]{64}$"`
	AttachmentID       string   `json:"attachment_id,omitzero" pattern:"^[0-9a-f]{64}$"`
	EmbeddingJobIDs    []string `json:"embedding_job_ids"`
	ProfileFingerprint string   `json:"profile_fingerprint" pattern:"^[0-9a-f]{64}$"`
	ContentVersionID   string   `json:"content_version_id" format:"uuid"`
}

type ProcessingStatus struct {
	ReusedRows        int      `json:"reused_rows" minimum:"0"`
	ProviderCalls     int      `json:"provider_calls" minimum:"0" doc:"Embedding provider invocations (batches), not HTTP requests."`
	JobID             string   `json:"job_id" pattern:"^[0-9a-f]{64}$"`
	State             string   `json:"state"`
	Phase             string   `json:"phase"`
	FailureCode       string   `json:"failure_code,omitzero"`
	EmbeddingJobIDs   []string `json:"embedding_job_ids"`
	CompletedBindings int      `json:"completed_bindings" minimum:"0"`
	// Both are set when the text exceeded the profile's max_document_chars
	// or max_transcript_chars.
	FailureCharacters     int `json:"failure_characters,omitzero" minimum:"0"`
	FailureCharacterLimit int `json:"failure_character_limit,omitzero" minimum:"0"`
}

// RenditionSelectorRequest reads the active rendition for one exact source
// selector without requiring callers to discover its attachment identity.
type RenditionSelectorRequest struct {
	Selector ProcessingSelector `json:"selector"`
	MaxBytes int64              `json:"max_bytes" minimum:"1" maximum:"67108864"`
}

// ProcessingJobEvent is one bounded NDJSON event. A successful stream contains
// one job event followed by one terminal status or status-read error event.
type ProcessingJobEvent struct {
	Sequence int               `json:"sequence" minimum:"1" maximum:"2"`
	Type     string            `json:"type" enum:"job,status,error"`
	Job      *ProcessingJob    `json:"job,omitzero"`
	Status   *ProcessingStatus `json:"status,omitzero"`
	Error    *Error            `json:"error,omitzero"`
	Terminal bool              `json:"terminal,omitzero"`
}

type DocumentSourceFence struct {
	VaultUID          string   `json:"vault_uid" format:"uuid"`
	ContentVersionIDs []string `json:"content_version_ids" minItems:"1" maxItems:"4096" uniqueItems:"true"`
}

type CoverageClass struct {
	Name                      string `json:"name"`
	Required                  bool   `json:"required"`
	State                     string `json:"state"`
	Complete                  int    `json:"complete" minimum:"0"`
	Unavailable               int    `json:"unavailable" minimum:"0"`
	Stale                     int    `json:"stale" minimum:"0"`
	Ineligible                int    `json:"ineligible" minimum:"0"`
	Rebuilding                int    `json:"rebuilding" minimum:"0"`
	PreviousGenerationServing int    `json:"previous_generation_serving" minimum:"0"`
	Total                     int    `json:"total" minimum:"0"`
}

type PageTextGap struct {
	ContentVersionID string `json:"content_version_id" format:"uuid"`
	Pages            []int  `json:"pages"`
}

type CoverageReport struct {
	VaultUID                string          `json:"vault_uid" format:"uuid"`
	ProfileFingerprint      string          `json:"profile_fingerprint" pattern:"^[0-9a-f]{64}$"`
	State                   string          `json:"state"`
	Renditions              CoverageClass   `json:"renditions"`
	Embeddings              []CoverageClass `json:"embeddings"`
	PagesWithoutText        []PageTextGap   `json:"pages_without_text,omitzero"`
	PageCoverage            string          `json:"page_coverage,omitempty" enum:"partial"`
	PageCoverageUnavailable bool            `json:"page_coverage_unavailable,omitzero"`
}

type DocumentSearchScope struct {
	Kind    string                      `json:"kind" enum:"all_live"`
	Filters *DocumentSourceFenceFilters `json:"filters,omitzero"`
}

type DocumentSearchRequest struct {
	AsOf string `json:"as_of,omitzero" format:"date" maxLength:"10"`

	Scope        *DocumentSearchScope `json:"scope,omitzero"`
	MediaSources MediaSearchSources   `json:"media_sources,omitzero" minItems:"1" maxItems:"4096" nullable:"false"`
	Query        string               `json:"query" minLength:"1" maxLength:"8192"`
	Mode         string               `json:"mode" enum:"auto,lexical,semantic,hybrid"`
	Limit        int                  `json:"limit,omitzero" minimum:"1" maximum:"100"`
	Profile      string               `json:"profile" minLength:"1" maxLength:"128" pattern:"^[a-z][a-z0-9_-]*$"`
	BindingID    string               `json:"binding_id,omitzero" maxLength:"128"`
	Fence        DocumentSourceFence  `json:"fence,omitzero"`

	Explain      bool `json:"explain,omitzero"`
	Rerank       bool `json:"rerank,omitzero"`
	ContentFirst bool `json:"content_first,omitzero"`
}

type DocumentSimilarRequest struct {
	Selector  ProcessingSelector  `json:"selector"`
	BindingID string              `json:"binding_id,omitzero" maxLength:"128"`
	Limit     int                 `json:"limit,omitzero" minimum:"1" maximum:"100"`
	Fence     DocumentSourceFence `json:"fence"`
}

type DocumentSimilarSource struct {
	NodeID           int64  `json:"node_id" minimum:"1"`
	ContentVersionID string `json:"content_version_id" format:"uuid"`
}

type DocumentMissingCoverage struct {
	Kind               string `json:"kind" enum:"embedding"`
	BindingID          string `json:"binding_id" minLength:"1" maxLength:"128"`
	ProfileFingerprint string `json:"profile_fingerprint" pattern:"^[0-9a-f]{64}$"`
	ContentVersionID   string `json:"content_version_id" format:"uuid"`
}

type DocumentSimilarResult struct {
	VaultUID         string                      `json:"vault_uid" format:"uuid"`
	NodeID           int64                       `json:"node_id" minimum:"1"`
	ContentVersionID string                      `json:"content_version_id" format:"uuid"`
	Rank             int                         `json:"rank" minimum:"1"`
	Score            float64                     `json:"score"`
	Path             string                      `json:"path" minLength:"2" maxLength:"16384" pattern:"^/"`
	BlobHash         string                      `json:"blob_hash" pattern:"^[0-9a-f]{64}$"`
	DuplicateCount   int                         `json:"duplicate_count" minimum:"0"`
	Evidence         []DocumentEvidenceReference `json:"evidence"`
}

type DocumentSimilarReport struct {
	State           string                   `json:"state" enum:"ready,unavailable"`
	Source          DocumentSimilarSource    `json:"source"`
	BindingID       string                   `json:"binding_id" minLength:"1" maxLength:"128"`
	MissingCoverage *DocumentMissingCoverage `json:"missing_coverage,omitzero"`
	Coverage        DocumentSearchCoverage   `json:"coverage"`
	Results         []DocumentSimilarResult  `json:"results"`
	Truncated       bool                     `json:"truncated"`
}

// MediaTimeSpan identifies one exact half-open interval in retained media.
type MediaTimeSpan struct {
	StartMS int64 `json:"start_ms" minimum:"0"`
	EndMS   int64 `json:"end_ms" minimum:"1"`
}

// DocumentSearchValidationRequest validates search semantics when an exact
// resolved source fence is empty and therefore must not be searched.
type DocumentSearchValidationRequest struct {
	Query     string `json:"query" minLength:"1" maxLength:"8192"`
	Mode      string `json:"mode" enum:"auto,lexical,semantic,hybrid"`
	Limit     int    `json:"limit,omitzero" minimum:"1" maximum:"100"`
	Profile   string `json:"profile" minLength:"1" maxLength:"128" pattern:"^[a-z][a-z0-9_-]*$"`
	BindingID string `json:"binding_id,omitzero" maxLength:"128"`

	Explain      bool `json:"explain,omitzero"`
	Rerank       bool `json:"rerank,omitzero"`
	ContentFirst bool `json:"content_first,omitzero"`
}

type DocumentSearchValidation struct {
	Valid bool `json:"valid"`
}

type DocumentEvidenceReference struct {
	MediaSources           []DocumentMediaSource `json:"media_sources,omitzero"`
	Kind                   string                `json:"kind"`
	BuildID                string                `json:"build_id,omitzero"`
	SegmentID              string                `json:"segment_id,omitzero"`
	VectorSpaceID          string                `json:"vector_space_id,omitzero"`
	EmbeddingSetID         string                `json:"embedding_set_id,omitzero"`
	InputGenerationID      string                `json:"input_generation_id,omitzero"`
	InputID                string                `json:"input_id,omitzero"`
	InputKind              string                `json:"input_kind,omitzero"`
	SourceManifestChecksum string                `json:"source_manifest_checksum,omitzero"`
	TimeSpan               *MediaTimeSpan        `json:"time_span,omitzero"`
}

type DocumentMediaSource struct {
	SourceID         string `json:"source_id" minLength:"1" maxLength:"256"`
	SourceVersionID  string `json:"source_version_id" minLength:"1" maxLength:"256"`
	ContentVersionID string `json:"content_version_id" format:"uuid"`
}

type MediaSearchSources []DocumentMediaSourceSelector

func (sources *MediaSearchSources) UnmarshalJSON(raw []byte) error {
	if bytes.Equal(raw, []byte("null")) {
		return errors.New("media sources must be an array")
	}
	return json.Unmarshal(raw, (*[]DocumentMediaSourceSelector)(sources))
}

type MediaSearchInputIDs []string

func (ids *MediaSearchInputIDs) UnmarshalJSON(raw []byte) error {
	if bytes.Equal(raw, []byte("null")) {
		return errors.New("supplied input IDs must be an array")
	}
	return json.Unmarshal(raw, (*[]string)(ids))
}

type DocumentMediaSourceSelector struct {
	SourceID         string              `json:"source_id" minLength:"1" maxLength:"256"`
	SourceVersionID  string              `json:"source_version_id" minLength:"1" maxLength:"256"`
	ContentVersionID string              `json:"content_version_id" format:"uuid"`
	SuppliedInputIDs MediaSearchInputIDs `json:"supplied_input_ids,omitzero" maxItems:"64" nullable:"false" pattern:"^[0-9a-f]{64}$"`
}

type DocumentSearchTrace struct {
	Code  string `json:"code"`
	Count int    `json:"count" minimum:"0"`
}

type DocumentResultValidity struct {
	State         string                      `json:"state" enum:"current,superseded,expired,not_yet_effective"`
	SupersededBy  []DocumentValiditySuccessor `json:"superseded_by" maxItems:"16"`
	EffectiveFrom string                      `json:"effective_from,omitzero" format:"date"`
	EffectiveTo   string                      `json:"effective_to,omitzero" format:"date"`
}

// Reason says why a search result is out of force, or "" when it is in force.
func (v *DocumentResultValidity) Reason() string {
	if v == nil {
		return ""
	}
	switch v.State {
	case "expired":
		return "expired"
	case "not_yet_effective":
		return "not yet effective"
	case "superseded":
		names := []string{}
		for _, next := range v.SupersededBy {
			names = append(names, next.Path)
		}
		return "superseded by " + strings.Join(names, ", ")
	}
	return ""
}

type DocumentValiditySuccessor struct {
	NodeID        int64  `json:"node_id" minimum:"1"`
	Path          string `json:"path" minLength:"2" maxLength:"16384" pattern:"^/"`
	EffectiveFrom string `json:"effective_from,omitzero" format:"date"`
}

type DocumentSearchResult struct {
	Validity         *DocumentResultValidity     `json:"validity,omitzero"`
	VaultUID         string                      `json:"vault_uid" format:"uuid"`
	NodeID           int64                       `json:"node_id" minimum:"1"`
	ContentVersionID string                      `json:"content_version_id" format:"uuid"`
	Rank             int                         `json:"rank" minimum:"1"`
	Score            float64                     `json:"score"`
	RerankRelevance  *float64                    `json:"rerank_relevance,omitzero"`
	Path             string                      `json:"path" minLength:"2" maxLength:"16384" pattern:"^/"`
	Excerpt          string                      `json:"excerpt,omitzero" maxLength:"512"`
	LexicalRank      int                         `json:"lexical_rank,omitzero"`
	SemanticRank     int                         `json:"semantic_rank,omitzero"`
	Evidence         []DocumentEvidenceReference `json:"evidence"`
}

type DocumentSearchCoverage struct {
	BindingRequired   bool   `json:"binding_required"`
	ScopedDocuments   int    `json:"scoped_documents" minimum:"0"`
	CompleteDocuments int    `json:"complete_documents" minimum:"0"`
	State             string `json:"state"`
}

type DocumentSearchRerankingReceipt struct {
	ProfileID      string `json:"profile_id,omitzero"`
	Outcome        string `json:"outcome"`
	Cause          string `json:"cause,omitzero"`
	CandidateCount int    `json:"candidate_count" minimum:"0" maximum:"1000"`
}

type DocumentMediaSelection struct {
	SourceID         string `json:"source_id"`
	SourceVersionID  string `json:"source_version_id"`
	ContentVersionID string `json:"content_version_id"`
	Origin           string `json:"origin"`
	SuppliedInputID  string `json:"supplied_input_id,omitzero"`
	Completeness     string `json:"completeness"`
}

type DocumentSearchReport struct {
	AsOf                 string                          `json:"as_of" format:"date"`
	MediaSelections      []DocumentMediaSelection        `json:"media_selections,omitzero" maxItems:"4096" nullable:"false"`
	MediaSourceSelection bool                            `json:"media_source_selection,omitzero"`
	RequestedMode        string                          `json:"requested_mode"`
	ActualMode           string                          `json:"actual_mode"`
	Coverage             DocumentSearchCoverage          `json:"coverage"`
	Degradations         []string                        `json:"degradations"`
	Results              []DocumentSearchResult          `json:"results"`
	Truncated            bool                            `json:"truncated"`
	Trace                []DocumentSearchTrace           `json:"trace"`
	Reranking            *DocumentSearchRerankingReceipt `json:"reranking,omitzero"`
}

// Node is the wire representation of a store.Node. Path is populated on live
// single-node responses; lists and trashed nodes omit it.
type Node struct {
	PhotoAssetID     string          `json:"photo_asset_id,omitzero"`
	PhotoFileCount   int             `json:"photo_file_count,omitzero"`
	ID               int64           `json:"id"`
	ParentID         *int64          `json:"parent_id,omitempty"`
	Name             string          `json:"name"`
	Kind             string          `json:"kind" enum:"dir,file"`
	CurrentVersionID string          `json:"current_version_id,omitzero" format:"uuid"`
	BlobHash         string          `json:"blob_hash,omitzero" pattern:"^[0-9a-f]{64}$"`
	MD5              string          `json:"md5,omitzero" pattern:"^[0-9a-f]{32}$"`
	Size             int64           `json:"size"`
	MimeType         string          `json:"mime_type,omitzero"`
	Revision         int64           `json:"revision"`
	CreatedAt        string          `json:"created_at"`
	ModifiedAt       string          `json:"modified_at"`
	TrashedAt        string          `json:"trashed_at,omitzero"`
	Path             string          `json:"path,omitzero"` // set on live single-node responses only
	SourceMetadata   *SourceMetadata `json:"source_metadata,omitempty"`
}

// NodePage is one bounded, ordered directory-child listing.
type NodePage struct {
	Directory Node   `json:"directory"`
	Items     []Node `json:"items"`
	Total     int    `json:"total"`
	Limit     int    `json:"limit"`
	Offset    int    `json:"offset"`
}

// TrashPage is one newest-first page of independently restorable trash roots.
type TrashPage struct {
	Items         []Node `json:"items"`
	Total         int    `json:"total"`
	Limit         int    `json:"limit"`
	Offset        int    `json:"offset"`
	NextTrashedAt string `json:"next_trashed_at,omitzero" doc:"Timestamp to use as after_trashed_at for the next page"`
	NextID        int64  `json:"next_id,omitzero" doc:"ID to use as after_id for the next page"`
}

// BatchMoveItem identifies a live source either by absolute virtual path or
// by stable node identity plus revision. DestinationPath is an exact final
// coordinate whose parent is resolved in the planned final topology.
type BatchMoveItem struct {
	SourcePath      string `json:"source_path,omitzero"`
	NodeID          int64  `json:"node_id,omitzero" minimum:"1"`
	Revision        int64  `json:"revision,omitzero" minimum:"1"`
	DestinationPath string `json:"destination_path" minLength:"1"`
}

// BatchMoveRequest is one bounded all-or-nothing reorganization plan.
type BatchMoveRequest struct {
	Moves []BatchMoveItem `json:"moves" minItems:"1" maxItems:"1000"`
}

// BatchMoveReceipt reports one requested node's authoritative pre- and
// post-transaction coordinates. Node.Path is the final canonical path.
type BatchMoveReceipt struct {
	FromPath string `json:"from_path"`
	Node     Node   `json:"node"`
}

// BatchMoveReport preserves the plan's request order.
type BatchMoveReport struct {
	Items []BatchMoveReceipt `json:"items"`
}

// ContentVersion is the wire representation of an immutable version record.
type ContentVersion struct {
	ID                    string          `json:"id" format:"uuid"`
	NodeID                int64           `json:"node_id"`
	BlobHash              string          `json:"blob_hash" pattern:"^[0-9a-f]{64}$"`
	MD5                   string          `json:"md5,omitzero" pattern:"^[0-9a-f]{32}$"`
	Size                  int64           `json:"size" minimum:"0"`
	MimeType              string          `json:"mime_type,omitzero"`
	RecordedAt            string          `json:"recorded_at"`
	NodeRevision          int64           `json:"node_revision" minimum:"1"`
	IntroducedOperationID string          `json:"introduced_operation_id" format:"uuid"`
	TransitionKind        string          `json:"transition_kind" enum:"content_create,content_replace,content_revert"`
	SourceVersionID       *string         `json:"source_version_id,omitempty" format:"uuid"`
	SourceMetadata        *SourceMetadata `json:"source_metadata,omitempty"`
}

// SourceMetadata is durable local evidence extracted from verified original
// bytes, plus attachment facts joined only for the requested node/version.
type SourceMetadata struct {
	ContractVersion      string                                    `json:"contract_version"`
	ExtractorFingerprint string                                    `json:"extractor_fingerprint" pattern:"^[0-9a-f]{64}$"`
	Checksum             string                                    `json:"checksum" pattern:"^[0-9a-f]{64}$"`
	Fields               []document.SourceMetadataFieldV1          `json:"fields"`
	Warnings             []document.SourceMetadataWarningV1        `json:"warnings"`
	Attachment           peoplestore.SourceMetadataAttachmentFacts `json:"attachment"`
}

// FormatCoverageResponse is the flat transport shape shared by HTTP clients.
// Lookup is present only when the request supplied a format or extension.
type FormatCoverageResponse struct {
	document.FormatCoverageV1

	Lookup *document.FormatLookupV1 `json:"lookup,omitzero"`
}

// ContentVersionPage is one bounded newest-first version listing.
type ContentVersionPage struct {
	Items  []ContentVersion `json:"items"`
	Total  int              `json:"total"`
	Limit  int              `json:"limit"`
	Offset int              `json:"offset"`
}

// ProvenanceFact is one immutable origin statement and the ingest operation
// that introduced it. Superseded facts remain visible as history.
type ProvenanceFact struct {
	Identity          string  `json:"identity" pattern:"^[0-9a-f]{64}$"`
	NodeID            int64   `json:"node_id" minimum:"1"`
	IngestID          string  `json:"ingest_id" format:"uuid"`
	IngestStartedAt   string  `json:"ingest_started_at"`
	SourceKind        string  `json:"source_kind" minLength:"1"`
	SourceDescription string  `json:"source_description" minLength:"1"`
	OriginalPath      string  `json:"original_path" minLength:"1"`
	OriginalMTime     *string `json:"original_mtime,omitempty" format:"date-time"`
	Supersedes        *string `json:"supersedes,omitempty" pattern:"^[0-9a-f]{64}$"`
	Active            bool    `json:"active"`

	URLFetch *ingest.URLFetch `json:"url_fetch,omitempty"`
}

// ProvenanceAppendRequest is the wire form of one post-ingest origin fact.
// OriginalPath is evidence only; the daemon never opens or resolves it.
type ProvenanceAppendRequest struct {
	SourceKind        string  `json:"source_kind" minLength:"1"`
	SourceDescription string  `json:"source_description" minLength:"1"`
	OriginalPath      string  `json:"original_path" minLength:"1"`
	OriginalMTime     *string `json:"original_mtime,omitempty" format:"date-time"`
	Supersedes        *string `json:"supersedes,omitempty" pattern:"^[0-9a-f]{64}$"`
}

// ProvenanceAppendReceipt binds the new immutable fact to the resulting node.
type ProvenanceAppendReceipt struct {
	Node Node           `json:"node"`
	Path string         `json:"path,omitzero"`
	Fact ProvenanceFact `json:"fact"`
}

// ProvenancePage binds a bounded origin history to one authoritative node
// snapshot. Node.Path is empty when the stable node is in trash.
type ProvenancePage struct {
	Node   Node             `json:"node"`
	Items  []ProvenanceFact `json:"items"`
	Total  int              `json:"total" minimum:"0"`
	Limit  int              `json:"limit" minimum:"1" maximum:"1000"`
	Offset int              `json:"offset" minimum:"0"`
}

// VersionPruneRequest selects one explicit history-pruning policy. Exactly one
// of VersionIDs, KeepNewest, OlderThan, or AllPrior must be set.
type VersionPruneRequest struct {
	VersionIDs []string `json:"version_ids,omitempty" format:"uuid" minItems:"1" maxItems:"1000" uniqueItems:"true"`
	KeepNewest int      `json:"keep_newest,omitzero" minimum:"1"`
	OlderThan  *string  `json:"older_than,omitzero" nullable:"false" example:"90d"`
	AllPrior   bool     `json:"all_prior,omitzero"`
	Run        bool     `json:"run,omitzero" default:"false"`
}

// VersionPruneReport distinguishes released logical history from physical
// bytes that only a later GC/repack can reclaim. Blob counts include visual
// preview outputs owned by the selected content versions.
type VersionPruneReport struct {
	Node                         Node             `json:"node"`
	Candidates                   []ContentVersion `json:"candidates"`
	DependencyRetained           []ContentVersion `json:"dependency_retained"`
	Checkpoint                   *ContentVersion  `json:"checkpoint,omitempty"`
	Cutoff                       string           `json:"cutoff,omitzero"`
	LogicalBytes                 int64            `json:"logical_bytes" minimum:"0"`
	UniqueBlobs                  int              `json:"unique_blobs" minimum:"0"`
	SharedBlobs                  int              `json:"shared_blobs" minimum:"0"`
	ReleasableBlobs              int              `json:"releasable_blobs" minimum:"0"`
	ReleasableBytes              int64            `json:"releasable_bytes" minimum:"0"`
	LooseBlobsPendingGC          int              `json:"loose_blobs_pending_gc" minimum:"0"`
	LooseBytesPendingGC          int64            `json:"loose_bytes_pending_gc" minimum:"0"`
	PackedBlobsPendingRepack     int              `json:"packed_blobs_pending_repack" minimum:"0"`
	PackedBytesPendingRepack     int64            `json:"packed_bytes_pending_repack" minimum:"0"`
	MixedBlobsPendingMaintenance int              `json:"mixed_blobs_pending_maintenance" minimum:"0"`
	DeletedVersions              int              `json:"deleted_versions" minimum:"0"`
	CheckpointRequired           bool             `json:"checkpoint_required"`
	Changed                      bool             `json:"changed"`
	Run                          bool             `json:"run"`
}

// ContentReference identifies one stable node/version pair that retains a
// requested content hash. Path is present only while the node is live.
type ContentReference struct {
	Version   ContentVersion `json:"version"`
	Node      Node           `json:"node"`
	Path      string         `json:"path,omitzero"`
	IsCurrent bool           `json:"is_current"`
}

// ContentReferencePage is one bounded content-hash lookup page.
type ContentReferencePage struct {
	Items  []ContentReference `json:"items"`
	Total  int                `json:"total"`
	Limit  int                `json:"limit"`
	Offset int                `json:"offset"`
}

// Tag is one stable organization label. Names may change; IDs never do.
type Tag struct {
	ID              string `json:"id" format:"uuid"`
	Name            string `json:"name"`
	Revision        int64  `json:"revision" minimum:"1"`
	AssignmentCount int    `json:"assignment_count" minimum:"0"`
}

// TagPage is one bounded name-sorted tag listing.
type TagPage struct {
	Items  []Tag `json:"items"`
	Total  int   `json:"total"`
	Limit  int   `json:"limit"`
	Offset int   `json:"offset"`
}

// TaggedNode pairs a tagged node with its live path. Trashed nodes deliberately
// omit Path because their former display coordinate is not resolvable.
type TaggedNode struct {
	Node Node   `json:"node"`
	Path string `json:"path,omitzero"`
}

// TaggedNodePage is one bounded stable-ID-sorted reverse tag lookup.
type TaggedNodePage struct {
	Items          []TaggedNode `json:"items"`
	Total          int          `json:"total"`
	Limit          int          `json:"limit"`
	Offset         int          `json:"offset"`
	OmittedTrashed int          `json:"omitted_trashed,omitzero" minimum:"0"`
}

// TagAssignmentReceipt records whether an idempotent assignment request
// changed authority and returns the resulting tag and node projections.
type TagAssignmentReceipt struct {
	Tag     Tag  `json:"tag"`
	Node    Node `json:"node"`
	Changed bool `json:"changed"`
}

// TagDeletionReceipt reports the removed definition and assignment closure.
type TagDeletionReceipt struct {
	Tag                Tag `json:"tag"`
	RemovedAssignments int `json:"removed_assignments" minimum:"0"`
}

// AuditEnrollmentPreview is the exact permanent-retention boundary reviewed
// before creating one scope. InitialAuthority reports whether this scope also
// creates the vault-wide genesis. PreviewToken is daemon-local and one-use.
type AuditEnrollmentPreview struct {
	InitialAuthority       bool   `json:"initial_authority"`
	VaultID                string `json:"vault_id" format:"uuid"`
	ScopeID                string `json:"scope_id" format:"uuid"`
	OperationID            string `json:"operation_id" format:"uuid"`
	TargetNodeID           int64  `json:"target_node_id" minimum:"1"`
	TargetPath             string `json:"target_path"`
	BaselineDigest         string `json:"baseline_digest" pattern:"^[0-9a-f]{64}$"`
	MemberCount            int    `json:"member_count" minimum:"1"`
	FileCount              int    `json:"file_count" minimum:"0"`
	DirectoryCount         int    `json:"directory_count" minimum:"1"`
	VersionCount           int    `json:"version_count" minimum:"0"`
	LogicalVersionBytes    int64  `json:"logical_version_bytes" minimum:"0"`
	UniqueBlobs            int    `json:"unique_blobs" minimum:"0"`
	UniqueBlobBytes        int64  `json:"unique_blob_bytes" minimum:"0"`
	UnresolvedTrashOrigins int    `json:"unresolved_trash_origins" minimum:"0"`
	VaultTopologyNodes     int    `json:"vault_topology_nodes" minimum:"0"`
	VaultAttachmentRecords int    `json:"vault_attachment_records" minimum:"0"`
	AuthorityJSONBytes     int64  `json:"authority_json_bytes" minimum:"1"`
	PreviewToken           string `json:"preview_token" minLength:"43" maxLength:"43"`
	ExpiresAt              string `json:"expires_at" format:"date-time"`
}

// AuditScopeStatus is one permanent scope and the evidence needed to identify
// its target, enrollment boundary, and current chain head.
type AuditScopeStatus struct {
	ID                string `json:"id" format:"uuid"`
	TargetNodeID      int64  `json:"target_node_id" minimum:"1"`
	TargetPath        string `json:"target_path,omitzero"`
	TargetTrashed     bool   `json:"target_trashed"`
	EnableOperationID string `json:"enable_operation_id" format:"uuid"`
	BaselineDigest    string `json:"baseline_digest" pattern:"^[0-9a-f]{64}$"`
	MemberCount       int    `json:"member_count" minimum:"1"`
	EntryCount        int64  `json:"entry_count" minimum:"1"`
	ChainHead         string `json:"chain_head" pattern:"^[0-9a-f]{64}$"`
}

// AuditMembershipStatus describes one inspected node's sticky scope bindings.
type AuditMembershipStatus struct {
	NodeID          int64    `json:"node_id" minimum:"1"`
	Path            string   `json:"path,omitzero"`
	Trashed         bool     `json:"trashed"`
	Protected       bool     `json:"protected"`
	ScopeIDs        []string `json:"scope_ids" format:"uuid"`
	BaselineDigests []string `json:"baseline_digests" pattern:"^[0-9a-f]{64}$"`
}

// AuditStatus reports dormant or active vault authority and optional node
// membership. Scopes is always a JSON array, including for a dormant vault.
type AuditStatus struct {
	Enabled                    bool                   `json:"enabled"`
	EnabledScopeID             string                 `json:"enabled_scope_id,omitzero" format:"uuid"`
	VaultID                    string                 `json:"vault_id" format:"uuid"`
	LineageID                  string                 `json:"lineage_id,omitzero" format:"uuid"`
	OperationSequenceHighWater int64                  `json:"operation_sequence_high_water" minimum:"0"`
	AllocationEntryCount       int64                  `json:"allocation_entry_count" minimum:"0"`
	AllocationHead             string                 `json:"allocation_head,omitzero" pattern:"^[0-9a-f]{64}$"`
	Scopes                     []AuditScopeStatus     `json:"scopes"`
	Membership                 *AuditMembershipStatus `json:"membership,omitempty"`
}

// AuditScopeEvidence is the terminal count and head of one independently
// replayed permanent scope chain.
type AuditScopeEvidence struct {
	ID         string `json:"id" format:"uuid"`
	EntryCount int64  `json:"entry_count" minimum:"1"`
	ChainHead  string `json:"chain_head" pattern:"^[0-9a-f]{64}$"`
}

// AuditEvidence is the stable authority bundle an operator can record outside
// the vault and compare with later verification results.
type AuditEvidence struct {
	VaultID                    string               `json:"vault_id" format:"uuid"`
	LineageID                  string               `json:"lineage_id" format:"uuid"`
	OperationSequenceHighWater int64                `json:"operation_sequence_high_water" minimum:"1"`
	AllocationEntryCount       int64                `json:"allocation_entry_count" minimum:"1"`
	AllocationHead             string               `json:"allocation_head" pattern:"^[0-9a-f]{64}$"`
	Scopes                     []AuditScopeEvidence `json:"scopes" minItems:"1" maxItems:"1000"`
}

// AuditVerifyRequest optionally asks verification to prove that current
// authority extends an externally recorded evidence bundle.
type AuditVerifyRequest struct {
	Expected *AuditEvidence `json:"expected,omitempty"`
}

// AuditEvidenceProblem is one stable reason current authority does not extend
// externally recorded evidence.
type AuditEvidenceProblem struct {
	Code    string `json:"code" enum:"audit_not_enabled,vault_mismatch,lineage_mismatch,allocation_shorter,allocation_diverged,scope_missing,scope_shorter,scope_diverged"`
	ScopeID string `json:"scope_id,omitzero" format:"uuid"`
	Message string `json:"message"`
}

// AuditEvidenceCheck reports the exact-prefix proof requested by the caller.
type AuditEvidenceCheck struct {
	Extends  bool                   `json:"extends"`
	Problems []AuditEvidenceProblem `json:"problems,omitempty"`
}

// AuditVerifyReport reports independently replayed authority evidence and
// physical verification of every unique blob retained by protected history.
type AuditVerifyReport struct {
	Enabled          bool                `json:"enabled"`
	Evidence         *AuditEvidence      `json:"evidence,omitempty"`
	EvidenceCheck    *AuditEvidenceCheck `json:"evidence_check,omitempty"`
	ProtectedBlobs   int                 `json:"protected_blobs" minimum:"0"`
	ProtectedBytes   int64               `json:"protected_bytes" minimum:"0"` // unique raw bytes
	VerifiedBlobs    int                 `json:"verified_blobs" minimum:"0"`
	Problems         []VerifyProblem     `json:"problems,omitempty"`
	MetadataProblems []string            `json:"metadata_problems,omitempty"`
}

// AuditEvent is one canonical, immutable event involving an audited node.
// Optional fields are present only when that event kind carries the relation.
type AuditEvent struct {
	ID                        string                 `json:"id" pattern:"^[0-9a-f]{64}$"`
	OperationID               string                 `json:"operation_id" format:"uuid"`
	OperationSequence         int64                  `json:"operation_sequence" minimum:"1"`
	Ordinal                   int64                  `json:"ordinal" minimum:"0"`
	NodeID                    int64                  `json:"node_id" minimum:"1"`
	Kind                      string                 `json:"kind"`
	ScopeID                   string                 `json:"scope_id" format:"uuid"`
	RecordedAt                string                 `json:"recorded_at" format:"date-time"`
	Origin                    string                 `json:"origin"`
	AgentLabel                *string                `json:"agent_label,omitempty"`
	PriorNodeRevision         int64                  `json:"prior_node_revision" minimum:"0"`
	ResultingNodeRevision     int64                  `json:"resulting_node_revision" minimum:"0"`
	PriorCurrentVersionID     *string                `json:"prior_current_version_id,omitempty" format:"uuid"`
	ResultingCurrentVersionID *string                `json:"resulting_current_version_id,omitempty" format:"uuid"`
	SourceVersionID           *string                `json:"source_version_id,omitempty" format:"uuid"`
	TargetNodeID              *int64                 `json:"target_node_id,omitempty" minimum:"1"`
	BaselineDigest            *string                `json:"baseline_digest,omitempty" pattern:"^[0-9a-f]{64}$"`
	Attachment                *AuditAttachmentChange `json:"attachment,omitempty"`
	OldPath                   *AuditPathState        `json:"old_path,omitempty"`
	NewPath                   *AuditPathState        `json:"new_path,omitempty"`
}

// AuditPathState distinguishes a live virtual path from a retained canonical
// trash coordinate.
type AuditPathState struct {
	Path  string `json:"path"`
	State string `json:"state" enum:"live,trash"`
}

// AuditAttachmentIdentity is the stable key of one tag or provenance record.
type AuditAttachmentIdentity struct {
	FileID       string `json:"file_id,omitzero" format:"uuid"`
	TagID        string `json:"tag_id,omitzero" format:"uuid"`
	NodeID       int64  `json:"node_id,omitzero" minimum:"1"`
	ProvenanceID string `json:"provenance_id,omitzero" pattern:"^[0-9a-f]{64}$"`
}

// AuditAttachmentState is one typed side of a tag or provenance transition.
type AuditAttachmentState struct {
	Photo         *vaultrecord.PhotoAuthoredSnapshot `json:"photo,omitempty"`
	TagID         string                             `json:"tag_id,omitzero" format:"uuid"`
	NodeID        int64                              `json:"node_id,omitzero" minimum:"1"`
	TagName       string                             `json:"tag_name,omitzero"`
	ProvenanceID  string                             `json:"provenance_id,omitzero" pattern:"^[0-9a-f]{64}$"`
	IngestID      string                             `json:"ingest_id,omitzero" format:"uuid"`
	OriginalPath  *string                            `json:"original_path,omitempty"`
	OriginalMTime *string                            `json:"original_mtime,omitempty" format:"date-time"`
	Supersedes    *string                            `json:"supersedes,omitempty" pattern:"^[0-9a-f]{64}$"`
}

// AuditAttachmentChange provides the stable identity and complete before/after
// payload for one tag or provenance event.
type AuditAttachmentChange struct {
	Kind     string                  `json:"kind" enum:"tag_definition,tag_assignment,provenance,photo_authored"`
	Identity AuditAttachmentIdentity `json:"identity"`
	Before   *AuditAttachmentState   `json:"before,omitempty"`
	After    *AuditAttachmentState   `json:"after,omitempty"`
}

// AuditEventPage is a newest-first, cursor-stable timeline for one node.
type AuditEventPage struct {
	Node       Node         `json:"node"`
	Path       string       `json:"path,omitzero"`
	Items      []AuditEvent `json:"items"`
	Total      int          `json:"total" minimum:"0"`
	Limit      int          `json:"limit" minimum:"1" maximum:"500"`
	Cursor     string       `json:"cursor,omitzero"`
	NextCursor string       `json:"next_cursor,omitzero"`
}

// AuditScopeEventPage is a newest-first, cursor-stable timeline across one
// permanent scope.
type AuditScopeEventPage struct {
	Scope      AuditScopeStatus `json:"scope"`
	Items      []AuditEvent     `json:"items"`
	Total      int              `json:"total" minimum:"0"`
	Limit      int              `json:"limit" minimum:"1" maximum:"500"`
	Cursor     string           `json:"cursor,omitzero"`
	NextCursor string           `json:"next_cursor,omitzero"`
}

// ContentVerification binds a fresh physical read to the exact node revision
// the caller inspected. BlobHash and Size are catalog identity; ComputedHash
// and ComputedSize describe the bytes read through the mixed store.
type ContentVerification struct {
	NodeID       int64  `json:"node_id"`
	VersionID    string `json:"version_id" format:"uuid"`
	Revision     int64  `json:"revision"`
	BlobHash     string `json:"blob_hash" pattern:"^[0-9a-f]{64}$"`
	Size         int64  `json:"size"`
	ComputedHash string `json:"computed_hash,omitzero" pattern:"^[0-9a-f]{64}$"`
	ComputedSize int64  `json:"computed_size"`
	Verified     bool   `json:"verified"`
	Problem      string `json:"problem,omitzero" enum:"missing,corrupt,unreadable"`
}

// UploadReceipt proves which bytes the daemon computed and which stable node
// now names them. Status is "added" for a new node and "skipped" for an
// idempotent retry that converged on an existing node.
type UploadReceipt struct {
	IngestID     string `json:"ingest_id,omitempty" format:"uuid"`
	Status       string `json:"status" enum:"added,skipped"`
	Node         Node   `json:"node"`
	ComputedHash string `json:"computed_hash" pattern:"^[0-9a-f]{64}$"`
	ComputedSize int64  `json:"computed_size"`
}

// ContentReplacementReceipt proves which bytes the daemon received and which
// immutable head the optimistic replacement installed.
type ContentReplacementReceipt struct {
	Node         Node           `json:"node"`
	Version      ContentVersion `json:"version"`
	ComputedHash string         `json:"computed_hash" pattern:"^[0-9a-f]{64}$"`
	ComputedSize int64          `json:"computed_size" minimum:"0"`
}

// ContentReversionReceipt proves which immutable source authority was adopted
// and which new history row became the node's current head.
type ContentReversionReceipt struct {
	Node          Node           `json:"node"`
	Version       ContentVersion `json:"version"`
	SourceVersion ContentVersion `json:"source_version"`
}

// SearchHit pairs a matched node with its display path.
type SearchHit struct {
	Node  Node   `json:"node"`
	Path  string `json:"path"`
	Match string `json:"match" enum:"name,content,filter,fuzzy_name,fuzzy_path"`
}

// FuzzyReceipt describes coverage of supplemental ASCII filename/path discovery.
type FuzzyReceipt struct {
	Status  string   `json:"status" enum:"complete,limited,not_run"`
	Reasons []string `json:"reasons" enum:"candidate_limit,name_limit,path_limit,query_ineligible,result_limit,time_budget"`
}

// SearchTextCoverage reports recoverable gaps in the current search scope.
type SearchTextCoverage struct {
	NoText                     int      `json:"no_text" minimum:"0"`
	Families                   []string `json:"families" enum:"pdf,office,other"`
	Pending                    int      `json:"pending" minimum:"0"`
	PDFsWithoutText            int      `json:"pdfs_without_text" minimum:"0"`
	PagesWithoutText           int      `json:"pages_without_text" minimum:"0"`
	PDFPageCoverageUnavailable int      `json:"pdf_page_coverage_unavailable" minimum:"0"`
	PDFPageCoveragePartial     bool     `json:"pdf_page_coverage_partial"`
	TextTooLarge               int      `json:"text_too_large" minimum:"0" doc:"Text files whose text is over the 16 MiB index limit"`
	TextUnreadable             int      `json:"text_unreadable" minimum:"0" doc:"Text files whose content could not be read as text"`
}

// SearchReport is one bounded search result page.
type SearchReport struct {
	Fuzzy          *FuzzyReceipt `json:"fuzzy,omitzero"`
	Hits           []SearchHit   `json:"hits"`
	Limit          int           `json:"limit"`
	Truncated      bool          `json:"truncated"`
	PDFFilter      string        `json:"pdf_filter,omitzero"`
	SourcePresent  bool          `json:"source_present,omitzero"`
	TagID          string        `json:"tag_id,omitzero"`
	MIMEType       string        `json:"mime_type,omitzero"`
	UnderNodeID    int64         `json:"under_node_id,omitzero"`
	UnderPath      string        `json:"under_path,omitzero"`
	ModifiedSince  string        `json:"modified_since,omitzero"`
	ModifiedBefore string        `json:"modified_before,omitzero"`
}

// IngestFailure records one source path that failed to import.
type IngestFailure struct {
	Path  string `json:"path"`
	Error string `json:"error"`
}

// IngestReport summarizes an ingest run.
type IngestReport struct {
	IngestID string          `json:"ingest_id,omitempty"`
	Added    int             `json:"added"`
	Skipped  int             `json:"skipped"`
	Excluded int             `json:"excluded"`
	Failed   []IngestFailure `json:"failed,omitempty"`
}

// IngestPreflightRequest inventories server-side paths without opening
// regular-file content or mutating the vault.
type IngestPreflightRequest struct {
	Paths   []string `json:"paths" minItems:"1"`
	Include []string `json:"include,omitempty"`
	Exclude []string `json:"exclude,omitempty"`
}

// IngestRequest imports server-side paths with optional source selection.
type IngestRequest struct {
	Replace         bool     `json:"replace,omitempty"`
	Paths           []string `json:"paths" minItems:"1"`
	Dest            string   `json:"dest" default:"/inbox"`
	Include         []string `json:"include,omitempty"`
	Exclude         []string `json:"exclude,omitempty"`
	CollectionLabel *string  `json:"collection_label,omitempty"`
}

// IngestProgress is one structured update from a server-side import. Scan
// establishes totals without opening content; ingest counts bytes actually
// read and files whose individual import attempt has completed.
type IngestProgress struct {
	Stage      string `json:"stage" enum:"scan,ingest"`
	Done       int64  `json:"done"`
	Total      int64  `json:"total"`
	BytesDone  int64  `json:"bytes_done"`
	BytesTotal int64  `json:"bytes_total"`
	Added      int    `json:"added"`
	Skipped    int    `json:"skipped"`
	Excluded   int    `json:"excluded"`
	Failed     int    `json:"failed"`
	Final      bool   `json:"final"`
}

// IngestEvent is one line of the ingest NDJSON stream. A report or error is
// terminal; progress may appear zero or more times before it.
type IngestEvent struct {
	Type     string          `json:"type" enum:"progress,result,error"`
	Progress *IngestProgress `json:"progress,omitempty"`
	Report   *IngestReport   `json:"report,omitempty"`
	Error    *Error          `json:"error,omitempty"`
}

// IngestSizeClass summarizes files in one storage-policy outcome.
type IngestSizeClass struct {
	Files int64 `json:"files"`
	Bytes int64 `json:"bytes"`
}

// IngestFileType summarizes regular files by lowercase extension. Extension
// is empty for names without an extension.
type IngestFileType struct {
	Extension string `json:"extension"`
	Files     int64  `json:"files"`
	Bytes     int64  `json:"bytes"`
}

// IngestPreflightFinding is one bounded sample from a source scan.
type IngestPreflightFinding struct {
	Path   string `json:"path"`
	Kind   string `json:"kind" enum:"excluded,skipped,error"`
	Detail string `json:"detail"`
}

// IngestPreflightReport inventories a prospective server-side import without
// opening file content or mutating the vault.
type IngestPreflightReport struct {
	Files        int64 `json:"files"`
	Directories  int64 `json:"directories"`
	LogicalBytes int64 `json:"logical_bytes"`

	PackEligible IngestSizeClass `json:"pack_eligible"`
	LooseOnly    IngestSizeClass `json:"loose_only"`
	Rejected     IngestSizeClass `json:"rejected"`
	// CloudPlaceholders are regular files whose content is not present
	// locally (macOS dataless files from iCloud Drive, Google Drive for
	// Desktop, and similar). Ingest hydrates them through the provider at
	// network speed, or fails each one the provider will not serve to the
	// daemon. Zero on other platforms.
	CloudPlaceholders IngestSizeClass `json:"cloud_placeholders"`

	Excluded int64 `json:"excluded"`
	Skipped  int64 `json:"skipped"`
	Errors   int64 `json:"errors"`

	FileTypes          []IngestFileType         `json:"file_types"`
	OtherFileTypes     IngestSizeClass          `json:"other_file_types"`
	FileTypesTruncated bool                     `json:"file_types_truncated"`
	Findings           []IngestPreflightFinding `json:"findings"`
	FindingsTruncated  bool                     `json:"findings_truncated"`
}

// TrashEmptyReport summarizes a trash-empty dry run or execution.
type TrashEmptyReport struct {
	CandidateRoots int64 `json:"candidate_roots"`
	RetainedRoots  int64 `json:"retained_roots"`
	HeldRoots      int64 `json:"held_roots"`
	Deleted        int64 `json:"deleted"`
	Run            bool  `json:"run"`
}

// GCReport separates immediate loose-file reclamation from immutable pack
// space made logically dead and pending a later repack.
type GCReport struct {
	CandidateBlobs     int   `json:"candidate_blobs"`
	UntrackedFiles     int   `json:"untracked_files"`
	ReclaimableBytes   int64 `json:"reclaimable_bytes"`
	PendingPackedBlobs int   `json:"pending_packed_blobs"`
	PendingPackedBytes int64 `json:"pending_packed_bytes"`
	ReclaimedFiles     int   `json:"reclaimed_files"`
	RemovedBlobs       int   `json:"removed_blobs"`
	Removed            int   `json:"removed"` // total removed records/files; retained for wire compatibility
	UnattachedTexts    int   `json:"unattached_texts" doc:"Extracted texts whose document is gone; a run removes them, and with them their hold on the document's bytes"`
	Run                bool  `json:"run"`
}

// StorageStatus reports physical loose inventory and catalog-authorized pack
// usage. PackStoredBytes includes both live and logically dead payload bytes.
type StorageStatus struct {
	LooseBlobs        int                  `json:"loose_blobs"`
	LooseBytes        int64                `json:"loose_bytes"`
	Packs             int                  `json:"packs"`
	PackStoredBytes   int64                `json:"pack_stored_bytes"`
	PackedBlobs       int64                `json:"packed_blobs"`
	PackedRawBytes    int64                `json:"packed_raw_bytes"`
	PackedStoredBytes int64                `json:"packed_stored_bytes"`
	DeadPackedBytes   int64                `json:"dead_packed_bytes"`
	Stores            []StorageStoreStatus `json:"stores"`
}

// StorageStoreStatus is the non-secret physical authority and health summary
// safe for both master-key and read-only browser clients.
type StorageStoreStatus struct {
	ID                   string `json:"id" format:"uuid"`
	Name                 string `json:"name"`
	Kind                 string `json:"kind"`
	Role                 string `json:"role"`
	Lifecycle            string `json:"lifecycle"`
	State                string `json:"state"`
	Priority             int    `json:"priority"`
	AuthoritativeObjects int64  `json:"authoritative_objects"`
	LogicalBytes         int64  `json:"logical_bytes"`
	StoredBytes          int64  `json:"stored_bytes"`
	PackCount            int64  `json:"pack_count"`
	DeadPackedBytes      int64  `json:"dead_packed_bytes"`
	SoleAuthorityObjects int64  `json:"sole_authority_objects"`
	AffectedDocuments    int64  `json:"affected_documents"`
	UnreadableObjects    int64  `json:"unreadable_objects"`
	ObservedAt           string `json:"observed_at,omitzero"`
}

// BlobStore exposes one catalog identity to authenticated storage
// administration. Binding is a config profile name, never its path, endpoint,
// or credentials.
type BlobStore struct {
	StorageStoreStatus

	Binding        string `json:"binding"`
	OwnershipEpoch string `json:"ownership_epoch" format:"uuid"`
	Detail         string `json:"detail,omitzero"`
	CreatedAt      string `json:"created_at"`
}

// BlobStorePreview is a short-lived exact registration plan.
type BlobStorePreview struct {
	Store        BlobStore `json:"store"`
	MarkerAction string    `json:"marker_action"`
	Takeover     bool      `json:"takeover"`
	PreviewToken string    `json:"preview_token"`
	ExpiresAt    string    `json:"expires_at"`
}

type StoragePlacementPreview struct {
	PlanDigest          string `json:"plan_digest"`
	TargetNodeID        int64  `json:"target_node_id"`
	SourceStoreID       string `json:"source_store_id" format:"uuid"`
	DestinationStoreID  string `json:"destination_store_id" format:"uuid"`
	Objects             int64  `json:"objects"`
	Versions            int64  `json:"versions"`
	LogicalBytes        int64  `json:"logical_bytes"`
	TransferBytes       int64  `json:"transfer_bytes"`
	ReadBackBytes       int64  `json:"read_back_bytes"`
	RemoteEgressBytes   int64  `json:"remote_egress_bytes"`
	ScratchBytes        int64  `json:"scratch_bytes"`
	AlreadyPresentBytes int64  `json:"already_present_bytes"`
	RetirableBytes      int64  `json:"retirable_bytes"`
	SharedBytes         int64  `json:"shared_bytes"`
	AuditPinnedBytes    int64  `json:"audit_pinned_bytes"`
	PackBlockedBytes    int64  `json:"pack_blocked_bytes"`
	PreviewToken        string `json:"preview_token"`
	ExpiresAt           string `json:"expires_at"`
}

type StorageRecoveryPreview struct {
	Kind               string   `json:"kind"`
	PlanDigest         string   `json:"plan_digest"`
	Hash               string   `json:"hash"`
	Bytes              int64    `json:"bytes"`
	SourceStoreIDs     []string `json:"source_store_ids"`
	DestinationStoreID string   `json:"destination_store_id" format:"uuid"`
	PreviewToken       string   `json:"preview_token"`
	ExpiresAt          string   `json:"expires_at"`
}

type StorageOperation struct {
	ID               string `json:"id" format:"uuid"`
	Kind             string `json:"kind"`
	State            string `json:"state"`
	PlanDigest       string `json:"plan_digest"`
	TotalObjects     int64  `json:"total_objects"`
	CompletedObjects int64  `json:"completed_objects"`
	CopiedObjects    int64  `json:"copied_objects"`
	CopiedBytes      int64  `json:"copied_bytes"`
	CancelRequested  bool   `json:"cancel_requested"`
	Error            string `json:"error,omitzero"`
	Receipt          any    `json:"receipt,omitempty"`
	CreatedAt        string `json:"created_at"`
	UpdatedAt        string `json:"updated_at"`
	FinishedAt       string `json:"finished_at,omitzero"`
}

// VaultIdentity identifies the selected vault without enumerating its contents.
type VaultIdentity struct {
	VaultID string `json:"vault_id" format:"uuid"`
}

// VaultInfo identifies the selected vault and summarizes its logical and
// physical contents. VaultPath is machine-local placement, not vault identity.
type VaultInfo struct {
	VaultID             string        `json:"vault_id" format:"uuid"`
	VaultPath           string        `json:"vault_path"`
	LiveFiles           int64         `json:"live_files"`
	LiveDirectories     int64         `json:"live_directories"`
	TrashedNodes        int64         `json:"trashed_nodes"`
	ContentVersions     int64         `json:"content_versions"`
	LogicalVersionBytes int64         `json:"logical_version_bytes"`
	TrackedBlobs        int64         `json:"tracked_blobs"`
	TrackedBlobBytes    int64         `json:"tracked_blob_bytes"`
	Storage             StorageStatus `json:"storage"`
}

// StoragePackReport summarizes one explicit Kit packing and repair pass.
type StoragePackReport struct {
	PacksSealed                int   `json:"packs_sealed"`
	BlobsPacked                int   `json:"blobs_packed"`
	BytesPacked                int64 `json:"bytes_packed"`
	PacksAdopted               int   `json:"packs_adopted"`
	PacksRemoved               int   `json:"packs_removed"`
	PacksQuarantined           int   `json:"packs_quarantined"`
	PacksUnreadable            int   `json:"packs_unreadable"`
	RecordsDropped             int   `json:"records_dropped"`
	MappingsPruned             int64 `json:"mappings_pruned"`
	BlobsMissing               int   `json:"blobs_missing"`
	BlobsCorrupt               int   `json:"blobs_corrupt"`
	BlobsDeferredOversized     int   `json:"blobs_deferred_oversized"`
	PacksDeferredOversized     int   `json:"packs_deferred_oversized"`
	LooseSwept                 int   `json:"loose_swept"`
	LooseOrphansRemoved        int   `json:"loose_orphans_removed"`
	LooseOrphanSweepSuppressed bool  `json:"loose_orphan_sweep_suppressed"`
	BudgetExhausted            bool  `json:"budget_exhausted"`
	More                       bool  `json:"more"`
}

// StorageRepackReport summarizes sparse-pack selection, rewriting, and
// reader-safe retirement. BytesRepacked is live raw content rewritten, not a
// measurement of filesystem bytes reclaimed.
type StorageRepackReport struct {
	MappingsPruned         int64 `json:"mappings_pruned"`
	PacksSelected          int   `json:"packs_selected"`
	PacksRewritten         int   `json:"packs_rewritten"`
	PacksSealed            int   `json:"packs_sealed"`
	PacksRemoved           int   `json:"packs_removed"`
	PacksDeferredOversized int   `json:"packs_deferred_oversized"`
	BlobsRepacked          int   `json:"blobs_repacked"`
	BytesRepacked          int64 `json:"bytes_repacked"`
	BudgetExhausted        bool  `json:"budget_exhausted"`
}

// VerifyProblem flags one blob whose content didn't check out.
type VerifyProblem struct {
	Hash    string `json:"hash"`
	StoreID string `json:"store_id,omitzero" format:"uuid"`
	Problem string `json:"problem" enum:"missing,corrupt,unreadable"`
}

// VerifyReport summarizes a full content and metadata verification pass.
type VerifyReport struct {
	OK               int             `json:"ok"`
	Problems         []VerifyProblem `json:"problems,omitempty"`
	MetadataProblems []string        `json:"metadata_problems,omitempty"`
}

// Job is the observable state of one daemon-owned background task. Names are
// stable within a daemon run; durable storage operations follow their retention.
type Job struct {
	Processing       *WatchProcessingStatus  `json:"processing,omitzero" doc:"Status for the watch's single profile, when configured."`
	ProcessingRoutes []WatchProcessingStatus `json:"processing_routes,omitzero" doc:"Status for each configured media-family route. A watch uses either processing or processing_routes."`

	Tags              []string         `json:"tags,omitempty" doc:"Existing tag names applied to files imported by this watch."`
	TagError          string           `json:"tag_error,omitempty" doc:"Why configured watch tags are unavailable."`
	Checking          bool             `json:"checking,omitzero" doc:"Whether the job is checking its source folder."`
	Busy              bool             `json:"busy" doc:"Whether this job is processing work rather than waiting for an item or its next scheduled run."`
	Lane              string           `json:"lane"`
	CheckoutResults   map[string]int64 `json:"checkout_results,omitempty"`
	ProcessedBytes    int64            `json:"processed_bytes,omitzero"`
	TotalBytes        int64            `json:"total_bytes,omitzero"`
	Controllable      bool             `json:"controllable"`
	Paused            bool             `json:"paused"`
	Concurrency       int              `json:"concurrency,omitzero"`
	ControlRevision   int64            `json:"control_revision,omitzero"`
	CanSetConcurrency bool             `json:"can_set_concurrency"`
	Name              string           `json:"name"`
	Status            string           `json:"status" enum:"queued,running,completed,failed,cancelled"`
	StartedAt         string           `json:"started_at"`
	FinishedAt        string           `json:"finished_at,omitzero"`
	Error             string           `json:"error,omitzero"`
	OperationID       string           `json:"operation_id,omitzero" format:"uuid"`
	Kind              string           `json:"kind,omitzero"`
	CompletedObjects  int64            `json:"completed_objects,omitzero"`
	TotalObjects      int64            `json:"total_objects,omitzero"`
	CanCancel         bool             `json:"can_cancel,omitzero"`
	CancelRequested   bool             `json:"cancel_requested,omitzero"`
}

// DisplayStatus reports a worker that is waiting for work as idle instead of
// running, so a quiet vault doesn't list every worker as busy.
func (j Job) DisplayStatus() string {
	if j.Status == "running" && j.Checking && !j.Busy {
		return "checking"
	}
	if j.Status == "running" && !j.Busy {
		return "idle"
	}
	return j.Status
}

type LaneControl struct {
	Lane              string `json:"lane"`
	Paused            bool   `json:"paused"`
	Concurrency       int    `json:"concurrency"`
	Revision          int64  `json:"revision"`
	CanSetConcurrency bool   `json:"can_set_concurrency"`
}

type SetLaneControlRequest struct {
	Paused      bool `json:"paused"`
	Concurrency int  `json:"concurrency" minimum:"1" maximum:"4"`
}

// JobList is returned as an object so the contract can gain aggregate state
// without changing a top-level JSON array.
type JobList struct {
	Items []Job         `json:"items"`
	Lanes []LaneControl `json:"lanes,omitzero"`
	// LaneControlsError reports why lane controls could not be read. Jobs are
	// still listed, without control fields, so operations stay discoverable.
	LaneControlsError string `json:"lane_controls_error,omitzero"`
}

type WatchProcessingStatus struct {
	MediaFamily  string `json:"media_family,omitzero"`
	Profile      string `json:"profile"`
	ConsentState string `json:"consent_state,omitzero" enum:"active,required,expired,revoked"`
	Error        string `json:"error,omitzero"`
}

// WatchedInbox is the daemon's effective configuration and current runner
// state for one local watched source. Source is intentionally machine-local;
// Destination is a path in the Docbank virtual tree.
type WatchedInbox struct {
	Processing       *WatchProcessingStatus  `json:"processing,omitzero" doc:"Status for the watch's single profile, when configured."`
	ProcessingRoutes []WatchProcessingStatus `json:"processing_routes,omitzero" doc:"Status for each configured media-family route. A watch uses either processing or processing_routes."`

	Tags            []string `json:"tags" doc:"Existing tag names applied to files imported by this watch."`
	TagError        string   `json:"tag_error,omitempty" doc:"Why configured watch tags are unavailable."`
	CaptureOnChange bool     `json:"capture_on_change"`
	Name            string   `json:"name"`
	Source          string   `json:"source"`
	Destination     string   `json:"destination"`
	SettleTime      string   `json:"settle_time"`
	MinimumAge      string   `json:"minimum_age"`
	ScanInterval    string   `json:"scan_interval"`
	Exclude         []string `json:"exclude"`
	ExcludePatterns []string `json:"exclude_patterns"`
	Job             *Job     `json:"job,omitempty"`
}

// WatchedInboxList is returned as an object so the contract can gain
// aggregate state without changing a top-level JSON array.
type WatchedInboxList struct {
	Items []WatchedInbox `json:"items"`
}

// BackupRepository identifies an initialized Kit snapshot repository.
type BackupRepository struct {
	ID   string `json:"id"`
	Path string `json:"path"`
}

// BackupSnapshot is the stable API summary of one Docbank snapshot manifest.
// It deliberately omits Kit's physical pack/index details.
type BackupSnapshot struct {
	ID              string                    `json:"id"`
	ParentID        string                    `json:"parent_id,omitzero"`
	CreatedAt       string                    `json:"created_at"`
	Tag             string                    `json:"tag,omitzero"`
	MetadataFormat  string                    `json:"metadata_format"`
	Nodes           int64                     `json:"nodes"`
	Files           int64                     `json:"files"`
	Blobs           int64                     `json:"blobs"`
	BlobBytes       int64                     `json:"blob_bytes"`
	PacksAdded      int                       `json:"packs_added"`
	BytesAdded      int64                     `json:"bytes_added"`
	DurationSeconds float64                   `json:"duration_seconds"`
	Coverage        *backupapp.BackupCoverage `json:"coverage,omitempty"`
	CoverageWarning string                    `json:"coverage_warning,omitzero"`
	// RepositoryWarning is set only on the result of a capture.
	RepositoryWarning string `json:"repository_warning,omitzero" doc:"Set on a new capture when the backup folder is not separate from the vault."`
}

// BackupSnapshotList is returned as an object so later pagination can be
// added without changing a top-level JSON array contract.
type BackupSnapshotList struct {
	Repository *BackupRepository `json:"repository,omitempty"`
	Items      []BackupSnapshot  `json:"items"`
}

// BackupProgress is one structured update from a long-running backup
// operation. Totals are zero when Kit cannot know them in advance.
type BackupProgress struct {
	Stage      string `json:"stage"`
	Done       int64  `json:"done"`
	Total      int64  `json:"total"`
	BytesDone  int64  `json:"bytes_done"`
	BytesTotal int64  `json:"bytes_total"`
	Final      bool   `json:"final"`
}

// BackupCreateEvent is one line of the backup-create NDJSON stream. A result
// or error is terminal; progress may appear zero or more times before it.
type BackupCreateEvent struct {
	Type     string          `json:"type" enum:"progress,result,error"`
	Progress *BackupProgress `json:"progress,omitempty"`
	Snapshot *BackupSnapshot `json:"snapshot,omitempty"`
	Error    *Error          `json:"error,omitempty"`
}

// BackupVerifyProblem identifies one repository-integrity failure and the
// snapshot whose logical state exposed it.
type BackupVerifyProblem struct {
	SnapshotID string `json:"snapshot_id"`
	Detail     string `json:"detail"`
}

// BackupVerifyReport summarizes one completed repository verification pass.
// Problems are findings rather than transport failures, so the API returns the
// complete report and lets callers decide how to present a failed proof.
type BackupVerifyReport struct {
	Snapshots    []string              `json:"snapshots"`
	BlobsChecked int64                 `json:"blobs_checked"`
	BytesRead    int64                 `json:"bytes_read"`
	Problems     []BackupVerifyProblem `json:"problems"`
}

// BackupVerifyEvent is one line of the backup-verify NDJSON stream. A report
// or error is terminal; progress may appear zero or more times before it.
type BackupVerifyEvent struct {
	Type     string              `json:"type" enum:"progress,result,error"`
	Progress *BackupProgress     `json:"progress,omitempty"`
	Report   *BackupVerifyReport `json:"report,omitempty"`
	Error    *Error              `json:"error,omitempty"`
}

// BackupRestoreFallback summarizes content that could not retain its source
// pack representation and was verified and published loose instead.
type BackupRestoreFallback struct {
	Reason string `json:"reason" enum:"pack_container_limit,pack_footer_limit,pack_entry_count_limit,pack_encoding,pack_publication,blob_limit"`
	Count  int    `json:"count" minimum:"1"`
}

// BackupRestoreProof makes the successful restore contract explicit to API
// clients. A restore report is returned only after all three checks pass.
type BackupRestoreProof struct {
	ContentVerified bool `json:"content_verified"`
	SQLiteIntegrity bool `json:"sqlite_integrity"`
	ManifestStats   bool `json:"manifest_stats"`
}

// BackupRestoreReport summarizes a completely materialized and proved vault.
type BackupRestoreReport struct {
	SnapshotID      string                  `json:"snapshot_id"`
	Target          string                  `json:"target"`
	DatabasePath    string                  `json:"database_path"`
	DatabaseBytes   int64                   `json:"database_bytes"`
	DocumentBlobs   int64                   `json:"document_blobs"`
	DocumentBytes   int64                   `json:"document_bytes"`
	PackedBlobs     int64                   `json:"packed_blobs"`
	LooseBlobs      int64                   `json:"loose_blobs"`
	Packs           int                     `json:"packs"`
	Fallbacks       []BackupRestoreFallback `json:"fallbacks"`
	ExtrasFiles     int                     `json:"extras_files"`
	DurationSeconds float64                 `json:"duration_seconds"`
	Proof           BackupRestoreProof      `json:"proof"`
	Storage         *StorageStatus          `json:"storage,omitempty"`
	StorageWarning  string                  `json:"storage_warning,omitzero"`
}

// BackupRestoreEvent is one line of the backup-restore NDJSON stream. A report
// or error is terminal; progress may appear zero or more times before it.
type BackupRestoreEvent struct {
	Type     string               `json:"type" enum:"progress,result,error"`
	Progress *BackupProgress      `json:"progress,omitempty"`
	Report   *BackupRestoreReport `json:"report,omitempty"`
	Error    *Error               `json:"error,omitempty"`
}

func fromStoreNode(n corestore.Node) Node {
	out := Node{
		ID: n.ID, ParentID: n.ParentID, Name: n.Name, Kind: n.Kind,
		CurrentVersionID: n.CurrentVersionID, BlobHash: n.BlobHash, MD5: n.MD5,
		Size: n.Size, MimeType: n.MimeType, Revision: n.Revision,
		CreatedAt: n.CreatedAt, ModifiedAt: n.ModifiedAt,
	}
	if n.TrashedAt != nil {
		out.TrashedAt = *n.TrashedAt
	}
	return out
}

func fromStoreContentVersion(v corestore.ContentVersion) ContentVersion {
	return ContentVersion{
		ID: v.ID, NodeID: v.NodeID, BlobHash: v.BlobHash, MD5: v.MD5, Size: v.Size,
		MimeType: v.MimeType, RecordedAt: v.RecordedAt, NodeRevision: v.NodeRevision,
		IntroducedOperationID: v.IntroducedOperationID,
		TransitionKind:        v.TransitionKind, SourceVersionID: v.SourceVersionID,
	}
}

func fromStoreSourceMetadata(view peoplestore.SourceMetadataView, redactSensitive bool) *SourceMetadata {
	fields := view.Metadata.Fields
	if redactSensitive {
		fields = make([]document.SourceMetadataFieldV1, 0, len(view.Metadata.Fields))
		for _, field := range view.Metadata.Fields {
			if !field.Sensitive {
				fields = append(fields, field)
			}
		}
	}
	return &SourceMetadata{ContractVersion: view.Metadata.ContractVersion,
		ExtractorFingerprint: view.Generation.ExtractorFingerprint,
		Checksum:             view.Generation.Checksum, Fields: fields,
		Warnings: view.Metadata.Warnings, Attachment: view.Attachment}
}

func fromStoreProvenanceFact(fact corestore.ProvenanceFact) ProvenanceFact {
	return ProvenanceFact{
		URLFetch: ingest.ParseURLFetch(fact.SourceKind, fact.SourceDescription),
		Identity: fact.Identity, NodeID: fact.NodeID, IngestID: fact.IngestID,
		IngestStartedAt: fact.IngestStartedAt, SourceKind: fact.SourceKind,
		SourceDescription: fact.SourceDescription, OriginalPath: fact.OriginalPath,
		OriginalMTime: fact.OriginalMTime, Supersedes: fact.Supersedes, Active: fact.Active,
	}
}

func fromStoreProvenanceAppend(result corestore.ProvenanceAppendResult) ProvenanceAppendReceipt {
	return ProvenanceAppendReceipt{
		Node: fromStoreNode(result.Node), Path: result.Path,
		Fact: fromStoreProvenanceFact(result.Fact),
	}
}

func fromStoreVersionPruneResult(result store.VersionPruneResult) VersionPruneReport {
	report := VersionPruneReport{
		Node: fromStoreNode(result.Node), Candidates: []ContentVersion{},
		DependencyRetained: []ContentVersion{}, Cutoff: result.Cutoff,
		LogicalBytes: result.LogicalBytes, UniqueBlobs: result.UniqueBlobs,
		SharedBlobs: result.SharedBlobs, ReleasableBlobs: result.ReleasableBlobs,
		ReleasableBytes:              result.ReleasableBytes,
		LooseBlobsPendingGC:          result.LooseBlobsPendingGC,
		LooseBytesPendingGC:          result.LooseBytesPendingGC,
		PackedBlobsPendingRepack:     result.PackedBlobsPendingRepack,
		PackedBytesPendingRepack:     result.PackedBytesPendingRepack,
		MixedBlobsPendingMaintenance: result.MixedBlobsPendingMaintenance,
		DeletedVersions:              result.DeletedVersions,
		CheckpointRequired:           result.CheckpointRequired,
		Changed:                      result.Changed, Run: result.Run,
	}
	for _, version := range result.Candidates {
		report.Candidates = append(report.Candidates, fromStoreContentVersion(version))
	}
	for _, version := range result.DependencyRetained {
		report.DependencyRetained = append(
			report.DependencyRetained, fromStoreContentVersion(version),
		)
	}
	if result.Checkpoint != nil {
		checkpoint := fromStoreContentVersion(*result.Checkpoint)
		report.Checkpoint = &checkpoint
	}
	return report
}

func fromStoreContentReference(ref processingstore.ContentReference) ContentReference {
	return ContentReference{
		Version: fromStoreContentVersion(ref.Version), Node: fromStoreNode(ref.Node),
		Path: ref.Path, IsCurrent: ref.IsCurrent,
	}
}

func fromStoreTag(tag vaultrecord.Tag) Tag {
	return Tag{
		ID: tag.ID, Name: tag.Name, Revision: tag.Revision,
		AssignmentCount: tag.AssignmentCount,
	}
}
