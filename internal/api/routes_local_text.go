package api

import (
	"context"
	"net/http"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/docbank/internal/processing"
)

type LocalTextStatus struct {
	SmallerModel bool   `json:"smaller_model"`
	Active       bool   `json:"active"`
	Provider     string `json:"provider" enum:",local,ollama,configured"`
	// Server is the host and path of the embedding server a configured provider uses.
	Server          string `json:"server,omitempty"`
	DownloadBytes   int64  `json:"download_bytes"`
	RestartRequired bool   `json:"restart_required"`
	// Building means the index is still rebuilding, so search answers by keyword.
	Building bool `json:"building,omitempty"`
	// FailedDocuments names documents that can't be indexed and hold the rebuild open.
	FailedDocuments []string `json:"failed_documents,omitempty"`
	// FailedDocumentsIncomplete means more documents failed than FailedDocuments names.
	FailedDocumentsIncomplete bool `json:"failed_documents_incomplete,omitempty"`
}

type LocalTextPlanRequest struct {
	Server string `json:"server" enum:"auto,local"`

	EmbeddingServer     string `json:"embedding_server,omitempty"`
	EmbeddingModel      string `json:"embedding_model,omitempty"`
	EmbeddingDimensions int    `json:"embedding_dimensions,omitempty"`
}

type LocalTextApplyRequest struct {
	Server          string `json:"server" enum:"auto,local"`
	PlanFingerprint string `json:"plan_fingerprint" pattern:"^[0-9a-f]{64}$"`
	Consent         bool   `json:"consent"`

	EmbeddingServer     string `json:"embedding_server,omitempty"`
	EmbeddingModel      string `json:"embedding_model,omitempty"`
	EmbeddingDimensions int    `json:"embedding_dimensions,omitempty"`
}

type LocalTextPlan struct {
	Enabled            *bool               `json:"enabled,omitempty"`
	DownloadBytes      *int64              `json:"download_bytes,omitempty"`
	Fingerprint        string              `json:"fingerprint"`
	VaultUID           string              `json:"vault_uid"`
	Profile            string              `json:"profile"`
	Server             string              `json:"server"`
	ProfileFingerprint string              `json:"profile_fingerprint"`
	Models             []string            `json:"models"`
	VectorEffect       string              `json:"vector_effect"`
	Managed            bool                `json:"managed"`
	Flow               []ProcessingFlowHop `json:"flow"`
	RetainedClasses    []string            `json:"retained_classes"`
	Scope              string              `json:"scope"`

	Retained []string                          `json:"retained,omitempty"`
	Profiles []processing.LocalTextProfilePlan `json:"profiles,omitempty"`
	Target   *processing.LocalTextTarget       `json:"target,omitempty"`
}

func fromLocalTextPlan(p processing.LocalTextPlan) LocalTextPlan {
	return LocalTextPlan{Fingerprint: p.Fingerprint, VaultUID: p.VaultUID, Profile: p.Profile, Server: p.Server,
		ProfileFingerprint: p.ProfileFingerprint, Models: p.Models, VectorEffect: p.VectorEffect,
		Retained: p.Retained, Target: p.Target, Profiles: p.Profiles, RetainedClasses: p.RetainedClasses, Scope: p.Scope, Managed: p.Managed, Flow: fromProcessingPlan(processing.Plan{Flow: p.Flow}).Flow}
}

// localTextPlanWithSize reports the download size the status read shows, so the
// plan a user consents to carries the size they saw.
func localTextPlanWithSize(ctx context.Context, d Deps, target processing.LocalTextTarget) (LocalTextPlan, error) {
	plan, err := d.LocalText.PlanTarget(ctx, target)
	if err != nil {
		return LocalTextPlan{}, err
	}
	body := fromLocalTextPlan(plan)
	if d.LocalTextStatus != nil {
		status, err := d.LocalTextStatus(ctx)
		if err != nil {
			return LocalTextPlan{}, err
		}
		body.DownloadBytes = &status.DownloadBytes
	}
	return body, nil
}

func registerLocalTextRoutes(api huma.API, d Deps) {
	type statusOutput struct{ Body LocalTextStatus }
	huma.Register(api, huma.Operation{OperationID: "getLocalTextStatus", Method: http.MethodGet,
		Path: "/api/v1/processing/local/status", Summary: "Read search by meaning setup status"},
		func(ctx context.Context, _ *struct{}) (*statusOutput, error) {
			if d.LocalTextStatus == nil {
				return nil, processingUnavailable()
			}
			status, err := d.LocalTextStatus(ctx)
			if err != nil {
				return nil, fromProcessingError(err)
			}
			return &statusOutput{Body: status}, nil
		})
	type planInput struct{ Body LocalTextPlanRequest }
	type output struct{ Body LocalTextPlan }
	huma.Register(api, huma.Operation{OperationID: "planLocalText", Method: http.MethodPost,
		Path: "/api/v1/processing/local/plans", Summary: "Preview vault-wide text indexing"},
		func(ctx context.Context, input *planInput) (*output, error) {
			if browserSessionRequest(ctx) && input.Body.EmbeddingServer != "" {
				return nil, NewError(http.StatusForbidden, "web_session_read_only", "Browser sessions cannot select an embedding server.")
			}
			if d.LocalText == nil {
				return nil, processingUnavailable()
			}
			plan, err := localTextPlanWithSize(ctx, d, processing.LocalTextTarget{Server: input.Body.Server, EmbeddingServer: input.Body.EmbeddingServer, EmbeddingModel: input.Body.EmbeddingModel, EmbeddingDimensions: input.Body.EmbeddingDimensions})
			if err != nil {
				return nil, fromProcessingError(err)
			}
			return &output{Body: plan}, nil
		})
	type lanesOutput struct {
		Body struct {
			Lanes  []processing.LocalTextLane `json:"lanes"`
			Reason string                     `json:"reason,omitempty"`
		}
	}
	huma.Register(api, huma.Operation{OperationID: "reportLocalTextLanes", Method: http.MethodPost,
		Path: "/api/v1/processing/local/lanes", Summary: "Report embedding lane moves"},
		func(ctx context.Context, input *planInput) (*lanesOutput, error) {
			if d.LocalText == nil {
				return nil, processingUnavailable()
			}
			report, err := d.LocalText.ReportLanes(ctx, processing.LocalTextTarget{Server: input.Body.Server, EmbeddingServer: input.Body.EmbeddingServer, EmbeddingModel: input.Body.EmbeddingModel, EmbeddingDimensions: input.Body.EmbeddingDimensions})
			if err != nil {
				return nil, fromProcessingError(err)
			}
			out := &lanesOutput{}
			out.Body.Lanes = report.Lanes
			out.Body.Reason = report.Reason
			return out, nil
		})
	type applyInput struct{ Body LocalTextApplyRequest }
	huma.Register(api, huma.Operation{OperationID: "applyLocalText", Method: http.MethodPost,
		Path: "/api/v1/processing/local/setup", Summary: "Approve vault-wide and ongoing text indexing"},
		func(ctx context.Context, input *applyInput) (*output, error) {
			if browserSessionRequest(ctx) && input.Body.EmbeddingServer != "" {
				return nil, NewError(http.StatusForbidden, "web_session_read_only", "Browser sessions cannot select an embedding server.")
			}
			if d.LocalText == nil {
				return nil, processingUnavailable()
			}
			if !input.Body.Consent {
				return nil, fromProcessingError(processing.ErrConsentRequired)
			}
			plan, err := d.LocalText.ApplyTarget(ctx, processing.LocalTextTarget{Server: input.Body.Server, EmbeddingServer: input.Body.EmbeddingServer, EmbeddingModel: input.Body.EmbeddingModel, EmbeddingDimensions: input.Body.EmbeddingDimensions}, input.Body.PlanFingerprint)
			if err != nil {
				return nil, fromProcessingError(err)
			}
			return &output{Body: fromLocalTextPlan(plan)}, nil
		})
}
