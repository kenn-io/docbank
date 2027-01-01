package pdfproduction

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/gofrs/flock"
	"github.com/tetratelabs/wazero"
)

// codeDirEnv names the directory where the test processes of one run share
// compiled PDFium code. scripts/with-test-tmpdir.sh creates it for each run.
const codeDirEnv = "DOCBANK_TEST_WASM_CACHE_DIR"

// ShareCompiledCodeFromEnv makes two changes to this test process. It always
// switches PDFium to wazero's default runtime, which on macOS replaces the
// interpreter that releases use with the compiler. When the run names a shared
// directory, it also compiles PDFium through that directory. Compiling the
// module takes seconds of CPU, and a test run starts dozens of processes that
// need it. The first process compiles it under a file lock while the others
// wait, and they then load the compiled code. Call it from TestMain before any
// test runs.
func ShareCompiledCodeFromEnv() {
	// Test binaries lack the hardened runtime restrictions of signed macOS releases.
	newWazeroRuntimeConfig = wazero.NewRuntimeConfig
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
