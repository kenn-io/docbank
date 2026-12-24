package daemonservertest

import (
	"bytes"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"testing"

	"github.com/BurntSushi/toml"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/modelruntimetest"
)

func WriteEmbeddingConfig(t *testing.T, root string, cfg config.Config) {
	t.Helper()
	require.NoError(t, modelruntimetest.WriteDaemonASRConfig(root, cfg))
	var encoded bytes.Buffer
	profiles := maps.Clone(cfg.EmbeddingProfiles)
	for name, p := range profiles {
		p.Runtime, p.Embedder = nil, nil
		profiles[name] = p
	}
	require.NoError(t, toml.NewEncoder(&encoded).Encode(map[string]any{"embedding_profiles": profiles}))
	for name, p := range cfg.EmbeddingProfiles {
		if e := p.Embedder; e != nil {
			fmt.Fprintf(&encoded, "[embedding_profiles.%s.embedder]\n", name)
			require.NoError(t, toml.NewEncoder(&encoded).Encode(map[string]any{
				"base_url": e.BaseURL, "model": e.Model, "dims": e.Dims, "fingerprint_salt": e.FingerprintSalt,
				"batch_size": e.BatchSize, "timeout_seconds": e.TimeoutSeconds, "api_key": e.APIKey,
			}))
		}
		runtime := p.Runtime
		fmt.Fprintf(&encoded, "[embedding_profiles.%s.runtime]\n", name)
		require.NoError(t, toml.NewEncoder(&encoded).Encode(map[string]any{
			"adapter_contract": runtime.AdapterContract, "endpoint": runtime.Endpoint, "model_revision": runtime.ModelRevision, "deployment_epoch": runtime.DeploymentEpoch, "provider_revision_header": runtime.ProviderRevisionHeader,
			"request_timeout": runtime.RequestTimeout.Std().String(), "max_request_bytes": runtime.MaxRequestBytes, "allowed_cidrs": runtime.AllowedCIDRs, "proxy_mode": runtime.ProxyMode,
			"connect_timeout": runtime.ConnectTimeout.Std().String(), "keep_alive": runtime.KeepAlive.Std().String(), "tls_handshake_timeout": runtime.TLSHandshakeTimeout.Std().String(),
		}))
	}
	file, err := os.OpenFile(filepath.Join(root, "config.toml"), os.O_APPEND|os.O_WRONLY, 0o600)
	require.NoError(t, err)
	_, err = file.Write(encoded.Bytes())
	require.NoError(t, err)
	require.NoError(t, file.Close())
}
