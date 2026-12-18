package glmocr

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/ocr"
)

const (
	LlamaProvider        = "glmocr-llamacpp"
	LlamaDefaultEndpoint = "http://127.0.0.1:30006"
	LlamaModel           = "ggml-org/GLM-OCR-GGUF"
	LlamaRevision        = "65a42de1148dbed2297e922b5dbc7d9b70c36578"
	LlamaWeightsSHA256   = "45bc244a6446aff850521dc41f18bc8d7105ad5f0c2c8c28af04e7cc4f4d50b1"
	LlamaProjectorSHA256 = "9c4b58e33e316ed142eb5dcb41abec3844d3e6e5dc361ffb782c3fa9d175141f"
	// The model metadata reports these values for the pinned Q8_0 revision.
	llamaModelParams = 891138048
	llamaModelSize   = 947159040
	llamaPrompt      = "Text Recognition:"
	llamaMaxTokens   = 4096
)

var llamaMediaTypes = map[string]string{"image/png": "image", "image/jpeg": "image", "image/webp": "image"}

// LlamaPolicyConfig sets input, response, and normalization bounds.
type LlamaPolicyConfig struct {
	Endpoint                           string
	MaxDocumentBytes, MaxResponseBytes int64
	NormalizePolicy                    document.NormalizePolicy
}

// LlamaPolicyValues describes the effective policy and declared artifacts.
type LlamaPolicyValues struct {
	Provider         string                           `json:"provider"`
	Endpoint         string                           `json:"endpoint"`
	Model            string                           `json:"model"`
	Revision         string                           `json:"revision"`
	WeightsSHA256    string                           `json:"weights_sha256"`
	ProjectorSHA256  string                           `json:"projector_sha256"`
	Prompt           string                           `json:"prompt"`
	Temperature      int                              `json:"temperature"`
	MaxTokens        int                              `json:"max_tokens"`
	MaxDocumentBytes int64                            `json:"max_document_bytes"`
	MaxResponseBytes int64                            `json:"max_response_bytes"`
	Normalization    document.NormalizePolicyIdentity `json:"normalization"`
}

// LlamaPolicy identifies a llama.cpp OCR configuration.
type LlamaPolicy struct {
	values      LlamaPolicyValues
	normalize   document.NormalizePolicy
	fingerprint string
	identity    ocr.Identity
}

// NewLlamaPolicy validates and fingerprints the llama.cpp configuration.
func NewLlamaPolicy(c LlamaPolicyConfig) (LlamaPolicy, error) {
	if c.Endpoint == "" {
		c.Endpoint = LlamaDefaultEndpoint
	}
	if err := validateEndpoint(c.Endpoint, ""); err != nil {
		return LlamaPolicy{}, err
	}
	if c.MaxDocumentBytes <= 0 || c.MaxDocumentBytes > MaxDocumentBytes || c.MaxResponseBytes <= 0 || c.MaxResponseBytes > MaxResponseBytes || c.NormalizePolicy.Identity().Version == 0 {
		return LlamaPolicy{}, errors.New("invalid llama OCR policy bounds or normalization")
	}
	v := LlamaPolicyValues{Provider: LlamaProvider, Endpoint: c.Endpoint, Model: LlamaModel, Revision: LlamaRevision, WeightsSHA256: LlamaWeightsSHA256, ProjectorSHA256: LlamaProjectorSHA256, Prompt: llamaPrompt, MaxTokens: llamaMaxTokens, MaxDocumentBytes: c.MaxDocumentBytes, MaxResponseBytes: c.MaxResponseBytes, Normalization: c.NormalizePolicy.Identity()}
	b, err := json.Marshal(v)
	if err != nil {
		return LlamaPolicy{}, err
	}
	digest := sha256.Sum256(b)
	id, err := ocr.NewIdentity(LlamaProvider, LlamaModel, LlamaRevision)
	if err != nil {
		return LlamaPolicy{}, err
	}
	return LlamaPolicy{values: v, normalize: c.NormalizePolicy, fingerprint: hex.EncodeToString(digest[:]), identity: id}, nil
}
func (p LlamaPolicy) Values() LlamaPolicyValues                 { return p.values }
func (p LlamaPolicy) Fingerprint() string                       { return p.fingerprint }
func (p LlamaPolicy) Identity() ocr.Identity                    { return p.identity }
func (p LlamaPolicy) NormalizePolicy() document.NormalizePolicy { return p.normalize }

// LlamaClient extracts text from images using a local llama-server.
type LlamaClient struct {
	transport

	policy LlamaPolicy
}

var _ ocr.Processor = (*LlamaClient)(nil)

// NewLlamaClient creates a client without contacting the server.
func NewLlamaClient(p LlamaPolicy, c ClientConfig) (*LlamaClient, error) {
	if p.fingerprint == "" {
		return nil, errors.New("invalid llama OCR policy")
	}
	t, err := newTransport(p.values.Endpoint, c)
	if err != nil {
		return nil, err
	}
	return &LlamaClient{transport: t, policy: p}, nil
}

// Identity returns the declared model identity.
func (c *LlamaClient) Identity() ocr.Identity {
	if c == nil {
		return ocr.Identity{}
	}
	return c.policy.identity
}

// Process extracts and normalizes text from one image.
func (c *LlamaClient) Process(ctx context.Context, source ocr.Source) (ocr.Result, error) {
	if c == nil {
		if source.Content != nil {
			_ = source.Content.Close()
		}
		return ocr.Result{}, errors.New("llama OCR client is nil")
	}
	content, err := readSource(ctx, source, c.policy.values.MaxDocumentBytes, llamaMediaTypes)
	if err != nil {
		return ocr.Result{}, err
	}
	payload, err := json.Marshal(struct {
		Messages    []map[string]any `json:"messages"`
		Temperature int              `json:"temperature"`
		MaxTokens   int              `json:"max_tokens"`
	}{Messages: []map[string]any{{"role": "user", "content": []any{
		map[string]any{"type": "image_url", "image_url": map[string]string{"url": "data:" + source.MediaType + ";base64," + base64.StdEncoding.EncodeToString(content)}},
		map[string]string{"type": "text", "text": llamaPrompt},
	}}}, Temperature: c.policy.values.Temperature, MaxTokens: llamaMaxTokens})
	if err != nil {
		return ocr.Result{}, err
	}
	return c.process(ctx, c.policy.values.Endpoint+"/v1/chat/completions", payload, c.policy.values.MaxResponseBytes, func(body []byte, metrics ocr.RequestMetrics) (ocr.Result, error) {
		return c.convert(body, source, metrics)
	})
}

func (c *LlamaClient) convert(body []byte, source ocr.Source, metrics ocr.RequestMetrics) (ocr.Result, error) {
	var response struct {
		Model   string `json:"model"`
		Choices []struct {
			FinishReason string `json:"finish_reason"`
			Message      struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(body, &response); err != nil {
		return ocr.Result{}, err
	}
	if response.Model != LlamaModel {
		return ocr.Result{}, fmt.Errorf("llama OCR returned model %q, want %q", response.Model, LlamaModel)
	}
	if len(response.Choices) != 1 || response.Choices[0].FinishReason != "stop" || strings.TrimSpace(response.Choices[0].Message.Content) == "" {
		return ocr.Result{}, errors.New("invalid or incomplete llama OCR response")
	}
	doc := document.SourceDocument{Family: "image", UnitKind: "page", Units: []document.SourceUnit{{Index: 0, Markdown: response.Choices[0].Message.Content}}}
	normalized, err := document.NormalizeDocument(doc, c.policy.normalize)
	if err != nil {
		return ocr.Result{}, err
	}
	for _, unit := range normalized.Units {
		if strings.TrimSpace(unit.Text) != "" {
			n := source.Size
			return ocr.Result{Source: doc, Document: normalized, Identity: c.policy.identity, PolicyFingerprint: c.policy.fingerprint, UnitsProcessed: 1, ProviderBytes: &n, Metrics: metrics}, nil
		}
	}
	return ocr.Result{}, errors.New("no text after normalization")
}

// Health checks the reported model name, shape, and image support, not file digests.
func (c *LlamaClient) Health(ctx context.Context) error {
	if c == nil {
		return errors.New("llama OCR client is nil")
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	get := func(path string, dst any) error {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.policy.values.Endpoint+path, nil)
		if err != nil {
			return err
		}
		resp, err := c.http.Do(req)
		if err != nil {
			return err
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("%s HTTP %d", path, resp.StatusCode)
		}
		b, err := io.ReadAll(io.LimitReader(resp.Body, 65537))
		if err != nil || len(b) > 65536 {
			return errors.New("invalid health response")
		}
		return json.Unmarshal(b, dst)
	}
	var health struct {
		Status string `json:"status"`
	}
	if err := get("/health", &health); err != nil {
		return err
	}
	if health.Status != "ok" {
		return fmt.Errorf("health status %q", health.Status)
	}
	var models struct {
		Data []struct {
			ID   string `json:"id"`
			Meta struct {
				FType  string `json:"ftype"`
				Params int64  `json:"n_params"`
				Size   int64  `json:"size"`
			} `json:"meta"`
			Architecture struct {
				Modalities []string `json:"input_modalities"`
			} `json:"architecture"`
		} `json:"data"`
	}
	if err := get("/v1/models", &models); err != nil {
		return err
	}
	if len(models.Data) != 1 {
		return fmt.Errorf("models count %d, want 1", len(models.Data))
	}
	m := models.Data[0]
	if m.ID != LlamaModel {
		return fmt.Errorf("model id %q, want %q", m.ID, LlamaModel)
	}
	if m.Meta.FType != "Q8_0" {
		return fmt.Errorf("ftype %q, want Q8_0", m.Meta.FType)
	}
	if m.Meta.Params != llamaModelParams {
		return fmt.Errorf("n_params %d, want %d", m.Meta.Params, llamaModelParams)
	}
	if m.Meta.Size != llamaModelSize {
		return fmt.Errorf("size %d, want %d", m.Meta.Size, llamaModelSize)
	}
	if slices.Contains(m.Architecture.Modalities, "image") {
		return nil
	}
	return errors.New("no image projector; start with --mmproj")
}
