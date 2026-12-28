package api

import (
	"context"
	"net/http"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
)

type PhotoCheckoutCreateRequest struct {
	Selection   photostore.PhotoCheckoutSelection `json:"selection"`
	Destination string                            `json:"destination" minLength:"1" maxLength:"4096"`
	ByteLimit   int64                             `json:"byte_limit" minimum:"0"`
}

type PhotoCheckoutCreateResult struct {
	Checkout  photostore.PhotoCheckout `json:"checkout"`
	Operation StorageOperation         `json:"operation"`
}

type PhotoCheckoutList struct {
	Items []photostore.PhotoCheckout `json:"items"`
}

type PhotoCheckoutStatus = photostore.PhotoCheckoutStatus

type PhotoCheckoutRebindRequest struct {
	Destination string `json:"destination" minLength:"1" maxLength:"4096"`
}

func NewPhotoCheckoutService(d Deps) PhotoCheckoutService {
	s := PhotoCheckoutService{Store: d.Store, Blobs: d.Blobs, VaultRoot: d.VaultRoot, Config: d.Cfg}
	if d.Gate != nil {
		s.Mutate = d.Gate.MutateContext
	}
	if d.Tracker != nil {
		s.ActivityBegin = d.Tracker.Begin
		s.ActivityEnd = d.Tracker.End
	}
	return s
}

func registerPhotoCheckoutRoutes(api huma.API, d Deps, g *gate) {
	d.Gate = g
	service := NewPhotoCheckoutService(d)
	huma.Register(api, huma.Operation{OperationID: "estimatePhotoCheckout", Method: http.MethodPost, Path: "/api/v1/photos/checkouts/estimate", Summary: "Estimate writable photo copies"}, func(ctx context.Context, in *struct {
		Body photostore.PhotoCheckoutSelection
	}) (*struct {
		Body photostore.PhotoCheckoutEstimate
	}, error) {
		out, err := d.Store.EstimatePhotoCheckout(ctx, in.Body)
		if err != nil {
			return nil, FromStoreError(err)
		}
		return &struct {
			Body photostore.PhotoCheckoutEstimate
		}{out}, nil
	})
	huma.Register(api, huma.Operation{OperationID: "createPhotoCheckout", Method: http.MethodPost, Path: "/api/v1/photos/checkouts", Summary: "Create verified writable photo copies in an empty daemon-host folder", DefaultStatus: http.StatusAccepted}, func(ctx context.Context, in *struct{ Body PhotoCheckoutCreateRequest }) (*struct{ Body PhotoCheckoutCreateResult }, error) {
		if d.Jobs == nil {
			return nil, NewError(http.StatusServiceUnavailable, "photo_checkout_unavailable", "background job supervisor is unavailable")
		}
		c, op, _, root, err := service.Prepare(ctx, in.Body.Selection, in.Body.Destination, in.Body.ByteLimit)
		if err != nil {
			return nil, FromStoreError(err)
		}
		if err := service.Start(ctx, d.Jobs, c, root); err != nil {
			d.Logger.Error("start queued photo checkout", "operation_id", op.ID, "error", err)
			return nil, FromStoreError(err)
		}
		return &struct{ Body PhotoCheckoutCreateResult }{PhotoCheckoutCreateResult{Checkout: c, Operation: storageOperationAPI(op)}}, nil
	})
	huma.Register(api, huma.Operation{OperationID: "listPhotoCheckouts", Method: http.MethodGet, Path: "/api/v1/photos/checkouts", Summary: "List photo checkouts"}, func(ctx context.Context, _ *struct{}) (*struct{ Body PhotoCheckoutList }, error) {
		items, err := d.Store.ListPhotoCheckouts(ctx)
		if err != nil {
			return nil, FromStoreError(err)
		}
		return &struct{ Body PhotoCheckoutList }{PhotoCheckoutList{Items: items}}, nil
	})
	huma.Register(api, huma.Operation{OperationID: "getPhotoCheckout", Method: http.MethodGet, Path: "/api/v1/photos/checkouts/{id}", Summary: "Inspect photo checkout progress"}, func(ctx context.Context, in *struct {
		ID    string `path:"id" format:"uuid"`
		After string `query:"after" format:"uuid"`
		Limit int    `query:"limit" default:"100" minimum:"1" maximum:"250"`
	}) (*struct{ Body PhotoCheckoutStatus }, error) {
		status, err := d.Store.PhotoCheckoutStatus(ctx, in.ID, in.After, in.Limit)
		if err != nil {
			return nil, FromStoreError(err)
		}
		return &struct{ Body PhotoCheckoutStatus }{status}, nil
	})
	start := func(ctx context.Context, id, kind, destination string) (*struct{ Body PhotoCheckoutCreateResult }, error) {
		if d.Jobs == nil {
			return nil, NewError(http.StatusServiceUnavailable, "photo_checkout_unavailable", "background job supervisor is unavailable")
		}
		c, op, err := service.PrepareOperation(ctx, id, kind, destination)
		if err != nil {
			return nil, FromStoreError(err)
		}
		if err := service.StartOperation(ctx, d.Jobs, c); err != nil {
			message := "start checkout verification"
			if kind == processingstore.StorageOperationKindPhotoCheckoutCommit {
				message = "start queued checkout commit"
			}
			d.Logger.Error(message, "operation_id", op.ID, "error", err)
			return nil, FromStoreError(err)
		}
		return &struct{ Body PhotoCheckoutCreateResult }{PhotoCheckoutCreateResult{Checkout: c, Operation: storageOperationAPI(op)}}, nil
	}
	huma.Register(api, huma.Operation{OperationID: "scanPhotoCheckout", Method: http.MethodPost, Path: "/api/v1/photos/checkouts/{id}/scan", Summary: "Inspect checkout edits", DefaultStatus: http.StatusAccepted}, func(ctx context.Context, in *struct {
		ID string `path:"id" format:"uuid"`
	}) (*struct{ Body PhotoCheckoutCreateResult }, error) {
		return start(ctx, in.ID, processingstore.StorageOperationKindPhotoCheckoutScan, "")
	})
	huma.Register(api, huma.Operation{OperationID: "rebindPhotoCheckout", Method: http.MethodPost, Path: "/api/v1/photos/checkouts/{id}/rebind", Summary: "Verify a checkout folder", DefaultStatus: http.StatusAccepted}, func(ctx context.Context, in *struct {
		ID   string `path:"id" format:"uuid"`
		Body PhotoCheckoutRebindRequest
	}) (*struct{ Body PhotoCheckoutCreateResult }, error) {
		return start(ctx, in.ID, processingstore.StorageOperationKindPhotoCheckoutRebind, in.Body.Destination)
	})
	huma.Register(api, huma.Operation{OperationID: "commitPhotoCheckout", Method: http.MethodPost, Path: "/api/v1/photos/checkouts/{id}/commit", Summary: "Commit settled checkout edits as new versions", DefaultStatus: http.StatusAccepted}, func(ctx context.Context, in *struct {
		ID string `path:"id" format:"uuid"`
	}) (*struct{ Body PhotoCheckoutCreateResult }, error) {
		return start(ctx, in.ID, processingstore.StorageOperationKindPhotoCheckoutCommit, "")
	})
	huma.Register(api, huma.Operation{OperationID: "retirePhotoCheckout", Method: http.MethodPost, Path: "/api/v1/photos/checkouts/{id}/retire", Summary: "Release photo checkout holds and destination"}, func(ctx context.Context, in *struct {
		ID string `path:"id" format:"uuid"`
	}) (*struct{ Body photostore.PhotoCheckout }, error) {
		var out photostore.PhotoCheckout
		err := g.MutateContext(ctx, func() error { var err error; out, err = d.Store.RetirePhotoCheckout(ctx, in.ID); return err })
		if err != nil {
			return nil, FromStoreError(err)
		}
		return &struct{ Body photostore.PhotoCheckout }{out}, nil
	})
}
