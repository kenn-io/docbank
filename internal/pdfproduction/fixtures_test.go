package pdfproduction

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/redaction"
	"go.kenn.io/docbank/internal/canonical"
)

// The must helpers are setup steps that tests share. Each one fails the test when
// its step fails. Call the operation directly when its error is what is checked.

func mustRender(tb testing.TB, target Engine, source Source, page redaction.Page, recipe redaction.Recipe) Raster {
	tb.Helper()
	result, err := target.Render(tb.Context(), source, page, recipe)
	require.NoError(tb, err)
	return result
}

func mustFrameJSON(tb testing.TB, f document.PageFrameV1) string {
	tb.Helper()
	_, result, err := document.MarshalPageFrameV1(f)
	require.NoError(tb, err)
	return result
}

func mustPageFrame(tb testing.TB, source document.PageSource, page int, media [4]float64, crop [4]float64, rotation int) document.PageFrameV1 {
	tb.Helper()
	result, err := document.NewPDFPageFrame(source, page, media, crop, rotation)
	require.NoError(tb, err)
	return result
}

// mustResolve resolves decisions that redact the selected text.
func mustResolve(tb testing.TB, m redaction.TextMap, decisions []redaction.Decision, recipe redaction.Recipe) redaction.Resolved {
	tb.Helper()
	result, err := redaction.Resolve(m, "redact_selected", decisions, recipe)
	require.NoError(tb, err)
	return result
}

func mustCanonical(tb testing.TB, value any) []byte {
	tb.Helper()
	result, err := canonical.Marshal(value)
	require.NoError(tb, err)
	return result
}

func mustBurn(tb testing.TB, r Raster, boxes []redaction.Box, recipe redaction.Recipe) Raster {
	tb.Helper()
	result, err := Burn(r, boxes, recipe)
	require.NoError(tb, err)
	return result
}

func mustPDFium(tb testing.TB, recipe redaction.Recipe) Engine {
	tb.Helper()
	result, err := NewPDFium(recipe)
	require.NoError(tb, err)
	return result
}
