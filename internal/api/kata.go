package api

import (
	"context"
	"encoding/json/v2"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/kataevidence"
	"go.kenn.io/kit/packstore"
)

const (
	kataCitePath    = "/api/v1/kata/cite"
	kataContextPath = "/api/v1/kata/context"
)

func kataService(d Deps, g *OperationGate) (kataevidence.Service, error) {
	cfg, err := d.Cfg.Integrations.Kata.Resolve(d.VaultRoot)
	if err != nil {
		return kataevidence.Service{}, NewError(503, "kata_unconfigured", err.Error()+"; restart the daemon after changing [integrations.kata]")
	}
	return kataevidence.Service{Kata: kataevidence.NewClient(cfg), Archive: kataArchive{deps: d, gate: g, originals: make(map[kataOriginalKey]kataOriginal)}}, nil
}

func registerKataRoutes(api huma.API, d Deps, g *OperationGate) {
	type citeOutput struct {
		CacheControl string `header:"Cache-Control"`
		Body         kataevidence.Issue
	}
	huma.Register(api, huma.Operation{OperationID: "citeKataEvidence", Method: http.MethodPost, Path: kataCitePath,
		Summary: "Quote a verified document passage into a new or existing Kata issue", MaxBodyBytes: 32 << 10,
		Errors: []int{400, 401, 403, 404, 409, 413, 422, 502, 503, 504}}, func(ctx context.Context, in *struct {
		Body    kataevidence.CiteRequest
		RawBody []byte
	}) (*citeOutput, error) {
		var request kataevidence.CiteRequest
		if json.Unmarshal(in.RawBody, &request, json.RejectUnknownMembers(true)) != nil {
			return nil, kataProblem(kataevidence.ErrInvalid, true)
		}
		if err := clearRequestReadDeadline(ctx); err != nil {
			return nil, NewError(
				http.StatusInternalServerError,
				"kata_request_setup_failed",
				"Kata evidence request could not be prepared",
			)
		}
		service, err := kataService(d, g)
		if err != nil {
			return nil, err
		}
		ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
		defer cancel()
		issue, err := service.Cite(ctx, request)
		if err != nil {
			return nil, kataProblem(err, true)
		}
		return &citeOutput{CacheControl: "no-store", Body: issue}, nil
	})
	type contextOutput struct {
		CacheControl string `header:"Cache-Control"`
		Body         kataevidence.Context
	}
	huma.Register(api, huma.Operation{OperationID: "getKataContext", Method: http.MethodPost, Path: kataContextPath,
		Summary: "Read Docbank evidence and its current state from a Kata issue", MaxBodyBytes: 4096,
		Errors: []int{400, 401, 403, 404, 409, 413, 422, 502, 503, 504}}, func(ctx context.Context, in *struct {
		Body    kataevidence.ContextRequest
		RawBody []byte
	}) (*contextOutput, error) {
		var request kataevidence.ContextRequest
		if json.Unmarshal(in.RawBody, &request, json.RejectUnknownMembers(true)) != nil {
			return nil, kataProblem(kataevidence.ErrInvalid, false)
		}
		if err := clearRequestReadDeadline(ctx); err != nil {
			return nil, NewError(
				http.StatusInternalServerError,
				"kata_request_setup_failed",
				"Kata evidence request could not be prepared",
			)
		}
		service, err := kataService(d, g)
		if err != nil {
			return nil, err
		}
		ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
		defer cancel()
		page, err := service.Context(ctx, request)
		if err != nil {
			return nil, kataProblem(err, false)
		}
		return &contextOutput{CacheControl: "no-store", Body: page}, nil
	})
	// jsontext.Value carries arbitrary JSON, rather than base64-encoded bytes.
	api.OpenAPI().Components.Schemas.Map()["Issue"].Properties["metadata"].AdditionalProperties = &huma.Schema{}
}

// kataProblem adds advice about repeating a request only when it writes.
func kataProblem(err error, writes bool) error {
	advise := func(message, advice string) string {
		if writes {
			return message + "; " + advice
		}
		return message
	}
	failure, fromKata := errors.AsType[*kataevidence.ClientError](err)
	if fromKata {
		switch code := failure.Code; {
		case code == "token_invalid":
			return NewError(403, "kata_token_invalid", "Kata token was rejected; configure Kata with that token")
		case code == "idempotency_deleted":
			return NewError(409, "kata_idempotency_deleted", "Kata issue was deleted; restore the issue or use a new idempotency key")
		case failure.Status == http.StatusUnauthorized:
			return NewError(401, "kata_unauthorized", "Kata rejected the configured credential; update the Kata connection")
		case failure.Status == http.StatusForbidden:
			return NewError(403, "kata_forbidden", "Kata denied permission for this operation")
		case failure.Status == http.StatusNotFound:
			return NewError(404, "kata_issue_unavailable", "Kata issue or project is unavailable")
		case code == "incompatible_api":
			return NewError(503, "kata_incompatible", failure.Error())
		case code == "wrong_project":
			return NewError(422, "invalid_kata_evidence", "Kata issue "+failure.Ref+" is in a project that is not allowed for writes. Use default_project or add the project to allowed_projects.")
		case code == "invalid_reference", code == "project_unavailable":
			return NewError(422, "invalid_kata_evidence", "Kata issue reference is invalid or unavailable")
		case failure.Status == 400, failure.Status == 413, failure.Status == 422:
			return NewError(failure.Status, "invalid_kata_evidence", "Kata rejected the evidence request: "+failure.Error())
		}
		slog.Warn("Kata request failed", "status", failure.Status, "code", failure.Code)
	}
	switch {
	case errors.Is(err, packstore.ErrPhysicalMissing):
		return FromStoreError(err)
	case errors.Is(err, document.ErrInvalidTextCitation):
		return NewError(422, "invalid_kata_evidence", "citation is invalid")
	case errors.Is(err, kataevidence.ErrIdempotencyConflict):
		return NewError(409, "kata_idempotency_conflict", err.Error())
	case errors.Is(err, document.ErrInvalidCitationRange):
		return NewError(422, "invalid_kata_evidence", "end_rune or start_rune is outside the selected text")
	case errors.Is(err, kataevidence.ErrInvalid):
		return NewError(422, "invalid_kata_evidence", err.Error())
	case errors.Is(err, kataevidence.ErrChanged), errors.Is(err, kataevidence.ErrConflict):
		return NewError(409, "kata_evidence_changed", err.Error())
	case errors.Is(err, kataevidence.ErrUnavailable), errors.Is(err, corestore.ErrNotFound), errors.Is(err, document.ErrCitationUnavailable):
		return NewError(404, "kata_evidence_unavailable", "selected document passage is unavailable")
	case errors.Is(err, kataevidence.ErrEntryLimit):
		return NewError(409, "kata_evidence_limit", err.Error())
	case errors.Is(err, kataevidence.ErrUnsupported), errors.Is(err, kataevidence.ErrUnsupportedSource):
		return NewError(409, "kata_evidence_unsupported", err.Error())
	case errors.Is(err, document.ErrCitationIntegrity):
		return NewError(500, "kata_evidence_integrity", "stored document failed verification")
	case fromKata && failure.Code == "unreachable":
		return NewError(502, "kata_request_failed", advise("Kata could not be reached at the configured address; check that Kata is running and check the [integrations.kata] endpoint",
			"then retry creates with the same key and appends with the same selection"))
	case errors.Is(err, context.DeadlineExceeded):
		return NewError(504, "kata_timeout", advise("Kata evidence operation timed out", "retry creates with the same key"))
	default:
		if !fromKata {
			// Local vault failures keep their storage classification.
			return FromStoreError(err)
		}
		return NewError(502, "kata_request_failed", advise("Kata evidence operation failed", "retry creates with the same key and appends with the same selection"))
	}
}
