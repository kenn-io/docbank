package modelruntimetest

import (
	"context"
	"crypto/sha256"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/media"
	"go.kenn.io/docbank/document/openaicompat"
	"go.kenn.io/docbank/document/voyage"
	"go.kenn.io/docbank/document/voyage/voyagetest"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/modelruntime"
	"go.kenn.io/docbank/internal/processing"
	kitdaemon "go.kenn.io/kit/daemon"
	"go.kenn.io/kit/embedclient"
	"go.kenn.io/kit/embedlocal"
)

func LocalTextSourceConfig(t *testing.T, origin, revision, format, credentialEnvironment string) config.Config {
	t.Helper()
	cfg, err := config.Default().WithLocalText("")
	require.NoError(t, err)
	recipe := cfg.ProcessingProfiles[config.LocalTextProfile]
	recipe.Embeddings = []string{"semantic"}
	cfg.ProcessingProfiles = map[string]config.ProcessingProfileConfig{"archive": recipe}
	p := cfg.EmbeddingProfiles[config.LocalTextProfile]
	p.Runtime = new(*p.Runtime)
	p.Runtime.Managed = false
	p.Runtime.Endpoint = origin
	p.Runtime.AllowedCIDRs = []string{"127.0.0.0/8"}
	p.Runtime.ProxyMode = "disabled"
	p.Runtime.ConnectTimeout, p.Runtime.KeepAlive, p.Runtime.TLSHandshakeTimeout = config.Duration(time.Second), config.Duration(time.Second), config.Duration(time.Second)
	p.Runtime.ModelRevision = revision
	p.Runtime.DeploymentEpoch = p.Runtime.ModelRevision
	if format == "revision-header" {
		p.Runtime.DeploymentEpoch, p.Runtime.ProviderRevisionHeader = "", "X-Model-Revision"
	}
	p.Chunk.MaxTokens, p.Chunk.OverlapTokens = 800, 100
	p.AuthorizationFingerprint = fmt.Sprintf("%x", sha256.Sum256([]byte("synthetic-source-authorization")))
	p.DisclosureFingerprint = fmt.Sprintf("%x", sha256.Sum256([]byte("synthetic-source-disclosure")))
	p.CredentialBinding = "credential:source-embedding"
	if format == "dot-product" {
		p.Metric = "dot_product"
	}
	if format == "unconstrained-normalization" {
		p.Normalization = "none"
	}
	if format == "prefix-free" {
		p.ModelInput = config.EmbeddingModelInputConfig{Profile: "custom/v1", CompatibilityID: p.CompatibilityID,
			Document: config.EmbeddingModelInputEncoderConfig{Mode: "text", Template: "{{content}}"},
			Query:    config.EmbeddingModelInputEncoderConfig{Mode: "text", Template: "{{content}}"}}
	}
	cfg.EmbeddingProfiles[config.LocalTextProfile] = p
	input, err := cfg.EmbeddingModelInput(config.LocalTextProfile)
	require.NoError(t, err)
	descriptor, _, err := modelruntime.FinalizeOpenAIEmbeddingDescriptor(openaicompat.Profile{Origin: origin,
		EgressPolicy: modelruntime.ProviderEgressPolicy(p.Runtime.ProviderEgressConfig), Descriptor: config.EmbeddingDescriptor(p, input), ModelInput: input, SecretBinding: p.CredentialBinding,
		DeploymentEpoch: p.Runtime.DeploymentEpoch, ProviderRevisionHeader: p.Runtime.ProviderRevisionHeader, RequestTimeout: p.Runtime.RequestTimeout.Std(),
		MaxBatchItems: p.MaxBatchItems, MaxInputBytes: p.MaxInputBytes, MaxResponseBytes: p.MaxResponseBytes, MaxRequestBytes: p.Runtime.MaxRequestBytes})
	require.NoError(t, err)
	p.DescriptorFingerprint = descriptor.Fingerprint
	cfg.EmbeddingProfiles = map[string]config.EmbeddingProfileConfig{"semantic": p}
	cfg.CredentialBindings = map[string]config.CredentialBindingConfig{"source-embedding": {EnvironmentVariable: credentialEnvironment}}
	return cfg
}

func LocalTextDiscoveryHandler(model string) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /api/ping", kitdaemon.NewPingHandler(kitdaemon.PingHandlerOptions{Service: embedlocal.Service, Version: embedlocal.Version}))
	mux.HandleFunc("GET /v1/models", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.MarshalWrite(w, map[string]any{"models": []string{embedlocal.TextModel, model}}) //nolint:errchkjson // the status is already sent, so a failed body write has nowhere to go
	})
	return mux
}

type ServerTestBackend struct{}

func (ServerTestBackend) Encode(_ context.Context, dims int, inputs []embedclient.Input) ([][]float32, error) {
	vectors := make([][]float32, len(inputs))
	for i := range inputs {
		vectors[i] = make([]float32, dims)
		vectors[i][0] = 1
	}
	return vectors, nil
}

func AddSyntheticVoyageMedia(t *testing.T, root string, cfg config.Config) config.Config {
	t.Helper()
	p := cfg.EmbeddingProfiles["semantic"]
	p.InputKind = string(document.EmbeddingInputOriginalFile)
	p.Model, p.Dimensions = voyage.DefaultModel, voyage.DefaultDimension
	p.DescriptorID = voyage.EmbeddingProviderID
	p.DocumentFormatter, p.QueryFormatter = voyage.EmbeddingDocumentFormatterV1, voyage.EmbeddingQueryFormatterV1
	p.CompatibilityID = "voyage/test-space/v1"
	p.ModelInput = config.EmbeddingModelInputConfig{Profile: "custom/v1", CompatibilityID: p.CompatibilityID, Document: config.EmbeddingModelInputEncoderConfig{Mode: "document", Template: "{{content}}"}, Query: config.EmbeddingModelInputEncoderConfig{Mode: "query", Template: "{{content}}"}}
	p.Chunk, p.MaxInputTokens = config.EmbeddingChunkConfig{}, 0
	p.MaxInputBytes, p.MaxBatchItems, p.MaxResponseBytes = 1<<20, 8, 1<<20
	p.TrustBoundary = string(document.EmbeddingTrustHostedProvider)
	p.Runtime = new(*p.Runtime)
	p.Runtime.AdapterContract, p.Runtime.Endpoint = modelruntime.VoyageEmbeddingAdapter, voyage.DefaultEndpoint
	p.Runtime.DeploymentEpoch, p.Runtime.ProviderRevisionHeader = "", ""
	p.Runtime.MaxRequestBytes = voyage.MaxRequestBytes
	p.Runtime.AllowedCIDRs = []string{"0.0.0.0/0", "::/0"}
	p.Runtime.CapabilityManifest = filepath.Join(root, "voyage-capabilities.json")
	policy, err := voyage.NewPolicy(voyage.PolicyConfig{Model: p.Model, Dimension: p.Dimensions, Media: media.Policy{MaxBytes: p.MaxInputBytes, AllowStill: true, AllowVideo: true}, MaxBatchItems: p.MaxBatchItems, MaxRequestBytes: p.Runtime.MaxRequestBytes, MaxResponseBytes: p.MaxResponseBytes})
	require.NoError(t, err)
	manifest, err := voyagetest.SyntheticManifest(policy)
	require.NoError(t, err)
	f, err := os.Create(p.Runtime.CapabilityManifest)
	require.NoError(t, err)
	require.NoError(t, voyage.EncodeCapabilityManifest(f, manifest))
	require.NoError(t, f.Close())
	p.Runtime.ModelRevision, err = voyage.DirectFileModelRevision(policy, manifest)
	require.NoError(t, err)
	cfg.EmbeddingProfiles["media"] = p
	input, err := cfg.EmbeddingModelInput("media")
	require.NoError(t, err)
	provider := modelruntime.VoyageRuntimeProfile(p, input)
	provider.Mode, provider.Policy, provider.CapabilityManifest = voyage.EmbeddingModeDirectFile, policy, manifest
	provider, err = modelruntime.FinalizeVoyageEmbeddingDescriptor(provider)
	require.NoError(t, err)
	p.DescriptorFingerprint = provider.Descriptor.Fingerprint
	cfg.EmbeddingProfiles["media"] = p
	recipe := cfg.ProcessingProfiles["archive"]
	recipe.Rendition = ""
	recipe.Embeddings = []string{"media"}
	recipe.RetainSanitizedMarkdown = false
	recipe.RetainProviderMarkdown = false
	cfg.ProcessingProfiles["photos"] = recipe
	return cfg
}

type SyntheticResolver struct {
	Address netip.Addr
	Cancel  context.CancelFunc
}

func (r SyntheticResolver) LookupNetIP(context.Context, string, string) ([]netip.Addr, error) {
	if r.Cancel != nil {
		r.Cancel()
	}
	return []netip.Addr{r.Address}, nil
}

// IsolateUserHome points the user's home, where kit keeps shared local models
// and choices, at an empty directory and returns it.
func IsolateUserHome(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	return dir
}

// RegisterLocalRuntime records origin as the running local embedding runtime.
func RegisterLocalRuntime(t *testing.T, origin string) {
	t.Helper()
	dir, err := embedlocal.DefaultDir()
	require.NoError(t, err)
	endpoint, err := kitdaemon.ParseEndpoint(origin, kitdaemon.ParseEndpointOptions{TCPPolicy: kitdaemon.RequireLoopback})
	require.NoError(t, err)
	_, err = (kitdaemon.RuntimeStore{Dir: dir, Prefix: embedlocal.Service}).Write(kitdaemon.NewRuntimeRecord(embedlocal.Service, embedlocal.Version, endpoint))
	require.NoError(t, err)
}

// RuntimeProfiles builds the processing profiles the daemon would run for cfg.
func RuntimeProfiles(t *testing.T, cfg config.Config) map[string]processing.ProfileConfig {
	t.Helper()
	bundle, err := modelruntime.ConfigureEmbeddingRuntimeBundle(cfg)
	require.NoError(t, err)
	profiles, err := modelruntime.ExecutableProcessingProfiles(cfg, bundle)
	require.NoError(t, err)
	return profiles
}

// ServeLocalTextVectors answers an embeddings request with synthetic vectors.
func ServeLocalTextVectors(t *testing.T, w http.ResponseWriter, r *http.Request) {
	t.Helper()
	var req struct {
		Model string   `json:"model"`
		Input []string `json:"input"`
	}
	if assert.NoError(t, json.UnmarshalRead(r.Body, &req)) {
		WriteLocalTextVectors(t, w, req.Model, len(req.Input))
	}
}

// WriteLocalTextVectors writes count synthetic vectors with the size that model uses.
func WriteLocalTextVectors(t *testing.T, w http.ResponseWriter, model string, count int) {
	t.Helper()
	vector := make([]float32, 768)
	if model == embedlocal.Granite30MModel {
		vector = vector[:384]
	}
	vector[0] = 1
	data := make([]map[string]any, count)
	for i := range data {
		data[i] = map[string]any{"index": i, "object": "embedding", "embedding": vector}
	}
	w.Header().Set("Content-Type", "application/json")
	assert.NoError(t, json.MarshalWrite(w, map[string]any{"object": "list", "model": model, "data": data}))
}
