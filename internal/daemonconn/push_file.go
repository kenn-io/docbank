package daemonconn

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"sync"
	"time"
	"uuid"

	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/ingest"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/store"
)

// PushUploads groups uploads by scan and serializes duplicate content within a folder push.
type PushUploads struct {
	mu      sync.Mutex
	runScan uint64
	runID   string
	uploads map[string]chan struct{} // First digest byte bounds this to 256 slots.
}

// Upload sends a changed file and checks whether a rejected source changed during transfer.
func (p *PushUploads) Upload(ctx context.Context, conn *Connection, folder config.WatchConfig, file ingest.FolderFile, ref, digest, previousCursor string) (api.PushUploadReceipt, error) {
	mimeType, err := detectMIME(file)
	if err != nil {
		return api.PushUploadReceipt{}, err
	}
	p.mu.Lock()
	if file.Scan != p.runScan {
		p.runScan, p.runID = file.Scan, uuid.NewV4().String()
	}
	runID := p.runID
	p.mu.Unlock()
	release, err := p.beginUpload(ctx, digest)
	if err != nil {
		return api.PushUploadReceipt{}, err
	}
	defer release()
	receipt, err := conn.PushUpload(ctx, photostore.PushSource{
		Name: folder.Name, Ref: ref,
		ModifiedAt: file.Info.ModTime().UTC().Format(time.RFC3339Nano),
	}, store.PushContent{
		RunID: runID, PreviousCursor: previousCursor,
		ParentPath: path.Join(folder.Destination, path.Dir(file.Ref)),
		Name:       path.Base(file.Ref), Hash: digest, Size: file.Info.Size(), MIMEType: mimeType,
	}, contextReader{ctx: ctx, reader: file.File})
	if err != nil {
		if code, ok := ProblemCode(err); ok && (code == "digest_mismatch" || code == "size_mismatch") {
			// Metadata alone cannot detect an in-place edit that restores mtime.
			if _, seekErr := file.File.Seek(0, io.SeekStart); seekErr != nil {
				return api.PushUploadReceipt{}, &ingest.SourceAccessError{Err: fmt.Errorf("rewinding rejected source: %w", seekErr)}
			}
			current, hashErr := file.Digest(ctx)
			if hashErr != nil {
				return api.PushUploadReceipt{}, hashErr
			}
			if current != digest {
				return api.PushUploadReceipt{}, ingest.ErrSourceChanged
			}
		}
		return api.PushUploadReceipt{}, err
	}
	return receipt, nil
}

// beginUpload holds a bounded content stripe through the metadata receipt.
// A duplicate must wait for the upload that restores missing physical authority.
func (p *PushUploads) beginUpload(ctx context.Context, digest string) (func(), error) {
	p.mu.Lock()
	if p.uploads == nil {
		p.uploads = make(map[string]chan struct{})
	}
	slot := p.uploads[digest[:2]]
	if slot == nil {
		slot = make(chan struct{}, 1)
		p.uploads[digest[:2]] = slot
	}
	p.mu.Unlock()
	select {
	case slot <- struct{}{}:
		release := func() { <-slot }
		if err := ctx.Err(); err != nil {
			release()
			return nil, err
		}
		return release, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// detectMIME sniffs the file head and leaves the file positioned at its start.
func detectMIME(file ingest.FolderFile) (string, error) {
	if _, err := file.File.Seek(0, io.SeekStart); err != nil {
		return "", &ingest.SourceAccessError{Err: fmt.Errorf("rewinding source: %w", err)}
	}
	head := make([]byte, ingest.MIMESniffBytes(file.Ref))
	n, err := file.File.Read(head)
	if err != nil && !errors.Is(err, io.EOF) {
		return "", &ingest.SourceAccessError{Err: fmt.Errorf("reading file type: %w", err)}
	}
	if _, err := file.File.Seek(0, io.SeekStart); err != nil {
		return "", &ingest.SourceAccessError{Err: fmt.Errorf("rewinding source: %w", err)}
	}
	return ingest.DetectMIME(file.Ref, head[:n]), nil
}

type contextReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := r.reader.Read(p)
	if ctxErr := r.ctx.Err(); ctxErr != nil {
		return n, ctxErr
	}
	if err != nil && !errors.Is(err, io.EOF) &&
		!errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
		err = &ingest.SourceAccessError{Err: fmt.Errorf("reading source: %w", err)}
	}
	return n, err
}
