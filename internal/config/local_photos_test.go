package config

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLocalPhotos(t *testing.T) {
	p, d, err := LocalPhotos()
	require.NoError(t, err)
	require.Equal(t, LocalPhotosProfile, p.Embeddings[0].Name)
	require.Equal(t, LocalPhotosModelID, d.Model+"@"+d.ModelRevision)
}
