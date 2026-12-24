package main

import (
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/daemonservertest"
)

func TestDaemonMCPHTTPStartupFailuresReleaseOwnership(t *testing.T) {
	for _, test := range []struct{ name, config, token, port, message string }{
		{name: "invalid port", port: "70000", message: "DOCBANK_MCP_HTTP_PORT"},
		{name: "unknown config", config: "[mcp.http]\nbogus=true\n", message: "unknown key"},
		{name: "missing binding", message: "credential_binding is required"},
		{name: "equal API key", token: "synthetic-api-key", message: "must differ"},
		{name: "occupied port", token: "synthetic-mcp-bearer", message: "listen for MCP HTTP"},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := daemonservertest.MCPEnvironment(t)
			t.Setenv("DOCBANK_API_KEY", "synthetic-api-key")
			t.Setenv("DOCBANK_MCP_HTTP_ENABLED", "true")
			if test.name == "occupied port" {
				listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
				require.NoError(t, err)
				t.Cleanup(func() { _ = listener.Close() })
				_, test.port, err = net.SplitHostPort(listener.Addr().String())
				require.NoError(t, err)
			}
			t.Setenv("DOCBANK_MCP_HTTP_PORT", test.port)
			t.Setenv("DOCBANK_MCP_HTTP_TOKEN", test.token)
			if test.config != "" {
				require.NoError(t, os.WriteFile(filepath.Join(root, "config.toml"), []byte(test.config), 0o600))
			}
			err := runServe(t.Context())
			require.ErrorContains(t, err, test.message)
			assert.NotContains(t, err.Error(), "synthetic-api-key")
			assert.NotContains(t, err.Error(), "synthetic-mcp-bearer")
			daemonservertest.AssertMCPCleanedUp(t, root)
		})
	}
}

// The drain tests serve over in-memory listeners inside synctest bubbles, so
// the drain deadlines run on fake time.
