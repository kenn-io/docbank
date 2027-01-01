package daemonserver

import (
	"context"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/daemonconn"
	docmcp "go.kenn.io/docbank/internal/mcp"
)

func TestDaemonMCPHTTPDrainKeepsAPIAvailable(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		apiListener, mcpListener := newMemListener(), newMemListener()
		internalAPI := newMemListener()
		mcpClient := mcpListener.client()
		connection := daemonconn.NewInProcess("http://api", "synthetic-key", internalAPI.DialContext)
		apiHTTP := &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "synthetic-key", r.Header.Get("X-Api-Key"))
			assert.Equal(t, "/api/v1/vault", r.URL.Path)
			_, _ = w.Write([]byte(`{"vault_id":"synthetic-vault"}`))
		})}
		started, release := make(chan struct{}), make(chan struct{})
		releaseRead := sync.OnceFunc(func() { close(release) })
		t.Cleanup(releaseRead)
		mcpHTTP := &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(started)
			<-release
			transfer, err := connection.TransferConnection(r.Context())
			if err != nil {
				http.Error(w, "transfer failed", http.StatusInternalServerError)
				return
			}
			defer func() { _ = transfer.Close() }()
			vault, err := transfer.API().VaultIdentity(r.Context())
			if err != nil {
				http.Error(w, "API unavailable", http.StatusInternalServerError)
				return
			}
			_, _ = io.WriteString(w, vault.VaultID)
		})}
		stop, done := make(chan struct{}), make(chan error, 1)
		go func() {
			done <- serveDaemonHTTP(t.Context(), stop, []servingHTTP{
				{name: "API", server: apiHTTP, listener: apiListener},
				{name: "MCP API", server: &http.Server{Handler: apiHTTP.Handler, ReadHeaderTimeout: time.Second}, listener: internalAPI, internal: true},
				{name: "MCP HTTP", server: mcpHTTP, listener: mcpListener, drainedFirst: true},
			}, drainHTTPServer(mcpHTTP), func() {}, func(context.Context) error { return nil })
		}()
		t.Cleanup(func() {
			_ = mcpHTTP.Close()
			_ = apiHTTP.Close()
			_ = connection.Close()
			mcpClient.CloseIdleConnections()
		})
		result := make(chan string, 1)
		request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://mcp/", nil)
		require.NoError(t, err)
		go func() {
			response, err := mcpClient.Do(request)
			if err != nil {
				result <- err.Error()
				return
			}
			defer func() { _ = response.Body.Close() }()
			data, _ := io.ReadAll(response.Body)
			result <- string(data)
		}()
		<-started
		close(stop)
		// Only in-process reads remain available during the drain.
		synctest.Wait()
		require.True(t, mcpListener.isClosed(), "the MCP listener must close before the drain")
		assert.True(t, apiListener.isClosed(), "external API must close before MCP drains")
		releaseRead()
		assert.Equal(t, "synthetic-vault", <-result)
		require.NoError(t, <-done)
	})
}

func TestDaemonMCPHTTPSharedDrainKeepsAPIAvailable(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		listener := newMemListener()
		client := listener.client()
		internalAPI := newMemListener()
		apiClient := internalAPI.client()
		t.Cleanup(apiClient.CloseIdleConnections)
		const base = "http://daemon"
		api := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("synthetic-vault")) })
		started, release := make(chan struct{}), make(chan struct{})
		releaseRead := sync.OnceFunc(func() { close(release) })
		t.Cleanup(releaseRead)
		gate := docmcp.NewRequestGate()
		mcp := gate.Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(started)
			<-release
			request, requestErr := http.NewRequestWithContext(r.Context(), http.MethodGet, base+"/api", nil)
			if requestErr != nil {
				http.Error(w, "request failed", http.StatusInternalServerError)
				return
			}
			response, requestErr := apiClient.Do(request)
			if requestErr != nil {
				http.Error(w, "API unavailable", http.StatusInternalServerError)
				return
			}
			defer func() { _ = response.Body.Close() }()
			_, _ = io.Copy(w, response.Body)
		}))
		server := &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: withMCPRoute(api, mcp)}
		t.Cleanup(func() { _ = server.Close(); client.CloseIdleConnections() })
		stop, done := make(chan struct{}), make(chan error, 1)
		go func() {
			done <- serveDaemonHTTP(t.Context(), stop, []servingHTTP{
				{name: "API", server: server, listener: listener},
				{name: "MCP API", server: &http.Server{Handler: api, ReadHeaderTimeout: time.Second}, listener: internalAPI, internal: true},
			}, gate.Shutdown, func() {}, func(context.Context) error { return nil })
		}()
		result := make(chan string, 1)
		request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, base+"/mcp", strings.NewReader("{}"))
		require.NoError(t, err)
		request.Header.Set("Content-Type", "application/json")
		go func() {
			response, err := client.Do(request)
			if err != nil {
				result <- err.Error()
				return
			}
			defer func() { _ = response.Body.Close() }()
			data, _ := io.ReadAll(response.Body)
			result <- string(data)
		}()
		<-started
		close(stop)
		// Once the drain starts, new MCP requests are refused on the shared port.
		synctest.Wait()
		assert.True(t, listener.isClosed(), "the shared listener must close before MCP drains")
		releaseRead()
		assert.Equal(t, "synthetic-vault", <-result)
		require.NoError(t, <-done)
	})
}

func TestDaemonMCPHTTPSharedDrainIsBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		listener := newMemListener()
		client := listener.client()
		started, canceled := make(chan struct{}), make(chan struct{})
		gate := docmcp.NewRequestGate()
		mcp := gate.Wrap(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			close(started)
			<-r.Context().Done()
			close(canceled)
		}))
		server := &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: withMCPRoute(http.NotFoundHandler(), mcp)}
		t.Cleanup(func() { _ = server.Close(); client.CloseIdleConnections() })
		stop, done := make(chan struct{}), make(chan error, 1)
		var apiShutdownErr error
		go func() {
			done <- serveDaemonHTTP(t.Context(), stop, []servingHTTP{{name: "API", server: server, listener: listener}},
				gate.Shutdown, func() {}, func(ctx context.Context) error {
					// The gate must cancel the stalled read before the API deadline.
					select {
					case <-canceled:
					case <-ctx.Done():
					}
					apiShutdownErr = ctx.Err()
					return nil
				})
		}()
		requestDone := make(chan struct{})
		request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://daemon/mcp", strings.NewReader("{}"))
		require.NoError(t, err)
		request.Header.Set("Content-Type", "application/json")
		go func() {
			defer close(requestDone)
			response, err := client.Do(request)
			if err == nil {
				_ = response.Body.Close()
			}
		}()
		<-started
		begun := time.Now()
		close(stop)
		err = <-done
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.ErrorContains(t, err, "draining daemon MCP HTTP requests")
		require.NoError(t, apiShutdownErr)
		assert.Less(t, time.Since(begun), daemonconn.HTTPDrainTimeout, "the MCP drain gives up within the daemon's drain budget")
		<-requestDone
	})
}

func TestDaemonMCPHTTPDrainIsBoundedAndClosesActiveRequests(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		listener := newMemListener()
		client := listener.client()
		started, canceled, jobsStopped := make(chan struct{}), make(chan struct{}), make(chan struct{})
		jobsStoppedBeforeCancel := false
		server := &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			close(started)
			<-r.Context().Done()
			select {
			case <-jobsStopped:
				jobsStoppedBeforeCancel = true
			default:
			}
			close(canceled)
		})}
		t.Cleanup(func() { _ = server.Close(); client.CloseIdleConnections() })
		stop, done := make(chan struct{}), make(chan error, 1)
		var apiShutdownErr error
		go func() {
			done <- serveDaemonHTTP(t.Context(), stop,
				[]servingHTTP{{name: "MCP HTTP", server: server, listener: listener, drainedFirst: true}},
				drainHTTPServer(server), func() { close(jobsStopped) },
				func(ctx context.Context) error { apiShutdownErr = ctx.Err(); return nil })
		}()
		requestDone := make(chan struct{})
		request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://mcp/", nil)
		require.NoError(t, err)
		go func() {
			defer close(requestDone)
			response, err := client.Do(request)
			if err == nil {
				_ = response.Body.Close()
			}
		}()
		<-started
		close(stop)
		require.ErrorIs(t, <-done, context.DeadlineExceeded)
		// A stalled MCP read must leave the API its own share of the deadline.
		require.NoError(t, apiShutdownErr)
		<-canceled
		assert.True(t, jobsStoppedBeforeCancel, "jobs stop before the MCP drain")
		<-requestDone
	})
}

func TestDaemonMCPHTTPServeFailurePropagatesAndDrainsAPI(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		listener, apiListener := newMemListener(), newMemListener()
		require.NoError(t, listener.Close())
		mcpHTTP, apiHTTP := &http.Server{ReadHeaderTimeout: 10 * time.Second}, &http.Server{ReadHeaderTimeout: 10 * time.Second}
		err := serveDaemonHTTP(t.Context(), nil, []servingHTTP{
			{name: "API", server: apiHTTP, listener: apiListener},
			{name: "MCP HTTP", server: mcpHTTP, listener: listener, drainedFirst: true},
		}, drainHTTPServer(mcpHTTP), func() {}, func(context.Context) error { return nil })
		require.ErrorIs(t, err, net.ErrClosed)
		require.ErrorContains(t, err, "daemon MCP HTTP server")
		// Shutdown can precede the API goroutine's entry into Serve, which then
		// closes the listener as it returns.
		synctest.Wait()
		assert.True(t, apiListener.isClosed(), "the API listener must be released")
	})
}
