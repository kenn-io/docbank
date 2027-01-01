// Package modelruntimetest provides synthetic processing profiles and providers for tests.
package modelruntimetest

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/docling"
	"go.kenn.io/docbank/document/epub"
	"go.kenn.io/docbank/document/mhtml"
	"go.kenn.io/docbank/document/mistral"
	"go.kenn.io/docbank/document/mistral/mistraltest"
	"go.kenn.io/docbank/document/openaicompat"
	"go.kenn.io/docbank/document/pdftext"
	"go.kenn.io/docbank/document/plaintext"
	"go.kenn.io/docbank/document/vision"
	"go.kenn.io/docbank/document/voyage"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/modelruntime"
)

func PlaintextFingerprint() (string, error) {
	provider, err := plaintext.New(plaintext.Profile{MaxDocumentBytes: plaintext.MaxDocumentBytes})
	if err != nil {
		return "", err
	}
	return provider.Descriptor().Fingerprint, nil
}

func WriteDaemonASRConfig(root string, cfg config.Config) error {
	var encoded bytes.Buffer
	renditionProfiles := make(map[string]any, len(cfg.RenditionProfiles))
	for name, profile := range cfg.RenditionProfiles {
		value := map[string]any{
			"model":            profile.Model,
			"adapter_contract": profile.AdapterContract, "authorization_fingerprint": profile.AuthorizationFingerprint,
			"credential_binding": profile.CredentialBinding, "deployment_fingerprint": profile.DeploymentFingerprint,
			"descriptor_id": profile.DescriptorID, "descriptor_fingerprint": profile.DescriptorFingerprint,
			"disclose_filename": profile.DiscloseFilename, "disclosure_fingerprint": profile.DisclosureFingerprint,
			"max_document_bytes": profile.MaxDocumentBytes, "max_response_bytes": profile.MaxResponseBytes,
			"max_units": profile.MaxUnits, "max_transcript_chars": profile.MaxTranscriptChars,
			"requested_artifacts": profile.RequestedArtifacts,
			"trust_boundary":      profile.TrustBoundary, "upload_options_fingerprint": profile.UploadOptionsFingerprint,
		}
		if runtime := profile.Runtime; runtime != nil {
			value["runtime"] = map[string]any{
				"endpoint": runtime.Endpoint, "request_timeout": runtime.RequestTimeout.Std().String(),
				"capability_manifest": runtime.CapabilityManifest,
				"total_timeout":       runtime.TotalTimeout.Std().String(), "poll_interval": runtime.PollInterval.Std().String(),
				"max_poll_attempts": runtime.MaxPollAttempts, "allowed_cidrs": runtime.AllowedCIDRs,
				"spki_sha256": runtime.SPKISHA256, "proxy_mode": runtime.ProxyMode,
				"connect_timeout": runtime.ConnectTimeout.Std().String(), "keep_alive": runtime.KeepAlive.Std().String(),
				"tls_handshake_timeout": runtime.TLSHandshakeTimeout.Std().String(),
			}
		}
		renditionProfiles[name] = value
	}
	watches := make([]map[string]any, 0, len(cfg.Watches))
	for _, watch := range cfg.Watches {
		watches = append(watches, map[string]any{"name": watch.Name, "source": watch.Source, "destination": watch.Destination, "profile": watch.Profile, "profiles": watch.Profiles, "capture_on_change": watch.CaptureOnChange, "scan_interval": watch.ScanInterval.Std().String()})
	}
	if err := toml.NewEncoder(&encoded).Encode(map[string]any{
		"server":              map[string]string{"api_key": cfg.Server.APIKey},
		"credential_bindings": cfg.CredentialBindings,
		"rendition_profiles":  renditionProfiles,
		"retrieval_profiles":  cfg.RetrievalProfiles,
		"processing_profiles": cfg.ProcessingProfiles,
		"watch":               watches,
	}); err != nil {
		return fmt.Errorf("encoding daemon configuration: %w", err)
	}
	return os.WriteFile(filepath.Join(root, "config.toml"), encoded.Bytes(), 0o600)
}

func EnableDaemonASRM4A(t *testing.T, cfg *config.Config) {
	t.Helper()
	profile := cfg.RenditionProfiles["asr"]
	profile.AdapterContract = config.DoclingASRM4AAdapterContract
	resolved, err := modelruntime.ConfiguredDoclingASRProfile(profile)
	require.NoError(t, err)
	profile.DescriptorFingerprint = resolved.Descriptor.Fingerprint
	profile.DisclosureFingerprint = docling.ASRM4ADisclosureFingerprint(resolved.Descriptor, profile.Runtime.Endpoint, profile.DeploymentFingerprint)
	cfg.RenditionProfiles["asr"] = profile
}

func EnableDaemonASRVideo(t *testing.T, cfg *config.Config) {
	t.Helper()
	profile := cfg.RenditionProfiles["asr"]
	profile.AdapterContract = config.DoclingASRVideoAdapterContract
	resolved, err := modelruntime.ConfiguredDoclingASRProfile(profile)
	require.NoError(t, err)
	profile.DescriptorFingerprint = resolved.Descriptor.Fingerprint
	profile.DisclosureFingerprint = docling.ASRVideoDisclosureFingerprint(resolved.Descriptor, profile.Runtime.Endpoint, profile.DeploymentFingerprint)
	cfg.RenditionProfiles["asr"] = profile
}

func DoclingDocumentProcessingConfig(t *testing.T, endpoint string) (config.Config, document.RenditionDescriptor) {
	t.Helper()
	cfg, _ := DoclingASRProcessingConfig(t, endpoint)
	descriptor, err := docling.DocumentDescriptor(document.RenditionTrustOperatorNetwork)
	require.NoError(t, err)
	profile := cfg.RenditionProfiles["asr"]
	profile.AdapterContract = config.DoclingDocumentAdapterContract
	profile.MaxTranscriptChars = 0
	profile.RequestedArtifacts = []string{string(document.EvidenceArtifactMarkdown), string(document.EvidenceArtifactStructured)}
	profile.DescriptorFingerprint = descriptor.Fingerprint
	profile.DisclosureFingerprint = docling.DocumentDisclosureFingerprint(descriptor, endpoint, profile.DeploymentFingerprint)
	delete(cfg.RenditionProfiles, "asr")
	cfg.RenditionProfiles["documents"] = profile
	processing := cfg.ProcessingProfiles["asr"]
	processing.Rendition = "documents"
	delete(cfg.ProcessingProfiles, "asr")
	cfg.ProcessingProfiles["documents"] = processing
	return cfg, descriptor
}

func SyntheticLoopbackOpenAIConfig(t *testing.T, endpoint, environmentName string) (config.Config, document.EmbeddingDescriptor) {
	t.Helper()
	cfg := config.Default()
	cfg.CredentialBindings["semantic"] = config.CredentialBindingConfig{EnvironmentVariable: environmentName}
	contract, err := document.NewModelInputContract(document.ModelInputContractConfig{Profile: document.ModelInputProfileNomic})
	require.NoError(t, err)
	profile := config.EmbeddingProfileConfig{
		Activation: string(document.EmbeddingRequired), AuthorizationFingerprint: strings.Repeat("1", 64),
		CompatibilityID: contract.CompatibilityID, CredentialBinding: "credential:semantic",
		DescriptorID: openaicompat.ProviderID, Dimensions: 2, DisclosureFingerprint: strings.Repeat("2", 64),
		DocumentFormatter: openaicompat.DocumentFormatterV1, InputKind: string(document.EmbeddingInputRenditionChunk),
		MaxInputTokens: 128, MaxBatchItems: 8, MaxInputBytes: 1 << 20, MaxResponseBytes: 1 << 20,
		Metric: document.VectorMetricCosine, Model: "synthetic-model", Normalization: document.VectorNormalizationNone,
		QueryFormatter: openaicompat.QueryFormatterV1, ScalarEncoding: openaicompat.ScalarEncodingFloat32,
		TrustBoundary: string(document.EmbeddingTrustOperatorNetwork),
		Chunk: config.EmbeddingChunkConfig{ContextFingerprint: strings.Repeat("3", 64), Formatter: "synthetic/v1",
			MaxTokens: 128, OverlapTokens: 8, Tokenizer: "synthetic", TokenizerRevision: "v1", TruncationPolicy: string(document.TruncationPolicyReject)},
		ModelInput: config.EmbeddingModelInputConfig{Profile: string(document.ModelInputProfileNomic)},
		Runtime: &config.EmbeddingRuntimeConfig{AdapterContract: modelruntime.OpenAIEmbeddingAdapter, Endpoint: endpoint,
			ModelRevision: "deployment-v1", DeploymentEpoch: "deployment-v1", RequestTimeout: config.Duration(time.Second),
			MaxRequestBytes: 1 << 20, AllowedCIDRs: []string{"127.0.0.0/8"}, ProxyMode: "disabled",
			ConnectTimeout: config.Duration(time.Second), KeepAlive: config.Duration(time.Second),
			TLSHandshakeTimeout: config.Duration(time.Second)},
	}
	descriptor := config.EmbeddingDescriptor(profile, contract)
	final, _, err := modelruntime.FinalizeOpenAIEmbeddingDescriptor(openaicompat.Profile{Origin: endpoint, Descriptor: descriptor,
		ModelInput: contract, SecretBinding: profile.CredentialBinding, DeploymentEpoch: profile.Runtime.DeploymentEpoch,
		RequestTimeout: profile.Runtime.RequestTimeout.Std(), MaxBatchItems: profile.MaxBatchItems,
		MaxInputBytes: profile.MaxInputBytes, MaxRequestBytes: profile.Runtime.MaxRequestBytes,
		MaxResponseBytes: profile.MaxResponseBytes, EgressPolicy: modelruntime.ProviderEgressPolicy(profile.Runtime.ProviderEgressConfig)})
	require.NoError(t, err)
	profile.DescriptorFingerprint = final.Fingerprint
	cfg.EmbeddingProfiles["semantic"] = profile
	require.NoError(t, cfg.Validate())
	return cfg, final
}

func MistralOCRProcessingConfig(t *testing.T) (config.Config, document.RenditionDescriptor) {
	t.Helper()
	const endpoint = "https://api.eu.mistral.ai"
	cfg, _ := DoclingDocumentProcessingConfig(t, endpoint)
	normalize, err := document.NewNormalizePolicy(25_000_000)
	require.NoError(t, err)
	policy, err := mistral.NewPolicy(mistral.PolicyConfig{Region: mistral.RegionEU, Model: mistral.DefaultModel,
		Retention: mistral.RetentionStandard, Training: mistral.TrainingDefaultOptOut, MaxDocumentBytes: 1 << 20,
		MaxResponseBytes: 1 << 20, MaxUnits: 100, ExtractHeader: false, ExtractFooter: false, NormalizePolicy: normalize})
	require.NoError(t, err)
	manifest, err := mistraltest.SyntheticManifest(policy, true)
	require.NoError(t, err)
	var encoded bytes.Buffer
	require.NoError(t, mistral.EncodeCapabilityManifest(&encoded, manifest))
	path := filepath.Join(t.TempDir(), "mistral.json")
	require.NoError(t, os.WriteFile(path, encoded.Bytes(), 0600))
	descriptor, err := mistral.DocumentDescriptor(policy, manifest)
	require.NoError(t, err)
	p := cfg.RenditionProfiles["documents"]
	p.AdapterContract = config.MistralOCRAdapterContract
	p.DescriptorID, p.DescriptorFingerprint = descriptor.ID, descriptor.Fingerprint
	// This is the documented NUL-separated disclosure identity, independent of runtime wiring.
	p.DisclosureFingerprint = SHA256Hex(strings.Join([]string{"docbank-mistral-ocr/v1", descriptor.ID, descriptor.Fingerprint, endpoint, p.DeploymentFingerprint}, "\x00"))
	p.TrustBoundary = "hosted_provider"
	p.RequestedArtifacts = []string{"provider_markdown"}
	p.Runtime.CapabilityManifest = path
	p.Runtime.TotalTimeout, p.Runtime.PollInterval, p.Runtime.MaxPollAttempts = 0, 0, 0
	p.Runtime.AllowedCIDRs = []string{"192.0.2.0/24"}
	cfg.RenditionProfiles["documents"] = p
	cfg.CredentialBindings["docling"] = config.CredentialBindingConfig{EnvironmentVariable: "DOCBANK_TEST_MISTRAL_OCR_KEY"}
	return cfg, descriptor
}

type RecordingOCRTransport struct {
	Mu       sync.Mutex
	Requests int
	Uploaded []byte
}

func (transport *RecordingOCRTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	var wire struct {
		Document struct {
			URL string `json:"document_url"`
		} `json:"document"`
	}
	if err := json.UnmarshalRead(request.Body, &wire); err != nil {
		return nil, err
	}
	uploaded, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(wire.Document.URL, "data:application/pdf;base64,"))
	if err != nil {
		return nil, fmt.Errorf("decode OCR upload: %w", err)
	}
	transport.Mu.Lock()
	transport.Requests++
	transport.Uploaded = uploaded
	transport.Mu.Unlock()
	response := fmt.Sprintf(`{"model":%q,"pages":[{"index":0,"markdown":"# Password needle","dimensions":{"dpi":144,"height":16,"width":16}}],"usage_info":{"pages_processed":1}}`, mistral.DefaultModel)
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(response)), Request: request}, nil
}

func RerankingConfig(provider string) config.RerankingProfileConfig {
	model, endpoint := "zerank-2", "https://api.zeroentropy.dev"
	if provider == "cohere" {
		model, endpoint = "rerank-v4.0-pro", "https://api.cohere.com"
	}
	return config.RerankingProfileConfig{Provider: provider, Model: model, CandidateCount: 8,
		ExcerptBytes: 4096, Deadline: config.Duration(time.Second), FailurePolicy: "degrade",
		Endpoint: endpoint, AllowedCIDRs: []string{"192.0.2.0/24"}, ProxyMode: "disabled",
		ConnectTimeout: config.Duration(time.Second), KeepAlive: config.Duration(time.Second),
		TLSHandshakeTimeout: config.Duration(time.Second)}
}

func ProcessingHash(value string) string {
	digest := sha256.Sum256([]byte(value))
	return hex.EncodeToString(digest[:])
}

func CloneRenditionRuntime(runtime *config.RenditionRuntimeConfig) *config.RenditionRuntimeConfig {
	cloned := *runtime
	cloned.AllowedCIDRs = slices.Clone(runtime.AllowedCIDRs)
	cloned.SPKISHA256 = slices.Clone(runtime.SPKISHA256)
	return &cloned
}

func DoclingASRProcessingConfig(t *testing.T, endpoint string) (config.Config, document.RenditionDescriptor) {
	t.Helper()
	const maxDocumentChars = 100_000
	policyFingerprint, err := docling.ASRPolicyFingerprint(maxDocumentChars)
	require.NoError(t, err)
	descriptor, err := document.NewRenditionDescriptor(document.RenditionDescriptor{
		ID: "docling.serve-v1", ContractVersion: document.RenditionProviderContractVersion,
		PolicyFingerprint: policyFingerprint, TrustBoundary: document.RenditionTrustOperatorNetwork,
		SupportedFormats: []document.RenditionFormatCapability{
			{MediaFamily: "audio", MediaType: "audio/mpeg", InputKind: document.RenditionInputOriginalFile},
			{MediaFamily: "audio", MediaType: "audio/wav", InputKind: document.RenditionInputOriginalFile},
		},
		ReturnsStructured: true,
		ArtifactRoles:     []document.EvidenceArtifactRole{document.EvidenceArtifactTranscript},
	})
	require.NoError(t, err)
	cfg := config.Default()
	cfg.CredentialBindings["docling"] = config.CredentialBindingConfig{EnvironmentVariable: "DOCBANK_TEST_DOCLING_KEY"}
	cfg.RenditionProfiles["asr"] = config.RenditionProfileConfig{
		AdapterContract: config.DoclingASRAdapterContract, AuthorizationFingerprint: strings.Repeat("1", 64),
		CredentialBinding: "credential:docling", DeploymentFingerprint: strings.Repeat("2", 64),
		DescriptorID: descriptor.ID, DescriptorFingerprint: descriptor.Fingerprint,
		DisclosureFingerprint: docling.ASRDisclosureFingerprint(descriptor, endpoint, strings.Repeat("2", 64)), MaxDocumentBytes: 1 << 20,
		MaxResponseBytes: 1 << 20, MaxUnits: 100, MaxTranscriptChars: maxDocumentChars,
		RequestedArtifacts: []string{string(document.EvidenceArtifactTranscript)},
		TrustBoundary:      string(document.RenditionTrustOperatorNetwork), UploadOptionsFingerprint: strings.Repeat("4", 64),
		Runtime: &config.RenditionRuntimeConfig{
			Endpoint: endpoint, RequestTimeout: config.Duration(time.Second), TotalTimeout: config.Duration(10 * time.Second),
			PollInterval: config.Duration(time.Millisecond), MaxPollAttempts: 4,
			AllowedCIDRs: []string{"127.0.0.0/8"}, ProxyMode: "disabled",
			ConnectTimeout: config.Duration(time.Second), KeepAlive: config.Duration(time.Second),
			TLSHandshakeTimeout: config.Duration(time.Second),
		},
	}
	cfg.RetrievalProfiles["lexical"] = config.RetrievalProfileConfig{LexicalLimit: 20, VectorLimit: 20}
	cfg.ProcessingProfiles["asr"] = config.ProcessingProfileConfig{
		Rendition: "asr", Retrieval: "lexical", AttachmentPolicyFingerprint: strings.Repeat("5", 64),
		CompletenessFingerprint: strings.Repeat("6", 64), ConsentFingerprint: strings.Repeat("7", 64),
		LexicalSegmenterFingerprint: strings.Repeat("8", 64), MaxDocumentChars: maxDocumentChars,
		MaxSegmentRunes: 2000, MaxUnitRunes: 100000, NormalizerFingerprint: strings.Repeat("9", 64),
		RetainSanitizedMarkdown: true, RetainTypedArtifacts: true, SanitizerFingerprint: strings.Repeat("a", 64), TrustBoundary: "vault-primary",
	}
	return cfg, descriptor
}

type InertEmbeddingProvider struct{ Contract document.EmbeddingDescriptor }

func (provider InertEmbeddingProvider) Descriptor() document.EmbeddingDescriptor {
	return provider.Contract
}

func (InertEmbeddingProvider) Embed(context.Context, []document.EmbeddingInput,
	document.EmbeddingAuthorization,
) (document.EmbeddingResult, error) {
	return document.EmbeddingResult{}, nil
}

func PlaintextProcessingConfig(descriptorFingerprint string) config.Config {
	cfg := config.Default()
	cfg.RenditionProfiles["plaintext"] = config.RenditionProfileConfig{
		AdapterContract: modelruntime.PlaintextRenditionAdapter, AuthorizationFingerprint: strings.Repeat("1", 64),
		CredentialBinding: "credential:none", DeploymentFingerprint: strings.Repeat("2", 64),
		DescriptorID: "plaintext.in-process-v1", DescriptorFingerprint: descriptorFingerprint,
		DisclosureFingerprint: strings.Repeat("3", 64), MaxDocumentBytes: plaintext.MaxDocumentBytes,
		MaxResponseBytes: plaintext.MaxDocumentBytes, MaxUnits: 1,
		RequestedArtifacts: []string{string(document.EvidenceArtifactStructured)},
		TrustBoundary:      string(document.RenditionTrustLocalProcess), UploadOptionsFingerprint: strings.Repeat("4", 64),
	}
	cfg.RetrievalProfiles["lexical"] = config.RetrievalProfileConfig{LexicalLimit: 20, VectorLimit: 20}
	cfg.ProcessingProfiles["private-text"] = config.ProcessingProfileConfig{
		Rendition: "plaintext", Retrieval: "lexical", AttachmentPolicyFingerprint: strings.Repeat("5", 64),
		CompletenessFingerprint: strings.Repeat("6", 64), ConsentFingerprint: strings.Repeat("7", 64),
		LexicalSegmenterFingerprint: strings.Repeat("8", 64), MaxSegmentRunes: 2000, MaxUnitRunes: 100000, MaxDocumentChars: 1000000,
		NormalizerFingerprint: strings.Repeat("9", 64), RetainSanitizedMarkdown: true,
		SanitizerFingerprint: strings.Repeat("a", 64), TrustBoundary: "vault-primary",
	}
	return cfg
}

func EPUBRuntimeConfig(t *testing.T, maxBytes int64, maxUnits int) config.Config {
	t.Helper()
	provider, err := epub.New(epub.Profile{MaxDocumentBytes: maxBytes, MaxUnits: int64(maxUnits)})
	require.NoError(t, err)
	return localRenditionConfig("epub", modelruntime.EPUBRenditionAdapter, provider.Descriptor(), maxBytes, maxUnits)
}

func MHTMLRuntimeConfig(t *testing.T, maxBytes int64) config.Config {
	t.Helper()
	provider, err := mhtml.New(mhtml.Profile{MaxDocumentBytes: maxBytes})
	require.NoError(t, err)
	return localRenditionConfig("mhtml", mhtml.AdapterContract, provider.Descriptor(), maxBytes, 1)
}

func localRenditionConfig(name, adapter string, descriptor document.RenditionDescriptor, maxBytes int64, maxUnits int) config.Config {
	cfg := PlaintextProcessingConfig(descriptor.Fingerprint)
	profile := cfg.RenditionProfiles["plaintext"]
	profile.AdapterContract = adapter
	profile.DescriptorID = descriptor.ID
	profile.MaxDocumentBytes, profile.MaxUnits = maxBytes, maxUnits
	delete(cfg.RenditionProfiles, "plaintext")
	cfg.RenditionProfiles[name] = profile
	processingProfile := cfg.ProcessingProfiles["private-text"]
	processingProfile.Rendition = name
	delete(cfg.ProcessingProfiles, "private-text")
	cfg.ProcessingProfiles[name] = processingProfile
	return cfg
}

func VisionProcessingConfig(t *testing.T, endpoint, task string) config.Config {
	t.Helper()
	descriptor, err := vision.Descriptor(task, "synthetic-vision", document.RenditionTrustOperatorNetwork)
	require.NoError(t, err)
	cfg := config.Default()
	cfg.CredentialBindings["vision"] = config.CredentialBindingConfig{EnvironmentVariable: "DOCBANK_TEST_VISION_KEY"}
	cfg.RenditionProfiles["vision"] = config.RenditionProfileConfig{
		AdapterContract: vision.AdapterContract, Model: "synthetic-vision",
		AuthorizationFingerprint: strings.Repeat("1", 64), CredentialBinding: "credential:vision",
		DeploymentFingerprint: strings.Repeat("2", 64), DescriptorID: descriptor.ID, DescriptorFingerprint: descriptor.Fingerprint,
		DisclosureFingerprint: vision.DisclosureFingerprint(descriptor, endpoint, strings.Repeat("2", 64)),
		MaxDocumentBytes:      1 << 20, MaxResponseBytes: 1 << 20, MaxUnits: 100,
		RequestedArtifacts: []string{string(document.EvidenceArtifactStructured)},
		TrustBoundary:      string(document.RenditionTrustOperatorNetwork), UploadOptionsFingerprint: strings.Repeat("4", 64),
		Runtime: &config.RenditionRuntimeConfig{
			Endpoint: endpoint, RequestTimeout: config.Duration(10 * time.Second),
			AllowedCIDRs: []string{"127.0.0.0/8"}, ProxyMode: "disabled",
			ConnectTimeout: config.Duration(time.Second), KeepAlive: config.Duration(time.Second), TLSHandshakeTimeout: config.Duration(time.Second),
		},
	}
	cfg.RetrievalProfiles["lexical"] = config.RetrievalProfileConfig{LexicalLimit: 20, VectorLimit: 20}
	cfg.ProcessingProfiles["vision"] = config.ProcessingProfileConfig{
		Rendition: "vision", Retrieval: "lexical", AttachmentPolicyFingerprint: strings.Repeat("5", 64),
		CompletenessFingerprint: strings.Repeat("6", 64), ConsentFingerprint: strings.Repeat("7", 64),
		LexicalSegmenterFingerprint: strings.Repeat("8", 64), MaxDocumentChars: 100_000, MaxSegmentRunes: 2000, MaxUnitRunes: 100_000,
		NormalizerFingerprint: strings.Repeat("9", 64), SanitizerFingerprint: strings.Repeat("a", 64), TrustBoundary: "vault-primary",
	}
	require.NoError(t, cfg.Validate())
	return cfg
}

func PDFTextRuntimeConfig(t *testing.T) config.Config {
	t.Helper()
	p, err := pdftext.New(pdftext.Profile{MaxDocumentBytes: 64 << 20, MaxPages: 1000})
	require.NoError(t, err)
	fingerprint, err := PlaintextFingerprint()
	require.NoError(t, err)
	cfg := PlaintextProcessingConfig(fingerprint)
	binding := cfg.RenditionProfiles["plaintext"]
	binding.AdapterContract = pdftext.AdapterContract
	binding.DescriptorID = p.Descriptor().ID
	binding.DescriptorFingerprint = p.Descriptor().Fingerprint
	binding.MaxDocumentBytes = 64 << 20
	binding.MaxUnits = 1000
	binding.RequestedArtifacts = []string{"structured_evidence"}
	cfg.RenditionProfiles["pdf"] = binding
	profile := cfg.ProcessingProfiles["private-text"]
	profile.Rendition = "pdf"
	cfg.ProcessingProfiles["pdf"] = profile
	return cfg
}

func SHA256Hex(value string) string { return SHA256HexBytes([]byte(value)) }

func SHA256HexBytes(value []byte) string {
	digest := sha256.Sum256(value)
	return hex.EncodeToString(digest[:])
}

type AcceptingResumableRenditionProvider struct {
	Contract document.RenditionDescriptor
	Calls    int
}

func (provider *AcceptingResumableRenditionProvider) Descriptor() document.RenditionDescriptor {
	return provider.Contract
}

func (*AcceptingResumableRenditionProvider) Render(
	context.Context, document.AuthorizedUpload, document.RenditionAuthorization,
) (document.RenditionResult, error) {
	return document.RenditionResult{}, nil
}

func (provider *AcceptingResumableRenditionProvider) RenderResumable(
	context.Context, document.AuthorizedUpload, document.RenditionAuthorization,
	*document.RenditionResumeHandle, document.RenditionResumeCheckpoint,
) (document.RenditionResult, error) {
	provider.Calls++
	return document.RenditionResult{}, nil
}

// VoyageTextRuntimeConfig returns a valid daemon config whose processing
// profile selects a Voyage retained-text binding with a pinned descriptor.
func VoyageTextRuntimeConfig(t *testing.T) (config.Config, config.EmbeddingProfileConfig) {
	t.Helper()
	rendition, err := plaintext.New(plaintext.Profile{MaxDocumentBytes: plaintext.MaxDocumentBytes})
	require.NoError(t, err)
	cfg := PlaintextProcessingConfig(rendition.Descriptor().Fingerprint)
	cfg.CredentialBindings["voyage"] = config.CredentialBindingConfig{EnvironmentVariable: "DOCBANK_TEST_VOYAGE_TEXT_KEY"}
	modelInput := config.EmbeddingModelInputConfig{Profile: string(document.ModelInputProfileCustom), CompatibilityID: "voyage/retained-text/v1",
		Document: config.EmbeddingModelInputEncoderConfig{Mode: string(document.ModelInputModeDocument), Template: "{{content}}"},
		Query:    config.EmbeddingModelInputEncoderConfig{Mode: string(document.ModelInputModeQuery), Template: "{{content}}"}}
	profile := config.EmbeddingProfileConfig{
		Activation: string(document.EmbeddingRequired), AuthorizationFingerprint: strings.Repeat("1", 64),
		CompatibilityID: modelInput.CompatibilityID, CredentialBinding: "credential:voyage", DescriptorID: voyage.EmbeddingProviderID,
		Dimensions: 256, DisclosureFingerprint: strings.Repeat("2", 64), DocumentFormatter: voyage.EmbeddingDocumentFormatterV1,
		InputKind: string(document.EmbeddingInputRenditionChunk), MaxInputTokens: 128, MaxBatchItems: 8, MaxInputBytes: 1 << 20, MaxResponseBytes: 1 << 20,
		Metric: document.VectorMetricCosine, Model: "voyage-3.5", Normalization: document.VectorNormalizationUnitLength,
		QueryFormatter: voyage.EmbeddingQueryFormatterV1, ScalarEncoding: voyage.EmbeddingScalarFloat32, TrustBoundary: string(document.EmbeddingTrustHostedProvider),
		Chunk: config.EmbeddingChunkConfig{ContextFingerprint: strings.Repeat("3", 64), Formatter: "rendition-chunk/v1", MaxTokens: 128, OverlapTokens: 8,
			Tokenizer: "unicode-runes", TokenizerRevision: "v1", TruncationPolicy: string(document.TruncationPolicyReject)}, ModelInput: modelInput,
		Runtime: &config.EmbeddingRuntimeConfig{AdapterContract: modelruntime.VoyageEmbeddingAdapter, Endpoint: voyage.DefaultEndpoint,
			ModelRevision: "synthetic-epoch-v1", DeploymentEpoch: "synthetic-epoch-v1", RequestTimeout: config.Duration(time.Second), MaxRequestBytes: 1 << 20,
			AllowedCIDRs: []string{"0.0.0.0/0", "::/0"}, ProxyMode: "disabled", ConnectTimeout: config.Duration(time.Second), KeepAlive: config.Duration(time.Second), TLSHandshakeTimeout: config.Duration(time.Second)},
	}
	cfg.EmbeddingProfiles["voyage-text"] = profile
	contract, err := cfg.EmbeddingModelInput("voyage-text")
	require.NoError(t, err)
	pinned, err := modelruntime.FinalizeVoyageEmbeddingDescriptor(modelruntime.VoyageRuntimeProfile(profile, contract))
	require.NoError(t, err)
	profile.DescriptorFingerprint = pinned.Descriptor.Fingerprint
	cfg.EmbeddingProfiles["voyage-text"] = profile
	processing := cfg.ProcessingProfiles["private-text"]
	processing.Embeddings = []string{"voyage-text"}
	cfg.ProcessingProfiles["private-text"] = processing
	require.NoError(t, cfg.Validate())
	return cfg, profile
}
