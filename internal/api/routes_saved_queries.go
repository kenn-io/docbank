package api

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"net/http"
	"strconv"

	"github.com/danielgtaylor/huma/v2"

	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/query"
	"go.kenn.io/docbank/internal/querystore"
)

type savedQueryOutput struct {
	ETag string `header:"ETag"`
	Body SavedQuery
}

type savedQueryPageOutput struct{ Body SavedQueryPage }

type optionalSavedQueryString struct {
	Set   bool
	Value string
}

func (o *optionalSavedQueryString) UnmarshalJSON(raw []byte) error {
	if bytes.Equal(raw, []byte("null")) {
		return errors.New("saved query patch fields cannot be null")
	}
	o.Set = true
	return json.Unmarshal(raw, &o.Value)
}

func (optionalSavedQueryString) Schema(_ huma.Registry) *huma.Schema {
	return &huma.Schema{Type: huma.TypeString}
}

type optionalSavedQueryPayload struct {
	Set   bool
	Value SavedQueryPayload
}

func (o *optionalSavedQueryPayload) UnmarshalJSON(raw []byte) error {
	if bytes.Equal(raw, []byte("null")) {
		return errors.New("saved query payload cannot be null")
	}
	var value SavedQueryPayload
	if err := value.UnmarshalJSON(raw); err != nil {
		return err
	}
	o.Set = true
	o.Value = value
	return nil
}

func (optionalSavedQueryPayload) Schema(r huma.Registry) *huma.Schema {
	return SavedQueryPayload{}.Schema(r)
}

func pinSavedQueryTimezone(payload []byte, defaultZone string) ([]byte, error) {
	value, err := query.Parse(payload)
	if err != nil {
		return nil, err
	}
	if query.UsesDocumentDate(value) && value.Timezone == nil {
		value.Timezone = &defaultZone
		return query.Canonical(value)
	}
	return payload, nil
}

func registerSavedQueryRoutes(api huma.API, d Deps, g *gate, snapshots *querystore.QuerySnapshotService) {
	huma.Register(api, huma.Operation{
		OperationID: "listSavedQueries", Method: http.MethodGet, Path: "/api/v1/saved-queries",
		Summary: "List saved query and highlight definitions by name",
	}, func(ctx context.Context, in *struct {
		Kind   string `query:"kind" enum:"query,highlight_set"`
		Photos bool   `query:"photos" doc:"Only definitions explicitly scoped to photos or videos"`
		Limit  int    `query:"limit" default:"100" minimum:"1" maximum:"1000"`
		Offset int    `query:"offset" default:"0" minimum:"0"`
	}) (*savedQueryPageOutput, error) {
		var items []querystore.SavedQuery
		var total int
		var err error
		if in.Photos {
			if in.Kind == querystore.SavedQueryKindHighlightSet {
				return nil, NewError(http.StatusUnprocessableEntity, "validation", "photo scope requires query definitions")
			}
			items, total, err = d.Store.PhotoSavedQueries(ctx, in.Limit, in.Offset)
		} else {
			items, total, err = d.Store.SavedQueries(ctx, in.Kind, in.Limit, in.Offset)
		}
		if err != nil {
			return nil, FromStoreError(err)
		}
		out := &savedQueryPageOutput{Body: SavedQueryPage{
			Items: []SavedQuery{}, Total: total, Limit: in.Limit, Offset: in.Offset,
		}}
		for _, item := range items {
			out.Body.Items = append(out.Body.Items, fromStoreSavedQuery(item))
		}
		return out, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "createSavedQuery", Method: http.MethodPost, Path: "/api/v1/saved-queries",
		Summary:       "Save one complete query or literal highlight set",
		Description:   "Stores intent only. This endpoint does not execute searches or highlight documents.",
		DefaultStatus: http.StatusCreated,
		MaxBodyBytes:  maxSavedQueryRequestBytes,
	}, func(ctx context.Context, in *struct {
		Body SavedQueryCreateRequest
	}) (*savedQueryOutput, error) {
		if in.Body.Kind == querystore.SavedQueryKindQuery {
			payload, err := pinSavedQueryTimezone(in.Body.Payload, querystore.QueryDefaultZone(ctx))
			if err != nil {
				if problem := dateQueryError(err); problem != nil {
					return nil, problem
				}
				return nil, NewError(http.StatusUnprocessableEntity, "invalid_saved_query", err.Error())
			}
			in.Body.Payload = payload
		}
		var out *savedQueryOutput
		err := g.mutate(ctx, func() error {
			saved, err := d.Store.CreateSavedQuery(
				ctx, in.Body.Name, in.Body.Description, in.Body.Kind, in.Body.Payload,
			)
			if err != nil {
				return FromStoreError(err)
			}
			out = savedQueryResult(saved)
			return nil
		})
		return out, err
	})

	huma.Register(api, huma.Operation{
		OperationID: "getSavedQuery", Method: http.MethodGet,
		Path:    "/api/v1/saved-queries/{saved_query_id}",
		Summary: "Inspect one saved definition by stable ID",
	}, func(ctx context.Context, in *struct {
		SavedQueryID string `path:"saved_query_id"`
	}) (*savedQueryOutput, error) {
		saved, err := d.Store.SavedQueryByID(ctx, in.SavedQueryID)
		if err != nil {
			return nil, FromStoreError(err)
		}
		return savedQueryResult(saved), nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "updateSavedQuery", Method: http.MethodPatch,
		Path:         "/api/v1/saved-queries/{saved_query_id}",
		Summary:      "Edit a saved definition under its current revision",
		MaxBodyBytes: maxSavedQueryRequestBytes,
	}, func(ctx context.Context, in *struct {
		SavedQueryID string `path:"saved_query_id"`
		IfMatch      string `header:"If-Match"`
		Body         struct {
			Name        optionalSavedQueryString  `json:"name,omitzero" doc:"Normalized to NFC; must contain 1 to 256 UTF-8 bytes after NFC normalization."`
			Description optionalSavedQueryString  `json:"description,omitzero"`
			Payload     optionalSavedQueryPayload `json:"payload,omitzero"`
		}
	}) (*savedQueryOutput, error) {
		revision, err := parseIfMatch(in.IfMatch)
		if err != nil {
			return nil, err
		}
		if !in.Body.Name.Set && !in.Body.Description.Set && !in.Body.Payload.Set {
			return nil, NewError(http.StatusUnprocessableEntity, "invalid_saved_query",
				"saved query patch must set name, description, and/or payload")
		}
		patch := querystore.SavedQueryPatch{}
		if in.Body.Name.Set {
			patch.Name = &in.Body.Name.Value
		}
		if in.Body.Description.Set {
			patch.Description = &in.Body.Description.Value
		}
		if in.Body.Payload.Set {
			payload := []byte(in.Body.Payload.Value)
			saved, err := d.Store.SavedQueryByID(ctx, in.SavedQueryID)
			if err != nil {
				return nil, FromStoreError(err)
			}
			if saved.Kind == querystore.SavedQueryKindQuery {
				zone := querystore.QueryDefaultZone(ctx)
				previous, parseErr := query.Parse(saved.Payload)
				if parseErr != nil {
					return nil, NewError(http.StatusInternalServerError, "internal", "Could not read saved query")
				}
				if query.UsesDocumentDate(previous) && previous.Timezone != nil {
					zone = *previous.Timezone
				}
				payload, err = pinSavedQueryTimezone(payload, zone)
				if err != nil {
					if problem := dateQueryError(err); problem != nil {
						return nil, problem
					}
					return nil, NewError(http.StatusUnprocessableEntity, "invalid_saved_query", err.Error())
				}
			}
			patch.Payload = &payload
		}
		var out *savedQueryOutput
		err = g.mutate(ctx, func() error {
			saved, err := d.Store.UpdateSavedQuery(ctx, in.SavedQueryID, revision, patch)
			if err != nil {
				return FromStoreError(err)
			}
			out = savedQueryResult(saved)
			return nil
		})
		return out, err
	})

	huma.Register(api, huma.Operation{
		OperationID: "deleteSavedQuery", Method: http.MethodDelete,
		Path:    "/api/v1/saved-queries/{saved_query_id}",
		Summary: "Delete a saved definition under its current revision",
	}, func(ctx context.Context, in *struct {
		SavedQueryID string `path:"saved_query_id"`
		IfMatch      string `header:"If-Match"`
	}) (*savedQueryOutput, error) {
		revision, err := parseIfMatch(in.IfMatch)
		if err != nil {
			return nil, err
		}
		var out *savedQueryOutput
		err = g.mutate(ctx, func() error {
			saved, err := d.Store.DeleteSavedQuery(ctx, in.SavedQueryID, revision)
			if err != nil {
				return FromStoreError(err)
			}
			out = savedQueryResult(saved)
			return nil
		})
		return out, err
	})

	registerSavedQueryRunRoute(api, d, g, snapshots)
}

func registerSavedQueryRunRoute(
	api huma.API, d Deps, g *gate, snapshots *querystore.QuerySnapshotService,
) {
	huma.Register(api, huma.Operation{
		OperationID: "runSavedQuery", Method: http.MethodPost,
		Path:         "/api/v1/saved-queries/{saved_query_id}/runs",
		Summary:      "Run one revision-fenced saved query and retain its receipt",
		MaxBodyBytes: 32 << 10,
	}, func(ctx context.Context, in *struct {
		SavedQueryID string `path:"saved_query_id"`
		IfMatch      string `header:"If-Match"`
		Body         SavedQueryRunRequest
	}) (*struct{ Body SavedQueryRunResult }, error) {
		ctx = browserRoleSearchScope(ctx)
		ctx = querystore.WithSafeDocumentDateSearch(ctx)
		revision, err := parseIfMatch(in.IfMatch)
		if err != nil {
			return nil, err
		}
		owner, ok := workspaceSnapshotOwner(ctx)
		if !ok {
			return nil, NewError(http.StatusUnauthorized, "unauthorized", "authenticated snapshot owner is missing")
		}
		if !in.Body.Photos && in.Body.ReplacesSnapshotID != "" {
			return nil, NewError(http.StatusUnprocessableEntity, "validation", "replacement handles require photos")
		}
		coverage, err := workspaceQueryCoverage(d, in.Body.Photos, in.Body.Profile)
		if err != nil {
			return nil, err
		}
		if snapshots == nil {
			return nil, NewError(http.StatusServiceUnavailable, "workspace_unavailable", "workspace query snapshots are unavailable")
		}
		request := querystore.SnapshotRequest{ReplacesSnapshotID: in.Body.ReplacesSnapshotID, Photos: in.Body.Photos, Coverage: coverage, PageSize: in.Body.PageSize, Facets: in.Body.Facets}
		if request.Photos {
			saved, err := d.Store.SavedQueryByID(ctx, in.SavedQueryID)
			if err != nil {
				return nil, workspaceQueryError(err)
			}
			if saved.Revision != revision {
				return nil, workspaceQueryError(corestore.ErrStaleRevision)
			}
			value, err := query.Parse(saved.Payload)
			if err != nil {
				return nil, workspaceQueryError(err)
			}
			request.Query = value
			value = photoRankingQuery(value)
			if value.Mode != query.ModeLexical {
				request.RankPhotos = func(buildCtx context.Context) (photostore.PhotoRanking, error) {
					return photoQueryRanking(buildCtx, d, photoRankingRequest(value, false, coverage))
				}
			}
		}
		run, page, err := snapshots.RunSaved(ctx, owner, in.SavedQueryID, revision, request, g.mutate)
		if err != nil {
			return nil, workspaceQueryError(err)
		}
		response, err := fromStoreWorkspacePage(page)
		if err != nil {
			return nil, NewError(http.StatusInternalServerError, "internal", "could not encode saved query run")
		}
		result := SavedQueryRunResult{Run: fromStoreSavedQueryRun(run), Snapshot: response}
		return &struct{ Body SavedQueryRunResult }{Body: result}, nil
	})
}

func savedQueryResult(saved querystore.SavedQuery) *savedQueryOutput {
	return &savedQueryOutput{
		ETag: strconv.Quote(strconv.FormatInt(saved.Revision, 10)),
		Body: fromStoreSavedQuery(saved),
	}
}

func fromStoreSavedQuery(saved querystore.SavedQuery) SavedQuery {
	return SavedQuery{
		ID: saved.ID, Name: saved.Name, Description: saved.Description, Kind: saved.Kind,
		Payload: SavedQueryPayload(bytes.Clone(saved.Payload)), Fingerprint: saved.Fingerprint,
		Revision: saved.Revision, CreatedAt: saved.CreatedAt, UpdatedAt: saved.UpdatedAt,
	}
}
