package pdfproduction

import (
	"bytes"
	"compress/zlib"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"hash/crc32"
	"image"
	"image/color"
	"image/png"
	"io"
	"math"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/klippa-app/go-pdfium"
	"github.com/klippa-app/go-pdfium/requests"
	"github.com/shirou/gopsutil/v4/process"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/document/media/mediatest"
	"go.kenn.io/docbank/document/redaction"
	"go.kenn.io/docbank/internal/canonical"
	"go.kenn.io/docbank/internal/redactiontest"
)

func verificationFor(tb testing.TB,
	pages []PageArtifact) VerificationInput {
	tb.Helper()
	input := VerificationInput{StagingDirectory: tb.TempDir()}
	for _, p := range pages {
		input.Pages = append(input.Pages, p.Page)
		input.ResolvedSHA256 = append(input.ResolvedSHA256, p.ResolvedSHA256)
		input.EndorsementsSHA256 = append(input.EndorsementsSHA256, p.EndorsementsSHA256)
		input.LayoutSHA256 = append(input.LayoutSHA256, p.LayoutSHA256)
	}
	textIndex, endIndex := 0, 0
	sequence := &artifactSequence{pages: pages}
	input.NextPageArtifact = sequence.Next
	input.NextText = func(context.Context) (int, []byte, error) {
		if textIndex == len(pages) {
			return 0, nil, io.EOF
		}
		p := pages[textIndex]
		textIndex++
		var out []byte
		for _, r := range p.Runs {
			out = append(out, []byte(r.Text)...)
		}
		return p.Page.Number, out, nil
	}
	input.NextEndorsements = func(context.Context) (redaction.PageLayout, []redaction.Endorsement, error) {
		if endIndex == len(pages) {
			return redaction.PageLayout{}, nil, io.EOF
		}
		p := pages[endIndex]
		endIndex++
		return p.Layout, p.Endorsements, nil
	}
	return input
}

type pdfProductionBenchMetrics struct {
	PDFBytes          int64  `json:"pdf_bytes"`
	StagingBoundBytes int64  `json:"staging_bound_bytes"`
	MaxPNGBytes       int64  `json:"max_png_bytes"`
	PeakRSSBytes      uint64 `json:"peak_rss_bytes"`
	KernelHWMBytes    uint64 `json:"kernel_hwm_bytes"`
	AllocBytes        uint64 `json:"alloc_bytes"`
	Allocs            uint64 `json:"allocs"`
}

func BenchmarkPDFProductionScale(b *testing.B) {
	for _, count := range []int{1, 100, 1000} {
		b.Run(strconv.Itoa(count), func(b *testing.B) {
			benchmarkPDFProduction(b, count, false)
		})
	}
}

func BenchmarkPDFProductionMaximumPage(b *testing.B) {
	benchmarkPDFProduction(b, 1, true)
}

func benchmarkPDFProduction(b *testing.B, count int, edge bool) {
	b.Helper()
	if os.Getenv("DOCBANK_PDF_BENCH_IN_CHILD") == "1" {
		runPDFProductionBenchChild(b, count, edge)
		return
	}
	// Run each iteration in a fresh child process so VmHWM and peak RSS
	// reflect only this page count and temp staging never accumulates.
	pattern := "^" + strings.ReplaceAll(regexp.QuoteMeta(b.Name()), "/", "$/^") + "$"
	var (
		pdfBytes, stagingBound, maxPNGBytes int64
		peakRSS, kernelHWM                  uint64
		totalAllocBytes, totalAllocs        uint64
		iterations                          int
	)
	for b.Loop() {
		metricsFile, err := os.CreateTemp(b.TempDir(), "pdf-bench-metrics-*.json")
		require.NoError(b, err)
		metricsPath := metricsFile.Name()
		require.NoError(b, metricsFile.Close())
		cmd := exec.CommandContext(b.Context(), os.Args[0], "-test.run=^$", "-test.bench="+pattern, "-test.benchtime=1x") //nolint:gosec // Re-executes only this already-running test binary for isolated RSS measurement.
		cmd.Env = append(os.Environ(),
			"DOCBANK_PDF_BENCH_IN_CHILD=1",
			"DOCBANK_PDF_BENCH_METRICS="+metricsPath,
		)
		output, err := cmd.CombinedOutput()
		raw, readErr := os.ReadFile(metricsPath)
		_ = os.Remove(metricsPath)
		require.NoError(b, err, "isolated benchmark worker failed:\n%s", string(output))
		require.NoError(b, readErr)
		var sample pdfProductionBenchMetrics
		require.NoError(b, json.Unmarshal(raw, &sample))
		pdfBytes = sample.PDFBytes
		stagingBound = sample.StagingBoundBytes
		maxPNGBytes = sample.MaxPNGBytes
		peakRSS = max(peakRSS, sample.PeakRSSBytes)
		kernelHWM = max(kernelHWM, sample.KernelHWMBytes)
		totalAllocBytes += sample.AllocBytes
		totalAllocs += sample.Allocs
		iterations++
	}
	b.ReportMetric(float64(pdfBytes), "pdf-B/op")
	b.ReportMetric(float64(stagingBound), "staging-bound-B/op")
	b.ReportMetric(float64(maxPNGBytes), "max-png-B/op")
	b.ReportMetric(float64(peakRSS), "peak-rss-B")
	if kernelHWM > 0 {
		b.ReportMetric(float64(kernelHWM), "kernel-hwm-B")
	}
	if iterations > 0 {
		b.ReportMetric(float64(totalAllocBytes)/float64(iterations), "worker-B/op")
		b.ReportMetric(float64(totalAllocs)/float64(iterations), "worker-allocs/op")
	}
}

func runPDFProductionBenchChild(b *testing.B, count int, edge bool) {
	b.Helper()
	width, height := entropySize(edge)
	p, err := process.NewProcess(int32(os.Getpid()))
	require.NoError(b, err)
	var peak atomic.Uint64
	ctx, cancel := context.WithCancel(b.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if info, err := p.MemoryInfo(); err == nil {
					for old := peak.Load(); info.RSS > old; old = peak.Load() {
						if peak.CompareAndSwap(old, info.RSS) {
							break
						}
					}
				}
			}
		}
	}()
	b.Cleanup(func() { cancel(); <-done })

	var sample pdfProductionBenchMetrics
	for b.Loop() {
		workDir := b.TempDir()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		func() {
			defer func() { _ = os.RemoveAll(workDir) }()
			outputDir := filepath.Join(workDir, "out")
			writeStaging := filepath.Join(workDir, "write")
			verifyStaging := filepath.Join(workDir, "verify")
			for _, dir := range []string{outputDir, writeStaging, verifyStaging} {
				require.NoError(b, os.MkdirAll(dir, 0o700))
			}
			output, err := os.CreateTemp(outputDir, "qualification-*.pdf")
			require.NoError(b, err)
			sequence := &entropySequence{t: b, count: count, width: width, height: height, directory: filepath.Join(workDir, "seq-write")}
			require.NoError(b, os.MkdirAll(sequence.directory, 0o700))
			require.NoError(b, writeFresh(b.Context(), output, sequence, PDFWriteOptions{Recipe: qualificationRecipe(), StagingDirectory: writeStaging, MaxBytes: qualificationRecipe().MaxStagingBytes}))
			stat, err := output.Stat()
			require.NoError(b, err)
			if count > 1 {
				require.Greater(b, stat.Size(), int64(count)*int64(width)*int64(height)*3*9/10, "high-entropy qualification must not collapse to a small deduplicated payload")
			}
			input := VerificationInput{StagingDirectory: verifyStaging}
			for i := 1; i <= count; i++ {
				a := entropyDescriptor(i, width, height)
				input.Pages = append(input.Pages, a.Page)
				input.ResolvedSHA256 = append(input.ResolvedSHA256, a.ResolvedSHA256)
				input.LayoutSHA256 = append(input.LayoutSHA256, a.LayoutSHA256)
				input.EndorsementsSHA256 = append(input.EndorsementsSHA256, a.EndorsementsSHA256)
			}
			textIndex, endorsementIndex := 0, 0
			input.NextText = func(context.Context) (int, []byte, error) {
				textIndex++
				if textIndex > count {
					return 0, nil, io.EOF
				}
				return textIndex, []byte(fmt.Sprintf("page-%06d", textIndex)), nil
			}
			input.NextEndorsements = func(context.Context) (redaction.PageLayout, []redaction.Endorsement, error) {
				endorsementIndex++
				if endorsementIndex > count {
					return redaction.PageLayout{}, nil, io.EOF
				}
				a := entropyDescriptor(endorsementIndex, width, height)
				return a.Layout, a.Endorsements, nil
			}
			verificationSequence := &entropySequence{t: b, count: count, width: width, height: height, directory: filepath.Join(workDir, "seq-verify")}
			require.NoError(b, os.MkdirAll(verificationSequence.directory, 0o700))
			input.NextPageArtifact = verificationSequence.Next
			require.NoError(b, VerifyFresh(b.Context(), output, stat.Size(), input))
			require.NoError(b, output.Close())
			sample.PDFBytes = stat.Size()
			sample.MaxPNGBytes = max(sequence.maxPNGBytes, verificationSequence.maxPNGBytes)
			// The writer's private PDF and caller's output can coexist during copy.
			// Verification similarly holds caller output plus one private immutable
			// snapshot. Each sequence keeps at most one PNG file. This conservative
			// bound covers either phase without retaining all page PNGs or PDF bytes.
			sample.StagingBoundBytes = 2*stat.Size() + sequence.maxPNGBytes + verificationSequence.maxPNGBytes
			require.LessOrEqual(b, sample.StagingBoundBytes, qualificationRecipe().MaxStagingBytes)
		}()
		runtime.ReadMemStats(&after)
		sample.AllocBytes = after.TotalAlloc - before.TotalAlloc
		sample.Allocs = after.Mallocs - before.Mallocs
	}
	cancel()
	<-done
	finalMemory, err := p.MemoryInfo()
	require.NoError(b, err)
	kernelHWM := kernelHighWaterRSS(b)
	qualifiedPeak := max(peak.Load(), finalMemory.RSS, kernelHWM)
	require.Less(b, qualifiedPeak, uint64(1<<30))
	sample.PeakRSSBytes = qualifiedPeak
	sample.KernelHWMBytes = kernelHWM
	if metricsPath := os.Getenv("DOCBANK_PDF_BENCH_METRICS"); metricsPath != "" {
		encoded, err := json.Marshal(sample)
		require.NoError(b, err)
		require.NoError(b, os.WriteFile(metricsPath, encoded, 0o600))
	}
}

func kernelHighWaterRSS(tb testing.TB) uint64 {
	tb.Helper()
	if runtime.GOOS != "linux" {
		return 0
	}
	// gopsutil's MemoryInfo uses statm on Linux and leaves HWM unset. Read
	// the kernel's own process high-water value directly, not a sampled proxy.
	status, err := os.ReadFile("/proc/self/status")
	require.NoError(tb, err)
	for line := range strings.SplitSeq(string(status), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 3 && fields[0] == "VmHWM:" && fields[2] == "kB" {
			value, err := strconv.ParseUint(fields[1], 10, 54)
			require.NoError(tb, err)
			require.Positive(tb, value)
			return value * 1024
		}
	}
	tb.Fatal("Linux kernel RSS high-water mark is unavailable")
	return 0
}

type entropySequence struct {
	t             testing.TB
	count, index  int
	width, height int
	directory     string
	seen          map[string]bool
	maxPNGBytes   int64
}

func (s *entropySequence) Next(context.Context) (PageArtifact, error) {
	if s.index == s.count {
		return PageArtifact{}, io.EOF
	}
	s.index++
	a := entropyDescriptor(s.index, s.width, s.height)
	img := image.NewNRGBA(image.Rect(0, 0, s.width, s.height))
	rng := rand.New(rand.NewPCG(uint64(s.index), 1)) //nolint:gosec // Reproducible synthetic pixels, not security-sensitive randomness.
	for i := 0; i < len(img.Pix); i += 4 {
		v := rng.Uint32()
		img.Pix[i] = byte(v)
		img.Pix[i+1] = byte(v >> 8)
		img.Pix[i+2] = byte(v >> 16)
		img.Pix[i+3] = 255
	}
	if s.directory == "" {
		s.directory = s.t.TempDir()
	}
	filename := filepath.Join(s.directory, "page.png")
	file, err := os.Create(filename)
	require.NoError(s.t, err)
	hasher := sha256.New()
	require.NoError(s.t, png.Encode(io.MultiWriter(file, hasher), img))
	stat, err := file.Stat()
	require.NoError(s.t, err)
	require.NoError(s.t, file.Close())
	a.PNGSize = stat.Size()
	s.maxPNGBytes = max(s.maxPNGBytes, a.PNGSize)
	a.PNGSHA256 = hex.EncodeToString(hasher.Sum(nil))
	if s.seen == nil {
		s.seen = map[string]bool{}
	}
	require.False(s.t, s.seen[a.PNGSHA256], "qualification PNGs must be distinct")
	s.seen[a.PNGSHA256] = true
	a.OpenPNG = func() (io.ReadCloser, error) { return os.Open(filename) }
	return a, nil
}

func entropyDescriptor(index, width, height int) PageArtifact {
	text := fmt.Sprintf("page-%06d", index)
	// The renderer dimensions round outward. Choose the greatest physical
	// inch/10000 value whose outward 300-DPI dimension is exactly the intended
	// qualification raster, including the 40-million-pixel boundary.
	pageWidth := int64(width) * 10000 / 300
	pageHeight := int64(height) * 10000 / 300
	p := redaction.Page{Number: index, FrameSHA256: digest([]byte(fmt.Sprintf("frame %d", index))), Width: pageWidth, Height: pageHeight, Span: redaction.Span{End: int64(len(text))}}
	l := redaction.PageLayout{Source: p, Output: p}
	encoded, err := canonical.Marshal(l)
	if err != nil {
		panic(err)
	}
	return PageArtifact{Page: p, ResolvedSHA256: digest([]byte(fmt.Sprintf("plan %d", index))), Layout: l, LayoutSHA256: digest(encoded), Endorsements: []redaction.Endorsement{}, EndorsementsSHA256: digest([]byte("[]")), Runs: []redaction.Run{{Kind: "text", Text: text, Page: index, SourceSpan: &redaction.Span{End: int64(len(text))}, Boxes: []redaction.Box{{Page: index, FrameSHA256: p.FrameSHA256, X0: 1000, Y0: 1000, X1: min(pageWidth, 15000), Y1: min(pageHeight, 3000)}}, FontSizeMilliPoints: 11000}}}
}

func entropySize(edge bool) (int, int) {
	if edge {
		return 8000, 5000
	}
	return 600, 600
}

func TestRecipeIdentityAndResourceBounds(t *testing.T) {
	for _, mutate := range []func(*redaction.Recipe){
		func(r *redaction.Recipe) { r.WriterVersion = "wrong" }, func(r *redaction.Recipe) { r.RendererSHA256 = digest([]byte("wrong")) },
		func(r *redaction.Recipe) { r.WASMMemoryBytes = 513 << 20 }, func(r *redaction.Recipe) { r.MaxStagingBytes = 101 << 30 }, func(r *redaction.Recipe) { r.PageTimeoutSeconds = 61 }, func(r *redaction.Recipe) { r.MaxPixels = 40_000_001 },
	} {
		r := qualificationRecipe()
		mutate(&r)
		_, err := NewPDFium(r)
		require.Error(t, err)
	}
}

func TestPDFiumAssetIntegrity(t *testing.T) {
	original := wasmBytes
	wasmBytes = []byte("not the qualified runtime")
	t.Cleanup(func() { wasmBytes = original })
	_, err := NewPDFium(qualificationRecipe())
	require.Error(t, err)
}

type untouchedReader struct{ reads int }

func (r *untouchedReader) ReadAt([]byte, int64) (int, error) { r.reads++; return 0, io.EOF }

func TestPDFiumRejectsTruncatedWASMFileSize(t *testing.T) {
	reader := &untouchedReader{}
	engine, err := NewPDFium(qualificationRecipe())
	require.NoError(t, err)
	defer func() { require.NoError(t, engine.Close()) }()
	a := unicodeArtifact(t)
	_, err = engine.Render(t.Context(), Source{Reader: reader, Size: 1 << 32, SHA256: digest([]byte("synthetic")), StagingDirectory: t.TempDir()}, a.Page, qualificationRecipe())
	require.Error(t, err)
	require.Zero(t, reader.reads, "WASM i32 file lengths must be rejected before any reader access")
	require.Error(t, VerifyFresh(t.Context(), reader, 1<<32, verificationFor(t, []PageArtifact{a})))
	require.Zero(t, reader.reads)
}

type changingSource struct {
	first, second []byte
	read          bool
}

func (r *changingSource) ReadAt(p []byte, offset int64) (int, error) {
	data := r.first
	if r.read {
		data = r.second
	}
	n, err := bytes.NewReader(data).ReadAt(p, offset)
	if offset+int64(n) >= int64(len(data)) {
		r.read = true
	}
	if err != nil {
		return n, fmt.Errorf("read changing source: %w", err)
	}
	return n, nil
}

func TestPDFiumRendersOnlyVerifiedSourceBytes(t *testing.T) {
	first := redactiontest.PDF(t, []string{"PUBLIC"}, "synthetic")
	second := redactiontest.PDF(t, []string{"SECRET"}, "synthetic")
	length := max(len(first), len(second)) + 16
	first = append(first, bytes.Repeat([]byte{'\n'}, length-len(first))...)
	second = append(second, bytes.Repeat([]byte{'\n'}, length-len(second))...)
	engine, err := NewPDFium(qualificationRecipe())
	require.NoError(t, err)
	defer func() { require.NoError(t, engine.Close()) }()
	page := redaction.Page{Number: 1, FrameSHA256: digest([]byte("source frame")), Width: 85000, Height: 110000}
	want, err := engine.Render(t.Context(), Source{t.TempDir(),
		bytes.NewReader(first), int64(len(first)), digest(first)}, page, qualificationRecipe())
	require.NoError(t, err)
	got, err := engine.Render(t.Context(), Source{t.TempDir(),
		&changingSource{first: first, second: second}, int64(len(first)), digest(first)}, page, qualificationRecipe())
	require.NoError(t, err)
	require.True(t, bytes.Equal(want.Pixels.Pix, got.Pixels.Pix), "rendering must use the same immutable bytes that passed the source hash check")
}

func TestUnicodeFontUnavailableFailsClosed(t *testing.T) {
	a := unicodeArtifact(t)
	old := fontBytes
	fontBytes = []byte("unavailable")
	t.Cleanup(func() { fontBytes = old })
	var output bytes.Buffer
	require.Error(t, writeFresh(t.Context(), &output, &artifactSequence{pages: []PageArtifact{a}}, PDFWriteOptions{Recipe: qualificationRecipe(), StagingDirectory: t.TempDir(), MaxBytes: qualificationRecipe().MaxStagingBytes}))
	require.Empty(t, output.Bytes())
}

func TestPNGRowStreamMatchesIndependentPixels(t *testing.T) {
	a := unicodeArtifact(t)
	rows, err := openPNGRows(t.Context(), a, qualificationRecipe())
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()
	for y := range 300 {
		row, err := rows.Next()
		require.NoError(t, err)
		for x := range 300 {
			require.Equal(t, []byte{byte(x), byte(y), byte(x ^ y), 255}, row[x*4:x*4+4])
		}
	}
	require.NoError(t, rows.Finish())
}

func TestFreshRejectsAlteredEmbeddedFont(t *testing.T) {
	a := unicodeArtifact(t)
	recipe := qualificationRecipe()
	recipe.WriterVersion = "docbank-fresh-objects/v2"
	var output bytes.Buffer
	require.NoError(t, writeFresh(t.Context(), &output, &artifactSequence{pages: []PageArtifact{a}}, PDFWriteOptions{Recipe: recipe, StagingDirectory: t.TempDir(), MaxBytes: qualificationRecipe().MaxStagingBytes}))
	data := output.Bytes()
	start := bytes.Index(data, fontBytes[:64])
	require.Positive(t, start)
	data[start+len(fontBytes)-1] ^= 1
	require.Error(t, VerifyFreshWithRecipe(t.Context(), bytes.NewReader(data), int64(len(data)), verificationFor(t, []PageArtifact{a}), recipe))
}

func TestFreshComparesActualPixelsWithStagedEvidence(t *testing.T) {
	a := unicodeArtifact(t)
	var output bytes.Buffer
	require.NoError(t, writeFresh(t.Context(), &output, &artifactSequence{pages: []PageArtifact{a}}, PDFWriteOptions{Recipe: qualificationRecipe(), StagingDirectory: t.TempDir(), MaxBytes: qualificationRecipe().MaxStagingBytes}))
	reader, err := a.OpenPNG()
	require.NoError(t, err)
	decoded, err := png.Decode(reader)
	require.NoError(t, err)
	require.NoError(t, reader.Close())
	changed := image.NewNRGBA(decoded.Bounds())
	for y := range 300 {
		for x := range 300 {
			changed.Set(x, y, decoded.At(x, y))
		}
	}
	changed.SetNRGBA(150, 150, color.NRGBA{A: 255})
	var pngBytes bytes.Buffer
	require.NoError(t, png.Encode(&pngBytes, changed))
	data := pngBytes.Bytes()
	a.PNGSHA256 = digest(data)
	a.PNGSize = int64(len(data))
	a.OpenPNG = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(data)), nil }
	require.Error(t, VerifyFresh(t.Context(), bytes.NewReader(output.Bytes()), int64(output.Len()), verificationFor(t, []PageArtifact{a})))
}

func freshFooterArtifact(t *testing.T) (PageArtifact, []byte) {
	t.Helper()
	a := unicodeArtifact(t)
	source := a.Page
	a.Page.Height = 15000
	a.Page.FrameSHA256 = digest([]byte("output with footer"))
	a.Layout = redaction.PageLayout{Source: source, Output: a.Page, StripHeight: 5000}
	layout, err := canonical.Marshal(a.Layout)
	require.NoError(t, err)
	a.LayoutSHA256 = digest(layout)
	img := image.NewNRGBA(image.Rect(0, 0, 300, 450))
	for y := range 450 {
		for x := range 300 {
			img.SetNRGBA(x, y, color.NRGBA{R: 255, G: 255, B: 255, A: 255})
		}
	}
	var encoded bytes.Buffer
	require.NoError(t, png.Encode(&encoded, img))
	data := encoded.Bytes()
	a.PNGSHA256 = digest(data)
	a.PNGSize = int64(len(data))
	a.OpenPNG = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(data)), nil }
	a.Endorsements = []redaction.Endorsement{{Kind: "number", Text: "BATES-000001", FontSHA256: fontSHA256, Color: "#000000", Box: redaction.Box{Page: 1, FrameSHA256: a.Page.FrameSHA256, X0: 1000, Y0: 10500, X1: 9000, Y1: 14500}, FontSizeMilliPoints: 8000}}
	endorsements, err := canonical.Marshal(a.Endorsements)
	require.NoError(t, err)
	a.EndorsementsSHA256 = digest(endorsements)
	var output bytes.Buffer
	require.NoError(t, writeFresh(t.Context(), &output, &artifactSequence{pages: []PageArtifact{a}}, PDFWriteOptions{Recipe: qualificationRecipe(), StagingDirectory: t.TempDir(), MaxBytes: qualificationRecipe().MaxStagingBytes}))
	return a, bytes.Clone(output.Bytes())
}

func TestFreshFooterPreservesSourceOrigin(t *testing.T) {
	a, output := freshFooterArtifact(t)
	require.NoError(t, VerifyFresh(t.Context(), bytes.NewReader(output), int64(len(output)), verificationFor(t, []PageArtifact{a})))
	// Its source origin remains unchanged while the endorsement sits only in
	// the new 0.5-inch footer.
	engine, err := NewPDFium(qualificationRecipe())
	require.NoError(t, err)
	defer func() { require.NoError(t, engine.Close()) }()
	e, ok := engine.(*pdfiumEngine)
	require.True(t, ok)
	require.NoError(t, e.withInstance(t.Context(), func(instance pdfium.Pdfium) error {
		data := output
		doc, err := instance.OpenDocument(&requests.OpenDocument{File: &data})
		require.NoError(t, err)
		object, err := instance.FPDFPage_GetObject(&requests.FPDFPage_GetObject{Page: requests.Page{ByIndex: &requests.PageByIndex{Document: doc.Document, Index: 0}}, Index: 1})
		require.NoError(t, err)
		matrix, err := instance.FPDFPageObj_GetMatrix(&requests.FPDFPageObj_GetMatrix{PageObject: object.PageObject})
		require.NoError(t, err)
		require.InDelta(t, 7.2, matrix.Matrix.E, 0.001)
		require.InDelta(t, 97.2, matrix.Matrix.F, 0.001)
		return nil
	}))
}

func TestVerifyFreshRejectsUnqualifiedFooterAndEndorsementKind(t *testing.T) {
	a, output := freshFooterArtifact(t)
	t.Run("footer height", func(t *testing.T) {
		candidate := a
		candidate.Layout.Source.Height += 4000
		candidate.Layout.StripHeight = 1000
		layout, err := canonical.Marshal(candidate.Layout)
		require.NoError(t, err)
		candidate.LayoutSHA256 = digest(layout)
		err = VerifyFresh(t.Context(), bytes.NewReader(output), int64(len(output)), verificationFor(t, []PageArtifact{candidate}))
		require.ErrorContains(t, err, "endorsement_layout_conflict")
	})
	t.Run("endorsement kind", func(t *testing.T) {
		candidate := a
		candidate.Endorsements = append([]redaction.Endorsement(nil), a.Endorsements...)
		candidate.Endorsements[0].Kind = "bates"
		endorsements, err := canonical.Marshal(candidate.Endorsements)
		require.NoError(t, err)
		candidate.EndorsementsSHA256 = digest(endorsements)
		err = VerifyFresh(t.Context(), bytes.NewReader(output), int64(len(output)), verificationFor(t, []PageArtifact{candidate}))
		require.ErrorContains(t, err, "endorsement_layout_conflict")
	})
}

func TestPNGRowFiltersAndIntegrity(t *testing.T) {
	for filter, data := range [][]byte{
		{0, 10, 20, 30, 40, 50, 60, 0, 15, 30, 45, 70, 90, 110},
		{1, 10, 20, 30, 30, 30, 30, 1, 15, 30, 45, 55, 60, 65},
		{2, 10, 20, 30, 40, 50, 60, 2, 5, 10, 15, 30, 40, 50},
		{3, 10, 20, 30, 35, 40, 45, 3, 10, 20, 30, 43, 50, 58},
		{4, 10, 20, 30, 30, 30, 30, 4, 5, 10, 15, 30, 40, 50},
	} {
		t.Run(strconv.Itoa(filter), func(t *testing.T) {
			a := tinyPNGArtifact(t, data)
			rows, err := openPNGRows(t.Context(), a, qualificationRecipe())
			require.NoError(t, err)
			defer func() { require.NoError(t, rows.Close()) }()
			row, err := rows.Next()
			require.NoError(t, err)
			require.Equal(t, []byte{10, 20, 30, 255, 40, 50, 60, 255}, row)
			row, err = rows.Next()
			require.NoError(t, err)
			require.Equal(t, []byte{15, 30, 45, 255, 70, 90, 110, 255}, row)
			require.NoError(t, rows.Finish())
		})
	}
	for _, data := range [][]byte{{5, 10, 20, 30, 40, 50, 60, 0, 15, 30, 45, 70, 90, 110}, {0, 10, 20, 30, 40, 50, 60, 0, 15, 30, 45, 70, 90, 110, 1}} {
		a := tinyPNGArtifact(t, data)
		rows, err := openPNGRows(t.Context(), a, qualificationRecipe())
		require.NoError(t, err)
		_, err = rows.Next()
		if err == nil {
			_, err = rows.Next()
		}
		if err == nil {
			err = rows.Finish()
		}
		require.Error(t, err)
		require.NoError(t, rows.Close())
	}
}

func tinyPNGArtifact(t *testing.T, data []byte) PageArtifact {
	t.Helper()
	var output bytes.Buffer
	output.WriteString("\x89PNG\r\n\x1a\n")
	chunk := func(kind string, b []byte) {
		require.NoError(t, binary.Write(&output, binary.BigEndian, uint32(len(b))))
		output.WriteString(kind)
		output.Write(b)
		require.NoError(t, binary.Write(&output, binary.BigEndian, crc32.ChecksumIEEE(append([]byte(kind), b...))))
	}
	chunk("IHDR", []byte{0, 0, 0, 2, 0, 0, 0, 2, 8, 2, 0, 0, 0})
	var compressed bytes.Buffer
	z := zlib.NewWriter(&compressed)
	_, err := z.Write(data)
	require.NoError(t, err)
	require.NoError(t, z.Close())
	chunk("IDAT", compressed.Bytes())
	chunk("IEND", nil)
	encoded := output.Bytes()
	return PageArtifact{Page: redaction.Page{Number: 1, FrameSHA256: digest([]byte("tiny")), Width: 50, Height: 50}, PNGSize: int64(len(encoded)), PNGSHA256: digest(encoded), OpenPNG: func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(encoded)), nil }}
}

func TestFreshTextUsesDeclaredGeometry(t *testing.T) {
	a := unicodeArtifact(t)
	a.Endorsements = []redaction.Endorsement{{Kind: "label", Text: "PUBLIC", FontSHA256: fontSHA256, Color: "#ffffff", Box: redaction.Box{Page: 1, FrameSHA256: a.Page.FrameSHA256, X0: 1000, Y0: 4000, X1: 9000, Y1: 6000}, FontSizeMilliPoints: 8000}}
	encoded, err := canonical.Marshal(a.Endorsements)
	require.NoError(t, err)
	a.EndorsementsSHA256 = digest(encoded)
	var output bytes.Buffer
	require.NoError(t, writeFresh(t.Context(), &output, &artifactSequence{pages: []PageArtifact{a}}, PDFWriteOptions{Recipe: qualificationRecipe(), StagingDirectory: t.TempDir(), MaxBytes: qualificationRecipe().MaxStagingBytes}))
	engine, err := NewPDFium(qualificationRecipe())
	require.NoError(t, err)
	defer func() { require.NoError(t, engine.Close()) }()
	e, ok := engine.(*pdfiumEngine)
	require.True(t, ok)
	require.NoError(t, e.withInstance(t.Context(), func(instance pdfium.Pdfium) error {
		data := output.Bytes()
		doc, err := instance.OpenDocument(&requests.OpenDocument{File: &data})
		require.NoError(t, err)
		page := requests.Page{ByIndex: &requests.PageByIndex{Document: doc.Document, Index: 0}}
		object, err := instance.FPDFPage_GetObject(&requests.FPDFPage_GetObject{Page: page, Index: 1})
		require.NoError(t, err)
		matrix, err := instance.FPDFPageObj_GetMatrix(&requests.FPDFPageObj_GetMatrix{PageObject: object.PageObject})
		require.NoError(t, err)
		size, err := instance.FPDFTextObj_GetFontSize(&requests.FPDFTextObj_GetFontSize{PageObject: object.PageObject})
		require.NoError(t, err)
		require.InDelta(t, 57.6, float64(matrix.Matrix.A)*float64(size.FontSize)*4, 0.001)
		object, err = instance.FPDFPage_GetObject(&requests.FPDFPage_GetObject{Page: page, Index: 4})
		require.NoError(t, err)
		size, err = instance.FPDFTextObj_GetFontSize(&requests.FPDFTextObj_GetFontSize{PageObject: object.PageObject})
		require.NoError(t, err)
		require.InDelta(t, 8, size.FontSize, 0.001)
		return nil
	}))
}

func TestQualifiedRSSCeiling(t *testing.T) {
	r := qualificationRecipe()
	r.QualifiedPeakRSSBytes = 1
	_, err := NewPDFium(r)
	require.Error(t, err)
	a := unicodeArtifact(t)
	var output bytes.Buffer
	require.Error(t, writeFresh(t.Context(), &output, &artifactSequence{pages: []PageArtifact{a}}, PDFWriteOptions{Recipe: r, StagingDirectory: t.TempDir(), MaxBytes: r.MaxStagingBytes}))
	require.Empty(t, output.Bytes())
}

func TestFixedWASMLinearMemoryDoesNotCopyOnGrowth(t *testing.T) {
	pool := &linearMemoryPool{limit: 128}
	memory, err := pool.acquire()
	require.NoError(t, err)
	first := memory.Reallocate(64)
	first[0] = 7
	grown := memory.Reallocate(128)
	require.Same(t, &first[0], &grown[0])
	require.Equal(t, byte(7), grown[0])
	require.Equal(t, make([]byte, 64), grown[64:])
	require.Nil(t, memory.Reallocate(129))
	memory.Free()
	require.Nil(t, memory.Reallocate(1))
}

func TestWASMLinearMemoryLeaseIsolation(t *testing.T) {
	pool := &linearMemoryPool{limit: 128}
	first, err := pool.acquire()
	require.NoError(t, err)
	old := first.Reallocate(128)
	for i := range old {
		old[i] = 255
	}
	// Shrinking must not forget bytes that were accessible earlier.
	require.Len(t, first.Reallocate(16), 16)
	result := make(chan error, 1)
	go func() {
		_, err := pool.acquire()
		result <- err
	}()
	require.Error(t, <-result)
	first.Free()
	second, err := pool.acquire()
	require.NoError(t, err)
	reused := second.Reallocate(128)
	require.Same(t, &old[0], &reused[0])
	require.Equal(t, make([]byte, 128), reused)
	reused[0] = 7
	first.Free() // A stale release must not clear the current runtime.
	require.Equal(t, byte(7), reused[0])
	require.Nil(t, first.Reallocate(128))
	second.Free()
	pool.close()
	_, err = pool.acquire()
	require.Error(t, err)
	require.Nil(t, pool.buffer)
}

func TestWASMBackingSessionLifetime(t *testing.T) {
	manager := newBackingManager(128)
	first, err := manager.acquire(t.Context(), 128)
	require.NoError(t, err)
	page, err := first.memory.acquire()
	require.NoError(t, err)
	old := page.Reallocate(128)
	for i := range old {
		old[i] = 255
	}
	// Session close must also invalidate and clear a still-active page lease.
	first.release()
	second, err := manager.acquire(t.Context(), 64)
	require.NoError(t, err)
	defer second.release()
	page2, err := second.memory.acquire()
	require.NoError(t, err)
	reused := page2.Reallocate(64)
	require.Same(t, &old[0], &reused[0])
	require.Equal(t, make([]byte, 128), second.memory.buffer)
	require.Nil(t, page2.Reallocate(65), "a reused allocation must honor the smaller session limit")
	reused[0] = 7
	first.release()
	page.Free()
	require.Nil(t, page.Reallocate(1))
	require.Equal(t, byte(7), reused[0], "stale session/page owners must not clear a new session")
	_, err = first.memory.acquire()
	require.Error(t, err)
}

func TestWASMBackingConcurrentAcquireCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		manager := newBackingManager(128)
		first, err := manager.acquire(t.Context(), 128)
		require.NoError(t, err)
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		result := make(chan error, 1)
		go func() {
			_, err := manager.acquire(ctx, 128)
			result <- err
		}()
		require.ErrorIs(t, <-result, context.DeadlineExceeded)
		first.release()
		second, err := manager.acquire(t.Context(), 128)
		require.NoError(t, err, "canceled wait must not leak the exclusive reservation")
		second.release()
		canceled, stop := context.WithCancel(t.Context())
		stop()
		_, err = manager.acquire(canceled, 128)
		require.ErrorIs(t, err, context.Canceled)
	})
}

func TestPDFiumCloseKeepsBackingLeaseUntilScavengeCompletes(t *testing.T) {
	manager := newBackingManager(128)
	first, err := manager.acquire(t.Context(), 128)
	require.NoError(t, err)
	cleanupStarted := make(chan struct{})
	allowCleanup := make(chan struct{})
	engine := &pdfiumEngine{
		gate:    make(chan struct{}, 1),
		session: first,
		scavenge: func() {
			close(cleanupStarted)
			<-allowCleanup
		},
	}
	closed := make(chan error, 1)
	go func() { closed <- engine.Close() }()
	<-cleanupStarted

	type acquireResult struct {
		lease *backingLease
		err   error
	}
	waiterStarted := make(chan struct{})
	waiter := make(chan acquireResult, 1)
	go func() {
		close(waiterStarted)
		lease, err := manager.acquire(t.Context(), 128)
		waiter <- acquireResult{lease: lease, err: err}
	}()
	<-waiterStarted
	require.Len(t, manager.token, 1, "Close must retain the global token throughout scavenging")
	select {
	case result := <-waiter:
		if result.lease != nil {
			result.lease.release()
		}
		t.Fatalf("waiting engine acquired during cleanup: %v", result.err)
	default:
	}

	close(allowCleanup)
	require.NoError(t, <-closed)
	result := <-waiter
	require.NoError(t, result.err)
	require.NotNil(t, result.lease)
	result.lease.release()
}

func TestPDFiumSequentialEnginesReuseBacking(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// The token must belong to this bubble for the wait to use fake time.
		// Reuse the process backing instead of keeping a second allocation live.
		token := wasmBacking.token
		wasmBacking.token = make(chan struct{}, 1)
		t.Cleanup(func() { wasmBacking.token = token })
		first, err := NewPDFium(qualificationRecipe())
		require.NoError(t, err)
		defer func() { require.NoError(t, first.Close()) }()
		e1, ok := first.(*pdfiumEngine)
		require.True(t, ok)
		require.NoError(t, e1.withInstance(t.Context(), func(pdfium.Pdfium) error { return nil }))
		address := &e1.session.memory.buffer[0]
		second, err := NewPDFium(qualificationRecipe())
		require.NoError(t, err)
		defer func() { require.NoError(t, second.Close()) }()
		e2, ok := second.(*pdfiumEngine)
		require.True(t, ok)
		require.Same(t, e1.cache, e2.cache, "concurrent engine acquisition shares only pinned compiled code")
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		require.ErrorIs(t, e2.withInstance(ctx, func(pdfium.Pdfium) error { t.Fatal("concurrent session entered WASM"); return nil }), context.DeadlineExceeded)
		require.Nil(t, e2.session, "waiting must not allocate a second backing")
		require.NoError(t, first.Close())
		require.NoError(t, e2.withInstance(t.Context(), func(pdfium.Pdfium) error { return nil }))
		require.Same(t, address, &e2.session.memory.buffer[0])
	})
}

func TestPDFiumDeniedFilesystemAndCancellation(t *testing.T) {
	pdf := redactiontest.PDF(t, []string{"synthetic denied filesystem"}, "synthetic")
	filename := filepath.Join(t.TempDir(), "synthetic.pdf")
	require.NoError(t, os.WriteFile(filename, pdf, 0600))
	engine, err := NewPDFium(qualificationRecipe())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, engine.Close()) })
	e, ok := engine.(*pdfiumEngine)
	require.True(t, ok)
	require.NoError(t, e.withInstance(t.Context(), func(instance pdfium.Pdfium) error {
		_, err := instance.OpenDocument(&requests.OpenDocument{FilePath: &filename})
		require.Error(t, err)
		return nil
	}))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = engine.Render(ctx, Source{t.TempDir(),
		bytes.NewReader(pdf), int64(len(pdf)), digest(pdf)}, redaction.Page{Number: 1, FrameSHA256: digest([]byte("frame")), Width: 85000, Height: 110000}, qualificationRecipe())
	require.ErrorIs(t, err, context.Canceled)
	ctx, cancel = context.WithTimeout(t.Context(), 0)
	defer cancel()
	require.ErrorIs(t, e.withInstance(ctx, func(pdfium.Pdfium) error { t.Fatal("expired context entered WASM"); return nil }), context.DeadlineExceeded)
}

func TestFreshBudgetsAndPNGDecodeLimits(t *testing.T) {
	a := unicodeArtifact(t)
	for _, test := range []struct {
		name   string
		mutate func(*PageArtifact, *redaction.Recipe)
	}{
		{"dimension overflow", func(a *PageArtifact, _ *redaction.Recipe) { a.Page.Width = math.MaxInt64 }},
		{"axis limit", func(a *PageArtifact, _ *redaction.Recipe) { a.Page.Width = 4_000_000 }},
		{"pixel limit", func(a *PageArtifact, _ *redaction.Recipe) { a.Page.Width = 2_000_000; a.Page.Height = 2_000_000 }},
		{"hash mismatch", func(a *PageArtifact, _ *redaction.Recipe) { a.PNGSHA256 = digest([]byte("wrong")) }},
		{"source box mismatch", func(a *PageArtifact, _ *redaction.Recipe) {
			a.Runs = append([]redaction.Run{}, a.Runs...)
			a.Runs[0].Boxes = []redaction.Box{{Page: 1, FrameSHA256: digest([]byte("wrong")), X1: 1000, Y1: 1000}}
		}},
		{"layout mismatch", func(a *PageArtifact, _ *redaction.Recipe) { a.Layout.Output.Height++ }},
		{"staging budget", func(_ *PageArtifact, r *redaction.Recipe) { r.MaxStagingBytes = 128 }},
		{"PNG dimensions disagree with page", func(a *PageArtifact, _ *redaction.Recipe) {
			pixels := image.NewNRGBA(image.Rect(0, 0, 301, 300))
			for i := 3; i < len(pixels.Pix); i += 4 {
				pixels.Pix[i] = 255
			}
			var encoded bytes.Buffer
			require.NoError(t, png.Encode(&encoded, pixels))
			data := encoded.Bytes()
			a.PNGSize = int64(len(data))
			a.PNGSHA256 = digest(data)
			a.OpenPNG = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(data)), nil }
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			p, r := a, qualificationRecipe()
			test.mutate(&p, &r)
			staging := t.TempDir()
			var output bytes.Buffer
			require.Error(t, writeFresh(t.Context(), &output, &artifactSequence{pages: []PageArtifact{p}}, PDFWriteOptions{Recipe: r, StagingDirectory: staging, MaxBytes: r.MaxStagingBytes}))
			require.Empty(t, output.Bytes())
			files, err := os.ReadDir(staging)
			require.NoError(t, err)
			require.Empty(t, files)
		})
	}
}

type contextPageSequence struct {
	artifact PageArtifact
	done     bool
}

func (s *contextPageSequence) Next(ctx context.Context) (PageArtifact, error) {
	if s.done {
		return PageArtifact{}, io.EOF
	}
	s.done = true
	a := s.artifact
	open := a.OpenPNG
	a.OpenPNG = func() (io.ReadCloser, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return open()
	}
	return a, nil
}

func TestFreshKeepsPageContextUntilArtifactConsumed(t *testing.T) {
	var output bytes.Buffer
	sequence := &contextPageSequence{artifact: unicodeArtifact(t)}
	require.NoError(t, writeFresh(t.Context(), &output, sequence, PDFWriteOptions{Recipe: qualificationRecipe(), StagingDirectory: t.TempDir(), MaxBytes: qualificationRecipe().MaxStagingBytes}))
}

func TestFreshDoesNotTreatTruncatedPNGAsSequenceEnd(t *testing.T) {
	first, second := entropyDescriptor(1, 600, 600), entropyDescriptor(2, 600, 600)
	img := image.NewRGBA(image.Rect(0, 0, 600, 600))
	for i := 3; i < len(img.Pix); i += 4 {
		img.Pix[i] = 255
	}
	var encoded bytes.Buffer
	require.NoError(t, png.Encode(&encoded, img))
	imageBytes := encoded.Bytes()
	for _, a := range []*PageArtifact{&first, &second} {
		a.PNGSize = int64(len(imageBytes))
		a.PNGSHA256 = digest(imageBytes)
	}
	first.OpenPNG = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(imageBytes)), nil }
	second.OpenPNG = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(nil)), nil }
	var output bytes.Buffer
	require.Error(t, writeFresh(t.Context(), &output, &artifactSequence{pages: []PageArtifact{first, second}}, PDFWriteOptions{Recipe: qualificationRecipe(), StagingDirectory: t.TempDir(), MaxBytes: qualificationRecipe().MaxStagingBytes}))
	require.Empty(t, output.Bytes())
}

func TestFreshEndorsementOccurrencesAndTampering(t *testing.T) {
	a := unicodeArtifact(t)
	firstBox := redaction.Box{Page: 1, FrameSHA256: a.Page.FrameSHA256, X0: 1000, Y0: 7500, X1: 9000, Y1: 9500}
	secondBox := redaction.Box{Page: 1, FrameSHA256: a.Page.FrameSHA256, X0: 1000, Y0: 5000, X1: 9000, Y1: 7000}
	a.Endorsements = []redaction.Endorsement{{Kind: "label", Text: "café", FontSHA256: digest(fontBytes), Color: "#ffffff", Box: firstBox, FontSizeMilliPoints: 8000}, {Kind: "label", Text: "café", FontSHA256: digest(fontBytes), Color: "#ffffff", Box: secondBox, FontSizeMilliPoints: 8000}}
	encoded, err := canonical.Marshal(a.Endorsements)
	require.NoError(t, err)
	a.EndorsementsSHA256 = digest(encoded)
	var output bytes.Buffer
	require.NoError(t, writeFresh(t.Context(), &output, &artifactSequence{pages: []PageArtifact{a}}, PDFWriteOptions{Recipe: qualificationRecipe(), StagingDirectory: t.TempDir(), MaxBytes: qualificationRecipe().MaxStagingBytes}))
	require.NoError(t, VerifyFresh(t.Context(), bytes.NewReader(output.Bytes()), int64(output.Len()), verificationFor(t, []PageArtifact{a})))
	for _, test := range []struct{ name, old, replacement string }{
		{"wrong role", "/Endorsement BMC", "/SanitizedS BMC"},
		{"moved text", "7.2 21.6 Tm", "8.2 21.6 Tm"},
		{"visible text", "3 Tr", "0 Tr"},
		{"missing endorsement", "<0001000200030004> Tj ET", "<0001000200030004> XX ET"},
	} {
		t.Run(test.name, func(t *testing.T) {
			require.Contains(t, output.String(), test.old)
			// The final occurrence belongs to the final endorsement, even when
			// source text and both endorsements contain the same string.
			offset := bytes.LastIndex(output.Bytes(), []byte(test.old))
			changed := bytes.Clone(output.Bytes())
			copy(changed[offset:], test.replacement)
			require.Error(t, VerifyFresh(t.Context(), bytes.NewReader(changed), int64(len(changed)), verificationFor(t, []PageArtifact{a})))
		})
	}
}

func TestVerifyFreshIndependentEvidence(t *testing.T) {
	a := unicodeArtifact(t)
	var output bytes.Buffer
	require.NoError(t, writeFresh(t.Context(), &output, &artifactSequence{pages: []PageArtifact{a}}, PDFWriteOptions{Recipe: qualificationRecipe(), StagingDirectory: t.TempDir(), MaxBytes: qualificationRecipe().MaxStagingBytes}))
	require.NoError(t, VerifyFresh(t.Context(), bytes.NewReader(output.Bytes()), int64(output.Len()), verificationFor(t, []PageArtifact{a})))
	t.Run("expected PDF digest mismatch", func(t *testing.T) {
		input := verificationFor(t, []PageArtifact{a})
		input.PDFSHA256 = digest([]byte("different PDF"))
		require.Error(t, VerifyFresh(t.Context(), bytes.NewReader(output.Bytes()), int64(output.Len()), input))
	})
	t.Run("expected text mismatch", func(t *testing.T) {
		input := verificationFor(t, []PageArtifact{a})
		input.NextText = func(context.Context) (int, []byte, error) { return 1, []byte("UNSANITIZED"), nil }
		require.Error(t, VerifyFresh(t.Context(), bytes.NewReader(output.Bytes()), int64(output.Len()), input))
	})
	t.Run("expected image mismatch", func(t *testing.T) {
		changed := a
		changed.PNGSHA256 = digest([]byte("wrong"))
		require.Error(t, VerifyFresh(t.Context(), bytes.NewReader(output.Bytes()), int64(output.Len()), verificationFor(t, []PageArtifact{changed})))
	})
	t.Run("missing evidence", func(t *testing.T) {
		input := verificationFor(t, []PageArtifact{a})
		input.NextEndorsements = func(context.Context) (redaction.PageLayout, []redaction.Endorsement, error) {
			return redaction.PageLayout{}, nil, io.EOF
		}
		require.Error(t, VerifyFresh(t.Context(), bytes.NewReader(output.Bytes()), int64(output.Len()), input))
	})
	t.Run("extra evidence", func(t *testing.T) {
		input := verificationFor(t, []PageArtifact{a})
		input.NextText = func(context.Context) (int, []byte, error) { return 1, []byte("café給与[REDACTED]"), nil }
		require.Error(t, VerifyFresh(t.Context(), bytes.NewReader(output.Bytes()), int64(output.Len()), input))
	})
}

func TestPDFTextWaitingForLeaseUsesCallerContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		previous := wasmBacking
		wasmBacking = newBackingManager(512 << 20)
		defer func() { wasmBacking = previous }()
		held, err := wasmBacking.acquire(t.Context(), uint64(QualifiedRecipe().WASMMemoryBytes))
		require.NoError(t, err)
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
		defer cancel()
		result := make(chan error, 1)
		go func() { result <- ReadPDFTextPages(ctx, nil, 0, 1, 1024, nil) }()
		// A held renderer may run past the PDF text execution deadline. The text
		// operation must continue waiting until its own caller's deadline.
		synctest.Wait()
		time.Sleep(61 * time.Second)
		synctest.Wait()
		select {
		case err := <-result:
			t.Fatalf("page deadline included lease wait: %v", err)
		default:
		}
		cancel()
		require.ErrorIs(t, <-result, context.Canceled)
		held.release()
	})
}

func TestPDFTextNormalizesWrappedWords(t *testing.T) {
	data := redactiontest.PDF(t, []string{"inter-", "national", "shared PDF text"}, "lease handoff")
	page := readTestTextPage(t, data, 0, 1)
	require.Contains(t, page.Text, "international")
	require.NotContains(t, page.Text, "\ufffe")
}

func TestPDFTextPageSessions(t *testing.T) {
	want := []string{"first", "second", "third"}
	data := mediatest.PDFTextPages(want, false)
	for _, tc := range []struct {
		name  string
		hold  time.Duration
		calls int
	}{
		{"shared", time.Minute, 1},
		{"yield", 0, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			var got []string
			for range tc.calls {
				err := readPDFTextPages(ctx, data, len(got), 3, 1024, tc.hold, func(page PDFTextPage) (int, error) {
					got = append(got, page.Text)
					return 1024, nil
				})
				require.NoError(t, err)
			}
			require.Equal(t, want, got)
		})
	}
}

func TestPDFTextLeaseHandoff(t *testing.T) {
	data := mediatest.PDFTextPages([]string{"first", "second", "third"}, false)
	synctest.Test(t, func(t *testing.T) {
		visits := 0
		err := ReadPDFTextPages(t.Context(), data, 0, 3, 1024, func(page PDFTextPage) (int, error) {
			visits++
			time.Sleep(time.Second)
			return 1024, nil
		})
		require.NoError(t, err)
		require.Equal(t, 1, visits)
	})
}

func TestPDFTextPageBudget(t *testing.T) {
	data := mediatest.PDFTextPages([]string{"first", "second"}, false)
	synctest.Test(t, func(t *testing.T) {
		visits := 0
		err := readPDFTextPages(t.Context(), data, 0, 2, 1024, 2*time.Minute, func(page PDFTextPage) (int, error) {
			visits++
			time.Sleep(31 * time.Second)
			return 1024, nil
		})
		require.NoError(t, err)
		require.Equal(t, 2, visits)
	})
}

func TestPDFTextLaterPageTimeout(t *testing.T) {
	data := mediatest.PDFTextPages([]string{"first", "second"}, false)
	synctest.Test(t, func(t *testing.T) {
		err := ReadPDFTextPages(t.Context(), data, 0, 2, 1024, func(page PDFTextPage) (int, error) {
			if page.Text == "second" {
				time.Sleep(61 * time.Second)
			}
			return 1024, nil
		})
		require.ErrorIs(t, err, context.DeadlineExceeded)
	})
}

func readTestTextPage(t *testing.T, data []byte, index int, maxPages int64) PDFTextPage {
	t.Helper()
	var got PDFTextPage
	err := readPDFTextPages(t.Context(), data, index, maxPages, 1024, 0, func(page PDFTextPage) (int, error) {
		got = page
		return 1024, nil
	})
	require.NoError(t, err)
	return got
}

func TestPDFTextLargeScanPage(t *testing.T) {
	pages := make([]string, 100)
	pages[99] = "synthetic scanned page"
	data := mediatest.PDFTextScanPages(pages)
	require.Greater(t, len(data), 30<<20)
	page := readTestTextPage(t, data, 99, 100)
	require.Equal(t, 100, page.Pages)
	require.Equal(t, "synthetic scanned page", page.Text)
}
