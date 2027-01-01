package hostedvault_test

import (
	"cmp"
	"context"
	"crypto/tls"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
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
	// certificate is the PEM text the saved connection holds, and presented
	// what the service answers with once present has run.
	certificate string
	presented   tls.Certificate
	// now is the clock the service and the forwarder share.
	now      time.Time
	approved bool
	// opens maps an open's request ID to its latest credential.
	opens    map[uuid.UUID]grant
	asked    []provider.Request
	received []*http.Request
	bodies   []string
	next     int
	// ended makes the mount refuse every request the way a service does
	// after the owner withdraws access.
	ended bool
	// helper is the configured helper, and helpers the one each exchange ran.
	helper  []string
	helpers [][]string
	// mountVault is the vault whose address the helper names.
	mountVault uuid.UUID
	// conflict answers the next open or renewal as one already answered.
	conflict bool
	// redirect makes the vault answer document requests with a redirect.
	redirect bool
	// refuseHandshakes answers that many handshakes with 401.
	refuseHandshakes int
	// refuseDocuments answers that many document requests with 401.
	refuseDocuments int
	// refusals answers that many opens, renewals, and releases with refusal,
	// "unavailable" unless set.
	refusals int
	refusal  provider.Status
	// stallRelease makes the next release wait until Docbank gives up.
	stallRelease bool
	// grantOnly, when set, limits every grant to these of the asked actions.
	grantOnly []provider.Action
	// loseOpen grants the next open but loses the answer on its way back.
	loseOpen bool
	// duringDocument runs while the vault holds a document request, before
	// it answers.
	duringDocument func()
	// stallDiscover, when set, holds every discovery until it is closed.
	stallDiscover chan struct{}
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
	service.mountVault, service.helper = service.vault.ID, []string{"/usr/local/bin/example-helper"}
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
	s.mu.Lock()
	defer s.mu.Unlock()
	return config.HostedProvidersFile{
		InstallationID: uuid.MustParse("11111111-1111-4111-8111-111111111111"),
		Providers: map[string]config.HostedProvider{"work": {
			Origin: s.server.URL, MountPrefix: "/documents", BrowserOrigin: "https://app.example.test",
			Helper: s.helper, Certificate: s.certificate,
		}},
	}, nil
}

func (s *hostingService) mount() string { return s.server.URL + "/documents/" + s.mountVault.String() }

// exchange answers the helper side.
func (s *hostingService) exchange(ctx context.Context, helper []string, request provider.Request) (provider.Response, error) {
	if request.Operation == provider.OperationRelease {
		s.mu.Lock()
		stall := s.stallRelease
		s.stallRelease = false
		s.mu.Unlock()
		if stall {
			<-ctx.Done()
		}
	}
	if request.Operation == provider.OperationDiscover {
		s.mu.Lock()
		stall := s.stallDiscover
		s.mu.Unlock()
		if stall != nil {
			select {
			case <-stall:
			case <-ctx.Done():
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return provider.Response{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.asked = append(s.asked, request)
	s.helpers = append(s.helpers, helper)
	response := provider.Response{Version: provider.Version, Operation: request.Operation, RequestID: request.RequestID}
	issue := func(open uuid.UUID, generation int64) *provider.Access {
		s.next++
		actions := request.Actions
		if s.grantOnly != nil {
			actions = slices.DeleteFunc(slices.Clone(actions), func(a provider.Action) bool { return !slices.Contains(s.grantOnly, a) })
		}
		s.opens[open] = grant{fmt.Sprintf("credential-%d", s.next), generation, actions}
		return &provider.Access{
			Actions: actions, Mount: s.mount(), Credential: s.opens[open].credential, Generation: generation,
			ExpiresAt: s.now.Add(credentialLife), ApprovalExpiresAt: s.now.Add(90 * 24 * time.Hour),
		}
	}
	switch request.Operation {
	case provider.OperationDiscover:
		response.Status = provider.StatusReady
		response.Discovery = &provider.Discovery{Enabled: true, Vaults: []provider.Vault{s.vault}}
	case provider.OperationOpen:
		if s.conflict {
			s.conflict = false
			// The service granted the open; its answer never arrived.
			issue(request.RequestID, 1)
			response.Status = provider.StatusConflict
			response.Access = &provider.Access{
				Actions: request.Actions, Mount: s.mount(), Generation: 1,
				ExpiresAt: s.now.Add(credentialLife), ApprovalExpiresAt: s.now.Add(90 * 24 * time.Hour),
			}
			break
		}
		if s.loseOpen {
			s.loseOpen = false
			issue(request.RequestID, 1)
			return provider.Response{}, errors.New("the helper's answer was lost")
		}
		if s.refusals > 0 {
			s.refusals--
			response.Status = cmp.Or(s.refusal, provider.StatusUnavailable)
			break
		}
		if !s.approved {
			response.Status = provider.StatusApprovalRequired
			response.ApprovalURL = "https://app.example.test/approve/" + request.RequestID.String()
			break
		}
		response.Status, response.Access = provider.StatusReady, issue(request.RequestID, 1)
	case provider.OperationRenew:
		if s.refusals > 0 {
			s.refusals--
			response.Status = cmp.Or(s.refusal, provider.StatusUnavailable)
			break
		}
		response.Status, response.Access = provider.StatusReady, issue(request.OpenRequestID, request.Generation+1)
	case provider.OperationRelease:
		if s.refusals > 0 {
			s.refusals--
			response.Status = cmp.Or(s.refusal, provider.StatusUnavailable)
			break
		}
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
	if during := s.duringDocument; during != nil && !strings.HasSuffix(r.URL.Path, "/vault") {
		during()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	problem := func(status int, code string) {
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(status)
		_, _ = fmt.Fprintf(w, `{"status":%d,"code":%q}`, status, code)
	}
	// The address names the vault it serves.
	below, ok := strings.CutPrefix(r.URL.Path, "/documents/")
	id, rest, _ := strings.Cut(below, "/")
	served, err := uuid.Parse(id)
	ok, rest = ok && err == nil, "/"+rest
	admitted := false
	for _, open := range s.opens {
		admitted = admitted || r.Header.Get("Authorization") == "Bearer "+open.credential
	}
	switch {
	case !ok || !admitted:
		problem(http.StatusUnauthorized, "credential_invalid")
	case s.ended:
		problem(http.StatusForbidden, "access_ended")
	case rest == "/vault" && s.refuseHandshakes > 0:
		s.refuseHandshakes--
		problem(http.StatusUnauthorized, "credential_invalid")
	case rest != "/vault" && s.refuseDocuments > 0:
		// The service replaced the credential, so only a renewed one works.
		s.refuseDocuments--
		for id, open := range s.opens {
			if r.Header.Get("Authorization") == "Bearer "+open.credential {
				open.credential = "revoked-" + open.credential
				s.opens[id] = open
			}
		}
		problem(http.StatusUnauthorized, "credential_invalid")
	case rest == "/vault":
		w.Header().Set("Set-Cookie", "service=1")
		assert.NoError(s.t, json.MarshalWrite(w, map[string]uuid.UUID{"vault_id": served, "vault_uuid": s.vault.VaultUUID}))
	case s.redirect:
		w.Header().Set("Location", "https://elsewhere.example.test/collect")
		w.WriteHeader(http.StatusFound)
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
	t.Cleanup(func() { assert.NoError(t, forwarder.Close(context.WithoutCancel(t.Context()))) })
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
	// renewal of the same open would. Docbank renews and sends the read again.
	service.mu.Lock()
	open := service.asked[1].RequestID
	service.opens[open] = grant{"credential-other", 3, service.opens[open].actions}
	service.mu.Unlock()
	require.Equal(t, http.StatusOK, get().Code)
	require.Equal(t, int64(2), service.asked[3].Generation)
	require.Equal(t, "Bearer credential-3", service.received[3].Header.Get("Authorization"))
}

func TestForwarderAsksForUploadOnlyWhenAddingDocuments(t *testing.T) {
	t.Parallel()
	service := newHostingService(t)
	service.approved = true
	forwarder := service.forwarder(t)
	read := func() *httptest.ResponseRecorder {
		return serve(t, forwarder, http.MethodGet, service.path("/api/v1/path?path=/"), "")
	}

	require.Equal(t, http.StatusOK, read().Code)
	// Verifying stored bytes is a POST that writes nothing, so it reads.
	require.Equal(t, http.StatusOK, serve(t, forwarder, http.MethodPost, service.path("/api/v1/nodes/7/verify"), "").Code)
	require.Equal(t, []provider.Operation{"discover", "open"}, service.operations())
	require.Equal(t, []provider.Action{provider.ActionRead}, service.asked[1].Actions)

	// The first upload replaces the read-only open with one for reading and
	// adding, which the person approves once.
	added := serve(t, forwarder, http.MethodPost, service.path("/api/v1/uploads?parent_path=/inbox&name=a.txt"), "hello")
	require.Equal(t, http.StatusOK, added.Code, added.Body.String())
	require.Equal(t, "hello", service.bodies[2])
	require.Equal(t, []provider.Operation{"discover", "open", "release", "discover", "open"}, service.operations())
	require.Equal(t, service.asked[1].RequestID, service.asked[2].OpenRequestID)
	require.Equal(t, []provider.Action{provider.ActionRead, provider.ActionUpload}, service.asked[4].Actions)
	require.Len(t, service.opens, 1)

	// Reading and adding then share that open without asking again.
	require.Equal(t, http.StatusOK, read().Code)
	again := serve(t, forwarder, http.MethodPost, service.path("/api/v1/uploads?parent_path=/inbox&name=b.txt"), "again")
	require.Equal(t, http.StatusOK, again.Code, again.Body.String())
	require.Len(t, service.operations(), 5)
	upload := service.received[2].Header.Get("Authorization")
	require.Equal(t, upload, service.received[3].Header.Get("Authorization"))
	require.Equal(t, upload, service.received[4].Header.Get("Authorization"))

	require.NoError(t, forwarder.Close(t.Context()))
	require.Empty(t, service.opens, "stopping ends every open")
	requireRefused(t, read(), http.StatusServiceUnavailable, "stopping")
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
	other := uuid.New()
	service.mountVault = other
	forwarder := service.forwarder(t)
	get := func() *httptest.ResponseRecorder {
		return serve(t, forwarder, http.MethodGet, service.path("/api/v1/path?path=/"), "")
	}
	requireRefused(t, get(), http.StatusBadGateway, "vault_mismatch")
	require.Empty(t, service.received)

	// A renewal that names another vault's address is checked the same way.
	service.mountVault = service.vault.ID
	service.advance(credentialLife)
	require.Equal(t, http.StatusOK, get().Code)
	service.mountVault = other
	service.advance(credentialLife)
	requireRefused(t, get(), http.StatusBadGateway, "vault_mismatch")
	require.Len(t, service.received, 1)
}

// A caller that follows redirects would carry its daemon key to wherever the
// service pointed.
func TestForwarderPassesNoRedirectToTheCaller(t *testing.T) {
	t.Parallel()
	service := newHostingService(t)
	service.approved, service.redirect = true, true
	response := serve(t, service.forwarder(t), http.MethodGet, service.path("/api/v1/path?path=/"), "")
	requireRefused(t, response, http.StatusBadGateway, "vault_redirect")
	require.Empty(t, response.Header().Get("Location"))
}

func TestForwarderRenewsACredentialTheVaultRefusesAtFirstContact(t *testing.T) {
	t.Parallel()
	service := newHostingService(t)
	service.approved, service.refuseHandshakes = true, 1
	forwarder := service.forwarder(t)
	get := func() *httptest.ResponseRecorder {
		return serve(t, forwarder, http.MethodGet, service.path("/api/v1/path?path=/"), "")
	}
	require.Equal(t, http.StatusOK, get().Code, "Docbank renews and tries the vault again")
	require.Equal(t, []provider.Operation{"discover", "open", "renew"}, service.operations())

	// Access that ended before first contact is reported as ended, and the
	// next request starts a new open.
	ended := newHostingService(t)
	ended.approved, ended.ended = true, true
	forwarder = ended.forwarder(t)
	first := "/hosted/work/" + ended.vault.ID.String() + "/api/v1/path"
	requireRefused(t, serve(t, forwarder, http.MethodGet, first, ""), http.StatusForbidden, "access_ended")
	requireRefused(t, serve(t, forwarder, http.MethodGet, first, ""), http.StatusForbidden, "access_ended")
	require.Equal(t, []provider.Operation{"discover", "open", "discover", "open"}, ended.operations())
	require.NotEqual(t, ended.asked[1].RequestID, ended.asked[3].RequestID)
}

func TestForwarderSendsARefusedReadOnceMore(t *testing.T) {
	t.Parallel()
	service := newHostingService(t)
	service.approved = true
	forwarder := service.forwarder(t)
	get := func() *httptest.ResponseRecorder {
		return serve(t, forwarder, http.MethodGet, service.path("/api/v1/path?path=/"), "")
	}
	require.Equal(t, http.StatusOK, get().Code)
	refuse := func(times int) {
		service.mu.Lock()
		service.refuseDocuments = times
		service.mu.Unlock()
	}

	// A read the vault refuses once is renewed and sent again.
	refuse(1)
	require.Equal(t, http.StatusOK, get().Code)
	require.Equal(t, []provider.Operation{"discover", "open", "renew"}, service.operations())

	// A read refused again after the renewal is not sent a third time.
	refuse(2)
	requireRefused(t, get(), http.StatusServiceUnavailable, "credential_refused")
	require.Equal(t, []provider.Operation{"discover", "open", "renew", "renew"}, service.operations())

	// A request with a body is not sent again: its body is already spent.
	refuse(1)
	requireRefused(t, serve(t, forwarder, http.MethodPost, service.path("/api/v1/documents/query"), `{"q":"zebra"}`),
		http.StatusServiceUnavailable, "credential_refused")
	require.Equal(t, []provider.Operation{"discover", "open", "renew", "renew", "renew"}, service.operations(),
		"the stale credential is renewed once, for the refused request")
	service.mu.Lock()
	served := len(service.received)
	service.mu.Unlock()

	// The web application's reads get the same single retry.
	read := func() error {
		response, err := forwarder.Do(t.Context(), hostedvault.Request{
			Provider: "work", VaultID: service.vault.ID, Method: http.MethodGet, Path: "/api/v1/path", RawQuery: "path=/",
		})
		if response != nil {
			_ = response.Body.Close()
		}
		return err
	}
	refuse(1)
	require.NoError(t, read())
	refuse(2)
	refused, ok := errors.AsType[*hostedvault.RefusalError](read())
	require.True(t, ok)
	require.Equal(t, "credential_refused", refused.Code)
	service.mu.Lock()
	require.Len(t, service.received, served+1, "only the retried read that the vault admitted reached it")
	service.mu.Unlock()

	// A vault that refuses first contact twice is not asked a third time: the
	// handshake's own retry is the read's one retry.
	fresh := newHostingService(t)
	fresh.approved, fresh.refuseHandshakes = true, 2
	freshForwarder := fresh.forwarder(t)
	response, err := freshForwarder.Do(t.Context(), hostedvault.Request{
		Provider: "work", VaultID: fresh.vault.ID, Method: http.MethodGet, Path: "/api/v1/path", RawQuery: "path=/",
	})
	if response != nil {
		_ = response.Body.Close()
	}
	refused, ok = errors.AsType[*hostedvault.RefusalError](err)
	require.True(t, ok, "two refused first contacts fail the read")
	require.Equal(t, "credential_refused", refused.Code)
	require.Equal(t, []provider.Operation{"discover", "open", "renew"}, fresh.operations())
}

func TestForwarderEndsAnOpenThroughTheHelperThatMadeIt(t *testing.T) {
	t.Parallel()
	service := newHostingService(t)
	service.approved = true
	forwarder := service.forwarder(t)
	get := func() *httptest.ResponseRecorder {
		return serve(t, forwarder, http.MethodGet, service.path("/api/v1/path?path=/"), "")
	}
	require.Equal(t, http.StatusOK, get().Code)

	// The person replaces the connection's helper while the vault is open.
	service.mu.Lock()
	first, replacement := service.helper, []string{"/usr/local/bin/replacement-helper"}
	service.helper = replacement
	service.mu.Unlock()
	require.Equal(t, http.StatusOK, get().Code)
	require.Equal(t, []provider.Operation{"discover", "open", "release", "discover", "open"}, service.operations())
	require.Equal(t, [][]string{first, first, first, replacement, replacement}, service.helpers)
	require.Equal(t, service.asked[1].RequestID, service.asked[2].OpenRequestID)
	require.Len(t, service.opens, 1, "the first open's credential no longer works")
}

// The service answered an open whose reply never reached Docbank. Docbank
// ends that open, so its credential does not outlive a daemon that never held it.
func TestForwarderEndsAnOpenWhoseAnswerWasLost(t *testing.T) {
	t.Parallel()
	service := newHostingService(t)
	service.approved, service.conflict = true, true
	forwarder := service.forwarder(t)
	get := func() *httptest.ResponseRecorder {
		return serve(t, forwarder, http.MethodGet, service.path("/api/v1/path?path=/"), "")
	}
	requireRefused(t, get(), http.StatusServiceUnavailable, "open_replaced")
	require.Empty(t, service.opens)
	require.Equal(t, http.StatusOK, get().Code)
	require.Equal(t, []provider.Operation{"discover", "open", "release", "discover", "open"}, service.operations())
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

// A request sent with an open's credential can be answered after that open
// was replaced. Its answer ends only the open it was sent with.
func TestForwarderKeepsANewerOpenWhenAnOlderOneEnds(t *testing.T) {
	t.Parallel()
	service := newHostingService(t)
	service.approved = true
	forwarder := service.forwarder(t)
	get := func() *httptest.ResponseRecorder {
		return serve(t, forwarder, http.MethodGet, service.path("/api/v1/path?path=/"), "")
	}
	require.Equal(t, http.StatusOK, get().Code)

	var ran atomic.Bool
	service.duringDocument = func() {
		if ran.Swap(true) {
			return
		}
		// While the first request waits at the vault, the person's approval
		// runs out and another request opens the vault again.
		service.advance(91 * 24 * time.Hour)
		assert.Equal(t, http.StatusOK, get().Code)
		service.mu.Lock()
		service.ended = true
		service.mu.Unlock()
	}
	requireRefused(t, get(), http.StatusForbidden, "access_ended")
	service.mu.Lock()
	service.ended = false
	service.mu.Unlock()

	require.Equal(t, http.StatusOK, get().Code)
	require.Equal(t, []provider.Operation{"discover", "open", "discover", "open"}, service.operations(),
		"the newer open still serves the vault")
	newer := service.asked[3].RequestID
	require.NoError(t, forwarder.Close(t.Context()))
	require.NotContains(t, service.opens, newer, "stopping ends the newer open")
}

// The service may still honor an open whose answer Docbank did not get or
// whose release it did not confirm. Docbank keeps each one and ends it when
// it stops.
func TestForwarderEndsOpensItCouldNotConfirmWhenItStops(t *testing.T) {
	t.Parallel()
	get := func(forwarder *hostedvault.Forwarder, service *hostingService) *httptest.ResponseRecorder {
		return serve(t, forwarder, http.MethodGet, service.path("/api/v1/path?path=/"), "")
	}
	for _, refusal := range []struct {
		status provider.Status
		code   int
		answer string
	}{
		{provider.StatusUnavailable, http.StatusServiceUnavailable, "provider_unavailable"},
		{provider.StatusSignInRequired, http.StatusForbidden, "sign_in_required"},
	} {
		t.Run("lost open then "+string(refusal.status), func(t *testing.T) {
			t.Parallel()
			service := newHostingService(t)
			service.approved, service.loseOpen = true, true
			service.refusals, service.refusal = 1, refusal.status
			forwarder := service.forwarder(t)
			requireRefused(t, get(forwarder, service), http.StatusServiceUnavailable, "provider_unavailable")
			requireRefused(t, get(forwarder, service), refusal.code, refusal.answer)
			require.Equal(t, service.asked[1].RequestID, service.asked[2].RequestID, "the open is asked about again")
			require.NoError(t, forwarder.Close(t.Context()))
			require.Empty(t, service.opens)
		})

		t.Run("expired credential then "+string(refusal.status), func(t *testing.T) {
			t.Parallel()
			service := newHostingService(t)
			service.approved = true
			forwarder := service.forwarder(t)
			require.Equal(t, http.StatusOK, get(forwarder, service).Code)
			service.advance(credentialLife)
			service.refusals, service.refusal = 1, refusal.status
			requireRefused(t, get(forwarder, service), refusal.code, refusal.answer)
			require.Len(t, service.received, 1, "an expired credential is not sent")
			require.Equal(t, http.StatusOK, get(forwarder, service).Code)
			require.Equal(t, []provider.Operation{"discover", "open", "renew", "renew"}, service.operations())
			require.NoError(t, forwarder.Close(t.Context()))
			require.Empty(t, service.opens)
		})
	}

	t.Run("unconfirmed release", func(t *testing.T) {
		t.Parallel()
		service := newHostingService(t)
		service.approved, service.conflict, service.refusals = true, true, 1
		forwarder := service.forwarder(t)
		requireRefused(t, get(forwarder, service), http.StatusServiceUnavailable, "open_replaced")
		require.Len(t, service.opens, 1)
		require.NoError(t, forwarder.Close(t.Context()))
		require.Empty(t, service.opens)
	})
}

// A helper that never answers one release does not keep the daemon from
// ending its other opens before it gives up.
func TestForwarderEndsOtherOpensWhileOneReleaseStalls(t *testing.T) {
	t.Parallel()
	service := newHostingService(t)
	// The first open's answer is lost and its release is not confirmed, so
	// Docbank holds it and the open that replaced it.
	service.approved, service.conflict, service.refusals = true, true, 1
	forwarder := service.forwarder(t)
	get := func() *httptest.ResponseRecorder {
		return serve(t, forwarder, http.MethodGet, service.path("/api/v1/path?path=/"), "")
	}
	requireRefused(t, get(), http.StatusServiceUnavailable, "open_replaced")
	require.Equal(t, http.StatusOK, get().Code)
	require.Len(t, service.opens, 2)
	service.stallRelease = true

	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		require.ErrorIs(t, forwarder.Close(ctx), context.DeadlineExceeded)
	})
	require.Len(t, service.opens, 1, "only the stalled open is left")
}

// A provider can approve fewer actions than Docbank asked for. Docbank
// refuses what the grant does not cover, keeps serving what it does, and does
// not ask the person the same question again.
func TestForwarderServesOnlyTheActionsTheProviderGranted(t *testing.T) {
	t.Parallel()
	read := func(forwarder *hostedvault.Forwarder, service *hostingService) *httptest.ResponseRecorder {
		return serve(t, forwarder, http.MethodGet, service.path("/api/v1/path?path=/"), "")
	}
	upload := func(forwarder *hostedvault.Forwarder, service *hostingService) *httptest.ResponseRecorder {
		return serve(t, forwarder, http.MethodPost, service.path("/api/v1/uploads?parent_path=/&name=a.txt"), "hello")
	}

	t.Run("read only", func(t *testing.T) {
		t.Parallel()
		service := newHostingService(t)
		service.approved, service.grantOnly = true, []provider.Action{provider.ActionRead}
		forwarder := service.forwarder(t)
		require.Equal(t, http.StatusOK, read(forwarder, service).Code)
		requireRefused(t, upload(forwarder, service), http.StatusForbidden, "action_not_granted")
		require.Equal(t, []provider.Action{provider.ActionRead, provider.ActionUpload}, service.asked[4].Actions)
		requireRefused(t, upload(forwarder, service), http.StatusForbidden, "action_not_granted")
		require.Equal(t, http.StatusOK, read(forwarder, service).Code)
		require.Len(t, service.operations(), 5, "the person is not asked again")
		require.NotContains(t, service.bodies, "hello", "no upload reaches the vault")
	})

	t.Run("upload only", func(t *testing.T) {
		t.Parallel()
		service := newHostingService(t)
		service.approved = true
		forwarder := service.forwarder(t)
		require.Equal(t, http.StatusOK, read(forwarder, service).Code)
		service.grantOnly = []provider.Action{provider.ActionUpload}
		require.Equal(t, http.StatusOK, upload(forwarder, service).Code)
		requireRefused(t, read(forwarder, service), http.StatusForbidden, "action_not_granted")
		require.Len(t, service.received, 2, "no read reaches the vault with an upload-only credential")
		require.Len(t, service.operations(), 5)
	})
}

// stallingTransport never answers; a request ends only when its context does.
type stallingTransport struct{}

func (stallingTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	<-request.Context().Done()
	return nil, request.Context().Err()
}

// An upload has no deadline, so a service that never answers the first-contact
// check would otherwise hold it, and every request waiting for the vault,
// forever.
func TestForwarderGivesUpOnAVaultThatNeverAnswersFirstContact(t *testing.T) {
	t.Parallel()
	service := newHostingService(t)
	service.approved = true
	synctest.Test(t, func(t *testing.T) {
		forwarder := hostedvault.New(hostedvault.Options{
			Providers: service.providers, Exchange: service.exchange, Now: service.clock,
			Client: &http.Client{Transport: stallingTransport{}},
		})
		defer func() { assert.NoError(t, forwarder.Close(context.WithoutCancel(t.Context()))) }()
		added := serve(t, forwarder, http.MethodPost, service.path("/api/v1/uploads?parent_path=/&name=a.txt"), "hello")
		requireRefused(t, added, http.StatusBadGateway, "vault_unreachable")
	})
}

// A request waiting while another contacts the vault keeps its own deadline,
// and so does the daemon's shutdown.
func TestForwarderStopsWaitingForAVaultWhenTheRequestEnds(t *testing.T) {
	t.Parallel()
	service := newHostingService(t)
	service.approved = true
	synctest.Test(t, func(t *testing.T) {
		forwarder := hostedvault.New(hostedvault.Options{
			Providers: service.providers, Exchange: service.exchange, Now: service.clock,
			Client: &http.Client{Transport: stallingTransport{}},
		})
		var uploading sync.WaitGroup
		uploading.Go(func() {
			serve(t, forwarder, http.MethodPost, service.path("/api/v1/uploads?parent_path=/&name=a.txt"), "hello")
		})
		synctest.Wait()

		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		request := httptest.NewRequestWithContext(ctx, http.MethodGet, service.path("/api/v1/path?path=/"), nil)
		read := httptest.NewRecorder()
		start := time.Now()
		forwarder.ServeHTTP(read, request)
		require.Equal(t, 5*time.Second, time.Since(start))
		requireRefused(t, read, http.StatusServiceUnavailable, "provider_unavailable")

		stopping, stop := context.WithTimeout(t.Context(), time.Second)
		defer stop()
		start = time.Now()
		require.ErrorIs(t, forwarder.Close(stopping), context.DeadlineExceeded)
		require.Equal(t, time.Second, time.Since(start))
		uploading.Wait()
	})
}

// handlerTransport answers in-process, so a test's clock covers the vault.
type handlerTransport struct{ http.Handler }

func (h handlerTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	if request.Body == nil {
		request.Body = http.NoBody
	}
	response := httptest.NewRecorder()
	h.ServeHTTP(response, request)
	return response.Result(), nil
}

// A vault still being opened when the daemon stops keeps no other vault's
// open from ending.
func TestForwarderEndsIdleOpensWhileAnotherVaultIsBusy(t *testing.T) {
	t.Parallel()
	service := newHostingService(t)
	service.approved = true
	synctest.Test(t, func(t *testing.T) {
		forwarder := hostedvault.New(hostedvault.Options{
			Providers: service.providers, Exchange: service.exchange, Now: service.clock,
			Client: &http.Client{Transport: handlerTransport{http.HandlerFunc(service.serveMount)}},
		})
		require.Equal(t, http.StatusOK, serve(t, forwarder, http.MethodGet, service.path("/api/v1/path?path=/"), "").Code)

		stall := make(chan struct{})
		service.mu.Lock()
		service.stallDiscover = stall
		service.mu.Unlock()
		var opening sync.WaitGroup
		opening.Go(func() {
			serve(t, forwarder, http.MethodGet, "/hosted/work/"+uuid.New().String()+"/api/v1/path?path=/", "")
		})
		synctest.Wait()

		stopping, stop := context.WithTimeout(t.Context(), time.Second)
		defer stop()
		start := time.Now()
		require.ErrorIs(t, forwarder.Close(stopping), context.DeadlineExceeded)
		require.Equal(t, time.Second, time.Since(start))
		service.mu.Lock()
		require.Empty(t, service.opens)
		service.mu.Unlock()
		close(stall)
		opening.Wait()
	})
}

// A provider that refuses to renew an open, or refuses an open whose earlier
// answer was lost, may leave its credential working. Docbank ends that open.
func TestForwarderEndsAnOpenTheProviderRefusesToContinue(t *testing.T) {
	t.Parallel()
	get := func(forwarder *hostedvault.Forwarder, service *hostingService) *httptest.ResponseRecorder {
		return serve(t, forwarder, http.MethodGet, service.path("/api/v1/path?path=/"), "")
	}

	t.Run("renewal", func(t *testing.T) {
		t.Parallel()
		service := newHostingService(t)
		service.approved = true
		forwarder := service.forwarder(t)
		require.Equal(t, http.StatusOK, get(forwarder, service).Code)
		service.advance(credentialLife * 3 / 4)
		service.refusals, service.refusal = 1, provider.StatusDenied
		requireRefused(t, get(forwarder, service), http.StatusForbidden, "access_denied")
		require.Equal(t, []provider.Operation{"discover", "open", "renew", "release"}, service.operations())
		require.Empty(t, service.opens)
	})

	t.Run("lost open", func(t *testing.T) {
		t.Parallel()
		service := newHostingService(t)
		service.approved, service.loseOpen = true, true
		service.refusals, service.refusal = 1, provider.StatusDenied
		forwarder := service.forwarder(t)
		requireRefused(t, get(forwarder, service), http.StatusServiceUnavailable, "provider_unavailable")
		requireRefused(t, get(forwarder, service), http.StatusForbidden, "access_denied")
		require.Equal(t, []provider.Operation{"discover", "open", "open", "release"}, service.operations())
		require.Empty(t, service.opens)
	})
}

func TestForwarderRejectsAmbiguousPathsBeforeOpening(t *testing.T) {
	service := newHostingService(t)
	service.approved = true
	forwarder := service.forwarder(t)
	for _, path := range []string{"./path", "../path", "%2e%2E/path", "nodes%2f1", "nodes%2F1"} {
		t.Run(path, func(t *testing.T) {
			response := serve(t, forwarder, http.MethodGet, service.path("/api/v1/"+path), "")
			requireRefused(t, response, http.StatusNotFound, "not_found")
		})
	}
	require.Empty(t, service.operations())
}
