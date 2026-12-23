package pdfproduction

import (
	"bytes"
	"context"
	"fmt"
	"runtime/debug"
	"testing"

	"github.com/go-pdf/fpdf"
	"github.com/stretchr/testify/require"
	"github.com/tetratelabs/wazero"
	"go.kenn.io/docbank/document/redaction"
	"go.kenn.io/docbank/internal/redactiontest"
)

func benchmarkDenseTextPDF(tb testing.TB, pages int) []byte {
	tb.Helper()
	pdf := fpdf.New("P", "pt", "Letter", "")
	pdf.SetCompression(true)
	for range pages {
		pdf.AddPage()
		pdf.SetFont("Helvetica", "", 10)
		for line := range 55 {
			pdf.Text(54, float64(54+line*12), fmt.Sprintf(
				"Line %02d: Synthetic benchmark text with numbers 0123456789 and punctuation (alpha, beta, gamma).",
				line+1,
			))
		}
	}
	var out bytes.Buffer
	require.NoError(tb, pdf.Output(&out))
	return out.Bytes()
}

type benchmarkRuntimeMode struct {
	name   string
	config func() wazero.RuntimeConfig
}

var benchmarkRuntimeModes = []benchmarkRuntimeMode{
	{name: "compiler", config: wazero.NewRuntimeConfig},
	{name: "interpreter", config: wazero.NewRuntimeConfigInterpreter},
}

func withBenchmarkWazeroMode(b *testing.B, mode benchmarkRuntimeMode) {
	b.Helper()
	prevRuntimeConfig := newWazeroRuntimeConfig
	prevCode, prevLock, prevWarm := wasmCode, wasmCodeLock, wasmCodeWarm.Load()
	cache := wazero.NewCompilationCache()
	b.Cleanup(func() {
		newWazeroRuntimeConfig = prevRuntimeConfig
		wasmCode, wasmCodeLock = prevCode, prevLock
		wasmCodeWarm.Store(prevWarm)
		require.NoError(b, cache.Close(context.WithoutCancel(b.Context())))
		debug.FreeOSMemory()
	})
	newWazeroRuntimeConfig = mode.config
	wasmCodeWarm.Store(false)
	ShareCompiledCode(cache, nil)
}

// BenchmarkPDFiumRender compares warm per-page PDFium rendering in wazero's
// compiler and interpreter modes.
func BenchmarkPDFiumRender(b *testing.B) {
	simplePDF := redactiontest.PDF(b, []string{"synthetic benchmark page"}, "benchmark")
	densePDF := benchmarkDenseTextPDF(b, 1)
	page := redaction.Page{Number: 1, FrameSHA256: digest([]byte("benchmark frame")), Width: 85000, Height: 110000}

	cases := []struct {
		name string
		pdf  []byte
		dpi  int
	}{
		{name: "simple_300dpi", pdf: simplePDF, dpi: 300},
		{name: "dense_text_300dpi", pdf: densePDF, dpi: 300},
		{name: "dense_text_600dpi", pdf: densePDF, dpi: 600},
	}

	for _, tc := range cases {
		recipe, err := QualifiedRecipeForDPI(tc.dpi)
		require.NoError(b, err)
		pdfHash := digest(tc.pdf)
		for _, mode := range benchmarkRuntimeModes {
			b.Run(tc.name+"/"+mode.name, func(b *testing.B) {
				withBenchmarkWazeroMode(b, mode)
				engine, err := NewPDFium(recipe)
				require.NoError(b, err)
				b.Cleanup(func() { require.NoError(b, engine.Close()) })

				staging := b.TempDir()
				source := Source{
					StagingDirectory: staging,
					Reader:           bytes.NewReader(tc.pdf),
					Size:             int64(len(tc.pdf)),
					SHA256:           pdfHash,
				}
				// Warm the compilation cache so the loop measures per-page render time.
				_, err = engine.Render(b.Context(), source, page, recipe)
				require.NoError(b, err)

				b.ReportAllocs()
				for b.Loop() {
					_, err := engine.Render(b.Context(), source, page, recipe)
					require.NoError(b, err)
				}
			})
		}
	}
}

// BenchmarkPDFiumColdRender compares first-page rendering including WASM module
// compilation in wazero's compiler and interpreter modes.
func BenchmarkPDFiumColdRender(b *testing.B) {
	densePDF := benchmarkDenseTextPDF(b, 1)
	pdfHash := digest(densePDF)
	page := redaction.Page{Number: 1, FrameSHA256: digest([]byte("benchmark frame")), Width: 85000, Height: 110000}
	recipe := QualifiedRecipe()

	for _, mode := range benchmarkRuntimeModes {
		b.Run("dense_text_300dpi/"+mode.name, func(b *testing.B) {
			prevRuntimeConfig := newWazeroRuntimeConfig
			prevCode, prevLock, prevWarm := wasmCode, wasmCodeLock, wasmCodeWarm.Load()
			b.Cleanup(func() {
				newWazeroRuntimeConfig = prevRuntimeConfig
				wasmCode, wasmCodeLock = prevCode, prevLock
				wasmCodeWarm.Store(prevWarm)
				debug.FreeOSMemory()
			})
			newWazeroRuntimeConfig = mode.config

			staging := b.TempDir()
			source := Source{
				StagingDirectory: staging,
				Reader:           bytes.NewReader(densePDF),
				Size:             int64(len(densePDF)),
				SHA256:           pdfHash,
			}

			b.ReportAllocs()
			for b.Loop() {
				b.StopTimer()
				cache := wazero.NewCompilationCache()
				wasmCodeWarm.Store(false)
				ShareCompiledCode(cache, nil)
				engine, err := NewPDFium(recipe)
				require.NoError(b, err)
				b.StartTimer()

				_, err = engine.Render(b.Context(), source, page, recipe)
				require.NoError(b, err)

				b.StopTimer()
				require.NoError(b, engine.Close())
				require.NoError(b, cache.Close(b.Context()))
				debug.FreeOSMemory()
				b.StartTimer()
			}
		})
	}
}

// BenchmarkPDFiumReadText compares warm extraction in both runtime modes.
func BenchmarkPDFiumReadText(b *testing.B) {
	for _, tc := range []struct {
		name  string
		pages int
	}{{"dense_text", 1}, {"dense_text_10_pages", 10}} {
		data := benchmarkDenseTextPDF(b, tc.pages)
		for _, mode := range benchmarkRuntimeModes {
			b.Run(tc.name+"/"+mode.name, func(b *testing.B) {
				withBenchmarkWazeroMode(b, mode)
				read := func() {
					for index := 0; index < tc.pages; {
						err := ReadPDFTextPages(b.Context(), data, index, int64(tc.pages), 64<<10, func(PDFTextPage) (int, error) {
							index++
							return 64 << 10, nil
						})
						require.NoError(b, err)
					}
				}
				read()
				b.ReportAllocs()
				for b.Loop() {
					read()
				}
			})
		}
	}
}
