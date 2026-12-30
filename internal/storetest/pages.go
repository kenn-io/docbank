package storetest

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
)

func PageStoreRequest(t *testing.T, s *store.Store) processingstore.PageJobRequest {
	t.Helper()
	node := MustFile(t, s, s.RootID(), "synthetic.pdf", FakeHash("a1"), 123, "application/pdf")
	return processingstore.PageJobRequest{Source: document.PageSource{VersionID: node.CurrentVersionID, SHA256: node.BlobHash, Size: 123}, NodeID: node.ID, Revision: node.Revision, Pages: []int{1, 2}, DPI: 144, RuntimeFingerprint: FakeHash("b1")}
}

func PageStoreFrames(t *testing.T, r processingstore.PageJobRequest) []document.PageFrameV1 {
	t.Helper()
	var frames []document.PageFrameV1
	for page := 1; page <= 2; page++ {
		f, err := document.NewPDFPageFrame(r.Source, page, [4]float64{0, 0, 72, 144}, [4]float64{0, 0, 72, 144}, 0)
		require.NoError(t, err)
		frames = append(frames, f)
	}
	return frames
}

func PageStoreRecipe() document.PageRecipeV1 {
	return document.PageRecipeV1{Contract: document.PageImageContractV1, DPI: 144, Format: "png", RendererIdentity: document.PageRendererIdentity{Executable: "synthetic-renderer", Version: "1.0.0", Options: []string{"crop-visible"}}}
}

func PageStoreImage(t *testing.T, f document.PageFrameV1, r document.PageRecipeV1) document.PageImageV1 {
	t.Helper()
	_, fh, err := document.MarshalPageFrameV1(f)
	require.NoError(t, err)
	_, rh, err := document.MarshalPageRecipeV1(r)
	require.NoError(t, err)
	return document.PageImageV1{Contract: document.PageImageContractV1, Source: f.Source, Page: f.Page, FrameSHA256: fh, RecipeSHA256: rh, SHA256: FakeHash("c1"), Size: 10, Width: 144, Height: 288}
}
