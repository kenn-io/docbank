package docbank

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"go.kenn.io/docbank/internal/api"
)

// HTTPCapability names a class of vault routes a host chooses to serve.
type HTTPCapability string

const (
	// HTTPRead serves browsing, search, and document and version reads.
	HTTPRead HTTPCapability = "read"
	// HTTPUpload serves digest-checked file uploads.
	HTTPUpload HTTPCapability = "upload"
)

// HTTPRoute is one route an HTTPService serves.
type HTTPRoute struct {
	Method     string
	Path       string
	Capability HTTPCapability
}

// HTTPServiceOptions selects what an HTTPService serves.
type HTTPServiceOptions struct {
	// Capabilities selects the routes to serve. At least one is required.
	// Routes of a capability left out do not exist on the service.
	Capabilities []HTTPCapability

	// CommitUpload, when set, decides whether a received and verified upload
	// commits. An upload can stream for a long time, so a check made when the
	// request arrived may no longer hold when its bytes are complete. The
	// service calls CommitUpload at that point. Call commit to let the upload
	// take effect; hold a lock around the call to give a withdrawal of the
	// uploader's access and the commit a definite order. Returning nil without
	// calling commit refuses the upload, and the client receives 403 with
	// code upload_refused. Returning an error without calling commit means
	// the decision could not be made, and the client receives 503 with code
	// upload_undecided so that it retries. In both cases the upload's bytes
	// are removed.
	CommitUpload func(ctx context.Context, commit func() error) error

	// Logger receives request failures. Nil uses slog.Default.
	Logger *slog.Logger
}

// HTTPService serves Docbank's HTTP API for this vault to a program that
// embeds it. It starts no listener and keeps no sessions, cookies, or API
// key. It authenticates nobody: the host admits each request, then calls
// ServeHTTP. Every response is marked as a download that a browser may not
// sniff or run, so a stored HTML or SVG document cannot act on the host's
// origin. Requests are served at their /api/v1 paths, so a host that
// mounts the service under a prefix strips the prefix first.
//
// The service lives as long as its vault. After Close it answers 503.
type HTTPService struct {
	vault   *Vault
	handler http.Handler
	routes  []HTTPRoute
}

// NewHTTPService builds the service for opts.Capabilities. It fails when a
// route it would serve has no capability classification.
func (v *Vault) NewHTTPService(opts HTTPServiceOptions) (*HTTPService, error) {
	if v == nil {
		return nil, ErrClosed
	}
	capabilities := make([]api.VaultCapability, len(opts.Capabilities))
	for i, capability := range opts.Capabilities {
		capabilities[i] = api.VaultCapability(capability)
	}
	inner, err := api.NewVaultService(api.VaultServiceDeps{
		Store: v.metadata, Blobs: v.blobs, Logger: opts.Logger,
		Capabilities: capabilities, CommitUpload: opts.CommitUpload,
		RemoveUncommittedUpload: v.removeUnrecordedLoose,
		// Uploads wait their turn with every other writer to this vault.
		Mutate: func(ctx context.Context, fn func() error) error {
			if err := v.mutation.Lock(ctx); err != nil {
				return err
			}
			defer v.mutation.Unlock()
			return fn()
		},
	})
	if err != nil {
		return nil, err
	}
	service := &HTTPService{vault: v, handler: inner.Handler()}
	for _, route := range inner.Routes() {
		service.routes = append(service.routes, HTTPRoute{
			Method: route.Method, Path: route.Path, Capability: HTTPCapability(route.Capability),
		})
	}
	return service, nil
}

// Routes lists the served routes in path and method order.
func (s *HTTPService) Routes() []HTTPRoute {
	return append([]HTTPRoute(nil), s.routes...)
}

// ServeHTTP serves one admitted request. The vault stays open until it
// returns.
func (s *HTTPService) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if err := s.vault.begin(r.Context()); err != nil {
		status := http.StatusServiceUnavailable
		if !errors.Is(err, ErrClosed) && !errors.Is(err, ErrOwnershipLost) {
			status = http.StatusRequestTimeout
		}
		http.Error(w, http.StatusText(status), status)
		return
	}
	defer s.vault.lifecycle.RUnlock()
	ctx, release := s.vault.owned.WhileHeld(r.Context())
	defer func() { _ = release(nil) }()
	s.handler.ServeHTTP(w, r.WithContext(ctx))
}
