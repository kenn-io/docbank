package api

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/kit/packstore"

	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/ingest"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/vaultrecord"
)

const uploadMultipartOverhead = int64(1 << 20)

var errInvalidUploadEnvelope = errors.New("invalid upload multipart envelope")

func registerUploadRoute(mux *http.ServeMux, api huma.API, d Deps, g *gate) {
	registerUploadOpenAPI(api)
	registerPushRoutes(mux, api, d, g)
	mux.HandleFunc("POST /api/v1/uploads", func(w http.ResponseWriter, r *http.Request) {
		handleUpload(w, r, d, g)
	})
}

func registerUploadOpenAPI(api huma.API) {
	registry := api.OpenAPI().Components.Schemas
	receiptSchema := registry.Schema(reflect.TypeFor[UploadReceipt](), true, "")
	errorSchema := registry.Schema(reflect.TypeFor[Error](), true, "")
	response := func(description string) *huma.Response {
		return &huma.Response{Description: description, Content: map[string]*huma.MediaType{
			"application/json": {Schema: receiptSchema},
		}}
	}
	api.OpenAPI().AddOperation(&huma.Operation{
		OperationID: "uploadFile", Method: http.MethodPost, Path: "/api/v1/uploads",
		Summary: "Upload one digest-checked file",
		Description: "Streams exactly one multipart field named `file`. " +
			"X-Docbank-Blob-Hash and X-Docbank-Blob-Size are required declarations for the file payload, " +
			"not the multipart envelope. Success grants node/blob authority only after both match.",
		Parameters: []*huma.Param{
			{Name: "parent_path", In: openAPIQueryLocation, Description: "Absolute destination directory path; creates missing parents; exclusive with parent_id", Schema: &huma.Schema{Type: openAPIStringType}},
			{Name: "parent_id", In: openAPIQueryLocation,
				Description: "Stable destination directory node ID", Schema: &huma.Schema{Type: "integer", Format: "int64"}},
			{Name: "name", In: openAPIQueryLocation, Required: true,
				Description: "Virtual filename; must equal the multipart filename, where CR and LF are written %0D and %0A", Schema: &huma.Schema{Type: openAPIStringType, MinLength: new(1)}},
			{Name: "modified_at", In: openAPIQueryLocation,
				Description: "Source file's modified time, RFC 3339; recorded as its original modified time. An unreadable value records none.",
				Schema:      &huma.Schema{Type: openAPIStringType}},
			{Name: "X-Docbank-URL-Fetch", In: "header", Description: "JSON URL fetch evidence", Schema: &huma.Schema{Type: openAPIStringType}},
			{Name: BlobHashHeader, In: "header", Required: true,
				Description: "Expected lowercase hexadecimal SHA-256 of the file payload",
				Schema:      &huma.Schema{Type: openAPIStringType, Pattern: "^[0-9a-f]{64}$"}},
			{Name: BlobSizeHeader, In: "header", Required: true,
				Description: "Expected raw file byte length",
				Schema:      &huma.Schema{Type: "integer", Format: "int64", Minimum: new(float64(0))}},
		},
		RequestBody: &huma.RequestBody{Required: true, Content: map[string]*huma.MediaType{
			"multipart/form-data": {
				Schema: &huma.Schema{Type: "object", Properties: map[string]*huma.Schema{
					"file": {Type: openAPIStringType, Format: openAPIBinaryFormat},
				}, Required: []string{"file"}},
				Encoding: map[string]*huma.Encoding{"file": {ContentType: "*/*"}},
			},
		}},
		Responses: map[string]*huma.Response{
			"200": response("Idempotent retry converged on the existing node"),
			"201": response("New file node created"),
			"408": {Description: "Upload stopped after inactivity", Content: map[string]*huma.MediaType{
				redactionProblemMediaType: {Schema: errorSchema},
			}},
			"503": {Description: "Upload temporarily unavailable", Content: map[string]*huma.MediaType{
				redactionProblemMediaType: {Schema: errorSchema},
			}},
			"default": {Description: "Error", Content: map[string]*huma.MediaType{
				redactionProblemMediaType: {Schema: errorSchema},
			}},
		},
	})
}

func rejectUpload(w http.ResponseWriter, problem *Error) {
	w.Header().Set("Connection", "close")
	writeError(w, problem)
}

func handleUpload(w http.ResponseWriter, r *http.Request, d Deps, g *gate) {
	parentID, name, expectedHash, expectedSize, identityErr := parseUploadIdentity(r)
	if identityErr != nil {
		rejectUpload(w, identityErr)
		return
	}
	var fetch *ingest.URLFetch
	raw := r.Header.Get("X-Docbank-Url-Fetch")
	if raw != "" {
		fetch = ingest.ParseURLFetch("url", raw)
		evidence, err := json.Marshal(fetch)
		if fetch == nil || err != nil {
			rejectUpload(w, NewError(http.StatusUnprocessableEntity, "validation", "invalid URL fetch evidence"))
			return
		}
		raw = string(evidence)
	}
	var result ingest.UploadResult
	received := receiveUpload(w, r, d, g, uploadPayload{
		name: name, expectedSize: expectedSize,
		prepare: func(ing *ingest.Ingester, mimeType string, content io.Reader) (*ingest.PreparedUpload, error) {
			if parentID == 0 {
				return ing.PrepareUploadPath(r.Context(), r.URL.Query().Get("parent_path"), name, mimeType, content, expectedHash, expectedSize)
			}
			return ing.PrepareUpload(r.Context(), parentID, name, mimeType, content, expectedHash, expectedSize)
		},
		commit: func(prepared *ingest.PreparedUpload) error {
			prepared.SetOriginalMtime(uploadMtime(r.URL.Query().Get("modified_at")))
			var err error
			if fetch != nil {
				result, err = prepared.CommitSource(r.Context(), "url", raw, fetch.RequestedURL)
			} else {
				result, err = prepared.Commit(r.Context())
			}
			return err
		},
	})
	if !received {
		return
	}
	status, httpStatus := "skipped", http.StatusOK
	if result.Added {
		status, httpStatus = "added", http.StatusCreated
	}
	writeJSON(w, httpStatus, UploadReceipt{
		Status: status, Node: fromStoreNode(result.Node), IngestID: result.IngestID,
		ComputedHash: result.ComputedHash, ComputedSize: result.ComputedSize,
	})
}

// uploadMtime reads the optional source modified time. A missing or unreadable
// value records no date rather than refusing the upload.
func uploadMtime(value string) string {
	modified, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return ""
	}
	return canonicalMtime(modified)
}

var multipartLineBreaks = strings.NewReplacer("\r", "%0D", "\n", "%0A")

// uploadPayload describes one multipart file. prepare verifies and stores its
// bytes without authority; commit grants authority once the envelope is known
// to contain exactly that file.
type uploadPayload struct {
	name         string
	expectedSize int64
	prepare      func(ing *ingest.Ingester, mimeType string, content io.Reader) (*ingest.PreparedUpload, error)
	commit       func(*ingest.PreparedUpload) error
}

// receiveUpload reads one multipart file and runs payload's steps under the
// mutation gate. It writes any error response and reports whether commit ran.
func receiveUpload(w http.ResponseWriter, r *http.Request, d Deps, g *gate, payload uploadPayload) bool {
	upload := limitUploadInactivity(w, r, d.Logger)
	if upload == nil {
		return false
	}
	r.Body = http.MaxBytesReader(w, r.Body, payload.expectedSize+uploadMultipartOverhead)
	multipartReader, readErr := r.MultipartReader()
	if readErr != nil {
		rejectUpload(w, NewError(http.StatusUnsupportedMediaType, "validation",
			"upload requires multipart/form-data: "+readErr.Error()))
		return false
	}
	part, readErr := multipartReader.NextPart()
	if readErr = upload.readError(readErr); readErr != nil {
		rejectUpload(w, uploadMultipartReadError(readErr, "upload requires exactly one file part"))
		return false
	}
	if part.FormName() != "file" || part.FileName() == "" {
		rejectUpload(w, NewError(http.StatusUnprocessableEntity, "validation",
			"first multipart part must be a file field named \"file\""))
		return false
	}
	partName, normalizeErr := vaultrecord.NormalizeName(part.FileName())
	// A multipart header can't hold CR or LF, so clients write %0D and %0A.
	// Compare in that direction only: a name may really contain "%0D", and the
	// stored name is always the requested one.
	if normalizeErr != nil || (partName != payload.name && partName != multipartLineBreaks.Replace(payload.name)) {
		rejectUpload(w, NewError(http.StatusUnprocessableEntity, "validation",
			fmt.Sprintf("multipart filename %q must equal requested name %q", part.FileName(), payload.name)))
		return false
	}
	mimeType, mimeErr := uploadMediaType(part.Header.Get("Content-Type"))
	if mimeErr != nil {
		rejectUpload(w, NewError(http.StatusUnprocessableEntity, "validation", mimeErr.Error()))
		return false
	}
	opErr := g.mutate(r.Context(), func() error {
		return d.Blobs.WithMutation(r.Context(), func() error {
			limited := &io.LimitedReader{R: part, N: payload.expectedSize + 1}
			ing := &ingest.Ingester{Store: d.Store, Blobs: d.Blobs}
			prepared, prepareErr := payload.prepare(ing, mimeType, limited)
			if prepareErr != nil {
				return prepareErr
			}
			if err := upload.readError(requireUploadEnvelopeEnd(multipartReader)); err != nil {
				return errors.Join(err, prepared.Discard(r.Context()))
			}
			if _, err := io.Copy(io.Discard, r.Body); err != nil {
				return errors.Join(err, prepared.Discard(r.Context()))
			}
			return commitUpload(r.Context(), d, prepared, payload.commit)
		})
	})
	if opErr != nil {
		rejectUpload(w, uploadError(upload.readError(opErr)))
		return false
	}
	return true
}

// commitUpload grants a verified upload its authority. A host that embeds the
// vault service decides in d.CommitUpload whether the commit runs, and holds
// whatever it needs across it. A host that returns nil without committing has
// refused the upload. A host that returns an error without committing could
// not decide. Either way the staged bytes are removed.
func commitUpload(ctx context.Context, d Deps, prepared *ingest.PreparedUpload, commit func(*ingest.PreparedUpload) error) error {
	if d.CommitUpload == nil {
		return commit(prepared)
	}
	ran := false
	var commitErr error
	hostErr := d.CommitUpload(ctx, func() error {
		if ran {
			return errors.New("upload commit already ran")
		}
		ran = true
		commitErr = commit(prepared)
		return commitErr
	})
	if !ran {
		// Nothing references the staged bytes, so they must not outlive the
		// request that brought them.
		cleanup := prepared.Discard(ctx)
		if d.RemoveUncommittedUpload != nil {
			cleanup = errors.Join(cleanup, d.RemoveUncommittedUpload(ctx, prepared.ComputedHash()))
		}
		outcome := NewError(http.StatusForbidden, "upload_refused", "the upload was refused before it committed")
		if hostErr != nil {
			// The host could not decide. Saying it refused would tell the
			// client not to retry an upload that may well be allowed.
			outcome = NewError(http.StatusServiceUnavailable, "upload_undecided", "the upload could not be accepted now; retry it")
		}
		return errors.Join(outcome, cleanup)
	}
	if commitErr != nil {
		return commitErr
	}
	if hostErr != nil {
		return errors.New("upload committed, but its host reported a failure afterwards")
	}
	return nil
}

func requireUploadEnvelopeEnd(multipartReader *multipart.Reader) error {
	next, nextErr := multipartReader.NextPart()
	if next != nil {
		_ = next.Close()
	}
	switch {
	case errors.Is(nextErr, io.EOF):
		return nil
	case nextErr == nil:
		return fmt.Errorf("%w: upload contains more than one multipart part", errInvalidUploadEnvelope)
	}
	if _, ok := errors.AsType[*http.MaxBytesError](nextErr); ok {
		return fmt.Errorf("upload multipart body exceeded limit: %w", nextErr)
	}
	return fmt.Errorf("%w: reading end of multipart body: %w", errInvalidUploadEnvelope, nextErr)
}

func uploadMultipartReadError(err error, detail string) *Error {
	if problem, ok := errors.AsType[*Error](err); ok {
		return problem
	}
	if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
		return NewError(http.StatusRequestEntityTooLarge, "too_large", detail+": "+err.Error())
	}
	return NewError(http.StatusUnprocessableEntity, "validation", detail+": "+err.Error())
}

func parseUploadIdentity(r *http.Request) (int64, string, string, int64, *Error) {
	parentID, err := strconv.ParseInt(r.URL.Query().Get("parent_id"), 10, 64)
	if path := r.URL.Query().Get("parent_path"); path != "" {
		if r.URL.Query().Get("parent_id") != "" || store.ValidatePushDestination(path) != nil {
			return 0, "", "", 0, NewError(http.StatusUnprocessableEntity, "validation", "supply exactly one of parent_id or parent_path; parent_path must be a valid absolute virtual path without dot segments")
		}
		parentID, err = 0, nil
	}
	if err != nil || (parentID <= 0 && r.URL.Query().Get("parent_path") == "") {
		return 0, "", "", 0, NewError(http.StatusUnprocessableEntity, "validation",
			"parent_id must be a positive node ID")
	}
	name, err := vaultrecord.NormalizeName(r.URL.Query().Get("name"))
	if err != nil {
		return 0, "", "", 0, NewError(http.StatusUnprocessableEntity, "invalid_name", err.Error())
	}
	expectedHash, expectedSize, identityErr := parseExpectedBlobIdentity(r)
	if identityErr != nil {
		return 0, "", "", 0, identityErr
	}
	return parentID, name, expectedHash, expectedSize, nil
}

func parseExpectedBlobIdentity(r *http.Request) (string, int64, *Error) {
	expectedHash := r.Header.Get(BlobHashHeader)
	parsed, err := packstore.ParseHash(expectedHash)
	if err != nil || parsed.String() != expectedHash {
		return "", 0, NewError(http.StatusUnprocessableEntity, "validation",
			BlobHashHeader+" must be canonical lowercase SHA-256")
	}
	expectedSize, err := strconv.ParseInt(r.Header.Get(BlobSizeHeader), 10, 64)
	if err != nil || expectedSize < 0 || expectedSize > blob.MaxIngestBytes {
		return "", 0, NewError(http.StatusUnprocessableEntity, "validation",
			fmt.Sprintf("%s must be between 0 and %d", BlobSizeHeader, blob.MaxIngestBytes))
	}
	return expectedHash, expectedSize, nil
}

func uploadMediaType(value string) (string, error) {
	if value == "" {
		return "application/octet-stream", nil
	}
	mediaType, params, err := mime.ParseMediaType(value)
	if err != nil {
		return "", fmt.Errorf("invalid file Content-Type %q: %w", value, err)
	}
	return mime.FormatMediaType(mediaType, params), nil
}

func uploadError(err error) *Error {
	var maxBytesErr *http.MaxBytesError
	var apiErr *Error
	switch {
	case errors.As(err, &apiErr):
		return apiErr
	case errors.Is(err, ingest.ErrUploadDigestMismatch):
		return NewError(http.StatusUnprocessableEntity, "digest_mismatch", err.Error())
	case errors.Is(err, ingest.ErrUploadSizeMismatch):
		return NewError(http.StatusUnprocessableEntity, "size_mismatch", err.Error())
	case errors.As(err, &maxBytesErr):
		return NewError(http.StatusRequestEntityTooLarge, "too_large", err.Error())
	case errors.Is(err, io.ErrUnexpectedEOF):
		return NewError(http.StatusUnprocessableEntity, "validation",
			"invalid upload multipart envelope: "+err.Error())
	case errors.Is(err, errInvalidUploadEnvelope):
		return NewError(http.StatusUnprocessableEntity, "validation", err.Error())
	default:
		mapped := &Error{}
		if errors.As(FromStoreError(err), &mapped) {
			return mapped
		}
		return NewError(http.StatusInternalServerError, "internal", err.Error())
	}
}
