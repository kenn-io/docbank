package processing

import (
	"bufio"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"
	"uuid"

	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/kit/pack"
)

const sanitizedMarkdownRole = "sanitized_markdown"

var (
	ErrEvidenceUnavailable      = errors.New("evidence is unavailable")
	ErrInvalidEvidenceRequest   = errors.New("evidence window request is invalid")
	ErrInvalidRenditionWindow   = errors.New("rendition text window is invalid")
	ErrInvalidRenditionEncoding = errors.New("rendition text is not valid UTF-8")
)

type RenditionWindowRequest struct {
	VaultUID         string
	NodeID           int64
	ContentVersionID string
	AttachmentID     string
	Offset           int
	MaxChars         int
}

// EvidenceWindowRequest pins every immutable identity of a current rendition.
type EvidenceWindowRequest struct {
	VaultUID              string `json:"vault_uid" format:"uuid"`
	NodeID                int64  `json:"node_id" minimum:"1"`
	ContentVersionID      string `json:"content_version_id" format:"uuid"`
	ContentSHA256         string `json:"content_sha256" pattern:"^[0-9a-f]{64}$"`
	RenditionAttachmentID string `json:"rendition_attachment_id" pattern:"^[0-9a-f]{64}$"`
	BuildID               string `json:"build_id" pattern:"^[0-9a-f]{64}$"`
	RenditionSHA256       string `json:"rendition_sha256" pattern:"^[0-9a-f]{64}$"`
	Offset                int    `json:"offset,omitzero" minimum:"0"`
	MaxChars              int    `json:"max_chars,omitzero" minimum:"0" maximum:"16000" default:"8000"`
}

func (request EvidenceWindowRequest) Validate() error {
	if request.NodeID < 1 || request.Offset < 0 || request.MaxChars < 0 || request.MaxChars > 16_000 {
		return ErrInvalidEvidenceRequest
	}
	for _, value := range []string{request.VaultUID, request.ContentVersionID} {
		if len(value) != 36 {
			return ErrInvalidEvidenceRequest
		}
		id, err := uuid.Parse(value)
		if err != nil || id[6]>>4 != 4 || id[8]>>6 != 2 || id.String() != value {
			return ErrInvalidEvidenceRequest
		}
	}
	for _, value := range []string{request.ContentSHA256, request.RenditionAttachmentID, request.BuildID, request.RenditionSHA256} {
		if len(value) != 64 || strings.ToLower(value) != value {
			return ErrInvalidEvidenceRequest
		}
		if _, err := hex.DecodeString(value); err != nil {
			return ErrInvalidEvidenceRequest
		}
	}
	return nil
}

// ReadEvidenceWindow checks exact catalog identities; a bounded read does not
// claim fresh whole-artifact checksum verification.
func (service *Service) ReadEvidenceWindow(ctx context.Context, request EvidenceWindowRequest) (RenditionTextWindow, error) {
	if err := request.Validate(); err != nil {
		return RenditionTextWindow{}, err
	}
	return service.readRenditionTextWindow(ctx, RenditionWindowRequest{
		VaultUID: request.VaultUID, NodeID: request.NodeID, ContentVersionID: request.ContentVersionID,
		AttachmentID: request.RenditionAttachmentID, Offset: request.Offset, MaxChars: request.MaxChars,
	}, &request)
}

type RenditionTextWindow struct {
	VaultUID           string
	NodeID             int64
	ContentVersionID   string
	ContentSHA256      string
	AttachmentID       string
	BuildID            string
	ProfileFingerprint string
	Text               string
	MediaType          string
	Checksum           string
	RequestedOffset    int
	ActualStart        int
	ActualEnd          int
	NextOffset         int
	EOF                bool
	ResponseBytes      int
}

// RenditionTextWindow reads one bounded Unicode window only after the daemon
// has revalidated the exact current/live rendition tuple.
func (service *Service) RenditionTextWindow(
	ctx context.Context, request RenditionWindowRequest,
) (RenditionTextWindow, error) {
	return service.readRenditionTextWindow(ctx, request, nil)
}

func (service *Service) readRenditionTextWindow(ctx context.Context, request RenditionWindowRequest, expected *EvidenceWindowRequest) (RenditionTextWindow, error) {
	unavailable := store.ErrNotFound
	if expected != nil {
		unavailable = ErrEvidenceUnavailable
	}
	if service == nil || service.catalog == nil || service.blobs == nil ||
		request.VaultUID != service.catalog.VaultID() || request.NodeID < 1 ||
		request.ContentVersionID == "" || request.AttachmentID == "" || request.Offset < 0 {
		return RenditionTextWindow{}, unavailable
	}
	if request.MaxChars == 0 {
		request.MaxChars = 8_000
	}
	if request.MaxChars < 1 || request.MaxChars > 16_000 {
		return RenditionTextWindow{}, ErrInvalidRenditionWindow
	}
	contentHash := ""
	if expected != nil {
		contentHash = expected.ContentSHA256
	}
	node, view, err := service.catalog.CurrentRenditionByAttachment(ctx, request.NodeID, request.ContentVersionID, contentHash, request.AttachmentID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return RenditionTextWindow{}, unavailable
		}
		return RenditionTextWindow{}, err
	}
	if expected != nil && view.Build.ID != expected.BuildID {
		return RenditionTextWindow{}, unavailable
	}
	visible, err := service.catalog.ContentVersionVisible(ctx, request.ContentVersionID, service.principal)
	if err != nil {
		return RenditionTextWindow{}, err
	}
	if !visible {
		return RenditionTextWindow{}, unavailable
	}
	if err := service.checkRenditionInput(ctx, request.ContentVersionID, view.Build.ID); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return RenditionTextWindow{}, unavailable
		}
		return RenditionTextWindow{}, err
	}
	var artifact store.RenditionArtifactRecord
	for _, candidate := range view.Build.Artifacts {
		if candidate.Role == sanitizedMarkdownRole {
			artifact = candidate
			break
		}
	}
	if artifact.ID == "" || artifact.Size < 0 {
		return RenditionTextWindow{}, unavailable
	}
	if expected != nil && artifact.BlobHash != expected.RenditionSHA256 {
		return RenditionTextWindow{}, unavailable
	}
	text, actualEnd, eof, err := readRenditionBlobWindow(
		ctx, service.blobs, artifact.BlobHash, artifact.Size, request.Offset, request.MaxChars,
	)
	if err != nil {
		return RenditionTextWindow{}, err
	}
	return RenditionTextWindow{
		VaultUID: service.catalog.VaultID(), NodeID: node.ID, ContentVersionID: request.ContentVersionID, ContentSHA256: node.BlobHash,
		AttachmentID: view.Attachment.ID, BuildID: view.Build.ID,
		ProfileFingerprint: view.Attachment.Profile.Fingerprint,
		Text:               text, MediaType: "text/markdown", Checksum: artifact.BlobHash,
		RequestedOffset: request.Offset, ActualStart: request.Offset, ActualEnd: actualEnd,
		NextOffset: actualEnd, EOF: eof, ResponseBytes: len(text),
	}, nil
}

func readRenditionBlobWindow(
	ctx context.Context, blobs verifiedBlobReader, hash string, expectedSize int64, offset, maxChars int,
) (string, int, bool, error) {
	stream, size, err := blobs.OpenStreamContext(ctx, hash)
	if err != nil {
		return "", 0, false, err
	}
	if size != expectedSize {
		closeErr := discardIncompleteVerification(stream.Close())
		return "", 0, false, errors.Join(
			errors.New("rendition blob size disagrees with catalog authority"), closeErr,
		)
	}
	text, actualEnd, eof, readErr := readUnicodeRenditionWindow(ctx, stream, offset, maxChars)
	closeErr := discardIncompleteVerification(stream.Close())
	if err := errors.Join(readErr, closeErr); err != nil {
		return "", 0, false, err
	}
	return text, actualEnd, eof, nil
}

// A bounded window intentionally closes a verified stream before whole-blob
// verification reaches EOF. Drop only that exact expected sentinel; retain
// any joined release, cancellation, or integrity failure.
func discardIncompleteVerification(err error) error {
	// Equality is intentional: a joined error may also carry a cleanup or
	// integrity failure that must survive removal of the expected sentinel.
	if err == nil || err == pack.ErrVerificationIncomplete { //nolint:errorlint
		return nil
	}
	type multiUnwrapper interface{ Unwrap() []error }
	joined, ok := err.(multiUnwrapper)
	if !ok {
		return err
	}
	remaining := make([]error, 0, len(joined.Unwrap()))
	for _, child := range joined.Unwrap() {
		if child = discardIncompleteVerification(child); child != nil {
			remaining = append(remaining, child)
		}
	}
	return errors.Join(remaining...)
}

func readUnicodeRenditionWindow(
	ctx context.Context, source io.Reader, offset, maxChars int,
) (string, int, bool, error) {
	if source == nil || offset < 0 || maxChars < 1 || maxChars > 16_000 {
		return "", 0, false, ErrInvalidRenditionWindow
	}
	reader := bufio.NewReaderSize(source, 4096)
	readRune := func() (rune, error) {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		char, size, err := reader.ReadRune()
		if err != nil {
			return 0, fmt.Errorf("reading rendition text: %w", err)
		}
		if char == utf8.RuneError && size == 1 {
			return 0, ErrInvalidRenditionEncoding
		}
		return char, nil
	}
	// ponytail: Unicode offsets rescan the prefix; use indexed, seekable blobs if large-rendition paging needs it.
	for range offset {
		if _, err := readRune(); err != nil {
			if errors.Is(err, io.EOF) {
				return "", 0, false, fmt.Errorf("%w: offset exceeds rendition length", ErrInvalidRenditionWindow)
			}
			return "", 0, false, err
		}
	}
	var result strings.Builder
	result.Grow(maxChars)
	actualEnd := offset
	for range maxChars {
		char, err := readRune()
		if errors.Is(err, io.EOF) {
			return result.String(), actualEnd, true, nil
		}
		if err != nil {
			return "", 0, false, err
		}
		result.WriteRune(char)
		actualEnd++
	}
	_, err := readRune()
	if errors.Is(err, io.EOF) {
		return result.String(), actualEnd, true, nil
	}
	if err != nil {
		return "", 0, false, err
	}
	return result.String(), actualEnd, false, nil
}
