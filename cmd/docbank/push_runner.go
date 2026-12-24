package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"uuid"

	"golang.org/x/text/unicode/norm"

	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/ingest"
	"go.kenn.io/docbank/internal/store"
)

// errPushFilesFailed reports that some files were not pushed. Every other file
// was processed, and running the same command again retries the failed ones.
var errPushFilesFailed = errors.New("some files were not pushed")

// pushOptions defines one folder push. Watch uses the watched-inbox stability
// defaults and rules; a one-shot run processes current files immediately.
// Progress receives each acknowledged outcome and Failure each file the run
// skipped after the daemon or the local source rejected it.
type pushOptions struct {
	Folder   config.WatchConfig
	Watch    bool
	Status   io.Writer
	Progress func(ref, outcome string) error
	Failure  func(ref string, err error) error
}

// pushReport counts acknowledged outcomes, rejections, and outstanding retries.
type pushReport struct {
	Added   int
	Updated int
	Skipped int
	Failed  int
	Waiting int
}

func (r pushReport) failure() error {
	if r.Waiting > 0 {
		return fmt.Errorf("%w: %d failed, %d waiting", errPushFilesFailed, r.Failed, r.Waiting)
	}
	if r.Failed > 0 {
		return fmt.Errorf("%w: %d failed", errPushFilesFailed, r.Failed)
	}
	return nil
}

// executePush executes a folder push without discovering or starting a local daemon.
// It first reads every cursor of the push name, so a wrong key, a failed key
// proof, or a push name in use by a daemon watch fails before any scan. Watch
// mode survives a retryable failure of that first read and rereads the cursors
// at the start of every scan that has files to push. Each scan is one ingest
// run on the daemon. A file the daemon rejects is reported
// and skipped. Transport failures and daemon-side errors stop a one-shot run;
// watch mode observes the file again after a fresh settle window. A failed key
// proof, an invalid daemon response, a refused key, or a push name in use by a
// daemon watch stops either mode.
func executePush(ctx context.Context, connection *daemonconn.Connection, opts pushOptions) (pushReport, error) {
	var report pushReport
	if connection == nil {
		return report, errors.New("push requires a daemon connection")
	}
	p := &pusher{connection: connection, opts: opts, report: &report, trashed: map[string]struct{}{}, claims: map[string]string{}}
	scanner, err := ingest.NewFolderScanner(opts.Folder, p.process, p.reject)
	if err != nil {
		return report, err
	}
	cursors, err := connection.PushCursors(ctx, opts.Folder.Name)
	if err != nil && (!opts.Watch || stopsRun(err) || !retryable(err)) {
		return report, err
	}
	p.setCursors(cursors)
	if opts.Watch {
		p.waiting = make(map[string]struct{})
		p.connectionStatus(err)
		err = scanner.Run(ctx)
		report.Waiting = p.waitingCount()
	} else {
		err = scanner.ScanOnce(ctx, 32)
	}
	if failure := report.failure(); failure != nil {
		err = errors.Join(err, failure)
	}
	return report, err
}

// pusher holds a copy of the daemon's cursors and updates it from its own
// receipts. A one-shot run is a single scan, so its startup copy is current.
// Watch mode rereads the cursors at the start of each scan that has files to
// push: an upload whose response was lost, a trashed or purged document, or
// another producer can change the daemon's cursors between scans.
type pusher struct {
	mu         sync.Mutex // Serialize client state and callbacks while uploads overlap.
	connection *daemonconn.Connection
	opts       pushOptions
	report     *pushReport
	cursors    map[string]api.PushSourceCursor
	forms      map[string][]string // NFC form to the cursor references that spell it.
	claims     map[string]string   // Cursor reference to the file in another form that uses it.
	cursorScan uint64
	cursorErr  error
	runScan    uint64
	runID      string
	offline    bool
	waiting    map[string]struct{}
	trashed    map[string]struct{}
	uploads    map[string]chan struct{} // First digest byte bounds this to 256 slots.
}

func (p *pusher) waitingCount() int {
	count := 0
	for ref := range p.waiting {
		info, err := os.Lstat(filepath.Join(p.opts.Folder.Source, filepath.FromSlash(ref)))
		if !errors.Is(err, fs.ErrNotExist) && (err != nil || info.Mode().IsRegular()) {
			count++
		}
	}
	return count
}

func (p *pusher) connectionStatus(err error) {
	if p.opts.Status == nil || p.offline == (err != nil) {
		return
	}
	p.offline = err != nil
	if p.offline {
		_, _ = fmt.Fprintf(p.opts.Status, "cannot push to the daemon, will keep trying: %s\n", strings.Join(strings.Fields(err.Error()), " "))
	} else {
		_, _ = fmt.Fprintln(p.opts.Status, "daemon is responding again, resuming push")
	}
}

// settle drops a file the daemon has answered for and, with nothing left
// waiting, ends an outage. The caller holds mu.
func (p *pusher) settle(ref string) {
	delete(p.waiting, ref)
	if p.waitingCount() == 0 {
		p.connectionStatus(nil)
	}
}

// refuse rejects a file that push could not upload. Only an answer from the
// daemon, unlike a local limit or name clash, can end an outage.
func (p *pusher) refuse(ctx context.Context, ref string, err error) error {
	if _, answered := daemonconn.ResponseStatus(err); answered {
		p.mu.Lock()
		p.settle(ref)
		p.mu.Unlock()
	}
	return p.reject(ctx, ref, err)
}

// reject reports a file or subdirectory the scanner could not read. The
// scanner reports it once and continues with the rest of the folder.
func (p *pusher) reject(_ context.Context, ref string, err error) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.waiting, ref)
	p.report.Failed++
	if p.opts.Failure != nil {
		return p.opts.Failure(ref, err)
	}
	return nil
}

// refreshCursors rereads the daemon's cursors once per watch scan. A failed
// read is remembered for the rest of that scan, so the remaining files are
// deferred without hashing them or repeating the request; a later scan tries
// again.
func (p *pusher) refreshCursors(ctx context.Context, scan uint64) error {
	if scan == p.cursorScan {
		return p.cursorErr
	}
	cursors, err := p.connection.PushCursors(ctx, p.opts.Folder.Name)
	p.cursorScan, p.cursorErr = scan, err
	if err == nil {
		p.setCursors(cursors)
	}
	return err
}

func (p *pusher) setCursors(cursors map[string]api.PushSourceCursor) {
	p.cursors, p.forms = cursors, map[string][]string{}
	for ref := range cursors {
		p.addForm(ref)
	}
}

func (p *pusher) addForm(ref string) {
	form := norm.NFC.String(ref)
	if !slices.Contains(p.forms[form], ref) {
		p.forms[form] = append(p.forms[form], ref)
	}
}

// sourceRef returns the reference that identifies file on the daemon. Vault
// names are NFC, so a cursor that differs only in Unicode form is this file,
// and keeps its stored reference. It is an error if the folder also holds that
// cursor's file separately: sharing one document would overwrite its content.
func (p *pusher) sourceRef(file ingest.FolderFile) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	ref := file.Ref
	if _, ok := p.cursors[ref]; !ok {
		stored := p.forms[norm.NFC.String(ref)]
		if len(stored) > 1 {
			return "", errors.New("this name is stored in more than one Unicode form, as separate documents; rename the file to push it as a new one")
		}
		if len(stored) == 0 {
			return ref, nil
		}
		ref = stored[0]
	}
	for _, other := range []string{ref, p.claims[ref]} {
		if other == "" || other == file.Ref {
			continue
		}
		// A filesystem that ignores Unicode form finds this same file.
		info, err := os.Lstat(filepath.Join(p.opts.Folder.Source, filepath.FromSlash(other)))
		switch {
		case errors.Is(err, fs.ErrNotExist):
		case err == nil && !info.Mode().IsRegular(): // Push skips links and folders.
		case err != nil:
			return "", &ingest.SourceAccessError{Err: fmt.Errorf("checking for a second copy of this name: %w", err)}
		case !os.SameFile(info, file.Info):
			return "", errors.New("this folder has two files whose names differ only in Unicode form; rename one of them")
		}
	}
	if ref == file.Ref {
		delete(p.claims, ref)
	} else {
		p.claims[ref] = file.Ref
	}
	return ref, nil
}

func (p *pusher) process(ctx context.Context, file ingest.FolderFile) error {
	outcome, err := p.push(ctx, file)
	if err != nil {
		return p.fail(ctx, file, err)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.waiting, file.Ref)
	if outcome != "skipped" || p.waitingCount() == 0 {
		p.connectionStatus(nil)
	}
	if _, reported := p.trashed[file.Ref]; reported {
		delete(p.trashed, file.Ref)
		p.report.Failed--
	}
	switch outcome {
	case "added":
		p.report.Added++
	case "updated":
		p.report.Updated++
	case "skipped":
		p.report.Skipped++
	}
	if p.opts.Progress != nil {
		return p.opts.Progress(file.Ref, outcome)
	}
	return nil
}

// fail decides whether one file's error stops the run, asks the scanner to
// observe the file again later, or is reported while the run continues. A
// rejection counts as a failure only when the file still matches what was
// hashed: a digest or size rejection after a local edit is a source change.
func (p *pusher) fail(ctx context.Context, file ingest.FolderFile, err error) error {
	if ctx.Err() != nil || errors.Is(err, ingest.ErrSourceChanged) || stopsRun(err) {
		return err
	}
	if _, local := errors.AsType[*ingest.SourceAccessError](err); local {
		return err
	}
	if retryable(err) {
		if p.opts.Watch {
			p.connectionStatus(err)
		}
		return fmt.Errorf("%w: %w", ingest.ErrRetryLater, err)
	}
	if changed := file.Unchanged(); changed != nil {
		if errors.Is(changed, ingest.ErrSourceChanged) {
			return changed
		}
		return fmt.Errorf("%w: %w", ingest.ErrRetryLater, changed)
	}
	if p.opts.Watch && errors.Is(err, store.ErrPushSourceTrashed) {
		p.mu.Lock()
		p.settle(file.Ref)
		_, reported := p.trashed[file.Ref]
		p.trashed[file.Ref] = struct{}{}
		p.mu.Unlock()
		if !reported {
			if rejectErr := p.reject(ctx, file.Ref, err); rejectErr != nil {
				return rejectErr
			}
		}
		return &ingest.RetryAfterError{After: max(p.opts.Folder.SettleTime.Std(), time.Second), Err: err}
	}
	return p.refuse(ctx, file.Ref, err)
}

func stopsRun(err error) bool {
	if daemonconn.IsKeyProofError(err) || daemonconn.IsResponseDecodeError(err) {
		return true
	}
	if code, ok := daemonconn.ProblemCode(err); ok && code == "push_name_in_use" {
		return true
	}
	status, ok := daemonconn.ResponseStatus(err)
	return ok && (status == http.StatusUnauthorized || status == http.StatusForbidden)
}

func retryable(err error) bool {
	if daemonconn.IsTransportError(err) || errors.Is(err, daemonconn.ErrPushResponseInterrupted) {
		return true
	}
	status, ok := daemonconn.ResponseStatus(err)
	return ok && (status >= http.StatusInternalServerError ||
		status == http.StatusRequestTimeout || status == http.StatusTooManyRequests)
}

func (p *pusher) push(ctx context.Context, file ingest.FolderFile) (string, error) {
	if file.Info.Size() > blob.MaxIngestBytes {
		return "", fmt.Errorf("source exceeds upload limit of %d bytes", blob.MaxIngestBytes)
	}
	if p.opts.Watch {
		p.waiting[file.Ref] = struct{}{}
		if err := p.refreshCursors(ctx, file.Scan); err != nil {
			return "", err
		}
	}
	ref, err := p.sourceRef(file)
	if err != nil {
		return "", err
	}
	p.mu.Lock()
	cursor, known := p.cursors[ref]
	p.mu.Unlock()
	if known && cursor.Trashed {
		return "", fmt.Errorf("archived document %d is in trash; restore it to push this file: %w", cursor.NodeID, store.ErrPushSourceTrashed)
	}
	digest, err := file.Digest(ctx)
	if err != nil {
		return "", err
	}
	if known && cursor.Hash == digest && cursor.Size == file.Info.Size() {
		return "skipped", nil
	}
	mimeType, err := detectMIME(file)
	if err != nil {
		return "", err
	}
	p.mu.Lock()
	if file.Scan != p.runScan {
		p.runScan, p.runID = file.Scan, uuid.NewV4().String()
	}
	runID := p.runID
	p.mu.Unlock()
	release, err := p.beginUpload(ctx, digest)
	if err != nil {
		return "", err
	}
	defer release()
	previousCursor := store.PushSourceAbsent
	if known {
		previousCursor = cursor.Token
	}
	receipt, err := p.connection.PushUpload(ctx, store.PushSource{
		Name: p.opts.Folder.Name, Ref: ref,
		ModifiedAt: file.Info.ModTime().UTC().Format(time.RFC3339Nano),
	}, store.PushContent{
		RunID: runID, PreviousCursor: previousCursor,
		ParentPath: path.Join(p.opts.Folder.Destination, path.Dir(file.Ref)),
		Name:       path.Base(file.Ref), Hash: digest, Size: file.Info.Size(), MIMEType: mimeType,
	}, contextReader{ctx: ctx, reader: file.File})
	if err != nil {
		if code, ok := daemonconn.ProblemCode(err); ok && (code == "digest_mismatch" || code == "size_mismatch") {
			// Metadata alone cannot detect an in-place edit that restores mtime.
			if _, seekErr := file.File.Seek(0, io.SeekStart); seekErr != nil {
				return "", &ingest.SourceAccessError{Err: fmt.Errorf("rewinding rejected source: %w", seekErr)}
			}
			current, hashErr := file.Digest(ctx)
			if hashErr != nil {
				return "", hashErr
			}
			if current != digest {
				return "", ingest.ErrSourceChanged
			}
		}
		return "", err
	}
	p.mu.Lock()
	p.cursors[ref] = api.PushSourceCursor{
		SourceRef: ref, NodeID: receipt.Node.ID, Hash: digest, Size: file.Info.Size(),
	}
	p.addForm(ref)
	p.mu.Unlock()
	return receipt.Status, nil
}

// beginUpload holds a bounded content stripe through the metadata receipt.
// A duplicate must wait for the upload that restores missing physical authority.
func (p *pusher) beginUpload(ctx context.Context, digest string) (func(), error) {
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
