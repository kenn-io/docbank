package api

import (
	"context"
	"net/http"
	"path/filepath"
	"strings"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/docbank/document/openaicompat"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/processing"
)

type LocalTextStatus struct {
	State    string `json:"state,omitempty" enum:"on,off,awaiting_restart,starting,failed,unreadable"`
	Reason   string `json:"reason,omitempty" enum:",consent_withdrawn,turned_off"`
	Active   bool   `json:"active"`
	Provider string `json:"provider" enum:",local,ollama,configured"`
	// Server is the host and path of the embedding server a configured provider uses.
	Server          string `json:"server,omitempty"`
	DownloadBytes   int64  `json:"download_bytes"`
	RestartRequired bool   `json:"restart_required"`
	// Rebuilding reports an unfinished built-in index, so searches use keywords.
	Rebuilding bool   `json:"rebuilding,omitempty"`
	PhotoSetup string `json:"photo_setup,omitempty" enum:",models_starting,models_downloading,provider_unavailable"`
}

type LocalTextEnabledRequest struct {
	Enabled bool `json:"enabled"`
}

type LocalTextEnabledResult struct {
	RestartRequired bool `json:"restart_required"`
}

type LocalTextPlanRequest struct {
	Server string `json:"server" enum:"auto,local"`

	EmbeddingAPIKeyFile string `json:"embedding_api_key_file,omitempty" minLength:"1" dependentRequired:"embedding_server,embedding_model,embedding_dimensions"`
	EmbeddingServer     string `json:"embedding_server,omitempty"`
	EmbeddingModel      string `json:"embedding_model,omitempty"`
	EmbeddingDimensions int    `json:"embedding_dimensions,omitempty"`
}

type LocalTextApplyRequest struct {
	Server          string `json:"server" enum:"auto,local"`
	PlanFingerprint string `json:"plan_fingerprint" pattern:"^[0-9a-f]{64}$"`
	Consent         bool   `json:"consent"`

	EmbeddingAPIKeyFile string `json:"embedding_api_key_file,omitempty" minLength:"1" dependentRequired:"embedding_server,embedding_model,embedding_dimensions"`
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

// LocalTextResult is the approved plan and the files setup could not convert.
type LocalTextResult struct {
	LocalTextPlan

	Skipped []processing.LocalTextSkipped `json:"skipped,omitempty"`
}

func fromLocalTextPlan(p processing.LocalTextPlan) LocalTextPlan {
	return LocalTextPlan{Fingerprint: p.Fingerprint, VaultUID: p.VaultUID, Profile: p.Profile, Server: p.Server,
		ProfileFingerprint: p.ProfileFingerprint, Models: p.Models, VectorEffect: p.VectorEffect,
		Retained: p.Retained, Target: p.Target, Profiles: p.Profiles, RetainedClasses: p.RetainedClasses, Scope: p.Scope, Managed: p.Managed, Flow: fromProcessingPlan(processing.Plan{Flow: p.Flow}).Flow}
}

func customEmbeddingSettings(endpoint, model string, dimensions int, keyFile string) bool {
	return endpoint != "" || model != "" || dimensions != 0 || keyFile != ""
}

func localTextTarget(ctx context.Context, server, endpoint, model string, dimensions int, keyFile string) (processing.LocalTextTarget, error) {
	if customEmbeddingSettings(endpoint, model, dimensions, keyFile) {
		if err := requireLoopbackPeer(ctx, "Embedding server settings require a loopback connection."); err != nil {
			return processing.LocalTextTarget{}, err
		}
	}
	if keyFile != "" {
		if !filepath.IsAbs(keyFile) && !strings.HasPrefix(keyFile, "~/") {
			return processing.LocalTextTarget{}, NewError(http.StatusUnprocessableEntity, "validation", "Embedding key file must be an absolute server path or start with ~/.")
		}
		key, err := config.ReadSecretFile(keyFile)
		if err != nil {
			return processing.LocalTextTarget{}, NewError(http.StatusUnprocessableEntity, "validation", "Embedding key file: "+err.Error())
		}
		if !openaicompat.ValidSecret(key) {
			return processing.LocalTextTarget{}, NewError(http.StatusUnprocessableEntity, "validation", "Embedding key file must contain only the API key, using letters, digits, and -._~+/, with = only at the end.")
		}
	}
	return processing.LocalTextTarget{Server: server, EmbeddingServer: endpoint, EmbeddingModel: model, EmbeddingDimensions: dimensions, EmbeddingAPIKeyFile: keyFile}, nil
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
	type enabledInput struct{ Body LocalTextEnabledRequest }
	type enabledOutput struct{ Body LocalTextEnabledResult }
	huma.Register(api, huma.Operation{OperationID: "setLocalTextEnabled", Method: http.MethodPost,
		Path: "/api/v1/processing/local/enabled", Summary: "Turn search by meaning on or off at the next restart, keeping its provider and index"},
		func(_ context.Context, input *enabledInput) (*enabledOutput, error) {
			if d.LocalText == nil || d.LocalText.Switch == nil {
				return nil, processingUnavailable()
			}
			if err := d.LocalText.SetEnabled(input.Body.Enabled); err != nil {
				return nil, NewError(http.StatusInternalServerError, "processing_failed", "Docbank couldn't read or save local-text.json, which it keeps beside config.toml.")
			}
			return &enabledOutput{Body: LocalTextEnabledResult{RestartRequired: true}}, nil
		})
	type planInput struct{ Body LocalTextPlanRequest }
	type output struct{ Body LocalTextPlan }
	huma.Register(api, huma.Operation{OperationID: "planLocalText", Method: http.MethodPost,
		Path: "/api/v1/processing/local/plans", Summary: "Preview vault-wide text indexing"},
		func(ctx context.Context, input *planInput) (*output, error) {
			if browserSessionRequest(ctx) && customEmbeddingSettings(input.Body.EmbeddingServer, input.Body.EmbeddingModel, input.Body.EmbeddingDimensions, input.Body.EmbeddingAPIKeyFile) {
				return nil, NewError(http.StatusForbidden, "web_session_read_only", "Browser sessions cannot select an embedding server.")
			}
			if d.LocalText == nil {
				return nil, processingUnavailable()
			}
			target, err := localTextTarget(ctx, input.Body.Server, input.Body.EmbeddingServer, input.Body.EmbeddingModel, input.Body.EmbeddingDimensions, input.Body.EmbeddingAPIKeyFile)
			if err != nil {
				return nil, err
			}
			plan, err := d.LocalText.PlanTarget(ctx, target)
			if err != nil {
				return nil, fromProcessingError(err)
			}
			body := fromLocalTextPlan(plan)
			// A kept index can need another model than the one the status read sizes.
			if plan.Target == nil && d.TextDownloadBytes != nil {
				bytes, err := d.TextDownloadBytes(ctx, plan.Models...)
				if err != nil {
					return nil, fromProcessingError(err)
				}
				body.DownloadBytes = &bytes
			}
			return &output{Body: body}, nil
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
			target, err := localTextTarget(ctx, input.Body.Server, input.Body.EmbeddingServer, input.Body.EmbeddingModel, input.Body.EmbeddingDimensions, input.Body.EmbeddingAPIKeyFile)
			if err != nil {
				return nil, err
			}
			report, err := d.LocalText.ReportLanes(ctx, target)
			if err != nil {
				return nil, fromProcessingError(err)
			}
			out := &lanesOutput{}
			out.Body.Lanes = report.Lanes
			out.Body.Reason = report.Reason
			return out, nil
		})
	type applyInput struct{ Body LocalTextApplyRequest }
	type applyOutput struct{ Body LocalTextResult }
	huma.Register(api, huma.Operation{OperationID: "applyLocalText", Method: http.MethodPost,
		Path: "/api/v1/processing/local/setup", Summary: "Approve vault-wide and ongoing text indexing"},
		func(ctx context.Context, input *applyInput) (*applyOutput, error) {
			if browserSessionRequest(ctx) && customEmbeddingSettings(input.Body.EmbeddingServer, input.Body.EmbeddingModel, input.Body.EmbeddingDimensions, input.Body.EmbeddingAPIKeyFile) {
				return nil, NewError(http.StatusForbidden, "web_session_read_only", "Browser sessions cannot select an embedding server.")
			}
			if d.LocalText == nil {
				return nil, processingUnavailable()
			}
			if !input.Body.Consent {
				return nil, fromProcessingError(processing.ErrConsentRequired)
			}
			target, err := localTextTarget(ctx, input.Body.Server, input.Body.EmbeddingServer, input.Body.EmbeddingModel, input.Body.EmbeddingDimensions, input.Body.EmbeddingAPIKeyFile)
			if err != nil {
				return nil, err
			}
			plan, err := d.LocalText.ApplyTarget(ctx, target, input.Body.PlanFingerprint)
			if err != nil {
				return nil, fromProcessingError(err)
			}
			return &applyOutput{Body: LocalTextResult{LocalTextPlan: fromLocalTextPlan(plan), Skipped: plan.Skipped}}, nil
		})
}
