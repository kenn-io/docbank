package config

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/docling"
	"go.kenn.io/docbank/document/vision"
)

func TestBackupScheduleConfig(t *testing.T) {
	for _, tc := range []struct {
		name, body, problem string
		interval            time.Duration
		keepLast            int
	}{
		{"disabled", "", "", 0, 0},
		{"disabled with retention", "repo = 'snapshots'\ninterval = '0'\nkeep_last = 14", "", 0, 14},
		{"enabled", "repo = 'snapshots'\ninterval = '24h'\nkeep_last = 14", "", 24 * time.Hour, 14},
		{"minimum interval", "repo = 'snapshots'\ninterval = '1m'\nkeep_last = 1", "", time.Minute, 1},
		{"short interval", "repo = 'snapshots'\ninterval = '59s'\nkeep_last = 1", "at least one minute", 0, 0},
		{"missing repo", "interval = '24h'\nkeep_last = 14", "repo and positive keep_last", 0, 0},
		{"missing count", "repo = 'snapshots'\ninterval = '24h'", "positive keep_last", 0, 0},
		{"negative count", "keep_last = -1", "must not be negative", 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := privateTestConfigDir(t)
			require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), []byte("[backup]\n"+tc.body), 0o600))
			cfg, err := Load(dir)
			if err == nil {
				err = cfg.Validate()
			}
			if tc.problem != "" {
				require.ErrorContains(t, err, tc.problem)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.interval, cfg.Backup.Interval.Std())
			require.Equal(t, tc.keepLast, cfg.Backup.KeepLast)
		})
	}
}

func TestNamedAPIKeys(t *testing.T) {
	clearServerEnvironment(t)
	root := privateSecretDir(t)
	t.Setenv("DOCBANK_TEST_NOTES", "synthetic-notes-key")
	writePrivateSecret(t, filepath.Join(root, "scanner.key"), "synthetic-scanner-key\r\n")
	longName := strings.Repeat("a", 64)
	const notes = "[[server.clients]]\nname='notes-job_1.0'\napi_key_env='DOCBANK_TEST_NOTES'\n"
	scanner := "[[server.clients]]\nname='" + longName + "'\napi_key_file='scanner.key'\n"
	path := filepath.Join(root, "config.toml")
	require.NoError(t, os.WriteFile(path, []byte(notes+scanner), 0o600))
	cfg, err := Load(root)
	require.NoError(t, err)
	require.NoError(t, cfg.Validate())
	unavailable, err := cfg.ResolveClientKeys(root)
	require.NoError(t, err)
	assert.Empty(t, unavailable)
	assert.Empty(t, cfg.Server.APIKey)
	assert.Equal(t, "notes-job_1.0", cfg.Server.ClientName("synthetic-notes-key"))
	assert.Equal(t, longName, cfg.Server.ClientName("synthetic-scanner-key"))
	assert.Empty(t, cfg.Server.ClientName("synthetic-wrong-key"))
	assert.NotContains(t, fmt.Sprint(cfg.Server.Clients), "synthetic-")

	cfg.Server.BindAddr = "0.0.0.0"
	require.ErrorContains(t, cfg.Validate(), "requires an explicit api_key")
	t.Setenv("DOCBANK_API_KEY", "synthetic-notes-key")
	cfg, err = Load(root)
	require.NoError(t, err)
	_, err = cfg.ResolveClientKeys(root)
	require.ErrorContains(t, err, "must differ")
}

func TestNamedAPIKeysRejectInvalidConfig(t *testing.T) {
	clearServerEnvironment(t)
	t.Setenv("DOCBANK_TEST_A", "synthetic-key")
	t.Setenv("DOCBANK_TEST_B", "synthetic-other")
	t.Setenv("DOCBANK_TEST_EMPTY", "")
	t.Setenv("DOCBANK_TEST_SPACE", "synthetic key")
	t.Setenv("DOCBANK_TEST_LONG", strings.Repeat("x", maxSecretBytes+1))
	const first = "[[server.clients]]\nname='notes'\napi_key_env='DOCBANK_TEST_A'\n"
	const second = "[[server.clients]]\nname='scanner'\n"
	for _, tc := range []struct{ name, body, problem string }{
		{"no name", "[[server.clients]]\napi_key_env='DOCBANK_TEST_A'", "1-64"},
		{"long name", strings.Replace(first, "notes", strings.Repeat("a", 65), 1), "1-64"},
		{"bad name", strings.Replace(first, "notes", "Notes/job", 1), "unsupported characters"},
		{"duplicate name", first + strings.Replace(first, "TEST_A", "TEST_B", 1), "duplicate name"},
		{"duplicate key", first + second + "api_key_file='private.key'", "must differ"},
		{"master key", "[server]\napi_key='synthetic-key'\n" + first, "must differ"},
		{"no source", second, "exactly one"},
		{"both sources", first + "api_key_file='private.key'", "exactly one"},
		{"inline key", second + "api_key='synthetic-key'", "unknown key"},
		{"empty key", second + "api_key_env='DOCBANK_TEST_EMPTY'", "1-4096"},
		{"whitespace", second + "api_key_env='DOCBANK_TEST_SPACE'", "1-4096"},
		{"oversize", second + "api_key_env='DOCBANK_TEST_LONG'", "1-4096"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := privateSecretDir(t)
			writePrivateSecret(t, filepath.Join(root, "private.key"), "synthetic-key")
			require.NoError(t, os.WriteFile(filepath.Join(root, "config.toml"), []byte(tc.body), 0o600))
			cfg, err := Load(root)
			if err == nil {
				err = cfg.Validate()
			}
			if err == nil {
				_, err = cfg.ResolveClientKeys(root)
			}
			require.ErrorContains(t, err, tc.problem)
			assert.NotContains(t, err.Error(), "synthetic")
			assert.NotContains(t, err.Error(), "private.missing")
		})
	}
}

func TestLoadParsesFile(t *testing.T) {
	dir := privateTestConfigDir(t)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), []byte(
		"[server]\nbind_addr = \"127.0.0.1\"\napi_port = 8080\napi_key = \"k\"\n"+
			"idle_timeout = \"0\"\n[web]\nenabled = false\n[backup]\nrepo = \"snapshots\"\nzstd_level = 9\n"+
			"[storage]\npack_interval = \"1h\"\npack_max_bytes = 1048576\n"), 0o600))
	c, err := Load(dir)
	require.NoError(t, err)
	assert.Equal(t, 8080, c.Server.APIPort)
	assert.Equal(t, "k", c.Server.APIKey)
	assert.Equal(t, time.Duration(0), c.Server.IdleTimeout.Std())
	assert.False(t, c.Web.Enabled)
	assert.Equal(t, filepath.Join(dir, "snapshots"), c.Backup.Repo)
	assert.Equal(t, 9, c.Backup.ZstdLevel)
	assert.Equal(t, time.Hour, c.Storage.PackInterval.Std())
	assert.Equal(t, int64(1<<20), c.Storage.PackMaxBytes)
}

func TestLoadExpandsBackupRepoHome(t *testing.T) {
	dir := privateTestConfigDir(t)
	home, err := os.UserHomeDir()
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"),
		[]byte("[backup]\nrepo = \"~/backups\"\n"), 0o600))
	c, err := Load(dir)
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(home, "backups"), c.Backup.Repo)
}

func TestLoadRejectsUnknownKeys(t *testing.T) {
	dir := privateTestConfigDir(t)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"),
		[]byte("[server]\nbindaddr = \"x\"\n"), 0o600))
	_, err := Load(dir)
	require.ErrorContains(t, err, "bindaddr")
}

func TestLoadPartialFileKeepsDefaults(t *testing.T) {
	dir := privateTestConfigDir(t)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"),
		[]byte("[server]\napi_port = 8080\n"), 0o600))
	c, err := Load(dir)
	require.NoError(t, err)
	assert.Equal(t, 8080, c.Server.APIPort)
	assert.Equal(t, "127.0.0.1", c.Server.BindAddr)
	assert.Equal(t, 30*time.Minute, c.Server.IdleTimeout.Std())
	assert.True(t, c.Web.Enabled)
}

func TestLoadMCPHTTPCredentialBindingWithoutResolvingSecret(t *testing.T) {
	dir := privateTestConfigDir(t)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), []byte(`
[mcp.http]
credential_binding = "credential:mcp-http"

[credential_bindings.mcp-http]
environment_variable = "DOCBANK_MCP_HTTP_TOKEN"
`), 0o600))

	cfg, err := Load(dir)
	require.NoError(t, err)
	require.NoError(t, cfg.Validate())
	assert.Equal(t, "credential:mcp-http", cfg.MCP.HTTP.CredentialBinding)
	assert.Equal(t, "DOCBANK_MCP_HTTP_TOKEN",
		cfg.CredentialBindings["mcp-http"].EnvironmentVariable)
}

func TestLoadMCPHTTPPublicOrigin(t *testing.T) {
	dir := privateTestConfigDir(t)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), []byte("[web]\nenabled=false\n[mcp.http]\npublic_origin='https://archive.example'\n"), 0o600))
	cfg, err := Load(dir)
	require.NoError(t, err)
	require.NoError(t, cfg.Validate())
	require.Equal(t, "https://archive.example", cfg.MCP.HTTP.PublicOrigin)
	cfg.MCP.HTTP.PublicOrigin = "https://archive.example/path"
	require.ErrorContains(t, cfg.Validate(), "public_origin")
}

func TestValidateMCPHTTPCredentialBindingIsNamedAndDefined(t *testing.T) {
	tests := []struct {
		name    string
		binding string
		define  bool
		want    string
	}{
		{name: "disabled"},
		{name: "defined", binding: "credential:mcp-http", define: true},
		{name: "raw secret", binding: "synthetic-secret", want: "credential:<name>"},
		{name: "undefined", binding: "credential:mcp-http", want: "is not defined"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cfg := Default()
			cfg.MCP.HTTP.CredentialBinding = test.binding
			if test.define {
				cfg.CredentialBindings["mcp-http"] = CredentialBindingConfig{
					EnvironmentVariable: "DOCBANK_MCP_HTTP_TOKEN",
				}
			}
			err := cfg.Validate()
			if test.want == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, test.want)
			}
		})
	}
}

func TestProcessingProfilesLoadNamedBindingsWithoutResolvingSecrets(t *testing.T) {
	dir := privateTestConfigDir(t)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), []byte(`
[rendition_profiles.primary]
adapter_contract = "mistral-ocr-adapter/v1"
authorization_fingerprint = "2222222222222222222222222222222222222222222222222222222222222222"
descriptor_id = "mistral-ocr-v1"
descriptor_fingerprint = "1111111111111111111111111111111111111111111111111111111111111111"
credential_binding = "credential:ocr-primary"
deployment_fingerprint = "3333333333333333333333333333333333333333333333333333333333333333"
disclose_filename = true
disclosure_fingerprint = "4444444444444444444444444444444444444444444444444444444444444444"
max_document_bytes = 10485760
max_response_bytes = 4194304
max_units = 256
requested_artifacts = ["provider_markdown", "structured_evidence"]
trust_boundary = "processor-primary"
upload_options_fingerprint = "5555555555555555555555555555555555555555555555555555555555555555"

[embedding_profiles.semantic]
activation = "required"
authorization_fingerprint = "6666666666666666666666666666666666666666666666666666666666666666"
compatibility_id = "voyage-3-large/1024"
descriptor_id = "voyage-text-v1"
descriptor_fingerprint = "7777777777777777777777777777777777777777777777777777777777777777"
credential_binding = "credential:embedding-primary"
dimensions = 1024
disclosure_fingerprint = "8888888888888888888888888888888888888888888888888888888888888888"
document_formatter = "document/v1"
model = "voyage-3-large"
input_kind = "rendition_chunk"
max_batch_items = 32
max_input_bytes = 1048576
max_input_tokens = 8192
max_response_bytes = 1048576
metric = "cosine"
normalization = "unit_length"
query_formatter = "query/v1"
scalar_encoding = "float32"
trust_boundary = "processor-primary"

[embedding_profiles.semantic.chunk]
context_fingerprint = "9999999999999999999999999999999999999999999999999999999999999999"
formatter = "rendition-chunk/v1"
max_tokens = 800
overlap_tokens = 80
tokenizer = "voyage-3"
tokenizer_revision = "2024.1"
truncation_policy = "reject_indivisible"

[retrieval_profiles.hybrid]
lexical_limit = 40
vector_limit = 60

[processing_profiles.archive]
rendition = "primary"
embeddings = ["semantic"]
retrieval = "hybrid"
attachment_policy_fingerprint = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
completeness_fingerprint = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
consent_fingerprint = "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
lexical_segmenter_fingerprint = "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"
max_document_chars = 100000
max_segment_runes = 2000
max_unit_runes = 100000
normalizer_fingerprint = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
sanitizer_fingerprint = "ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff"
retain_sanitized_markdown = true
retain_typed_artifacts = true
trust_boundary = "vault-primary"
`), 0o600))

	cfg, err := Load(dir)
	require.NoError(t, err)
	require.NoError(t, cfg.Validate())
	assert.Equal(t, "credential:ocr-primary", cfg.RenditionProfiles["primary"].CredentialBinding)
	assert.Equal(t, "credential:embedding-primary", cfg.EmbeddingProfiles["semantic"].CredentialBinding)
	assert.Equal(t, []string{"semantic"}, cfg.ProcessingProfiles["archive"].Embeddings)
	assert.Equal(t, 40, cfg.RetrievalProfiles["hybrid"].LexicalLimit)

	resolved, err := cfg.ProcessingProfile("archive")
	require.NoError(t, err)
	assert.Equal(t, "hybrid", resolved.RetrievalName)
	assert.Equal(t, 40, resolved.Retrieval.LexicalLimit())
	assert.Equal(t, 60, resolved.Retrieval.VectorLimit())
	assert.Equal(t, document.RetrievalPolicyV1{LexicalLimit: 40, VectorLimit: 60}, resolved.Document.Retrieval)
	_, _, err = document.CanonicalProfile(resolved.Document)
	require.NoError(t, err)
}

func TestProcessingProfileReturnsCanonicalPolicy(t *testing.T) {
	cfg := validProcessingConfig()
	embedding := cfg.EmbeddingProfiles["semantic"]
	embedding.Model = "model-Cafe\u0301\r\nrevision"
	cfg.EmbeddingProfiles["semantic"] = embedding

	profile, err := cfg.ProcessingProfile("archive")
	require.NoError(t, err)
	assert.Equal(t, "model-Café\nrevision", profile.Document.Embeddings[0].Model)
}

func TestProcessingProfileRejectsUnsupportedRetrievalLimit(t *testing.T) {
	cfg := validProcessingConfig()
	retrieval := cfg.RetrievalProfiles["hybrid"]
	retrieval.LexicalLimit = 1_001
	cfg.RetrievalProfiles["hybrid"] = retrieval

	_, err := cfg.ProcessingProfile("archive")
	require.ErrorContains(t, err, "lexical_limit")
}

func TestProcessingProfileRejectsOriginalFileChunkPolicy(t *testing.T) {
	cfg := validProcessingConfig()
	embedding := cfg.EmbeddingProfiles["semantic"]
	embedding.InputKind = string(document.EmbeddingInputOriginalFile)
	cfg.EmbeddingProfiles["semantic"] = embedding

	_, err := cfg.ProcessingProfile("archive")
	require.ErrorContains(t, err, "original_file")
}

func TestAutomaticVideoDiscoveryPreservesProfileIdentity(t *testing.T) {
	cfg := validProcessingConfig()
	binding := cfg.EmbeddingProfiles["semantic"]
	binding.InputKind, binding.Chunk, binding.MaxInputTokens = string(document.EmbeddingInputOriginalFile), EmbeddingChunkConfig{}, 0
	cfg.EmbeddingProfiles["semantic"] = binding
	resolved, err := cfg.ProcessingProfile("archive")
	require.NoError(t, err)
	manualJSON, manual, err := document.CanonicalProfile(resolved.Document)
	require.NoError(t, err)
	manualBinding := resolved.Document.Embeddings[0]

	binding.AutoDiscoverVideo = true
	resolved.Document.Embeddings[0] = embeddingDocumentBinding(manualBinding.Name, binding)
	automaticJSON, automatic, err := document.CanonicalProfile(resolved.Document)
	require.NoError(t, err)
	require.JSONEq(t, string(manualJSON), string(automaticJSON))
	require.Equal(t, manual, automatic)

	cfg.EmbeddingProfiles["semantic"] = binding
	_, err = cfg.ProcessingProfile("archive")
	require.ErrorContains(t, err, "auto_discover_video requires an original_file Voyage runtime")
}

func TestAutomaticVideoDiscoveryBoundsMaxInputBytes(t *testing.T) {
	binding := validProcessingConfig().EmbeddingProfiles["semantic"]
	binding.InputKind, binding.Chunk, binding.MaxInputTokens = string(document.EmbeddingInputOriginalFile), EmbeddingChunkConfig{}, 0
	binding.ModelInput = EmbeddingModelInputConfig{Profile: string(document.ModelInputProfileNomic)}
	binding.CompatibilityID = "nomic/search/v1"
	binding.Runtime = &EmbeddingRuntimeConfig{
		AdapterContract:     "docbank-voyage-embeddings/v1",
		Endpoint:            "https://api.voyageai.com/v1",
		CapabilityManifest:  filepath.Join(t.TempDir(), "voyage-capabilities.json"),
		ModelRevision:       "voyage-multimodal-3.5",
		RequestTimeout:      Duration(time.Second),
		MaxRequestBytes:     1 << 20,
		AllowedCIDRs:        []string{"192.0.2.0/24"},
		SPKISHA256:          []string{strings.Repeat("a", 64)},
		ProxyMode:           "disabled",
		ConnectTimeout:      Duration(time.Second),
		KeepAlive:           Duration(time.Second),
		TLSHandshakeTimeout: Duration(time.Second),
	}
	binding.AutoDiscoverVideo = true

	binding.MaxInputBytes = AutoDiscoverVideoMaxInputBytes + 1
	err := validateEmbeddingProfileConfig(binding, "[embedding_profiles.semantic]")
	require.EqualError(t, err, "[embedding_profiles.semantic] auto_discover_video requires max_input_bytes at or below 20000000")

	binding.MaxInputBytes = AutoDiscoverVideoMaxInputBytes
	require.NoError(t, validateEmbeddingProfileConfig(binding, "[embedding_profiles.semantic]"))

	binding.AutoDiscoverVideo, binding.MaxInputBytes = false, AutoDiscoverVideoMaxInputBytes+1
	require.NoError(t, validateEmbeddingProfileConfig(binding, "[embedding_profiles.semantic]"))
}

func TestRerankingConfigIsStrictAndStaysOutsidePortableProfile(t *testing.T) {
	base := validProcessingConfig()
	base.CredentialBindings = map[string]CredentialBindingConfig{
		"rerank": {EnvironmentVariable: "DOCBANK_TEST_RERANK_KEY"},
	}
	ranking := validRerankingProfileConfig("zeroentropy")
	profile := base.ProcessingProfiles["archive"]
	profile.Reranking = &ranking
	base.ProcessingProfiles["archive"] = profile

	require.NoError(t, base.Validate())
	resolved, err := base.ProcessingProfile("archive")
	require.NoError(t, err)
	require.NotNil(t, resolved.Reranking)

	changed := base
	changed.CredentialBindings = map[string]CredentialBindingConfig{
		"rerank": {EnvironmentVariable: "DOCBANK_OTHER_RERANK_KEY"},
	}
	changedProfile := changed.ProcessingProfiles["archive"]
	changedRanking := *changedProfile.Reranking
	changedRanking.Endpoint = "https://api.zeroentropy.dev"
	changedProfile.Reranking = &changedRanking
	changed.ProcessingProfiles["archive"] = changedProfile
	require.NoError(t, changed.Validate())
	changedResolved, err := changed.ProcessingProfile("archive")
	require.NoError(t, err)
	assert.Equal(t, resolved.Document, changedResolved.Document)

	for name, mutate := range map[string]func(*RerankingProfileConfig){
		"partial":         func(value *RerankingProfileConfig) { *value = RerankingProfileConfig{} },
		"candidate count": func(value *RerankingProfileConfig) { value.CandidateCount = 0 },
		"excerpt bytes":   func(value *RerankingProfileConfig) { value.ExcerptBytes = 4097 },
		"endpoint":        func(value *RerankingProfileConfig) { value.Endpoint = "https://other.example.invalid" },
		"failure policy":  func(value *RerankingProfileConfig) { value.FailurePolicy = "retry" },
	} {
		t.Run(name, func(t *testing.T) {
			cfg := base
			cfg.ProcessingProfiles = maps.Clone(base.ProcessingProfiles)
			cfg.CredentialBindings = maps.Clone(base.CredentialBindings)
			cfgProfile := cfg.ProcessingProfiles["archive"]
			cfgRanking := *cfgProfile.Reranking
			mutate(&cfgRanking)
			cfgProfile.Reranking = &cfgRanking
			cfg.ProcessingProfiles["archive"] = cfgProfile
			require.Error(t, cfg.Validate())
		})
	}
}

func validRerankingProfileConfig(provider string) RerankingProfileConfig {
	model, endpoint := "zerank-2", "https://api.zeroentropy.dev"
	if provider == "cohere" {
		model, endpoint = "rerank-v4.0-pro", "https://api.cohere.com"
	}
	return RerankingProfileConfig{
		Provider: provider, Model: model, CredentialBinding: "credential:rerank",
		CandidateCount: 8, ExcerptBytes: 4096, Deadline: Duration(time.Second),
		FailurePolicy: "degrade", Endpoint: endpoint, AllowedCIDRs: []string{"192.0.2.0/24"},
		ProxyMode: "disabled", ConnectTimeout: Duration(time.Second), KeepAlive: Duration(time.Second),
		TLSHandshakeTimeout: Duration(time.Second),
	}
}

func TestProcessingProfilesRejectUnknownKeys(t *testing.T) {
	for _, key := range []string{"unknown_policy", "api_key"} {
		t.Run(key, func(t *testing.T) {
			dir := privateTestConfigDir(t)
			require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), []byte(
				"[rendition_profiles.primary]\n"+key+" = \"sk-test-do-not-persist\"\n"), 0o600))
			_, err := Load(dir)
			require.ErrorContains(t, err, key)
		})
	}
}

func TestProcessingProfilesRejectInvalidReferencesAndPolicies(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*Config)
		want   string
	}{
		{"reserved face profile", func(c *Config) {
			c.ProcessingProfiles[LocalFacesProfile] = c.ProcessingProfiles["archive"]
			delete(c.ProcessingProfiles, "archive")
		}, `profile "local-faces" is reserved`},
		{"unknown rendition", func(c *Config) {
			c.ProcessingProfiles["archive"] = withProcessing(c.ProcessingProfiles["archive"], func(p *ProcessingProfileConfig) { p.Rendition = "missing" })
		}, "rendition"},
		{"unknown embedding", func(c *Config) {
			c.ProcessingProfiles["archive"] = withProcessing(c.ProcessingProfiles["archive"], func(p *ProcessingProfileConfig) { p.Embeddings = []string{"missing"} })
		}, "embedding"},
		{"unknown retrieval", func(c *Config) {
			c.ProcessingProfiles["archive"] = withProcessing(c.ProcessingProfiles["archive"], func(p *ProcessingProfileConfig) { p.Retrieval = "missing" })
		}, "retrieval"},
		{"duplicate embedding", func(c *Config) {
			c.ProcessingProfiles["archive"] = withProcessing(c.ProcessingProfiles["archive"], func(p *ProcessingProfileConfig) { p.Embeddings = []string{"semantic", "semantic"} })
		}, "duplicated"},
		{"chunk without rendition", func(c *Config) {
			c.ProcessingProfiles["archive"] = withProcessing(c.ProcessingProfiles["archive"], func(p *ProcessingProfileConfig) { p.Rendition = ""; p.RetainSanitizedMarkdown = false })
		}, "rendition_chunk"},
		{"markdown without rendition", func(c *Config) {
			c.ProcessingProfiles["archive"] = withProcessing(c.ProcessingProfiles["archive"], func(p *ProcessingProfileConfig) { p.Rendition = ""; p.Embeddings = nil })
		}, "retained Markdown"},
		{"retrieval limit zero", func(c *Config) {
			p := c.RetrievalProfiles["hybrid"]
			p.VectorLimit = 0
			c.RetrievalProfiles["hybrid"] = p
		}, "vector_limit"},
		{"retrieval limit above maximum", func(c *Config) {
			p := c.RetrievalProfiles["hybrid"]
			p.LexicalLimit = 1_001
			c.RetrievalProfiles["hybrid"] = p
		}, "lexical_limit"},
		{"raw rendition secret", func(c *Config) {
			p := c.RenditionProfiles["primary"]
			p.CredentialBinding = "sk-test-do-not-persist"
			c.RenditionProfiles["primary"] = p
		}, "credential:"},
		{"raw embedding secret", func(c *Config) {
			p := c.EmbeddingProfiles["semantic"]
			p.CredentialBinding = "sk-test-do-not-persist"
			c.EmbeddingProfiles["semantic"] = p
		}, "credential:"},
		{"unknown embedding metric", func(c *Config) {
			p := c.EmbeddingProfiles["semantic"]
			p.Metric = "provider_default"
			c.EmbeddingProfiles["semantic"] = p
		}, "metric"},
		{"unreferenced invalid embedding", func(c *Config) {
			p := c.EmbeddingProfiles["semantic"]
			p.MaxBatchItems = 10_001
			c.EmbeddingProfiles["disabled"] = p
		}, "max batch items"},
		{"unreferenced rendition with unknown artifact role", func(c *Config) {
			p := c.RenditionProfiles["primary"]
			p.RequestedArtifacts = []string{"unknown"}
			c.RenditionProfiles["disabled"] = p
		}, "unknown"},
		{"unreferenced rendition with duplicate artifact role", func(c *Config) {
			p := c.RenditionProfiles["primary"]
			p.RequestedArtifacts = []string{"structured_evidence", "structured_evidence"}
			c.RenditionProfiles["disabled"] = p
		}, "duplicated"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cfg := validProcessingConfig()
			test.mutate(&cfg)
			require.ErrorContains(t, cfg.Validate(), test.want)
		})
	}
}

func TestEmbeddingRuntimeConfigIsExactBoundedAndPortable(t *testing.T) {
	cfg := validProcessingConfig()
	cfg.CredentialBindings = map[string]CredentialBindingConfig{
		"embedding-primary": {EnvironmentVariable: "DOCBANK_EMBEDDING_PRIMARY_KEY"},
	}
	profile := cfg.EmbeddingProfiles["semantic"]
	profile.ModelInput = EmbeddingModelInputConfig{Profile: string(document.ModelInputProfileNomic)}
	profile.CompatibilityID = "nomic/search/v1"
	profile.DescriptorID = "openai-compatible.embeddings-v1"
	profile.Runtime = &EmbeddingRuntimeConfig{
		AdapterContract: "docbank-openai-compatible-embeddings/v1", Endpoint: "https://embedding.example.invalid",
		ModelRevision: "deployment-v1", DeploymentEpoch: "deployment-v1",
		RequestTimeout: Duration(time.Second), MaxRequestBytes: 1 << 20,
		AllowedCIDRs: []string{"192.0.2.0/24"}, SPKISHA256: []string{strings.Repeat("a", 64)},
		ProxyMode: "disabled", ConnectTimeout: Duration(time.Second), KeepAlive: Duration(time.Second),
		TLSHandshakeTimeout: Duration(time.Second),
	}
	cfg.EmbeddingProfiles["semantic"] = profile
	require.NoError(t, cfg.Validate())
	portable, err := cfg.ProcessingProfile("archive")
	require.NoError(t, err)
	require.Len(t, portable.Document.Embeddings, 1)
	assert.Equal(t, profile.CredentialBinding, portable.Document.Embeddings[0].CredentialBinding)
	assert.Equal(t, "nomic/search/v1", portable.Document.Embeddings[0].ModelInput.CompatibilityID)

	for name, mutate := range map[string]func(*Config){
		"undefined credential": func(value *Config) { value.CredentialBindings = nil },
		"credential value instead of name": func(value *Config) {
			value.CredentialBindings["embedding-primary"] = CredentialBindingConfig{EnvironmentVariable: "synthetic secret"}
		},
		"ambient proxy": func(value *Config) {
			changed := value.EmbeddingProfiles["semantic"]
			changed.Runtime.ProxyMode = "environment"
			value.EmbeddingProfiles["semantic"] = changed
		},
		"credential in endpoint": func(value *Config) {
			changed := value.EmbeddingProfiles["semantic"]
			changed.Runtime.Endpoint = "https://secret@embedding.example.invalid"
			value.EmbeddingProfiles["semantic"] = changed
		},
		"HTTP with pins": func(value *Config) {
			value.EmbeddingProfiles["semantic"].Runtime.Endpoint = "http://embedding.example.invalid"
		},
		"zero endpoint port": func(value *Config) {
			value.EmbeddingProfiles["semantic"].Runtime.Endpoint = "https://embedding.example.invalid:0"
		},
		"overflow endpoint port": func(value *Config) {
			value.EmbeddingProfiles["semantic"].Runtime.Endpoint = "https://embedding.example.invalid:70000"
		},
		"portable model input differs": func(value *Config) {
			changed := value.EmbeddingProfiles["semantic"]
			changed.ModelInput = EmbeddingModelInputConfig{Profile: string(document.ModelInputProfileE5)}
			value.EmbeddingProfiles["semantic"] = changed
		},
		"openai endpoint path": func(value *Config) {
			changed := value.EmbeddingProfiles["semantic"]
			changed.Runtime.Endpoint += "/api"
			value.EmbeddingProfiles["semantic"] = changed
		},
		"two revision authorities": func(value *Config) {
			changed := value.EmbeddingProfiles["semantic"]
			changed.Runtime.ProviderRevisionHeader = "X-Model-Revision"
			value.EmbeddingProfiles["semantic"] = changed
		},
		"unbounded connect": func(value *Config) {
			changed := value.EmbeddingProfiles["semantic"]
			changed.Runtime.ConnectTimeout = 0
			value.EmbeddingProfiles["semantic"] = changed
		},
		"openai original file": func(value *Config) {
			changed := value.EmbeddingProfiles["semantic"]
			changed.InputKind = string(document.EmbeddingInputOriginalFile)
			changed.Chunk = EmbeddingChunkConfig{}
			value.EmbeddingProfiles["semantic"] = changed
		},
		"voyage missing capability manifest": func(value *Config) {
			changed := value.EmbeddingProfiles["semantic"]
			changed.Runtime.AdapterContract = "docbank-voyage-embeddings/v1"
			changed.Runtime.Endpoint = "https://api.voyageai.com/v1"
			changed.Runtime.DeploymentEpoch = ""
			changed.InputKind = string(document.EmbeddingInputOriginalFile)
			changed.Chunk = EmbeddingChunkConfig{}
			value.EmbeddingProfiles["semantic"] = changed
		},
	} {
		t.Run(name, func(t *testing.T) {
			changed := cfg
			changed.CredentialBindings = maps.Clone(cfg.CredentialBindings)
			changed.EmbeddingProfiles = maps.Clone(cfg.EmbeddingProfiles)
			profile := changed.EmbeddingProfiles["semantic"]
			profile.Runtime = new(*profile.Runtime)
			changed.EmbeddingProfiles["semantic"] = profile
			mutate(&changed)
			require.Error(t, changed.Validate())
		})
	}
}

func TestRenditionRuntimeConfigIsExactBoundedAndPortable(t *testing.T) {
	cfg := validRenditionRuntimeConfig(t)
	require.NoError(t, cfg.Validate())
	portable, err := cfg.ProcessingProfile("archive")
	require.NoError(t, err)

	changed := cfg
	changed.CredentialBindings = maps.Clone(cfg.CredentialBindings)
	changed.RenditionProfiles = maps.Clone(cfg.RenditionProfiles)
	profile := changed.RenditionProfiles["primary"]
	profile.Runtime = cloneRenditionRuntime(profile.Runtime)
	profile.Runtime.Endpoint = "https://another.example.invalid"
	changed.RenditionProfiles["primary"] = profile
	changed.CredentialBindings["ocr-primary"] = CredentialBindingConfig{EnvironmentVariable: "DOCBANK_OTHER_KEY"}
	require.NoError(t, changed.Validate())
	changedPortable, err := changed.ProcessingProfile("archive")
	require.NoError(t, err)
	assert.Equal(t, portable.Document, changedPortable.Document)
}

func TestRenditionRuntime(t *testing.T) {
	t.Run("strict runtime keys", func(t *testing.T) {
		dir := privateTestConfigDir(t)
		require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), []byte(`
[rendition_profiles.primary.runtime]
unknown_runtime_key = "synthetic"
`), 0o600))
		_, err := Load(dir)
		require.ErrorContains(t, err, "unknown_runtime_key")
	})

	for _, test := range []struct {
		name   string
		mutate func(*Config)
		want   string
	}{
		{"missing credential binding", func(cfg *Config) { cfg.CredentialBindings = nil }, "runtime credential binding"},
		{"missing transcript limit", func(cfg *Config) {
			profile := cfg.RenditionProfiles["primary"]
			profile.MaxTranscriptChars = 0
			cfg.RenditionProfiles["primary"] = profile
		}, "max_transcript_chars"},
		{"zero request timeout", func(cfg *Config) { cfg.RenditionProfiles["primary"].Runtime.RequestTimeout = 0 }, "request and poll bounds"},
		{"zero total timeout", func(cfg *Config) { cfg.RenditionProfiles["primary"].Runtime.TotalTimeout = 0 }, "request and poll bounds"},
		{"zero poll interval", func(cfg *Config) { cfg.RenditionProfiles["primary"].Runtime.PollInterval = 0 }, "request and poll bounds"},
		{"poll interval above total timeout", func(cfg *Config) {
			cfg.RenditionProfiles["primary"].Runtime.PollInterval = Duration(11 * time.Second)
		}, "request and poll bounds"},
		{"zero poll attempts", func(cfg *Config) { cfg.RenditionProfiles["primary"].Runtime.MaxPollAttempts = 0 }, "request and poll bounds"},
		{"zero connect timeout", func(cfg *Config) { cfg.RenditionProfiles["primary"].Runtime.ConnectTimeout = 0 }, "transport time bounds"},
		{"invalid endpoint path", func(cfg *Config) { cfg.RenditionProfiles["primary"].Runtime.Endpoint += "/v1" }, "absolute root origin"},
		{"invalid endpoint credentials", func(cfg *Config) {
			cfg.RenditionProfiles["primary"].Runtime.Endpoint = "https://user@provider.example.invalid"
		}, "absolute and credential-free"},
		{"invalid allowed CIDR", func(cfg *Config) {
			cfg.RenditionProfiles["primary"].Runtime.AllowedCIDRs = []string{"not-a-cidr"}
		}, "allowed CIDR"},
		{"invalid SPKI pin", func(cfg *Config) {
			cfg.RenditionProfiles["primary"].Runtime.SPKISHA256 = []string{"ABC"}
		}, "SPKI pin"},
		{"HTTP with pins", func(cfg *Config) {
			cfg.RenditionProfiles["primary"].Runtime.Endpoint = "http://provider.example.invalid"
			cfg.RenditionProfiles["primary"].Runtime.SPKISHA256 = []string{strings.Repeat("a", 64)}
		}, "[rendition_profiles.primary] runtime spki_sha256 requires an HTTPS endpoint"},
		{"zero endpoint port", func(cfg *Config) {
			cfg.RenditionProfiles["primary"].Runtime.Endpoint = "https://provider.example.invalid:0"
		}, "[rendition_profiles.primary] runtime endpoint port"},
		{"overflow endpoint port", func(cfg *Config) {
			cfg.RenditionProfiles["primary"].Runtime.Endpoint = "https://provider.example.invalid:70000"
		}, "[rendition_profiles.primary] runtime endpoint port"},
		{"ambient proxy", func(cfg *Config) { cfg.RenditionProfiles["primary"].Runtime.ProxyMode = "environment" }, "proxy-disabled"},
		{"hosted HTTP", func(cfg *Config) {
			profile := cfg.RenditionProfiles["primary"]
			profile.TrustBoundary = string(document.RenditionTrustHostedProvider)
			profile.Runtime = cloneRenditionRuntime(profile.Runtime)
			profile.Runtime.Endpoint = "http://provider.example.invalid"
			cfg.RenditionProfiles["primary"] = profile
		}, "operator_network"},
		{"local trust boundary", func(cfg *Config) {
			profile := cfg.RenditionProfiles["primary"]
			profile.TrustBoundary = string(document.RenditionTrustLocalProcess)
			cfg.RenditionProfiles["primary"] = profile
		}, "operator_network or hosted_provider"},
		{"extra artifact role", func(cfg *Config) {
			profile := cfg.RenditionProfiles["primary"]
			profile.RequestedArtifacts = append(profile.RequestedArtifacts, string(document.EvidenceArtifactStructured))
			cfg.RenditionProfiles["primary"] = profile
		}, "exactly the transcript"},
		{"runtime on plaintext", func(cfg *Config) {
			profile := cfg.RenditionProfiles["primary"]
			profile.AdapterContract = "docbank-plaintext-rendition/v1"
			cfg.RenditionProfiles["primary"] = profile
		}, "supported only for"},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg := validRenditionRuntimeConfig(t)
			test.mutate(&cfg)
			require.ErrorContains(t, cfg.Validate(), test.want)
		})
	}
}

func TestRenditionRuntimeAllowsIndependentProcessingLimits(t *testing.T) {
	cfg := validRenditionRuntimeConfig(t)
	second := cfg.ProcessingProfiles["archive"]
	second.MaxDocumentChars = 99_999
	cfg.ProcessingProfiles["second"] = second
	require.NoError(t, cfg.Validate())

	cfg.ProcessingProfiles = map[string]ProcessingProfileConfig{}
	require.NoError(t, cfg.Validate())
}

func validRenditionRuntimeConfig(t *testing.T) Config {
	t.Helper()
	policyFingerprint, err := docling.ASRPolicyFingerprint(100_000)
	require.NoError(t, err)
	descriptor, err := document.NewRenditionDescriptor(document.RenditionDescriptor{
		ID: "docling.serve-v1", ContractVersion: document.RenditionProviderContractVersion,
		PolicyFingerprint: policyFingerprint, TrustBoundary: document.RenditionTrustOperatorNetwork,
		SupportedFormats: []document.RenditionFormatCapability{
			{MediaFamily: "audio", MediaType: "audio/mpeg", InputKind: document.RenditionInputOriginalFile},
			{MediaFamily: "audio", MediaType: "audio/wav", InputKind: document.RenditionInputOriginalFile},
		},
		ReturnsStructured: true,
		ArtifactRoles:     []document.EvidenceArtifactRole{document.EvidenceArtifactTranscript},
	})
	require.NoError(t, err)
	cfg := validProcessingConfig()
	cfg.CredentialBindings = map[string]CredentialBindingConfig{
		"ocr-primary": {EnvironmentVariable: "DOCBANK_OCR_PRIMARY_KEY"},
	}
	cfg.RenditionProfiles["primary"] = RenditionProfileConfig{
		AdapterContract: DoclingASRAdapterContract, AuthorizationFingerprint: strings.Repeat("1", 64),
		CredentialBinding: "credential:ocr-primary", DeploymentFingerprint: strings.Repeat("2", 64),
		DescriptorID: descriptor.ID, DescriptorFingerprint: descriptor.Fingerprint,
		DisclosureFingerprint: strings.Repeat("4", 64), MaxDocumentBytes: 1 << 20,
		MaxResponseBytes: 1 << 20, MaxUnits: 100, MaxTranscriptChars: 100_000,
		RequestedArtifacts: []string{string(document.EvidenceArtifactTranscript)},
		TrustBoundary:      string(document.RenditionTrustOperatorNetwork), UploadOptionsFingerprint: strings.Repeat("5", 64),
		Runtime: &RenditionRuntimeConfig{
			Endpoint: "https://provider.example.invalid", RequestTimeout: Duration(time.Second),
			TotalTimeout: Duration(10 * time.Second), PollInterval: Duration(time.Second), MaxPollAttempts: 4,
			AllowedCIDRs: []string{"10.0.0.0/8"}, ProxyMode: "disabled",
			ConnectTimeout: Duration(time.Second), KeepAlive: Duration(time.Second),
			TLSHandshakeTimeout: Duration(time.Second),
		},
	}
	return cfg
}

func cloneRenditionRuntime(runtime *RenditionRuntimeConfig) *RenditionRuntimeConfig {
	cloned := *runtime
	cloned.AllowedCIDRs = append([]string(nil), runtime.AllowedCIDRs...)
	cloned.SPKISHA256 = append([]string(nil), runtime.SPKISHA256...)
	return &cloned
}

func validProcessingConfig() Config {
	return Config{
		Server: Default().Server, Web: Default().Web, Storage: Default().Storage,
		RenditionProfiles: map[string]RenditionProfileConfig{"primary": {
			AdapterContract: "adapter/v1", AuthorizationFingerprint: strings.Repeat("1", 64), CredentialBinding: "credential:ocr-primary",
			DeploymentFingerprint: strings.Repeat("2", 64), DescriptorID: "ocr-v1", DescriptorFingerprint: strings.Repeat("3", 64),
			DisclosureFingerprint: strings.Repeat("4", 64), MaxDocumentBytes: 1 << 20, MaxResponseBytes: 1 << 20, MaxUnits: 10,
			RequestedArtifacts: []string{"structured_evidence"}, TrustBoundary: "processor", UploadOptionsFingerprint: strings.Repeat("5", 64),
		}},
		EmbeddingProfiles: map[string]EmbeddingProfileConfig{"semantic": {
			Activation: "required", AuthorizationFingerprint: strings.Repeat("6", 64), CompatibilityID: "model/8",
			CredentialBinding: "credential:embedding-primary", DescriptorID: "embedding-v1", DescriptorFingerprint: strings.Repeat("7", 64),
			Dimensions: 8, DisclosureFingerprint: strings.Repeat("8", 64), DocumentFormatter: "document/v1", InputKind: "rendition_chunk",
			MaxBatchItems: 8, MaxInputBytes: 1 << 20, MaxInputTokens: 512, MaxResponseBytes: 1 << 20, Metric: "cosine", Model: "model",
			Normalization: "unit_length", QueryFormatter: "query/v1", ScalarEncoding: "float32", TrustBoundary: "processor",
			Chunk: EmbeddingChunkConfig{ContextFingerprint: strings.Repeat("9", 64), Formatter: "chunk/v1", MaxTokens: 100,
				OverlapTokens: 10, Tokenizer: "tokenizer", TokenizerRevision: "v1", TruncationPolicy: "reject_indivisible"},
		}},
		RetrievalProfiles: map[string]RetrievalProfileConfig{"hybrid": {LexicalLimit: 10, VectorLimit: 10}},
		ProcessingProfiles: map[string]ProcessingProfileConfig{"archive": {
			Rendition: "primary", Embeddings: []string{"semantic"}, Retrieval: "hybrid",
			AttachmentPolicyFingerprint: strings.Repeat("a", 64), CompletenessFingerprint: strings.Repeat("b", 64),
			ConsentFingerprint: strings.Repeat("c", 64), LexicalSegmenterFingerprint: strings.Repeat("d", 64),
			MaxDocumentChars: 100_000, MaxSegmentRunes: 100, MaxUnitRunes: 1000,
			NormalizerFingerprint:   strings.Repeat("e", 64),
			RetainSanitizedMarkdown: true, SanitizerFingerprint: strings.Repeat("f", 64), TrustBoundary: "vault",
		}},
	}
}

func withProcessing(profile ProcessingProfileConfig, mutate func(*ProcessingProfileConfig)) ProcessingProfileConfig {
	mutate(&profile)
	return profile
}

func TestLoadResolvesStoreBindings(t *testing.T) {
	dir := privateTestConfigDir(t)
	secondary := filepath.Join(dir, "secondary")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), []byte(
		"[store_bindings.archive]\n"+
			"kind = \"filesystem\"\npath = \"secondary\"\npriority = 25\n\n"+
			"[store_bindings.cold]\nkind = \"s3\"\nendpoint = \"https://objects.example.invalid\"\n"+
			"region = \"us-east-1\"\nbucket = \"documents\"\nprefix = \"vaults/main\"\n"+
			"credential_profile = \"archive\"\npriority = 100\n"), 0o600))

	cfg, err := Load(dir)
	require.NoError(t, err)
	require.NoError(t, cfg.Validate())
	assert.Equal(t, StoreBindingConfig{
		Kind: "filesystem", Path: secondary, Priority: 25,
	}, cfg.StoreBindings["archive"])
	assert.Equal(t, StoreBindingConfig{
		Kind: "s3", Endpoint: "https://objects.example.invalid",
		Region: "us-east-1", Bucket: "documents", Prefix: "vaults/main",
		CredentialProfile: "archive", Priority: 100,
	}, cfg.StoreBindings["cold"])
}

func TestStoreBindingsRejectAmbiguousDefinitions(t *testing.T) {
	archive := filepath.Join(t.TempDir(), "archive")
	for _, tc := range []struct {
		name    string
		binding StoreBindingConfig
		want    string
	}{
		{
			name: "relative filesystem path",
			binding: StoreBindingConfig{
				Kind: "filesystem", Path: "relative",
			},
			want: "must be absolute",
		},
		{
			name: "filesystem with s3 fields",
			binding: StoreBindingConfig{
				Kind: "filesystem", Path: archive, Bucket: "documents",
			},
			want: "does not accept S3",
		},
		{
			name: "s3 without credentials",
			binding: StoreBindingConfig{
				Kind: "s3", Bucket: "documents",
			},
			want: "credential_profile",
		},
		{
			name: "s3 with noncanonical prefix",
			binding: StoreBindingConfig{
				Kind: "s3", Bucket: "documents", Prefix: "../other-vault",
				CredentialProfile: "archive",
			},
			want: "namespace is invalid",
		},
		{
			name: "invalid priority",
			binding: StoreBindingConfig{
				Kind: "filesystem", Path: archive, Priority: -1,
			},
			want: "priority",
		},
		{
			name:    "unknown kind",
			binding: StoreBindingConfig{Kind: "tape"},
			want:    "kind",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Default()
			cfg.StoreBindings = map[string]StoreBindingConfig{"archive": tc.binding}
			require.ErrorContains(t, cfg.Validate(), tc.want)
		})
	}
}

func TestStoreBindingsRejectPlainHTTPS3Endpoint(t *testing.T) {
	cfg := Default()
	cfg.StoreBindings = map[string]StoreBindingConfig{
		"archive": {
			Kind: "s3", Endpoint: "http://127.0.0.1:9000", Region: "us-east-1",
			Bucket: "documents", CredentialProfile: "test", ForcePathStyle: true,
		},
	}

	err := cfg.Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "HTTPS")
}

func TestLoadParsesWatchedInboxesAndAppliesDefaults(t *testing.T) {
	dir := privateTestConfigDir(t)
	source := t.TempDir()
	relativeHomeSource := "~/agent-sessions"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), []byte(
		"[[watch]]\nname = \"documents\"\nsource = \""+filepath.ToSlash(source)+"\"\n"+
			"destination = \"/inbox/documents\"\nexclude = [\".tmp\", \"cache/\"]\nexclude_patterns = [\"*.swp\", \".syncthing.*.tmp\"]\n"+
			"settle_time = \"45s\"\nminimum_age = \"168h\"\nscan_interval = \"3s\"\ntags = [\"receipts\", \"2026\"]\ncapture_on_change = true\n\n"+
			"[[watch]]\nname = \"sessions\"\nsource = \""+relativeHomeSource+"\"\n"+
			"destination = \"/agents/sessions\"\n"), 0o600))

	c, err := Load(dir)
	require.NoError(t, err)
	require.Len(t, c.Watches, 2)
	assert.Equal(t, filepath.Clean(source), c.Watches[0].Source)
	assert.Equal(t, "/inbox/documents", c.Watches[0].Destination)
	assert.Equal(t, []string{"receipts", "2026"}, c.Watches[0].Tags)
	assert.Equal(t, 45*time.Second, c.Watches[0].SettleTime.Std())
	assert.Equal(t, 7*24*time.Hour, c.Watches[0].MinimumAge.Std())
	assert.Equal(t, 3*time.Second, c.Watches[0].ScanInterval.Std())
	assert.True(t, c.Watches[0].CaptureOnChange)
	assert.Equal(t, []string{".tmp", "cache/"}, c.Watches[0].Exclude)
	assert.Equal(t, []string{"*.swp", ".syncthing.*.tmp"}, c.Watches[0].ExcludePatterns)
	assert.Empty(t, c.Watches[1].ExcludePatterns)
	home, err := os.UserHomeDir()
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(home, "agent-sessions"), c.Watches[1].Source)
	assert.Equal(t, 30*time.Second, c.Watches[1].SettleTime.Std())
	assert.Zero(t, c.Watches[1].MinimumAge.Std())
	assert.Equal(t, 5*time.Second, c.Watches[1].ScanInterval.Std())
	assert.False(t, c.Watches[1].CaptureOnChange)
	require.NoError(t, c.Validate())
}

func TestLoadWatchProfileRoutes(t *testing.T) {
	for _, tc := range []struct {
		name, value string
		wantError   bool
		want        WatchProfiles
	}{
		{"string", `"asr"`, true, nil},
		{"non-string value", `{ document = 42 }`, true, nil},
		{"table", `{ document = "docs" }`, false, WatchProfiles{"document": "docs"}},
		{"empty table", `{}`, false, WatchProfiles{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := privateTestConfigDir(t)
			body := "[[watch]]\nname = 'first'\nprofiles = {}\n[[watch]]\nname = 'second'\nprofiles = " + tc.value + "\n"
			require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), []byte(body), 0600))
			cfg, err := Load(dir)
			if tc.wantError {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Len(t, cfg.Watches, 2)
			assert.Equal(t, tc.want, cfg.Watches[1].Profiles)
		})
	}
}

func TestWatchDefaultExcludes(t *testing.T) {
	for _, tc := range []struct {
		name, setting string
		patterns      []string
		flag          *bool
		want          []string
	}{
		{
			name: "unset",
			want: []string{".syncthing.*.tmp", "~syncthing~*.tmp", "*.sync-conflict-*", "*.crdownload"},
		},
		{
			name: "enabled", setting: "default_excludes = true\nexclude_patterns = ['*.swp']\n",
			patterns: []string{"*.swp"}, flag: new(true),
			want: []string{".syncthing.*.tmp", "~syncthing~*.tmp", "*.sync-conflict-*", "*.crdownload", "*.swp"},
		},
		{
			name: "disabled", setting: "default_excludes = false\nexclude_patterns = ['*.swp']\n",
			patterns: []string{"*.swp"}, flag: new(false),
			want: []string{"*.swp"},
		},
		{
			name: "old docs example", setting: "exclude_patterns = ['.syncthing.*.tmp', '*.sync-conflict-*']\n",
			patterns: []string{".syncthing.*.tmp", "*.sync-conflict-*"},
			want:     []string{".syncthing.*.tmp", "~syncthing~*.tmp", "*.sync-conflict-*", "*.crdownload"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := privateTestConfigDir(t)
			body := "[[watch]]\nname = 'inbox'\nsource = '" + filepath.ToSlash(t.TempDir()) + "'\ndestination = '/inbox'\n" + tc.setting
			require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), []byte(body), 0o600))
			cfg, err := Load(dir)
			require.NoError(t, err)
			require.Len(t, cfg.Watches, 1)
			watch := cfg.Watches[0]
			assert.Equal(t, tc.flag, watch.DefaultExcludes)
			patterns := watch.EffectiveExcludePatterns()
			require.Equal(t, tc.want, patterns)
			patterns[len(patterns)-1] = "changed"
			assert.Equal(t, tc.want, watch.EffectiveExcludePatterns())
			assert.Equal(t, tc.patterns, watch.ExcludePatterns)
		})
	}
}

func TestWatchedInboxConfigRejectsAmbiguousOrUnsafeValues(t *testing.T) {
	dir := privateTestConfigDir(t)
	source := filepath.ToSlash(t.TempDir())
	for _, tc := range []struct {
		name, body, want string
	}{
		{"relative source", "name='inbox'\nsource='relative'\ndestination='/inbox'", "must be absolute"},
		{"relative destination", "name='inbox'\nsource='" + source + "'\ndestination='inbox'", "absolute virtual path"},
		{"invalid name", "name='Bad Name'\nsource='" + source + "'\ndestination='/inbox'", "unsupported characters"},
		{"negative minimum age", "name='inbox'\nsource='" + source +
			"'\ndestination='/inbox'\nminimum_age='-1s'", "must not be negative"},
		{"duplicate name", "name='same'\nsource='" + source + "'\ndestination='/one'\n" +
			"[[watch]]\nname='same'\nsource='" + filepath.ToSlash(t.TempDir()) + "'\ndestination='/two'", "duplicated"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"),
				[]byte("[[watch]]\n"+tc.body+"\n"), 0o600))
			cfg, err := Load(dir)
			if err == nil {
				err = cfg.Validate()
			}
			require.ErrorContains(t, err, tc.want)
		})
	}
}

func TestValidate(t *testing.T) {
	for _, tc := range []struct {
		name, bind, key string
		wantErr         bool
	}{
		{"loopback keyless", "127.0.0.1", "", false},
		{"localhost keyless", "localhost", "", false},
		{"ipv6 loopback keyless", "::1", "", false},
		{"loopback with key", "127.0.0.1", "k", false},
		// Network binds explicitly require a configured key.
		{"private keyless", "192.168.1.5", "", true},
		{"private with key", "192.168.1.5", "k", false},
		{"public with key", "203.0.113.9", "k", false},
		{"wildcard keyless", "0.0.0.0", "", true},
		{"wildcard with key", "0.0.0.0", "k", false},
		{"garbage host", "not an ip", "k", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := Default()
			c.Server.BindAddr, c.Server.APIKey = tc.bind, tc.key
			err := c.Validate()
			if tc.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestValidateBackupCompressionLevel(t *testing.T) {
	for _, level := range []int{0, 1, 19} {
		c := Default()
		c.Backup.ZstdLevel = level
		require.NoError(t, c.Validate())
	}
	for _, level := range []int{-1, 20} {
		c := Default()
		c.Backup.ZstdLevel = level
		require.ErrorContains(t, c.Validate(), "zstd_level")
	}
}

func TestValidateAutomaticPacking(t *testing.T) {
	for _, tc := range []struct {
		name     string
		interval time.Duration
		maxBytes int64
		want     string
	}{
		{name: "disabled", maxBytes: 256 << 20},
		{name: "enabled", interval: time.Hour, maxBytes: 1 << 20},
		{name: "negative interval", interval: -time.Second, maxBytes: 1, want: "must not be negative"},
		{name: "negative bytes", maxBytes: -1, want: "must not be negative"},
		{name: "unbounded enabled", interval: time.Hour, want: "must be positive"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := Default()
			c.Storage.PackInterval = Duration(tc.interval)
			c.Storage.PackMaxBytes = tc.maxBytes
			err := c.Validate()
			if tc.want == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.want)
			}
		})
	}
}

func TestValidateMediaOrigins(t *testing.T) {
	valid := func() Config {
		cfg := Default()
		cfg.CredentialBindings["cap"] = CredentialBindingConfig{EnvironmentVariable: "CAP_API_KEY"}
		cfg.MediaOrigins["team-cap"] = MediaOriginConfig{
			Endpoint: "HTTPS://Cap.Example.Test:443", AllowedCIDRs: []string{"127.0.0.0/8"},
			ProxyMode: "disabled", ConnectTimeout: Duration(time.Second), KeepAlive: Duration(time.Second),
			TLSHandshakeTimeout: Duration(time.Second),
			Provider:            "cap.self-hosted", CredentialBinding: "credential:cap",
			DeploymentRevision: "v-synthetic", ProbeTimeout: Duration(time.Second),
		}
		return cfg
	}
	require.NoError(t, valid().Validate())
	for _, test := range []struct {
		name string
		edit func(*Config)
		want string
	}{
		{name: "unknown provider", edit: func(cfg *Config) {
			origin := cfg.MediaOrigins["team-cap"]
			origin.Provider = "cap.cloud"
			cfg.MediaOrigins["team-cap"] = origin
		}, want: "provider"},
		{name: "endpoint path", edit: func(cfg *Config) {
			origin := cfg.MediaOrigins["team-cap"]
			origin.Endpoint += "/api"
			cfg.MediaOrigins["team-cap"] = origin
		}, want: "root origin"},
		{name: "endpoint query", edit: func(cfg *Config) {
			origin := cfg.MediaOrigins["team-cap"]
			origin.Endpoint += "?x=1"
			cfg.MediaOrigins["team-cap"] = origin
		}, want: "credential-free"},
		{name: "endpoint userinfo", edit: func(cfg *Config) {
			origin := cfg.MediaOrigins["team-cap"]
			origin.Endpoint = "https://user@example.com:443"
			cfg.MediaOrigins["team-cap"] = origin
		}, want: "credential-free"},
		{name: "trailing dot", edit: func(cfg *Config) {
			origin := cfg.MediaOrigins["team-cap"]
			origin.Endpoint = "https://cap.example.test.:443"
			cfg.MediaOrigins["team-cap"] = origin
		}, want: "trailing dot"},
		{name: "non-ascii host", edit: func(cfg *Config) {
			origin := cfg.MediaOrigins["team-cap"]
			origin.Endpoint = "https://bücher.example:443"
			cfg.MediaOrigins["team-cap"] = origin
		}, want: "ASCII"},
		{name: "invalid IDNA host", edit: func(cfg *Config) {
			origin := cfg.MediaOrigins["team-cap"]
			origin.Endpoint = "https://cap_host.example:443"
			cfg.MediaOrigins["team-cap"] = origin
		}, want: "IDNA"},
		{name: "undefined binding", edit: func(cfg *Config) {
			origin := cfg.MediaOrigins["team-cap"]
			origin.CredentialBinding = "credential:missing"
			cfg.MediaOrigins["team-cap"] = origin
		}, want: "not defined"},
		{name: "raw secret", edit: func(cfg *Config) {
			origin := cfg.MediaOrigins["team-cap"]
			origin.CredentialBinding = "synthetic-cap-key"
			cfg.MediaOrigins["team-cap"] = origin
		}, want: "credential:<name>"},
		{name: "missing CIDRs", edit: func(cfg *Config) {
			origin := cfg.MediaOrigins["team-cap"]
			origin.AllowedCIDRs = nil
			cfg.MediaOrigins["team-cap"] = origin
		}, want: "allowed CIDRs"},
		{name: "proxy", edit: func(cfg *Config) {
			origin := cfg.MediaOrigins["team-cap"]
			origin.ProxyMode = "environment"
			cfg.MediaOrigins["team-cap"] = origin
		}, want: "proxy-disabled"},
		{name: "SPKI over HTTP", edit: func(cfg *Config) {
			origin := cfg.MediaOrigins["team-cap"]
			origin.Endpoint = "http://cap.example.test:80"
			origin.SPKISHA256 = []string{strings.Repeat("a", 64)}
			cfg.MediaOrigins["team-cap"] = origin
		}, want: "requires an HTTPS"},
		{name: "duplicate origin", edit: func(cfg *Config) { cfg.MediaOrigins["other"] = cfg.MediaOrigins["team-cap"] }, want: "duplicates"},
		{name: "missing revision", edit: func(cfg *Config) {
			origin := cfg.MediaOrigins["team-cap"]
			origin.DeploymentRevision = ""
			cfg.MediaOrigins["team-cap"] = origin
		}, want: "deployment_revision"},
		{name: "zero timeout", edit: func(cfg *Config) {
			origin := cfg.MediaOrigins["team-cap"]
			origin.ProbeTimeout = 0
			cfg.MediaOrigins["team-cap"] = origin
		}, want: "probe_timeout"},
		{name: "long timeout", edit: func(cfg *Config) {
			origin := cfg.MediaOrigins["team-cap"]
			origin.ProbeTimeout = Duration(2 * time.Minute)
			cfg.MediaOrigins["team-cap"] = origin
		}, want: "probe_timeout"},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg := valid()
			test.edit(&cfg)
			require.ErrorContains(t, cfg.Validate(), test.want)
		})
	}
}

func TestValidateMediaOriginsAcceptsIPv6(t *testing.T) {
	cfg := Default()
	cfg.CredentialBindings["cap"] = CredentialBindingConfig{EnvironmentVariable: "CAP_API_KEY"}
	cfg.MediaOrigins["local-cap"] = MediaOriginConfig{
		Endpoint: "http://[::1]:3000", AllowedCIDRs: []string{"::1/128"},
		ProxyMode: "disabled", ConnectTimeout: Duration(time.Second), KeepAlive: Duration(time.Second),
		TLSHandshakeTimeout: Duration(time.Second), Provider: "cap.self-hosted",
		CredentialBinding: "credential:cap", DeploymentRevision: "v-synthetic", ProbeTimeout: Duration(time.Second),
	}
	require.NoError(t, cfg.Validate())
}

func TestDoclingDocumentRuntime(t *testing.T) {
	valid := func() Config {
		cfg := validRenditionRuntimeConfig(t)
		p := cfg.RenditionProfiles["primary"]
		p.AdapterContract = DoclingDocumentAdapterContract
		p.MaxTranscriptChars = 0
		p.RequestedArtifacts = []string{string(document.EvidenceArtifactMarkdown), string(document.EvidenceArtifactStructured)}
		p.Runtime.AllowedCIDRs = []string{"127.0.0.0/8"}
		cfg.RenditionProfiles["primary"] = p
		return cfg
	}
	require.NoError(t, valid().Validate())
	for _, test := range []struct {
		name   string
		mutate func(*Config)
		want   string
	}{
		{"missing credential", func(c *Config) { c.CredentialBindings = nil }, "runtime credential binding"},
		{"endpoint path", func(c *Config) { c.RenditionProfiles["primary"].Runtime.Endpoint += "/v1" }, "root origin"},
		{"endpoint query", func(c *Config) { c.RenditionProfiles["primary"].Runtime.Endpoint += "?token=synthetic" }, "credential-free"},
		{"public network", func(c *Config) { c.RenditionProfiles["primary"].Runtime.AllowedCIDRs = []string{"8.8.8.0/24"} }, "private, shared, or loopback"},
		{"private supernet", func(c *Config) { c.RenditionProfiles["primary"].Runtime.AllowedCIDRs = []string{"10.0.0.0/7"} }, "private, shared, or loopback"},
		{"all IPv6", func(c *Config) { c.RenditionProfiles["primary"].Runtime.AllowedCIDRs = []string{"::/0"} }, "private, shared, or loopback"},
		{"invalid CIDR", func(c *Config) { c.RenditionProfiles["primary"].Runtime.AllowedCIDRs = []string{"synthetic"} }, "allowed CIDR"},
		{"ambient proxy", func(c *Config) { c.RenditionProfiles["primary"].Runtime.ProxyMode = "environment" }, "proxy-disabled"},
		{"HTTP hosted", func(c *Config) {
			p := c.RenditionProfiles["primary"]
			p.TrustBoundary = "hosted_provider"
			p.Runtime.Endpoint = "http://provider.example.invalid"
			c.RenditionProfiles["primary"] = p
		}, "requires operator_network"},
		{"HTTP pins", func(c *Config) {
			c.RenditionProfiles["primary"].Runtime.Endpoint = "http://127.0.0.1"
			c.RenditionProfiles["primary"].Runtime.SPKISHA256 = []string{strings.Repeat("a", 64)}
		}, "requires an HTTPS"},
		{"transcript role", func(c *Config) {
			p := c.RenditionProfiles["primary"]
			p.RequestedArtifacts = []string{string(document.EvidenceArtifactTranscript)}
			c.RenditionProfiles["primary"] = p
		}, "only markdown and structured_evidence"},
		{"ASR limit", func(c *Config) {
			p := c.RenditionProfiles["primary"]
			p.MaxTranscriptChars = 1
			c.RenditionProfiles["primary"] = p
		}, "only supported for ASR"},
		{"staged ASR limit", func(c *Config) {
			p := c.RenditionProfiles["primary"]
			p.Runtime = nil
			p.MaxTranscriptChars = 1
			c.RenditionProfiles["primary"] = p
		}, "only supported for ASR"},
		{"missing timeout", func(c *Config) { c.RenditionProfiles["primary"].Runtime.RequestTimeout = 0 }, "request and poll bounds"},
		{"oversized poll interval", func(c *Config) { c.RenditionProfiles["primary"].Runtime.PollInterval = Duration(time.Hour) }, "request and poll bounds"},
		{"missing poll attempts", func(c *Config) { c.RenditionProfiles["primary"].Runtime.MaxPollAttempts = 0 }, "request and poll bounds"},
	} {
		t.Run(test.name, func(t *testing.T) { c := valid(); test.mutate(&c); require.ErrorContains(t, c.Validate(), test.want) })
	}
	for _, network := range []string{"127.0.0.0/8", "10.1.0.0/16", "172.18.0.0/16", "192.168.1.0/24",
		"100.100.1.0/24", "::1/128", "fd00::/64"} {
		t.Run(network, func(t *testing.T) {
			c := valid()
			c.RenditionProfiles["primary"].Runtime.AllowedCIDRs = []string{network}
			require.NoError(t, c.Validate())
		})
	}
	t.Run("hosted HTTPS", func(t *testing.T) {
		c := valid()
		p := c.RenditionProfiles["primary"]
		p.TrustBoundary = "hosted_provider"
		p.Runtime.AllowedCIDRs = []string{"8.8.8.0/24"}
		c.RenditionProfiles["primary"] = p
		require.NoError(t, c.Validate())
	})
}

func TestDoclingOperatorNetworkRequiresPrivateCIDRs(t *testing.T) {
	for _, adapter := range []string{DoclingASRAdapterContract, DoclingDocumentAdapterContract} {
		for _, test := range []struct {
			network string
			valid   bool
		}{
			{"10.0.0.0/8", true}, {"100.64.0.0/10", true}, {"fd7a:115c:a1e0::/48", true},
			{"100.0.0.0/8", false}, {"192.0.2.0/24", false}, {"0.0.0.0/0", false},
			{"::ffff:10.0.0.0/104", false}, {"169.254.0.0/16", false}, {"fe80::/10", false},
		} {
			t.Run(adapter+"/"+test.network, func(t *testing.T) {
				cfg := validRenditionRuntimeConfig(t)
				p := cfg.RenditionProfiles["primary"]
				if adapter == DoclingDocumentAdapterContract {
					p.AdapterContract, p.MaxTranscriptChars = adapter, 0
					p.RequestedArtifacts = []string{string(document.EvidenceArtifactMarkdown)}
				}
				p.Runtime.AllowedCIDRs = []string{test.network}
				cfg.RenditionProfiles["primary"] = p
				err := cfg.Validate()
				if test.valid {
					require.NoError(t, err)
					return
				}
				require.ErrorContains(t, err, "private, shared, or loopback")
			})
		}
	}
}

func TestMediaSourceCeilingConfig(t *testing.T) {
	t.Parallel()
	for _, maximum := range []int64{1, 1 << 30, 4 << 30, 0, -1, (4 << 30) + 1} {
		t.Run(strconv.FormatInt(maximum, 10), func(t *testing.T) {
			dir := privateTestConfigDir(t)
			require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), []byte(fmt.Sprintf("[media]\nmax_source_bytes = %d\n", maximum)), 0600))
			cfg, err := Load(dir)
			require.NoError(t, err)
			err = cfg.Validate()
			if maximum < 0 || maximum > 4<<30 {
				require.ErrorContains(t, err, "[media] max_source_bytes")
			} else {
				require.NoError(t, err)
				require.Equal(t, maximum, cfg.Media.MaxSourceBytes)
			}
		})
	}
}

func TestImageEmbeddingProfileUsesStandardBridge(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, adapter, endpoint, wantError string
		chunkPolicy                        bool
		floor                              *float64
		inputKind, metric                  string
	}{
		{"standard bridge v2", "docbank-standard-embedding-bridge/v2", "http://embedding.example.invalid", "", false, nil, "", ""},
		{"v2 text input", "docbank-standard-embedding-bridge/v2", "http://embedding.example.invalid", "v2 standard embedding bridge requires image input", true, nil, "rendition_chunk", ""},
		{"image chunk policy", "docbank-standard-embedding-bridge/v2", "http://embedding.example.invalid", "image input must not define chunk policy or max input tokens", true, nil, "", ""},
		{"cosine lower boundary", "docbank-standard-embedding-bridge/v2", "http://embedding.example.invalid", "", false, new(-1.0), "", ""},
		{"cosine upper boundary", "docbank-standard-embedding-bridge/v2", "http://embedding.example.invalid", "", false, new(1.0), "", ""},
		{"dot product floor", "docbank-standard-embedding-bridge/v2", "http://embedding.example.invalid", "", false, new(2.0), "", "dot_product"},
		{"cosine above upper boundary", "docbank-standard-embedding-bridge/v2", "http://embedding.example.invalid", "min_query_similarity", false, new(1.1), "", ""},
		{"cosine below lower boundary", "docbank-standard-embedding-bridge/v2", "http://embedding.example.invalid", "min_query_similarity", false, new(-1.1), "", ""},
		{"unsupported floor metric", "docbank-standard-embedding-bridge/v2", "http://embedding.example.invalid", "min_query_similarity", false, new(0.2), "", "l2"},
		{"text input with image floor", "docbank-openai-compatible-embeddings/v1", "http://embedding.example.invalid", "min_query_similarity", true, new(0.2), "rendition_chunk", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := validProcessingConfig()
			cfg.CredentialBindings = map[string]CredentialBindingConfig{"embedding-primary": {EnvironmentVariable: "DOCBANK_EMBEDDING_PRIMARY_KEY"}}
			profile := cfg.EmbeddingProfiles["semantic"]
			profile.InputKind = "image"
			if tc.inputKind != "" {
				profile.InputKind = tc.inputKind
			}
			if tc.metric != "" {
				profile.Metric = tc.metric
			}
			if !tc.chunkPolicy {
				profile.MaxInputTokens, profile.Chunk = 0, EmbeddingChunkConfig{}
			}
			profile.ModelInput = EmbeddingModelInputConfig{Profile: string(document.ModelInputProfileNomic)}
			profile.CompatibilityID = "nomic/search/v1"
			profile.TrustBoundary = "operator_network"
			profile.Runtime = &EmbeddingRuntimeConfig{MinQuerySimilarity: tc.floor, AdapterContract: tc.adapter, Endpoint: tc.endpoint, ModelRevision: "v1", RequestTimeout: Duration(time.Second), MaxRequestBytes: 1 << 20, AllowedCIDRs: []string{"192.0.2.0/24"}, ProxyMode: "disabled", ConnectTimeout: Duration(time.Second), KeepAlive: Duration(time.Second), TLSHandshakeTimeout: Duration(time.Second)}
			cfg.EmbeddingProfiles["semantic"] = profile
			if tc.wantError != "" {
				require.ErrorContains(t, cfg.Validate(), tc.wantError)
				return
			}
			require.NoError(t, cfg.Validate())
			portable, err := cfg.ProcessingProfile("archive")
			require.NoError(t, err)
			require.Equal(t, document.EmbeddingInputImage, portable.Document.Embeddings[0].InputKind)
			modelInput, err := cfg.EmbeddingModelInput("semantic")
			require.NoError(t, err)
			descriptor := EmbeddingDescriptor(cfg.EmbeddingProfiles["semantic"], modelInput)
			require.True(t, descriptor.SupportsTextQuery)
			require.Equal(t, []document.EmbeddingInputKind{document.EmbeddingInputImage}, descriptor.InputKinds)
		})
	}
}

func TestMistralOCRRuntime(t *testing.T) {
	valid := func() Config {
		c := validRenditionRuntimeConfig(t)
		p := c.RenditionProfiles["primary"]
		p.AdapterContract = MistralOCRAdapterContract
		p.TrustBoundary = "hosted_provider"
		p.MaxTranscriptChars = 0
		p.RequestedArtifacts = []string{"provider_markdown"}
		p.Runtime.Endpoint = "https://api.eu.mistral.ai"
		p.Runtime.AllowedCIDRs = []string{"192.0.2.0/24"}
		p.Runtime.CapabilityManifest = filepath.Join(t.TempDir(), "mistral.json")
		p.Runtime.TotalTimeout, p.Runtime.PollInterval, p.Runtime.MaxPollAttempts = 0, 0, 0
		c.RenditionProfiles["primary"] = p
		return c
	}
	require.NoError(t, valid().Validate())
	for _, test := range []struct {
		name   string
		mutate func(*RenditionProfileConfig)
		want   string
	}{
		{"operator network", func(p *RenditionProfileConfig) { p.TrustBoundary = "operator_network" }, "requires hosted_provider"},
		{"structured role", func(p *RenditionProfileConfig) { p.RequestedArtifacts = []string{"structured_evidence"} }, "exactly provider_markdown"},
		{"missing manifest", func(p *RenditionProfileConfig) { p.Runtime.CapabilityManifest = "" }, "absolute capability_manifest"},
		{"relative manifest", func(p *RenditionProfileConfig) { p.Runtime.CapabilityManifest = "mistral.json" }, "absolute capability_manifest"},
		{"total timeout", func(p *RenditionProfileConfig) { p.Runtime.TotalTimeout = Duration(time.Second) }, "zero poll bounds"},
		{"timeout too long", func(p *RenditionProfileConfig) { p.Runtime.RequestTimeout = Duration(10*time.Minute + time.Nanosecond) }, "requires request_timeout"},
		{"transcript bound", func(p *RenditionProfileConfig) { p.MaxTranscriptChars = 1 }, "max_transcript_chars is only supported for ASR"},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := valid()
			p := c.RenditionProfiles["primary"]
			test.mutate(&p)
			c.RenditionProfiles["primary"] = p
			require.ErrorContains(t, c.Validate(), test.want)
		})
	}
	t.Run("authorization window timeout", func(t *testing.T) {
		c := valid()
		c.RenditionProfiles["primary"].Runtime.RequestTimeout = Duration(10 * time.Minute)
		require.NoError(t, c.Validate())
	})
	t.Run("Docling manifest", func(t *testing.T) {
		c := validRenditionRuntimeConfig(t)
		c.RenditionProfiles["primary"].Runtime.CapabilityManifest = filepath.Join(t.TempDir(), "mistral.json")
		require.ErrorContains(t, c.Validate(), "only supported for Mistral")
	})
	t.Run("relative manifest loads from config root", func(t *testing.T) {
		root := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(root, "config.toml"), []byte("[rendition_profiles.ocr.runtime]\ncapability_manifest = 'manifests/mistral.json'\n"), 0600))
		c, err := Load(root)
		require.NoError(t, err)
		require.Equal(t, filepath.Join(root, "manifests", "mistral.json"), c.RenditionProfiles["ocr"].Runtime.CapabilityManifest)
	})
}

func TestVisionRuntimeConfig(t *testing.T) {
	profile := validRenditionRuntimeConfig(t).RenditionProfiles["primary"]
	profile.AdapterContract = vision.AdapterContract
	profile.Model = "synthetic-vision"
	profile.RequestedArtifacts = []string{string(document.EvidenceArtifactStructured)}
	profile.DiscloseFilename = false
	profile.MaxResponseBytes = 1 << 20
	profile.Runtime.TotalTimeout = 0
	profile.Runtime.PollInterval = 0
	profile.Runtime.MaxPollAttempts = 0
	profile.Runtime.RequestTimeout = Duration(10 * time.Minute)
	cfg := validRenditionRuntimeConfig(t)
	descriptor, err := vision.Descriptor(vision.ProviderID, profile.Model, document.RenditionTrustOperatorNetwork)
	require.NoError(t, err)
	profile.DescriptorID, profile.DescriptorFingerprint = descriptor.ID, descriptor.Fingerprint
	cfg.RenditionProfiles["primary"] = profile
	processingProfile := cfg.ProcessingProfiles["archive"]
	processingProfile.RetainSanitizedMarkdown = false
	processingProfile.Embeddings = nil
	cfg.ProcessingProfiles["archive"] = processingProfile
	require.NoError(t, cfg.Validate())

	t.Run("understanding task with photo adapter", func(t *testing.T) {
		mismatch := cfg
		mismatch.RenditionProfiles = map[string]RenditionProfileConfig{"primary": profile}
		understanding, err := vision.Descriptor(vision.UnderstandingProviderID, profile.Model, document.RenditionTrustOperatorNetwork)
		require.NoError(t, err)
		photo := mismatch.RenditionProfiles["primary"]
		photo.DescriptorID, photo.DescriptorFingerprint = understanding.ID, understanding.Fingerprint
		mismatch.RenditionProfiles["primary"] = photo
		require.ErrorContains(t, mismatch.Validate(), "image understanding requires its own task and adapter")
	})
	t.Run("photo task with understanding adapter", func(t *testing.T) {
		mismatch := cfg
		understanding := profile
		understanding.AdapterContract = vision.UnderstandingAdapterContract
		mismatch.RenditionProfiles = map[string]RenditionProfileConfig{"primary": understanding}
		require.ErrorContains(t, mismatch.Validate(), "image understanding requires its own task and adapter")
	})

	t.Run("unrecognized task", func(t *testing.T) {
		unknown := profile
		unknown.DescriptorID = "unrecognized-task"
		require.ErrorIs(t, validateRenditionRuntimeConfig(unknown, "vision"), vision.ErrUnknownTask)
	})

	t.Run("model on another adapter", func(t *testing.T) {
		other := validRenditionRuntimeConfig(t)
		docling := other.RenditionProfiles["primary"]
		docling.Model = "synthetic-vision"
		other.RenditionProfiles["primary"] = docling
		require.ErrorContains(t, other.Validate(), "model is only supported for "+vision.AdapterContract)
	})

	for _, tc := range []struct {
		name      string
		change    func(*RenditionProfileConfig)
		wantError string
	}{
		{name: "zero timeout", change: func(p *RenditionProfileConfig) { p.Runtime.RequestTimeout = 0 }, wantError: "request_timeout"},
		{name: "excessive timeout", change: func(p *RenditionProfileConfig) { p.Runtime.RequestTimeout = Duration(11 * time.Minute) }, wantError: "request_timeout"},
		{name: "filename disclosure", change: func(p *RenditionProfileConfig) { p.DiscloseFilename = true }, wantError: "vision requires a withheld filename"},
		{name: "excessive response", change: func(p *RenditionProfileConfig) { p.MaxResponseBytes = 1<<20 + 1 }, wantError: "at most 1 MiB response"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			current := profile
			runtime := *profile.Runtime
			current.Runtime = &runtime
			tc.change(&current)
			err := validateRenditionRuntimeConfig(current, "vision")
			require.ErrorContains(t, err, tc.wantError)
		})
	}
}

func TestWatchProcessingProfileValidation(t *testing.T) {
	cfg := validProcessingConfig()
	cfg.Watches = []WatchConfig{{Name: "inbox", Source: t.TempDir(), Destination: "/inbox",
		SettleTime: Duration(time.Second), ScanInterval: Duration(time.Second), Profile: "archive"}}
	require.NoError(t, cfg.Validate())
	cfg.Watches[0].Profile = "missing"
	require.ErrorContains(t, cfg.Validate(), "not defined")
	cfg.Watches[0].Profile = "archive"
	profile := cfg.ProcessingProfiles["archive"]
	profile.Rendition, profile.Embeddings = "", nil
	profile.RetainSanitizedMarkdown = false
	cfg.ProcessingProfiles["archive"] = profile
	require.ErrorContains(t, cfg.Validate(), "requires an original-document rendition")
	profile.Rendition = "primary"
	cfg.ProcessingProfiles["archive"] = profile
	rendition := cfg.RenditionProfiles["primary"]
	rendition.AdapterContract = document.VisionAdapterContract
	cfg.RenditionProfiles["primary"] = rendition
	require.ErrorContains(t, cfg.Validate(), "requires an original-document rendition")
}

func TestWatchProcessingProfileMapValidation(t *testing.T) {
	for _, tc := range []struct {
		name, shorthand string
		routes          map[string]string
		want            string
	}{
		{name: "mapped", routes: map[string]string{"document": "archive", "audio_video": "archive"}},
		{name: "deterministic errors", routes: map[string]string{"aaa": "archive", "bbb": "archive", "ccc": "archive", "ddd": "archive", "eee": "archive", "fff": "archive", "ggg": "archive", "hhh": "archive", "iii": "archive", "jjj": "archive"}, want: `unknown media family "aaa"`},
		{name: "exclusive", shorthand: "archive", routes: map[string]string{"document": "archive"}, want: "mutually exclusive"},
		{name: "empty map exclusive", shorthand: "archive", routes: map[string]string{}, want: "mutually exclusive"},
		{name: "empty", routes: map[string]string{"document": ""}, want: "not defined"},
		{name: "undefined", routes: map[string]string{"document": "missing"}, want: "not defined"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := validProcessingConfig()
			cfg.Watches = []WatchConfig{{Name: "inbox", Source: t.TempDir(), Destination: "/inbox", SettleTime: Duration(time.Second), ScanInterval: Duration(time.Second), Profile: tc.shorthand, Profiles: tc.routes}}
			if tc.want == "" {
				require.NoError(t, cfg.Validate())
			} else {
				require.ErrorContains(t, cfg.Validate(), tc.want)
			}
		})
	}
}

func TestWatchProcessingProfileFor(t *testing.T) {
	watch := WatchConfig{Profiles: map[string]string{"document": "docling", "audio_video": "asr"}}
	for _, tc := range []struct{ mime, name, want string }{
		{"application/pdf", "report.pdf", "docling"},
		{"audio/wav", "memo.wav", "asr"},
		{"text/plain", "notes.txt", ""},
	} {
		assert.Equal(t, tc.want, watch.ProcessingProfileFor(tc.mime, tc.name))
	}
	shorthand := WatchConfig{Profile: "all"}
	assert.Equal(t, "all", shorthand.ProcessingProfileFor("application/pdf", "report.pdf"))
}

func TestDoclingASRVideoRuntime(t *testing.T) {
	for _, contract := range []string{DoclingASRVideoAdapterContract, DoclingASRQuickTimeAdapterContract} {
		t.Run(contract, func(t *testing.T) {
			cfg := validRenditionRuntimeConfig(t)
			profile := cfg.RenditionProfiles["primary"]
			profile.AdapterContract = contract
			cfg.RenditionProfiles["primary"] = profile
			require.NoError(t, cfg.Validate())
			profile.MaxTranscriptChars = 0
			cfg.RenditionProfiles["primary"] = profile
			require.ErrorContains(t, cfg.Validate(), "max_transcript_chars")
		})
	}
}

func TestNamedAPIKeysUnavailableAndPublicOrigin(t *testing.T) {
	clearServerEnvironment(t)
	root := privateSecretDir(t)
	require.NoError(t, os.WriteFile(filepath.Join(root, "config.toml"), []byte("[[server.clients]]\nname='missing'\napi_key_file='absent.key'\n[[server.clients]]\nname='unset'\napi_key_env='DOCBANK_TEST_UNSET'\n"), 0o600))
	cfg, err := Load(root)
	require.NoError(t, err)
	require.NoError(t, cfg.Validate())
	unavailable, err := cfg.ResolveClientKeys(root)
	require.NoError(t, err)
	assert.Equal(t, []string{"missing", "unset"}, unavailable)
	assert.Empty(t, cfg.Server.ClientName("anything"))
	writePrivateSecret(t, filepath.Join(root, "absent.key"), "short")
	cfg.Web.PublicOrigin = "https://example.test"
	_, err = cfg.ResolveClientKeys(root)
	require.ErrorContains(t, err, "at least 32")
	require.NoError(t, os.WriteFile(filepath.Join(root, "absent.key"), []byte("invalid key"), 0o600))
	_, err = cfg.ResolveClientKeys(root)
	require.ErrorContains(t, err, "1-4096")
}
