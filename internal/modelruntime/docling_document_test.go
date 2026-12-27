package modelruntime_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/docling"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/modelruntime"
	"go.kenn.io/docbank/internal/modelruntimetest"
)

func TestExecutableProcessingProfilesRegistersDoclingDocument(t *testing.T) {
	cfg, descriptor := modelruntimetest.DoclingDocumentProcessingConfig(t, "http://127.0.0.1:5001")
	require.NoError(t, cfg.Validate())
	profiles, err := modelruntime.ExecutableProcessingProfiles(cfg, modelruntime.EmbeddingRuntimeBundle{})
	require.NoError(t, err)
	require.Equal(t, descriptor, profiles["documents"].RenditionProvider.Descriptor())
	disclosure := profiles["documents"].RenditionDisclosure
	require.Equal(t, config.DoclingDocumentAdapterContract, disclosure.ImmediateProcessor)
	require.Equal(t, descriptor.ID, disclosure.UltimateProcessor)
	require.Equal(t, cfg.RenditionProfiles["documents"].Runtime.Endpoint, disclosure.Endpoint)
}

func TestExternalRenditionRuntimeAuthority(t *testing.T) {
	for _, adapter := range []struct {
		name      string
		configure func(*testing.T) (config.Config, document.RenditionDescriptor)
	}{
		{"Docling", func(t *testing.T) (config.Config, document.RenditionDescriptor) {
			t.Helper()
			return modelruntimetest.DoclingDocumentProcessingConfig(t, "http://127.0.0.1:5001")
		}},
		{"Mistral", modelruntimetest.MistralOCRProcessingConfig},
	} {
		t.Run(adapter.name, func(t *testing.T) {
			for _, test := range []struct {
				name   string
				mutate func(*config.Config)
				want   string
			}{
				{"descriptor drift", func(cfg *config.Config) {
					p := cfg.RenditionProfiles["documents"]
					p.DescriptorFingerprint = strings.Repeat("0", 64)
					cfg.RenditionProfiles["documents"] = p
				}, "expected descriptor_fingerprint"},
				{"descriptor ID drift", func(cfg *config.Config) {
					p := cfg.RenditionProfiles["documents"]
					p.DescriptorID = "other.provider"
					if adapter.name == "Mistral" {
						p.DescriptorFingerprint = strings.Repeat("0", 64)
					}
					cfg.RenditionProfiles["documents"] = p
				}, "expected descriptor_id"},
			} {
				t.Run(test.name, func(t *testing.T) {
					cfg, _ := adapter.configure(t)
					test.mutate(&cfg)
					_, err := modelruntime.ExecutableProcessingProfiles(cfg, modelruntime.EmbeddingRuntimeBundle{})
					require.ErrorContains(t, err, test.want)
				})
			}
			if adapter.name == "Mistral" {
				t.Run("reuse", func(t *testing.T) {
					cfg, _ := modelruntimetest.MistralOCRProcessingConfig(t)
					other := cfg.RenditionProfiles["documents"]
					runtime := *other.Runtime
					other.Runtime = &runtime
					manifest, err := os.ReadFile(runtime.CapabilityManifest)
					require.NoError(t, err)
					runtime.CapabilityManifest = filepath.Join(t.TempDir(), "other.json")
					require.NoError(t, os.WriteFile(runtime.CapabilityManifest, manifest, 0600))
					cfg.RenditionProfiles["other"] = other
					processing := cfg.ProcessingProfiles["documents"]
					processing.Rendition = "other"
					cfg.ProcessingProfiles["other"] = processing
					profiles, err := modelruntime.ExecutableProcessingProfiles(cfg, modelruntime.EmbeddingRuntimeBundle{})
					require.NoError(t, err)
					require.Same(t, profiles["documents"].RenditionProvider, profiles["other"].RenditionProvider)
				})
				return
			}
			for _, test := range []struct {
				name   string
				mutate func(*config.Config)
				want   string
			}{
				{"deployment drift", func(cfg *config.Config) {
					p := cfg.RenditionProfiles["documents"]
					p.DeploymentFingerprint = strings.Repeat("0", 64)
					cfg.RenditionProfiles["documents"] = p
				}, "disclosure fingerprint"},
				{"missing binding", func(cfg *config.Config) { cfg.CredentialBindings = nil }, "credential binding"},
			} {
				t.Run(test.name, func(t *testing.T) {
					cfg, _ := adapter.configure(t)
					test.mutate(&cfg)
					_, err := modelruntime.ExecutableProcessingProfiles(cfg, modelruntime.EmbeddingRuntimeBundle{})
					require.ErrorContains(t, err, test.want)
				})
			}
			t.Run("staged runtime", func(t *testing.T) {
				cfg, _ := adapter.configure(t)
				cfg.ProcessingProfiles = nil
				profiles, err := modelruntime.ExecutableProcessingProfiles(cfg, modelruntime.EmbeddingRuntimeBundle{})
				require.NoError(t, err)
				require.Empty(t, profiles)
			})
			t.Run("reuse and conflict", func(t *testing.T) {
				cfg, _ := adapter.configure(t)
				cfg.RenditionProfiles["copy"] = cfg.RenditionProfiles["documents"]
				second := cfg.ProcessingProfiles["documents"]
				second.Rendition = "copy"
				second.MaxDocumentChars--
				cfg.ProcessingProfiles["copy"] = second
				profiles, err := modelruntime.ExecutableProcessingProfiles(cfg, modelruntime.EmbeddingRuntimeBundle{})
				require.NoError(t, err)
				require.Same(t, profiles["documents"].RenditionProvider, profiles["copy"].RenditionProvider)
				p := cfg.RenditionProfiles["copy"]
				p.Runtime = new(*p.Runtime)
				p.Runtime.RequestTimeout = config.Duration(2 * time.Second)
				cfg.RenditionProfiles["copy"] = p
				_, err = modelruntime.ExecutableProcessingProfiles(cfg, modelruntime.EmbeddingRuntimeBundle{})
				require.ErrorContains(t, err, "conflicts with another profile")
			})
		})
	}
}

func TestDoclingDocumentRuntimeBounds(t *testing.T) {
	for _, test := range []struct {
		name   string
		mutate func(*config.Config)
		want   string
	}{
		{"endpoint drift", func(cfg *config.Config) {
			cfg.RenditionProfiles["documents"].Runtime.Endpoint = "http://127.0.0.2:5001"
		}, "disclosure fingerprint"},
		{"upload limit", func(cfg *config.Config) {
			p := cfg.RenditionProfiles["documents"]
			p.MaxDocumentBytes = docling.MaxDocumentBytes + 1
			cfg.RenditionProfiles["documents"] = p
		}, "execution bounds"},
		{"response limit", func(cfg *config.Config) {
			p := cfg.RenditionProfiles["documents"]
			p.MaxResponseBytes = docling.MaxResponseBytes + 1
			cfg.RenditionProfiles["documents"] = p
		}, "execution bounds"},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg, _ := modelruntimetest.DoclingDocumentProcessingConfig(t, "http://127.0.0.1:5001")
			test.mutate(&cfg)
			_, err := modelruntime.ExecutableProcessingProfiles(cfg, modelruntime.EmbeddingRuntimeBundle{})
			require.ErrorContains(t, err, test.want)
		})
	}
}
