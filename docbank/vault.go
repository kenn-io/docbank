// Package docbank provides an in-process Docbank vault for Go applications.
// Standalone CLI commands remain daemon clients; embedded applications own the
// same exclusive vault lock, metadata schema, and mixed loose/packed storage
// directly through this lifecycle.
package docbank

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"go.kenn.io/kit/packstore"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/upload"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/backupapp"
	"go.kenn.io/docbank/internal/blob"
	internalconfig "go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/emailmime"
	"go.kenn.io/docbank/internal/home"
	"go.kenn.io/docbank/internal/mailbox"
	"go.kenn.io/docbank/internal/maintenance"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/photostore"
	internalprocessing "go.kenn.io/docbank/internal/processing"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/vaultrecord"
	docsqlite "go.kenn.io/docbank/sqlite"
)

var (
	// ErrClosed means an operation targeted a closed embedded vault.
	ErrClosed = errors.New("docbank vault is closed")
	// ErrProcessingSpoolLocked means another open vault owns the upload directory.
	ErrProcessingSpoolLocked = home.ErrProcessingSpoolLocked
	// ErrContentUnavailable means catalog-authorized content could not be
	// opened or its physical size disagreed with the metadata authority.
	ErrContentUnavailable = errors.New("docbank content is unavailable")
	// ErrDigestMismatch means the durable bytes did not match the caller's
	// optional expected SHA-256 identity.
	ErrDigestMismatch = errors.New("docbank content digest mismatch")
	// ErrSizeMismatch means the durable bytes did not match the caller's
	// optional expected byte count.
	ErrSizeMismatch = errors.New("docbank content size mismatch")
	// ErrContentConflict means immutable creation targeted an existing path
	// with different bytes, size, media type, provenance, or node kind.
	ErrContentConflict = errors.New("docbank immutable content conflict")
	// ErrInvalidContentRange means a requested logical byte range falls
	// outside its exact immutable content version.
	ErrInvalidContentRange = errors.New("docbank invalid content range")
	// ErrVisualPreviewUnavailable means the exact version has a cataloged
	// unsupported or failed preview result rather than readable preview bytes.
	ErrVisualPreviewUnavailable = errors.New("docbank visual preview is unavailable")
	// ErrInvalidArgument means a caller-supplied argument, such as a page
	// limit, cursor, or preview size, is invalid.
	ErrInvalidArgument = errors.New("docbank invalid argument")

	ErrNotFound                 = corestore.ErrNotFound
	ErrExists                   = corestore.ErrExists
	ErrNotDirectory             = corestore.ErrNotDir
	ErrNotFile                  = corestore.ErrNotFile
	ErrStaleRevision            = corestore.ErrStaleRevision
	ErrCycle                    = corestore.ErrCycle
	ErrInvalidName              = vaultrecord.ErrInvalidName
	ErrInvalidBatchMove         = corestore.ErrInvalidBatchMove
	ErrNotTrashed               = corestore.ErrNotTrashed
	ErrIsRoot                   = corestore.ErrIsRoot
	ErrAuditMutationUnsupported = corestore.ErrAuditMutationUnsupported
	// ErrProvenanceMismatch reports a provenance correction whose predecessor
	// is missing, belongs to another node, or is already superseded.
	ErrProvenanceMismatch        = corestore.ErrProvenanceMismatch
	ErrEmailPending              = photostore.ErrEmailPending
	ErrEmailNotSupported         = photostore.ErrEmailNotSupported
	ErrEmailDerivativeSuppressed = photostore.ErrEmailDerivativeSuppressed
	ErrEmailCorrupt              = processingstore.ErrEmailCorrupt
	ErrEmailPartUnavailable      = peoplestore.ErrEmailPartUnavailable
	ErrInvalidEmailPart          = peoplestore.ErrInvalidEmailPart
)

const (
	// DefaultChildrenLimit is the page size used when ChildrenOptions.Limit is zero.
	DefaultChildrenLimit = 500
	// MaxChildrenLimit is the largest child page one embedded call may materialize.
	MaxChildrenLimit = 5000
	// DefaultTrashEmptyMaxRoots is the batch target when MaxRoots is zero; complete photo groups may exceed it.
	DefaultTrashEmptyMaxRoots = 100
	looseEncodingRawName      = "raw"
	looseEncodingZstdName     = "zstd"
)

// LooseCompressionOptions controls whether eligible new loose content may use
// zstd physical storage during writes. The zero value writes new loose content
// as raw. Backup restore applies its own managed storage policy, including
// compression, independently of these options.
type LooseCompressionOptions struct {
	Enabled           bool
	MinBytes          int64
	MinSavingsPercent int
}

// Config selects one private vault root, its optional SQLite implementation,
// and physical loose-storage policy. Nil SQLite uses mattn/go-sqlite3 in CGO
// builds and modernc.org/sqlite when CGO is disabled.
type Config struct {
	Root             string
	SQLite           docsqlite.Driver
	LooseCompression LooseCompressionOptions
	StoreBindings    map[string]StoreBinding
	Processing       ProcessingOptions
}

// StoreBinding configures one embedded secondary namespace without exposing
// Kit backend types through Docbank's public API.
type StoreBinding struct {
	Kind              string
	Path              string
	Endpoint          string
	Region            string
	Bucket            string
	Prefix            string
	CredentialProfile string
	Priority          int
	ForcePathStyle    bool
}

// Vault is one independently locked Docbank namespace. Separate Vault values
// may be open concurrently when their roots do not overlap and their processing
// upload directories are distinct.
type Vault struct {
	vaultRoot         string
	root              *os.Root
	lock              *home.Lock
	spoolLock         *home.Lock
	metadata          *store.Store
	blobs             *blob.Store
	documentReads     *api.DocumentReader
	documentReadsOnce sync.Once
	processing        *internalprocessing.Service
	processingCancel  context.CancelFunc
	processingWG      sync.WaitGroup
	processingErrMu   sync.Mutex
	processingErr     error
	emailSpoolParent  string
	// owned is set when a PostgreSQL lock, not the root's, makes this process
	// the vault's only owner.
	owned *store.PostgresVaultLock

	lifecycle    corestore.WaitRWMutex
	mutation     corestore.WaitRWMutex
	preservation corestore.WaitRWMutex
	closed       bool

	// testAfterRepairPublication exercises the non-cancelable authority handoff
	// after durable physical publication. Production constructors leave it nil.
	testAfterRepairPublication func()
	// testAfterWriteCommit exercises receipt completion after a Put or Create
	// metadata mutation commits. Production constructors leave it nil.
	testAfterWriteCommit func()
	// testAfterSourceMetadataPublication exercises mutation ownership between
	// metadata publication and the final exact-version read.
	testAfterSourceMetadataPublication func()
}

// New creates or opens one embedded vault and holds its exclusive hierarchy
// lock until Close. A standalone daemon or another embedded instance cannot
// own the same or an overlapping vault concurrently.
func New(ctx context.Context, config Config) (_ *Vault, retErr error) {
	config, blobOptions, err := normalizeVaultConfig(ctx, config)
	if err != nil {
		return nil, err
	}
	layout := home.Layout{Root: config.Root}
	return openVaultWithLayout(ctx, config, blobOptions, layout)
}

func normalizeVaultConfig(
	ctx context.Context, config Config,
) (Config, blob.Options, error) {
	if err := ctx.Err(); err != nil {
		return Config{}, blob.Options{}, err
	}
	driver := config.SQLite
	if driver == nil {
		driver = corestore.DefaultSQLiteDriver()
	}
	if err := docsqlite.Validate(driver); err != nil {
		return Config{}, blob.Options{}, err
	}
	if config.Root == "" {
		return Config{}, blob.Options{}, errors.New("docbank vault root is required")
	}
	blobOptions := blob.Options{LooseCompression: blob.LooseCompressionOptions{
		Enabled:           config.LooseCompression.Enabled,
		MinBytes:          config.LooseCompression.MinBytes,
		MinSavingsPercent: config.LooseCompression.MinSavingsPercent,
	}}
	if err := blob.ValidateOptions(blobOptions); err != nil {
		return Config{}, blob.Options{}, fmt.Errorf("docbank %w", err)
	}
	canonical, err := home.CanonicalRoot(config.Root)
	if err != nil {
		return Config{}, blob.Options{}, err
	}
	config.Root = canonical
	config.SQLite = driver
	bindings := make(map[string]internalconfig.StoreBindingConfig, len(config.StoreBindings))
	for name, binding := range config.StoreBindings {
		bindings[name] = internalconfig.StoreBindingConfig{
			Kind: binding.Kind, Path: binding.Path, Endpoint: binding.Endpoint,
			Region: binding.Region, Bucket: binding.Bucket, Prefix: binding.Prefix,
			CredentialProfile: binding.CredentialProfile, Priority: binding.Priority,
			ForcePathStyle: binding.ForcePathStyle,
		}
	}
	bindingConfig := internalconfig.Default()
	bindingConfig.StoreBindings = bindings
	if err := bindingConfig.Validate(); err != nil {
		return Config{}, blob.Options{}, fmt.Errorf("docbank %w", err)
	}
	return config, blobOptions, nil
}

func openVaultWithLayout(
	ctx context.Context,
	config Config,
	blobOptions blob.Options,
	layout home.Layout,
) (_ *Vault, retErr error) {
	return openVaultWithRootOpener(
		ctx, config, blobOptions, layout, layout.OpenAndLockExclusive)
}

func openVaultWithRootOpener(
	ctx context.Context,
	config Config,
	blobOptions blob.Options,
	layout home.Layout,
	openRoot func() (*os.Root, *home.Lock, error),
) (*Vault, error) {
	return openVaultWithCatalog(ctx, config, blobOptions, layout, openRoot, func(ctx context.Context) (*store.Store, error) {
		if err := backupapp.RecoverInterruptedPrimaryHandoff(ctx, layout.Root, config.SQLite); err != nil {
			return nil, err
		}
		if err := layout.Ensure(); err != nil {
			return nil, err
		}
		return store.Open(ctx, layout.DBPath(), config.SQLite)
	}, nil)
}

// The catalog opener runs while the root lock is held. After it succeeds, the
// Vault owns the catalog, blob storage, upload directory, and workers. owned is
// set when a PostgreSQL lock makes this process the vault's only owner.
func openVaultWithCatalog(
	ctx context.Context,
	config Config,
	blobOptions blob.Options,
	layout home.Layout,
	openRoot func() (*os.Root, *home.Lock, error),
	openCatalog func(context.Context) (*store.Store, error),
	owned *store.PostgresVaultLock,
) (_ *Vault, retErr error) {
	root, lock, err := openRoot()
	if err != nil {
		return nil, err
	}
	defer func() {
		if retErr != nil {
			retErr = errors.Join(retErr, lock.Release(), root.Close())
		}
	}()
	metadata, err := openCatalog(ctx)
	if err != nil {
		return nil, err
	}
	defer func() {
		if retErr != nil {
			retErr = errors.Join(retErr, metadata.Close())
		}
	}()
	catalogStores, err := metadata.BlobStores(ctx)
	if err != nil {
		return nil, err
	}
	specs := make([]blob.StoreSpec, 0, len(catalogStores)-1)
	for _, item := range catalogStores {
		if item.Role != "primary" {
			specs = append(specs, blob.StoreSpec{
				ID: item.ID, Kind: item.Kind, Role: item.Role, Lifecycle: item.Lifecycle,
				Binding: item.Binding, OwnershipEpoch: item.OwnershipEpoch,
			})
		}
	}
	bindings := make(map[string]internalconfig.StoreBindingConfig, len(config.StoreBindings))
	for name, binding := range config.StoreBindings {
		bindings[name] = internalconfig.StoreBindingConfig{
			Kind: binding.Kind, Path: binding.Path, Endpoint: binding.Endpoint,
			Region: binding.Region, Bucket: binding.Bucket, Prefix: binding.Prefix,
			CredentialProfile: binding.CredentialProfile, Priority: binding.Priority,
			ForcePathStyle: binding.ForcePathStyle,
		}
	}
	blobOptions.Registry = blob.NewRegistry(ctx, metadata.VaultID(), bindings, specs)
	packCatalog := store.NewPackCatalog(metadata)
	var blobs *blob.Store
	if blobOptions.Objects != nil {
		blobs, err = blob.NewWithObjects(ctx, packCatalog, layout.BlobsDir(), blobOptions.Objects, blobOptions.Registry)
	} else if metadata.SQLiteDriver() == nil {
		blobs, err = blob.NewExistingWithOptions(packCatalog, layout.BlobsDir(), blobOptions)
	} else {
		blobs, err = blob.NewWithOptions(packCatalog, layout.BlobsDir(), blobOptions)
	}
	if err != nil {
		_ = blobOptions.Registry.Close()
		return nil, err
	}
	defer func() {
		if retErr != nil {
			retErr = errors.Join(retErr, blobs.Close())
		}
	}()
	spoolDirectory := config.Processing.SpoolDirectory
	if spoolDirectory == "" {
		spoolDirectory = layout.BlobTmpDir()
	}
	spoolLock, err := home.TryLockProcessingSpool(spoolDirectory)
	if err != nil {
		return nil, fmt.Errorf("owning processing upload directory: %w", err)
	}
	defer func() {
		if retErr != nil {
			retErr = errors.Join(retErr, spoolLock.Release())
		}
	}()
	if _, err := upload.RecoverStale(ctx, spoolDirectory); err != nil {
		return nil, fmt.Errorf("recovering processing uploads: %w", err)
	}
	if err := internalprocessing.RecoverNativePDFSpool(ctx, spoolDirectory); err != nil {
		return nil, fmt.Errorf("recovering native PDF staging: %w", err)
	}
	if _, err := emailmime.RecoverStale(ctx, layout.BlobTmpDir()); err != nil {
		return nil, err
	}
	retained, cleanErr := blobs.CleanTmp()
	if err := errors.Join(cleanErr, retained); err != nil {
		return nil, err
	}
	vault := &Vault{
		vaultRoot: config.Root, root: root, lock: lock, spoolLock: spoolLock, metadata: metadata, blobs: blobs,
		emailSpoolParent: layout.BlobTmpDir(),
		owned:            owned,
		lifecycle:        corestore.NewWaitRWMutex(), mutation: corestore.NewWaitRWMutex(), preservation: corestore.NewWaitRWMutex(),
	}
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
		metadata, blobs, "embedded:operator")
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
		metadata, blobs, "embedded:operator")
	if err != nil {
		return nil, err
	}
	if _, exists := profiles[captionName]; exists {
		return nil, fmt.Errorf("configured processing profile %q conflicts with the built-in media profile", captionName)
	}
	profiles[captionName] = captionProfile
	processingService, err := internalprocessing.NewService(ctx, internalprocessing.ServiceConfig{
		Catalog: metadata, Blobs: blobs, Gate: embeddedMutationGate{vault: vault},
		Profiles: profiles, SpoolDirectory: spoolDirectory, MediaMaxBytes: config.Processing.MediaMaxBytes,
	})
	if err != nil {
		return nil, err
	}
	vault.processing = processingService
	worker, err := internalprocessing.NewRenditionWorker(internalprocessing.RenditionWorkerConfig{
		Catalog: metadata, Blobs: blobs, Runtime: processingService.RenditionRuntimes(),
		Gate: embeddedMutationGate{vault: vault}, Owner: "embedded-rendition-" + metadata.VaultID(),
		LeaseDuration: 5 * time.Minute, IdleDelay: 25 * time.Millisecond,
	})
	if err != nil {
		return nil, err
	}
	var embeddingWorker *internalprocessing.EmbeddingWorker
	embeddingRuntimes := processingService.EmbeddingRuntimes()
	if embeddingRuntimes.Ready() {
		embeddingWorker, err = internalprocessing.NewEmbeddingWorker(
			internalprocessing.EmbeddingWorkerConfig{
				Catalog: metadata, Authority: metadata, Blobs: blobs, GenerationBlobs: blobs,
				Runtime: embeddingRuntimes, Gate: embeddedMutationGate{vault: vault},
				Owner: "embedded-embedding-" + metadata.VaultID(), LeaseDuration: 5 * time.Minute,
				IdleDelay: 25 * time.Millisecond, RetryLimit: 3, RetryBaseDelay: time.Second,
				MaxRetryDelay: 30 * time.Second, AttemptLifetime: 30 * time.Minute,
				MaxRows: 100_000, MaxDimensions: 1_048_576, MaxVectorBlobBytes: 64 << 20,
				DescriptorFingerprints: embeddingRuntimes.Fingerprints(),
			})
		if err != nil {
			return nil, err
		}
	}
	// Workers belong to the vault and run until Close, after New returns.
	workerContext, cancelWorkers := context.WithCancel(context.Background())
	vault.processingCancel = cancelWorkers
	packageMailbox := mailbox.Service{Store: metadata, Blobs: blobs}
	packageWorker, err := internalprocessing.NewPackageImportWorker(internalprocessing.PackageImportConfig{
		Catalog: metadata, Blobs: blobs, Mutate: embeddedMutationGate{vault: vault}.MutateContext,
		Owner: "embedded-package-import-worker-" + metadata.VaultID(), LeaseDuration: 5 * time.Minute,
		IdleDelay: 25 * time.Millisecond,
		OpenContainer: func(ctx context.Context, owner, id string) (io.ReaderAt, int64, error) {
			container, err := metadata.MailboxContainer(ctx, owner, id)
			if err != nil {
				return nil, 0, err
			}
			if container.Format != "zip" || container.State != "sealed" {
				return nil, 0, corestore.ErrMailboxConflict
			}
			reader, err := packageMailbox.ReaderAt(ctx, container)
			return reader, container.Size, err
		},
	})
	if err != nil {
		return nil, err
	}
	mediaContinuations := &internalprocessing.Backfill[processingstore.MediaPublicationReceipt]{
		Name: "media-continuations", Page: 50, IdleDelay: 25 * time.Millisecond,
		WriteRevision: metadata.WriteRevision,
		List:          processingService.MediaProcessingTargets,
		Key:           func(receipt processingstore.MediaPublicationReceipt) string { return receipt.OperationID },
		Process:       processingService.ContinueMediaProcessing,
	}
	indexWorker, err := internalprocessing.NewIndexWorker(internalprocessing.IndexWorkerConfig{
		Catalog: metadata, Mutate: embeddedMutationGate{vault: vault}.MutateContext,
		Retryable: func(err error) bool {
			return !errors.Is(err, packstore.ErrPhysicalCorrupt) && !errors.Is(err, packstore.ErrStoreFenced)
		},
		ReadVectorSet: func(ctx context.Context, member processingstore.VectorIndexMember) ([]byte, error) {
			return metadata.ReadVectorIndexVectorSet(ctx, blobs, member)
		},
		Owner: "embedded-vector-index-" + metadata.VaultID(), BuildLease: 30 * time.Minute,
		ReaderLease: 5 * time.Minute, IdleDelay: time.Second,
	})
	if err != nil {
		return nil, err
	}
	// Plain text becomes searchable without a processing profile.
	textWorker, err := internalprocessing.NewTextExtractWorker(
		metadata, blobs, embeddedMutationGate{vault: vault}.MutateContext)
	if err != nil {
		return nil, err
	}
	vault.startProcessingWorker(workerContext, textWorker.Run)
	vault.startProcessingWorker(workerContext, packageWorker.Run)
	vault.startProcessingWorker(workerContext, worker.Run)
	vault.startProcessingWorker(workerContext, mediaContinuations.Run)
	vault.startProcessingWorker(workerContext, indexWorker.Run)
	if embeddingWorker != nil {
		vault.startProcessingWorker(workerContext, embeddingWorker.Run)
	}
	return vault, nil
}

func (v *Vault) startProcessingWorker(ctx context.Context, run func(context.Context) error) {
	v.processingWG.Go(func() {
		if err := run(ctx); err != nil && !errors.Is(err, context.Canceled) {
			v.processingErrMu.Lock()
			v.processingErr = errors.Join(v.processingErr, err)
			v.processingErrMu.Unlock()
		}
	})
}

type embeddedMutationGate struct{ vault *Vault }

// MutateContext runs one change to the vault. On the local disk changes wait
// for each other, because the cleanup after a refused write can delete content
// that another write is about to record. Nothing deletes from an object store,
// and storing there takes a network request, so changes overlap and only the
// catalog puts their transactions in order.
func (gate embeddedMutationGate) MutateContext(ctx context.Context, fn func() error) error {
	if !gate.vault.blobs.UsesObjects() {
		return gate.exclusive(ctx, fn)
	}
	if err := gate.vault.mutation.RLock(ctx); err != nil {
		return err
	}
	defer gate.vault.mutation.RUnlock()
	return fn()
}

func (gate embeddedMutationGate) MaintainContext(ctx context.Context, fn func() error) error {
	return gate.exclusive(ctx, fn)
}

func (gate embeddedMutationGate) CaptureContext(ctx context.Context, fn func() error) error {
	return gate.exclusive(ctx, fn)
}

func (gate embeddedMutationGate) exclusive(ctx context.Context, fn func() error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := gate.vault.mutation.Lock(ctx); err != nil {
		return err
	}
	defer gate.vault.mutation.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	return fn()
}

// Close waits for active operations and readers, then releases storage and
// the upload directory and vault hierarchy locks. It is safe to call more than once.
func (v *Vault) Close() error {
	if v == nil {
		return nil
	}
	// Close has no caller context, and it must outlast cancellation: a vault
	// left half-closed would keep its storage and hierarchy locks.
	ctx := context.Background()
	if err := v.lifecycle.Lock(ctx); err != nil {
		return err
	}
	defer v.lifecycle.Unlock()
	if v.closed {
		return nil
	}
	v.closed = true
	if v.processingCancel != nil {
		// Finish admitted mutations before canceling their transaction contexts.
		if err := v.mutation.Lock(ctx); err != nil {
			return err
		}
		v.processingCancel()
		v.mutation.Unlock()
	}
	v.processingWG.Wait()
	v.processingErrMu.Lock()
	workerErr := v.processingErr
	v.processingErrMu.Unlock()
	closeErr := errors.Join(workerErr, v.blobs.Close(), v.metadata.Close(), v.spoolLock.Release(), v.lock.Release(), v.root.Close())
	if v.owned != nil {
		closeErr = errors.Join(closeErr, v.owned.Release())
	}
	return closeErr
}

// SQLiteDriver reports the adapter selected for this vault. PostgreSQL vaults
// return an empty string.
func (v *Vault) SQLiteDriver() string {
	if v == nil || v.metadata == nil {
		return ""
	}
	driver := v.metadata.SQLiteDriver()
	if driver == nil {
		return ""
	}
	return driver.Name()
}

// ID reports the stable logical vault identity preserved by metadata export,
// backup, and restore. It is independent of the vault's filesystem root.
func (v *Vault) ID() string {
	if v == nil || v.metadata == nil {
		return ""
	}
	return v.metadata.VaultID()
}

// Stat resolves a live virtual path to its stable node projection.
func (v *Vault) Stat(ctx context.Context, virtualPath string) (Node, error) {
	if err := v.begin(ctx); err != nil {
		return Node{}, err
	}
	defer v.lifecycle.RUnlock()
	node, err := v.metadata.NodeByPath(ctx, virtualPath)
	if err != nil {
		return Node{}, err
	}
	return fromStoreNode(node), nil
}

// Children lists one bounded page of a directory's live children, directories
// first and then files, name-sorted within each kind.
func (v *Vault) Children(
	ctx context.Context, directoryID int64, opts ChildrenOptions,
) (ChildrenPage, error) {
	if err := v.begin(ctx); err != nil {
		return ChildrenPage{}, err
	}
	defer v.lifecycle.RUnlock()
	limit := opts.Limit
	if limit == 0 {
		limit = DefaultChildrenLimit
	}
	children, total, err := v.metadata.ChildrenPage(ctx, directoryID, limit, opts.Offset)
	if err != nil {
		return ChildrenPage{}, err
	}
	page := ChildrenPage{
		Items: make([]Node, 0, len(children)), Total: total, Limit: limit, Offset: opts.Offset,
	}
	for _, child := range children {
		page.Items = append(page.Items, fromStoreNode(child))
	}
	return page, nil
}

func (v *Vault) Versions(
	ctx context.Context, nodeID int64, opts VersionsOptions,
) (VersionsPage, error) {
	if err := v.begin(ctx); err != nil {
		return VersionsPage{}, err
	}
	defer v.lifecycle.RUnlock()
	limit := opts.Limit
	if limit == 0 {
		limit = DefaultVersionsLimit
	}
	versions, total, err := v.metadata.ContentVersions(ctx, nodeID, limit, opts.Offset)
	if err != nil {
		return VersionsPage{}, err
	}
	page := VersionsPage{Items: make([]ContentVersion, 0, len(versions)), Total: total, Limit: limit, Offset: opts.Offset}
	for _, version := range versions {
		page.Items = append(page.Items, fromStoreVersion(version))
	}
	return page, nil
}

// SourceMetadata returns durable metadata extracted from the original bytes
// of one exact immutable content version. The result includes sensitive local
// fields; the embedding application is responsible for disclosure policy.
func (v *Vault) SourceMetadata(ctx context.Context, versionID string) (SourceMetadata, error) {
	if err := v.begin(ctx); err != nil {
		return SourceMetadata{}, err
	}
	defer v.lifecycle.RUnlock()
	view, err := v.metadata.ContentVersionSourceMetadata(ctx, versionID)
	if err != nil {
		return SourceMetadata{}, err
	}
	return fromStoreSourceMetadata(view), nil
}

// EnsureSourceMetadata returns current local metadata for one exact immutable
// content version. When no metadata is active for the current extractor,
// it verifies and processes the bytes synchronously before returning. Retrying the
// same version and extractor generation is idempotent. The call holds the
// vault mutation lock for the whole extraction, so writes and maintenance
// wait behind it.
func (v *Vault) EnsureSourceMetadata(ctx context.Context, versionID string) (SourceMetadata, error) {
	if err := v.begin(ctx); err != nil {
		return SourceMetadata{}, err
	}
	defer v.lifecycle.RUnlock()
	if err := v.mutation.Lock(ctx); err != nil {
		return SourceMetadata{}, err
	}
	defer v.mutation.Unlock()
	if err := ctx.Err(); err != nil {
		return SourceMetadata{}, err
	}
	version, err := v.metadata.ContentVersionByID(ctx, versionID)
	if err != nil {
		return SourceMetadata{}, err
	}
	view, err := v.metadata.ContentVersionSourceMetadata(ctx, versionID)
	if err == nil && view.Generation.ExtractorFingerprint == internalprocessing.SourceMetadataExtractorFingerprint {
		return fromStoreSourceMetadata(view), nil
	}
	if err != nil && !errors.Is(err, ErrNotFound) {
		return SourceMetadata{}, err
	}
	_, err = internalprocessing.BackfillSourceMetadataTargets(ctx, v.metadata, v.blobs, v.emailSpoolParent, []photostore.SourceMetadataTarget{{
		SourceSHA256: version.BlobHash,
		Size:         version.Size,
	}})
	if err != nil {
		if internalprocessing.IsSourceContentUnavailable(err) {
			return SourceMetadata{}, fmt.Errorf(
				"ensuring source metadata for content version %q: %w: %w",
				versionID, ErrContentUnavailable, err,
			)
		}
		return SourceMetadata{}, fmt.Errorf("ensuring source metadata for content version %q: %w", versionID, err)
	}
	if v.testAfterSourceMetadataPublication != nil {
		v.testAfterSourceMetadataPublication()
	}
	view, err = v.metadata.ContentVersionSourceMetadata(ctx, versionID)
	if err != nil {
		return SourceMetadata{}, err
	}
	return fromStoreSourceMetadata(view), nil
}

// VisualPreview returns the active canonical preview result for one exact
// immutable content version, including unsupported and failed outcomes.
func (v *Vault) VisualPreview(ctx context.Context, versionID string) (VisualPreview, error) {
	if err := v.begin(ctx); err != nil {
		return VisualPreview{}, err
	}
	defer v.lifecycle.RUnlock()
	view, err := v.metadata.ContentVersionVisualPreview(ctx, versionID)
	if err != nil {
		return VisualPreview{}, err
	}
	return fromStoreVisualPreview(view), nil
}

// EnsureVisualPreview returns the active preview for one exact immutable
// content version, producing and publishing it synchronously when the current
// built-in recipe has not processed those bytes. A recorded recipe is reused
// without replacing a head published by another recipe.
func (v *Vault) EnsureVisualPreview(ctx context.Context, versionID string) (VisualPreview, error) {
	if err := v.begin(ctx); err != nil {
		return VisualPreview{}, err
	}
	defer v.lifecycle.RUnlock()
	if err := v.mutation.Lock(ctx); err != nil {
		return VisualPreview{}, err
	}
	defer v.mutation.Unlock()
	if _, err := internalprocessing.EnsureVisualPreview(ctx, v.metadata, v.blobs, versionID, internalprocessing.CurrentVisualPreviewRecipe()); err != nil {
		return VisualPreview{}, visualPreviewProcessingError(err)
	}
	view, err := v.metadata.ContentVersionVisualPreview(ctx, versionID)
	if err != nil {
		return VisualPreview{}, err
	}
	return fromStoreVisualPreview(view), nil
}

// OpenVisualPreview opens verified canonical preview bytes for one exact
// immutable content version. Call VisualPreview to inspect terminal failures.
func (v *Vault) OpenVisualPreview(ctx context.Context, versionID string) (*VisualPreviewContent, error) {
	if err := v.begin(ctx); err != nil {
		return nil, err
	}
	view, err := v.metadata.ContentVersionVisualPreview(ctx, versionID)
	if err != nil {
		v.lifecycle.RUnlock()
		return nil, err
	}
	return v.openVisualPreviewView(ctx, versionID, view)
}

func (v *Vault) openVisualPreviewView(ctx context.Context, versionID string, view photostore.VisualPreviewView) (*VisualPreviewContent, error) {
	preview := fromStoreVisualPreview(view)
	if view.Generation.Preview.State != document.VisualPreviewReady {
		v.lifecycle.RUnlock()
		return nil, fmt.Errorf("visual preview for version %q is %s: %w",
			versionID, view.Generation.Preview.State, ErrVisualPreviewUnavailable)
	}
	output := view.Generation.Preview.Output
	reader, size, err := v.blobs.OpenStreamContext(ctx, output.BlobSHA256)
	if err != nil {
		closeErr := closeContentReader(reader)
		v.lifecycle.RUnlock()
		return nil, errors.Join(fmt.Errorf(
			"opening visual preview for version %q: %w: %w",
			versionID, ErrContentUnavailable, err,
		), closeErr)
	}
	if size != output.Size {
		closeErr := reader.Close()
		v.lifecycle.RUnlock()
		return nil, errors.Join(fmt.Errorf(
			"visual preview catalog size %d does not match physical size %d: %w",
			output.Size, size, ErrContentUnavailable,
		), closeErr)
	}
	return &VisualPreviewContent{
		Preview: preview,
		Reader:  &leasedReader{VerifiedReadCloser: reader, release: v.lifecycle.RUnlock},
	}, nil
}

// PutOptions controls one embedded content write. Expected is optional; when
// present, no node or version authority is granted unless both fields match
// the independently computed durable bytes. A positive IfRevision requires an
// existing file at that exact revision and rejects stale replacement attempts.
type PutOptions struct {
	MediaType  string
	Expected   *ContentIdentity
	IfRevision int64
}

// CreateOptions controls one immutable content creation. Expected is required;
// an existing path is idempotent only when bytes, size, and media type match.
type CreateOptions struct {
	MediaType string
	Expected  ContentIdentity
	// Provenance optionally records where this immutable document came from.
	// The source fact commits atomically with a newly created node and version.
	Provenance *ProvenanceSource
}

// Put stores a reader at an absolute virtual file path. Missing parent
// directories are created. An unchanged retry converges on the current
// version; changed bytes create a new immutable version on the same node. A
// positive IfRevision makes both unchanged and changed writes conditional on
// the existing file's current node revision.
func (v *Vault) Put(
	ctx context.Context, virtualPath string, content io.Reader, opts PutOptions,
) (PutReceipt, error) {
	return v.write(ctx, virtualPath, content, opts, false, nil)
}

// Create stores content only when virtualPath is absent. An identical retry,
// including any supplied provenance, returns the existing node and version;
// any different existing authority returns ErrContentConflict without
// appending history.
func (v *Vault) Create(
	ctx context.Context, virtualPath string, content io.Reader, opts CreateOptions,
) (PutReceipt, error) {
	expected := opts.Expected
	return v.write(ctx, virtualPath, content, PutOptions{
		MediaType: opts.MediaType, Expected: &expected,
	}, true, opts.Provenance)
}

// Provenance returns one bounded page of immutable origin facts for a file.
// The node, live path, count, and page come from one metadata snapshot. Path is
// empty when nodeID is in trash.
func (v *Vault) Provenance(
	ctx context.Context, nodeID int64, opts ProvenanceOptions,
) (ProvenancePage, error) {
	if err := v.begin(ctx); err != nil {
		return ProvenancePage{}, err
	}
	defer v.lifecycle.RUnlock()
	limit := opts.Limit
	if limit == 0 {
		limit = DefaultProvenanceLimit
	}
	page, err := v.metadata.NodeProvenance(ctx, nodeID, limit, opts.Offset)
	if err != nil {
		return ProvenancePage{}, err
	}
	result := ProvenancePage{
		Node: fromStoreNode(page.Node), Path: page.Path,
		Items: make([]ProvenanceFact, 0, len(page.Items)),
		Total: page.Total, Limit: page.Limit, Offset: page.Offset,
	}
	for _, fact := range page.Items {
		result.Items = append(result.Items, fromStoreProvenance(fact))
	}
	return result, nil
}

// AppendProvenance adds one immutable origin fact under the node revision
// precondition and returns the resulting node, fact, and live path.
func (v *Vault) AppendProvenance(
	ctx context.Context, nodeID int64, opts ProvenanceAppendOptions,
) (ProvenanceAppendReceipt, error) {
	if err := v.begin(ctx); err != nil {
		return ProvenanceAppendReceipt{}, err
	}
	defer v.lifecycle.RUnlock()
	if err := validateProvenanceSource(opts.Source); err != nil {
		return ProvenanceAppendReceipt{}, err
	}
	if opts.IfRevision < 0 {
		return ProvenanceAppendReceipt{}, errors.New("docbank provenance revision must not be negative")
	}
	ifRevision := corestore.UnconditionalRev
	if opts.IfRevision > 0 {
		ifRevision = opts.IfRevision
	}
	if err := v.mutation.Lock(ctx); err != nil {
		return ProvenanceAppendReceipt{}, err
	}
	defer v.mutation.Unlock()
	if err := ctx.Err(); err != nil {
		return ProvenanceAppendReceipt{}, err
	}
	result, err := v.metadata.AppendNodeProvenance(ctx, corestore.ProvenanceAppendInput{
		NodeID: nodeID, IfRevision: ifRevision, SourceKind: opts.Source.Kind,
		SourceDescription: opts.Source.Description, OriginalPath: opts.Source.Reference,
		OriginalMTime: provenanceStringPtr(opts.Source.ModifiedAt), Supersedes: opts.Supersedes,
	})
	if err != nil {
		return ProvenanceAppendReceipt{}, err
	}
	return ProvenanceAppendReceipt{
		Node: fromStoreNode(result.Node), Path: result.Path, Fact: fromStoreProvenance(result.Fact),
	}, nil
}

func provenanceStringPtr(value *time.Time) *string {
	if value == nil {
		return nil
	}
	result := value.UTC().Format(time.RFC3339Nano)
	return &result
}

// MkdirPath creates one directory at an absolute virtual path and returns it
// with its canonical path. The parent must already exist; it is resolved in
// the same transaction that creates the directory, so a concurrent ancestor
// move cannot redirect it. An existing node at the path returns ErrExists.
func (v *Vault) MkdirPath(ctx context.Context, virtualPath string) (MutationReceipt, error) {
	if err := v.begin(ctx); err != nil {
		return MutationReceipt{}, err
	}
	defer v.lifecycle.RUnlock()
	if err := v.mutation.Lock(ctx); err != nil {
		return MutationReceipt{}, err
	}
	defer v.mutation.Unlock()
	if err := ctx.Err(); err != nil {
		return MutationReceipt{}, err
	}
	node, canonicalPath, err := v.metadata.MkdirPath(ctx, virtualPath)
	if err != nil {
		return MutationReceipt{}, err
	}
	return MutationReceipt{Node: fromStoreNode(node), Path: canonicalPath}, nil
}

// MovePath renames or reparents one live path and returns its canonical new
// path. A positive IfRevision must match the source node exactly.
func (v *Vault) MovePath(
	ctx context.Context, from, to string, opts RevisionOptions,
) (MutationReceipt, error) {
	if err := v.begin(ctx); err != nil {
		return MutationReceipt{}, err
	}
	defer v.lifecycle.RUnlock()
	ifRevision, err := storeRevision(opts)
	if err != nil {
		return MutationReceipt{}, err
	}
	if err := v.mutation.Lock(ctx); err != nil {
		return MutationReceipt{}, err
	}
	defer v.mutation.Unlock()
	if err := ctx.Err(); err != nil {
		return MutationReceipt{}, err
	}
	node, canonicalPath, err := v.metadata.MovePathRevision(ctx, from, to, ifRevision)
	if err != nil {
		return MutationReceipt{}, err
	}
	return MutationReceipt{Node: fromStoreNode(node), Path: canonicalPath}, nil
}

// BatchMove validates and applies one final-state reorganization as a single
// metadata transaction. Results preserve request order. Path sources resolve
// inside the transaction; stable node sources require a positive revision.
func (v *Vault) BatchMove(
	ctx context.Context, moves []BatchMoveItem,
) ([]BatchMoveReceipt, error) {
	if err := v.begin(ctx); err != nil {
		return nil, err
	}
	defer v.lifecycle.RUnlock()
	requests := make([]store.BatchMoveRequest, len(moves))
	for index, move := range moves {
		requests[index] = store.BatchMoveRequest{
			SourcePath: move.SourcePath, NodeID: move.NodeID, IfRevision: move.IfRevision,
			DestinationPath: move.DestinationPath,
		}
	}
	if err := v.mutation.Lock(ctx); err != nil {
		return nil, err
	}
	defer v.mutation.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	results, err := v.metadata.BatchMove(ctx, requests)
	if err != nil {
		return nil, err
	}
	receipts := make([]BatchMoveReceipt, len(results))
	for index, result := range results {
		receipts[index] = BatchMoveReceipt{
			Node: fromStoreNode(result.Node), FromPath: result.FromPath, Path: result.Path,
		}
	}
	return receipts, nil
}

// TrashPath moves one live path and its subtree to trash, returning the
// canonical pre-trash path. A positive IfRevision must match the root node.
func (v *Vault) TrashPath(
	ctx context.Context, path string, opts RevisionOptions,
) (MutationReceipt, error) {
	if err := v.begin(ctx); err != nil {
		return MutationReceipt{}, err
	}
	defer v.lifecycle.RUnlock()
	ifRevision, err := storeRevision(opts)
	if err != nil {
		return MutationReceipt{}, err
	}
	if err := v.mutation.Lock(ctx); err != nil {
		return MutationReceipt{}, err
	}
	defer v.mutation.Unlock()
	if err := ctx.Err(); err != nil {
		return MutationReceipt{}, err
	}
	node, canonicalPath, err := v.metadata.TrashPathRevision(ctx, path, ifRevision)
	if err != nil {
		return MutationReceipt{}, err
	}
	return MutationReceipt{Node: fromStoreNode(node), Path: canonicalPath}, nil
}

// Restore returns a trash root or photo member to its recorded origin, suffixing conflicts.
// Photo members recover their group and containing trash folders with their other contents.
// A positive IfRevision must match the selected trashed node exactly.
func (v *Vault) Restore(
	ctx context.Context, nodeID int64, opts RevisionOptions,
) (MutationReceipt, error) {
	if err := v.begin(ctx); err != nil {
		return MutationReceipt{}, err
	}
	defer v.lifecycle.RUnlock()
	ifRevision, err := storeRevision(opts)
	if err != nil {
		return MutationReceipt{}, err
	}
	if err := v.mutation.Lock(ctx); err != nil {
		return MutationReceipt{}, err
	}
	defer v.mutation.Unlock()
	if err := ctx.Err(); err != nil {
		return MutationReceipt{}, err
	}
	node, canonicalPath, err := v.metadata.Restore(ctx, nodeID, ifRevision)
	if err != nil {
		return MutationReceipt{}, err
	}
	return MutationReceipt{Node: fromStoreNode(node), Path: canonicalPath}, nil
}

func storeRevision(opts RevisionOptions) (int64, error) {
	if opts.IfRevision < 0 {
		return 0, errors.New("docbank revision must not be negative")
	}
	if opts.IfRevision == 0 {
		return corestore.UnconditionalRev, nil
	}
	return opts.IfRevision, nil
}

// EmptyTrash previews or hard-deletes one finite batch of eligible trash
// roots. Subtrees cascade with their selected root; candidate and deletion
// counts therefore describe roots, not every descendant row. The batch
// that reports no More also removes the text extracted from deleted documents,
// so later backups leave it out.
func (v *Vault) EmptyTrash(
	ctx context.Context, opts TrashEmptyOptions,
) (TrashEmptyReport, error) {
	if err := v.begin(ctx); err != nil {
		return TrashEmptyReport{}, err
	}
	defer v.lifecycle.RUnlock()
	if opts.OlderThan < 0 {
		return TrashEmptyReport{}, errors.New("docbank trash age must not be negative")
	}
	if opts.MaxRoots < 0 {
		return TrashEmptyReport{}, errors.New("docbank maximum trash roots must not be negative")
	}
	maxRoots := opts.MaxRoots
	if maxRoots == 0 {
		maxRoots = DefaultTrashEmptyMaxRoots
	}
	if err := v.preservation.Lock(ctx); err != nil {
		return TrashEmptyReport{}, err
	}
	defer v.preservation.Unlock()
	if err := v.mutation.Lock(ctx); err != nil {
		return TrashEmptyReport{}, err
	}
	defer v.mutation.Unlock()
	if err := ctx.Err(); err != nil {
		return TrashEmptyReport{}, err
	}
	result, err := v.metadata.TrashEmptyBounded(ctx, opts.OlderThan, maxRoots, !opts.DryRun)
	if err != nil {
		return TrashEmptyReport{}, err
	}
	report := TrashEmptyReport{
		Candidates: result.Candidates,
		Held:       result.Held,
		Deleted:    result.Deleted,
		More:       result.More,
		DryRun:     opts.DryRun,
	}
	// Removing text rebuilds the search index, so batches share one removal.
	if !opts.DryRun && !result.More {
		// The deletion stands even when this fails; the next pass tries again.
		_, err = maintenance.CollectUnattachedText(ctx, v.metadata, v.blobs)
	}
	return report, err
}

// RepairContent replaces the physical bytes for one existing content identity
// after fully verifying trusted against its required SHA-256 and size. All
// nodes and historical versions keep referencing the same immutable identity.
func (v *Vault) RepairContent(
	ctx context.Context, identity ContentIdentity, trusted io.Reader,
) (RepairReceipt, error) {
	if err := v.begin(ctx); err != nil {
		return RepairReceipt{}, err
	}
	defer v.lifecycle.RUnlock()
	if v.blobs.UsesObjects() {
		return RepairReceipt{}, ErrObjectStorageUnsupported
	}
	if trusted == nil {
		return RepairReceipt{}, errors.New("docbank trusted repair reader is required")
	}
	parsed, err := packstore.ParseHash(identity.SHA256)
	if err != nil || parsed.String() != identity.SHA256 {
		return RepairReceipt{}, errors.New("repair content hash must be canonical lowercase SHA-256")
	}
	if identity.Size < 0 {
		return RepairReceipt{}, errors.New("repair content size must not be negative")
	}

	if err := v.preservation.Lock(ctx); err != nil {
		return RepairReceipt{}, err
	}
	defer v.preservation.Unlock()
	if err := v.mutation.Lock(ctx); err != nil {
		return RepairReceipt{}, err
	}
	defer v.mutation.Unlock()
	var receipt RepairReceipt
	err = v.blobs.WithMutation(ctx, func() error {
		membership, err := v.metadata.BlobInfo(ctx, identity.SHA256)
		if err != nil {
			return err
		}
		if membership.Size != identity.Size {
			return fmt.Errorf("blob %s: catalog size %d does not match repair size %d",
				identity.SHA256, membership.Size, identity.Size)
		}
		existing, err := v.metadata.PhysicalContent(ctx, identity.SHA256)
		if errors.Is(err, corestore.ErrPhysicalAuthorityMissing) {
			existing = corestore.PhysicalContent{LogicalBytes: membership.Size}
		} else if err != nil {
			return err
		}
		var written blob.WriteReceipt
		if existing.Kind == "loose" {
			var encoding packstore.LooseEncoding
			switch existing.Encoding {
			case looseEncodingRawName:
				encoding = packstore.LooseEncodingRaw
			case looseEncodingZstdName:
				encoding = packstore.LooseEncodingZstd
			default:
				return fmt.Errorf("blob %s has unknown loose encoding %q",
					identity.SHA256, existing.Encoding)
			}
			written, err = v.blobs.RepairContextWithEncoding(
				ctx, identity.SHA256, identity.Size, trusted, encoding,
			)
		} else {
			written, err = v.blobs.RepairContext(ctx, identity.SHA256, identity.Size, trusted)
		}
		if err != nil {
			return err
		}
		if v.testAfterRepairPublication != nil {
			v.testAfterRepairPublication()
		}
		physical, err := blobPhysical(written)
		if err != nil {
			return err
		}
		// Once verified bytes have replaced the canonical loose representation,
		// finish the authority handoff even if the request disconnects. Leaving
		// the catalog pointed at a retired representation would make valid bytes
		// unavailable until an operator repaired them again.
		commitCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		references, err := v.metadata.RepairBlobAuthority(
			commitCtx, identity.SHA256, identity.Size, physical,
		)
		if err != nil {
			return err
		}
		receipt = RepairReceipt{
			Computed: identity,
			Physical: PhysicalContent{
				Kind: "loose", Encoding: physical.Encoding,
				LogicalBytes: identity.Size, StoredBytes: physical.StoredBytes,
				PackEligible: physical.PackEligible,
			},
			ReferencesPreserved: references,
		}
		return nil
	})
	if err != nil {
		return RepairReceipt{}, err
	}
	return receipt, nil
}

func (v *Vault) write(
	ctx context.Context, virtualPath string, content io.Reader, opts PutOptions, immutable bool,
	provenance *ProvenanceSource,
) (PutReceipt, error) {
	if err := v.begin(ctx); err != nil {
		return PutReceipt{}, err
	}
	defer v.lifecycle.RUnlock()
	return v.writeHeld(ctx, virtualPath, content, opts, immutable, provenance)
}

// writeHeld performs a content write while its caller owns the vault lifecycle
// read lease. Internal composite operations use it to avoid reacquiring that
// lease while a pending close holds the writer queue.
func (v *Vault) writeHeld(
	ctx context.Context, virtualPath string, content io.Reader, opts PutOptions, immutable bool,
	provenance *ProvenanceSource,
) (PutReceipt, error) {
	if content == nil {
		return PutReceipt{}, errors.New("docbank content reader is required")
	}
	if !utf8.ValidString(opts.MediaType) {
		return PutReceipt{}, errors.New("docbank media type is not valid UTF-8")
	}
	if provenance != nil {
		snapshot := *provenance
		if provenance.ModifiedAt != nil {
			modifiedAt := *provenance.ModifiedAt
			snapshot.ModifiedAt = &modifiedAt
		}
		provenance = &snapshot
		if !immutable {
			return PutReceipt{}, errors.New("docbank provenance requires immutable creation")
		}
		if err := validateProvenanceSource(*provenance); err != nil {
			return PutReceipt{}, err
		}
	}
	parentPath, name, canonicalPath, err := normalizeVirtualFilePath(virtualPath)
	if err != nil {
		return PutReceipt{}, err
	}
	if opts.Expected != nil {
		parsed, parseErr := packstore.ParseHash(opts.Expected.SHA256)
		if parseErr != nil || parsed.String() != opts.Expected.SHA256 {
			return PutReceipt{}, errors.New("expected content hash must be canonical lowercase SHA-256")
		}
		if opts.Expected.Size < 0 {
			return PutReceipt{}, errors.New("expected content size must not be negative")
		}
	}
	if opts.IfRevision < 0 {
		return PutReceipt{}, errors.New("docbank put revision must not be negative")
	}

	if err := v.mutation.Lock(ctx); err != nil {
		return PutReceipt{}, err
	}
	defer v.mutation.Unlock()
	if opts.IfRevision > 0 {
		existing, lookupErr := v.metadata.NodeByPath(ctx, canonicalPath)
		if lookupErr != nil {
			return PutReceipt{}, lookupErr
		}
		if existing.IsDir() {
			return PutReceipt{}, fmt.Errorf("virtual path %q: %w", canonicalPath, corestore.ErrNotFile)
		}
		if existing.Revision != opts.IfRevision {
			return PutReceipt{}, fmt.Errorf(
				"virtual path %q at revision %d, expected %d: %w",
				canonicalPath, existing.Revision, opts.IfRevision, ErrStaleRevision,
			)
		}
	}
	var receipt PutReceipt
	var physicalCreated bool
	err = v.blobs.WithMutation(ctx, func() (resultErr error) {
		staged, stageErr := v.blobs.Stage(ctx, content)
		if stageErr != nil {
			return stageErr
		}
		hash, size := staged.Identity()
		// Publish last, so that a refused write stores nothing in an object store.
		publish := func() (corestore.BlobPhysical, error) {
			written, err := staged.Publish(ctx)
			if err != nil {
				return corestore.BlobPhysical{}, err
			}
			physical, err := blobPhysical(written)
			physicalCreated = physical.Created
			return physical, err
		}
		defer func() {
			discardErr := staged.Discard()
			if resultErr != nil {
				resultErr = errors.Join(resultErr, discardErr, v.removeUnrecordedLoose(ctx, hash))
				return
			}
			if receipt.Physical.Kind == "" {
				authority, authorityErr := v.metadata.PhysicalContent(ctx, hash)
				if authorityErr != nil {
					resultErr = authorityErr
					return
				}
				receipt.Physical = fromStorePhysical(authority)
			}
			if receipt.Physical.Kind == "packed" {
				// Metadata authority has committed. Redundant loose cleanup is
				// maintenance and must not turn durable success into failure.
				_ = v.blobs.Remove(hash)
			}
		}()
		receipt.Computed = ContentIdentity{SHA256: hash, Size: size}
		if opts.Expected != nil && opts.Expected.Size != size {
			return fmt.Errorf("expected %d bytes, computed %d: %w",
				opts.Expected.Size, size, ErrSizeMismatch)
		}
		if opts.Expected != nil && opts.Expected.SHA256 != hash {
			return fmt.Errorf("expected SHA-256 %s, computed %s: %w",
				opts.Expected.SHA256, hash, ErrDigestMismatch)
		}
		parent, mkdirErr := v.metadata.MkdirAll(ctx, parentPath)
		if mkdirErr != nil {
			return mkdirErr
		}

		existing, lookupErr := v.metadata.NodeByPath(ctx, canonicalPath)
		switch {
		case errors.Is(lookupErr, corestore.ErrNotFound):
			if opts.IfRevision > 0 {
				return lookupErr
			}
			physical, publishErr := publish()
			if publishErr != nil {
				return publishErr
			}
			var created corestore.ContentWriteReceipt
			var createErr error
			if provenance == nil {
				created, createErr = v.metadata.CreateFileWithReceipt(
					ctx, parent.ID, name, hash, size, opts.MediaType, physical,
				)
			} else {
				run, beginErr := v.metadata.BeginCallerSuppliedIngest(
					ctx, provenance.Kind, provenance.Description,
				)
				if beginErr != nil {
					return beginErr
				}
				created, createErr = v.metadata.IngestFileExactWithReceipt(
					ctx, run, parent.ID, name, hash, size, opts.MediaType,
					provenance.Reference, provenanceModifiedAt(provenance), physical,
				)
			}
			if createErr != nil {
				return createErr
			}
			receipt.Node = fromStoreNode(created.Node)
			receipt.Version = fromStoreVersion(created.Version)
			receipt.Physical = fromStorePhysical(created.Physical)
			receipt.Created = true
			if v.testAfterWriteCommit != nil {
				v.testAfterWriteCommit()
			}
			return nil
		case lookupErr != nil:
			return lookupErr
		case existing.IsDir():
			if immutable {
				return fmt.Errorf("virtual path %q names a directory: %w", canonicalPath, ErrContentConflict)
			}
			return fmt.Errorf("virtual path %q: %w", canonicalPath, corestore.ErrNotFile)
		case existing.BlobHash == hash && existing.Size == size && existing.MimeType == opts.MediaType:
			revision := existing.Revision
			if opts.IfRevision > 0 {
				revision = opts.IfRevision
			}
			physical, publishErr := publish()
			if publishErr != nil {
				return publishErr
			}
			var confirmed corestore.ContentWriteReceipt
			var confirmErr error
			if provenance == nil {
				confirmed, confirmErr = v.metadata.ConfirmContentWithReceipt(
					ctx, existing.ID, revision, hash, size, opts.MediaType, physical,
				)
			} else {
				confirmed, confirmErr = v.metadata.ConfirmIngestedContentWithReceipt(
					ctx, existing.ID, existing.Revision, hash, size, opts.MediaType,
					provenance.Kind, provenance.Description, provenance.Reference,
					provenanceModifiedAt(provenance), physical,
				)
			}
			if confirmErr != nil {
				if errors.Is(confirmErr, corestore.ErrProvenanceMismatch) {
					return fmt.Errorf("virtual path %q has different provenance: %w",
						canonicalPath, ErrContentConflict)
				}
				return confirmErr
			}
			receipt.Node = fromStoreNode(confirmed.Node)
			receipt.Version = fromStoreVersion(confirmed.Version)
			receipt.Physical = fromStorePhysical(confirmed.Physical)
			return nil
		default:
			if immutable {
				return fmt.Errorf("virtual path %q already has different content or media type: %w",
					canonicalPath, ErrContentConflict)
			}
			revision := existing.Revision
			if opts.IfRevision > 0 {
				revision = opts.IfRevision
			}
			physical, publishErr := publish()
			if publishErr != nil {
				return publishErr
			}
			updated, replaceErr := v.metadata.ReplaceContentWithReceipt(
				ctx, existing.ID, revision, hash, size, opts.MediaType, physical,
			)
			if replaceErr != nil {
				return replaceErr
			}
			receipt.Node = fromStoreNode(updated.Node)
			receipt.Version = fromStoreVersion(updated.Version)
			receipt.Physical = fromStorePhysical(updated.Physical)
			receipt.Replaced = true
			if v.testAfterWriteCommit != nil {
				v.testAfterWriteCommit()
			}
			return nil
		}
	})
	if err != nil {
		return receipt, err
	}
	receipt.PhysicalCreated = physicalCreated && receipt.Physical.Kind == "loose"
	return receipt, nil
}

func validateProvenanceSource(source ProvenanceSource) error {
	fields := []struct {
		name  string
		value string
	}{
		{name: "kind", value: source.Kind},
		{name: "description", value: source.Description},
		{name: "reference", value: source.Reference},
	}
	for _, field := range fields {
		if field.value == "" {
			return fmt.Errorf("docbank provenance source %s is required", field.name)
		}
		if !utf8.ValidString(field.value) {
			return fmt.Errorf("docbank provenance source %s is not valid UTF-8", field.name)
		}
	}
	if source.ModifiedAt != nil {
		encoded := source.ModifiedAt.UTC().Format(time.RFC3339Nano)
		parsed, err := time.Parse(time.RFC3339Nano, encoded)
		if err != nil || parsed.UTC().Format(time.RFC3339Nano) != encoded {
			return errors.New("docbank provenance source modified time is outside RFC3339Nano")
		}
	}
	return nil
}

func provenanceModifiedAt(source *ProvenanceSource) string {
	if source == nil || source.ModifiedAt == nil {
		return ""
	}
	return source.ModifiedAt.UTC().Format(time.RFC3339Nano)
}

func blobPhysical(receipt blob.WriteReceipt) (corestore.BlobPhysical, error) {
	encoding, err := receipt.EncodingName()
	if err != nil {
		return corestore.BlobPhysical{}, err
	}
	return corestore.BlobPhysical{
		Encoding: encoding, StoredBytes: receipt.StoredSize,
		PackEligible: receipt.PackEligible, MD5: receipt.MD5, Created: receipt.Created,
	}, nil
}

// LooseBacklog reports indexed loose content eligible for explicit packing.
func (v *Vault) LooseBacklog(ctx context.Context) (LooseBacklog, error) {
	if err := v.begin(ctx); err != nil {
		return LooseBacklog{}, err
	}
	defer v.lifecycle.RUnlock()
	backlog, err := v.metadata.LooseBacklog(ctx)
	if err != nil {
		return LooseBacklog{}, err
	}
	return fromStoreLooseBacklog(backlog), nil
}

func (v *Vault) removeUnrecordedLoose(ctx context.Context, hash string) error {
	if v.blobs.UsesObjects() {
		// Published objects are never deleted. See blob.Objects.
		return nil
	}
	// Cleanup runs after a failed put, including one failed by cancellation.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	recorded, err := v.metadata.HasBlob(ctx, hash)
	if err != nil {
		return fmt.Errorf("checking failed put cleanup for %s: %w", hash, err)
	}
	if recorded {
		physical, err := v.metadata.PhysicalContent(ctx, hash)
		if err != nil {
			return fmt.Errorf("checking failed put authority for %s: %w", hash, err)
		}
		if physical.Kind != "packed" {
			return nil
		}
	}
	if err := v.blobs.Remove(hash); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("cleaning failed put blob %s: %w", hash, err)
	}
	return nil
}

// OpenContent opens the current catalog-authorized bytes for a live file. The
// reader holds a vault lease until Close; bytes are authoritative only after
// terminal io.EOF or a successful Verify.
func (v *Vault) OpenContent(ctx context.Context, virtualPath string) (*Content, error) {
	if err := v.begin(ctx); err != nil {
		return nil, err
	}
	node, err := v.metadata.NodeByPath(ctx, virtualPath)
	if err != nil {
		v.lifecycle.RUnlock()
		return nil, err
	}
	if node.IsDir() {
		v.lifecycle.RUnlock()
		return nil, fmt.Errorf("virtual path %q: %w", virtualPath, corestore.ErrNotFile)
	}
	reader, size, err := v.blobs.OpenStreamContext(ctx, node.BlobHash)
	if err != nil {
		closeErr := closeContentReader(reader)
		v.lifecycle.RUnlock()
		return nil, errors.Join(fmt.Errorf(
			"opening content for virtual path %q: %w: %w",
			virtualPath, ErrContentUnavailable, err,
		), closeErr)
	}
	if size != node.Size {
		closeErr := reader.Close()
		v.lifecycle.RUnlock()
		return nil, errors.Join(fmt.Errorf(
			"catalog size %d does not match node size %d: %w",
			size, node.Size, ErrContentUnavailable,
		), closeErr)
	}
	return &Content{
		Node:   fromStoreNode(node),
		Reader: &leasedReader{VerifiedReadCloser: reader, release: v.lifecycle.RUnlock},
	}, nil
}

// OpenVersionContent opens the catalog-authorized bytes for one immutable
// content version. The reader holds a vault lease and uses the same verified
// read contract as OpenContent.
func (v *Vault) OpenVersionContent(ctx context.Context, versionID string) (*VersionContent, error) {
	if err := v.begin(ctx); err != nil {
		return nil, err
	}
	version, err := v.metadata.ContentVersionByID(ctx, versionID)
	if err != nil {
		v.lifecycle.RUnlock()
		return nil, err
	}
	reader, size, err := v.blobs.OpenStreamContext(ctx, version.BlobHash)
	if err != nil {
		closeErr := closeContentReader(reader)
		v.lifecycle.RUnlock()
		return nil, errors.Join(fmt.Errorf(
			"opening content version %q: %w: %w",
			versionID, ErrContentUnavailable, err,
		), closeErr)
	}
	if size != version.Size {
		closeErr := reader.Close()
		v.lifecycle.RUnlock()
		return nil, errors.Join(fmt.Errorf(
			"catalog size %d does not match version size %d: %w",
			size, version.Size, ErrContentUnavailable,
		), closeErr)
	}
	return &VersionContent{
		Version: fromStoreVersion(version),
		Reader:  &leasedReader{VerifiedReadCloser: reader, release: v.lifecycle.RUnlock},
	}, nil
}

// OpenVersionContentRange opens a bounded decoded logical byte range from one
// exact immutable content version. An object store sends only the range. Raw
// loose content uses native offsets; compressed loose content decodes to a
// temporary file and packed content decodes into memory in full before the
// range is served. A range outside the version returns ErrInvalidContentRange;
// a stream that ends early returns io.ErrUnexpectedEOF. A partial range proves
// catalog authorization and slice bounds, not whole-object integrity.
func (v *Vault) OpenVersionContentRange(
	ctx context.Context, versionID string, opts ContentRangeOptions,
) (*VersionContentRange, error) {
	if err := v.begin(ctx); err != nil {
		return nil, err
	}
	version, err := v.metadata.ContentVersionByID(ctx, versionID)
	if err != nil {
		v.lifecycle.RUnlock()
		return nil, err
	}
	if opts.Offset < 0 || opts.Length <= 0 ||
		opts.Offset > version.Size ||
		opts.Length > version.Size-opts.Offset {
		v.lifecycle.RUnlock()
		return nil, fmt.Errorf(
			"version %q offset=%d length=%d size=%d: %w",
			versionID, opts.Offset, opts.Length, version.Size,
			ErrInvalidContentRange,
		)
	}
	reader, err := v.openContentRange(ctx, version, opts)
	if err != nil {
		v.lifecycle.RUnlock()
		return nil, fmt.Errorf(
			"opening content version range %q: %w: %w",
			versionID, ErrContentUnavailable, err,
		)
	}
	return &VersionContentRange{
		Version: fromStoreVersion(version),
		Offset:  opts.Offset,
		Length:  opts.Length,
		Reader: newLeasedLimitedReader(
			reader, opts.Length, v.lifecycle.RUnlock,
		),
	}, nil
}

// openContentRange returns the version's content starting at opts.Offset. It
// can continue past opts.Length, so the caller limits it.
func (v *Vault) openContentRange(
	ctx context.Context, version corestore.ContentVersion, opts ContentRangeOptions,
) (io.ReadCloser, error) {
	if reader, ok := v.blobs.OpenObjectRange(ctx, version.BlobHash, opts.Offset, opts.Length); ok {
		return reader, nil
	}
	reader, size, err := v.blobs.OpenSeekableContext(ctx, version.BlobHash)
	if err != nil {
		return nil, err
	}
	if size != version.Size {
		return nil, errors.Join(fmt.Errorf(
			"physical size %d does not match version size %d", size, version.Size,
		), reader.Close())
	}
	if _, err := reader.Seek(opts.Offset, io.SeekStart); err != nil {
		return nil, errors.Join(fmt.Errorf("seeking to offset %d: %w", opts.Offset, err), reader.Close())
	}
	return reader, nil
}

type leasedLimitedReader struct {
	source   io.ReadCloser
	limited  *io.LimitedReader
	release  func()
	once     sync.Once
	closeErr error
}

func newLeasedLimitedReader(
	source io.ReadCloser, length int64, release func(),
) *leasedLimitedReader {
	return &leasedLimitedReader{
		source:  source,
		limited: &io.LimitedReader{R: source, N: length},
		release: release,
	}
}

func (r *leasedLimitedReader) Read(p []byte) (int, error) {
	n, err := r.limited.Read(p)
	if errors.Is(err, io.EOF) && r.limited.N > 0 {
		err = io.ErrUnexpectedEOF
	}
	return n, err
}

func (r *leasedLimitedReader) Close() error {
	r.once.Do(func() {
		r.closeErr = r.source.Close()
		r.release()
	})
	return r.closeErr
}

func closeContentReader(reader packstore.VerifiedReadCloser) error {
	if reader == nil {
		return nil
	}
	return reader.Close()
}

// Pack explicitly moves authorized loose content into managed immutable packs.
// It also performs the same reconciliation and repair pass as the standalone
// storage pack operation. Ordinary Put calls remain loose until Pack is called.
func (v *Vault) Pack(ctx context.Context, opts PackOptions) (PackReport, error) {
	if err := v.begin(ctx); err != nil {
		return PackReport{}, err
	}
	defer v.lifecycle.RUnlock()
	if v.blobs.UsesObjects() {
		return PackReport{}, ErrObjectStorageUnsupported
	}
	if err := v.preservation.Lock(ctx); err != nil {
		return PackReport{}, err
	}
	defer v.preservation.Unlock()
	if err := v.mutation.Lock(ctx); err != nil {
		return PackReport{}, err
	}
	defer v.mutation.Unlock()
	report, err := maintenance.Pack(ctx, v.metadata, v.blobs, opts.MaxBytes)
	out := fromPackStats(report.Stats)
	out.More = report.More
	return out, err
}

func (v *Vault) begin(ctx context.Context) error {
	if v == nil {
		return ErrClosed
	}
	if err := v.lifecycle.RLock(ctx); err != nil {
		return err
	}
	if v.closed {
		v.lifecycle.RUnlock()
		return ErrClosed
	}
	if v.owned.Lost() {
		v.lifecycle.RUnlock()
		return ErrOwnershipLost
	}
	return nil
}

func normalizeVirtualFilePath(value string) (parent, name, canonical string, err error) {
	if !strings.HasPrefix(value, "/") || value == "/" || strings.HasSuffix(value, "/") {
		return "", "", "", errors.New("docbank file path must be absolute and name a file")
	}
	parts := strings.Split(value[1:], "/")
	for i, part := range parts {
		if part == "" {
			return "", "", "", errors.New("docbank file path contains an empty segment")
		}
		parts[i], err = vaultrecord.NormalizeName(part)
		if err != nil {
			return "", "", "", fmt.Errorf("docbank file path %q: %w", value, err)
		}
	}
	name = parts[len(parts)-1]
	canonical = "/" + strings.Join(parts, "/")
	parent = "/"
	if len(parts) > 1 {
		parent = "/" + strings.Join(parts[:len(parts)-1], "/")
	}
	return parent, name, canonical, nil
}

type leasedReader struct {
	VerifiedReadCloser

	once     sync.Once
	release  func()
	closeErr error
}

func (r *leasedReader) Close() error {
	r.once.Do(func() {
		r.closeErr = r.VerifiedReadCloser.Close()
		r.release()
	})
	return r.closeErr
}
