package api

import (
	"context"
	"errors"
	"net/http"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/kit/embedlocal"
)

type FaceSetupApplyRequest struct {
	PlanFingerprint string `json:"plan_fingerprint" pattern:"^[0-9a-f]{64}$"`
	Consent         bool   `json:"consent"`
	RestartServer   bool   `json:"restart_server,omitempty"`
	DownloadBytes   int64  `json:"download_bytes,omitempty" minimum:"0"`
}

func registerFaceSetupRoutes(api huma.API, d Deps) {
	type output struct{ Body LocalTextPlan }
	huma.Register(api, huma.Operation{OperationID: "planFaces", Method: http.MethodPost, Path: "/api/v1/processing/faces/plans", Summary: "Preview local face suggestions"}, func(ctx context.Context, _ *struct{}) (*output, error) {
		if d.Faces == nil {
			return nil, processingUnavailable()
		}
		plan, err := d.Faces.Plan(ctx)
		if err != nil {
			return nil, fromProcessingError(err)
		}
		active, err := d.Faces.IsEnabled(ctx)
		if err != nil {
			return nil, fromProcessingError(err)
		}
		var bytes int64
		if !active {
			if d.FaceDownloadBytes == nil {
				return nil, processingUnavailable()
			}
			bytes, err = d.FaceDownloadBytes(ctx)
			if err != nil {
				return nil, fromProcessingError(err)
			}
		}
		result := fromLocalTextPlan(plan)
		result.Enabled, result.DownloadBytes = &active, &bytes
		loopback := isLoopbackContext(ctx)
		result.RestartAvailable = &loopback
		return &output{Body: result}, nil
	})
	huma.Register(api, huma.Operation{OperationID: "applyFaces", Method: http.MethodPost, Path: "/api/v1/processing/faces/setup", Summary: "Enable local face suggestions"}, func(ctx context.Context, in *struct{ Body FaceSetupApplyRequest }) (*output, error) {
		if d.Faces == nil {
			return nil, processingUnavailable()
		}
		if !in.Body.Consent {
			return nil, NewError(422, "consent_required", "consent is required")
		}
		if in.Body.RestartServer {
			if err := requireLoopbackPeer(ctx, "The embeddings helper can only be restarted on this computer"); err != nil {
				return nil, err
			}
		}
		if d.FaceDownloadBytes == nil {
			return nil, processingUnavailable()
		}
		bytes, err := d.FaceDownloadBytes(ctx)
		if err != nil {
			return nil, fromProcessingError(err)
		}
		if bytes != in.Body.DownloadBytes {
			return nil, NewError(http.StatusConflict, "processing_plan_changed", "Download size changed. Review it and try again.")
		}
		plan, err := d.Faces.Apply(ctx, in.Body.PlanFingerprint, in.Body.RestartServer, in.Body.DownloadBytes)
		if err != nil {
			var restart *embedlocal.RestartRequiredError
			if errors.As(err, &restart) {
				return nil, NewError(http.StatusConflict, "embedding_restart_required", "An older embeddings helper must be restarted to turn on face suggestions.")
			}
			return nil, fromProcessingError(err)
		}
		return &output{Body: fromLocalTextPlan(plan)}, nil
	})
}
