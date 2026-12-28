package hostedvault_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/internal/hostedvault"
)

// selfSigned makes the kind of certificate a service on this computer keeps
// for itself: it names 127.0.0.1 and no authority signed it.
func selfSigned(t *testing.T) (certificate tls.Certificate, text string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "example service"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, key.Public(), key)
	require.NoError(t, err)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key},
		string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

// present restarts the service's HTTPS side, which answers with s.presented.
func (s *hostingService) present(certificate tls.Certificate, handler http.HandlerFunc) {
	s.server.Close()
	s.presented = certificate
	s.server = httptest.NewUnstartedServer(handler)
	s.server.TLS = &tls.Config{MinVersion: tls.VersionTLS12, GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		return &tls.Config{Certificates: []tls.Certificate{s.presented}, MinVersion: tls.VersionTLS12}, nil
	}}
	s.server.StartTLS()
	s.t.Cleanup(s.server.Close)
}

// ownClient returns a forwarder that makes its own clients, as the daemon does.
func (s *hostingService) ownClient(t *testing.T) *hostedvault.Forwarder {
	t.Helper()
	forwarder := hostedvault.New(hostedvault.Options{Providers: s.providers, Exchange: s.exchange, Now: s.clock})
	t.Cleanup(func() { assert.NoError(t, forwarder.Close(context.WithoutCancel(t.Context()))) })
	return forwarder
}

func TestForwarderReachesAServiceThatHasItsOwnCertificate(t *testing.T) {
	t.Parallel()
	service := newHostingService(t)
	service.approved = true
	certificate, text := selfSigned(t)
	service.present(certificate, service.serveMount)
	service.certificate = text
	forwarder := service.ownClient(t)

	response := serve(t, forwarder, http.MethodGet, service.path("/api/v1/path?path=/inbox"), "")
	assert.Equal(t, http.StatusOK, response.Code, response.Body.String())

	browser, err := forwarder.Do(t.Context(), hostedvault.Request{
		Provider: "work", VaultID: service.vault.ID, Method: http.MethodGet, Path: "/api/v1/search", RawQuery: "q=invoice",
	})
	require.NoError(t, err)
	body, err := io.ReadAll(browser.Body)
	require.NoError(t, err)
	require.NoError(t, browser.Body.Close())
	assert.JSONEq(t, `{"served":"/api/v1/search"}`, string(body))
}

// A program that takes the service's address while the service is stopped must
// not receive a credential or a document.
func TestForwarderSendsNothingToAnAddressWithAnotherCertificate(t *testing.T) {
	t.Parallel()
	service := newHostingService(t)
	service.approved = true
	_, expected := selfSigned(t)
	other, _ := selfSigned(t)
	var reached atomic.Bool
	service.present(other, func(http.ResponseWriter, *http.Request) { reached.Store(true) })
	forwarder := service.ownClient(t)

	for name, certificate := range map[string]string{"another certificate": expected, "no certificate": ""} {
		service.mu.Lock()
		service.certificate = certificate
		service.mu.Unlock()
		requireRefused(t, serve(t, forwarder, http.MethodPost, service.path("/api/v1/uploads"), "hello"),
			http.StatusBadGateway, "vault_unreachable")
		assert.False(t, reached.Load(), name)
	}
}

func TestForwarderFollowsAReplacedCertificate(t *testing.T) {
	t.Parallel()
	service := newHostingService(t)
	service.approved = true
	first, firstText := selfSigned(t)
	service.present(first, service.serveMount)
	service.certificate = firstText
	forwarder := service.ownClient(t)
	target := service.path("/api/v1/path?path=/inbox")
	require.Equal(t, http.StatusOK, serve(t, forwarder, http.MethodGet, target, "").Code)
	before, err := forwarder.ListProviders()
	require.NoError(t, err)

	second, secondText := selfSigned(t)
	service.mu.Lock()
	service.presented, service.certificate = second, secondText
	service.mu.Unlock()
	// Without this the next request could reuse a connection that the first
	// certificate opened.
	service.server.CloseClientConnections()

	assert.Equal(t, http.StatusOK, serve(t, forwarder, http.MethodGet, target, "").Code)
	// A page still showing the old connection must choose the vault again.
	err = forwarder.EnsureAccess(t.Context(), "work", service.vault.ID, before[0].ConfigRevision, false)
	var refused *hostedvault.RefusalError
	require.ErrorAs(t, err, &refused)
	assert.Equal(t, "provider_reconfigured", refused.Code)
}
