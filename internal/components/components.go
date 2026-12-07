// Package components holds the parts of docbank that the daemon and the
// embedded vault both run: the vault root and its lock, the catalog, blob
// storage, the processing upload directory, and the background jobs that
// derive data from stored content.
//
// Each part is an fx constructor that takes what it uses. One that owns a
// resource registers the release next to the acquisition, so a host releases
// its resources in reverse dependency order: blob storage closes before the
// catalog, and the catalog before the root lock. Constructors start nothing.
// A host receives the background jobs through a value group and starts them
// once it is ready.
//
// A host supplies a Lifetime, the openers for its root and catalog, a
// BlobConfig, a SpoolConfig, and a Host value for what differs between hosts.
//
// The package exists because the daemon is package main and the embedded
// vault is the public docbank package, and neither can import the other.
package components

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"time"

	"go.uber.org/fx"

	"go.kenn.io/docbank/document/upload"
	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/emailmime"
	"go.kenn.io/docbank/internal/home"
	"go.kenn.io/docbank/internal/processing"
	"go.kenn.io/docbank/internal/store"
)

// Lifetime carries a host's contexts, because fx constructors take none.
type Lifetime struct {
	// Build bounds the I/O that constructors do while the host is built.
	Build context.Context
	// Run is what the host's background work runs under. The host cancels it
	// when shutdown begins, before it joins anything.
	Run    context.Context
	Cancel context.CancelFunc
}

// Host is what differs between the processes that run these components.
type Host struct {
	// Logger receives the jobs' warnings. Nil discards them.
	Logger *slog.Logger
	// Gate admits a job's catalog mutations beside the host's own.
	Gate processing.RenditionMutationGate
	// Owners names this host in the leases its workers take.
	Owners Owners
	// IdleDelay is how long a polling worker waits after a poll found no work.
	IdleDelay time.Duration
	// Clock replaces the rendition worker's clock. Nil is the current time.
	Clock func() time.Time
	// RetainedStaging reports a blob staging file that could not be removed
	// and lets the host start anyway. Nil fails the start with the error.
	RetainedStaging func(error)
}

// Owners are the lease owner names of the workers that claim durable work.
// They are stored in the catalog, so a host keeps them stable across runs.
type Owners struct {
	Renditions     string
	Embeddings     string
	PackageImports string
	VectorIndexes  string
}

// RootOpener opens the vault root and takes its exclusive hierarchy lock.
type RootOpener func() (*os.Root, *home.Lock, error)

// Root is the held vault root. Its lock keeps every other daemon and embedded
// vault out of the hierarchy until the host stops.
type Root struct {
	Dir  *os.Root
	Lock *home.Lock
}

// OpenRoot opens the vault root and releases it when the host stops.
func OpenRoot(open RootOpener, lc fx.Lifecycle) (Root, error) {
	dir, lock, err := open()
	if err != nil {
		return Root{}, err
	}
	lc.Append(fx.StopHook(func() error { return errors.Join(lock.Release(), dir.Close()) }))
	return Root{Dir: dir, Lock: lock}, nil
}

// CatalogOpener opens the metadata store of a vault whose root lock is held.
type CatalogOpener func(context.Context) (*store.Store, error)

// OpenCatalog opens the metadata store under the root lock and closes it when
// the host stops.
func OpenCatalog(life *Lifetime, _ Root, open CatalogOpener, lc fx.Lifecycle) (*store.Store, error) {
	catalog, err := open(life.Build)
	if err != nil {
		return nil, err
	}
	lc.Append(fx.StopHook(catalog.Close))
	return catalog, nil
}

// BlobConfig is how a host opens blob storage.
type BlobConfig struct {
	// Dir is the primary store's directory.
	Dir     string
	Options blob.Options
	// Bindings configure the secondary stores the catalog names.
	Bindings map[string]config.StoreBindingConfig
	// Specs chooses which of the catalog's stores to attach. Nil attaches
	// every secondary store.
	Specs func(context.Context, []store.BlobStore) ([]blob.StoreSpec, error)
}

// BlobStores are the secondary stores a host attached beside its primary one.
type BlobStores struct {
	Registry *blob.Registry
	Attached []blob.StoreSpec
}

// OpenBlobs opens blob storage over the catalog's stores and closes it when
// the host stops. A catalog without a SQLite driver opens only an existing
// primary store, because another process provisions it.
func OpenBlobs(life *Lifetime, catalog *store.Store, cfg BlobConfig, lc fx.Lifecycle) (*blob.Store, BlobStores, error) {
	stores, err := catalog.BlobStores(life.Build)
	if err != nil {
		return nil, BlobStores{}, err
	}
	specs := cfg.Specs
	if specs == nil {
		specs = SecondaryStores
	}
	attached, err := specs(life.Build, stores)
	if err != nil {
		return nil, BlobStores{}, err
	}
	registry := blob.NewRegistry(life.Build, catalog.VaultID(), cfg.Bindings, attached)
	options := cfg.Options
	options.Registry = registry
	packs := store.NewPackCatalog(catalog)
	var blobs *blob.Store
	if catalog.SQLiteDriver() == nil {
		blobs, err = blob.NewExistingWithOptions(packs, cfg.Dir, options)
	} else {
		blobs, err = blob.NewWithOptions(packs, cfg.Dir, options)
	}
	if err != nil {
		_ = registry.Close()
		return nil, BlobStores{}, err
	}
	lc.Append(fx.StopHook(blobs.Close))
	return blobs, BlobStores{Registry: registry, Attached: attached}, nil
}

// SecondaryStores attaches every store but the primary.
func SecondaryStores(_ context.Context, stores []store.BlobStore) ([]blob.StoreSpec, error) {
	specs := make([]blob.StoreSpec, 0, len(stores))
	for _, item := range stores {
		if item.Role == "primary" {
			continue
		}
		specs = append(specs, blob.StoreSpec{
			ID: item.ID, Kind: item.Kind, Role: item.Role, Lifecycle: item.Lifecycle,
			Binding: item.Binding, OwnershipEpoch: item.OwnershipEpoch,
		})
	}
	return specs, nil
}

// SpoolConfig names the directories processing stages files in.
type SpoolConfig struct {
	// Directory holds processing uploads and native PDF staging.
	Directory string
	// EmailParent holds the email decoder's staging directories.
	EmailParent string
}

// Spool is the processing upload directory this host owns. No other daemon or
// embedded vault can select it until the host stops.
type Spool struct {
	SpoolConfig
}

// LockSpool takes ownership of the processing upload directory and releases
// it when the host stops.
func LockSpool(cfg SpoolConfig, lc fx.Lifecycle) (Spool, error) {
	lock, err := home.TryLockProcessingSpool(cfg.Directory)
	if err != nil {
		return Spool{}, fmt.Errorf("owning processing upload directory: %w", err)
	}
	lc.Append(fx.StopHook(lock.Release))
	return Spool{SpoolConfig: cfg}, nil
}

// RecoveredSpool is the processing upload directory once nothing a crashed
// process staged is left in it. What stages files there is built from it.
type RecoveredSpool struct {
	SpoolConfig
}

// RecoverSpool removes the staging files a crashed process left behind. Each
// recovery removes every entry it finds, so it runs under the spool lock and
// before the host admits a request or starts a job that could stage a file.
func RecoverSpool(life *Lifetime, spool Spool, blobs *blob.Store, host Host) (RecoveredSpool, error) {
	ctx := life.Build
	if _, err := upload.RecoverStale(ctx, spool.Directory); err != nil {
		return RecoveredSpool{}, fmt.Errorf("recovering processing uploads: %w", err)
	}
	if err := processing.RecoverNativePDFSpool(ctx, spool.Directory); err != nil {
		return RecoveredSpool{}, fmt.Errorf("recovering native PDF staging: %w", err)
	}
	if _, err := emailmime.RecoverStale(ctx, spool.EmailParent); err != nil {
		return RecoveredSpool{}, fmt.Errorf("recovering email decoder spool: %w", err)
	}
	retained, err := blobs.CleanTmp()
	if err != nil {
		return RecoveredSpool{}, err
	}
	if retained != nil {
		if host.RetainedStaging == nil {
			return RecoveredSpool{}, retained
		}
		host.RetainedStaging(retained)
	}
	return RecoveredSpool(spool), nil
}
