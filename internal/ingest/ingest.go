// Package ingest implements the single import pipeline shared by all entry
// points: hash → durable blob write → one metadata transaction per file.
package ingest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/vaultrecord"
)

// OriginalRetentionImplementationID is the version label exercised by format qualification fixtures.
const OriginalRetentionImplementationID = "docbank-original-retention:verified-blob+ingest-authority:v1"

var (
	// ErrUploadDigestMismatch reports bytes that do not match the identity the
	// remote writer declared. No blob row or node is committed; authority-free
	// loose bytes remain eligible for exclusively serialized GC.
	ErrUploadDigestMismatch = errors.New("upload digest mismatch")
	// ErrUploadSizeMismatch is the corresponding declared-length failure.
	ErrUploadSizeMismatch = errors.New("upload size mismatch")
	// ErrSourceChanged reports a local file whose size or modification time
	// changed while Docbank was reading it. No metadata authority is granted.
	ErrSourceChanged = errors.New("source changed while being read")
)

// Ingester wires the metadata store to the blob store.
type Ingester struct {
	Store *store.Store
	Blobs *blob.Store
}

// PublishPhotoXMP stores a written packet's bytes, then publishes the plan.
func (ing *Ingester) PublishPhotoXMP(ctx context.Context, plan photostore.PhotoXMPPlan, data []byte) (imported *photostore.PhotoAuthoredReceipt, retErr error) {
	if !plan.Write {
		return ing.Store.PublishPhotoXMP(ctx, plan, "", 0, corestore.BlobPhysical{})
	}
	retErr = ing.Blobs.WithMutation(ctx, func() error {
		var err error
		imported, err = ing.publishPhotoXMPBytes(ctx, plan, data)
		return err
	})
	return imported, retErr
}

func (ing *Ingester) publishPhotoXMPBytes(ctx context.Context, plan photostore.PhotoXMPPlan, data []byte) (imported *photostore.PhotoAuthoredReceipt, retErr error) {
	written, err := ing.Blobs.WriteDetailedContext(ctx, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	defer func() { retErr = mutationCleanupResult(retErr, ing.cleanupLoose(ctx, written.Hash)) }()
	physical, err := physicalReceipt(written)
	if err != nil {
		return nil, err
	}
	return ing.Store.PublishPhotoXMP(ctx, plan, written.Hash, written.Size, physical)
}

// FileError records a per-file ingest failure.
type FileError struct {
	Path string
	Err  error
}

func validateSourcePath(path string) error {
	if !utf8.ValidString(path) {
		return fmt.Errorf("filesystem path %s is not valid UTF-8", strconv.QuoteToASCII(path))
	}
	return nil
}

func reportPath(path string) string {
	if utf8.ValidString(path) {
		return path
	}
	return strconv.QuoteToASCII(path)
}

// Report summarizes an ingest run.
type Report struct {
	IngestID string
	Added    int
	Skipped  int
	Excluded int
	Failed   []FileError

	// fileFailures counts the Failed entries that are files a preflight scan
	// counts, so progress and its total cover the same set.
	fileFailures int
}

// ProgressEvent reports bytes read and file outcomes observed so far. A file
// contributes to FilesDone only after its blob and metadata operation returns;
// BytesRead may include an incomplete file when the operation is cancelled.
type ProgressEvent struct {
	FilesDone int64
	BytesRead int64
	Added     int
	Skipped   int
	Excluded  int
	Failed    int
	Final     bool
}

const (
	progressByteInterval = 4 << 20
	progressFileInterval = 64
	progressTimeInterval = time.Second
)

type progressTracker struct {
	mu                   sync.Mutex
	notify               func(ProgressEvent)
	event                ProgressEvent
	lastNotifiedBytes    int64
	lastNotifiedFiles    int64
	lastNotifiedExcluded int
	lastNotifiedFailed   int
	lastNotifiedAt       time.Time
}

func newProgressTracker(notify func(ProgressEvent)) *progressTracker {
	if notify == nil {
		return nil
	}
	return &progressTracker{notify: notify}
}

func (p *progressTracker) addBytes(n int) {
	if p == nil || n <= 0 {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.event.BytesRead += int64(n)
	if p.event.BytesRead-p.lastNotifiedBytes >= progressByteInterval ||
		time.Since(p.lastNotifiedAt) >= progressTimeInterval {
		p.emit(false)
	}
}

func (p *progressTracker) report(rep Report, final bool) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.event.FilesDone = int64(rep.Added + rep.Skipped + rep.fileFailures)
	p.event.Added = rep.Added
	p.event.Skipped = rep.Skipped
	p.event.Excluded = rep.Excluded
	p.event.Failed = len(rep.Failed)
	if p.lastNotifiedAt.IsZero() || final ||
		p.event.FilesDone-p.lastNotifiedFiles >= progressFileInterval ||
		p.event.Excluded-p.lastNotifiedExcluded >= progressFileInterval ||
		p.event.Failed > p.lastNotifiedFailed ||
		time.Since(p.lastNotifiedAt) >= progressTimeInterval {
		p.emit(final)
	}
}

func (p *progressTracker) emit(final bool) {
	if p == nil {
		return
	}
	p.event.Final = final
	p.lastNotifiedBytes = p.event.BytesRead
	p.lastNotifiedFiles = p.event.FilesDone
	p.lastNotifiedExcluded = p.event.Excluded
	p.lastNotifiedFailed = p.event.Failed
	p.lastNotifiedAt = time.Now()
	p.notify(p.event)
}

type progressReader struct {
	io.Reader

	ctx     context.Context
	tracker *progressTracker
	onBytes func(int) error
}

func (r progressReader) Read(buf []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := r.Reader.Read(buf)
	r.tracker.addBytes(n)
	if r.onBytes != nil && n > 0 {
		if progressErr := r.onBytes(n); progressErr != nil {
			return n, progressErr
		}
	}
	if err == nil {
		err = r.ctx.Err()
	}
	return n, err
}

// UploadResult is the server's independently computed receipt for one remote
// file. Node is populated for both a new import and an idempotent retry.
type UploadResult struct {
	IngestID     string
	Node         corestore.Node
	Added        bool
	ComputedHash string
	ComputedSize int64
	physical     corestore.BlobPhysical
}

// ReplacementResult is the independently verified byte identity and the new
// immutable content authority installed for an existing file.
type ReplacementResult struct {
	Node         corestore.Node
	Version      corestore.ContentVersion
	ComputedHash string
	ComputedSize int64
	physical     corestore.BlobPhysical
}

func physicalReceipt(receipt blob.WriteReceipt) (corestore.BlobPhysical, error) {
	encoding, err := receipt.EncodingName()
	if err != nil {
		return corestore.BlobPhysical{}, err
	}
	return corestore.BlobPhysical{
		Encoding: encoding, StoredBytes: receipt.StoredSize,
		PackEligible: receipt.PackEligible, MD5: receipt.MD5, Created: receipt.Created,
	}, nil
}

// cleanupLoose removes a loose duplicate only when immutable packed authority
// already covers the hash. Existing loose authority and authority-free bytes
// are never removed here: a shared loose path may belong to another writer
// between physical publication and its metadata commit. Exclusively serialized
// GC reclaims true orphans. The detached timeout lets cleanup finish after a
// request cancellation.
func (ing *Ingester) cleanupLoose(ctx context.Context, hash string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	authority, err := ing.Store.PhysicalContent(ctx, hash)
	var remove bool
	switch {
	case err == nil:
		remove = authority.Kind == "packed"
	case errors.Is(err, corestore.ErrNotFound):
		return nil
	case errors.Is(err, corestore.ErrPhysicalAuthorityMissing):
		// Logical membership exists without readable authority. The new loose
		// file may be its only recoverable copy, so preserve it for repair.
		return nil
	default:
		return fmt.Errorf("checking loose cleanup authority for %s: %w", hash, err)
	}
	if !remove {
		return nil
	}
	if err := ing.Blobs.Remove(hash); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("cleaning loose blob %s: %w", hash, err)
	}
	return nil
}

// mutationCleanupResult keeps post-commit cleanup best-effort. Once logical
// authority commits, returning a cleanup error would falsely report failure
// and make a safe retry impossible under the caller's old revision.
func mutationCleanupResult(mutationErr, cleanupErr error) error {
	if mutationErr == nil {
		return nil
	}
	return errors.Join(mutationErr, cleanupErr)
}

// PreparedUpload is a verified, authority-free remote write. The caller may
// validate the remainder of its transport envelope before Commit grants blob
// and node authority.
type PreparedUpload struct {
	ing           *Ingester
	parentID      int64
	directoryPlan *photostore.IngestDirectoryPlan
	push          *store.PushContent
	name          string
	mimeType      string
	result        UploadResult
}

// PrepareUpload streams one remote file through Kit's durable writer and
// checks the independently declared identity. It intentionally stops before
// inserting application metadata so callers can reject a malformed trailing
// multipart envelope without partially accepting the request.
func (ing *Ingester) PrepareUpload(
	ctx context.Context, parentID int64, name, mimeType string, r io.Reader,
	expectedHash string, expectedSize int64,
) (*PreparedUpload, error) {
	parent, err := ing.Store.NodeByID(ctx, parentID)
	if err != nil {
		return nil, err
	}
	if parent.TrashedAt != nil {
		return nil, corestore.ErrNotFound
	}
	if !parent.IsDir() {
		return nil, corestore.ErrNotDir
	}
	prepared, err := ing.prepareContent(ctx, name, mimeType, r, expectedHash, expectedSize)
	if err != nil {
		return nil, err
	}
	prepared.parentID = parentID
	return prepared, nil
}

// PrepareUploadPath verifies content with an authority-free destination plan.
func (ing *Ingester) PrepareUploadPath(ctx context.Context, path, name, mimeType string, r io.Reader, expectedHash string, expectedSize int64) (*PreparedUpload, error) {
	plan, err := ing.Store.PrepareIngestDirectory(ctx, path)
	if err != nil {
		return nil, err
	}
	prepared, err := ing.prepareContent(ctx, name, mimeType, r, expectedHash, expectedSize)
	if err != nil {
		return nil, err
	}
	prepared.directoryPlan = &plan
	return prepared, nil
}

// PreparePushUpload verifies one push payload without resolving its
// destination. AcceptPush places a new node under content.ParentPath in its
// commit transaction; an existing source keeps its node wherever it now is.
func (ing *Ingester) PreparePushUpload(
	ctx context.Context, content store.PushContent, r io.Reader,
) (*PreparedUpload, error) {
	if err := store.ValidatePushDestination(content.ParentPath); err != nil {
		return nil, err
	}
	prepared, err := ing.prepareContent(ctx, content.Name, content.MIMEType, r, content.Hash, content.Size)
	if err != nil {
		return nil, err
	}
	prepared.push = &content
	return prepared, nil
}

// checkUploadContent reports whether received bytes match their declaration.
func checkUploadContent(size, expectedSize int64, hash, expectedHash string) error {
	if size != expectedSize {
		return fmt.Errorf("declared %d bytes, received %d: %w", expectedSize, size, ErrUploadSizeMismatch)
	}
	if hash != expectedHash {
		return fmt.Errorf("declared SHA-256 %s, computed %s: %w", expectedHash, hash, ErrUploadDigestMismatch)
	}
	return nil
}

func (ing *Ingester) prepareContent(
	ctx context.Context, name, mimeType string, r io.Reader, expectedHash string, expectedSize int64,
) (*PreparedUpload, error) {
	var result UploadResult
	name, err := vaultrecord.NormalizeName(name)
	if err != nil {
		return nil, err
	}
	if !utf8.ValidString(mimeType) {
		return nil, errors.New("MIME type is not valid UTF-8")
	}
	written, err := ing.Blobs.WriteDetailedContext(ctx, r)
	if err != nil {
		return nil, err
	}
	result.ComputedHash, result.ComputedSize = written.Hash, written.Size
	result.physical, err = physicalReceipt(written)
	if err != nil {
		return nil, errors.Join(err, ing.cleanupLoose(ctx, written.Hash))
	}
	if err := checkUploadContent(result.ComputedSize, expectedSize, result.ComputedHash, expectedHash); err != nil {
		return nil, errors.Join(err, ing.cleanupLoose(ctx, written.Hash))
	}
	return &PreparedUpload{ing: ing, name: name, mimeType: mimeType, result: result}, nil
}

// Commit grants application authority to a prepared upload and returns the
// stable node for either a new import or an idempotent retry.
func (p *PreparedUpload) Commit(ctx context.Context) (UploadResult, error) {
	return p.CommitSource(ctx, "upload", p.name, p.name)
}

// CommitSource publishes verified content with its source evidence.
func (p *PreparedUpload) CommitSource(ctx context.Context, kind, description, origin string) (result UploadResult, retErr error) {
	result = p.result
	defer func() {
		retErr = mutationCleanupResult(retErr, p.ing.cleanupLoose(ctx, result.ComputedHash))
	}()
	ingestID, err := p.ing.Store.BeginIngest(ctx, kind, description)
	if err != nil {
		return result, err
	}
	if p.directoryPlan != nil {
		result.Node, result.Added, err = p.ing.Store.IngestFilePlanned(ctx, ingestID, *p.directoryPlan, p.name, result.ComputedHash, result.ComputedSize, p.mimeType, origin, "", result.physical)
	} else {
		result.Node, result.Added, err = p.ing.Store.IngestFile(ctx, ingestID, p.parentID, p.name, result.ComputedHash, result.ComputedSize, p.mimeType, origin, "", result.physical)
	}
	if err != nil {
		return result, err
	}
	if result.Added {
		result.IngestID = ingestID.ID()
	}
	return result, nil
}

// CommitPush grants source and version authority only after transport verification.
func (p *PreparedUpload) CommitPush(ctx context.Context, source photostore.PushSource) (result UploadResult, outcome string, retErr error) {
	result = p.result
	defer func() { retErr = mutationCleanupResult(retErr, p.ing.cleanupLoose(ctx, result.ComputedHash)) }()
	if p.push == nil {
		return result, "", errors.New("push commit requires a payload prepared for push")
	}
	content := *p.push
	content.Name, content.MIMEType = p.name, p.mimeType
	content.Hash, content.Size = result.ComputedHash, result.ComputedSize
	result.Node, outcome, retErr = p.ing.Store.AcceptPush(ctx, source, content, result.physical)
	result.Added = outcome == "added"
	return result, outcome, retErr
}

// Discard removes a loose duplicate of already-packed authority when a
// transport envelope is rejected before Commit. Authority-free bytes are left
// for exclusively serialized GC because another writer may still be using the
// same content-addressed path.
func (p *PreparedUpload) Discard(ctx context.Context) error {
	if p == nil {
		return nil
	}
	return p.ing.cleanupLoose(ctx, p.result.ComputedHash)
}

// ComputedHash is the SHA-256 of the bytes this upload stored.
func (p *PreparedUpload) ComputedHash() string { return p.result.ComputedHash }

// ReplaceContent streams a remote body into durable authority-free storage,
// verifies its declared identity, then atomically installs a content_replace
// head under the caller's node-revision precondition.
func (ing *Ingester) ReplaceContent(
	ctx context.Context, nodeID, ifRev int64, mimeType string, r io.Reader,
	expectedHash string, expectedSize int64,
) (result ReplacementResult, retErr error) {
	if !utf8.ValidString(mimeType) {
		return result, errors.New("MIME type is not valid UTF-8")
	}
	if err := ing.Store.CheckContentReplacementTarget(ctx, nodeID, ifRev); err != nil {
		return result, err
	}
	written, err := ing.CommitVerifiedContent(ctx, r, expectedHash, expectedSize, func(physical corestore.BlobPhysical) error {
		result.physical = physical
		var err error
		result.Node, result.Version, err = ing.Store.ReplaceContent(ctx, nodeID, ifRev, expectedHash, expectedSize, mimeType, physical)
		return err
	})
	result.ComputedHash, result.ComputedSize = written.Hash, written.Size
	return result, err
}

// CommitVerifiedContent verifies a durable write, runs the authority transaction,
// and removes loose duplicates of packed content after success or failure.
func (ing *Ingester) CommitVerifiedContent(ctx context.Context, r io.Reader, expectedHash string, expectedSize int64, commit func(corestore.BlobPhysical) error) (written blob.WriteReceipt, retErr error) {
	var err error
	written, err = ing.Blobs.WriteDetailedContext(ctx, r)
	if err != nil {
		return written, err
	}
	defer func() { retErr = mutationCleanupResult(retErr, ing.cleanupLoose(ctx, written.Hash)) }()
	physical, err := physicalReceipt(written)
	if err != nil {
		return written, err
	}
	if written.Size != expectedSize {
		return written, fmt.Errorf("declared %d bytes, received %d: %w", expectedSize, written.Size, ErrUploadSizeMismatch)
	}
	if written.Hash != expectedHash {
		return written, fmt.Errorf("declared SHA-256 %s, computed %s: %w", expectedHash, written.Hash, ErrUploadDigestMismatch)
	}
	return written, commit(physical)
}

// AddPaths ingests files and directory trees under the virtual destPath.
// Per-file failures are collected in the report; the run continues.
func (ing *Ingester) AddPaths(ctx context.Context, sources []string, destPath string) (Report, error) {
	return ing.AddPathsWithOptions(ctx, sources, destPath, Options{})
}

// AddPathsWithOptions ingests the selected parts of files and directory trees
// under the virtual destPath. Selection has the same semantics as Preflight.
func (ing *Ingester) AddPathsWithOptions(
	ctx context.Context,
	sources []string,
	destPath string,
	opts Options,
) (rep Report, err error) {
	selection, err := CompileSelection(opts)
	if err != nil {
		return rep, err
	}
	return ing.AddPathsWithSelection(ctx, sources, destPath, opts, selection)
}

// AddPathsWithSelection imports sources using a previously compiled request
// selection shared with preflight.
func (ing *Ingester) AddPathsWithSelection(
	ctx context.Context,
	sources []string,
	destPath string,
	opts Options,
	selection Selection,
) (rep Report, err error) {
	progress := newProgressTracker(opts.Progress)
	progress.report(rep, false)
	if err := ctx.Err(); err != nil {
		return rep, err
	}
	dest := &ingestDirectory{sourcePath: destPath}
	files := &filesystemIngest{ing: ing, destination: dest}
	if opts.CollectionLabel == nil {
		directory, err := ing.Store.MkdirAll(ctx, destPath)
		if err != nil {
			return rep, fmt.Errorf("resolving destination %q: %w", destPath, err)
		}
		dest.id = directory.ID
		files.run, err = ing.Store.BeginIngest(ctx, "cli", photostore.DescribeSourceSet(sources))
		if err != nil {
			return rep, err
		}
	} else {
		files.run, err = ing.Store.BeginIngestWithLabel(
			ctx, "cli", photostore.DescribeSourceSet(sources), opts.CollectionLabel,
		)
		if err != nil {
			return rep, err
		}
		destPlan, planErr := ing.Store.PrepareIngestDirectory(ctx, destPath)
		if planErr != nil {
			return rep, fmt.Errorf("resolving destination %q: %w", destPath, planErr)
		}
		dest.plan = &destPlan
		files.directories = append(files.directories, dest)
	}

	for _, rawSource := range sources {
		if err := ctx.Err(); err != nil {
			return rep, err
		}
		if err := validateSourcePath(rawSource); err != nil {
			if err := files.flush(ctx, &rep, progress); err != nil {
				return rep, err
			}
			rep.Failed = append(rep.Failed, FileError{Path: reportPath(rawSource), Err: err})
			progress.report(rep, false)
			continue
		}
		src := filepath.Clean(rawSource)
		info, err := os.Lstat(src)
		if err != nil || !info.Mode().IsRegular() ||
			selection.excluded(src, src) || !selection.included(src, src) {
			if err := files.flush(ctx, &rep, progress); err != nil {
				return rep, err
			}
		}
		if err != nil {
			// Per-file failure like any other: aborting here would leave
			// already-imported files out of the report entirely.
			rep.Failed = append(rep.Failed, FileError{Path: src, Err: err})
			progress.report(rep, false)
			continue
		}
		if selection.excluded(src, src) {
			rep.Excluded++
			progress.report(rep, false)
			continue
		}
		if err := selection.checkSource(src); err != nil {
			if err := files.flush(ctx, &rep, progress); err != nil {
				return rep, err
			}
			rep.Failed = append(rep.Failed, FileError{Path: src, Err: err})
			progress.report(rep, false)
			continue
		}
		switch {
		case info.Mode().IsRegular():
			if !selection.included(src, src) {
				rep.Excluded++
				progress.report(rep, false)
				continue
			}
			if err := files.addOne(ctx, &rep, dest, src, src, opts.Replace, progress); err != nil {
				return rep, err
			}
		case info.IsDir():
			if err := files.addTree(
				ctx, &rep, src, src, selection, opts.Replace, progress,
			); err != nil {
				return rep, err
			}
		case info.Mode()&fs.ModeSymlink != 0:
			walkRoot, err := filepath.EvalSymlinks(src)
			if err != nil {
				if !selection.included(src, src) {
					rep.Excluded++
					progress.report(rep, false)
					continue
				}
				rep.Failed = append(rep.Failed, FileError{Path: src,
					Err: fmt.Errorf("resolving explicitly named directory symlink: %w", err)})
				progress.report(rep, false)
				continue
			}
			target, err := os.Stat(walkRoot)
			if err != nil {
				if !selection.included(src, src) {
					rep.Excluded++
					progress.report(rep, false)
					continue
				}
				rep.Failed = append(rep.Failed, FileError{Path: src,
					Err: fmt.Errorf("checking explicitly named directory symlink: %w", err)})
				progress.report(rep, false)
				continue
			}
			if !target.IsDir() {
				if !selection.included(src, src) {
					rep.Excluded++
					progress.report(rep, false)
					continue
				}
				rep.Failed = append(rep.Failed, FileError{Path: src,
					Err: errors.New("explicit symlink source does not resolve to a directory")})
				progress.report(rep, false)
				continue
			}
			if err := files.addTree(
				ctx, &rep, src, walkRoot, selection, opts.Replace, progress,
			); err != nil {
				return rep, err
			}
		default:
			if !selection.included(src, src) {
				rep.Excluded++
				progress.report(rep, false)
				continue
			}
			rep.Failed = append(rep.Failed, FileError{Path: src,
				Err: errors.New("not a regular file or directory (symlinks are skipped)")})
			progress.report(rep, false)
		}
	}
	if err := files.flush(ctx, &rep, progress); err != nil {
		return rep, err
	}
	if err := files.finalize(ctx, &rep, progress); err != nil {
		return rep, err
	}
	progress.report(rep, true)
	return rep, nil
}

// ingestDirectory keeps parentage anchored to a node ID. Labeled imports defer
// missing directories in plan until the label can be admitted atomically.
type ingestDirectory struct {
	sourcePath string
	id         int64
	plan       *photostore.IngestDirectoryPlan
}

type filesystemIngest struct {
	ing               *Ingester
	run               photostore.IngestRun
	destination       *ingestDirectory
	directories       []*ingestDirectory // Deferred plans, including the destination.
	admissionRejected bool
	pending           []pendingLocalFile
}

func (files *filesystemIngest) applyResolution(
	resolution photostore.IngestDirectoryResolution,
) {
	for _, directory := range files.directories {
		*directory.plan = resolution.Rebase(*directory.plan)
	}
}

// addTree imports walkRoot recursively; sourceRoot's basename becomes a
// directory under the destination and relative structure is preserved. The roots
// differ only when the user explicitly supplied a symlink to a directory:
// traversal uses its resolved target while provenance retains the supplied
// spelling.
//
// Traversal is by path (WalkDir): swapping an already-classified directory
// for a symlink mid-walk can redirect descent outside walkRoot. That race is
// accepted — docbank is single-user and imports the user's own trees, so a
// process able to race the walk already runs as the user; preparation's
// no-follow open covers the accidental symlink case.
func (files *filesystemIngest) addTree(
	ctx context.Context,
	rep *Report,
	sourceRoot, walkRoot string,
	selection sourceSelection,
	replace bool,
	progress *progressTracker,
) error {
	// Use one absolute spelling for map keys and a real basename for "."/"..".
	sourceRoot, err := filepath.Abs(sourceRoot)
	if err != nil {
		return fmt.Errorf("resolving source %s: %w", sourceRoot, err)
	}
	walkRoot, err = filepath.Abs(walkRoot)
	if err != nil {
		return fmt.Errorf("resolving traversal root %s: %w", walkRoot, err)
	}
	topName := filepath.Base(sourceRoot)
	if topName == string(filepath.Separator) || filepath.Base(walkRoot) == string(filepath.Separator) {
		return fmt.Errorf("cannot import filesystem root %q", sourceRoot)
	}

	directories := map[string]*ingestDirectory{}
	directoryErrors := map[string]error{}
	err = filepath.WalkDir(walkRoot, func(p string, d fs.DirEntry, err error) error {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		sourcePath := sourceTreePath(sourceRoot, walkRoot, p)
		if err != nil || validateSourcePath(sourcePath) != nil || !d.Type().IsRegular() ||
			selection.excluded(sourceRoot, sourcePath) || !selection.included(sourceRoot, sourcePath) {
			if err := files.flush(ctx, rep, progress); err != nil {
				return err
			}
		}
		if err != nil {
			rep.Failed = append(rep.Failed, FileError{Path: sourcePath, Err: err})
			progress.report(*rep, false)
			return nil //nolint:nilerr // intentional: record error and continue walk
		}
		if err := validateSourcePath(sourcePath); err != nil {
			rep.Failed = append(rep.Failed, FileError{Path: reportPath(sourcePath), Err: err})
			progress.report(*rep, false)
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if selection.excluded(sourceRoot, sourcePath) || (d.IsDir() && selection.isVault(p)) {
			rep.Excluded++
			progress.report(*rep, false)
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		switch {
		case d.IsDir():
			if len(selection.include) > 0 {
				return nil
			}
			_, err := files.ensureSourceDirectory(
				ctx, directories, directoryErrors, topName, sourceRoot, walkRoot, p,
			)
			if err != nil {
				if ctxErr := ctx.Err(); ctxErr != nil {
					return ctxErr
				}
				rep.Failed = append(rep.Failed, FileError{Path: sourcePath, Err: err})
				progress.report(*rep, false)
				return fs.SkipDir
			}
		case d.Type().IsRegular():
			if !selection.included(sourceRoot, sourcePath) {
				rep.Excluded++
				progress.report(*rep, false)
				return nil
			}
			// Include filters can defer directory creation until its first file.
			if directories[filepath.Dir(p)] == nil {
				if err := files.flush(ctx, rep, progress); err != nil {
					return err
				}
			}
			parent, err := files.ensureSourceDirectory(
				ctx, directories, directoryErrors, topName, sourceRoot, walkRoot, filepath.Dir(p),
			)
			if err != nil {
				if ctxErr := ctx.Err(); ctxErr != nil {
					return ctxErr
				}
				rep.Failed = append(rep.Failed, FileError{Path: reportPath(sourcePath), Err: err})
				rep.fileFailures++
				progress.report(*rep, false)
				if _, rootFailed := directoryErrors[walkRoot]; rootFailed {
					return fs.SkipAll
				}
				return fs.SkipDir
			}
			if err := files.addOne(
				ctx, rep, parent, p, sourcePath, replace, progress,
			); err != nil {
				return err
			}
		default:
			if !selection.included(sourceRoot, sourcePath) {
				rep.Excluded++
				progress.report(*rep, false)
				return nil
			}
			rep.Failed = append(rep.Failed, FileError{Path: sourcePath,
				Err: errors.New("not a regular file (symlinks are skipped)")})
			progress.report(*rep, false)
		}
		return nil
	})
	if err != nil {
		return err
	}
	return files.flush(ctx, rep, progress)
}

func (files *filesystemIngest) prepareSourceDirectory(
	ctx context.Context, parent *ingestDirectory, name, sourcePath string,
) (*ingestDirectory, error) {
	if parent.plan == nil {
		directory, err := files.ing.Store.EnsureDir(ctx, parent.id, name)
		if err != nil {
			return nil, fmt.Errorf("creating virtual dir %q under node %d: %w", name, parent.id, err)
		}
		return &ingestDirectory{sourcePath: sourcePath, id: directory.ID}, nil
	}
	plan, err := files.ing.Store.ExtendIngestDirectory(ctx, *parent.plan, name)
	if err != nil {
		return nil, fmt.Errorf("preparing virtual dir %q: %w", name, err)
	}
	directory := &ingestDirectory{sourcePath: sourcePath, plan: &plan}
	files.directories = append(files.directories, directory)
	return directory, nil
}

func (files *filesystemIngest) ensureSourceDirectory(
	ctx context.Context,
	directories map[string]*ingestDirectory,
	directoryErrors map[string]error,
	topName, sourceRoot, walkRoot, directoryPath string,
) (*ingestDirectory, error) {
	if directory, ok := directories[directoryPath]; ok {
		return directory, nil
	}
	if err, ok := directoryErrors[directoryPath]; ok {
		return nil, err
	}
	rel, err := filepath.Rel(walkRoot, directoryPath)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		err = fmt.Errorf("source directory %q is outside traversal root %q", directoryPath, walkRoot)
		directoryErrors[directoryPath] = err
		return nil, err
	}
	parent, name := files.destination, topName
	if directoryPath != walkRoot {
		parent, err = files.ensureSourceDirectory(
			ctx, directories, directoryErrors, topName, sourceRoot, walkRoot, filepath.Dir(directoryPath),
		)
		if err != nil {
			directoryErrors[directoryPath] = err
			return nil, err
		}
		name = filepath.Base(directoryPath)
	}
	directory, err := files.prepareSourceDirectory(
		ctx, parent, name, sourceTreePath(sourceRoot, walkRoot, directoryPath),
	)
	if err != nil {
		directoryErrors[directoryPath] = err
		return nil, err
	}
	directories[directoryPath] = directory
	return directory, nil
}

func (files *filesystemIngest) addOne(
	ctx context.Context,
	rep *Report,
	parent *ingestDirectory,
	openPath, sourcePath string,
	replace bool,
	progress *progressTracker,
) error {
	if err := validateSourcePath(sourcePath); err != nil {
		if flushErr := files.flush(ctx, rep, progress); flushErr != nil {
			return flushErr
		}
		return files.recordOutcome(ctx, rep, sourcePath, false, photostore.IngestDirectoryResolution{}, err, progress)
	}
	file := pendingLocalFile{parent: parent, openPath: openPath, sourcePath: sourcePath}
	if replace {
		name, err := vaultrecord.NormalizeName(filepath.Base(sourcePath))
		if err != nil {
			file.err = fmt.Errorf("normalizing destination name for %s: %w", sourcePath, err)
		} else {
			// Observe a repeated target only after the preceding input commits.
			for _, pending := range files.pending {
				if pending.replacement != nil && pending.replacement.Name == name {
					if err := files.flush(ctx, rep, progress); err != nil {
						return err
					}
					break
				}
			}
			file.replacement, file.err = files.observeReplacement(ctx, parent, sourcePath, name)
		}
	}
	files.pending = append(files.pending, file)
	if len(files.pending) < localBatchSize {
		return nil
	}
	return files.flush(ctx, rep, progress)
}

func (files *filesystemIngest) recordOutcome(
	ctx context.Context, rep *Report, sourcePath string,
	added bool, resolution photostore.IngestDirectoryResolution, err error,
	progress *progressTracker,
) error {
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if store.IsInitialIngestAdmissionError(err) {
			files.admissionRejected = true
		}
		rep.Failed = append(rep.Failed, FileError{Path: reportPath(sourcePath), Err: err})
		rep.fileFailures++
	} else {
		files.applyResolution(resolution)
		if files.run.Stored() {
			rep.IngestID = files.run.ID()
		}
		if added {
			rep.Added++
		} else {
			rep.Skipped++
		}
	}
	progress.report(*rep, false)
	return nil
}

// observeReplacement captures the target revision before any source reads.
func (files *filesystemIngest) observeReplacement(
	ctx context.Context, parent *ingestDirectory, sourcePath, name string,
) (*corestore.Node, error) {
	parentID, resolved := parent.id, true
	if parent.plan != nil {
		parentID, resolved = parent.plan.ResolvedID()
	}
	if resolved {
		node, err := files.ing.Store.ChildByName(ctx, parentID, name)
		switch {
		case err == nil:
			if node.IsDir() {
				return nil, fmt.Errorf("destination %s: %w", sourcePath, corestore.ErrNotFile)
			}
			return &node, nil
		case errors.Is(err, corestore.ErrNotFound):
		default:
			return nil, fmt.Errorf("resolving destination %s: %w", sourcePath, err)
		}
	}
	return &corestore.Node{Name: name}, nil
}

func (files *filesystemIngest) recordReplacement(
	ctx context.Context, parent *ingestDirectory, sourcePath string,
	content localFileContent, observed *corestore.Node,
) (added bool, resolution photostore.IngestDirectoryResolution, err error) {
	if observed.ID != 0 {
		_, added, err = files.ing.Store.ReplaceContentForIngest(
			ctx, files.run, observed.ID, observed.Revision,
			content.hash, content.size, content.mimeType, sourcePath, content.mtime,
			content.physical,
		)
		if err != nil {
			return false, resolution, fmt.Errorf("recording %s: %w", sourcePath, err)
		}
		return added, resolution, nil
	}
	if parent.plan == nil {
		_, err = files.ing.Store.IngestFileExact(
			ctx, files.run, parent.id, filepath.Base(sourcePath), content.hash,
			content.size, content.mimeType, sourcePath, content.mtime, content.physical,
		)
	} else {
		_, resolution, err = files.ing.Store.IngestFileExactPlanned(
			ctx, files.run, *parent.plan, filepath.Base(sourcePath), content.hash,
			content.size, content.mimeType, sourcePath, content.mtime, content.physical,
		)
	}
	if err != nil {
		return false, resolution, fmt.Errorf("recording %s: %w", sourcePath, err)
	}
	return true, resolution, nil
}

func (files *filesystemIngest) recordPreparedFile(
	ctx context.Context, parent *ingestDirectory, sourcePath string, content localFileContent,
) (added bool, resolution photostore.IngestDirectoryResolution, err error) {
	if parent.plan == nil {
		_, added, err = files.ing.Store.IngestFileWithMembership(
			ctx, files.run, parent.id, filepath.Base(sourcePath), content.hash, content.size,
			content.mimeType, sourcePath, content.mtime, content.physical,
		)
	} else {
		_, added, resolution, err = files.ing.Store.IngestFileWithMembershipPlanned(
			ctx, files.run, *parent.plan, filepath.Base(sourcePath), content.hash, content.size,
			content.mimeType, sourcePath, content.mtime, content.physical,
		)
	}
	if err != nil {
		return false, resolution, fmt.Errorf("recording %s: %w", sourcePath, err)
	}
	return added, resolution, nil
}

func (files *filesystemIngest) finalize(
	ctx context.Context, rep *Report, progress *progressTracker,
) error {
	if files.destination.plan == nil || files.admissionRejected && rep.IngestID == "" {
		return nil
	}
	plans := make([]photostore.IngestDirectoryPlan, len(files.directories))
	for i, directory := range files.directories {
		plans[i] = *directory.plan
	}
	err := files.ing.Store.FinalizeIngestDirectories(ctx, files.run, plans)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		path := files.destination.sourcePath
		if directoryErr, ok := errors.AsType[*store.IngestDirectoryError](err); ok {
			path = files.directories[directoryErr.Index].sourcePath
		}
		rep.Failed = append(rep.Failed, FileError{Path: reportPath(path), Err: err})
		progress.report(*rep, false)
		return nil
	}
	return nil
}

func sourceTreePath(sourceRoot, walkRoot, walkPath string) string {
	rel, err := filepath.Rel(walkRoot, walkPath)
	if err != nil || rel == "." {
		return sourceRoot
	}
	return filepath.Join(sourceRoot, rel)
}

type localFileContent struct {
	hash     string
	size     int64
	mimeType string
	mtime    string
	physical corestore.BlobPhysical
}

type localFileFingerprint struct {
	change  int64
	size    int64
	modTime int64
	info    fs.FileInfo
}

func fingerprintFileInfo(info fs.FileInfo) localFileFingerprint {
	return localFileFingerprint{
		size: info.Size(), modTime: info.ModTime().UnixNano(), info: info,
	}
}

func fingerprintOpenFile(f *os.File, info fs.FileInfo, withChange bool) localFileFingerprint {
	fingerprint := fingerprintFileInfo(info)
	if withChange {
		fingerprint.change = fileChangeTime(f, info)
	}
	return fingerprint
}

// observeLocalFileFingerprint captures identity from an opened handle. This is
// important on Windows, where FileInfo returned by os.Stat may defer its file
// identity lookup until os.SameFile and therefore follow a later path
// replacement instead of describing the file that was originally observed.
func observeLocalFileFingerprint(path string) (localFileFingerprint, error) {
	return observeLocalFileFingerprintWith(func() (*os.File, error) {
		return blob.OpenNoFollow(path)
	}, false)
}

type localFileOpener func() (*os.File, error)

func observeLocalFileFingerprintWith(open localFileOpener, withChange bool) (localFileFingerprint, error) {
	f, err := open()
	if err != nil {
		return localFileFingerprint{}, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return localFileFingerprint{}, err
	}
	if !info.Mode().IsRegular() {
		return localFileFingerprint{}, errors.New("not a regular file")
	}
	return fingerprintOpenFile(f, info, withChange), nil
}

func (fingerprint localFileFingerprint) matches(other localFileFingerprint) bool {
	return fingerprint.change == other.change &&
		fingerprint.size == other.size &&
		fingerprint.modTime == other.modTime &&
		os.SameFile(fingerprint.info, other.info)
}

func (ing *Ingester) readLocalFile(
	ctx context.Context, openPath, sourcePath string, progress *progressTracker,
	expected *localFileFingerprint,
) (localFileContent, error) {
	return ing.readLocalFileWith(
		ctx, func() (*os.File, error) { return blob.OpenNoFollow(openPath) },
		sourcePath, progress, expected,
	)
}

// vaultWriteError marks a failure to write content into the vault, as opposed
// to reading the source.
type vaultWriteError struct{ error }

func (e vaultWriteError) Unwrap() error { return e.error }

func (ing *Ingester) readLocalFileWith(
	ctx context.Context, open localFileOpener, sourcePath string, progress *progressTracker,
	expected *localFileFingerprint,
) (result localFileContent, retErr error) {
	result, retErr = ing.prepareLocalFileWith(ctx, open, sourcePath, progress, expected)
	if retErr != nil && result.hash != "" {
		retErr = errors.Join(retErr, ing.cleanupLoose(ctx, result.hash))
	}
	return result, retErr
}

// prepareLocalFileWith leaves loose-duplicate cleanup to its caller, including
// on error. Concurrent preparations must all finish before cleanup can remove
// a packed duplicate that another writer may still be verifying.
func (ing *Ingester) prepareLocalFileWith(
	ctx context.Context, open localFileOpener, sourcePath string, progress *progressTracker,
	expected *localFileFingerprint,
) (result localFileContent, retErr error) {
	// No-follow plus fstat, not the earlier Lstat/WalkDir classification:
	// the file could have been swapped since, and "symlinks are skipped"
	// must hold for the file actually read, not the one classified.
	f, err := open()
	if err != nil {
		if hint := placeholderReadHint(err); hint != "" {
			return result, fmt.Errorf("opening %s: %w (%s)", sourcePath, err, hint)
		}
		return result, fmt.Errorf("opening %s: %w", sourcePath, err)
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return result, fmt.Errorf("checking %s: %w", sourcePath, err)
	}
	if !info.Mode().IsRegular() {
		return result, fmt.Errorf("%s: not a regular file", sourcePath)
	}
	withChange := expected != nil && expected.change != 0
	initialFingerprint := fingerprintOpenFile(f, info, withChange)
	if expected != nil && !initialFingerprint.matches(*expected) {
		return result, fmt.Errorf("%s: observed file was replaced before opening: %w",
			sourcePath, ErrSourceChanged)
	}

	head := make([]byte, MIMESniffBytes(sourcePath))
	n, err := io.ReadFull(f, head)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		if hint := placeholderReadHint(err); hint != "" {
			return result, fmt.Errorf("reading %s: %w (%s)", sourcePath, err, hint)
		}
		return result, fmt.Errorf("reading %s: %w", sourcePath, err)
	}
	head = head[:n]
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return result, fmt.Errorf("rewinding %s: %w", sourcePath, err)
	}

	// Blob first: the node row must never commit before its bytes are durable.
	// Failures preserve authority-free bytes for exclusively serialized GC;
	// packed duplicates may be removed once catalog authority is known.
	var content io.Reader = f
	if progress != nil {
		content = progressReader{Reader: f, ctx: ctx, tracker: progress}
	}
	if exists, lookupErr := ing.Store.HasContentSize(ctx, info.Size()); lookupErr == nil && exists {
		digest := blob.NewContentDigest()
		reader := progressReader{Reader: f, ctx: ctx, tracker: progress}
		size, hashErr := io.Copy(digest, reader)
		if hashErr != nil {
			return result, fmt.Errorf("reading %s: %w", sourcePath, hashErr)
		}
		hash := digest.SHA256()
		physical, heldErr := ing.Store.HeldPhysical(ctx, hash)
		if heldErr == nil {
			stream, _, openErr := ing.Blobs.OpenStreamContext(ctx, hash)
			if openErr == nil {
				// Early close reports incomplete verification; this only probes availability.
				_ = stream.Close()
				physical.MD5 = digest.MD5()
				result.hash, result.size, result.physical = hash, size, physical
			}
		}
		if result.hash == "" {
			if _, err := f.Seek(0, io.SeekStart); err != nil {
				return result, fmt.Errorf("rewinding %s: %w", sourcePath, err)
			}
			content = f // The hash pass already counted progress.
		}
	}
	if result.hash == "" {
		written, writeErr := ing.Blobs.WriteDetailedContext(ctx, content)
		if writeErr != nil {
			return result, fmt.Errorf("storing content of %s: %w", sourcePath, vaultWriteError{writeErr})
		}
		result.hash, result.size = written.Hash, written.Size
		result.physical, err = physicalReceipt(written)
		if err != nil {
			return result, fmt.Errorf("recording physical content of %s: %w", sourcePath, err)
		}
	}
	after, err := f.Stat()
	if err != nil {
		return result, fmt.Errorf("rechecking %s: %w", sourcePath, err)
	}
	if result.size != info.Size() || !fingerprintOpenFile(f, after, withChange).matches(initialFingerprint) {
		return result, fmt.Errorf("%s: %w", sourcePath, ErrSourceChanged)
	}
	if expected != nil {
		currentFingerprint, pathErr := observeLocalFileFingerprintWith(open, withChange)
		if pathErr != nil {
			return result, fmt.Errorf("%s: rechecking watched path: %w",
				sourcePath, errors.Join(ErrSourceChanged, pathErr))
		}
		if !currentFingerprint.matches(initialFingerprint) ||
			!currentFingerprint.matches(*expected) {
			return result, fmt.Errorf("%s: watched path was replaced while reading: %w",
				sourcePath, ErrSourceChanged)
		}
	}
	result.mimeType = detectMime(sourcePath, head)
	result.mtime = info.ModTime().UTC().Format(time.RFC3339Nano)
	return result, nil
}
