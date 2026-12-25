package api

import (
	"context"
	"errors"
	"net/http"

	"github.com/danielgtaylor/huma/v2"

	"go.kenn.io/docbank/internal/query"
	"go.kenn.io/docbank/internal/store"
)

func registerWorkspaceQueryRoutes(api huma.API, d Deps, service *store.QuerySnapshotService) {
	huma.Register(api, huma.Operation{
		OperationID: "createWorkspaceQuery", Method: http.MethodPost,
		Path: "/api/v1/workspace/queries", Summary: "Create an exact bounded query snapshot",
		MaxBodyBytes: maxWorkspaceQueryRequestBytes,
	}, func(ctx context.Context, in *struct{ Body WorkspaceQueryCreateRequest }) (*struct{ Body WorkspaceQueryResponse }, error) {
		ctx = browserRoleSearchScope(ctx)
		if in.Body.Disclosure == "full" {
			if ctx.Value(authenticationContextKey{}) != "master" {
				return nil, NewError(http.StatusForbidden, "forbidden", "full disclosure requires an API key")
			}
		} else {
			ctx = store.WithSafeDocumentDateSearch(ctx)
		}
		owner, ok := workspaceSnapshotOwner(ctx)
		if !ok {
			return nil, NewError(http.StatusUnauthorized, "unauthorized", "authenticated snapshot owner is missing")
		}
		value, err := parseWorkspaceQuery(in.Body.Query)
		if err != nil {
			return nil, err
		}
		coverage, err := workspaceQueryCoverage(d, in.Body.Photos, in.Body.Profile)
		if err != nil {
			return nil, err
		}
		if service == nil {
			return nil, NewError(http.StatusServiceUnavailable, "workspace_unavailable", "workspace query snapshots are unavailable")
		}
		page, err := service.Create(ctx, owner, store.SnapshotRequest{
			Photos: in.Body.Photos, Query: value, Coverage: coverage, PageSize: in.Body.PageSize, Facets: in.Body.Facets,
		})
		if err != nil {
			return nil, workspaceQueryError(err)
		}
		response, err := workspaceResponse(d, page)
		if err != nil {
			return nil, NewError(http.StatusInternalServerError, "internal", "could not encode workspace query")
		}
		return &struct{ Body WorkspaceQueryResponse }{Body: response}, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "readWorkspaceQueryPage", Method: http.MethodPost,
		Path: "/api/v1/workspace/queries/{id}/pages", Summary: "Read one exact snapshot page",
		MaxBodyBytes: 4 << 10,
	}, func(ctx context.Context, in *struct {
		ID   string `path:"id"`
		Body WorkspaceQueryPageRequest
	}) (*struct{ Body WorkspaceQueryResponse }, error) {
		owner, ok := workspaceSnapshotOwner(ctx)
		if !ok {
			return nil, NewError(http.StatusUnauthorized, "unauthorized", "authenticated snapshot owner is missing")
		}
		if service == nil {
			return nil, NewError(http.StatusServiceUnavailable, "workspace_unavailable", "workspace query snapshots are unavailable")
		}
		page, err := service.Page(ctx, owner, in.ID, in.Body.Cursor)
		if err != nil {
			return nil, workspaceQueryError(err)
		}
		response, err := workspaceResponse(d, page)
		if err != nil {
			return nil, NewError(http.StatusInternalServerError, "internal", "could not encode workspace query page")
		}
		return &struct{ Body WorkspaceQueryResponse }{Body: response}, nil
	})
}

// workspaceResponse also tells a reader when the Text tab, naming no profile, reads
// with another one than the list measured coverage with. A tab that would have to
// ask for a profile keeps the list's.
func workspaceResponse(d Deps, page store.SnapshotPage) (WorkspaceQueryResponse, error) {
	response, err := fromStoreWorkspacePage(page)
	if err != nil || page.Coverage.Configuration == "unconfigured" {
		return response, err
	}
	text, err := selectCollectionProfile(d, "", true)
	response.Coverage.TextDefaultDiffers = text.Coverage.ProfileFingerprint != "" && text.Coverage != page.Coverage
	return response, err
}

func workspaceQueryCoverage(d Deps, photos bool, profile string) (store.CoverageSelection, error) {
	if photos && profile == "" {
		return store.CoverageSelection{Configuration: "unconfigured"}, nil
	}
	selection, err := selectCoverageProfile(d, profile, true)
	return selection.Coverage, err
}

func parseWorkspaceQuery(raw QueryPayload) (query.Query, error) {
	value, err := query.Parse(raw)
	if err == nil {
		return value, nil
	}
	if problem := dateQueryError(err); problem != nil {
		return query.Query{}, problem
	}
	return query.Query{}, NewError(http.StatusUnprocessableEntity, "invalid_query", err.Error())
}

func queryExpressionError(positioned *query.ExpressionError) *Error {
	code := "invalid_query"
	if errors.Is(positioned, query.ErrUnknownReference) {
		code = "unknown_query_reference"
	}
	problem := NewError(http.StatusUnprocessableEntity, code, positioned.Message)
	if positioned.Offset != 0 || positioned.End != 0 {
		problem.Position = &ErrorPosition{Offset: positioned.Offset, End: positioned.End}
	}
	return problem
}

func workspaceQueryError(err error) error {
	if problem := dateQueryError(err); problem != nil {
		return problem
	}
	if problem, ok := errors.AsType[*Error](err); ok {
		return problem
	}
	if positioned, ok := errors.AsType[*query.ExpressionError](err); ok {
		return queryExpressionError(positioned)
	}
	switch {
	case errors.Is(err, store.ErrInvalidSnapshotRequest):
		return NewError(http.StatusUnprocessableEntity, "validation", err.Error())
	case errors.Is(err, store.ErrSnapshotGone):
		return NewError(http.StatusGone, "snapshot_gone", "query snapshot is missing, expired, or revoked")
	case errors.Is(err, store.ErrSnapshotMemberHash):
		return NewError(http.StatusBadRequest, "snapshot_member_hash", "query snapshot member hash does not match")
	case errors.Is(err, store.ErrPhotoSnapshotMemberNotInLibrary):
		return NewError(http.StatusPreconditionFailed, "photo_snapshot_member_not_in_library", "a frozen photo is no longer in Library")
	case errors.Is(err, store.ErrSnapshotCursor):
		return NewError(http.StatusBadRequest, "invalid_cursor", "query snapshot cursor is invalid")
	case errors.Is(err, store.ErrSnapshotAdmission):
		return NewError(http.StatusTooManyRequests, "snapshot_capacity", "query snapshot cache capacity is unavailable")
	case errors.Is(err, store.ErrSnapshotBusy):
		return NewError(http.StatusTooManyRequests, "snapshot_busy", "query snapshot builders are busy")
	case errors.Is(err, store.ErrQuerySnapshotTooLarge):
		return NewError(http.StatusRequestEntityTooLarge, "snapshot_too_large", "query snapshot exceeds its bounded size")
	case errors.Is(err, store.ErrInvalidCoverageSelection):
		return NewError(http.StatusUnprocessableEntity, "invalid_profile", err.Error())
	case errors.Is(err, store.ErrInvalidSavedQueryRun):
		return NewError(http.StatusUnprocessableEntity, "invalid_saved_query_run", err.Error())
	case errors.Is(err, context.DeadlineExceeded):
		return NewError(http.StatusServiceUnavailable, "snapshot_unavailable", "query snapshot did not finish within its resource budget")
	case errors.Is(err, context.Canceled):
		return NewError(http.StatusServiceUnavailable, "snapshot_unavailable", "query snapshot build was canceled")
	default:
		return FromStoreError(err)
	}
}
