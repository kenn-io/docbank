package api

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/hostedvault"
	"go.kenn.io/docbank/internal/store"
)

type opaqueResponseWriter struct{ http.ResponseWriter }

func vaultServiceDeps(t *testing.T, capabilities ...VaultCapability) VaultServiceDeps {
	t.Helper()
	root := t.TempDir()
	metadata, err := store.Open(t.Context(), filepath.Join(root, "docbank.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, metadata.Close()) })
	blobs, err := blob.New(store.NewPackCatalog(metadata), filepath.Join(root, "blobs"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, blobs.Close()) })
	return VaultServiceDeps{
		Store: metadata, Blobs: blobs, Capabilities: capabilities,
		Mutate:                  func(_ context.Context, fn func() error) error { return fn() },
		RemoveUncommittedUpload: func(context.Context, string) error { return nil },
	}
}

// A route added to a served group without a classification must stop the
// service from being built, so it cannot reach a host unreviewed.
func TestVaultServiceRefusesAnUnclassifiedRoute(t *testing.T) {
	t.Parallel()
	deps := vaultServiceDeps(t, VaultRead, VaultUpload)
	_, err := newVaultService(deps, func(api huma.API) {
		huma.Register(api, huma.Operation{
			OperationID: "newlyAdded", Method: http.MethodDelete, Path: "/api/v1/nodes/{id}",
		}, func(context.Context, *struct {
			ID int64 `path:"id"`
		}) (*struct{}, error) {
			return &struct{}{}, nil
		})
	})
	require.ErrorContains(t, err, "DELETE /api/v1/nodes/{id} has no capability classification")
}

// A route classified for a capability the host left out must not be served
// just because some group registered it.
func TestVaultServiceRefusesARouteOfADisabledCapability(t *testing.T) {
	t.Parallel()
	deps := vaultServiceDeps(t, VaultRead)
	_, err := newVaultService(deps, registerUploadOpenAPI)
	require.ErrorContains(t, err, `POST /api/v1/uploads needs capability "upload"`)
}

// The daemon asks a provider for the access a vault route needs. Its answer
// must agree with the capability every served route is classified under, so a
// new upload route cannot be forwarded with read access.
func TestHostedForwardingAsksForTheAccessEachVaultRouteNeeds(t *testing.T) {
	t.Parallel()
	service, err := NewVaultService(vaultServiceDeps(t, VaultRead, VaultUpload))
	require.NoError(t, err)
	require.NotEmpty(t, service.Routes())
	for _, route := range service.Routes() {
		require.Equal(t, route.Capability == VaultUpload, hostedvault.NeedsUpload(route.Method, route.Path),
			"%s %s", route.Method, route.Path)
	}
}

// A request to a hosted vault may run as long as the same request to the
// daemon's own vault, so verifying or downloading a large file through the
// daemon is not cut off where the native request would not be.
func TestHostedForwardingKeepsEachVaultRouteTimeout(t *testing.T) {
	t.Parallel()
	service, err := NewVaultService(vaultServiceDeps(t, VaultRead, VaultUpload))
	require.NoError(t, err)
	exempt := 0
	for _, route := range service.Routes() {
		native := httptest.NewRequestWithContext(t.Context(), route.Method, "/", nil)
		native.URL.Path = route.Path
		hosted := native.Clone(t.Context())
		hosted.URL.Path = hostedvault.Prefix + "/work/22222222-2222-4222-8222-222222222222" + route.Path
		require.Equal(t, timeoutExemptRequest(native), timeoutExemptRequest(hosted), "%s %s", route.Method, route.Path)
		if timeoutExemptRequest(native) {
			exempt++
		}
	}
	require.Positive(t, exempt)
}

func TestVaultServiceRejectsStalledBodyWithoutDeadlineSupport(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		deps := vaultServiceDeps(t, VaultUpload)
		service, err := NewVaultService(deps)
		require.NoError(t, err)
		server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			service.Handler().ServeHTTP(opaqueResponseWriter{w}, r)
		}))
		reader, writer := io.Pipe()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, fmt.Sprintf("http://example.com/api/v1/uploads?parent_id=%d&name=test.txt", deps.Store.RootID()), reader)
		require.NoError(t, err)
		req.Header.Set("Content-Type", "multipart/form-data; boundary=test")
		req.Header.Set(BlobHashHeader, fmt.Sprintf("%x", sha256.Sum256([]byte("hello"))))
		req.Header.Set(BlobSizeHeader, "5")
		done := make(chan *http.Response, 1)
		go func() { resp, _ := server.Client().Do(req); done <- resp }()
		_, err = io.WriteString(writer, "--test\r\n")
		require.NoError(t, err)
		synctest.Wait()
		select {
		case resp := <-done:
			require.NotNil(t, resp)
			require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
			_ = resp.Body.Close()
			_ = writer.Close()
		default:
			_ = writer.Close()
			resp := <-done
			if resp != nil {
				_ = resp.Body.Close()
			}
			t.Fatal("server waited for the rest of the request body")
		}
	})
}

type rejectingUploadDeadlineWriter struct{ http.ResponseWriter }

func (w rejectingUploadDeadlineWriter) SetReadDeadline(deadline time.Time) error {
	if !deadline.IsZero() {
		return errors.New("cannot set read deadline")
	}
	return http.NewResponseController(w.ResponseWriter).SetReadDeadline(deadline)
}

func TestVaultServiceRejectsStalledBodyWhenDeadlineInstallationFails(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		deps := vaultServiceDeps(t, VaultUpload)
		service, err := NewVaultService(deps)
		require.NoError(t, err)
		server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			service.Handler().ServeHTTP(rejectingUploadDeadlineWriter{w}, r)
		}))
		reader, writer := io.Pipe()
		defer func() { _ = writer.Close() }()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, fmt.Sprintf("http://example.com/api/v1/uploads?parent_id=%d&name=test.txt", deps.Store.RootID()), reader)
		require.NoError(t, err)
		req.Header.Set("Content-Type", "multipart/form-data; boundary=test")
		req.Header.Set(BlobHashHeader, fmt.Sprintf("%x", sha256.Sum256([]byte("hello"))))
		req.Header.Set(BlobSizeHeader, "5")
		done := make(chan *http.Response, 1)
		go func() { resp, _ := server.Client().Do(req); done <- resp }()
		_, err = io.WriteString(writer, "--test\r\n")
		require.NoError(t, err)
		synctest.Wait()
		select {
		case resp := <-done:
			require.NotNil(t, resp)
			require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
			_ = resp.Body.Close()
		default:
			_ = writer.Close()
			resp := <-done
			if resp != nil {
				_ = resp.Body.Close()
			}
			t.Fatal("server waited for the rest of the request body")
		}
	})
}

func TestVaultServiceTimesOutAfterMultipartEndWithoutFinalChunk(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		deps := vaultServiceDeps(t, VaultUpload)
		service, err := NewVaultService(deps)
		require.NoError(t, err)
		server := httptest.NewTestServer(t, service.Handler())
		reader, writer := io.Pipe()
		defer func() { _ = writer.Close() }()
		name := strings.Repeat("a", 4000)
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, fmt.Sprintf("http://example.com/api/v1/uploads?parent_id=%d&name=%s", deps.Store.RootID(), name), reader)
		require.NoError(t, err)
		req.Header.Set("Content-Type", "multipart/form-data; boundary=test")
		req.Header.Set(BlobHashHeader, fmt.Sprintf("%x", sha256.Sum256([]byte("hello"))))
		req.Header.Set(BlobSizeHeader, "5")
		done := make(chan *http.Response, 1)
		go func() { resp, _ := server.Client().Do(req); done <- resp }()
		_, err = fmt.Fprintf(writer, "--test\r\nContent-Disposition: form-data; name=\"file\"; filename=\"%s\"\r\n\r\nhello\r\n--test--\r\n", name)
		require.NoError(t, err)
		synctest.Wait()
		time.Sleep(5 * time.Minute)
		synctest.Wait()
		select {
		case resp := <-done:
			require.NotNil(t, resp)
			require.Equal(t, http.StatusRequestTimeout, resp.StatusCode)
			_ = resp.Body.Close()
		default:
			_ = writer.Close()
			resp := <-done
			if resp != nil {
				_ = resp.Body.Close()
			}
			t.Fatal("server waited for the final HTTP chunk")
		}
	})
}

func TestVaultServiceAcceptsCompletedMultipartWithLongName(t *testing.T) {
	t.Parallel()
	deps := vaultServiceDeps(t, VaultUpload)
	service, err := NewVaultService(deps)
	require.NoError(t, err)
	server := httptest.NewServer(service.Handler())
	t.Cleanup(server.Close)
	name := strings.Repeat("a", 4000)
	body := fmt.Sprintf("--test\r\nContent-Disposition: form-data; name=\"file\"; filename=\"%s\"\r\n\r\nhello\r\n--test--\r\n", name)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, fmt.Sprintf("%s/api/v1/uploads?parent_id=%d&name=%s", server.URL, deps.Store.RootID(), name), strings.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "multipart/form-data; boundary=test")
	req.Header.Set(BlobHashHeader, fmt.Sprintf("%x", sha256.Sum256([]byte("hello"))))
	req.Header.Set(BlobSizeHeader, "5")
	resp, err := server.Client().Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusCreated, resp.StatusCode)
}

func TestVaultServiceRejectsStalledMismatchedLongFilename(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		deps := vaultServiceDeps(t, VaultUpload)
		finished := make(chan struct{})
		deps.Mutate = func(_ context.Context, fn func() error) error {
			defer close(finished)
			return fn()
		}
		service, err := NewVaultService(deps)
		require.NoError(t, err)
		server := httptest.NewTestServer(t, service.Handler())
		reader, writer := io.Pipe()
		defer func() { _ = writer.Close() }()
		name := strings.Repeat("a", 4000)
		filename := strings.Repeat("b", 4000)
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, fmt.Sprintf("http://example.com/api/v1/uploads?parent_id=%d&name=%s", deps.Store.RootID(), name), reader)
		require.NoError(t, err)
		req.Header.Set("Content-Type", "multipart/form-data; boundary=test")
		req.Header.Set(BlobHashHeader, fmt.Sprintf("%x", sha256.Sum256([]byte("hello"))))
		req.Header.Set(BlobSizeHeader, "5")
		done := make(chan *http.Response, 1)
		go func() { resp, _ := server.Client().Do(req); done <- resp }()
		_, err = fmt.Fprintf(writer, "--test\r\nContent-Disposition: form-data; name=\"file\"; filename=\"%s\"\r\n\r\nhello\r\n--test--\r\n", filename)
		require.NoError(t, err)
		synctest.Wait()
		select {
		case resp := <-done:
			require.NotNil(t, resp)
			require.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode)
			_ = resp.Body.Close()
		case <-time.After(5 * time.Minute):
			_ = writer.Close()
			resp := <-done
			if resp != nil {
				_ = resp.Body.Close()
			}
			t.Fatal("server waited for the unfinished request body")
		}
		select {
		case <-finished:
		default:
			t.Fatal("upload held the mutation lock after rejection")
		}
	})
}

func TestVaultServiceRejectsStalledMismatchedFilename(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		deps := vaultServiceDeps(t, VaultUpload)
		var mu sync.Mutex
		entered := make(chan struct{}, 1)
		deps.Mutate = func(_ context.Context, fn func() error) error {
			mu.Lock()
			defer mu.Unlock()
			select {
			case entered <- struct{}{}:
			default:
			}
			return fn()
		}
		service, err := NewVaultService(deps)
		require.NoError(t, err)
		server := httptest.NewTestServer(t, service.Handler())
		reader, writer := io.Pipe()
		defer func() { _ = writer.Close() }()
		name := "a.txt"
		filename := "b.txt"
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, fmt.Sprintf("http://example.com/api/v1/uploads?parent_id=%d&name=%s", deps.Store.RootID(), name), reader)
		require.NoError(t, err)
		req.Header.Set("Content-Type", "multipart/form-data; boundary=test")
		req.Header.Set(BlobHashHeader, fmt.Sprintf("%x", sha256.Sum256([]byte("hello"))))
		req.Header.Set(BlobSizeHeader, "5")
		done := make(chan *http.Response, 1)
		go func() { resp, _ := server.Client().Do(req); done <- resp }()
		_, err = fmt.Fprintf(writer, "--test\r\nContent-Disposition: form-data; name=\"file\"; filename=\"%s\"\r\n\r\nhello", filename)
		require.NoError(t, err)
		<-entered
		competingWrite := make(chan error, 1)
		go func() { competingWrite <- deps.Mutate(t.Context(), func() error { return nil }) }()
		synctest.Wait()
		select {
		case resp := <-done:
			require.NotNil(t, resp)
			require.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode)
			_ = resp.Body.Close()
		case <-time.After(time.Second):
			_ = writer.Close()
			resp := <-done
			if resp != nil {
				_ = resp.Body.Close()
			}
			t.Fatal("server waited for the unfinished request body")
		}
		select {
		case err := <-competingWrite:
			require.NoError(t, err)
		default:
			t.Fatal("competing write remained blocked after rejection")
		}
	})
}

func TestVaultServiceRejectsStalledInvalidLongName(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		deps := vaultServiceDeps(t, VaultUpload)
		finished := make(chan struct{})
		deps.Mutate = func(_ context.Context, fn func() error) error {
			defer close(finished)
			return fn()
		}
		service, err := NewVaultService(deps)
		require.NoError(t, err)
		server := httptest.NewTestServer(t, service.Handler())
		reader, writer := io.Pipe()
		defer func() { _ = writer.Close() }()
		name := strings.Repeat("a", 4000) + "%2Fbad"
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, fmt.Sprintf("http://example.com/api/v1/uploads?parent_id=%d&name=%s", deps.Store.RootID(), name), reader)
		require.NoError(t, err)
		req.Header.Set("Content-Type", "multipart/form-data; boundary=test")
		req.Header.Set(BlobHashHeader, fmt.Sprintf("%x", sha256.Sum256([]byte("hello"))))
		req.Header.Set(BlobSizeHeader, "5")
		done := make(chan *http.Response, 1)
		go func() { resp, _ := server.Client().Do(req); done <- resp }()
		_, err = io.WriteString(writer, "--test\r\n")
		require.NoError(t, err)
		synctest.Wait()
		select {
		case resp := <-done:
			require.NotNil(t, resp)
			require.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode)
			_ = resp.Body.Close()
		case <-time.After(5 * time.Minute):
			_ = writer.Close()
			resp := <-done
			if resp != nil {
				_ = resp.Body.Close()
			}
			t.Fatal("server waited for the unfinished request body")
		}
		select {
		case <-finished:
		default:
			t.Fatal("upload held the mutation lock after rejection")
		}
	})
}
