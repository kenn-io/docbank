package api

import (
	"context"
	"errors"
	"net/http"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/docbank/internal/photostore"
)

func registerPhotoSuggestionRoutes(api huma.API, d Deps, g *gate) {
	huma.Register(api, huma.Operation{OperationID: "respondPhotoSuggestion", Method: http.MethodPost, Path: "/api/v1/photos/suggestions/{suggestion_id}/response", Summary: "Accept selected fields or dismiss a photo proposal"}, func(ctx context.Context, in *struct {
		SuggestionID string `path:"suggestion_id" format:"uuid"`
		Body         photostore.PhotoSuggestionResponse
	}) (*struct{ Body photostore.PhotoSuggestion }, error) {
		var result photostore.PhotoSuggestion
		err := g.mutate(ctx, func() error {
			var err error
			result, err = d.Store.RespondPhotoSuggestion(ctx, in.SuggestionID, in.Body)
			if errors.Is(err, photostore.ErrPhotoSuggestionConflict) {
				return huma.Error409Conflict(err.Error())
			}
			return FromStoreError(err)
		})
		return &struct{ Body photostore.PhotoSuggestion }{result}, err
	})
}
