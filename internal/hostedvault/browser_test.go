package hostedvault_test

import (
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/docbank/provider"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/hostedvault"
)

func TestForwarderListProvidersRedactsHelperAndHandlesInvalidConfig(t *testing.T) {
	t.Parallel()
	service := newHostingService(t)
	installID := uuid.MustParse("11111111-1111-4111-8111-111111111111")
	forwarder := hostedvault.New(hostedvault.Options{
		Providers: func() (config.HostedProvidersFile, error) {
			return config.HostedProvidersFile{
				InstallationID: installID,
				Providers: map[string]config.HostedProvider{
					"work": {
						Origin:        service.server.URL,
						MountPrefix:   "/documents",
						BrowserOrigin: "https://app.example.test",
						Helper:        []string{"/secret/local/helper", "--profile", "work"},
						Label:         "Studio documents",
					},
					"alpha": {
						Origin:        service.server.URL,
						MountPrefix:   "/vaults",
						BrowserOrigin: "https://alpha.example.test",
						Helper:        []string{"/secret/local/alpha-helper"},
					},
				},
			}, nil
		},
		Client: service.server.Client(),
	})

	list, err := forwarder.ListProviders()
	require.NoError(t, err)
	require.Len(t, list, 2)
	assert.Equal(t, "alpha", list[0].Name)
	assert.Equal(t, "work", list[1].Name)
	assert.Equal(t, "Studio documents", list[1].Label)
	assert.Len(t, list[0].ConfigRevision, 64)
	assert.NotEqual(t, list[0].ConfigRevision, list[1].ConfigRevision)

	encoded, err := json.Marshal(list)
	require.NoError(t, err)
	assert.NotContains(t, string(encoded), "/secret/local/")
	assert.NotContains(t, string(encoded), installID.String())

	badForwarder := hostedvault.New(hostedvault.Options{
		Providers: func() (config.HostedProvidersFile, error) {
			return config.HostedProvidersFile{}, errors.New("reading /home/alice/.config/docbank/providers.toml: bad syntax")
		},
	})
	_, err = badForwarder.ListProviders()
	refused, ok := errors.AsType[*hostedvault.RefusalError](err)
	require.True(t, ok)
	assert.Equal(t, http.StatusServiceUnavailable, refused.Status)
	assert.Equal(t, "provider_config_invalid", refused.Code)
	assert.NotContains(t, refused.Detail, "/home/alice")

	err = badForwarder.EnsureAccess(t.Context(), "work", uuid.New(), "", false)
	refused, ok = errors.AsType[*hostedvault.RefusalError](err)
	require.True(t, ok, "%v", err)
	assert.Equal(t, "provider_config_invalid", refused.Code)
}

func TestForwarderDiscoverSingleFlightAndIndependentCancellation(t *testing.T) {
	t.Parallel()
	service := newHostingService(t)

	var discoverInvocations atomic.Int32
	forwarder := hostedvault.New(hostedvault.Options{
		Providers: service.providers,
		Exchange: func(ctx context.Context, helper []string, request provider.Request) (provider.Response, error) {
			if request.Operation == provider.OperationDiscover {
				discoverInvocations.Add(1)
			}
			return service.exchange(ctx, helper, request)
		},
		Client: service.server.Client(),
		Now:    service.clock,
	})

	synctest.Test(t, func(t *testing.T) {
		stall := make(chan struct{})
		service.mu.Lock()
		service.stallDiscover = stall
		service.mu.Unlock()

		ctx1, cancel1 := context.WithCancel(t.Context())
		defer cancel1()

		var (
			res2       hostedvault.DiscoveryResult
			err1, err2 error
			wg         sync.WaitGroup
		)
		wg.Go(func() {
			_, err1 = forwarder.Discover(ctx1, "work")
		})
		wg.Go(func() {
			res2, err2 = forwarder.Discover(t.Context(), "work")
		})
		// Wait until both Discover calls are blocked on the shared in-flight call.
		synctest.Wait()
		assert.Equal(t, int32(1), discoverInvocations.Load(), "concurrent Discover calls must share one helper invocation before cancellation")

		// Canceling one waiter must not cancel the shared discovery for the other.
		cancel1()
		synctest.Wait()
		close(stall)
		wg.Wait()

		require.ErrorIs(t, err1, context.Canceled)
		require.NoError(t, err2)
		assert.Equal(t, "work", res2.Provider)
		assert.True(t, res2.Enabled)
		require.Len(t, res2.Vaults, 1)
		assert.Equal(t, service.vault.ID, res2.Vaults[0].ID)
		assert.Equal(t, "Studio documents", res2.Vaults[0].Name)

		service.mu.Lock()
		service.stallDiscover = nil
		firstDiscoverCount := 0
		for _, req := range service.asked {
			if req.Operation == provider.OperationDiscover {
				firstDiscoverCount++
			}
		}
		service.mu.Unlock()
		assert.Equal(t, int32(1), discoverInvocations.Load(), "concurrent Discover calls must share one helper invocation")
		assert.Equal(t, 1, firstDiscoverCount, "concurrent Discover calls must share one helper exchange")

		// No server-side result TTL: a subsequent Discover calls the helper again.
		res3, err := forwarder.Discover(t.Context(), "work")
		require.NoError(t, err)
		assert.Equal(t, res2.ConfigRevision, res3.ConfigRevision)
		service.mu.Lock()
		secondDiscoverCount := 0
		for _, req := range service.asked {
			if req.Operation == provider.OperationDiscover {
				secondDiscoverCount++
			}
		}
		service.mu.Unlock()
		assert.Equal(t, int32(2), discoverInvocations.Load())
		assert.Equal(t, 2, secondDiscoverCount)
	})

	// Canceling the sole waiter evicts the canceled call so the next caller
	// starts fresh instead of inheriting context.Canceled.
	synctest.Test(t, func(t *testing.T) {
		stall2 := make(chan struct{})
		service.mu.Lock()
		service.stallDiscover = stall2
		service.mu.Unlock()

		ctxCancel, cancel := context.WithCancel(t.Context())
		var errCancel error
		var wg sync.WaitGroup
		wg.Go(func() {
			_, errCancel = forwarder.Discover(ctxCancel, "work")
		})
		synctest.Wait()
		assert.Equal(t, int32(3), discoverInvocations.Load())
		cancel()
		wg.Wait()
		require.ErrorIs(t, errCancel, context.Canceled)

		close(stall2)
		service.mu.Lock()
		service.stallDiscover = nil
		service.mu.Unlock()

		res, err := forwarder.Discover(t.Context(), "work")
		require.NoError(t, err)
		assert.Equal(t, "work", res.Provider)
		assert.Equal(t, int32(4), discoverInvocations.Load())
	})

	_, err := forwarder.Discover(t.Context(), "missing")
	refused, ok := errors.AsType[*hostedvault.RefusalError](err)
	require.True(t, ok)
	assert.Equal(t, http.StatusNotFound, refused.Status)
	assert.Equal(t, "provider_unknown", refused.Code)
}

func TestForwarderDoGuardsRedirects401AccessEndedAndConfigRevision(t *testing.T) {
	t.Parallel()
	service := newHostingService(t)
	service.mu.Lock()
	service.approved = true
	service.mu.Unlock()

	forwarder := hostedvault.New(hostedvault.Options{
		Providers: service.providers,
		Exchange:  service.exchange,
		Client:    service.server.Client(),
		Now:       service.clock,
	})
	t.Cleanup(func() {
		require.NoError(t, forwarder.Close(context.Background()))
	})

	providers, err := forwarder.ListProviders()
	require.NoError(t, err)
	require.Len(t, providers, 1)
	rev := providers[0].ConfigRevision

	// Mismatched config revision fails closed with 409 before opening.
	revResp, err := forwarder.Do(t.Context(), hostedvault.Request{
		Provider:       "work",
		VaultID:        service.vault.ID,
		ConfigRevision: "0000000000000000000000000000000000000000000000000000000000000000",
		Method:         http.MethodGet,
		Path:           "/api/v1/path",
		RawQuery:       "path=/",
	})
	if revResp != nil {
		_ = revResp.Body.Close()
	}
	refused, ok := errors.AsType[*hostedvault.RefusalError](err)
	require.True(t, ok)
	assert.Equal(t, http.StatusConflict, refused.Status)
	assert.Equal(t, "provider_reconfigured", refused.Code)

	// Matching revision executes request with Bearer credential kept internal.
	resp, err := forwarder.Do(t.Context(), hostedvault.Request{
		Provider:       "work",
		VaultID:        service.vault.ID,
		ConfigRevision: rev,
		Method:         http.MethodGet,
		Path:           "/api/v1/path",
		RawQuery:       "path=/",
		Headers:        http.Header{"Accept": []string{"application/json"}},
	})
	require.NoError(t, err)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Contains(t, string(body), `"served":"/api/v1/path"`)

	// Redirect is rejected as 502 vault_redirect.
	service.mu.Lock()
	service.redirect = true
	service.mu.Unlock()
	redirResp, err := forwarder.Do(t.Context(), hostedvault.Request{
		Provider:       "work",
		VaultID:        service.vault.ID,
		ConfigRevision: rev,
		Method:         http.MethodGet,
		Path:           "/api/v1/path",
		RawQuery:       "path=/",
	})
	if redirResp != nil {
		_ = redirResp.Body.Close()
	}
	refused, ok = errors.AsType[*hostedvault.RefusalError](err)
	require.True(t, ok)
	assert.Equal(t, http.StatusBadGateway, refused.Status)
	assert.Equal(t, "vault_redirect", refused.Code)
	service.mu.Lock()
	service.redirect = false
	service.mu.Unlock()

	// 403 access_ended forgets the open and reports access_ended.
	service.mu.Lock()
	service.ended = true
	service.mu.Unlock()
	endedResp, err := forwarder.Do(t.Context(), hostedvault.Request{
		Provider:       "work",
		VaultID:        service.vault.ID,
		ConfigRevision: rev,
		Method:         http.MethodGet,
		Path:           "/api/v1/path",
		RawQuery:       "path=/",
	})
	if endedResp != nil {
		_ = endedResp.Body.Close()
	}
	refused, ok = errors.AsType[*hostedvault.RefusalError](err)
	require.True(t, ok)
	assert.Equal(t, http.StatusForbidden, refused.Status)
	assert.Equal(t, "access_ended", refused.Code)
}

func TestForwarderCancelPendingUploadReturnsToReadOnly(t *testing.T) {
	t.Parallel()
	service := newHostingService(t)
	forwarder := hostedvault.New(hostedvault.Options{
		Providers: service.providers,
		Exchange:  service.exchange,
		Client:    service.server.Client(),
		Now:       service.clock,
	})
	t.Cleanup(func() {
		require.NoError(t, forwarder.Close(context.Background()))
	})

	// Unapproved upload request returns approval_required with an approval URL.
	err := forwarder.EnsureAccess(t.Context(), "work", service.vault.ID, "", true)
	refused, ok := errors.AsType[*hostedvault.RefusalError](err)
	require.True(t, ok)
	assert.Equal(t, http.StatusForbidden, refused.Status)
	assert.Equal(t, "approval_required", refused.Code)
	assert.True(t, refused.PendingUpload)
	assert.NotEmpty(t, refused.ApprovalURL)

	// Canceling the pending upload releases and abandons the upload-widening open.
	service.mu.Lock()
	askedBeforeCancel := len(service.asked)
	service.mu.Unlock()
	require.NoError(t, forwarder.CancelPendingUpload(t.Context(), "work", service.vault.ID))

	service.mu.Lock()
	released := false
	for i := askedBeforeCancel; i < len(service.asked); i++ {
		if service.asked[i].Operation == provider.OperationRelease {
			released = true
		}
	}
	service.approved = true
	askedBefore := len(service.asked)
	service.mu.Unlock()
	assert.True(t, released, "CancelPendingUpload must ask the provider helper to release the pending open")

	require.NoError(t, forwarder.EnsureAccess(t.Context(), "work", service.vault.ID, "", false))

	service.mu.Lock()
	var lastOpen *provider.Request
	for i := askedBefore; i < len(service.asked); i++ {
		if service.asked[i].Operation == provider.OperationOpen {
			req := service.asked[i]
			lastOpen = &req
		}
	}
	service.mu.Unlock()
	require.NotNil(t, lastOpen)
	assert.Equal(t, []provider.Action{provider.ActionRead}, lastOpen.Actions)
}
