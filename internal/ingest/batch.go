package ingest

import (
	"context"
	"errors"
	"os"
	"sync"

	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/store"
)

var openBatchSource = blob.OpenNoFollow

type pendingLocalFile struct {
	parent               *ingestDirectory
	openPath, sourcePath string
	replacement          *corestore.Node // nil for ordinary imports; ID zero for an absent target.
	content              localFileContent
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
	prepareBatch(pending, func(i int) (localFileContent, error) {
		file := &pending[i]
		return files.ing.prepareLocalFileWith(ctx, func() (*os.File, error) { return openBatchSource(file.openPath) }, file.sourcePath, progress, nil)
	})
	defer func() {
		// Cancellation can leave prepared files that never reached a transaction.
		for _, file := range pending {
			if file.content.hash != "" {
				retErr = errors.Join(retErr, files.ing.cleanupLoose(ctx, file.content.hash))
			}
		}
	}()

	results := files.saveBatch(ctx, pending)
	saved := results != nil
	if saved {
		// Count the entire commit before a cancelled preparation can stop reporting.
		for i := range pending {
			file := &pending[i]
			if file.err != nil {
				continue
			}
			result := results[0]
			results = results[1:]
			_ = files.ing.cleanupLoose(ctx, file.content.hash)
			file.content.hash = ""
			if err := files.recordOutcome(ctx, rep, file.sourcePath, result.Added, result.Resolution, nil, progress); err != nil {
				return err
			}
		}
	}
	for i := range pending {
		file := &pending[i]
		if saved && file.err == nil {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		var added bool
		var resolution photostore.IngestDirectoryResolution
		err := file.err
		if err == nil {
			if file.replacement != nil {
				added, resolution, err = files.recordReplacement(
					ctx, file.parent, file.sourcePath, file.content, file.replacement,
				)
			} else {
				added, resolution, err = files.recordPreparedFile(ctx, file.parent, file.sourcePath, file.content)
			}
		}
		if file.content.hash != "" {
			err = mutationCleanupResult(err, files.ing.cleanupLoose(ctx, file.content.hash))
			file.content.hash = ""
		}
		if err := files.recordOutcome(ctx, rep, file.sourcePath, added, resolution, err, progress); err != nil {
			return err
		}
	}
	return nil
}

// saveBatch returns nil to retry files individually when a group fails.
func (files *filesystemIngest) saveBatch(ctx context.Context, pending []pendingLocalFile) []store.IngestedFile {
	if len(pending) < 2 {
		return nil
	}
	prepared := make([]store.PreparedIngestFile, 0, len(pending))
	for _, file := range pending {
		if file.err == nil {
			prepared = append(prepared, store.PreparedIngestFile{
				ParentID: file.parent.id, DirectoryPlan: file.parent.plan, Replacement: file.replacement,
				BlobHash: file.content.hash, Size: file.content.size, MimeType: file.content.mimeType,
				OriginalPath: file.sourcePath, OriginalMtime: file.content.mtime, Physical: file.content.physical,
			})
		}
	}
	if len(prepared) < 2 {
		return nil
	}
	results, err := files.ing.Store.IngestFiles(ctx, files.run, prepared)
	if err != nil {
		return nil
	}
	return results
}

const localBatchSize = 32

func prepareBatch(pending []pendingLocalFile, prepare func(int) (localFileContent, error)) {
	var workers sync.WaitGroup
	for i := range pending {
		file := &pending[i]
		if file.err != nil {
			continue
		}
		workers.Go(func() {
			file.content, file.err = prepare(i)
		})
	}
	workers.Wait()
	// Publication order can differ from input order. An earlier duplicate may
	// need a later writer's verified receipt even if its source changed afterward.
	created := make(map[string]corestore.BlobPhysical, len(pending))
	for _, file := range pending {
		if file.content.physical.Created && (file.err == nil || errors.Is(file.err, ErrSourceChanged)) {
			created[file.content.hash] = file.content.physical
		}
	}
	for i := range pending {
		file := &pending[i]
		if physical, ok := created[file.content.hash]; ok {
			file.content.physical = physical
		}
	}
}
