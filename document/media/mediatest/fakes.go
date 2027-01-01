package mediatest

import (
	"context"
	"errors"
	"net/http"
	"net/netip"
	"slices"
)

// RoundTripFunc answers a provider client's requests in process.
type RoundTripFunc func(*http.Request) (*http.Response, error)

// RoundTrip implements [http.RoundTripper].
func (function RoundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return function(request)
}

// Secrets resolves only the credential bindings it holds.
type Secrets map[string]string

// ResolveSecret refuses a binding that was not provided.
func (secrets Secrets) ResolveSecret(_ context.Context, binding string) (string, error) {
	value, ok := secrets[binding]
	if !ok {
		return "", errors.New("missing synthetic secret")
	}
	return value, nil
}

// Resolver answers every DNS lookup with the same addresses.
type Resolver []netip.Addr

// LookupNetIP returns a copy of the addresses.
func (resolver Resolver) LookupNetIP(context.Context, string, string) ([]netip.Addr, error) {
	return slices.Clone(resolver), nil
}
