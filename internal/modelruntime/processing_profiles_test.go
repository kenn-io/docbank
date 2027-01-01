package modelruntime_test

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/docling"
	"go.kenn.io/docbank/document/epub"
	"go.kenn.io/docbank/document/media/mediatest"
	"go.kenn.io/docbank/document/plaintext"
	"go.kenn.io/docbank/document/vision"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/modelruntime"
	"go.kenn.io/docbank/internal/modelruntimetest"
	"go.kenn.io/docbank/internal/processing"
	"go.kenn.io/docbank/internal/retrieval/cohere"
	"go.kenn.io/docbank/internal/retrieval/zeroentropy"
)

func TestExecutableProcessingProfilesRegistersPlaintextRendition(t *testing.T) {
	provider, err := plaintext.New(plaintext.Profile{MaxDocumentBytes: plaintext.MaxDocumentBytes})
	require.NoError(t, err)
	descriptor := provider.Descriptor()
	cfg := modelruntimetest.PlaintextProcessingConfig(descriptor.Fingerprint)
	require.NoError(t, cfg.Validate())

	profiles, err := modelruntime.ExecutableProcessingProfiles(cfg, modelruntime.EmbeddingRuntimeBundle{})
	require.NoError(t, err)
	require.Contains(t, profiles, "private-text")
	require.NotNil(t, profiles["private-text"].RenditionProvider)
	assert.Equal(t, descriptor, profiles["private-text"].RenditionProvider.Descriptor())
	assert.Empty(t, profiles["private-text"].EmbeddingProviders)
}

func TestExecutableProcessingProfilesConstructsConfiguredRerankers(t *testing.T) {
	provider, err := plaintext.New(plaintext.Profile{MaxDocumentBytes: plaintext.MaxDocumentBytes})
	require.NoError(t, err)
	cfg := modelruntimetest.PlaintextProcessingConfig(provider.Descriptor().Fingerprint)
	cfg.CredentialBindings["zero"] = config.CredentialBindingConfig{EnvironmentVariable: "DOCBANK_TEST_ZERO_KEY"}
	cfg.CredentialBindings["cohere"] = config.CredentialBindingConfig{EnvironmentVariable: "DOCBANK_TEST_COHERE_KEY"}
	cfg.CredentialBindings["only-rerank"] = config.CredentialBindingConfig{EnvironmentVariable: "DOCBANK_TEST_ONLY_RERANK_KEY"}
	cfg.ProcessingProfiles["zero"] = rerankingOnlyProcessingProfile("zero", modelruntimetest.RerankingConfig("zeroentropy"))
	cfg.ProcessingProfiles["cohere"] = rerankingOnlyProcessingProfile("cohere", modelruntimetest.RerankingConfig("cohere"))
	cfg.ProcessingProfiles["only-rerank"] = rerankingOnlyProcessingProfile("only-rerank", modelruntimetest.RerankingConfig("zeroentropy"))
	onlyRerank := cfg.ProcessingProfiles["only-rerank"]
	onlyRerank.Rendition = ""
	cfg.ProcessingProfiles["only-rerank"] = onlyRerank
	require.NoError(t, cfg.Validate())

	profiles, err := modelruntime.ExecutableProcessingProfiles(cfg, modelruntime.EmbeddingRuntimeBundle{})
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
	hash := modelruntimetest.ProcessingHash
	ranking.CredentialBinding = "credential:" + name
	return config.ProcessingProfileConfig{Rendition: "plaintext", Retrieval: "lexical", Reranking: &ranking,
		AttachmentPolicyFingerprint: hash("attachment"), CompletenessFingerprint: hash("completeness"),
		ConsentFingerprint: hash("consent"), LexicalSegmenterFingerprint: hash("segments"),
		MaxDocumentChars: 100000, MaxSegmentRunes: 1000, MaxUnitRunes: 100000,
		NormalizerFingerprint: hash("normalizer"), SanitizerFingerprint: hash("sanitizer"),
		TrustBoundary: "vault"}
}

func TestExecutableProcessingProfilesRegistersDoclingASR(t *testing.T) {
	cfg, descriptor := modelruntimetest.DoclingASRProcessingConfig(t, "http://127.0.0.1:5001")
	require.NoError(t, cfg.Validate())

	profiles, err := modelruntime.ExecutableProcessingProfiles(cfg, modelruntime.EmbeddingRuntimeBundle{})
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
	t.Run("descriptor and disclosure drift", func(t *testing.T) {
		cfg, descriptor := modelruntimetest.DoclingASRProcessingConfig(t, "http://127.0.0.1:5001")
		profile := cfg.RenditionProfiles["asr"]
		bindingError := func() error {
			t.Helper()
			cfg.RenditionProfiles["asr"] = profile
			require.NoError(t, cfg.Validate())
			_, err := modelruntime.ExecutableProcessingProfiles(cfg, modelruntime.EmbeddingRuntimeBundle{})
			return err
		}
		profile.DescriptorFingerprint = strings.Repeat("0", 64)
		wantDescriptor := `expected descriptor_fingerprint = "` + descriptor.Fingerprint + `"`
		err := bindingError()
		require.ErrorContains(t, err, wantDescriptor)
		require.NotContains(t, err.Error(), "disclosure_fingerprint")

		profile.Runtime.Endpoint = "http://127.0.0.1:5002"
		wantDisclosure := `disclosure_fingerprint = "` + docling.ASRDisclosureFingerprint(descriptor, profile.Runtime.Endpoint, profile.DeploymentFingerprint) + `"`
		require.ErrorContains(t, bindingError(), wantDescriptor+", "+wantDisclosure)
		profile.DescriptorFingerprint = descriptor.Fingerprint
		require.ErrorContains(t, bindingError(), "disclosure fingerprint does not bind the runtime endpoint; expected "+wantDisclosure)
	})

	t.Run("identical settings share provider", func(t *testing.T) {
		cfg, descriptor := modelruntimetest.DoclingASRProcessingConfig(t, "http://127.0.0.1:5001")
		cfg.RenditionProfiles["alternate"] = cfg.RenditionProfiles["asr"]
		alternateProfile := cfg.RenditionProfiles["alternate"]
		alternateProfile.Runtime = modelruntimetest.CloneRenditionRuntime(alternateProfile.Runtime)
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

		profiles, err := modelruntime.ExecutableProcessingProfiles(cfg, modelruntime.EmbeddingRuntimeBundle{})
		require.NoError(t, err)
		assert.Same(t, profiles["asr"].RenditionProvider, profiles["alternate"].RenditionProvider)
		assert.Equal(t, strings.Repeat("a", 64), profiles["alternate"].RenditionDisclosure.Deployment)
	})

	t.Run("stale processing profile is rejected", func(t *testing.T) {
		cfg, _ := modelruntimetest.DoclingASRProcessingConfig(t, "http://127.0.0.1:5001")
		root := t.TempDir()
		require.NoError(t, modelruntimetest.WriteDaemonASRConfig(root, cfg))
		loaded := config.Default()
		_, err := toml.DecodeFile(filepath.Join(root, "config.toml"), &loaded)
		require.NoError(t, err)
		require.NoError(t, loaded.Validate())
		cfg = loaded
		providers, _, err := modelruntime.ConfigureRenditionProviders(cfg)
		require.NoError(t, err)
		provider, ok := providers["asr"].(*modelruntime.ConfiguredResumableRenditionProvider)
		require.True(t, ok)
		resolved, err := cfg.ProcessingProfile("asr")
		require.NoError(t, err)
		_, fingerprints, err := document.CanonicalProfile(resolved.Document)
		require.NoError(t, err)
		_, ok = provider.AllowedRenditionRequests[fingerprints.RenditionRequest]
		require.True(t, ok)

		_, err = provider.Render(t.Context(), nil, document.RenditionAuthorization{
			RenditionRequestFingerprint: strings.Repeat("0", 64),
		})
		require.ErrorIs(t, err, document.ErrRenditionAuthorizationInvalid)
		require.NoError(t, document.ValidateRenditionProviderError(err))
	})

	t.Run("missing credential mapping", func(t *testing.T) {
		cfg, _ := modelruntimetest.DoclingASRProcessingConfig(t, "http://127.0.0.1:5001")
		cfg.CredentialBindings = nil

		_, _, err := modelruntime.ConfigureRenditionProviders(cfg)
		require.ErrorContains(t, err, "credential binding is not configured")
	})

	t.Run("effective policy conflict", func(t *testing.T) {
		cfg, descriptor := modelruntimetest.DoclingASRProcessingConfig(t, "http://127.0.0.1:5001")
		cfg.RenditionProfiles["alternate"] = cfg.RenditionProfiles["asr"]
		alternate := cfg.RenditionProfiles["alternate"]
		alternate.Runtime = modelruntimetest.CloneRenditionRuntime(alternate.Runtime)
		alternate.Runtime.Endpoint = "http://127.0.0.1:5002"
		alternate.DisclosureFingerprint = docling.ASRDisclosureFingerprint(
			descriptor, alternate.Runtime.Endpoint, alternate.DeploymentFingerprint)
		cfg.RenditionProfiles["alternate"] = alternate
		cfg.ProcessingProfiles["alternate"] = cfg.ProcessingProfiles["asr"]
		configured := cfg.ProcessingProfiles["alternate"]
		configured.Rendition = "alternate"
		cfg.ProcessingProfiles["alternate"] = configured
		require.NoError(t, cfg.Validate())

		_, err := modelruntime.ExecutableProcessingProfiles(cfg, modelruntime.EmbeddingRuntimeBundle{})
		require.ErrorContains(t, err, "conflicts with another profile's provider")
	})
}

func TestExecutableProcessingProfilesAllowsUnselectedDoclingASRRuntime(t *testing.T) {
	cfg, _ := modelruntimetest.DoclingASRProcessingConfig(t, "http://127.0.0.1:5001")
	cfg.ProcessingProfiles = map[string]config.ProcessingProfileConfig{}
	require.NoError(t, cfg.Validate())

	profiles, err := modelruntime.ExecutableProcessingProfiles(cfg, modelruntime.EmbeddingRuntimeBundle{})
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
			cfg, _ := modelruntimetest.DoclingASRProcessingConfig(t, "http://127.0.0.1:5001")
			profile := cfg.RenditionProfiles["asr"]
			test.set(&profile)
			cfg.RenditionProfiles["asr"] = profile
			require.NoError(t, cfg.Validate())
			_, _, err := modelruntime.ConfigureRenditionProviders(cfg)
			require.ErrorContains(t, err, test.want)
		})
	}
}

func TestDoclingASRDescriptorIsIndependentOfProcessingLimits(t *testing.T) {
	cfg, descriptor := modelruntimetest.DoclingASRProcessingConfig(t, "http://127.0.0.1:5001")
	second := cfg.ProcessingProfiles["asr"]
	second.MaxDocumentChars--
	cfg.ProcessingProfiles["second"] = second
	require.NoError(t, cfg.Validate())
	profiles, err := modelruntime.ExecutableProcessingProfiles(cfg, modelruntime.EmbeddingRuntimeBundle{})
	require.NoError(t, err)
	assert.Equal(t, descriptor, profiles["second"].RenditionProvider.Descriptor())
	assert.Same(t, profiles["asr"].RenditionProvider, profiles["second"].RenditionProvider)
}

func TestExecutableProcessingProfilesRejectsDriftedPlaintextDescriptor(t *testing.T) {
	cfg := modelruntimetest.PlaintextProcessingConfig(strings.Repeat("0", 64))
	require.NoError(t, cfg.Validate())

	_, err := modelruntime.ExecutableProcessingProfiles(cfg, modelruntime.EmbeddingRuntimeBundle{})
	require.ErrorContains(t, err, "descriptor differs from portable binding")
}

func TestExecutableProcessingProfilesRegistersPinnedRenditionChunkTokenizer(t *testing.T) {
	provider, err := plaintext.New(plaintext.Profile{MaxDocumentBytes: plaintext.MaxDocumentBytes})
	require.NoError(t, err)
	cfg := modelruntimetest.PlaintextProcessingConfig(provider.Descriptor().Fingerprint)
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
		Runtime: &config.EmbeddingRuntimeConfig{AdapterContract: modelruntime.OpenAIEmbeddingAdapter,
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
	bundle := modelruntime.EmbeddingRuntimeBundle{
		Providers: map[string]document.EmbeddingProvider{"semantic": modelruntimetest.InertEmbeddingProvider{Contract: descriptor}},
		Classifiers: map[string]func(error) (processing.EmbeddingProviderFailure, time.Duration){
			"semantic": func(error) (processing.EmbeddingProviderFailure, time.Duration) {
				return processing.EmbeddingProviderPermanent, 0
			},
		},
	}

	profiles, err := modelruntime.ExecutableProcessingProfiles(cfg, bundle)
	require.NoError(t, err)
	require.Contains(t, profiles, "private-text")
	assert.Equal(t, modelruntime.UnicodeRuneSpec,
		profiles["private-text"].Tokenizers["semantic"].Identity().Name+"@"+
			profiles["private-text"].Tokenizers["semantic"].Identity().Revision)
	disclosure := profiles["private-text"].EmbeddingDisclosures["semantic"]
	assert.Equal(t, modelruntime.OpenAIEmbeddingAdapter, disclosure.ImmediateProcessor)
	assert.Equal(t, descriptor.ID, disclosure.UltimateProcessor)
	assert.Equal(t, "http://embed.internal:11434", disclosure.Endpoint)
	assert.Equal(t, "v1", disclosure.Deployment)
}

func TestEPUBRuntimeDescriptorAndLimits(t *testing.T) {
	expected := modelruntimetest.EPUBRuntimeConfig(t, 500<<20, 1).RenditionProfiles["epub"]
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
			cfg := modelruntimetest.EPUBRuntimeConfig(t, 500<<20, 1)
			profile := cfg.RenditionProfiles["epub"]
			test.change(&profile)
			cfg.RenditionProfiles["epub"] = profile
			require.NoError(t, cfg.Validate())
			profiles, err := modelruntime.ExecutableProcessingProfiles(cfg, modelruntime.EmbeddingRuntimeBundle{})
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

func TestExecutableProcessingProfilesRejectsVisionDisclosureThatDoesNotBindTheEndpoint(t *testing.T) {
	cfg := modelruntimetest.VisionProcessingConfig(t, "http://127.0.0.1:5001", vision.ProviderID)
	binding := cfg.RenditionProfiles["vision"]
	binding.DisclosureFingerprint = strings.Repeat("a", 64)
	cfg.RenditionProfiles["vision"] = binding
	_, err := modelruntime.ExecutableProcessingProfiles(cfg, modelruntime.EmbeddingRuntimeBundle{})
	require.ErrorContains(t, err, "vision disclosure fingerprint does not bind runtime endpoint")
}

func TestExecutableProcessingProfilesRegistersDoclingM4A(t *testing.T) {
	cfg, old := modelruntimetest.DoclingASRProcessingConfig(t, "http://127.0.0.1:5001")
	modelruntimetest.EnableDaemonASRM4A(t, &cfg)
	binding := cfg.RenditionProfiles["asr"]
	resolved, err := modelruntime.ConfiguredDoclingASRProfile(binding)
	require.NoError(t, err)
	require.NoError(t, cfg.Validate())
	profiles, err := modelruntime.ExecutableProcessingProfiles(cfg, modelruntime.EmbeddingRuntimeBundle{})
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
	_, err = modelruntime.ExecutableProcessingProfiles(cfg, modelruntime.EmbeddingRuntimeBundle{})
	require.ErrorContains(t, err, "disclosure fingerprint")
}

func TestExecutableProcessingProfilesRegistersDoclingVideo(t *testing.T) {
	cfg, old := modelruntimetest.DoclingASRProcessingConfig(t, "http://127.0.0.1:5001")
	modelruntimetest.EnableDaemonASRVideo(t, &cfg)
	require.NoError(t, cfg.Validate())
	profiles, err := modelruntime.ExecutableProcessingProfiles(cfg, modelruntime.EmbeddingRuntimeBundle{})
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
		_, err = modelruntime.ExecutableProcessingProfiles(cfg, modelruntime.EmbeddingRuntimeBundle{})
		require.ErrorContains(t, err, "disclosure fingerprint")
	}
	invalid := cfg.RenditionProfiles["asr"]
	invalid.MaxTranscriptChars = 0
	cfg.RenditionProfiles["asr"] = invalid
	require.ErrorContains(t, cfg.Validate(), "max_transcript_chars")
}

func TestMHTMLRuntimeBindsDocumentLimit(t *testing.T) {
	t.Parallel()
	cfg := modelruntimetest.MHTMLRuntimeConfig(t, 16<<20)
	require.NoError(t, cfg.Validate())
	profiles, err := modelruntime.ExecutableProcessingProfiles(cfg, modelruntime.EmbeddingRuntimeBundle{})
	require.NoError(t, err)
	require.Contains(t, profiles, "mhtml")
	descriptor := profiles["mhtml"].RenditionProvider.Descriptor()
	require.Equal(t, "mhtml.in-process-v1", descriptor.ID)
	require.Equal(t, document.RenditionTrustLocalProcess, descriptor.TrustBoundary)
	require.True(t, descriptor.Supports(document.RenditionFormatCapability{MediaFamily: "text", MediaType: "multipart/related", InputKind: document.RenditionInputOriginalFile}))
	// A configured reader with max_units = 1 must still publish a long page as one section.
	data := []byte("Content-Type: multipart/related; boundary=b\r\n\r\n--b\r\nContent-Type: text/html\r\n\r\n<p>" + strings.Repeat("orchard ", 1<<17) + "last</p>\r\n--b--\r\n")
	upload := mediatest.NewUpload(data, document.AuthorizedUploadMetadata{Filename: "page.mht", MediaFamily: "text", MediaType: "multipart/related"})
	auth := mediatest.Authorization(descriptor, upload.Metadata())
	auth.MaxTotalResultBytes = 4 << 20
	result, err := document.RenderRendition(t.Context(), profiles["mhtml"].RenditionProvider, upload, auth)
	require.NoError(t, err)
	require.Len(t, result.Evidence.Units, 1)
	require.True(t, strings.HasSuffix(result.Evidence.Units[0].Text, "last"))
	binding := cfg.RenditionProfiles["mhtml"]
	binding.MaxDocumentBytes--
	cfg.RenditionProfiles["mhtml"] = binding
	_, err = modelruntime.ExecutableProcessingProfiles(cfg, modelruntime.EmbeddingRuntimeBundle{})
	require.ErrorContains(t, err, "descriptor differs")
}
