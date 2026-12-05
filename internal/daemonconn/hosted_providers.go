package daemonconn

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"

	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/hostedvault"
)

const maxHostedProviderResponseBytes = 4 << 20

// HostedProviders lists the hosting providers configured for the daemon.
func (c *Connection) HostedProviders(ctx context.Context) ([]hostedvault.ProviderSummary, error) {
	var body struct {
		Providers []hostedvault.ProviderSummary `json:"providers"`
	}
	if err := c.getHostedJSON(ctx, "/api/v1/providers", &body); err != nil {
		return nil, err
	}
	return body.Providers, nil
}

// DiscoverHostedVaults asks the daemon to discover accessible vaults for one
// configured hosting provider.
func (c *Connection) DiscoverHostedVaults(ctx context.Context, providerName string) (hostedvault.DiscoveryResult, error) {
	if !config.ValidHostedProviderName(providerName) {
		return hostedvault.DiscoveryResult{}, fmt.Errorf("invalid provider name %q", providerName)
	}
	var result hostedvault.DiscoveryResult
	path := "/api/v1/providers/" + url.PathEscape(providerName) + "/vaults"
	if err := c.getHostedJSON(ctx, path, &result); err != nil {
		return hostedvault.DiscoveryResult{}, err
	}
	return result, nil
}

func (c *Connection) getHostedJSON(ctx context.Context, path string, out any) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+path, nil)
	if err != nil {
		return fmt.Errorf("building hosted provider request: %w", err)
	}
	request.Header.Set("X-Api-Key", c.key)
	request.Header.Set("Accept", "application/json")
	// #nosec G704 -- Relative API path on the validated daemon connection base URL.
	response, err := c.hc.Do(request)
	if err != nil {
		return &transportError{err: err}
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return decodeError(response)
	}
	raw, err := io.ReadAll(io.LimitReader(response.Body, maxHostedProviderResponseBytes+1))
	if err != nil {
		return &responseError{status: response.StatusCode, err: fmt.Errorf("reading daemon response: %w", err), readBody: true}
	}
	if int64(len(raw)) > maxHostedProviderResponseBytes {
		return &responseDecodeError{err: errors.New("daemon hosted provider response exceeded size limit")}
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return &responseDecodeError{err: fmt.Errorf("decoding daemon response: %w", err)}
	}
	return nil
}
