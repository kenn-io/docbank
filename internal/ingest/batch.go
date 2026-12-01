package ingest

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/kit/packstore"
)

var openBatchSource = blob.OpenNoFollow

type pendingLocalFile struct {
	parent               *ingestDirectory
	openPath, sourcePath string
	replacement          *store.Node // nil for ordinary imports; ID zero for an absent target.
	content              localFileContent
	observation          store.UnchangedIngest
	unchanged            bool
	staged               bool
	err                  error
}

// flush overlaps durable publication, then commits in input order. Joining
// every preparation before metadata and cleanup keeps the mutation lease's
// lifetime unchanged and prevents deleting loose duplicates beneath a reader.
func (files *filesystemIngest) flush(
	ctx context.Context, rep *Report, progress *progressTracker,
) (retErr error) {
	if len(files.pending) == 0 {
		return nil
	}
	pending := files.pending
	files.pending = nil
	if err := ctx.Err(); err != nil {
		return err
	}
	var workers sync.WaitGroup
	for i := range pending {
		file := &pending[i]
		if file.err != nil {
			continue
		}
		workers.Go(func() {
			open := func() (*os.File, error) { return openBatchSource(file.openPath) }
			probe := false
			if file.parent.plan == nil && (file.replacement == nil || file.replacement.ID != 0) {
				probe, file.err = files.ing.Store.HasIngestSource(ctx, files.run, file.parent.id, file.sourcePath)
				if file.err != nil {
					return
				}
			}
			if !probe {
				file.staged = true
				file.content, file.err = files.ing.prepareLocalFileWith(ctx, open, file.sourcePath, progress, nil)
				return
			}
			file.content, file.err = files.ing.prepareLocalFileWith(ctx, open, file.sourcePath, progress, nil, true)
			fingerprint := file.content.fingerprint
			if file.err != nil {
				return
			}
			var replacementID int64
			if file.replacement != nil {
				replacementID = file.replacement.ID
			}
			file.observation, file.unchanged, file.err = files.ing.Store.UnchangedIngestSource(ctx, files.run, file.parent.id,
				filepath.Base(file.sourcePath), replacementID, file.content.hash, file.content.size, file.sourcePath, file.content.mtime)
			if file.err != nil {
				return
			}
			if file.unchanged {
				file.err = files.verifyStoredContent(ctx, file.content)
				if file.err == nil {
					return
				}
				if !errors.Is(file.err, packstore.ErrPhysicalAuthorityMissing) && !errors.Is(file.err, packstore.ErrPhysicalMissing) && !errors.Is(file.err, os.ErrNotExist) {
					return
				}
				file.err = nil
				file.unchanged = false
			}
			inspected := file.content
			file.staged = true
			file.content, file.err = files.ing.prepareLocalFileWith(ctx, open, file.sourcePath, nil, &fingerprint)
			if file.err == nil && (file.content.hash != inspected.hash || file.content.size != inspected.size) {
				file.err = fmt.Errorf("%s: %w", file.sourcePath, ErrSourceChanged)
			}
		})
	}
	workers.Wait()
	// Publication order can differ from input order. An earlier duplicate may
	// need a later writer's verified receipt to restore missing authority.
	created := make(map[string]store.BlobPhysical, len(pending))
	for _, file := range pending {
		if file.err == nil && file.content.physical.Created {
			created[file.content.hash] = file.content.physical
		}
	}
	defer func() {
		// Cancellation can leave prepared files that never reached a transaction.
		for _, file := range pending {
			if file.staged && file.content.hash != "" {
				retErr = errors.Join(retErr, files.ing.cleanupLoose(ctx, file.content.hash))
			}
		}
	}()
	for i := range pending {
		file := &pending[i]
		if err := ctx.Err(); err != nil {
			return err
		}
		var added bool
		var resolution store.IngestDirectoryResolution
		observation, unchanged := file.observation, file.unchanged
		err := file.err
		if err == nil {
			if physical, ok := created[file.content.hash]; ok {
				file.content.physical = physical
			}
			if !unchanged && !file.content.physical.Created {
				err = files.verifyPreparedContent(ctx, file.content)
			}
			for err == nil && !unchanged {
				run := files.run.WithDeferredObservations(files.unchanged)
				if file.replacement != nil {
					added, resolution, err = files.recordReplacement(ctx, run, file.parent, file.sourcePath, file.content, file.replacement)
				} else {
					added, resolution, err = files.recordPreparedFile(ctx, run, file.parent, file.sourcePath, file.content)
				}
				if stale, ok := errors.AsType[*store.StaleIngestObservationError](err); ok {
					for j, buffered := range files.unchanged {
						if buffered == stale.Observation {
							files.unchanged = append(files.unchanged[:j], files.unchanged[j+1:]...)
							rep.Skipped--
							rep.Failed = append(rep.Failed, FileError{Path: reportPath(buffered.Path), Err: err})
							break
						}
					}
					err = nil
					continue
				}
				if err == nil {
					files.unchanged = nil
					rep.IngestID = files.run.ID()
				}
				break
			}
			if err == nil && unchanged && rep.IngestID != "" {
				err = files.ing.Store.ObserveUnchangedIngest(ctx, files.run, observation)
			}
		}
		if file.staged && file.content.hash != "" {
			err = mutationCleanupResult(err, files.ing.cleanupLoose(ctx, file.content.hash))
			file.content.hash = ""
		}
		if err == nil && unchanged && rep.IngestID == "" {
			files.unchanged = append(files.unchanged, observation)
		}
		if err := files.recordOutcome(ctx, rep, file.sourcePath, added, resolution, err, progress); err != nil {
			return err
		}
	}
	return nil
}

func (files *filesystemIngest) verifyStoredContent(ctx context.Context, content localFileContent) error {
	reader, size, err := files.ing.Blobs.OpenStreamContext(ctx, content.hash)
	if err != nil {
		return err
	}
	verifyErr := reader.Verify()
	closeErr := reader.Close()
	if size != content.size {
		return errors.Join(fmt.Errorf("stored content size %d differs from %d", size, content.size), verifyErr, closeErr)
	}
	return errors.Join(verifyErr, closeErr)
}

// verifyPreparedContent checks the deduplicated loose file when it has no catalog authority yet.
func (files *filesystemIngest) verifyPreparedContent(ctx context.Context, content localFileContent) error {
	err := files.verifyStoredContent(ctx, content)
	if err == nil || (!errors.Is(err, packstore.ErrPhysicalAuthorityMissing) && !errors.Is(err, packstore.ErrPhysicalMissing) && !errors.Is(err, os.ErrNotExist)) {
		return err
	}
	_, authorityErr := files.ing.Store.PhysicalContent(ctx, content.hash)
	if !errors.Is(authorityErr, store.ErrNotFound) {
		return errors.Join(err, authorityErr)
	}
	backend, ok := files.ing.Blobs.ReadBackend(packstore.StoreID(files.ing.Store.PrimaryBlobStoreID()))
	if !ok {
		return err
	}
	encoding := packstore.LooseEncodingRaw
	if content.physical.Encoding == "zstd" {
		encoding = packstore.LooseEncodingZstd
	}
	reader, size, openErr := backend.OpenLoose(ctx, packstore.Hash(content.hash), packstore.LooseLocation{Encoding: encoding, LogicalSize: content.size, StoredSize: content.physical.StoredBytes})
	if openErr != nil {
		return errors.Join(err, openErr)
	}
	verifyErr, closeErr := reader.Verify(), reader.Close()
	if size != content.size {
		return errors.Join(fmt.Errorf("stored content size %d differs from %d", size, content.size), verifyErr, closeErr)
	}
	return errors.Join(verifyErr, closeErr)
}
