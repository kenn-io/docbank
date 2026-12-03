package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"runtime"
	"sync"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/emailpdf"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/jobs"
	"go.kenn.io/docbank/internal/processing"
	"go.kenn.io/docbank/internal/store"
)

var (
	emailPDFQualifyFunc            = configureEmailPDF
	errEmailPDFUnavailableSentinel = emailpdf.ErrUnavailable
)

type emailPDFState struct {
	mu                sync.RWMutex
	runtime           *processing.EmailPDFRuntime
	unavailableReason string
}

func (s *emailPDFState) status() (func(context.Context, document.EmailPDFRequest) (document.EmailPDFJob, error), string) {
	if s == nil {
		return nil, ""
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.runtime != nil {
		return s.runtime.Submit, ""
	}
	return nil, s.unavailableReason
}

func (s *emailPDFState) setReady(r *processing.EmailPDFRuntime) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.runtime = r
	s.unavailableReason = ""
}

func (s *emailPDFState) setUnavailable(reason string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.runtime = nil
	s.unavailableReason = reason
}

func validateEmailPDFConfig(cfg config.Config) error {
	if cfg.EmailPDF == nil {
		return nil
	}
	if runtime.GOOS != "linux" {
		return fmt.Errorf("%w: rendering requires a Linux daemon with a systemd user manager and bubblewrap", emailpdf.ErrUnavailable)
	}
	c := cfg.EmailPDF
	if err := emailpdf.ValidateBundleConfig(c.Chromium, c.Version, c.Bundle, c.BundleSHA256, c.Fonts, c.FontsSHA256); err != nil {
		return fmt.Errorf("configuring [email_pdf]: %w", err)
	}
	return nil
}

func startEmailPDFRuntime(
	cfg config.Config, supervisor *jobs.Supervisor, catalog *store.Store, blobs *blob.Store,
	decodeSpool, renderSpool string, registry *processing.RenditionRuntimeRegistry,
	gate *api.OperationGate, logger *slog.Logger,
) (*emailPDFState, error) {
	if cfg.EmailPDF == nil {
		registry.Seal()
		return nil, nil //nolint:nilnil // An omitted opt-in configuration intentionally has no runtime.
	}
	if err := validateEmailPDFConfig(cfg); err != nil {
		if errors.Is(err, emailpdf.ErrUnavailable) {
			registry.Seal()
			logger.Warn("email PDF rendering unavailable; retained downloads remain available", "error", err)
			return &emailPDFState{unavailableReason: err.Error()}, nil
		}
		return nil, err
	}
	state := &emailPDFState{
		unavailableReason: fmt.Sprintf("%s: runtime verification is in progress; check /api/v1/jobs and retry", emailpdf.ErrUnavailable),
	}
	if err := supervisor.StartWorker("probe:email-pdf", func(ctx context.Context) error {
		defer registry.Seal()
		if err := emailpdf.RecoverStale(ctx, renderSpool); err != nil {
			logger.Warn("email PDF staging retained; recovery will retry on the next start", "error", err)
		}
		r, err := emailPDFQualifyFunc(ctx, cfg, catalog, blobs, decodeSpool, renderSpool, registry)
		if err != nil {
			reason := err.Error()
			if !errors.Is(err, emailpdf.ErrUnavailable) {
				reason = fmt.Errorf("%w: %w", emailpdf.ErrUnavailable, err).Error()
			}
			state.setUnavailable(reason)
			logger.Warn("email PDF rendering unavailable; retained downloads remain available", "error", err)
			return err
		}
		state.setReady(r)
		if err := startRenditionWorker(supervisor, catalog, blobs, registry, 1, gate, logger); err != nil && !errors.Is(err, jobs.ErrClosed) {
			return err
		}
		return nil
	}); err != nil {
		return nil, err
	}
	return state, nil
}

func configureEmailPDF(ctx context.Context, cfg config.Config, catalog *store.Store, blobs *blob.Store, decodeSpool, renderSpool string, registry *processing.RenditionRuntimeRegistry) (*processing.EmailPDFRuntime, error) {
	if cfg.EmailPDF == nil {
		return nil, nil //nolint:nilnil // An omitted opt-in configuration intentionally has no runtime.
	}
	if err := validateEmailPDFConfig(cfg); err != nil {
		return nil, err
	}
	worker, err := os.Executable()
	if err != nil {
		return nil, err
	}
	workerHash, err := emailpdf.FileSHA256(worker)
	if err != nil {
		return nil, err
	}
	bubblewrap, lookupErr := exec.LookPath("bwrap")
	var bubblewrapHash string
	if lookupErr == nil {
		bubblewrapHash, err = emailpdf.FileSHA256(bubblewrap)
		if err != nil {
			return nil, err
		}
	} else {
		bubblewrap = ""
	}
	c := cfg.EmailPDF
	renderer, err := emailpdf.NewRuntime(emailpdf.RuntimeConfig{
		Worker: worker, WorkerSHA256: workerHash,
		Bubblewrap: bubblewrap, BubblewrapSHA256: bubblewrapHash,
		Chromium: c.Chromium, Version: c.Version,
		Bundle: c.Bundle, BundleSHA256: c.BundleSHA256,
		Fonts: c.Fonts, FontsSHA256: c.FontsSHA256, Spool: renderSpool,
	})
	if err != nil {
		return nil, fmt.Errorf("configuring [email_pdf]: %w", err)
	}
	if err := renderer.CheckAvailable(ctx); err != nil {
		return nil, err
	}
	if err := renderer.Probe(ctx); err != nil {
		return nil, fmt.Errorf("%w: Chromium startup probe failed; verify its version and allow its sandbox's nested user namespaces inside bubblewrap, including host AppArmor policy: %w", emailpdf.ErrUnavailable, err)
	}
	r := &processing.EmailPDFRuntime{
		Catalog: catalog, Blobs: blobs, Renderer: renderer, Spool: decodeSpool,
		Recipe: document.EmailPDFRecipeV1{
			Contract: document.EmailPDFContract, RendererVersion: c.Version,
			RendererSHA256: c.BundleSHA256, WorkerSHA256: workerHash,
			BubblewrapSHA256: bubblewrapHash, FontsSHA256: c.FontsSHA256, Paper: "A4",
		},
	}
	for _, paper := range []string{"A4", "Letter"} {
		recipe := r.Recipe
		recipe.Paper = paper
		d, err := document.EmailPDFDescriptor(recipe)
		if err != nil {
			return nil, err
		}
		if err = registry.Register(d.Fingerprint, r); err != nil {
			return nil, err
		}
	}
	return r, nil
}
