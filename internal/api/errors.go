package api

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/kit/packstore"

	"go.kenn.io/docbank/document/bundle"
	"go.kenn.io/docbank/document/redaction"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/loadfile"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/productionstore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/vaultrecord"
)

// Error is the wire error envelope: RFC 7807 fields plus a machine-readable
// "code" extension member. Code is the contract clients branch on; Detail is
// for humans and may change freely.
type Error struct {
	Cursor                    string              `json:"cursor,omitzero"`
	Redaction                 *redaction.Problem  `json:"redaction,omitempty"`
	BackupForget              *BackupForgetReport `json:"backup_forget,omitempty"`
	BackupPrune               *BackupPruneReport  `json:"backup_prune,omitempty"`
	Title                     string              `json:"title"`
	Status                    int                 `json:"status"`
	Detail                    string              `json:"detail,omitzero"`
	Code                      string              `json:"code,omitzero"`
	RenditionIneligibleReason string              `json:"rendition_ineligible_reason,omitzero"`
	FailureCharacters         int                 `json:"failure_characters,omitzero" minimum:"0"`
	FailureCharacterLimit     int                 `json:"failure_character_limit,omitzero" minimum:"0"`
	Errors                    []string            `json:"errors,omitempty"`
	ObservedScopeCount        int                 `json:"observed_scope_count,omitzero"`
	FaceIDs                   []string            `json:"face_ids,omitzero" maxItems:"20"`
	FaceVersionIDs            []string            `json:"face_version_ids,omitzero" maxItems:"20" doc:"The content version of each face in face_ids, in the same order."`
	More                      bool                `json:"more,omitzero"`
	InaccessibleFaceConflict  bool                `json:"inaccessible_face_conflict,omitzero"`
	HiddenFaceConflict        bool                `json:"hidden_face_conflict,omitzero"`
	Position                  *ErrorPosition      `json:"position,omitempty"`
	DownloadBytes             *int64              `json:"download_bytes,omitempty"`
}

// ErrorPosition is a half-open UTF-8 byte span in the submitted query text.
type ErrorPosition struct {
	Offset int `json:"offset"`
	End    int `json:"end"`
}

func (e *Error) Error() string  { return e.Detail }
func (e *Error) GetStatus() int { return e.Status }

// ContentType keeps huma emitting problem+json for our envelope.
func (e *Error) ContentType(ct string) string {
	if ct == "application/json" {
		return "application/problem+json"
	}
	return ct
}

func NewError(status int, code, detail string) *Error {
	return &Error{Title: http.StatusText(status), Status: status, Code: code, Detail: detail}
}

// transformHumaError gives framework errors the same envelope as handler errors.
func transformHumaError(_ huma.Context, _ string, value any) (any, error) {
	model, ok := value.(*huma.ErrorModel)
	if !ok {
		return value, nil
	}
	code := "validation"
	if model.Status >= http.StatusInternalServerError {
		code = "internal"
	}
	envelope := NewError(model.Status, code, strings.ToValidUTF8(model.Detail, "\ufffd"))
	for _, detail := range model.Errors {
		if detail == nil {
			continue
		}
		message := strings.ToValidUTF8(detail.Error(), "\ufffd")
		if privateValidation(detail, "pdf_password") {
			message = "invalid PDF password"
		} else if privateValidation(detail, "canonical_url", "reference_url") {
			message = "invalid media reference body"
		}
		envelope.Errors = append(envelope.Errors, message)
	}
	return envelope, nil
}

func privateValidation(detail *huma.ErrorDetail, fields ...string) bool {
	values, ok := detail.Value.(map[string]any)
	for _, field := range fields {
		if strings.HasSuffix(detail.Location, "."+field) {
			return true
		}
		if _, exists := values[field]; ok && exists && strings.HasPrefix(detail.Location, "body") {
			return true
		}
	}
	return false
}

var storeErrCodes = []struct {
	target error
	status int
	code   string
}{
	{photostore.ErrInvalidPhotoSuggestionResponse, http.StatusUnprocessableEntity, "invalid_photo_suggestion_response"},
	{querystore.ErrInvalidSearchScope, http.StatusUnprocessableEntity, "validation"},
	{querystore.ErrSearchQueryRequired, http.StatusUnprocessableEntity, "search_query_required"},
	{corestore.ErrNotFound, http.StatusNotFound, "not_found"},
	{corestore.ErrExists, http.StatusConflict, "exists"},
	{corestore.ErrPushSourceTrashed, http.StatusConflict, "push_source_trashed"},
	{corestore.ErrCycle, http.StatusConflict, "cycle"},
	{peoplestore.ErrPersonCandidateDecided, http.StatusConflict, "person_candidate_decided"},
	{corestore.ErrStaleRevision, http.StatusPreconditionFailed, "stale_revision"},
	{photostore.ErrPersonIdentityConflict, http.StatusConflict, "person_identity_conflict"},
	{peoplestore.ErrPersonMergeConflict, http.StatusConflict, "person_merge_conflict"},
	{peoplestore.ErrPersonMergeTooLarge, http.StatusUnprocessableEntity, "person_merge_too_large"},
	{photostore.ErrPersonRetired, http.StatusConflict, "person_retired"},
	{photostore.ErrInvalidPerson, http.StatusUnprocessableEntity, "invalid_person"},
	{peoplestore.ErrCustodianConflict, http.StatusConflict, "custodian_conflict"},
	{corestore.ErrProvenanceMismatch, http.StatusConflict, "provenance_mismatch"},
	{store.ErrInvalidSupersession, http.StatusUnprocessableEntity, "invalid_supersession"},
	{corestore.ErrInvalidProvenanceTime, http.StatusUnprocessableEntity, "invalid_provenance_time"},
	{corestore.ErrNotDir, http.StatusUnprocessableEntity, "not_dir"},
	{corestore.ErrNotFile, http.StatusUnprocessableEntity, "not_file"},
	{vaultrecord.ErrInvalidName, http.StatusUnprocessableEntity, "invalid_name"},
	{vaultrecord.ErrInvalidTag, http.StatusUnprocessableEntity, "invalid_tag"},
	{querystore.ErrInvalidSavedQuery, http.StatusUnprocessableEntity, "invalid_saved_query"},
	{querystore.ErrInvalidCollectionLabel, http.StatusUnprocessableEntity, "invalid_collection_label"},
	{querystore.ErrInvalidDuplicatePage, http.StatusUnprocessableEntity, "invalid_duplicate_page"},
	{corestore.ErrInvalidBatchMove, http.StatusUnprocessableEntity, "invalid_batch_move"},
	{corestore.ErrInvalidBatchTag, http.StatusUnprocessableEntity, "invalid_batch_tag"},
	{corestore.ErrBatchTagOperationConflict, http.StatusConflict, "batch_tag_operation_conflict"},
	{corestore.ErrMailboxConflict, http.StatusConflict, "mailbox_conflict"},
	{corestore.ErrNotTrashed, http.StatusUnprocessableEntity, "not_trashed"},
	{corestore.ErrIsRoot, http.StatusUnprocessableEntity, "is_root"},
	{corestore.ErrVersionNodeMismatch, http.StatusUnprocessableEntity, "version_node_mismatch"},
	{corestore.ErrVersionAlreadyCurrent, http.StatusUnprocessableEntity, "version_already_current"},
	{corestore.ErrInvalidVersionPrune, http.StatusUnprocessableEntity, "invalid_version_prune"},
	{productionstore.ErrPackageRetained, http.StatusConflict, "package_retained"},
	{querystore.ErrPackageConflict, http.StatusConflict, "package_conflict"},
	{productionstore.ErrAmbiguousLabel, http.StatusConflict, "ambiguous_label"},
	{productionstore.ErrBatesReservationConflict, http.StatusConflict, "bates_reservation_conflict"},
	{productionstore.ErrBatesPageCountMismatch, http.StatusConflict, "bates_page_count_mismatch"},
	{productionstore.ErrBatesOverflow, http.StatusUnprocessableEntity, "bates_overflow"},
	{productionstore.ErrBatesPageLimit, http.StatusUnprocessableEntity, "bates_page_limit"},
	{productionstore.ErrBatesSourceTooLarge, http.StatusUnprocessableEntity, "bates_source_too_large"},
	{productionstore.ErrBatesSourceUnstampable, http.StatusUnprocessableEntity, "bates_source_unstampable"},
	{productionstore.ErrBatesLabelCollision, http.StatusConflict, "bates_label_collision"},
	{productionstore.ErrInvalidBatesRequest, http.StatusUnprocessableEntity, "invalid_bates_request"},
	{productionstore.ErrInvalidBatesCursor, http.StatusUnprocessableEntity, "invalid_bates_cursor"},
	{productionstore.ErrInvalidBatesSelector, http.StatusUnprocessableEntity, "invalid_bates_selector"},
	{photostore.ErrHiddenLocked, http.StatusForbidden, "hidden_locked"},
	{photostore.ErrHiddenNotConfigured, http.StatusConflict, "hidden_not_configured"},
	{photostore.ErrHiddenConfigured, http.StatusConflict, "hidden_configured"},
	{photostore.ErrHiddenPasscode, http.StatusForbidden, "hidden_passcode"},
	{photostore.ErrInvalidHiddenPasscode, http.StatusUnprocessableEntity, "invalid_hidden_passcode"},
	{processingstore.ErrInvalidPhotoFace, http.StatusUnprocessableEntity, "invalid_photo_face"},
	{photostore.ErrPhotoFaceRejectionLimit, http.StatusConflict, "photo_face_limit"},
	{photostore.ErrPhotoFaceLimit, http.StatusConflict, "photo_face_limit"},
	{photostore.ErrPhotoEditFileLimit, http.StatusUnprocessableEntity, "photo_edit_file_limit"},
	{photostore.ErrPhotoEditReceiptLimit, http.StatusUnprocessableEntity, "photo_edit_receipt_limit"},
	{vaultrecord.ErrInvalidPhotoAsset, http.StatusUnprocessableEntity, "invalid_photo_asset"},
	{photostore.ErrInvalidPhotoCheckout, http.StatusUnprocessableEntity, "invalid_photo_checkout"},
	{photostore.ErrPhotoCheckoutConflict, http.StatusConflict, "photo_checkout_conflict"},
	{photostore.ErrInvalidPhotoAlbum, http.StatusUnprocessableEntity, "invalid_photo_album"},
	{corestore.ErrPhotoNodeNotEligible, http.StatusUnprocessableEntity, "photo_node_not_eligible"},
	{corestore.ErrPhotoNodeOwned, http.StatusConflict, "photo_node_owned"},
	{photostore.ErrEmailNotSupported, http.StatusUnprocessableEntity, "email_not_supported"},
	{processingstore.ErrEmailDocumentConflict, http.StatusConflict, "email_document_conflict"},
	{processingstore.ErrProcessingConsentRequired, http.StatusPreconditionRequired, "processing_consent_required"},
	{processingstore.ErrProcessingConsentExpired, http.StatusPreconditionFailed, "processing_consent_expired"},
	{processingstore.ErrProcessingConsentRevoked, http.StatusPreconditionFailed, "processing_consent_revoked"},
	{processingstore.ErrRenditionJobUnfinished, http.StatusServiceUnavailable, "rendition_runtime_unavailable"},
	{peoplestore.ErrInvalidEmailDocumentRequest, http.StatusUnprocessableEntity, "validation"},
	{processingstore.ErrInvalidProcessingConsentRequest, http.StatusUnprocessableEntity, "validation"},
	{photostore.ErrEmailDerivativeSuppressed, http.StatusConflict, "email_derivative_suppressed"},
	{processingstore.ErrEmailCorrupt, http.StatusInternalServerError, "email_corrupt"},
	{peoplestore.ErrEmailPartUnavailable, http.StatusConflict, "email_part_unavailable"},
	{peoplestore.ErrInvalidEmailPart, http.StatusUnprocessableEntity, "invalid_email_part"},
	{corestore.ErrAuditMutationUnsupported, http.StatusConflict, "audit_mutation_unsupported"},
	{corestore.ErrAuditAlreadyEnabled, http.StatusConflict, "audit_already_enabled"},
	{corestore.ErrAuditScopeOverlap, http.StatusConflict, "audit_scope_overlap"},
	{vaultrecord.ErrAuditScopeLimit, http.StatusConflict, "audit_scope_limit"},
	{corestore.ErrAuditPreviewStale, http.StatusConflict, "audit_preview_stale"},
	{corestore.ErrAuditNotEnrolled, http.StatusUnprocessableEntity, "audit_not_enrolled"},
	{corestore.ErrInvalidAuditCursor, http.StatusUnprocessableEntity, "invalid_audit_cursor"},
	{peoplestore.ErrDocumentEventBuildConflict, http.StatusConflict, "conflict"},
	{peoplestore.ErrDocumentEventsCorrupt, http.StatusInternalServerError, "timeline_index_corrupt"},
	{processingstore.ErrProcessingSourceFenceStaleVersion, http.StatusConflict, "stale_version"},
	{corestore.ErrInvalidPhotoQuery, http.StatusUnprocessableEntity, "invalid_photo_query"},
	{corestore.ErrInvalidPhotoCursor, http.StatusUnprocessableEntity, "invalid_photo_cursor"},
	{corestore.ErrInvalidDocumentQuery, http.StatusUnprocessableEntity, "invalid_document_query"},
	{corestore.ErrInvalidDocumentCursor, http.StatusUnprocessableEntity, "invalid_document_cursor"},
	{corestore.ErrDocumentCursorExpired, http.StatusUnprocessableEntity, "cursor_expired"},
	{corestore.ErrBlobStorePrimary, http.StatusConflict, "blob_store_primary"},
	{corestore.ErrBlobStoreNotEmpty, http.StatusConflict, "blob_store_not_empty"},
	{corestore.ErrBlobStoreState, http.StatusConflict, "blob_store_state"},
	{packstore.ErrStoreFenced, http.StatusServiceUnavailable, "store_fenced"},
	{packstore.ErrStoreUnavailable, http.StatusServiceUnavailable, "store_unavailable"},
	{packstore.ErrPhysicalMissing, http.StatusServiceUnavailable, "content_missing"},
	{packstore.ErrPhysicalCorrupt, http.StatusInternalServerError, "content_corrupt"},
	{packstore.ErrPhysicalAuthorityMissing, http.StatusInternalServerError, "physical_authority_missing"},
	{loadfile.ErrPackageIncomplete, http.StatusUnprocessableEntity, "package_incomplete"},
	{loadfile.ErrInvalidProfile, http.StatusUnprocessableEntity, "invalid_package_profile"},
	{loadfile.ErrInvalidMapping, http.StatusUnprocessableEntity, "invalid_package_mapping"},
	{loadfile.ErrMappingAmbiguous, http.StatusUnprocessableEntity, "package_mapping_ambiguous"},
	{loadfile.ErrUnsafeReference, http.StatusUnprocessableEntity, "package_reference_unsafe"},
	{loadfile.ErrMalformedInput, http.StatusUnprocessableEntity, "invalid_package_data"},
	{loadfile.ErrLoadfileLimit, http.StatusRequestEntityTooLarge, "package_too_large"},
	{loadfile.ErrUnrepresentable, http.StatusUnprocessableEntity, "invalid_package_profile"},
}

// FromStoreError maps the store's typed errors onto the wire envelope; an
// unrecognized error becomes an opaque 500 (message still surfaced — this
// is a single-user local daemon, not a hardened multi-tenant service).
func FromStoreError(err error) error {
	if conflict, ok := errors.AsType[*peoplestore.PersonFaceMergeConflictError](err); ok {
		out := NewError(http.StatusConflict, "person_merge_conflict", conflict.Error())
		for _, face := range conflict.Faces {
			out.FaceIDs = append(out.FaceIDs, face.FaceID)
			out.FaceVersionIDs = append(out.FaceVersionIDs, face.ContentVersionID)
		}
		out.HiddenFaceConflict = conflict.HiddenConflict
		out.More = conflict.More
		out.InaccessibleFaceConflict = conflict.InaccessibleConflict
		return out
	}
	if err == nil {
		return nil
	}
	if errors.Is(err, bundle.ErrRetained) {
		return NewError(http.StatusConflict, "export_retained", err.Error())
	}
	var exhausted *packstore.ExhaustedError
	if errors.As(err, &exhausted) && exhausted.Headline != nil {
		for _, m := range storeErrCodes {
			if errors.Is(exhausted.Headline, m.target) {
				return NewError(m.status, m.code, err.Error())
			}
		}
	}
	for _, m := range storeErrCodes {
		if errors.Is(err, m.target) {
			return NewError(m.status, m.code, err.Error())
		}
	}
	return NewError(http.StatusInternalServerError, "internal", err.Error())
}

// blobOpenError answers a failed blob open with its storage problem, such as a
// disconnected store. A failure the API cannot name keeps the route's own code
// and detail. A missing or damaged file says what to do next.
func blobOpenError(err error, code, detail string) *Error {
	if mapped, ok := errors.AsType[*Error](FromStoreError(err)); ok && mapped.Code != "internal" {
		switch mapped.Code {
		case "content_missing":
			mapped.Detail += " (if its drive is connected, run docbank vault verify)"
		case "content_corrupt":
			mapped.Detail += " (run docbank vault verify)"
		}
		return mapped
	}
	return NewError(http.StatusInternalServerError, code, detail)
}

// FromMaintenanceError preserves the commit boundary of a deferred physical
// pack retirement. Repack catalog changes are already authoritative; a later
// pack pass reconciles the now-orphaned source file after external locks clear.
func FromMaintenanceError(err error) error {
	if errors.Is(err, packstore.ErrPackRetirementDeferred) {
		return NewError(http.StatusServiceUnavailable, "pack_retirement_deferred", fmt.Sprintf(
			"pack replacement committed, but source-file cleanup was deferred; release external file locks, "+
				"then run docbank storage pack to reconcile orphan packs: %v", err))
	}
	return FromStoreError(err)
}
