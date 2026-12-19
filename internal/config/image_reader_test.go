package config

import (
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func imageReader() ImageReaderConfig {
	return ImageReaderConfig{Manager: "Example", Provider: "Provider", Model: "model-a",
		Endpoint: "http://127.0.0.1:4100", CredentialEnv: "DOCBANK_IMAGE_READER_KEY"}
}

func TestWithPDFReaderFindsProcessingByRendition(t *testing.T) {
	cfg, err := Default().WithImageReader(imageReader())
	require.NoError(t, err)
	cfg.ProcessingProfiles["photo-processing"] = cfg.ProcessingProfiles[ImageReaderProfile]
	photo := cfg.ProcessingProfiles["photo-processing"]
	photo.Embeddings = []string{"existing"}
	cfg.ProcessingProfiles["photo-processing"] = photo
	delete(cfg.ProcessingProfiles, ImageReaderProfile)
	derived, err := cfg.WithPDFReader(ImageReaderProfile)
	require.NoError(t, err)
	delete(derived.ProcessingProfiles, "photo-processing")
	validPhoto := photo
	validPhoto.Embeddings = nil
	derived.ProcessingProfiles["photo-processing"] = validPhoto
	require.NoError(t, derived.Validate())
	require.Empty(t, derived.ProcessingProfiles[ImageReaderProfile+"-pdf-pages"].Embeddings)
	require.Equal(t, []string{"existing"}, cfg.ProcessingProfiles["photo-processing"].Embeddings)
	require.Equal(t, cfg.ProcessingProfiles["photo-processing"].TrustBoundary, derived.ProcessingProfiles[ImageReaderProfile+"-pdf-pages"].TrustBoundary)
}

func TestWithPDFReaderRejectsLongDerivedName(t *testing.T) {
	name := strings.Repeat("a", 60)
	cfg, err := Default().WithImageReader(imageReader())
	require.NoError(t, err)
	cfg.RenditionProfiles[name] = cfg.RenditionProfiles[ImageReaderProfile]
	processing := cfg.ProcessingProfiles[ImageReaderProfile]
	processing.Rendition = name
	cfg.ProcessingProfiles[name] = processing
	_, err = cfg.WithPDFReader(name)
	require.Error(t, err)
}

func TestImageReaderConfigValidation(t *testing.T) {
	tokenPath := filepath.Join(t.TempDir(), "token")
	for name, tc := range map[string]struct {
		edit  func(*ImageReaderConfig)
		valid bool
	}{
		"localhost":        {func(r *ImageReaderConfig) { r.Endpoint = "http://localhost:4100" }, true},
		"loopback range":   {func(r *ImageReaderConfig) { r.Endpoint = "http://127.4.5.6:4100" }, true},
		"ipv6 loopback":    {func(r *ImageReaderConfig) { r.Endpoint = "http://[::1]:4100" }, true},
		"lan address":      {func(r *ImageReaderConfig) { r.Endpoint = "http://192.168.1.20:4100" }, false},
		"hostname":         {func(r *ImageReaderConfig) { r.Endpoint = "http://reader.example.com:4100" }, false},
		"https":            {func(r *ImageReaderConfig) { r.Endpoint = "https://127.0.0.1:4100" }, false},
		"endpoint path":    {func(r *ImageReaderConfig) { r.Endpoint = "http://127.0.0.1:4100/v1" }, false},
		"relative file":    {func(r *ImageReaderConfig) { r.CredentialEnv = ""; r.CredentialFile = "relative" }, false},
		"both credentials": {func(r *ImageReaderConfig) { r.CredentialFile = tokenPath }, false},
		"file":             {func(r *ImageReaderConfig) { r.CredentialEnv = ""; r.CredentialFile = tokenPath }, true},
		"variable name":    {func(r *ImageReaderConfig) { r.CredentialEnv = "not a name" }, false},
		"missing model":    {func(r *ImageReaderConfig) { r.Model = "" }, false},
		"control in label": {func(r *ImageReaderConfig) { r.Manager = "Exa\nmple" }, false},
	} {
		t.Run(name, func(t *testing.T) {
			reader := imageReader()
			tc.edit(&reader)
			_, err := Default().WithImageReader(reader)
			if tc.valid {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}
}

func TestWithImageReaderBuildsValidProfiles(t *testing.T) {
	reader := imageReader()
	cfg, err := Default().WithImageReader(reader)
	require.NoError(t, err)
	require.NoError(t, cfg.Validate())
	require.Equal(t, "DOCBANK_IMAGE_READER_KEY", cfg.CredentialBindings[ImageReaderProfile].EnvironmentVariable)
	require.Equal(t, []string{"127.0.0.0/8", "::1/128"}, cfg.RenditionProfiles[ImageReaderProfile].Runtime.AllowedCIDRs)
	for name := range cfg.ProcessingProfiles {
		require.NoError(t, validateProfileName(name, "test"))
	}
	reader.Model = "model-b"
	changed, err := Default().WithImageReader(reader)
	require.NoError(t, err)
	require.NotEqual(t, cfg.RenditionProfiles[ImageReaderProfile].DisclosureFingerprint, changed.RenditionProfiles[ImageReaderProfile].DisclosureFingerprint)
	require.NotEqual(t, cfg.ProcessingProfiles[ImageReaderProfile].ConsentFingerprint, changed.ProcessingProfiles[ImageReaderProfile].ConsentFingerprint)
}

func TestWithImageReaderLeavesUserEntriesAlone(t *testing.T) {
	// A user profile named "image-reader" is the user's own and doesn't block the reader.
	own := Default()
	own.RetrievalProfiles["image-reader"] = RetrievalProfileConfig{LexicalLimit: 5, VectorLimit: 5}
	credentials := maps.Clone(own.CredentialBindings)
	renditions := maps.Clone(own.RenditionProfiles)
	retrievals := maps.Clone(own.RetrievalProfiles)
	processing := maps.Clone(own.ProcessingProfiles)
	cfg, err := own.WithImageReader(imageReader())
	require.NoError(t, err)
	require.Equal(t, 5, cfg.RetrievalProfiles["image-reader"].LexicalLimit)

	require.Equal(t, credentials, own.CredentialBindings)
	require.Equal(t, renditions, own.RenditionProfiles)
	require.Equal(t, retrievals, own.RetrievalProfiles)
	require.Equal(t, processing, own.ProcessingProfiles)

	for section, add := range map[string]func(*Config){
		"credential_bindings": func(c *Config) { c.CredentialBindings[ImageReaderProfile] = CredentialBindingConfig{} },
		"rendition_profiles":  func(c *Config) { c.RenditionProfiles[ImageReaderProfile] = RenditionProfileConfig{} },
		"retrieval_profiles":  func(c *Config) { c.RetrievalProfiles[ImageReaderProfile] = RetrievalProfileConfig{} },
		"processing_profiles": func(c *Config) { c.ProcessingProfiles[ImageReaderProfile] = ProcessingProfileConfig{} },
	} {
		t.Run(section, func(t *testing.T) {
			cfg := Default()
			add(&cfg)
			_, err := cfg.WithImageReader(imageReader())
			require.ErrorContains(t, err, ImageReaderProfile)
		})
	}
}

func TestImageReaderTableLoads(t *testing.T) {
	root := t.TempDir()
	writeImageReaderTOML(t, root, "[image_reader]\nmanager = \"Example\"\nprovider = \"Provider\"\nmodel = \"m\"\nendpoint = \"http://127.0.0.1:4100\"\ncredential_env = \"K\"\n")
	cfg, err := Load(root)
	require.NoError(t, err)
	require.Equal(t, "Example", cfg.ImageReader.Manager)
	writeImageReaderTOML(t, root, "[image_reader]\nmanager = \"Example\"\ntoken = \"x\"\n")
	_, err = Load(root)
	require.ErrorContains(t, err, "unknown key")
}

func writeImageReaderTOML(t *testing.T, root, body string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(root, "config.toml"), []byte(body), 0o600))
}

func TestWithPDFReader(t *testing.T) {
	for _, timeout := range []Duration{Duration(time.Second), Duration(2 * time.Minute)} {
		t.Run(time.Duration(timeout).String(), func(t *testing.T) {
			cfg, err := Default().WithImageReader(imageReader())
			require.NoError(t, err)
			cfg.RenditionProfiles[ImageReaderProfile].Runtime.RequestTimeout = timeout
			derived, err := cfg.WithPDFReader(ImageReaderProfile)
			require.NoError(t, err)
			require.Equal(t, max(timeout, Duration(25*time.Second)), derived.RenditionProfiles[ImageReaderProfile+"-pdf-pages"].Runtime.RequestTimeout)
			require.NoError(t, derived.Validate())
			name := ImageReaderProfile + "-pdf-pages"
			require.Equal(t, cfg.RenditionProfiles[ImageReaderProfile].CredentialBinding, derived.RenditionProfiles[name].CredentialBinding)
			require.NotEqual(t, cfg.ProcessingProfiles[ImageReaderProfile].ConsentFingerprint, derived.ProcessingProfiles[name].ConsentFingerprint)
			require.Equal(t, 524288, derived.ProcessingProfiles[name].MaxDocumentChars)
			require.True(t, derived.ProcessingProfiles[name].RetainSanitizedMarkdown)
			_, err = derived.WithPDFReader(ImageReaderProfile)
			require.ErrorContains(t, err, "already defined")
		})
	}
}
