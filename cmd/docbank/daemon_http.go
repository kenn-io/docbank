package main

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"go.kenn.io/docbank/internal/daemonconn"
	docmcp "go.kenn.io/docbank/internal/mcp"
)

type servingHTTP struct {
	name     string
	server   *http.Server
	listener net.Listener
	// drainedFirst marks the dedicated MCP server, which drainMCP shuts down.
	drainedFirst bool
}

const mcpHTTPPath = "/mcp"

// drainHTTPServer shuts server down, force-closing it when ctx ends first so
// stalled handlers see their request contexts canceled.
func drainHTTPServer(server *http.Server) func(context.Context) error {
	return func(ctx context.Context) error {
		err := server.Shutdown(ctx)
		if err != nil {
			_ = server.Close()
		}
		return err
	}
}

// withMCPRoute serves hosted MCP and its public icon aliases ahead of the API
// middleware. The MCP transport applies its own bearer, Host, and Origin checks.
func withMCPRoute(api, mcp http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case mcpHTTPPath, docmcp.OriginalDownloadPath, "/icon.png", "/favicon.ico":
			mcp.ServeHTTP(w, r)
			return
		}
		api.ServeHTTP(w, r)
	})
}

// mcpDrainTimeout caps the MCP drain so the API keeps the rest of the request
// grace period for processing, sessions, and its own listeners.
const mcpDrainTimeout = daemonconn.HTTPDrainTimeout / 2

// daemonHTTP serves the daemon's listeners and stops them in a fixed order.
type daemonHTTP struct {
	servers []servingHTTP
	// drainMCP is nil when the daemon does not host MCP.
	drainMCP    func(context.Context) error
	stopJobs    func()
	shutdownAPI func(context.Context) error

	handlers *handlerJoin
	serving  sync.WaitGroup
	mu       sync.Mutex
	serveErr error
}

// newDaemonHTTP wraps every server's handler so that drain can end and join
// the requests that outlive the grace period.
func newDaemonHTTP(servers []servingHTTP, drainMCP func(context.Context) error,
	stopJobs func(), shutdownAPI func(context.Context) error,
) *daemonHTTP {
	h := &daemonHTTP{
		servers: servers, drainMCP: drainMCP, stopJobs: stopJobs, shutdownAPI: shutdownAPI,
		handlers: newHandlerJoin(),
	}
	for _, running := range servers {
		running.server.Handler = h.handlers.wrap(running.name, running.server.Handler)
	}
	return h
}

// serve starts serving every listener. failed runs when a server stops
// serving for any reason but its shutdown: the daemon does not carry on
// without one of its listeners.
func (h *daemonHTTP) serve(failed func()) {
	for _, running := range h.servers {
		h.serving.Go(func() {
			err := running.server.Serve(running.listener)
			if errors.Is(err, http.ErrServerClosed) {
				return
			}
			h.mu.Lock()
			if h.serveErr == nil {
				h.serveErr = fmt.Errorf("daemon %s server: %w", running.name, err)
			}
			h.mu.Unlock()
			failed()
		})
	}
}

// drain stops the listeners and returns once no request handler is running,
// or names the servers whose handlers are when ctx ends first.
//
// Requests in flight get a grace period of daemonconn.HTTPDrainTimeout to
// finish. MCP reads drain first, for at most half of it, while the API they
// call can still answer. After the grace period every remaining request
// context is canceled and its connection closed. ctx is the deadline of the
// whole shutdown: the grace period is a share of it.
func (h *daemonHTTP) drain(ctx context.Context) error {
	h.stopJobs()
	grace, cancelGrace := context.WithTimeout(ctx, daemonconn.HTTPDrainTimeout)
	defer cancelGrace()
	var shutdownErr error
	if h.drainMCP != nil {
		mcpCtx, cancelMCP := context.WithTimeout(grace, mcpDrainTimeout)
		err := h.drainMCP(mcpCtx)
		cancelMCP()
		if err != nil {
			shutdownErr = fmt.Errorf("draining daemon MCP HTTP requests: %w", err)
		}
	}
	shutdownErr = errors.Join(shutdownErr, h.shutdownAPI(grace))
	for _, running := range h.servers {
		if running.drainedFirst {
			continue
		}
		if err := running.server.Shutdown(grace); err != nil {
			_ = running.server.Close()
			shutdownErr = errors.Join(shutdownErr,
				fmt.Errorf("draining daemon %s requests: %w", running.name, err))
		}
	}
	h.handlers.cancel()
	h.serving.Wait()
	h.mu.Lock()
	serveErr := h.serveErr
	h.mu.Unlock()
	return errors.Join(serveErr, shutdownErr, h.handlers.wait(ctx))
}

// handlerJoin tracks the request handlers that are running. net/http stops
// waiting for a handler once its connection is closed or hijacked, so the
// daemon keeps its own count: nothing a handler uses may be released while
// the handler runs.
type handlerJoin struct {
	base   context.Context
	cancel context.CancelFunc

	mu      sync.Mutex
	running map[string]int
	idle    chan struct{} // closed while no handler is running
}

func newHandlerJoin() *handlerJoin {
	// Requests outlive the signal that begins shutdown: they keep running
	// through the grace period, until drain cancels this root.
	base, cancel := context.WithCancel(context.Background())
	idle := make(chan struct{})
	close(idle)
	return &handlerJoin{base: base, cancel: cancel, running: map[string]int{}, idle: idle}
}

func (j *handlerJoin) wrap(name string, next http.Handler) http.Handler {
	if next == nil {
		next = http.DefaultServeMux
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		j.mu.Lock()
		if len(j.running) == 0 {
			j.idle = make(chan struct{})
		}
		j.running[name]++
		j.mu.Unlock()
		defer func() {
			j.mu.Lock()
			if j.running[name]--; j.running[name] == 0 {
				delete(j.running, name)
			}
			if len(j.running) == 0 {
				close(j.idle)
			}
			j.mu.Unlock()
		}()
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		stop := context.AfterFunc(j.base, cancel)
		defer stop()
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// wait blocks until no handler is running. When ctx ends first it names the
// servers that still have one.
func (j *handlerJoin) wait(ctx context.Context) error {
	j.mu.Lock()
	idle := j.idle
	j.mu.Unlock()
	select {
	case <-idle:
		return nil
	case <-ctx.Done():
	}
	j.mu.Lock()
	names := slices.Sorted(maps.Keys(j.running))
	j.mu.Unlock()
	if len(names) == 0 {
		return nil
	}
	return fmt.Errorf("daemon request handlers did not stop: %s: %w", strings.Join(names, ", "), context.Cause(ctx))
}

// newDaemonHTTPServer returns a server whose requests keep running after the
// signal that begins shutdown, so that drain decides when they end.
func newDaemonHTTPServer(handler http.Handler) *http.Server {
	return &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second}
}
