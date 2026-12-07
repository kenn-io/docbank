package docbank

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"go.kenn.io/kit/lifecycle"
	"go.uber.org/fx"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/components"
	internalconfig "go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/home"
	"go.kenn.io/docbank/internal/jobs"
	internalprocessing "go.kenn.io/docbank/internal/processing"
	"go.kenn.io/docbank/internal/store"
)

// closeTimeout is the one deadline of Close once the caller's own operations
// and readers have finished: within it Close joins the workers and releases
// storage and the locks. A worker still running when it passes is named in
// the error, and what it may be using stays open.
const closeTimeout = 30 * time.Second

// The catalog opener runs while the root lock is held. After it succeeds, the
// Vault owns the catalog, blob storage, upload directory, and workers.
//
// The vault is an fx application built from the components the daemon runs
// too. Each component that owns a resource registers its release where it
// acquires it, so Close and a failed open release them in reverse dependency
// order: blob storage closes before the catalog, and the catalog before the
// root lock is released. The workers start only once everything is built.
func openVaultWithCatalog(
	ctx context.Context,
	config Config,
	blobOptions blob.Options,
	layout home.Layout,
	openRoot func() (*os.Root, *home.Lock, error),
	openCatalog func(context.Context) (*store.Store, error),
) (*Vault, error) {
	// Workers belong to the vault and run until Close, after the call that
	// opened it has returned. Close cancels this root.
	run, cancel := context.WithCancel(context.Background())
	var vault *Vault
	app, err := lifecycle.New(ctx, nil,
		fx.StopTimeout(closeTimeout),
		fx.Supply(
			config, layout, blobOptions,
			components.RootOpener(openRoot), components.CatalogOpener(openCatalog),
			&components.Lifetime{Build: ctx, Run: run, Cancel: cancel},
		),
		vaultComponents,
		fx.Populate(&vault),
	)
	if err != nil {
		cancel()
		return nil, err //nolint:wrapcheck // the failed constructor's own error, which names what failed
	}
	// Starting launches the workers. The vault is built, so the caller's
	// cancellation can no longer fail it.
	if err := app.Start(context.WithoutCancel(ctx)); err != nil {
		cancel()
		return nil, err //nolint:wrapcheck // the failed hook's own error
	}
	vault.app = app
	return vault, nil
}

var vaultComponents = fx.Module("vault",
	fx.Provide(
		components.OpenRoot,
		components.OpenCatalog,
		provideVaultBlobConfig,
		components.OpenBlobs,
		provideVaultSpoolConfig,
		components.LockSpool,
		components.RecoverSpool,
		newEmbeddedMutationGate,
		provideVaultHost,
		provideVaultProcessing,
		provideVaultWorkers,
		newVault,
	),
	components.ProcessingJobs,
)

func storeBindingConfigs(bindings map[string]StoreBinding) map[string]internalconfig.StoreBindingConfig {
	configs := make(map[string]internalconfig.StoreBindingConfig, len(bindings))
	for name, binding := range bindings {
		configs[name] = internalconfig.StoreBindingConfig{
			Kind: binding.Kind, Path: binding.Path, Endpoint: binding.Endpoint,
			Region: binding.Region, Bucket: binding.Bucket, Prefix: binding.Prefix,
			CredentialProfile: binding.CredentialProfile, Priority: binding.Priority,
			ForcePathStyle: binding.ForcePathStyle,
		}
	}
	return configs
}

func provideVaultBlobConfig(config Config, layout home.Layout, options blob.Options) components.BlobConfig {
	return components.BlobConfig{
		Dir: layout.BlobsDir(), Options: options, Bindings: storeBindingConfigs(config.StoreBindings),
	}
}

// provideVaultSpoolConfig selects the processing upload directory. The
// default one lies under the vault root, which exists once the catalog and
// blob storage are open, so the vault owns the directory after it opens them.
func provideVaultSpoolConfig(config Config, layout home.Layout, _ *blob.Store) components.SpoolConfig {
	directory := config.Processing.SpoolDirectory
	if directory == "" {
		directory = layout.BlobTmpDir()
	}
	return components.SpoolConfig{Directory: directory, EmailParent: layout.BlobTmpDir()}
}

// provideVaultHost is what the shared components need to know about an
// embedded vault: its workers poll often, take leases under names that carry
// the vault's identity, and admit their mutations beside the host
// application's own.
func provideVaultHost(gate embeddedMutationGate, catalog *store.Store) components.Host {
	id := catalog.VaultID()
	return components.Host{
		Gate: gate, IdleDelay: 25 * time.Millisecond,
		Owners: components.Owners{
			Renditions:     "embedded-rendition-" + id,
			Embeddings:     "embedded-embedding-" + id,
			PackageImports: "embedded-package-import-worker-" + id,
			VectorIndexes:  "embedded-vector-index-" + id,
		},
	}
}

func provideVaultProcessing(
	life *components.Lifetime, config Config, catalog *store.Store, blobs *blob.Store,
	gate embeddedMutationGate, spool components.RecoveredSpool,
) (*internalprocessing.Service, error) {
	profiles := make(map[string]internalprocessing.ProfileConfig, len(config.Processing.Profiles))
	for name, profile := range config.Processing.Profiles {
		if profile.Profile.Rendition != nil && profile.Profile.Rendition.AdapterContract == document.VisionAdapterContract {
			return nil, fmt.Errorf("processing profile %q: photo vision work needs the daemon, which owns photo results", name)
		}
		classifiers := make(map[string]func(error) (internalprocessing.EmbeddingProviderFailure, time.Duration),
			len(profile.EmbeddingClassifiers))
		for binding, classifier := range profile.EmbeddingClassifiers {
			if classifier == nil {
				continue
			}
			classifiers[binding] = func(err error) (internalprocessing.EmbeddingProviderFailure, time.Duration) {
				class, delay := classifier(err)
				return internalprocessing.EmbeddingProviderFailure(class), delay
			}
		}
		profiles[name] = internalprocessing.ProfileConfig{Profile: profile.Profile,
			RenditionProvider:    profile.RenditionProvider,
			RenditionDisclosure:  toInternalRuntimeDisclosure(profile.RenditionDisclosure),
			EmbeddingProviders:   profile.EmbeddingProviders,
			EmbeddingDisclosures: toInternalRuntimeDisclosures(profile.EmbeddingDisclosures),
			EmbeddingClassifiers: classifiers,
			Tokenizers:           profile.Tokenizers}
	}
	suppliedName, suppliedProfile, err := internalprocessing.NewSuppliedMediaProfile(
		catalog, blobs, "embedded:operator")
	if err != nil {
		return nil, err
	}
	suppliedProfile, err = internalprocessing.ComposeSuppliedMediaEmbeddings(suppliedProfile, profiles, config.Processing.SuppliedMediaEmbeddingProfile)
	if err != nil {
		return nil, fmt.Errorf("configuring supplied media embeddings: %w", err)
	}
	if _, exists := profiles[suppliedName]; exists {
		return nil, fmt.Errorf("configured processing profile %q conflicts with the built-in media profile", suppliedName)
	}
	profiles[suppliedName] = suppliedProfile
	captionName, captionProfile, err := internalprocessing.NewSuppliedCaptionProfile(
		catalog, blobs, "embedded:operator")
	if err != nil {
		return nil, err
	}
	if _, exists := profiles[captionName]; exists {
		return nil, fmt.Errorf("configured processing profile %q conflicts with the built-in media profile", captionName)
	}
	profiles[captionName] = captionProfile
	return internalprocessing.NewService(life.Build, internalprocessing.ServiceConfig{
		Catalog: catalog, Blobs: blobs, Gate: gate,
		Profiles: profiles, SpoolDirectory: spool.Directory, MediaMaxBytes: config.Processing.MediaMaxBytes,
	})
}

// provideVaultWorkers holds every worker until the vault is built, so that a
// vault that fails to open has run none. A worker that fails or panics is
// logged to slog.Default when it happens, because the host application may
// not call Close, which also reports it, for a long time.
func provideVaultWorkers() *lifecycle.Workers {
	workers := lifecycle.NewWorkers()
	workers.Hold()
	return workers
}

type vaultParams struct {
	fx.In

	Lifecycle  fx.Lifecycle
	Life       *components.Lifetime
	Config     Config
	Layout     home.Layout
	Root       components.Root
	Catalog    *store.Store
	Blobs      *blob.Store
	Gate       embeddedMutationGate
	Processing *internalprocessing.Service
	Workers    *lifecycle.Workers
	Jobs       components.Jobs
}

// newVault assembles the Vault and registers how it stops. The stop hooks run
// before blob storage, the catalog and the locks are released, newest first:
// let admitted mutations finish and cancel the workers, join the workers,
// then report what a worker failed with.
func newVault(p vaultParams) *Vault {
	vault := &Vault{
		vaultRoot: p.Config.Root, root: p.Root.Dir, metadata: p.Catalog, blobs: p.Blobs,
		processing: p.Processing, processingCancel: p.Life.Cancel, workers: p.Workers,
		emailSpoolParent: p.Layout.BlobTmpDir(),
		lifecycle:        store.NewWaitRWMutex(), mutation: p.Gate.mutation, preservation: store.NewWaitRWMutex(),
	}
	declared := slices.Clone(p.Jobs.All)
	slices.SortFunc(declared, func(a, b jobs.Job) int { return strings.Compare(a.Name, b.Name) })
	for _, job := range declared {
		vault.startProcessingWorker(p.Life.Run, job.Name, job.Run)
	}
	p.Lifecycle.Append(fx.StopHook(vault.processingFailure))
	p.Workers.Attach(p.Lifecycle)
	p.Lifecycle.Append(fx.StopHook(func(ctx context.Context) error {
		// Finish admitted mutations before canceling their transaction contexts.
		err := vault.mutation.Lock(ctx)
		// The workers are canceled even when that wait ran out of time. No
		// later hook runs then, so nothing else would ever stop them.
		vault.processingCancel()
		if err != nil {
			return fmt.Errorf("waiting for a change in progress to finish: %w", err)
		}
		vault.mutation.Unlock()
		return nil
	}))
	return vault
}

// startProcessingWorker adds a worker that runs until ctx ends. Close reports
// what a worker failed with.
func (v *Vault) startProcessingWorker(ctx context.Context, name string, run func(context.Context) error) {
	v.workers.GoErr(name, func() error { return run(ctx) })
}

// processingFailure is every failure the joined workers ended with. A worker
// that panicked is reported with its stack, because nothing else records it.
func (v *Vault) processingFailure() error {
	var failures []error
	for _, worker := range v.workers.Snapshot() {
		if worker.State != lifecycle.WorkerFailed {
			continue
		}
		failure := worker.Err
		if panicked, ok := errors.AsType[*lifecycle.PanicError](failure); ok {
			failure = fmt.Errorf("%w\n%s", failure, panicked.Stack)
		}
		failures = append(failures, failure)
	}
	return errors.Join(failures...)
}
