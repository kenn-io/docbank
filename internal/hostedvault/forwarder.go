// Package hostedvault forwards requests from the local daemon to vaults a
// hosting service serves. The daemon holds each vault's short-lived
// credential in memory, so callers of the daemon never see it.
package hostedvault

import (
	"context"
	"crypto/tls"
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
	"time"
	"uuid"

	"go.kenn.io/docbank/docbank/provider"
	"go.kenn.io/docbank/internal/config"
)

// Prefix is the daemon path under which hosted vaults are served. A vault's
// API is at Prefix/<provider>/<vault ID>/api/v1.
const Prefix = "/hosted"

// RefusalHeader marks JSON problem responses written by the daemon's hosted
// vault forwarder. Upstream vault responses have this header stripped so a
// vault cannot impersonate a daemon refusal such as approval_required.
const RefusalHeader = "Docbank-Hosted-Refusal"

// handshakeLimit bounds the handshake document a service returns.
const handshakeLimit = 16 << 10

// handshakeTimeout bounds the handshake, including for an upload or download
// that otherwise has no deadline. Requests for the same vault wait for it.
const handshakeTimeout = 30 * time.Second

// approvalPoll is how long the daemon repeats a provider's "waiting for
// approval" answer before it runs the helper again. A page that sends many
// requests at once then starts one helper, not one for each request.
const approvalPoll = 2 * time.Second

// Options configures a Forwarder. Only Providers is required.
type Options struct {
	// Providers loads the saved provider connections.
	Providers func() (config.HostedProvidersFile, error)
	// Exchange asks a provider's helper. Nil uses provider.Exchange.
	Exchange func(ctx context.Context, helper []string, request provider.Request) (provider.Response, error)
	// Client reaches a hosting service that names no certificate of its own.
	// Nil uses a client that follows no redirects, so a credential goes only
	// to the address it was issued for.
	Client *http.Client
	// Now is the clock. Nil uses time.Now.
	Now    func() time.Time
	Logger *slog.Logger
}

// Forwarder serves hosted vaults below Prefix. It authenticates nobody: the
// daemon admits each request first.
type Forwarder struct {
	options Options

	mu          sync.Mutex
	closed      bool
	opens       map[openKey]*vaultOpen
	discoveries map[discoverKey]*discoverCall
}

type openKey struct {
	provider string
	vault    uuid.UUID
}

// vaultOpen holds the open of one vault. It starts with read access and is
// replaced by one with read and upload access on the first upload, so the
// person approves this computer once for both. A provider can keep one
// approval per vault and computer, so separate read and upload opens would
// replace each other's approval. The vaultOpen stays in the Forwarder until
// the daemon stops, so every open it makes is ended then. Its turn orders
// the helper exchanges for the open, which the service counts.
type vaultOpen struct {
	// turn holds a token while a request works on the open. A request whose
	// context ends stops waiting for it, so a slow helper or vault delays
	// other requests only up to their own deadlines.
	turn chan struct{}
	// request is the open the service has not refused. Asking again with
	// the same request is how Docbank learns the person approved it.
	request  *provider.Request
	access   *provider.Access
	renewAt  time.Time
	verified bool
	// stale is set when the service refused the credential, so the next
	// request replaces it before its usual time.
	stale bool
	// name and entry are the connection the open was made through. The open
	// is renewed and ended through that same helper, even after the person
	// reconfigures the connection.
	name  string
	entry config.HostedProvider
	// client reaches entry's service.
	client *http.Client
	// waiting is the provider's last "waiting for approval" answer, repeated
	// until askAfter.
	waiting  *RefusalError
	askAfter time.Time
	// unreleased are earlier opens the service did not confirm as ended.
	// Close tries again.
	unreleased []unreleased
}

type unreleased struct {
	request provider.Request
	via     asker
}

func newVaultOpen() *vaultOpen { return &vaultOpen{turn: make(chan struct{}, 1)} }

// lock waits for the open's turn until ctx ends.
func (open *vaultOpen) lock(ctx context.Context) error {
	select {
	case open.turn <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (open *vaultOpen) unlock() { <-open.turn }

// hostedAccess is the access a request uses: its credential, the open and the
// request that got it, and the client that reaches the vault.
type hostedAccess struct {
	provider.Access

	open    *vaultOpen
	request *provider.Request
	client  *http.Client
}

// end forgets the open's credential and, with it, the open. The caller holds
// the open's turn.
func (open *vaultOpen) end() {
	open.request, open.access, open.verified, open.waiting = nil, nil, false, nil
}

// New returns a Forwarder that has opened nothing.
func New(options Options) *Forwarder {
	if options.Exchange == nil {
		options.Exchange = provider.Exchange
	}
	if options.Client == nil {
		options.Client = &http.Client{CheckRedirect: noRedirect}
	} else {
		cloned := *options.Client
		cloned.CheckRedirect = noRedirect
		options.Client = &cloned
	}
	if options.Now == nil {
		options.Now = time.Now
	}
	if options.Logger == nil {
		options.Logger = slog.Default()
	}
	return &Forwarder{
		options:     options,
		opens:       map[openKey]*vaultOpen{},
		discoveries: map[discoverKey]*discoverCall{},
	}
}

func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// clientFor returns the client that reaches entry's service. A service with
// its own certificate gets a client that accepts no other, so a program that
// takes over the service's address never receives a credential or a document.
func (f *Forwarder) clientFor(entry config.HostedProvider) (*http.Client, error) {
	trusted, err := entry.TrustedCertificates()
	if err != nil || trusted == nil {
		return f.options.Client, err
	}
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return nil, errors.New("default HTTP transport has an unsupported implementation")
	}
	transport := base.Clone()
	transport.TLSClientConfig = &tls.Config{RootCAs: trusted, MinVersion: tls.VersionTLS12}
	return &http.Client{Transport: transport, CheckRedirect: noRedirect}, nil
}

// APIPath returns the vault API path, from /api/v1 on, of a request path
// below Prefix. ok is false for any other path.
func APIPath(requestPath string) (rest string, ok bool) {
	_, _, rest, ok = splitPath(requestPath)
	return rest, ok
}

// NeedsUpload reports whether a vault request adds documents, so it needs
// read and upload access. Every other vault request only reads. method and rest are
// the request's method and its path from /api/v1 on.
func NeedsUpload(method, rest string) bool {
	return method == http.MethodPost && rest == "/api/v1/uploads"
}

// splitPath reads Prefix/<provider>/<vault ID>/api/v1/... into its parts.
func splitPath(requestPath string) (name string, vault uuid.UUID, rest string, ok bool) {
	below, found := strings.CutPrefix(requestPath, Prefix+"/")
	if !found {
		return "", uuid.Nil(), "", false
	}
	for segment := range strings.SplitSeq(below, "/") {
		if segment == "." || segment == ".." {
			return "", uuid.Nil(), "", false
		}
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

// RefusalError is an answer the forwarder gives instead of the vault's.
type RefusalError struct {
	Status        int
	Code          string
	Detail        string
	ApprovalURL   string
	PendingUpload bool
}

func (r *RefusalError) Error() string { return r.Detail }

func refuse(status int, code, format string, args ...any) *RefusalError {
	return &RefusalError{Status: status, Code: code, Detail: fmt.Sprintf(format, args...)}
}

// ServeHTTP forwards one admitted request to the vault its path names.
func (f *Forwarder) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	escaped := strings.ToLower(r.URL.EscapedPath())
	name, vault, rest, ok := splitPath(r.URL.Path)
	if !ok || strings.Contains(escaped, "%2e") || strings.Contains(escaped, "%2f") {
		writeRefusal(w, refuse(http.StatusNotFound, "not_found", "There is no hosted vault route at this address"))
		return
	}
	key := openKey{name, vault}
	access, err := f.renewingAccess(r.Context(), key, "", NeedsUpload(r.Method, rest))
	if err != nil {
		refused, ok := errors.AsType[*RefusalError](err)
		if !ok {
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
	// A read carries no body, so one the vault refuses for its credential is
	// sent once more with a renewed credential.
	retry := (r.Method == http.MethodGet || r.Method == http.MethodHead) && r.ContentLength == 0
	proxy := &httputil.ReverseProxy{
		Transport: roundTripFunc(func(out *http.Request) (*http.Response, error) {
			response, err := access.roundTrip(out)
			if err != nil || response.StatusCode != http.StatusUnauthorized || !retry {
				return response, err
			}
			retry = false
			_ = response.Body.Close()
			access.open.markStale(out.Context(), access.request, access.Generation)
			access, err = f.renewingAccess(out.Context(), key, "", false)
			if err != nil {
				return nil, err
			}
			if target, err = url.Parse(access.Mount); err != nil {
				return nil, refuse(http.StatusBadGateway, "provider_invalid", "Provider %s named an address Docbank cannot use", name)
			}
			again := out.Clone(out.Context())
			pointAt(again, target, rest, access.Credential)
			return access.roundTrip(again)
		}),
		Rewrite: func(out *httputil.ProxyRequest) {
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
			pointAt(out.Out, target, rest, access.Credential)
		},
		ModifyResponse: func(response *http.Response) error {
			response.Header.Del("Set-Cookie")
			response.Header.Del("WWW-Authenticate")
			response.Header.Del(RefusalHeader)
			switch {
			case response.StatusCode >= 300 && response.StatusCode < 400:
				// A caller that follows redirects would send its daemon key
				// wherever the service pointed.
				_ = response.Body.Close()
				return refuse(http.StatusBadGateway, "vault_redirect", "The vault answered with a redirect, which Docbank does not follow")
			case response.StatusCode == http.StatusUnauthorized:
				// The credential was replaced or expired early. The caller's
				// own sign-in to the daemon is fine, so this is not a 401.
				access.open.markStale(response.Request.Context(), access.request, access.Generation)
				_ = response.Body.Close()
				return refuse(http.StatusServiceUnavailable, "credential_refused",
					"The vault refused Docbank's credential; try again")
			case response.StatusCode == http.StatusForbidden:
				if problemCode(response) == "access_ended" {
					access.open.ended(response.Request.Context(), access.request)
				}
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			refused, ok := errors.AsType[*RefusalError](err)
			if !ok {
				f.options.Logger.ErrorContext(r.Context(), "hosted vault request failed", "provider", name, "error", err)
				refused = refuse(http.StatusBadGateway, "vault_unreachable", "Docbank could not reach the vault at provider %s", name)
			}
			writeRefusal(w, refused)
		},
	}
	proxy.ServeHTTP(w, r)
}

// roundTrip sends out without following a redirect.
func (a hostedAccess) roundTrip(out *http.Request) (*http.Response, error) {
	if a.client.Transport == nil {
		return http.DefaultTransport.RoundTrip(out)
	}
	return a.client.Transport.RoundTrip(out)
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return fn(r) }

// pointAt addresses out to rest below the vault's mount, signed in with
// credential.
func pointAt(out *http.Request, mount *url.URL, rest, credential string) {
	out.URL.Scheme, out.URL.Host = mount.Scheme, mount.Host
	out.URL.Path, out.URL.RawPath = mount.Path+rest, ""
	out.Host = mount.Host
	out.Header.Set("Authorization", "Bearer "+credential)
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

func writeRefusal(w http.ResponseWriter, refused *RefusalError) {
	body, err := json.Marshal(struct {
		Title       string `json:"title"`
		Status      int    `json:"status"`
		Code        string `json:"code"`
		Detail      string `json:"detail"`
		ApprovalURL string `json:"approval_url,omitempty"`
	}{http.StatusText(refused.Status), refused.Status, refused.Code, refused.Detail, refused.ApprovalURL})
	if err != nil {
		http.Error(w, http.StatusText(refused.Status), refused.Status)
		return
	}
	w.Header().Set("Content-Type", "application/problem+json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set(RefusalHeader, "1")
	w.WriteHeader(refused.Status)
	_, _ = w.Write(body)
}

// accessChecked returns a current credential for the vault key names, with
// upload access when upload is set. When expectedRevision is non-empty, it
// refuses with 409 provider_reconfigured if the configured provider changed.
func (f *Forwarder) accessChecked(ctx context.Context, key openKey, expectedRevision string, upload bool) (hostedAccess, error) {
	stopping := refuse(http.StatusServiceUnavailable, "stopping", "Docbank is stopping")
	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		return hostedAccess{}, stopping
	}
	open, ok := f.opens[key]
	if !ok {
		open = newVaultOpen()
		f.opens[key] = open
	}
	f.mu.Unlock()

	if err := open.lock(ctx); err != nil {
		return hostedAccess{}, err
	}
	defer open.unlock()
	// Close sets closed before it ends any open. Checked again here, a
	// request that waited while Close ended this open cannot start another.
	f.mu.Lock()
	closed := f.closed
	f.mu.Unlock()
	if closed {
		return hostedAccess{}, stopping
	}
	access, err := f.current(ctx, open, key, expectedRevision, upload)
	if err != nil {
		return hostedAccess{}, err
	}
	return hostedAccess{Access: access, open: open, request: open.request, client: open.client}, nil
}

// renewingAccess is accessChecked, tried once more when the vault refused the
// credential at first contact. That refusal marked the credential stale, so
// the second try renews it. No request body has been sent at that point.
func (f *Forwarder) renewingAccess(ctx context.Context, key openKey, expectedRevision string, upload bool) (hostedAccess, error) {
	access, err := f.accessChecked(ctx, key, expectedRevision, upload)
	if refused, ok := errors.AsType[*RefusalError](err); ok && refused.Code == "credential_refused" {
		return f.accessChecked(ctx, key, expectedRevision, upload)
	}
	return access, err
}

// markStale has the next request replace the credential that request's open
// was given at generation, if it is still the current one.
func (open *vaultOpen) markStale(ctx context.Context, request *provider.Request, generation int64) {
	if open.lock(ctx) != nil {
		return
	}
	defer open.unlock()
	if open.request == request && open.access != nil && open.access.Generation == generation {
		open.stale = true
	}
}

// ended forgets the open request made, which the service reports has ended,
// so the next request starts a new one. A newer open is kept.
func (open *vaultOpen) ended(ctx context.Context, request *provider.Request) {
	if open.lock(ctx) != nil {
		return
	}
	defer open.unlock()
	if open.request == request {
		open.end()
	}
}

// current opens the vault, or replaces the open's credential when it is due.
// The caller holds the open's turn.
func (f *Forwarder) current(ctx context.Context, open *vaultOpen, key openKey, expectedRevision string, upload bool) (provider.Access, error) {
	file, err := f.options.Providers()
	if err != nil {
		f.options.Logger.ErrorContext(ctx, "loading saved provider connections failed", "provider", key.provider, "error", err)
		return provider.Access{}, refuse(http.StatusServiceUnavailable, "provider_config_invalid", "Saved provider connections could not be loaded")
	}
	entry, configured := file.Providers[key.provider]
	connection := config.HostedProviderConnection(file, entry)
	if open.request != nil && (!configured || !sameProvider(open.entry, entry) || open.request.Connection != connection) {
		// The connection was replaced or removed. The open belongs to the old
		// one, so it ends there and the vault is opened through the new one.
		f.abandon(ctx, open)
	}
	if !configured {
		return provider.Access{}, refuse(http.StatusNotFound, "provider_unknown", "No provider is named %s; run docbank provider list", key.provider)
	}
	rev := configRevision(file.InstallationID, entry)
	if expectedRevision != "" && rev != expectedRevision {
		return provider.Access{}, refuse(http.StatusConflict, "provider_reconfigured", "Provider %s changed; select the vault again", key.provider)
	}
	now := f.options.Now()
	if open.access != nil && !now.Before(open.access.ApprovalExpiresAt) {
		// The person's approval ran out. They decide again.
		open.end()
	}
	if upload && open.request != nil && !slices.Contains(open.request.Actions, provider.ActionUpload) {
		// The first upload replaces the read-only open with one that also
		// reads, so one approval covers both.
		f.abandon(ctx, open)
	}
	if open.request == nil {
		if open.client == nil || open.entry.Certificate != entry.Certificate {
			if open.client, err = f.clientFor(entry); err != nil {
				return provider.Access{}, err
			}
		}
		open.name, open.entry = key.provider, entry
	}
	asker := asker{forwarder: f, name: open.name, entry: open.entry}
	if open.access == nil {
		if err := asker.open(ctx, open, connection, key.vault, upload); err != nil {
			return provider.Access{}, err
		}
	} else if open.stale || !now.Before(open.renewAt) {
		if err := asker.renew(ctx, open); err != nil {
			return provider.Access{}, err
		}
	}
	if !open.verified {
		if err := f.handshake(ctx, open); err != nil {
			return provider.Access{}, err
		}
		open.verified = true
	}
	// A provider can grant fewer actions than the open asked for. Asking
	// again would only ask the person the same question, so the request is
	// refused and the open keeps serving what it allows.
	if upload && !slices.Contains(open.access.Actions, provider.ActionUpload) {
		return provider.Access{}, refuse(http.StatusForbidden, "action_not_granted",
			"Provider %s did not approve this computer to add documents to this vault", open.name)
	}
	if !upload && !slices.Contains(open.access.Actions, provider.ActionRead) {
		return provider.Access{}, refuse(http.StatusForbidden, "action_not_granted",
			"Provider %s did not approve this computer to read this vault", open.name)
	}
	return *open.access, nil
}

func sameProvider(a, b config.HostedProvider) bool {
	return a.Origin == b.Origin && a.MountPrefix == b.MountPrefix && a.BrowserOrigin == b.BrowserOrigin &&
		slices.Equal(a.Helper, b.Helper) && a.Certificate == b.Certificate
}

// release asks the service to end an open through the helper that made it.
func (a asker) release(ctx context.Context, open provider.Request) error {
	request, err := provider.NewReleaseRequest(open)
	if err != nil {
		return err
	}
	response, err := a.ask(ctx, request)
	if err != nil {
		return err
	}
	if response.Status != provider.StatusReleased {
		return fmt.Errorf("provider %s answered %s to a release", a.name, response.Status)
	}
	return nil
}

// abandon ends an open Docbank stops using while the service may still honor
// its credential, then forgets it. An open the service did not confirm as
// ended is kept for Close. The caller holds the open's turn.
func (f *Forwarder) abandon(ctx context.Context, open *vaultOpen) {
	via := asker{forwarder: f, name: open.name, entry: open.entry}
	if err := via.release(ctx, *open.request); err != nil {
		f.options.Logger.WarnContext(ctx, "hosted vault open was not ended", "provider", open.name, "error", err)
		open.unreleased = append(open.unreleased, unreleased{*open.request, via})
	}
	open.end()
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
func (a asker) refused(response provider.Response) *RefusalError {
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
	fresh := open.request == nil
	if fresh {
		listed, err := a.forwarder.discoverConnection(ctx, a.name, a.entry, connection)
		if err != nil {
			return err
		}
		index := slices.IndexFunc(listed.Vaults, func(v provider.Vault) bool { return v.ID == vault })
		if index < 0 {
			return refuse(http.StatusNotFound, "vault_unknown", "Provider %s lists no vault with this ID", a.name)
		}
		actions := []provider.Action{provider.ActionRead}
		if upload {
			actions = append(actions, provider.ActionUpload)
		}
		request, err := provider.NewOpenRequest(connection, provider.VaultAccess{
			VaultID: vault, VaultUUID: listed.Vaults[index].VaultUUID, Actions: actions,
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
		refused.ApprovalURL = response.ApprovalURL
		refused.PendingUpload = slices.Contains(open.request.Actions, provider.ActionUpload)
		open.waiting, open.askAfter = refused, a.forwarder.options.Now().Add(approvalPoll)
		return refused
	case provider.StatusConflict:
		// The service granted this open, and its answer with the credential
		// was lost. End it, so that credential stops working, and open again.
		a.forwarder.abandon(ctx, open)
		return refuse(http.StatusServiceUnavailable, "open_replaced", "Docbank is opening the vault again; try again")
	case provider.StatusUnavailable, provider.StatusSignInRequired:
		// An earlier answer to this request may have been lost after the
		// service granted it. Keep the request, so the next try asks about
		// the same open and Close can end it.
		return a.refused(response)
	default:
		if fresh {
			open.request = nil
		} else {
			// An earlier ask may have been granted with its answer lost.
			a.forwarder.abandon(ctx, open)
		}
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
	if response.Status == provider.StatusUnavailable || response.Status == provider.StatusSignInRequired {
		if usable {
			return nil
		}
		// The service may still honor the open. Keep it so the next request,
		// after the person signs in if needed, renews it and Close can end it.
		// Forward nothing meanwhile.
		return a.refused(response)
	}
	// The open is over. The next request starts a new one. The credential
	// may still work until it expires, so the open is ended first.
	a.forwarder.abandon(ctx, open)
	if response.Status == provider.StatusConflict {
		// The service issued a newer credential whose answer was lost.
		return refuse(http.StatusServiceUnavailable, "open_replaced", "Docbank is opening the vault again; try again")
	}
	return a.refused(response)
}

// grant records a credential and when to replace it: two thirds of the way
// through its life, which leaves time to try again before it stops working.
func (f *Forwarder) grant(open *vaultOpen, access provider.Access) {
	now := f.options.Now()
	if open.access == nil || open.access.Mount != access.Mount {
		// A new address is checked before any document request goes there.
		open.verified = false
	}
	open.access, open.stale = &access, false
	open.renewAt = now.Add(access.ExpiresAt.Sub(now) * 2 / 3)
}

// handshake confirms that the address the service named serves the vault
// Docbank opened, before any document request goes there. The caller holds
// the open's turn.
func (f *Forwarder) handshake(ctx context.Context, open *vaultOpen) error {
	ctx, cancel := context.WithTimeout(ctx, handshakeTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, open.access.Mount+"/vault", nil)
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "Bearer "+open.access.Credential)
	response, err := open.client.Do(request)
	if err != nil {
		f.options.Logger.ErrorContext(ctx, "hosted vault handshake failed", "error", err)
		return refuse(http.StatusBadGateway, "vault_unreachable", "Docbank could not reach the vault")
	}
	defer func() { _ = response.Body.Close() }()
	switch response.StatusCode {
	case http.StatusUnauthorized:
		open.stale = true
		return refuse(http.StatusServiceUnavailable, "credential_refused", "The vault refused Docbank's credential; try again")
	case http.StatusForbidden:
		if problemCode(response) == "access_ended" {
			open.end()
			return refuse(http.StatusForbidden, "access_ended", "Access to this vault has ended")
		}
	}
	var reached struct {
		VaultID   uuid.UUID `json:"vault_id"`
		VaultUUID uuid.UUID `json:"vault_uuid"`
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, handshakeLimit))
	if err != nil || response.StatusCode != http.StatusOK || json.Unmarshal(body, &reached) != nil ||
		reached.VaultID != open.request.VaultID || reached.VaultUUID != open.request.VaultUUID {
		return refuse(http.StatusBadGateway, "vault_mismatch", "The address the provider named does not serve this vault")
	}
	return nil
}

// Close ends every open, so the credentials the daemon held stop working.
// The releases run together, so a helper that does not answer delays no
// other, and all of them stop when ctx ends. It reports the opens the service
// did not confirm as ended, and those a request was still working on when ctx
// ended.
func (f *Forwarder) Close(ctx context.Context) error {
	f.mu.Lock()
	f.closed = true
	opens := f.opens
	f.opens = map[openKey]*vaultOpen{}
	f.mu.Unlock()

	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		failures []error
	)
	fail := func(err error) {
		if err != nil {
			mu.Lock()
			failures = append(failures, err)
			mu.Unlock()
		}
	}
	for _, open := range opens {
		// Each open waits on its own for a request still asking the helper
		// about it, so a busy vault keeps no other from ending.
		wg.Go(func() {
			if err := open.lock(ctx); err != nil {
				fail(fmt.Errorf("hosted vault open still in use: %w", err))
				return
			}
			pending := open.unreleased
			if open.request != nil {
				pending = append(pending, unreleased{*open.request, asker{forwarder: f, name: open.name, entry: open.entry}})
			}
			open.end()
			open.unreleased = nil
			open.unlock()
			for _, held := range pending {
				wg.Go(func() { fail(held.via.release(ctx, held.request)) })
			}
		})
	}
	wg.Wait()
	return errors.Join(failures...)
}
