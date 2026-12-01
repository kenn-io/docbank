// Package hostedvault forwards requests from the local daemon to vaults a
// hosting service serves. The daemon holds each vault's short-lived
// credential in memory, so callers of the daemon never see it.
package hostedvault

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"uuid"

	"go.kenn.io/docbank/docbank/provider"
	"go.kenn.io/docbank/internal/config"
)

// Prefix is the daemon path under which hosted vaults are served. A vault's
// API is at Prefix/<provider>/<vault ID>/api/v1.
const Prefix = "/hosted"

// handshakeLimit bounds the handshake document a service returns.
const handshakeLimit = 16 << 10

// approvalPoll is how long the daemon repeats a provider's "waiting for
// approval" answer before it runs the helper again. A page that sends many
// requests at once then starts one helper, not one for each request.
const approvalPoll = 2 * time.Second

// releaseTimeout bounds ending every open when the daemon stops.
const releaseTimeout = 15 * time.Second

// Options configures a Forwarder. Only Providers is required.
type Options struct {
	// Providers loads the saved provider connections.
	Providers func() (config.HostedProvidersFile, error)
	// Exchange asks a provider's helper. Nil uses provider.Exchange.
	Exchange func(ctx context.Context, helper []string, request provider.Request) (provider.Response, error)
	// Client reaches the hosting service. Nil uses a client that follows no
	// redirects, so a credential goes only to the address it was issued for.
	Client *http.Client
	// Now is the clock. Nil uses time.Now.
	Now    func() time.Time
	Logger *slog.Logger
}

// Forwarder serves hosted vaults below Prefix. It authenticates nobody: the
// daemon admits each request first.
type Forwarder struct {
	options Options

	mu     sync.Mutex
	closed bool
	opens  map[openKey]*vaultOpen
}

type openKey struct {
	provider string
	vault    uuid.UUID
	upload   bool
}

// vaultOpen is one open of one vault for one set of actions. Its mutex
// orders the helper exchanges for that open, which the service counts.
type vaultOpen struct {
	mu sync.Mutex
	// request is the open the service has not refused. Asking again with
	// the same request is how Docbank learns the person approved it.
	request  *provider.Request
	access   *provider.Access
	renewAt  time.Time
	verified bool
	// stale is set when the service refused the credential, so the next
	// request replaces it before its usual time.
	stale bool
	// waiting is the provider's last "waiting for approval" answer, repeated
	// until askAfter.
	waiting  *refusal
	askAfter time.Time
	// granted mirrors access != nil for readers that do not hold mu.
	granted atomic.Bool
}

// end forgets the open's credential and, with it, the open. The caller holds
// open.mu.
func (open *vaultOpen) end() {
	open.request, open.access, open.verified, open.waiting = nil, nil, false, nil
	open.granted.Store(false)
}

// New returns a Forwarder that has opened nothing.
func New(options Options) *Forwarder {
	if options.Exchange == nil {
		options.Exchange = provider.Exchange
	}
	if options.Client == nil {
		options.Client = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}}
	}
	if options.Now == nil {
		options.Now = time.Now
	}
	if options.Logger == nil {
		options.Logger = slog.Default()
	}
	return &Forwarder{options: options, opens: map[openKey]*vaultOpen{}}
}

// TransferRequest reports whether r moves a file to or from a hosted vault,
// which takes as long as the file's size needs.
func TransferRequest(r *http.Request) bool {
	_, _, rest, ok := splitPath(r.URL.Path)
	return ok && (rest == "/api/v1/uploads" || strings.HasSuffix(rest, "/content"))
}

// splitPath reads Prefix/<provider>/<vault ID>/api/v1/... into its parts.
func splitPath(requestPath string) (name string, vault uuid.UUID, rest string, ok bool) {
	below, found := strings.CutPrefix(requestPath, Prefix+"/")
	if !found {
		return "", uuid.Nil(), "", false
	}
	name, below, found = strings.Cut(below, "/")
	if !found || name == "" {
		return "", uuid.Nil(), "", false
	}
	id, rest, found := strings.Cut(below, "/")
	vault, err := uuid.Parse(id)
	if !found || err != nil || !strings.HasPrefix(rest, "api/v1/") {
		return "", uuid.Nil(), "", false
	}
	return name, vault, "/" + rest, true
}

// refusal is an answer the forwarder gives instead of the vault's.
type refusal struct {
	status      int
	code        string
	detail      string
	approvalURL string
}

func (r *refusal) Error() string { return r.detail }

func refuse(status int, code, format string, args ...any) *refusal {
	return &refusal{status: status, code: code, detail: fmt.Sprintf(format, args...)}
}

// ServeHTTP forwards one admitted request to the vault its path names.
func (f *Forwarder) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	name, vault, rest, ok := splitPath(r.URL.Path)
	if !ok {
		writeRefusal(w, refuse(http.StatusNotFound, "not_found", "There is no hosted vault route at this address"))
		return
	}
	// Reading needs only read access. Anything else adds documents.
	upload := r.Method != http.MethodGet && r.Method != http.MethodHead
	open, access, err := f.access(r.Context(), name, vault, upload)
	if err != nil {
		var refused *refusal
		if !errors.As(err, &refused) {
			f.options.Logger.ErrorContext(r.Context(), "hosted vault is unavailable", "provider", name, "error", err)
			refused = refuse(http.StatusServiceUnavailable, "provider_unavailable", "Provider %s did not answer; try again", name)
		}
		writeRefusal(w, refused)
		return
	}
	target, err := url.Parse(access.Mount)
	if err != nil {
		writeRefusal(w, refuse(http.StatusBadGateway, "provider_invalid", "Provider %s named an address Docbank cannot use", name))
		return
	}
	proxy := &httputil.ReverseProxy{
		Transport: f.options.Client.Transport,
		Rewrite: func(out *httputil.ProxyRequest) {
			out.Out.URL.Scheme, out.Out.URL.Host = target.Scheme, target.Host
			out.Out.URL.Path, out.Out.URL.RawPath = target.Path+rest, ""
			out.Out.Host = target.Host
			// The service sees its own credential and nothing that
			// identifies the caller to the daemon.
			for _, header := range []string{"Authorization", "X-Api-Key", "Cookie", "Origin", "Referer"} {
				out.Out.Header.Del(header)
			}
			for header := range out.Out.Header {
				if strings.HasPrefix(header, "X-Docbank-Web-") {
					out.Out.Header.Del(header)
				}
			}
			out.Out.Header.Set("Authorization", "Bearer "+access.Credential)
		},
		ModifyResponse: func(response *http.Response) error {
			response.Header.Del("Set-Cookie")
			response.Header.Del("WWW-Authenticate")
			switch response.StatusCode {
			case http.StatusUnauthorized:
				// The credential was replaced or expired early. The caller's
				// own sign-in to the daemon is fine, so this is not a 401.
				open.markStale(access.Generation)
				_ = response.Body.Close()
				return refuse(http.StatusServiceUnavailable, "credential_refused",
					"The vault refused Docbank's credential; try again")
			case http.StatusForbidden:
				if problemCode(response) == "access_ended" {
					f.forget(openKey{name, vault, upload}, open)
				}
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			var refused *refusal
			if !errors.As(err, &refused) {
				f.options.Logger.ErrorContext(r.Context(), "hosted vault request failed", "provider", name, "error", err)
				refused = refuse(http.StatusBadGateway, "vault_unreachable", "Docbank could not reach the vault at provider %s", name)
			}
			writeRefusal(w, refused)
		},
	}
	proxy.ServeHTTP(w, r)
}

// problemCode reads the code of a small problem response and leaves its body
// readable.
func problemCode(response *http.Response) string {
	body, err := io.ReadAll(io.LimitReader(response.Body, handshakeLimit))
	response.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(strings.NewReader(string(body)), response.Body), response.Body}
	if err != nil {
		return ""
	}
	var problem struct {
		Code string `json:"code"`
	}
	if json.Unmarshal(body, &problem) != nil {
		return ""
	}
	return problem.Code
}

func writeRefusal(w http.ResponseWriter, refused *refusal) {
	body, err := json.Marshal(struct {
		Title       string `json:"title"`
		Status      int    `json:"status"`
		Code        string `json:"code"`
		Detail      string `json:"detail"`
		ApprovalURL string `json:"approval_url,omitempty"`
	}{http.StatusText(refused.status), refused.status, refused.code, refused.detail, refused.approvalURL})
	if err != nil {
		http.Error(w, http.StatusText(refused.status), refused.status)
		return
	}
	w.Header().Set("Content-Type", "application/problem+json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(refused.status)
	_, _ = w.Write(body)
}

// access returns a current credential for the vault. A read uses an open
// that can also upload when there is one, so a person who approved both is
// not asked again for reading alone.
func (f *Forwarder) access(ctx context.Context, name string, vault uuid.UUID, upload bool) (*vaultOpen, provider.Access, error) {
	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		return nil, provider.Access{}, refuse(http.StatusServiceUnavailable, "stopping", "Docbank is stopping")
	}
	key := openKey{name, vault, upload}
	if wider, ok := f.opens[openKey{name, vault, true}]; ok && !upload && wider.granted.Load() {
		key.upload = true
	}
	open, ok := f.opens[key]
	if !ok {
		open = &vaultOpen{}
		f.opens[key] = open
	}
	f.mu.Unlock()

	open.mu.Lock()
	defer open.mu.Unlock()
	access, err := f.current(ctx, open, name, vault, key.upload)
	if err != nil {
		if open.request == nil {
			f.forget(key, open)
		}
		return nil, provider.Access{}, err
	}
	return open, access, nil
}

func (open *vaultOpen) markStale(generation int64) {
	open.mu.Lock()
	defer open.mu.Unlock()
	if open.access != nil && open.access.Generation == generation {
		open.stale = true
	}
}

// forget drops an open the service has ended, so the next request starts a
// new one.
func (f *Forwarder) forget(key openKey, open *vaultOpen) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.opens[key] == open {
		delete(f.opens, key)
	}
}

// current opens the vault, or replaces the open's credential when it is due.
// The caller holds open.mu.
func (f *Forwarder) current(ctx context.Context, open *vaultOpen, name string, vault uuid.UUID, upload bool) (provider.Access, error) {
	file, err := f.options.Providers()
	if err != nil {
		return provider.Access{}, err
	}
	entry, ok := file.Providers[name]
	if !ok {
		return provider.Access{}, refuse(http.StatusNotFound, "provider_unknown", "No provider is named %s; run docbank provider list", name)
	}
	asker := asker{forwarder: f, name: name, entry: entry}
	now := f.options.Now()
	if open.access != nil && !now.Before(open.access.ApprovalExpiresAt) {
		// The person's approval ran out. They decide again.
		open.end()
	}
	if open.access == nil {
		if err := asker.open(ctx, open, config.HostedProviderConnection(file, entry), vault, upload); err != nil {
			return provider.Access{}, err
		}
	} else if open.stale || !now.Before(open.renewAt) {
		if err := asker.renew(ctx, open); err != nil {
			return provider.Access{}, err
		}
	}
	if !open.verified {
		if err := f.handshake(ctx, *open.request, *open.access); err != nil {
			return provider.Access{}, err
		}
		open.verified = true
	}
	return *open.access, nil
}

// asker speaks to one provider's helper.
type asker struct {
	forwarder *Forwarder
	name      string
	entry     config.HostedProvider
}

func (a asker) ask(ctx context.Context, request provider.Request) (provider.Response, error) {
	response, err := a.forwarder.options.Exchange(ctx, a.entry.Helper, request)
	if err != nil {
		return provider.Response{}, fmt.Errorf("asking provider %s to %s: %w", a.name, request.Operation, err)
	}
	return response, nil
}

// refused turns a result that grants nothing into the answer for the caller.
func (a asker) refused(response provider.Response) *refusal {
	switch response.Status {
	case provider.StatusSignInRequired:
		return refuse(http.StatusForbidden, "sign_in_required", "Sign in to provider %s, then try again", a.name)
	case provider.StatusDenied:
		return refuse(http.StatusForbidden, "access_denied", "Provider %s does not let this computer use the vault", a.name)
	case provider.StatusUnavailable:
		return refuse(http.StatusServiceUnavailable, "provider_unavailable", "Provider %s is unavailable; try again later", a.name)
	default:
		return refuse(http.StatusBadGateway, "provider_invalid", "Provider %s gave an answer Docbank does not expect", a.name)
	}
}

func (a asker) open(ctx context.Context, open *vaultOpen, connection provider.Connection, vault uuid.UUID, upload bool) error {
	if open.request == nil {
		discover, err := provider.NewDiscoverRequest(connection)
		if err != nil {
			return err
		}
		listed, err := a.ask(ctx, discover)
		if err != nil {
			return err
		}
		if listed.Status != provider.StatusReady {
			return a.refused(listed)
		}
		index := slices.IndexFunc(listed.Discovery.Vaults, func(v provider.Vault) bool { return v.ID == vault })
		if index < 0 {
			return refuse(http.StatusNotFound, "vault_unknown", "Provider %s lists no vault with this ID", a.name)
		}
		actions := []provider.Action{provider.ActionRead}
		if upload {
			actions = append(actions, provider.ActionUpload)
		}
		request, err := provider.NewOpenRequest(connection, provider.VaultAccess{
			VaultID: vault, VaultUUID: listed.Discovery.Vaults[index].VaultUUID, Actions: actions,
		})
		if err != nil {
			return err
		}
		open.request = &request
	}
	if open.waiting != nil && a.forwarder.options.Now().Before(open.askAfter) {
		return open.waiting
	}
	response, err := a.ask(ctx, *open.request)
	if err != nil {
		return err
	}
	open.waiting = nil
	switch response.Status {
	case provider.StatusReady:
		a.forwarder.grant(open, *response.Access)
		return nil
	case provider.StatusApprovalRequired:
		if provider.ValidateApprovalURL(response.ApprovalURL, a.entry.BrowserOrigin) != nil {
			open.request = nil
			return refuse(http.StatusBadGateway, "provider_invalid", "Provider %s named an approval page Docbank cannot use", a.name)
		}
		refused := refuse(http.StatusForbidden, "approval_required", "Approve this computer at provider %s, then try again", a.name)
		refused.approvalURL = response.ApprovalURL
		open.waiting, open.askAfter = refused, a.forwarder.options.Now().Add(approvalPoll)
		return refused
	case provider.StatusConflict:
		// The service granted this open to a daemon that no longer holds its
		// credential. A new open replaces it.
		open.request = nil
		return refuse(http.StatusServiceUnavailable, "open_replaced", "Docbank is opening the vault again; try again")
	default:
		open.request = nil
		return a.refused(response)
	}
}

func (a asker) renew(ctx context.Context, open *vaultOpen) error {
	usable := !open.stale && a.forwarder.options.Now().Before(open.access.ExpiresAt)
	request, err := provider.NewRenewRequest(*open.request, open.access.Generation)
	if err != nil {
		return err
	}
	response, err := a.ask(ctx, request)
	if err != nil {
		if usable {
			// The credential still works. The next request tries again.
			a.forwarder.options.Logger.WarnContext(ctx, "hosted vault credential was not renewed", "provider", a.name, "error", err)
			return nil
		}
		return err
	}
	if response.Status == provider.StatusReady {
		a.forwarder.grant(open, *response.Access)
		return nil
	}
	if response.Status == provider.StatusUnavailable && usable {
		return nil
	}
	// The open is over. The next request starts a new one.
	open.end()
	if response.Status == provider.StatusConflict {
		return refuse(http.StatusServiceUnavailable, "open_replaced", "Docbank is opening the vault again; try again")
	}
	return a.refused(response)
}

// grant records a credential and when to replace it: two thirds of the way
// through its life, which leaves time to try again before it stops working.
func (f *Forwarder) grant(open *vaultOpen, access provider.Access) {
	now := f.options.Now()
	open.access, open.stale = &access, false
	open.granted.Store(true)
	open.renewAt = now.Add(access.ExpiresAt.Sub(now) * 2 / 3)
}

// handshake confirms that the address the service named serves the vault
// Docbank opened, before any document request goes there.
func (f *Forwarder) handshake(ctx context.Context, open provider.Request, access provider.Access) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, access.Mount+"/vault", nil)
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "Bearer "+access.Credential)
	response, err := f.options.Client.Do(request)
	if err != nil {
		f.options.Logger.ErrorContext(ctx, "hosted vault handshake failed", "error", err)
		return refuse(http.StatusBadGateway, "vault_unreachable", "Docbank could not reach the vault")
	}
	defer func() { _ = response.Body.Close() }()
	var reached struct {
		VaultID   uuid.UUID `json:"vault_id"`
		VaultUUID uuid.UUID `json:"vault_uuid"`
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, handshakeLimit))
	if err != nil || response.StatusCode != http.StatusOK || json.Unmarshal(body, &reached) != nil ||
		reached.VaultID != open.VaultID || reached.VaultUUID != open.VaultUUID {
		return refuse(http.StatusBadGateway, "vault_mismatch", "The address the provider named does not serve this vault")
	}
	return nil
}

// Close ends every open, so the credentials the daemon held stop working.
// It reports the opens the service did not confirm as ended.
func (f *Forwarder) Close() error {
	f.mu.Lock()
	f.closed = true
	opens := f.opens
	f.opens = map[openKey]*vaultOpen{}
	f.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), releaseTimeout)
	defer cancel()
	file, loadErr := f.options.Providers()
	var failures []error
	for key, open := range opens {
		open.mu.Lock()
		request := open.request
		open.end()
		open.mu.Unlock()
		if request == nil {
			continue
		}
		entry, ok := file.Providers[key.provider]
		if loadErr != nil || !ok {
			failures = append(failures, fmt.Errorf("provider %s is no longer configured", key.provider))
			continue
		}
		release, err := provider.NewReleaseRequest(*request)
		if err != nil {
			failures = append(failures, err)
			continue
		}
		response, err := asker{forwarder: f, name: key.provider, entry: entry}.ask(ctx, release)
		if err == nil && response.Status != provider.StatusReleased {
			err = fmt.Errorf("provider %s answered %s to a release", key.provider, response.Status)
		}
		if err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}
