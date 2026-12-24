package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/internal/config"
)

func TestEmbeddingGemma2UnsupportedKitSettingsAreRejected(t *testing.T) {
	for _, key := range []string{"document_prefix", "document_suffix", "query_prefix", "query_suffix", "request_dimensions"} {
		t.Run(key, func(t *testing.T) {
			root := t.TempDir()
			value := `"synthetic: "`
			if key == "request_dimensions" {
				value = "true"
			}
			text := "[embedding_profiles.semantic.embedder]\n" + key + " = " + value + "\n"
			require.NoError(t, os.WriteFile(filepath.Join(root, "config.toml"), []byte(text), 0o600))
			_, err := config.Load(root)
			require.ErrorContains(t, err, "not supported")
			require.ErrorContains(t, err, key)
		})
	}
}

func TestEmbeddingGemma2RecipeMatchesGuide(t *testing.T) {
	fragment, err := os.ReadFile(filepath.Join("testdata", "embeddinggemma2.toml"))
	require.NoError(t, err)
	guide, err := os.ReadFile(filepath.Join("..", "..", "docs", "configuration.md"))
	require.NoError(t, err)
	guideText := strings.ReplaceAll(string(guide), "\r\n", "\n")
	fragmentText := strings.ReplaceAll(string(fragment), "\r\n", "\n")
	assert.Contains(t, guideText, "```toml\n"+strings.TrimSpace(fragmentText)+"\n```", "the documented fragment must match the exercised recipe")
}
