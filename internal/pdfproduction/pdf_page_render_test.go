package pdfproduction

import (
	"bytes"
	"image"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document/media/mediatest"
)

func TestRenderDistinctPDFPages(t *testing.T) {
	data := mediatest.PDFScanPages(2)
	page, first, err := RenderPDFPage(t.Context(), data, 0, 20, 1600)
	require.NoError(t, err)
	require.Equal(t, 2, page.Pages)
	require.Zero(t, page.Characters)
	size, format, err := image.DecodeConfig(bytes.NewReader(first))
	require.NoError(t, err)
	require.Equal(t, "jpeg", format)
	require.LessOrEqual(t, max(size.Width, size.Height), 1600)
	_, second, err := RenderPDFPage(t.Context(), data, 1, 20, 1600)
	require.NoError(t, err)
	require.NotEqual(t, first, second)
	_, _, err = RenderPDFPage(t.Context(), data, 2, 20, 1600)
	require.Error(t, err)
	page, rendered, err := RenderPDFPage(t.Context(), mediatest.PDFTextPages([]string{"words"}, false), 0, 20, 1600)
	require.NoError(t, err)
	require.Positive(t, page.Characters)
	require.Empty(t, rendered)
	page, rendered, err = RenderPDFPage(t.Context(), mediatest.PDFTextPages([]string{"   "}, false), 0, 20, 1600)
	require.NoError(t, err)
	require.Positive(t, page.Characters)
	require.NotEmpty(t, rendered)
}
