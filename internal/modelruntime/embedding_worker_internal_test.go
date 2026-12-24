package modelruntime

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/media"
	"go.kenn.io/docbank/document/openaicompat"
	"go.kenn.io/docbank/document/voyage"
	"go.kenn.io/docbank/document/voyage/voyagetest"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/processing"
	"go.kenn.io/kit/embedclient"
)

func TestConfigureEmbeddingRuntimesConfiguresCapabilityAttestedVoyageOriginal(t *testing.T) {
	t.Setenv("DOCBANK_TEST_VOYAGE_KEY", "synthetic-secret")
	policy, err := voyage.NewPolicy(voyage.PolicyConfig{Model: voyage.DefaultModel, Dimension: voyage.DefaultDimension,
		Media: media.Policy{MaxBytes: 1 << 20, AllowStill: true, AllowVideo: true}, MaxBatchItems: 8,
		MaxRequestBytes: 1 << 20, MaxResponseBytes: 1 << 20})
	require.NoError(t, err)
	manifest, err := voyagetest.SyntheticManifest(policy, voyage.CapabilityImagePNG)
	require.NoError(t, err)
	var encoded bytes.Buffer
	require.NoError(t, voyage.EncodeCapabilityManifest(&encoded, manifest))
	manifestPath := filepath.Join(t.TempDir(), "voyage-capabilities.json")
	require.NoError(t, os.WriteFile(manifestPath, encoded.Bytes(), 0o600))
	revision, err := voyage.DirectFileModelRevision(policy, manifest)
	require.NoError(t, err)
	contract, err := document.NewModelInputContract(document.ModelInputContractConfig{
		Profile: document.ModelInputProfileCustom, CompatibilityID: "voyage/synthetic-direct/v1",
		Document: document.ModelInputEncoder{Mode: document.ModelInputModeDocument, Template: "document: {{content}}"},
		Query:    document.ModelInputEncoder{Mode: document.ModelInputModeQuery, Template: "query: {{content}}"},
	})
	require.NoError(t, err)
	profile := config.EmbeddingProfileConfig{
		Activation: string(document.EmbeddingRequired), AuthorizationFingerprint: strings.Repeat("1", 64),
		CompatibilityID: contract.CompatibilityID, CredentialBinding: "credential:voyage",
		DescriptorID: voyage.EmbeddingProviderID, Dimensions: voyage.DefaultDimension,
		DisclosureFingerprint: strings.Repeat("2", 64), DocumentFormatter: voyage.EmbeddingDocumentFormatterV1,
		InputKind: string(document.EmbeddingInputOriginalFile), MaxBatchItems: 8, MaxInputBytes: 1 << 20,
		MaxResponseBytes: 1 << 20, Metric: document.VectorMetricCosine, Model: voyage.DefaultModel,
		Normalization: document.VectorNormalizationUnitLength, QueryFormatter: voyage.EmbeddingQueryFormatterV1,
		ScalarEncoding: voyage.EmbeddingScalarFloat32, TrustBoundary: string(document.EmbeddingTrustHostedProvider),
		ModelInput: config.EmbeddingModelInputConfig{Profile: string(document.ModelInputProfileCustom),
			CompatibilityID: contract.CompatibilityID,
			Document:        config.EmbeddingModelInputEncoderConfig{Mode: string(document.ModelInputModeDocument), Template: "document: {{content}}"},
			Query:           config.EmbeddingModelInputEncoderConfig{Mode: string(document.ModelInputModeQuery), Template: "query: {{content}}"}},
		Runtime: &config.EmbeddingRuntimeConfig{AdapterContract: VoyageEmbeddingAdapter, Endpoint: voyage.DefaultEndpoint,
			ModelRevision: revision, CapabilityManifest: manifestPath, RequestTimeout: config.Duration(time.Second),
			MaxRequestBytes: 1 << 20, AllowedCIDRs: []string{"0.0.0.0/0", "::/0"}, ProxyMode: "disabled",
			ConnectTimeout: config.Duration(time.Second), KeepAlive: config.Duration(time.Second),
			TLSHandshakeTimeout: config.Duration(time.Second)},
	}
	secrets := EnvironmentCredentialSecrets{Variables: map[string]string{"credential:voyage": "DOCBANK_TEST_VOYAGE_KEY"}}
	_, final, err := configuredVoyageProvider(profile, contract, secrets)
	require.NoError(t, err)
	profile.DescriptorFingerprint = final.Fingerprint
	cfg := config.Default()
	cfg.CredentialBindings["voyage"] = config.CredentialBindingConfig{EnvironmentVariable: "DOCBANK_TEST_VOYAGE_KEY"}
	cfg.EmbeddingProfiles["voyage"] = profile
	require.NoError(t, cfg.Validate())

	bundle, err := ConfigureEmbeddingRuntimeBundle(cfg)
	require.NoError(t, err)
	require.NotNil(t, bundle.Providers["voyage"])
	require.Equal(t, final, bundle.Providers["voyage"].Descriptor())

	profile.AutoDiscoverVideo = true
	cfg.EmbeddingProfiles["voyage"] = profile
	_, err = ConfigureEmbeddingRuntimeBundle(cfg)
	require.ErrorContains(t, err, voyage.CapabilityVideoMP4)

	manifest, err = voyagetest.SyntheticManifest(policy, voyage.CapabilityImagePNG, voyage.CapabilityVideoMP4)
	require.NoError(t, err)
	encoded.Reset()
	require.NoError(t, voyage.EncodeCapabilityManifest(&encoded, manifest))
	require.NoError(t, os.WriteFile(manifestPath, encoded.Bytes(), 0o600))
	profile.Runtime.ModelRevision, err = voyage.DirectFileModelRevision(policy, manifest)
	require.NoError(t, err)
	_, final, err = configuredVoyageProvider(profile, contract, secrets)
	require.NoError(t, err)
	profile.DescriptorFingerprint = final.Fingerprint
	cfg.EmbeddingProfiles["voyage"] = profile
	require.NoError(t, cfg.Validate())
	bundle, err = ConfigureEmbeddingRuntimeBundle(cfg)
	require.NoError(t, err)
	require.Equal(t, final, bundle.Providers["voyage"].Descriptor())
}

func TestRecoverEmbeddingRuntimeSpoolRemovesOnlyAbandonedUploadState(t *testing.T) {
	root := t.TempDir()
	stale := filepath.Join(root, ".docbank-upload-synthetic")
	require.NoError(t, os.Mkdir(stale, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(stale, "source"), []byte("partial"), 0o600))
	unrelated := filepath.Join(root, "blob-partial")
	require.NoError(t, os.WriteFile(unrelated, []byte("keep"), 0o600))

	require.NoError(t, RecoverEmbeddingRuntimeSpool(t.Context(), root))
	_, err := os.Stat(stale)
	require.ErrorIs(t, err, os.ErrNotExist)
	_, err = os.Stat(unrelated)
	require.NoError(t, err)
}

func TestEmbeddingRuntimeClassifiesAuthorizationFailures(t *testing.T) {
	for _, err := range []error{openaicompat.ErrUnauthorized, &openaicompat.ProviderError{Kind: openaicompat.ErrUnauthorized, StatusCode: http.StatusUnauthorized}} {
		classification, _ := classifyOpenAIEmbeddingError(err)
		require.Equal(t, processing.EmbeddingProviderAuthorization, classification)
	}
	for _, err := range []error{voyage.ErrUnauthorized, &voyage.ProviderError{Kind: voyage.ErrUnauthorized, StatusCode: http.StatusForbidden}} {
		classification, _ := classifyVoyageEmbeddingError(err)
		require.Equal(t, processing.EmbeddingProviderAuthorization, classification)
	}
}

func TestEmbeddingRuntimeClassifiesOpenAIResponseFailures(t *testing.T) {
	for _, err := range []error{openaicompat.ErrMalformedResponse, fmt.Errorf("schema mismatch: %w", openaicompat.ErrMalformedResponse)} {
		classification, delay := classifyOpenAIEmbeddingError(err)
		require.Equal(t, processing.EmbeddingProviderInvalidResponse, classification)
		require.Zero(t, delay)
	}
	classification, delay := classifyOpenAIEmbeddingError(fmt.Errorf("%w: local request envelope", openaicompat.ErrCapacityResponse))
	require.Equal(t, processing.EmbeddingProviderCapacity, classification)
	require.Zero(t, delay)
	classification, delay = classifyOpenAIEmbeddingError(&embedclient.TransportError{Err: context.DeadlineExceeded})
	require.Equal(t, processing.EmbeddingProviderCapacity, classification)
	require.Zero(t, delay)
}

func TestEmbeddingRuntimeClassifiesMalformedVoyageResponses(t *testing.T) {
	for _, err := range []error{voyage.ErrMalformedResponse, &voyage.ProviderError{Kind: voyage.ErrMalformedResponse}} {
		kind, delay := classifyVoyageEmbeddingError(err)
		require.Equal(t, processing.EmbeddingProviderInvalidResponse, kind)
		require.Zero(t, delay)
	}
}
