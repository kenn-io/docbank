package pdfproduction

import (
	"bytes"
	"context"
	"errors"
	"image"
	"os"
	"os/exec"
	"runtime"
	"runtime/debug"
	"runtime/metrics"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/klippa-app/go-pdfium"
	"github.com/stretchr/testify/require"
	"github.com/tetratelabs/wazero"
	"go.kenn.io/docbank/document/redaction"
	"go.kenn.io/docbank/internal/redactiontest"
)

func TestNativeEngineRSSMonitorCause(t *testing.T) {
	var over atomic.Bool
	recipe := defaultRecipe()
	recipe.QualifiedPeakRSSBytes = 1024
	engine, err := newPDFium(recipe, func(context.Context) (uint64, error) {
		if over.Load() {
			return 2048, nil
		}
		return 512, nil
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, engine.Close()) }()
	entered := false
	err = engine.withInstanceContext(t.Context(), func(ctx context.Context, _ pdfium.Pdfium) error {
		entered = true
		over.Store(true)
		<-ctx.Done()
		cause, ok := errors.AsType[*RSSLimitError](context.Cause(ctx))
		require.True(t, ok)
		require.Equal(t, uint64(2048), cause.ObservedBytes)
		require.Equal(t, int64(1024), cause.LimitBytes)
		return ctx.Err()
	})
	require.True(t, entered)
	require.NoError(t, t.Context().Err())
	cause, ok := errors.AsType[*RSSLimitError](err)
	require.True(t, ok, "%v", err)
	require.Equal(t, uint64(2048), cause.ObservedBytes)
	require.Equal(t, int64(1024), cause.LimitBytes)
}

func TestNativeEnginePageDeadline(t *testing.T) {
	// The deadline also covers compiling PDFium, which takes over a second when
	// no earlier test in the process compiled it. In the bubble, the clock
	// advances only while the page waits.
	synctest.Test(t, func(t *testing.T) {
		recipe := defaultRecipe()
		recipe.PageTimeoutSeconds = 1
		engine, err := newPDFium(recipe, func(context.Context) (uint64, error) { return 512, nil })
		require.NoError(t, err)
		defer func() { require.NoError(t, engine.Close()) }()
		entered := false
		start := time.Now()
		err = engine.withInstanceContext(t.Context(), func(ctx context.Context, _ pdfium.Pdfium) error {
			entered = true
			<-ctx.Done()
			return ctx.Err()
		})
		require.True(t, entered)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Equal(t, time.Second, time.Since(start))
		require.NoError(t, t.Context().Err())
	})
}

func TestRSSAdmissionFreesMemoryBeforeRefusing(t *testing.T) {
	start := forcedGCCount()
	reclaimable := func(context.Context) (uint64, error) {
		if forcedGCCount() == start {
			return 2048, nil
		}
		return 512, nil
	}
	_, stop, err := watchRSS(t.Context(), 1024, reclaimable)
	require.NoError(t, err)
	stop()

	_, _, err = watchRSS(t.Context(), 1024, func(context.Context) (uint64, error) { return 2048, nil })
	cause, ok := errors.AsType[*RSSLimitError](err)
	require.True(t, ok, "%v", err)
	require.Equal(t, uint64(2048), cause.ObservedBytes)
}

// Memory an earlier job used and the runtime has handed back must not count
// against the next job. macOS keeps returned pages in resident_size, so a
// worker that read that value refused every job after one large page.
func TestRSSAdmissionIgnoresMemoryReturnedToOS(t *testing.T) {
	// Memory that earlier tests used can return to the OS at any time and change
	// the readings, so measure in a process that runs only this test.
	const ownProcess = "DOCBANK_TEST_RSS_OWN_PROCESS"
	if os.Getenv(ownProcess) == "" {
		executable, err := os.Executable()
		require.NoError(t, err)
		command := exec.CommandContext(t.Context(), executable, "-test.run=^"+t.Name()+"$", "-test.v")
		command.Env = append(os.Environ(), ownProcess+"=1")
		output, err := command.CombinedOutput()
		require.NoError(t, err, "%s", output)
		require.Contains(t, string(output), "--- PASS: "+t.Name())
		return
	}
	baseline, err := readProcessRSS(t.Context())
	require.NoError(t, err)
	const garbage = 256 << 20
	touched := func() uint64 {
		chunks := make([][]byte, garbage/(8<<20))
		for i := range chunks {
			chunks[i] = make([]byte, 8<<20)
			for j := 0; j < len(chunks[i]); j += 4096 {
				chunks[i][j] = 1
			}
		}
		measured, err := readProcessRSS(t.Context())
		require.NoError(t, err)
		runtime.KeepAlive(chunks)
		return measured
	}()
	require.Greater(t, touched, baseline+garbage*3/4, "the reader must count memory the process is using")
	require.NoError(t, admitRSS(t.Context(), int64(baseline)+garbage/2, readProcessRSS))
}

func TestRSSMonitorFreesMemoryBeforeCancelling(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := forcedGCCount()
		var running atomic.Bool
		reclaimable := func(context.Context) (uint64, error) {
			if running.Load() && forcedGCCount() == start {
				return 2048, nil
			}
			return 512, nil
		}
		ctx, stop, err := watchRSS(t.Context(), 1024, reclaimable)
		require.NoError(t, err)
		defer stop()
		running.Store(true)
		time.Sleep(50 * time.Millisecond)
		synctest.Wait()
		require.Greater(t, forcedGCCount(), start)
		require.NoError(t, context.Cause(ctx))
	})
}

func forcedGCCount() uint64 {
	sample := []metrics.Sample{{Name: "/gc/cycles/forced:gc-cycles"}}
	metrics.Read(sample)
	return sample[0].Value.Uint64()
}

type countingCodeLock struct {
	locks   atomic.Int32
	unlocks atomic.Int32
}

func (l *countingCodeLock) Lock() error {
	l.locks.Add(1)
	return nil
}

func (l *countingCodeLock) Unlock() error {
	l.unlocks.Add(1)
	return nil
}

func TestWazeroRuntimeConfigForOS(t *testing.T) {
	require.Equal(t, wazero.NewRuntimeConfigInterpreter(), wazeroRuntimeConfig("darwin"))
	require.NotEqual(t, wazero.NewRuntimeConfig(), wazeroRuntimeConfig("darwin"))
	for _, goos := range []string{"linux", "windows"} {
		t.Run(goos, func(t *testing.T) {
			require.Equal(t, wazero.NewRuntimeConfig(), wazeroRuntimeConfig(goos))
			require.NotEqual(t, wazero.NewRuntimeConfigInterpreter(), wazeroRuntimeConfig(goos))
		})
	}
}

func TestPDFiumInterpreterModeRenderTextAndVerify(t *testing.T) {
	recipe := qualificationRecipe()
	pdf := redactiontest.PDF(t, []string{"synthetic interpreter page"}, "synthetic interpreter")
	page := redaction.Page{Number: 1, FrameSHA256: digest([]byte("frame")), Width: 85000, Height: 110000}

	// Render a reference raster with the host's default runtime before switching
	// to interpreter mode so non-darwin hosts verify pixel-exact parity.
	var wantPixels []byte
	if runtime.GOOS != "darwin" {
		refEngine := mustPDFium(t, recipe)
		refRaster := mustRender(t, refEngine, Source{
			StagingDirectory: t.TempDir(),
			Reader:           bytes.NewReader(pdf),
			Size:             int64(len(pdf)),
			SHA256:           digest(pdf),
		}, page, recipe)
		require.NoError(t, refEngine.Close())
		wantPixels = bytes.Clone(refRaster.Pixels.Pix)
	}

	prevRuntimeConfig := newWazeroRuntimeConfig
	prevCode, prevLock, prevWarm := wasmCode, wasmCodeLock, wasmCodeWarm.Load()
	cache, err := wazero.NewCompilationCacheWithDir(t.TempDir())
	require.NoError(t, err)
	lock := &countingCodeLock{}
	t.Cleanup(func() {
		newWazeroRuntimeConfig = prevRuntimeConfig
		wasmCode, wasmCodeLock = prevCode, prevLock
		wasmCodeWarm.Store(prevWarm)
		require.NoError(t, cache.Close(context.WithoutCancel(t.Context())))
		debug.FreeOSMemory()
	})
	newWazeroRuntimeConfig = func() wazero.RuntimeConfig { return wazeroRuntimeConfig("darwin") }
	wasmCodeWarm.Store(false)
	ShareCompiledCode(cache, lock)

	engine := mustPDFium(t, recipe)
	raster := mustRender(t, engine, Source{
		StagingDirectory: t.TempDir(),
		Reader:           bytes.NewReader(pdf),
		Size:             int64(len(pdf)),
		SHA256:           digest(pdf),
	}, page, recipe)
	require.NoError(t, engine.Close())
	require.Equal(t, image.Rect(0, 0, 2550, 3300), raster.Pixels.Bounds())
	require.Equal(t, 300, raster.DPI)
	require.Equal(t, page, raster.Page)
	if wantPixels != nil {
		require.True(t, bytes.Equal(wantPixels, raster.Pixels.Pix), "interpreter pixels must match compiler pixels")
	}

	extracted := readTestTextPage(t, pdf, 0, 1)
	require.Equal(t, 1, extracted.Pages)
	require.Contains(t, extracted.Text, "synthetic interpreter page")

	artifact := unicodeArtifact(t)
	var fresh bytes.Buffer
	require.NoError(t, writeFresh(t.Context(), &fresh, &artifactSequence{pages: []PageArtifact{artifact}}, PDFWriteOptions{
		Recipe:           recipe,
		StagingDirectory: t.TempDir(),
		MaxBytes:         recipe.MaxStagingBytes,
	}))
	freshBytes := fresh.Bytes()
	require.NoError(t, VerifyFresh(t.Context(), bytes.NewReader(freshBytes), int64(len(freshBytes)), verificationFor(t, []PageArtifact{artifact})))
	tampered := bytes.Replace(bytes.Clone(freshBytes), []byte("3 Tr"), []byte("0 Tr"), 1)
	require.NotEqual(t, freshBytes, tampered)
	require.Error(t, VerifyFresh(t.Context(), bytes.NewReader(tampered), int64(len(tampered)), verificationFor(t, []PageArtifact{artifact})))

	// Only the first interpreter compilation acquires the shared-code lock;
	// later engines reuse the cached interpreter module in memory.
	require.Equal(t, int32(1), lock.locks.Load())
	require.Equal(t, int32(1), lock.unlocks.Load())
}
