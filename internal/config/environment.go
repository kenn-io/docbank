package config

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"unicode/utf8"

	"go.kenn.io/kit/safefileio"
	"go.kenn.io/kit/secretref"
)

const maxSecretBytes = 4096

// applyEnvironment overlays startup values without changing config.toml.
// Empty environment values preserve the file's setting.
func applyEnvironment(c Config) (Config, error) {
	if value := os.Getenv("DOCBANK_BIND_ADDR"); value != "" {
		c.Server.BindAddr = value
	}
	if value := os.Getenv("DOCBANK_API_PORT"); value != "" {
		port, err := strconv.Atoi(value)
		if err != nil || port < 0 || port > 65535 {
			return Config{}, errors.New("DOCBANK_API_PORT must be an integer from 0 through 65535")
		}
		c.Server.APIPort = port
	}
	if value := os.Getenv("DOCBANK_ALLOWED_HOSTS"); value != "" {
		c.Server.AllowedHosts = strings.Split(value, ",")
		for i := range c.Server.AllowedHosts {
			c.Server.AllowedHosts[i] = strings.TrimSpace(c.Server.AllowedHosts[i])
		}
	}
	key, selected, err := EnvironmentSecret("DOCBANK_API_KEY")
	if err != nil {
		return Config{}, err
	}
	if selected {
		c.Server.APIKey = key
	}
	if value := os.Getenv("DOCBANK_MCP_HTTP_ENABLED"); value != "" {
		enabled, err := strconv.ParseBool(value)
		if err != nil {
			return Config{}, errors.New("DOCBANK_MCP_HTTP_ENABLED must be true or false")
		}
		c.MCP.HTTP.Enabled = &enabled
	}
	if value := os.Getenv("DOCBANK_MCP_HTTP_PORT"); value != "" {
		port, err := strconv.Atoi(value)
		if err != nil || port < 0 || port > 65535 {
			return Config{}, errors.New("DOCBANK_MCP_HTTP_PORT must be an integer from 0 through 65535")
		}
		c.MCP.HTTP.Port = port
	}
	return applyMCPEnvironment(c), nil
}

func applyMCPEnvironment(c Config) Config {
	if value := os.Getenv("DOCBANK_MCP_HTTP_PUBLIC_ORIGIN"); value != "" {
		c.MCP.HTTP.PublicOrigin = value
	}
	if value := os.Getenv("DOCBANK_MCP_HTTP_ALLOWED_HOSTS"); value != "" {
		c.MCP.HTTP.AllowedHosts = strings.Split(value, ",")
		for i := range c.MCP.HTTP.AllowedHosts {
			c.MCP.HTTP.AllowedHosts[i] = strings.TrimSpace(c.MCP.HTTP.AllowedHosts[i])
		}
	}
	// The conventional inbound MCP secret selects a named process-local binding.
	// Its value is resolved only when an MCP HTTP listener starts.
	if os.Getenv("DOCBANK_MCP_HTTP_TOKEN") != "" || os.Getenv("DOCBANK_MCP_HTTP_TOKEN_FILE") != "" {
		const prefix = "docbank-mcp-http-env"
		if c.CredentialBindings == nil {
			c.CredentialBindings = make(map[string]CredentialBindingConfig)
		}
		name := prefix
		for suffix := 1; ; suffix++ {
			if _, exists := c.CredentialBindings[name]; !exists {
				break
			}
			name = fmt.Sprintf("%s-%d", prefix, suffix)
		}
		c.MCP.HTTP.CredentialBinding = "credential:" + name
		c.CredentialBindings[name] = CredentialBindingConfig{EnvironmentVariable: "DOCBANK_MCP_HTTP_TOKEN"}
	}
	return c
}

// EnvironmentSecret resolves NAME or NAME_FILE, rejecting conflicting nonempty
// sources and invalid files. Neither errors nor logs include the secret value.
func EnvironmentSecret(name string) (string, bool, error) {
	value, path := os.Getenv(name), os.Getenv(name+"_FILE")
	if value != "" && path != "" {
		return "", true, fmt.Errorf("%s and %s_FILE cannot both be nonempty", name, name)
	}
	if path != "" {
		var err error
		if value, err = ReadSecretFile(path); err != nil {
			return "", true, fmt.Errorf("%s_FILE: %w", name, err)
		}
	}
	selected := value != "" || path != ""
	if selected && !validSecret(value) {
		return "", true, fmt.Errorf("%s must contain 1-4096 bytes without whitespace or control bytes", name)
	}
	return value, selected, nil
}

// ReadSecretFile reads one secret from a private file, expanding a leading ~/
// and dropping trailing CR/LF. Its errors name neither the path nor the contents.
func ReadSecretFile(path string) (string, error) {
	// Ref.Resolve trims the path, which would read a different file.
	if path != strings.TrimSpace(path) {
		return "", errors.New("secret file path must not have leading or trailing whitespace")
	}
	secret, err := secretref.Ref{File: path}.Resolve()
	// SourceError's own text includes the path; only its reason is safe to show.
	if source, ok := errors.AsType[*secretref.SourceError](err); ok {
		return "", errors.New(source.Reason)
	}
	if err != nil {
		return "", errors.New("cannot read secret file")
	}
	return secret.Value, nil
}

func validSecret(value string) bool {
	if value == "" || len(value) > maxSecretBytes {
		return false
	}
	for _, b := range []byte(value) {
		if b <= ' ' || b == 0x7f {
			return false
		}
	}
	return true
}

// joinUncleaned joins rel to base and keeps "..", which filepath.Join would
// remove, changing the file named when it follows a symlink.
func joinUncleaned(base, rel string) string {
	if base == "" {
		return rel
	}
	return base + string(filepath.Separator) + rel
}

func absUncleaned(path string) (string, error) {
	// Windows removes ".." before following links, and Abs handles drive paths.
	if runtime.GOOS == "windows" {
		return filepath.Abs(path)
	}
	cwd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	return joinUncleaned(cwd, path), nil
}

// ReadPDFPasswords reads an owner-only password file, preserving spaces.
func ReadPDFPasswords(path string) ([]string, error) {
	// OpenSecretFile needs an absolute path; DOCBANK_HOME may be relative.
	if !filepath.IsAbs(path) {
		abs, err := absUncleaned(path)
		if err != nil {
			return nil, errors.New("cannot resolve PDF passwords file")
		}
		path = abs
	}
	file, err := safefileio.OpenSecretFile(path)
	if err != nil {
		return nil, errors.New("cannot open PDF passwords file; it must exist, and it and its parent directories must meet the secret file rules")
	}
	data, readErr := io.ReadAll(io.LimitReader(file, (16<<10)+1))
	closeErr := file.Close()
	if err := errors.Join(readErr, closeErr); err != nil {
		return nil, errors.New("cannot read PDF passwords file")
	}
	defer clear(data)
	if len(data) > 16<<10 || !utf8.Valid(data) || strings.HasPrefix(string(data), "\ufeff") {
		return nil, errors.New("PDF passwords file must be valid UTF-8 without a BOM and at most 16 KiB")
	}
	passwords := []string{}
	for line := range strings.SplitSeq(string(data), "\n") {
		line = strings.TrimSuffix(line, "\r")
		if line != "" {
			passwords = append(passwords, line)
			if len(passwords) > 128 {
				return nil, errors.New("PDF passwords file lists more than 128 passwords")
			}
		}
	}
	return passwords, nil
}
