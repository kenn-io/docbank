package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humago"

	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/store"
)

// VaultCapability names a class of vault routes a host chooses to serve.
type VaultCapability string

const (
	// VaultRead serves browsing, search, and document and version reads.
	VaultRead VaultCapability = "read"
	// VaultUpload serves digest-checked file uploads.
	VaultUpload VaultCapability = "upload"
)

// vaultRouteCapabilities classifies every route a vault service may serve. A
// route registered by a group and absent here fails service construction, so
// adding a route to a served group cannot expose it to hosts by accident.
var vaultRouteCapabilities = map[string]VaultCapability{
	"GET /api/v1/nodes/{id}":                    VaultRead,
	"GET /api/v1/nodes/{id}/versions":           VaultRead,
	"GET /api/v1/versions/{version_id}":         VaultRead,
	"GET /api/v1/versions/{version_id}/content": VaultRead,
	"GET /api/v1/content-references":            VaultRead,
	"GET /api/v1/path":                          VaultRead,
	"GET /api/v1/nodes/{id}/children":           VaultRead,
	"GET /api/v1/nodes/{id}/content":            VaultRead,
	// Verification re-hashes stored bytes and writes nothing.
	"POST /api/v1/nodes/{id}/verify":   VaultRead,
	"GET /api/v1/search/text-coverage": VaultRead,
	"GET /api/v1/search":               VaultRead,
	"GET /api/v1/documents":            VaultRead,
	"POST /api/v1/documents/resolve":   VaultRead,
	"POST /api/v1/uploads":             VaultUpload,
}

// VaultRoute is one route a vault service serves.
type VaultRoute struct {
	Method     string
	Path       string
	Capability VaultCapability
}

// VaultServiceDeps is what a vault service needs from the program embedding
// it. The service authenticates nobody: the host admits each request before
// passing it on.
type VaultServiceDeps struct {
	Store  *store.Store
	Blobs  *blob.Store
	Logger *slog.Logger // nil → slog.Default()

	// Capabilities selects the route groups to register. Routes of a
	// capability left out do not exist on the handler.
	Capabilities []VaultCapability

	// Mutate runs fn while the host's other writers to this vault are held
	// off. It is required with VaultUpload.
	Mutate func(ctx context.Context, fn func() error) error

	// CommitUpload, when set, decides whether a received and verified upload
	// commits. The host calls commit to let it, and may hold a lock around
	// the call so that withdrawing an uploader's access and a commit have a
	// definite order. Returning nil without calling commit refuses the
	// upload and the client receives 403. Returning an error without calling
	// commit means the host could not decide, and the client receives 503.
	// In both cases the upload's bytes are removed.
	CommitUpload func(ctx context.Context, commit func() error) error

	// RemoveUncommittedUpload deletes the stored bytes of an upload that did
	// not commit, unless the vault already records them. It runs inside
	// Mutate, so no other writer can be publishing the same bytes. It is
	// required with VaultUpload.
	RemoveUncommittedUpload func(ctx context.Context, hash string) error
}

// VaultService serves selected vault routes over an already-open vault. It
// has no listener, sessions, cookies, or API key of its own.
type VaultService struct {
	handler http.Handler
	routes  []VaultRoute
}

// NewVaultService registers the route groups for d.Capabilities.
func NewVaultService(d VaultServiceDeps) (*VaultService, error) {
	return newVaultService(d, nil)
}

func newVaultService(d VaultServiceDeps, extra func(huma.API)) (*VaultService, error) {
	if d.Store == nil || d.Blobs == nil {
		return nil, errors.New("vault service requires an open store and blob store")
	}
	if len(d.Capabilities) == 0 {
		return nil, errors.New("vault service requires at least one capability")
	}
	for _, capability := range d.Capabilities {
		if capability != VaultRead && capability != VaultUpload {
			return nil, fmt.Errorf("unknown vault capability %q", capability)
		}
	}
	upload := slices.Contains(d.Capabilities, VaultUpload)
	if upload && (d.Mutate == nil || d.RemoveUncommittedUpload == nil) {
		return nil, errors.New("vault service requires Mutate and RemoveUncommittedUpload to serve uploads")
	}
	if d.Logger == nil {
		d.Logger = slog.Default()
	}
	mux := http.NewServeMux()
	cfg := newHumaConfig()
	// The host owns its own documentation; serve no OpenAPI or schema routes.
	cfg.OpenAPIPath, cfg.DocsPath, cfg.SchemasPath = "", "", ""
	api := humago.New(mux, cfg)
	api.UseMiddleware(rejectDeclaredOversizeBodies(api, d.Logger))
	deps := Deps{
		Store: d.Store, Blobs: d.Blobs, Logger: d.Logger,
		CommitUpload: d.CommitUpload, RemoveUncommittedUpload: d.RemoveUncommittedUpload,
	}

	if slices.Contains(d.Capabilities, VaultRead) {
		registerReadRoutes(api, deps)
		registerDocumentQueryRoute(api, newDocumentQueryService(deps))
	}
	if upload {
		registerUploadOpenAPI(api)
		gate := NewOperationGate()
		mux.HandleFunc("POST /api/v1/uploads", func(w http.ResponseWriter, r *http.Request) {
			if limitUploadInactivity(w, r, d.Logger) == nil {
				return
			}
			err := d.Mutate(r.Context(), func() error {
				handleUpload(w, r, deps, gate)
				return nil
			})
			if err != nil {
				writeError(w, NewError(http.StatusServiceUnavailable, "unavailable", "the vault cannot accept writes now"))
			}
		})
	}
	if extra != nil {
		extra(api)
	}
	clearLongRunningBodyReadDeadlines(api)

	service := &VaultService{}
	for path, item := range api.OpenAPI().Paths {
		for _, operation := range []*huma.Operation{
			item.Get, item.Put, item.Post, item.Delete,
			item.Options, item.Head, item.Patch, item.Trace,
		} {
			if operation == nil {
				continue
			}
			capability, classified := vaultRouteCapabilities[operation.Method+" "+path]
			if !classified {
				return nil, fmt.Errorf("vault route %s %s has no capability classification", operation.Method, path)
			}
			if !slices.Contains(d.Capabilities, capability) {
				return nil, fmt.Errorf("vault route %s %s needs capability %q, which is not enabled", operation.Method, path, capability)
			}
			service.routes = append(service.routes, VaultRoute{Method: operation.Method, Path: path, Capability: capability})
		}
	}
	slices.SortFunc(service.routes, func(a, b VaultRoute) int {
		if a.Path != b.Path {
			if a.Path < b.Path {
				return -1
			}
			return 1
		}
		if a.Method < b.Method {
			return -1
		}
		if a.Method > b.Method {
			return 1
		}
		return 0
	})
	service.handler = recoverMiddleware(timeoutMiddleware(inertContentMiddleware(mux)), d.Logger)
	return service, nil
}

// Handler serves the registered routes at their /api/v1 paths. A host that
// mounts the service under a prefix strips the prefix first.
func (s *VaultService) Handler() http.Handler { return s.handler }

// Routes lists the served routes in path and method order.
func (s *VaultService) Routes() []VaultRoute { return slices.Clone(s.routes) }

// inertContentMiddleware keeps stored documents from running in a browser. A
// vault holds whatever was uploaded, including HTML and SVG, and the daemon
// serves it to API clients only. A host may put this service on an origin its
// own pages and cookies use, where a document opened in a tab would run
// script with the host's authority. Every response is therefore a download
// that the browser may neither sniff nor execute.
func inertContentMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		header := w.Header()
		header.Set("X-Content-Type-Options", "nosniff")
		header.Set("Content-Security-Policy", "default-src 'none'; sandbox")
		header.Set("Content-Disposition", "attachment")
		next.ServeHTTP(w, r)
	})
}
