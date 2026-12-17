package document_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/kit/embedclient"
	"go.kenn.io/kit/embedconfig"
	"go.kenn.io/kit/kennembed/embedserver"
)

type localPhotoBackend struct{ inputs []embedclient.Input }

func (b *localPhotoBackend) Encode(_ context.Context, _ int, inputs []embedclient.Input) ([][]float32, error) {
	b.inputs = append(b.inputs, inputs...)
	result := make([][]float32, len(inputs))
	for i := range result {
		result[i] = make([]float32, 768)
		result[i][0] = 1
	}
	return result, nil
}

func TestLocalPhotoProvider(t *testing.T) {
	_, descriptor, err := config.LocalPhotos()
	require.NoError(t, err)
	backend := &localPhotoBackend{}
	server := httptest.NewServer(embedserver.Handler(backend, []string{config.LocalPhotosModelID}))
	t.Cleanup(server.Close)
	provider, err := document.NewLocalPhotoProvider(descriptor, func(context.Context) (string, error) { return server.URL, nil })
	require.NoError(t, err)
	auth := testEmbeddingAuthorization(descriptor)
	data := []byte("synthetic jpeg")
	metadata := testEmbeddingUploadMetadata(int64(len(data)))
	metadata.MediaFamily, metadata.MediaType, metadata.InputKind = "image", "image/jpeg", document.RenditionInputDerivedUpload
	metadata.SHA256 = fmt.Sprintf("%x", sha256.Sum256(data))
	upload := &trackingEmbeddingUpload{Reader: bytes.NewReader(data), metadata: metadata}
	_, err = provider.Embed(t.Context(), []document.EmbeddingInput{{Key: "image", Role: document.EmbeddingRoleDocument, Kind: document.EmbeddingInputImage, Source: upload}}, auth)
	require.NoError(t, err)
	_, err = provider.Embed(t.Context(), []document.EmbeddingInput{{Key: "query", Role: document.EmbeddingRoleQuery, Kind: document.EmbeddingInputQueryText, Text: "dog"}}, auth)
	require.NoError(t, err)
	require.Equal(t, []embedclient.Input{{Role: embedconfig.RoleDocument, MediaType: "image/jpeg", Data: data}, {Role: embedconfig.RoleQuery, Text: "search_query: dog"}}, backend.inputs)
}

func TestLocalPhotoProviderServerError(t *testing.T) {
	_, descriptor, err := config.LocalPhotos()
	require.NoError(t, err)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	t.Cleanup(server.Close)
	provider, err := document.NewLocalPhotoProvider(descriptor, func(context.Context) (string, error) { return server.URL, nil })
	require.NoError(t, err)
	_, err = provider.Embed(t.Context(), []document.EmbeddingInput{{Key: "query", Role: document.EmbeddingRoleQuery, Kind: document.EmbeddingInputQueryText, Text: "dog"}}, testEmbeddingAuthorization(descriptor))
	require.Error(t, err)
}

func TestLocalPhotoProviderRejectsDifferentModel(t *testing.T) {
	_, descriptor, err := config.LocalPhotos()
	require.NoError(t, err)
	descriptor.ModelRevision = "other"
	_, err = document.NewLocalPhotoProvider(descriptor, func(context.Context) (string, error) { return "http://127.0.0.1", nil })
	require.Error(t, err)
}
