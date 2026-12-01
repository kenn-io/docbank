package hostedvault_test

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/docbank/provider"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/hostedvault"
)

const credentialLife = 15 * time.Minute

// hostingService is a pretend service that hosts one vault. Its helper side
// answers exchanges; its HTTPS side serves the vault's mount.
type hostingService struct {
	t      *testing.T
	server *httptest.Server
	vault  provider.Vault

	mu sync.Mutex
	// now is the clock the service and the forwarder share.
	now      time.Time
	approved bool
	// served is the vault ID the mount's handshake reports.
	served uuid.UUID
	// opens maps an open's request ID to its latest credential.
	opens    map[uuid.UUID]grant
	asked    []provider.Request
	received []*http.Request
	bodies   []string
	next     int
	// ended makes the mount refuse every request the way a service does
	// after the owner withdraws access.
	ended bool
}

type grant struct {
	credential string
	generation int64
	actions    []provider.Action
}

func newHostingService(t *testing.T) *hostingService {
	t.Helper()
	service := &hostingService{
		t: t, vault: provider.Vault{ID: uuid.New(), Name: "Studio documents", VaultUUID: uuid.New()},
		now: time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC), opens: map[uuid.UUID]grant{},
	}
	service.served = service.vault.ID
	service.server = httptest.NewTLSServer(http.HandlerFunc(service.serveMount))
	t.Cleanup(service.server.Close)
	return service
}

func (s *hostingService) clock() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.now
}

func (s *hostingService) advance(d time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.now = s.now.Add(d)
}

func (s *hostingService) providers() (config.HostedProvidersFile, error) {
	return config.HostedProvidersFile{
		InstallationID: uuid.MustParse("11111111-1111-4111-8111-111111111111"),
		Providers: map[string]config.HostedProvider{"work": {
			Origin: s.server.URL, MountPrefix: "/documents", BrowserOrigin: "https://app.example.test",
			Helper: []string{"/usr/local/bin/example-helper"},
		}},
	}, nil
}

func (s *hostingService) mount() string { return s.server.URL + "/documents/" + s.vault.ID.String() }

// exchange answers the helper side.
func (s *hostingService) exchange(_ context.Context, _ []string, request provider.Request) (provider.Response, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.asked = append(s.asked, request)
	response := provider.Response{Version: provider.Version, Operation: request.Operation, RequestID: request.RequestID}
	issue := func(open uuid.UUID, generation int64) *provider.Access {
		s.next++
		s.opens[open] = grant{fmt.Sprintf("credential-%d", s.next), generation, request.Actions}
		return &provider.Access{
			Actions: request.Actions, Mount: s.mount(), Credential: s.opens[open].credential, Generation: generation,
			ExpiresAt: s.now.Add(credentialLife), ApprovalExpiresAt: s.now.Add(90 * 24 * time.Hour),
		}
	}
	switch request.Operation {
	case provider.OperationDiscover:
		response.Status = provider.StatusReady
		response.Discovery = &provider.Discovery{Enabled: true, Vaults: []provider.Vault{s.vault}}
	case provider.OperationOpen:
		if !s.approved {
			response.Status = provider.StatusApprovalRequired
			response.ApprovalURL = "https://app.example.test/approve/" + request.RequestID.String()
			break
		}
		response.Status, response.Access = provider.StatusReady, issue(request.RequestID, 1)
	case provider.OperationRenew:
		response.Status, response.Access = provider.StatusReady, issue(request.OpenRequestID, request.Generation+1)
	case provider.OperationRelease:
		delete(s.opens, request.OpenRequestID)
		response.Status = provider.StatusReleased
	}
	return response, nil
}

// serveMount answers the vault's address the way a service does: the latest
// credential of an open reaches the vault, and nothing else does.
func (s *hostingService) serveMount(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	assert.NoError(s.t, err)
	s.mu.Lock()
	defer s.mu.Unlock()
	problem := func(status int, code string) {
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(status)
		_, _ = fmt.Fprintf(w, `{"status":%d,"code":%q}`, status, code)
	}
	rest, ok := strings.CutPrefix(r.URL.Path, "/documents/"+s.vault.ID.String())
	admitted := false
	for _, open := range s.opens {
		admitted = admitted || r.Header.Get("Authorization") == "Bearer "+open.credential
	}
	switch {
	case !ok || !admitted:
		problem(http.StatusUnauthorized, "credential_invalid")
	case s.ended:
		problem(http.StatusForbidden, "access_ended")
	case rest == "/vault":
		w.Header().Set("Set-Cookie", "service=1")
		_, _ = fmt.Fprintf(w, `{"vault_id":%q,"vault_uuid":%q}`, s.served, s.vault.VaultUUID)
	default:
		s.received = append(s.received, r)
		s.bodies = append(s.bodies, string(body))
		w.Header().Set("Set-Cookie", "service=1")
		w.Header().Set("X-Docbank-Example", "kept")
		assert.NoError(s.t, json.MarshalWrite(w, map[string]string{"served": rest}))
	}
}

func (s *hostingService) forwarder(t *testing.T) *hostedvault.Forwarder {
	t.Helper()
	forwarder := hostedvault.New(hostedvault.Options{
		Providers: s.providers, Exchange: s.exchange, Client: s.server.Client(), Now: s.clock,
	})
	t.Cleanup(func() { assert.NoError(t, forwarder.Close()) })
	return forwarder
}

func (s *hostingService) path(rest string) string {
	return "/hosted/work/" + s.vault.ID.String() + rest
}

func serve(t *testing.T, forwarder *hostedvault.Forwarder, method, target, body string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequestWithContext(t.Context(), method, target, strings.NewReader(body))
	// What a caller of the daemon sends to sign in to the daemon.
	request.Header.Set("X-Api-Key", "daemon-key")
	request.Header.Set("Cookie", "docbank=browser")
	request.Header.Set("X-Docbank-Web-Session", "browser-session")
	request.Header.Set("X-Docbank-Blob-Size", "5")
	response := httptest.NewRecorder()
	forwarder.ServeHTTP(response, request)
	return response
}

type refused struct {
	Code        string `json:"code"`
	ApprovalURL string `json:"approval_url"`
}

func requireRefused(t *testing.T, response *httptest.ResponseRecorder, status int, code string) refused {
	t.Helper()
	require.Equal(t, status, response.Code, response.Body.String())
	var answer refused
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &answer), response.Body.String())
	require.Equal(t, code, answer.Code)
	return answer
}

func (s *hostingService) operations() []provider.Operation {
	s.mu.Lock()
	defer s.mu.Unlock()
	operations := make([]provider.Operation, len(s.asked))
	for i, request := range s.asked {
		operations[i] = request.Operation
	}
	return operations
}

func TestForwarderServesAVaultOnceThePersonApproves(t *testing.T) {
	t.Parallel()
	service := newHostingService(t)
	forwarder := service.forwarder(t)

	waiting := requireRefused(t, serve(t, forwarder, http.MethodGet, service.path("/api/v1/path?path=/inbox"), ""),
		http.StatusForbidden, "approval_required")
	require.Equal(t, "https://app.example.test/approve/"+service.asked[1].RequestID.String(), waiting.ApprovalURL)
	// Requests that arrive together get the same answer from one helper run.
	requireRefused(t, serve(t, forwarder, http.MethodGet, service.path("/api/v1/path?path=/inbox"), ""),
		http.StatusForbidden, "approval_required")
	require.Equal(t, []provider.Operation{"discover", "open"}, service.operations())
	service.advance(3 * time.Second)
	requireRefused(t, serve(t, forwarder, http.MethodGet, service.path("/api/v1/path?path=/inbox"), ""),
		http.StatusForbidden, "approval_required")
	require.Empty(t, service.received, "nothing reaches the vault before the person approves")

	service.approved = true
	service.advance(3 * time.Second)
	listed := serve(t, forwarder, http.MethodGet, service.path("/api/v1/path?path=/inbox"), "")
	require.Equal(t, http.StatusOK, listed.Code, listed.Body.String())
	require.JSONEq(t, `{"served":"/api/v1/path"}`, listed.Body.String())
	require.Equal(t, "kept", listed.Header().Get("X-Docbank-Example"))
	require.Empty(t, listed.Header().Get("Set-Cookie"), "the service sets no cookie on the daemon's origin")

	// Docbank asks about the same open until it is answered, so the person
	// decides once.
	require.Equal(t, []provider.Operation{"discover", "open", "open", "open"}, service.operations())
	require.Equal(t, service.asked[1].RequestID, service.asked[3].RequestID)
	require.Equal(t, []provider.Action{provider.ActionRead}, service.asked[1].Actions)

	require.Len(t, service.received, 1)
	sent := service.received[0]
	require.Equal(t, "path=/inbox", sent.URL.RawQuery)
	require.Equal(t, "Bearer credential-1", sent.Header.Get("Authorization"))
	require.Equal(t, "5", sent.Header.Get("X-Docbank-Blob-Size"))
	for _, header := range []string{"X-Api-Key", "Cookie", "X-Docbank-Web-Session", "X-Forwarded-For"} {
		require.Empty(t, sent.Header.Get(header), "the service does not see %s", header)
	}
}

func TestForwarderReplacesACredentialBeforeItExpires(t *testing.T) {
	t.Parallel()
	service := newHostingService(t)
	service.approved = true
	forwarder := service.forwarder(t)
	get := func() *httptest.ResponseRecorder {
		return serve(t, forwarder, http.MethodGet, service.path("/api/v1/search?q=zebra"), "")
	}
	require.Equal(t, http.StatusOK, get().Code)
	service.advance(credentialLife / 2)
	require.Equal(t, http.StatusOK, get().Code)
	require.Equal(t, []provider.Operation{"discover", "open"}, service.operations(), "a fresh credential is used as it is")

	service.advance(credentialLife / 4)
	require.Equal(t, http.StatusOK, get().Code)
	require.Equal(t, []provider.Operation{"discover", "open", "renew"}, service.operations())
	require.Equal(t, int64(1), service.asked[2].Generation)
	require.Equal(t, service.asked[1].RequestID, service.asked[2].OpenRequestID)
	require.Equal(t, "Bearer credential-2", service.received[2].Header.Get("Authorization"))

	// The service replaced the credential behind Docbank's back, as another
	// renewal of the same open would. Docbank renews and the next request works.
	service.mu.Lock()
	open := service.asked[1].RequestID
	service.opens[open] = grant{"credential-other", 3, service.opens[open].actions}
	service.mu.Unlock()
	requireRefused(t, get(), http.StatusServiceUnavailable, "credential_refused")
	require.Equal(t, http.StatusOK, get().Code)
	require.Equal(t, int64(2), service.asked[3].Generation)
}

func TestForwarderAsksForUploadOnlyWhenAddingDocuments(t *testing.T) {
	t.Parallel()
	service := newHostingService(t)
	service.approved = true
	forwarder := service.forwarder(t)

	require.Equal(t, http.StatusOK, serve(t, forwarder, http.MethodGet, service.path("/api/v1/path?path=/"), "").Code)
	added := serve(t, forwarder, http.MethodPost, service.path("/api/v1/uploads?parent_path=/inbox&name=a.txt"), "hello")
	require.Equal(t, http.StatusOK, added.Code, added.Body.String())
	require.Equal(t, "hello", service.bodies[1])
	require.Equal(t, []provider.Action{provider.ActionRead}, service.asked[1].Actions)
	require.Equal(t, []provider.Action{provider.ActionRead, provider.ActionUpload}, service.asked[3].Actions)
	require.NotEqual(t, service.received[0].Header.Get("Authorization"), service.received[1].Header.Get("Authorization"))

	require.NoError(t, forwarder.Close())
	require.Empty(t, service.opens, "stopping ends every open")
	requireRefused(t, serve(t, forwarder, http.MethodGet, service.path("/api/v1/path?path=/"), ""),
		http.StatusServiceUnavailable, "stopping")
}

func TestForwarderStartsAgainAfterTheServiceEndsAccess(t *testing.T) {
	t.Parallel()
	service := newHostingService(t)
	service.approved = true
	forwarder := service.forwarder(t)
	get := func() *httptest.ResponseRecorder {
		return serve(t, forwarder, http.MethodGet, service.path("/api/v1/path?path=/"), "")
	}
	require.Equal(t, http.StatusOK, get().Code)

	service.mu.Lock()
	service.ended, service.approved = true, false
	service.mu.Unlock()
	requireRefused(t, get(), http.StatusForbidden, "access_ended")
	// The next request asks the person again instead of reusing the open.
	waiting := requireRefused(t, get(), http.StatusForbidden, "approval_required")
	require.NotContains(t, waiting.ApprovalURL, service.asked[1].RequestID.String())
}

func TestForwarderSendsNoDocumentRequestToAnAddressServingAnotherVault(t *testing.T) {
	t.Parallel()
	service := newHostingService(t)
	service.approved = true
	service.served = uuid.New()
	forwarder := service.forwarder(t)
	requireRefused(t, serve(t, forwarder, http.MethodGet, service.path("/api/v1/path?path=/"), ""),
		http.StatusBadGateway, "vault_mismatch")
	require.Empty(t, service.received)
}

func TestForwarderRefusesAddressesThatNameNoHostedVault(t *testing.T) {
	t.Parallel()
	service := newHostingService(t)
	service.approved = true
	forwarder := service.forwarder(t)
	other := "/hosted/work/" + uuid.New().String() + "/api/v1/path"
	requireRefused(t, serve(t, forwarder, http.MethodGet, other, ""), http.StatusNotFound, "vault_unknown")
	requireRefused(t, serve(t, forwarder, http.MethodGet, "/hosted/home/"+service.vault.ID.String()+"/api/v1/path", ""),
		http.StatusNotFound, "provider_unknown")
	for _, target := range []string{"/hosted/work", service.path("/vault"), service.path("/api/v2/path"), "/hosted/work/not-a-vault/api/v1/path"} {
		requireRefused(t, serve(t, forwarder, http.MethodGet, target, ""), http.StatusNotFound, "not_found")
	}
	require.Empty(t, service.received)
}

func TestTransferRequestNamesUploadsAndContent(t *testing.T) {
	t.Parallel()
	vault := "/hosted/work/" + uuid.New().String()
	for target, transfer := range map[string]bool{
		vault + "/api/v1/uploads":             true,
		vault + "/api/v1/versions/v1/content": true,
		vault + "/api/v1/path":                false,
		"/api/v1/uploads":                     false,
	} {
		request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, target, nil)
		assert.Equal(t, transfer, hostedvault.TransferRequest(request), target)
	}
}
