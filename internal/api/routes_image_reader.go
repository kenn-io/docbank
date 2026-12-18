package api

import (
	"context"
	"net/http"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/docbank/internal/processing"
)

// ImageReaderSource says where the image reader came from. Manager, Provider
// and Model are empty when no managing app supplied one; OwnReader reports a
// reader the person wrote in config.toml.
type ImageReaderSource struct {
	Manager, Provider, Model string
	OwnReader                bool
}

type ImageReaderApplyRequest struct {
	PlanFingerprint string `json:"plan_fingerprint" pattern:"^[0-9a-f]{64}$"`
	Consent         bool   `json:"consent"`
}

type ImageReaderPlan struct {
	LocalTextPlan

	Manager     string `json:"manager"`
	Provider    string `json:"provider"`
	Model       string `json:"model"`
	OwnReader   bool   `json:"own_reader"`
	ReaderState string `json:"reader_state,omitempty" enum:"unprobed,ready,unavailable"`
}

func registerImageReaderRoutes(api huma.API, d Deps) {
	type output struct{ Body ImageReaderPlan }
	source := func(plan processing.LocalTextPlan) ImageReaderPlan {
		return ImageReaderPlan{LocalTextPlan: fromLocalTextPlan(plan), Manager: d.ImageReaderSource.Manager,
			Provider: d.ImageReaderSource.Provider, Model: d.ImageReaderSource.Model, OwnReader: d.ImageReaderSource.OwnReader}
	}
	huma.Register(api, huma.Operation{OperationID: "planImageReader", Method: http.MethodPost, Path: "/api/v1/processing/image-reader/plans", Summary: "Preview photo description setup"}, func(ctx context.Context, _ *struct{}) (*output, error) {
		if d.ImageReader == nil {
			return &output{Body: source(processing.LocalTextPlan{})}, nil
		}
		plan, err := d.ImageReader.Plan(ctx)
		if err != nil {
			return nil, fromProcessingError(err)
		}
		result := source(plan)
		enabled, err := d.ImageReader.IsEnabled(ctx)
		if err != nil {
			return nil, fromProcessingError(err)
		}
		result.Enabled = &enabled
		if result.ReaderState, err = d.Processing.VisionReadiness(ctx, d.ImageReader.Profile); err != nil {
			return nil, fromProcessingError(err)
		}
		return &output{Body: result}, nil
	})
	huma.Register(api, huma.Operation{OperationID: "applyImageReader", Method: http.MethodPost, Path: "/api/v1/processing/image-reader/setup", Summary: "Enable photo descriptions"}, func(ctx context.Context, in *struct{ Body ImageReaderApplyRequest }) (*output, error) {
		if d.ImageReader == nil {
			return nil, processingUnavailable()
		}
		if !in.Body.Consent {
			return nil, NewError(422, "consent_required", "consent is required")
		}
		plan, err := d.ImageReader.Apply(ctx, in.Body.PlanFingerprint)
		if err != nil {
			return nil, fromProcessingError(err)
		}
		return &output{Body: source(plan)}, nil
	})
}
