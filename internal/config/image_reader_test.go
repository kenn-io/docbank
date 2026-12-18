package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func imageReader() ImageReaderConfig {
	return ImageReaderConfig{Manager: "Example", Provider: "Provider", Model: "model-a",
		Endpoint: "http://127.0.0.1:4100", CredentialEnv: "DOCBANK_IMAGE_READER_KEY"}
}

func TestImageReaderConfigValidation(t *testing.T) {
	for name, edit := range map[string]func(*ImageReaderConfig){
		"localhost":        func(r *ImageReaderConfig) { r.Endpoint = "http://localhost:4100" },
		"loopback range":   func(r *ImageReaderConfig) { r.Endpoint = "http://127.4.5.6:4100" },
		"ipv6 loopback":    func(r *ImageReaderConfig) { r.Endpoint = "http://[::1]:4100" },
		"lan address":      func(r *ImageReaderConfig) { r.Endpoint = "http://192.168.1.20:4100" },
		"hostname":         func(r *ImageReaderConfig) { r.Endpoint = "http://reader.example.com:4100" },
		"https":            func(r *ImageReaderConfig) { r.Endpoint = "https://127.0.0.1:4100" },
		"endpoint path":    func(r *ImageReaderConfig) { r.Endpoint = "http://127.0.0.1:4100/v1" },
		"variable name":    func(r *ImageReaderConfig) { r.CredentialEnv = "not a name" },
		"missing model":    func(r *ImageReaderConfig) { r.Model = "" },
		"control in label": func(r *ImageReaderConfig) { r.Manager = "Exa\nmple" },
	} {
		t.Run(name, func(t *testing.T) {
			reader := imageReader()
			edit(&reader)
			cfg := Default()
			cfg.ImageReader = &reader
			require.NoError(t, cfg.Validate())
			_, err := Default().WithImageReader(reader)
			switch name {
			case "localhost", "loopback range", "ipv6 loopback":
				require.NoError(t, err)
			default:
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
	cfg, err := own.WithImageReader(imageReader())
	require.NoError(t, err)
	require.Equal(t, 5, cfg.RetrievalProfiles["image-reader"].LexicalLimit)

	for section, add := range map[string]func(*Config){
		"credential_bindings": func(c *Config) { c.CredentialBindings[ImageReaderProfile] = CredentialBindingConfig{} },
		"rendition_profiles":  func(c *Config) { c.RenditionProfiles[ImageReaderProfile] = RenditionProfileConfig{} },
		"retrieval_profiles":  func(c *Config) { c.RetrievalProfiles[ImageReaderProfile] = RetrievalProfileConfig{} },
		"processing_profiles": func(c *Config) { c.ProcessingProfiles[ImageReaderProfile] = ProcessingProfileConfig{} },
	} {
		t.Run(section, func(t *testing.T) {
			cfg := Default()
			add(&cfg)
			before := len(cfg.CredentialBindings) + len(cfg.RenditionProfiles) + len(cfg.RetrievalProfiles) + len(cfg.ProcessingProfiles)
			_, err := cfg.WithImageReader(imageReader())
			require.ErrorContains(t, err, ImageReaderProfile)
			require.Equal(t, before, len(cfg.CredentialBindings)+len(cfg.RenditionProfiles)+len(cfg.RetrievalProfiles)+len(cfg.ProcessingProfiles))
		})
	}
}

func TestWithImageReaderSkipsCopiedDisclosure(t *testing.T) {
	managed, err := Default().WithImageReader(imageReader())
	require.NoError(t, err)
	user := Default()
	profile := managed.RenditionProfiles[ImageReaderProfile]
	profile.DeploymentFingerprint = "different deployment"
	profile.DisclosureFingerprint = "different disclosure"
	user.RenditionProfiles["mine"] = profile
	before := user.RenditionProfiles["mine"]
	result, err := user.WithImageReader(imageReader())
	require.ErrorContains(t, err, "mine")
	require.Equal(t, before, result.RenditionProfiles["mine"])
	require.Len(t, result.RenditionProfiles, 1)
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
