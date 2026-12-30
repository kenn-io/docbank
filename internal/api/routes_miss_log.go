package api

import (
	"context"
	"errors"
	"io/fs"
	"net/http"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/docbank/internal/corestore"
)

const missLogCacheControlNoStore = "no-store"

// MissLogPage contains sensitive receipts and is available only to the operator.
type MissLogPage struct {
	Items []MissLogReceipt `json:"items"`
	Limit int              `json:"limit"`
	// NextBefore continues after this page; empty after the last page.
	NextBefore string `json:"next_before,omitempty" maxLength:"128"`
}

// MissLogLabelRequest replaces a miss's label. The daemon pins the expected
// file's current version.
type MissLogLabelRequest struct {
	Verdict        string `json:"verdict" enum:"missing,none_in_vault"`
	ExpectedNodeID *int64 `json:"expected_node_id,omitempty" minimum:"1"`
}

func missLogFailure() error {
	return NewError(http.StatusInternalServerError, "miss_log_unavailable", "miss log operation failed")
}

func registerMissLogRoutes(api huma.API, d Deps) {
	huma.Register(api, huma.Operation{
		OperationID:   "recordMiss",
		Method:        http.MethodPost,
		Path:          "/api/v1/miss-log",
		Summary:       "Record a submitted empty search",
		DefaultStatus: http.StatusNoContent,
		MaxBodyBytes:  64 << 10,
	}, func(ctx context.Context, in *struct{ Body MissLogRequest }) (*struct{}, error) {
		d.MissLog.Record(ctx, in.Body)
		return &struct{}{}, nil
	})

	type pageOutput struct {
		CacheControl string `header:"Cache-Control"`
		Body         MissLogPage
	}
	huma.Register(api, huma.Operation{
		OperationID: "listMissLog",
		Method:      http.MethodGet,
		Path:        "/api/v1/miss-log",
		Summary:     "List private search misses (operator only)",
	}, func(ctx context.Context, in *struct {
		Limit  int    `query:"limit" default:"20" minimum:"1" maximum:"100"`
		Before string `query:"before" maxLength:"128" doc:"next_before from the previous page"`
	}) (*pageOutput, error) {
		items, next, err := d.MissLog.List(ctx, in.Limit, in.Before)
		if err != nil {
			return nil, missLogFailure()
		}
		page := MissLogPage{Items: items, Limit: in.Limit, NextBefore: next}
		return &pageOutput{CacheControl: missLogCacheControlNoStore, Body: page}, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "deleteMissLogRecord",
		Method:      http.MethodDelete,
		Path:        "/api/v1/miss-log/{id}",
		Summary:     "Delete one private search miss (operator only)",
	}, func(ctx context.Context, in *struct {
		ID string `path:"id" maxLength:"128"`
	}) (*struct{}, error) {
		if err := d.MissLog.Delete(ctx, in.ID); err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil, NewError(http.StatusNotFound, "not_found", "miss log record not found")
			}
			return nil, missLogFailure()
		}
		return &struct{}{}, nil
	})

	type labelOutput struct{ Body MissLogLabel }
	huma.Register(api, huma.Operation{
		OperationID: "labelMissLogRecord",
		Method:      http.MethodPut,
		Path:        "/api/v1/miss-log/{id}/label",
		Summary:     "Replace the label of one private search miss (operator only)",
	}, func(ctx context.Context, in *struct {
		ID   string `path:"id" maxLength:"128"`
		Body MissLogLabelRequest
	}) (*labelOutput, error) {
		label := MissLogLabel{Verdict: in.Body.Verdict}
		switch label.Verdict {
		case MissLogVerdictMissing:
			if in.Body.ExpectedNodeID == nil {
				return nil, NewError(http.StatusUnprocessableEntity, "invalid_miss_label", "missing verdict requires expected_node_id")
			}
			view, err := d.Store.NodeViewByID(ctx, *in.Body.ExpectedNodeID)
			if errors.Is(err, corestore.ErrNotFound) || err == nil && (view.Path == "" || view.Node.IsDir() || view.Node.CurrentVersionID == "") {
				return nil, NewError(http.StatusUnprocessableEntity, "expected_document_unavailable", "expected document must be a live file in this vault")
			}
			if err != nil {
				return nil, FromStoreError(err)
			}
			label.Expected = &MissLogExpectedDocument{NodeID: view.Node.ID, ContentVersionID: view.Node.CurrentVersionID}
		case MissLogVerdictNoneInVault:
			if in.Body.ExpectedNodeID != nil {
				return nil, NewError(http.StatusUnprocessableEntity, "invalid_miss_label", "none_in_vault takes no expected document")
			}
		}
		labeled, err := d.MissLog.SetLabel(ctx, in.ID, label)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return nil, NewError(http.StatusNotFound, "not_found", "miss log record not found")
		case errors.Is(err, ErrInvalidMissLogLabel):
			return nil, NewError(http.StatusUnprocessableEntity, "invalid_miss_label", "invalid miss log label")
		case err != nil:
			return nil, missLogFailure()
		}
		return &labelOutput{Body: *labeled.Label}, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "deleteMissLog",
		Method:      http.MethodDelete,
		Path:        "/api/v1/miss-log",
		Summary:     "Purge private search misses (operator only)",
	}, func(ctx context.Context, _ *struct{}) (*struct{}, error) {
		if err := d.MissLog.Purge(ctx); err != nil {
			return nil, missLogFailure()
		}
		return &struct{}{}, nil
	})
}
