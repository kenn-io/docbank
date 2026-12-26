package main

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/docling"
	"go.kenn.io/docbank/document/epub"
	"go.kenn.io/docbank/document/plaintext"
	"go.kenn.io/docbank/document/vision"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/apiclient"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/processing"
	"go.kenn.io/docbank/internal/retrieval/cohere"
	"go.kenn.io/docbank/internal/retrieval/zeroentropy"
)

func TestExecutableProcessingProfilesRegistersPlaintextRendition(t *testing.T) {
	provider, err := plaintext.New(plaintext.Profile{MaxDocumentBytes: plaintext.MaxDocumentBytes})
	require.NoError(t, err)
	descriptor := provider.Descriptor()
	cfg := plaintextProcessingConfig(descriptor.Fingerprint)
	require.NoError(t, cfg.Validate())

	profiles, err := executableProcessingProfiles(cfg, embeddingRuntimeBundle{})
	require.NoError(t, err)
	require.Contains(t, profiles, "private-text")
	require.NotNil(t, profiles["private-text"].RenditionProvider)
	assert.Equal(t, descriptor, profiles["private-text"].RenditionProvider.Descriptor())
	assert.Empty(t, profiles["private-text"].EmbeddingProviders)
}

func TestExecutableProcessingProfilesConstructsConfiguredRerankers(t *testing.T) {
	provider, err := plaintext.New(plaintext.Profile{MaxDocumentBytes: plaintext.MaxDocumentBytes})
	require.NoError(t, err)
	cfg := plaintextProcessingConfig(provider.Descriptor().Fingerprint)
	cfg.CredentialBindings["zero"] = config.CredentialBindingConfig{EnvironmentVariable: "DOCBANK_TEST_ZERO_KEY"}
	cfg.CredentialBindings["cohere"] = config.CredentialBindingConfig{EnvironmentVariable: "DOCBANK_TEST_COHERE_KEY"}
	cfg.CredentialBindings["only-rerank"] = config.CredentialBindingConfig{EnvironmentVariable: "DOCBANK_TEST_ONLY_RERANK_KEY"}
	cfg.ProcessingProfiles["zero"] = rerankingOnlyProcessingProfile("zero", validDaemonRerankingConfig("zeroentropy"))
	cfg.ProcessingProfiles["cohere"] = rerankingOnlyProcessingProfile("cohere", validDaemonRerankingConfig("cohere"))
	cfg.ProcessingProfiles["only-rerank"] = rerankingOnlyProcessingProfile("only-rerank", validDaemonRerankingConfig("zeroentropy"))
	onlyRerank := cfg.ProcessingProfiles["only-rerank"]
	onlyRerank.Rendition = ""
	cfg.ProcessingProfiles["only-rerank"] = onlyRerank
	require.NoError(t, cfg.Validate())

	profiles, err := executableProcessingProfiles(cfg, embeddingRuntimeBundle{})
	require.NoError(t, err)
	zero, ok := profiles["zero"].RerankingProvider.(*zeroentropy.Client)
	require.True(t, ok)
	cohereClient, ok := profiles["cohere"].RerankingProvider.(*cohere.Client)
	require.True(t, ok)
	assert.Len(t, zero.PolicyFingerprint(), 64)
	assert.Len(t, cohereClient.PolicyFingerprint(), 64)
	assert.Equal(t, 4096, profiles["zero"].RerankingProfile.MaxExcerptBytes)
	assert.Equal(t, zero.PolicyFingerprint(), profiles["zero"].RerankingDisclosure.Deployment)
	assert.Equal(t, cohereClient.PolicyFingerprint(), profiles["cohere"].RerankingDisclosure.Deployment)
	assert.NotContains(t, profiles, "only-rerank")
}

func rerankingOnlyProcessingProfile(name string, ranking config.RerankingProfileConfig) config.ProcessingProfileConfig {
	hash := processingHashForRuntimeTest
	ranking.CredentialBinding = "credential:" + name
	return config.ProcessingProfileConfig{Rendition: "plaintext", Retrieval: "lexical", Reranking: &ranking,
		AttachmentPolicyFingerprint: hash("attachment"), CompletenessFingerprint: hash("completeness"),
		ConsentFingerprint: hash("consent"), LexicalSegmenterFingerprint: hash("segments"),
		MaxDocumentChars: 100000, MaxSegmentRunes: 1000, MaxUnitRunes: 100000,
		NormalizerFingerprint: hash("normalizer"), SanitizerFingerprint: hash("sanitizer"),
		TrustBoundary: "vault"}
}

func validDaemonRerankingConfig(provider string) config.RerankingProfileConfig {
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

func processingHashForRuntimeTest(value string) string {
	digest := sha256.Sum256([]byte(value))
	return hex.EncodeToString(digest[:])
}

func TestExecutableProcessingProfilesRegistersDoclingASR(t *testing.T) {
	cfg, descriptor := doclingASRProcessingConfig(t, "http://127.0.0.1:5001")
	require.NoError(t, cfg.Validate())

	profiles, err := executableProcessingProfiles(cfg, embeddingRuntimeBundle{})
	require.NoError(t, err)
	profile, ok := profiles["asr"]
	require.True(t, ok)
	require.NotNil(t, profile.RenditionProvider)
	assert.Equal(t, descriptor, profile.RenditionProvider.Descriptor())
	assert.Equal(t, config.DoclingASRAdapterContract, profile.RenditionDisclosure.ImmediateProcessor)
	assert.Equal(t, descriptor.ID, profile.RenditionDisclosure.UltimateProcessor)
	assert.Equal(t, "http://127.0.0.1:5001", profile.RenditionDisclosure.Endpoint)
	assert.Equal(t, strings.Repeat("2", 64), profile.RenditionDisclosure.Deployment)
	assert.Empty(t, profile.RenditionDisclosure.Model)
	assert.Empty(t, profile.RenditionDisclosure.ModelRevision)
}

func TestExecutableProcessingProfilesDoclingASRIdentityAndReuse(t *testing.T) {
	t.Run("descriptor drift", func(t *testing.T) {
		cfg, descriptor := doclingASRProcessingConfig(t, "http://127.0.0.1:5001")
		profile := cfg.RenditionProfiles["asr"]
		profile.DescriptorFingerprint = strings.Repeat("0", 64)
		cfg.RenditionProfiles["asr"] = profile
		require.NoError(t, cfg.Validate())

		_, err := executableProcessingProfiles(cfg, embeddingRuntimeBundle{})
		require.ErrorContains(t, err, `expected descriptor_fingerprint = "`+descriptor.Fingerprint+`"`)
		require.NotContains(t, err.Error(), "disclosure_fingerprint")
	})

	t.Run("descriptor and disclosure drift", func(t *testing.T) {
		cfg, descriptor := doclingASRProcessingConfig(t, "http://127.0.0.1:5001")
		profile := cfg.RenditionProfiles["asr"]
		wantDisclosure := profile.DisclosureFingerprint
		profile.DescriptorFingerprint = strings.Repeat("0", 64)
		profile.DisclosureFingerprint = strings.Repeat("0", 64)
		cfg.RenditionProfiles["asr"] = profile
		require.NoError(t, cfg.Validate())

		_, err := executableProcessingProfiles(cfg, embeddingRuntimeBundle{})
		require.ErrorContains(t, err, `expected descriptor_fingerprint = "`+descriptor.Fingerprint+`", disclosure_fingerprint = "`+wantDisclosure+`"`)
	})

	t.Run("identical settings share provider", func(t *testing.T) {
		cfg, descriptor := doclingASRProcessingConfig(t, "http://127.0.0.1:5001")
		cfg.RenditionProfiles["alternate"] = cfg.RenditionProfiles["asr"]
		alternateProfile := cfg.RenditionProfiles["alternate"]
		alternateProfile.Runtime = cloneRenditionRuntime(alternateProfile.Runtime)
		alternateProfile.Runtime.SPKISHA256 = []string{}
		alternateProfile.DeploymentFingerprint = strings.Repeat("a", 64)
		alternateProfile.DisclosureFingerprint = docling.ASRDisclosureFingerprint(
			descriptor, alternateProfile.Runtime.Endpoint, alternateProfile.DeploymentFingerprint)
		cfg.RenditionProfiles["alternate"] = alternateProfile
		cfg.ProcessingProfiles["alternate"] = cfg.ProcessingProfiles["asr"]
		configured := cfg.ProcessingProfiles["alternate"]
		configured.Rendition = "alternate"
		cfg.ProcessingProfiles["alternate"] = configured
		require.NoError(t, cfg.Validate())

		profiles, err := executableProcessingProfiles(cfg, embeddingRuntimeBundle{})
		require.NoError(t, err)
		assert.Same(t, profiles["asr"].RenditionProvider, profiles["alternate"].RenditionProvider)
		assert.Equal(t, strings.Repeat("a", 64), profiles["alternate"].RenditionDisclosure.Deployment)
	})

	t.Run("disclosure binds endpoint", func(t *testing.T) {
		cfg, descriptor := doclingASRProcessingConfig(t, "http://127.0.0.1:5001")
		profile := cfg.RenditionProfiles["asr"]
		profile.Runtime = cloneRenditionRuntime(profile.Runtime)
		profile.Runtime.Endpoint = "http://127.0.0.1:5002"
		cfg.RenditionProfiles["asr"] = profile
		require.NoError(t, cfg.Validate())

		_, err := executableProcessingProfiles(cfg, embeddingRuntimeBundle{})
		require.ErrorContains(t, err, `disclosure fingerprint does not bind the runtime endpoint; expected disclosure_fingerprint = "`+
			docling.ASRDisclosureFingerprint(descriptor, profile.Runtime.Endpoint, profile.DeploymentFingerprint)+`"`)
	})

	t.Run("stale processing profile is rejected", func(t *testing.T) {
		cfg, _ := doclingASRProcessingConfig(t, "http://127.0.0.1:5001")
		root := t.TempDir()
		require.NoError(t, writeDaemonASRConfig(root, cfg))
		loaded := config.Default()
		_, err := toml.DecodeFile(filepath.Join(root, "config.toml"), &loaded)
		require.NoError(t, err)
		require.NoError(t, loaded.Validate())
		cfg = loaded
		providers, _, err := configureRenditionProviders(cfg)
		require.NoError(t, err)
		provider, ok := providers["asr"].(*configuredResumableRenditionProvider)
		require.True(t, ok)
		resolved, err := cfg.ProcessingProfile("asr")
		require.NoError(t, err)
		_, fingerprints, err := document.CanonicalProfile(resolved.Document)
		require.NoError(t, err)
		_, ok = provider.allowedRenditionRequests[fingerprints.RenditionRequest]
		require.True(t, ok)

		_, err = provider.Render(t.Context(), nil, document.RenditionAuthorization{
			RenditionRequestFingerprint: strings.Repeat("0", 64),
		})
		require.ErrorIs(t, err, document.ErrRenditionAuthorizationInvalid)
		require.NoError(t, document.ValidateRenditionProviderError(err))
	})

	t.Run("missing credential mapping", func(t *testing.T) {
		cfg, _ := doclingASRProcessingConfig(t, "http://127.0.0.1:5001")
		cfg.CredentialBindings = nil

		_, _, err := configureRenditionProviders(cfg)
		require.ErrorContains(t, err, "credential binding is not configured")
	})

	t.Run("effective policy conflict", func(t *testing.T) {
		cfg, descriptor := doclingASRProcessingConfig(t, "http://127.0.0.1:5001")
		cfg.RenditionProfiles["alternate"] = cfg.RenditionProfiles["asr"]
		alternate := cfg.RenditionProfiles["alternate"]
		alternate.Runtime = cloneRenditionRuntime(alternate.Runtime)
		alternate.Runtime.Endpoint = "http://127.0.0.1:5002"
		alternate.DisclosureFingerprint = docling.ASRDisclosureFingerprint(
			descriptor, alternate.Runtime.Endpoint, alternate.DeploymentFingerprint)
		cfg.RenditionProfiles["alternate"] = alternate
		cfg.ProcessingProfiles["alternate"] = cfg.ProcessingProfiles["asr"]
		configured := cfg.ProcessingProfiles["alternate"]
		configured.Rendition = "alternate"
		cfg.ProcessingProfiles["alternate"] = configured
		require.NoError(t, cfg.Validate())

		_, err := executableProcessingProfiles(cfg, embeddingRuntimeBundle{})
		require.ErrorContains(t, err, "conflicts with another profile's provider")
	})
}

func TestExecutableProcessingProfilesAllowsUnselectedDoclingASRRuntime(t *testing.T) {
	cfg, _ := doclingASRProcessingConfig(t, "http://127.0.0.1:5001")
	cfg.ProcessingProfiles = map[string]config.ProcessingProfileConfig{}
	require.NoError(t, cfg.Validate())

	profiles, err := executableProcessingProfiles(cfg, embeddingRuntimeBundle{})
	require.NoError(t, err)
	assert.Empty(t, profiles)
}

func TestDoclingASRRuntimeBounds(t *testing.T) {
	for _, test := range []struct {
		name string
		set  func(*config.RenditionProfileConfig)
		want string
	}{
		{"document bytes", func(profile *config.RenditionProfileConfig) {
			profile.MaxDocumentBytes = docling.MaxDocumentBytes + 1
		}, "bounds are invalid"},
		{"response bytes", func(profile *config.RenditionProfileConfig) {
			profile.MaxResponseBytes = docling.MaxResponseBytes + 1
		}, "bounds are invalid"},
		{"transcript policy drift", func(profile *config.RenditionProfileConfig) {
			profile.MaxTranscriptChars++
		}, "descriptor differs from portable binding"},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg, _ := doclingASRProcessingConfig(t, "http://127.0.0.1:5001")
			profile := cfg.RenditionProfiles["asr"]
			test.set(&profile)
			cfg.RenditionProfiles["asr"] = profile
			require.NoError(t, cfg.Validate())
			_, _, err := configureRenditionProviders(cfg)
			require.ErrorContains(t, err, test.want)
		})
	}
}

func TestDoclingASRDescriptorIsIndependentOfProcessingLimits(t *testing.T) {
	cfg, descriptor := doclingASRProcessingConfig(t, "http://127.0.0.1:5001")
	second := cfg.ProcessingProfiles["asr"]
	second.MaxDocumentChars--
	cfg.ProcessingProfiles["second"] = second
	require.NoError(t, cfg.Validate())
	profiles, err := executableProcessingProfiles(cfg, embeddingRuntimeBundle{})
	require.NoError(t, err)
	assert.Equal(t, descriptor, profiles["second"].RenditionProvider.Descriptor())
	assert.Same(t, profiles["asr"].RenditionProvider, profiles["second"].RenditionProvider)
}

func cloneRenditionRuntime(runtime *config.RenditionRuntimeConfig) *config.RenditionRuntimeConfig {
	cloned := *runtime
	cloned.AllowedCIDRs = slices.Clone(runtime.AllowedCIDRs)
	cloned.SPKISHA256 = slices.Clone(runtime.SPKISHA256)
	return &cloned
}

func doclingASRProcessingConfig(t *testing.T, endpoint string) (config.Config, document.RenditionDescriptor) {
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

func TestExecutableProcessingProfilesRejectsDriftedPlaintextDescriptor(t *testing.T) {
	cfg := plaintextProcessingConfig(strings.Repeat("0", 64))
	require.NoError(t, cfg.Validate())

	_, err := executableProcessingProfiles(cfg, embeddingRuntimeBundle{})
	require.ErrorContains(t, err, "descriptor differs from portable binding")
}

func TestExecutableProcessingProfilesRegistersPinnedRenditionChunkTokenizer(t *testing.T) {
	provider, err := plaintext.New(plaintext.Profile{MaxDocumentBytes: plaintext.MaxDocumentBytes})
	require.NoError(t, err)
	cfg := plaintextProcessingConfig(provider.Descriptor().Fingerprint)
	contract, err := document.NewModelInputContract(document.ModelInputContractConfig{
		Profile: document.ModelInputProfileNomic,
	})
	require.NoError(t, err)
	descriptor, err := document.NewEmbeddingDescriptor(document.EmbeddingDescriptor{
		ID: "synthetic.embedding-v1", ContractVersion: document.EmbeddingProviderContractVersion,
		PolicyFingerprint: strings.Repeat("e", 64), TrustBoundary: document.EmbeddingTrustOperatorNetwork,
		Model: "synthetic-model", ModelRevision: "v1", Dimension: 2, Metric: document.VectorMetricCosine,
		Normalization: document.VectorNormalizationNone, ScalarEncoding: "float32",
		DocumentFormatter: "synthetic/document-v1", QueryFormatter: "synthetic/query-v1",
		InputKinds:      []document.EmbeddingInputKind{document.EmbeddingInputRenditionChunk},
		CompatibilityID: contract.CompatibilityID, SupportsTextQuery: true, ModelInput: contract,
		SupportedRequestModes: []document.ModelInputMode{contract.Document.Mode},
	})
	require.NoError(t, err)
	cfg.EmbeddingProfiles["semantic"] = config.EmbeddingProfileConfig{
		Activation: string(document.EmbeddingOptional), AuthorizationFingerprint: strings.Repeat("1", 64),
		CompatibilityID: contract.CompatibilityID, CredentialBinding: "credential:semantic",
		DescriptorID: descriptor.ID, DescriptorFingerprint: descriptor.Fingerprint, Dimensions: descriptor.Dimension,
		DisclosureFingerprint: strings.Repeat("2", 64), DocumentFormatter: descriptor.DocumentFormatter,
		InputKind: string(document.EmbeddingInputRenditionChunk), MaxBatchItems: 8, MaxInputBytes: 1 << 20,
		MaxInputTokens: 128, MaxResponseBytes: 1 << 20, Metric: descriptor.Metric, Model: descriptor.Model,
		Normalization: descriptor.Normalization, QueryFormatter: descriptor.QueryFormatter,
		ScalarEncoding: descriptor.ScalarEncoding, TrustBoundary: string(descriptor.TrustBoundary),
		Chunk: config.EmbeddingChunkConfig{ContextFingerprint: strings.Repeat("3", 64), Formatter: "synthetic/v1",
			MaxTokens: 128, OverlapTokens: 8, Tokenizer: "unicode-runes", TokenizerRevision: "v1",
			TruncationPolicy: string(document.TruncationPolicyReject)},
		ModelInput: config.EmbeddingModelInputConfig{Profile: string(document.ModelInputProfileNomic)},
		Runtime: &config.EmbeddingRuntimeConfig{AdapterContract: openAIEmbeddingAdapter,
			Endpoint: "http://embed.internal:11434", ModelRevision: "v1", DeploymentEpoch: "v1",
			RequestTimeout: config.Duration(time.Second), MaxRequestBytes: 1 << 20,
			AllowedCIDRs: []string{"10.0.0.0/8"}, ProxyMode: "disabled", ConnectTimeout: config.Duration(time.Second),
			KeepAlive: config.Duration(time.Second), TLSHandshakeTimeout: config.Duration(time.Second)},
	}
	cfg.CredentialBindings["semantic"] = config.CredentialBindingConfig{EnvironmentVariable: "DOCBANK_TEST_SEMANTIC_KEY"}
	cfg.ProcessingProfiles["private-text"] = config.ProcessingProfileConfig{
		Rendition: "plaintext", Embeddings: []string{"semantic"}, Retrieval: "lexical",
		AttachmentPolicyFingerprint: strings.Repeat("5", 64), CompletenessFingerprint: strings.Repeat("6", 64),
		ConsentFingerprint: strings.Repeat("7", 64), LexicalSegmenterFingerprint: strings.Repeat("8", 64),
		MaxSegmentRunes: 2000, MaxUnitRunes: 100000, MaxDocumentChars: 1000000, NormalizerFingerprint: strings.Repeat("9", 64),
		RetainSanitizedMarkdown: true, SanitizerFingerprint: strings.Repeat("a", 64), TrustBoundary: "vault-primary",
	}
	require.NoError(t, cfg.Validate())
	bundle := embeddingRuntimeBundle{
		providers: map[string]document.EmbeddingProvider{"semantic": inertEmbeddingProvider{descriptor: descriptor}},
		classifiers: map[string]func(error) (processing.EmbeddingProviderFailure, time.Duration){
			"semantic": func(error) (processing.EmbeddingProviderFailure, time.Duration) {
				return processing.EmbeddingProviderPermanent, 0
			},
		},
	}

	profiles, err := executableProcessingProfiles(cfg, bundle)
	require.NoError(t, err)
	require.Contains(t, profiles, "private-text")
	assert.Equal(t, unicodeRuneSpec,
		profiles["private-text"].Tokenizers["semantic"].Identity().Name+"@"+
			profiles["private-text"].Tokenizers["semantic"].Identity().Revision)
	disclosure := profiles["private-text"].EmbeddingDisclosures["semantic"]
	assert.Equal(t, openAIEmbeddingAdapter, disclosure.ImmediateProcessor)
	assert.Equal(t, descriptor.ID, disclosure.UltimateProcessor)
	assert.Equal(t, "http://embed.internal:11434", disclosure.Endpoint)
	assert.Equal(t, "v1", disclosure.Deployment)
}

type inertEmbeddingProvider struct{ descriptor document.EmbeddingDescriptor }

func (provider inertEmbeddingProvider) Descriptor() document.EmbeddingDescriptor {
	return provider.descriptor
}
func (inertEmbeddingProvider) Embed(context.Context, []document.EmbeddingInput,
	document.EmbeddingAuthorization,
) (document.EmbeddingResult, error) {
	return document.EmbeddingResult{}, nil
}

func plaintextProcessingConfig(descriptorFingerprint string) config.Config {
	cfg := config.Default()
	cfg.RenditionProfiles["plaintext"] = config.RenditionProfileConfig{
		AdapterContract: plaintextRenditionAdapter, AuthorizationFingerprint: strings.Repeat("1", 64),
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

func epubRuntimeConfig(t *testing.T, maxBytes int64, maxUnits int) config.Config {
	t.Helper()
	provider, err := epub.New(epub.Profile{MaxDocumentBytes: maxBytes, MaxUnits: int64(maxUnits)})
	require.NoError(t, err)
	cfg := plaintextProcessingConfig(provider.Descriptor().Fingerprint)
	profile := cfg.RenditionProfiles["plaintext"]
	profile.AdapterContract = epubRenditionAdapter
	profile.DescriptorID = provider.Descriptor().ID
	profile.MaxDocumentBytes, profile.MaxUnits = maxBytes, maxUnits
	delete(cfg.RenditionProfiles, "plaintext")
	cfg.RenditionProfiles["epub"] = profile
	processingProfile := cfg.ProcessingProfiles["private-text"]
	processingProfile.Rendition = "epub"
	delete(cfg.ProcessingProfiles, "private-text")
	cfg.ProcessingProfiles["epub"] = processingProfile
	return cfg
}

func TestEPUBRuntimeDescriptorAndLimits(t *testing.T) {
	expected := epubRuntimeConfig(t, 500<<20, 1).RenditionProfiles["epub"]
	for _, test := range []struct {
		name   string
		change func(*config.RenditionProfileConfig)
		want   string
	}{
		{"500 MiB boundary", func(*config.RenditionProfileConfig) {}, ""},
		{"above 500 MiB", func(p *config.RenditionProfileConfig) { p.MaxDocumentBytes++ }, "max document bytes"},
		{"stale fingerprint", func(p *config.RenditionProfileConfig) { p.DescriptorFingerprint = strings.Repeat("0", 64) }, `descriptor differs from portable binding; expected descriptor_fingerprint = "` + expected.DescriptorFingerprint + `"`},
		{"wrong provider", func(p *config.RenditionProfileConfig) { p.DescriptorID = "plaintext.in-process-v1" }, `expected descriptor_id = "` + expected.DescriptorID + `"`},
		{"wrong trust", func(p *config.RenditionProfileConfig) { p.TrustBoundary = "operator_network" }, `expected trust_boundary = "` + expected.TrustBoundary + `"`},
		{"changed byte limit", func(p *config.RenditionProfileConfig) { p.MaxDocumentBytes-- }, "descriptor differs"},
		{"changed unit limit", func(p *config.RenditionProfileConfig) { p.MaxUnits++ }, "descriptor differs"},
		{"unknown adapter", func(p *config.RenditionProfileConfig) { p.AdapterContract = "missing/v1" }, "skip"},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg := epubRuntimeConfig(t, 500<<20, 1)
			profile := cfg.RenditionProfiles["epub"]
			test.change(&profile)
			cfg.RenditionProfiles["epub"] = profile
			require.NoError(t, cfg.Validate())
			profiles, err := executableProcessingProfiles(cfg, embeddingRuntimeBundle{})
			switch test.want {
			case "skip":
				require.NoError(t, err)
				require.NotContains(t, profiles, "epub")
			case "":
				require.NoError(t, err)
				require.Contains(t, profiles, "epub")
				expected, err := epub.New(epub.Profile{MaxDocumentBytes: 500 << 20, MaxUnits: 1})
				require.NoError(t, err)
				require.Equal(t, expected.Descriptor(), profiles["epub"].RenditionProvider.Descriptor())
			default:
				require.ErrorContains(t, err, test.want)
			}
		})
	}
}

func TestDaemonEPUBAndPlaintextProcessing(t *testing.T) {
	for _, test := range []struct {
		name, mode       string
		discloseFilename bool
	}{
		{"exact units/disclosed", "exact units", true},
		{"exact units/withheld", "exact units", false},
		{"over units/disclosed", "over units", true},
		{"over units/withheld", "over units", false},
		{"plaintext", "plaintext", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			mode := test.mode
			cfg := epubRuntimeConfig(t, 500<<20, 1)
			profile := cfg.RenditionProfiles["epub"]
			profile.DiscloseFilename = test.discloseFilename
			cfg.RenditionProfiles["epub"] = profile
			profileName, filename := "epub", "book.epub"
			text := "needle " + strings.Repeat("x", 80*48-len("needle "))
			if mode == "over units" {
				text += "x"
			}
			var source bytes.Buffer
			writer := zip.NewWriter(&source)
			for _, entry := range []struct{ name, body string }{
				{"mimetype", "application/epub+zip"},
				{"META-INF/container.xml", `<container xmlns="urn:oasis:names:tc:opendocument:xmlns:container"><rootfiles><rootfile full-path="book.opf"/></rootfiles></container>`},
				{"book.opf", `<package xmlns="http://www.idpf.org/2007/opf"><manifest><item id="a" href="a.xhtml" media-type="application/xhtml+xml"/></manifest><spine><itemref idref="a"/></spine></package>`},
				{"a.xhtml", `<html xmlns="http://www.w3.org/1999/xhtml"><body><p>` + text + `</p></body></html>`},
			} {
				entryWriter, err := writer.Create(entry.name)
				require.NoError(t, err)
				_, err = entryWriter.Write([]byte(entry.body))
				require.NoError(t, err)
			}
			require.NoError(t, writer.Close())
			if mode == "plaintext" {
				fingerprint, err := plaintextProviderForDaemonTest()
				require.NoError(t, err)
				cfg = plaintextProcessingConfig(fingerprint)
				profileName, filename = "private-text", "ordinary.txt"
				text = "needle plaintext stays local"
				source.Reset()
				source.WriteString(text)
			}
			require.NoError(t, cfg.Validate())
			cfg.Server.APIKey = "synthetic-epub-runtime-key"
			root := t.TempDir()
			require.NoError(t, writeDaemonASRConfig(root, cfg))
			t.Setenv("DOCBANK_HOME", root)
			startServe(t)
			runtime := waitForDaemon(t, root)
			daemon := daemonconn.New("http://"+runtime.Address, cfg.Server.APIKey)
			t.Cleanup(func() { require.NoError(t, daemon.Close()) })
			path := filepath.Join(t.TempDir(), filename)
			require.NoError(t, os.WriteFile(path, source.Bytes(), 0o600))
			mustCLI(t, "add", path, "--dest", "/books")
			node := resolveNode(t, daemon, "/books/"+filename)
			selector := api.ProcessingSelector{NodeID: node.ID, ContentVersionID: node.CurrentVersionID, Profile: profileName}
			plan, err := daemon.API().PlanDocumentProcessing(t.Context(), &apiclient.PlanDocumentProcessingRequestOptions{Body: &api.ProcessingPlanRequest{Selector: selector}})
			require.NoError(t, err)
			require.Len(t, plan.Flow, 1)
			require.Equal(t, "local_process", plan.Flow[0].TrustBoundary)
			require.Equal(t, "in-process", plan.Flow[0].RuntimeDisclosure.Endpoint)
			if mode != "plaintext" {
				require.Equal(t, "epub.in-process-v1", plan.Flow[0].RuntimeDisclosure.UltimateProcessor)
				require.Equal(t, test.discloseFilename, plan.Flow[0].DiscloseFilename)
				if test.discloseFilename {
					require.Equal(t, filename, plan.Flow[0].Filename)
				} else {
					require.Empty(t, plan.Flow[0].Filename)
				}
			}
			require.True(t, plan.ConsentRequired)
			_, err = daemon.StartProcessing(t.Context(), api.StartProcessingRequest{Selector: selector, PlanFingerprint: plan.Fingerprint}, plan.ProfileFingerprint)
			require.Error(t, err)
			job, err := daemon.StartProcessing(t.Context(), api.StartProcessingRequest{Selector: selector, PlanFingerprint: plan.Fingerprint, Consent: true}, plan.ProfileFingerprint)
			if mode == "over units" {
				require.ErrorContains(t, err, "rendition job is terminal")
			} else {
				require.NoError(t, err)
				// StartProcessing returns after the run's terminal status.
				status, statusErr := daemon.ProcessingStatus(t.Context(), job.ID)
				require.NoError(t, statusErr)
				require.Equal(t, "completed", status.State, "%+v", status)
			}
			original, err := daemon.VersionContent(t.Context(), selector.ContentVersionID)
			require.NoError(t, err)
			var originalBytes bytes.Buffer
			_, err = original.CopyVerified(&originalBytes)
			require.NoError(t, err)
			require.NoError(t, original.Close())
			require.Equal(t, source.Bytes(), originalBytes.Bytes())
			stream, err := daemon.RenditionForSelector(t.Context(), selector, 1<<20)
			if mode == "over units" {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				var body bytes.Buffer
				_, err = stream.CopyVerified(&body)
				require.NoError(t, err)
				require.NoError(t, stream.Close())
				require.Contains(t, body.String(), text)
			}
			search, err := daemon.SearchDocuments(t.Context(), api.DocumentSearchRequest{
				Query: "needle", Mode: "lexical", Profile: profileName, Limit: 10,
				Fence: api.DocumentSourceFence{VaultUID: plan.VaultUID, ContentVersionIDs: []string{selector.ContentVersionID}},
			})
			require.NoError(t, err)
			if mode == "over units" {
				require.Empty(t, search.Results)
			} else {
				require.Len(t, search.Results, 1)
				require.Equal(t, selector.ContentVersionID, search.Results[0].ContentVersionID)
			}
		})
	}
}

func TestDaemonStartsConfiguredRenditionWorker(t *testing.T) {
	provider, err := plaintext.New(plaintext.Profile{MaxDocumentBytes: plaintext.MaxDocumentBytes})
	require.NoError(t, err)
	cfg := plaintextProcessingConfig(provider.Descriptor().Fingerprint)
	cfg.Server.APIKey = "synthetic-processing-key"
	var encoded bytes.Buffer
	require.NoError(t, toml.NewEncoder(&encoded).Encode(map[string]any{
		"server":             map[string]string{"api_key": cfg.Server.APIKey},
		"rendition_profiles": cfg.RenditionProfiles, "processing_profiles": cfg.ProcessingProfiles,
		"retrieval_profiles": cfg.RetrievalProfiles,
	}))
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "config.toml"), encoded.Bytes(), 0o600))
	t.Setenv("DOCBANK_HOME", root)
	startServe(t)
	runtime := waitForDaemon(t, root)
	c := daemonconn.New("http://"+runtime.Address, cfg.Server.APIKey)
	t.Cleanup(func() { require.NoError(t, c.Close()) })
	coverage := cliJSON[api.FormatCoverageResponse](t, "formats", "--json")
	// The daemon also registers PDF text and two supplied media providers.
	assert.Len(t, coverage.GeneratedBy.BoundProviders, 4)
	assert.Contains(t, coverage.GeneratedBy.BoundProviders, provider.Descriptor().Fingerprint)

	jobs, err := c.API().ListJobs(t.Context())

	require.NoError(t, err)
	for _, job := range jobs.Items {
		if job.Name == "process:renditions" {
			require.Equal(t, "running", job.Status)
			return
		}
	}
	t.Fatal("configured rendition worker did not start")
}

func TestExecutableProcessingProfilesRejectsVisionDisclosureThatDoesNotBindTheEndpoint(t *testing.T) {
	cfg := visionProcessingConfig(t, "http://127.0.0.1:5001", vision.ProviderID)
	binding := cfg.RenditionProfiles["vision"]
	binding.DisclosureFingerprint = strings.Repeat("a", 64)
	cfg.RenditionProfiles["vision"] = binding
	_, err := executableProcessingProfiles(cfg, embeddingRuntimeBundle{})
	require.ErrorContains(t, err, "vision disclosure fingerprint does not bind runtime endpoint")
}

func TestExecutableProcessingProfilesRegistersDoclingM4A(t *testing.T) {
	cfg, old := doclingASRProcessingConfig(t, "http://127.0.0.1:5001")
	enableDaemonASRM4A(t, &cfg)
	binding := cfg.RenditionProfiles["asr"]
	resolved, err := configuredDoclingASRProfile(binding)
	require.NoError(t, err)
	require.NoError(t, cfg.Validate())
	profiles, err := executableProcessingProfiles(cfg, embeddingRuntimeBundle{})
	require.NoError(t, err)
	profile, ok := profiles["asr"]
	require.True(t, ok)
	require.NotNil(t, profile.RenditionProvider)
	descriptor := profile.RenditionProvider.Descriptor()
	require.NotEqual(t, old.Fingerprint, descriptor.Fingerprint)
	require.Equal(t, config.DoclingASRM4AAdapterContract, profile.RenditionDisclosure.ImmediateProcessor)
	require.Contains(t, descriptor.SupportedFormats, document.RenditionFormatCapability{MediaFamily: "audio", MediaType: "audio/mp4", InputKind: document.RenditionInputOriginalFile})
	binding.DisclosureFingerprint = docling.ASRDisclosureFingerprint(resolved.Descriptor, binding.Runtime.Endpoint, binding.DeploymentFingerprint)
	cfg.RenditionProfiles["asr"] = binding
	_, err = executableProcessingProfiles(cfg, embeddingRuntimeBundle{})
	require.ErrorContains(t, err, "disclosure fingerprint")
}

func TestExecutableProcessingProfilesRegistersDoclingVideo(t *testing.T) {
	cfg, old := doclingASRProcessingConfig(t, "http://127.0.0.1:5001")
	enableDaemonASRVideo(t, &cfg)
	require.NoError(t, cfg.Validate())
	profiles, err := executableProcessingProfiles(cfg, embeddingRuntimeBundle{})
	require.NoError(t, err)
	profile, ok := profiles["asr"]
	require.True(t, ok)
	require.NotNil(t, profile.RenditionProvider)
	descriptor := profile.RenditionProvider.Descriptor()
	require.NotEqual(t, old.Fingerprint, descriptor.Fingerprint)
	require.Equal(t, config.DoclingASRVideoAdapterContract, profile.RenditionDisclosure.ImmediateProcessor)
	require.Contains(t, descriptor.SupportedFormats, document.RenditionFormatCapability{MediaFamily: "video", MediaType: "video/mp4", InputKind: document.RenditionInputOriginalFile})
	for _, wrong := range []func(document.RenditionDescriptor, string, string) string{
		docling.ASRDisclosureFingerprint,
		docling.ASRM4ADisclosureFingerprint,
	} {
		binding := cfg.RenditionProfiles["asr"]
		binding.DisclosureFingerprint = wrong(descriptor, binding.Runtime.Endpoint, binding.DeploymentFingerprint)
		cfg.RenditionProfiles["asr"] = binding
		_, err = executableProcessingProfiles(cfg, embeddingRuntimeBundle{})
		require.ErrorContains(t, err, "disclosure fingerprint")
	}
	invalid := cfg.RenditionProfiles["asr"]
	invalid.MaxTranscriptChars = 0
	cfg.RenditionProfiles["asr"] = invalid
	require.ErrorContains(t, cfg.Validate(), "max_transcript_chars")
}
