// Package blob adapts Kit's mixed loose-and-packed content-addressed store to
// docbank's existing ingest, API, GC, and verification interfaces.
package blob

import (
	"bufio"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/gabriel-vasile/mimetype"
	"go.kenn.io/kit/backup"
	"go.kenn.io/kit/pack"
	"go.kenn.io/kit/packstore"
)

// ErrInvalidHash reports a value that is not canonical lowercase SHA-256.
var ErrInvalidHash = packstore.ErrInvalidHash

const (
	// MaxIngestBytes is docbank's admission policy for a new loose object. It
	// is independent of the pack-frame ceiling. Kit backup represents larger
	// objects with bounded chunk recipes, up to this 64 TiB limit.
	MaxIngestBytes int64 = backup.MaxObjectBytes

	// MaxPackedBlobBytes is docbank's policy for packing, packed reads, and
	// packed restore. Larger admitted objects remain authoritative loose blobs.
	MaxPackedBlobBytes int64 = 64 << 20

	// ManagedLooseCompressionMinBytes and ManagedLooseCompressionMinSavingsPercent
	// are the standalone daemon's conservative loose-storage policy. Embedded
	// callers remain explicit: the public Config zero value keeps raw storage.
	ManagedLooseCompressionMinBytes          int64 = 4 << 10
	ManagedLooseCompressionMinSavingsPercent       = 10
)

// StorageLimits returns Kit's packed-read and maintenance limits with
// docbank's current packed-object policy.
func StorageLimits() packstore.Limits {
	limits := packstore.DefaultLimits()
	limits.BlobBytes = MaxPackedBlobBytes
	return limits
}

// Store owns docbank's durable loose writer and daemon-shared mixed reader.
// The maintainer and coordinator are exposed to the daemon integration, but
// physical maintenance remains unavailable to CLI processes directly.
type Store struct {
	dir         string
	layout      packstore.Layout
	catalog     packstore.Catalog
	loose       *packstore.LooseStore
	reader      *packstore.Store
	readBackend *packstore.FilesystemBackend
	maintainer  *packstore.Maintainer
	coordinator *packstore.Coordinator
	compression packstore.LooseCompressionOptions
	registry    *Registry
	// objects holds primary content when it is not on the local disk. The
	// local writer, primary backend, and maintainer are then nil.
	objects *objectPrimary

	locationLocksMu sync.Mutex
	locationLocks   map[string]*locationLock
}

type locationLock struct {
	token chan struct{}
	refs  int
}

func (s *Store) acquireLocation(
	ctx context.Context, storeID packstore.StoreID, hash packstore.Hash,
) (func(), error) {
	key := string(storeID) + "\x00" + hash.String()
	s.locationLocksMu.Lock()
	if s.locationLocks == nil {
		s.locationLocks = make(map[string]*locationLock)
	}
	lock := s.locationLocks[key]
	if lock == nil {
		lock = &locationLock{token: make(chan struct{}, 1)}
		s.locationLocks[key] = lock
	}
	lock.refs++
	s.locationLocksMu.Unlock()

	select {
	case lock.token <- struct{}{}:
	case <-ctx.Done():
		s.releaseLocationRef(key, lock)
		return nil, ctx.Err()
	}
	return func() {
		<-lock.token
		s.releaseLocationRef(key, lock)
	}, nil
}

func (s *Store) releaseLocationRef(key string, lock *locationLock) {
	s.locationLocksMu.Lock()
	defer s.locationLocksMu.Unlock()
	lock.refs--
	if lock.refs == 0 {
		delete(s.locationLocks, key)
	}
}

// ReadBackend returns one runtime-bound physical backend by stable store ID.
func (s *Store) ReadBackend(id packstore.StoreID) (packstore.ReadBackend, bool) {
	if catalog, ok := s.catalog.(primaryLocationCatalog); ok && s.objects != nil && id == catalog.PrimaryStoreID() {
		return s.objects, true
	}
	if catalog, ok := s.catalog.(primaryLocationCatalog); ok &&
		id == catalog.PrimaryStoreID() && s.readBackend != nil {
		// The built-in primary has implicit vault ownership rather than an
		// external namespace marker. Hide FilesystemBackend.StoreID (empty)
		// while retaining the complete verified read surface.
		return readBackendOnly{ReadBackend: s.readBackend}, true
	}
	if s.registry == nil {
		return nil, false
	}
	return s.registry.Backend(id)
}

type readBackendOnly struct{ packstore.ReadBackend }

// WritableBackend returns one runtime-bound destination by stable store ID.
func (s *Store) WritableBackend(id packstore.StoreID) (packstore.Backend, bool) {
	if catalog, ok := s.catalog.(primaryLocationCatalog); ok &&
		id == catalog.PrimaryStoreID() && s.readBackend != nil {
		return identifiedBackend{Backend: s.readBackend, id: id}, true
	}
	if s.registry == nil {
		return nil, false
	}
	return s.registry.WritableBackend(id)
}

// RepairBackend returns one freshly fenced backend that supports deliberate
// verified replacement of a damaged canonical loose object.
func (s *Store) RepairBackend(
	id packstore.StoreID,
) (packstore.RepairBackend, bool) {
	backend, ok := s.WritableBackend(id)
	if !ok {
		return nil, false
	}
	repair, ok := backend.(packstore.RepairBackend)
	if ok {
		return repair, true
	}
	if identified, ok := backend.(identifiedBackend); ok {
		repair, ok := identified.Backend.(packstore.RepairBackend)
		if ok {
			return identifiedRepairBackend{
				RepairBackend: repair, id: identified.id,
			}, true
		}
	}
	return nil, false
}

// RefreshStore performs a fresh secondary ownership observation.
func (s *Store) RefreshStore(ctx context.Context, id string) StoreObservation {
	if s.registry == nil {
		return StoreObservation{State: StoreUnbound, Detail: "store registry is unavailable"}
	}
	return s.registry.Refresh(ctx, id)
}

func (s *Store) detachRuntimeStore(id string) {
	if s.registry != nil {
		s.registry.DetachSpec(id)
	}
}

// SalvageBackend opens a fenced secondary only for explicit verified
// recovery. The caller owns and must close the returned backend.
func (s *Store) SalvageBackend(
	ctx context.Context, id packstore.StoreID,
) (packstore.ReadBackend, error) {
	if s.registry == nil {
		return nil, fmt.Errorf("%w: store registry is unavailable", packstore.ErrStoreUnavailable)
	}
	return s.registry.SalvageBackend(ctx, id)
}

type identifiedBackend struct {
	packstore.Backend

	id packstore.StoreID
}

func (b identifiedBackend) StoreID() packstore.StoreID { return b.id }

type identifiedRepairBackend struct {
	packstore.RepairBackend

	id packstore.StoreID
}

func (b identifiedRepairBackend) StoreID() packstore.StoreID { return b.id }

type primaryLocationCatalog interface {
	packstore.Catalog
	packstore.LocationResolver
	PrimaryStoreID() packstore.StoreID
	PrimaryOwnership() packstore.Ownership
}

// LooseCompressionOptions is docbank's application-neutral loose storage
// policy. The zero value preserves the legacy raw representation.
type LooseCompressionOptions struct {
	Enabled           bool
	MinBytes          int64
	MinSavingsPercent int
}

// Options controls physical blob storage without exposing Kit policy types to
// docbank's public package.
type Options struct {
	LooseCompression LooseCompressionOptions
	// Registry supplies daemon-loaded secondary bindings. Nil preserves the
	// embedded single-primary default.
	Registry *Registry
	// Objects holds primary content outside the local disk when set.
	Objects Objects
}

// ManagedOptions returns the standalone daemon's physical storage policy.
func ManagedOptions() Options {
	return Options{LooseCompression: LooseCompressionOptions{
		Enabled:           true,
		MinBytes:          ManagedLooseCompressionMinBytes,
		MinSavingsPercent: ManagedLooseCompressionMinSavingsPercent,
	}}
}

// ValidateOptions checks physical policy before a caller acquires vault
// ownership or creates storage state.
func ValidateOptions(opts Options) error {
	compression := opts.LooseCompression
	if compression.MinBytes < 0 {
		return errors.New("loose compression minimum bytes must not be negative")
	}
	if compression.MinSavingsPercent < 0 || compression.MinSavingsPercent > 100 {
		return errors.New("loose compression minimum savings percent must be between 0 and 100")
	}
	return nil
}

// WriteReceipt describes the physical result of one logical blob write.
type WriteReceipt struct {
	Hash         string
	MD5          string
	Size         int64
	Encoding     packstore.LooseEncoding
	StoredSize   int64
	Created      bool
	PackEligible bool
}

// EncodingName returns the stable application-facing name for the published
// loose representation.
func (r WriteReceipt) EncodingName() (string, error) {
	switch r.Encoding {
	case packstore.LooseEncodingRaw:
		return "raw", nil
	case packstore.LooseEncodingZstd:
		return "zstd", nil
	default:
		return "", fmt.Errorf("unknown loose encoding %d", r.Encoding)
	}
}

// New constructs the daemon-owned store over catalog membership and blobsDir.
func New(catalog packstore.Catalog, blobsDir string) (*Store, error) {
	return NewWithOptions(catalog, blobsDir, Options{})
}

// NewPreparedRestoreReader opens staged physical authority after a restore
// handoff has been prepared without consuming the marker that makes a crash
// before database publication recoverable.
func NewPreparedRestoreReader(catalog packstore.Catalog, blobsDir string) (*Store, error) {
	return newWithOptions(catalog, blobsDir, Options{}, readerPrepared)
}

// NewWithOptions constructs the daemon-owned store with explicit physical
// loose-storage policy.
func NewWithOptions(catalog packstore.Catalog, blobsDir string, opts Options) (*Store, error) {
	return newWithOptions(catalog, blobsDir, opts, readerOwner)
}

// NewExistingWithOptions opens writable storage with a preexisting, matching
// primary marker. It leaves marker publication to the installer or restore.
func NewExistingWithOptions(catalog primaryLocationCatalog, blobsDir string, opts Options) (*Store, error) {
	return newWithOptions(catalog, blobsDir, opts, readerExisting)
}

type readerMode uint8

const (
	readerOwner readerMode = iota
	readerPrepared
	readerExisting
)

// NewExistingReader opens existing primary authority without recovery or marker creation.
func NewExistingReader(catalog primaryLocationCatalog, blobsDir string, registry *Registry) (*Store, error) {
	return newWithOptions(catalog, blobsDir, Options{Registry: registry}, readerExisting)
}

func newWithOptions(
	catalog packstore.Catalog, blobsDir string, opts Options, mode readerMode,
) (*Store, error) {
	if err := ValidateOptions(opts); err != nil {
		return nil, err
	}
	layout, err := newLayout(blobsDir)
	if err != nil {
		return nil, err
	}
	var locations primaryLocationCatalog
	if catalogLocations, ok := catalog.(primaryLocationCatalog); ok {
		locations = catalogLocations
		ownership := locations.PrimaryOwnership()
		if err := ownership.Validate(); err != nil {
			return nil, fmt.Errorf("reading primary filesystem ownership: %w", err)
		}
		if mode == readerOwner {
			if err := RecoverPrimaryRestoreHandoff(
				context.Background(), blobsDir, &ownership, nil, nil,
			); err != nil {
				return nil, fmt.Errorf("recovering primary restore ownership: %w", err)
			}
		}
	}
	coordinator := packstore.NewCoordinator()
	maintainer, err := packstore.NewMaintainer(catalog, layout, packstore.MaintainerOptions{
		Coordinator: coordinator,
		Limits:      StorageLimits(),
	})
	if err != nil {
		return nil, fmt.Errorf("creating blob maintainer: %w", err)
	}
	loose, err := packstore.NewLooseStore(layout)
	if err != nil {
		_ = maintainer.Close()
		return nil, fmt.Errorf("creating loose blob store: %w", err)
	}
	reader := maintainer.Store()
	var readBackend *packstore.FilesystemBackend
	if locations != nil {
		ownership := locations.PrimaryOwnership()
		readBackend, err = packstore.NewFilesystemBackend(
			layout, packstore.FilesystemBackendOptions{
				ExpectedOwnership: &ownership, Limits: StorageLimits(),
			},
		)
		if err != nil {
			_ = maintainer.Close()
			return nil, fmt.Errorf("creating primary filesystem backend: %w", err)
		}
		actual, ownershipErr := readBackend.Ownership(context.Background())
		switch {
		case errors.Is(ownershipErr, fs.ErrNotExist) && mode != readerExisting:
			ownershipErr = readBackend.ReplaceOwnership(
				context.Background(), ownership, nil,
			)
		case ownershipErr == nil && actual != ownership:
			ownershipErr = fmt.Errorf(
				"%w: primary filesystem marker does not match catalog authority",
				packstore.ErrStoreFenced,
			)
		}
		if ownershipErr != nil {
			_ = readBackend.Close()
			_ = maintainer.Close()
			return nil, fmt.Errorf("attaching primary filesystem backend: %w", ExplainDriveFormat(ownershipErr))
		}
		reader, err = packstore.NewMultiStore(
			orderedResolver{
				resolver: locations, primaryID: locations.PrimaryStoreID(),
				registry: opts.Registry,
			},
			orderedRegistry{
				primaryID: locations.PrimaryStoreID(), primary: readBackend,
				secondaries: opts.Registry,
			},
			packstore.MultiStoreOptions{Limits: StorageLimits()},
		)
		if err != nil {
			_ = readBackend.Close()
			_ = maintainer.Close()
			return nil, fmt.Errorf("creating multi-location blob reader: %w", err)
		}
	}
	return &Store{dir: blobsDir, layout: layout, catalog: catalog, loose: loose,
		reader: reader, readBackend: readBackend,
		maintainer: maintainer, coordinator: coordinator,
		registry: opts.Registry,
		compression: packstore.LooseCompressionOptions{
			Enabled:           opts.LooseCompression.Enabled,
			MinBytes:          opts.LooseCompression.MinBytes,
			MinSavingsPercent: opts.LooseCompression.MinSavingsPercent,
		}}, nil
}

// StorageStats describes the daemon's current physical storage inventory.
// Packed dead bytes remain inside immutable packs until repack retires them.
type StorageStats struct {
	LooseBlobs        int
	LooseBytes        int64
	Packs             int
	PackStoredBytes   int64
	PackedBlobs       int64
	PackedRawBytes    int64
	PackedStoredBytes int64
	DeadPackedBytes   int64
}

// Stats reports loose files and catalog-authorized pack usage without opening
// or rewriting content.
func (s *Store) Stats(ctx context.Context) (StorageStats, error) {
	loose, err := s.List(ctx)
	if err != nil {
		return StorageStats{}, fmt.Errorf("counting loose blobs: %w", err)
	}
	usage, err := s.catalog.ListPackUsage(ctx)
	if err != nil {
		return StorageStats{}, fmt.Errorf("listing pack usage: %w", err)
	}
	stats := StorageStats{LooseBlobs: len(loose), Packs: len(usage)}
	for _, size := range loose {
		stats.LooseBytes += size
	}
	for _, pack := range usage {
		stats.PackStoredBytes += pack.StoredBytes
		stats.PackedBlobs += pack.LiveEntries
		stats.PackedRawBytes += pack.LiveRawBytes
		stats.PackedStoredBytes += pack.LiveStoredBytes
	}
	if stats.PackedStoredBytes > stats.PackStoredBytes {
		return StorageStats{}, errors.New("pack usage is inconsistent: live stored bytes exceed pack totals")
	}
	stats.DeadPackedBytes = stats.PackStoredBytes - stats.PackedStoredBytes
	return stats, nil
}

// newReaderStoreWithOptions constructs a mixed reader without a maintenance
// catalog. It is used by this package's focused physical-storage tests.
func newReaderStoreWithOptions(
	resolver packstore.Resolver, blobsDir string, opts Options,
) (*Store, error) {
	if err := ValidateOptions(opts); err != nil {
		return nil, err
	}
	layout, err := newLayout(blobsDir)
	if err != nil {
		return nil, err
	}
	loose, err := packstore.NewLooseStore(layout)
	if err != nil {
		return nil, fmt.Errorf("creating test loose blob store: %w", err)
	}
	reader, err := packstore.NewStore(resolver, layout, packstore.StoreOptions{Limits: StorageLimits()})
	if err != nil {
		return nil, fmt.Errorf("creating test mixed blob reader: %w", err)
	}
	return &Store{
		dir: blobsDir, layout: layout, loose: loose, reader: reader,
		compression: packstore.LooseCompressionOptions{
			Enabled:           opts.LooseCompression.Enabled,
			MinBytes:          opts.LooseCompression.MinBytes,
			MinSavingsPercent: opts.LooseCompression.MinSavingsPercent,
		},
	}, nil
}

func newLayout(blobsDir string) (packstore.Layout, error) {
	layout, err := packstore.NewLayout(blobsDir, packstore.LayoutOptions{
		Staging: packstore.StagingStoreDirectory, StagingDir: "tmp",
	})
	if err != nil {
		return packstore.Layout{}, fmt.Errorf("creating blob layout: %w", err)
	}
	return layout, nil
}

func (s *Store) tmpDir() string { return filepath.Join(s.dir, "tmp") }
func (s *Store) path(hash string) string {
	parsed, err := packstore.ParseHash(hash)
	if err != nil {
		return ""
	}
	return s.layout.LoosePath(parsed)
}

func validHash(hash string) bool {
	_, err := packstore.ParseHash(hash)
	return err == nil
}

// UsesObjects reports whether primary content is in an object store. Physical
// maintenance of local files is then unavailable, and Maintainer returns nil.
func (s *Store) UsesObjects() bool { return s.objects != nil }

// Maintainer returns the shared physical lifecycle engine.
func (s *Store) Maintainer() *packstore.Maintainer { return s.maintainer }

// RepackWithCatalog runs Kit's existing repack engine against a caller-scoped
// catalog view. It preserves the shared coordinator, layout, limits, and raw
// byte budget semantics while allowing a higher layer to bound source
// selection without materializing the complete pack catalog.
func (s *Store) RepackWithCatalog(
	ctx context.Context, catalog packstore.Catalog, opts packstore.RepackOptions,
) (stats packstore.RepackStats, retErr error) {
	if s.objects != nil {
		return stats, ErrObjectStorageUnsupported
	}
	deferred := &deferredRetirementCatalog{Catalog: catalog}
	maintainer, err := packstore.NewMaintainer(deferred, s.layout, packstore.MaintainerOptions{
		Coordinator: s.coordinator,
		Limits:      StorageLimits(),
	})
	if err != nil {
		return stats, fmt.Errorf("creating scoped blob maintainer: %w", err)
	}
	defer func() { retErr = errors.Join(retErr, maintainer.Close()) }()
	stats, err = maintainer.Repack(ctx, opts)
	retErr = err
	for _, packID := range deferred.attempted {
		_, statErr := os.Lstat(s.layout.PackPath(packID))
		if statErr == nil {
			continue
		}
		if !errors.Is(statErr, fs.ErrNotExist) {
			retErr = errors.Join(retErr,
				fmt.Errorf("checking retired pack %s: %w", packID, statErr))
			continue
		}
		deleted, deleteErr := catalog.DeleteEmptyPackRecord(ctx, packID)
		if deleteErr != nil {
			retErr = errors.Join(retErr, deleteErr)
			continue
		}
		if !deleted {
			retErr = errors.Join(retErr,
				fmt.Errorf("retired pack %s still has catalog mappings", packID))
		}
	}
	if retErr != nil {
		retErr = fmt.Errorf("repacking scoped blobs: %w", retErr)
	}
	return stats, retErr
}

// deferredRetirementCatalog keeps pack-record authority until Kit has
// physically retired the immutable pack. RepackWithCatalog performs the
// catalog deletion only after observing that the canonical path is absent.
type deferredRetirementCatalog struct {
	packstore.Catalog

	attempted []string
}

func (c *deferredRetirementCatalog) DeleteEmptyPackRecord(
	ctx context.Context, packID string,
) (bool, error) {
	entries, err := c.ListPackEntries(ctx, packID)
	if err != nil {
		return false, fmt.Errorf("listing pack %s before deferred retirement: %w", packID, err)
	}
	if len(entries) != 0 {
		return false, nil
	}
	c.attempted = append(c.attempted, packID)
	return true, nil
}

// Coordinator returns the process-local mutation/maintenance coordinator.
func (s *Store) Coordinator() *packstore.Coordinator { return s.coordinator }

// WithMutation holds one Kit mutation lease across fn. Callers acquire the
// application operation gate first; fn must not reenter this lease.
func (s *Store) WithMutation(ctx context.Context, fn func() error) error {
	if s.coordinator == nil {
		return fn()
	}
	lease, err := s.coordinator.AcquireMutation(ctx)
	if err != nil {
		return fmt.Errorf("acquiring blob mutation lease: %w", err)
	}
	return errors.Join(fn(), lease.Release())
}

// WithMaintenance excludes every mutation lease across one logical and
// physical cleanup boundary. fn must not invoke a Kit maintenance operation,
// because maintenance leases are deliberately non-reentrant.
func (s *Store) WithMaintenance(ctx context.Context, fn func() error) error {
	if s.coordinator == nil {
		return fn()
	}
	lease, err := s.coordinator.AcquireMaintenance(ctx)
	if err != nil {
		return fmt.Errorf("acquiring blob maintenance lease: %w", err)
	}
	return errors.Join(fn(), lease.Release())
}

// withMaintenance is the package-internal spelling retained for placement
// reconciliation, whose caller also holds the required location lock.
func (s *Store) withMaintenance(ctx context.Context, fn func() error) error {
	return s.WithMaintenance(ctx, fn)
}

// WriteContext streams r into durable canonical loose storage. The caller
// holds a mutation lease across the subsequent metadata transaction.
func (s *Store) WriteContext(ctx context.Context, r io.Reader) (string, int64, error) {
	receipt, err := s.WriteDetailedContext(ctx, r)
	return receipt.Hash, receipt.Size, err
}

// WriteDetailedContext writes one blob and reports its logical and physical
// representation. The caller holds a mutation lease across the subsequent
// metadata transaction.
func (s *Store) WriteDetailedContext(ctx context.Context, r io.Reader) (WriteReceipt, error) {
	if err := ctx.Err(); err != nil {
		return WriteReceipt{}, fmt.Errorf("writing blob: %w", err)
	}
	if s.objects != nil {
		return s.objects.write(ctx, s.tmpDir(), r)
	}
	opts := packstore.WriteOptions{
		Durability:  packstore.DurablePublication,
		Dedup:       packstore.VerifyTypeAndSize,
		MaxBytes:    MaxIngestBytes,
		Compression: s.compression,
	}
	// Identify complete small inputs before touching staging, including those
	// eligible for compression. Larger inputs stream through the same buffer.
	const readAheadBytes = 64 << 10
	buffered := bufio.NewReaderSize(contextReader{ctx: ctx, reader: r}, readAheadBytes)
	head, err := buffered.Peek(readAheadBytes)
	if err != nil && err != io.EOF { //nolint:errorlint // Match io.Copy: a wrapped EOF is a failure.
		return WriteReceipt{}, fmt.Errorf("reading blob prefix: %w", err)
	}
	complete := len(head) < readAheadBytes
	if complete && int64(len(head)) < opts.Compression.MinBytes {
		opts.Compression.Enabled = false
	} else if opts.Compression.Enabled {
		// Avoid staging videos and ZIPs twice.
		kind := mimetype.Detect(head)
		if strings.HasPrefix(kind.String(), "video/") || kind.Is("application/zip") {
			opts.Compression.Enabled = false
		}
	}
	if complete {
		result, err := s.loose.WriteBytes(ctx, head, opts)
		if err != nil {
			return WriteReceipt{}, fmt.Errorf("writing blob: %w", err)
		}
		receipt := writeReceipt(result)
		receipt.MD5 = md5Bytes(head)
		return receipt, nil
	}

	auxiliary := NewMD5Digest()
	result, err := s.loose.Write(ctx, io.TeeReader(buffered, auxiliary), opts)
	if err != nil {
		return WriteReceipt{}, fmt.Errorf("writing blob: %w", err)
	}
	receipt := writeReceipt(result)
	receipt.MD5 = auxiliary.MD5()
	return receipt, nil
}

// ReaderWithContext checks cancellation before each source read.
func ReaderWithContext(ctx context.Context, reader io.Reader) io.Reader {
	return contextReader{ctx: ctx, reader: reader}
}

// contextReader keeps read-ahead subject to cancellation between source reads,
// just like the subsequent copy into Kit's loose writer.
type contextReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.reader.Read(p)
}

// RepairContext verifies trusted bytes against one required logical identity
// before replacing its canonical loose representation. Catalog membership and
// packed authority remain unchanged until the caller records this receipt.
func (s *Store) RepairContext(
	ctx context.Context, hash string, size int64, trusted io.Reader,
) (WriteReceipt, error) {
	return s.repairContext(ctx, hash, size, trusted, s.compression)
}

// RepairContextWithEncoding repairs a loose object without changing its
// canonical representation. Preserving an already-authoritative loose name
// keeps the catalog truthful if the process stops after physical publication
// but before the caller's metadata transaction commits.
func (s *Store) RepairContextWithEncoding(
	ctx context.Context, hash string, size int64, trusted io.Reader,
	encoding packstore.LooseEncoding,
) (WriteReceipt, error) {
	var compression packstore.LooseCompressionOptions
	switch encoding {
	case packstore.LooseEncodingRaw:
	case packstore.LooseEncodingZstd:
		compression.Enabled = true
	default:
		return WriteReceipt{}, fmt.Errorf("repairing blob %s: unknown loose encoding %d", hash, encoding)
	}
	return s.repairContext(ctx, hash, size, trusted, compression)
}

func (s *Store) repairContext(
	ctx context.Context, hash string, size int64, trusted io.Reader,
	compression packstore.LooseCompressionOptions,
) (WriteReceipt, error) {
	if s.objects != nil {
		return WriteReceipt{}, ErrObjectStorageUnsupported
	}
	parsed, err := packstore.ParseHash(hash)
	if err != nil {
		return WriteReceipt{}, fmt.Errorf("blob hash %q: %w", hash, ErrInvalidHash)
	}
	auxiliary := NewMD5Digest()
	result, err := s.loose.Repair(ctx, io.TeeReader(trusted, auxiliary), packstore.LooseIdentity{
		Hash: parsed, Size: size,
	}, packstore.RepairOptions{
		Durability:  packstore.DurablePublication,
		Compression: compression,
		MaxBytes:    MaxIngestBytes,
	})
	if err != nil {
		return WriteReceipt{}, fmt.Errorf("repairing blob %s: %w", hash, err)
	}
	receipt := writeReceipt(result)
	receipt.MD5 = auxiliary.MD5()
	return receipt, nil
}

func writeReceipt(result packstore.WriteResult) WriteReceipt {
	return WriteReceipt{
		Hash: result.Hash.String(), Size: result.Size,
		Encoding: result.Encoding, StoredSize: result.StoredSize,
		Created: result.Created, PackEligible: result.Size <= MaxPackedBlobBytes,
	}
}

// OpenContext returns catalog-authorized loose or packed content.
func (s *Store) OpenContext(ctx context.Context, hash string) (io.ReadSeekCloser, error) {
	reader, _, err := s.OpenSeekableContext(ctx, hash)
	return reader, err
}

// OpenSeekableContext opens catalog-authorized decoded logical content and
// preserves its logical size for range consumers.
func (s *Store) OpenSeekableContext(
	ctx context.Context, hash string,
) (io.ReadSeekCloser, int64, error) {
	parsed, err := packstore.ParseHash(hash)
	if err != nil {
		return nil, 0, fmt.Errorf("blob hash %q: %w", hash, ErrInvalidHash)
	}
	reader, size, err := s.reader.Open(ctx, parsed)
	if err != nil {
		return nil, 0, fmt.Errorf("opening blob %s: %w", hash, err)
	}
	return reader, size, nil
}

// VerifySeekableSource hashes the complete logical content before random access.
func VerifySeekableSource(ctx context.Context, reader io.ReadSeeker, expectedSHA256 string, expectedSize int64) error {
	if _, err := reader.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("seeking to start: %w", err)
	}
	hasher := sha256.New()
	buffer := make([]byte, 128<<10)
	var read int64
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, err := reader.Read(buffer)
		if n > 0 {
			read += int64(n)
			_, _ = hasher.Write(buffer[:n])
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrNoProgress
		}
	}
	if read != expectedSize {
		return fmt.Errorf("length changed: catalog=%d read=%d", expectedSize, read)
	}
	if actual := hex.EncodeToString(hasher.Sum(nil)); actual != expectedSHA256 {
		return fmt.Errorf("SHA-256 changed: expected=%s actual=%s", expectedSHA256, actual)
	}
	return nil
}

// SeekReaderAt adapts a seekable source for sequential calls to ReadAt.
type SeekReaderAt struct {
	Seeker io.ReadSeeker
}

func (r *SeekReaderAt) ReadAt(target []byte, offset int64) (int, error) {
	if _, err := r.Seeker.Seek(offset, io.SeekStart); err != nil {
		return 0, err
	}
	return io.ReadFull(r.Seeker, target)
}

// OpenStreamContext returns catalog-authorized loose or packed content without
// buffering the complete object. The bytes become authoritative only after
// terminal EOF or a successful Verify call; an early Close reports incomplete
// verification and does not drain the stream.
func (s *Store) OpenStreamContext(
	ctx context.Context, hash string,
) (packstore.VerifiedReadCloser, int64, error) {
	parsed, err := packstore.ParseHash(hash)
	if err != nil {
		return nil, 0, fmt.Errorf("blob hash %q: %w", hash, ErrInvalidHash)
	}
	reader, size, err := s.reader.OpenStream(ctx, parsed)
	if err != nil {
		return nil, 0, fmt.Errorf("opening blob stream %s: %w", hash, err)
	}
	return reader, size, nil
}

// VerifyLocation independently re-hashes one exact catalog candidate. It does
// not fall back to another store, so maintenance can report damaged redundant
// copies instead of hiding them behind one healthy location.
func (s *Store) VerifyLocation(
	ctx context.Context, hash string, location packstore.ReadLocation,
) (bytesRead int64, resultErr error) {
	parsed, err := packstore.ParseHash(hash)
	if err != nil {
		return 0, fmt.Errorf("blob hash %q: %w", hash, ErrInvalidHash)
	}
	if err := location.Validate(); err != nil {
		return 0, fmt.Errorf("validating blob location: %w", err)
	}
	backend, ok := s.ReadBackend(location.StoreID)
	if !ok {
		return 0, fmt.Errorf(
			"%w: store %s is not available",
			packstore.ErrStoreUnavailable, location.StoreID,
		)
	}
	if objects, ok := backend.(*objectPrimary); ok && location.Loose != nil {
		// Reads stop at the recorded size, so they never see bytes after it.
		if err := objects.check(ctx, parsed, location.Loose.LogicalSize); err != nil {
			return 0, err
		}
	}
	var stream packstore.VerifiedReadCloser
	var logicalSize int64
	if location.Loose != nil {
		stream, logicalSize, err = backend.OpenLoose(ctx, parsed, *location.Loose)
	} else {
		stream, logicalSize, err = backend.OpenPack(ctx, parsed, *location.Pack)
	}
	if err != nil {
		return 0, fmt.Errorf("opening exact blob location: %w", err)
	}
	defer func() { resultErr = errors.Join(resultErr, stream.Close()) }()
	var expectedSize int64
	if location.Loose != nil {
		expectedSize = location.Loose.LogicalSize
	} else {
		expectedSize = location.Pack.RawLen
	}
	if logicalSize != expectedSize {
		return 0, packstore.ErrPhysicalCorrupt
	}
	bytesRead, err = io.Copy(io.Discard, stream)
	if err != nil {
		return bytesRead, err
	}
	if bytesRead != expectedSize {
		return bytesRead, packstore.ErrPhysicalCorrupt
	}
	if err := stream.Verify(); err != nil {
		return bytesRead, fmt.Errorf("verifying exact blob location: %w", err)
	}
	return bytesRead, nil
}

// Exists reports whether catalog-authorized content can be opened.
func (s *Store) Exists(ctx context.Context, hash string) (bool, error) {
	reader, err := s.OpenContext(ctx, hash)
	if err == nil {
		return true, reader.Close()
	}
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return false, err
}

// HasLoose reports, without syncing, whether bytes this process wrote are still
// loose. Local maintenance can remove or pack them. Nothing removes content from
// an object store, so there they always are.
func (s *Store) HasLoose(hash string, size int64) (bool, error) {
	if s.objects != nil {
		return true, nil
	}
	_, found, err := s.loose.Verify(packstore.Hash(hash), size, packstore.VerifyTypeAndSize, packstore.AtomicPublication)
	if err != nil {
		return false, fmt.Errorf("checking loose blob %s: %w", hash, err)
	}
	return found, nil
}

// Remove deletes the canonical loose copy durably. Packed authority, if any,
// remains until the application removes its catalog mapping transactionally.
func (s *Store) Remove(hash string) error {
	parsed, err := packstore.ParseHash(hash)
	if err != nil {
		return fmt.Errorf("blob hash %q: %w", hash, ErrInvalidHash)
	}
	if s.objects != nil {
		return ErrObjectStorageUnsupported
	}
	if err := s.loose.Remove(parsed, packstore.DurableRemoval); err != nil {
		return fmt.Errorf("removing blob %s: %w", hash, err)
	}
	return nil
}

// RemoveAllIfExists returns one flag per durably removed hash, true if a file
// was present. On error only the confirmed prefix is returned.
func (s *Store) RemoveAllIfExists(ctx context.Context, hashes []packstore.Hash) ([]bool, error) {
	if len(hashes) == 0 {
		return nil, nil
	}
	if s.objects != nil {
		return nil, ErrObjectStorageUnsupported
	}

	removed := make([]bool, 0, len(hashes))
	first := make(map[string]int)
	var dirs []string
	var err error
	for i, hash := range hashes {
		if err = ctx.Err(); err != nil {
			break
		}
		var present bool
		present, err = s.removeLoose(hash)
		if err != nil {
			break
		}
		removed = append(removed, present)
		dir := filepath.Dir(s.layout.LoosePath(hash))
		if _, seen := first[dir]; !seen {
			first[dir] = i
			dirs = append(dirs, dir)
		}
	}
	// A previous run may have unlinked a file but stopped before syncing
	// its directory. Confirm even missing files, including after cancellation.
	for _, dir := range dirs {
		if syncErr := pack.SyncDir(dir); syncErr != nil && !errors.Is(syncErr, fs.ErrNotExist) {
			return removed[:first[dir]], cmp.Or(err, fmt.Errorf("syncing blob directory %s: %w", dir, syncErr))
		}
	}
	return removed, err
}

func (s *Store) removeLoose(hash packstore.Hash) (bool, error) {
	if err := hash.Validate(); err != nil {
		return false, err
	}
	present := false
	for _, path := range []string{s.layout.LoosePath(hash), s.layout.CompressedLoosePath(hash)} {
		if _, err := os.Lstat(path); err == nil {
			present = true
		} else if !errors.Is(err, fs.ErrNotExist) {
			return false, fmt.Errorf("checking blob %s before removal: %w", hash, err)
		}
	}
	if err := s.loose.Remove(hash, packstore.BestEffortRemoval); err != nil {
		return false, fmt.Errorf("removing blob %s: %w", hash, err)
	}
	return present, nil
}

// LooseInventory records the complete physical footprint of every canonical
// representation found for one logical hash.
type LooseInventory struct {
	StoredBytes int64
	Files       int
}

// ListDetailed returns canonical loose objects only, including representation
// multiplicity. GC uses this to find interrupted writes that never gained a
// blobs row; pack files are deliberately excluded.
//
// The walk checks ctx before each directory read and file stat. When ctx ends
// it returns only the context error, never a partial inventory: GC would treat
// a missing hash as absent and a report would undercount.
func (s *Store) ListDetailed(ctx context.Context) (map[string]LooseInventory, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.objects != nil {
		return s.objects.list(ctx)
	}
	shards, err := os.ReadDir(s.dir)
	if err != nil {
		return nil, fmt.Errorf("reading blob dir: %w", err)
	}
	out := map[string]LooseInventory{}
	for _, shard := range shards {
		if !shard.IsDir() || len(shard.Name()) != 2 {
			continue // tmp/, packs/, and anything else that is not a shard
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		entries, err := os.ReadDir(filepath.Join(s.dir, shard.Name()))
		if err != nil {
			return nil, fmt.Errorf("reading blob shard %s: %w", shard.Name(), err)
		}
		for _, entry := range entries {
			name := entry.Name()
			isCompressed := strings.HasSuffix(name, ".zst")
			logicalName := name
			if isCompressed {
				logicalName = strings.TrimSuffix(name, ".zst")
			}
			if !validHash(logicalName) || logicalName[:2] != shard.Name() || !entry.Type().IsRegular() {
				continue
			}
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			info, err := entry.Info()
			if errors.Is(err, fs.ErrNotExist) {
				// Packing may remove a loose copy after the directory was read.
				continue
			}
			if err != nil {
				return nil, fmt.Errorf("reading blob %s: %w", logicalName, err)
			}
			// Interrupted replacement or repair can temporarily leave both
			// representations. GC removes both, so report their complete
			// physical footprint under the one logical hash.
			inventory := out[logicalName]
			inventory.StoredBytes += info.Size()
			inventory.Files++
			out[logicalName] = inventory
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// List returns the aggregate stored bytes for each logical loose hash.
func (s *Store) List(ctx context.Context) (map[string]int64, error) {
	detailed, err := s.ListDetailed(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[string]int64, len(detailed))
	for hash, inventory := range detailed {
		out[hash] = inventory.StoredBytes
	}
	return out, nil
}

// CleanTmp removes leftover loose staging files from interrupted writes. It
// returns removal failures separately from errors accessing the staging folder.
func (s *Store) CleanTmp() (retained error, err error) {
	info, err := os.Lstat(s.tmpDir())
	if err != nil {
		return nil, fmt.Errorf("checking blob tmp dir: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("blob tmp dir %s is a symlink; refusing to clean it", s.tmpDir())
	}
	entries, err := os.ReadDir(s.tmpDir())
	if err != nil {
		return nil, fmt.Errorf("reading blob tmp dir: %w", err)
	}
	for _, entry := range entries {
		if err := os.Remove(filepath.Join(s.tmpDir(), entry.Name())); err != nil {
			retained = errors.Join(retained, fmt.Errorf("removing stale temp file %s: %w", entry.Name(), err))
		}
	}
	return retained, nil
}

// Close releases the daemon's cached pack readers.
func (s *Store) Close() error {
	var closeErr error
	if s.readBackend != nil {
		closeErr = s.readBackend.Close()
	}
	if s.maintainer != nil {
		if err := s.maintainer.Close(); err != nil {
			closeErr = errors.Join(closeErr, fmt.Errorf("closing blob maintainer: %w", err))
		}
	}
	if s.reader != nil && (s.maintainer == nil || s.readBackend != nil) {
		if err := s.reader.Close(); err != nil {
			closeErr = errors.Join(closeErr, fmt.Errorf("closing mixed blob reader: %w", err))
		}
	}
	if s.registry != nil {
		if err := s.registry.Close(); err != nil {
			closeErr = errors.Join(closeErr, fmt.Errorf("closing secondary blob registry: %w", err))
		}
	}
	return closeErr
}
