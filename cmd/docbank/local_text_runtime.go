package main

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/openaicompat"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/processing"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/kit/atomicfile"
	"go.kenn.io/kit/embedconfig"
	"go.kenn.io/kit/embedlocal"
)

func readLocalText(root string) (config.LocalTextConfig, error) {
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

func saveLocalText(root string, choice config.LocalTextConfig) error {
	choice.Version = 1
	data, err := json.Marshal(choice)
	if err != nil {
		return err
	}
	return atomicfile.WriteFile(filepath.Join(root, "local-text.json"), data)
}

func localTextSave(root string, restartPending *atomic.Bool, save func(string, config.LocalTextConfig) error, logger *slog.Logger) func(string, string) error {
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

func localTextSaveTarget(root string, restartPending *atomic.Bool, save func(string, config.LocalTextConfig) error, candidate func(processing.LocalTextTarget, string) (config.Config, []string, error)) func([]string, processing.LocalTextTarget) error {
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

func mergeLocalTextTargets(root string, names []string, target processing.LocalTextTarget) (config.LocalTextConfig, error) {
	previous, err := readLocalText(root)
	if err != nil {
		return config.LocalTextConfig{}, err
	}
	choice := config.LocalTextConfig{Targets: maps.Clone(previous.Targets)}
	if choice.Targets == nil {
		choice.Targets = make(map[string]config.LocalTextSelection)
	}
	for _, name := range names {
		profile := choice.Targets[name]
		if mediaCapable(target.EmbeddingModel) {
			profile.Media = nil
		} else if mediaCapable(profile.Target.Model) {
			profile.Media = new(profile.Target)
		}
		profile.Target = config.LocalTextServer{Server: target.EmbeddingServer, Model: target.EmbeddingModel, Dimensions: target.EmbeddingDimensions}
		choice.Targets[name] = profile
	}
	return choice, nil
}

func serverModelFamily(model string) string {
	model, _, _ = strings.Cut(model, ":")
	switch {
	case strings.HasPrefix(model, "gemini-embedding-2"):
		return "gemini"
	case model == "embeddinggemma" || strings.HasPrefix(model, "embeddinggemma-2-text-") || strings.HasPrefix(model, "embeddinggemma2-text-"):
		return "embeddinggemma"
	default:
		return ""
	}
}

func mediaCapable(model string) bool { return serverModelFamily(model) == "gemini" }

func collectMediaBindings(choice *config.LocalTextConfig, names []string, target processing.LocalTextTarget, candidate func(processing.LocalTextTarget, string) (config.Config, []string, error)) error {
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

// sharedChoiceApp is the name the shared embedding server lists to allow Docbank.
const sharedChoiceApp = "docbank"

// inheritedLocalText follows the shared choice when no profile embeds text:
// a server that lists Docbank first, then the built-in server.
func inheritedLocalText(profiles map[string]processing.ProfileConfig) (config.LocalTextConfig, error) {
	choice := config.LocalTextConfig{}
	for _, profile := range profiles {
		for _, binding := range profile.Profile.Embeddings {
			if provider := profile.EmbeddingProviders[binding.Name]; provider != nil && binding.InputKind != document.EmbeddingInputImage && provider.Descriptor().SupportsTextQuery {
				return choice, nil
			}
		}
	}
	server, named, err := embedlocal.ServerFor(sharedChoiceApp)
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

// localTextCandidate moves one compatible recipe, or supplies the plaintext fallback.
func localTextCandidate(cfg config.Config, mode, name string) (config.Config, error) {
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
	candidate, err = candidate.WithLocalText()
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

func localTextServerCandidateWithRetainedMedia(cfg config.Config, choice config.LocalTextConfig, target processing.LocalTextTarget, name string) (config.Config, []string, error) {
	return localTextServerCandidateAndLanes(cfg, choice, target, name, nil)
}

func localTextServerCandidateAndLanes(cfg config.Config, choice config.LocalTextConfig, target processing.LocalTextTarget, name string, moves map[string]processing.LocalTextMove) (config.Config, []string, error) {
	selected := choice.Targets[name]
	if !mediaCapable(target.EmbeddingModel) {
		previous := selected.Media
		if mediaCapable(selected.Target.Model) {
			previous = &selected.Target
		}
		if previous != nil {
			var err error
			cfg, _, err = localTextServerCandidateWithBindings(cfg, processing.LocalTextTarget{EmbeddingServer: previous.Server, EmbeddingModel: previous.Model, EmbeddingDimensions: previous.Dimensions}, name, selected.Bindings)
			if err != nil {
				return cfg, nil, err
			}
		}
	}
	return localTextServerCandidateWithMoves(cfg, target, name, selected.Bindings, moves)
}

// localTextServerCandidateWithBindings overlays one recipe with the reviewed server target.
func localTextServerCandidateWithBindings(cfg config.Config, target processing.LocalTextTarget, name string, saved map[string]string) (config.Config, []string, error) {
	return localTextServerCandidateWithMoves(cfg, target, name, saved, nil)
}

func localTextServerCandidateWithMoves(cfg config.Config, target processing.LocalTextTarget, name string, saved map[string]string, moves map[string]processing.LocalTextMove) (config.Config, []string, error) {
	candidate := cfg
	candidate.EffectiveProfiles = nil
	candidate.EmbeddingProfiles = maps.Clone(cfg.EmbeddingProfiles)
	candidate.ProcessingProfiles = maps.Clone(cfg.ProcessingProfiles)
	recipe, ok := cfg.ProcessingProfiles[name]
	if !ok && name == config.LocalTextProfile {
		local, err := localTextCandidate(cfg, "local", name)
		if err != nil {
			return cfg, nil, err
		}
		return localTextServerCandidateWithMoves(local, target, name, saved, moves)
	}
	if !ok {
		return cfg, nil, processing.ErrProfileNotConfigured
	}
	recipe.Embeddings = append([]string(nil), recipe.Embeddings...)
	var retained []string
	moved := false
	for _, binding := range cfg.ProcessingProfiles[name].Embeddings {
		p, err := cfg.EmbeddingProfile(binding)
		if err != nil {
			return cfg, nil, err
		}
		move := serverLane(p, target)
		if moves != nil {
			if savedName := saved[binding]; savedName != "" {
				moves[savedName] = move
				if !move.Moves {
					moves[savedName] = processing.LocalTextMove{Reason: strings.Replace(move.Reason, "Voyage", "Kit", 1)}
				}
				moves[binding] = processing.LocalTextMove{Reason: voyageMediaRetained}
				if !move.Moves {
					moves[binding] = move
				}
			} else {
				moves[binding] = move
			}
		}
		if move.Reason != "" {
			retained = append(retained, name+": "+move.Reason)
		}
		if !move.Moves {
			continue
		}
		direct := p.InputKind == string(document.EmbeddingInputOriginalFile) && p.Runtime != nil && p.Runtime.AdapterContract == voyageEmbeddingAdapter
		kitMedia := p.InputKind == string(document.EmbeddingInputOriginalFile) && p.Embedder != nil && p.Embedder.API == embedconfig.APIKit
		outputName, fallback := binding, ""
		if direct {
			kitName, err := mediaKitBinding(cfg, &recipe, binding, saved[binding])
			if err != nil {
				return cfg, nil, err
			}
			outputName, fallback = kitName, binding
		} else if kitMedia {
			fallback = p.Runtime.MediaFallbackBinding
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

func serverLane(p config.EmbeddingProfileConfig, target processing.LocalTextTarget) processing.LocalTextMove {
	if p.InputKind == string(document.EmbeddingInputRenditionChunk) {
		if strings.HasPrefix(p.Model, "voyage-context-4") {
			return processing.LocalTextMove{Reason: "contextual text stays with its provider"}
		}
		return processing.LocalTextMove{Moves: true}
	}
	direct := p.InputKind == string(document.EmbeddingInputOriginalFile) && p.Runtime != nil && p.Runtime.AdapterContract == voyageEmbeddingAdapter
	kit := p.InputKind == string(document.EmbeddingInputOriginalFile) && p.Embedder != nil && p.Embedder.API == embedconfig.APIKit
	if !direct && !kit {
		return processing.LocalTextMove{}
	}
	if !mediaCapable(target.EmbeddingModel) {
		provider := "Voyage"
		if kit {
			provider = "Kit"
		}
		return processing.LocalTextMove{Reason: provider + " media stays with its provider for this text-only model"}
	}
	move := processing.LocalTextMove{Moves: true}
	if direct || (kit && p.Runtime != nil && p.Runtime.MediaFallbackBinding != "") {
		move.Reason = voyageMediaRetained
	}
	return move
}

func localTextServerLanes(cfg config.Config, choice config.LocalTextConfig, target processing.LocalTextTarget, name string) (map[string]processing.LocalTextMove, error) {
	moves := make(map[string]processing.LocalTextMove)
	_, _, err := localTextServerCandidateAndLanes(cfg, choice, target, name, moves)
	if errors.Is(err, processing.ErrProfileNotConfigured) && len(moves) > 0 {
		return moves, nil
	}
	return moves, err
}

// voyageMediaRetained names the media the server can't embed.
const voyageMediaRetained = "Voyage keeps GIFs, files over 20 MiB, PDFs past 6 pages, MP4s past 2 min"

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

func serverEmbedding(p config.EmbeddingProfileConfig, target processing.LocalTextTarget, direct bool, fallback string) (config.EmbeddingProfileConfig, error) {
	identity := store.LengthPrefixedSHA256(target.EmbeddingServer, target.EmbeddingModel, strconv.Itoa(target.EmbeddingDimensions))
	compatibility := "server/" + store.LengthPrefixedSHA256(target.EmbeddingModel) + "/search/v1"
	input := config.EmbeddingModelInputConfig{Profile: string(document.ModelInputProfileCustom), CompatibilityID: compatibility,
		Document: config.EmbeddingModelInputEncoderConfig{Mode: "text", Template: "{{content}}"}, Query: config.EmbeddingModelInputEncoderConfig{Mode: "text", Template: "{{content}}"}}
	if serverModelFamily(target.EmbeddingModel) != "" {
		input.Document.Template = "title: none | text: {{content}}"
		input.Query.Template = "task: search result | query: {{content}}"
	}
	model, _, _ := strings.Cut(target.EmbeddingModel, ":")
	if model == "nomic-embed-text" {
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
	p.Runtime = &config.EmbeddingRuntimeConfig{AdapterContract: openAIEmbeddingAdapter, Anonymous: true, MaxRequestBytes: 28 << 20,
		AllowedCIDRs: []string{"0.0.0.0/0", "::/0"}, ProxyMode: "disabled", ConnectTimeout: config.Duration(10 * time.Second), KeepAlive: config.Duration(30 * time.Second), TLSHandshakeTimeout: config.Duration(10 * time.Second)}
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
	profile := openaicompat.Profile{API: embedconfig.APIKit, Origin: resolved.Runtime.Endpoint, Descriptor: config.EmbeddingDescriptor(resolved, modelInput), ModelInput: modelInput, DeploymentEpoch: resolved.Runtime.DeploymentEpoch, RequestTimeout: resolved.Runtime.RequestTimeout.Std(), MaxBatchItems: resolved.MaxBatchItems, MaxInputBytes: resolved.MaxInputBytes, MaxRequestBytes: resolved.Runtime.MaxRequestBytes, MaxResponseBytes: resolved.MaxResponseBytes, EgressPolicy: providerEgressPolicy(resolved.Runtime.ProviderEgressConfig)}
	descriptor, _, err := finalizeOpenAIEmbeddingDescriptor(profile)
	if err != nil {
		return p, err
	}
	// Retain the original source form so resolution can derive all Kit settings again.
	p.DescriptorFingerprint = descriptor.Fingerprint
	return p, nil
}

func localTextStartup(ctx context.Context, managed bool, _ string) error {
	if !managed {
		return nil
	}
	_, err := localEmbeddingOrigin(ctx, embedlocal.TextModel, func(context.Context, int64) (bool, error) { return true, nil })
	return err
}

func projectLocalTextProfile(cfg config.Config, profiles map[string]processing.ProfileConfig, candidate config.Config, name string, selected processing.ProfileConfig) (config.Config, error) {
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

func restoreLocalTextTargets(cfg config.Config, profiles map[string]processing.ProfileConfig, choice config.LocalTextConfig,
	candidate func(processing.LocalTextTarget, string) (map[string]processing.ProfileConfig, config.Config, []string, error), logger *slog.Logger,
) (config.Config, []string) {
	var selectedProfiles []string
	for _, name := range slices.Sorted(maps.Keys(choice.Targets)) {
		server := choice.Targets[name].Target
		target := processing.LocalTextTarget{EmbeddingServer: server.Server, EmbeddingModel: server.Model, EmbeddingDimensions: server.Dimensions}
		selected, projected, _, err := candidate(target, name)
		if err == nil {
			cfg, err = projectLocalTextProfile(cfg, profiles, projected, name, selected[name])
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

func runLocalText(ctx context.Context, setup *processing.LocalTextSetup, inherited, managed bool, ready *atomic.Bool, logger *slog.Logger) error {
	if inherited {
		active, err := setup.InitializeInherited(ctx, managed)
		if err != nil || !active {
			return err
		}
		ready.Store(true)
	}
	return setup.Backfill(ctx, logger)
}

func localTextStatus(ctx context.Context, profiles map[string]processing.ProfileConfig, service *processing.Service, restartPending, inherited, inheritedReady bool) (api.LocalTextStatus, error) {
	status := api.LocalTextStatus{RestartRequired: restartPending}
	for _, profile := range service.Profiles() {
		if len(profile.QueryEmbeddingBindings) == 0 {
			continue
		}
		if inherited && profile.Name == config.LocalTextProfile {
			active, err := service.ProfileConsentActive(ctx, profile.Name)
			if err != nil {
				return status, err
			}
			if !active || !inheritedReady {
				continue
			}
		}
		name := profile.QueryEmbeddingBindings[0]
		binding := profiles[profile.Name].EmbeddingDisclosures[name]
		status.Active, status.Provider = true, "configured"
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
	files, err := embedlocal.Inspect(ctx, embedlocal.Options{SkipOllama: true})
	if err != nil {
		return status, fmt.Errorf("inspect local embeddings: %w", err)
	}
	status.DownloadBytes = files.DownloadBytes
	return status, nil
}
