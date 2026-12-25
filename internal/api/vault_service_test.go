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

// uploadRequest is a five-byte "hello" upload of the given node name.
func uploadRequest(t *testing.T, base string, rootID int64, name string, body io.Reader) *http.Request {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
		fmt.Sprintf("%s/api/v1/uploads?parent_id=%d&name=%s", base, rootID, name), body)
	require.NoError(t, err)
	req.Header.Set("Content-Type", "multipart/form-data; boundary=test")
	req.Header.Set(BlobHashHeader, fmt.Sprintf("%x", sha256.Sum256([]byte("hello"))))
	req.Header.Set(BlobSizeHeader, "5")
	return req
}

// multipartHello is the part that carries "hello" under filename, without the
// closing boundary.
func multipartHello(filename string) string {
	return fmt.Sprintf("--test\r\nContent-Disposition: form-data; name=\"file\"; filename=\"%s\"\r\n\r\nhello", filename)
}

// stalledUpload is an upload whose client has sent a prefix of the body and
// keeps the request open.
type stalledUpload struct {
	writer *io.PipeWriter
	done   chan *http.Response
}

func startStalledUpload(t *testing.T, handler http.Handler, rootID int64, name, prefix string) stalledUpload {
	t.Helper()
	server := httptest.NewTestServer(t, handler)
	reader, writer := io.Pipe()
	t.Cleanup(func() { _ = writer.Close() })
	req := uploadRequest(t, "http://example.com", rootID, name, reader)
	done := make(chan *http.Response, 1)
	go func() { resp, _ := server.Client().Do(req); done <- resp }()
	_, err := io.WriteString(writer, prefix)
	require.NoError(t, err)
	return stalledUpload{writer: writer, done: done}
}

// requireReply requires a reply with status while the body is still open.
func (u stalledUpload) requireReply(t *testing.T, status int, failure string) {
	t.Helper()
	synctest.Wait()
	select {
	case resp := <-u.done:
		require.NotNil(t, resp)
		require.Equal(t, status, resp.StatusCode)
		_ = resp.Body.Close()
	default:
		_ = u.writer.Close()
		if resp := <-u.done; resp != nil {
			_ = resp.Body.Close()
		}
		t.Fatal(failure)
	}
}

type rejectingUploadDeadlineWriter struct{ http.ResponseWriter }

func (w rejectingUploadDeadlineWriter) SetReadDeadline(deadline time.Time) error {
	if !deadline.IsZero() {
		return errors.New("cannot set read deadline")
	}
	return http.NewResponseController(w.ResponseWriter).SetReadDeadline(deadline)
}

// Without a working read deadline the service cannot bound a stalled body, so it
// refuses the upload instead of reading it.
func TestVaultServiceRejectsStalledBodyWithoutAReadDeadline(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name string
		wrap func(http.ResponseWriter) http.ResponseWriter
	}{
		{"no deadline support", func(w http.ResponseWriter) http.ResponseWriter { return opaqueResponseWriter{w} }},
		{"deadline installation fails", func(w http.ResponseWriter) http.ResponseWriter { return rejectingUploadDeadlineWriter{w} }},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				deps := vaultServiceDeps(t, VaultUpload)
				service, err := NewVaultService(deps)
				require.NoError(t, err)
				handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					service.Handler().ServeHTTP(test.wrap(w), r)
				})
				upload := startStalledUpload(t, handler, deps.Store.RootID(), "test.txt", "--test\r\n")
				upload.requireReply(t, http.StatusServiceUnavailable, "server waited for the rest of the request body")
			})
		})
	}
}

func TestVaultServiceTimesOutAfterMultipartEndWithoutFinalChunk(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		deps := vaultServiceDeps(t, VaultUpload)
		service, err := NewVaultService(deps)
		require.NoError(t, err)
		name := strings.Repeat("a", 4000)
		upload := startStalledUpload(t, service.Handler(), deps.Store.RootID(), name, multipartHello(name)+"\r\n--test--\r\n")
		synctest.Wait()
		time.Sleep(5 * time.Minute)
		upload.requireReply(t, http.StatusRequestTimeout, "server waited for the final HTTP chunk")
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
	body := multipartHello(name) + "\r\n--test--\r\n"
	resp, err := server.Client().Do(uploadRequest(t, server.URL, deps.Store.RootID(), name, strings.NewReader(body)))
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusCreated, resp.StatusCode)
}

// A name the service can refuse early is refused without waiting for the rest of
// the body, and the refusal releases the mutation lock.
func TestVaultServiceRejectsStalledBadNames(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("a", 4000)
	for _, test := range []struct{ name, node, prefix string }{
		{"mismatched long filename", long, multipartHello(strings.Repeat("b", 4000)) + "\r\n--test--\r\n"},
		{"invalid long name", long + "%2Fbad", "--test\r\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				deps := vaultServiceDeps(t, VaultUpload)
				finished := make(chan struct{})
				deps.Mutate = func(_ context.Context, fn func() error) error {
					defer close(finished)
					return fn()
				}
				service, err := NewVaultService(deps)
				require.NoError(t, err)
				upload := startStalledUpload(t, service.Handler(), deps.Store.RootID(), test.node, test.prefix)
				synctest.Wait()
				time.Sleep(5 * time.Minute)
				upload.requireReply(t, http.StatusUnprocessableEntity, "server waited for the unfinished request body")
				select {
				case <-finished:
				default:
					t.Fatal("upload held the mutation lock after rejection")
				}
			})
		})
	}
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
		upload := startStalledUpload(t, service.Handler(), deps.Store.RootID(), "a.txt", multipartHello("b.txt"))
		<-entered
		competingWrite := make(chan error, 1)
		go func() { competingWrite <- deps.Mutate(t.Context(), func() error { return nil }) }()
		synctest.Wait()
		time.Sleep(time.Second)
		upload.requireReply(t, http.StatusUnprocessableEntity, "server waited for the unfinished request body")
		select {
		case err := <-competingWrite:
			require.NoError(t, err)
		default:
			t.Fatal("competing write remained blocked after rejection")
		}
	})
}
