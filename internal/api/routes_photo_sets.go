package api

import (
	"context"
	"net/http"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processing"
	"go.kenn.io/docbank/internal/querystore"
)

func registerPhotoSetRoutes(api huma.API, d Deps, g *gate, snapshots *querystore.QuerySnapshotService) {
	recipe, err := processing.VisualPreviewRecipeForSize("grid")
	if err != nil {
		panic(err)
	}
	_, fingerprint, err := document.MarshalVisualPreviewRecipeV1(recipe)
	if err != nil {
		panic(err)
	}
	huma.Register(api, huma.Operation{OperationID: "listPhotoAlbums", Method: http.MethodGet, Path: "/api/v1/photos/albums", Summary: "List albums with included counts and ready covers"}, func(ctx context.Context, _ *struct{}) (*struct{ Body []PhotoAlbumSummary }, error) {
		sets, err := d.Store.ListPhotoSets(ctx, fingerprint)
		if err != nil {
			return nil, FromStoreError(err)
		}
		out := make([]PhotoAlbumSummary, len(sets))
		for i, set := range sets {
			out[i] = fromStorePhotoAlbumSummary(set)
		}
		return &struct{ Body []PhotoAlbumSummary }{Body: out}, nil
	})
	huma.Register(api, huma.Operation{OperationID: "getPhotoAlbum", Method: http.MethodGet, Path: "/api/v1/photos/albums/{set_id}", Summary: "Inspect one album"}, func(ctx context.Context, in *struct {
		SetID string `path:"set_id"`
	}) (*struct {
		ETag string `header:"ETag"`
		Body PhotoAlbumSummary
	}, error) {
		set, err := d.Store.PhotoSet(ctx, in.SetID, fingerprint)
		if err != nil {
			return nil, FromStoreError(err)
		}
		return &struct {
			ETag string `header:"ETag"`
			Body PhotoAlbumSummary
		}{ETag: revisionETag(set.Revision), Body: fromStorePhotoAlbumSummary(set)}, nil
	})
	huma.Register(api, huma.Operation{OperationID: "createPhotoAlbum", Method: http.MethodPost, Path: "/api/v1/photos/albums", Summary: "Create an album, optionally from frozen photo results", DefaultStatus: http.StatusCreated}, func(ctx context.Context, in *struct{ Body CreatePhotoAlbumRequest }) (*photoAlbumOutput, error) {
		var set photostore.PhotoSet
		var err error
		if in.Body.SnapshotID != "" || in.Body.MemberHash != "" {
			if in.Body.SnapshotID == "" {
				return nil, NewError(http.StatusUnprocessableEntity, "invalid_photo_album", "snapshot_id is required with member_hash")
			}
			if in.Body.MemberHash == "" {
				return nil, NewError(http.StatusUnprocessableEntity, "invalid_photo_album", "member_hash is required with snapshot_id")
			}
			owner, ok := workspaceSnapshotOwner(ctx)
			if !ok {
				return nil, NewError(http.StatusUnauthorized, "unauthorized", "authenticated snapshot owner is missing")
			}
			if snapshots == nil {
				return nil, NewError(http.StatusServiceUnavailable, "workspace_unavailable", "workspace query snapshots are unavailable")
			}
			set, err = snapshots.CreatePhotoAlbum(ctx, owner, in.Body.SnapshotID, in.Body.MemberHash, in.Body.Name, g.mutate)
			if err != nil {
				return nil, workspaceQueryError(err)
			}
		} else {
			err = g.mutate(ctx, func() error { set, err = d.Store.CreatePhotoSet(ctx, in.Body.Name); return err })
			if err != nil {
				return nil, FromStoreError(err)
			}
		}
		return &photoAlbumOutput{ETag: revisionETag(set.Revision), Body: fromStorePhotoAlbum(set)}, nil
	})
	huma.Register(api, huma.Operation{OperationID: "updatePhotoAlbum", Method: http.MethodPut, Path: "/api/v1/photos/albums/{set_id}", Summary: "Rename or star an album"}, func(ctx context.Context, in *struct {
		SetID   string `path:"set_id"`
		IfMatch string `header:"If-Match"`
		Body    UpdatePhotoAlbumRequest
	}) (*photoAlbumOutput, error) {
		revision, err := parseIfMatch(in.IfMatch)
		if err != nil {
			return nil, err
		}
		var out *photoAlbumOutput
		err = g.mutate(ctx, func() error {
			set, err := d.Store.UpdatePhotoSet(ctx, in.SetID, revision, in.Body.Name, in.Body.Starred, nil)
			if err != nil {
				return FromStoreError(err)
			}
			out = &photoAlbumOutput{ETag: revisionETag(set.Revision), Body: fromStorePhotoAlbum(set)}
			return nil
		})
		return out, err
	})
	huma.Register(api, huma.Operation{OperationID: "setPhotoAlbumCover", Method: http.MethodPut, Path: "/api/v1/photos/albums/{set_id}/cover", Summary: "Choose or reset an album cover"}, func(ctx context.Context, in *struct {
		SetID   string `path:"set_id"`
		IfMatch string `header:"If-Match"`
		Body    PhotoAlbumCoverRequest
	}) (*photoAlbumOutput, error) {
		revision, err := parseIfMatch(in.IfMatch)
		if err != nil {
			return nil, err
		}
		var out *photoAlbumOutput
		err = g.mutate(ctx, func() error {
			set, err := d.Store.UpdatePhotoSet(ctx, in.SetID, revision, nil, nil, &in.Body.AssetID)
			if err != nil {
				return FromStoreError(err)
			}
			out = &photoAlbumOutput{ETag: revisionETag(set.Revision), Body: fromStorePhotoAlbum(set)}
			return nil
		})
		return out, err
	})
	huma.Register(api, huma.Operation{OperationID: "duplicatePhotoAlbum", Method: http.MethodPost, Path: "/api/v1/photos/albums/{set_id}/duplicate", Summary: "Duplicate an album and its member order"}, func(ctx context.Context, in *struct {
		SetID   string `path:"set_id"`
		IfMatch string `header:"If-Match"`
		Body    PhotoAlbumNameRequest
	}) (*photoAlbumOutput, error) {
		revision, err := parseIfMatch(in.IfMatch)
		if err != nil {
			return nil, err
		}
		var out *photoAlbumOutput
		err = g.mutate(ctx, func() error {
			set, err := d.Store.DuplicatePhotoSet(ctx, in.SetID, revision, in.Body.Name)
			if err != nil {
				return FromStoreError(err)
			}
			out = &photoAlbumOutput{ETag: revisionETag(set.Revision), Body: fromStorePhotoAlbum(set)}
			return nil
		})
		return out, err
	})
	huma.Register(api, huma.Operation{OperationID: "deletePhotoAlbum", Method: http.MethodDelete, Path: "/api/v1/photos/albums/{set_id}", Summary: "Delete an album and keep its photos"}, func(ctx context.Context, in *struct {
		SetID   string `path:"set_id"`
		IfMatch string `header:"If-Match"`
	}) (*photoAlbumOutput, error) {
		revision, err := parseIfMatch(in.IfMatch)
		if err != nil {
			return nil, err
		}
		var out *photoAlbumOutput
		err = g.mutate(ctx, func() error {
			set, err := d.Store.DeletePhotoSet(ctx, in.SetID, revision)
			if err != nil {
				return FromStoreError(err)
			}
			out = &photoAlbumOutput{ETag: revisionETag(set.Revision), Body: fromStorePhotoAlbum(set)}
			return nil
		})
		return out, err
	})
	registerPhotoAlbumMembersRoute(api, d, g, true)
	registerPhotoAlbumMembersRoute(api, d, g, false)
}

func registerPhotoAlbumMembersRoute(api huma.API, d Deps, g *gate, add bool) {
	operation := huma.Operation{OperationID: "addPhotoAlbumMembers", Method: http.MethodPost, Path: "/api/v1/photos/albums/{set_id}/members/add", Summary: "Add explicit photos or complete search results"}
	if !add {
		operation = huma.Operation{OperationID: "removePhotoAlbumMembers", Method: http.MethodPost, Path: "/api/v1/photos/albums/{set_id}/members/remove", Summary: "Remove explicit photos or complete search results"}
	}
	huma.Register(api, operation, func(ctx context.Context, in *struct {
		SetID   string `path:"set_id"`
		IfMatch string `header:"If-Match"`
		Body    PhotoAlbumMembersRequest
	}) (*photoAlbumOutput, error) {
		revision, err := parseIfMatch(in.IfMatch)
		if err != nil {
			return nil, err
		}
		selection := photostore.PhotoSetSelection{AssetIDs: in.Body.AssetIDs, Coverage: photostore.CoverageSelection{Configuration: in.Body.Coverage.Configuration, ProfileFingerprint: in.Body.Coverage.ProfileFingerprint}}
		if in.Body.Query != nil {
			value, err := parseWorkspaceQuery(*in.Body.Query)
			if err != nil {
				return nil, err
			}
			selection.Query = &value
		}
		var out *photoAlbumOutput
		err = g.mutate(ctx, func() error {
			set, err := d.Store.ChangePhotoSetMembers(ctx, in.SetID, revision, add, selection)
			if err != nil {
				return workspaceQueryError(err)
			}
			out = &photoAlbumOutput{ETag: revisionETag(set.Revision), Body: fromStorePhotoAlbum(set)}
			return nil
		})
		return out, err
	})
}
