package blob

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"strings"

	"go.kenn.io/kit/objectstore"
	"go.kenn.io/kit/pack"
	"go.kenn.io/kit/packstore"
)

const (
	objectOwnershipKey   = "ownership.json"
	objectContentPrefix  = "objects/"
	maxObjectMarkerBytes = 64 << 10
	objectInventoryPage  = 1000
)

// ErrObjectStorageUnsupported reports physical maintenance that needs local
// files, requested on a vault whose primary storage is an object store.
var ErrObjectStorageUnsupported = errors.New("operation needs local primary storage; this vault uses an object store")

// Objects is an immutable object store that can hold a vault's primary
// content. Publish must refuse to replace an existing key. Kit's local, S3, and
// Google Cloud Storage object stores satisfy it.
//
// It has no delete. A process can lose its vault to another at any moment, and
// nothing could stop a delete already under way from taking content that the
// next owner has just recorded.
type Objects interface {
	objectstore.ReadStore
	ListPage(ctx context.Context, prefix, token string, limit int) (objectstore.Page, error)
	Publish(ctx context.Context, key string, src io.ReadSeeker, size int64, digest [32]byte) (objectstore.Receipt, error)
}

func objectKey(hash packstore.Hash) string {
	return objectContentPrefix + hash.String()[:2] + "/" + hash.String()
}

// ReadObjectOwnership returns the marker that binds objects to one catalog, or
// an error wrapping objectstore.ErrNotFound when nothing claimed them.
func ReadObjectOwnership(ctx context.Context, objects Objects) (_ packstore.Ownership, retErr error) {
	body, meta, err := objectstore.Open(ctx, objects, objectOwnershipKey)
	if err != nil {
		return packstore.Ownership{}, fmt.Errorf("reading object storage ownership: %w", err)
	}
	defer func() { retErr = errors.Join(retErr, body.Close()) }()
	if meta.Size > maxObjectMarkerBytes {
		return packstore.Ownership{}, fmt.Errorf("object storage ownership marker has %d bytes: %w", meta.Size, packstore.ErrPhysicalCorrupt)
	}
	encoded, err := io.ReadAll(io.LimitReader(body, maxObjectMarkerBytes))
	if err != nil {
		return packstore.Ownership{}, fmt.Errorf("reading object storage ownership: %w", err)
	}
	ownership, err := packstore.ParseOwnership(encoded)
	if err != nil {
		return packstore.Ownership{}, fmt.Errorf("parsing object storage ownership: %w", err)
	}
	return ownership, nil
}

// ClaimObjects writes the marker that binds an empty object store to one
// catalog. The marker is never replaced.
func ClaimObjects(ctx context.Context, objects Objects, ownership packstore.Ownership) error {
	page, err := objects.ListPage(ctx, "", "", 1)
	if err != nil {
		return fmt.Errorf("checking object storage is empty: %w", err)
	}
	if len(page.Objects) != 0 {
		return fmt.Errorf("object storage already holds %q; use an empty prefix", page.Objects[0].Key)
	}
	encoded, err := packstore.MarshalOwnership(ownership)
	if err != nil {
		return fmt.Errorf("encoding object storage ownership: %w", err)
	}
	if _, err := objects.Publish(ctx, objectOwnershipKey, bytes.NewReader(encoded), int64(len(encoded)), sha256.Sum256(encoded)); err != nil {
		return fmt.Errorf("claiming object storage: %w", err)
	}
	return nil
}

// CheckObjectOwnership refuses objects another catalog owns.
func CheckObjectOwnership(ctx context.Context, objects Objects, expected packstore.Ownership) error {
	actual, err := ReadObjectOwnership(ctx, objects)
	if err != nil {
		return err
	}
	if actual != expected {
		return fmt.Errorf("object storage marker does not match the catalog: %w", packstore.ErrStoreFenced)
	}
	return nil
}

// NewWithObjects constructs the store for a catalog whose primary content is in
// objects. scratchDir holds uploads in progress and nothing durable.
func NewWithObjects(
	ctx context.Context, catalog primaryLocationCatalog, scratchDir string, objects Objects, registry *Registry,
) (*Store, error) {
	if err := CheckObjectOwnership(ctx, objects, catalog.PrimaryOwnership()); err != nil {
		return nil, err
	}
	primary := &objectPrimary{objects: objects, catalog: catalog}
	reader, err := packstore.NewMultiStore(
		orderedResolver{resolver: catalog, primaryID: catalog.PrimaryStoreID(), registry: registry},
		orderedRegistry{primaryID: catalog.PrimaryStoreID(), primary: primary, secondaries: registry},
		packstore.MultiStoreOptions{Limits: StorageLimits()},
	)
	if err != nil {
		return nil, fmt.Errorf("creating object storage reader: %w", err)
	}
	return &Store{
		dir: scratchDir, catalog: catalog, reader: reader, objects: primary,
		coordinator: packstore.NewCoordinator(), registry: registry,
	}, nil
}

// objectPrimary reads and writes a vault's primary content in an object store.
// Each request costs a network round trip, so it asks the store only what the
// catalog cannot answer.
type objectPrimary struct {
	objects Objects
	catalog packstore.LocationResolver
}

// OpenLoose streams one object and verifies its digest at the end.
func (p *objectPrimary) OpenLoose(
	ctx context.Context, expected packstore.Hash, location packstore.LooseLocation,
) (packstore.VerifiedReadCloser, int64, error) {
	if location.Encoding != packstore.LooseEncodingRaw {
		return nil, 0, fmt.Errorf("%w: object storage holds only raw content", packstore.ErrStoreUnavailable)
	}
	size := location.LogicalSize
	if size == 0 {
		// An empty object has no range to open.
		if err := p.check(ctx, expected, 0); err != nil {
			return nil, 0, err
		}
		return &verifiedObject{body: io.NopCloser(strings.NewReader("")), expected: expected, digest: sha256.New()}, 0, nil
	}
	body, err := p.objects.OpenRange(ctx, objectKey(expected), "", 0, size)
	if err != nil {
		// A range past the end of a shortened object does not open either.
		if damaged := p.check(ctx, expected, size); damaged != nil {
			return nil, 0, damaged
		}
		return nil, 0, classifyObjectError("opening object", err)
	}
	return &verifiedObject{body: body, expected: expected, remaining: size, digest: sha256.New()}, size, nil
}

// check reports an object that is missing, unreachable, or the wrong size.
func (p *objectPrimary) check(ctx context.Context, hash packstore.Hash, size int64) error {
	meta, err := p.objects.Inspect(ctx, objectKey(hash))
	if err != nil {
		return classifyObjectError("checking object", err)
	}
	if meta.Size != size {
		return fmt.Errorf("object %s has %d bytes, expected %d: %w", hash, meta.Size, size, packstore.ErrPhysicalCorrupt)
	}
	return nil
}

// CheckObjectSize reports content whose object is missing or has another size.
// Reading stops at the recorded size, so it does not notice bytes after it.
// Content on the local disk needs no check: reading it covers the whole file.
func (s *Store) CheckObjectSize(ctx context.Context, hash string, size int64) error {
	if s.objects == nil {
		return nil
	}
	parsed, err := packstore.ParseHash(hash)
	if err != nil {
		return fmt.Errorf("blob hash %q: %w", hash, ErrInvalidHash)
	}
	return s.objects.check(ctx, parsed, size)
}

// OpenObjectRange opens length bytes at offset of catalog-authorized content
// straight from the object store. It does not check them against the content's
// hash, which covers the whole content. It reports false when the vault has no
// object store or the store does not open the range. Open the whole content
// then: that tries every copy and names the problem.
func (s *Store) OpenObjectRange(ctx context.Context, hash string, offset, length int64) (io.ReadCloser, bool) {
	parsed, err := packstore.ParseHash(hash)
	if s.objects == nil || err != nil {
		return nil, false
	}
	body, err := s.objects.objects.OpenRange(ctx, objectKey(parsed), "", offset, length)
	return body, err == nil
}

// OpenPack refuses packed content, which object storage never holds.
func (*objectPrimary) OpenPack(context.Context, packstore.Hash, packstore.IndexEntry) (packstore.VerifiedReadCloser, int64, error) {
	return nil, 0, fmt.Errorf("%w: object storage holds no packs", packstore.ErrStoreUnavailable)
}

func classifyObjectError(operation string, err error) error {
	if errors.Is(err, objectstore.ErrNotFound) {
		return fmt.Errorf("%s: %w", operation, errors.Join(packstore.ErrPhysicalMissing, os.ErrNotExist, err))
	}
	return fmt.Errorf("%s: %w", operation, errors.Join(packstore.ErrStoreUnavailable, err))
}

// Staged is content that has been read and identified, and that its caller can
// still refuse. An object store receives nothing until Publish. On the local
// disk the content is already in place, and Publish only returns its receipt.
type Staged struct {
	receipt WriteReceipt
	objects *objectPrimary
	file    *os.File
	digest  [sha256.Size]byte
}

// Stage reads r to the end and identifies it. Call Discard when done with the
// result, whether or not it was published.
func (s *Store) Stage(ctx context.Context, r io.Reader) (*Staged, error) {
	if s.objects != nil {
		return s.objects.stage(ctx, s.tmpDir(), r)
	}
	receipt, err := s.WriteDetailedContext(ctx, r)
	if err != nil {
		return nil, err
	}
	return &Staged{receipt: receipt}, nil
}

// Identity returns the SHA-256 and size of the staged content.
func (st *Staged) Identity() (hash string, size int64) { return st.receipt.Hash, st.receipt.Size }

// InPlace returns the receipt of content that staging already stored, as on the
// local disk. Such content stays after a refusal, so its receipt still counts.
func (st *Staged) InPlace() (WriteReceipt, bool) { return st.receipt, st.objects == nil }

// Publish makes the content durable under its hash. Record it only after
// Publish succeeds.
func (st *Staged) Publish(ctx context.Context) (WriteReceipt, error) {
	if st.objects == nil {
		return st.receipt, nil
	}
	return st.objects.publish(ctx, st)
}

// Discard removes the local copy that staging for an object store made. It
// never touches published content.
func (st *Staged) Discard() error {
	if st == nil || st.file == nil {
		return nil
	}
	file := st.file
	st.file = nil
	if err := errors.Join(file.Close(), os.Remove(file.Name())); err != nil {
		return fmt.Errorf("discarding staged content: %w", err)
	}
	return nil
}

func (p *objectPrimary) stage(ctx context.Context, scratchDir string, r io.Reader) (_ *Staged, retErr error) {
	file, err := os.CreateTemp(scratchDir, "object-*")
	if err != nil {
		return nil, fmt.Errorf("staging object: %w", err)
	}
	staged := &Staged{objects: p, file: file}
	defer func() {
		if retErr != nil {
			retErr = errors.Join(retErr, staged.Discard())
		}
	}()
	sha, md5 := sha256.New(), NewMD5Digest()
	buffered := bufio.NewWriterSize(file, 1<<20)
	size, err := io.Copy(io.MultiWriter(buffered, sha, md5),
		io.LimitReader(contextReader{ctx: ctx, reader: r}, MaxIngestBytes+1))
	if err := errors.Join(err, buffered.Flush()); err != nil {
		return nil, fmt.Errorf("staging object: %w", err)
	}
	if size > MaxIngestBytes {
		return nil, fmt.Errorf("staging object: content exceeds %d bytes", MaxIngestBytes)
	}
	sha.Sum(staged.digest[:0])
	staged.receipt = WriteReceipt{
		Hash: hex.EncodeToString(staged.digest[:]), MD5: md5.MD5(),
		Size: size, StoredSize: size, Encoding: packstore.LooseEncodingRaw,
	}
	return staged, nil
}

func (p *objectPrimary) publish(ctx context.Context, staged *Staged) (WriteReceipt, error) {
	receipt := staged.receipt
	hash, err := packstore.ParseHash(receipt.Hash)
	if err != nil {
		return WriteReceipt{}, fmt.Errorf("identifying object: %w", err)
	}
	recorded, err := p.catalog.ResolveLocations(ctx, hash)
	if err != nil {
		return WriteReceipt{}, fmt.Errorf("checking recorded content: %w", err)
	}
	if recorded.Member {
		// Storing it again would read all of it back. Look first, and store it
		// only if something outside Docbank removed it.
		err := p.check(ctx, hash, receipt.Size)
		if err == nil {
			return receipt, nil
		}
		if !errors.Is(err, objectstore.ErrNotFound) {
			return WriteReceipt{}, err
		}
	}
	if _, err := p.objects.Publish(ctx, objectKey(hash), staged.file, receipt.Size, staged.digest); err != nil {
		return WriteReceipt{}, fmt.Errorf("publishing object %s: %w", hash, err)
	}
	receipt.Created = true
	return receipt, nil
}

func (p *objectPrimary) write(ctx context.Context, scratchDir string, r io.Reader) (_ WriteReceipt, retErr error) {
	staged, err := p.stage(ctx, scratchDir, r)
	if err != nil {
		return WriteReceipt{}, err
	}
	defer func() { retErr = errors.Join(retErr, staged.Discard()) }()
	return staged.Publish(ctx)
}

func (p *objectPrimary) list(ctx context.Context) (map[string]LooseInventory, error) {
	out := map[string]LooseInventory{}
	for token := ""; ; {
		page, err := p.objects.ListPage(ctx, objectContentPrefix, token, objectInventoryPage)
		if err != nil {
			return nil, fmt.Errorf("listing objects: %w", err)
		}
		for _, object := range page.Objects {
			shard, name, ok := strings.Cut(strings.TrimPrefix(object.Key, objectContentPrefix), "/")
			if ok && validHash(name) && name[:2] == shard {
				out[name] = LooseInventory{StoredBytes: object.Size, Files: 1}
			}
		}
		if page.NextToken == "" {
			return out, nil
		}
		token = page.NextToken
	}
}

// verifiedObject returns io.EOF only after every byte matched the digest.
type verifiedObject struct {
	body      io.ReadCloser
	expected  packstore.Hash
	remaining int64
	digest    hash.Hash
	terminal  error
	verified  bool
	closed    bool
}

func (r *verifiedObject) Read(p []byte) (int, error) {
	if r.terminal != nil {
		return 0, r.terminal
	}
	if r.remaining == 0 {
		return 0, r.finish()
	}
	n, err := r.body.Read(p[:min(int64(len(p)), r.remaining)])
	_, _ = r.digest.Write(p[:n])
	r.remaining -= int64(n)
	if err != nil && (r.remaining != 0 || !errors.Is(err, io.EOF)) {
		if errors.Is(err, io.EOF) {
			err = fmt.Errorf("object %s ended early: %w", r.expected, packstore.ErrPhysicalCorrupt)
		}
		r.terminal = err
		return n, err
	}
	return n, nil
}

func (r *verifiedObject) finish() error {
	r.verified = hex.EncodeToString(r.digest.Sum(nil)) == r.expected.String()
	r.terminal = io.EOF
	if !r.verified {
		r.terminal = fmt.Errorf("object %s has different content: %w", r.expected, packstore.ErrPhysicalCorrupt)
	}
	return r.terminal
}

func (r *verifiedObject) Verify() error {
	if _, err := io.Copy(io.Discard, r); err != nil {
		return err
	}
	return nil
}

func (r *verifiedObject) Verified() bool { return r.verified }

func (r *verifiedObject) Close() error {
	if r.closed {
		return nil
	}
	r.closed = true
	err := r.body.Close()
	if !r.verified && r.terminal == nil {
		r.terminal = pack.ErrVerificationIncomplete
		err = errors.Join(r.terminal, err)
	}
	return err
}
