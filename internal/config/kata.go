package config

import (
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"strings"

	"go.kenn.io/kit/embedconfig"
	"go.kenn.io/kit/secretref"
)

// IntegrationsConfig holds optional connections, validated only by their users.
type IntegrationsConfig struct {
	Kata KataConfig `toml:"kata"`
}

// KataConfig never contains a literal credential. Relative key files are vault-relative.
//
//nolint:recvcheck // TOML decoding mutates config; resolving a connection leaves it unchanged.
type KataConfig struct {
	Enabled             bool     `toml:"enabled"`
	Endpoint            string   `toml:"endpoint"`
	APIKeyEnv           string   `toml:"api_key_env"`
	APIKeyFile          string   `toml:"api_key_file"`
	DefaultProject      string   `toml:"default_project"`
	AllowedProjects     []string `toml:"allowed_projects"`
	TrustPrivateNetwork bool     `toml:"trust_private_network"`

	decodeInvalid              bool
	allowedProjectsTypeInvalid bool
}

// UnmarshalTOML defers shape errors in this optional section until a Kata operation.
func (k *KataConfig) UnmarshalTOML(value any) error {
	table, ok := value.(map[string]any)
	if !ok {
		k.decodeInvalid = true
		return nil
	}
	for field, value := range table {
		if field == "allowed_projects" {
			items, valid := value.([]any)
			if !valid {
				k.allowedProjectsTypeInvalid = true
				continue
			}
			k.AllowedProjects = nil
			for _, item := range items {
				project, valid := item.(string)
				k.allowedProjectsTypeInvalid = k.allowedProjectsTypeInvalid || !valid
				k.AllowedProjects = append(k.AllowedProjects, project)
			}
			continue
		}
		if field == "enabled" || field == "trust_private_network" {
			target := &k.Enabled
			if field == "trust_private_network" {
				target = &k.TrustPrivateNetwork
			}
			var valid bool
			*target, valid = value.(bool)
			k.decodeInvalid = k.decodeInvalid || !valid
			continue
		}
		var target *string
		switch field {
		case "endpoint":
			target = &k.Endpoint
		case "api_key_env":
			target = &k.APIKeyEnv
		case "api_key_file":
			target = &k.APIKeyFile
		case "default_project":
			target = &k.DefaultProject
		default:
			k.decodeInvalid = true
			continue
		}
		text, valid := value.(string)
		k.decodeInvalid = k.decodeInvalid || !valid
		*target = text
	}
	return nil
}

// KataConnection is resolved for one operation. Never serialize or log it.
type KataConnection struct {
	Endpoint        string
	APIKey          string
	Project         string
	AllowedProjects []string
}

// Resolve validates only this integration and reads the selected credential at use time.
func (k KataConfig) Resolve(root string) (KataConnection, error) {
	if k.allowedProjectsTypeInvalid {
		return KataConnection{}, errors.New("integrations.kata: allowed_projects must be an array of project names")
	}
	if k.decodeInvalid {
		return KataConnection{}, errors.New("integrations.kata: invalid field or type; credentials require api_key_env or api_key_file")
	}
	if !k.Enabled {
		return KataConnection{}, errors.New("kata integration is disabled; enable [integrations.kata]")
	}
	u, err := url.Parse(strings.TrimSpace(k.Endpoint))
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" ||
		u.Opaque != "" || u.RawPath != "" || u.Path != "" && u.Path != "/" ||
		u.Scheme != "https" && u.Scheme != "http" {
		return KataConnection{}, errors.New("integrations.kata: invalid endpoint; omit credentials, query, fragment, and path beyond /; use HTTPS, loopback HTTP, or trusted private HTTP with trust_private_network = true")
	}
	if u.Scheme == "http" {
		if _, err := embedconfig.CanonicalEndpoint(u.String(), k.TrustPrivateNetwork); err != nil {
			return KataConnection{}, errors.New("integrations.kata: HTTP endpoint must be loopback or, with trust_private_network = true, on a trusted private network; public IPs require HTTPS; a hostname is required")
		}
	}
	if (k.APIKeyEnv == "") == (k.APIKeyFile == "") {
		return KataConnection{}, errors.New("integrations.kata: select exactly one of api_key_env or api_key_file")
	}
	var key string
	if path := k.APIKeyFile; path != "" {
		if !filepath.IsAbs(path) && path != "~" && !strings.HasPrefix(path, "~/") {
			path = filepath.Join(root, path)
		}
		value, err := ReadSecretFile(path)
		if err != nil {
			return KataConnection{}, fmt.Errorf("integrations.kata: api_key_file: %w", err)
		}
		key = value
	} else {
		secret, err := secretref.Ref{Env: k.APIKeyEnv}.Resolve()
		if err != nil {
			return KataConnection{}, errors.New("integrations.kata: credential is missing or invalid")
		}
		key = secret.Value
	}
	// Check the size before trimming, so padding cannot hide an oversized credential.
	oversized := len(key) > 4096
	key = strings.TrimSpace(key)
	if oversized || key == "" || strings.ContainsAny(key, "\r\n") {
		return KataConnection{}, errors.New("integrations.kata: credential is missing or invalid")
	}
	project := strings.TrimSpace(k.DefaultProject)
	if project == "" {
		project = "docbank"
	}
	if !ValidKataProject(project) {
		return KataConnection{}, errors.New("integrations.kata: invalid default_project")
	}
	seen := make(map[string]bool, len(k.AllowedProjects))
	for _, allowed := range k.AllowedProjects {
		if !ValidKataProject(allowed) || seen[allowed] {
			return KataConnection{}, errors.New("integrations.kata: invalid or duplicate allowed_projects")
		}
		seen[allowed] = true
	}
	return KataConnection{Endpoint: strings.TrimRight(u.String(), "/"), APIKey: key, Project: project, AllowedProjects: k.AllowedProjects}, nil
}

// ValidKataProject is shared by configuration and the native Kata client.
func ValidKataProject(project string) bool {
	if project == "" || len(project) > 128 || strings.TrimSpace(project) != project || strings.ContainsAny(project, "#/?\\%") {
		return false
	}
	for _, r := range project {
		if r < 32 || r == 127 {
			return false
		}
	}
	return true
}
