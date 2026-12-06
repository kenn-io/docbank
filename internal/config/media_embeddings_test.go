package config

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/BurntSushi/toml"
	"github.com/stretchr/testify/require"
)

func TestSelectedMediaEmbeddingProfileConfiguration(t *testing.T) {
	t.Parallel()
	cfg := validProcessingConfig()
	var encoded bytes.Buffer
	encoded.WriteString("supplied_media_embedding_profile = \"archive\"\n")
	require.NoError(t, toml.NewEncoder(&encoded).Encode(map[string]any{"rendition_profiles": cfg.RenditionProfiles, "embedding_profiles": cfg.EmbeddingProfiles, "retrieval_profiles": cfg.RetrievalProfiles, "processing_profiles": cfg.ProcessingProfiles}))
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "config.toml"), encoded.Bytes(), 0o600))
	loaded, err := Load(root)
	require.NoError(t, err)
	require.Equal(t, "archive", loaded.SuppliedMediaEmbeddingProfile)
	require.NoError(t, loaded.Validate())
}

func TestValidateSuppliedMediaEmbeddingProfile(t *testing.T) {
	t.Parallel()
	t.Run("accepts managed local-text before projection", func(t *testing.T) {
		cfg := validProcessingConfig()
		cfg.SuppliedMediaEmbeddingProfile = LocalTextProfile
		require.NoError(t, cfg.Validate())
	})
	t.Run("rejects surrounding whitespace", func(t *testing.T) {
		cfg := validProcessingConfig()
		cfg.SuppliedMediaEmbeddingProfile = " archive "
		require.ErrorContains(t, cfg.Validate(), "whitespace")
	})
	t.Run("rejects built-in profile names", func(t *testing.T) {
		for _, builtin := range []string{"supplied-transcript", "supplied-captions", "pdf-text", LocalFacesProfile} {
			cfg := validProcessingConfig()
			cfg.SuppliedMediaEmbeddingProfile = builtin
			require.ErrorContains(t, cfg.Validate(), "built-in")
		}
	})
	t.Run("rejects unknown profile", func(t *testing.T) {
		cfg := validProcessingConfig()
		cfg.SuppliedMediaEmbeddingProfile = "nonexistent"
		require.ErrorContains(t, cfg.Validate(), "supplied_media_embedding_profile")
	})
	t.Run("rejects profile without embeddings", func(t *testing.T) {
		cfg := validProcessingConfig()
		profile := cfg.ProcessingProfiles["archive"]
		profile.Embeddings = nil
		cfg.ProcessingProfiles["lexical_only"] = profile
		cfg.SuppliedMediaEmbeddingProfile = "lexical_only"
		require.ErrorContains(t, cfg.Validate(), "no embedding bindings")
	})
	t.Run("rejects non-rendition_chunk bindings", func(t *testing.T) {
		cfg := validProcessingConfig()
		embedding := cfg.EmbeddingProfiles["semantic"]
		embedding.InputKind = "original_file"
		embedding.Chunk = EmbeddingChunkConfig{}
		embedding.MaxInputTokens = 0
		cfg.EmbeddingProfiles["original"] = embedding
		profile := cfg.ProcessingProfiles["archive"]
		profile.Embeddings = []string{"original"}
		cfg.ProcessingProfiles["original_only"] = profile
		cfg.SuppliedMediaEmbeddingProfile = "original_only"
		require.ErrorContains(t, cfg.Validate(), "rendition_chunk")
	})
}
