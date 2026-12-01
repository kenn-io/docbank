package pdfproduction

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"

	"github.com/gofrs/flock"
	"github.com/tetratelabs/wazero"
)

// codeDirEnv names the directory where the test processes of one run share
// compiled PDFium code. scripts/with-test-tmpdir.sh creates it for each run.
const codeDirEnv = "DOCBANK_TEST_WASM_CACHE_DIR"

// ShareCompiledCodeFromEnv makes this test process compile PDFium through the run's
// shared directory, when one is named. Compiling the module takes seconds of
// CPU, and a test run starts dozens of processes that need it. The first
// process compiles it under a file lock while the others wait, and they then
// load the compiled code. Call it from TestMain before any test runs.
func ShareCompiledCodeFromEnv() {
	if runtime.GOOS == "darwin" {
		// darwin uses wazero's interpreter, which ignores the on-disk file cache.
		// Keep the process-local in-memory cache without a cross-process compile lock.
		return
	}
	dir := os.Getenv(codeDirEnv)
	if dir == "" {
		return
	}
	cache, err := wazero.NewCompilationCacheWithDir(dir)
	if err != nil {
		panic(fmt.Sprintf("open the shared PDFium code directory named by %s: %v", codeDirEnv, err))
	}
	ShareCompiledCode(cache, flock.New(filepath.Join(dir, "compile.lock")))
}
