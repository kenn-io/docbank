// Package openaicompat implements one bounded OpenAI-compatible text embedding
// endpoint for operator-controlled local deployments.
package openaicompat

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/internal/providerutil"
	"go.kenn.io/docbank/document/media"
	"go.kenn.io/docbank/document/providerhttp"
	"go.kenn.io/kit/embedclient"
	"go.kenn.io/kit/embedconfig"
	"go.kenn.io/kit/embedlocal"
	"go.kenn.io/kit/embedmodel"
	"go.kenn.io/kit/safefileio"
	"go.kenn.io/kit/vector"
)

const (
	// ProviderID is the fixed provider-neutral adapter identity.
	ProviderID = "openai-compatible.embeddings-v1"
	// DocumentFormatterV1 identifies the adapter's document formatting path.
	DocumentFormatterV1 = "openai-compatible/document/v1"
	// QueryFormatterV1 identifies the adapter's query formatting path.
	QueryFormatterV1 = "openai-compatible/query/v1"
	// ScalarEncodingFloat32 is the only scalar representation returned by the adapter.
	ScalarEncodingFloat32 = "float32"
	// MaxMediaPages is the largest PDF accepted by the Kit adapter.
	MaxMediaPages = 6
	// MaxMediaDurationMS is the longest MP4 accepted by the Kit adapter.
	MaxMediaDurationMS = 120_000

	embeddingsPath  = "/v1/embeddings"
	adapterContract = "docbank-openai-compatible-embeddings/v1"

	defaultRequestTimeout   = 30 * time.Second
	defaultMaxBatchItems    = 128
	defaultMaxInputBytes    = int64(1 << 20)
	defaultMaxRequestBytes  = int64(2 << 20)
	defaultMaxResponseBytes = int64(32 << 20)

	maxRequestTimeout   = 5 * time.Minute
	maxBatchItems       = 10_000
	maxInputBytes       = int64(1 << 30)
	maxRequestBytes     = int64(1 << 30)
	maxResponseBytes    = int64(1 << 30)
	maxSecretBytes      = 64 << 10
	maxIdentityBytes    = 128
	unitLengthTolerance = 1e-4
)

var _ document.EmbeddingProvider = (*Client)(nil)

// SecretResolver resolves only the optional credential binding named by a
// profile. Secret values never enter profile or vector-space identity.
type SecretResolver interface {
	ResolveSecret(ctx context.Context, name string) (string, error)
}

// Profile freezes one OpenAI-compatible endpoint, explicit model-input
// contract, immutable deployment identity, and all transport capacity bounds.
// Exactly one of DeploymentEpoch and ProviderRevisionHeader is required.
type Profile struct {
	Origin string
	API    embedconfig.API
	// ManagedService binds consent to a stable local service and selection mode.
	// ResolveOrigin returns its current loopback origin only when a request runs.
	ManagedService         string
	SelectionMode          string
	ResolveOrigin          func(context.Context) (string, error)
	Descriptor             document.EmbeddingDescriptor
	ModelInput             document.ModelInputContract
	DeploymentContract     *DeploymentContract
	SecretBinding          string
	DeploymentEpoch        string
	ProviderRevisionHeader string
	RequestTimeout         time.Duration
	MaxBatchItems          int
	MaxInputBytes          int64
	MaxRequestBytes        int64
	MaxResponseBytes       int64
	EgressPolicy           providerhttp.EgressPolicy
}

var (
	ErrMalformedResponse = errors.New("openaicompat: malformed provider response")
	ErrUnauthorized      = errors.New("openaicompat: credential is unavailable or unauthorized")
	ErrTransientResponse = errors.New("openaicompat: transient provider response")
	ErrCapacityResponse  = errors.New("openaicompat: provider capacity exceeded")
	ErrPermanentResponse = errors.New("openaicompat: permanent provider response")
)

type ProviderError struct {
	Kind       error
	StatusCode int
	RetryDelay time.Duration
	RetrySet   bool
}

func (err *ProviderError) Error() string {
	return fmt.Sprintf("openaicompat: HTTP %d: %v", err.StatusCode, err.Kind)
}
func (err *ProviderError) Unwrap() error { return err.Kind }
func RetryAfter(err error) (time.Duration, bool) {
	providerErr, ok := errors.AsType[*ProviderError](err)
	if !ok || !providerErr.RetrySet {
		return 0, false
	}
	return providerErr.RetryDelay, true
}

type policyIdentity struct {
	AdapterContract        string                       `json:"adapter_contract"`
	API                    embedconfig.API              `json:"api,omitempty"`
	Origin                 string                       `json:"origin"`
	ManagedService         string                       `json:"managed_service,omitempty"`
	SelectionMode          string                       `json:"selection_mode,omitempty"`
	Route                  string                       `json:"route"`
	Descriptor             document.EmbeddingDescriptor `json:"descriptor"`
	ModelInput             document.ModelInputContract  `json:"model_input"`
	DeploymentContract     *DeploymentContract          `json:"deployment_contract,omitempty"`
	CredentialBinding      string                       `json:"credential_binding"`
	DeploymentEpoch        string                       `json:"deployment_epoch,omitempty"`
	ProviderRevisionHeader string                       `json:"provider_revision_header,omitempty"`
	RequestTimeoutNanos    int64                        `json:"request_timeout_nanos"`
	MaxBatchItems          int                          `json:"max_batch_items"`
	MaxInputBytes          int64                        `json:"max_input_bytes"`
	MaxRequestBytes        int64                        `json:"max_request_bytes"`
	MaxResponseBytes       int64                        `json:"max_response_bytes"`
	Egress                 *openAIEgressIdentity        `json:"egress,omitempty"`
}

type openAIEgressIdentity struct {
	Scheme              string   `json:"scheme"`
	Host                string   `json:"host"`
	Port                uint16   `json:"port"`
	AllowedCIDRs        []string `json:"allowed_cidrs"`
	ProxyMode           string   `json:"proxy_mode"`
	ConnectTimeout      int64    `json:"connect_timeout_nanos"`
	KeepAlive           int64    `json:"keep_alive_nanos"`
	TLSHandshakeTimeout int64    `json:"tls_handshake_timeout_nanos"`
	SPKISHA256          []string `json:"spki_sha256,omitempty"`
}

// Client calls exactly POST /v1/embeddings on the profile origin.
type Client struct {
	profile    Profile
	descriptor document.EmbeddingDescriptor
	secrets    SecretResolver
	http       *http.Client
	text       *embedclient.Client
}

// The shared local server processes one input at a time across clients.
var managedRequests = make(chan struct{}, 1)

type wireResponse struct {
	Object string          `json:"object"`
	Data   []wireEmbedding `json:"data"`
	Model  string          `json:"model"`
	Usage  *wireUsage      `json:"usage,omitempty"`
}

type wireEmbedding struct {
	Object    string         `json:"object"`
	Embedding jsontext.Value `json:"embedding"`
	Index     *int           `json:"index"`
}

type wireUsage struct {
	PromptTokens int64 `json:"prompt_tokens"`
	TotalTokens  int64 `json:"total_tokens"`
}

// VectorIdentity includes the complete model-side declaration, including its absence.
func (client *Client) VectorIdentity() (string, error) {
	normalization := embedconfig.NormalizationNone
	if client.descriptor.Normalization == document.VectorNormalizationUnitLength {
		normalization = embedconfig.NormalizationL2
	}
	model, err := (embedmodel.Descriptor{Model: embedconfig.Model{
		Name: client.descriptor.Model, Revision: client.descriptor.ModelRevision,
		Dimensions: client.descriptor.Dimension, Metric: embedconfig.MetricCosine, Normalization: normalization,
	}, Deployment: embedconfig.Deployment{API: client.profile.API}, Roles: embedconfig.Roles{DocumentFormatter: client.descriptor.DocumentFormatter, QueryFormatter: client.descriptor.QueryFormatter}}).VectorIdentity()
	if err != nil {
		return "", fmt.Errorf("openaicompat: model vector identity: %w", err)
	}
	encoded, err := json.Marshal(struct {
		Version    string                       `json:"version"`
		Model      string                       `json:"model"`
		Descriptor document.EmbeddingDescriptor `json:"descriptor"`
		Deployment *DeploymentContract          `json:"deployment"`
	}{"openaicompat-vector/v2", model, document.EmbeddingVectorProjection(client.descriptor), client.profile.DeploymentContract}, json.Deterministic(true))
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(encoded)
	return hex.EncodeToString(digest[:]), nil
}

// PolicyFingerprint returns the canonical profile identity expected in the
// embedding descriptor. Credential values and HTTP client state are excluded.
func PolicyFingerprint(profile Profile) (string, error) {
	normalized, descriptorIdentity, err := normalizeProfile(profile)
	if err != nil {
		return "", err
	}
	identity := policyIdentity{
		AdapterContract: adapterContract, Origin: normalized.Origin, Route: embeddingsPath,
		ManagedService: normalized.ManagedService, SelectionMode: normalized.SelectionMode,
		Descriptor: descriptorIdentity, ModelInput: normalized.ModelInput,
		DeploymentContract: normalized.DeploymentContract,
		CredentialBinding:  normalized.SecretBinding, DeploymentEpoch: normalized.DeploymentEpoch,
		ProviderRevisionHeader: normalized.ProviderRevisionHeader,
		RequestTimeoutNanos:    int64(normalized.RequestTimeout), MaxBatchItems: normalized.MaxBatchItems,
		MaxInputBytes: normalized.MaxInputBytes, MaxRequestBytes: normalized.MaxRequestBytes,
		MaxResponseBytes: normalized.MaxResponseBytes,
		Egress:           openAIEgressPolicyIdentity(normalized.EgressPolicy),
	}
	if normalized.API == embedconfig.APIKit {
		identity.API = normalized.API
		identity.Route = "/v1/embed"
	}
	if normalized.ManagedService != "" {
		identity.Origin = ""
	}
	encoded, err := json.Marshal(identity, json.Deterministic(true))
	if err != nil {
		return "", fmt.Errorf("openaicompat: encode policy identity: %w", err)
	}
	digest := sha256.Sum256(encoded)
	return hex.EncodeToString(digest[:]), nil
}

// New validates an immutable profile and isolates the supplied HTTP client
// from ambient cookies, timeouts, and redirect behavior. A configured egress
// policy owns the transport and replaces any supplied transport. It performs no I/O.
func New(profile Profile, secrets SecretResolver, httpClient *http.Client) (*Client, error) {
	normalized, _, err := normalizeProfile(profile)
	if err != nil {
		return nil, err
	}
	descriptor, err := document.NewEmbeddingDescriptor(profile.Descriptor)
	if err != nil || !reflect.DeepEqual(descriptor, profile.Descriptor) {
		if err == nil {
			err = errors.New("descriptor is not canonical")
		}
		return nil, fmt.Errorf("openaicompat: invalid descriptor: %w", err)
	}
	fingerprint, err := PolicyFingerprint(profile)
	if err != nil {
		return nil, err
	}
	if descriptor.PolicyFingerprint != fingerprint {
		return nil, errors.New("openaicompat: descriptor policy fingerprint does not match profile")
	}
	if normalized.SecretBinding == "" {
		if !nilValue(secrets) {
			return nil, errors.New("openaicompat: secret resolver requires a named binding")
		}
	} else if nilValue(secrets) {
		return nil, errors.New("openaicompat: named secret binding requires a resolver")
	}
	if httpClient == nil {
		return nil, errors.New("openaicompat: HTTP client is required")
	}
	isolate := *httpClient
	if normalized.EgressPolicy.Scheme != "" {
		transport, err := providerhttp.NewTransport(normalized.EgressPolicy, nil)
		if err != nil {
			return nil, err
		}
		isolate.Transport = transport
	}
	isolate.CheckRedirect = providerhttp.RefuseRedirects
	isolate.Jar = nil
	isolate.Timeout = 0
	normalized.Descriptor = cloneDescriptor(descriptor)
	client := &Client{profile: normalized, descriptor: cloneDescriptor(descriptor), secrets: secrets, http: &isolate}
	baseURL := client.textEndpoint()
	client.text, err = embedclient.New(embedclient.Options{
		Model: embedconfig.Model{Name: client.descriptor.Model, Dimensions: client.descriptor.Dimension,
			Metric: embedconfig.MetricCosine, Normalization: embedconfig.NormalizationNone, EncodingFormat: "float"},
		Deployment: embedconfig.Deployment{API: client.profile.API, BaseURL: baseURL, TrustPrivateNetwork: true},
		Batch:      embedconfig.Batch{Items: client.profile.MaxBatchItems},
		Transport:  embedconfig.Transport{MaxResponseBytes: int(client.profile.MaxResponseBytes)},
		HTTP:       &http.Client{Transport: responsePolicy{client: client}, CheckRedirect: providerhttp.RefuseRedirects, Timeout: client.profile.RequestTimeout},
	})
	if err != nil {
		return nil, fmt.Errorf("openaicompat: configure text transport: %w", err)
	}
	return client, nil
}

func (client *Client) textEndpoint() string {
	if client.profile.API == embedconfig.APIKit && strings.Count(client.profile.Origin, "/") > 2 {
		return client.profile.Origin
	}
	return client.profile.Origin + "/v1"
}

// EmbeddingEndpoint reports the configured request base.
func (client *Client) EmbeddingEndpoint(ctx context.Context) string {
	if client.profile.ManagedService != "" {
		dir, err := embedlocal.DefaultDir()
		if err != nil || safefileio.ValidatePrivateDir(dir) != nil || (runtime.GOOS == "windows" && safefileio.ValidatePrivateDirForWrite(dir) != nil) {
			return ""
		}
		endpoint, _ := embedlocal.Endpoint(ctx, embedlocal.Options{DataDir: dir, SkipOllama: true, Model: client.descriptor.Model})
		return endpoint
	}
	return client.textEndpoint()
}

// Descriptor returns a defensive copy of the immutable provider contract.
func (client *Client) Descriptor() document.EmbeddingDescriptor {
	if client == nil {
		return document.EmbeddingDescriptor{}
	}
	return cloneDescriptor(client.descriptor)
}

// Embed validates and formats one text batch, performs one bounded request,
// and restores caller ordering from the response indices.
func (client *Client) Embed(ctx context.Context, inputs []document.EmbeddingInput, authorization document.EmbeddingAuthorization) (document.EmbeddingResult, error) {
	if client == nil {
		return document.EmbeddingResult{}, errors.New("openaicompat: client is required")
	}
	if ctx == nil {
		return document.EmbeddingResult{}, errors.New("openaicompat: context is required")
	}
	if err := document.ValidateEmbeddingProviderRequest(client, inputs, authorization); err != nil {
		return document.EmbeddingResult{}, err
	}
	if authorization.MaxBatchItems > client.profile.MaxBatchItems ||
		authorization.MaxInputBytes > client.profile.MaxInputBytes ||
		authorization.MaxResponseBytes > client.profile.MaxResponseBytes {
		return document.EmbeddingResult{}, errors.New("openaicompat: embedding authorization exceeds profile capacity")
	}
	if err := ctx.Err(); err != nil {
		return document.EmbeddingResult{}, fmt.Errorf("openaicompat: embedding canceled: %w", err)
	}
	if client.profile.ManagedService != "" {
		select {
		case managedRequests <- struct{}{}:
			defer func() { <-managedRequests }()
		case <-ctx.Done():
			return document.EmbeddingResult{}, fmt.Errorf("openaicompat: embedding canceled: %w", ctx.Err())
		}
	}

	prepared := make([]embedclient.Input, len(inputs))
	for index, input := range inputs {
		switch {
		case input.Role == document.EmbeddingRoleDocument && input.Kind == document.EmbeddingInputRenditionChunk:
			prepared[index] = embedclient.Input{Role: embedconfig.RoleDocument, Text: client.profile.ModelInput.EncodeDocument(input.Text)}
		case input.Role == document.EmbeddingRoleQuery && input.Kind == document.EmbeddingInputQueryText:
			prepared[index] = embedclient.Input{Role: embedconfig.RoleQuery, Text: client.profile.ModelInput.EncodeQuery(input.Text)}
		case client.profile.API == embedconfig.APIKit && input.Role == document.EmbeddingRoleDocument && input.Kind == document.EmbeddingInputOriginalFile:
			metadata := input.Source.Metadata()
			carrier, ok := input.Source.(interface {
				CapabilityProof() document.UploadCapability
			})
			if !ok {
				return document.EmbeddingResult{}, fmt.Errorf("openaicompat: missing media inspection: %w", ErrPermanentResponse)
			}
			facts, local := carrier.CapabilityProof().Facts()
			if !local || metadata.MediaFamily != facts.MediaFamily || metadata.MediaType != facts.MediaType ||
				metadata.ByteLength > media.MaxBytes || metadata.ByteLength != facts.SourceBytes || metadata.SHA256 != facts.SourceSHA256 ||
				metadata.CapabilityRecordChecksum != facts.Checksum || metadata.InputKind != document.RenditionInputOriginalFile ||
				facts.DescriptorFingerprint != client.descriptor.Fingerprint || !SupportedMedia(facts) {
				return document.EmbeddingResult{}, fmt.Errorf("openaicompat: unsupported media inspection: %w", ErrPermanentResponse)
			}
			op := providerutil.NewResumedOperation(ctx, providerutil.Provider("openaicompat"), client.profile.RequestTimeout)
			data, err := op.ReadUpload(input.Source)
			op.Cancel()
			if err != nil {
				return document.EmbeddingResult{}, err
			}
			prepared[index] = embedclient.Input{Role: embedconfig.RoleDocument, MediaType: metadata.MediaType, Data: data}
		default:
			return document.EmbeddingResult{}, errors.New("openaicompat: unsupported embedding input or role")
		}
		if prepared[index].MediaType == "" && embedmodel.BlankText(prepared[index].Text) {
			return document.EmbeddingResult{}, fmt.Errorf("openaicompat: empty prepared input: %w", ErrPermanentResponse)
		}
		// OpenAI requests have no roles; a single role preserves mixed-batch ordering.
		if client.profile.API != embedconfig.APIKit {
			prepared[index].Role = embedconfig.RoleDocument
		}
	}
	vectors, err := client.text.Encode(ctx, 0, prepared)
	if err != nil {
		if errors.Is(err, vector.ErrEmptyEmbeddingInput) {
			return document.EmbeddingResult{}, fmt.Errorf("openaicompat: empty prepared input: %w", ErrPermanentResponse)
		}
		if apiError, ok := errors.AsType[*embedclient.APIError](err); ok {
			if err := ctx.Err(); err != nil {
				return document.EmbeddingResult{}, err
			}
			if apiError.CredentialsRejected() {
				return document.EmbeddingResult{}, &ProviderError{Kind: ErrUnauthorized, StatusCode: apiError.StatusCode}
			}
			if apiError.Retryable() {
				return document.EmbeddingResult{}, &ProviderError{Kind: ErrTransientResponse, StatusCode: apiError.StatusCode,
					RetryDelay: min(apiError.RetryAfter, time.Hour), RetrySet: apiError.RetryAfter > 0}
			}
			return document.EmbeddingResult{}, &ProviderError{Kind: ErrPermanentResponse, StatusCode: apiError.StatusCode}
		}
		if transport, ok := errors.AsType[*embedclient.TransportError](err); ok {
			if transport.Timeout() {
				return document.EmbeddingResult{}, fmt.Errorf("openaicompat: %w", transport)
			}
			// The policy transport returns DocBank's existing classifications.
			return document.EmbeddingResult{}, fmt.Errorf("openaicompat: embedding request: %w", transport.Err)
		}
		return document.EmbeddingResult{}, fmt.Errorf("openaicompat: invalid embedding response: %w", ErrMalformedResponse)
	}
	result := document.EmbeddingResult{Vectors: make([]document.EmbeddingVector, len(inputs))}
	for i, values := range vectors {
		if client.descriptor.Normalization == document.VectorNormalizationUnitLength {
			var squaredNorm float64
			for _, value := range values {
				squaredNorm += float64(value) * float64(value)
			}
			if math.Abs(squaredNorm-1) > unitLengthTolerance {
				return document.EmbeddingResult{}, fmt.Errorf("openaicompat: provider vector normalization does not match profile: %w", ErrMalformedResponse)
			}
		}
		result.Vectors[i] = document.EmbeddingVector{Key: inputs[i].Key, Values: values} //nolint:gosec // Kit returns exactly one ordered vector per input.
	}
	if err := document.ValidateEmbeddingProviderResult(client.descriptor, inputs, authorization, result); err != nil {
		return document.EmbeddingResult{}, errors.Join(ErrMalformedResponse, err)
	}
	return result, nil
}

// responsePolicy retains the immutable provider contract around Kit's text
// transport. Kit owns vector decoding, dimensions, finite values and indices;
// DocBank owns the envelope, deployment revision and provider error policy.
type responsePolicy struct{ client *Client }

func (policy responsePolicy) RoundTrip(request *http.Request) (*http.Response, error) {
	client := policy.client
	request = request.Clone(request.Context())
	if client.profile.ManagedService != "" {
		origin, err := client.profile.ResolveOrigin(request.Context())
		if err != nil {
			if cause := requestFailure(request, err); cause != nil {
				return nil, cause
			}
			return nil, fmt.Errorf("%w: resolve managed origin: %w", ErrTransientResponse, err)
		}
		origin, err = validateOrigin(origin)
		if err != nil {
			return nil, err
		}
		endpoint, _ := url.Parse(origin)
		request.URL.Scheme, request.URL.Host = endpoint.Scheme, endpoint.Host
		request.Host = endpoint.Host
	}
	if request.ContentLength > client.profile.MaxRequestBytes {
		return nil, fmt.Errorf("%w: embedding request byte limit exceeded", ErrCapacityResponse)
	}
	if client.profile.SecretBinding != "" {
		secret, err := client.secrets.ResolveSecret(request.Context(), client.profile.SecretBinding)
		if err != nil {
			if cause := requestFailure(request, err); cause != nil {
				return nil, fmt.Errorf("openaicompat: credential resolution canceled: %w", cause)
			}
			return nil, ErrUnauthorized
		}
		if !ValidSecret(secret) {
			return nil, ErrUnauthorized
		}
		request.Header.Set("Authorization", "Bearer "+secret)
	}
	response, err := client.http.Do(request) //nolint:gosec // The origin is validated and the transport enforces the configured egress policy.
	if err != nil {
		if cause := requestFailure(request, err); cause != nil {
			return nil, cause
		}
		return nil, &ProviderError{Kind: ErrTransientResponse}
	}
	if client.profile.API == embedconfig.APIKit && response.StatusCode == http.StatusBadGateway {
		return response, nil
	}
	originalBody := response.Body
	defer func() { _ = originalBody.Close() }()
	if response.StatusCode >= 300 && response.StatusCode < 400 {
		return nil, fmt.Errorf("openaicompat: provider redirect refused: %w",
			&ProviderError{Kind: ErrPermanentResponse, StatusCode: response.StatusCode})
	}
	if response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden {
		return nil, &ProviderError{Kind: ErrUnauthorized, StatusCode: response.StatusCode}
	}
	if response.StatusCode == http.StatusRequestEntityTooLarge {
		return nil, &ProviderError{Kind: ErrCapacityResponse, StatusCode: response.StatusCode}
	}
	if response.StatusCode == http.StatusNotFound || response.StatusCode == http.StatusRequestTimeout || response.StatusCode == http.StatusTooManyRequests || response.StatusCode >= 500 {
		delay, set := openAIRetryAfter(response.Header.Get("Retry-After"), time.Now().UTC())
		return nil, &ProviderError{Kind: ErrTransientResponse, StatusCode: response.StatusCode,
			RetryDelay: delay, RetrySet: set}
	}
	if response.StatusCode != http.StatusOK {
		return nil, &ProviderError{Kind: ErrPermanentResponse, StatusCode: response.StatusCode}
	}
	if err := validateResponseContentType(response.Header.Get("Content-Type")); err != nil {
		return nil, errors.Join(ErrMalformedResponse, err)
	}
	if err := client.validateRevisionEcho(response.Header); err != nil {
		return nil, errors.Join(ErrMalformedResponse, err)
	}
	body, err := readBounded(request, response.Body, client.profile.MaxResponseBytes)
	if err != nil {
		return nil, err
	}
	if client.profile.API == embedconfig.APIKit {
		var decoded struct {
			Model string `json:"model"`
		}
		if err := json.Unmarshal(body, &decoded); err != nil || decoded.Model != client.descriptor.Model {
			return nil, fmt.Errorf("openaicompat: provider model or response contract drifted: %w", ErrMalformedResponse)
		}
	} else {
		var decoded wireResponse
		if err := json.Unmarshal(body, &decoded, json.RejectUnknownMembers(true)); err != nil {
			return nil, fmt.Errorf("openaicompat: provider response does not match the bounded embedding schema: %w", ErrMalformedResponse)
		}
		if decoded.Object != "list" || decoded.Model != client.descriptor.Model {
			return nil, fmt.Errorf("openaicompat: provider model or response contract drifted: %w", ErrMalformedResponse)
		}
		if decoded.Usage != nil && (decoded.Usage.PromptTokens < 0 || decoded.Usage.TotalTokens < decoded.Usage.PromptTokens) {
			return nil, fmt.Errorf("openaicompat: provider usage is invalid: %w", ErrMalformedResponse)
		}
		for _, item := range decoded.Data {
			if item.Object != "embedding" || item.Index == nil || item.Embedding.Kind() != '[' {
				return nil, fmt.Errorf("openaicompat: provider response item contract drifted: %w", ErrMalformedResponse)
			}
		}
	}
	// Close the network body before handing the bounded bytes to Kit.
	response.Body = io.NopCloser(bytes.NewReader(body))
	return response, nil
}

func (client *Client) validateRevisionEcho(header http.Header) error {
	if client.profile.ProviderRevisionHeader == "" {
		return nil
	}
	values := header.Values(client.profile.ProviderRevisionHeader)
	if len(values) != 1 || strings.TrimSpace(values[0]) != client.descriptor.ModelRevision {
		return errors.New("openaicompat: provider revision echo does not match profile")
	}
	return nil
}

// SupportedMedia reports whether inspected media meets the Kit adapter's format limits.
func SupportedMedia(f document.UploadCapabilityFacts) bool {
	switch f.MediaFamily {
	case "image":
		return (f.MediaType == "image/png" || f.MediaType == "image/jpeg" || f.MediaType == "image/webp") && f.Pixels > 0 && f.Frames > 0
	case "pdf":
		return f.MediaType == "application/pdf" && f.Pages > 0 && f.Pages <= MaxMediaPages
	case "video":
		return f.MediaType == "video/mp4" && f.DurationMS > 0 && f.DurationMS <= MaxMediaDurationMS
	default:
		return false
	}
}

func normalizeProfile(profile Profile) (Profile, document.EmbeddingDescriptor, error) {
	if profile.API == embedconfig.APIOpenAI {
		profile.API = ""
	}
	if profile.API != "" && profile.API != embedconfig.APIKit {
		return Profile{}, document.EmbeddingDescriptor{}, errors.New("openaicompat: unsupported API")
	}
	if profile.ManagedService != "" {
		if profile.ManagedService != "kit-embed" || (profile.SelectionMode != "auto" && profile.SelectionMode != "local") || profile.ResolveOrigin == nil {
			return Profile{}, document.EmbeddingDescriptor{}, errors.New("managed embeddings require kit-embed, auto or local mode, and an origin resolver")
		}
		// Kit's request encoder needs an origin; the policy transport replaces it.
		profile.Origin = "http://127.0.0.1"
	}
	if profile.DeploymentContract != nil {
		contract := *profile.DeploymentContract
		profile.DeploymentContract = &contract
	}
	profile.EgressPolicy = cloneEgressPolicy(profile.EgressPolicy)
	// CertPool does not expose certificate contents for a canonical identity.
	// A subject-only hash would conflate distinct trust roots.
	if profile.EgressPolicy.TLS.RootCAs != nil {
		return Profile{}, document.EmbeddingDescriptor{}, errors.New("embedding policy does not support custom trust roots")
	}

	origin, err := validateOrigin(profile.Origin)
	if profile.API == embedconfig.APIKit {
		endpoint, parseErr := url.Parse(profile.Origin)
		if parseErr == nil && endpoint.Path != "" && endpoint.Path != "/" {
			origin, err = validateOrigin(endpoint.Scheme + "://" + endpoint.Host)
			if err == nil {
				_, err = embedconfig.CanonicalEndpoint(profile.Origin, true)
			}
			if err == nil {
				origin += strings.TrimRight(endpoint.EscapedPath(), "/")
			}
		}
	}
	if err != nil {
		return Profile{}, document.EmbeddingDescriptor{}, fmt.Errorf("validating embedding endpoint: %w", err)
	}
	profile.Origin = origin
	if profile.RequestTimeout == 0 {
		profile.RequestTimeout = defaultRequestTimeout
	}
	if profile.MaxBatchItems == 0 {
		profile.MaxBatchItems = defaultMaxBatchItems
	}
	if profile.MaxInputBytes == 0 {
		profile.MaxInputBytes = defaultMaxInputBytes
	}
	if profile.MaxRequestBytes == 0 {
		profile.MaxRequestBytes = defaultMaxRequestBytes
	}
	if profile.MaxResponseBytes == 0 {
		profile.MaxResponseBytes = defaultMaxResponseBytes
	}
	if profile.RequestTimeout <= 0 || profile.RequestTimeout > maxRequestTimeout ||
		profile.MaxBatchItems < 1 || profile.MaxBatchItems > maxBatchItems ||
		profile.MaxInputBytes < 1 || profile.MaxInputBytes > maxInputBytes ||
		profile.MaxRequestBytes < 1 || profile.MaxRequestBytes > maxRequestBytes ||
		profile.MaxResponseBytes < 1 || profile.MaxResponseBytes > maxResponseBytes {
		return Profile{}, document.EmbeddingDescriptor{}, errors.New("openaicompat: execution bounds are invalid")
	}
	if profile.SecretBinding != "" && !validIdentityToken(profile.SecretBinding) {
		return Profile{}, document.EmbeddingDescriptor{}, errors.New("openaicompat: secret binding is invalid")
	}
	if profile.EgressPolicy.Scheme != "" {
		if profile.EgressPolicy.ConnectTimeout == 0 {
			profile.EgressPolicy.ConnectTimeout = providerhttp.DefaultConnectTimeout
		}
		if profile.EgressPolicy.KeepAlive == 0 {
			profile.EgressPolicy.KeepAlive = providerhttp.DefaultKeepAlive
		}
		if profile.EgressPolicy.TLSHandshakeTimeout == 0 {
			profile.EgressPolicy.TLSHandshakeTimeout = providerhttp.DefaultTLSHandshakeTimeout
		}
		if profile.EgressPolicy.ProxyMode == "" {
			profile.EgressPolicy.ProxyMode = providerhttp.ProxyDisabled
		}
		if _, err := providerhttp.NewTransport(profile.EgressPolicy, nil); err != nil {
			return Profile{}, document.EmbeddingDescriptor{}, fmt.Errorf("openaicompat: invalid sealed egress policy: %w", err)
		}
		parsed, _ := url.Parse(profile.Origin)
		port := parsed.Port()
		if port == "" {
			if parsed.Scheme == "https" {
				port = "443"
			} else {
				port = "80"
			}
		}
		if profile.EgressPolicy.Scheme != parsed.Scheme || !strings.EqualFold(profile.EgressPolicy.Host, parsed.Hostname()) ||
			strconv.Itoa(int(profile.EgressPolicy.Port)) != port || profile.EgressPolicy.ProxyMode != providerhttp.ProxyDisabled {
			return Profile{}, document.EmbeddingDescriptor{}, errors.New("openaicompat: origin and sealed egress authority differ")
		}
		slices.SortFunc(profile.EgressPolicy.AllowedCIDRs, func(a, b netip.Prefix) int { return strings.Compare(a.Masked().String(), b.Masked().String()) })
		slices.Sort(profile.EgressPolicy.TLS.SPKISHA256)
	}

	descriptorIdentity := profile.Descriptor
	descriptorIdentity.PolicyFingerprint = strings.Repeat("0", sha256.Size*2)
	descriptorIdentity.Fingerprint = ""
	descriptorIdentity, err = document.NewEmbeddingDescriptor(descriptorIdentity)
	if err != nil {
		return Profile{}, document.EmbeddingDescriptor{}, fmt.Errorf("openaicompat: invalid descriptor identity: %w", err)
	}
	descriptorIdentity.PolicyFingerprint = ""
	descriptorIdentity.Fingerprint = ""
	if err := validateDescriptorContract(descriptorIdentity, profile.ModelInput, profile.API); err != nil {
		return Profile{}, document.EmbeddingDescriptor{}, err
	}
	if err := validateDeploymentContract(profile.DeploymentContract, descriptorIdentity, profile.ModelInput); err != nil {
		return Profile{}, document.EmbeddingDescriptor{}, err
	}
	if (profile.DeploymentEpoch == "") == (profile.ProviderRevisionHeader == "") {
		return Profile{}, document.EmbeddingDescriptor{}, errors.New("openaicompat: exactly one deployment epoch or provider revision header is required")
	}
	if profile.DeploymentEpoch != "" {
		if !validIdentityToken(profile.DeploymentEpoch) || profile.DeploymentEpoch != descriptorIdentity.ModelRevision {
			return Profile{}, document.EmbeddingDescriptor{}, errors.New("openaicompat: deployment epoch must exactly match descriptor model revision")
		}
	} else if !validRevisionHeader(profile.ProviderRevisionHeader) {
		return Profile{}, document.EmbeddingDescriptor{}, errors.New("openaicompat: provider revision header is not a canonical safe response header")
	}
	return profile, descriptorIdentity, nil
}

func openAIEgressPolicyIdentity(policy providerhttp.EgressPolicy) *openAIEgressIdentity {
	if policy.Scheme == "" {
		return nil
	}
	cidrs := make([]string, len(policy.AllowedCIDRs))
	for index, prefix := range policy.AllowedCIDRs {
		cidrs[index] = prefix.Masked().String()
	}
	return &openAIEgressIdentity{Scheme: policy.Scheme, Host: strings.ToLower(policy.Host), Port: policy.Port,
		AllowedCIDRs: cidrs, ProxyMode: string(policy.ProxyMode), ConnectTimeout: int64(policy.ConnectTimeout),
		KeepAlive: int64(policy.KeepAlive), TLSHandshakeTimeout: int64(policy.TLSHandshakeTimeout),
		SPKISHA256: slices.Clone(policy.TLS.SPKISHA256)}
}

func cloneEgressPolicy(policy providerhttp.EgressPolicy) providerhttp.EgressPolicy {
	policy.AllowedCIDRs = slices.Clone(policy.AllowedCIDRs)
	policy.TLS.SPKISHA256 = slices.Clone(policy.TLS.SPKISHA256)
	return policy
}

func openAIRetryAfter(value string, now time.Time) (time.Duration, bool) {
	value = strings.TrimSpace(value)
	if seconds, err := strconv.ParseInt(value, 10, 64); err == nil && seconds >= 0 {
		return min(time.Duration(seconds)*time.Second, time.Hour), true
	}
	when, err := http.ParseTime(value)
	if err != nil {
		return 0, false
	}
	return min(max(when.Sub(now), 0), time.Hour), true
}

func validateDescriptorContract(descriptor document.EmbeddingDescriptor, modelInput document.ModelInputContract, api embedconfig.API) error {
	if descriptor.ID != ProviderID || descriptor.TrustBoundary != document.EmbeddingTrustOperatorNetwork ||
		descriptor.ScalarEncoding != ScalarEncodingFloat32 || descriptor.DocumentFormatter != DocumentFormatterV1 ||
		descriptor.QueryFormatter != QueryFormatterV1 || !descriptor.SupportsTextQuery ||
		(!slices.Equal(descriptor.InputKinds, []document.EmbeddingInputKind{document.EmbeddingInputRenditionChunk}) && (api != embedconfig.APIKit || !slices.Equal(descriptor.InputKinds, []document.EmbeddingInputKind{document.EmbeddingInputOriginalFile}))) ||
		!slices.Equal(descriptor.SupportedRequestModes, []document.ModelInputMode{document.ModelInputModeText}) {
		return errors.New("openaicompat: descriptor does not match the text-only adapter contract")
	}
	if descriptor.ModelInput != modelInput || descriptor.CompatibilityID != modelInput.CompatibilityID {
		return errors.New("openaicompat: descriptor and explicit model-input contract differ")
	}
	switch modelInput.Profile {
	case document.ModelInputProfileNomic, document.ModelInputProfileE5,
		document.ModelInputProfileBGEM3, document.ModelInputProfileGTE,
		document.ModelInputProfileQwen3, document.ModelInputProfileQueryInstruction,
		document.ModelInputProfileCustom:
	default:
		return errors.New("openaicompat: model-input contract must use a reviewed embedding family or complete custom profile")
	}
	return nil
}

func validateOrigin(raw string) (string, error) {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Opaque != "" || parsed.ForceQuery || parsed.Fragment != "" ||
		(parsed.Path != "" && parsed.Path != "/") || parsed.RawPath != "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return "", errors.New("openaicompat: origin must be one HTTP(S) origin without credentials, non-root path, query, or fragment")
	}
	hostname := parsed.Hostname()
	if hostname == "" || !asciiHost(hostname) || strings.ToLower(hostname) != hostname {
		return "", errors.New("openaicompat: origin host is not canonical ASCII")
	}
	port := parsed.Port()
	if port != "" {
		value, parseErr := strconv.ParseUint(port, 10, 16)
		if parseErr != nil || value == 0 {
			return "", errors.New("openaicompat: origin port is invalid")
		}
	}
	authority := hostname
	if strings.Contains(hostname, ":") {
		authority = "[" + hostname + "]"
	}
	if port != "" {
		authority = net.JoinHostPort(hostname, port)
	}
	return parsed.Scheme + "://" + authority, nil
}

func asciiHost(host string) bool {
	if address, err := netip.ParseAddr(host); err == nil {
		return address.Zone() == "" && address.String() == host
	}
	if len(host) > 253 || strings.HasSuffix(host, ".") {
		return false
	}
	for label := range strings.SplitSeq(host, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, character := range label {
			if (character < 'a' || character > 'z') && (character < '0' || character > '9') && character != '-' {
				return false
			}
		}
	}
	return true
}

func validIdentityToken(value string) bool {
	return value != "" && len(value) <= maxIdentityBytes && value == strings.TrimSpace(value) && utf8.ValidString(value) && strings.IndexFunc(value, unicode.IsControl) < 0
}

func validRevisionHeader(name string) bool {
	if name == "" || len(name) > maxIdentityBytes || http.CanonicalHeaderKey(name) != name {
		return false
	}
	for _, character := range name {
		if (character >= 'a' && character <= 'z') || (character >= 'A' && character <= 'Z') ||
			(character >= '0' && character <= '9') || strings.ContainsRune("!#$%&'*+-.^_`|~", character) {
			continue
		}
		return false
	}
	switch name {
	case "Authorization", "Connection", "Content-Length", "Content-Type", "Cookie", "Date", "Location", "Server", "Set-Cookie", "Transfer-Encoding":
		return false
	default:
		return true
	}
}

// ValidSecret reports whether secret is a usable bearer token.
func ValidSecret(secret string) bool {
	if secret == "" || len(secret) > maxSecretBytes {
		return false
	}
	padding := false
	content := 0
	for index := range len(secret) {
		character := secret[index]
		if character == '=' {
			padding = true
			continue
		}
		if padding || !validBearerCharacter(character) {
			return false
		}
		content++
	}
	return content > 0
}

func validBearerCharacter(character byte) bool {
	return character >= 'a' && character <= 'z' || character >= 'A' && character <= 'Z' ||
		character >= '0' && character <= '9' || strings.ContainsRune("-._~+/", rune(character))
}

func validateResponseContentType(value string) error {
	mediaType, parameters, err := mime.ParseMediaType(value)
	if err != nil || mediaType != "application/json" {
		return errors.New("openaicompat: provider response content type is not application/json")
	}
	if len(parameters) == 0 {
		return nil
	}
	charset, ok := parameters["charset"]
	if len(parameters) != 1 || !ok || !strings.EqualFold(charset, "utf-8") {
		return errors.New("openaicompat: provider response content type has unsupported parameters")
	}
	return nil
}

// requestFailure handles both deadline cancellation and net/http's legacy
// request-cancel channel, which can fire before the deadline context is done.
func requestFailure(request *http.Request, err error) error {
	ctx := request.Context()
	if errors.Is(context.Cause(ctx), context.DeadlineExceeded) {
		return context.DeadlineExceeded
	}
	if contextErr := ctx.Err(); contextErr != nil {
		return contextErr
	}
	if timeout, ok := errors.AsType[net.Error](err); ok && timeout.Timeout() {
		return context.DeadlineExceeded
	}
	if deadline, ok := ctx.Deadline(); ok && !time.Now().Before(deadline) {
		select {
		case <-request.Cancel: //nolint:staticcheck // net/http sets this channel for custom transports.
			return context.DeadlineExceeded
		default:
		}
	}
	return nil
}

func readBounded(request *http.Request, reader io.Reader, maximum int64) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(reader, maximum+1))
	if err != nil {
		if cause := requestFailure(request, err); cause != nil {
			return nil, cause
		}
		return nil, fmt.Errorf("openaicompat: could not read provider response: %w", ErrTransientResponse)
	}
	if int64(len(body)) > maximum {
		return nil, fmt.Errorf("openaicompat: provider response byte limit exceeded: %w", ErrMalformedResponse)
	}
	return body, nil
}

func cloneDescriptor(descriptor document.EmbeddingDescriptor) document.EmbeddingDescriptor {
	descriptor.InputKinds = slices.Clone(descriptor.InputKinds)
	descriptor.SupportedRequestModes = slices.Clone(descriptor.SupportedRequestModes)
	return descriptor
}

func nilValue(value any) bool {
	if value == nil {
		return true
	}
	reflected := reflect.ValueOf(value)
	switch reflected.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return reflected.IsNil()
	default:
		return false
	}
}
