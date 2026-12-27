// Package localmodels sets up the text, photo, and face models that run on this machine
// and keeps the saved choice of text model.
package localmodels

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/openaicompat"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/jobs"
	"go.kenn.io/docbank/internal/modelruntime"
	"go.kenn.io/docbank/internal/processing"
	"go.kenn.io/docbank/internal/retrieval"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/kit/atomicfile"
	"go.kenn.io/kit/embedconfig"
	"go.kenn.io/kit/embedlocal"
	"go.kenn.io/kit/secretref"
)

func ReadTextChoice(root string) (config.LocalTextConfig, error) {
	var choice config.LocalTextConfig
	data, err := os.ReadFile(filepath.Join(root, "local-text.json"))
	if errors.Is(err, os.ErrNotExist) {
		return choice, nil
	}
	if err == nil {
		err = json.Unmarshal(data, &choice, json.RejectUnknownMembers(true))
		if choice.Targets == nil {
			var fields map[string]jsontext.Value
			if json.Unmarshal(data, &fields) == nil {
				if _, present := fields["targets"]; present {
					choice.Targets = make(map[string]config.LocalTextSelection)
				}
			}
		}
		if err == nil && choice.Version != 1 {
			err = fmt.Errorf("unsupported local-text format version %d", choice.Version)
		}
		if err == nil && choice.Targets == nil && (choice.Profile == "" || (choice.Server != "auto" && choice.Server != "local")) {
			err = errors.New("local-text selection requires a profile and auto or local server")
		}
		if err == nil && choice.Targets != nil {
			if len(choice.Targets) == 0 || choice.Profile != "" || choice.Server != "" {
				err = errors.New("embedding server selection requires profiles, model and dimensions")
			}
			for name, profile := range choice.Targets {
				if name == "" || profile.Target.Server == "" || profile.Target.Model == "" || profile.Target.Dimensions <= 0 || (profile.Media != nil && (profile.Media.Server == "" || profile.Media.Model == "" || profile.Media.Dimensions <= 0)) {
					err = errors.New("embedding server selection requires profiles, model and dimensions")
				}
			}
		}
	}
	return choice, err
}

func SaveTextChoice(root string, choice config.LocalTextConfig) error {
	choice.Version = 1
	data, err := json.Marshal(choice)
	if err != nil {
		return err
	}
	return atomicfile.WriteFile(filepath.Join(root, "local-text.json"), data)
}

func TextSaver(root string, restartPending *atomic.Bool, save func(string, config.LocalTextConfig) error, logger *slog.Logger) func(string, string) error {
	return func(name, mode string) error {
		err := save(root, config.LocalTextConfig{Profile: name, Server: mode})
		if err == nil {
			if markerErr := embedlocal.RecordChoice(); markerErr != nil {
				logger.Warn("record shared search by meaning choice", "error", markerErr)
			}
		}
		if err == nil || errors.Is(err, atomicfile.ErrPublished) {
			restartPending.Store(true)
		}
		return err
	}
}

func TextTargetSaver(root string, restartPending *atomic.Bool, save func(string, config.LocalTextConfig) error, candidate func(processing.LocalTextTarget, string) (config.Config, []processing.LocalTextRetained, error)) func([]string, processing.LocalTextTarget) error {
	return func(names []string, target processing.LocalTextTarget) error {
		choice, err := mergeLocalTextTargets(root, names, target)
		if err == nil {
			err = collectMediaBindings(&choice, names, target, candidate)
		}
		if err == nil {
			err = save(root, choice)
		}
		if err == nil || errors.Is(err, atomicfile.ErrPublished) {
			restartPending.Store(true)
		}
		return err
	}
}

func retainedMediaServer(profile config.LocalTextSelection, target processing.LocalTextTarget) *config.LocalTextServer {
	if mediaCapable(target.EmbeddingModel) {
		return nil
	}
	media := profile.Media
	if mediaCapable(profile.Target.Model) {
		media = &profile.Target
	}
	if media != nil && media.Server == target.EmbeddingServer && target.EmbeddingAPIKeyFile != "" {
		media = new(*media)
		media.APIKeyFile = target.EmbeddingAPIKeyFile
	}
	return media
}

func mergeLocalTextTargets(root string, names []string, target processing.LocalTextTarget) (config.LocalTextConfig, error) {
	previous, err := ReadTextChoice(root)
	if err != nil {
		return config.LocalTextConfig{}, err
	}
	choice := config.LocalTextConfig{Targets: maps.Clone(previous.Targets)}
	if choice.Targets == nil {
		choice.Targets = make(map[string]config.LocalTextSelection)
	}
	for _, name := range names {
		profile := choice.Targets[name]
		profile.Media = retainedMediaServer(profile, target)
		profile.Target = config.LocalTextServer{Server: target.EmbeddingServer, Model: target.EmbeddingModel, Dimensions: target.EmbeddingDimensions, APIKeyFile: target.EmbeddingAPIKeyFile}
		choice.Targets[name] = profile
	}
	return choice, nil
}

func ollamaBaseName(model string) string {
	model = strings.TrimPrefix(model, "ollama:")
	model = strings.TrimPrefix(model, "registry.ollama.ai/")
	model = strings.TrimPrefix(model, "hf.co/")
	model = strings.TrimPrefix(model, "library/")
	model, _, _ = strings.Cut(model, ":")
	return model
}

func serverModelFamily(model string) string {
	model = ollamaBaseName(model)
	switch {
	case strings.HasPrefix(model, "gemini-embedding-2"):
		return "gemini"
	case model == "embeddinggemma" || model == "ggml-org/embeddinggemma-300M-GGUF" || strings.HasPrefix(model, "embeddinggemma-2-text-") || strings.HasPrefix(model, "embeddinggemma2-text-"):
		return "embeddinggemma"
	default:
		return ""
	}
}

func mediaCapable(model string) bool { return serverModelFamily(model) == "gemini" }

func collectMediaBindings(choice *config.LocalTextConfig, names []string, target processing.LocalTextTarget, candidate func(processing.LocalTextTarget, string) (config.Config, []processing.LocalTextRetained, error)) error {
	for _, name := range names {
		projected, _, err := candidate(target, name)
		if err != nil {
			return err
		}
		bindings := make(map[string]string)
		for _, binding := range projected.ProcessingProfiles[name].Embeddings {
			p := projected.EmbeddingProfiles[binding]
			if p.Runtime != nil && p.Runtime.MediaFallbackBinding != "" {
				bindings[p.Runtime.MediaFallbackBinding] = binding
			}
		}
		profile := choice.Targets[name]
		profile.Bindings = bindings
		choice.Targets[name] = profile
	}
	return nil
}

// SharedChoiceApp is the name the shared embedding server lists to allow Docbank.
const SharedChoiceApp = "docbank"

// InheritedTextChoice follows the shared choice when no profile embeds text:
// a server that lists Docbank first, then the built-in server.
func InheritedTextChoice(profiles map[string]processing.ProfileConfig) (config.LocalTextConfig, error) {
	if HasTextEmbedding(profiles) {
		return config.LocalTextConfig{}, nil
	}
	return sharedLocalText()
}

func HasTextEmbedding(profiles map[string]processing.ProfileConfig) bool {
	for _, profile := range profiles {
		for _, binding := range profile.Profile.Embeddings {
			if provider := profile.EmbeddingProviders[binding.Name]; provider != nil && binding.InputKind != document.EmbeddingInputImage && provider.Descriptor().SupportsTextQuery {
				return true
			}
		}
	}
	return false
}

func sharedLocalText() (config.LocalTextConfig, error) {
	choice := config.LocalTextConfig{}
	server, named, err := embedlocal.ServerFor(SharedChoiceApp)
	if err != nil {
		return choice, fmt.Errorf("read shared embedding server: %w", err)
	}
	if named {
		target := config.LocalTextServer{Server: server.URL, Model: server.Model, Dimensions: server.Dimensions}
		return config.LocalTextConfig{Targets: map[string]config.LocalTextSelection{config.LocalTextProfile: {Target: target}}}, nil
	}
	recorded, err := embedlocal.ChoiceRecorded()
	if err != nil {
		return choice, fmt.Errorf("read shared search by meaning choice: %w", err)
	}
	if !recorded {
		return choice, nil
	}
	return config.LocalTextConfig{Profile: config.LocalTextProfile, Server: "local"}, nil
}

// TextCandidate moves one compatible recipe, or supplies the plaintext fallback.
func TextCandidate(cfg config.Config, mode, name, model string) (config.Config, error) {
	if mode != "auto" && mode != "local" {
		return cfg, processing.ErrProfileNotConfigured
	}
	if name == config.LocalTextProfile {
		name = ""
	}
	candidate := cfg
	candidate.EmbeddingProfiles = maps.Clone(cfg.EmbeddingProfiles)
	candidate.RenditionProfiles = maps.Clone(cfg.RenditionProfiles)
	candidate.RetrievalProfiles = maps.Clone(cfg.RetrievalProfiles)
	candidate.ProcessingProfiles = maps.Clone(cfg.ProcessingProfiles)
	if name != "" {
		recipe, ok := cfg.ProcessingProfiles[name]
		if !ok {
			return cfg, processing.ErrProfileNotConfigured
		}
		textBindings := 0
		for _, binding := range recipe.Embeddings {
			p, err := cfg.EmbeddingProfile(binding)
			if err != nil {
				return cfg, err
			}
			if p.InputKind != string(document.EmbeddingInputRenditionChunk) {
				continue
			}
			p, err = config.LocalTextEmbedding(p, mode)
			if err != nil {
				return cfg, processing.ErrProfileNotConfigured
			}
			candidate.EmbeddingProfiles[binding] = p
			textBindings++
		}
		if textBindings == 0 {
			return cfg, processing.ErrProfileNotConfigured
		}
		candidate.ProcessingProfiles = map[string]config.ProcessingProfileConfig{name: recipe}
		return candidate, nil
	}
	var err error
	candidate, err = candidate.WithLocalText(model)
	if err != nil {
		return cfg, err
	}
	candidate.ProcessingProfiles = map[string]config.ProcessingProfileConfig{config.LocalTextProfile: candidate.ProcessingProfiles[config.LocalTextProfile]}
	p := candidate.EmbeddingProfiles[config.LocalTextProfile]
	p.Runtime = new(*p.Runtime)
	p.Runtime.ServerMode = mode
	candidate.EmbeddingProfiles[config.LocalTextProfile] = p
	return candidate, nil
}

func TextServerCandidate(cfg config.Config, choice config.LocalTextConfig, target processing.LocalTextTarget, name string) (config.Config, []processing.LocalTextRetained, error) {
	selected := choice.Targets[name]
	if previous := retainedMediaServer(selected, target); previous != nil {
		var err error
		cfg, _, err = localTextServerCandidateWithBindings(cfg, savedLocalTextTarget(*previous), name, selected.Bindings)
		if err != nil {
			return cfg, nil, err
		}
	}
	return localTextServerCandidateWithBindings(cfg, target, name, selected.Bindings)
}

// localTextServerCandidateWithBindings overlays one recipe with the reviewed server target.
func localTextServerCandidateWithBindings(cfg config.Config, target processing.LocalTextTarget, name string, saved map[string]string) (config.Config, []processing.LocalTextRetained, error) {
	candidate := cfg
	candidate.EffectiveProfiles = nil
	candidate.EmbeddingProfiles = maps.Clone(cfg.EmbeddingProfiles)
	candidate.ProcessingProfiles = maps.Clone(cfg.ProcessingProfiles)
	recipe, ok := cfg.ProcessingProfiles[name]
	if !ok && name == config.LocalTextProfile {
		local, err := TextCandidate(cfg, "local", name, embedlocal.TextModel)
		if err != nil {
			return cfg, nil, err
		}
		return localTextServerCandidateWithBindings(local, target, name, saved)
	}
	if !ok {
		return cfg, nil, processing.ErrProfileNotConfigured
	}
	recipe.Embeddings = append([]string(nil), recipe.Embeddings...)
	var retained []processing.LocalTextRetained
	moved := false
	for _, binding := range cfg.ProcessingProfiles[name].Embeddings {
		p, err := cfg.EmbeddingProfile(binding)
		if err != nil {
			return cfg, nil, err
		}
		if p.InputKind == string(document.EmbeddingInputRenditionChunk) && strings.HasPrefix(p.Model, "voyage-context-4") {
			retained = append(retained, processing.LocalTextRetained{Binding: binding, Reason: "contextual text stays with its provider"})
			continue
		}
		direct := p.InputKind == string(document.EmbeddingInputOriginalFile) && p.Runtime != nil && p.Runtime.AdapterContract == modelruntime.VoyageEmbeddingAdapter
		kitMedia := p.InputKind == string(document.EmbeddingInputOriginalFile) && p.Embedder != nil && p.Embedder.API == embedconfig.APIKit
		if (direct || kitMedia) && !mediaCapable(target.EmbeddingModel) {
			provider := "Voyage"
			if kitMedia {
				provider = "Kit"
			}
			retained = append(retained, processing.LocalTextRetained{Binding: binding, Reason: provider + " media stays with its provider for this text-only model"})
			continue
		}
		if !direct && !kitMedia && p.InputKind != string(document.EmbeddingInputRenditionChunk) {
			retained = append(retained, processing.LocalTextRetained{Binding: binding, Reason: p.InputKind + " input stays with its provider because the embedding server switch does not support it"})
			continue
		}
		outputName, fallback := binding, ""
		if direct {
			kitName, err := mediaKitBinding(cfg, &recipe, binding, saved[binding])
			if err != nil {
				return cfg, nil, err
			}
			retained = append(retained, processing.LocalTextRetained{Binding: binding, Reason: VoyageMediaRetained})
			outputName, fallback = kitName, binding
		} else if kitMedia {
			fallback = p.Runtime.MediaFallbackBinding
			if fallback != "" {
				retained = append(retained, processing.LocalTextRetained{Binding: binding, Reason: VoyageMediaRetained})
			}
		}
		p, err = serverEmbedding(p, target, direct || kitMedia, fallback)
		if err != nil {
			return cfg, nil, err
		}
		candidate.EmbeddingProfiles[outputName] = p
		moved = true
	}
	if !moved {
		return cfg, retained, processing.ErrProfileNotConfigured
	}
	candidate.ProcessingProfiles = map[string]config.ProcessingProfileConfig{name: recipe}
	return candidate, retained, nil
}

// VoyageMediaRetained names the media the server can't embed.
const VoyageMediaRetained = "Voyage keeps GIFs, files over 20 MiB, PDFs past 6 pages, MP4s past 2 min"

func mediaKitBinding(cfg config.Config, recipe *config.ProcessingProfileConfig, binding, saved string) (string, error) {
	if saved != "" {
		if slices.Contains(recipe.Embeddings, saved) {
			return "", fmt.Errorf("embedding binding %q is used in the processing profile", saved)
		}
		recipe.Embeddings = append(recipe.Embeddings, saved)
		return saved, nil
	}
	for attempt := 0; attempt <= len(cfg.EmbeddingProfiles)+len(recipe.Embeddings); attempt++ {
		name := binding + "-kit"
		if attempt > 0 {
			name = "kit-" + store.LengthPrefixedSHA256(binding, strconv.Itoa(attempt-1))[:32]
		}
		if len(name) > 63 {
			continue
		}
		if _, exists := cfg.EmbeddingProfiles[name]; exists || slices.Contains(recipe.Embeddings, name) {
			continue
		}
		recipe.Embeddings = append(recipe.Embeddings, name)
		return name, nil
	}
	return "", fmt.Errorf("embedding binding %q cannot be created", binding)
}

func savedLocalTextTarget(server config.LocalTextServer) processing.LocalTextTarget {
	return processing.LocalTextTarget{EmbeddingServer: server.Server, EmbeddingModel: server.Model, EmbeddingDimensions: server.Dimensions, EmbeddingAPIKeyFile: server.APIKeyFile}
}

func serverEmbedding(p config.EmbeddingProfileConfig, target processing.LocalTextTarget, direct bool, fallback string) (config.EmbeddingProfileConfig, error) {
	identity := store.LengthPrefixedSHA256(target.EmbeddingServer, target.EmbeddingModel, strconv.Itoa(target.EmbeddingDimensions))
	compatibility := "server/" + store.LengthPrefixedSHA256(target.EmbeddingModel) + "/search/v1"
	input := config.EmbeddingModelInputConfig{Profile: string(document.ModelInputProfileCustom), CompatibilityID: compatibility,
		Document: config.EmbeddingModelInputEncoderConfig{Mode: "text", Template: "{{content}}"}, Query: config.EmbeddingModelInputEncoderConfig{Mode: "text", Template: "{{content}}"}}
	if serverModelFamily(target.EmbeddingModel) != "" {
		input.Document.Template = "title: none | text: {{content}}"
		input.Query.Template = "task: search result | query: {{content}}"
	}
	model := ollamaBaseName(target.EmbeddingModel)
	_, repo, ok := strings.Cut(model, "/")
	_, nemotron8B, _ := strings.Cut(embedlocal.Nemotron35Embed8BModel, "/")
	nemotron8B, _, _ = strings.Cut(nemotron8B, ":")
	if repo == nemotron8B && (direct || target.EmbeddingDimensions != 4096) {
		return p, fmt.Errorf("embedding model %q requires text input and 4096 dimensions", target.EmbeddingModel)
	}
	if ok && strings.HasPrefix(repo, "Nemotron-3.5-Embed-") {
		input.Document.Template = "passage: {{content}}"
		input.Query.Template = "query: {{content}}"
	}
	info, catalogued := embedlocal.TextInfoFor(target.EmbeddingModel)
	if catalogued {
		input.Document.Template = info.DocumentPrefix + "{{content}}"
		input.Query.Template = info.QueryPrefix + "{{content}}"
		if !direct && p.InputKind == string(document.EmbeddingInputRenditionChunk) && info.MaxTokens > 2 {
			limit := info.MaxTokens - 2
			if p.Chunk.MaxTokens > limit {
				p.Chunk.MaxTokens = limit
				p.Chunk.OverlapTokens = min(p.Chunk.OverlapTokens, limit-1)
			}
			if p.MaxInputTokens > limit {
				p.MaxInputTokens = limit
			}
		}
	}
	if model == "nomic-embed-text" || catalogued && info.Name == embedlocal.TextModel {
		input = config.EmbeddingModelInputConfig{Profile: string(document.ModelInputProfileNomic)}
		compatibility = "nomic/search/v1"
	}
	p.Model, p.Dimensions, p.CompatibilityID, p.ModelInput = "", 0, compatibility, input
	p.DescriptorID, p.DocumentFormatter, p.QueryFormatter = openaicompat.ProviderID, openaicompat.DocumentFormatterV1, openaicompat.QueryFormatterV1
	p.Metric, p.Normalization, p.ScalarEncoding = "cosine", "unit_length", "float32"
	p.AuthorizationFingerprint, p.DisclosureFingerprint = identity, identity
	p.CredentialBinding, p.TrustBoundary = "credential:embedding-server", string(document.EmbeddingTrustOperatorNetwork)
	p.MaxBatchItems = 0
	p.Embedder = &embedconfig.Embedder{API: embedconfig.APIKit, BaseURL: target.EmbeddingServer, Model: target.EmbeddingModel, Dims: target.EmbeddingDimensions, FingerprintSalt: identity, TimeoutSeconds: 120, TrustPrivateNetwork: true}
	if repo == nemotron8B {
		p.Embedder.BatchSize = 8
	}
	p.Runtime = &config.EmbeddingRuntimeConfig{AdapterContract: modelruntime.OpenAIEmbeddingAdapter, Anonymous: true, MaxRequestBytes: 28 << 20,
		AllowedCIDRs: []string{"0.0.0.0/0", "::/0"}, ProxyMode: "disabled", ConnectTimeout: config.Duration(10 * time.Second), KeepAlive: config.Duration(30 * time.Second), TLSHandshakeTimeout: config.Duration(10 * time.Second)}
	if target.EmbeddingAPIKeyFile != "" {
		p.CredentialBinding = "credential:embedding-server-" + store.LengthPrefixedSHA256(target.EmbeddingAPIKeyFile)[:32]
		p.Embedder.APIKey = secretref.Ref{File: target.EmbeddingAPIKeyFile}
		p.Runtime.Anonymous = false
	}
	endpoint, _ := url.Parse(target.EmbeddingServer)
	if endpoint != nil && strings.EqualFold(endpoint.Scheme, "http") {
		p.Runtime.AllowedCIDRs = []string{"127.0.0.0/8", "10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "100.64.0.0/10", "::1/128", "fc00::/7"}
	}
	if direct {
		p.InputKind = string(document.EmbeddingInputOriginalFile)
		p.MaxInputBytes = 20 << 20
		p.MaxInputTokens = 0
		p.Chunk = config.EmbeddingChunkConfig{}
		p.Runtime.MediaFallbackBinding = fallback
	}
	c := config.Config{EmbeddingProfiles: map[string]config.EmbeddingProfileConfig{"target": p}}
	resolved, err := c.EmbeddingProfile("target")
	if err != nil {
		return p, err
	}
	c.EmbeddingProfiles["target"] = resolved
	modelInput, err := c.EmbeddingModelInput("target")
	if err != nil {
		return p, err
	}
	profile := modelruntime.OpenAIRuntimeProfile(resolved, modelInput)
	descriptor, _, err := modelruntime.FinalizeOpenAIEmbeddingDescriptor(profile)
	if err != nil {
		return p, err
	}
	// Retain the original source form so resolution can derive all Kit settings again.
	p.DescriptorFingerprint = descriptor.Fingerprint
	return p, nil
}

type TextRuntime struct {
	mu       sync.Mutex
	pending  map[string]*retrieval.ModelNotReadyError
	install  func(context.Context, embedlocal.InstallOptions) (embedlocal.Installation, error)
	origin   func(context.Context, string, func(context.Context, int64) (bool, error)) (string, error)
	stop     func(context.Context, int) error
	service  *processing.Service
	profiles map[string]processing.ProfileConfig
	jobs     *jobs.Supervisor
}

func NewTextRuntime() *TextRuntime {
	return &TextRuntime{install: embedlocal.Install, origin: modelruntime.LocalEmbeddingOrigin, stop: StopOldEmbeddingServer}
}

// Bind connects the live providers once the processing service owns them.
func (r *TextRuntime) Bind(service *processing.Service, supervisor *jobs.Supervisor, profiles map[string]processing.ProfileConfig) {
	r.service, r.jobs, r.profiles = service, supervisor, profiles
	service.LocalTextStatus = func() *retrieval.ModelNotReadyError {
		for _, binding := range profiles[config.LocalTextProfile].Profile.Embeddings {
			if failure := r.status(binding.Model); failure != nil {
				return failure
			}
		}
		return service.TextStartupFailure.Load()
	}
}

func (r *TextRuntime) status(model string) *retrieval.ModelNotReadyError {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.pending[model]
}

func (r *TextRuntime) mark(model string, failure *retrieval.ModelNotReadyError, replace bool) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !replace && r.pending[model] != nil {
		return false
	}
	if r.pending == nil {
		r.pending = make(map[string]*retrieval.ModelNotReadyError)
	}
	r.pending[model] = failure
	return true
}

func (r *TextRuntime) clear(model string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.pending, model)
}

func (r *TextRuntime) Startup(ctx context.Context, managed bool, model string) error {
	if !managed || model == "" {
		return nil
	}
	if failure := r.status(model); failure != nil && failure.Cause != nil {
		return failure.Cause // The repair job is already retrying.
	}
	err := r.startWithDownloadStatus(ctx, model)
	if err != nil {
		r.Repair(model, err, nil)
	}
	return err
}

func (r *TextRuntime) startWithDownloadStatus(ctx context.Context, model string) error {
	owned := false
	err := StartWithRestart(ctx, r.origin, r.stop, model, func(context.Context, int64) (bool, error) {
		owned = r.mark(model, &retrieval.ModelNotReadyError{}, false) || owned
		return true, nil
	})
	if err == nil || owned {
		r.clear(model)
	}
	return err
}

func (r *TextRuntime) Resolve(ctx context.Context, model string) (string, error) {
	if failure := r.status(model); failure != nil {
		return "", failure
	}
	declined := &retrieval.ModelNotReadyError{}
	origin, err := r.origin(ctx, model, func(context.Context, int64) (bool, error) { return false, declined })
	if err == nil || ctx.Err() != nil {
		return origin, err
	}
	if errors.Is(err, declined) {
		err = nil
	}
	r.Repair(model, err, nil)
	return "", &retrieval.ModelNotReadyError{Cause: err}
}

func (r *TextRuntime) Repair(model string, cause error, probe func(context.Context, string) error) {
	if !r.mark(model, &retrieval.ModelNotReadyError{Cause: cause}, false) {
		return
	}
	err := r.jobs.StartTransient("embed:download:"+strings.ToLower(model), func(ctx context.Context) error {
		defer r.clear(model)
		return r.download(ctx, model, probe)
	})
	if err != nil {
		r.clear(model)
	}
}

func (r *TextRuntime) download(ctx context.Context, model string, probe func(context.Context, string) error) error {
	for {
		active, err := r.active(ctx, model)
		if err == nil && !active {
			return nil
		}
		if err == nil && probe != nil {
			// A live helper can list a deleted model, bypassing installation during discovery.
			var dir string
			dir, err = embedlocal.DefaultDir()
			if err == nil {
				_, err = r.install(ctx, embedlocal.InstallOptions{DataDir: dir, Model: model, Confirm: func(context.Context, int64) (bool, error) { return true, nil }})
			}
		}
		if err == nil {
			err = StartWithRestart(ctx, r.origin, r.stop, model, func(context.Context, int64) (bool, error) { return true, nil })
		}
		if err == nil && probe != nil {
			var origin string
			origin, err = r.origin(ctx, model, nil)
			if err == nil {
				err = probe(ctx, origin)
			}
		}
		if err == nil {
			return nil
		}
		r.mark(model, &retrieval.ModelNotReadyError{Cause: err}, true)
		jobs.ReportError(ctx, err)
		if err := jobs.Idle(ctx, time.Minute, false); err != nil {
			return err
		}
	}
}

func (r *TextRuntime) active(ctx context.Context, model string) (bool, error) {
	for name, profile := range r.profiles {
		for _, binding := range profile.Profile.Embeddings {
			if binding.Model != model || !strings.HasPrefix(profile.EmbeddingDisclosures[binding.Name].Endpoint, "managed:") {
				continue
			}
			active, err := r.service.ProfileQueryConsentActive(ctx, name, binding.Name)
			if err != nil || active {
				return active, err
			}
			active, err = r.service.ProfileConsentActive(ctx, name)
			if err != nil || active {
				return active, err
			}
		}
	}
	return false, nil
}

func ProjectTextProfile(cfg config.Config, profiles map[string]processing.ProfileConfig, candidate config.Config, name string, selected processing.ProfileConfig) (config.Config, error) {
	// Registries share identical descriptors, so retain unchanged provider objects.
	for _, existing := range profiles {
		if selected.RenditionProvider != nil && existing.RenditionProvider != nil && selected.RenditionProvider.Descriptor().Fingerprint == existing.RenditionProvider.Descriptor().Fingerprint {
			selected.RenditionProvider = existing.RenditionProvider
		}
		for binding, provider := range selected.EmbeddingProviders {
			for _, original := range existing.EmbeddingProviders {
				if provider.Descriptor().Fingerprint == original.Descriptor().Fingerprint {
					selected.EmbeddingProviders[binding] = original
				}
			}
		}
	}
	resolved, err := candidate.ProcessingProfile(name)
	if err != nil {
		return cfg, err
	}
	profiles[name] = selected
	cfg.EffectiveProfiles = maps.Clone(cfg.EffectiveProfiles)
	if cfg.EffectiveProfiles == nil {
		cfg.EffectiveProfiles = make(map[string]config.ResolvedProcessingProfile)
	}
	cfg.EffectiveProfiles[name] = resolved
	cfg.ProcessingProfiles = maps.Clone(cfg.ProcessingProfiles)
	cfg.ProcessingProfiles[name] = candidate.ProcessingProfiles[name]
	return cfg, nil
}

func RestoreTextTargets(cfg config.Config, profiles map[string]processing.ProfileConfig, choice config.LocalTextConfig,
	candidate func(processing.LocalTextTarget, string) (map[string]processing.ProfileConfig, config.Config, []processing.LocalTextRetained, error), logger *slog.Logger,
) (config.Config, []string) {
	var selectedProfiles []string
	for _, name := range slices.Sorted(maps.Keys(choice.Targets)) {
		server := choice.Targets[name].Target
		target := savedLocalTextTarget(server)
		selected, projected, _, err := candidate(target, name)
		if err == nil {
			cfg, err = ProjectTextProfile(cfg, profiles, projected, name, selected[name])
		}
		if err != nil {
			logger.Warn("restore embedding server selection; profile unavailable", "profile", name, "error", err)
			delete(profiles, name)
			continue
		}
		selectedProfiles = append(selectedProfiles, name)
	}
	return cfg, selectedProfiles
}

type InheritedPhase int32

const (
	phaseNone InheritedPhase = iota
	PhaseStarting
	PhaseReady
	PhaseFailed
)

func RunText(ctx context.Context, setup *processing.LocalTextSetup, inherited, saved, managed bool, phase *atomic.Int32, logger *slog.Logger) error {
	if inherited {
		active, err := initializeLocalText(ctx, setup, managed)
		if err != nil {
			phase.Store(int32(PhaseFailed))
			return err
		}
		if !active && !saved {
			phase.Store(int32(phaseNone))
			return nil
		}
		phase.Store(int32(PhaseReady))
	}
	return setup.Backfill(ctx, logger)
}

// Before inherited consent is granted, the repair job exits and the startup worker owns retries.
func reportTextStartup(ctx context.Context, setup *processing.LocalTextSetup, err error) {
	jobs.ReportError(ctx, err)
	if setup.Selected == config.LocalTextProfile && err != nil {
		setup.Service.TextStartupFailure.Store(&retrieval.ModelNotReadyError{Cause: err})
	} else {
		setup.Service.TextStartupFailure.Store(nil)
	}
}

func initializeLocalText(ctx context.Context, setup *processing.LocalTextSetup, managed bool) (bool, error) {
	for {
		active, err := setup.InitializeInherited(ctx, managed)
		reportTextStartup(ctx, setup, err)
		if err == nil || !managed {
			return active, err
		}
		if err := jobs.Idle(ctx, time.Minute, false); err != nil {
			return false, err
		}
	}
}

type meaningFacts struct {
	unreadable, fence, consentActive, followed, own, shared, pending bool
	phase                                                            InheritedPhase
}

func meaningState(f meaningFacts) (string, string) {
	switch {
	case f.unreadable:
		return "unreadable", ""
	case f.fence && !f.consentActive:
		return "off", "consent_withdrawn"
	case f.followed && f.phase == PhaseStarting:
		return "starting", ""
	case f.followed && f.phase == PhaseFailed:
		return "failed", ""
	case f.pending:
		return "awaiting_restart", ""
	case f.followed:
		return "off", ""
	case !f.own && f.shared:
		return "awaiting_restart", ""
	default:
		return "off", ""
	}
}

func trialLocalTextConsent(ctx context.Context, setup *processing.LocalTextSetup, choice config.LocalTextConfig) (bool, error) {
	if choice.Targets != nil {
		return trialLocalTextTargets(ctx, setup, maps.All(choice.Targets))
	}
	trial, err := setup.Candidate(choice.Server, choice.Profile)
	return trialLocalTextProfile(ctx, trial, err, choice.Profile)
}

func trialLocalTextTargets(ctx context.Context, setup *processing.LocalTextSetup, targets iter.Seq2[string, config.LocalTextSelection]) (bool, error) {
	for name, selected := range targets {
		target := selected.Target
		trial, _, err := setup.CandidateTarget(savedLocalTextTarget(target), name)
		active, err := trialLocalTextProfile(ctx, trial, err, name)
		if err != nil || active {
			return active, err
		}
	}
	return false, nil
}

func trialLocalTextProfile(ctx context.Context, service *processing.Service, err error, name string) (bool, error) {
	if err != nil {
		return false, nil // A choice that cannot be built is not approved.
	}
	defer service.Stop()
	for _, profile := range service.Profiles() {
		if profile.Name == name {
			binding, err := firstConsentedQueryBinding(ctx, service, profile)
			return binding != "", err
		}
	}
	return false, nil
}

// firstConsentedQueryBinding returns the first query binding of the profile with
// active query consent, or "" when none has it. Automatic search falls through
// bindings the same way.
func firstConsentedQueryBinding(ctx context.Context, service *processing.Service, profile processing.ProfileSummary) (string, error) {
	for _, name := range profile.QueryEmbeddingBindings {
		active, err := service.ProfileQueryConsentActive(ctx, profile.Name, name)
		if err != nil || active {
			return name, err
		}
	}
	return "", nil
}

func TextStatus(ctx context.Context, profiles map[string]processing.ProfileConfig, service *processing.Service, setup *processing.LocalTextSetup, root string, startupChoice config.LocalTextConfig, restartPending, configured, followed bool, phase InheritedPhase) (api.LocalTextStatus, error) {
	status := api.LocalTextStatus{RestartRequired: restartPending}
	facts := meaningFacts{followed: followed, phase: phase, pending: restartPending}
	for _, profile := range service.Profiles() {
		if len(profile.QueryEmbeddingBindings) == 0 {
			continue
		}
		name, err := firstConsentedQueryBinding(ctx, service, profile)
		if err != nil {
			return status, err
		}
		facts.consentActive = facts.consentActive || name != ""
		rebuilding := profile.Name == config.LocalTextProfile && service.Building()
		startingRebuild := followed && phase == PhaseStarting && rebuilding && !restartPending
		if startingRebuild {
			eligible := name != ""
			if !eligible {
				eligible, err = setup.InheritedConsentEligible(ctx)
				if err != nil {
					return status, err
				}
			}
			if eligible {
				name = profile.QueryEmbeddingBindings[0]
			}
		}
		if name == "" || (followed && profile.Name == config.LocalTextProfile && phase != PhaseReady && !startingRebuild) {
			continue
		}
		binding := profiles[profile.Name].EmbeddingDisclosures[name]
		status.Active, status.Provider, status.State, status.Rebuilding = true, "configured", "on", rebuilding && !restartPending
		if startingRebuild {
			status.State = "starting"
		}
		if endpoint, err := url.Parse(binding.Endpoint); err == nil {
			if endpoint.Scheme == "managed" {
				status.Provider = "local"
			} else if profiles[profile.Name].EmbeddingServers[name] {
				status.Server = endpoint.Host + strings.TrimRight(endpoint.EscapedPath(), "/")
			} else if endpoint.Port() == "11434" {
				status.Provider = "ollama"
			}
		}
		return status, nil
	}
	var err error
	facts.fence, err = service.ConsentRevoked(ctx)
	if err != nil {
		return status, err
	}
	saved, readErr := ReadTextChoice(root)
	facts.unreadable = readErr != nil && !configured
	savedPresent := readErr == nil && (saved.Profile != "" || saved.Targets != nil)
	facts.own = configured || savedPresent
	var shared config.LocalTextConfig
	if !facts.own && !followed && !facts.unreadable {
		shared, readErr = sharedLocalText()
		facts.unreadable = readErr != nil && !facts.fence
		facts.shared = shared.Targets != nil
	}
	if !facts.consentActive && facts.fence && !facts.unreadable {
		if savedPresent && !reflect.DeepEqual(saved, startupChoice) {
			facts.consentActive, err = trialLocalTextConsent(ctx, setup, saved)
		} else if !facts.own && !followed && facts.shared {
			facts.consentActive, err = trialLocalTextConsent(ctx, setup, shared)
		}
		if err != nil {
			return status, err
		}
	}
	status.State, status.Reason = meaningState(facts)
	status.RestartRequired = restartPending || status.State == "awaiting_restart"
	files, err := embedlocal.Inspect(ctx, embedlocal.Options{SkipOllama: true, Model: embedlocal.Granite30MModel})
	if err != nil {
		return status, fmt.Errorf("inspect local embeddings: %w", err)
	}
	status.DownloadBytes = files.DownloadBytes
	return status, nil
}
