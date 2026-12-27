package daemonserver

import (
	"errors"
	"strings"

	"go.kenn.io/docbank/internal/config"
	docmcp "go.kenn.io/docbank/internal/mcp"
)

// ErrMCPHTTPCredentialUnset and errMCPHTTPCredentialUnavailable mark
// configurations that select no inbound bearer.
var (
	ErrMCPHTTPCredentialUnset       = errors.New("[mcp.http] credential_binding is required for HTTP")
	errMCPHTTPCredentialUnavailable = errors.New("MCP HTTP credential is unavailable")
)

// ResolveMCPHTTPBearer reads the bearer named by an already validated config.
func ResolveMCPHTTPBearer(cfg config.Config) (string, error) {
	variable, err := MCPHTTPCredentialVariable(cfg)
	if err != nil {
		return "", err
	}
	token, selected, err := config.EnvironmentSecret(variable)
	if err != nil {
		return "", err
	}
	if !selected {
		return "", errMCPHTTPCredentialUnavailable
	}
	if !docmcp.ValidHTTPBearerToken(token) {
		return "", errors.New("MCP HTTP credential is invalid")
	}
	return token, nil
}

func MCPHTTPCredentialVariable(cfg config.Config) (string, error) {
	reference := cfg.MCP.HTTP.CredentialBinding
	if reference == "" {
		return "", ErrMCPHTTPCredentialUnset
	}
	name := strings.TrimPrefix(reference, "credential:")
	binding, ok := cfg.CredentialBindings[name]
	if !ok {
		return "", errors.New("MCP HTTP credential binding is not configured")
	}
	return binding.EnvironmentVariable, nil
}
