package api

import (
	"context"
	"net/http"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/docbank/internal/processing"
)

// ImageReaderSource says where the image reader came from. Manager, Provider
// and Model are empty when no managing app supplied one.
type ImageReaderSource struct {
	Manager, Provider, Model string
}

type ImageReaderApplyRequest struct {
	PlanFingerprint string `json:"plan_fingerprint" pattern:"^[0-9a-f]{64}$"`
	Consent         bool   `json:"consent"`
}

type ImageReaderPlan struct {
	LocalTextPlan

	Manager  string `json:"manager"`
	Provider string `json:"provider"`
	Model    string `json:"model"`
}

func registerImageReaderRoutes(api huma.API, d Deps) {
	registerImageReaderSetup(api, d, d.ImageReader, "/api/v1/processing/image-reader", "ImageReader", "photo descriptions")
	registerImageReaderSetup(api, d, d.PDFReader, "/api/v1/processing/image-reader/pdf", "PDFReader", "scanned PDF reading")
}

func registerImageReaderSetup(api huma.API, d Deps, setup *processing.ImageReaderSetup, base, name, subject string) {
	type output struct{ Body ImageReaderPlan }
	source := func(plan processing.LocalTextPlan) ImageReaderPlan {
		return ImageReaderPlan{LocalTextPlan: fromLocalTextPlan(plan), Manager: d.ImageReaderSource.Manager,
			Provider: d.ImageReaderSource.Provider, Model: d.ImageReaderSource.Model}
	}
	huma.Register(api, huma.Operation{OperationID: "plan" + name, Method: http.MethodPost, Path: base + "/plans", Summary: "Preview " + subject + " setup"}, func(ctx context.Context, _ *struct{}) (*output, error) {
		if setup == nil {
			return &output{Body: source(processing.LocalTextPlan{})}, nil
		}
		plan, err := setup.Plan(ctx)
		if err != nil {
			return nil, fromProcessingError(err)
		}
		result := source(plan)
		enabled, err := setup.IsEnabled(ctx)
		if err != nil {
			return nil, fromProcessingError(err)
		}
		result.Enabled = &enabled
		return &output{Body: result}, nil
	})
	huma.Register(api, huma.Operation{OperationID: "apply" + name, Method: http.MethodPost, Path: base + "/setup", Summary: "Enable " + subject}, func(ctx context.Context, in *struct{ Body ImageReaderApplyRequest }) (*output, error) {
		if setup == nil {
			return nil, processingUnavailable()
		}
		if !in.Body.Consent {
			return nil, NewError(422, "consent_required", "consent is required")
		}
		plan, err := setup.Apply(ctx, in.Body.PlanFingerprint)
		if err != nil {
			return nil, fromProcessingError(err)
		}
		return &output{Body: source(plan)}, nil
	})
}
