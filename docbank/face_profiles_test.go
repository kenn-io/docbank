package docbank_test

import (
	"context"
	"encoding/json/v2"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/docbank"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/plaintext"
	"go.kenn.io/docbank/internal/config"
)

func TestEmbeddedFaceProfilesRequireDedicatedSetup(t *testing.T) {
	t.Parallel()
	for _, mixed := range []bool{false, true} {
		t.Run(map[bool]string{false: "renamed", true: "mixed"}[mixed], func(t *testing.T) {
			t.Parallel()
			profile, descriptor, err := config.LocalFaces()
			require.NoError(t, err)
			provider, err := document.NewLocalFaceProvider(descriptor, func(context.Context) (string, error) {
				t.Error("refused file requests must not start the provider")
				return "", errors.New("unexpected provider start")
			})
			require.NoError(t, err)
			supplied := docbank.ProcessingProfileConfig{Profile: profile, EmbeddingProviders: map[string]document.EmbeddingProvider{config.LocalFacesProfile: provider}}
			if mixed {
				renderer, err := plaintext.New(plaintext.Profile{MaxDocumentBytes: 1 << 20})
				require.NoError(t, err)
				supplied.Profile = embeddedProcessingProfile(t, renderer.Descriptor())
				supplied.Profile.Embeddings = profile.Embeddings
				supplied.RenditionProvider = renderer
			}
			vault := docbank.OpenTestVault(t, docbank.Config{Root: t.TempDir(), Processing: docbank.ProcessingOptions{Profiles: map[string]docbank.ProcessingProfileConfig{"custom-faces": supplied}}})
			receipt, err := vault.Put(t.Context(), "/photo.jpg", strings.NewReader("synthetic photo"), docbank.PutOptions{MediaType: "image/jpeg"})
			require.NoError(t, err)
			request := docbank.ProcessingPlanRequest{Selector: docbank.ProcessingSelector{NodeID: receipt.Node.ID, ContentVersionID: receipt.Version.ID, Profile: "custom-faces"}}
			_, err = vault.PlanProcessing(t.Context(), request)
			require.ErrorIs(t, err, docbank.ErrProcessingProfileUnavailable)
		})
	}
}

func TestEmbeddedPhotoPlanDisclosesVaultScope(t *testing.T) {
	t.Parallel()
	profile, descriptor, err := config.LocalPhotos()
	require.NoError(t, err)
	provider, err := document.NewLocalPhotoProvider(descriptor, func(context.Context) (string, error) {
		t.Error("planning must not start the provider")
		return "", errors.New("unexpected provider start")
	})
	require.NoError(t, err)
	vault := docbank.OpenTestVault(t, docbank.Config{Root: t.TempDir(), Processing: docbank.ProcessingOptions{
		Profiles: map[string]docbank.ProcessingProfileConfig{"photos": {
			Profile: profile, EmbeddingProviders: map[string]document.EmbeddingProvider{"local-photos": provider},
		}},
	}})
	receipt, err := vault.Put(t.Context(), "/photo.jpg", strings.NewReader("synthetic photo"), docbank.PutOptions{MediaType: "image/jpeg"})
	require.NoError(t, err)
	plan, err := vault.PlanProcessing(t.Context(), docbank.ProcessingPlanRequest{Selector: docbank.ProcessingSelector{
		NodeID: receipt.Node.ID, ContentVersionID: receipt.Version.ID, Profile: "photos",
	}})
	require.NoError(t, err)
	data, err := json.Marshal(plan.Estimate)
	require.NoError(t, err)
	require.Contains(t, string(data), "queues eligible photos throughout this vault")
}
