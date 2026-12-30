package hostedvault

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
	"uuid"

	"go.kenn.io/docbank/docbank/provider"
	"go.kenn.io/docbank/internal/config"
)

const discoverTimeout = 60 * time.Second

// ProviderSummary is the browser-safe description of one saved provider.
// It omits helper command lines, filesystem paths, and the installation ID.
type ProviderSummary struct {
	Name           string `json:"name"`
	Label          string `json:"label,omitempty"`
	Origin         string `json:"origin"`
	BrowserOrigin  string `json:"browser_origin"`
	ConfigRevision string `json:"config_revision"`
}

// VaultSummary is one vault a provider lets this computer open.
type VaultSummary struct {
	ID   uuid.UUID `json:"id"`
	Name string    `json:"name"`
}

// DiscoveryResult is the browser-safe result of asking a provider for vaults.
type DiscoveryResult struct {
	Provider       string         `json:"provider"`
	ConfigRevision string         `json:"config_revision"`
	Enabled        bool           `json:"enabled"`
	CanCreate      bool           `json:"can_create"`
	Vaults         []VaultSummary `json:"vaults"`
}

// Request describes one narrow upstream vault request executed by Forwarder.Do.
// Callers supply only explicit operation headers; credentials stay inside Forwarder.
type Request struct {
	Provider       string
	VaultID        uuid.UUID
	ConfigRevision string
	Method         string
	Path           string
	RawQuery       string
	Headers        http.Header
	Body           io.Reader
	Upload         bool
}

type discoverKey struct {
	name     string
	revision string
}

type discoverCall struct {
	done      chan struct{}
	cancel    context.CancelFunc
	waiters   int
	discovery provider.Discovery
	err       error
}

// configRevision computes an opaque digest over a provider's connection fields
// and installation ID so UI selections and queued writes fail closed if the
// provider connection is replaced.
func configRevision(installationID uuid.UUID, entry config.HostedProvider) string {
	payload, err := json.Marshal(struct {
		InstallationID uuid.UUID `json:"installation_id"`
		Origin         string    `json:"origin"`
		MountPrefix    string    `json:"mount_prefix"`
		BrowserOrigin  string    `json:"browser_origin"`
		Helper         []string  `json:"helper"`
		Certificate    string    `json:"certificate"`
	}{
		InstallationID: installationID,
		Origin:         entry.Origin,
		MountPrefix:    entry.MountPrefix,
		BrowserOrigin:  entry.BrowserOrigin,
		Helper:         entry.Helper,
		Certificate:    entry.Certificate,
	})
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:])
}

// ListProviders returns the configured providers in sorted order without
// exposing helper commands or local paths.
func (f *Forwarder) ListProviders() ([]ProviderSummary, error) {
	file, err := f.options.Providers()
	if err != nil {
		f.options.Logger.Error("loading saved provider connections failed", "error", err)
		return nil, refuse(http.StatusServiceUnavailable, "provider_config_invalid", "Saved provider connections could not be loaded")
	}
	out := make([]ProviderSummary, 0, len(file.Providers))
	for _, name := range slices.Sorted(maps.Keys(file.Providers)) {
		entry := file.Providers[name]
		out = append(out, ProviderSummary{
			Name:           name,
			Label:          entry.Label,
			Origin:         entry.Origin,
			BrowserOrigin:  entry.BrowserOrigin,
			ConfigRevision: configRevision(file.InstallationID, entry),
		})
	}
	return out, nil
}

// Discover asks one configured provider for its vaults, deduplicating
// concurrent in-flight exchanges with no server-side result TTL.
func (f *Forwarder) Discover(ctx context.Context, name string) (DiscoveryResult, error) {
	if !config.ValidHostedProviderName(name) {
		return DiscoveryResult{}, refuse(http.StatusNotFound, "provider_unknown", "No provider is named %s; run docbank provider list", name)
	}
	file, err := f.options.Providers()
	if err != nil {
		f.options.Logger.ErrorContext(ctx, "loading saved provider connections failed", "provider", name, "error", err)
		return DiscoveryResult{}, refuse(http.StatusServiceUnavailable, "provider_config_invalid", "Saved provider connections could not be loaded")
	}
	entry, configured := file.Providers[name]
	if !configured {
		return DiscoveryResult{}, refuse(http.StatusNotFound, "provider_unknown", "No provider is named %s; run docbank provider list", name)
	}
	connection := config.HostedProviderConnection(file, entry)
	rev := configRevision(file.InstallationID, entry)
	listed, err := f.discoverConnection(ctx, name, entry, connection)
	if err != nil {
		if refused, ok := errors.AsType[*RefusalError](err); ok {
			return DiscoveryResult{}, refused
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return DiscoveryResult{}, err
		}
		f.options.Logger.ErrorContext(ctx, "hosted vault discovery failed", "provider", name, "error", err)
		return DiscoveryResult{}, refuse(http.StatusServiceUnavailable, "provider_unavailable", "Provider %s did not answer; try again", name)
	}
	vaults := make([]VaultSummary, 0, len(listed.Vaults))
	for _, v := range listed.Vaults {
		vaults = append(vaults, VaultSummary{ID: v.ID, Name: v.Name})
	}
	return DiscoveryResult{
		Provider:       name,
		ConfigRevision: rev,
		Enabled:        listed.Enabled,
		CanCreate:      listed.CanCreate,
		Vaults:         vaults,
	}, nil
}

// discoverConnection deduplicates concurrent helper discovery calls for the
// same configured provider while allowing each caller to cancel independently.
func (f *Forwarder) discoverConnection(
	ctx context.Context,
	name string,
	entry config.HostedProvider,
	connection provider.Connection,
) (provider.Discovery, error) {
	key := discoverKey{name: name, revision: configRevision(connection.InstallationID, entry)}
	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		return provider.Discovery{}, refuse(http.StatusServiceUnavailable, "stopping", "Docbank is stopping")
	}
	call, active := f.discoveries[key]
	if !active {
		runCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), discoverTimeout)
		call = &discoverCall{done: make(chan struct{}), cancel: cancel}
		f.discoveries[key] = call
		go func() {
			defer func() {
				cancel()
				f.mu.Lock()
				if f.discoveries[key] == call {
					delete(f.discoveries, key)
				}
				f.mu.Unlock()
				close(call.done)
			}()
			request, err := provider.NewDiscoverRequest(connection)
			if err != nil {
				call.err = err
				return
			}
			a := asker{forwarder: f, name: name, entry: entry}
			response, err := a.ask(runCtx, request)
			if err != nil {
				call.err = err
				return
			}
			if response.Status != provider.StatusReady {
				call.err = a.refused(response)
				return
			}
			call.discovery = *response.Discovery
		}()
	}
	call.waiters++
	f.mu.Unlock()

	defer func() {
		f.mu.Lock()
		call.waiters--
		if call.waiters == 0 {
			if f.discoveries[key] == call {
				delete(f.discoveries, key)
			}
			call.cancel()
		}
		f.mu.Unlock()
	}()

	select {
	case <-call.done:
		return call.discovery, call.err
	case <-ctx.Done():
		return provider.Discovery{}, ctx.Err()
	}
}

// EnsureAccess obtains or renews access to a hosted vault and verifies the
// mount handshake without exposing credentials to the caller.
func (f *Forwarder) EnsureAccess(
	ctx context.Context,
	providerName string,
	vaultID uuid.UUID,
	configRevision string,
	upload bool,
) error {
	_, err := f.renewingAccess(ctx, openKey{provider: providerName, vault: vaultID}, configRevision, upload)
	return f.normalizeAccessError(ctx, providerName, err)
}

// CancelPendingUpload abandons an unapproved upload-widening request so a user
// who decides not to approve upload can explicitly return to read-only browsing.
func (f *Forwarder) CancelPendingUpload(ctx context.Context, providerName string, vaultID uuid.UUID) error {
	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		return refuse(http.StatusServiceUnavailable, "stopping", "Docbank is stopping")
	}
	open, ok := f.opens[openKey{provider: providerName, vault: vaultID}]
	f.mu.Unlock()
	if !ok {
		return nil
	}
	if err := open.lock(ctx); err != nil {
		return err
	}
	defer open.unlock()
	if open.access == nil && open.request != nil && slices.Contains(open.request.Actions, provider.ActionUpload) {
		f.abandon(ctx, open)
	}
	return nil
}

// Do executes one bounded, credentialed request against a hosted vault while
// keeping credentials, redirect refusal, 401 rotation, and access_ended cleanup
// inside Forwarder.
func (f *Forwarder) Do(ctx context.Context, req Request) (*http.Response, error) {
	if !strings.HasPrefix(req.Path, "/api/v1/") {
		return nil, refuse(http.StatusBadRequest, "validation", "Hosted vault request path must start with /api/v1/")
	}
	// A read carries no body, so one the vault refuses for its credential is
	// sent once more with a renewed credential.
	retry := req.Body == nil && (req.Method == http.MethodGet || req.Method == http.MethodHead)
	response, vaultRefused, err := f.do(ctx, req)
	if vaultRefused && retry {
		response, _, err = f.do(ctx, req)
	}
	return response, err
}

// do sends req once. vaultRefused reports that the vault refused the
// credential for the request itself; a refusal at first contact was already
// tried again by renewingAccess and is not.
func (f *Forwarder) do(ctx context.Context, req Request) (response *http.Response, vaultRefused bool, err error) {
	access, err := f.renewingAccess(
		ctx,
		openKey{provider: req.Provider, vault: req.VaultID},
		req.ConfigRevision,
		req.Upload,
	)
	if err != nil {
		return nil, false, f.normalizeAccessError(ctx, req.Provider, err)
	}
	target, err := url.Parse(access.Mount)
	if err != nil {
		return nil, false, refuse(http.StatusBadGateway, "provider_invalid", "Provider %s named an address Docbank cannot use", req.Provider)
	}
	outURL := &url.URL{
		Scheme:   target.Scheme,
		Host:     target.Host,
		Path:     target.Path + req.Path,
		RawQuery: req.RawQuery,
	}
	outReq, err := http.NewRequestWithContext(ctx, req.Method, outURL.String(), req.Body)
	if err != nil {
		return nil, false, refuse(http.StatusBadGateway, "provider_invalid", "Provider %s named an address Docbank cannot use", req.Provider)
	}
	for k, values := range req.Headers {
		for _, v := range values {
			outReq.Header.Add(k, v)
		}
	}
	outReq.Header.Set("Authorization", "Bearer "+access.Credential)

	response, err = access.client.Do(outReq)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, false, err
		}
		f.options.Logger.ErrorContext(ctx, "hosted vault request failed", "provider", req.Provider, "error", err)
		return nil, false, refuse(http.StatusBadGateway, "vault_unreachable", "Docbank could not reach the vault at provider %s", req.Provider)
	}
	switch {
	case response.StatusCode >= 300 && response.StatusCode < 400:
		_ = response.Body.Close()
		return nil, false, refuse(http.StatusBadGateway, "vault_redirect", "The vault answered with a redirect, which Docbank does not follow")
	case response.StatusCode == http.StatusUnauthorized:
		access.open.markStale(ctx, access.request, access.Generation)
		_ = response.Body.Close()
		return nil, true, refuse(http.StatusServiceUnavailable, "credential_refused", "The vault refused Docbank's credential; try again")
	case response.StatusCode == http.StatusForbidden:
		if problemCode(response) == "access_ended" {
			access.open.ended(ctx, access.request)
			_ = response.Body.Close()
			return nil, false, refuse(http.StatusForbidden, "access_ended", "Access to this vault has ended")
		}
	}
	return response, false, nil
}

func (f *Forwarder) normalizeAccessError(ctx context.Context, providerName string, err error) error {
	if err == nil {
		return nil
	}
	if refused, ok := errors.AsType[*RefusalError](err); ok {
		return refused
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	f.options.Logger.ErrorContext(ctx, "hosted vault is unavailable", "provider", providerName, "error", err)
	return refuse(http.StatusServiceUnavailable, "provider_unavailable", "Provider %s did not answer; try again", providerName)
}
