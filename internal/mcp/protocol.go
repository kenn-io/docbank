// Package mcp implements Docbank's Model Context Protocol boundary.
package mcp

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"log/slog"
	"maps"
	"net/http"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/version"
)

const (
	// ProtocolVersion is the preferred MCP protocol version implemented by Docbank.
	ProtocolVersion = "2026-07-28"

	discoveryTTLMs = 60_000
)

// supportedProtocolVersions lists the MCP protocol versions Docbank accepts,
// newest first. 2026-07-28 uses server/discover and per-request metadata;
// earlier versions use the legacy initialize handshake.
var supportedProtocolVersions = []string{
	ProtocolVersion,
	"2025-11-25",
	"2025-06-18",
	"2025-03-26",
	"2024-11-05",
}

// Server owns the Docbank MCP server and its daemon lease.
type Server struct {
	sdk    *sdkmcp.Server
	daemon *daemonLease
	plans  *processingPlanRegistry
}

// ServerOptions fixes process-wide capabilities before the MCP server starts.
// The catalog never changes during the lifetime of a server.
type ServerOptions struct {
	AllowProcessing    bool
	AllowPackageWrites bool
	AllowPhotoEdits    bool
	AllowExportWrites  bool
	AllowReportWrites  bool
	AllowKataWrites    bool
	Logger             *slog.Logger
}

// NewServer creates a read-only Docbank MCP server.
func NewServer() *Server {
	return NewServerWithOptions(ServerOptions{})
}

// NewServerWithOptions creates a Docbank MCP server with a process-fixed
// catalog. Each family of write tools requires an explicit opt-in.
func NewServerWithOptions(options ServerOptions) *Server {
	return newServerWithOptionsAndDaemon(defaultImplementation(), options, newDaemonLease())
}

// NewServerWithConnection creates a server whose reads always use the supplied
// daemon connection, including retries. It never discovers or starts a daemon.
func NewServerWithConnection(connection *daemonconn.Connection, options ServerOptions) *Server {
	if connection == nil {
		panic("nil daemon connection")
	}
	lease := newDaemonLeaseWith(func(context.Context) (*daemonconn.Connection, error) {
		return connection, nil
	}, func(c *daemonconn.Connection) error { return c.Close() })
	lease.suppliedConnection = connection
	return newServerWithOptionsAndDaemon(defaultImplementation(), options, lease)
}

func defaultImplementation() *sdkmcp.Implementation {
	return &sdkmcp.Implementation{
		Name:        "docbank",
		Title:       "Docbank",
		Description: "Self-sovereign document system",
		Version:     version.Version,
		WebsiteURL:  "https://docbank.ai",
		Icons: []sdkmcp.Icon{{
			Source: serverIconSource, MIMEType: "image/png", Sizes: []string{"256x256"},
		}},
	}
}

func newServerWithOptions(implementation *sdkmcp.Implementation, options ServerOptions) *Server {
	return newServerWithOptionsAndDaemon(implementation, options, newDaemonLease())
}

func newServerWithOptionsAndDaemon(
	implementation *sdkmcp.Implementation, options ServerOptions, daemon *daemonLease,
) *Server {
	if implementation == nil {
		panic("nil MCP implementation")
	}
	if daemon == nil {
		panic("nil daemon lease")
	}
	logger := options.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}

	sdk := sdkmcp.NewServer(implementation, &sdkmcp.ServerOptions{
		Capabilities: &sdkmcp.ServerCapabilities{
			Resources: &sdkmcp.ResourceCapabilities{},
			Tools:     &sdkmcp.ToolCapabilities{},
		},
		Instructions:              catalogInstructions(options),
		SupportedProtocolVersions: supportedProtocolVersions,
	})
	plans := newProcessingPlanRegistry()
	registerToolCatalog(sdk, options, daemon, plans, logger)
	registerResourceSurface(sdk, daemon, logger)
	sdk.AddReceivingMiddleware(normalizeDiscovery)
	sdk.AddReceivingMiddleware(normalizeToolCatalog)
	sdk.AddReceivingMiddleware(normalizeResourceCatalogs)
	sdk.AddReceivingMiddleware(enforcePrivateResultCap(implementation, logger))
	return &Server{sdk: sdk, daemon: daemon, plans: plans}
}

func enforcePrivateResultCap(implementation *sdkmcp.Implementation, logger *slog.Logger) sdkmcp.Middleware {
	// Discovery carries the full branding. Repeated private-result identity
	// keeps its original size so adding an icon does not consume tool budgets.
	identity := *implementation
	identity.Icons = nil
	identity.WebsiteURL = ""
	return func(next sdkmcp.MethodHandler) sdkmcp.MethodHandler {
		return func(ctx context.Context, method string, request sdkmcp.Request) (sdkmcp.Result, error) {
			result, err := next(ctx, method, request)
			if err != nil || result == nil || (method != "tools/call" && method != "resources/read") {
				return result, err
			}
			if requestUsesCurrentProtocol(request) {
				metadata := make(map[string]any, len(result.GetMeta())+1)
				maps.Copy(metadata, result.GetMeta())
				if _, exists := metadata[sdkmcp.MetaKeyServerInfo]; !exists {
					metadata[sdkmcp.MetaKeyServerInfo] = &identity
				}
				result.SetMeta(metadata)
			}
			encoded, marshalErr := json.Marshal(result)
			if marshalErr != nil {
				return privateResultError(logger, method, request, marshalErr)
			}
			// The SDK adds the complete resultType after receiving middleware.
			const sdkResultTypeReserve = 64
			if len(encoded) > maxToolResponseBytes-sdkResultTypeReserve {
				return privateResultError(logger, method, request, errToolResultTooLarge)
			}
			return result, nil
		}
	}
}

func privateResultError(logger *slog.Logger, method string, request sdkmcp.Request,
	failure error,
) (sdkmcp.Result, error) {
	if call, ok := request.(*sdkmcp.CallToolRequest); ok && call.Params != nil {
		failure = reportResultError(call.Params.Name, failure)
	}
	logOperationError(logger, method, failure)
	if domain, known := domainToolError(failure); known {
		return domain, nil
	}
	return nil, sanitizedRPCError(failure)
}

func requestUsesCurrentProtocol(request sdkmcp.Request) bool {
	if request == nil || request.GetParams() == nil {
		return false
	}
	version, _ := request.GetParams().GetMeta()[sdkmcp.MetaKeyProtocolVersion].(string)
	return version >= ProtocolVersion
}

// DrainReceipts waits for miss receipts still in flight after their tool
// responses. Each delivery is bounded, so the wait is too. Call it once the
// transport accepts no more calls and before closing the daemon connection.
func (s *Server) DrainReceipts() {
	s.daemon.receipts.Wait()
}

// Run serves one MCP connection.
func (s *Server) Run(ctx context.Context, transport sdkmcp.Transport) error {
	if err := s.sdk.Run(ctx, transport); err != nil {
		return fmt.Errorf("run MCP server: %w", err)
	}
	return nil
}

// HTTPHandler returns the protocol-level stateless HTTP handler. Command,
// authentication, origin, and listener policy are added by the transport task.
func (s *Server) HTTPHandler() http.Handler {
	return s.httpHandler(false)
}

func (s *Server) httpHandler(disableLocalhostProtection bool) http.Handler {
	streamable := sdkmcp.NewStreamableHTTPHandler(func(*http.Request) *sdkmcp.Server {
		return s.sdk
	}, &sdkmcp.StreamableHTTPOptions{
		Stateless:                    true,
		DisableLocalhostProtection:   disableLocalhostProtection,
		JSONResponse:                 true,
		MaxRequestBodyBytes:          maxHTTPRequestBytes,
		PropagateRequestCancellation: true,
	})
	return http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		response = &noStoreResponseWriter{ResponseWriter: response}
		streamable.ServeHTTP(response, request)
	})
}

func normalizeDiscovery(next sdkmcp.MethodHandler) sdkmcp.MethodHandler {
	return func(ctx context.Context, method string, request sdkmcp.Request) (sdkmcp.Result, error) {
		result, err := next(ctx, method, request)
		if err != nil || method != "server/discover" {
			return result, err
		}
		discovery, ok := result.(*sdkmcp.DiscoverResult)
		if !ok {
			return nil, fmt.Errorf("server/discover returned %T", result)
		}
		discovery.TTLMs = discoveryTTLMs
		discovery.CacheScope = "public"
		return discovery, nil
	}
}

type noStoreResponseWriter struct {
	http.ResponseWriter
}

func (w *noStoreResponseWriter) WriteHeader(status int) {
	w.Header().Set("Cache-Control", "no-store")
	w.ResponseWriter.WriteHeader(status)
}

func (w *noStoreResponseWriter) Write(body []byte) (int, error) {
	w.Header().Set("Cache-Control", "no-store")
	return w.ResponseWriter.Write(body)
}

func (w *noStoreResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}
