package ingest

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/kit/packstore"
)

func TestUnchangedLargeFolderDoesNotStageBytes(t *testing.T) {
	written := func(t *testing.T) uint64 {
		t.Helper()
		data, err := os.ReadFile("/proc/self/io")
		if err != nil {
			t.Skipf("reading process IO counters: %v", err)
		}
		for line := range strings.SplitSeq(string(data), "\n") {
			if value, ok := strings.CutPrefix(line, "wchar: "); ok {
				count, err := strconv.ParseUint(strings.TrimSpace(value), 10, 64)
				require.NoError(t, err)
				return count
			}
		}
		t.Fatal("process IO counters do not include wchar")
		return 0
	}
	for _, kind := range []string{"loose", "compressed", "packed"} {
		t.Run(kind, func(t *testing.T) {
			options := blob.Options{}
			if kind != "loose" {
				options = blob.ManagedOptions()
			}
			ing := newTestIngesterWithOptions(t, options)
			data := strings.Repeat("synthetic content", 128<<10)
			source := writeTree(t, map[string]string{"first.txt": data, "second.txt": data + "!"})
			_, err := ing.AddPaths(t.Context(), []string{source}, "/inbox")
			require.NoError(t, err)
			if kind == "packed" {
				_, err := ing.Blobs.Maintainer().Pack(t.Context(), packstore.PackOptions{})
				require.NoError(t, err)
			}
			before := written(t)
			report, err := ing.AddPaths(t.Context(), []string{source}, "/inbox")
			require.NoError(t, err)
			require.Empty(t, report.Failed)
			assert.Equal(t, 2, report.Skipped)
			assert.Less(t, written(t)-before, uint64(len(data)), "unchanged files must not be staged")
			require.NoError(t, os.WriteFile(filepath.Join(source, "third.txt"), []byte("new"), 0o600))
			before = written(t)
			report, err = ing.AddPaths(t.Context(), []string{source}, "/inbox")
			require.NoError(t, err)
			require.Empty(t, report.Failed)
			assert.Equal(t, 1, report.Added)
			assert.Equal(t, 2, report.Skipped)
			assert.Less(t, written(t)-before, uint64(len(data)), "unchanged files in a mixed scan must not be staged")
		})
	}
}
