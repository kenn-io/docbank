package config

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/BurntSushi/toml"
	"github.com/stretchr/testify/require"
)

func TestLocalPhotos(t *testing.T) {
	p, d, err := LocalPhotos()
	require.NoError(t, err)
	require.Equal(t, "local-photos", p.Embeddings[0].Name)
	require.Equal(t, LocalPhotosModelID, d.Model+"@"+d.ModelRevision)
}

func TestLocalPhotosUserProfileIsPreserved(t *testing.T) {
	cfg := validProcessingConfig()
	cfg.ProcessingProfiles["local-photos"] = cfg.ProcessingProfiles["archive"]
	delete(cfg.ProcessingProfiles, "archive")
	var encoded bytes.Buffer
	encoded.WriteString("supplied_media_embedding_profile = \"local-photos\"\n")
	require.NoError(t, toml.NewEncoder(&encoded).Encode(map[string]any{"rendition_profiles": cfg.RenditionProfiles, "embedding_profiles": cfg.EmbeddingProfiles, "retrieval_profiles": cfg.RetrievalProfiles, "processing_profiles": cfg.ProcessingProfiles}))
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "config.toml"), encoded.Bytes(), 0o600))
	loaded, err := Load(root)
	require.NoError(t, err)
	require.NoError(t, loaded.Validate())
	require.Equal(t, cfg.ProcessingProfiles["local-photos"], loaded.ProcessingProfiles["local-photos"])
	userProfile, err := loaded.ProcessingProfile("local-photos")
	require.NoError(t, err)
	builtin, _, err := LocalPhotos()
	require.NoError(t, err)
	require.NotEqual(t, builtin, userProfile.Document)
	require.NotEqual(t, "local-photos", LocalPhotosProfile)
}
