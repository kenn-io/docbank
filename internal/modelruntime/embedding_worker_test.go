package modelruntime_test

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/BurntSushi/toml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/openaicompat"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/modelruntime"
	"go.kenn.io/docbank/internal/modelruntimetest"
	"go.kenn.io/kit/embedconfig"
)

func TestConfigureEmbeddingRuntimesPreservesDescriptorAndDefersMissingCredential(t *testing.T) {
	serverRequests := &atomic.Int64{}
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		serverRequests.Add(1)
	}))
	t.Cleanup(server.Close)
	const environmentName = "DOCBANK_TEST_MISSING_EMBEDDING_KEY"
	t.Setenv(environmentName, "")
	cfg, descriptor := modelruntimetest.SyntheticLoopbackOpenAIConfig(t, server.URL, environmentName)

	duplicate := cfg.EmbeddingProfiles["semantic"]
	duplicate.Chunk.MaxTokens = 64
	cfg.EmbeddingProfiles["alternate-chunks"] = duplicate
	require.NoError(t, cfg.Validate())

	bundle, err := modelruntime.ConfigureEmbeddingRuntimeBundle(cfg)
	require.NoError(t, err, "an unused hosted profile must not require its secret during daemon startup")
	provider := bundle.Providers["semantic"]
	require.NotNil(t, provider)
	require.Equal(t, descriptor, bundle.Providers["alternate-chunks"].Descriptor())
	_, err = provider.Embed(t.Context(), []document.EmbeddingInput{{
		Key: "document-1", Role: document.EmbeddingRoleDocument,
		Kind: document.EmbeddingInputRenditionChunk, Text: "passage",
	}}, document.EmbeddingAuthorization{ProviderID: descriptor.ID,
		DescriptorFingerprint: descriptor.Fingerprint, PolicyFingerprint: descriptor.PolicyFingerprint,
		MaxBatchItems: 8, MaxInputBytes: 1 << 20, MaxResponseBytes: 1 << 20})
	require.ErrorIs(t, err, openaicompat.ErrUnauthorized)
	assert.Zero(t, serverRequests.Load(), "missing operation-time credentials must fail before provider transport")
	for _, private := range []string{"credential:semantic", environmentName, "synthetic-secret"} {
		assert.NotContains(t, err.Error(), private)
	}
}

func TestConfigureKitMediaRuntime(t *testing.T) {
	cfg, _ := modelruntimetest.SyntheticLoopbackOpenAIConfig(t, "http://127.0.0.1:12345", "DOCBANK_TEST_MEDIA_KEY")
	p := cfg.EmbeddingProfiles["semantic"]
	p.InputKind = string(document.EmbeddingInputOriginalFile)
	p.Runtime.MaxRequestBytes = 2 << 20
	p.Chunk = config.EmbeddingChunkConfig{}
	p.MaxInputTokens = 0
	var e embedconfig.Embedder
	_, err := toml.Decode(`api = "kit"
base_url = "http://127.0.0.1:12345/v1"
model = "synthetic-model"
dims = 2
fingerprint_salt = "deployment-v1"
batch_size = 8
timeout_seconds = 1
trust_private_network = true`, &e)
	require.NoError(t, err)
	p.Embedder = &e
	contract, err := document.NewModelInputContract(document.ModelInputContractConfig{Profile: document.ModelInputProfileNomic})
	require.NoError(t, err)
	descriptor := config.EmbeddingDescriptor(p, contract)
	final, _, err := modelruntime.FinalizeOpenAIEmbeddingDescriptor(openaicompat.Profile{API: embedconfig.APIKit, Origin: p.Runtime.Endpoint, Descriptor: descriptor, ModelInput: contract, SecretBinding: p.CredentialBinding, DeploymentEpoch: p.Runtime.DeploymentEpoch, RequestTimeout: p.Runtime.RequestTimeout.Std(), MaxBatchItems: p.MaxBatchItems, MaxInputBytes: p.MaxInputBytes, MaxRequestBytes: p.Runtime.MaxRequestBytes, MaxResponseBytes: p.MaxResponseBytes, EgressPolicy: modelruntime.ProviderEgressPolicy(p.Runtime.ProviderEgressConfig)})
	require.NoError(t, err)
	p.DescriptorFingerprint = final.Fingerprint
	cfg.EmbeddingProfiles["semantic"] = p
	require.NoError(t, cfg.Validate())
	_, err = modelruntime.ConfigureEmbeddingRuntimeBundle(cfg)
	require.NoError(t, err)
}
