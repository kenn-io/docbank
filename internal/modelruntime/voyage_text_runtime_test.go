package modelruntime_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document/voyage"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/modelruntime"
	"go.kenn.io/docbank/internal/modelruntimetest"
)

func TestConfigureVoyageRetainedTextRuntime(t *testing.T) {
	cfg, profile := modelruntimetest.VoyageTextRuntimeConfig(t)
	bundle, err := modelruntime.ConfigureEmbeddingRuntimeBundle(cfg)
	require.NoError(t, err)
	descriptor := bundle.Providers["voyage-text"].Descriptor()
	assert.True(t, descriptor.SupportsTextQuery)
	assert.Equal(t, profile.DescriptorFingerprint, descriptor.Fingerprint)

	profiles, err := modelruntime.ExecutableProcessingProfiles(cfg, bundle)
	require.NoError(t, err)
	require.Contains(t, profiles, "private-text", "a configured Voyage text binding must produce an executable processing profile")
	configured := profiles["private-text"]
	assert.Same(t, bundle.Providers["voyage-text"], configured.EmbeddingProviders["voyage-text"])
	require.NotNil(t, configured.Tokenizers["voyage-text"])
	disclosure := configured.EmbeddingDisclosures["voyage-text"]
	assert.Equal(t, modelruntime.VoyageEmbeddingAdapter, disclosure.ImmediateProcessor)
	assert.Equal(t, voyage.EmbeddingProviderID, disclosure.UltimateProcessor)
	assert.Equal(t, voyage.DefaultEndpoint, disclosure.Endpoint)
	assert.Equal(t, "synthetic-epoch-v1", disclosure.Deployment)
	assert.Equal(t, "synthetic-epoch-v1", disclosure.ModelRevision)
}

func TestVoyageTextRuntimeConfigRejectsUnpinnedAuthority(t *testing.T) {
	for _, test := range []struct {
		name   string
		mutate func(*config.EmbeddingRuntimeConfig)
		want   string
	}{
		{"missing epoch", func(r *config.EmbeddingRuntimeConfig) { r.DeploymentEpoch = "" }, "requires a matching deployment epoch"},
		{"epoch drift", func(r *config.EmbeddingRuntimeConfig) { r.DeploymentEpoch = "other" }, "requires a matching deployment epoch"},
		{"manifest", func(r *config.EmbeddingRuntimeConfig) { r.CapabilityManifest = "/synthetic/manifest.json" }, "no capability manifest"},
		{"revision header", func(r *config.EmbeddingRuntimeConfig) { r.ProviderRevisionHeader = "X-Revision" }, "Voyage runtime authority is invalid"},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg, profile := modelruntimetest.VoyageTextRuntimeConfig(t)
			runtime := *profile.Runtime
			test.mutate(&runtime)
			profile.Runtime = &runtime
			cfg.EmbeddingProfiles["voyage-text"] = profile
			require.ErrorContains(t, cfg.Validate(), test.want)
		})
	}
}
