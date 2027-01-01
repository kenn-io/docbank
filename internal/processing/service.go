package processing

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math"
	"mime"
	"net/url"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/yuin/goldmark/v2/parser"
	"golang.org/x/sync/semaphore"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/docling"
	"go.kenn.io/docbank/document/embedding"
	"go.kenn.io/docbank/document/media"
	"go.kenn.io/docbank/document/mhtml"
	"go.kenn.io/docbank/document/openaicompat"
	"go.kenn.io/docbank/document/pdftext"
	"go.kenn.io/docbank/document/upload"
	"go.kenn.io/docbank/document/vision"
	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/jobs"
	"go.kenn.io/docbank/internal/maintenance"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/retrieval"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/kit/packstore"
	"uuid"
)

const (
	MaxSourceFenceIDs  = processingstore.MaxSearchSourceFenceIDs
	MaxRenditionBytes  = int64(64 << 20)
	DefaultSearchLimit = 20
	MaxSearchLimit     = 100
	timestampForm      = "2006-01-02T15:04:05.000000000Z"
	phaseEmbedding     = "embedding"
)

var (
	ErrForeignVault              = errors.New("processing source fence belongs to another vault")
	ErrProfileNotConfigured      = errors.New("processing profile is not configured")
	ErrNothingToMove             = errors.New(`nothing to move to the embedding server yet; turn on Search by meaning first`)
	ErrSemanticUnavailable       = errors.New("search by meaning is off or not set up for this profile")
	ErrSemanticNotReady          = fmt.Errorf("search by meaning isn't ready yet: %w", ErrSemanticUnavailable)
	ErrPlanChanged               = errors.New("processing plan changed after preview")
	ErrConsentRequired           = errors.New("processing consent is required")
	ErrConsentSaved              = errors.New("processing consent was saved")
	ErrRestartPending            = errors.New("restart the daemon to activate the previous embedding server choice")
	ErrRemoteEmbeddingSelected   = errors.New("embedding server is selected; remove local-text.json and restart the daemon before setting up local text search")
	ErrRenditionFailed           = processingstore.ErrRenditionJobTerminal
	ErrRenditionOperatorRequired = processingstore.ErrRenditionJobOperatorRequired
	errRenditionRetryPending     = errors.New("rendition job is waiting to retry")
	ErrPDFPasswordIncorrect      = errors.New("incorrect PDF password")
	ErrPDFPasswordsUnreadable    = errors.New("PDF passwords file can't be read; check media.pdf_passwords_file")
	ErrPurgePlanChanged          = errors.New("derivative purge plan changed after preview")
	ErrInvalidPurgeRequest       = errors.New("derivative purge request is invalid")
	ErrInvalidConsentExpiry      = errors.New("processing consent expiry is invalid")
	ErrRerankingUnavailable      = errors.New("reranking is not configured")
	ErrPDFPasswordRequired       = errors.New("PDF password required")
	ErrSourceIneligible          = errors.New("source is not eligible for the rendition profile")
)

type ProfileConfig struct {
	Profile                   document.ProcessingProfileV1
	RenditionProvider         document.RenditionProvider
	RenditionDisclosure       RuntimeDisclosure
	RerankingProvider         retrieval.RerankingProvider
	RerankingProfile          retrieval.RerankingProfile
	RerankingDisclosure       RuntimeDisclosure
	RerankingDeadline         time.Duration
	RerankingFailurePolicy    retrieval.ProviderFailurePolicy
	AutomaticVideoBindings    map[string]struct{}
	EmbeddingProviders        map[string]document.EmbeddingProvider
	EmbeddingSimilarityFloors map[string]float64
	EmbeddingDisclosures      map[string]RuntimeDisclosure
	// EmbeddingServers holds the bindings that embed through a Kit embedding server.
	EmbeddingServers     map[string]bool
	EmbeddingClassifiers map[string]func(error) (EmbeddingProviderFailure, time.Duration)
	Tokenizers           map[string]document.Tokenizer
}

// PDFSourceIneligibleError carries the reason found after unlocking a PDF.
type PDFSourceIneligibleError struct{ Reason media.CapabilityReason }

func (err *PDFSourceIneligibleError) Error() string {
	return fmt.Sprintf("%s: %s", ErrSourceIneligible, err.Reason)
}
func (err *PDFSourceIneligibleError) Unwrap() error { return ErrSourceIneligible }

type ServiceConfig struct {
	MeaningOff bool
	Catalog    *store.Store
	Blobs      *blob.Store
	Gate       processingOperationGate
	Profiles   map[string]ProfileConfig
	// RenditionRuntimes lets a daemon supervise the same provider registry the
	// service populates. Embedded callers may leave it nil for a private registry.
	RenditionRuntimes *RenditionRuntimeRegistry
	// EmbeddingHoldsFrom shares credential retry waits and Docling turns with another service for the same vault.
	EmbeddingHoldsFrom *Service
	Principal          string
	Scope              string
	SpoolDirectory     string
	Clock              func() time.Time
	Lifecycle          context.Context
	MediaMaxBytes      int64
	MediaOrigins       map[string]MediaOriginPolicy
	MediaOriginProbes  map[string]MediaOriginProbe
	MediaTokenKey      [32]byte
	WatchProfiles      []string
	StartPhotoSetup    func(context.Context) string
	PhotoSetupStatus   func() string
	// Logger receives conversion failures; nil uses slog.Default().
	Logger *slog.Logger
}

type configuredProfile struct {
	vectorSpaces              map[string]string
	mediaMaxBytes             int64
	portable                  document.ProcessingProfileV1
	record                    processingstore.ProcessingProfileRecord
	provider                  document.RenditionProvider
	rerankingProvider         retrieval.RerankingProvider
	rerankingProfile          retrieval.RerankingProfile
	rerankingDisclosure       RuntimeDisclosure
	rerankingDeadline         time.Duration
	rerankingFailurePolicy    retrieval.ProviderFailurePolicy
	embedders                 map[string]document.EmbeddingProvider
	embeddingSimilarityFloors map[string]float64
	embeddingRuntimes         map[string]*ProviderEmbeddingRuntime
	tokenizers                map[string]document.Tokenizer
	renderDisclosure          RuntimeDisclosure
	embedDisclosures          map[string]RuntimeDisclosure
	mediaFallbackBindings     map[string]string
}

func (profile configuredProfile) hasFaces() bool {
	return slices.ContainsFunc(profile.portable.Embeddings, func(binding document.EmbeddingBindingV1) bool {
		return binding.InputKind == document.EmbeddingInputFace
	})
}

type Service struct {
	meaningOff          bool
	logger              *slog.Logger
	building            atomic.Bool
	navigationSlots     *semaphore.Weighted
	textParser          func() parser.Parser
	catalog             *store.Store
	blobs               *blob.Store
	gate                processingOperationGate
	profiles            map[string]configuredProfile
	startPhotoSetup     func(context.Context) string
	photoSetupStatus    func() string
	principal           string
	scope               string
	spoolDirectory      string
	clock               func() time.Time
	lifecycle           context.Context
	renditions          *RenditionRuntimeRegistry
	embeddings          *EmbeddingRuntimeRegistry
	embeddingEndpoints  map[string]string
	mediaEvidence       *retrieval.MediaEvidenceResolver
	vectorBuildMu       sync.Mutex
	vectorBuilds        map[string]*semaphore.Weighted
	runsMu              sync.Mutex
	runs                int
	pdfPasswordsMu      sync.Mutex
	pdfPasswords        map[string]map[*string]struct{}
	nativePDFOperation  string
	redactionPreviews   redactionPreviewStore
	recipientPackages   recipientPackageStore
	stopping            bool
	stop                context.CancelFunc
	drained             chan struct{}
	formatCoverage      document.FormatCoverageV1
	mediaMaxBytes       int64
	mediaMu             sync.Mutex
	mediaStagedBytes    int64
	mediaOrigins        map[string]MediaOriginPolicy
	mediaOriginProbes   map[string]MediaOriginProbe
	mediaOriginMu       sync.Mutex
	mediaOriginEvidence map[string]mediaOriginObservation
	visionProbes        map[string]MediaOriginProbe
	visionLocks         map[string]chan struct{}
	visionNotReady      sync.Map
	visionProbeTimeout  time.Duration
	mediaTokenKey       [32]byte

	faceSuggestionsSignature string
	faceSuggestionsPending   *faceSuggestionPass
	watchEmbeddingProfiles   map[string]struct{}
}

type mediaOriginObservation struct {
	Evidence MediaOriginEvidence
	ProbedAt time.Time
	GrantID  string
	// Cause is why the probe failed, kept for callers that retry within the back-off.
	Cause error
}

func (service *Service) mediaMutation(ctx context.Context, fn func() error) error {
	if service == nil || service.gate == nil {
		return ErrMediaCapabilityUnavailable
	}
	return service.gate.MutateContext(ctx, fn)
}

type processingOperationGate interface {
	RenditionMutationGate
	MaintainContext(ctx context.Context, fn func() error) error
	CaptureContext(ctx context.Context, fn func() error) error
}

type Selector struct {
	NodeID           int64
	ContentVersionID string
	Profile          string
}

type FlowHop struct {
	Capability        string
	ProviderID        string
	TrustBoundary     string
	InputClasses      []string
	DiscloseFilename  bool
	Filename          string
	RuntimeDisclosure RuntimeDisclosure
}

// RuntimeDisclosure is the complete sanitized runtime identity and data policy
// reviewed for one provider hop. It never contains credential bindings or
// secret-source names.
type RuntimeDisclosure struct {
	ImmediateProcessor    string
	UltimateProcessor     string
	Endpoint              string
	Deployment            string
	Model                 string
	ModelRevision         string
	VectorSpace           string
	MetadataClasses       []string
	RetainedArtifactRoles []string
}

type Estimate struct {
	SourceBytes   int64
	ProviderCalls int
	VectorSpaces  int
	// Scope names work beyond the selected source that consent starts. Omitted
	// when empty, so other plan fingerprints are unchanged.
	Scope string `json:",omitzero"`
}

// ProfileSummary describes one locally executable processing profile without
// exposing provider credentials or deployment configuration.
type ProfileSummary struct {
	Name                   string
	Fingerprint            string
	Rendition              bool
	TextSkipsPDFs          bool
	PDFSkippingBindings    []string
	EmbeddingBindings      []string
	QueryEmbeddingBindings []string
	MediaFallbackBindings  map[string]string
	RerankingAvailable     bool
}

type Plan struct {
	Fingerprint        string
	VaultUID           string
	Selector           Selector
	ProfileFingerprint string
	Flow               []FlowHop
	DisclosedClasses   []string
	RetainedClasses    []string
	Estimate           Estimate
	ConsentRequired    bool
	ConsentState       string
	BackupConsequence  string
	// RenditionIneligibleReason is the local inspector's reason for refusing to
	// send this source to the rendition provider. It is empty when the source is
	// eligible or the profile has no rendition. Plan sets it after computing the
	// fingerprint, and omitzero keeps the empty value out of that encoding, so
	// plan fingerprints match those computed before this field existed.
	RenditionIneligibleReason string                     `json:",omitzero"`
	WatchEmbeddingConsent     *WatchEmbeddingConsentPlan `json:",omitzero"`
	FailureCharacters         int                        `json:",omitzero"`
	FailureCharacterLimit     int                        `json:",omitzero"`
}

type WatchEmbeddingConsentPlan struct {
	Fingerprint string
	State       string
	Scope       string
}

type processingRunOptions struct{ retryUnavailable, deferIndex, directOnly, missingOnly, watchChunks, noTaskWait, yieldOnRetry, retryUnknown bool }

type pdfPasswordKey struct{}
type officeExternalReferencesKey struct{}

type StartRequest struct {
	runOptions      processingRunOptions
	Selector        Selector
	PlanFingerprint string
	Consent         bool
	PDFPassword     string `json:"-"`
	// RetryUnknownOutcome marks a person asking to upload again.
	RetryUnknownOutcome bool

	AllowOfficeExternalReferences bool
}

type ConsentGrantRequest struct {
	WatchEmbeddings bool
	Selector        Selector
	PlanFingerprint string
	ExpiresAt       *time.Time
}

type ConsentGrant struct {
	WatchEmbeddings    bool
	PlanFingerprint    string
	ProfileFingerprint string
	ExpiresAt          *time.Time
}

type ConsentRevocation struct {
	RevokedAt time.Time
}

type DerivativePurgeRequest struct {
	ContentVersionIDs []string
	AttachmentIDs     []string
	BuildIDs          []string
	All               bool
}

type DerivativePurgePlan struct {
	Fingerprint                    string
	VaultUID                       string
	Request                        DerivativePurgeRequest
	ImmutableBackupCopiesUntouched bool
}

type DerivativePurgeJobRequest struct {
	DerivativePurgeRequest

	PlanFingerprint string
}

type DerivativePurgeReceipt struct {
	Outcome                          string
	ID                               string
	PlanFingerprint                  string
	RemovedHeads                     int
	RemovedAttachments               int
	RemovedBuilds                    int
	RemovedArtifacts                 int
	RemovedLexicalSegments           int
	RemovedEmbeddingHeads            int
	RemovedEmbeddingSets             int
	PhysicalDerivativeBlobsReclaimed int
	ReclaimedFiles                   int
	ImmutableBackupCopiesUntouched   bool
}

type Job struct {
	ID                 string
	RenditionJobID     string
	AttachmentID       string
	EmbeddingJobIDs    []string
	ProfileFingerprint string
	ContentVersionID   string
}

type Status struct {
	ReusedRows        int
	ProviderCalls     int
	JobID             string
	State             string
	Phase             string
	FailureCode       string
	EmbeddingJobIDs   []string
	CompletedBindings int
	// FailureCharacters and FailureCharacterLimit size a document that
	// exceeded its profile's max_document_chars.
	FailureCharacters     int
	FailureCharacterLimit int
}

type Rendition struct {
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
	Reader             packstore.VerifiedReadCloser
}

type SourceFence struct {
	VaultUID          string
	ContentVersionIDs []string
}

type SourceFenceResolveRequest struct {
	ContentVersionIDs []string
	Filters           *querystore.SearchOptions
}

type SourceFenceResolution struct {
	Fence              SourceFence
	FenceFingerprint   string
	ObservedScopeCount int
}

type CoverageClass struct {
	Name, State                             string
	Required                                bool
	Complete, Unavailable, Stale            int
	Ineligible, Rebuilding, PreviousServing int
	Total                                   int
}

type PageTextGap struct {
	ContentVersionID string
	Pages            []int
}

type Coverage struct {
	VaultUID, ProfileFingerprint, State string
	Renditions                          CoverageClass
	Embeddings                          []CoverageClass
	PagesWithoutText                    []PageTextGap
	PageCoverage                        string
	PageCoverageUnavailable             bool
}

type SearchRequest struct {
	AsOf                            string
	AllLive                         *querystore.SearchOptions
	MediaSources                    []retrieval.MediaSourceSelector
	Query, Mode, Profile, BindingID string
	Limit                           int
	Fence                           SourceFence
	Explain                         bool
	Rerank                          bool
	ContentFirst                    bool
}

type SearchReport = retrieval.Report

func NewService(ctx context.Context, config ServiceConfig) (*Service, error) {
	if config.Catalog == nil || config.Blobs == nil || renditionInterfaceNil(config.Gate) {
		return nil, errors.New("processing service requires catalog, blob store, and operation gate")
	}
	if !filepath.IsAbs(config.SpoolDirectory) {
		return nil, errors.New("processing service spool directory must be absolute")
	}
	if config.Clock == nil {
		config.Clock = func() time.Time { return corestore.Now().UTC() }
	}
	if config.Lifecycle == nil {
		config.Lifecycle = context.Background()
	}
	if config.Principal == "" {
		config.Principal = "embedded:operator"
	}
	if config.Scope == "" {
		config.Scope = "document-processing"
	}
	renditionRuntimes := config.RenditionRuntimes
	if renditionRuntimes == nil {
		renditionRuntimes = renditionRegistryBeside(config.EmbeddingHoldsFrom)
	}
	mediaOrigins := make(map[string]MediaOriginPolicy, len(config.MediaOrigins))
	maps.Copy(mediaOrigins, config.MediaOrigins)
	mediaOriginProbes := make(map[string]MediaOriginProbe, len(config.MediaOriginProbes))
	maps.Copy(mediaOriginProbes, config.MediaOriginProbes)
	service := &Service{meaningOff: config.MeaningOff, navigationSlots: semaphore.NewWeighted(2), textParser: newTextSectionParser,
		catalog: config.Catalog, blobs: config.Blobs, gate: config.Gate, logger: config.Logger,
		profiles:         make(map[string]configuredProfile, len(config.Profiles)),
		startPhotoSetup:  config.StartPhotoSetup,
		photoSetupStatus: config.PhotoSetupStatus,
		principal:        config.Principal,
		scope:            config.Scope,
		spoolDirectory:   config.SpoolDirectory, clock: config.Clock, lifecycle: config.Lifecycle,
		renditions: renditionRuntimes, embeddings: NewEmbeddingRuntimeRegistry(), embeddingEndpoints: make(map[string]string),
		mediaEvidence: retrieval.NewMediaEvidenceResolver(config.Blobs),
		mediaMaxBytes: config.MediaMaxBytes,
		mediaOrigins:  mediaOrigins, mediaOriginProbes: mediaOriginProbes,
		mediaOriginEvidence: make(map[string]mediaOriginObservation, len(mediaOriginProbes)),
		visionProbes:        make(map[string]MediaOriginProbe),
		visionLocks:         make(map[string]chan struct{}),
		visionProbeTimeout:  visionProbeTimeout,
		mediaTokenKey:       config.MediaTokenKey}
	if config.EmbeddingHoldsFrom != nil {
		service.embeddings.holds = config.EmbeddingHoldsFrom.embeddings.holds
	}
	for id, probe := range service.mediaOriginProbes {
		if _, ok := service.mediaOrigins[id]; !ok {
			return nil, errors.New("processing service media origin probe has no registered origin")
		}
		if probe == nil {
			return nil, fmt.Errorf("processing service media origin probe %q is nil", id)
		}
	}
	exactOrigins := make(map[string]string)
	for id, policy := range service.mediaOrigins {
		if policy.ExactOrigin == "" {
			continue
		}
		if policy.RecognizePath == nil {
			return nil, fmt.Errorf("processing service media origin %q has no recognizer", id)
		}
		canonicalOrigin, originErr := CanonicalRemoteOrigin(policy.ExactOrigin)
		if originErr != nil || canonicalOrigin != policy.ExactOrigin {
			return nil, fmt.Errorf("processing service media origin %q exact origin is not canonical", id)
		}
		if previous, exists := exactOrigins[policy.ExactOrigin]; exists {
			return nil, fmt.Errorf("processing service media origins %q and %q have duplicate exact origin", previous, id)
		}
		exactOrigins[policy.ExactOrigin] = id
	}
	if len(service.mediaOrigins) > 0 && service.mediaTokenKey == ([32]byte{}) {
		return nil, errors.New("processing service media token key is required when origins are configured")
	}
	if service.mediaMaxBytes == 0 {
		service.mediaMaxBytes = media.MaxMediaSourceBytes
	}
	if service.mediaMaxBytes < 1 || service.mediaMaxBytes > media.MaxMediaSourceBytes {
		return nil, fmt.Errorf("processing service media byte limit must be between 1 and %d", media.MaxMediaSourceBytes)
	}
	registeredRenditions := make(map[string]document.RenditionProvider)
	registeredEmbeddings := make(map[string]document.EmbeddingProvider)
	registeredEmbeddingBindings := make(map[embeddingRuntimeBinding]bool)
	// Validate all profiles together without giving background workers disabled runtimes.
	meaningRegistry := service.embeddings
	if service.meaningOff {
		meaningRegistry = NewEmbeddingRuntimeRegistry()
	}
	for name, supplied := range config.Profiles {
		if err := validateProfileName(name); err != nil {
			return nil, err
		}
		canonical, fingerprints, err := document.CanonicalProfile(supplied.Profile)
		if err != nil {
			return nil, fmt.Errorf("processing profile %q: %w", name, err)
		}
		var profile document.ProcessingProfileV1
		if err := json.Unmarshal(canonical, &profile, json.RejectUnknownMembers(true)); err != nil {
			return nil, fmt.Errorf("processing profile %q canonical decode: %w", name, err)
		}
		configured := configuredProfile{vectorSpaces: make(map[string]string), portable: profile, provider: supplied.RenditionProvider,
			embeddingSimilarityFloors: maps.Clone(supplied.EmbeddingSimilarityFloors),
			mediaMaxBytes:             service.mediaMaxBytes,
			rerankingProvider:         supplied.RerankingProvider, rerankingProfile: supplied.RerankingProfile,
			rerankingDeadline: supplied.RerankingDeadline, rerankingFailurePolicy: supplied.RerankingFailurePolicy,
			embedders:         make(map[string]document.EmbeddingProvider, len(supplied.EmbeddingProviders)),
			embeddingRuntimes: make(map[string]*ProviderEmbeddingRuntime, len(profile.Embeddings)),
			tokenizers:        make(map[string]document.Tokenizer, len(supplied.Tokenizers)),
			embedDisclosures:  make(map[string]RuntimeDisclosure, len(supplied.EmbeddingProviders)),
			record: processingstore.ProcessingProfileRecord{Fingerprint: fingerprints.Profile,
				CanonicalProfile: jsontext.Value(canonical), RenditionRequestFingerprint: fingerprints.RenditionRequest,
				EvidenceLexicalFingerprint:     fingerprints.EvidenceLexical,
				RetentionDisclosureFingerprint: fingerprints.RetentionDisclosure,
				AttachmentPolicyFingerprint:    profile.RetentionDisclosure.AttachmentPolicyFingerprint,
				ConsentFingerprint:             profile.RetentionDisclosure.ConsentFingerprint,
				TrustBoundary:                  profile.RetentionDisclosure.TrustBoundary}}
		if supplied.RerankingProvider != nil {
			configured.rerankingDisclosure, err = canonicalRuntimeDisclosure(
				supplied.RerankingDisclosure, string(document.RenditionTrustHostedProvider))
			if err != nil {
				return nil, fmt.Errorf("processing profile %q reranking disclosure: %w", name, err)
			}
		}
		if profile.Rendition != nil {
			configured.record.RenditionDisclosureFingerprint = profile.Rendition.DisclosureFingerprint
			if renditionInterfaceNil(supplied.RenditionProvider) {
				return nil, fmt.Errorf("processing profile %q requires a rendition provider", name)
			}
			descriptor := supplied.RenditionProvider.Descriptor()
			if descriptor.ID != profile.Rendition.Descriptor.ID ||
				descriptor.Fingerprint != profile.Rendition.Descriptor.Fingerprint ||
				string(descriptor.TrustBoundary) != profile.Rendition.TrustBoundary {
				return nil, fmt.Errorf("processing profile %q rendition provider differs from its descriptor", name)
			}
			switch descriptor.TrustBoundary {
			case document.RenditionTrustLocalProcess, document.RenditionTrustOperatorNetwork, document.RenditionTrustHostedProvider:
			default:
				return nil, fmt.Errorf("processing profile %q rendition provider has an invalid trust boundary", name)
			}
			configured.renderDisclosure, err = renditionRuntimeDisclosure(
				supplied.RenditionDisclosure, *profile.Rendition, descriptor, profile.RetentionDisclosure)
			if err != nil {
				return nil, fmt.Errorf("processing profile %q rendition disclosure: %w", name, err)
			}
			runtime := &providerRenditionRuntime{provider: supplied.RenditionProvider,
				catalog: config.Catalog, blobs: config.Blobs, spoolDirectory: config.SpoolDirectory, clock: config.Clock,
				mediaMaxBytes: service.mediaMaxBytes, visionReadiness: service.requireVisionFingerprint,
				visionProviderFailed: service.invalidateVisionReadiness, service: service}
			if existing, exists := registeredRenditions[descriptor.Fingerprint]; !exists {
				if err := service.renditions.Register(descriptor.Fingerprint, runtime); err != nil {
					return nil, fmt.Errorf("processing profile %q: %w", name, err)
				}
				registeredRenditions[descriptor.Fingerprint] = supplied.RenditionProvider
			} else if !sameProvider(existing, supplied.RenditionProvider) {
				return nil, fmt.Errorf("processing profile %q rendition provider %q conflicts with "+
					"another profile's provider for the same descriptor", name, descriptor.ID)
			}
		}
		registry := meaningRegistry
		if configured.hasFaces() {
			registry = service.embeddings
		}
		for _, binding := range profile.Embeddings {
			if binding.MediaFallbackBinding != "" {
				if configured.mediaFallbackBindings == nil {
					configured.mediaFallbackBindings = make(map[string]string)
				}
				configured.mediaFallbackBindings[binding.Name] = binding.MediaFallbackBinding
			}
			provider := supplied.EmbeddingProviders[binding.Name]
			if renditionInterfaceNil(provider) {
				return nil, fmt.Errorf("processing profile %q embedding %q is unavailable", name, binding.Name)
			}
			descriptor := provider.Descriptor()
			if descriptor.ID != binding.Descriptor.ID || descriptor.Fingerprint != binding.Descriptor.Fingerprint ||
				string(descriptor.TrustBoundary) != binding.TrustBoundary {
				return nil, fmt.Errorf("processing profile %q embedding %q differs from its descriptor", name, binding.Name)
			}
			switch descriptor.TrustBoundary {
			case document.EmbeddingTrustLocalProcess, document.EmbeddingTrustOperatorNetwork, document.EmbeddingTrustHostedProvider:
			default:
				return nil, fmt.Errorf("processing profile %q embedding %q has an invalid trust boundary", name, binding.Name)
			}
			canonicalDescriptor, err := document.NewEmbeddingDescriptor(descriptor)
			if err != nil || !reflect.DeepEqual(canonicalDescriptor, descriptor) {
				return nil, fmt.Errorf("processing profile %q embedding %q descriptor is not canonical", name, binding.Name)
			}
			vectorSpace := fingerprints.VectorSpace[binding.Name]
			if semantic, ok := provider.(document.EmbeddingVectorIdentityProvider); ok {
				id, err := semantic.VectorIdentity()
				if err != nil {
					return nil, err
				}
				vectorSpace, err = config.Catalog.SelectEmbeddingVectorSpace(ctx, vectorSpace, id, descriptor)
				if err != nil {
					return nil, err
				}
			}
			configured.vectorSpaces[binding.Name] = vectorSpace
			disclosure, disclosureErr := embeddingRuntimeDisclosure(
				supplied.EmbeddingDisclosures[binding.Name], binding, descriptor, vectorSpace)
			if disclosureErr != nil {
				return nil, fmt.Errorf("processing profile %q embedding %q disclosure: %w",
					name, binding.Name, disclosureErr)
			}
			configured.embedDisclosures[binding.Name] = disclosure
			service.embeddingEndpoints[descriptor.Fingerprint] = disclosure.Endpoint
			classifier, customClassifier := supplied.EmbeddingClassifiers[binding.Name]
			if !customClassifier || classifier == nil {
				classifier = classifyEmbeddingProviderError
				customClassifier = false
			}
			runtime, err := NewProviderEmbeddingRuntime(provider, config.Blobs,
				config.SpoolDirectory, classifier)
			if err != nil {
				return nil, err
			}
			runtime.catalog = config.Catalog
			if _, automatic := supplied.AutomaticVideoBindings[binding.Name]; automatic {
				if binding.InputKind != document.EmbeddingInputOriginalFile {
					return nil, fmt.Errorf("processing profile %q embedding %q automatic video requires original_file", name, binding.Name)
				}
				service.embeddings.automaticVideoBindings[configured.record.Fingerprint+"/"+binding.Name] = struct{}{}
			}
			service.embeddings.profiles[configured.record.Fingerprint] = configured.record
			if existing, exists := registeredEmbeddings[descriptor.Fingerprint]; !exists {
				if err := registry.Register(descriptor.Fingerprint, runtime); err != nil {
					return nil, fmt.Errorf("processing profile %q embedding %q: %w", name, binding.Name, err)
				}
				registeredEmbeddings[descriptor.Fingerprint] = provider
			} else if !sameProvider(existing, provider) {
				return nil, fmt.Errorf("processing profile %q embedding %q conflicts with "+
					"another profile's provider for the same descriptor", name, binding.Name)
			}
			runtime.vectorSpaceID = vectorSpace
			bindingKey := embeddingRuntimeBinding{configured.record.Fingerprint, binding.Name, descriptor.Fingerprint}
			if existingCustom, exists := registeredEmbeddingBindings[bindingKey]; exists {
				if existingCustom || customClassifier {
					return nil, fmt.Errorf("processing profile %q embedding %q conflicts with "+
						"another profile's classifier for the same canonical binding", name, binding.Name)
				}
			} else {
				if err := registry.RegisterBinding(configured.record.Fingerprint, binding.Name,
					descriptor.Fingerprint, runtime); err != nil {
					return nil, fmt.Errorf("processing profile %q embedding %q: %w", name, binding.Name, err)
				}
				registeredEmbeddingBindings[bindingKey] = customClassifier
			}
			configured.embedders[binding.Name] = provider
			configured.embeddingRuntimes[binding.Name] = runtime
			if binding.InputKind == document.EmbeddingInputRenditionChunk {
				tokenizer := supplied.Tokenizers[binding.Name]
				if renditionInterfaceNil(tokenizer) {
					return nil, fmt.Errorf("processing profile %q embedding %q requires a tokenizer", name, binding.Name)
				}
				identity := tokenizer.Identity()
				if binding.Chunk == nil || (identity.Name != binding.Chunk.Tokenizer || identity.Revision != binding.Chunk.TokenizerRevision) {
					return nil, fmt.Errorf("processing profile %q embedding %q tokenizer differs from its binding", name, binding.Name)
				}
				configured.tokenizers[binding.Name] = tokenizer
			}
		}
		service.profiles[name] = configured
		if profileRenditionInput(configured) == document.RenditionInputDerivedUpload {
			id := visionReadinessKey(configured.record.Fingerprint)
			service.visionProbes[id] = service.visionProbe(configured)
			service.visionLocks[id] = make(chan struct{}, 1)
		}
	}
	service.watchEmbeddingProfiles = make(map[string]struct{}, len(config.WatchProfiles))
	for _, name := range config.WatchProfiles {
		profile := service.profiles[name]
		if profile.portable.Rendition != nil && slices.ContainsFunc(profile.portable.Embeddings, isChunkEmbedding) {
			service.watchEmbeddingProfiles[profile.record.Fingerprint] = struct{}{}
		}
	}
	descriptors := make([]document.RenditionDescriptor, 0, len(registeredRenditions))
	for _, provider := range registeredRenditions {
		descriptors = append(descriptors, provider.Descriptor())
	}
	slices.SortFunc(descriptors, func(left, right document.RenditionDescriptor) int {
		return strings.Compare(left.Fingerprint, right.Fingerprint)
	})
	formatCoverage, err := ComputeFormatCoverage(descriptors, SourceMetadataImplementationID)
	if err != nil {
		return nil, fmt.Errorf("computing format coverage: %w", err)
	}
	service.formatCoverage = formatCoverage
	for descriptor, endpoint := range service.embeddingEndpoints {
		service.embeddings.holds.registerEndpoint(descriptor, endpoint)
	}
	service.lifecycle, service.stop = context.WithCancel(config.Lifecycle)
	service.drained = make(chan struct{})
	return service, nil
}

// Stop rejects new starts and cancels active processing, including work that
// outlived its initiating request. Workers retain their durable recovery state.
func (service *Service) Stop() {
	defer service.RevokeRedactionPreviews("")
	defer service.RevokeRecipientPackages("")
	service.runsMu.Lock()
	defer service.runsMu.Unlock()
	if service.stopping {
		return
	}
	service.stopping = true
	service.stop()
	if service.runs == 0 {
		service.releaseEmbeddingEndpoints()
		close(service.drained)
	}
}

func (service *Service) releaseEmbeddingEndpoints() {
	for descriptor := range service.embeddingEndpoints {
		service.embeddings.holds.releaseEndpoint(descriptor)
	}
}

// Shutdown cancels processing and waits for every start to release its resources.
// If ctx expires, the owner must still drain before closing storage.
func (service *Service) Shutdown(ctx context.Context) error {
	service.Stop()
	select {
	case <-service.drained:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (service *Service) SetBuilding(building bool) {
	service.building.Store(building)
}

// Building reports whether the built-in text index is rebuilding, so search falls back to keywords.
func (service *Service) Building() bool {
	return service.building.Load()
}

func (service *Service) Profiles() []ProfileSummary {
	result := make([]ProfileSummary, 0, len(service.profiles))
	for name, profile := range service.profiles {
		if profile.hasFaces() || name == config.LocalPhotosProfile {
			continue
		}
		textSkipsPDFs := profile.portable.Rendition == nil || !profile.provider.Descriptor().Supports(
			document.RenditionFormatCapability{MediaFamily: "pdf", MediaType: "application/pdf",
				InputKind: document.RenditionInputOriginalFile})
		if service.meaningOff {
			profile.portable.Embeddings = nil
			profile.mediaFallbackBindings = nil
		}
		var pdfSkippingBindings []string
		bindings := make([]string, 0, len(profile.portable.Embeddings))
		queryBindings := make([]string, 0, len(profile.portable.Embeddings))
		for _, binding := range profile.portable.Embeddings {
			bindings = append(bindings, binding.Name)
			// An original-file binding is sent the file, not the reader's text.
			if textSkipsPDFs && binding.InputKind == document.EmbeddingInputRenditionChunk {
				pdfSkippingBindings = append(pdfSkippingBindings, binding.Name)
			}
			if provider, ok := profile.embedders[binding.Name]; ok && binding.InputKind != document.EmbeddingInputImage && provider.Descriptor().SupportsTextQuery {
				queryBindings = append(queryBindings, binding.Name)
			}
		}
		sort.Strings(bindings)
		sort.Strings(queryBindings)
		result = append(result, ProfileSummary{Name: name, Fingerprint: profile.record.Fingerprint,
			Rendition: profile.portable.Rendition != nil, EmbeddingBindings: bindings,
			TextSkipsPDFs: textSkipsPDFs, PDFSkippingBindings: pdfSkippingBindings,
			QueryEmbeddingBindings: queryBindings, MediaFallbackBindings: maps.Clone(profile.mediaFallbackBindings),
			RerankingAvailable: profile.rerankingProvider != nil})
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Name < result[j].Name })
	return result
}

// PlanStreamsLargeSource reports whether Plan will inspect a source larger
// than media.MaxInspectionSourceBytes. Only streaming audio admits such a
// source, and its inspection reads every byte, so it can outlast an ordinary
// request deadline. Unresolvable selectors report false; Plan reports their error.
func (service *Service) PlanStreamsLargeSource(ctx context.Context, selector Selector) bool {
	node, version, profile, err := service.resolve(ctx, selector)
	if err != nil || profile.portable.Rendition == nil {
		return false
	}
	policy := renditionInspectionPolicy(node, version, profile)
	return version.Size > media.MaxInspectionSourceBytes && version.Size <= admittedSourceBytes(policy, profile)
}

func (service *Service) Plan(ctx context.Context, selector Selector) (Plan, error) {
	node, version, profile, err := service.resolve(ctx, selector)
	if err != nil {
		return Plan{}, err
	}
	var capability media.CapabilityRecord
	if profile.portable.Rendition != nil {
		capability, err = service.inspectPlannedRendition(ctx, node, version, profile)
		if err != nil {
			return Plan{}, err
		}
	}
	// A ready photo preview is immutable. Inspect it before estimating its
	// bytes so publication cannot leave an eligible plan with a stale estimate.
	plan, err := service.planForSource(ctx, selector, node, version, profile)
	if err != nil {
		return Plan{}, err
	}
	if !capability.Eligible {
		plan.RenditionIneligibleReason = string(capability.Reason)
		if failure := officeCharacterFailure(capability, profile); failure != nil {
			plan.RenditionIneligibleReason = string(failure.Code)
			plan.FailureCharacters, plan.FailureCharacterLimit = failure.Characters, failure.CharacterLimit
		}
	}
	// Current grants are advisory; execution checks them again. Grant changes
	// do not change the reviewed source, disclosure, or plan fingerprint.
	plan.ConsentState = "active"
	for _, request := range service.profileConsentRequests(profile) {
		_, err := service.catalog.AuthorizeProviderOperation(ctx, request)
		state, err := processingConsentState(err)
		if err != nil {
			return Plan{}, err
		}
		if state == "revoked" || state == "expired" && plan.ConsentState != "revoked" || plan.ConsentState == "active" {
			plan.ConsentState = state
		}
	}
	plan.ConsentRequired = plan.ConsentState != "active"
	if service.canGrantWatchEmbeddingConsent(profile) {
		_, err := service.authorizeWatchEmbeddings(ctx, profile)
		state, err := processingConsentState(err)
		if err != nil {
			return Plan{}, err
		}
		plan.WatchEmbeddingConsent = &WatchEmbeddingConsentPlan{
			Fingerprint: watchEmbeddingConsentFingerprint(plan.Fingerprint), State: state,
			Scope: "Send text chunks from published renditions of current files imported by watches that route to this profile to its text-chunk embedding providers.",
		}
	}
	return plan, nil
}

func (service *Service) planForSource(ctx context.Context, selector Selector, node corestore.Node,
	version corestore.ContentVersion, profile configuredProfile,
) (Plan, error) {
	plan := Plan{VaultUID: service.catalog.VaultID(), Selector: selector,
		ProfileFingerprint: profile.record.Fingerprint, ConsentRequired: true,
		Estimate:          Estimate{SourceBytes: version.Size, VectorSpaces: len(profile.portable.Embeddings), Scope: photoDiscoveryScope(profile)},
		BackupConsequence: "retained derivatives are included in catalog-authorized backups"}
	if profile.portable.Rendition != nil {
		hop := FlowHop{Capability: "rendition",
			ProviderID:        profile.portable.Rendition.Descriptor.ID,
			TrustBoundary:     profile.portable.Rendition.TrustBoundary,
			InputClasses:      []string{string(profileRenditionInput(profile))},
			RuntimeDisclosure: profile.renderDisclosure,
			DiscloseFilename:  profile.portable.Rendition.DiscloseFilename}
		if hop.DiscloseFilename {
			hop.Filename = syntheticFilename(node.Name, version.MimeType, true)
			hop.InputClasses = append(hop.InputClasses, "filename")
			plan.DisclosedClasses = append(plan.DisclosedClasses, "filename")
		}
		if profileRenditionInput(profile) == document.RenditionInputDerivedUpload {
			plan.BackupConsequence = "Pending photo suggestions rebuild after restore; accepted and dismissed decisions are included in backups."
			if hop.ProviderID == document.FaceDetectionProviderID {
				plan.Estimate.Scope = "Granting consent automatically finds faces in eligible photos throughout this vault."
				plan.BackupConsequence = "Face boxes, measurements, and your decisions are included in backups. Restoring a backup allows another scan and provider call for each eligible photo."
			}
			// Only the grid preview leaves the vault, not the original file.
			view, reason, err := photoDescriptionPreview(ctx, service.catalog, version.ID)
			if err != nil {
				return Plan{}, err
			}
			plan.Estimate.SourceBytes = 0
			if reason == "" {
				plan.Estimate.SourceBytes = view.Generation.Preview.Output.Size
			}
		}
		plan.Flow = append(plan.Flow, hop)
		plan.DisclosedClasses = append(plan.DisclosedClasses, string(profileRenditionInput(profile)))
		plan.Estimate.ProviderCalls++
	}
	if profile.portable.Rendition != nil {
		if profile.portable.RetentionDisclosure.RetainSanitizedMarkdown {
			plan.RetainedClasses = append(plan.RetainedClasses, "sanitized_markdown")
		}
		plan.RetainedClasses = append(plan.RetainedClasses, "normalized_evidence")
		if profile.portable.RetentionDisclosure.RetainProviderMarkdown {
			plan.RetainedClasses = append(plan.RetainedClasses, "provider_markdown")
		}
		if profile.portable.RetentionDisclosure.RetainTypedArtifacts {
			plan.RetainedClasses = append(plan.RetainedClasses, "typed_artifacts")
		}
	}
	hasAutomaticVideo := false
	for _, binding := range profile.portable.Embeddings {
		disclosure := profile.embedDisclosures[binding.Name]
		plan.Flow = append(plan.Flow, FlowHop{Capability: "embedding", ProviderID: binding.Descriptor.ID,
			TrustBoundary: binding.TrustBoundary, InputClasses: []string{string(binding.InputKind)},
			RuntimeDisclosure: disclosure})
		plan.DisclosedClasses = append(plan.DisclosedClasses, string(binding.InputKind))
		if service.embeddings.hasAutomaticVideo(profile.record.Fingerprint, binding.Name) {
			hasAutomaticVideo = true
			plan.Flow = append(plan.Flow, FlowHop{Capability: "embedding",
				ProviderID: binding.Descriptor.ID, TrustBoundary: binding.TrustBoundary,
				InputClasses: []string{processingstore.AutomaticOriginalFileConsentClass}, RuntimeDisclosure: disclosure})
			plan.DisclosedClasses = append(plan.DisclosedClasses, processingstore.AutomaticOriginalFileConsentClass)
		}
		plan.Estimate.ProviderCalls++
		plan.RetainedClasses = append(plan.RetainedClasses, "embedding_vector_set")
		if profile.embedders[binding.Name].Descriptor().SupportsTextQuery {
			queryDisclosure := disclosure
			queryDisclosure.MetadataClasses = []string{"query_role"}
			queryDisclosure.RetainedArtifactRoles = nil
			plan.Flow = append(plan.Flow, FlowHop{Capability: "query_embedding", ProviderID: binding.Descriptor.ID,
				TrustBoundary: binding.TrustBoundary, InputClasses: []string{"query_text"},
				RuntimeDisclosure: queryDisclosure})
			plan.DisclosedClasses = append(plan.DisclosedClasses, "query_text")
		}
	}
	if hasAutomaticVideo {
		plan.Estimate.Scope = strings.TrimSpace(plan.Estimate.Scope + " " + automaticVideoScope)
	}
	if profile.rerankingProvider != nil {
		plan.Flow = append(plan.Flow, FlowHop{Capability: "reranking",
			ProviderID:        profile.rerankingDisclosure.UltimateProcessor,
			TrustBoundary:     string(document.RenditionTrustHostedProvider),
			InputClasses:      []string{string(retrieval.ProviderInputQueryAndExcerpt)},
			RuntimeDisclosure: profile.rerankingDisclosure})
		plan.DisclosedClasses = append(plan.DisclosedClasses, string(retrieval.ProviderInputQueryAndExcerpt))
	}
	plan.DisclosedClasses = sortedUnique(plan.DisclosedClasses)
	plan.RetainedClasses = sortedUnique(plan.RetainedClasses)
	var err error
	plan.Fingerprint, err = planFingerprint(plan)
	return plan, err
}

func (service *Service) Start(ctx context.Context, request StartRequest) (Job, error) {
	return service.StartWithProgress(ctx, request, nil)
}

// StartWithProgress publishes the durable aggregate identity immediately
// after enqueue. Once published, provider execution continues under the
// service lifecycle rather than the initiating request lifetime. The owner
// must call Shutdown before releasing the catalog, blob store, or upload lock.
func (service *Service) StartWithProgress(ctx context.Context, request StartRequest,
	onEnqueued func(Job),
) (Job, error) {
	ctx, finish, err := service.beginRun(ctx)
	if err != nil {
		return Job{}, err
	}
	defer finish()
	ctx = context.WithValue(ctx, processingRunActivityKey{}, true)

	node, version, profile, err := service.resolve(ctx, request.Selector)
	if err != nil {
		return Job{}, err
	}
	// Preview validation and execution must use the same source snapshot.
	plan, err := service.planForSource(ctx, request.Selector, node, version, profile)
	if err != nil {
		return Job{}, err
	}
	if request.PlanFingerprint == "" || request.PlanFingerprint != plan.Fingerprint {
		return Job{}, ErrPlanChanged
	}
	// Approval belongs only to this reviewed run. No grant is saved for watches or later builds.
	if request.AllowOfficeExternalReferences {
		ctx = context.WithValue(ctx, officeExternalReferencesKey{}, version.ID)
	}
	var prepared *preparedRendition
	if request.PDFPassword != "" && profile.portable.Rendition != nil {
		ctx = context.WithValue(ctx, pdfPasswordKey{}, request.PDFPassword)
		if profileRenditionInput(profile) == document.RenditionInputOriginalFile {
			result, err := service.prepareRendition(ctx, node, version, profile)
			if err != nil {
				return Job{}, err
			}
			prepared = &result
		}
	}
	photo := profileRenditionInput(profile) == document.RenditionInputDerivedUpload
	if photo {
		capability, err := service.planPhotoDescription(ctx, version, profile)
		if err != nil {
			return Job{}, err
		}
		if !capability.Eligible {
			return Job{}, fmt.Errorf("%w: %s", ErrSourceIneligible, capability.Reason)
		}
	}
	if profile.portable.Rendition == nil && len(profile.portable.Embeddings) != 0 &&
		!slices.ContainsFunc(profile.portable.Embeddings, func(binding document.EmbeddingBindingV1) bool {
			return binding.InputKind != document.EmbeddingInputImage
		}) {
		if _, _, _, err := strippedPhotoPreview(ctx, service.catalog, service.blobs, version.ID); err != nil {
			if errors.Is(err, ErrSourceIneligible) {
				err = &ImageSourceIneligibleError{Err: err}
			}
			return Job{}, err
		}
	}
	if request.Consent {
		if err := service.grantProfileConsent(ctx, profile, nil); err != nil {
			return Job{}, err
		}
	}
	if photo {
		if err := service.requireVisionReadiness(ctx, profile); err != nil {
			if request.Consent {
				err = fmt.Errorf("%w: %w", ErrConsentSaved, err)
			}
			return Job{}, processingConsentBoundaryError(err)
		}
	}
	principal, scope := service.principal, service.scope
	processingJobID, renditionJobID, attachmentID, consentSetGrantID := "", "", "", ""
	announced := Job{}
	heldAtStart := slices.ContainsFunc(profile.portable.Embeddings, func(binding document.EmbeddingBindingV1) bool {
		return binding.Activation == document.EmbeddingRequired && service.embeddings.holds.held(service.embeddings.holds.credentialForBinding(binding), service.clock())
	})
	if onEnqueued != nil && heldAtStart {
		var cancel context.CancelFunc
		ctx, cancel = service.continueRun(ctx)
		defer cancel()
	}
	notify := func(job Job) {
		if announced.ID != "" {
			return
		}
		announced = job
		if onEnqueued != nil {
			onEnqueued(job)
		}
	}
	var renditionProgress func(renditionRun)
	if onEnqueued != nil && !heldAtStart {
		renditionProgress = func(run renditionRun) {
			notify(Job{ID: run.waiterID, RenditionJobID: run.jobID, AttachmentID: resultAttachmentID(photo, run),
				EmbeddingJobIDs: []string{}, ProfileFingerprint: profile.record.Fingerprint,
				ContentVersionID: version.ID})
		}
	}
	request.runOptions.retryUnknown = request.RetryUnknownOutcome
	if profile.portable.Rendition != nil && !request.runOptions.directOnly {
		var renditionRun renditionRun
		renditionRun, err = service.runRendition(ctx, node, version, request.Selector.Profile, profile, principal, scope, prepared, renditionProgress, request.runOptions)
		if announced.ID != "" {
			var cancel context.CancelFunc
			ctx, cancel = service.continueRun(ctx)
			defer cancel()
		}
		if err != nil {
			if errors.Is(err, ErrConsentRequired) {
				// Durable job failures record the consent category, not its original
				// cause. Report this caller's current authority; a renewed grant must
				// not turn previously denied work into a successful result.
				_, consentErr := service.catalog.AuthorizeProviderOperation(ctx, service.renditionConsentRequest(profile))
				if consentErr != nil {
					err = consentErr
				}
			}
			return announced, processingConsentBoundaryError(err)
		}
		processingJobID, renditionJobID, attachmentID = renditionRun.waiterID, renditionRun.jobID, resultAttachmentID(photo, renditionRun)
		consentSetGrantID = renditionRun.authorizationGrantID
	}
	var embeddingProgress func([]string)
	if onEnqueued != nil && !heldAtStart {
		embeddingProgress = func(jobIDs []string) {
			if len(jobIDs) == 0 {
				return
			}
			notify(Job{ID: jobIDs[0], EmbeddingJobIDs: slices.Clone(jobIDs),
				ProfileFingerprint: profile.record.Fingerprint, ContentVersionID: version.ID})
		}
	}
	embeddingJobIDs, err := service.runEmbeddings(ctx, version, profile, principal, scope, consentSetGrantID, embeddingProgress, request.runOptions)
	if processingJobID == "" && len(embeddingJobIDs) != 0 {
		processingJobID = embeddingJobIDs[0]
	}
	completed := Job{ID: processingJobID, RenditionJobID: renditionJobID, AttachmentID: attachmentID,
		EmbeddingJobIDs: embeddingJobIDs, ProfileFingerprint: profile.record.Fingerprint,
		ContentVersionID: version.ID}
	if err != nil {
		if completed.ID == "" {
			return announced, processingConsentBoundaryError(err)
		}
		return completed, processingConsentBoundaryError(err)
	}
	if processingJobID == "" {
		return Job{}, errors.New("processing profile has no executable stage")
	}
	notify(completed)
	return completed, nil
}

// resultAttachmentID is empty for a photo description, which attaches nothing.
func resultAttachmentID(photo bool, run renditionRun) string {
	if photo {
		return ""
	}
	return run.attachmentID
}

func processingConsentState(err error) (string, error) {
	switch {
	case err == nil:
		return "active", nil
	case errors.Is(err, processingstore.ErrProcessingConsentRevoked):
		return "revoked", nil
	case errors.Is(err, processingstore.ErrProcessingConsentExpired):
		return "expired", nil
	case errors.Is(err, processingstore.ErrProcessingConsentRequired):
		return "required", nil
	default:
		return "", err
	}
}

func processingConsentBoundaryError(err error) error {
	if errors.Is(err, processingstore.ErrProcessingConsentRequired) ||
		errors.Is(err, processingstore.ErrProcessingConsentExpired) ||
		errors.Is(err, processingstore.ErrProcessingConsentRevoked) {
		return errors.Join(ErrConsentRequired, err)
	}
	return err
}

func (service *Service) GrantConsent(ctx context.Context, request ConsentGrantRequest) (ConsentGrant, error) {
	node, version, profile, err := service.resolve(ctx, request.Selector)
	if err != nil {
		return ConsentGrant{}, err
	}
	plan, err := service.planForSource(ctx, request.Selector, node, version, profile)
	if err != nil {
		return ConsentGrant{}, err
	}
	fingerprint := plan.Fingerprint
	if request.WatchEmbeddings {
		if !service.canGrantWatchEmbeddingConsent(profile) {
			return ConsentGrant{}, ErrWatchEmbeddingsUnavailable
		}
		fingerprint = watchEmbeddingConsentFingerprint(fingerprint)
	}
	if request.PlanFingerprint == "" || request.PlanFingerprint != fingerprint {
		return ConsentGrant{}, ErrPlanChanged
	}
	if request.ExpiresAt != nil && !request.ExpiresAt.After(service.clock()) {
		return ConsentGrant{}, fmt.Errorf("%w: expiry must be in the future", ErrInvalidConsentExpiry)
	}
	if request.WatchEmbeddings {
		err = service.grantWatchEmbeddingConsent(ctx, profile, request.ExpiresAt)
	} else {
		err = service.grantProfileConsent(ctx, profile, request.ExpiresAt)
	}
	if err != nil {
		return ConsentGrant{}, err
	}
	return ConsentGrant{PlanFingerprint: fingerprint, ProfileFingerprint: profile.record.Fingerprint,
		ExpiresAt: request.ExpiresAt, WatchEmbeddings: request.WatchEmbeddings}, nil
}

func (service *Service) RevokeConsent(ctx context.Context) (ConsentRevocation, error) {
	var result ConsentRevocation
	err := service.gate.MutateContext(ctx, func() error {
		revocation, err := service.catalog.RevokeConsent(ctx, processingstore.ProcessingConsentRevocationRequest{
			Principal: service.principal, Scope: service.scope})
		result.RevokedAt = revocation.RevokedAt
		return err
	})
	return result, err
}

func (service *Service) PlanDerivativePurge(ctx context.Context,
	request DerivativePurgeRequest,
) (DerivativePurgePlan, error) {
	normalized, err := normalizeDerivativePurgeRequest(request)
	if err != nil {
		return DerivativePurgePlan{}, err
	}
	state, err := service.catalog.DerivativePurgeFingerprint(ctx, processingstore.PurgeRequest{
		ContentVersionIDs: normalized.ContentVersionIDs, AttachmentIDs: normalized.AttachmentIDs,
		BuildIDs: normalized.BuildIDs, All: normalized.All})
	if err != nil {
		return DerivativePurgePlan{}, fmt.Errorf("fingerprinting derivative authority: %w", err)
	}
	payload := struct {
		Contract string                 `json:"contract"`
		VaultUID string                 `json:"vault_uid"`
		State    string                 `json:"state"`
		Request  DerivativePurgeRequest `json:"request"`
	}{Contract: "docbank-derivative-purge-plan/v1", VaultUID: service.catalog.VaultID(),
		State: state, Request: normalized}
	canonical, err := json.Marshal(payload, json.Deterministic(true))
	if err != nil {
		return DerivativePurgePlan{}, err
	}
	digest := sha256.Sum256(canonical)
	return DerivativePurgePlan{Fingerprint: hex.EncodeToString(digest[:]), VaultUID: service.catalog.VaultID(),
		Request: normalized, ImmutableBackupCopiesUntouched: true}, nil
}

func (service *Service) RunDerivativePurge(ctx context.Context,
	request DerivativePurgeJobRequest,
) (DerivativePurgeReceipt, error) {
	var receipt DerivativePurgeReceipt
	err := service.gate.MaintainContext(ctx, func() error {
		plan, err := service.PlanDerivativePurge(ctx, request.DerivativePurgeRequest)
		if err != nil {
			return err
		}
		if request.PlanFingerprint == "" || request.PlanFingerprint != plan.Fingerprint {
			return ErrPurgePlanChanged
		}
		report, purgeErr := maintenance.PurgeDerivatives(ctx, service.catalog, service.blobs, processingstore.PurgeRequest{
			ContentVersionIDs: plan.Request.ContentVersionIDs, AttachmentIDs: plan.Request.AttachmentIDs,
			BuildIDs: plan.Request.BuildIDs, All: plan.Request.All})
		if !report.CatalogCommitted {
			return purgeErr
		}
		outcome := "completed"
		if errors.Is(purgeErr, packstore.ErrPackRetirementDeferred) {
			outcome = "deferred"
		} else if purgeErr != nil {
			outcome = "partial"
		}
		receipt = DerivativePurgeReceipt{Outcome: outcome, PlanFingerprint: plan.Fingerprint,
			RemovedHeads: report.Purge.RemovedHeads, RemovedAttachments: report.Purge.RemovedAttachments,
			RemovedBuilds: report.Purge.RemovedBuilds, RemovedArtifacts: report.Purge.RemovedArtifacts,
			RemovedLexicalSegments:           report.Purge.RemovedLexicalSegments,
			RemovedEmbeddingHeads:            report.Purge.RemovedEmbeddingHeads,
			RemovedEmbeddingSets:             report.Purge.RemovedEmbeddingSets,
			PhysicalDerivativeBlobsReclaimed: report.Physical.RemovedBlobs,
			ReclaimedFiles:                   report.Physical.ReclaimedFiles,
			ImmutableBackupCopiesUntouched:   report.Purge.ImmutableBackupCopiesUntouched}
		encoded, err := json.Marshal(receipt, json.Deterministic(true))
		if err != nil {
			return err
		}
		receipt.ID = processingstore.LengthPrefixedSHA256("docbank/derivative-purge-receipt/v1", string(encoded))
		return purgeErr
	})
	return receipt, err
}

func normalizeDerivativePurgeRequest(request DerivativePurgeRequest) (DerivativePurgeRequest, error) {
	if request.All && (len(request.ContentVersionIDs) != 0 || len(request.AttachmentIDs) != 0 || len(request.BuildIDs) != 0) {
		return DerivativePurgeRequest{}, fmt.Errorf("%w: vault-wide purge cannot include selectors", ErrInvalidPurgeRequest)
	}
	if !request.All && len(request.ContentVersionIDs) == 0 && len(request.AttachmentIDs) == 0 && len(request.BuildIDs) == 0 {
		return DerivativePurgeRequest{}, fmt.Errorf("%w: a selector or all=true is required", ErrInvalidPurgeRequest)
	}
	normalize := func(subject string, values []string, uuidValues bool) ([]string, error) {
		if len(values) > 1000 {
			return nil, fmt.Errorf("%w: at most 1000 %s IDs are accepted", ErrInvalidPurgeRequest, subject)
		}
		result := slices.Clone(values)
		sort.Strings(result)
		for index, value := range result {
			valid := len(value) == sha256.Size*2
			if uuidValues {
				parsed, err := uuid.Parse(value)
				valid = err == nil && parsed[6]>>4 == 4 && parsed[8]>>6 == 2 && parsed.String() == value
			} else if valid {
				decoded, err := hex.DecodeString(value)
				valid = err == nil && len(decoded) == sha256.Size && value == strings.ToLower(value)
			}
			if !valid {
				return nil, fmt.Errorf("%w: %s ID is invalid", ErrInvalidPurgeRequest, subject)
			}
			if index > 0 && result[index-1] == value {
				return nil, fmt.Errorf("%w: %s ID is duplicated", ErrInvalidPurgeRequest, subject)
			}
		}
		return result, nil
	}
	var err error
	request.ContentVersionIDs, err = normalize("content version", request.ContentVersionIDs, true)
	if err != nil {
		return DerivativePurgeRequest{}, err
	}
	request.AttachmentIDs, err = normalize("attachment", request.AttachmentIDs, false)
	if err != nil {
		return DerivativePurgeRequest{}, err
	}
	request.BuildIDs, err = normalize("build", request.BuildIDs, false)
	return request, err
}

func (service *Service) renditionConsentRequest(profile configuredProfile) processingstore.ProviderOperationAuthorizationRequest {
	return processingstore.ProviderOperationAuthorizationRequest{
		Principal: service.principal, Scope: service.scope, ProfileFingerprint: profile.record.Fingerprint,
		DisclosureFingerprint:   profile.record.RenditionDisclosureFingerprint,
		InputClasses:            []string{string(profileRenditionInput(profile))},
		RetainedArtifactClasses: retainedRenditionClasses(profile.portable),
	}
}

func (service *Service) profileConsentRequests(profile configuredProfile) []processingstore.ProviderOperationAuthorizationRequest {
	var requests []processingstore.ProviderOperationAuthorizationRequest
	if profile.portable.Rendition != nil {
		requests = append(requests, service.renditionConsentRequest(profile))
	}
	for _, binding := range profile.portable.Embeddings {
		request := embeddingConsentRequest(profile, binding, service.principal, service.scope, false)
		requests = append(requests, request)
		if service.embeddings.hasAutomaticVideo(profile.record.Fingerprint, binding.Name) {
			automaticRequest := request
			automaticRequest.DisclosureFingerprint = processingstore.AutomaticOriginalFileDisclosureFingerprint(binding)
			automaticRequest.InputClasses = []string{processingstore.AutomaticOriginalFileConsentClass}
			requests = append(requests, automaticRequest)
		}
		if profile.embedders[binding.Name].Descriptor().SupportsTextQuery {
			request.InputClasses = []string{"query_text"}
			request.RetainedArtifactClasses = nil
			requests = append(requests, request)
		}
	}
	if profile.rerankingProvider != nil {
		requests = append(requests, processingstore.ProviderOperationAuthorizationRequest{
			Principal: service.principal, Scope: service.scope,
			ProfileFingerprint:    profile.record.Fingerprint,
			DisclosureFingerprint: profile.rerankingDisclosure.Deployment,
			InputClasses:          []string{string(retrieval.ProviderInputQueryAndExcerpt)},
		})
	}
	return requests
}

func (service *Service) grantProfileConsent(ctx context.Context, profile configuredProfile, expiresAt *time.Time) error {
	return service.grantConsentRequests(ctx, service.profileConsentRequests(profile), expiresAt)
}

func (service *Service) grantConsentRequests(ctx context.Context, requests []processingstore.ProviderOperationAuthorizationRequest, expiresAt *time.Time) error {
	return service.gate.MutateContext(ctx, func() error {
		_, err := service.catalog.GrantConsentSet(ctx, processingConsentGrants(requests, expiresAt))
		return err
	})
}

func (service *Service) profileConsentGrants(profile configuredProfile, expiresAt *time.Time) []processingstore.ProcessingConsentGrantRequest {
	return processingConsentGrants(service.profileConsentRequests(profile), expiresAt)
}

func processingConsentGrants(requests []processingstore.ProviderOperationAuthorizationRequest, expiresAt *time.Time) []processingstore.ProcessingConsentGrantRequest {
	grants := make([]processingstore.ProcessingConsentGrantRequest, len(requests))
	for index, request := range requests {
		grants[index] = processingstore.ProcessingConsentGrantRequest{
			Principal: request.Principal, Scope: request.Scope, ProfileFingerprint: request.ProfileFingerprint,
			DisclosureFingerprint: request.DisclosureFingerprint, InputClasses: request.InputClasses,
			RetainedArtifactClasses: request.RetainedArtifactClasses, ExpiresAt: expiresAt}
	}
	return grants
}

type renditionRun struct{ jobID, waiterID, attachmentID, authorizationGrantID string }

func (service *Service) runRendition(ctx context.Context, node corestore.Node, version corestore.ContentVersion,
	profileName string, profile configuredProfile, principal, scope string, prepared *preparedRendition, onEnqueued func(renditionRun),
	options processingRunOptions,
) (renditionRun, error) {
	if password, _ := ctx.Value(pdfPasswordKey{}).(string); password != "" {
		service.pdfPasswordsMu.Lock()
		if service.pdfPasswords == nil {
			service.pdfPasswords = make(map[string]map[*string]struct{})
		}
		if service.pdfPasswords[version.BlobHash] == nil {
			service.pdfPasswords[version.BlobHash] = make(map[*string]struct{})
		}
		service.pdfPasswords[version.BlobHash][&password] = struct{}{}
		service.pdfPasswordsMu.Unlock()
		defer func() {
			service.pdfPasswordsMu.Lock()
			delete(service.pdfPasswords[version.BlobHash], &password)
			if len(service.pdfPasswords[version.BlobHash]) == 0 {
				delete(service.pdfPasswords, version.BlobHash)
			}
			service.pdfPasswordsMu.Unlock()
		}()
	}
	var source mediaSourceBinding
	if _, supplied := suppliedInputKind(profileName); supplied {
		var err error
		source.sourceID, source.sourceVersionID, err = service.catalog.MediaSourceBindingForContentVersion(
			ctx, service.principal, version.ID)
		if err != nil {
			return renditionRun{}, err
		}
	}
	inputBinding, err := service.resolveMediaInputBinding(
		ctx, profileName, version.BlobHash, source, "")
	if err == nil && profileRenditionInput(profile) == document.RenditionInputDerivedUpload {
		inputBinding, err = service.photoDescriptionBinding(ctx, version)
	}
	if err != nil {
		return renditionRun{}, err
	}
	job, waiter, err := service.enqueuePreparedRendition(ctx, node, version, profile,
		processingstore.ProviderOperationAuthorizationRequest{Principal: principal, Scope: scope,
			ProfileFingerprint:      profile.record.Fingerprint,
			DisclosureFingerprint:   profile.record.RenditionDisclosureFingerprint,
			InputClasses:            []string{string(profileRenditionInput(profile))},
			RetainedArtifactClasses: retainedRenditionClasses(profile.portable)}, inputBinding,
		// Explicit setup requests retries; a single build sets no run options.
		profileRenditionInput(profile) == document.RenditionInputDerivedUpload || options == (processingRunOptions{}) || options.retryUnavailable || options.retryUnknown, options.retryUnknown, prepared)
	if err != nil {
		return renditionRun{}, err
	}
	if onEnqueued != nil {
		onEnqueued(renditionRun{jobID: job.ID, waiterID: waiter.ID, attachmentID: waiter.AttachmentID})
		var cancel context.CancelFunc
		ctx, cancel = service.continueRun(ctx)
		defer cancel()
	}
	return service.runRenditionJob(ctx, job.ID, waiter.ID, options)
}

func (service *Service) runRenditionJob(ctx context.Context, jobID, waiterID string,
	options processingRunOptions,
) (renditionRun, error) {
	if current, statusErr := service.catalog.RenditionJobByID(ctx, jobID); statusErr == nil &&
		current.State == processingstore.RenditionJobCompleted {
		return service.renditionResult(ctx, waiterID)
	}
	// A settled photo publishes its waiter at admission, whatever its job does.
	if waiter, err := service.catalog.RenditionJobWaiterByID(ctx, waiterID); err == nil && waiter.State == "published" {
		return service.renditionResult(ctx, waiterID)
	}
	worker, err := NewRenditionWorker(RenditionWorkerConfig{Catalog: service.catalog, Blobs: service.blobs,
		Runtime: service.renditions, Gate: service.gate, Owner: "embedded-rendition-worker-" + uuid.New().String(), Logger: service.logger,
		LeaseDuration: 5 * time.Minute, IdleDelay: time.Millisecond, Clock: service.clock})
	if err != nil {
		return renditionRun{}, err
	}
	for {
		_, err := worker.RunJob(ctx, jobID)
		current, statusErr := service.catalog.RenditionJobByID(ctx, jobID)
		if statusErr != nil {
			return renditionRun{}, errors.Join(err, statusErr)
		}
		switch current.State {
		case processingstore.RenditionJobQueued, processingstore.RenditionJobRunning, processingstore.RenditionJobRetryWait:
		case processingstore.RenditionJobCompleted:
			return service.renditionResult(ctx, waiterID)
		case processingstore.RenditionJobFailed:
			if current.FailureCode == processingstore.RenditionFailureConsent {
				return renditionRun{}, ErrConsentRequired
			}
			return renditionRun{}, &processingstore.RenditionJobFailedError{Code: current.FailureCode, Characters: current.FailureCharacters, CharacterLimit: current.FailureCharacterLimit}
		case processingstore.RenditionJobOperatorRequired:
			return renditionRun{}, ErrRenditionOperatorRequired
		}
		overdue := errors.Is(err, processingstore.ErrRenditionJobTranscriptionOverdue)
		if err != nil && !overdue {
			return renditionRun{}, err
		}
		// Local readers can move on during backoff. Remote and hosted readers
		// wait so an outage or rate limit doesn't send every pending file.
		if options.yieldOnRetry && current.State == processingstore.RenditionJobRetryWait {
			return renditionRun{}, runtimeUnavailable(errRenditionRetryPending)
		}
		if options.noTaskWait && (overdue || current.State == processingstore.RenditionJobRetryWait &&
			current.FailureCode == processingstore.RenditionFailureAmbiguous) {
			return renditionRun{}, runtimeUnavailable(errors.New("a file is still converting; run setup again later"))
		}
		// Shared work and provider retries must finish before building embeddings.
		if err := jobs.Wait(ctx, 100*time.Millisecond); err != nil {
			return renditionRun{}, err
		}
	}
}

func (service *Service) renditionResult(ctx context.Context, waiterID string) (renditionRun, error) {
	waiter, err := service.catalog.RenditionJobWaiterByID(ctx, waiterID)
	if err != nil {
		return renditionRun{}, err
	}
	// Shared work can finish while rejecting this request's publication authority.
	if waiter.State == "published" {
		return renditionRun{jobID: waiter.JobID, waiterID: waiter.ID,
			attachmentID: waiter.AttachmentID, authorizationGrantID: waiter.AuthorizationGrantID}, nil
	}
	if waiter.FailureCode == processingstore.RenditionFailureConsent {
		return renditionRun{}, ErrConsentRequired
	}
	if waiter.FailureCode == processingstore.RenditionFailureStaleAuthority {
		return renditionRun{}, ErrPlanChanged
	}
	return renditionRun{}, fmt.Errorf("%w: rendition request is %s", ErrRenditionFailed, waiter.State)
}

func (service *Service) Status(ctx context.Context, jobID string) (Status, error) {
	waiter, waiterErr := service.catalog.RenditionJobWaiterByID(ctx, jobID)
	if waiterErr == nil {
		if waiter.State == "rejected" {
			failureCode := string(waiter.FailureCode)
			if failureCode == "" {
				failureCode = "authorization"
			}
			return Status{JobID: jobID, State: "failed", Phase: "authorization",
				FailureCode: failureCode, EmbeddingJobIDs: []string{}}, nil
		}
		var rendition processingstore.RenditionJob
		if waiter.State == "published" {
			rendition = processingstore.RenditionJob{ID: waiter.JobID,
				State: processingstore.RenditionJobCompleted, Phase: processingstore.RenditionPhasePublished}
		} else {
			var err error
			rendition, err = service.catalog.RenditionJobByID(ctx, waiter.JobID)
			if err != nil {
				return Status{}, err
			}
		}
		embeddings, err := service.catalog.EmbeddingJobsForVersionProfileConsentSet(ctx,
			waiter.ContentVersionID, waiter.ProfileFingerprint,
			waiter.AuthorizationGrantID)
		if err != nil {
			return Status{}, err
		}
		return service.profileStatus(ctx, jobID, waiter.ProfileFingerprint, &rendition, embeddings)
	}
	if !errors.Is(waiterErr, corestore.ErrNotFound) {
		return Status{}, waiterErr
	}
	embedding, embeddingErr := service.catalog.EmbeddingJobByID(ctx, jobID)
	if embeddingErr == nil {
		embeddings, err := service.catalog.EmbeddingJobsForVersionProfileConsentSet(ctx,
			embedding.ContentVersionID, embedding.ProfileFingerprint,
			embedding.AuthorizationGrantID)
		if err != nil {
			return Status{}, err
		}
		return service.profileStatus(ctx, jobID, embedding.ProfileFingerprint, nil, embeddings)
	}
	if !errors.Is(embeddingErr, corestore.ErrNotFound) {
		return Status{}, embeddingErr
	}
	// RenditionJobID remains separately exposed for callers that intentionally
	// want only the shared rendition-stage status.
	rendition, err := service.catalog.RenditionJobByID(ctx, jobID)
	if err != nil {
		return Status{}, err
	}
	return aggregateStatus(jobID, &rendition, nil), nil
}

func (service *Service) profileStatus(ctx context.Context, jobID, profileFingerprint string, rendition *processingstore.RenditionJob,
	embeddings []processingstore.EmbeddingJobStatus,
) (Status, error) {
	record, err := service.catalog.ProcessingProfile(ctx, profileFingerprint)
	if err != nil {
		return Status{}, err
	}
	var profile document.ProcessingProfileV1
	if err := json.Unmarshal(record.CanonicalProfile, &profile, json.RejectUnknownMembers(true)); err != nil {
		return Status{}, err
	}
	if (configuredProfile{portable: profile}).hasFaces() {
		return Status{}, ErrProfileNotConfigured
	}
	embeddings = selectBindingJobs(jobID, selectedMediaJobs(profile, jobID, embeddings))
	status := aggregateStatus(jobID, rendition, embeddings)
	if status.State == "completed" && !service.meaningOff && missingRequiredEmbedding(profile, embeddings) {
		status.State, status.Phase = "partial", phaseEmbedding
	}
	return status, nil
}

func embeddingJobSatisfied(job processingstore.EmbeddingJobStatus) bool {
	return job.Satisfied && (job.State == statusQueued || job.State == "retry_wait" || job.State == "running" ||
		(job.State == statusFailed && job.FailureCode == processingstore.EmbeddingFailureProviderUnavailable))
}

func selectedMediaJobs(profile document.ProcessingProfileV1, jobID string, jobs []processingstore.EmbeddingJobStatus) []processingstore.EmbeddingJobStatus {
	for _, job := range jobs {
		if job.ID != jobID || (job.State != statusCompleted && !embeddingJobSatisfied(job)) {
			continue
		}
		for _, binding := range profile.Embeddings {
			if binding.MediaFallbackBinding == "" {
				continue
			}
			alternative := ""
			switch job.BindingID {
			case binding.Name:
				alternative = binding.MediaFallbackBinding
			case binding.MediaFallbackBinding:
				alternative = binding.Name
			}
			if alternative != "" {
				return slices.DeleteFunc(slices.Clone(jobs), func(other processingstore.EmbeddingJobStatus) bool { return other.BindingID == alternative })
			}
		}
	}
	return jobs
}

func selectBindingJobs(jobID string, jobs []processingstore.EmbeddingJobStatus) []processingstore.EmbeddingJobStatus {
	if len(jobs) < 2 {
		return jobs
	}
	selected := make([]processingstore.EmbeddingJobStatus, 0, len(jobs))
	indexByBinding := make(map[string]int, len(jobs))
	rank := func(job processingstore.EmbeddingJobStatus) int {
		switch {
		case job.ID == jobID:
			return 3
		case job.State == statusCompleted || embeddingJobSatisfied(job):
			return 2
		case job.State != statusAbandoned:
			return 1
		default:
			return 0
		}
	}
	for _, job := range jobs {
		if idx, exists := indexByBinding[job.BindingID]; exists {
			if rank(job) > rank(selected[idx]) {
				selected[idx] = job
			}
			continue
		}
		indexByBinding[job.BindingID] = len(selected)
		selected = append(selected, job)
	}
	return selected
}

func missingRequiredEmbedding(profile document.ProcessingProfileV1, embeddings []processingstore.EmbeddingJobStatus) bool {
	var pairs map[string]string
	for _, binding := range profile.Embeddings {
		if binding.MediaFallbackBinding != "" {
			if pairs == nil {
				pairs = make(map[string]string)
			}
			pairs[binding.Name] = binding.MediaFallbackBinding
		}
	}
	hasJob := func(name string) bool {
		return slices.ContainsFunc(embeddings, func(job processingstore.EmbeddingJobStatus) bool { return job.BindingID == name })
	}
	for _, binding := range profile.Embeddings {
		if binding.Activation != document.EmbeddingRequired || hasJob(binding.Name) {
			continue
		}
		paired := false
		for kit, fallback := range pairs {
			if (binding.Name == kit && hasJob(fallback)) || (binding.Name == fallback && hasJob(kit)) {
				paired = true
				break
			}
		}
		if !paired {
			return true
		}
	}
	return false
}

func aggregateStatus(jobID string, rendition *processingstore.RenditionJob,
	embeddings []processingstore.EmbeddingJobStatus,
) Status {
	status := Status{JobID: jobID, State: "completed", Phase: phaseEmbedding,
		EmbeddingJobIDs: make([]string, len(embeddings))}
	if rendition != nil {
		status.State, status.Phase, status.FailureCode = string(rendition.State),
			string(rendition.Phase), string(rendition.FailureCode)
		status.FailureCharacters, status.FailureCharacterLimit = rendition.FailureCharacters, rendition.FailureCharacterLimit
	}
	for index, embedding := range embeddings {
		status.EmbeddingJobIDs[index] = embedding.ID
		status.ReusedRows += embedding.ReusedRows
		status.ProviderCalls += embedding.ProviderCalls
		if embedding.State == statusCompleted || embeddingJobSatisfied(embedding) {
			status.CompletedBindings++
		}
	}
	if rendition != nil && rendition.State != processingstore.RenditionJobCompleted {
		return status
	}
	for _, wanted := range []string{statusFailed, statusAbandoned, "retry_wait", "running", statusQueued, statusPartial} {
		for _, embedding := range embeddings {
			state := embedding.State
			if embeddingJobSatisfied(embedding) {
				state = statusCompleted
			}
			if embedding.Activation == document.EmbeddingOptional && (state == statusFailed || state == statusAbandoned) {
				state = statusPartial
			}
			if state == wanted {
				status.State, status.Phase = state, phaseEmbedding
				status.FailureCode = string(embedding.FailureCode)
				return status
			}
		}
	}
	for _, embedding := range embeddings {
		if embedding.State != statusCompleted && !embeddingJobSatisfied(embedding) {
			status.State, status.Phase = embedding.State, phaseEmbedding
			status.FailureCode = string(embedding.FailureCode)
			return status
		}
	}
	if len(embeddings) != 0 {
		status.State, status.Phase, status.FailureCode = "completed", phaseEmbedding, ""
	}
	return status
}

func (service *Service) Rendition(ctx context.Context, selector Selector, limit int64) (Rendition, error) {
	node, _, profile, err := service.resolve(ctx, selector)
	if err != nil {
		return Rendition{}, err
	}
	view, err := service.catalog.ActiveRendition(ctx, selector.ContentVersionID, profile.record.Fingerprint)
	if err != nil {
		return Rendition{}, err
	}
	return service.renditionFromView(ctx, node, selector.ContentVersionID, view, limit)
}

func (service *Service) RenditionByAttachment(ctx context.Context, attachmentID string, limit int64) (Rendition, error) {
	view, err := service.catalog.ActiveRenditionByAttachment(ctx, attachmentID)
	if err != nil {
		return Rendition{}, err
	}
	version, err := service.catalog.ContentVersionByID(ctx, view.Attachment.ContentVersionID)
	if err != nil {
		return Rendition{}, err
	}
	node, err := service.catalog.NodeByID(ctx, version.NodeID)
	if err != nil {
		return Rendition{}, err
	}
	return service.renditionFromView(ctx, node, version.ID, view, limit)
}

func (service *Service) checkRenditionInput(ctx context.Context, contentVersionID, buildID string) error {
	visible, err := service.catalog.ContentVersionVisible(ctx, contentVersionID, service.principal)
	if err != nil {
		return err
	}
	if !visible {
		return corestore.ErrNotFound
	}
	inputBinding, err := service.catalog.RenditionInputBinding(ctx, buildID)
	if err != nil {
		return err
	}
	if inputBinding != "" {
		visible, bindingErr := service.catalog.MediaInputBindingVisibleForContentVersion(
			ctx, service.principal, contentVersionID, inputBinding)
		if bindingErr != nil || !visible {
			return corestore.ErrNotFound
		}
	}
	return nil
}

func (service *Service) renditionFromView(ctx context.Context, node corestore.Node, contentVersionID string,
	view processingstore.RenditionView, limit int64,
) (Rendition, error) {
	if err := service.checkRenditionInput(ctx, contentVersionID, view.Build.ID); err != nil {
		return Rendition{}, err
	}
	if limit == 0 {
		limit = MaxRenditionBytes
	}
	if limit < 1 || limit > MaxRenditionBytes {
		return Rendition{}, errors.New("rendition byte limit is invalid")
	}
	var artifact processingstore.RenditionArtifactRecord
	for _, candidate := range view.Build.Artifacts {
		if candidate.Role == sanitizedMarkdownRole {
			artifact = candidate
			break
		}
	}
	if artifact.ID == "" {
		return Rendition{}, corestore.ErrNotFound
	}
	if artifact.Size > limit {
		return Rendition{}, errors.New("rendition exceeds requested byte limit")
	}
	reader, size, err := service.blobs.OpenStreamContext(ctx, artifact.BlobHash)
	if err != nil {
		return Rendition{}, err
	}
	if size != artifact.Size {
		_ = reader.Close()
		return Rendition{}, errors.New("rendition blob size disagrees with catalog authority")
	}
	return Rendition{VaultUID: service.catalog.VaultID(), NodeID: node.ID,
		ContentVersionID: contentVersionID, ProfileFingerprint: view.Attachment.Profile.Fingerprint,
		AttachmentID: view.Attachment.ID, BuildID: view.Build.ID, ArtifactID: artifact.ID,
		SHA256: artifact.BlobHash, Size: artifact.Size, Completeness: string(view.Build.Completeness),
		Warnings: slices.Clone(view.Build.Warnings), Reader: reader}, nil
}

func (service *Service) Coverage(ctx context.Context, profileName string, fence SourceFence) (Coverage, error) {
	profile, ids, err := service.profileFence(profileName, fence)
	if err != nil {
		return Coverage{}, err
	}
	snapshot, err := service.coverageSnapshot(ctx, profile, ids)
	if err != nil {
		return Coverage{}, err
	}
	toClass := func(item processingstore.ProcessingClassCoverage) CoverageClass {
		return CoverageClass{Name: item.Name, Required: item.Required, State: item.State,
			Complete: item.Complete, Unavailable: item.Unavailable, Stale: item.Stale,
			Ineligible: item.Ineligible, Rebuilding: item.Rebuilding,
			PreviousServing: item.PreviousGenerationServing, Total: item.Total}
	}
	report := Coverage{VaultUID: service.catalog.VaultID(), ProfileFingerprint: profile.record.Fingerprint,
		State: "complete", Renditions: CoverageClass{Name: "rendition", State: "not_required", Total: len(ids)}}
	if profileName == PDFTextProfileName {
		pages, state, unavailable, err := service.PDFPageGaps(ctx, fence)
		if err != nil {
			return Coverage{}, err
		}
		report.PagesWithoutText, report.PageCoverage, report.PageCoverageUnavailable = pages, state, unavailable
	}

	// A description profile attaches no rendition, so there is none to cover.
	if profile.portable.Rendition != nil && profileRenditionInput(profile) == document.RenditionInputOriginalFile {
		report.Renditions = toClass(snapshot.Renditions)
		report.Renditions.Name, report.Renditions.Required = "rendition", true
		if report.Renditions.Complete+report.Renditions.Rebuilding != report.Renditions.Total {
			report.State = "partial"
		} else if report.Renditions.Rebuilding > 0 {
			report.State = "rebuilding"
		}
	}
	required, requiredIncomplete, requiredRebuilding := false, false, false
	optionalRebuilding, optionalIncomplete := false, false
	for _, coverage := range snapshot.Embeddings {
		item := toClass(coverage)
		report.Embeddings = append(report.Embeddings, item)
		if item.Required {
			required = true
			requiredIncomplete = requiredIncomplete || item.Complete+item.Rebuilding != item.Total
			requiredRebuilding = requiredRebuilding || item.Rebuilding > 0
		} else {
			optionalIncomplete = optionalIncomplete || item.Complete+item.Rebuilding != item.Total
			optionalRebuilding = optionalRebuilding || item.Rebuilding > 0
		}
	}
	if report.State == "partial" || requiredIncomplete || (!required && optionalIncomplete) {
		report.State = "partial"
	} else if requiredRebuilding || (!required && optionalRebuilding) {
		report.State = "rebuilding"
	}
	return report, nil
}

// ResolveSourceFence captures exact current/live search authority without
// invoking any retrieval or provider operation.
func (service *Service) ResolveSourceFence(
	ctx context.Context, request SourceFenceResolveRequest,
) (SourceFenceResolution, error) {
	resolved, err := service.catalog.ResolveProcessingSourceFence(ctx, querystore.ProcessingSourceFenceRequest{
		ContentVersionIDs: request.ContentVersionIDs,
		Filters:           request.Filters,
	})
	if err != nil {
		return SourceFenceResolution{}, err
	}
	fence := SourceFence{VaultUID: service.catalog.VaultID(), ContentVersionIDs: resolved.ContentVersionIDs}
	fingerprint, err := SourceFenceFingerprint(fence)
	if err != nil {
		return SourceFenceResolution{}, err
	}
	return SourceFenceResolution{Fence: fence, FenceFingerprint: fingerprint,
		ObservedScopeCount: resolved.ObservedScopeCount}, nil
}

func (service *Service) Search(ctx context.Context, request SearchRequest) (retrieval.Report, error) {
	asOf, err := document.ResolveValidityDate(request.AsOf)
	if err != nil {
		return retrieval.Report{}, fmt.Errorf("%w: %w", store.ErrInvalidSupersession, err)
	}
	request.AsOf = asOf
	explicit := request.Fence.VaultUID != "" || len(request.Fence.ContentVersionIDs) != 0
	if explicit == (request.AllLive != nil) {
		return retrieval.Report{}, fmt.Errorf("%w: send exactly one of fence or scope", processingstore.ErrInvalidProcessingSourceFence)
	}
	if request.AllLive != nil && request.MediaSources != nil {
		return retrieval.Report{}, ErrMediaSearchInvalid
	}
	var profile configuredProfile
	var ids []string
	var searchScope querystore.SearchOptions
	if request.AllLive != nil {
		var ok bool
		profile, ok = service.profiles[request.Profile]
		if !ok || profile.hasFaces() {
			return retrieval.Report{}, ErrProfileNotConfigured
		}
		searchScope, err = service.catalog.NormalizeProcessingSearchFilters(ctx, *request.AllLive)
	} else {
		profile, ids, err = service.profileFence(request.Profile, request.Fence)
		searchScope.ContentVersionIDs = ids
	}
	if err != nil {
		return retrieval.Report{}, err
	}
	prepared, err := service.prepareSearch(request, profile)
	if err != nil {
		return retrieval.Report{}, err
	}
	semantic := prepared.mode == retrieval.ModeSemantic || prepared.mode == retrieval.ModeHybrid
	if request.AllLive != nil && semantic && len(profile.portable.Embeddings) != 0 {
		exists, err := service.catalog.LiveSearchScopeExists(ctx, searchScope)
		if err != nil {
			return retrieval.Report{}, err
		}
		if !exists {
			binding, err := selectEmbeddingBinding(profile.portable, prepared.bindingID)
			if err != nil {
				return retrieval.Report{}, err
			}
			report, err := prepared.searcher.SearchEmpty(ctx, prepared.mode, binding.Activation == document.EmbeddingRequired)
			report.AsOf = asOf
			return report, err
		}
	}
	if request.MediaSources != nil {
		return service.searchMediaSources(ctx, request, ids, prepared)
	}
	if semantic {
		available, err := service.catalog.VectorIndexAvailable(ctx)
		if err != nil {
			return retrieval.Report{}, err
		}
		if !available {
			return retrieval.Report{}, processingstore.ErrVectorIndexBackendUnavailable
		}
	}
	searchCtx, closeEgress, err := service.beginSearchEgress(ctx, profile, prepared)
	if err != nil {
		return retrieval.Report{}, err
	}
	defer closeEgress()
	if provider := profile.embedders[prepared.bindingID]; provider != nil {
		descriptor := provider.Descriptor()
		searchScope.EmbeddingDescriptor = &descriptor
		searchScope.VectorSpaceID = profile.vectorSpaces[prepared.bindingID]
	}
	candidateLimit := min(profile.portable.Retrieval.LexicalLimit+profile.portable.Retrieval.VectorLimit, document.MaxRetrievalCandidateLimit)
	report, err := prepared.searcher.Search(searchCtx, retrieval.Query{Text: request.Query, Mode: prepared.mode,
		LexicalLimit: profile.portable.Retrieval.LexicalLimit, VectorLimit: profile.portable.Retrieval.VectorLimit,
		Limit: candidateLimit, Scope: searchScope, ContentFirst: request.ContentFirst,
		ProcessingProfileFingerprint: profile.record.Fingerprint, BindingID: prepared.bindingID,
		Authorization: prepared.authorization})
	if err != nil {
		return retrieval.Report{}, err
	}
	if prepared.hybridWhileBuilding {
		report.Degradations = append(report.Degradations, "Search by meaning isn't ready. This search used keywords.")
	}
	err = service.applyValidity(ctx, &report, searchScope, asOf)
	if err != nil {
		return retrieval.Report{}, err
	}
	if len(report.Results) > prepared.limit {
		report.Results = report.Results[:prepared.limit]
		report.Truncated = true
	}
	report.RequestedMode = prepared.requestedMode
	report.AsOf = asOf
	return report, nil
}

// ValidateSearch applies the same profile, query, mode, limit, and binding
// semantics as Search without executing or widening a source-fenced search.
func (service *Service) ValidateSearch(ctx context.Context, request SearchRequest) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	profile, ok := service.profiles[request.Profile]
	if !ok {
		return ErrProfileNotConfigured
	}
	_, err := service.prepareSearch(request, profile)
	return err
}

// beginSearchEgress is shared by ordinary and selected-media retrieval. The
// selected lane calls it only after it has eligible vector candidates.
func (service *Service) beginSearchEgress(ctx context.Context, profile configuredProfile, prepared preparedSearch) (context.Context, func(), error) {
	if prepared.authorization.ProviderID == "" || (prepared.mode != retrieval.ModeSemantic && prepared.mode != retrieval.ModeHybrid) {
		return ctx, func() {}, nil
	}
	available, err := service.catalog.VectorIndexAvailable(ctx)
	if err != nil {
		return nil, nil, err
	}
	if !available {
		return nil, nil, processingstore.ErrVectorIndexBackendUnavailable
	}
	binding, err := selectDocumentSearchBinding(profile.portable, prepared.bindingID, prepared.mode)
	if err != nil {
		return nil, nil, err
	}
	_, fence, err := service.catalog.BeginProviderEgress(ctx, processingstore.ProviderOperationAuthorizationRequest{
		Principal: service.principal, Scope: service.scope, ProfileFingerprint: profile.record.Fingerprint, DisclosureFingerprint: binding.DisclosureFingerprint,
		InputClasses: []string{"query_text"}, RetainedArtifactClasses: []string{},
	})
	if err != nil {
		return nil, nil, err
	}
	return fence.ProviderContext(ctx), fence.Close, nil
}

type preparedSearch struct {
	hybridWhileBuilding bool
	searcher            *retrieval.Searcher
	mode                retrieval.Mode
	requestedMode       retrieval.Mode
	limit               int
	bindingID           string
	authorization       document.EmbeddingAuthorization
}

func (service *Service) prepareSearch(
	request SearchRequest, profile configuredProfile,
) (preparedSearch, error) {
	if strings.TrimSpace(request.Query) == "" {
		return preparedSearch{}, querystore.ErrSearchQueryRequired
	}
	mode := retrieval.Mode(request.Mode)
	if _, err := embedding.NormalizeSearchOptions(embedding.SearchOptions{Mode: embedding.SearchMode(mode)}); err != nil {
		return preparedSearch{}, err
	}
	if mode == "" {
		mode = retrieval.ModeAuto
	}
	requestedMode := mode
	building := request.Profile == config.LocalTextProfile && service.building.Load()
	if building && (mode == retrieval.ModeHybrid || mode == retrieval.ModeAuto) {
		mode = retrieval.ModeLexical
	}
	if request.MediaSources != nil && request.Rerank {
		return preparedSearch{}, ErrMediaSearchInvalid
	}
	limit := request.Limit
	if limit == 0 {
		limit = DefaultSearchLimit
	}
	if limit < 1 || limit > MaxSearchLimit {
		return preparedSearch{}, errors.New("document search limit is invalid")
	}
	if request.Rerank && profile.rerankingProvider == nil {
		return preparedSearch{}, ErrRerankingUnavailable
	}
	searcherConfig := retrieval.SearcherConfig{Backend: service.catalog,
		Owner: "embedded-document-search", LeaseDuration: 5 * time.Minute,
		MediaEvidence: service.mediaEvidence}
	var authorization document.EmbeddingAuthorization
	if !service.meaningOff && len(profile.portable.Embeddings) != 0 {
		selectedSemantic := request.MediaSources != nil && (mode == retrieval.ModeSemantic || mode == retrieval.ModeHybrid)
		var (
			binding    document.EmbeddingBindingV1
			bindingErr error
		)
		if selectedSemantic {
			binding, bindingErr = selectSelectedMediaSearchBinding(profile.portable, request.BindingID)
		} else {
			binding, bindingErr = selectDocumentSearchBinding(profile.portable, request.BindingID, mode)
		}
		if building && mode == retrieval.ModeSemantic && (bindingErr == nil || errors.Is(bindingErr, ErrSemanticUnavailable)) {
			return preparedSearch{}, ErrSemanticNotReady
		}
		if selectedSemantic && errors.Is(bindingErr, ErrSemanticUnavailable) {
			mode = retrieval.ModeLexical
		} else if errors.Is(bindingErr, corestore.ErrNotFound) && request.BindingID == "" && mode != retrieval.ModeSemantic {
			mode = retrieval.ModeLexical
		} else if bindingErr != nil {
			return preparedSearch{}, bindingErr
		}
		if bindingErr == nil {
			if !selectedSemantic && request.BindingID == "" && mode != retrieval.ModeLexical {
				for kit, fallback := range profile.mediaFallbackBindings {
					if binding.Name == fallback {
						binding, bindingErr = selectDocumentSearchBinding(profile.portable, kit, mode)
						if bindingErr != nil {
							return preparedSearch{}, bindingErr
						}
						break
					}
				}
			}
			if (mode == retrieval.ModeSemantic || selectedSemantic) && !profile.embedders[binding.Name].Descriptor().SupportsTextQuery {
				if !selectedSemantic {
					return preparedSearch{}, ErrSemanticUnavailable
				}
				mode = retrieval.ModeLexical
			}
			request.BindingID = binding.Name
			searcherConfig.Encoders = service.embeddings
			authorization = document.EmbeddingAuthorization{ProviderID: binding.Descriptor.ID,
				DescriptorFingerprint: binding.Descriptor.Fingerprint,
				PolicyFingerprint:     profile.embedders[binding.Name].Descriptor().PolicyFingerprint,
				MaxBatchItems:         1, MaxInputBytes: binding.MaxInputBytes, MaxResponseBytes: binding.MaxResponseBytes}
		}
	} else if mode == retrieval.ModeSemantic || mode == retrieval.ModeHybrid {
		if request.MediaSources == nil {
			return preparedSearch{}, ErrSemanticUnavailable
		}
		if request.BindingID != "" {
			return preparedSearch{}, fmt.Errorf("embedding binding %q: %w", request.BindingID, corestore.ErrNotFound)
		}
		mode = retrieval.ModeLexical
	}
	if request.Rerank {
		rerankingAuth := &rerankingAuthorizer{catalog: service.catalog, principal: service.principal,
			scope: service.scope, profileFingerprint: profile.record.Fingerprint,
			disclosureFingerprint: profile.rerankingDisclosure.Deployment}
		searcherConfig.Reranking = retrieval.RerankingConfig{Enabled: true,
			Profile: profile.rerankingProfile, Provider: profile.rerankingProvider,
			Authorizer: rerankingAuth, Deadline: profile.rerankingDeadline,
			FailurePolicy: profile.rerankingFailurePolicy}
	}
	searcher, err := retrieval.NewSearcher(searcherConfig)
	if err != nil {
		return preparedSearch{}, err
	}
	return preparedSearch{hybridWhileBuilding: building && requestedMode == retrieval.ModeHybrid, searcher: searcher, mode: mode, requestedMode: requestedMode, limit: limit,
		bindingID: request.BindingID, authorization: authorization}, nil
}

func (service *Service) runEmbeddings(ctx context.Context, version corestore.ContentVersion,
	profile configuredProfile, principal, scope, consentSetGrantID string, onEnqueued func([]string), options processingRunOptions,
) ([]string, error) {
	if service.meaningOff && profile.portable.Rendition == nil {
		return nil, ErrSemanticUnavailable
	}
	if service.meaningOff || len(profile.portable.Embeddings) == 0 {
		return []string{}, nil
	}
	_, fingerprints, err := document.CanonicalProfile(profile.portable)
	if err != nil {
		return nil, err
	}
	jobIDs := make([]string, 0, len(profile.portable.Embeddings))
	bindings := make([]document.EmbeddingBindingV1, 0, len(profile.portable.Embeddings))
	vectorSpaces := make([]string, 0, len(profile.portable.Embeddings))
	var ineligibleErr, heldErr error
	existing := make(map[string]bool)
	if options.missingOnly {
		jobs, err := service.catalog.EmbeddingJobsForVersionProfileConsentSet(ctx, version.ID, profile.record.Fingerprint, consentSetGrantID)
		if err != nil {
			return nil, err
		}
		for _, job := range jobs {
			existing[job.BindingID] = true
		}
	}
	skipped, err := service.mediaSkippedBindings(ctx, version, profile)
	if err != nil {
		return nil, err
	}
	for _, binding := range profile.portable.Embeddings {
		if existing[binding.Name] {
			continue
		}
		if options.directOnly && binding.InputKind != document.EmbeddingInputOriginalFile {
			continue
		}
		if skipped[binding.Name] || options.watchChunks && !isChunkEmbedding(binding) {
			continue
		}
		var generation processingstore.EmbeddingInputGenerationRecord
		switch binding.InputKind {
		case document.EmbeddingInputImage:
			generation, _, err = profile.embeddingRuntimes[binding.Name].ImageGeneration(ctx, profile.record, binding, version.ID)
			if errors.Is(err, ErrSourceIneligible) {
				ineligibleErr = err
				continue
			}
			if err != nil {
				return jobIDs, err
			}
		case document.EmbeddingInputOriginalFile:
			generation = processingstore.DirectEmbeddingGeneration(version, profile.record.Fingerprint,
				fingerprints.EmbeddingInput[binding.Name], binding)
		case document.EmbeddingInputRenditionChunk:
			generation, err = service.chunkEmbeddingGeneration(ctx, version, profile, binding)
			if err != nil {
				return jobIDs, err
			}
			if len(generation.Inputs) == 0 {
				continue
			}
		default:
			return jobIDs, fmt.Errorf("embedding binding %q has an unsupported input kind", binding.Name)
		}
		if binding.InputKind == document.EmbeddingInputRenditionChunk || binding.InputKind == document.EmbeddingInputOriginalFile {
			generation.AdmissionOrigin = processingstore.EmbeddingAdmissionOriginExplicit
			if options.watchChunks && binding.InputKind == document.EmbeddingInputRenditionChunk {
				generation.AdmissionOrigin = processingstore.EmbeddingAdmissionOriginAutomaticWatch
			}
		}
		authorization := embeddingConsentRequest(profile, binding, principal, scope, options.watchChunks)
		var admitted processingstore.ProviderOperationAuthorization
		if consentSetGrantID == "" {
			admitted, err = service.catalog.AuthorizeProviderOperation(ctx, authorization)
			if err == nil {
				consentSetGrantID = admitted.GrantID
			}
		} else {
			admitted, err = service.catalog.AuthorizeProviderOperationFromConsentSet(
				ctx, consentSetGrantID, authorization)
		}
		if err != nil {
			return jobIDs, err
		}
		authorization.PriorAuthorization = &admitted
		var job processingstore.EmbeddingJob
		enqueueErr := service.gate.MutateContext(ctx, func() error {
			var err error
			job, err = service.catalog.EnqueueEmbeddingJob(ctx, processingstore.EmbeddingJobRequest{
				ContentVersionID: version.ID, Profile: profile.record, BindingID: binding.Name,
				VectorSpaceID: profile.vectorSpaces[binding.Name], Descriptor: profile.embedders[binding.Name].Descriptor(), InputGeneration: generation,
				Authorization: authorization, RetryUnavailable: options.retryUnavailable,
			})
			return err
		})
		if enqueueErr != nil {
			if errors.Is(enqueueErr, processingstore.ErrEmbeddingJobFenced) {
				return jobIDs, ErrPlanChanged
			}
			return jobIDs, enqueueErr
		}
		jobIDs = append(jobIDs, job.ID)
		bindings = append(bindings, binding)
		if len(jobIDs) == 1 && onEnqueued != nil {
			onEnqueued(slices.Clone(jobIDs))
			var cancel context.CancelFunc
			ctx, cancel = service.continueRun(ctx) //nolint:fatcontext // runs once, after the first job is enqueued
			defer cancel()
		}
	}
	if len(jobIDs) == 0 && profile.portable.Rendition == nil && ineligibleErr != nil {
		return jobIDs, &ImageSourceIneligibleError{Err: ineligibleErr}
	}
	for index, jobID := range jobIDs {
		binding := bindings[index]
		worker, err := NewEmbeddingWorker(EmbeddingWorkerConfig{
			holds:   service.embeddings.holds,
			Catalog: service.catalog, Authority: service.catalog, Blobs: service.blobs,
			GenerationBlobs: service.blobs, Runtime: profile.embeddingRuntimes[binding.Name], Gate: service.gate,
			Owner: "embedded-embedding-worker", LeaseDuration: 5 * time.Minute, IdleDelay: time.Millisecond,
			RetryLimit: 3, RetryBaseDelay: time.Millisecond, MaxRetryDelay: time.Second,
			AttemptLifetime: 10 * time.Minute, MaxRows: 100_000, MaxDimensions: 1_048_576,
			MaxVectorBlobBytes: 64 << 20, Clock: service.clock,
			DescriptorFingerprints: []string{binding.Descriptor.Fingerprint},
		})
		if err != nil {
			return jobIDs, err
		}
		for {
			_, runErr := worker.RunJob(ctx, jobID)
			if runErr != nil {
				if isEmbeddingWorkFence(runErr) {
					return jobIDs, ErrPlanChanged
				}
				return jobIDs, runErr
			}
			status, statusErr := service.catalog.EmbeddingJobByID(ctx, jobID)
			if statusErr != nil {
				return jobIDs, statusErr
			}
			if status.State == "abandoned" {
				return jobIDs, ErrPlanChanged
			}
			if status.State == "failed" && status.FailureCode == processingstore.EmbeddingFailureAuthorization {
				// Provider credentials and consent share a durable failure category.
				// Preserve provider partial results when this binding still has consent.
				_, consentErr := service.catalog.AuthorizeProviderOperation(ctx,
					embeddingConsentRequest(profile, binding, principal, scope, options.watchChunks))
				if consentErr != nil {
					return jobIDs, consentErr
				}
				if service.embeddings.holds.held(service.embeddings.holds.credentialForBinding(binding), service.clock()) && binding.Activation == document.EmbeddingRequired {
					heldErr = ErrEmbeddingAuthorizationHeld
				}
			}
			if status.State == statusCompleted || embeddingJobSatisfied(status) || status.State == statusFailed ||
				(status.State == "retry_wait" && status.FailureCode == processingstore.EmbeddingFailureProviderUnavailable && status.ClaimCount >= processingstore.EmbeddingJobMaxClaims) {
				if status.State == statusCompleted || embeddingJobSatisfied(status) {
					vectorSpaces = append(vectorSpaces, profile.vectorSpaces[binding.Name])
				}
				break
			}
			if status.State != "queued" && status.State != "running" && status.State != "retry_wait" {
				return jobIDs, errors.New("embedding job was not claimable")
			}
			if err := worker.wait(ctx, 100*time.Millisecond); err != nil {
				return jobIDs, err
			}
		}
	}
	if len(vectorSpaces) == 0 || options.deferIndex {
		return jobIDs, heldErr
	}
	if err := service.rebuildVectorSpaces(ctx, vectorSpaces); err != nil {
		return jobIDs, err
	}
	return jobIDs, heldErr
}

func (service *Service) kitMediaEligible(ctx context.Context, version corestore.ContentVersion, profile configuredProfile, binding document.EmbeddingBindingV1) (bool, error) {
	if !kitMediaType(version.MimeType) {
		return false, nil
	}
	work := EmbeddingWork{ProcessingProfile: profile.record, Binding: binding, Descriptor: profile.embedders[binding.Name].Descriptor(),
		SourceBlobHash: version.BlobHash, SourceBytes: version.Size, SourceMediaType: version.MimeType,
		SourceFilename: syntheticFilename("", version.MimeType, false)}
	if version.Size < 1 || version.Size > embeddingSourceLimit(work) {
		return false, nil
	}
	reader, err := service.blobs.OpenContext(ctx, version.BlobHash)
	if err != nil {
		return false, err
	}
	capability, inspectErr := media.InspectCapability(ctx, reader, directEmbeddingInspectionPolicy(work))
	closeErr := reader.Close()
	if inspectErr != nil || closeErr != nil {
		return false, errors.Join(inspectErr, closeErr)
	}
	facts, local := capability.UploadCapability().Facts()
	return capability.Eligible && local && openaicompat.SupportedMedia(facts), nil
}

func kitMediaType(value string) bool {
	mediaType, _, err := mime.ParseMediaType(value)
	return err == nil && (mediaType == "application/pdf" || strings.HasPrefix(mediaType, "image/") || strings.HasPrefix(mediaType, "video/"))
}

func (service *Service) newVectorIndexWorker(readVectorSet func(context.Context, processingstore.VectorIndexMember) ([]byte, error)) (*IndexWorker, error) {
	return NewIndexWorker(IndexWorkerConfig{Catalog: service.catalog,
		ReadVectorSet: readVectorSet,
		Mutate:        service.gate.MutateContext, Owner: "embedded-index-worker", BuildLease: 5 * time.Minute,
		ReaderLease: 5 * time.Minute, IdleDelay: time.Millisecond, Clock: service.clock})
}

func (service *Service) rebuildVectorSpaces(ctx context.Context, vectorSpaces []string) error {
	indexer, err := service.newVectorIndexWorker(func(ctx context.Context, member processingstore.VectorIndexMember) ([]byte, error) {
		return service.catalog.ReadVectorIndexVectorSet(ctx, service.blobs, member)
	})
	if err != nil {
		return err
	}
	for _, vectorSpace := range sortedUnique(vectorSpaces) {
		if err := service.rebuildVectorSpace(ctx, indexer, vectorSpace); err != nil {
			return err
		}
	}
	return nil
}

func (service *Service) rebuildVectorSpace(ctx context.Context, indexer *IndexWorker, vectorSpace string) error {
	service.vectorBuildMu.Lock()
	if service.vectorBuilds == nil {
		service.vectorBuilds = make(map[string]*semaphore.Weighted)
	}
	slot := service.vectorBuilds[vectorSpace]
	if slot == nil {
		slot = semaphore.NewWeighted(1)
		service.vectorBuilds[vectorSpace] = slot
	}
	service.vectorBuildMu.Unlock()

	waited := !slot.TryAcquire(1)
	if waited {
		if err := slot.Acquire(ctx, 1); err != nil {
			return fmt.Errorf("waiting for vector index build: %w", err)
		}
	}
	defer slot.Release(1)

	// A preceding build may already include this request's embeddings.
	// Leave a changed or unreadable source to the normal sync path.
	if waited {
		if checksum, err := service.catalog.CaptureVectorIndexSourceChecksum(ctx, vectorSpace); err == nil {
			if head, err := service.catalog.ActiveVectorIndexHead(ctx, vectorSpace); err == nil && head.SourceManifestChecksum == checksum {
				return nil
			}
		}
	}
	for {
		_, err := indexer.sync(ctx, vectorSpace)
		if errors.Is(err, processingstore.ErrVectorIndexBuildInProgress) || errors.Is(err, processingstore.ErrVectorIndexBuildFenced) ||
			errors.Is(err, processingstore.ErrVectorIndexSourceStale) {
			// Another request can publish embeddings while this index builds.
			if err := jobs.Wait(ctx, 100*time.Millisecond); err != nil {
				return err
			}
			continue
		}
		// Without pgvector, semantic search is off for this vault.
		if err != nil && !errors.Is(err, corestore.ErrNotFound) && !errors.Is(err, processingstore.ErrVectorIndexBackendUnavailable) {
			return err
		}
		return nil
	}
}

// readRenditionArtifact reads and verifies the declared bytes of a retained artifact.
func (service *Service) readRenditionArtifact(ctx context.Context, artifact processingstore.RenditionArtifactRecord, message string) ([]byte, error) {
	reader, size, err := service.blobs.OpenStreamContext(ctx, artifact.BlobHash)
	if err != nil {
		return nil, err
	}
	data, readErr := io.ReadAll(io.LimitReader(reader, artifact.Size+1))
	verifyErr := reader.Verify()
	closeErr := reader.Close()
	if readErr != nil || verifyErr != nil || closeErr != nil || size != artifact.Size || int64(len(data)) != artifact.Size {
		return nil, errors.Join(errors.New(message), readErr, verifyErr, closeErr)
	}
	return data, nil
}

// renditionEvidence reads a build's normalized evidence and proves it is the
// exact canonical bytes its artifact record names. It returns those bytes too.
func (service *Service) renditionEvidence(
	ctx context.Context, build processingstore.RenditionBuildRecord,
) (document.NormalizedEvidenceV1, []byte, error) {
	var artifact processingstore.RenditionArtifactRecord
	for _, candidate := range build.Artifacts {
		if candidate.Role == "normalized_evidence" {
			artifact = candidate
			break
		}
	}
	if artifact.ID == "" || artifact.Size < 2 || artifact.Size > 64<<20 {
		return document.NormalizedEvidenceV1{}, nil, errors.New("normalized evidence artifact is unavailable or exceeds bounds")
	}
	data, err := service.readRenditionArtifact(ctx, artifact, "normalized evidence could not be read exactly")
	if err != nil {
		return document.NormalizedEvidenceV1{}, nil, err
	}
	var evidence document.NormalizedEvidenceV1
	if err := json.Unmarshal(data, &evidence, json.RejectUnknownMembers(true)); err != nil {
		return document.NormalizedEvidenceV1{}, nil, fmt.Errorf("decoding normalized evidence: %w", err)
	}
	evidence.Checksum = artifact.Checksum
	canonical, checksum, err := document.MarshalNormalizedEvidenceV1(evidence)
	if err != nil || checksum != artifact.Checksum || !bytes.Equal(canonical, data) {
		return document.NormalizedEvidenceV1{}, nil, errors.New("normalized evidence is not exact canonical authority")
	}
	return evidence, data, nil
}

func (service *Service) chunkEmbeddingGeneration(ctx context.Context, version corestore.ContentVersion,
	profile configuredProfile, binding document.EmbeddingBindingV1,
) (processingstore.EmbeddingInputGenerationRecord, error) {
	view, err := service.catalog.ActiveRendition(ctx, version.ID, profile.record.Fingerprint)
	if err != nil {
		return processingstore.EmbeddingInputGenerationRecord{}, err
	}
	evidence, data, err := service.renditionEvidence(ctx, view.Build)
	if err != nil {
		return processingstore.EmbeddingInputGenerationRecord{}, err
	}
	tokenizer := profile.tokenizers[binding.Name]
	policy, err := document.NewInputPolicy(binding, tokenizer, profile.record.EvidenceLexicalFingerprint, nil)
	if err != nil {
		return processingstore.EmbeddingInputGenerationRecord{}, err
	}
	generated, err := document.BuildEmbeddingInputs(evidence, policy, document.GenerationLimits{
		MaxInputs:             100_000,
		MaxTotalContentTokens: 10_000_000, MaxTotalRenderedTokens: 10_000_000,
		MaxTotalContentBytes: 1 << 30, MaxTotalRenderedBytes: 1 << 30,
		MaxFittingWorkTokens: 100_000_000, MaxFittingWorkBytes: 16 << 30,
	})
	if err != nil {
		return processingstore.EmbeddingInputGenerationRecord{}, err
	}
	if len(generated.Inputs) == 0 {
		return processingstore.EmbeddingInputGenerationRecord{}, nil
	}

	encoded, err := document.MarshalEmbeddingInputGeneration(generated)
	if err != nil {
		return processingstore.EmbeddingInputGenerationRecord{}, err
	}
	var receipt blob.WriteReceipt
	err = service.gate.MutateContext(ctx, func() error {
		return service.blobs.WithMutation(ctx, func() error {
			var writeErr error
			receipt, writeErr = service.blobs.WriteDetailedContext(ctx, bytes.NewReader(encoded))
			if writeErr != nil {
				return writeErr
			}
			encoding, encodingErr := receipt.EncodingName()
			if encodingErr != nil {
				return encodingErr
			}
			return service.catalog.RecordRenditionBlob(ctx, receipt.Hash, receipt.Size, corestore.BlobPhysical{
				Encoding: encoding, StoredBytes: receipt.StoredSize,
				PackEligible: receipt.PackEligible, Created: receipt.Created,
			})
		})
	})
	if err != nil {
		return processingstore.EmbeddingInputGenerationRecord{}, err
	}
	inputs := make([]processingstore.EmbeddingInputReference, len(generated.Inputs))
	for index, input := range generated.Inputs {
		inputs[index] = processingstore.EmbeddingInputReference{ID: input.Key, RenderedChecksum: input.Checksum}
	}
	return processingstore.EmbeddingInputGenerationRecord{
		ID:              sha256Text("embedding-generation-attachment/v1\x00" + generated.Checksum + "\x00" + view.Attachment.ID),
		SourceVersionID: version.ID, ProcessingProfileFingerprint: profile.record.Fingerprint,
		GenerationJSON: encoded, EvidenceJSON: data, GenerationBlobHash: receipt.Hash, GenerationEncodedSize: receipt.Size,
		GenerationChecksum: generated.Checksum, EvidenceFingerprint: generated.EvidenceChecksum,
		TokenizerFingerprint:   sha256Text(binding.Chunk.Tokenizer + "\x00" + binding.Chunk.TokenizerRevision),
		ChunkPolicyFingerprint: generated.PolicyFingerprint, FormatterFingerprint: sha256Text(binding.Chunk.Formatter),
		AttachmentID: view.Attachment.ID, Inputs: inputs, CreatedAt: view.Attachment.AttachedAt,
	}, nil
}

func sha256Text(value string) string {
	digest := sha256.Sum256([]byte(value))
	return hex.EncodeToString(digest[:])
}

func selectEmbeddingBinding(profile document.ProcessingProfileV1,
	name string,
) (document.EmbeddingBindingV1, error) {
	if name == "" {
		if len(profile.Embeddings) == 0 {
			return document.EmbeddingBindingV1{}, corestore.ErrNotFound
		}
		return profile.Embeddings[0], nil
	}
	for _, binding := range profile.Embeddings {
		if binding.Name == name {
			return binding, nil
		}
	}
	return document.EmbeddingBindingV1{}, fmt.Errorf("embedding binding %q: %w", name, corestore.ErrNotFound)
}

// selectDocumentSearchBinding returns the text-query binding for a search.
// Semantic mode reports ErrSemanticUnavailable when the profile has no
// text-query binding to default to or the named binding only accepts images;
// an unknown binding name is store.ErrNotFound in every mode.
func selectDocumentSearchBinding(profile document.ProcessingProfileV1,
	name string, mode retrieval.Mode,
) (document.EmbeddingBindingV1, error) {
	imageOnly := false
	for _, binding := range profile.Embeddings {
		if name != "" && binding.Name != name {
			continue
		}
		if binding.InputKind != document.EmbeddingInputImage {
			return binding, nil
		}
		imageOnly = true
	}
	if mode == retrieval.ModeSemantic && (name == "" || imageOnly) {
		return document.EmbeddingBindingV1{}, ErrSemanticUnavailable
	}
	return document.EmbeddingBindingV1{}, fmt.Errorf("embedding binding %q: %w", name, corestore.ErrNotFound)
}

// selectSelectedMediaSearchBinding returns the rendition_chunk binding for
// selected recording transcript search. Profiles without a rendition_chunk
// binding (or an explicit non-chunk binding such as image or original_file)
// report ErrSemanticUnavailable so selected search falls back to lexical; an
// unknown binding name remains store.ErrNotFound.
func selectSelectedMediaSearchBinding(profile document.ProcessingProfileV1,
	name string,
) (document.EmbeddingBindingV1, error) {
	matched := false
	for _, binding := range profile.Embeddings {
		if name != "" && binding.Name != name {
			continue
		}
		if binding.InputKind == document.EmbeddingInputRenditionChunk {
			return binding, nil
		}
		matched = true
	}
	if name == "" || matched {
		return document.EmbeddingBindingV1{}, ErrSemanticUnavailable
	}
	return document.EmbeddingBindingV1{}, fmt.Errorf("embedding binding %q: %w", name, corestore.ErrNotFound)
}

func (service *Service) profileFence(name string, fence SourceFence) (configuredProfile, []string, error) {
	profile, ok := service.profiles[name]
	if !ok || profile.hasFaces() {
		return configuredProfile{}, nil, ErrProfileNotConfigured
	}
	if fence.VaultUID != service.catalog.VaultID() {
		return configuredProfile{}, nil, ErrForeignVault
	}
	ids, err := normalizeFenceIDs(fence.ContentVersionIDs)
	return profile, ids, err
}

func (service *Service) resolve(ctx context.Context, selector Selector) (corestore.Node, corestore.ContentVersion, configuredProfile, error) {
	profile, ok := service.profiles[selector.Profile]
	if !ok || profile.hasFaces() {
		return corestore.Node{}, corestore.ContentVersion{}, configuredProfile{}, ErrProfileNotConfigured
	}
	if selector.NodeID <= 0 || selector.ContentVersionID == "" {
		return corestore.Node{}, corestore.ContentVersion{}, configuredProfile{}, errors.New("processing selector is incomplete")
	}
	node, err := service.catalog.NodeByID(ctx, selector.NodeID)
	if err != nil {
		return corestore.Node{}, corestore.ContentVersion{}, configuredProfile{}, err
	}
	version, err := service.catalog.ContentVersionByID(ctx, selector.ContentVersionID)
	if err != nil {
		return corestore.Node{}, corestore.ContentVersion{}, configuredProfile{}, err
	}
	if version.NodeID != node.ID || node.CurrentVersionID != version.ID || node.TrashedAt != nil {
		return corestore.Node{}, corestore.ContentVersion{}, configuredProfile{}, corestore.ErrNotFound
	}
	return node, version, profile, nil
}

type preparedRendition struct {
	identity         document.RenditionExecutionIdentityV1
	capturedPolicy   jsontext.Value
	capabilityReason media.CapabilityReason
}

// withSharedPDFPassword adds the password an active run already proved for
// this source, so admission, preflight, and the worker see the same lock state.
func (service *Service) withSharedPDFPassword(ctx context.Context, sourceSHA256 string) context.Context {
	if password, _ := ctx.Value(pdfPasswordKey{}).(string); password != "" {
		return ctx
	}
	var password string
	service.pdfPasswordsMu.Lock()
	for candidate := range service.pdfPasswords[sourceSHA256] {
		password = *candidate
		break
	}
	service.pdfPasswordsMu.Unlock()
	if password == "" {
		return ctx
	}
	return context.WithValue(ctx, pdfPasswordKey{}, password)
}

func (service *Service) prepareExecutableRendition(ctx context.Context, node corestore.Node, version corestore.ContentVersion,
	profile configuredProfile, inputBinding string, prior *preparedRendition,
) (preparedRendition, error) {
	ctx = service.withSharedPDFPassword(ctx, version.BlobHash)
	if profileRenditionInput(profile) == document.RenditionInputDerivedUpload {
		return service.prepareExecutablePhotoDescription(ctx, version, profile, inputBinding)
	}
	var prepared preparedRendition
	if prior != nil {
		prepared = *prior
	} else {
		var err error
		prepared, err = service.prepareRendition(ctx, node, version, profile)
		if err != nil {
			return preparedRendition{}, err
		}
	}
	prepared.identity.Upload.InputBinding = inputBinding
	if _, _, err := document.CanonicalRenditionExecutionIdentityV1(prepared.identity); err != nil {
		return preparedRendition{}, err
	}
	preflightWork := processingstore.RenditionJobWork{VaultID: service.catalog.VaultID(),
		Job:     processingstore.RenditionJob{SourceSHA256: version.BlobHash},
		Waiter:  processingstore.RenditionJobWaiter{ContentVersionID: version.ID},
		Profile: profile.record, ExecutionIdentity: prepared.identity}
	preflightExecution, err := service.renditions.Prepare(ctx, preflightWork, service.clock())
	if errors.Is(err, ErrPDFPasswordRequired) {
		return prepared, nil
	}
	if err != nil {
		return preparedRendition{}, fmt.Errorf("preparing rendition execution: %w", err)
	}
	if preflightExecution.Upload == nil {
		return preparedRendition{}, errors.New("rendition preflight did not provide an upload")
	}
	defer func() { _ = preflightExecution.Upload.Close() }()
	if err := validateRenditionExecution(preflightWork, preflightExecution); err != nil {
		return preparedRendition{}, fmt.Errorf("validating rendition execution: %w", err)
	}
	preflightIdentity, err := document.NewRenditionExecutionIdentityV1(
		preflightExecution.Upload.Metadata(), preflightExecution.Authorization,
		preflightExecution.EvidencePolicy, preflightExecution.RenditionPolicy)
	if err != nil {
		return preparedRendition{}, err
	}
	wantIdentity, _, _ := document.CanonicalRenditionExecutionIdentityV1(prepared.identity)
	gotIdentity, _, _ := document.CanonicalRenditionExecutionIdentityV1(preflightIdentity)
	if !bytes.Equal(wantIdentity, gotIdentity) {
		return preparedRendition{}, errors.New("planned rendition execution differs from executable runtime")
	}
	return prepared, nil
}

// prepareExecutablePhotoDescription prepares a photo description once: the
// preview is read, verified and re-encoded a single time, and that one
// execution gives both the identity and the preflight check. The worker
// prepares its own execution later under its own authority checks.
func (service *Service) prepareExecutablePhotoDescription(ctx context.Context, version corestore.ContentVersion,
	profile configuredProfile, inputBinding string,
) (preparedRendition, error) {
	if err := service.requireVisionReadiness(ctx, profile); err != nil {
		return preparedRendition{}, fmt.Errorf("preparing rendition execution: %w", err)
	}
	execution, err := preparePhotoDescription(ctx, service.catalog, service.blobs, version, profile,
		service.spoolDirectory, service.clock, true)
	if err != nil {
		return preparedRendition{}, fmt.Errorf("preparing rendition execution: %w", err)
	}
	defer func() { _ = execution.Upload.Close() }()
	execution.Provider = profile.provider
	metadata := execution.metadata
	metadata.InputBinding = inputBinding
	identity, err := document.NewRenditionExecutionIdentityV1(metadata, execution.Authorization,
		execution.EvidencePolicy, execution.RenditionPolicy)
	if err != nil {
		return preparedRendition{}, err
	}
	work := processingstore.RenditionJobWork{VaultID: service.catalog.VaultID(),
		Job:     processingstore.RenditionJob{SourceSHA256: version.BlobHash},
		Waiter:  processingstore.RenditionJobWaiter{ContentVersionID: version.ID},
		Profile: profile.record, ExecutionIdentity: identity}
	if err := validateRenditionExecution(work, execution.RenditionExecution); err != nil {
		return preparedRendition{}, fmt.Errorf("validating rendition execution: %w", err)
	}
	policy, err := capturedPolicy(profile.portable)
	return preparedRendition{identity: identity, capturedPolicy: policy}, err
}

func (service *Service) prepareRendition(ctx context.Context, node corestore.Node, version corestore.ContentVersion,
	profile configuredProfile,
) (preparedRendition, error) {
	execution, err := prepareProviderExecution(ctx, service.catalog, service.blobs, service.spoolDirectory,
		node, version, profile, service.clock, nil)
	if err != nil {
		return preparedRendition{}, err
	}
	if execution.Upload != nil {
		defer func() { _ = execution.Upload.Close() }()
	}
	identity, err := document.NewRenditionExecutionIdentityV1(execution.metadata,
		execution.Authorization, execution.EvidencePolicy, execution.RenditionPolicy)
	if err != nil {
		return preparedRendition{}, err
	}
	policy, err := capturedPolicy(profile.portable)
	return preparedRendition{identity: identity, capturedPolicy: policy, capabilityReason: execution.capabilityReason}, err
}

type providerRenditionRuntime struct {
	service              *Service
	catalog              *store.Store
	mediaMaxBytes        int64
	provider             document.RenditionProvider
	blobs                *blob.Store
	spoolDirectory       string
	clock                func() time.Time
	visionReadiness      func(ctx context.Context, fingerprint string) error
	visionProviderFailed func(fingerprint string)
}

type boundAuthorizedUpload struct {
	document.AuthorizedUpload

	metadata document.AuthorizedUploadMetadata
}

func (upload *boundAuthorizedUpload) Metadata() document.AuthorizedUploadMetadata {
	return upload.metadata
}

// CapabilityProof forwards the bound original's local inspection proof.
func (upload *boundAuthorizedUpload) CapabilityProof() document.UploadCapability {
	carrier, ok := upload.AuthorizedUpload.(interface {
		CapabilityProof() document.UploadCapability
	})
	if !ok {
		return document.UploadCapability{}
	}
	return carrier.CapabilityProof()
}

// Prepare stamps the authorization from runtime.clock once preparation ends,
// rather than at the caller's start time.
func (runtime *providerRenditionRuntime) Prepare(ctx context.Context, work processingstore.RenditionJobWork,
	_ time.Time,
) (RenditionExecution, error) {
	if runtime.service != nil {
		ctx = runtime.service.withSharedPDFPassword(ctx, work.Job.SourceSHA256)
	}
	var portable document.ProcessingProfileV1
	if err := json.Unmarshal(work.Profile.CanonicalProfile, &portable, json.RejectUnknownMembers(true)); err != nil {
		return RenditionExecution{}, err
	}
	version := runtimeVersion(work)
	if work.ExecutionIdentity.Authorization.InputKind == document.RenditionInputDerivedUpload {
		if err := runtime.visionReadiness(ctx, work.Profile.Fingerprint); err != nil {
			return RenditionExecution{}, err
		}
		var err error
		if version, err = runtime.catalog.ContentVersionByID(ctx, work.Waiter.ContentVersionID); err != nil {
			return RenditionExecution{}, err
		}
	}
	node := corestore.Node{ID: version.NodeID, Name: work.ExecutionIdentity.Upload.Filename,
		CurrentVersionID: version.ID, BlobHash: version.BlobHash, Size: version.Size, MimeType: version.MimeType}
	profile := configuredProfile{portable: portable, provider: runtime.provider, record: work.Profile,
		mediaMaxBytes: runtime.mediaMaxBytes}
	prepared, err := prepareProviderExecution(ctx, runtime.catalog, runtime.blobs, runtime.spoolDirectory, node, version,
		profile, runtime.clock, &work.ExecutionIdentity.Upload)
	if err != nil {
		return RenditionExecution{}, err
	}
	if identity := work.ExecutionIdentity.Upload; identity.InputBinding != "" || identity.Rereads != "" {
		metadata := prepared.Upload.Metadata()
		metadata.InputBinding, metadata.Rereads = identity.InputBinding, identity.Rereads
		prepared.Upload = &boundAuthorizedUpload{AuthorizedUpload: prepared.Upload, metadata: metadata}
	}
	execution := RenditionExecution{Provider: runtime.provider, Upload: prepared.Upload,
		Authorization: prepared.Authorization, EvidencePolicy: prepared.EvidencePolicy,
		RenditionPolicy: prepared.RenditionPolicy}
	if work.ExecutionIdentity.Upload.InputKind == document.RenditionInputDerivedUpload {
		execution.providerFailed = func() { runtime.visionProviderFailed(work.Profile.Fingerprint) }
	}
	return execution, nil
}

func (runtime *providerRenditionRuntime) ResumeProvider(_ context.Context, _ processingstore.RenditionJobWork,
	_ document.RenditionExecutionSnapshotV1,
) (document.RenditionProvider, error) {
	if _, ok := runtime.provider.(document.ResumableRenditionProvider); !ok {
		return nil, ErrRenditionRuntimeUnavailable
	}
	return runtime.provider, nil
}

type providerExecution struct {
	RenditionExecution

	metadata         document.AuthorizedUploadMetadata
	capabilityReason media.CapabilityReason
}

func prepareProviderExecution(ctx context.Context, catalog *store.Store, blobs *blob.Store, spool string,
	node corestore.Node, version corestore.ContentVersion, profile configuredProfile, clock func() time.Time,
	queued *document.AuthorizedUploadMetadata,
) (providerExecution, error) {
	withUpload := queued != nil
	if profile.portable.Rendition == nil {
		return providerExecution{}, errors.New("processing profile has no rendition binding")
	}
	if profileRenditionInput(profile) == document.RenditionInputDerivedUpload {
		return preparePhotoDescription(ctx, catalog, blobs, version, profile, spool, clock, withUpload)
	}
	capability, err := inspectRenditionSource(ctx, blobs, node, version, profile, false)
	if err != nil {
		return providerExecution{}, err
	}
	// A background worker has no request context. Only the approved policy
	// for this exact execution can reproduce the checksum sealed at admission.
	if queued != nil && capability.Reason == media.CapabilityReasonOfficeExternalReference {
		approved := context.WithValue(ctx, officeExternalReferencesKey{}, version.ID)
		capability, err = inspectRenditionSource(approved, blobs, node, version, profile, false)
		if err != nil {
			return providerExecution{}, err
		}
		if capability.Checksum != queued.CapabilityRecordChecksum {
			return providerExecution{}, fmt.Errorf("%w: %s", ErrSourceIneligible, media.CapabilityReasonOfficeExternalReference)
		}
	}
	if capability.Reason == media.CapabilityReasonPDFPasswordRequired {
		if password, _ := ctx.Value(pdfPasswordKey{}).(string); password != "" {
			return providerExecution{}, ErrPDFPasswordIncorrect
		}
		if withUpload {
			return providerExecution{}, ErrPDFPasswordRequired
		}
	}
	if !capability.Eligible && capability.Reason != media.CapabilityReasonPDFPasswordRequired {
		if failure := officeCharacterFailure(capability, profile); failure != nil {
			return providerExecution{}, fmt.Errorf("%w: %w", ErrSourceIneligible, failure)
		}
		if password, _ := ctx.Value(pdfPasswordKey{}).(string); password != "" {
			return providerExecution{}, &PDFSourceIneligibleError{Reason: capability.Reason}
		}
		return providerExecution{}, fmt.Errorf("%w: %s", ErrSourceIneligible, capability.Reason)
	}
	filename := capability.Policy.Filename
	metadata := document.AuthorizedUploadMetadata{Filename: filename,
		MediaFamily: capability.MediaFamily, MediaType: capability.MediaType,
		ByteLength: version.Size, SHA256: version.BlobHash,
		CapabilityRecordChecksum: capability.Checksum,
		InputKind:                document.RenditionInputOriginalFile}
	maximum := int(min(profile.portable.Rendition.MaxResponseBytes, int64(math.MaxInt)))
	markdownMaximum, artifactMaximum := 0, 0
	var artifactRoles []document.EvidenceArtifactRole
	for _, role := range profile.portable.Rendition.RequestedArtifacts {
		if role == document.EvidenceArtifactMarkdown {
			markdownMaximum = min(maximum, document.MaxRenditionMarkdownBytes)
		} else {
			artifactRoles = append(artifactRoles, role)
			artifactMaximum = min(maximum, document.MaxRenditionArtifactBytes)
		}
	}
	result, err := newProviderExecution(profile, version, metadata, document.RenditionAuthorization{
		DiscloseFilename:         profile.portable.Rendition.DiscloseFilename,
		AllowedArtifactRoles:     artifactRoles,
		MaxProviderMarkdownBytes: markdownMaximum, MaxArtifactBytes: artifactMaximum,
		MaxArtifacts:        len(artifactRoles),
		MaxTotalResultBytes: maximum})
	if err != nil {
		return providerExecution{}, err
	}
	result.capabilityReason = capability.Reason
	if withUpload {
		source, size, err := blobs.OpenStreamContext(ctx, version.BlobHash)
		if err != nil {
			return providerExecution{}, err
		}
		if size != version.Size {
			return providerExecution{}, errors.Join(errors.New("upload source size changed"), source.Close())
		}
		result.Upload, err = upload.Authorize(ctx, upload.Source{Reader: source, Directory: spool},
			capability, upload.UploadMetadata{Filename: filename})
		if err != nil {
			return providerExecution{}, err
		}
		result.metadata = result.Upload.Metadata()
	}
	result.openAuthorization(clock)
	return result, nil
}

// openAuthorization starts the interval after inspection and spooling. A 4 GiB
// source on slow storage can take longer than the interval to prepare, and an
// interval that expired during preparation would fail every retry the same way.
func (execution *providerExecution) openAuthorization(clock func() time.Time) {
	authorizedAt := clock().UTC()
	execution.Authorization.AuthorizedAt = authorizedAt.Format(timestampForm)
	lifetime := 10 * time.Minute
	if execution.Authorization.ProviderID == document.PDFPagesProviderID {
		lifetime = vision.PDFPageLimit * vision.MaxRequestTimeout
	}
	execution.Authorization.ExpiresAt = authorizedAt.Add(lifetime).Format(timestampForm)
}

// newProviderExecution holds what every input kind's execution shares: the
// profile's policies and the authorization identity of the version and its
// upload. limits carries the artifact bounds and anything else particular to
// the input; the caller opens the authorization interval once its upload is ready.
func newProviderExecution(profile configuredProfile, version corestore.ContentVersion,
	metadata document.AuthorizedUploadMetadata, limits document.RenditionAuthorization,
) (providerExecution, error) {
	evidence, rendition, err := document.RenditionExecutionPoliciesForProfileV1(profile.portable)
	if err != nil {
		return providerExecution{}, err
	}
	emptyDigest := sha256.Sum256(nil)
	metadata.ProviderMetadataChecksum = hex.EncodeToString(emptyDigest[:])
	descriptor := profile.provider.Descriptor()
	limits.ProviderID, limits.DescriptorFingerprint, limits.PolicyFingerprint = descriptor.ID, descriptor.Fingerprint, descriptor.PolicyFingerprint
	limits.RenditionRequestFingerprint = profile.record.RenditionRequestFingerprint
	limits.SourceSHA256, limits.SourceBytes = version.BlobHash, version.Size
	limits.CapabilityRecordChecksum, limits.ProviderMetadataChecksum = metadata.CapabilityRecordChecksum, metadata.ProviderMetadataChecksum
	limits.MediaFamily, limits.MediaType, limits.InputKind = metadata.MediaFamily, metadata.MediaType, metadata.InputKind
	return providerExecution{Provider: profile.provider, Authorization: limits,
		EvidencePolicy: evidence, RenditionPolicy: rendition, metadata: metadata}, nil
}

func runtimeVersion(work processingstore.RenditionJobWork) corestore.ContentVersion {
	return corestore.ContentVersion{ID: work.Waiter.ContentVersionID, NodeID: 1,
		BlobHash: work.Job.SourceSHA256, Size: work.ExecutionIdentity.Upload.ByteLength,
		MimeType: work.ExecutionIdentity.Upload.MediaType}
}

func inspectRenditionStream(ctx context.Context, reader io.ReadCloser, policy media.InspectionPolicy) (media.CapabilityRecord, error) {
	var source io.Reader = reader
	if policy.DeclaredMediaType == "multipart/related" {
		// Binary Word files share the .doc extension. Reject them without reading the body.
		buffered := bufio.NewReaderSize(reader, media.MHTMLHeaderBytes)
		head, err := buffered.Peek(media.MHTMLHeaderBytes)
		if err != nil && !errors.Is(err, io.EOF) {
			return media.CapabilityRecord{}, errors.Join(err, reader.Close())
		}
		if !media.IsMHTML(head) {
			_ = reader.Close() // Closing before EOF reports incomplete verification.
			return media.CapabilityRecord{Reason: media.CapabilityReasonUnsupported}, nil
		}
		source = buffered
	}
	capability, err := media.InspectCapability(ctx, source, policy)
	return capability, errors.Join(err, reader.Close())
}

// inspectRenditionSource runs the same local inspection that gates a provider
// upload, so a plan can report a refusal before consent is requested.
// InspectCapability treats an empty or oversized source as an invalid policy,
// so the stored size classifies those sources before inspection.
func inspectRenditionSource(ctx context.Context, blobs *blob.Store, node corestore.Node,
	version corestore.ContentVersion, profile configuredProfile, allowUnreadablePasswords bool,
) (media.CapabilityRecord, error) {
	policy := renditionInspectionPolicy(node, version, profile)
	if approved, ok := ctx.Value(officeExternalReferencesKey{}).(string); ok && approved == version.ID {
		policy.AllowOfficeExternalReferences = true
	}
	switch {
	case version.Size == 0:
		return media.CapabilityRecord{Reason: media.CapabilityReasonEmptySource}, nil
	case version.Size > admittedSourceBytes(policy, profile):
		return media.CapabilityRecord{Reason: media.CapabilityReasonSourceBytes}, nil
	case policy.DeclaredMediaType == "multipart/related" && node.Name != "" && !media.IsMHTMLFilename(node.Name):
		// Check the original name at admission. The worker receives an empty
		// name when disclosure is off and reinspects the sealed media type.
		return media.CapabilityRecord{Reason: media.CapabilityReasonMalformed}, nil
	}
	reader, size, err := blobs.OpenStreamContext(ctx, version.BlobHash)
	if err != nil {
		return media.CapabilityRecord{}, err
	}
	if size != version.Size {
		return media.CapabilityRecord{}, errors.Join(errors.New("inspection source size changed"), reader.Close())
	}
	capability, inspectErr := inspectRenditionStream(ctx, reader, policy)
	if inspectErr != nil {
		return media.CapabilityRecord{}, inspectErr
	}
	if capability.MediaFamily == "pdf" && capability.Reason == media.CapabilityReasonEncryptedContainer {
		provider, ok := profile.provider.(interface {
			PDFPasswords() ([]string, bool, error)
		})
		if !ok {
			return capability, nil
		}
		if supported, ok := profile.provider.(interface{ SupportsPDFPasswords() bool }); ok && !supported.SupportsPDFPasswords() {
			return capability, nil
		}
		if password, _ := ctx.Value(pdfPasswordKey{}).(string); password != "" {
			reader, _, err := blobs.OpenStreamContext(ctx, version.BlobHash)
			if err != nil {
				return media.CapabilityRecord{}, err
			}
			policy.UnlockPDF, policy.PDFPasswords = true, []string{password}
			capability, inspectErr = media.InspectCapability(ctx, reader, policy)
			closeErr := reader.Close()
			if inspectErr != nil || closeErr != nil {
				return media.CapabilityRecord{}, errors.Join(inspectErr, closeErr)
			}
			goto inspected
		}
		passwords, supported, passwordErr := provider.PDFPasswords()
		if !supported {
			return capability, nil
		}
		reader, _, err := blobs.OpenStreamContext(ctx, version.BlobHash)
		if err != nil {
			return media.CapabilityRecord{}, err
		}
		policy.UnlockPDF, policy.PDFPasswords = true, passwords
		capability, inspectErr = media.InspectCapability(ctx, reader, policy)
		closeErr := reader.Close()
		if inspectErr != nil || closeErr != nil {
			return media.CapabilityRecord{}, errors.Join(inspectErr, closeErr)
		}
		// An owner-only PDF opens without the file, so only a PDF that
		// still needs a password makes an unreadable file a refusal.
		if passwordErr != nil && !allowUnreadablePasswords && capability.Reason == media.CapabilityReasonPDFPasswordRequired {
			return media.CapabilityRecord{}, fmt.Errorf("%w: %w: %w", ErrRenditionOperatorRequired, ErrPDFPasswordsUnreadable, passwordErr)
		}
	}
inspected:
	// Keep the inspection policy and its sealed bytes unchanged for admitted work.
	if capability.Eligible && profile.portable.Rendition.AdapterContract == document.WorkerASRAdapter &&
		capability.MediaFamily == "audio" && capability.Measurements.DurationMS > time.Hour.Milliseconds() {
		capability.Eligible, capability.Reason = false, "worker_audio_duration_exceeded"
	}
	if (capability.Eligible || capability.Reason == media.CapabilityReasonOfficeExternalReference ||
		capability.Reason == media.CapabilityReasonSemanticUnits || capability.Reason == media.CapabilityReasonNoReadableText) &&
		!profile.provider.Descriptor().Supports(document.RenditionFormatCapability{
			MediaFamily: capability.MediaFamily, MediaType: capability.MediaType, InputKind: policy.InputKind,
		}) {
		capability.Eligible, capability.Reason = false, media.CapabilityReasonUnsupported
	}
	return capability, nil
}

// The inspector groups character, line, and other limits under one reason.
func officeCharacterFailure(capability media.CapabilityRecord, profile configuredProfile) *processingstore.RenditionJobFailedError {
	if capability.Reason != media.CapabilityReasonSemanticUnits || capability.MediaFamily != "word" {
		return nil
	}
	limit := profile.portable.EvidenceLexical.MaxDocumentChars
	if capability.Measurements.Characters <= int64(limit) {
		return nil
	}
	return &processingstore.RenditionJobFailedError{Code: processingstore.RenditionFailureDocumentCharsExceeded,
		Characters: int(capability.Measurements.Characters), CharacterLimit: limit}
}

func renditionInspectionPolicy(
	node corestore.Node, version corestore.ContentVersion, profile configuredProfile,
) media.InspectionPolicy {
	// Select the archive inspector before withholding the source name. It must
	// prove the MIME tree from bytes, and seal the type and name the worker
	// will use. Plaintext profiles keep inspecting the original stored type.
	if media.IsMHTMLFilename(node.Name) && profile.provider.Descriptor().Supports(document.RenditionFormatCapability{
		MediaFamily: "text", MediaType: "multipart/related", InputKind: document.RenditionInputOriginalFile,
	}) {
		version.MimeType = "multipart/related"
	}
	filename := syntheticFilename(node.Name, version.MimeType, profile.portable.Rendition.DiscloseFilename)
	return inspectionPolicy(filename, version, profile)
}

// admittedSourceBytes is the largest source a plan or runtime admits. The
// configured media ceiling applies here rather than in the inspection policy.
// The policy is sealed into queued execution identities, so a configuration
// change must not alter it for a source that both ceilings admit.
func admittedSourceBytes(policy media.InspectionPolicy, profile configuredProfile) int64 {
	if media.InspectionSourceByteCeiling(policy.Filename, policy.DeclaredMediaType) == media.MaxMediaSourceBytes &&
		profile.mediaMaxBytes > 0 {
		return min(policy.MaxSourceBytes, profile.mediaMaxBytes)
	}
	return policy.MaxSourceBytes
}

func inspectionPolicy(filename string, version corestore.ContentVersion, profile configuredProfile) media.InspectionPolicy {
	// A source within the document bound inspects under it. Only a larger
	// streaming source selects the 4 GiB ceiling, so admitting larger sources
	// never changes the inspection record sealed for an admissible one.
	ceiling := media.MaxInspectionSourceBytes
	if version.Size > ceiling {
		ceiling = media.InspectionSourceByteCeiling(filename, version.MimeType)
	}
	maximum := min(profile.portable.Rendition.MaxDocumentBytes, ceiling)
	maxUnits := int64(profile.portable.Rendition.MaxUnits)
	declaredMediaType := version.MimeType
	if baseType, _, err := mime.ParseMediaType(declaredMediaType); err == nil {
		// Runtime inspects the upload's canonical type, which must yield the same policy fingerprint.
		declaredMediaType = canonicalMediaType(baseType)
	}
	maxDepth := int64(1)
	maxCharacters := int64(1_000_000_000)
	if declaredMediaType == "multipart/related" {
		maxDepth = media.MHTMLMaxDepth
	}
	if ext := filepath.Ext(filename); strings.EqualFold(ext, ".docx") || strings.EqualFold(ext, ".odt") {
		maxCharacters = int64(profile.portable.EvidenceLexical.MaxDocumentChars)
	}
	contract := profile.portable.Rendition.AdapterContract
	quickTimeAudioTrack := contract == docling.ASRQuickTimeAdapterContract
	return media.InspectionPolicy{Filename: filename, DeclaredMediaType: declaredMediaType,
		VideoAudioTrack:     contract == docling.ASRVideoAdapterContract || quickTimeAudioTrack,
		QuickTimeAudioTrack: quickTimeAudioTrack,
		PDFTextOnly:         profile.portable.Rendition.AdapterContract == pdftext.AdapterContract,
		ExpectedBytes:       version.Size, ExpectedSHA256: version.BlobHash,
		DescriptorFingerprint: profile.provider.Descriptor().Fingerprint,
		ProfileFingerprint:    profile.record.Fingerprint,
		DisclosureFingerprint: profile.portable.Rendition.DisclosureFingerprint,
		InputKind:             document.RenditionInputOriginalFile, MaxSourceBytes: maximum,
		MaxExpandedBytes: maximum, MaxEntryBytes: maximum, MaxEntries: 100_000,
		MaxNestingDepth: maxDepth, MaxTextLines: 10_000_000, MaxCharacters: maxCharacters,
		MaxRecords: 10_000_000, MaxPages: maxUnits, MaxSlides: maxUnits,
		MaxSheets: maxUnits, MaxCells: 100_000_000, MaxSpineItems: 1_000_000,
		MaxResources: 1_000_000, MaxPixels: 1_000_000_000, MaxFrames: 1_000_000,
		MaxDurationMS: 24 * 60 * 60 * 1000}
}

func capturedPolicy(profile document.ProcessingProfileV1) (jsontext.Value, error) {
	type role struct {
		MaxCount int    `json:"max_count"`
		MinCount int    `json:"min_count"`
		Role     string `json:"role"`
	}
	roles := []role{{MaxCount: 1, MinCount: 1, Role: "normalized_evidence"}}
	if profile.RetentionDisclosure.RetainSanitizedMarkdown {
		roles = append(roles, role{MaxCount: 1, MinCount: 1, Role: "sanitized_markdown"})
	}
	if profile.RetentionDisclosure.RetainProviderMarkdown {
		roles = append(roles, role{MaxCount: 1, Role: string(document.EvidenceArtifactMarkdown)})
	}
	if profile.RetentionDisclosure.RetainTypedArtifacts {
		for _, artifact := range profile.Rendition.RequestedArtifacts {
			if artifact != document.EvidenceArtifactMarkdown {
				roles = append(roles, role{MaxCount: 1, Role: string(artifact)})
			}
		}
	}
	sort.Slice(roles, func(i, j int) bool { return roles[i].Role < roles[j].Role })
	encoded, err := json.Marshal(struct {
		Roles   []role `json:"roles"`
		Version int    `json:"version"`
	}{Roles: roles, Version: 1}, json.Deterministic(true))
	return jsontext.Value(encoded), err
}

func retainedRenditionClasses(profile document.ProcessingProfileV1) []string {
	classes := []string{"normalized_evidence"}
	if profile.RetentionDisclosure.RetainSanitizedMarkdown {
		classes = append(classes, "sanitized_markdown")
	}
	if profile.RetentionDisclosure.RetainProviderMarkdown {
		classes = append(classes, string(document.EvidenceArtifactMarkdown))
	}
	if profile.RetentionDisclosure.RetainTypedArtifacts {
		for _, role := range profile.Rendition.RequestedArtifacts {
			if role != document.EvidenceArtifactMarkdown {
				classes = append(classes, string(role))
			}
		}
	}
	return sortedUnique(classes)
}

func normalizeFenceIDs(ids []string) ([]string, error) {
	if len(ids) < 1 || len(ids) > MaxSourceFenceIDs {
		return nil, fmt.Errorf("source fence must contain between 1 and %d content versions", MaxSourceFenceIDs)
	}
	result := slices.Clone(ids)
	sort.Strings(result)
	for index, id := range result {
		parsed, err := uuid.Parse(id)
		if err != nil || (parsed[6]>>4 != 4 || parsed[8]>>6 != 2) || parsed.String() != id {
			return nil, errors.New("source fence contains an invalid content version ID")
		}
		if index > 0 && result[index-1] == id {
			return nil, errors.New("source fence contains a duplicate content version ID")
		}
	}
	return result, nil
}

// SourceFenceFingerprint returns the versioned identity of exact source authority.
func SourceFenceFingerprint(fence SourceFence) (string, error) {
	encoded, err := sourceFenceCanonicalBytes(fence)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(encoded)
	return "sha256:" + hex.EncodeToString(digest[:]), nil
}

func sourceFenceCanonicalBytes(fence SourceFence) ([]byte, error) {
	vaultID, err := uuid.Parse(fence.VaultUID)
	if err != nil || (vaultID[6]>>4 != 4 || vaultID[8]>>6 != 2) || vaultID.String() != fence.VaultUID {
		return nil, errors.New("source fence contains an invalid vault identity")
	}
	ids := slices.Clone(fence.ContentVersionIDs)
	sort.Strings(ids)
	for index, id := range ids {
		parsed, parseErr := uuid.Parse(id)
		if parseErr != nil || (parsed[6]>>4 != 4 || parsed[8]>>6 != 2) || parsed.String() != id {
			return nil, errors.New("source fence contains an invalid content version ID")
		}
		if index > 0 && ids[index-1] == id {
			return nil, errors.New("source fence contains a duplicate content version ID")
		}
	}
	encoded := []byte("docbank-document-source-fence/v1")
	if err := appendSourceFenceUint32(&encoded, uint64(len(fence.VaultUID))); err != nil {
		return nil, fmt.Errorf("encoding source fence vault identity: %w", err)
	}
	encoded = append(encoded, fence.VaultUID...)
	if err := appendSourceFenceUint32(&encoded, uint64(len(ids))); err != nil {
		return nil, fmt.Errorf("encoding source fence identity count: %w", err)
	}
	for _, id := range ids {
		if err := appendSourceFenceUint32(&encoded, uint64(len(id))); err != nil {
			return nil, fmt.Errorf("encoding source fence content identity: %w", err)
		}
		encoded = append(encoded, id...)
	}
	return encoded, nil
}

func appendSourceFenceUint32(encoded *[]byte, value uint64) error {
	if value > math.MaxUint32 {
		return errors.New("source fence canonical value exceeds uint32")
	}
	*encoded = binary.BigEndian.AppendUint32(*encoded, uint32(value))
	return nil
}

func planFingerprint(plan Plan) (string, error) {
	plan.Fingerprint = ""
	plan.ConsentRequired = true // Grant availability is not part of the disclosure contract.
	plan.ConsentState = ""
	encoded, err := json.Marshal(plan, json.Deterministic(true))
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(encoded)
	return hex.EncodeToString(digest[:]), nil
}

// Callers already matched descriptor fingerprints. That fully identifies
// the in-process MHTML reader; other providers may vary by endpoint or credential.
func sameProvider(existing, candidate any) bool {
	_, existingPage := existing.(*mhtml.Provider)
	_, candidatePage := candidate.(*mhtml.Provider)
	return existingPage && candidatePage ||
		reflect.ValueOf(existing).Comparable() && reflect.ValueOf(candidate).Comparable() && existing == candidate
}

func renditionRuntimeDisclosure(supplied RuntimeDisclosure, binding document.RenditionBindingV1,
	descriptor document.RenditionDescriptor, retention document.RetentionDisclosurePolicyV1,
) (RuntimeDisclosure, error) {
	metadata := []string{"byte_length", "content_hash", "detected_media_type", "synthetic_filename"}
	if binding.DiscloseFilename {
		metadata[len(metadata)-1] = "sanitized_filename"
	}
	roles := retainedRenditionClasses(document.ProcessingProfileV1{Rendition: &binding, RetentionDisclosure: retention})
	value := supplied
	if value.ImmediateProcessor == "" {
		value.ImmediateProcessor = descriptor.ID
	}
	if value.UltimateProcessor == "" {
		value.UltimateProcessor = descriptor.ID
	}
	if value.Deployment == "" {
		value.Deployment = binding.DeploymentFingerprint
	}
	if binding.AdapterContract == document.VisionAdapterContract {
		// A description sends a derived preview and retains no artifact.
		metadata, roles = []string{"derived_jpeg", "byte_length", "content_hash", "detected_media_type"}, nil
	}
	value.MetadataClasses = metadata
	value.RetainedArtifactRoles = roles
	value.VectorSpace = ""
	return canonicalRuntimeDisclosure(value, string(descriptor.TrustBoundary))
}

func embeddingRuntimeDisclosure(supplied RuntimeDisclosure, binding document.EmbeddingBindingV1,
	descriptor document.EmbeddingDescriptor, vectorSpace string,
) (RuntimeDisclosure, error) {
	value := supplied
	if value.ImmediateProcessor == "" {
		value.ImmediateProcessor = descriptor.ID
	}
	if value.UltimateProcessor == "" {
		value.UltimateProcessor = descriptor.ID
	}
	if value.Deployment == "" {
		value.Deployment = descriptor.PolicyFingerprint
	}
	value.Model = descriptor.Model
	value.ModelRevision = descriptor.ModelRevision
	value.VectorSpace = vectorSpace
	value.RetainedArtifactRoles = []string{"embedding_input_generation", "embedding_vector_set"}
	switch binding.InputKind {
	case document.EmbeddingInputOriginalFile:
		value.MetadataClasses = []string{"byte_length", "content_hash", "detected_media_type", "synthetic_filename"}
	case document.EmbeddingInputImage, document.EmbeddingInputFace:
		value.MetadataClasses = []string{"byte_length", "content_hash", "detected_media_type"}
	default:
		value.MetadataClasses = []string{"chunk_key", "content_derived_heading_path"}
	}
	return canonicalRuntimeDisclosure(value, string(descriptor.TrustBoundary))
}

func canonicalRuntimeDisclosure(value RuntimeDisclosure, trustBoundary string) (RuntimeDisclosure, error) {
	for name, field := range map[string]string{
		"immediate processor": value.ImmediateProcessor,
		"ultimate processor":  value.UltimateProcessor,
		"deployment":          value.Deployment,
		"model":               value.Model,
		"model revision":      value.ModelRevision,
		"vector space":        value.VectorSpace,
	} {
		if field != "" && (!utf8.ValidString(field) || len(field) > 1024 || strings.TrimSpace(field) != field) {
			return RuntimeDisclosure{}, fmt.Errorf("%s identity is invalid", name)
		}
	}
	if value.ImmediateProcessor == "" || value.UltimateProcessor == "" || value.Deployment == "" {
		return RuntimeDisclosure{}, errors.New("processor and deployment identities are required")
	}
	endpoint, err := canonicalDisclosureEndpoint(value.Endpoint, trustBoundary)
	if err != nil {
		return RuntimeDisclosure{}, err
	}
	value.Endpoint = endpoint
	value.MetadataClasses, err = canonicalDisclosureClasses(value.MetadataClasses)
	if err != nil {
		return RuntimeDisclosure{}, fmt.Errorf("metadata classes: %w", err)
	}
	value.RetainedArtifactRoles, err = canonicalDisclosureClasses(value.RetainedArtifactRoles)
	if err != nil {
		return RuntimeDisclosure{}, fmt.Errorf("retained artifact roles: %w", err)
	}
	return value, nil
}

func canonicalDisclosureEndpoint(raw, trustBoundary string) (string, error) {
	if raw == "managed://kit-embed/auto" || raw == "managed://kit-embed/local" {
		return raw, nil
	}
	local := trustBoundary == string(document.RenditionTrustLocalProcess) ||
		trustBoundary == string(document.EmbeddingTrustLocalProcess)
	if local {
		if raw == "" || raw == "in-process" {
			return "in-process", nil
		}
		return "", errors.New("local-process disclosure cannot name a network endpoint")
	}
	if raw == "" {
		return "", errors.New("network provider disclosure requires an endpoint")
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Opaque != "" || parsed.Host == "" ||
		(parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.User != nil ||
		parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", errors.New("runtime endpoint is invalid or contains undisclosable components")
	}
	parsed.Scheme = strings.ToLower(parsed.Scheme)
	parsed.Host = strings.ToLower(parsed.Host)
	return strings.TrimSuffix(parsed.String(), "/"), nil
}

func canonicalDisclosureClasses(values []string) ([]string, error) {
	result := slices.Clone(values)
	for _, value := range result {
		if value == "" || len(value) > 128 || !utf8.ValidString(value) || strings.TrimSpace(value) != value {
			return nil, errors.New("contains an invalid value")
		}
	}
	sort.Strings(result)
	return slices.Compact(result), nil
}

func validateProfileName(name string) error {
	if name == "" || len(name) > 128 || strings.TrimSpace(name) != name {
		return errors.New("processing profile name is invalid")
	}
	return nil
}

func sortedUnique(values []string) []string {
	sort.Strings(values)
	return slices.Compact(values)
}

func syntheticFilename(original, mediaType string, disclose bool) string {
	if disclose && filepath.Base(original) == original && original != "." && original != "" {
		return original
	}
	return "document" + cmp.Or(media.ExtensionForMediaType(mediaType), ".bin")
}

func sourceFormat(filename, family, mediaType string) string {
	if filename == "" {
		filename = syntheticFilename("", mediaType, false)
	}
	if extension := strings.TrimPrefix(strings.ToLower(filepath.Ext(filename)), "."); extension != "" {
		return extension
	}
	base, _, _ := mime.ParseMediaType(mediaType)
	if _, subtype, found := strings.Cut(base, "/"); found && subtype != "" {
		return subtype
	}
	return family
}

func classifyEmbeddingProviderError(err error) (EmbeddingProviderFailure, time.Duration) {
	if err == nil {
		return EmbeddingProviderPermanent, 0
	}
	return EmbeddingProviderTransient, 0
}

type processingRunActivityKey struct{}

// reportProcessingRunBusy leaves background activity to the enclosing worker.
func reportProcessingRunBusy(ctx context.Context, busy bool) {
	if ctx.Value(processingRunActivityKey{}) == true {
		jobs.ReportBusy(ctx, busy)
	}
}

// continueRun keeps request values, including activity reporting, after durable
// admission. Only the service lifecycle cancels the remaining work.
func (service *Service) continueRun(ctx context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stop := context.AfterFunc(service.lifecycle, cancel)
	return ctx, func() {
		stop()
		cancel()
	}
}

// beginRun registers request work atomically with shutdown.
func (service *Service) beginRun(ctx context.Context) (context.Context, func(), error) {
	service.runsMu.Lock()
	defer service.runsMu.Unlock()
	if err := service.lifecycle.Err(); err != nil {
		return nil, nil, err
	}
	service.runs++
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(service.lifecycle, cancel)
	return ctx, func() {
		stop()
		cancel()
		service.runsMu.Lock()
		defer service.runsMu.Unlock()
		service.runs--
		if service.stopping && service.runs == 0 {
			service.releaseEmbeddingEndpoints()
			close(service.drained)
		}
	}, nil
}
