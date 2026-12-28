package daemonconn

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/productionstore"
	"io"
)

// HashMailboxSource returns the SHA-256 of a source that must hold exactly size bytes.
func HashMailboxSource(ctx context.Context, source io.Reader, size int64) (string, error) {
	if size < 1 || size > productionstore.MailboxContainerBytes {
		return "", productionstore.ErrMailboxLimit
	}
	h := sha256.New()
	reader := contextReader{ctx: ctx, reader: io.LimitReader(source, size+1)}
	n, err := io.CopyBuffer(h, reader, make([]byte, 64<<10))
	if err != nil {
		return "", err
	}
	if n != size {
		return "", corestore.ErrMailboxConflict
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// UploadMailboxChunks uploads the chunks of source that the container does not hold yet.
func (c *Connection) UploadMailboxChunks(ctx context.Context, source io.ReaderAt, container productionstore.MailboxContainer, progress io.Writer) error {
	saved := make(map[int]productionstore.MailboxChunk, len(container.Chunks))
	for _, chunk := range container.Chunks {
		saved[chunk.Index] = chunk
	}
	for index, offset := 0, int64(0); offset < container.Size && container.State != "sealed"; index, offset = index+1, offset+productionstore.MailboxChunkBytes {
		size := min(productionstore.MailboxChunkBytes, container.Size-offset)
		chunkHash, err := HashMailboxSource(ctx, io.NewSectionReader(source, offset, size), size)
		if err != nil {
			return err
		}
		if chunk, ok := saved[index]; ok {
			if chunk.SHA256 != chunkHash || chunk.Size != size {
				return fmt.Errorf("saved chunk %d differs from source: %w", index, corestore.ErrMailboxConflict)
			}
			_, _ = fmt.Fprintf(progress, "Verified %d of %d saved bytes\n", offset+size, container.Size)
			continue
		}
		if err = c.UploadMailboxChunk(ctx, container.ID, index, chunkHash, size, io.NewSectionReader(source, offset, size)); err != nil {
			return err
		}
		_, _ = fmt.Fprintf(progress, "Uploaded %d of %d bytes\n", offset+size, container.Size)
	}
	return nil
}

// StartMailboxImport looks for a repeat again, since one can start during a long upload.
func (c *Connection) StartMailboxImport(ctx context.Context, newJobID string, r productionstore.MailboxJobRequest) (productionstore.MailboxJob, error) {
	if newJobID == "" {
		if err := c.CheckMailboxRepeat(ctx, r.ID, r.ContainerSHA256, r.Settings.Dialect, r.Settings.DestinationID); err != nil {
			return productionstore.MailboxJob{}, err
		}
	}
	return c.BeginMailboxJob(ctx, r)
}

// CheckMailboxRepeat rejects an import of a source that another job already covers.
func (c *Connection) CheckMailboxRepeat(ctx context.Context, id, hash, dialect string, destinationID int64) error {
	if id != "" {
		// Reusing an existing job ID is an idempotent retry.
		if _, err := c.MailboxJob(ctx, id); !errors.Is(err, corestore.ErrNotFound) {
			return err
		}
	}
	const limit = 20
	for after := ""; ; {
		jobs, err := c.MailboxJobs(ctx, after, limit)
		if err != nil {
			return err
		}
		for _, job := range jobs {
			// A queued or running job has yet to add its messages.
			if (job.Live() || job.Imported > 0) && job.ContainerSHA256 == hash && job.Settings.Dialect == dialect && job.Settings.DestinationID == destinationID {
				return mailboxRepeatError(job)
			}
		}
		if len(jobs) < limit {
			return nil
		}
		after = jobs[len(jobs)-1].ID
	}
}

func mailboxRepeatError(job productionstore.MailboxJob) error {
	found := "job " + job.ID + " already added messages from this mailbox to this folder"
	if job.Live() {
		found = "job " + job.ID + ", which imports this mailbox into this folder, is still " + job.State
	}
	return errors.New(found + "; pass a new --job-id to import another copy")
}
