package storetest

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
)

type VisualPreviewVerifiedReader struct {
	*bytes.Reader

	VerifyErr error
}

func (r *VisualPreviewVerifiedReader) Close() error { return nil }

func (r *VisualPreviewVerifiedReader) Verified() bool { return r.VerifyErr == nil }

func (r *VisualPreviewVerifiedReader) Verify() error { return r.VerifyErr }

func ReadyVisualPreview(t *testing.T, source, output string, size int64) []byte {
	t.Helper()
	return ReadyVisualPreviewWithRecipe(t, source, output, size, VisualPreviewRecipe())
}

func ReadyVisualPreviewWithRecipe(
	t *testing.T, source, output string, size int64, recipe document.VisualPreviewRecipeV1,
) []byte {
	t.Helper()
	canonical, _, err := document.MarshalVisualPreviewV1(document.VisualPreviewV1{
		ContractVersion: document.VisualPreviewContractV1, SourceSHA256: source,
		Recipe: recipe, State: document.VisualPreviewReady,
		Output: &document.VisualPreviewOutputV1{BlobSHA256: output, Size: size,
			MediaType: "image/jpeg", Width: min(1600, recipe.MaxEdgePixels), Height: min(900, recipe.MaxEdgePixels)},
	})
	require.NoError(t, err)
	return canonical
}

func VisualPreviewRecipe() document.VisualPreviewRecipeV1 {
	return document.VisualPreviewRecipeV1{ContractVersion: document.VisualPreviewContractV1,
		MaxEdgePixels: 2048, OutputMediaType: "image/jpeg", OrientationPolicy: "apply",
		ColorPolicy: "srgb", FramePolicy: "primary", ProcessorFingerprint: FakeHash("51")}
}
