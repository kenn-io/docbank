package config

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kit/safefileio"
)

func clearServerEnvironment(t *testing.T) {
	t.Helper()
	for _, name := range []string{"DOCBANK_BIND_ADDR", "DOCBANK_API_PORT", "DOCBANK_API_KEY", "DOCBANK_API_KEY_FILE", "DOCBANK_ALLOWED_HOSTS", "DOCBANK_MCP_HTTP_TOKEN", "DOCBANK_MCP_HTTP_TOKEN_FILE", "DOCBANK_MCP_HTTP_ALLOWED_HOSTS", "DOCBANK_MCP_HTTP_ENABLED", "DOCBANK_MCP_HTTP_PORT"} {
		t.Setenv(name, "")
	}
}

func TestStartupEnvironmentOverridesAbsentAndExistingConfig(t *testing.T) {
	for _, withFile := range []bool{false, true} {
		t.Run(map[bool]string{false: "defaults", true: "toml"}[withFile], func(t *testing.T) {
			clearServerEnvironment(t)
			root := t.TempDir()
			if withFile {
				require.NoError(t, os.WriteFile(filepath.Join(root, "config.toml"), []byte("[server]\napi_port=1234\napi_key='toml-key'\nallowed_hosts=['old.example']\n"), 0o600))
			}
			t.Setenv("DOCBANK_BIND_ADDR", "0.0.0.0")
			t.Setenv("DOCBANK_API_PORT", "8485")
			t.Setenv("DOCBANK_API_KEY", "synthetic-env-key")
			t.Setenv("DOCBANK_ALLOWED_HOSTS", " docbank:8485 , archive.example ")
			cfg, err := Load(root)
			require.NoError(t, err)
			require.NoError(t, cfg.Validate())
			assert.Equal(t, "0.0.0.0", cfg.Server.BindAddr)
			assert.Equal(t, 8485, cfg.Server.APIPort)
			assert.Equal(t, "synthetic-env-key", cfg.Server.APIKey)
			assert.Equal(t, []string{"docbank:8485", "archive.example"}, cfg.Server.AllowedHosts)
			if withFile {
				data, err := os.ReadFile(filepath.Join(root, "config.toml"))
				require.NoError(t, err)
				assert.NotContains(t, string(data), "synthetic-env-key")
			} else {
				_, err := os.Stat(filepath.Join(root, "config.toml"))
				assert.True(t, os.IsNotExist(err))
			}
		})
	}
}

func TestEmptyEnvironmentPreservesTOML(t *testing.T) {
	clearServerEnvironment(t)
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "config.toml"), []byte("[server]\napi_port=1234\napi_key='toml-key'\nallowed_hosts=['docbank']\n"), 0o600))
	cfg, err := Load(root)
	require.NoError(t, err)
	assert.Equal(t, 1234, cfg.Server.APIPort)
	assert.Equal(t, "toml-key", cfg.Server.APIKey)
	assert.Equal(t, []string{"docbank"}, cfg.Server.AllowedHosts)
}

func TestEnvironmentSecretFilesFailClosed(t *testing.T) {
	for _, test := range []struct {
		name, contents string
		valid          bool
	}{
		{"token", "synthetic-key", true}, {"LF", "synthetic-key\n", true}, {"CRLF", "synthetic-key\r\n", true},
		{"empty", "", false}, {"spaces", "a b", false}, {"two lines", "a\nb\n", false},
		{"several newlines", "synthetic-key\n\n", true},
		{"limit", strings.Repeat("x", 4096) + "\n", true}, {"oversized", strings.Repeat("x", 4097), false},
	} {
		t.Run(test.name, func(t *testing.T) {
			clearServerEnvironment(t)
			path := filepath.Join(privateSecretDir(t), "key")
			writePrivateSecret(t, path, test.contents)
			t.Setenv("DOCBANK_API_KEY_FILE", path)
			cfg, err := Load(t.TempDir())
			if test.valid {
				require.NoError(t, err)
				assert.Equal(t, strings.TrimRight(test.contents, "\r\n"), cfg.Server.APIKey)
			} else {
				require.Error(t, err)
				assert.NotContains(t, err.Error(), "synthetic-key")
				assert.NotContains(t, err.Error(), path)
			}
		})
	}
	t.Run("missing", func(t *testing.T) {
		clearServerEnvironment(t)
		path := filepath.Join(privateSecretDir(t), "missing")
		t.Setenv("DOCBANK_API_KEY_FILE", path)
		_, err := Load(t.TempDir())
		require.ErrorContains(t, err, "DOCBANK_API_KEY_FILE: file is missing")
		assert.NotContains(t, err.Error(), path)
	})
	t.Run("directory", func(t *testing.T) {
		clearServerEnvironment(t)
		t.Setenv("DOCBANK_API_KEY_FILE", t.TempDir())
		_, err := Load(t.TempDir())
		require.Error(t, err)
	})
	t.Run("padded path", func(t *testing.T) {
		clearServerEnvironment(t)
		dir := privateSecretDir(t)
		writePrivateSecret(t, filepath.Join(dir, "key"), "synthetic-key")
		// Windows drops trailing spaces from names, so only "key" exists there.
		padded := filepath.Join(dir, "key") + " "
		if runtime.GOOS != "windows" {
			writePrivateSecret(t, padded, "synthetic-padded-key")
		}
		for _, path := range []string{padded, " " + filepath.Join(dir, "key")} {
			value, err := ReadSecretFile(path)
			require.ErrorContains(t, err, "leading or trailing whitespace")
			assert.Empty(t, value)
			assert.NotContains(t, err.Error(), dir)
			t.Setenv("DOCBANK_API_KEY_FILE", path)
			value, _, err = EnvironmentSecret("DOCBANK_API_KEY")
			require.ErrorContains(t, err, "leading or trailing whitespace")
			assert.Empty(t, value)
			assert.NotContains(t, err.Error(), dir)
		}
	})
	t.Run("conflict", func(t *testing.T) {
		clearServerEnvironment(t)
		t.Setenv("DOCBANK_API_KEY", "synthetic-key")
		t.Setenv("DOCBANK_API_KEY_FILE", "missing")
		_, err := Load(t.TempDir())
		require.ErrorContains(t, err, "cannot both")
		assert.NotContains(t, err.Error(), "synthetic-key")
	})
}

func TestNetworkConfigRejectsInvalidSettings(t *testing.T) {
	for _, value := range []string{"-1", "65536", "invalid"} {
		t.Run(value, func(t *testing.T) {
			clearServerEnvironment(t)
			t.Setenv("DOCBANK_API_PORT", value)
			_, err := Load(t.TempDir())
			require.Error(t, err)
		})
	}
	for _, host := range []string{"*", "http://docbank", "docbank:0", "docbank:65536", "", "a,b"} {
		cfg := Default()
		cfg.Server.AllowedHosts = []string{host}
		require.Error(t, cfg.Validate())
	}
	cfg := Default()
	cfg.Server.APIKey = "bad key"
	require.Error(t, cfg.Validate())
	cfg = Default()
	cfg.Server.APIPort = -1
	require.Error(t, cfg.Validate())
}

func TestMCPEnvironmentSelectsBindingWithoutReadingSecretInDaemon(t *testing.T) {
	clearServerEnvironment(t)
	t.Setenv("DOCBANK_MCP_HTTP_TOKEN_FILE", filepath.Join(t.TempDir(), "not-mounted-here"))
	t.Setenv("DOCBANK_MCP_HTTP_ALLOWED_HOSTS", "docbank:7341, archive.example")
	cfg, err := Load(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, cfg.Validate())
	assert.Equal(t, "credential:docbank-mcp-http-env", cfg.MCP.HTTP.CredentialBinding)
	assert.Equal(t, "DOCBANK_MCP_HTTP_TOKEN", cfg.CredentialBindings["docbank-mcp-http-env"].EnvironmentVariable)
	assert.Equal(t, []string{"docbank:7341", "archive.example"}, cfg.MCP.HTTP.AllowedHosts)
}

func TestMCPEnvironmentBindingCollision(t *testing.T) {
	for _, environmentVariable := range []string{"DOCBANK_MCP_HTTP_TOKEN", "DOCBANK_MCP_HTTP_TOKEN_FILE"} {
		t.Run(environmentVariable, func(t *testing.T) {
			clearServerEnvironment(t)
			root := t.TempDir()
			configFile := `[credential_bindings.docbank-mcp-http-env]
environment_variable = "DOCBANK_PROVIDER_KEY"

[credential_bindings.docbank-mcp-http-env-1]
environment_variable = "DOCBANK_OTHER_PROVIDER_KEY"
`
			require.NoError(t, os.WriteFile(filepath.Join(root, "config.toml"), []byte(configFile), 0o600))
			if environmentVariable == "DOCBANK_MCP_HTTP_TOKEN" {
				t.Setenv(environmentVariable, "synthetic-inbound-token")
			} else {
				t.Setenv(environmentVariable, filepath.Join(root, "not-mounted-here"))
			}

			cfg, err := Load(root)
			require.NoError(t, err)
			require.NoError(t, cfg.Validate())
			assert.Equal(t, "credential:docbank-mcp-http-env-2", cfg.MCP.HTTP.CredentialBinding)
			assert.Equal(t, CredentialBindingConfig{EnvironmentVariable: "DOCBANK_PROVIDER_KEY"},
				cfg.CredentialBindings["docbank-mcp-http-env"])
			assert.Equal(t, CredentialBindingConfig{EnvironmentVariable: "DOCBANK_OTHER_PROVIDER_KEY"},
				cfg.CredentialBindings["docbank-mcp-http-env-1"])
			assert.Equal(t, CredentialBindingConfig{EnvironmentVariable: "DOCBANK_MCP_HTTP_TOKEN"},
				cfg.CredentialBindings["docbank-mcp-http-env-2"])
		})
	}
}

// privateSecretDir keeps umask 002 from leaving the folder group-writable,
// which the secret-file rule refuses.
func privateSecretDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0o700))
	return dir
}

func writePrivateSecret(t *testing.T, path, contents string) {
	t.Helper()
	file, err := safefileio.CreatePrivateFile(path)
	require.NoError(t, err)
	_, err = file.WriteString(contents)
	require.NoError(t, err)
	require.NoError(t, file.Close())
}

func TestReadPDFPasswords(t *testing.T) {
	path := filepath.Join(privateSecretDir(t), "passwords")
	file, err := safefileio.CreatePrivateFile(path)
	require.NoError(t, err)
	require.NoError(t, file.Close())
	for _, tc := range []struct {
		name    string
		content string
		want    []string
		problem string
	}{
		{"lines and whitespace", "open\n\ncorrect horse\r\n spaced \n", []string{"open", "correct horse", " spaced "}, ""},
		{"empty file", "", []string{}, ""},
		{"maximum password count", strings.Repeat("x\n", 128), strings.Split(strings.TrimSuffix(strings.Repeat("x\n", 128), "\n"), "\n"), ""},
		{"too many passwords", strings.Repeat("x\n", 129), nil, "128 passwords"},
		{"maximum password length", strings.Repeat("x", 16<<10), []string{strings.Repeat("x", 16<<10)}, ""},
		{"password too long", strings.Repeat("x", (16<<10)+1), nil, "16 KiB"},
		{"byte order mark", "\ufeffopen\n", nil, "BOM"},
		{"invalid UTF-8", "open\xff\n", nil, "UTF-8"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, os.WriteFile(path, []byte(tc.content), 0600))
			got, err := ReadPDFPasswords(path)
			if tc.problem != "" {
				require.ErrorContains(t, err, tc.problem)
				require.NotContains(t, err.Error(), tc.content)
			} else {
				require.NoError(t, err)
				require.Equal(t, tc.want, got)
			}
		})
	}
}

func TestPDFPasswordsPathResolvesAgainstConfigRoot(t *testing.T) {
	clearServerEnvironment(t)
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "config.toml"), []byte("[media]\npdf_passwords_file='passwords'\n"), 0600))
	cfg, err := Load(root)
	require.NoError(t, err)
	require.Equal(t, filepath.Join(root, "passwords"), cfg.Media.PDFPasswordsFile)
}

func TestReadPDFPasswordsErrorsOmitPath(t *testing.T) {
	path := filepath.Join(privateSecretDir(t), "missing")
	_, err := ReadPDFPasswords(path)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), path)
}

func TestPDFPasswordsPathExpandsHome(t *testing.T) {
	clearServerEnvironment(t)
	home, root := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	require.NoError(t, os.WriteFile(filepath.Join(root, "config.toml"), []byte("[media]\npdf_passwords_file='~/sub/../passwords'\n"), 0600))
	cfg, err := Load(root)
	require.NoError(t, err)
	require.Equal(t, home+"/sub/../passwords", cfg.Media.PDFPasswordsFile)
}

func TestDaemonMCPEnvironmentOverridesTOML(t *testing.T) {
	clearServerEnvironment(t)
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "config.toml"), []byte("[mcp.http]\nenabled=false\nport=7341\n"), 0o600))
	cfg, err := Load(root)
	require.NoError(t, err)
	require.NotNil(t, cfg.MCP.HTTP.Enabled)
	assert.False(t, *cfg.MCP.HTTP.Enabled)
	assert.Equal(t, 7341, cfg.MCP.HTTP.Port)

	t.Setenv("DOCBANK_MCP_HTTP_ENABLED", "true")
	t.Setenv("DOCBANK_MCP_HTTP_PORT", "7342")
	cfg, err = Load(root)
	require.NoError(t, err)
	require.NotNil(t, cfg.MCP.HTTP.Enabled)
	assert.True(t, *cfg.MCP.HTTP.Enabled)
	assert.Equal(t, 7342, cfg.MCP.HTTP.Port)

	for name, value := range map[string]string{"DOCBANK_MCP_HTTP_ENABLED": "sometimes", "DOCBANK_MCP_HTTP_PORT": "70000"} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(name, value)
			_, err := Load(root)
			require.ErrorContains(t, err, name)
		})
	}
}

func TestMCPHTTPPlacementFollowsAPIListener(t *testing.T) {
	enabled := true
	for _, test := range []struct {
		name               string
		bind               string
		apiPort, mcpPort   int
		enabled            *bool
		defaultOn, shares  bool
		separateListenAddr string
	}{
		{name: "loopback default", bind: "127.0.0.1", defaultOn: true, shares: true},
		{name: "explicit enable", bind: "127.0.0.1", enabled: &enabled, shares: true},
		{name: "same port as API", bind: "127.0.0.1", apiPort: 7341, mcpPort: 7341, shares: true},
		{name: "separate port", bind: "::1", mcpPort: 7342, separateListenAddr: "[::1]:7342"},
		{name: "network API keeps separate port on loopback", bind: "0.0.0.0", apiPort: 7341, mcpPort: 7342, separateListenAddr: "127.0.0.1:7342"},
		{name: "network API shares its port", bind: "0.0.0.0", apiPort: 7341, shares: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg := Default()
			cfg.Server.BindAddr, cfg.Server.APIPort = test.bind, test.apiPort
			cfg.MCP.HTTP.Port, cfg.MCP.HTTP.Enabled = test.mcpPort, test.enabled
			assert.Equal(t, test.defaultOn, cfg.MCPHTTPDefaultOn())
			assert.Equal(t, test.shares, cfg.MCPHTTPSharesAPIListener())
			if !test.shares {
				assert.Equal(t, test.separateListenAddr, cfg.MCPHTTPListenAddr())
			}
		})
	}
}
