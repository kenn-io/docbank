// Package config loads the optional $DOCBANK_HOME/config.toml. Every value
// has a default; the file's absence is not an error. Nonempty startup
// environment settings override the corresponding file values.
package config

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"math"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
	"golang.org/x/net/idna"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/docling"
	"go.kenn.io/docbank/document/embedding"
	"go.kenn.io/docbank/document/media"
	"go.kenn.io/docbank/document/mistral"
	"go.kenn.io/docbank/document/pagerender"
	"go.kenn.io/docbank/document/vision"
	"go.kenn.io/docbank/internal/query"
	"go.kenn.io/kit/embedconfig"
)

// Duration is a time.Duration that unmarshals from a TOML string such as
// "30m"; "0" disables the associated timeout.
type Duration time.Duration

// UnmarshalText parses a duration string, rejecting negative durations.
func (d *Duration) UnmarshalText(b []byte) error {
	v, err := time.ParseDuration(string(b))
	if err != nil {
		return fmt.Errorf("invalid duration %q: %w", string(b), err)
	}
	if v < 0 {
		return fmt.Errorf("invalid duration %q: must not be negative", string(b))
	}
	*d = Duration(v)
	return nil
}

// Std returns d as a time.Duration.
func (d Duration) Std() time.Duration { return time.Duration(d) }

// ServerConfig configures the daemon's listener, authentication and idle shutdown.
type ServerConfig struct {
	AllowedHosts []string             `toml:"allowed_hosts"` // additional HTTP authorities
	BindAddr     string               `toml:"bind_addr"`     // default "127.0.0.1"
	APIPort      int                  `toml:"api_port"`      // default 0 (ephemeral)
	APIKey       string               `toml:"api_key"`       // default "" (ephemeral per-run key on loopback)
	Clients      []ServerClientConfig `toml:"clients"`
	IdleTimeout  Duration             `toml:"idle_timeout"` // default 30m; automatically started daemons only
}

// ServerClientConfig names a full-authority API key for request logging.
// Only its digest is retained after resolving the secret reference.
type ServerClientConfig struct {
	Name       string `toml:"name"`
	APIKeyEnv  string `toml:"api_key_env"`
	APIKeyFile string `toml:"api_key_file"`
	keyHash    [sha256.Size]byte
}

// WebConfig controls the built-in web UI.
type WebConfig struct {
	TimelineTimezone    string         `toml:"timeline_timezone"`
	BasePath            string         `toml:"base_path"`
	Enabled             bool           `toml:"enabled"` // default true
	PublicOrigin        string         `toml:"public_origin"`
	AllowedHosts        []string       `toml:"allowed_hosts"`
	TrustPrivateNetwork bool           `toml:"trust_private_network"`
	SessionLifetime     Duration       `toml:"session_lifetime"`
	MapTiles            MapTilesConfig `toml:"map_tiles"`
}

// MapTilesConfig configures the provider for an optional raster map.
type MapTilesConfig struct {
	TileURL     string `toml:"tile_url"`
	Attribution string `toml:"attribution"`
	MaxZoom     int    `toml:"max_zoom"`
}

// MapTilesForProvider returns the map for a choice Settings offers: "off",
// "geoapify", or "usgs". Only geoapify uses the key. A provider's terms must
// allow the daemon to fetch tiles for the browser without a Referer.
func MapTilesForProvider(id, key string) (MapTilesConfig, error) {
	switch id {
	case "off":
		return Default().Web.MapTiles, nil
	case "geoapify":
		key = strings.TrimSpace(key)
		if key == "" {
			return MapTilesConfig{}, errors.New("an API key is required for this map provider")
		}
		return MapTilesConfig{
			TileURL:     "https://maps.geoapify.com/v1/tile/osm-carto/{z}/{x}/{y}.png?apiKey=" + url.QueryEscape(key),
			Attribution: "Powered by Geoapify | © OpenStreetMap contributors",
			MaxZoom:     20,
		}, nil
	case "usgs":
		return MapTilesConfig{
			TileURL:     "https://basemap.nationalmap.gov/arcgis/rest/services/USGSTopo/MapServer/tile/{z}/{y}/{x}",
			Attribution: "Map services and data available from U.S. Geological Survey, National Geospatial Program.",
			MaxZoom:     16,
		}, nil
	}
	return MapTilesConfig{}, fmt.Errorf("unknown map provider %q", id)
}

// Provider names the configured map: "off", "geoapify", "usgs", or "custom".
func (m MapTilesConfig) Provider() string {
	if m.TileURL == "" {
		return "off"
	}
	var key string
	if u, err := url.Parse(m.TileURL); err == nil {
		key = u.Query().Get("apiKey")
	}
	for _, id := range []string{"geoapify", "usgs"} {
		if tiles, err := MapTilesForProvider(id, key); err == nil && tiles == m {
			return id
		}
	}
	return "custom"
}

func (m MapTilesConfig) Host() string {
	u, err := url.Parse(m.TileURL)
	if err != nil || u.Host == "" {
		return ""
	}
	return u.Host
}

func (m MapTilesConfig) Validate() error {
	if m.MaxZoom < 0 || m.MaxZoom > 22 {
		return errors.New("[web.map_tiles] max_zoom must be between 0 and 22")
	}
	if m.TileURL == "" {
		return nil
	}
	u, err := url.Parse(m.TileURL)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Fragment != "" {
		return errors.New("[web.map_tiles] tile_url must use a fixed HTTPS origin without credentials or fragments")
	}
	if !validASCIIHostname(u.Hostname()) {
		return errors.New("[web.map_tiles] tile_url requires a fixed ASCII hostname")
	}
	if _, err := WebHostAuthority(u.Host); err != nil {
		return fmt.Errorf("[web.map_tiles] tile_url: %w", err)
	}
	rawPath, _, _ := strings.Cut(strings.TrimPrefix(m.TileURL, u.Scheme+"://"+u.Host), "?")
	for _, placeholder := range []string{"{z}", "{x}", "{y}"} {
		if !strings.Contains(rawPath, placeholder) {
			return errors.New("[web.map_tiles] tile_url path requires {z}, {x}, and {y}")
		}
	}
	if strings.ContainsAny(strings.NewReplacer("{z}", "0", "{x}", "0", "{y}", "0").Replace(u.Path+u.RawQuery), "{}") {
		return errors.New("[web.map_tiles] tile_url has unsupported placeholders")
	}
	if strings.TrimSpace(m.Attribution) == "" {
		return errors.New("[web.map_tiles] attribution is required")
	}
	return nil
}

func validASCIIHostname(hostname string) bool {
	if net.ParseIP(hostname) != nil {
		return true
	}
	hostname = strings.ToLower(hostname)
	ascii, err := idna.Lookup.ToASCII(hostname)
	return err == nil && ascii == hostname
}

// MCPConfig controls the optional local MCP transports.
type MCPConfig struct {
	HTTP MCPHTTPConfig `toml:"http"`
}

// MCPHTTPConfig controls daemon-hosted MCP HTTP and names the machine-local
// credential used to authenticate MCP clients. The credential value is
// resolved only when an HTTP listener starts.
type MCPHTTPConfig struct {
	// Enabled nil follows MCPHTTPDefaultOn.
	Enabled           *bool    `toml:"enabled"`
	Port              int      `toml:"port"`
	AllowedHosts      []string `toml:"allowed_hosts"`
	PublicOrigin      string   `toml:"public_origin"`
	CredentialBinding string   `toml:"credential_binding"`
}

// MCPHTTPDefaultOn reports whether an unset [mcp.http] enabled hosts MCP when
// its credential resolves: only for a loopback API without a separate port.
func (c Config) MCPHTTPDefaultOn() bool {
	return c.MCP.HTTP.Enabled == nil && c.MCP.HTTP.Port == 0 && isLoopbackHost(c.Server.BindAddr)
}

// MCPHTTPSharesAPIListener reports whether daemon-hosted MCP is served at
// /mcp on the API listener instead of a separate loopback listener.
func (c Config) MCPHTTPSharesAPIListener() bool {
	return c.MCP.HTTP.Port == 0 || c.MCP.HTTP.Port == c.Server.APIPort
}

// MCPHTTPListenAddr returns the separate MCP listener address. It stays on
// loopback even when the API listener faces a network.
func (c Config) MCPHTTPListenAddr() string {
	host := "127.0.0.1"
	if ip := net.ParseIP(c.Server.BindAddr); ip != nil && ip.IsLoopback() {
		host = ip.String()
	}
	return net.JoinHostPort(host, strconv.Itoa(c.MCP.HTTP.Port))
}

// BackupConfig configures the default immutable snapshot repository and its
// compression policy. An empty Repo keeps backup commands available through
// an explicit request path without silently choosing storage under the vault.
type BackupConfig struct {
	Repo      string   `toml:"repo"`
	ZstdLevel int      `toml:"zstd_level"`
	Interval  Duration `toml:"interval"`
	KeepLast  int      `toml:"keep_last"`
}

// MissLogConfig controls the optional private search miss log.
type MissLogConfig struct {
	Enabled       bool `toml:"enabled"`
	RetentionDays int  `toml:"retention_days"`
	MaxRecords    int  `toml:"max_records"`
}

// StorageConfig controls optional daemon-owned physical storage work. Packing
// is non-destructive to logical document authority; GC and repack remain
// explicit operator actions.
type StorageConfig struct {
	PackInterval Duration `toml:"pack_interval"`
	PackMaxBytes int64    `toml:"pack_max_bytes"`
}

// StoreBindingConfig names one machine-local physical storage namespace.
// Credentials, endpoints, and filesystem paths remain deployment
// configuration and never enter portable vault metadata.
type StoreBindingConfig struct {
	Kind              string `toml:"kind"`
	Path              string `toml:"path"`
	Endpoint          string `toml:"endpoint"`
	Region            string `toml:"region"`
	Bucket            string `toml:"bucket"`
	Prefix            string `toml:"prefix"`
	CredentialProfile string `toml:"credential_profile"`
	Priority          int    `toml:"priority"`
	ForcePathStyle    bool   `toml:"force_path_style"`
}

// WatchConfig describes one daemon-owned local inbox. Name and each relative
// source path form the stable, portable source identity; Source itself is a
// machine-local location and is intentionally not archive metadata.
type WatchConfig struct {
	Profiles        WatchProfiles `toml:"profiles"`
	Profile         string        `toml:"profile"`
	Tags            []string      `toml:"tags"`
	CaptureOnChange bool          `toml:"capture_on_change"`
	Name            string        `toml:"name"`
	Source          string        `toml:"source"`
	Destination     string        `toml:"destination"`
	SettleTime      Duration      `toml:"settle_time"`
	MinimumAge      Duration      `toml:"minimum_age"`
	ScanInterval    Duration      `toml:"scan_interval"`
	Exclude         []string      `toml:"exclude"`
	// ExcludePatterns uses docbank add glob semantics; Exclude stays literal.
	ExcludePatterns []string `toml:"exclude_patterns"`
	// DefaultExcludes enables built-in partial-file and conflict exclusions unless false.
	DefaultExcludes *bool `toml:"default_excludes"`
}

// WatchProfiles maps media families to processing profiles.
type WatchProfiles map[string]string

// UnmarshalTOML rejects values that cannot represent a profile map.
func (p *WatchProfiles) UnmarshalTOML(value any) error {
	table, ok := value.(map[string]any)
	if !ok {
		return errors.New("watch profiles must be a table")
	}
	routes := make(WatchProfiles, len(table))
	for family, value := range table {
		name, ok := value.(string)
		if !ok {
			return fmt.Errorf("watch profile for %q must be a string", family)
		}
		routes[family] = name
	}
	*p = routes
	return nil
}

// defaultWatchExcludePatterns lists the built-in watch exclusion glob rules.
var defaultWatchExcludePatterns = [...]string{
	".syncthing.*.tmp",
	"~syncthing~*.tmp",
	"*.sync-conflict-*",
	"*.crdownload",
}

// EffectiveExcludePatterns combines watch defaults with configured glob rules.
func (w WatchConfig) EffectiveExcludePatterns() []string {
	if w.DefaultExcludes != nil && !*w.DefaultExcludes {
		return append([]string{}, w.ExcludePatterns...)
	}
	patterns := append([]string{}, defaultWatchExcludePatterns[:]...)
	for _, pattern := range w.ExcludePatterns {
		if !slices.Contains(defaultWatchExcludePatterns[:], pattern) {
			patterns = append(patterns, pattern)
		}
	}
	return patterns
}

// ProcessingProfileFor selects the configured rendition route for an imported file.
func (w WatchConfig) ProcessingProfileFor(mediaType, filename string) string {
	if w.Profile != "" {
		return w.Profile
	}
	return w.Profiles[query.ClassifyMedia(mediaType, filename)]
}

// RenditionProfileConfig names a deployment binding for one pinned rendition
// descriptor. CredentialBinding is resolved only by the eventual provider
// adapter, never while loading config.toml.
type RenditionProfileConfig struct {
	Model                    string                  `toml:"model"`
	AdapterContract          string                  `toml:"adapter_contract"`
	AuthorizationFingerprint string                  `toml:"authorization_fingerprint"`
	CredentialBinding        string                  `toml:"credential_binding"`
	DeploymentFingerprint    string                  `toml:"deployment_fingerprint"`
	DescriptorID             string                  `toml:"descriptor_id"`
	DescriptorFingerprint    string                  `toml:"descriptor_fingerprint"`
	DiscloseFilename         bool                    `toml:"disclose_filename"`
	DisclosureFingerprint    string                  `toml:"disclosure_fingerprint"`
	MaxDocumentBytes         int64                   `toml:"max_document_bytes"`
	MaxResponseBytes         int64                   `toml:"max_response_bytes"`
	MaxTranscriptChars       int                     `toml:"max_transcript_chars"`
	MaxUnits                 int                     `toml:"max_units"`
	RequestedArtifacts       []string                `toml:"requested_artifacts"`
	TrustBoundary            string                  `toml:"trust_boundary"`
	UploadOptionsFingerprint string                  `toml:"upload_options_fingerprint"`
	Runtime                  *RenditionRuntimeConfig `toml:"runtime"`
}

// EmbeddingChunkConfig pins rendition-chunk input generation.
type EmbeddingChunkConfig struct {
	ContextFingerprint string `toml:"context_fingerprint"`
	Formatter          string `toml:"formatter"`
	MaxTokens          int    `toml:"max_tokens"`
	OverlapTokens      int    `toml:"overlap_tokens"`
	Tokenizer          string `toml:"tokenizer"`
	TokenizerRevision  string `toml:"tokenizer_revision"`
	TruncationPolicy   string `toml:"truncation_policy"`
}

type EmbeddingModelInputEncoderConfig struct {
	Mode     string `toml:"mode"`
	Template string `toml:"template"`
}

type EmbeddingModelInputConfig struct {
	Profile          string                           `toml:"profile"`
	CompatibilityID  string                           `toml:"compatibility_id"`
	Document         EmbeddingModelInputEncoderConfig `toml:"document"`
	Query            EmbeddingModelInputEncoderConfig `toml:"query"`
	QueryInstruction string                           `toml:"query_instruction"`
}

// ProviderEgressConfig pins the destination and transport bounds for a provider.
// Embedded fields stay flat in each runtime's TOML table.
type ProviderEgressConfig struct {
	Endpoint            string   `toml:"endpoint"`
	AllowedCIDRs        []string `toml:"allowed_cidrs"`
	SPKISHA256          []string `toml:"spki_sha256"`
	ProxyMode           string   `toml:"proxy_mode"`
	ConnectTimeout      Duration `toml:"connect_timeout"`
	KeepAlive           Duration `toml:"keep_alive"`
	TLSHandshakeTimeout Duration `toml:"tls_handshake_timeout"`
}

type EmbeddingRuntimeConfig struct {
	ProviderEgressConfig

	Managed    bool   `toml:"-"`
	ServerMode string `toml:"-"`

	MediaFallbackBinding string `toml:"-"`
	Anonymous            bool   `toml:"-"`

	AdapterContract        string   `toml:"adapter_contract"`
	ModelRevision          string   `toml:"model_revision"`
	MinQuerySimilarity     *float64 `toml:"min_query_similarity"`
	DeploymentEpoch        string   `toml:"deployment_epoch"`
	ProviderRevisionHeader string   `toml:"provider_revision_header"`
	CapabilityManifest     string   `toml:"capability_manifest"`
	RequestTimeout         Duration `toml:"request_timeout"`
	MaxRequestBytes        int64    `toml:"max_request_bytes"`
}

// RenditionRuntimeConfig contains deployment-local settings for one external
// rendition provider.
type RenditionRuntimeConfig struct {
	ProviderEgressConfig

	CapabilityManifest string   `toml:"capability_manifest"`
	RequestTimeout     Duration `toml:"request_timeout"`
	TotalTimeout       Duration `toml:"total_timeout"`
	PollInterval       Duration `toml:"poll_interval"`
	MaxPollAttempts    int      `toml:"max_poll_attempts"`
}

type CredentialBindingConfig struct {
	File                string `toml:"-"`
	EnvironmentVariable string `toml:"environment_variable"`
}

// MediaConfig limits original media sources independently of transcript bytes.
type MediaConfig struct {
	MaxSourceBytes   int64  `toml:"max_source_bytes"`
	PDFPasswordsFile string `toml:"pdf_passwords_file"`
}

type MediaOriginConfig struct {
	ProviderEgressConfig

	Provider           string   `toml:"provider"`
	CredentialBinding  string   `toml:"credential_binding"`
	DeploymentRevision string   `toml:"deployment_revision"`
	ProbeTimeout       Duration `toml:"probe_timeout"`
}

// EmbeddingProfileConfig names a deployment binding for one pinned embedding
// descriptor and semantic input kind.
type EmbeddingProfileConfig struct {
	// Embedder is the preferred text-service configuration. The overlapping
	// flat fields remain supported for legacy configurations.
	Embedder                 *embedconfig.Embedder     `toml:"embedder" sensitive:"true"`
	AutoDiscoverVideo        bool                      `toml:"auto_discover_video"`
	Activation               string                    `toml:"activation"`
	AuthorizationFingerprint string                    `toml:"authorization_fingerprint"`
	Chunk                    EmbeddingChunkConfig      `toml:"chunk"`
	CompatibilityID          string                    `toml:"compatibility_id"`
	CredentialBinding        string                    `toml:"credential_binding"`
	DescriptorID             string                    `toml:"descriptor_id"`
	DescriptorFingerprint    string                    `toml:"descriptor_fingerprint"`
	Dimensions               int                       `toml:"dimensions"`
	DisclosureFingerprint    string                    `toml:"disclosure_fingerprint"`
	DocumentFormatter        string                    `toml:"document_formatter"`
	InputKind                string                    `toml:"input_kind"`
	MaxBatchItems            int                       `toml:"max_batch_items"`
	MaxInputBytes            int64                     `toml:"max_input_bytes"`
	MaxInputTokens           int                       `toml:"max_input_tokens"`
	MaxResponseBytes         int64                     `toml:"max_response_bytes"`
	Metric                   string                    `toml:"metric"`
	Model                    string                    `toml:"model"`
	Normalization            string                    `toml:"normalization"`
	QueryFormatter           string                    `toml:"query_formatter"`
	ScalarEncoding           string                    `toml:"scalar_encoding"`
	TrustBoundary            string                    `toml:"trust_boundary"`
	ModelInput               EmbeddingModelInputConfig `toml:"model_input"`
	Runtime                  *EmbeddingRuntimeConfig   `toml:"runtime"`
}

// RetrievalProfileConfig contains bounded candidate limits for one named
// retrieval policy.
type RetrievalProfileConfig struct {
	LexicalLimit int `toml:"lexical_limit"`
	VectorLimit  int `toml:"vector_limit"`
}

// RerankingProfileConfig names one deployment-local reranking provider for a
// processing profile. It stays outside the portable document profile.
type RerankingProfileConfig struct {
	ProviderEgressConfig

	Provider           string   `toml:"provider"`
	Model              string   `toml:"model"`
	CompatibilityEpoch string   `toml:"compatibility_epoch"`
	ModelRevision      string   `toml:"model_revision"`
	CredentialBinding  string   `toml:"credential_binding"`
	CandidateCount     int      `toml:"candidate_count"`
	ExcerptBytes       int      `toml:"excerpt_bytes"`
	Deadline           Duration `toml:"deadline"`
	FailurePolicy      string   `toml:"failure_policy"`
}

// ProcessingProfileConfig assembles named rendition, embedding, and retrieval
// policies without copying provider credentials into portable policy.
type ProcessingProfileConfig struct {
	AttachmentPolicyFingerprint string                  `toml:"attachment_policy_fingerprint"`
	CompletenessFingerprint     string                  `toml:"completeness_fingerprint"`
	ConsentFingerprint          string                  `toml:"consent_fingerprint"`
	Embeddings                  []string                `toml:"embeddings"`
	LexicalSegmenterFingerprint string                  `toml:"lexical_segmenter_fingerprint"`
	MaxDocumentChars            int                     `toml:"max_document_chars"`
	MaxSegmentRunes             int                     `toml:"max_segment_runes"`
	MaxUnitRunes                int                     `toml:"max_unit_runes"`
	NormalizedEvidenceContract  string                  `toml:"normalized_evidence_contract"`
	NormalizerFingerprint       string                  `toml:"normalizer_fingerprint"`
	Rendition                   string                  `toml:"rendition"`
	RenditionContract           string                  `toml:"rendition_contract"`
	RetainProviderMarkdown      bool                    `toml:"retain_provider_markdown"`
	RetainSanitizedMarkdown     bool                    `toml:"retain_sanitized_markdown"`
	RetainTypedArtifacts        bool                    `toml:"retain_typed_artifacts"`
	Retrieval                   string                  `toml:"retrieval"`
	Reranking                   *RerankingProfileConfig `toml:"reranking"`
	SanitizerFingerprint        string                  `toml:"sanitizer_fingerprint"`
	SourceEvidenceContract      string                  `toml:"source_evidence_contract"`
	TrustBoundary               string                  `toml:"trust_boundary"`
}

// ResolvedProcessingProfile pairs the portable document profile with the
// executable retrieval policy built from the same limits. The retrieval
// limits are copied into the document profile, so they are part of the
// profile fingerprint; changing them creates a new profile identity.
type ResolvedProcessingProfile struct {
	Document      document.ProcessingProfileV1
	RetrievalName string
	Retrieval     embedding.RetrievalPolicy
	Reranking     *RerankingProfileConfig
}

// EmailPDFConfig opts into a locally pinned, isolated Chromium renderer.
// No runtime is downloaded or installed by the daemon.
type EmailPDFConfig struct {
	Chromium     string `toml:"chromium"`
	Bundle       string `toml:"bundle"`
	BundleSHA256 string `toml:"bundle_sha256"`
	Version      string `toml:"version"`
	Fonts        string `toml:"fonts"`
	FontsSHA256  string `toml:"fonts_sha256"`
}

// Config is the full contents of config.toml.
type Config struct {
	Integrations       IntegrationsConfig                 `toml:"integrations"`
	Media              MediaConfig                        `toml:"media"`
	PageRuntime        *pagerender.Profile                `toml:"page_runtime"`
	EmailPDF           *EmailPDFConfig                    `toml:"email_pdf"`
	ImageReader        *ImageReaderConfig                 `toml:"image_reader"`
	Server             ServerConfig                       `toml:"server"`
	Web                WebConfig                          `toml:"web"`
	MCP                MCPConfig                          `toml:"mcp"`
	Backup             BackupConfig                       `toml:"backup"`
	MissLog            MissLogConfig                      `toml:"miss_log"`
	Storage            StorageConfig                      `toml:"storage"`
	StoreBindings      map[string]StoreBindingConfig      `toml:"store_bindings"`
	RenditionProfiles  map[string]RenditionProfileConfig  `toml:"rendition_profiles"`
	EmbeddingProfiles  map[string]EmbeddingProfileConfig  `toml:"embedding_profiles"`
	CredentialBindings map[string]CredentialBindingConfig `toml:"credential_bindings"`
	MediaOrigins       map[string]MediaOriginConfig       `toml:"media_origins"`
	RetrievalProfiles  map[string]RetrievalProfileConfig  `toml:"retrieval_profiles"`
	ProcessingProfiles map[string]ProcessingProfileConfig `toml:"processing_profiles"`
	Watches            []WatchConfig                      `toml:"watch"`

	SuppliedMediaEmbeddingProfile string `toml:"supplied_media_embedding_profile"`

	EffectiveProfiles map[string]ResolvedProcessingProfile `toml:"-"`
}

// Default returns the configuration used when config.toml is absent.
func Default() Config {
	return Config{
		Media: MediaConfig{MaxSourceBytes: media.MaxMediaSourceBytes},
		Server: ServerConfig{
			BindAddr:    "127.0.0.1",
			IdleTimeout: Duration(30 * time.Minute),
		},
		Web:                WebConfig{Enabled: true, MapTiles: MapTilesConfig{MaxZoom: 19}},
		Storage:            StorageConfig{PackMaxBytes: 256 << 20},
		MissLog:            MissLogConfig{RetentionDays: 90, MaxRecords: 5000},
		RenditionProfiles:  make(map[string]RenditionProfileConfig),
		EmbeddingProfiles:  make(map[string]EmbeddingProfileConfig),
		CredentialBindings: make(map[string]CredentialBindingConfig),
		MediaOrigins:       make(map[string]MediaOriginConfig),
		RetrievalProfiles:  make(map[string]RetrievalProfileConfig),
		ProcessingProfiles: make(map[string]ProcessingProfileConfig),
	}
}

// Load reads <root>/config.toml, returning Default() if the file does not
// exist. An unrecognized key is treated as a typo and rejected.
func Load(root string) (Config, error) {
	c, err := loadTOML(root)
	if err != nil {
		return Config{}, err
	}
	return applyEnvironment(c)
}

// parse decodes the whole file, rejecting syntax errors and unknown keys.
// It does not resolve paths, apply environment overrides, or validate policy.
func parse(root string) (Config, error) {
	c := Default()
	path, md, err := decodeFile(root, &c)
	if err != nil {
		return Config{}, err
	}
	return validateDecoded(path, c, md)
}

func parseBytes(root string, data []byte) (Config, error) {
	c := Default()
	path := filepath.Join(root, "config.toml")
	md, err := toml.NewDecoder(bytes.NewReader(data)).Decode(&c)
	if err != nil {
		return Config{}, fmt.Errorf("loading %s: %w", path, err)
	}
	return validateDecoded(path, c, md)
}

func validateDecoded(path string, c Config, md toml.MetaData) (Config, error) {
	if undec := md.Undecoded(); len(undec) > 0 {
		return Config{}, fmt.Errorf("loading %s: unknown key %q (typo?)", path, undec[0].String())
	}
	if key, ok := unsupportedEmbedderKey(md); ok {
		return Config{}, fmt.Errorf("loading %s: %q is not supported by the pinned embedding adapter", path, key)
	}
	return c, nil
}

// parseSections parses the whole file as TOML but decodes only the named
// top-level tables into their destinations, rejecting unknown keys inside
// them. Other sections are left for the daemon to check at startup.
func parseSections(root string, sections map[string]any) error {
	var tables map[string]toml.Primitive
	path, md, err := decodeFile(root, &tables)
	if err != nil {
		return err
	}
	for name, table := range tables {
		if dest := sectionDestination(sections, name); dest != nil {
			if err := md.PrimitiveDecode(table, dest); err != nil {
				return fmt.Errorf("loading %s: %w", path, err)
			}
		}
	}
	for _, key := range md.Undecoded() {
		if sectionDestination(sections, key[0]) != nil {
			return fmt.Errorf("loading %s: unknown key %q (typo?)", path, key.String())
		}
	}
	return nil
}

func sectionDestination(sections map[string]any, name string) any {
	for section, dest := range sections {
		if strings.EqualFold(section, name) {
			return dest
		}
	}
	return nil
}

// decodeFile decodes <root>/config.toml into v. A missing file leaves v
// unchanged.
func decodeFile(root string, v any) (string, toml.MetaData, error) {
	path := filepath.Join(root, "config.toml")
	file, err := openConfig(path)
	if errors.Is(err, fs.ErrNotExist) {
		return path, toml.MetaData{}, nil
	}
	if err != nil {
		return path, toml.MetaData{}, fmt.Errorf("loading %s: %w", path, err)
	}
	md, decodeErr := toml.NewDecoder(file).Decode(v)
	closeErr := file.Close()
	if decodeErr != nil {
		return path, toml.MetaData{}, fmt.Errorf("loading %s: %w", path, decodeErr)
	}
	if closeErr != nil {
		return path, toml.MetaData{}, fmt.Errorf("loading %s: %w", path, closeErr)
	}
	return path, md, nil
}

// LoadWeb reads the web settings, checking only [web].
func LoadWeb(root string) (WebConfig, error) {
	c := Default()
	if err := parseSections(root, map[string]any{"web": &c.Web}); err != nil {
		return WebConfig{}, err
	}
	return c.Web, nil
}

// WebEnabled reads the web launcher setting, checking only [web].
func WebEnabled(root string) (bool, error) {
	web, err := LoadWeb(root)
	return web.Enabled, err
}

// LoadMCPHTTP reads MCP HTTP policy without daemon startup overrides,
// checking only [mcp] and [credential_bindings].
func LoadMCPHTTP(root string) (Config, error) {
	c := Default()
	sections := map[string]any{"mcp": &c.MCP, "credential_bindings": &c.CredentialBindings}
	if err := parseSections(root, sections); err != nil {
		return Config{}, err
	}
	c = applyMCPEnvironment(c)
	if err := validateMCPConfig(c); err != nil {
		return Config{}, err
	}
	if reference := c.MCP.HTTP.CredentialBinding; reference != "" {
		name := strings.TrimPrefix(reference, "credential:")
		if err := validateCredentialBinding(name, c.CredentialBindings[name]); err != nil {
			return Config{}, err
		}
	}
	return c, nil
}

// loadTOML resolves all vault-local configuration without startup overrides.
func loadTOML(root string) (Config, error) {
	c, err := parse(root)
	if err != nil {
		return Config{}, err
	}
	return resolveConfig(root, c)
}

func resolveConfig(root string, c Config) (Config, error) {
	path := filepath.Join(root, "config.toml")
	for i := range c.Server.Clients {
		client := &c.Server.Clients[i]
		if (client.APIKeyEnv == "") == (client.APIKeyFile == "") {
			return Config{}, fmt.Errorf("loading %s: [[server.clients]] entry %d: select exactly one of api_key_env or api_key_file", path, i+1)
		}
		var key string
		if file := client.APIKeyFile; file != "" {
			if !filepath.IsAbs(file) && file != "~" && !strings.HasPrefix(file, "~/") {
				file = filepath.Join(root, file)
			}
			var err error
			key, err = ReadSecretFile(file)
			if err != nil {
				return Config{}, fmt.Errorf("loading %s: [[server.clients]] entry %d: api_key_file: %w", path, i+1, err)
			}
		} else {
			key = os.Getenv(client.APIKeyEnv)
		}
		if !validSecret(key) {
			return Config{}, fmt.Errorf("loading %s: [[server.clients]] entry %d: key must contain 1-4096 bytes without whitespace or control bytes", path, i+1)
		}
		client.keyHash = sha256.Sum256([]byte(key))
	}
	if err := resolveBackupRepo(root, &c.Backup); err != nil {
		return Config{}, fmt.Errorf("loading %s: %w", path, err)
	}
	if err := resolveStoreBindings(root, &c); err != nil {
		return Config{}, fmt.Errorf("loading %s: %w", path, err)
	}
	if err := resolveWatches(&c); err != nil {
		return Config{}, fmt.Errorf("loading %s: %w", path, err)
	}
	if p := c.Media.PDFPasswordsFile; p == "~" || strings.HasPrefix(p, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return Config{}, fmt.Errorf("loading %s: [media] pdf_passwords_file: home directory is unavailable", path)
		}
		// Joining would clean .. and change the meaning after a symlink.
		c.Media.PDFPasswordsFile = home + strings.TrimPrefix(p, "~")
	}
	relativePaths := []*string{&c.Media.PDFPasswordsFile}
	for _, profile := range c.EmbeddingProfiles {
		if profile.Runtime != nil {
			relativePaths = append(relativePaths, &profile.Runtime.CapabilityManifest)
		}
	}
	for _, profile := range c.RenditionProfiles {
		if profile.Runtime != nil {
			relativePaths = append(relativePaths, &profile.Runtime.CapabilityManifest)
		}
	}
	for _, configuredPath := range relativePaths {
		if *configuredPath != "" && !filepath.IsAbs(*configuredPath) {
			*configuredPath = filepath.Clean(filepath.Join(root, *configuredPath))
		}
	}
	return c, nil
}

func resolveStoreBindings(root string, c *Config) error {
	home, homeErr := os.UserHomeDir()
	for name, binding := range c.StoreBindings {
		if binding.Kind != "filesystem" || binding.Path == "" {
			continue
		}
		path := binding.Path
		if path == "~" || strings.HasPrefix(path, "~/") || strings.HasPrefix(path, `~\`) {
			if homeErr != nil {
				return fmt.Errorf("resolving [store_bindings.%s] path %q: %w",
					name, path, homeErr)
			}
			if path == "~" {
				path = home
			} else {
				path = filepath.Join(home, strings.TrimLeft(path[1:], `/\`))
			}
		}
		if !filepath.IsAbs(path) {
			path = filepath.Join(root, path)
		}
		absolute, err := filepath.Abs(path)
		if err != nil {
			return fmt.Errorf("resolving [store_bindings.%s] path %q: %w",
				name, binding.Path, err)
		}
		binding.Path = filepath.Clean(absolute)
		c.StoreBindings[name] = binding
	}
	return nil
}

const (
	defaultWatchSettleTime   = 30 * time.Second
	defaultWatchScanInterval = 5 * time.Second
)

func resolveWatches(c *Config) error {
	home, homeErr := os.UserHomeDir()
	names := make(map[string]struct{}, len(c.Watches))
	sources := make(map[string]string, len(c.Watches))
	for i := range c.Watches {
		watch := &c.Watches[i]
		if _, exists := names[watch.Name]; exists {
			return fmt.Errorf("[[watch]] name %q is duplicated", watch.Name)
		}
		names[watch.Name] = struct{}{}
		if watch.Source == "~" || strings.HasPrefix(watch.Source, "~/") ||
			strings.HasPrefix(watch.Source, `~\`) {
			if homeErr != nil {
				return fmt.Errorf("resolving [[watch]] %q source %q: %w",
					watch.Name, watch.Source, homeErr)
			}
			if watch.Source == "~" {
				watch.Source = home
			} else {
				watch.Source = filepath.Join(home, strings.TrimLeft(watch.Source[1:], `/\`))
			}
		}
		if watch.Source != "" && !filepath.IsAbs(watch.Source) {
			return fmt.Errorf("[[watch]] %q source %q must be absolute or start with ~/",
				watch.Name, watch.Source)
		}
		if watch.Source != "" {
			abs, err := filepath.Abs(watch.Source)
			if err != nil {
				return fmt.Errorf("resolving [[watch]] %q source %q: %w",
					watch.Name, watch.Source, err)
			}
			watch.Source = filepath.Clean(abs)
			if prior, exists := sources[watch.Source]; exists {
				return fmt.Errorf("[[watch]] %q and %q use the same source %q",
					prior, watch.Name, watch.Source)
			}
			sources[watch.Source] = watch.Name
		}
		if watch.SettleTime.Std() == 0 {
			watch.SettleTime = Duration(defaultWatchSettleTime)
		}
		if watch.ScanInterval.Std() == 0 {
			watch.ScanInterval = Duration(defaultWatchScanInterval)
		}
	}
	return nil
}

func resolveBackupRepo(root string, backup *BackupConfig) error {
	if backup.Repo == "" {
		return nil
	}
	repo := backup.Repo
	if repo == "~" || strings.HasPrefix(repo, "~/") || strings.HasPrefix(repo, `~\`) {
		home, err := os.UserHomeDir()
		if err != nil {
			return fmt.Errorf("resolving [backup] repo %q: %w", repo, err)
		}
		if repo == "~" {
			repo = home
		} else {
			repo = filepath.Join(home, strings.TrimLeft(repo[1:], `/\`))
		}
	}
	if !filepath.IsAbs(repo) {
		repo = filepath.Join(root, repo)
	}
	abs, err := filepath.Abs(repo)
	if err != nil {
		return fmt.Errorf("resolving [backup] repo %q: %w", backup.Repo, err)
	}
	backup.Repo = filepath.Clean(abs)
	return nil
}

// Validate requires an explicit key for opt-in non-loopback binds. Plain HTTP
// exposes credentials and contents to the selected network; operators must
// provide a trusted transport or network. Loopback can use an ephemeral key.
func (c Config) Validate() error {
	if c.MissLog.RetentionDays < 0 || c.MissLog.RetentionDays > 365 {
		return errors.New("[miss_log] retention_days must be between 1 and 365 (or 0 for default)")
	}
	if c.MissLog.MaxRecords < 0 || c.MissLog.MaxRecords > 100000 {
		return errors.New("[miss_log] max_records must be between 1 and 100000 (or 0 for default)")
	}
	if c.Media.MaxSourceBytes < 0 || c.Media.MaxSourceBytes > media.MaxMediaSourceBytes {
		return fmt.Errorf("[media] max_source_bytes must be between 1 and %d (or 0 for default)", media.MaxMediaSourceBytes)
	}
	if err := validateWebConfig(c); err != nil {
		return err
	}
	if err := c.Web.MapTiles.Validate(); err != nil {
		return err
	}
	if c.PageRuntime != nil {
		if err := c.PageRuntime.Validate(); err != nil {
			return fmt.Errorf("[page_runtime]: %w", err)
		}
	}
	if c.Backup.ZstdLevel != 0 && (c.Backup.ZstdLevel < 1 || c.Backup.ZstdLevel > 19) {
		return fmt.Errorf("[backup] zstd_level %d: want 0 or 1-19", c.Backup.ZstdLevel)
	}
	if err := c.Backup.ValidateSchedule(); err != nil {
		return err
	}
	if c.Storage.PackMaxBytes < 0 {
		return errors.New("[storage] pack_max_bytes must not be negative")
	}
	if c.Storage.PackInterval.Std() < 0 {
		return errors.New("[storage] pack_interval must not be negative")
	}
	if c.Storage.PackInterval.Std() > 0 && c.Storage.PackMaxBytes == 0 {
		return errors.New("[storage] pack_max_bytes must be positive when pack_interval is enabled")
	}
	if err := validateStoreBindings(c.StoreBindings); err != nil {
		return err
	}
	if err := validateProcessingProfiles(c); err != nil {
		return err
	}
	if err := c.validateSuppliedMediaEmbeddingProfile(); err != nil {
		return err
	}
	if err := validateMCPConfig(c); err != nil {
		return err
	}
	if err := validateMediaOrigins(c); err != nil {
		return err
	}
	for _, watch := range c.Watches {
		if watch.Profile != "" && watch.Profiles != nil {
			return fmt.Errorf("watch %q profile and profiles are mutually exclusive", watch.Name)
		}
		if watch.Profile != "" {
			if err := c.validateWatchProfile(watch.Name, watch.Profile); err != nil {
				return err
			}
		}
		for _, family := range slices.Sorted(maps.Keys(watch.Profiles)) {
			name := watch.Profiles[family]
			if !query.ValidMediaFamily(family) {
				return fmt.Errorf("watch %q unknown media family %q", watch.Name, family)
			}
			if err := c.validateWatchProfile(watch.Name, name); err != nil {
				return err
			}
		}
		if err := validateWatch(watch); err != nil {
			return err
		}
	}
	if c.Server.APIPort < 0 || c.Server.APIPort > 65535 {
		return errors.New("[server] api_port must be from 0 through 65535")
	}
	if c.Server.APIKey != "" && !ValidSecret(c.Server.APIKey) {
		return errors.New("[server] api_key must contain 1-4096 bytes without whitespace or control bytes")
	}
	if err := c.Server.validateClients(); err != nil {
		return err
	}
	if err := ValidateAllowedHosts(c.Server.AllowedHosts); err != nil {
		return fmt.Errorf("[server] allowed_hosts: %w", err)
	}
	host := c.Server.BindAddr
	if isLoopbackHost(host) {
		return nil
	}
	if net.ParseIP(host) == nil {
		return fmt.Errorf("[server] bind_addr %q: not an IP address or localhost", host)
	}
	if c.Server.APIKey == "" {
		return errors.New("[server] non-loopback bind_addr requires an explicit api_key; plain HTTP requires a trusted network or encrypted tunnel")
	}
	return nil
}

func validateMCPConfig(c Config) error {
	if c.MCP.HTTP.PublicOrigin != "" {
		if _, err := CanonicalWebOrigin(c.MCP.HTTP.PublicOrigin); err != nil {
			return fmt.Errorf("[mcp.http] public_origin: %w", err)
		}
	}
	if c.MCP.HTTP.Port < 0 || c.MCP.HTTP.Port > 65535 {
		return errors.New("[mcp.http] port must be from 0 through 65535")
	}
	if err := ValidateAllowedHosts(c.MCP.HTTP.AllowedHosts); err != nil {
		return fmt.Errorf("[mcp.http] allowed_hosts: %w", err)
	}
	reference := c.MCP.HTTP.CredentialBinding
	if reference == "" {
		return nil
	}
	if !credentialReferencePattern.MatchString(reference) {
		return errors.New("[mcp.http] credential_binding must use credential:<name>")
	}
	name := strings.TrimPrefix(reference, "credential:")
	if _, ok := c.CredentialBindings[name]; !ok {
		return fmt.Errorf("[mcp.http] credential binding %q is not defined", reference)
	}
	return nil
}

var mediaOriginRevisionPattern = regexp.MustCompile(`^[A-Za-z0-9._+-]{1,128}$`)

func validateMediaOrigins(c Config) error {
	const capSelfHostedProvider = "cap.self-hosted"
	seenAuthorities := make(map[string]string, len(c.MediaOrigins))
	for name, origin := range c.MediaOrigins {
		prefix := fmt.Sprintf("[media_origins.%s]", name)
		if err := validateProfileName(name, prefix); err != nil {
			return err
		}
		if origin.Provider != capSelfHostedProvider {
			return fmt.Errorf("%s provider must be %s", prefix, capSelfHostedProvider)
		}
		parsed, err := validateProviderEgressConfig(origin.ProviderEgressConfig, prefix)
		if err != nil {
			return err
		}
		if parsed.Path != "" && parsed.Path != "/" {
			return fmt.Errorf("%s endpoint must be an absolute root origin", prefix)
		}
		hostname := parsed.Hostname()
		if strings.HasSuffix(hostname, ".") {
			return fmt.Errorf("%s endpoint host must not have a trailing dot", prefix)
		}
		for _, character := range hostname {
			if character > 127 {
				return fmt.Errorf("%s endpoint host must be ASCII", prefix)
			}
		}
		if !validASCIIHostname(hostname) {
			return fmt.Errorf("%s endpoint host is not valid under IDNA lookup rules", prefix)
		}
		if !credentialReferencePattern.MatchString(origin.CredentialBinding) {
			return fmt.Errorf("%s credential_binding must use credential:<name>", prefix)
		}
		credentialName := strings.TrimPrefix(origin.CredentialBinding, "credential:")
		if _, ok := c.CredentialBindings[credentialName]; !ok {
			return fmt.Errorf("%s credential binding %q is not defined", prefix, origin.CredentialBinding)
		}
		if !mediaOriginRevisionPattern.MatchString(origin.DeploymentRevision) {
			return fmt.Errorf("%s deployment_revision must contain 1-128 ASCII revision characters", prefix)
		}
		if origin.ProbeTimeout.Std() <= 0 || origin.ProbeTimeout.Std() > time.Minute {
			return fmt.Errorf("%s probe_timeout must be between 1ns and 1m", prefix)
		}
		port := parsed.Port()
		if port == "" {
			if parsed.Scheme == "https" {
				port = "443"
			} else {
				port = "80"
			}
		} else {
			portNumber, portErr := strconv.ParseUint(port, 10, 16)
			if portErr != nil {
				return fmt.Errorf("%s endpoint port is invalid", prefix)
			}
			port = strconv.FormatUint(portNumber, 10)
		}
		authority := strings.ToLower(parsed.Scheme) + "://" + strings.ToLower(hostname) + ":" + port
		if previous, exists := seenAuthorities[authority]; exists {
			return fmt.Errorf("%s endpoint duplicates [media_origins.%s]", prefix, previous)
		}
		seenAuthorities[authority] = name
	}
	return nil
}

var storeBindingNamePattern = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,62}$`)

var lowercaseSHA256Pattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
var credentialReferencePattern = regexp.MustCompile(`^credential:[a-z][a-z0-9_-]{0,62}$`)
var environmentVariablePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

const (
	MistralOCRAdapterContract          = mistral.DocumentAdapterContract
	DoclingASRAdapterContract          = docling.ASRAdapterContract
	DoclingASRM4AAdapterContract       = docling.ASRM4AAdapterContract
	DoclingASRVideoAdapterContract     = docling.ASRVideoAdapterContract
	DoclingASRQuickTimeAdapterContract = docling.ASRQuickTimeAdapterContract
	DoclingDocumentAdapterContract     = docling.DocumentAdapterContract
)

func validateCredentialBinding(name string, binding CredentialBindingConfig) error {
	if err := validateProfileName(name, fmt.Sprintf("[credential_bindings.%s]", name)); err != nil {
		return err
	}
	if !environmentVariablePattern.MatchString(binding.EnvironmentVariable) {
		return fmt.Errorf("[credential_bindings.%s] environment_variable must be a variable name", name)
	}
	return nil
}

func validateProcessingProfiles(c Config) error {
	for name, binding := range c.CredentialBindings {
		if err := validateCredentialBinding(name, binding); err != nil {
			return err
		}
	}
	for name, profile := range c.RenditionProfiles {
		prefix := fmt.Sprintf("[rendition_profiles.%s]", name)
		if err := validateProfileName(name, prefix); err != nil {
			return err
		}
		if err := validateRenditionProfileConfig(profile, prefix); err != nil {
			return err
		}
		if profile.Runtime != nil {
			credentialName := strings.TrimPrefix(profile.CredentialBinding, "credential:")
			if _, ok := c.CredentialBindings[credentialName]; !ok {
				return fmt.Errorf("%s runtime credential binding %q is not defined", prefix, profile.CredentialBinding)
			}
		}
	}
	for name := range c.EmbeddingProfiles {
		profile, err := c.EmbeddingProfile(name)
		if err != nil {
			return err
		}
		prefix := fmt.Sprintf("[embedding_profiles.%s]", name)
		if err := validateProfileName(name, prefix); err != nil {
			return err
		}
		if err := validateEmbeddingProfileConfig(profile, prefix); err != nil {
			return err
		}
		if profile.Runtime != nil && !profile.Runtime.Anonymous && (profile.Embedder == nil || profile.Embedder.APIKey.IsZero()) {
			credentialName := strings.TrimPrefix(profile.CredentialBinding, "credential:")
			if _, ok := c.CredentialBindings[credentialName]; !ok {
				return fmt.Errorf("%s runtime credential binding %q is not defined", prefix, profile.CredentialBinding)
			}
		}
	}
	for name, profile := range c.RetrievalProfiles {
		prefix := fmt.Sprintf("[retrieval_profiles.%s]", name)
		if err := validateProfileName(name, prefix); err != nil {
			return err
		}
		if err := validateRetrievalProfileConfig(profile, prefix); err != nil {
			return err
		}
	}
	for name, profile := range c.ProcessingProfiles {
		if name == LocalFacesProfile {
			return fmt.Errorf("profile %q is reserved", LocalFacesProfile)
		}
		prefix := fmt.Sprintf("[processing_profiles.%s]", name)
		if err := validateProfileName(name, prefix); err != nil {
			return err
		}
		if profile.Reranking != nil {
			if err := validateRerankingProfileConfig(*profile.Reranking, prefix+".reranking"); err != nil {
				return err
			}
			credentialName := strings.TrimPrefix(profile.Reranking.CredentialBinding, "credential:")
			if _, ok := c.CredentialBindings[credentialName]; !ok {
				return fmt.Errorf("%s.reranking credential binding %q is not defined", prefix, profile.Reranking.CredentialBinding)
			}
		}
		assembled, err := c.assembleProcessingProfile(name)
		if err != nil {
			return err
		}
		if _, _, err := document.CanonicalProfile(assembled.Document); err != nil {
			return fmt.Errorf("%s is invalid: %w", prefix, err)
		}
	}

	return nil
}

func validateRetrievalProfileConfig(profile RetrievalProfileConfig, prefix string) error {
	if profile.LexicalLimit <= 0 || profile.LexicalLimit > embedding.MaxCandidateLimit {
		return fmt.Errorf("%s lexical_limit must be between 1 and %d", prefix, embedding.MaxCandidateLimit)
	}
	if profile.VectorLimit <= 0 || profile.VectorLimit > embedding.MaxCandidateLimit {
		return fmt.Errorf("%s vector_limit must be between 1 and %d", prefix, embedding.MaxCandidateLimit)
	}
	return nil
}

func validateRerankingProfileConfig(profile RerankingProfileConfig, prefix string) error {
	if profile.Provider != "zeroentropy" && profile.Provider != "cohere" {
		return fmt.Errorf("%s provider must be zeroentropy or cohere", prefix)
	}
	if profile.Model == "" {
		return fmt.Errorf("%s model is required", prefix)
	}
	switch profile.Provider {
	case "zeroentropy":
		if profile.Model != "zerank-2" {
			return fmt.Errorf("%s model must be zerank-2 for zeroentropy", prefix)
		}
		if profile.Endpoint != "https://api.zeroentropy.dev" {
			return fmt.Errorf("%s endpoint must be https://api.zeroentropy.dev", prefix)
		}
	case "cohere":
		if profile.Model != "rerank-v4.0-pro" && profile.Model != "rerank-v4.0-fast" {
			return fmt.Errorf("%s model is invalid for cohere", prefix)
		}
		if profile.Endpoint != "https://api.cohere.com" {
			return fmt.Errorf("%s endpoint must be https://api.cohere.com", prefix)
		}
	}
	if !credentialReferencePattern.MatchString(profile.CredentialBinding) {
		return fmt.Errorf("%s credential_binding must use credential:<name>", prefix)
	}
	if profile.CandidateCount <= 0 || profile.CandidateCount > embedding.MaxCandidateLimit {
		return fmt.Errorf("%s candidate_count must be between 1 and %d", prefix, embedding.MaxCandidateLimit)
	}
	if profile.ExcerptBytes <= 0 || profile.ExcerptBytes > 4<<10 {
		return fmt.Errorf("%s excerpt_bytes must be between 1 and 4096", prefix)
	}
	if profile.Deadline.Std() <= 0 || profile.Deadline.Std() > 5*time.Minute {
		return fmt.Errorf("%s deadline must be between 1ns and 5m", prefix)
	}
	if profile.FailurePolicy != "degrade" && profile.FailurePolicy != "fail_closed" {
		return fmt.Errorf("%s failure_policy must be degrade or fail_closed", prefix)
	}
	if profile.CompatibilityEpoch != "" && profile.ModelRevision == "" ||
		profile.CompatibilityEpoch == "" && profile.ModelRevision != "" ||
		profile.CompatibilityEpoch != "" && profile.ModelRevision != profile.CompatibilityEpoch {
		return fmt.Errorf("%s compatibility_epoch and model_revision must match", prefix)
	}
	if _, err := validateProviderEgressConfig(profile.ProviderEgressConfig, prefix); err != nil {
		return err
	}
	return nil
}

func validateRenditionProfileConfig(profile RenditionProfileConfig, prefix string) error {
	for field, value := range map[string]string{
		"adapter_contract": profile.AdapterContract, "descriptor_id": profile.DescriptorID,
		"trust_boundary": profile.TrustBoundary,
	} {
		if value == "" {
			return fmt.Errorf("%s %s is required", prefix, field)
		}
	}
	for field, value := range map[string]string{
		"authorization_fingerprint": profile.AuthorizationFingerprint, "deployment_fingerprint": profile.DeploymentFingerprint,
		"descriptor_fingerprint": profile.DescriptorFingerprint, "disclosure_fingerprint": profile.DisclosureFingerprint,
		"upload_options_fingerprint": profile.UploadOptionsFingerprint,
	} {
		if !lowercaseSHA256Pattern.MatchString(value) {
			return fmt.Errorf("%s %s must be a lowercase SHA-256 value", prefix, field)
		}
	}
	if !credentialReferencePattern.MatchString(profile.CredentialBinding) {
		return fmt.Errorf("%s credential_binding must use credential:<name>", prefix)
	}
	if profile.MaxDocumentBytes <= 0 || profile.MaxDocumentBytes > 1<<40 {
		return fmt.Errorf("%s max document bytes must be between 1 and %d", prefix, int64(1<<40))
	}
	if profile.MaxResponseBytes <= 0 || profile.MaxResponseBytes > 1<<30 {
		return fmt.Errorf("%s max response bytes must be between 1 and %d", prefix, int64(1<<30))
	}
	if profile.AdapterContract == DoclingASRAdapterContract || profile.AdapterContract == DoclingASRM4AAdapterContract || profile.AdapterContract == DoclingASRVideoAdapterContract || profile.AdapterContract == DoclingASRQuickTimeAdapterContract || profile.AdapterContract == document.WorkerASRAdapter {
		if _, err := document.NewEvidencePolicy(profile.MaxTranscriptChars); err != nil {
			return fmt.Errorf("%s max_transcript_chars is invalid: %w", prefix, err)
		}
	}
	if (profile.AdapterContract == DoclingDocumentAdapterContract || profile.AdapterContract == document.WorkerDocumentAdapter || profile.AdapterContract == MistralOCRAdapterContract) && profile.MaxTranscriptChars != 0 {
		return fmt.Errorf("%s max_transcript_chars is only supported for ASR", prefix)
	}
	if profile.AdapterContract == document.WorkerDocumentAdapter || profile.AdapterContract == document.WorkerASRAdapter {
		if profile.TrustBoundary != string(document.RenditionTrustOperatorNetwork) || profile.MaxDocumentBytes > 100<<20 || profile.MaxResponseBytes > 128<<20 || (profile.AdapterContract == document.WorkerDocumentAdapter && profile.MaxUnits > 200) {
			return fmt.Errorf("%s worker requires operator_network, source <=100 MiB, result <=128 MiB and document units <=200", prefix)
		}
	}
	if profile.Model != "" && profile.AdapterContract != vision.AdapterContract && profile.AdapterContract != vision.UnderstandingAdapterContract && profile.AdapterContract != document.PDFPagesAdapterContract {
		return fmt.Errorf("%s model is only supported for %s, %s, or %s", prefix, vision.AdapterContract, vision.UnderstandingAdapterContract, document.PDFPagesAdapterContract)
	}

	if profile.MaxUnits <= 0 || profile.MaxUnits > 1_000_000 {
		return fmt.Errorf("%s max units must be between 1 and 1000000", prefix)
	}
	if len(profile.RequestedArtifacts) == 0 || len(profile.RequestedArtifacts) > 4 {
		return fmt.Errorf("%s requested_artifacts must contain 1-4 roles", prefix)
	}
	seenArtifacts := make(map[string]struct{}, len(profile.RequestedArtifacts))
	for _, role := range profile.RequestedArtifacts {
		switch document.EvidenceArtifactRole(role) {
		case document.EvidenceArtifactImage, document.EvidenceArtifactMarkdown,
			document.EvidenceArtifactStructured, document.EvidenceArtifactTranscript:
		default:
			return fmt.Errorf("%s requested artifact role %q is unknown", prefix, role)
		}
		if _, exists := seenArtifacts[role]; exists {
			return fmt.Errorf("%s requested artifact role %q is duplicated", prefix, role)
		}
		seenArtifacts[role] = struct{}{}
	}
	if profile.Runtime != nil {
		return validateRenditionRuntimeConfig(profile, prefix)
	}
	return nil
}

func validateRenditionRuntimeConfig(profile RenditionProfileConfig, prefix string) error {
	runtime := profile.Runtime
	if profile.AdapterContract != DoclingASRAdapterContract && profile.AdapterContract != DoclingASRM4AAdapterContract && profile.AdapterContract != DoclingASRVideoAdapterContract && profile.AdapterContract != DoclingASRQuickTimeAdapterContract && profile.AdapterContract != DoclingDocumentAdapterContract && profile.AdapterContract != MistralOCRAdapterContract && profile.AdapterContract != vision.AdapterContract && profile.AdapterContract != vision.UnderstandingAdapterContract && profile.AdapterContract != document.PDFPagesAdapterContract && profile.AdapterContract != document.WorkerDocumentAdapter && profile.AdapterContract != document.WorkerASRAdapter {
		return fmt.Errorf("%s runtime is supported only for %s, %s, %s, %s, %s, %s, %s, %s, %s, %s, or %s", prefix, DoclingASRAdapterContract, DoclingASRM4AAdapterContract, DoclingASRVideoAdapterContract, DoclingASRQuickTimeAdapterContract, DoclingDocumentAdapterContract, MistralOCRAdapterContract, vision.AdapterContract, vision.UnderstandingAdapterContract, document.PDFPagesAdapterContract, document.WorkerDocumentAdapter, document.WorkerASRAdapter)
	}
	if profile.AdapterContract == MistralOCRAdapterContract {
		return validateMistralRuntime(profile, prefix)
	}
	if runtime.CapabilityManifest != "" {
		return fmt.Errorf("%s capability_manifest is only supported for Mistral", prefix)
	}
	if profile.TrustBoundary != string(document.RenditionTrustOperatorNetwork) &&
		profile.TrustBoundary != string(document.RenditionTrustHostedProvider) {
		return fmt.Errorf("%s runtime trust_boundary must be operator_network or hosted_provider", prefix)
	}
	switch profile.AdapterContract {
	case vision.AdapterContract, vision.UnderstandingAdapterContract, document.PDFPagesAdapterContract:
		if runtime.RequestTimeout.Std() <= 0 || runtime.RequestTimeout.Std() > vision.MaxRequestTimeout {
			return fmt.Errorf("%s runtime request_timeout must be positive and at most 10m", prefix)
		}
		if _, err := vision.Descriptor(profile.DescriptorID, profile.Model, document.RenditionTrustBoundary(profile.TrustBoundary)); err != nil {
			return fmt.Errorf("%s: %w", prefix, err)
		}
		if (profile.AdapterContract == document.PDFPagesAdapterContract) != (profile.DescriptorID == document.PDFPagesProviderID) {
			return fmt.Errorf("%s PDF pages requires its own task and adapter", prefix)
		}
		if (profile.AdapterContract == vision.UnderstandingAdapterContract) != (profile.DescriptorID == vision.UnderstandingProviderID) {
			return fmt.Errorf("%s image understanding requires its own task and adapter", prefix)
		}
		if profile.DiscloseFilename || len(profile.RequestedArtifacts) != 1 || profile.RequestedArtifacts[0] != string(document.EvidenceArtifactStructured) || profile.MaxResponseBytes > vision.MaxResponseBytes {
			return fmt.Errorf("%s vision requires a withheld filename, structured evidence, and at most 1 MiB response", prefix)
		}
	case DoclingASRAdapterContract, DoclingASRM4AAdapterContract, DoclingASRVideoAdapterContract, DoclingASRQuickTimeAdapterContract, document.WorkerASRAdapter:
		if len(profile.RequestedArtifacts) != 1 || profile.RequestedArtifacts[0] != string(document.EvidenceArtifactTranscript) {
			return fmt.Errorf("%s runtime requires exactly the transcript artifact role", prefix)
		}
	default:
		hasMarkdown := false
		for _, role := range profile.RequestedArtifacts {
			switch document.EvidenceArtifactRole(role) {
			case document.EvidenceArtifactMarkdown:
				hasMarkdown = true
			case document.EvidenceArtifactStructured:
			default:
				return fmt.Errorf("%s document runtime supports only markdown and structured_evidence artifact roles", prefix)
			}
		}
		if !hasMarkdown {
			return fmt.Errorf("%s document runtime requires the markdown artifact role", prefix)
		}
	}
	parsed, err := validateProviderEgressConfig(runtime.ProviderEgressConfig, prefix)
	if err != nil {
		return err
	}
	if profile.TrustBoundary == string(document.RenditionTrustOperatorNetwork) {
		for _, value := range runtime.AllowedCIDRs {
			network, _ := netip.ParsePrefix(value) // Parsed by validateProviderEgressConfig.
			if !privateRenditionNetwork(network) {
				return fmt.Errorf("%s operator_network allowed CIDRs must be private, shared, or loopback", prefix)
			}
		}
	}
	if err := validateRenditionOrigin(parsed, document.RenditionTrustBoundary(profile.TrustBoundary)); err != nil {
		return fmt.Errorf("%s: %w", prefix, err)
	}
	if profile.AdapterContract != vision.AdapterContract && profile.AdapterContract != vision.UnderstandingAdapterContract && profile.AdapterContract != document.PDFPagesAdapterContract && (runtime.RequestTimeout.Std() <= 0 || runtime.RequestTimeout.Std() > 24*time.Hour ||
		runtime.TotalTimeout.Std() <= 0 || runtime.TotalTimeout.Std() > 24*time.Hour ||
		runtime.PollInterval.Std() <= 0 || runtime.PollInterval.Std() > runtime.TotalTimeout.Std() ||
		runtime.MaxPollAttempts <= 0 || runtime.MaxPollAttempts > 10_000) {
		return fmt.Errorf("%s runtime request and poll bounds are invalid", prefix)
	}
	return nil
}

func validateMistralRuntime(profile RenditionProfileConfig, prefix string) error {
	runtime := profile.Runtime
	if profile.TrustBoundary != string(document.RenditionTrustHostedProvider) {
		return fmt.Errorf("%s Mistral runtime requires hosted_provider", prefix)
	}
	if len(profile.RequestedArtifacts) != 1 || profile.RequestedArtifacts[0] != string(document.EvidenceArtifactMarkdown) {
		return fmt.Errorf("%s Mistral runtime requires exactly provider_markdown", prefix)
	}
	if runtime.CapabilityManifest == "" || !filepath.IsAbs(runtime.CapabilityManifest) {
		return fmt.Errorf("%s Mistral runtime requires an absolute capability_manifest", prefix)
	}
	if _, err := validateProviderEgressConfig(runtime.ProviderEgressConfig, prefix); err != nil {
		return err
	}
	if runtime.RequestTimeout.Std() <= 0 || runtime.RequestTimeout.Std() > 10*time.Minute || runtime.TotalTimeout != 0 || runtime.PollInterval != 0 || runtime.MaxPollAttempts != 0 {
		return fmt.Errorf("%s Mistral runtime requires request_timeout > 0 and <= 10 minutes and zero poll bounds", prefix)
	}
	if _, err := profile.MistralPolicy(); err != nil {
		return fmt.Errorf("%s: %w", prefix, err)
	}
	return nil
}

// MistralPolicy constructs the daemon's PDF policy for validation and execution.
func (profile RenditionProfileConfig) MistralPolicy() (mistral.Policy, error) {
	runtime := profile.Runtime
	normalize, err := document.NewNormalizePolicy(25_000_000)
	if err != nil {
		return mistral.Policy{}, err
	}
	policy, err := mistral.NewPolicy(mistral.PolicyConfig{Region: mistral.RegionEU, Model: mistral.DefaultModel,
		Retention: mistral.RetentionStandard, Training: mistral.TrainingDefaultOptOut, MaxDocumentBytes: profile.MaxDocumentBytes,
		MaxResponseBytes: profile.MaxResponseBytes, MaxUnits: profile.MaxUnits,
		ExtractHeader: false, ExtractFooter: false, NormalizePolicy: normalize})
	if err != nil {
		return mistral.Policy{}, err
	}
	if runtime.Endpoint != strings.TrimSuffix(policy.Values().Endpoint, "/v1/ocr") {
		return mistral.Policy{}, errors.New("mistral runtime endpoint differs from policy origin")
	}
	return policy, nil
}

var privateRenditionNetworks = []netip.Prefix{
	netip.MustParsePrefix("127.0.0.0/8"), netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("172.16.0.0/12"), netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("100.64.0.0/10"), netip.MustParsePrefix("::1/128"), netip.MustParsePrefix("fc00::/7"),
}

// Require the entire allowlisted prefix to remain inside one private, shared, or
// loopback network; checking only its first address could authorize a public supernet.
func privateRenditionNetwork(network netip.Prefix) bool {
	network = network.Masked()
	for _, allowed := range privateRenditionNetworks {
		if network.Addr().BitLen() == allowed.Addr().BitLen() && network.Bits() >= allowed.Bits() && allowed.Contains(network.Addr()) {
			return true
		}
	}
	return false
}

func validateProviderEndpoint(endpoint, prefix string) (*url.URL, error) {
	parsed, err := url.Parse(endpoint)
	if err != nil || endpoint != strings.TrimSpace(endpoint) ||
		parsed.Scheme != "http" && parsed.Scheme != "https" || parsed.Hostname() == "" ||
		parsed.User != nil || parsed.Opaque != "" || parsed.ForceQuery || parsed.RawQuery != "" || parsed.Fragment != "" {
		return nil, fmt.Errorf("%s runtime endpoint must be absolute and credential-free", prefix)
	}
	if parsed.Port() != "" || strings.HasSuffix(parsed.Host, ":") {
		port, err := strconv.ParseUint(parsed.Port(), 10, 16)
		if err != nil || port == 0 {
			return nil, fmt.Errorf("%s runtime endpoint port must be between 1 and 65535", prefix)
		}
	}
	return parsed, nil
}

func validateRenditionOrigin(parsed *url.URL, boundary document.RenditionTrustBoundary) error {
	if parsed.Path != "" && parsed.Path != "/" {
		return errors.New("runtime endpoint must be an absolute root origin")
	}
	if parsed.Scheme == "http" && boundary != document.RenditionTrustOperatorNetwork {
		return errors.New("runtime HTTP endpoint requires operator_network")
	}
	return nil
}

func validateProviderEgressConfig(runtime ProviderEgressConfig, prefix string) (*url.URL, error) {
	parsed, err := validateProviderEndpoint(runtime.Endpoint, prefix)
	if err != nil {
		return nil, err
	}
	if len(runtime.SPKISHA256) != 0 && parsed.Scheme != "https" {
		return nil, fmt.Errorf("%s runtime spki_sha256 requires an HTTPS endpoint", prefix)
	}
	if runtime.ProxyMode != "disabled" || len(runtime.AllowedCIDRs) == 0 {
		return nil, fmt.Errorf("%s runtime egress must be proxy-disabled with allowed CIDRs", prefix)
	}
	for _, value := range runtime.AllowedCIDRs {
		if _, err := netip.ParsePrefix(value); err != nil {
			return nil, fmt.Errorf("%s runtime allowed CIDR %q is invalid", prefix, value)
		}
	}
	for _, value := range runtime.SPKISHA256 {
		if !lowercaseSHA256Pattern.MatchString(value) {
			return nil, fmt.Errorf("%s runtime SPKI pin must be lowercase SHA-256", prefix)
		}
	}
	if runtime.ConnectTimeout.Std() <= 0 || runtime.ConnectTimeout.Std() > 5*time.Minute ||
		runtime.KeepAlive.Std() <= 0 || runtime.KeepAlive.Std() > 5*time.Minute ||
		runtime.TLSHandshakeTimeout.Std() <= 0 || runtime.TLSHandshakeTimeout.Std() > 5*time.Minute {
		return nil, fmt.Errorf("%s runtime transport time bounds are invalid", prefix)
	}
	return parsed, nil
}

// AutoDiscoverVideoMaxInputBytes is Voyage's per-video request limit. It is
// below Docbank's 20 MiB MP4 inspection limit, so discovery follows it.
const AutoDiscoverVideoMaxInputBytes = 20_000_000

func validateEmbeddingProfileConfig(profile EmbeddingProfileConfig, prefix string) error {
	for field, value := range map[string]string{
		"compatibility_id": profile.CompatibilityID, "descriptor_id": profile.DescriptorID,
		"document_formatter": profile.DocumentFormatter, "metric": profile.Metric, "model": profile.Model,
		"normalization": profile.Normalization, "query_formatter": profile.QueryFormatter,
		"scalar_encoding": profile.ScalarEncoding, "trust_boundary": profile.TrustBoundary,
	} {
		if value == "" {
			return fmt.Errorf("%s %s is required", prefix, field)
		}
	}
	if !document.IsValidVectorMetric(profile.Metric) {
		return fmt.Errorf("%s metric is invalid", prefix)
	}
	for field, value := range map[string]string{
		"authorization_fingerprint": profile.AuthorizationFingerprint, "descriptor_fingerprint": profile.DescriptorFingerprint,
		"disclosure_fingerprint": profile.DisclosureFingerprint,
	} {
		if !lowercaseSHA256Pattern.MatchString(value) {
			return fmt.Errorf("%s %s must be a lowercase SHA-256 value", prefix, field)
		}
	}
	if !credentialReferencePattern.MatchString(profile.CredentialBinding) {
		return fmt.Errorf("%s credential_binding must use credential:<name>", prefix)
	}
	if profile.Activation != string(document.EmbeddingOptional) && profile.Activation != string(document.EmbeddingRequired) {
		return fmt.Errorf("%s activation must be optional or required", prefix)
	}
	if profile.InputKind != string(document.EmbeddingInputOriginalFile) && profile.InputKind != string(document.EmbeddingInputRenditionChunk) && profile.InputKind != string(document.EmbeddingInputImage) {
		return fmt.Errorf("%s input_kind must be original_file, image, or rendition_chunk", prefix)
	}
	if profile.AutoDiscoverVideo && (profile.InputKind != string(document.EmbeddingInputOriginalFile) ||
		profile.Runtime == nil || profile.Runtime.AdapterContract != "docbank-voyage-embeddings/v1") {
		return fmt.Errorf("%s auto_discover_video requires an original_file Voyage runtime", prefix)
	}
	if profile.Dimensions <= 0 || profile.Dimensions > 1_000_000 {
		return fmt.Errorf("%s dimensions must be between 1 and 1000000", prefix)
	}
	if profile.MaxBatchItems <= 0 || profile.MaxBatchItems > 10_000 {
		return fmt.Errorf("%s max batch items must be between 1 and 10000", prefix)
	}
	if profile.MaxInputBytes <= 0 || profile.MaxInputBytes > 1<<30 {
		return fmt.Errorf("%s max input bytes must be between 1 and %d", prefix, int64(1<<30))
	}
	if profile.AutoDiscoverVideo && profile.MaxInputBytes > AutoDiscoverVideoMaxInputBytes {
		return fmt.Errorf("%s auto_discover_video requires max_input_bytes at or below %d", prefix, int64(AutoDiscoverVideoMaxInputBytes))
	}
	if profile.MaxResponseBytes <= 0 || profile.MaxResponseBytes > 1<<30 {
		return fmt.Errorf("%s max response bytes must be between 1 and %d", prefix, int64(1<<30))
	}
	if profile.InputKind == string(document.EmbeddingInputRenditionChunk) {
		if profile.MaxInputTokens <= 0 || profile.MaxInputTokens > 1_000_000 {
			return fmt.Errorf("%s max input tokens must be between 1 and 1000000", prefix)
		}
		if profile.Chunk.MaxTokens <= 0 || profile.Chunk.MaxTokens > 1_000_000 ||
			profile.Chunk.OverlapTokens < 0 || profile.Chunk.OverlapTokens >= profile.Chunk.MaxTokens ||
			profile.Chunk.Tokenizer == "" || profile.Chunk.TokenizerRevision == "" || profile.Chunk.Formatter == "" ||
			!lowercaseSHA256Pattern.MatchString(profile.Chunk.ContextFingerprint) {
			return fmt.Errorf("%s chunk policy is invalid", prefix)
		}
		if !document.IsValidTruncationPolicy(document.TruncationPolicy(profile.Chunk.TruncationPolicy)) {
			return fmt.Errorf("%s chunk truncation_policy must be %s or %s", prefix, document.TruncationPolicyReject, document.TruncationPolicyTruncateIndivisible)
		}
	} else if profile.Chunk != (EmbeddingChunkConfig{}) || profile.MaxInputTokens != 0 {
		return fmt.Errorf("%s %s input must not define chunk policy or max input tokens", prefix, profile.InputKind)
	}
	if profile.Runtime != nil {
		runtime := profile.Runtime
		if floor := runtime.MinQuerySimilarity; floor != nil {
			if profile.InputKind != string(document.EmbeddingInputImage) || profile.Metric == document.VectorMetricL2 {
				return fmt.Errorf("%s runtime min_query_similarity requires image input with cosine or dot_product metric", prefix)
			}
			if math.IsNaN(*floor) || math.IsInf(*floor, 0) || profile.Metric == document.VectorMetricCosine && (*floor < -1 || *floor > 1) {
				return fmt.Errorf("%s runtime min_query_similarity must be finite and within [-1, 1] for cosine", prefix)
			}
		}
		if profile.InputKind == string(document.EmbeddingInputImage) && runtime.AdapterContract != "docbank-standard-embedding-bridge/v2" {
			return fmt.Errorf("%s image input requires the v2 standard embedding bridge", prefix)
		}
		if profile.InputKind != string(document.EmbeddingInputImage) && runtime.AdapterContract == "docbank-standard-embedding-bridge/v2" {
			return fmt.Errorf("%s v2 standard embedding bridge requires image input", prefix)
		}
		if runtime.AdapterContract != "docbank-openai-compatible-embeddings/v1" &&
			runtime.AdapterContract != "docbank-voyage-embeddings/v1" &&
			runtime.AdapterContract != "docbank-standard-embedding-bridge/v2" {
			return fmt.Errorf("%s runtime adapter_contract is unsupported", prefix)
		}
		parsed := new(url.URL)
		if ManagedEmbedding(profile) {
			if _, err := ManagedEmbeddingProfile(profile, nil); err != nil {
				return fmt.Errorf("%s: %w", prefix, err)
			}
		} else {
			var err error
			parsed, err = validateProviderEgressConfig(runtime.ProviderEgressConfig, prefix)
			if err != nil {
				return err
			}
		}
		if runtime.ModelRevision == "" || runtime.ModelRevision != strings.TrimSpace(runtime.ModelRevision) {
			return fmt.Errorf("%s runtime model_revision is required", prefix)
		}
		if runtime.MaxRequestBytes < 1 || runtime.MaxRequestBytes > 1<<30 || runtime.RequestTimeout.Std() <= 0 ||
			runtime.RequestTimeout.Std() > 5*time.Minute {
			return fmt.Errorf("%s runtime request bounds are invalid", prefix)
		}
		contract, err := embeddingModelInputContract(profile.ModelInput)
		if err != nil || contract.CompatibilityID != profile.CompatibilityID {
			return fmt.Errorf("%s model_input is invalid or incompatible", prefix)
		}
		switch runtime.AdapterContract {
		case "docbank-standard-embedding-bridge/v2":
			if runtime.CapabilityManifest != "" || runtime.ProviderRevisionHeader != "" || (parsed.Path != "" && parsed.Path != "/") {
				return fmt.Errorf("%s bridge runtime authority is invalid", prefix)
			}
		case "docbank-openai-compatible-embeddings/v1":
			if profile.InputKind == string(document.EmbeddingInputOriginalFile) && profile.Embedder != nil && profile.Embedder.API == embedconfig.APIKit {
				inputLimit := min(profile.MaxInputBytes, media.MaxBytes)
				minimumRequest := 4*((inputLimit+2)/3) + 4096
				if runtime.MaxRequestBytes < minimumRequest {
					return fmt.Errorf("%s runtime max_request_bytes must accommodate base64 max_input_bytes (at least %d bytes)", prefix, minimumRequest)
				}
			}
			if (profile.InputKind != string(document.EmbeddingInputRenditionChunk) && (profile.InputKind != string(document.EmbeddingInputOriginalFile) || profile.Embedder == nil || profile.Embedder.API != embedconfig.APIKit)) || runtime.CapabilityManifest != "" ||
				((parsed.Path != "" && parsed.Path != "/") && (profile.Embedder == nil || profile.Embedder.API != embedconfig.APIKit)) || (runtime.DeploymentEpoch == "") == (runtime.ProviderRevisionHeader == "") {
				return fmt.Errorf("%s OpenAI-compatible runtime authority is invalid", prefix)
			}
			if runtime.DeploymentEpoch != "" && runtime.DeploymentEpoch != runtime.ModelRevision {
				return fmt.Errorf("%s OpenAI-compatible deployment epoch differs from model revision", prefix)
			}
		case "docbank-voyage-embeddings/v1":
			if runtime.Endpoint != "https://api.voyageai.com/v1" || runtime.ProviderRevisionHeader != "" {
				return fmt.Errorf("%s Voyage runtime authority is invalid", prefix)
			}
			if profile.InputKind == string(document.EmbeddingInputRenditionChunk) {
				if runtime.CapabilityManifest != "" || runtime.DeploymentEpoch == "" || runtime.DeploymentEpoch != runtime.ModelRevision {
					return fmt.Errorf("%s Voyage text runtime requires a matching deployment epoch and no capability manifest", prefix)
				}
			} else if runtime.CapabilityManifest == "" || !filepath.IsAbs(runtime.CapabilityManifest) || runtime.DeploymentEpoch != "" {
				return fmt.Errorf("%s Voyage runtime authority is invalid", prefix)
			}
		}
	}
	return nil
}

func embeddingModelInputContract(config EmbeddingModelInputConfig) (document.ModelInputContract, error) {
	return document.NewModelInputContract(document.ModelInputContractConfig{
		Profile: document.ModelInputProfile(config.Profile), CompatibilityID: config.CompatibilityID,
		Document:         document.ModelInputEncoder{Mode: document.ModelInputMode(config.Document.Mode), Template: config.Document.Template},
		Query:            document.ModelInputEncoder{Mode: document.ModelInputMode(config.Query.Mode), Template: config.Query.Template},
		QueryInstruction: config.QueryInstruction,
	})
}

func (c Config) EmbeddingModelInput(name string) (document.ModelInputContract, error) {
	profile, ok := c.EmbeddingProfiles[name]
	if !ok {
		return document.ModelInputContract{}, fmt.Errorf("embedding profile %q is not defined", name)
	}
	return embeddingModelInputContract(profile.ModelInput)
}

// ProcessingProfile assembles one named portable profile and its deployment
// retrieval policy without resolving credential references or contacting providers.
func (c Config) ProcessingProfile(name string) (ResolvedProcessingProfile, error) {
	if profile, ok := c.EffectiveProfiles[name]; ok {
		return profile, nil
	}
	profile, err := c.assembleProcessingProfile(name)
	if err != nil {
		return ResolvedProcessingProfile{}, err
	}
	canonical, err := document.CanonicalizeProfile(profile.Document)
	if err != nil {
		return ResolvedProcessingProfile{}, fmt.Errorf("processing profile %q is invalid: %w", name, err)
	}
	profile.Document = canonical
	return profile, nil
}

func (c Config) assembleProcessingProfile(name string) (ResolvedProcessingProfile, error) {
	configured, exists := c.ProcessingProfiles[name]
	if !exists {
		return ResolvedProcessingProfile{}, fmt.Errorf("processing profile %q is not defined", name)
	}
	if configured.Retrieval == "" {
		return ResolvedProcessingProfile{}, fmt.Errorf("[processing_profiles.%s] retrieval is required", name)
	}
	retrievalConfig, exists := c.RetrievalProfiles[configured.Retrieval]
	if !exists {
		return ResolvedProcessingProfile{}, fmt.Errorf("[processing_profiles.%s] retrieval %q is not defined", name, configured.Retrieval)
	}
	if err := validateRetrievalProfileConfig(
		retrievalConfig, fmt.Sprintf("[retrieval_profiles.%s]", configured.Retrieval),
	); err != nil {
		return ResolvedProcessingProfile{}, err
	}
	retrieval, err := embedding.NewRetrievalPolicy(retrievalConfig.LexicalLimit, retrievalConfig.VectorLimit)
	if err != nil {
		return ResolvedProcessingProfile{}, fmt.Errorf("[processing_profiles.%s] retrieval %q: %w", name, configured.Retrieval, err)
	}
	profile := document.ProcessingProfileV1{
		ContractVersion: document.ProcessingProfileContractV1,
		EvidenceLexical: document.EvidenceLexicalPolicyV1{
			CompletenessFingerprint:     configured.CompletenessFingerprint,
			LexicalSegmenterFingerprint: configured.LexicalSegmenterFingerprint,
			MaxDocumentChars:            configured.MaxDocumentChars,
			MaxSegmentRunes:             configured.MaxSegmentRunes, MaxUnitRunes: configured.MaxUnitRunes,
			NormalizedEvidenceContract: valueOr(configured.NormalizedEvidenceContract, document.NormalizedEvidenceContractV1),
			NormalizerFingerprint:      configured.NormalizerFingerprint,
			RenditionContract:          valueOr(configured.RenditionContract, document.RenditionContractV1),
			SanitizerFingerprint:       configured.SanitizerFingerprint,
			SourceEvidenceContract:     valueOr(configured.SourceEvidenceContract, document.SourceEvidenceContractV1),
		},
		RetentionDisclosure: document.RetentionDisclosurePolicyV1{
			AttachmentPolicyFingerprint: configured.AttachmentPolicyFingerprint,
			ConsentFingerprint:          configured.ConsentFingerprint, RetainProviderMarkdown: configured.RetainProviderMarkdown,
			RetainSanitizedMarkdown: configured.RetainSanitizedMarkdown, RetainTypedArtifacts: configured.RetainTypedArtifacts,
			TrustBoundary: configured.TrustBoundary,
		},
		Retrieval: document.RetrievalPolicyV1{
			LexicalLimit: retrievalConfig.LexicalLimit, VectorLimit: retrievalConfig.VectorLimit,
		},
	}
	if configured.Rendition != "" {
		rendition, exists := c.RenditionProfiles[configured.Rendition]
		if !exists {
			return ResolvedProcessingProfile{}, fmt.Errorf("[processing_profiles.%s] rendition %q is not defined", name, configured.Rendition)
		}
		profile.Rendition = renditionDocumentBinding(configured.Rendition, rendition)
	}
	seen := make(map[string]struct{}, len(configured.Embeddings))
	for _, bindingName := range configured.Embeddings {
		if _, exists := seen[bindingName]; exists {
			return ResolvedProcessingProfile{}, fmt.Errorf("[processing_profiles.%s] embedding %q is duplicated", name, bindingName)
		}
		seen[bindingName] = struct{}{}
		binding, err := c.EmbeddingProfile(bindingName)
		if err != nil {
			return ResolvedProcessingProfile{}, err
		}
		if err := validateEmbeddingProfileConfig(binding, fmt.Sprintf("[embedding_profiles.%s]", bindingName)); err != nil {
			return ResolvedProcessingProfile{}, err
		}
		if binding.InputKind == string(document.EmbeddingInputRenditionChunk) && profile.Rendition == nil {
			return ResolvedProcessingProfile{}, fmt.Errorf("[processing_profiles.%s] rendition_chunk embedding %q requires rendition", name, bindingName)
		}
		profile.Embeddings = append(profile.Embeddings, embeddingDocumentBinding(bindingName, binding))
	}
	if profile.Rendition == nil && (configured.RetainSanitizedMarkdown || configured.RetainProviderMarkdown) {
		return ResolvedProcessingProfile{}, fmt.Errorf("[processing_profiles.%s] retained Markdown requires rendition", name)
	}
	return ResolvedProcessingProfile{
		Document: profile, RetrievalName: configured.Retrieval, Retrieval: retrieval,
		Reranking: configured.Reranking,
	}, nil
}

func renditionDocumentBinding(name string, profile RenditionProfileConfig) *document.RenditionBindingV1 {
	roles := make([]document.EvidenceArtifactRole, len(profile.RequestedArtifacts))
	for index, role := range profile.RequestedArtifacts {
		roles[index] = document.EvidenceArtifactRole(role)
	}
	return &document.RenditionBindingV1{
		AdapterContract: profile.AdapterContract, AuthorizationFingerprint: profile.AuthorizationFingerprint,
		CredentialBinding: profile.CredentialBinding, DeploymentFingerprint: profile.DeploymentFingerprint,
		Descriptor:       document.ProviderDescriptorV1{ID: profile.DescriptorID, Fingerprint: profile.DescriptorFingerprint},
		DiscloseFilename: profile.DiscloseFilename, DisclosureFingerprint: profile.DisclosureFingerprint,
		MaxDocumentBytes: profile.MaxDocumentBytes, MaxResponseBytes: profile.MaxResponseBytes, MaxUnits: profile.MaxUnits,
		Name: name, RequestedArtifacts: roles, TrustBoundary: profile.TrustBoundary,
		UploadOptionsFingerprint: profile.UploadOptionsFingerprint,
	}
}

func embeddingDocumentBinding(name string, profile EmbeddingProfileConfig) document.EmbeddingBindingV1 {
	var modelInput document.ModelInputContract
	if profile.ModelInput != (EmbeddingModelInputConfig{}) {
		modelInput, _ = embeddingModelInputContract(profile.ModelInput)
	}
	result := document.EmbeddingBindingV1{
		Activation: document.EmbeddingActivation(profile.Activation), AuthorizationFingerprint: profile.AuthorizationFingerprint,
		CompatibilityID: profile.CompatibilityID, CredentialBinding: profile.CredentialBinding,
		Descriptor: document.ProviderDescriptorV1{ID: profile.DescriptorID, Fingerprint: profile.DescriptorFingerprint},
		Dimensions: profile.Dimensions, DisclosureFingerprint: profile.DisclosureFingerprint,
		DocumentFormatter: profile.DocumentFormatter, InputKind: document.EmbeddingInputKind(profile.InputKind),
		MaxBatchItems: profile.MaxBatchItems, MaxInputBytes: profile.MaxInputBytes, MaxInputTokens: profile.MaxInputTokens,
		MaxResponseBytes: profile.MaxResponseBytes,
		Metric:           profile.Metric, Model: profile.Model, Name: name, Normalization: profile.Normalization,
		QueryFormatter: profile.QueryFormatter, ScalarEncoding: profile.ScalarEncoding, TrustBoundary: profile.TrustBoundary,
		ModelInput: modelInput,
	}
	if profile.Runtime != nil {
		result.MediaFallbackBinding = profile.Runtime.MediaFallbackBinding
	}
	if profile.InputKind == string(document.EmbeddingInputRenditionChunk) {
		result.Chunk = &document.EmbeddingChunkPolicyV1{
			ContextFingerprint: profile.Chunk.ContextFingerprint, Formatter: profile.Chunk.Formatter,
			MaxTokens: profile.Chunk.MaxTokens, OverlapTokens: profile.Chunk.OverlapTokens,
			Tokenizer: profile.Chunk.Tokenizer, TokenizerRevision: profile.Chunk.TokenizerRevision,
			TruncationPolicy: document.TruncationPolicy(profile.Chunk.TruncationPolicy),
		}
	}
	return result
}

func valueOr(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}

func validateProfileName(name, prefix string) error {
	if !storeBindingNamePattern.MatchString(name) {
		return fmt.Errorf("%s name must start with a lowercase letter and contain only lowercase letters, digits, _ or -", prefix)
	}
	return nil
}

func validateStoreBindings(bindings map[string]StoreBindingConfig) error {
	for name, binding := range bindings {
		prefix := fmt.Sprintf("[store_bindings.%s]", name)
		if !storeBindingNamePattern.MatchString(name) {
			return fmt.Errorf("%s name must start with a lowercase letter and contain only lowercase letters, digits, _ or -", prefix)
		}
		if binding.Priority < 0 || binding.Priority > 1_000_000 {
			return fmt.Errorf("%s priority must be between 0 and 1000000", prefix)
		}
		switch binding.Kind {
		case "filesystem":
			if binding.Path == "" {
				return fmt.Errorf("%s path is required", prefix)
			}
			if !filepath.IsAbs(binding.Path) {
				return fmt.Errorf("%s path %q must be absolute", prefix, binding.Path)
			}
			if binding.Endpoint != "" || binding.Region != "" || binding.Bucket != "" ||
				binding.Prefix != "" || binding.CredentialProfile != "" ||
				binding.ForcePathStyle {
				return fmt.Errorf("%s filesystem binding does not accept S3 fields", prefix)
			}
		case "s3":
			if binding.Path != "" {
				return fmt.Errorf("%s S3 binding does not accept path", prefix)
			}
			if binding.Bucket == "" {
				return fmt.Errorf("%s bucket is required", prefix)
			}
			if binding.CredentialProfile == "" {
				return fmt.Errorf("%s credential_profile is required", prefix)
			}
			if binding.Endpoint != "" {
				endpoint, err := url.ParseRequestURI(binding.Endpoint)
				if err != nil || endpoint.Scheme == "" || endpoint.Host == "" {
					return fmt.Errorf("%s endpoint %q must be an absolute URL", prefix, binding.Endpoint)
				}
				if !strings.EqualFold(endpoint.Scheme, "https") {
					return fmt.Errorf("%s endpoint %q must use HTTPS", prefix, binding.Endpoint)
				}
			}
			if _, err := CanonicalS3(S3Binding{
				Endpoint: binding.Endpoint,
				Region:   binding.Region,
				Bucket:   binding.Bucket,
				Prefix:   binding.Prefix,
			}); err != nil {
				return fmt.Errorf("%s namespace is invalid: %w", prefix, err)
			}
		default:
			return fmt.Errorf("%s kind %q must be filesystem or s3", prefix, binding.Kind)
		}
	}
	return nil
}

// Watch and API client names follow the same rules as store.ValidatePushName.
func validatePortableName(section, name string) error {
	if name == "" || len(name) > 64 {
		return fmt.Errorf("%s name must contain 1-64 characters", section)
	}
	for _, char := range name {
		if (char >= 'a' && char <= 'z') || (char >= '0' && char <= '9') ||
			strings.ContainsRune("-_.", char) {
			continue
		}
		return fmt.Errorf("%s name %q contains unsupported characters", section, name)
	}
	return nil
}

func validateWatch(watch WatchConfig) error {
	if err := validatePortableName("[[watch]]", watch.Name); err != nil {
		return err
	}
	if watch.Source == "" {
		return fmt.Errorf("[[watch]] %q source is required", watch.Name)
	}
	if !filepath.IsAbs(watch.Source) {
		return fmt.Errorf("[[watch]] %q source %q is not absolute", watch.Name, watch.Source)
	}
	if !strings.HasPrefix(watch.Destination, "/") {
		return fmt.Errorf("[[watch]] %q destination %q must be an absolute virtual path",
			watch.Name, watch.Destination)
	}
	if watch.SettleTime.Std() <= 0 {
		return fmt.Errorf("[[watch]] %q settle_time must be positive", watch.Name)
	}
	if watch.MinimumAge.Std() < 0 {
		return fmt.Errorf("[[watch]] %q minimum_age must not be negative", watch.Name)
	}
	if watch.ScanInterval.Std() <= 0 {
		return fmt.Errorf("[[watch]] %q scan_interval must be positive", watch.Name)
	}
	return nil
}

func isLoopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// ValidateSchedule checks the interval and whether an enabled schedule can run.
func (c BackupConfig) ValidateSchedule() error {
	if c.Interval.Std() < 0 || c.KeepLast < 0 {
		return errors.New("[backup] interval and keep_last must not be negative")
	}
	if c.Interval.Std() > 0 && c.Interval.Std() < time.Minute {
		return errors.New("[backup] interval must be at least one minute when enabled")
	}
	if c.Interval.Std() > 0 && (c.Repo == "" || c.KeepLast < 1) {
		return errors.New("[backup] repo and positive keep_last are required when interval is enabled")
	}
	return nil
}

func (c Config) validateSuppliedMediaEmbeddingProfile() error {
	name := c.SuppliedMediaEmbeddingProfile
	if name == "" {
		return nil
	}
	if strings.TrimSpace(name) != name || strings.TrimSpace(name) == "" {
		return fmt.Errorf("supplied_media_embedding_profile %q must not have surrounding whitespace", name)
	}
	switch name {
	case "supplied-transcript", "supplied-captions", "pdf-text", LocalFacesProfile:
		return fmt.Errorf("supplied_media_embedding_profile %q cannot reference a built-in profile", name)
	case LocalTextProfile:
		if _, ok := c.ProcessingProfiles[LocalTextProfile]; !ok {
			return nil
		}
	}
	profile, err := c.ProcessingProfile(name)
	if err != nil {
		return fmt.Errorf("supplied_media_embedding_profile: %w", err)
	}
	if len(profile.Document.Embeddings) == 0 {
		return fmt.Errorf("supplied_media_embedding_profile %q has no embedding bindings", name)
	}
	for _, binding := range profile.Document.Embeddings {
		if binding.InputKind != document.EmbeddingInputRenditionChunk {
			return fmt.Errorf("supplied_media_embedding_profile %q requires rendition_chunk bindings", name)
		}
	}
	return nil
}

func (c Config) validateWatchProfile(watch, name string) error {
	profile, err := c.ProcessingProfile(name)
	if err != nil {
		return fmt.Errorf("watch %q profile: %w", watch, err)
	}
	if profile.Document.Rendition == nil || profile.Document.Rendition.AdapterContract == document.VisionAdapterContract {
		return fmt.Errorf("watch %q profile %q requires an original-document rendition", watch, name)
	}
	return nil
}
