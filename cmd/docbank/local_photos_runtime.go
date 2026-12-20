package main

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"sync"
	"time"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/jobs"
	"go.kenn.io/docbank/internal/processing"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/kit/consolewindow"
	"go.kenn.io/kit/embedlocal"
)

func localPhotoProfile() (processing.ProfileConfig, error) {
	profile, descriptor, err := config.LocalPhotos()
	if err != nil {
		return processing.ProfileConfig{}, err
	}
	provider, err := document.NewLocalPhotoProvider(descriptor, func(ctx context.Context) (string, error) { return localEmbeddingOrigin(ctx, embedlocal.TextModel, nil) })
	if err != nil {
		return processing.ProfileConfig{}, err
	}
	return processing.ProfileConfig{Profile: profile, EmbeddingProviders: map[string]document.EmbeddingProvider{profile.Embeddings[0].Name: provider}, EmbeddingSimilarityFloors: map[string]float64{profile.Embeddings[0].Name: config.LocalPhotosMinSimilarity}}, nil
}

func hasImageQueryBinding(profiles map[string]processing.ProfileConfig) bool {
	for _, profile := range profiles {
		for _, binding := range profile.Profile.Embeddings {
			provider := profile.EmbeddingProviders[binding.Name]
			if binding.InputKind == document.EmbeddingInputImage && provider != nil && provider.Descriptor().SupportsTextQuery {
				return true
			}
		}
	}
	return false
}

func hasConsentedTextQuery(ctx context.Context, catalog *store.Store, profiles map[string]processing.ProfileConfig) (bool, *time.Time, error) {
	var latest *time.Time
	consented := false
	for _, profile := range profiles {
		_, fingerprints, err := document.CanonicalProfile(profile.Profile)
		if err != nil {
			return false, nil, err
		}
		for _, binding := range profile.Profile.Embeddings {
			provider := profile.EmbeddingProviders[binding.Name]
			if binding.InputKind == document.EmbeddingInputImage || provider == nil || !provider.Descriptor().SupportsTextQuery {
				continue
			}
			authorization, err := catalog.AuthorizeProviderOperation(ctx, store.ProviderOperationAuthorizationRequest{Principal: "daemon:operator", Scope: "document-processing", ProfileFingerprint: fingerprints.Profile, DisclosureFingerprint: binding.DisclosureFingerprint, InputClasses: []string{"query_text"}})
			if err == nil {
				consented = true
				expiry := authorization.ExpiresAt()
				if expiry == nil {
					return true, nil, nil
				}
				if latest == nil || expiry.After(*latest) {
					latest = expiry
				}
				continue
			}
			if !errors.Is(err, store.ErrProcessingConsentRequired) && !errors.Is(err, store.ErrProcessingConsentExpired) && !errors.Is(err, store.ErrProcessingConsentRevoked) {
				return false, nil, err
			}
		}
	}
	return consented, latest, nil
}

var installPhotoRuntime = embedlocal.Install
var resolvePhotoRuntimeModel = resolvePhotoModel

func (p *photoSetup) startModels(ctx context.Context, _ bool, _ string) error {
	dir, err := embedlocal.DefaultDir()
	if err != nil {
		return fmt.Errorf("find embeddings directory: %w", err)
	}
	installation, err := installPhotoRuntime(ctx, embedlocal.InstallOptions{DataDir: dir, Model: embedlocal.TextModel, Confirm: func(context.Context, int64) (bool, error) { p.setState("models_downloading"); return true, nil }})
	if err != nil {
		return fmt.Errorf("install photo model runtime: %w", err)
	}
	p.setState("models_starting")
	return resolveAndStartPhotos(ctx, installation, func(ctx context.Context, installation embedlocal.Installation) (string, error) {
		return p.resolveModel(ctx, installation, resolvePhotoRuntimeModel)
	}, func(ctx context.Context) error {
		return startWithRestart(ctx, localEmbeddingOrigin, stopOldEmbeddingServer, embedlocal.TextModel, func(context.Context, int64) (bool, error) { return true, nil })
	})
}

func (p *photoSetup) resolveModel(ctx context.Context, installation embedlocal.Installation, resolve func(context.Context, embedlocal.Installation, bool) (string, error)) (string, error) {
	id, err := resolve(ctx, installation, true)
	if err == nil || ctx.Err() != nil {
		return id, err
	}
	p.setState("models_downloading")
	id, err = resolve(ctx, installation, false)
	if err == nil {
		p.setState("models_starting")
	}
	return id, err
}

func resolvePhotoModel(ctx context.Context, installation embedlocal.Installation, offline bool) (string, error) {
	args := []string{"--data-dir", installation.DataDir, "--resolve-model", config.LocalPhotosModel}
	if offline {
		args = append(args, "--offline")
	}
	cmd := consolewindow.CommandContext(ctx, installation.Executable, args...)
	cmd.WaitDelay = 5 * time.Second
	output, err := cmd.Output()
	if err != nil {
		if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
			return "", fmt.Errorf("resolve photo model: %w: %s", err, strings.TrimSpace(string(exitErr.Stderr)))
		}
		return "", fmt.Errorf("resolve photo model: %w", err)
	}
	return strings.TrimSpace(string(output)), nil
}

func resolveAndStartPhotos(ctx context.Context, installation embedlocal.Installation, resolve func(context.Context, embedlocal.Installation) (string, error), start func(context.Context) error) error {
	id, err := resolve(ctx, installation)
	if err != nil {
		return err
	}
	if id != config.LocalPhotosModelID {
		return fmt.Errorf("unexpected photo model identity: %s", id)
	}
	return start(ctx)
}

type photoSetup struct {
	mu             sync.Mutex
	running, ready bool
	state          string
	eligible       func(context.Context) (bool, error)
	active         func(context.Context) (bool, error)
	initialize     func(context.Context) (bool, error)
	jobs           *jobs.Supervisor
}

func (p *photoSetup) setState(state string) {
	p.mu.Lock()
	p.state = state
	p.mu.Unlock()
}

func (p *photoSetup) status() string {
	if p == nil {
		return ""
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.state
}

func (p *photoSetup) start(ctx context.Context) string {
	eligible, err := p.eligible(ctx)
	if err != nil {
		return "provider_unavailable"
	}
	if !eligible {
		return "consent_required"
	}
	active, err := p.active(ctx)
	if err != nil {
		return "provider_unavailable"
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.ready && active {
		return ""
	}
	p.ready = false
	if p.running {
		if active {
			return ""
		}
		return p.state
	}
	reason := "models_starting"
	if p.state == "provider_unavailable" {
		reason = "provider_unavailable"
	}
	p.running = true
	p.state = "models_starting"
	err = p.jobs.StartTransient("setup:local-photos", func(ctx context.Context) error {
		active, err := p.initialize(ctx)
		p.mu.Lock()
		p.running = false
		p.ready = active && err == nil
		p.state = ""
		if err != nil {
			p.state = "provider_unavailable"
		}
		p.mu.Unlock()
		if active && err == nil {
			p.jobs.Wake()
		}
		return err
	})
	if err != nil {
		p.running = false
		p.state = "provider_unavailable"
		return "provider_unavailable"
	}
	if active {
		return ""
	}
	return reason
}
