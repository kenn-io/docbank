package api

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/gofrs/flock"

	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/hostedvault"
	"go.kenn.io/kit/safefileio"
)

const (
	hostedDownloadDirPrefix      = "docbank-hosted-dl-"
	hostedDownloadMaxConcurrent  = 4
	hostedDownloadMaxStagedBytes = 2 << 30
	hostedNodeKindFile           = "file"
	hostedDownloadProgressPhase  = "progress"
	hostedDownloadReadyPhase     = "ready"
)

// hostedDownloadStaging keeps staged hosted-vault bytes outside the local vault
// root in an owner-private per-daemon temp directory, bounded by concurrent
// preparations and total staged bytes.
type hostedDownloadStaging struct {
	baseDir  string
	maxBytes int64
	slots    chan struct{}

	mu        sync.Mutex
	dir       string
	lock      *flock.Flock
	usedBytes int64
	closed    bool
}

func newHostedDownloadStaging(baseDir string, maxConcurrent int, maxBytes int64) *hostedDownloadStaging {
	if baseDir == "" {
		baseDir = os.TempDir()
	}
	if maxConcurrent < 1 {
		maxConcurrent = hostedDownloadMaxConcurrent
	}
	if maxBytes < 1 {
		maxBytes = hostedDownloadMaxStagedBytes
	}
	return &hostedDownloadStaging{
		baseDir:  baseDir,
		maxBytes: maxBytes,
		slots:    make(chan struct{}, maxConcurrent),
	}
}

func (s *hostedDownloadStaging) ensureDirLocked() (string, error) {
	if s.closed {
		return "", errors.New("hosted download staging is closed")
	}
	if s.dir != "" {
		return s.dir, nil
	}
	s.sweepAbandonedDirs()
	if err := os.MkdirAll(s.baseDir, 0o700); err != nil {
		return "", fmt.Errorf("creating hosted staging parent: %w", err)
	}
	dir, err := os.MkdirTemp(s.baseDir, fmt.Sprintf("%s%d-", hostedDownloadDirPrefix, os.Getpid()))
	if err != nil {
		return "", fmt.Errorf("creating hosted staging directory: %w", err)
	}
	if err := safefileio.EnsurePrivateDir(dir); err != nil {
		_ = os.RemoveAll(dir)
		return "", fmt.Errorf("securing hosted staging directory: %w", err)
	}
	lock := flock.New(filepath.Join(dir, ".lock"))
	locked, err := lock.TryLock()
	if err != nil || !locked {
		_ = os.RemoveAll(dir)
		if err != nil {
			return "", fmt.Errorf("locking hosted staging directory: %w", err)
		}
		return "", errors.New("locking hosted staging directory: lock already held")
	}
	s.dir = dir
	s.lock = lock
	return s.dir, nil
}

// sweepAbandonedDirs removes leftover staging directories owned by the current
// user whose daemon lock is no longer held, without following symlinks or
// disturbing another live daemon's staging directory.
func (s *hostedDownloadStaging) sweepAbandonedDirs() {
	root, err := os.OpenRoot(s.baseDir)
	if err != nil {
		return
	}
	defer func() { _ = root.Close() }()

	entries, err := os.ReadDir(s.baseDir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		name := entry.Name()
		if !entry.IsDir() || !strings.HasPrefix(name, hostedDownloadDirPrefix) {
			continue
		}
		dirInfo, err := root.Lstat(name)
		if err != nil || !dirInfo.IsDir() || dirInfo.Mode()&os.ModeSymlink != 0 || !hostedStagingOwnedByCurrentUser(dirInfo) {
			continue
		}
		lockRel := filepath.Join(name, ".lock")
		lockInfo, err := root.Lstat(lockRel)
		if err != nil || !lockInfo.Mode().IsRegular() || !hostedStagingOwnedByCurrentUser(lockInfo) {
			continue
		}
		lock := flock.New(filepath.Join(s.baseDir, lockRel))
		locked, err := lock.TryLock()
		if err != nil || !locked {
			continue
		}
		_ = lock.Unlock()
		_ = root.RemoveAll(name)
	}
}

func (s *hostedDownloadStaging) acquireSlot() bool {
	select {
	case s.slots <- struct{}{}:
		return true
	default:
		return false
	}
}

func (s *hostedDownloadStaging) releaseSlot() {
	<-s.slots
}

func (s *hostedDownloadStaging) reserveBytes(size int64) bool {
	if size < 0 {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || size > s.maxBytes || s.usedBytes > s.maxBytes-size {
		return false
	}
	s.usedBytes += size
	return true
}

func (s *hostedDownloadStaging) releaseBytes(size int64) {
	s.mu.Lock()
	s.usedBytes -= size
	if s.usedBytes < 0 {
		s.usedBytes = 0
	}
	s.mu.Unlock()
}

func (s *hostedDownloadStaging) createFile() (*os.File, string, error) {
	s.mu.Lock()
	dir, err := s.ensureDirLocked()
	s.mu.Unlock()
	if err != nil {
		return nil, "", err
	}
	file, err := os.CreateTemp(dir, ".download-*")
	if err != nil {
		return nil, "", fmt.Errorf("creating hosted staging file: %w", err)
	}
	return file, file.Name(), nil
}

func (s *hostedDownloadStaging) close() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.closed = true
	dir := s.dir
	lock := s.lock
	s.dir = ""
	s.lock = nil
	s.mu.Unlock()
	if lock != nil {
		_ = lock.Unlock()
	}
	if dir != "" {
		_ = os.RemoveAll(dir)
	}
}

func handleHostedWebDownload(
	w http.ResponseWriter,
	r *http.Request,
	d Deps,
	downloads *webDownloadRegistry,
	staging *hostedDownloadStaging,
	sessions *webSessionRegistry,
	request webDownloadRequest,
) {
	if browserSessionRequest(r.Context()) && !hostedBrowserAllowed(r, d, browserLoginSession(r.Context()), true) {
		writeHostedBrowserDisabled(w)
		return
	}
	if request.EmailPDFProfile != "" || request.EmailPDFAttachment != "" {
		writeHostedProblem(w, http.StatusUnprocessableEntity, "validation", "email PDF downloads are not supported on hosted vaults")
		return
	}
	if !config.ValidHostedProviderName(request.Provider) {
		writeHostedProblem(w, http.StatusUnprocessableEntity, "validation", "hosted download requires a valid provider name")
		return
	}
	vaultID, validVault := parseCanonicalUUID(request.VaultID)
	if !validVault {
		writeHostedProblem(w, http.StatusUnprocessableEntity, "validation", "hosted download requires a canonical vault UUID")
		return
	}
	if _, validVersion := parseCanonicalUUID(request.VersionID); !validVersion {
		writeHostedProblem(w, http.StatusUnprocessableEntity, "validation", "hosted download requires a canonical version UUID")
		return
	}
	if !isCanonicalConfigRevision(request.ConfigRevision, true) {
		writeHostedProblem(w, http.StatusUnprocessableEntity, "validation", "hosted download requires a canonical provider configuration revision")
		return
	}
	svc, ok := hostedService(d)
	if !ok {
		writeHostedProblem(w, http.StatusNotFound, "provider_unknown", "No provider is named "+request.Provider)
		return
	}
	owner, ok := workspaceSnapshotOwner(r.Context())
	if !ok {
		writeHostedProblem(w, http.StatusUnauthorized, "unauthorized", "the download request has no authenticated owner")
		return
	}

	// Fetch and verify node and version authority BEFORE opening content or
	// committing the NDJSON response, so refusals (including approval_required)
	// return structured application/problem+json.
	node, ok := fetchHostedJSON[Node](w, r, svc, hostedvault.Request{
		Provider:       request.Provider,
		VaultID:        vaultID,
		ConfigRevision: request.ConfigRevision,
		Method:         http.MethodGet,
		Path:           fmt.Sprintf("/api/v1/nodes/%d", request.NodeID),
		Headers:        http.Header{"Accept": []string{jsonMediaType}},
	})
	if !ok {
		return
	}
	if node.Kind != hostedNodeKindFile {
		writeHostedProblem(w, http.StatusUnprocessableEntity, "not_file", fmt.Sprintf("node %d is a directory", node.ID))
		return
	}
	if node.TrashedAt != "" {
		writeHostedProblem(w, http.StatusNotFound, "not_found", fmt.Sprintf("node %d is not live", node.ID))
		return
	}
	if node.Revision != request.Revision {
		writeHostedProblem(w, http.StatusConflict, "download_selection_stale", "the selected document changed; refresh it before downloading")
		return
	}

	version, ok := fetchHostedJSON[ContentVersion](w, r, svc, hostedvault.Request{
		Provider:       request.Provider,
		VaultID:        vaultID,
		ConfigRevision: request.ConfigRevision,
		Method:         http.MethodGet,
		Path:           "/api/v1/versions/" + request.VersionID,
		Headers:        http.Header{"Accept": []string{jsonMediaType}},
	})
	if !ok {
		return
	}
	if version.ID != request.VersionID || version.NodeID != node.ID ||
		version.BlobHash != request.BlobHash || version.Size != request.Size {
		writeHostedProblem(w, http.StatusConflict, "download_selection_stale", "the selected document version changed; refresh it before downloading")
		return
	}
	if problem := validateWebPreview(request.Purpose, version.MimeType, version.Size); problem != nil {
		writeError(w, problem)
		return
	}
	if version.Size > staging.maxBytes {
		writeHostedProblem(w, http.StatusRequestEntityTooLarge, "hosted_download_too_large",
			fmt.Sprintf("This file (%d bytes) exceeds the hosted download staging limit of %d bytes", version.Size, staging.maxBytes))
		return
	}

	if !staging.acquireSlot() {
		writeHostedProblem(w, http.StatusServiceUnavailable, "hosted_download_busy", "Too many hosted downloads are in progress; wait a moment and try again")
		return
	}
	defer staging.releaseSlot()

	if !staging.reserveBytes(version.Size) {
		writeHostedProblem(w, http.StatusServiceUnavailable, "hosted_staging_full", "Hosted download staging space is full; wait for active downloads to finish and try again")
		return
	}
	var releaseOnce sync.Once
	stagedPath := ""
	releaseStaging := func() {
		releaseOnce.Do(func() {
			if stagedPath != "" {
				_ = os.Remove(stagedPath)
			}
			staging.releaseBytes(version.Size)
		})
	}
	keepStaged := false
	defer func() {
		if !keepStaged {
			releaseStaging()
		}
	}()

	contentResp, err := svc.Do(r.Context(), hostedvault.Request{
		Provider:       request.Provider,
		VaultID:        vaultID,
		ConfigRevision: request.ConfigRevision,
		Method:         http.MethodGet,
		Path:           "/api/v1/versions/" + version.ID + "/content",
	})
	if err != nil {
		writeHostedError(w, err)
		return
	}
	defer func() { _ = contentResp.Body.Close() }()

	if contentResp.StatusCode != http.StatusOK {
		if contentResp.StatusCode >= http.StatusBadRequest {
			writeHostedUpstreamProblem(w, contentResp)
			return
		}
		writeHostedProblem(w, http.StatusBadGateway, "vault_response_invalid", "The hosted vault returned an unexpected content status")
		return
	}
	if contentResp.Header.Get(ContentVersionHeader) != version.ID ||
		contentResp.Header.Get(BlobHashHeader) != version.BlobHash ||
		contentResp.Header.Get(BlobSizeHeader) != strconv.FormatInt(version.Size, 10) {
		writeHostedProblem(w, http.StatusBadGateway, "content_identity_mismatch", "The hosted vault returned mismatched content identity headers")
		return
	}

	file, path, err := staging.createFile()
	if err != nil {
		writeHostedProblem(w, http.StatusInternalServerError, "internal", "creating private hosted download staging failed")
		return
	}
	stagedPath = path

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
	if err := report(webDownloadEvent{Phase: hostedDownloadProgressPhase, Total: version.Size}); err != nil {
		_ = file.Close()
		return
	}

	hasher := sha256.New()
	progress := &webDownloadProgressWriter{
		ctx: r.Context(), dst: io.MultiWriter(file, hasher), total: version.Size, report: report,
	}
	_, copyErr := io.CopyBuffer(progress, io.LimitReader(contentResp.Body, version.Size+1), make([]byte, 256<<10))
	closeBodyErr := contentResp.Body.Close()
	closeFileErr := file.Close()

	computedHash := hex.EncodeToString(hasher.Sum(nil))
	expectedDigest := contentDigest(mustDecodeHash(version.BlobHash))
	gotTrailer := contentResp.Trailer.Get("Content-Digest")
	if err := errors.Join(copyErr, closeBodyErr, closeFileErr); err != nil ||
		progress.written != version.Size ||
		computedHash != version.BlobHash ||
		gotTrailer != expectedDigest {
		_ = report(webDownloadEvent{
			Phase:  webDownloadErrorPhase,
			Code:   "content_verification_failed",
			Total:  version.Size,
			Detail: "Docbank could not verify the complete document from the hosted vault",
		})
		return
	}
	if request.Purpose == "preview" {
		if err := validateStagedWebPreview(stagedPath, version.MimeType); err != nil {
			_ = report(webDownloadEvent{
				Phase:  webDownloadErrorPhase,
				Code:   "preview_unsupported",
				Total:  version.Size,
				Detail: err.Error(),
			})
			return
		}
	}

	// Successful publication authorizes one bearer collection through the ticket
	// TTL; logout or explicit cancellation revokes the ticket immediately.
	ticket := webDownloadTicket{
		path:           stagedPath,
		name:           node.Name,
		mediaType:      version.MimeType,
		versionID:      version.ID,
		blobHash:       version.BlobHash,
		size:           version.Size,
		owner:          owner,
		releaseArchive: releaseStaging,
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
			Phase:  webDownloadErrorPhase,
			Code:   "download_publish_failed",
			Total:  version.Size,
			Detail: "Docbank could not publish the verified browser download",
		})
		return
	}
	keepStaged = true
	if err := report(webDownloadEvent{
		Phase:     hostedDownloadReadyPhase,
		Received:  version.Size,
		Total:     version.Size,
		URL:       webDownloadFilePath + "?ticket=" + token,
		Name:      node.Name,
		VersionID: version.ID,
		BlobHash:  version.BlobHash,
	}); err != nil {
		downloads.cancel(owner, token)
	}
}

func fetchHostedJSON[T any](
	w http.ResponseWriter,
	r *http.Request,
	svc hostedVaultService,
	req hostedvault.Request,
) (T, bool) {
	var zero T
	resp, err := svc.Do(r.Context(), req)
	if err != nil {
		writeHostedError(w, err)
		return zero, false
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		writeHostedUpstreamProblem(w, resp)
		return zero, false
	}
	raw, err := readBoundedBody(resp.Body, hostedBrowserMaxResponseBytes)
	if err != nil {
		writeHostedInvalidPayload(w)
		return zero, false
	}
	var out T
	if err := json.Unmarshal(raw, &out); err != nil {
		writeHostedInvalidPayload(w)
		return zero, false
	}
	return out, true
}
