package config

import (
	"bytes"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"uuid"

	"github.com/BurntSushi/toml"
	"github.com/gofrs/flock"
	"go.kenn.io/kit/atomicfile"

	"go.kenn.io/docbank/docbank/provider"
)

// ProviderConfigHomeEnv overrides the directory that holds providers.toml.
const ProviderConfigHomeEnv = "DOCBANK_CONFIG_HOME"

const providersFileName = "providers.toml"

var providerNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)

// HostedProvider is one configured hosting service.
type HostedProvider struct {
	Origin        string   `toml:"origin" json:"origin"`
	MountPrefix   string   `toml:"mount_prefix" json:"mount_prefix"`
	BrowserOrigin string   `toml:"browser_origin" json:"browser_origin"`
	Helper        []string `toml:"helper" json:"helper"`
	// Certificate is PEM text of the certificates Docbank accepts from Origin,
	// in place of the ones the operating system trusts. Empty uses the system's.
	Certificate string `toml:"certificate,omitempty" json:"certificate,omitempty"`
	// Label is what the web application calls the service. Empty uses its name.
	Label string `toml:"label,omitempty" json:"label,omitempty"`
}

// TrustedCertificates returns the only certificates Docbank accepts from the
// provider's origin, or nil when it accepts the ones the system trusts.
func (p HostedProvider) TrustedCertificates() (*x509.CertPool, error) {
	if p.Certificate == "" {
		return nil, nil //nolint:nilnil // A nil pool is how crypto/tls names the system's.
	}
	pool := x509.NewCertPool()
	for rest := []byte(p.Certificate); len(bytes.TrimSpace(rest)) > 0; {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil || block.Type != "CERTIFICATE" {
			return nil, errors.New("certificate must hold only PEM certificates")
		}
		certificate, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("certificate: %w", err)
		}
		pool.AddCert(certificate)
	}
	return pool, nil
}

// HostedProvidersFile is the saved configuration. InstallationID identifies this Docbank
// installation to every provider and survives reconfiguration.
type HostedProvidersFile struct {
	InstallationID uuid.UUID                 `toml:"installation_id"`
	Providers      map[string]HostedProvider `toml:"providers"`
}

// HostedProviderStore reads and writes providers.toml in one directory.
type HostedProviderStore struct {
	dir string
}

// DefaultHostedProviderStore uses $DOCBANK_CONFIG_HOME, or a docbank directory in the
// operating system's user configuration directory.
func DefaultHostedProviderStore() (HostedProviderStore, error) {
	if dir := os.Getenv(ProviderConfigHomeEnv); dir != "" {
		if !filepath.IsAbs(dir) {
			return HostedProviderStore{}, fmt.Errorf("%s must be an absolute path", ProviderConfigHomeEnv)
		}
		return HostedProviderStore{dir: filepath.Clean(dir)}, nil
	}
	base, err := os.UserConfigDir()
	if err != nil {
		return HostedProviderStore{}, fmt.Errorf("locating the user configuration directory: %w", err)
	}
	return HostedProviderStore{dir: filepath.Join(base, "docbank")}, nil
}

// Path is the configuration file's location.
func (s HostedProviderStore) Path() string { return filepath.Join(s.dir, providersFileName) }

// Load reads the configuration. A missing file is an empty configuration.
func (s HostedProviderStore) Load() (HostedProvidersFile, error) {
	data, err := os.ReadFile(s.Path())
	if errors.Is(err, fs.ErrNotExist) {
		return HostedProvidersFile{Providers: map[string]HostedProvider{}}, nil
	}
	if err != nil {
		return HostedProvidersFile{}, fmt.Errorf("reading %s: %w", s.Path(), err)
	}
	var file HostedProvidersFile
	meta, err := toml.Decode(string(data), &file)
	if err != nil {
		return HostedProvidersFile{}, fmt.Errorf("reading %s: %w", s.Path(), err)
	}
	if undecoded := meta.Undecoded(); len(undecoded) > 0 {
		return HostedProvidersFile{}, fmt.Errorf("reading %s: unknown setting %s", s.Path(), undecoded[0])
	}
	if file.Providers == nil {
		file.Providers = map[string]HostedProvider{}
	}
	for _, name := range slices.Sorted(maps.Keys(file.Providers)) {
		if err := ValidateHostedProvider(name, file.Providers[name]); err != nil {
			return HostedProvidersFile{}, fmt.Errorf("reading %s: [providers.%s]: %w", s.Path(), name, err)
		}
	}
	if len(file.Providers) > 0 && file.InstallationID == uuid.Nil() {
		return HostedProvidersFile{}, fmt.Errorf("reading %s: installation_id is missing", s.Path())
	}
	return file, nil
}

// Update applies change to the saved configuration under a lock and replaces
// the file atomically. When change fails, the file stays as it was. Hold the
// lock only for the change itself: a slow step such as asking a helper belongs
// before Update, so it cannot stall other setups.
func (s HostedProviderStore) Update(change func(*HostedProvidersFile) error) error {
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return fmt.Errorf("creating %s: %w", s.dir, err)
	}
	lock := flock.New(filepath.Join(s.dir, providersFileName+".lock"))
	if err := lock.Lock(); err != nil {
		return fmt.Errorf("locking %s: %w", s.Path(), err)
	}
	defer func() { _ = lock.Unlock() }()
	file, err := s.Load()
	if err != nil {
		return err
	}
	if err := change(&file); err != nil {
		return err
	}
	var data bytes.Buffer
	if err := toml.NewEncoder(&data).Encode(file); err != nil {
		return fmt.Errorf("encoding %s: %w", s.Path(), err)
	}
	if err := atomicfile.WriteFile(s.Path(), data.Bytes(), atomicfile.WithPrivate()); err != nil {
		return fmt.Errorf("writing %s: %w", s.Path(), err)
	}
	return nil
}

// ValidHostedProviderName reports whether name satisfies hosted provider naming rules.
func ValidHostedProviderName(name string) bool {
	return providerNamePattern.MatchString(name)
}

// ValidateHostedProvider checks one provider and its name.
func ValidateHostedProvider(name string, p HostedProvider) error {
	if !ValidHostedProviderName(name) {
		return fmt.Errorf("provider name %q must be 1 to 63 lowercase letters, digits, hyphens, or underscores", name)
	}
	if err := provider.ValidateConnection(p.Origin, p.MountPrefix); err != nil {
		return err
	}
	if err := provider.ValidateOrigin(p.BrowserOrigin); err != nil {
		return fmt.Errorf("browser %w", err)
	}
	if _, err := p.TrustedCertificates(); err != nil {
		return err
	}
	if p.Label != "" {
		if err := provider.ValidateLabel(p.Label); err != nil {
			return err
		}
	}
	return provider.ValidateHelper(p.Helper)
}

// HostedProviderConnection is the identity Docbank sends to the provider's helper.
func HostedProviderConnection(file HostedProvidersFile, p HostedProvider) provider.Connection {
	return provider.Connection{InstallationID: file.InstallationID, Origin: p.Origin, MountPrefix: p.MountPrefix}
}
