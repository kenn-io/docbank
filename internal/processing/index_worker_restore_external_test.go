package processing_test

import (
	"cmp"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/backup"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/backupapp"
	"go.kenn.io/docbank/internal/processing"
	"go.kenn.io/docbank/internal/store"
)

func init() {
	processing.SetTestOperationGateFactory(func() processing.TestOperationGate {
		return api.NewOperationGate()
	})
}

func TestVectorIndexRestoreRebuildsRealPublishedEmbeddings(t *testing.T) {
	t.Parallel()
	for _, kind := range []document.EmbeddingInputKind{
		document.EmbeddingInputOriginalFile,
		document.EmbeddingInputRenditionChunk,
	} {
		t.Run(string(kind), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				fixture := processing.NewVectorIndexRestoreTestFixture(t, kind)
				processed, err := fixture.Worker.ScanOnce(t.Context())
				require.NoError(t, err)
				require.Equal(t, 1, processed)
				providerCalls := fixture.ProviderCallCount()
				spaces, err := fixture.Catalog.ListVectorIndexSpaces(t.Context())
				require.NoError(t, err)
				require.Len(t, spaces, 1)
				source, err := fixture.Catalog.CaptureVectorIndexSource(t.Context(), spaces[0])
				require.NoError(t, err)
				repo, err := backup.Init(filepath.Join(t.TempDir(), "backup"))
				require.NoError(t, err)
				_, err = backupapp.Create(
					t.Context(), repo, "test-version", fixture.Catalog, fixture.Blobs,
					backup.CreateOptions{Jobs: 1},
				)
				require.NoError(t, err)
				target := filepath.Join(t.TempDir(), "restored")
				_, err = backupapp.Restore(
					t.Context(), repo, "test-version",
					backup.RestoreOptions{TargetDir: target, Jobs: 1},
				)
				require.NoError(t, err)
				restored, err := store.Open(t.Context(), filepath.Join(target, "docbank.db"))
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, restored.Close()) })
				active, err := restored.ActiveVectorIndexGeneration(t.Context(), spaces[0])
				require.NoError(t, err)
				require.Equal(t, source.ManifestChecksum, active.SourceManifestChecksum)
				payload, err := restored.ReadVectorIndexVectorSet(t.Context(), fixture.Blobs, source.Members[0])
				require.NoError(t, err)
				set, _, err := document.DecodeVectorSetV1(payload, document.VectorBounds{MaxRows: 100_000, MaxDimension: 1_048_576, MaxBytes: len(payload)})
				require.NoError(t, err)
				view, err := restored.OpenVectorIndexView(t.Context(), active)
				require.NoError(t, err)
				hits, err := view.Search(t.Context(), set.Vectors[0], 1)
				require.NoError(t, err)
				require.Len(t, hits, 1)
				require.Equal(t, source.Members[0].VectorSetID, hits[0].SetID)
				// Rows equal to the query tie; the lowest identity wins.
				want := 0
				for i, row := range set.Vectors {
					if slices.Equal(row, set.Vectors[0]) && cmp.Or(strings.Compare(set.InputKeys[i], set.InputKeys[want]),
						strings.Compare(set.InputChecksums[i], set.InputChecksums[want])) < 0 {
						want = i
					}
				}
				require.Equal(t, set.InputKeys[want], hits[0].InputKey)
				require.Equal(t, set.InputChecksums[want], hits[0].InputChecksum)
				require.Equal(t, providerCalls, fixture.ProviderCallCount(),
					"restore uses retained vectors without invoking the provider")
			})
		})
	}
}
