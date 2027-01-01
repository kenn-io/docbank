package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
	"uuid"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/hostedvault"
	"go.kenn.io/docbank/internal/ingest"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/vaultrecord"
)

const (
	// hostedUploadPreflightTimeout stays strictly below the browser upload
	// channel's 60s ready wait so a slow provider helper returns a structured
	// error instead of triggering a socket timeout.
	hostedUploadPreflightTimeout = 45 * time.Second

	// hostedUploadResponseTimeout bounds how long the daemon waits for upstream
	// response headers and receipt/error body after transmission completes.
	// Staying below the browser's 60s response wait returns a structured timeout
	// error even if the host stalls.
	hostedUploadResponseTimeout = 45 * time.Second

	// hostedUploadWriteTimeout bounds terminal WebSocket writes so a dead
	// browser connection cannot block the handler indefinitely.
	hostedUploadWriteTimeout = 10 * time.Second

	// hostedUploadProgressInterval throttles mid-chunk upload_progress frames
	// while a single chunk is slowly draining to the upstream host so the
	// browser's 60s response deadline resets on genuine forward byte progress.
	hostedUploadProgressInterval = 10 * time.Second

	// hostedUploadMaxWindowFrames bounds queued browser binary frames ahead of
	// the upstream pipe so readHostedUploadFrames never blocks on backpressure
	// and can always receive cancel frames or detect disconnects immediately.
	hostedUploadMaxWindowFrames = 3
)

var errWebUploadDisconnected = errors.New("browser upload disconnected")

// hostedUploadWatchdog bounds upstream stalls while streaming request bytes or
// waiting for response headers/body, resetting on forward upstream progress so
// long uploads succeed as long as bytes keep moving.
type hostedUploadWatchdog struct {
	timeout  time.Duration
	onExpire func()

	mu       sync.Mutex
	timer    *time.Timer
	gen      uint64
	armed    bool
	response bool
	stopped  bool
}

func newHostedUploadWatchdog(timeout time.Duration, onExpire func()) *hostedUploadWatchdog {
	return &hostedUploadWatchdog{timeout: timeout, onExpire: onExpire}
}

func (w *hostedUploadWatchdog) resetLocked() {
	if w.timer != nil {
		w.timer.Stop()
	}
	w.gen++
	gen := w.gen
	w.timer = time.AfterFunc(w.timeout, func() {
		w.mu.Lock()
		stale := w.stopped || !w.armed || w.gen != gen
		w.mu.Unlock()
		if !stale {
			w.onExpire()
		}
	})
}

func (w *hostedUploadWatchdog) beginWrite() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.stopped || w.response {
		return
	}
	w.armed = true
	w.resetLocked()
}

func (w *hostedUploadWatchdog) endWrite() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.stopped || w.response {
		return
	}
	w.armed = false
	w.gen++
	if w.timer != nil {
		w.timer.Stop()
		w.timer = nil
	}
}

func (w *hostedUploadWatchdog) noteProgress() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.stopped || !w.armed || w.response {
		return
	}
	w.resetLocked()
}

func (w *hostedUploadWatchdog) beginResponse() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.stopped || w.response {
		return
	}
	w.response = true
	w.armed = true
	w.resetLocked()
}

func (w *hostedUploadWatchdog) stop() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.stopped = true
	w.armed = false
	w.gen++
	if w.timer != nil {
		w.timer.Stop()
		w.timer = nil
	}
}

type hostedUploadPipeWriter struct {
	pw       *io.PipeWriter
	watchdog *hostedUploadWatchdog
}

func (w *hostedUploadPipeWriter) Write(p []byte) (int, error) {
	w.watchdog.beginWrite()
	n, err := w.pw.Write(p)
	w.watchdog.endWrite()
	return n, err
}

type hostedUploadProgress struct {
	expectedSize int64
	interval     time.Duration
	emit         func(int64)

	mu           sync.Mutex
	inPayload    bool
	chunkBase    int64
	chunkLimit   int64
	forwarded    int64
	lastEmitted  int64
	lastEmitTime time.Time
}

func newHostedUploadProgress(expectedSize int64, interval time.Duration, emit func(int64)) *hostedUploadProgress {
	return &hostedUploadProgress{
		expectedSize: expectedSize,
		interval:     interval,
		emit:         emit,
		lastEmitTime: time.Now(),
	}
}

func (p *hostedUploadProgress) beginPayloadWrite(n int64) {
	if p == nil || n <= 0 {
		return
	}
	p.mu.Lock()
	p.inPayload = true
	p.chunkBase = p.forwarded
	p.chunkLimit = min(p.chunkBase+n, p.expectedSize)
	p.mu.Unlock()
}

func (p *hostedUploadProgress) noteRead(n int64) {
	if p == nil || n <= 0 {
		return
	}
	p.mu.Lock()
	if !p.inPayload || p.forwarded >= p.chunkLimit {
		p.mu.Unlock()
		return
	}
	p.forwarded = min(p.forwarded+n, p.chunkLimit)
	forwarded := p.forwarded
	now := time.Now()
	shouldEmit := forwarded > p.lastEmitted && now.Sub(p.lastEmitTime) >= p.interval
	if shouldEmit {
		p.lastEmitted = forwarded
		p.lastEmitTime = now
	}
	p.mu.Unlock()
	if shouldEmit {
		p.emit(forwarded)
	}
}

func (p *hostedUploadProgress) endPayloadWrite(written int64) {
	if p == nil {
		return
	}
	p.mu.Lock()
	if written > 0 {
		target := min(p.chunkBase+written, p.expectedSize)
		if target > p.forwarded {
			p.forwarded = target
		}
	}
	p.inPayload = false
	p.chunkLimit = p.forwarded
	forwarded := p.forwarded
	shouldEmit := forwarded > p.lastEmitted
	if shouldEmit {
		p.lastEmitted = forwarded
		p.lastEmitTime = time.Now()
	}
	p.mu.Unlock()
	if shouldEmit {
		p.emit(forwarded)
	}
}

type hostedPayloadWriter struct {
	w        io.Writer
	progress *hostedUploadProgress
}

func (w *hostedPayloadWriter) Write(p []byte) (int, error) {
	w.progress.beginPayloadWrite(int64(len(p)))
	n, err := w.w.Write(p)
	w.progress.endPayloadWrite(int64(n))
	return n, err
}

type hostedUploadPipeReader struct {
	pr       *io.PipeReader
	watchdog *hostedUploadWatchdog
	progress *hostedUploadProgress
}

func (r *hostedUploadPipeReader) Read(p []byte) (int, error) {
	n, err := r.pr.Read(p)
	if n > 0 {
		r.watchdog.noteProgress()
		r.progress.noteRead(int64(n))
	}
	return n, err
}

func (r *hostedUploadPipeReader) Close() error {
	return r.pr.Close()
}

type hostedUploadFrame struct {
	data []byte
}

type hostedWebUploadReader struct {
	ctx        context.Context
	frames     <-chan hostedUploadFrame
	current    io.Reader
	inactivity time.Duration
	ended      atomic.Bool
}

func (r *hostedWebUploadReader) Read(p []byte) (int, error) {
	for {
		if r.current != nil {
			n, err := r.current.Read(p)
			if err != nil {
				r.current = nil
				if errors.Is(err, io.EOF) && n > 0 {
					return n, nil
				}
				if errors.Is(err, io.EOF) {
					continue
				}
			}
			return n, err
		}
		timer := time.NewTimer(r.inactivity)
		select {
		case frame, ok := <-r.frames:
			timer.Stop()
			if !ok {
				return 0, io.EOF
			}
			r.current = bytes.NewReader(frame.data)
		case <-timer.C:
			return 0, fmt.Errorf("reading browser upload frame: %w", context.DeadlineExceeded)
		case <-r.ctx.Done():
			timer.Stop()
			err := context.Cause(r.ctx)
			if err == nil {
				err = r.ctx.Err()
			}
			return 0, fmt.Errorf("reading browser upload frame: %w", err)
		}
	}
}

func readHostedUploadFrames(
	readCtx context.Context,
	cancelUpload context.CancelCauseFunc,
	conn *websocket.Conn,
	requestID string,
	frames chan<- hostedUploadFrame,
	ended *atomic.Bool,
) {
	for {
		conn.SetReadLimit(webUploadChunkBytes + 4096)
		messageType, data, err := conn.Read(readCtx)
		if err != nil {
			if readCtx.Err() == nil {
				cancelUpload(fmt.Errorf("%w: %w", errWebUploadDisconnected, err))
			}
			return
		}
		switch messageType {
		case websocket.MessageBinary:
			if len(data) > webUploadChunkBytes {
				cancelUpload(errWebUploadProtocol)
				return
			}
			select {
			case frames <- hostedUploadFrame{data: data}:
			default:
				// The browser exceeded the bounded flow-control window. Fail
				// immediately rather than blocking conn.Read behind data
				// backpressure.
				cancelUpload(errWebUploadProtocol)
				return
			}
		case websocket.MessageText:
			if len(data) > 4096 {
				cancelUpload(errWebUploadProtocol)
				return
			}
			var terminal webUploadMessage
			if err := json.Unmarshal(data, &terminal); err != nil || terminal.RequestID != requestID {
				cancelUpload(errWebUploadProtocol)
				return
			}
			switch terminal.Type {
			case "end":
				ended.Store(true)
				close(frames)
				return
			case "cancel":
				ended.Store(true)
				cancelUpload(errWebUploadCanceled)
				return
			default:
				cancelUpload(errWebUploadProtocol)
				return
			}
		default:
			cancelUpload(errWebUploadProtocol)
			return
		}
	}
}

type hostedWebUploadRequest struct {
	requestID      string
	provider       string
	vaultID        uuid.UUID
	configRevision string
	parentID       int64
	parentPath     string
	name           string
	mimeType       string
	expectedHash   string
	expectedSize   int64
	originalMtime  string
}

func isHostedWebUploadBegin(begin webUploadMessage) bool {
	return begin.Type == "begin" &&
		(begin.Provider != "" || begin.VaultID != "" || begin.ConfigRevision != "" || begin.ParentPath != "")
}

func validateHostedWebUploadBegin(begin webUploadMessage) (hostedWebUploadRequest, *Error) {
	if begin.Type != "begin" || begin.RequestID == "" || len(begin.RequestID) > 128 {
		return hostedWebUploadRequest{}, NewError(http.StatusUnprocessableEntity, "validation",
			"upload begin requires a bounded request identity")
	}
	if begin.ContainerID != "" {
		return hostedWebUploadRequest{}, NewError(http.StatusUnprocessableEntity, "validation",
			"package container uploads are not supported on hosted vaults")
	}
	if !config.ValidHostedProviderName(begin.Provider) {
		return hostedWebUploadRequest{}, NewError(http.StatusUnprocessableEntity, "validation",
			"hosted upload requires a valid provider name")
	}
	vaultID, validVault := parseCanonicalUUID(begin.VaultID)
	if !validVault {
		return hostedWebUploadRequest{}, NewError(http.StatusUnprocessableEntity, "validation",
			"hosted upload requires a canonical vault UUID")
	}
	if !isCanonicalConfigRevision(begin.ConfigRevision, true) {
		return hostedWebUploadRequest{}, NewError(http.StatusUnprocessableEntity, "validation",
			"hosted upload requires a canonical provider configuration revision")
	}
	hasParentID := begin.ParentID > 0
	hasParentPath := begin.ParentPath != ""
	if hasParentID == hasParentPath {
		return hostedWebUploadRequest{}, NewError(http.StatusUnprocessableEntity, "validation",
			"hosted upload requires exactly one of parent_id or parent_path")
	}
	if begin.ParentID < 0 {
		return hostedWebUploadRequest{}, NewError(http.StatusUnprocessableEntity, "validation",
			"parent_id must be a positive node ID")
	}
	if hasParentPath && store.ValidatePushDestination(begin.ParentPath) != nil {
		return hostedWebUploadRequest{}, NewError(http.StatusUnprocessableEntity, "validation",
			"parent_path must be a valid absolute virtual path without dot segments")
	}
	if !isCanonicalHash(begin.ExpectedHash) {
		return hostedWebUploadRequest{}, NewError(http.StatusUnprocessableEntity, "validation",
			"expected_hash must be canonical lowercase SHA-256")
	}
	name, err := vaultrecord.NormalizeName(begin.Name)
	if err != nil {
		return hostedWebUploadRequest{}, NewError(http.StatusUnprocessableEntity, "invalid_name", err.Error())
	}
	if begin.ExpectedSize < 0 || begin.ExpectedSize > blob.MaxIngestBytes {
		return hostedWebUploadRequest{}, NewError(http.StatusUnprocessableEntity, "validation",
			fmt.Sprintf("expected_size must be between 0 and %d", blob.MaxIngestBytes))
	}
	mimeType, err := uploadMediaType(begin.MIMEType)
	if err != nil {
		return hostedWebUploadRequest{}, NewError(http.StatusUnprocessableEntity, "validation", err.Error())
	}
	return hostedWebUploadRequest{
		requestID:      begin.RequestID,
		provider:       begin.Provider,
		vaultID:        vaultID,
		configRevision: begin.ConfigRevision,
		parentID:       begin.ParentID,
		parentPath:     begin.ParentPath,
		name:           name,
		mimeType:       mimeType,
		expectedHash:   begin.ExpectedHash,
		expectedSize:   begin.ExpectedSize,
		originalMtime:  originalMtime(begin.ModifiedTime),
	}, nil
}

// handleHostedWebUpload streams one browser upload to a hosted vault without
// acquiring the local vault mutation gate. Returns false when the WebSocket
// connection must be closed.
func handleHostedWebUpload(
	ctx context.Context,
	conn *websocket.Conn,
	d Deps,
	upgradeReq *http.Request,
	isLoginSession bool,
	begin webUploadMessage,
) bool {
	if !hostedBrowserAllowed(upgradeReq, d, isLoginSession, true) {
		return writeWebUploadError(ctx, conn, begin.RequestID, http.StatusForbidden,
			"hosted_browser_disabled", "Hosted vaults are only available from the local browser session", "") == nil
	}
	req, problem := validateHostedWebUploadBegin(begin)
	if problem != nil {
		return writeWebUploadProblem(ctx, conn, begin.RequestID, problem) == nil
	}
	svc, ok := hostedService(d)
	if !ok {
		return writeWebUploadError(ctx, conn, req.requestID, http.StatusNotFound,
			"provider_unknown", "No provider is named "+req.provider, "") == nil
	}

	// Obtain/check upload approval before sending "ready" so approval_required
	// returns before any file bytes are transmitted.
	preflightCtx, cancelPreflight := context.WithTimeout(ctx, hostedUploadPreflightTimeout)
	preflightErr := svc.EnsureAccess(preflightCtx, req.provider, req.vaultID, req.configRevision, true)
	cancelPreflight()
	if preflightErr != nil {
		if ctx.Err() != nil {
			return false
		}
		return writeHostedUploadError(ctx, conn, req.requestID, preflightErr) == nil
	}

	if err := wsjson.Write(ctx, conn, webUploadMessage{
		Type: webUploadTypeReady, RequestID: req.requestID,
	}); err != nil {
		return false
	}

	return streamHostedWebUpload(ctx, conn, svc, req)
}

func streamHostedWebUpload(
	ctx context.Context,
	conn *websocket.Conn,
	svc hostedVaultService,
	req hostedWebUploadRequest,
) bool {
	uploadCtx, cancelUpload := context.WithCancelCause(ctx)
	defer cancelUpload(nil)

	readCtx, cancelRead := context.WithCancel(ctx)
	defer cancelRead()

	watchdog := newHostedUploadWatchdog(hostedUploadResponseTimeout, func() {
		cancelUpload(context.DeadlineExceeded)
	})
	defer watchdog.stop()

	writeWithTimeout := func(fn func(context.Context) error) error {
		writeCtx, cancelWrite := context.WithTimeout(ctx, hostedUploadWriteTimeout)
		defer cancelWrite()
		return fn(writeCtx)
	}

	frames := make(chan hostedUploadFrame, hostedUploadMaxWindowFrames)
	reader := &hostedWebUploadReader{
		ctx:        uploadCtx,
		frames:     frames,
		inactivity: webUploadInactivity,
	}
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		readHostedUploadFrames(readCtx, cancelUpload, conn, req.requestID, frames, &reader.ended)
	}()

	stopReader := func() bool {
		if reader.ended.Load() {
			<-readDone
			return true
		}
		cancelRead()
		<-readDone
		return false
	}

	var latestProgress atomic.Int64
	progressSignal := make(chan struct{}, 1)
	progressStop := make(chan struct{})
	progressDone := make(chan struct{})
	var progressStopOnce sync.Once
	stopProgress := func() {
		progressStopOnce.Do(func() {
			close(progressStop)
		})
		<-progressDone
	}
	defer stopProgress()

	go func() {
		defer close(progressDone)
		var lastSent int64
		for {
			select {
			case <-progressStop:
				return
			case <-uploadCtx.Done():
				return
			case <-progressSignal:
				select {
				case <-progressStop:
					return
				case <-uploadCtx.Done():
					return
				default:
				}
				forwarded := latestProgress.Load()
				if forwarded <= lastSent {
					continue
				}
				if err := writeWithTimeout(func(wctx context.Context) error {
					return wsjson.Write(wctx, conn, webUploadMessage{
						Type: "upload_progress", RequestID: req.requestID, VerifiedSize: forwarded,
					})
				}); err != nil {
					cancelUpload(fmt.Errorf("%w: %w", errWebUploadDisconnected, err))
					return
				}
				lastSent = forwarded
			}
		}
	}()

	notifyProgress := func(forwarded int64) {
		for {
			cur := latestProgress.Load()
			if forwarded <= cur {
				return
			}
			if latestProgress.CompareAndSwap(cur, forwarded) {
				break
			}
		}
		select {
		case progressSignal <- struct{}{}:
		default:
		}
	}
	progress := newHostedUploadProgress(req.expectedSize, hostedUploadProgressInterval, notifyProgress)

	pipeReader, pipeWriter := io.Pipe()
	stopPipeAbort := context.AfterFunc(uploadCtx, func() {
		err := context.Cause(uploadCtx)
		if err == nil {
			err = context.Canceled
		}
		_ = pipeReader.CloseWithError(err)
	})
	defer stopPipeAbort()

	watchedWriter := &hostedUploadPipeWriter{pw: pipeWriter, watchdog: watchdog}
	watchedReader := &hostedUploadPipeReader{pr: pipeReader, watchdog: watchdog, progress: progress}
	multipartWriter := multipart.NewWriter(watchedWriter)
	writeDone := make(chan struct{})
	var writeErr error

	go func() {
		defer close(writeDone)
		writeErr = writeHostedMultipartBody(multipartWriter, req, reader, progress)
		if writeErr != nil {
			_ = pipeWriter.CloseWithError(writeErr)
			return
		}
		_ = pipeWriter.Close()
		// Bound upstream header and receipt-body waits once the browser has
		// finished sending all bytes and the terminal "end" frame.
		watchdog.beginResponse()
	}()

	query := url.Values{"name": {req.name}}
	if req.parentID > 0 {
		query.Set("parent_id", strconv.FormatInt(req.parentID, 10))
	} else {
		query.Set("parent_path", req.parentPath)
	}
	if req.originalMtime != "" {
		// A host that predates this parameter ignores it and records no date.
		query.Set("modified_at", req.originalMtime)
	}
	headers := http.Header{
		"Content-Type": []string{multipartWriter.FormDataContentType()},
		"Accept":       []string{jsonMediaType},
		BlobHashHeader: []string{req.expectedHash},
		BlobSizeHeader: []string{strconv.FormatInt(req.expectedSize, 10)},
	}

	resp, doErr := svc.Do(uploadCtx, hostedvault.Request{
		Provider:       req.provider,
		VaultID:        req.vaultID,
		ConfigRevision: req.configRevision,
		Method:         http.MethodPost,
		Path:           "/api/v1/uploads",
		RawQuery:       query.Encode(),
		Headers:        headers,
		Body:           watchedReader,
		Upload:         true,
	})

	if resp != nil {
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusCreated {
			_ = pipeReader.Close()
			<-writeDone
			stopProgress()
			watchdog.beginResponse()
			raw, readErr := readBoundedBody(resp.Body, hostedBrowserMaxResponseBytes)
			if writeErr != nil || readErr != nil {
				var writeMsgErr error
				if errors.Is(context.Cause(uploadCtx), context.DeadlineExceeded) {
					writeMsgErr = writeWithTimeout(func(wctx context.Context) error {
						return writeHostedUploadError(wctx, conn, req.requestID, context.DeadlineExceeded)
					})
				} else {
					writeMsgErr = writeWithTimeout(func(wctx context.Context) error {
						return writeWebUploadError(wctx, conn, req.requestID, http.StatusBadGateway,
							"vault_response_invalid", "The hosted vault returned an unreadable upload receipt", "")
					})
				}
				keepOpen := stopReader()
				if writeMsgErr != nil {
					return false
				}
				return finishHostedUploadConn(conn, keepOpen)
			}
			var receipt UploadReceipt
			if err := json.Unmarshal(raw, &receipt); err != nil || !validHostedUploadReceipt(receipt, req) {
				writeMsgErr := writeWithTimeout(func(wctx context.Context) error {
					return writeWebUploadError(wctx, conn, req.requestID, http.StatusBadGateway,
						"vault_response_invalid", "The hosted vault returned an invalid upload receipt", "")
				})
				keepOpen := stopReader()
				if writeMsgErr != nil {
					return false
				}
				return finishHostedUploadConn(conn, keepOpen)
			}
			redactSourceMetadata(receipt.Node.SourceMetadata)
			writeMsgErr := writeWithTimeout(func(wctx context.Context) error {
				return wsjson.Write(wctx, conn, webUploadMessage{
					Type: "receipt", RequestID: req.requestID, Receipt: &receipt,
				})
			})
			keepOpen := stopReader()
			if writeMsgErr != nil {
				return false
			}
			return finishHostedUploadConn(conn, keepOpen)
		}

		// Early non-2xx upstream response: bound the error-body read, then write
		// the structured error frame BEFORE canceling readCtx (which aborts
		// conn.Read and closes the WebSocket) so the browser receives the reason
		// before disconnect.
		watchdog.beginResponse()
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, hostedBrowserMaxErrorBytes))
		stopProgress()
		var writeMsgErr error
		if readErr != nil && errors.Is(context.Cause(uploadCtx), context.DeadlineExceeded) {
			writeMsgErr = writeWithTimeout(func(wctx context.Context) error {
				return writeHostedUploadError(wctx, conn, req.requestID, context.DeadlineExceeded)
			})
		} else {
			status, code, detail := parseHostedUpstreamProblem(resp.StatusCode, body)
			writeMsgErr = writeWithTimeout(func(wctx context.Context) error {
				return writeWebUploadError(wctx, conn, req.requestID, status, code, detail, "")
			})
		}
		cancelUpload(nil)
		_ = pipeReader.CloseWithError(errors.New("hosted upload refused"))
		<-writeDone
		keepOpen := stopReader()
		if writeMsgErr != nil {
			return false
		}
		return finishHostedUploadConn(conn, keepOpen)
	}

	// svc.Do returned an error without an HTTP response.
	stopProgress()
	cause := context.Cause(uploadCtx)
	if errors.Is(cause, errWebUploadDisconnected) {
		cancelRead()
		<-writeDone
		<-readDone
		_ = conn.CloseNow()
		return false
	}
	if errors.Is(cause, context.DeadlineExceeded) {
		doErr = context.DeadlineExceeded
	}
	if uploadCtx.Err() != nil {
		<-writeDone
	} else {
		_ = pipeReader.CloseWithError(doErr)
	}
	select {
	case <-writeDone:
	default:
		// Producer may still be waiting on browser frames; write error first if
		// appropriate, then cancel uploadCtx/readCtx so producer and reader exit.
		if ctx.Err() == nil {
			_ = writeWithTimeout(func(wctx context.Context) error {
				return writeHostedUploadError(wctx, conn, req.requestID, doErr)
			})
		}
		cancelUpload(nil)
		cancelRead()
		<-writeDone
		<-readDone
		_ = conn.Close(websocket.StatusPolicyViolation, "upload stream ended before its terminal marker")
		return false
	}

	if ctx.Err() != nil {
		cancelRead()
		<-readDone
		return false
	}
	var writeMsgErr error
	if writeErr != nil && isHostedProducerError(writeErr) {
		problem := uploadError(writeErr)
		if errors.Is(writeErr, errWebUploadCanceled) {
			problem = NewError(499, "canceled", "browser upload canceled before authority")
		} else if errors.Is(writeErr, errWebUploadProtocol) {
			problem = NewError(http.StatusUnprocessableEntity, "validation", "invalid browser upload frame")
		}
		writeMsgErr = writeWithTimeout(func(wctx context.Context) error {
			return writeWebUploadProblem(wctx, conn, req.requestID, problem)
		})
	} else {
		writeMsgErr = writeWithTimeout(func(wctx context.Context) error {
			return writeHostedUploadError(wctx, conn, req.requestID, doErr)
		})
	}
	keepOpen := stopReader()
	if writeMsgErr != nil {
		return false
	}
	return finishHostedUploadConn(conn, keepOpen)
}

func writeHostedMultipartBody(
	multipartWriter *multipart.Writer,
	req hostedWebUploadRequest,
	reader *hostedWebUploadReader,
	progress *hostedUploadProgress,
) error {
	header := make(textproto.MIMEHeader)
	header.Set("Content-Disposition", multipart.FileContentDisposition("file", req.name))
	header.Set("Content-Type", req.mimeType)
	part, err := multipartWriter.CreatePart(header)
	if err != nil {
		return fmt.Errorf("creating upload multipart part: %w", err)
	}
	payloadWriter := &hostedPayloadWriter{w: part, progress: progress}
	hasher := sha256.New()
	limited := &io.LimitedReader{R: reader, N: req.expectedSize + 1}
	written, err := io.CopyBuffer(io.MultiWriter(payloadWriter, hasher), limited, make([]byte, 256<<10))
	if err != nil {
		return err
	}
	if written != req.expectedSize {
		return fmt.Errorf("%w: got %d bytes, expected %d", ingest.ErrUploadSizeMismatch, written, req.expectedSize)
	}
	if !reader.ended.Load() {
		return io.ErrUnexpectedEOF
	}
	if hex.EncodeToString(hasher.Sum(nil)) != req.expectedHash {
		return ingest.ErrUploadDigestMismatch
	}
	if err := multipartWriter.Close(); err != nil {
		return fmt.Errorf("closing upload multipart envelope: %w", err)
	}
	return nil
}

func validHostedUploadReceipt(receipt UploadReceipt, req hostedWebUploadRequest) bool {
	if receipt.Status != "added" && receipt.Status != "skipped" {
		return false
	}
	if receipt.ComputedHash != req.expectedHash || receipt.ComputedSize != req.expectedSize {
		return false
	}
	// Do not require exact name equality here: collision-suffixed added files
	// (e.g. "report (2).pdf") and renamed idempotent skipped matches are valid;
	// the browser validates the receipt name grammar against the request.
	if receipt.Node.ID < 1 || receipt.Node.Kind != hostedNodeKindFile || receipt.Node.Name == "" {
		return false
	}
	if receipt.Node.BlobHash != req.expectedHash || receipt.Node.Size != req.expectedSize {
		return false
	}
	if req.parentID > 0 {
		return receipt.Node.ParentID != nil && *receipt.Node.ParentID == req.parentID
	}
	return receipt.Node.ParentID != nil && *receipt.Node.ParentID > 0
}

func isHostedProducerError(err error) bool {
	return errors.Is(err, errWebUploadCanceled) ||
		errors.Is(err, errWebUploadProtocol) ||
		errors.Is(err, ingest.ErrUploadSizeMismatch) ||
		errors.Is(err, ingest.ErrUploadDigestMismatch) ||
		errors.Is(err, io.ErrUnexpectedEOF)
}

func finishHostedUploadConn(conn *websocket.Conn, ended bool) bool {
	if !ended {
		_ = conn.Close(websocket.StatusPolicyViolation, "upload stream ended before its terminal marker")
		return false
	}
	return true
}

func writeHostedUploadError(ctx context.Context, conn *websocket.Conn, requestID string, err error) error {
	if refused, ok := errors.AsType[*hostedvault.RefusalError](err); ok {
		return writeWebUploadError(ctx, conn, requestID, refused.Status, refused.Code, refused.Detail, refused.ApprovalURL)
	}
	switch {
	case errors.Is(err, context.Canceled):
		return writeWebUploadError(ctx, conn, requestID, 499, "canceled", "browser upload canceled", "")
	case errors.Is(err, context.DeadlineExceeded):
		return writeWebUploadError(ctx, conn, requestID, http.StatusGatewayTimeout, "timeout", "The hosted vault upload timed out", "")
	default:
		return writeWebUploadError(ctx, conn, requestID, http.StatusServiceUnavailable, "provider_unavailable", "The hosted vault is unavailable; try again", "")
	}
}
