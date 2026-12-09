package components_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/lifecycle"
	"go.kenn.io/kit/packstore"
	"go.uber.org/fx"

	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/components"
	"go.kenn.io/docbank/internal/home"
	"go.kenn.io/docbank/internal/processing"
	"go.kenn.io/docbank/internal/store"
)

// openGate admits every mutation at once, as a host with no other writer does.
type openGate struct{}

func (openGate) MutateContext(_ context.Context, fn func() error) error   { return fn() }
func (openGate) MaintainContext(_ context.Context, fn func() error) error { return fn() }
func (openGate) CaptureContext(_ context.Context, fn func() error) error  { return fn() }

// hostGraph is a host built from the shared components over a new vault. The
// profiles function chooses what the processing service can execute.
func hostGraph(t *testing.T, layout home.Layout, profiles func(*store.Store, *blob.Store) map[string]processing.ProfileConfig) fx.Option {
	t.Helper()
	return fx.Options(
		fx.Supply(
			&components.Lifetime{Build: t.Context(), Run: t.Context(), Cancel: func() {}},
			components.BlobConfig{Dir: layout.BlobsDir()},
			components.SpoolConfig{Directory: layout.BlobTmpDir(), EmailParent: layout.BlobTmpDir()},
			components.Host{
				Gate: openGate{}, IdleDelay: time.Second,
				Owners: components.Owners{
					Renditions: "test-renditions", Embeddings: "test-embeddings",
					PackageImports: "test-package-imports", VectorIndexes: "test-vector-indexes",
				},
			},
		),
		fx.Provide(
			func() components.RootOpener { return layout.OpenAndLockExclusive },
			func() components.CatalogOpener {
				return func(ctx context.Context) (*store.Store, error) {
					if err := layout.Ensure(); err != nil {
						return nil, err
					}
					return store.Open(ctx, layout.DBPath())
				}
			},
			components.OpenRoot,
			components.OpenCatalog,
			components.OpenBlobs,
			components.LockSpool,
			components.RecoverSpool,
			func(catalog *store.Store, blobs *blob.Store, spool components.RecoveredSpool) (*processing.Service, error) {
				return processing.NewService(t.Context(), processing.ServiceConfig{
					Catalog: catalog, Blobs: blobs, Gate: openGate{}, Profiles: profiles(catalog, blobs),
					SpoolDirectory: spool.Directory,
				})
			},
		),
		components.ProcessingJobs,
	)
}

// vaultRoot is a fresh vault root with its symbolic links resolved. The
// upload directory refuses a path through a link, and the macOS temporary
// directory is one.
func vaultRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	return root
}

func declaredJobNames(t *testing.T, graph fx.Option) []string {
	t.Helper()
	var declared components.Jobs
	app, err := lifecycle.New(t.Context(), nil, graph, fx.Populate(&declared))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, app.Stop(context.WithoutCancel(t.Context()))) })
	names := make([]string, 0, len(declared.All))
	for _, job := range declared.All {
		require.True(t, job.Worker, "%s must take part in Settle", job.Name)
		names = append(names, job.Name)
	}
	slices.Sort(names)
	return names
}

func TestProcessingJobsDeclareOnlyWorkThatCanRun(t *testing.T) {
	t.Run("no provider bound", func(t *testing.T) {
		layout := home.Layout{Root: vaultRoot(t)}
		names := declaredJobNames(t, hostGraph(t, layout, func(*store.Store, *blob.Store) map[string]processing.ProfileConfig {
			return nil
		}))
		assert.Equal(t, []string{
			"extract:plain-text", "import:packages", "process:media-continuations", "process:vector-indexes",
		}, names)
	})
	t.Run("rendition provider bound", func(t *testing.T) {
		layout := home.Layout{Root: vaultRoot(t)}
		names := declaredJobNames(t, hostGraph(t, layout, func(catalog *store.Store, blobs *blob.Store) map[string]processing.ProfileConfig {
			name, profile, err := processing.NewSuppliedMediaProfile(catalog, blobs, "test:operator")
			require.NoError(t, err)
			return map[string]processing.ProfileConfig{name: profile}
		}))
		assert.Equal(t, []string{
			"extract:plain-text", "import:packages", "process:media-continuations",
			"process:renditions", "process:vector-indexes",
		}, names)
	})
}

func TestHostHoldsTheVaultUntilItStops(t *testing.T) {
	layout := home.Layout{Root: vaultRoot(t)}
	graph := hostGraph(t, layout, func(*store.Store, *blob.Store) map[string]processing.ProfileConfig { return nil })
	var catalog *store.Store
	var declared components.Jobs
	app, err := lifecycle.New(t.Context(), nil, graph, fx.Populate(&catalog, &declared))
	require.NoError(t, err)

	_, _, err = layout.OpenAndLockExclusive()
	require.Error(t, err, "a running host must keep every other owner out of its root")
	_, err = home.TryLockProcessingSpool(layout.BlobTmpDir())
	require.Error(t, err, "a running host must keep its upload directory")

	require.NoError(t, app.Stop(context.WithoutCancel(t.Context())))
	_, err = catalog.BlobStores(t.Context())
	require.Error(t, err, "a stopped host must have closed its catalog")
	root, lock, err := layout.OpenAndLockExclusive()
	require.NoError(t, err, "a stopped host must release its root")
	require.NoError(t, errors.Join(lock.Release(), root.Close()))
	spool, err := home.TryLockProcessingSpool(layout.BlobTmpDir())
	require.NoError(t, err, "a stopped host must release its upload directory")
	require.NoError(t, spool.Release())
}

func TestFailedBuildReleasesWhatItTook(t *testing.T) {
	layout := home.Layout{Root: vaultRoot(t)}
	failure := errors.New("synthetic profile failure")
	graph := fx.Options(
		hostGraph(t, layout, func(*store.Store, *blob.Store) map[string]processing.ProfileConfig { return nil }),
		fx.Decorate(func(*processing.Service) (*processing.Service, error) { return nil, failure }),
	)
	var declared components.Jobs
	_, err := lifecycle.New(t.Context(), nil, graph, fx.Populate(&declared))
	require.ErrorIs(t, err, failure)

	root, lock, err := layout.OpenAndLockExclusive()
	require.NoError(t, err, "a host that failed to build must release its root")
	require.NoError(t, errors.Join(lock.Release(), root.Close()))
}

func TestRecoverSpoolRemovesWhatACrashedProcessStaged(t *testing.T) {
	layout := home.Layout{Root: vaultRoot(t)}
	require.NoError(t, layout.Ensure())
	abandoned := layout.BlobTmpDir() + "/native-pdf-abandoned"
	require.NoError(t, os.Mkdir(abandoned, 0o700))
	// Blob cleanup removes an empty directory by itself. A file inside means
	// only native PDF recovery, run first, can clear the directory.
	require.NoError(t, os.WriteFile(abandoned+"/source.pdf", []byte("synthetic"), 0o600))

	graph := hostGraph(t, layout, func(*store.Store, *blob.Store) map[string]processing.ProfileConfig { return nil })
	var spool components.RecoveredSpool
	app, err := lifecycle.New(t.Context(), nil, graph, fx.Populate(&spool))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, app.Stop(context.WithoutCancel(t.Context()))) })

	assert.NoDirExists(t, abandoned)
}

func TestVectorIndexRetryableClassifiesStoreFailures(t *testing.T) {
	for _, testCase := range []struct {
		name  string
		cause error
		want  bool
	}{
		{"unclassified storage error", errors.New("storage unavailable"), true},
		{"physically missing", packstore.ErrPhysicalMissing, true},
		{"corrupt", packstore.ErrPhysicalCorrupt, false},
		{"fenced", packstore.ErrStoreFenced, false},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			require.Equal(t, testCase.want, components.VectorIndexRetryable(testCase.cause))
		})
	}
}
