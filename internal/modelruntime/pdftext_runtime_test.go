package modelruntime_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/modelruntime"
	"go.kenn.io/docbank/internal/modelruntimetest"
	"go.kenn.io/kit/safefileio"
)

func TestPDFTextRuntimeDescriptorAndLimits(t *testing.T) {
	for _, field := range []string{"bytes", "pages"} {
		t.Run(field, func(t *testing.T) {
			cfg := modelruntimetest.PDFTextRuntimeConfig(t)
			require.NoError(t, cfg.Validate())
			_, err := modelruntime.ExecutableProcessingProfiles(cfg, modelruntime.EmbeddingRuntimeBundle{})
			require.NoError(t, err)
			binding := cfg.RenditionProfiles["pdf"]
			switch field {
			case "bytes":
				binding.MaxDocumentBytes--
			case "pages":
				binding.MaxUnits--
			}
			cfg.RenditionProfiles["pdf"] = binding
			profiles, err := modelruntime.ExecutableProcessingProfiles(cfg, modelruntime.EmbeddingRuntimeBundle{})
			require.NoError(t, err)
			require.NotContains(t, profiles, "pdf")
			require.Contains(t, profiles, "private-text", "other profiles keep working")

			outdated, err := modelruntime.OutdatedPDFTextProfiles(cfg)
			require.NoError(t, err)
			binding.DescriptorFingerprint = outdated["pdf"]
			cfg.RenditionProfiles["pdf"] = binding
			profiles, err = modelruntime.ExecutableProcessingProfiles(cfg, modelruntime.EmbeddingRuntimeBundle{})
			require.NoError(t, err)
			require.Contains(t, profiles, "pdf")
			binding.DescriptorID = "pdftext.other"
			cfg.RenditionProfiles["pdf"] = binding
			_, err = modelruntime.ExecutableProcessingProfiles(cfg, modelruntime.EmbeddingRuntimeBundle{})
			require.ErrorContains(t, err, "descriptor differs", "a wrong setting is still an error")
		})
	}
}

func TestPDFTextConfiguredPasswords(t *testing.T) {
	cfg := modelruntimetest.PDFTextRuntimeConfig(t)
	path := filepath.Join(t.TempDir(), "passwords")
	require.NoError(t, os.Chmod(filepath.Dir(path), 0o700))
	file, err := safefileio.CreatePrivateFile(path)
	require.NoError(t, err)
	_, err = file.WriteString("open\n")
	require.NoError(t, err)
	require.NoError(t, file.Close())
	cfg.Media.PDFPasswordsFile = path
	providers, _, err := modelruntime.ConfigureRenditionProviders(cfg)
	require.NoError(t, err)
	provider, ok := providers["pdf"].(interface {
		PDFPasswords() ([]string, bool, error)
	})
	require.True(t, ok)
	passwords, supported, err := provider.PDFPasswords()
	require.NoError(t, err)
	require.True(t, supported)
	require.Equal(t, []string{"open"}, passwords)
}
