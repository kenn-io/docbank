package api

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"image"
	// Register the raster decoders allowed by browser previews.
	_ "image/jpeg"
	_ "image/png"
	"io"
	"mime"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.kenn.io/docbank/internal/ingest"
	"go.kenn.io/docbank/internal/mailbox"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/kit/safefileio"
	_ "golang.org/x/image/webp" // Register WebP decoding for browser previews.
)

const (
	webDownloadPreparePath  = "/api/daemon/web-download"
	webDownloadFilePath     = "/api/daemon/web-download/file"
	webDownloadTicketTTL    = 2 * time.Minute
	webDownloadErrorPhase   = "error"
	webPreviewTextMaxBytes  = 16 << 20
	webPreviewImageMaxBytes = 32 << 20
	webPreviewPDFMaxBytes   = 64 << 20
	webPreviewMaxDimension  = 16_384
	webPreviewMaxPixels     = 40_000_000
)

type webDownloadRegistry struct {
	mu       sync.Mutex
	dir      string
	initOnce sync.Once
	initErr  error
	tickets  map[[sha256.Size]byte]webDownloadTicket
}

type webDownloadTicket struct {
	original           *originalDownloadSelection
	recipientPackageID string
	previewID          string
	previewReview      string
	reportID           string
	reportFormat       string
	path               string
	name               string
	mediaType          string
	versionID          string
	blobHash           string
	size               int64
	owner              string
	expiresAt          time.Time
	timer              *time.Timer
	archiveFile        *os.File
	releaseArchive     func()
	planFingerprint    string
}

func (t webDownloadTicket) release() {
	if t.reportID != "" || t.previewID != "" || t.recipientPackageID != "" {
		return
	}
	if t.releaseArchive != nil {
		t.releaseArchive()
		return
	}
	_ = os.Remove(t.path)
}

type webDownloadRequest struct {
	ZIPEntry           string `json:"zip_entry,omitzero"`
	Provider           string `json:"provider,omitzero"`
	VaultID            string `json:"vault_id,omitzero"`
	ConfigRevision     string `json:"config_revision,omitzero"`
	EmailPDFProfile    string `json:"email_pdf_profile,omitzero"`
	EmailPDFAttachment string `json:"email_pdf_attachment,omitzero"`
	NodeID             int64  `json:"node_id"`
	Revision           int64  `json:"revision"`
	VersionID          string `json:"version_id"`
	BlobHash           string `json:"blob_hash"`
	Size               int64  `json:"size"`
	Purpose            string `json:"purpose,omitzero"`
}

type webDownloadEvent struct {
	Phase     string `json:"phase"`
	Received  int64  `json:"received"`
	Total     int64  `json:"total"`
	URL       string `json:"url,omitzero"`
	Name      string `json:"name,omitzero"`
	VersionID string `json:"version_id,omitzero"`
	BlobHash  string `json:"blob_hash,omitzero"`
	Code      string `json:"code,omitzero"`
	Detail    string `json:"detail,omitzero"`
}

func newWebDownloadRegistry(vaultRoot string) *webDownloadRegistry {
	return &webDownloadRegistry{
		dir:     filepath.Join(vaultRoot, "web-downloads"),
		tickets: make(map[[sha256.Size]byte]webDownloadTicket),
	}
}

func (r *webDownloadRegistry) createStagingFile() (*os.File, string, error) {
	r.initOnce.Do(func() {
		if err := os.RemoveAll(r.dir); err != nil {
			r.initErr = fmt.Errorf("removing abandoned web downloads: %w", err)
			return
		}
		if err := safefileio.EnsurePrivateDir(r.dir); err != nil {
			r.initErr = fmt.Errorf("securing web download staging: %w", err)
		}
	})
	if r.initErr != nil {
		return nil, "", r.initErr
	}
	file, err := os.CreateTemp(r.dir, ".download-*")
	if err != nil {
		return nil, "", fmt.Errorf("creating web download staging file: %w", err)
	}
	return file, file.Name(), nil
}

func (r *webDownloadRegistry) issue(ticket webDownloadTicket) (string, error) {
	for range 10 {
		var raw [32]byte
		if _, err := rand.Read(raw[:]); err != nil {
			return "", fmt.Errorf("generating web download ticket: %w", err)
		}
		token := base64.RawURLEncoding.EncodeToString(raw[:])
		key := sha256.Sum256([]byte(token))

		r.mu.Lock()
		if _, exists := r.tickets[key]; exists {
			r.mu.Unlock()
			continue
		}
		ticket.expiresAt = time.Now().Add(webDownloadTicketTTL)
		ticket.timer = time.AfterFunc(webDownloadTicketTTL, func() {
			r.expire(key)
		})
		r.tickets[key] = ticket
		r.mu.Unlock()
		return token, nil
	}
	return "", errors.New("generating web download ticket: repeated collisions")
}

func (r *webDownloadRegistry) consume(token string) (webDownloadTicket, bool) {
	key := sha256.Sum256([]byte(token))
	r.mu.Lock()
	ticket, ok := r.tickets[key]
	if ok {
		delete(r.tickets, key)
	}
	r.mu.Unlock()
	if !ok {
		return webDownloadTicket{}, false
	}
	ticket.timer.Stop()
	if time.Now().After(ticket.expiresAt) {
		ticket.release()
		return webDownloadTicket{}, false
	}
	return ticket, true
}

func (r *webDownloadRegistry) cancel(owner, token string) bool {
	key := sha256.Sum256([]byte(token))
	r.mu.Lock()
	ticket, ok := r.tickets[key]
	if !ok {
		r.mu.Unlock()
		// A GET consumes the ticket before sending its body. Browser cleanup
		// can race that response, and an absent ticket needs no further cleanup.
		return true
	}
	if ticket.owner != owner {
		r.mu.Unlock()
		return false
	}
	delete(r.tickets, key)
	r.mu.Unlock()
	ticket.timer.Stop()
	ticket.release()
	return true
}

func (r *webDownloadRegistry) revokeOwner(owner string) {
	r.mu.Lock()
	owned := make([]webDownloadTicket, 0)
	for key, ticket := range r.tickets {
		if ticket.owner == owner {
			delete(r.tickets, key)
			owned = append(owned, ticket)
		}
	}
	r.mu.Unlock()
	for _, ticket := range owned {
		ticket.timer.Stop()
		ticket.release()
	}
}

func (r *webDownloadRegistry) expire(key [sha256.Size]byte) {
	r.mu.Lock()
	ticket, ok := r.tickets[key]
	if ok {
		delete(r.tickets, key)
	}
	r.mu.Unlock()
	if ok {
		ticket.release()
	}
}

func registerWebDownload(
	mux *http.ServeMux,
	enabled bool,
	d Deps,
	downloads *webDownloadRegistry,
	hostedStaging *hostedDownloadStaging,
	sessions *webSessionRegistry,
	reports *store.ReportCache,
	zipEntries *zipDirectories,
) {
	mux.HandleFunc("POST "+webDownloadPreparePath, func(w http.ResponseWriter, r *http.Request) {
		if !enabled || d.WebURL == "" {
			writeError(w, NewError(http.StatusServiceUnavailable, "web_unavailable",
				"this daemon is not serving the compiled web application"))
			return
		}
		request, decodeErr := decodeWebDownloadRequest(w, r)
		if decodeErr != nil {
			writeError(w, decodeErr)
			return
		}
		if request.Provider != "" || request.VaultID != "" || request.ConfigRevision != "" {
			handleHostedWebDownload(w, r, d, downloads, hostedStaging, sessions, request)
			return
		}
		view, err := d.Store.ContentVersionViewByID(
			r.Context(), request.NodeID, request.VersionID,
		)
		if err != nil {
			writeError(w, webDownloadProblem(err))
			return
		}
		node := view.Node
		version := view.Version
		if node.IsDir() {
			writeError(w, NewError(http.StatusUnprocessableEntity, "not_file",
				fmt.Sprintf("node %d is a directory", node.ID)))
			return
		}
		if node.TrashedAt != nil {
			writeError(w, NewError(http.StatusNotFound, "not_found",
				fmt.Sprintf("node %d is not live", node.ID)))
			return
		}
		contentHash, contentSize, contentType, contentName := version.BlobHash, version.Size, version.MimeType, node.Name
		if request.EmailPDFProfile != "" {
			receipt, err := d.Store.EmailPDFReceipt(r.Context(), version.ID, request.EmailPDFProfile)
			if err != nil {
				writeEmailStoreError(w, err)
				return
			}
			if receipt.AttachmentID != request.EmailPDFAttachment || receipt.Source.VersionID != version.ID || receipt.Source.NodeID != node.ID || receipt.Source.SHA256 != version.BlobHash || receipt.Source.Size != version.Size {
				writeError(w, NewError(http.StatusConflict, "download_selection_stale", "the retained PDF receipt disagrees with the selected email version"))
				return
			}
			if _, err = verifiedEmailPDFBytes(r.Context(), d, receipt); err != nil {
				writeEmailStoreError(w, err)
				return
			}
			contentHash, contentSize, contentType, contentName = receipt.Output.PDFSHA256, receipt.Output.PDFSize, "application/pdf", "message.pdf"
		}
		if node.Revision != request.Revision ||
			contentHash != request.BlobHash ||
			contentSize != request.Size {
			writeError(w, NewError(http.StatusConflict, "download_selection_stale",
				"the selected document or version changed; refresh it before downloading"))
			return
		}
		var entry mailbox.ArchiveEntry
		if request.ZIPEntry != "" {
			var problem *Error
			entry, problem = zipEntries.find(r.Context(), version, request.ZIPEntry)
			if problem != nil {
				writeError(w, problem)
				return
			}
			if entry.Size > webPreviewPDFMaxBytes {
				writeError(w, NewError(http.StatusRequestEntityTooLarge, "preview_too_large", "ZIP entry previews are limited to 64 MiB"))
				return
			}
		} else if problem := validateWebPreview(request.Purpose, contentType, contentSize); problem != nil {
			writeError(w, problem)
			return
		}
		owner, ok := workspaceSnapshotOwner(r.Context())
		if !ok {
			writeError(w, NewError(http.StatusUnauthorized, "unauthorized",
				"the download request has no authenticated owner"))
			return
		}

		stream, streamSize, err := d.Blobs.OpenStreamContext(r.Context(), contentHash)
		if err != nil {
			writeError(w, NewError(http.StatusInternalServerError, "internal",
				"opening document content failed; run docbank verify"))
			return
		}
		if streamSize != contentSize {
			_ = stream.Close()
			writeError(w, NewError(http.StatusInternalServerError, "internal",
				"document size authority is inconsistent; run docbank verify"))
			return
		}

		if request.ZIPEntry != "" {
			contentSize, contentName = entry.Size, path.Base(entry.Path)
		}
		file, stagedPath, err := downloads.createStagingFile()
		if err != nil {
			_ = stream.Close()
			writeError(w, NewError(http.StatusInternalServerError, "internal",
				"creating private download staging failed"))
			return
		}
		keepStaged := false
		defer func() {
			if !keepStaged {
				_ = os.Remove(stagedPath)
			}
		}()

		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "application/x-ndjson")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.WriteHeader(http.StatusOK)
		encoder := jsontext.NewEncoder(w)
		flusher, _ := w.(http.Flusher)
		report := func(event webDownloadEvent) error {
			if err := json.MarshalEncode(encoder, event); err != nil {
				return err
			}
			if flusher != nil {
				flusher.Flush()
			}
			return nil
		}
		if err := report(webDownloadEvent{Phase: "progress", Total: contentSize}); err != nil {
			_ = file.Close()
			_ = stream.Close()
			return
		}

		progress := &webDownloadProgressWriter{
			ctx: r.Context(), dst: file, total: contentSize, report: report,
		}
		var copyErr error
		if request.ZIPEntry != "" {
			var digest []byte
			digest, copyErr = streamZIPEntry(r.Context(), progress, stream, entry)
			if copyErr == nil {
				contentHash = hex.EncodeToString(digest)
				head := make([]byte, min(contentSize, 64<<10))
				_, copyErr = file.ReadAt(head, 0)
				contentType = ingest.DetectMIME(contentName, head)
			}
		} else {
			_, copyErr = io.CopyBuffer(progress, stream, make([]byte, 256<<10))
		}
		closeStreamErr := stream.Close()
		closeFileErr := file.Close()
		if err := errors.Join(copyErr, closeStreamErr, closeFileErr); err != nil ||
			!stream.Verified() || progress.written != contentSize {
			if errors.Is(copyErr, errZIPEntryDamaged) && closeStreamErr == nil && closeFileErr == nil {
				_ = report(webDownloadEvent{Phase: webDownloadErrorPhase, Total: contentSize,
					Code: "zip_entry_damaged", Detail: "The ZIP entry is damaged and could not be verified"})
				return
			}
			_ = report(webDownloadEvent{
				Phase: webDownloadErrorPhase, Total: contentSize,
				Detail: "Docbank could not verify the complete document; run docbank verify",
			})
			return
		}
		if request.ZIPEntry != "" {
			if problem := validateWebPreview(request.Purpose, contentType, contentSize); problem != nil {
				_ = report(webDownloadEvent{Phase: webDownloadErrorPhase, Total: contentSize, Code: problem.Code, Detail: problem.Detail})
				return
			}
		}
		if request.Purpose == "preview" {
			if err := validateStagedWebPreview(stagedPath, contentType); err != nil {
				_ = report(webDownloadEvent{
					Phase: webDownloadErrorPhase, Total: contentSize,
					Detail: err.Error(),
				})
				return
			}
		}

		ticket := webDownloadTicket{
			path: stagedPath, name: contentName, mediaType: contentType,
			versionID: version.ID, blobHash: contentHash, size: contentSize, owner: owner,
		}
		var token string
		if browserSessionRequest(r.Context()) {
			active, issueErr := sessions.withActiveOwner(owner, func() error {
				var err error
				token, err = downloads.issue(ticket)
				return err
			})
			if !active && issueErr == nil {
				issueErr = errors.New("browser session was revoked before publication")
			}
			err = issueErr
		} else {
			token, err = downloads.issue(ticket)
		}
		if err != nil {
			_ = report(webDownloadEvent{
				Phase: webDownloadErrorPhase, Total: contentSize,
				Detail: "Docbank could not publish the verified browser download",
			})
			return
		}
		keepStaged = true
		if err := report(webDownloadEvent{
			Phase: "ready", Received: contentSize, Total: contentSize,
			URL:  webDownloadFilePath + "?ticket=" + token,
			Name: contentName, VersionID: version.ID, BlobHash: contentHash,
		}); err != nil {
			downloads.cancel(owner, token)
		}
	})

	mux.HandleFunc("DELETE "+webDownloadPreparePath, func(w http.ResponseWriter, r *http.Request) {
		if !enabled || d.WebURL == "" {
			writeError(w, NewError(http.StatusServiceUnavailable, "web_unavailable",
				"this daemon is not serving the compiled web application"))
			return
		}
		owner, ok := workspaceSnapshotOwner(r.Context())
		if !ok || !downloads.cancel(owner, r.URL.Query().Get("ticket")) {
			writeError(w, NewError(http.StatusNotFound, "download_not_found",
				"the browser download is missing, expired, already used, or belongs to another session"))
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})

	mux.HandleFunc("HEAD "+webDownloadFilePath, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Allow", http.MethodGet)
		w.WriteHeader(http.StatusMethodNotAllowed)
	})

	mux.HandleFunc("GET "+webDownloadFilePath, func(w http.ResponseWriter, r *http.Request) {
		ticket, ok := downloads.consume(r.URL.Query().Get("ticket"))
		if !ok {
			writeError(w, NewError(http.StatusNotFound, "download_not_found",
				"the browser download is missing, expired, or already used"))
			return
		}
		defer func() {
			ticket.release()
			if ticket.planFingerprint == "" || ticket.owner == "master" {
				return
			}
			// Session revocation cannot see a ticket consumed by this download.
			if active, _ := sessions.withActiveOwner(ticket.owner, func() error { return nil }); !active {
				// Cleanup must outlive a disconnected request.
				if _, err := d.Exports.ReleaseBrowserExports(context.Background(), ticket.owner, 0); err != nil {
					d.Logger.Error("release revoked browser exports after download", "error", err)
				}
			}
		}()
		if ticket.original != nil {
			deliverOriginalDownload(w, r, d, ticket)
			return
		}
		if ticket.recipientPackageID != "" {
			deliverRecipientPackage(w, r, d.Processing, ticket)
			return
		}
		if ticket.previewID != "" {
			deliverRedactionPreview(w, r, d.Processing, ticket.owner, ticket.previewID, "bundle", 0, ticket.previewReview, ticket.blobHash)
			return
		}
		if ticket.reportID != "" {
			if reports == nil {
				writeError(w, NewError(http.StatusGone, "report_unavailable", "This report handle is no longer available."))
				return
			}
			reader, size, digest, err := reports.Acquire(r.Context(), ticket.owner, ticket.reportID, ticket.reportFormat)
			if err != nil {
				writeError(w, termReportError(err))
				return
			}
			defer func() { _ = reader.Close() }()
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": ticket.name}))
			w.Header().Set("Content-Type", ticket.mediaType)
			w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
			w.Header().Set("X-Docbank-Report-Sha256", digest)
			w.Header().Set("Cross-Origin-Resource-Policy", "same-origin")
			w.Header().Set("Referrer-Policy", "no-referrer")
			w.Header().Set("X-Content-Type-Options", "nosniff")
			w.WriteHeader(http.StatusOK)
			_, _ = io.Copy(w, reader)
			return
		}

		file := ticket.archiveFile
		var err error
		if file == nil {
			file, err = os.Open(ticket.path)
		}
		if err != nil {
			writeError(w, NewError(http.StatusGone, "download_unavailable",
				"the verified browser download is no longer available"))
			return
		}
		defer func() { _ = file.Close() }()
		info, err := file.Stat()
		if err != nil || !info.Mode().IsRegular() || info.Size() != ticket.size {
			writeError(w, NewError(http.StatusGone, "download_unavailable",
				"the verified browser download is no longer available"))
			return
		}

		mediaType := ticket.mediaType
		if mediaType == "" {
			mediaType = "application/octet-stream"
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Disposition",
			mime.FormatMediaType("attachment", map[string]string{"filename": ticket.name}))
		w.Header().Set("Content-Type", mediaType)
		w.Header().Set("Content-Length", strconv.FormatInt(ticket.size, 10))
		w.Header().Set("Content-Digest", contentDigest(mustDecodeHash(ticket.blobHash)))
		if ticket.planFingerprint != "" {
			w.Header().Set("Docbank-Plan-Fingerprint", ticket.planFingerprint)
			w.Header().Set("Docbank-Archive-Sha256", ticket.blobHash)
		} else {
			w.Header().Set(ContentVersionHeader, ticket.versionID)
		}
		w.Header().Set(BlobHashHeader, ticket.blobHash)
		w.Header().Set(BlobSizeHeader, strconv.FormatInt(ticket.size, 10))
		w.Header().Set("Cross-Origin-Resource-Policy", "same-origin")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.WriteHeader(http.StatusOK)
		_, _ = io.Copy(w, bufio.NewReaderSize(file, 256<<10))
	})
}

func decodeWebDownloadRequest(w http.ResponseWriter, r *http.Request) (webDownloadRequest, *Error) {
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	var request webDownloadRequest
	if err := json.UnmarshalRead(r.Body, &request, json.RejectUnknownMembers(true)); err != nil {
		return webDownloadRequest{}, NewError(http.StatusBadRequest, "validation",
			"download request must be one JSON object with known fields")
	}
	if request.NodeID < 1 || request.Revision < 1 || request.Size < 0 ||
		request.VersionID == "" || len(request.BlobHash) != 64 {
		return webDownloadRequest{}, NewError(http.StatusUnprocessableEntity, "validation",
			"download request has invalid document authority")
	}
	if request.ZIPEntry != "" && (request.Purpose != "preview" || request.EmailPDFProfile != "" ||
		request.Provider != "" || request.VaultID != "" || request.ConfigRevision != "") {
		return webDownloadRequest{}, NewError(http.StatusUnprocessableEntity, "validation", "ZIP entries require a local archive preview")
	}
	if (request.EmailPDFProfile == "") != (request.EmailPDFAttachment == "") {
		return webDownloadRequest{}, NewError(http.StatusUnprocessableEntity, "validation", "PDF downloads require both profile and retained attachment")
	}
	if _, err := hex.DecodeString(request.BlobHash); err != nil {
		return webDownloadRequest{}, NewError(http.StatusUnprocessableEntity, "validation",
			"download request has invalid document authority")
	}
	if request.Purpose != "" && request.Purpose != "preview" {
		return webDownloadRequest{}, NewError(http.StatusUnprocessableEntity, "validation",
			"download request has an invalid purpose")
	}
	return request, nil
}

func validateWebPreview(purpose, rawMediaType string, size int64) *Error {
	if purpose == "" {
		return nil
	}
	mediaType, params, err := mime.ParseMediaType(rawMediaType)
	if err != nil {
		return NewError(http.StatusUnprocessableEntity, "preview_unsupported",
			"the selected version has an invalid media type and cannot be previewed")
	}
	charset := strings.ToLower(params["charset"])
	for name := range params {
		if name != "charset" {
			return NewError(http.StatusUnprocessableEntity, "preview_unsupported",
				"the selected version has unsupported media parameters")
		}
	}
	text := (strings.HasPrefix(mediaType, "text/") && mediaType != "text/html") ||
		mediaType == "application/json" || mediaType == "application/jsonl" ||
		mediaType == "application/x-ndjson" || mediaType == "application/xml" ||
		mediaType == "application/yaml" || mediaType == "application/x-tex"
	if text {
		switch charset {
		case "", "utf-8", "us-ascii", "utf-16le", "utf-16be", "iso-8859-1", "windows-1252":
		default:
			return NewError(http.StatusUnprocessableEntity, "preview_unsupported",
				"the selected text version uses an unsupported character set")
		}
		if size > webPreviewTextMaxBytes {
			return NewError(http.StatusRequestEntityTooLarge, "preview_too_large",
				"text previews are limited to 16 MiB")
		}
		return nil
	}
	if charset == "" && mediaType == "application/pdf" {
		if size > webPreviewPDFMaxBytes {
			return NewError(http.StatusRequestEntityTooLarge, "preview_too_large",
				"PDF previews are limited to 64 MiB")
		}
		return nil
	}
	if charset == "" && (mediaType == "image/png" || mediaType == "image/jpeg" || mediaType == "image/webp") {
		if size > webPreviewImageMaxBytes {
			return NewError(http.StatusRequestEntityTooLarge, "preview_too_large",
				"image previews are limited to 32 MiB")
		}
		return nil
	}
	return NewError(http.StatusUnprocessableEntity, "preview_unsupported",
		"the selected version is not an eligible text or raster image preview")
}

func validateStagedWebPreview(path, rawMediaType string) error {
	mediaType, _, err := mime.ParseMediaType(rawMediaType)
	if err != nil {
		return fmt.Errorf("parse verified preview media type: %w", err)
	}
	if mediaType != "image/png" && mediaType != "image/jpeg" && mediaType != "image/webp" {
		return nil
	}
	file, err := os.Open(path)
	if err != nil {
		return errors.New("docbank could not inspect the verified image preview")
	}
	config, _, decodeErr := image.DecodeConfig(file)
	closeErr := file.Close()
	if decodeErr != nil || closeErr != nil || config.Width < 1 || config.Height < 1 {
		return errors.New("the verified image does not have a valid PNG, JPEG, or WebP frame")
	}
	if config.Width > webPreviewMaxDimension || config.Height > webPreviewMaxDimension ||
		int64(config.Width)*int64(config.Height) > webPreviewMaxPixels {
		return errors.New("the verified image dimensions exceed the safe preview limit")
	}
	return nil
}

type webDownloadProgressWriter struct {
	ctx        context.Context
	dst        io.Writer
	total      int64
	written    int64
	lastReport time.Time
	report     func(webDownloadEvent) error
}

func (w *webDownloadProgressWriter) Write(p []byte) (int, error) {
	if err := w.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := w.dst.Write(p)
	w.written += int64(n)
	if err != nil {
		return n, err
	}
	now := time.Now()
	if w.written == w.total || w.lastReport.IsZero() ||
		now.Sub(w.lastReport) >= 100*time.Millisecond {
		w.lastReport = now
		if err := w.report(webDownloadEvent{
			Phase: "progress", Received: w.written, Total: w.total,
		}); err != nil {
			return n, err
		}
	}
	return n, nil
}

func mustDecodeHash(hash string) []byte {
	decoded, err := hex.DecodeString(hash)
	if err != nil {
		panic("validated blob hash became invalid")
	}
	return decoded
}

func webDownloadProblem(err error) *Error {
	if problem, ok := errors.AsType[*Error](FromStoreError(err)); ok {
		return problem
	}
	return NewError(http.StatusInternalServerError, "internal", err.Error())
}
