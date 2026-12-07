package docbank

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"

	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/components"
	"go.kenn.io/docbank/internal/home"
	"go.kenn.io/docbank/internal/store"
	docsqlite "go.kenn.io/docbank/sqlite"
	"go.kenn.io/kit/lifecycle"
	"go.uber.org/fx"
)

var (
	// ErrVaultLocked indicates an overlapping vault or restore owns the hierarchy.
	ErrVaultLocked = home.ErrVaultLocked
	// ErrVaultNeedsOwner indicates initialization or recovery by an owner is required.
	ErrVaultNeedsOwner = store.ErrNeedsOwner
)

// ContentReaderConfig selects an existing SQLite vault.
type ContentReaderConfig struct {
	Root   string
	SQLite docsqlite.Driver
}

// ContentReader reads verified originals while holding the vault hierarchy lock.
type ContentReader struct{ vault *Vault }

// OpenContentReader opens a checkpointed existing vault without initializing or recovering it.
func OpenContentReader(ctx context.Context, config ContentReaderConfig) (*ContentReader, error) {
	normalized, _, err := normalizeVaultConfig(ctx, Config{Root: config.Root, SQLite: config.SQLite})
	if err != nil {
		return nil, err
	}
	// Schema checks and SQLite write temporary files; keep them out of the vault.
	for _, dir := range []string{os.TempDir(), os.Getenv("SQLITE_TMPDIR")} {
		if dir == "" {
			continue
		}
		inside, err := home.PathWithin(normalized.Root, dir)
		if err != nil {
			return nil, err
		}
		if inside {
			return nil, fmt.Errorf("temporary directory %s is inside the vault", dir)
		}
	}
	layout := home.Layout{Root: normalized.Root}
	var vault *Vault
	app, err := lifecycle.New(ctx, nil,
		fx.StopTimeout(closeTimeout),
		fx.Supply(layout, normalized, &components.Lifetime{Build: ctx, Run: ctx, Cancel: func() {}}),
		fx.Provide(
			provideReaderRootOpener,
			components.OpenRoot,
			provideReaderCatalogOpener,
			components.OpenCatalog,
			openReaderBlobs,
			newReaderVault,
		),
		fx.Populate(&vault),
	)
	if err != nil {
		return nil, err //nolint:wrapcheck // the failed constructor's own error, which names what failed
	}
	vault.app = app
	return &ContentReader{vault: vault}, nil
}

func provideReaderRootOpener(layout home.Layout) components.RootOpener {
	return func() (*os.Root, *home.Lock, error) {
		root, lock, err := layout.OpenExistingAndLockExclusiveNoCreate()
		if errors.Is(err, home.ErrExistingVaultMissing) {
			return nil, nil, fmt.Errorf("opening existing vault: %w: %w", ErrVaultNeedsOwner, err)
		}
		return root, lock, err
	}
}

// provideReaderCatalogOpener opens the catalog as it is. A reader never
// finishes a restore handoff or initializes a store: that needs an owner.
func provideReaderCatalogOpener(layout home.Layout, config Config) components.CatalogOpener {
	return func(ctx context.Context) (*store.Store, error) {
		pending, err := blob.PrimaryRestoreHandoffPending(layout.BlobsDir())
		if err != nil {
			return nil, err
		}
		if pending {
			return nil, fmt.Errorf("pending restore handoff: %w", ErrVaultNeedsOwner)
		}
		return store.OpenExisting(ctx, layout.DBPath(), config.SQLite, "")
	}
}

func openReaderBlobs(life *components.Lifetime, layout home.Layout, catalog *store.Store, lc fx.Lifecycle) (*blob.Store, error) {
	registry := blob.NewRegistry(life.Build, catalog.VaultID(), nil, nil)
	blobs, err := blob.NewExistingReader(store.NewPackCatalog(catalog), layout.BlobsDir(), registry)
	if err != nil {
		err = errors.Join(err, registry.Close())
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("missing primary storage: %w: %w", ErrVaultNeedsOwner, err)
		}
		return nil, err
	}
	lc.Append(fx.StopHook(blobs.Close))
	return blobs, nil
}

func newReaderVault(config Config, root components.Root, catalog *store.Store, blobs *blob.Store) *Vault {
	return &Vault{vaultRoot: config.Root, root: root.Dir, metadata: catalog, blobs: blobs, lifecycle: store.NewWaitRWMutex()}
}

// ID returns the stable vault identity.
func (r *ContentReader) ID() string {
	if r == nil || r.vault == nil {
		return ""
	}
	return r.vault.ID()
}

// OpenContent opens a verified stream for a live logical path.
func (r *ContentReader) OpenContent(ctx context.Context, path string) (*Content, error) {
	if r == nil || r.vault == nil {
		return nil, ErrClosed
	}
	return r.vault.OpenContent(ctx, path)
}

// Close waits for open streams and releases the hierarchy lock.
func (r *ContentReader) Close() error {
	if r == nil || r.vault == nil {
		return nil
	}
	return r.vault.Close()
}
