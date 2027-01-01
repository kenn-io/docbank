package docbank

import (
	"io"
	"time"

	"go.kenn.io/kit/packstore"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/ingest"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/photostore"
	internalprocessing "go.kenn.io/docbank/internal/processing"
	"go.kenn.io/docbank/internal/store"
)

const (
	// MaxDocumentSourceFenceIDs bounds the stable content-version authority a
	// consumer may supply to one search or coverage request.
	MaxDocumentSourceFenceIDs = internalprocessing.MaxSourceFenceIDs
	// DefaultDocumentSearchLimit is used when DocumentSearchRequest.Limit is zero.
	DefaultDocumentSearchLimit = internalprocessing.DefaultSearchLimit
	// MaxDocumentSearchLimit bounds one public document-search response.
	MaxDocumentSearchLimit = internalprocessing.MaxSearchLimit
	// MaxRenditionBytes bounds one embedded rendition read.
	MaxRenditionBytes = internalprocessing.MaxRenditionBytes
)

// DocumentEventBuild is the durable progress receipt for one full timeline rebuild.
type DocumentEventBuild struct {
	OperationID        string
	State              string
	DeriverFingerprint string
	TargetEpoch        int64
	Scanned            int64
	Published          int64
	Failed             int64
	Unavailable        int64
	StartedAt          string
	UpdatedAt          string
	FinishedAt         *string
}

// DocumentEventCoverage reports current-file timeline derivation and safe
// operator diagnostics.
type DocumentEventCoverage struct {
	Selected             int64
	Indexed              int64
	Pending              int64
	Failed               int64
	Unavailable          int64
	MissingMetadata      int64
	InvalidDates         int64
	UnboundProvenance    int64
	OperationalFallbacks int64
	ContractVersion      string
	DeriverFingerprint   string
	InputEpoch           int64
	PublicationEpoch     int64
}

// DocumentPeopleBuild is the durable progress receipt for one full person-attribution rebuild.
type DocumentPeopleBuild struct {
	OperationID, RequestSHA256, ResolverFingerprint, State string
	TargetEpoch, Scanned, Published, Failed                int64
	StartedAt, UpdatedAt, FinishedAt                       string
}

// DocumentPeopleCoverage reports current-file person-attribution coverage.
type DocumentPeopleCoverage struct {
	ContractVersion, ResolverFingerprint                                     string
	BindingEpoch, PublicationEpoch                                           int64
	Published, Pending, Failed, Unavailable                                  int64
	UnresolvedActors, SuppressedActors, UnresolvedCustodians, OpenCandidates int64
	CandidateQueueFull                                                       bool
}

// ProcessingOptions binds named portable profiles to process-local provider
// implementations. Secrets remain inside the provider values; profiles and
// plans contain only immutable non-secret identity.
type ProcessingOptions struct {
	// SuppliedMediaEmbeddingProfile copies only chunk embedding bindings and
	// runtimes from this configured profile into built-in supplied-transcript.
	// Empty preserves the lexical-only default. Captions are not affected.
	SuppliedMediaEmbeddingProfile string
	// MediaMaxBytes lowers the streaming media source ceiling. Zero defaults to
	// 4 GiB; values above 4 GiB or below zero are rejected.
	MediaMaxBytes int64
	Profiles      map[string]ProcessingProfileConfig
	// SpoolDirectory selects an existing absolute directory for private upload
	// copies. The default is the vault's blob temporary directory. One open Vault
	// owns the directory until Close; another owner returns ErrProcessingSpoolLocked.
	SpoolDirectory string
}

type EmbeddingFailureClass string

const (
	EmbeddingFailureTransient EmbeddingFailureClass = "transient"
	EmbeddingFailurePermanent EmbeddingFailureClass = "permanent"
	EmbeddingFailureCapacity  EmbeddingFailureClass = "capacity"
)

// EmbeddingErrorClassifier lets an embedded provider preserve its retry and
// capacity semantics without exposing provider-specific errors to core.
type EmbeddingErrorClassifier func(error) (EmbeddingFailureClass, time.Duration)

// ProcessingProfileConfig supplies the exact providers executable for one
// named portable profile. EmbeddingProviders and EmbeddingDisclosures are keyed
// by binding name. Every operator_network or hosted_provider provider requires
// an explicit Endpoint in its disclosure; New rejects missing or invalid
// endpoints. A local_process provider may use a zero disclosure.
type ProcessingProfileConfig struct {
	Profile              document.ProcessingProfileV1
	RenditionProvider    document.RenditionProvider
	RenditionDisclosure  ProcessingRuntimeDisclosure
	EmbeddingProviders   map[string]document.EmbeddingProvider
	EmbeddingDisclosures map[string]ProcessingRuntimeDisclosure
	EmbeddingClassifiers map[string]EmbeddingErrorClassifier
	Tokenizers           map[string]document.Tokenizer
}

// MediaTimestamp preserves a source timestamp claim without inferring a time
// when the caller supplied partial, named-zone, omitted, or invalid evidence.
type MediaTimestamp struct {
	Normalized     string `json:"normalized"`
	Raw            string `json:"raw"`
	Precision      string `json:"precision"`
	Timezone       string `json:"timezone"`
	ZoneText       string `json:"zone_text,omitempty"`
	OffsetSeconds  *int   `json:"offset_seconds,omitempty"`
	FractionDigits int    `json:"fraction_digits"`
}

type MediaProcessingRequest struct {
	Profile         string `json:"profile"`
	SuppliedInputID string `json:"supplied_input_id,omitempty"`
}

type MediaOccurrenceInput struct {
	Ref          string         `json:"ref"`
	Revision     string         `json:"revision"`
	Filename     string         `json:"filename"`
	PersonRef    string         `json:"person_ref,omitempty"`
	SpeakerLabel string         `json:"speaker_label,omitempty"`
	Message      MediaTimestamp `json:"message"`
}

// SuppliedMediaRequest retains exact caller-provided WAV, MP3, or M4A bytes. A nil
// Processing value means retention only.
type SuppliedMediaRequest struct {
	OperationID              string
	Content                  io.Reader
	Filename                 string
	MediaType                string
	SHA256                   string
	ByteLength               int64
	ExistingContentVersionID string
	Occurrence               MediaOccurrenceInput
	Processing               *MediaProcessingRequest
}

type RemoteRecordingRequest struct {
	OperationID       string
	ReferenceURL      string
	CanonicalURL      string
	ProviderHint      string
	CredentialBinding string
	Acquire           bool
	Occurrence        MediaOccurrenceInput
	Processing        *MediaProcessingRequest
}

type MediaReceipt struct {
	VaultUID         string `json:"vault_uid"`
	SourceID         string `json:"source_id"`
	SourceVersionID  string `json:"source_version_id,omitempty"`
	ContentVersionID string `json:"content_version_id,omitempty"`
	OccurrenceID     string `json:"occurrence_id,omitempty"`
	OperationID      string `json:"operation_id"`
	JobID            string `json:"job_id,omitempty"`
	Outcome          string `json:"outcome,omitempty"`
	OperationState   string `json:"operation_state"`
	CoverageState    string `json:"coverage_state"`
	SuppliedInputID  string `json:"supplied_input_id,omitempty"`
}

type MediaTranscriptRequest struct {
	SourceID         string
	SourceVersionID  string
	ContentVersionID string
}

type MediaTranscriptUnit struct {
	Text     string
	TimeSpan *MediaTimeSpan
	Speaker  string
}

type MediaTranscriptEvidence struct {
	ProfileFingerprint string
	EvidenceChecksum   string
	ArtifactSHA256     string
	SpeechState        string
	Language           string
	BuildID            string
	SuppliedInputID    string
	Origin             string
	Completeness       string
	Truncated          bool
	HasOmissions       bool
	Units              []MediaTranscriptUnit
}

type MediaTranscript struct {
	ContractVersion  string
	NodeID           int64
	SourceSHA256     string
	VaultUID         string
	SourceID         string
	SourceVersionID  string
	ContentVersionID string
	EvidenceState    string
	CoverageState    string
	OperationState   string
	Transcript       *MediaTranscriptEvidence
}

type MediaArtifactRequest struct {
	OperationID, SourceID, OccurrenceID string
	Kind, Origin, Provider, Language    string
	Filename, MediaType, SHA256         string
	ByteLength                          int64
	Content                             io.Reader
}

type MediaListOptions struct {
	Cursor, SourceID string
	Limit            int
}

type MediaSourceRow struct {
	SourceID, SourceVersionID, ContentVersionID, Filename, CaptureLabel string
	Outcome, CoverageState, Excerpt                                     string
}

type MediaSourcePage struct {
	Items      []MediaSourceRow
	Total      int
	NextCursor string
}

type MediaOccurrenceRow struct {
	OccurrenceID, SourceID, SourceVersionID, Ref, Revision string
	Filename, PersonRef, SpeakerLabel                      string
	Message                                                MediaTimestamp
}

type MediaOccurrencePage struct {
	Items      []MediaOccurrenceRow
	Total      int
	NextCursor string
}

// ProcessingSelector binds work to one stable node, immutable content
// version, and named processing profile.
type ProcessingSelector struct {
	NodeID           int64  `json:"node_id"`
	ContentVersionID string `json:"content_version_id"`
	Profile          string `json:"profile"`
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

// ProcessingRuntimeDisclosure is the complete non-secret runtime identity and
// provider-visible data policy reviewed for one processing hop. When configuring
// a network provider, Endpoint must name its HTTP(S) destination without URL
// credentials, query parameters, or a fragment. Local providers accept only an
// empty Endpoint or "in-process". Docbank fills omitted processor and deployment
// identities from the provider and profile and derives metadata and retention
// classes. Disclosures are included in the reviewed processing plan fingerprint.
type ProcessingRuntimeDisclosure struct {
	ImmediateProcessor    string   `json:"immediate_processor"`
	UltimateProcessor     string   `json:"ultimate_processor"`
	Endpoint              string   `json:"endpoint"`
	Deployment            string   `json:"deployment"`
	Model                 string   `json:"model,omitzero"`
	ModelRevision         string   `json:"model_revision,omitzero"`
	VectorSpace           string   `json:"vector_space,omitzero"`
	MetadataClasses       []string `json:"metadata_classes"`
	RetainedArtifactRoles []string `json:"retained_artifact_roles"`
}

type ProcessingEstimate struct {
	Scope         string `json:"scope,omitzero"`
	SourceBytes   int64  `json:"source_bytes"`
	ProviderCalls int    `json:"provider_calls"`
	VectorSpaces  int    `json:"vector_spaces"`
}

// ProcessingPlan is the complete bounded disclosure reviewed before work is
// enqueued. Fingerprint covers every other field.
type ProcessingPlan struct {
	Fingerprint        string              `json:"fingerprint"`
	VaultUID           string              `json:"vault_uid"`
	Selector           ProcessingSelector  `json:"selector"`
	ProfileFingerprint string              `json:"profile_fingerprint"`
	Flow               []ProcessingFlowHop `json:"flow"`
	DisclosedClasses   []string            `json:"disclosed_classes"`
	RetainedClasses    []string            `json:"retained_classes"`
	Estimate           ProcessingEstimate  `json:"estimate"`
	ConsentRequired    bool                `json:"consent_required"`
	BackupConsequence  string              `json:"backup_consequence"`
	// RenditionIneligibleReason is set when local inspection refuses to send
	// this source to the rendition provider; starting the plan then fails with
	// ErrRenditionSourceIneligible.
	RenditionIneligibleReason string `json:"rendition_ineligible_reason,omitzero"`
	FailureCharacters         int    `json:"failure_characters,omitzero"`
	FailureCharacterLimit     int    `json:"failure_character_limit,omitzero"`
}

type StartProcessingRequest struct {
	PlanRequest     ProcessingPlanRequest `json:"plan_request"`
	PlanFingerprint string                `json:"plan_fingerprint"`
	Consent         bool                  `json:"consent"`
	// RetryUnknownOutcome confirms a new upload when the provider may have
	// received the previous one. It does not grant consent.
	RetryUnknownOutcome bool `json:"retry_unknown_outcome,omitzero"`
}

type ProcessingConsentGrantRequest struct {
	PlanRequest     ProcessingPlanRequest
	PlanFingerprint string
	ExpiresAt       *time.Time
}

type ProcessingConsentGrant struct {
	PlanFingerprint, ProfileFingerprint string
	ExpiresAt                           *time.Time
}

type ProcessingConsentRevocation struct{ RevokedAt time.Time }

type ProcessingJob struct {
	ID                 string   `json:"id"`
	RenditionJobID     string   `json:"rendition_job_id,omitzero"`
	AttachmentID       string   `json:"attachment_id,omitzero"`
	EmbeddingJobIDs    []string `json:"embedding_job_ids"`
	ProfileFingerprint string   `json:"profile_fingerprint"`
	ContentVersionID   string   `json:"content_version_id"`
}

type ProcessingStatusRequest struct {
	JobID string `json:"job_id"`
}

type ProcessingStatus struct {
	ReusedRows    int    `json:"reused_rows"`
	ProviderCalls int    `json:"provider_calls"`
	JobID         string `json:"job_id"`
	State         string `json:"state"`
	Phase         string `json:"phase"`
	FailureCode   string `json:"failure_code,omitzero"`
	// Both are set when the text exceeded the profile's max_document_chars
	// or max_transcript_chars.
	FailureCharacters     int      `json:"failure_characters,omitzero"`
	FailureCharacterLimit int      `json:"failure_character_limit,omitzero"`
	EmbeddingJobIDs       []string `json:"embedding_job_ids"`
	CompletedBindings     int      `json:"completed_bindings"`
}

type RenditionRequest struct {
	Selector ProcessingSelector `json:"selector"`
	MaxBytes int64              `json:"max_bytes,omitzero"`
}

// RenditionContent exposes one exact active sanitized-Markdown artifact. The
// reader holds a vault lifecycle lease until Close.
type RenditionContent struct {
	VaultUID           string
	NodeID             int64
	ContentVersionID   string
	ProfileFingerprint string
	AttachmentID       string
	BuildID            string
	ArtifactID         string
	SHA256             string
	Size               int64
	Completeness       string
	Warnings           []string
	Reader             VerifiedReadCloser
}

// EvidenceWindowRequest pins a bounded Unicode read to exact current/live
// content and its active sanitized-Markdown rendition. Zero MaxChars selects
// 8,000 characters; explicit limits may not exceed 16,000.
type EvidenceWindowRequest struct {
	VaultUID              string `json:"vault_uid"`
	NodeID                int64  `json:"node_id"`
	ContentVersionID      string `json:"content_version_id"`
	ContentSHA256         string `json:"content_sha256"`
	RenditionAttachmentID string `json:"rendition_attachment_id"`
	BuildID               string `json:"build_id"`
	RenditionSHA256       string `json:"rendition_sha256"`
	Offset                int    `json:"offset,omitzero"`
	MaxChars              int    `json:"max_chars,omitzero"`
}

// EvidenceWindow carries catalog identities and exclusive Unicode offsets.
// RenditionSHA256 is the catalog digest, not a fresh whole-artifact verification.
// ResponseBytes counts UTF-8 bytes in Text, before JSON encoding.
type EvidenceWindow struct {
	VaultUID              string `json:"vault_uid"`
	NodeID                int64  `json:"node_id"`
	ContentVersionID      string `json:"content_version_id"`
	ContentSHA256         string `json:"content_sha256"`
	RenditionAttachmentID string `json:"rendition_attachment_id"`
	BuildID               string `json:"build_id"`
	RenditionSHA256       string `json:"rendition_sha256"`
	Text                  string `json:"text"`
	ActualStart           int    `json:"actual_start"`
	ActualEnd             int    `json:"actual_end"`
	NextOffset            int    `json:"next_offset"`
	EOF                   bool   `json:"eof"`
	ResponseBytes         int    `json:"response_bytes"`
	MediaType             string `json:"media_type"`
}

type DocumentSourceFence struct {
	VaultUID          string   `json:"vault_uid"`
	ContentVersionIDs []string `json:"content_version_ids"`
}

type CoverageRequest struct {
	Profile string              `json:"profile"`
	Fence   DocumentSourceFence `json:"fence"`
}

type CoverageClass struct {
	Name                      string `json:"name"`
	Required                  bool   `json:"required"`
	State                     string `json:"state"`
	Complete                  int    `json:"complete"`
	Unavailable               int    `json:"unavailable"`
	Stale                     int    `json:"stale"`
	Ineligible                int    `json:"ineligible"`
	Rebuilding                int    `json:"rebuilding"`
	PreviousGenerationServing int    `json:"previous_generation_serving"`
	Total                     int    `json:"total"`
}

type CoverageReport struct {
	VaultUID           string          `json:"vault_uid"`
	ProfileFingerprint string          `json:"profile_fingerprint"`
	State              string          `json:"state"`
	Renditions         CoverageClass   `json:"renditions"`
	Embeddings         []CoverageClass `json:"embeddings"`
}

type DocumentSearchMode string

const (
	DocumentSearchAuto     DocumentSearchMode = "auto"
	DocumentSearchLexical  DocumentSearchMode = "lexical"
	DocumentSearchSemantic DocumentSearchMode = "semantic"
	DocumentSearchHybrid   DocumentSearchMode = "hybrid"
)

type DocumentSearchRequest struct {
	AsOf         string                        `json:"as_of,omitzero"`
	MediaSources []DocumentMediaSourceSelector `json:"media_sources,omitzero"`
	Query        string                        `json:"query"`
	Mode         DocumentSearchMode            `json:"mode"`
	Limit        int                           `json:"limit,omitzero"`
	Profile      string                        `json:"profile"`
	BindingID    string                        `json:"binding_id,omitzero"`
	Fence        DocumentSourceFence           `json:"fence"`

	Explain      bool `json:"explain,omitzero"`
	ContentFirst bool `json:"content_first,omitzero"`
}

// MediaTimeSpan identifies one exact half-open interval in retained media.
type MediaTimeSpan struct {
	StartMS int64 `json:"start_ms"`
	EndMS   int64 `json:"end_ms"`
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
	TimeSpan               *MediaTimeSpan        `json:"time_span,omitempty"`
}

type DocumentMediaSource struct {
	SourceID         string `json:"source_id"`
	SourceVersionID  string `json:"source_version_id"`
	ContentVersionID string `json:"content_version_id"`
}

type DocumentMediaSourceSelector struct {
	SourceID         string   `json:"source_id"`
	SourceVersionID  string   `json:"source_version_id"`
	ContentVersionID string   `json:"content_version_id"`
	SuppliedInputIDs []string `json:"supplied_input_ids,omitzero"`
}

type DocumentSearchTrace struct {
	Code  string `json:"code"`
	Count int    `json:"count"`
}

type DocumentResultValidity struct {
	EffectiveFrom string                      `json:"effective_from,omitzero"`
	EffectiveTo   string                      `json:"effective_to,omitzero"`
	State         string                      `json:"state"`
	SupersededBy  []DocumentValiditySuccessor `json:"superseded_by"`
}

type DocumentValiditySuccessor struct {
	EffectiveFrom string `json:"effective_from,omitzero"`
	NodeID        int64  `json:"node_id"`
	Path          string `json:"path"`
}

type DocumentSearchResult struct {
	Validity         *DocumentResultValidity     `json:"validity,omitzero"`
	VaultUID         string                      `json:"vault_uid"`
	NodeID           int64                       `json:"node_id"`
	ContentVersionID string                      `json:"content_version_id"`
	Rank             int                         `json:"rank"`
	Score            float64                     `json:"score"`
	Path             string                      `json:"path"`
	Excerpt          string                      `json:"excerpt,omitzero"`
	LexicalRank      int                         `json:"lexical_rank,omitzero"`
	SemanticRank     int                         `json:"semantic_rank,omitzero"`
	Evidence         []DocumentEvidenceReference `json:"evidence"`
}

type DocumentSearchCoverage struct {
	BindingRequired   bool   `json:"binding_required"`
	ScopedDocuments   int    `json:"scoped_documents"`
	CompleteDocuments int    `json:"complete_documents"`
	State             string `json:"state"`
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
	AsOf                 string                   `json:"as_of"`
	MediaSelections      []DocumentMediaSelection `json:"media_selections,omitzero"`
	MediaSourceSelection bool                     `json:"media_source_selection,omitzero"`
	RequestedMode        DocumentSearchMode       `json:"requested_mode"`
	ActualMode           DocumentSearchMode       `json:"actual_mode"`
	Coverage             DocumentSearchCoverage   `json:"coverage"`
	Degradations         []string                 `json:"degradations"`
	Results              []DocumentSearchResult   `json:"results"`
	Truncated            bool                     `json:"truncated"`
	Trace                []DocumentSearchTrace    `json:"trace"`
}

// ContentIdentity is the canonical identity of uncompressed document bytes.
type ContentIdentity struct {
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

// Node is the current projection of one stable virtual-tree identity.
type Node struct {
	ID               int64   `json:"id"`
	ParentID         *int64  `json:"parent_id,omitempty"`
	Name             string  `json:"name"`
	Kind             string  `json:"kind"`
	CurrentVersionID string  `json:"current_version_id,omitzero"`
	BlobHash         string  `json:"blob_hash,omitzero"`
	MD5              string  `json:"md5,omitzero"`
	Size             int64   `json:"size"`
	MediaType        string  `json:"media_type,omitzero"`
	Revision         int64   `json:"revision"`
	CreatedAt        string  `json:"created_at"`
	ModifiedAt       string  `json:"modified_at"`
	TrashedAt        *string `json:"trashed_at,omitempty"`
}

// ContentVersion is one immutable byte identity in a stable file's history.
type ContentVersion struct {
	ID                    string  `json:"id"`
	NodeID                int64   `json:"node_id"`
	BlobHash              string  `json:"blob_hash"`
	MD5                   string  `json:"md5,omitzero"`
	Size                  int64   `json:"size"`
	MediaType             string  `json:"media_type,omitzero"`
	RecordedAt            string  `json:"recorded_at"`
	NodeRevision          int64   `json:"node_revision"`
	IntroducedOperationID string  `json:"introduced_operation_id"`
	TransitionKind        string  `json:"transition_kind"`
	SourceVersionID       *string `json:"source_version_id,omitempty"`
}

// SourceMetadataAttachment contains path and ingest facts joined to source
// metadata for one exact content version. Path-derived fields are present only
// when the requested version is the live node head.
type SourceMetadataAttachment struct {
	NodeID           int64  `json:"node_id"`
	ContentVersionID string `json:"content_version_id"`
	Filename         string `json:"filename,omitempty"`
	Extension        string `json:"extension,omitempty"`
	Path             string `json:"path,omitempty"`
	SourcePath       string `json:"source_path,omitempty"`
	IngestedAt       string `json:"ingested_at,omitempty"`
	FilesystemMTime  string `json:"filesystem_mtime,omitempty"`
}

// SourceMetadata is immutable evidence extracted from one exact content
// version, plus attachment facts joined for that version. Fields include
// sensitive local evidence; the embedding application owns disclosure policy.
type SourceMetadata struct {
	Version              ContentVersion                     `json:"version"`
	ContractVersion      string                             `json:"contract_version"`
	ExtractorFingerprint string                             `json:"extractor_fingerprint"`
	Checksum             string                             `json:"checksum"`
	Fields               []document.SourceMetadataFieldV1   `json:"fields"`
	Warnings             []document.SourceMetadataWarningV1 `json:"warnings"`
	Attachment           SourceMetadataAttachment           `json:"attachment"`
}

// VisualPreview is the active deterministic preview result for one exact
// content version. Output is populated only when State is ready; Failure is
// populated for unsupported and failed results.
type VisualPreview struct {
	Version           ContentVersion                   `json:"version"`
	GenerationID      string                           `json:"generation_id"`
	RecipeFingerprint string                           `json:"recipe_fingerprint"`
	Checksum          string                           `json:"checksum"`
	State             document.VisualPreviewState      `json:"state"`
	Recipe            document.VisualPreviewRecipeV1   `json:"recipe"`
	Output            *document.VisualPreviewOutputV1  `json:"output,omitempty"`
	Failure           *document.VisualPreviewFailureV1 `json:"failure,omitempty"`
	CreatedAt         string                           `json:"created_at"`
	PublishedAt       string                           `json:"published_at"`
}

// ProvenanceSource describes an application-neutral origin for one immutable
// document creation. Reference may be a URI, archive key, filesystem path, or
// another stable source-local identifier; Docbank does not interpret it.
type ProvenanceSource struct {
	Kind        string     `json:"kind"`
	Description string     `json:"description"`
	Reference   string     `json:"reference"`
	ModifiedAt  *time.Time `json:"modified_at,omitempty"`
}

// ProvenanceFact is one immutable statement about where a document came from.
// Superseded facts remain visible; Active marks the current unsuperseded facts.
type ProvenanceFact struct {
	Identity          string  `json:"identity"`
	NodeID            int64   `json:"node_id"`
	IngestID          string  `json:"ingest_id"`
	RecordedAt        string  `json:"recorded_at"`
	SourceKind        string  `json:"source_kind"`
	SourceDescription string  `json:"source_description"`
	SourceReference   string  `json:"source_reference"`
	SourceModifiedAt  *string `json:"source_modified_at,omitempty"`
	Supersedes        *string `json:"supersedes,omitempty"`
	Active            bool    `json:"active"`
}

const (
	DefaultProvenanceLimit = 100
	MaxProvenanceLimit     = corestore.MaxProvenancePageSize
)

// ProvenanceOptions selects one bounded newest-first provenance page.
type ProvenanceOptions struct {
	Limit  int
	Offset int
}

// ProvenancePage binds origin history to a transactionally consistent node.
// Path is empty when the node is in trash.
type ProvenancePage struct {
	Node   Node             `json:"node"`
	Path   string           `json:"path,omitzero"`
	Items  []ProvenanceFact `json:"items"`
	Total  int              `json:"total"`
	Limit  int              `json:"limit"`
	Offset int              `json:"offset"`
}

// ProvenanceAppendOptions describes one origin assertion added after ingest.
// A zero IfRevision is unconditional for embedded callers; a positive value
// must match the node's current revision.
// Supersedes may name an active caller-supplied fact on the same node,
// including create-time provenance, but never an operational ingest fact.
type ProvenanceAppendOptions struct {
	Source     ProvenanceSource
	Supersedes *string
	IfRevision int64
}

// ProvenanceAppendReceipt binds the appended fact to the resulting node and
// its transactionally captured path.
type ProvenanceAppendReceipt struct {
	Node Node           `json:"node"`
	Path string         `json:"path,omitzero"`
	Fact ProvenanceFact `json:"fact"`
}

// PutReceipt proves the computed identity and resulting logical authority.
type PutReceipt struct {
	Node            Node            `json:"node"`
	Version         ContentVersion  `json:"version"`
	Computed        ContentIdentity `json:"computed"`
	Physical        PhysicalContent `json:"physical"`
	Created         bool            `json:"created"`
	PhysicalCreated bool            `json:"physical_created"`
	Replaced        bool            `json:"replaced"`
}

// RepairReceipt proves the replacement bytes and reports the resulting
// physical authority without changing any logical node or version.
type RepairReceipt struct {
	Computed            ContentIdentity `json:"computed"`
	Physical            PhysicalContent `json:"physical"`
	ReferencesPreserved int64           `json:"references_preserved"`
}

// RevisionOptions applies an optional lost-update guard to one tree mutation.
// Zero is unconditional; a positive value must match the node's revision.
type RevisionOptions struct {
	IfRevision int64 `json:"if_revision,omitzero"`
}

// MutationReceipt binds the resulting node projection to the canonical path
// captured in the same metadata transaction.
type MutationReceipt struct {
	Node Node   `json:"node"`
	Path string `json:"path"`
}

// BatchMoveItem identifies one live source either by SourcePath or by stable
// NodeID plus IfRevision. DestinationPath is an exact final coordinate
// whose parent is resolved in the batch's planned final tree.
type BatchMoveItem struct {
	SourcePath      string `json:"source_path,omitzero"`
	NodeID          int64  `json:"node_id,omitzero"`
	IfRevision      int64  `json:"if_revision,omitzero"`
	DestinationPath string `json:"destination_path"`
}

// BatchMoveReceipt binds one request to its stable node and transactional
// pre/post coordinates.
type BatchMoveReceipt struct {
	Node     Node   `json:"node"`
	FromPath string `json:"from_path"`
	Path     string `json:"path"`
}

// MaxBatchMoves is the largest all-or-nothing reorganization accepted by one
// embedded or daemon operation.
const MaxBatchMoves = store.MaxBatchMoves

// TrashEmptyOptions sets the batch target for one trash-empty preview or execution.
// Complete photo groups may exceed MaxRoots; zero uses DefaultTrashEmptyMaxRoots.
// DryRun never deletes candidates.
type TrashEmptyOptions struct {
	OlderThan time.Duration `json:"older_than"`
	MaxRoots  int           `json:"max_roots,omitzero"`
	DryRun    bool          `json:"dry_run"`
}

// TrashEmptyReport summarizes one bounded batch of eligible trash roots. Held
// counts roots the batch reached but kept because a connected photo member is
// live, too new, or retained.
type TrashEmptyReport struct {
	Candidates int64 `json:"candidates"`
	Held       int64 `json:"held"`
	Deleted    int64 `json:"deleted"`
	More       bool  `json:"more"`
	DryRun     bool  `json:"dry_run"`
}

// PhysicalContent describes the representation with current catalog
// authority. Logical identity is always SHA-256 over decoded bytes.
type PhysicalContent struct {
	Kind         string `json:"kind"`
	Encoding     string `json:"encoding"`
	LogicalBytes int64  `json:"logical_bytes"`
	StoredBytes  int64  `json:"stored_bytes"`
	PackEligible bool   `json:"pack_eligible"`
}

// LooseBacklog summarizes loose content eligible for explicit packing.
type LooseBacklog struct {
	EligibleObjects     int64 `json:"eligible_objects"`
	EligibleBytes       int64 `json:"eligible_bytes"`
	EligibleStoredBytes int64 `json:"eligible_stored_bytes"`
	RawObjects          int64 `json:"raw_objects"`
	CompressedObjects   int64 `json:"compressed_objects"`
}

// ChildrenOptions selects one bounded page of a directory's live children.
// A zero Limit uses DefaultChildrenLimit. Offset must not be negative.
type ChildrenOptions struct {
	Limit  int
	Offset int
}

// ChildrenPage is one bounded dirs-first, name-sorted child listing.
type ChildrenPage struct {
	Items  []Node `json:"items"`
	Total  int    `json:"total"`
	Limit  int    `json:"limit"`
	Offset int    `json:"offset"`
}

const (
	DefaultVersionsLimit = 100
	MaxVersionsLimit     = 1000
)

type VersionsOptions struct {
	Limit  int
	Offset int
}

type VersionsPage struct {
	Items  []ContentVersion `json:"items"`
	Total  int              `json:"total"`
	Limit  int              `json:"limit"`
	Offset int              `json:"offset"`
}

// PackOptions bounds one explicit embedded packing pass. MaxBytes is a soft
// committed raw-byte budget; zero is unlimited and negative values are
// rejected.
type PackOptions struct {
	MaxBytes int64
}

// PackReport summarizes one explicit packing and repair pass.
type PackReport struct {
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

// VerifiedReadCloser is a bounded-memory content reader. A caller must reach
// terminal io.EOF or call Verify successfully before treating bytes as valid;
// an early Close reports incomplete verification and never drains implicitly.
type VerifiedReadCloser interface {
	io.ReadCloser
	Verify() error
}

// Content binds a verified current-byte stream to its stable node projection.
type Content struct {
	Node   Node
	Reader VerifiedReadCloser
}

// VersionContent binds a verified byte stream to one immutable content version.
type VersionContent struct {
	Version ContentVersion
	Reader  VerifiedReadCloser
}

// VisualPreviewContent binds verified preview bytes to their exact cataloged
// source version and recipe result.
type VisualPreviewContent struct {
	Preview VisualPreview
	Reader  VerifiedReadCloser
}

// ContentRangeOptions selects a non-empty decoded logical byte range.
type ContentRangeOptions struct {
	Offset int64
	Length int64
}

// VersionContentRange binds a bounded logical byte stream to one immutable
// content version. Reader must be closed to release its vault lease.
type VersionContentRange struct {
	Version ContentVersion
	Offset  int64
	Length  int64
	Reader  io.ReadCloser
}

func fromStoreNode(node corestore.Node) Node {
	return Node{
		ID: node.ID, ParentID: node.ParentID, Name: node.Name, Kind: node.Kind,
		CurrentVersionID: node.CurrentVersionID, BlobHash: node.BlobHash, MD5: node.MD5,
		Size: node.Size, MediaType: node.MimeType, Revision: node.Revision,
		CreatedAt: node.CreatedAt, ModifiedAt: node.ModifiedAt, TrashedAt: node.TrashedAt,
	}
}

func fromStoreVersion(version corestore.ContentVersion) ContentVersion {
	return ContentVersion{
		ID: version.ID, NodeID: version.NodeID, BlobHash: version.BlobHash, MD5: version.MD5,
		Size: version.Size, MediaType: version.MimeType, RecordedAt: version.RecordedAt,
		NodeRevision:          version.NodeRevision,
		IntroducedOperationID: version.IntroducedOperationID,
		TransitionKind:        version.TransitionKind, SourceVersionID: version.SourceVersionID,
	}
}

func fromStoreSourceMetadata(view peoplestore.SourceMetadataView) SourceMetadata {
	attachment := view.Attachment
	return SourceMetadata{
		Version:              fromStoreVersion(view.Version),
		ContractVersion:      view.Metadata.ContractVersion,
		ExtractorFingerprint: view.Generation.ExtractorFingerprint,
		Checksum:             view.Generation.Checksum,
		Fields:               view.Metadata.Fields,
		Warnings:             view.Metadata.Warnings,
		Attachment: SourceMetadataAttachment{
			NodeID: attachment.NodeID, ContentVersionID: attachment.ContentVersionID,
			Filename: attachment.Filename, Extension: attachment.Extension,
			Path: attachment.Path, SourcePath: attachment.SourcePath,
			IngestedAt: attachment.IngestedAt, FilesystemMTime: attachment.FilesystemMTime,
		},
	}
}

func fromStoreVisualPreview(view photostore.VisualPreviewView) VisualPreview {
	generation := view.Generation
	return VisualPreview{
		Version: fromStoreVersion(view.Version), GenerationID: generation.GenerationID,
		RecipeFingerprint: generation.RecipeFingerprint, Checksum: generation.Checksum,
		State: generation.Preview.State, Recipe: generation.Preview.Recipe,
		Output: generation.Preview.Output, Failure: generation.Preview.Failure,
		CreatedAt: generation.CreatedAt, PublishedAt: view.PublishedAt,
	}
}

func fromStoreProvenance(fact corestore.ProvenanceFact) ProvenanceFact {
	fact, _ = ingest.PublicProvenance(fact)
	return ProvenanceFact{
		Identity: fact.Identity, NodeID: fact.NodeID, IngestID: fact.IngestID,
		RecordedAt: fact.IngestStartedAt, SourceKind: fact.SourceKind,
		SourceDescription: fact.SourceDescription, SourceReference: fact.OriginalPath,
		SourceModifiedAt: fact.OriginalMTime, Supersedes: fact.Supersedes,
		Active: fact.Active,
	}
}

func fromStorePhysical(physical corestore.PhysicalContent) PhysicalContent {
	return PhysicalContent{
		Kind: physical.Kind, Encoding: physical.Encoding,
		LogicalBytes: physical.LogicalBytes, StoredBytes: physical.StoredBytes,
		PackEligible: physical.PackEligible,
	}
}

func fromStoreLooseBacklog(backlog corestore.LooseBacklog) LooseBacklog {
	return LooseBacklog{
		EligibleObjects: backlog.EligibleObjects, EligibleBytes: backlog.EligibleBytes,
		EligibleStoredBytes: backlog.EligibleStoredBytes,
		RawObjects:          backlog.RawObjects, CompressedObjects: backlog.CompressedObjects,
	}
}

func fromPackStats(stats packstore.PackStats) PackReport {
	return PackReport{
		PacksSealed: stats.PacksSealed, BlobsPacked: stats.BlobsPacked,
		BytesPacked: stats.BytesPacked, PacksAdopted: stats.PacksAdopted,
		PacksRemoved: stats.PacksRemoved, PacksQuarantined: stats.PacksQuarantined,
		PacksUnreadable: stats.PacksUnreadable, RecordsDropped: stats.RecordsDropped,
		MappingsPruned: stats.MappingsPruned, BlobsMissing: stats.BlobsMissing,
		BlobsCorrupt: stats.BlobsCorrupt, BlobsDeferredOversized: stats.BlobsDeferredOversized,
		PacksDeferredOversized: stats.PacksDeferredOversized, LooseSwept: stats.LooseSwept,
		LooseOrphansRemoved:        stats.LooseOrphansRemoved,
		LooseOrphanSweepSuppressed: stats.LooseOrphanSweepSuppressed,
		BudgetExhausted:            stats.BudgetExhausted,
	}
}

// VisualPreviewSize selects a retained built-in preview recipe.
type VisualPreviewSize string

const (
	VisualPreviewGrid  VisualPreviewSize = "grid"
	VisualPreviewFit   VisualPreviewSize = "fit"
	VisualPreviewLarge VisualPreviewSize = "large"
)

type ResolveRenditionsRequest = internalprocessing.ResolveRenditionsRequest
type RenditionResolution = internalprocessing.RenditionResolution
type RenditionResolutionPage = internalprocessing.RenditionResolutionPage
