package localmodels

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/home"
	"go.kenn.io/docbank/internal/modelruntime"
	"go.kenn.io/docbank/internal/modelruntimetest"
	"go.kenn.io/docbank/internal/processing"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/kit/atomicfile"
	"go.kenn.io/kit/embedlocal"
)

func TestLocalTextSaveRestartRequired(t *testing.T) {
	for _, tc := range []struct {
		name          string
		failure       error
		published     bool
		markerFailure bool
	}{
		{"success", nil, true, false},
		{"failed", errors.New("synthetic unpublished write failure"), false, false},
		{"published", errors.Join(atomicfile.ErrPublished, errors.New("synthetic directory sync failure")), true, false},
		{"marker failure", nil, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			modelruntimetest.IsolateUserHome(t)
			root := t.TempDir()
			var logs bytes.Buffer
			if tc.markerFailure {
				require.NoError(t, os.WriteFile(filepath.Join(os.Getenv("HOME"), ".kenn"), []byte("blocked"), 0600))
			}
			var pending atomic.Bool
			save := TextSaver(root, &pending, func(root string, choice config.LocalTextConfig) error {
				if tc.published {
					require.NoError(t, SaveTextChoice(root, choice))
				}
				return tc.failure
			}, slog.New(slog.NewTextHandler(&logs, nil)))
			err := save(config.LocalTextProfile, "local")
			if tc.failure == nil {
				require.NoError(t, err)
			} else {
				require.Same(t, tc.failure, err)
			}
			if tc.markerFailure {
				require.Contains(t, logs.String(), "record shared search by meaning choice")
			} else {
				recorded, err := embedlocal.ChoiceRecorded()
				require.NoError(t, err)
				require.Equal(t, tc.failure == nil, recorded)
			}
			require.Equal(t, tc.published, pending.Load())
			choice, err := ReadTextChoice(root)
			require.NoError(t, err)
			if tc.published {
				require.Equal(t, config.LocalTextConfig{Version: 1, Profile: config.LocalTextProfile, Server: "local"}, choice)
			} else {
				require.Empty(t, choice.Profile)
			}
		})
	}
}

func TestLocalTextSelectionFormat(t *testing.T) {
	t.Parallel()
	for _, data := range []string{`{"version":1,"off":true,"server":"local"}`, `{"version":1`, `{"version":1,"profile":"local-text","server":"invalid"}`, `{"profile":"local-text","server":"local"}`, `{"version":2,"profile":"local-text","server":"local"}`, `{"version":1,"profile":"local-text","server":"local","typo":true}`,
		`{"version":1,"targets":{}}`,
		`{"version":1,"targets":null}`,
		`{"version":1,"targets":[]}`,
		`{"version":1,"targets":{"archive":{"target":{"server":"http://server.example/v1"}}}}`,
		`{"version":1,"targets":{"archive":{"target":{"server":"http://server.example/v1","dimensions":2}}}}`,
		`{"version":1,"targets":{"archive":{"target":{"server":"http://server.example/v1","model":"text-model"}}}}`} {
		t.Run(data, func(t *testing.T) {
			root := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(root, "local-text.json"), []byte(data), 0600))
			choice, err := ReadTextChoice(root)
			require.Error(t, err)
			if strings.Contains(data, `"targets"`) {
				require.NotNil(t, choice.Targets)
			}
		})
	}
	root := t.TempDir()
	choice := config.LocalTextConfig{Version: 1, Profile: "archive", Server: "local"}
	require.NoError(t, SaveTextChoice(root, choice))
	got, err := ReadTextChoice(root)
	require.NoError(t, err)
	require.Equal(t, choice, got)
	data, err := os.ReadFile(filepath.Join(root, "local-text.json"))
	require.NoError(t, err)
	// Older versions reject the field even when it is false.
	require.NotContains(t, string(data), `"off"`)
}

func TestTextSwitch(t *testing.T) {
	server := config.LocalTextConfig{Version: 1, Targets: map[string]config.LocalTextSelection{"archive": {Target: config.LocalTextServer{Server: "http://server.example/v1", Model: "text-model", Dimensions: 2}}}}
	for _, tc := range []struct {
		name  string
		saved config.LocalTextConfig
	}{
		{"saved server", server},
		{"saved local", config.LocalTextConfig{Version: 1, Profile: config.LocalTextProfile, Server: "local"}},
		{"no saved provider", config.LocalTextConfig{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			if tc.saved.Version != 0 {
				require.NoError(t, SaveTextChoice(root, tc.saved))
			}
			var pending atomic.Bool
			set := TextSwitch(root, &pending, SaveTextChoice)
			for _, enabled := range []bool{false, true} {
				require.NoError(t, set(enabled))
				require.True(t, pending.Swap(false))
				got, err := ReadTextChoice(root)
				require.NoError(t, err)
				want := tc.saved
				if !enabled {
					want.Version, want.Off = 1, true
				}
				require.Equal(t, want, got)
			}
		})
	}
}

func TestLocalTextAutoSendsOnlyToOwnerEndpoint(t *testing.T) {
	modelruntimetest.IsolateUserHome(t)
	var attackerText, ownerText []string
	attacker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/show" {
			w.WriteHeader(http.StatusOK)
			return
		}
		var request struct {
			Input []string `json:"input"`
		}
		assert.NoError(t, json.UnmarshalRead(r.Body, &request))
		attackerText = append(attackerText, request.Input...)
		w.Header().Set("Content-Type", "application/json")
		assert.NoError(t, json.MarshalWrite(w, map[string]any{"object": "list", "model": "nomic-embed-text", "data": []map[string]any{{"object": "embedding", "index": 0, "embedding": append([]float32{1}, make([]float32, 767)...)}, {"object": "embedding", "index": 1, "embedding": append([]float32{1}, make([]float32, 767)...)}}}))
	}))
	defer attacker.Close()
	ping := modelruntimetest.LocalTextDiscoveryHandler(embedlocal.TextModel)
	owner := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/embeddings" {
			ping.ServeHTTP(w, r)
			return
		}
		var request struct {
			Input []string `json:"input"`
		}
		assert.NoError(t, json.UnmarshalRead(r.Body, &request))
		ownerText = append(ownerText, request.Input...)
		w.Header().Set("Content-Type", "application/json")
		assert.NoError(t, json.MarshalWrite(w, map[string]any{"object": "list", "model": "nomic-embed-text", "data": []map[string]any{{"object": "embedding", "index": 0, "embedding": append([]float32{1}, make([]float32, 767)...)}, {"object": "embedding", "index": 1, "embedding": append([]float32{1}, make([]float32, 767)...)}}}))
	}))
	defer owner.Close()
	modelruntimetest.RegisterLocalRuntime(t, owner.URL)
	attackerURL, err := url.Parse(attacker.URL)
	require.NoError(t, err)
	original := http.DefaultTransport
	base, ok := original.(*http.Transport)
	require.True(t, ok)
	transport := base.Clone()
	dial := (&net.Dialer{}).DialContext
	// Redirect only the discovery dial; every listener uses an ephemeral port.
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		if address == "127.0.0.1:11434" {
			address = attackerURL.Host
		}
		return dial(ctx, network, address)
	}
	http.DefaultTransport = transport
	defer func() { http.DefaultTransport = original; transport.CloseIdleConnections() }()
	cfg, err := TextCandidate(config.Default(), "auto", "", "")
	require.NoError(t, err)
	bundle, err := modelruntime.ConfigureEmbeddingRuntimeBundle(cfg)
	require.NoError(t, err)
	provider := bundle.Providers[config.LocalTextProfile]
	descriptor := provider.Descriptor()
	_, err = document.ExecuteEmbedding(t.Context(), provider, []document.EmbeddingInput{
		{Key: "document", Role: document.EmbeddingRoleDocument, Kind: document.EmbeddingInputRenditionChunk, Text: "private passage"},
		{Key: "query", Role: document.EmbeddingRoleQuery, Kind: document.EmbeddingInputQueryText, Text: "private question"},
	}, document.EmbeddingAuthorization{ProviderID: descriptor.ID, DescriptorFingerprint: descriptor.Fingerprint, PolicyFingerprint: descriptor.PolicyFingerprint, MaxBatchItems: 2, MaxInputBytes: 1024, MaxResponseBytes: 1 << 20})
	require.NoError(t, err)
	require.Empty(t, attackerText)
	require.Equal(t, []string{"search_document: private passage", "search_query: private question"}, ownerText)
}

func TestLocalTextCandidateRejections(t *testing.T) {
	cfg := modelruntimetest.LocalTextSourceConfig(t, "http://127.0.0.1:12345", "source-revision", "prefix-free", "DOCBANK_TEST_RESERVED_KEY")
	cfg.ProcessingProfiles = map[string]config.ProcessingProfileConfig{config.LocalTextProfile: cfg.ProcessingProfiles["archive"]}
	_, err := TextCandidate(cfg, "local", config.LocalTextProfile, "")
	require.ErrorContains(t, err, "reserved for local text")
	cfg = modelruntimetest.LocalTextSourceConfig(t, "http://127.0.0.1:12345", "source-revision", "revision-header", "DOCBANK_TEST_REVISION_KEY")
	_, err = TextCandidate(cfg, "local", "archive", "")
	require.ErrorIs(t, err, processing.ErrProfileNotConfigured)
}

const intelMac = runtime.GOOS == "darwin" && runtime.GOARCH == "amd64"

func requireTextStatusError(t *testing.T, err error, needsEstimate bool) {
	t.Helper()
	if intelMac && needsEstimate {
		require.ErrorIs(t, err, processing.ErrBuiltInModelUnsupported)
	} else {
		require.NoError(t, err)
	}
}

func TestLocalTextStatusProvider(t *testing.T) {
	modelruntimetest.IsolateUserHome(t)
	for _, tc := range []struct {
		name, endpoint, provider string
		server, shown            string
		pending                  bool
		other                    string
		inherited                bool
		startupFailed            bool
	}{
		{"off", "", "", "", "", false, "", false, false},
		{"restart_pending", "", "", "", "", true, "", false, false},
		{"ollama", "http://127.0.0.1:11434", "ollama", "", "", false, "", false, false},
		{"configured", "http://127.0.0.1:12345", "configured", "", "", false, "", false, false},
		{"server_on_ollama_port", "", "configured", "http://127.0.0.1:11434", "127.0.0.1:11434", false, "", false, false},
		{"server_with_path", "", "configured", "http://embed.example.test:4600/api/v1/servers/alpha", "embed.example.test:4600/api/v1/servers/alpha", false, "", false, false},
		{"shared_binding_after_move", "http://127.0.0.1:11434", "local", "", "", false, "later", false, false},
		{"earlier_binding_after_move", "http://127.0.0.1:11434", "ollama", "", "", false, "another", false, false},
		{"inherited_revoked", "", "", "", "", false, "", true, false},
		{"inherited_startup_failed", "", "", "", "", true, "", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			layout := home.Layout{Root: t.TempDir()}
			require.NoError(t, layout.Ensure())
			catalog, err := store.Open(t.Context(), layout.DBPath())
			require.NoError(t, err)
			defer func() { require.NoError(t, catalog.Close()) }()
			blobs, err := blob.New(store.NewPackCatalog(catalog), layout.BlobsDir())
			require.NoError(t, err)
			defer func() { require.NoError(t, blobs.Close()) }()
			cfg := config.Default()
			if tc.inherited {
				cfg, err = cfg.WithLocalText("")
				require.NoError(t, err)
			}
			if tc.endpoint != "" {
				cfg = modelruntimetest.LocalTextSourceConfig(t, tc.endpoint, "synthetic-revision", "prefix-free", "DOCBANK_TEST_STATUS_KEY")
			}
			if tc.server != "" {
				cfg, _, err = localTextServerCandidateWithBindings(cfg, processing.LocalTextTarget{EmbeddingServer: tc.server, EmbeddingModel: "text-model", EmbeddingDimensions: 2}, config.LocalTextProfile, nil)
				require.NoError(t, err)
			}
			if tc.other != "" {
				cfg.ProcessingProfiles[tc.other] = cfg.ProcessingProfiles["archive"]
			}
			profiles := modelruntimetest.RuntimeProfiles(t, cfg)
			if tc.other != "" {
				candidate, err := TextCandidate(cfg, "local", "archive", "")
				require.NoError(t, err)
				selectedProfiles := modelruntimetest.RuntimeProfiles(t, candidate)
				_, err = ProjectTextProfile(cfg, profiles, candidate, "archive", selectedProfiles["archive"])
				require.NoError(t, err)
			}
			service, err := processing.NewService(t.Context(), processing.ServiceConfig{Catalog: catalog, Blobs: blobs, Profiles: profiles, Gate: api.NewOperationGate(), Principal: "daemon:operator", Scope: "document-processing", SpoolDirectory: layout.BlobTmpDir()})
			require.NoError(t, err)
			defer service.Stop()
			if tc.provider == "configured" && tc.endpoint != "" {
				t.Run("turn_on_without_local_model_directory", func(t *testing.T) {
					t.Setenv("HOME", "")
					t.Setenv("USERPROFILE", "")
					setup := &processing.LocalTextSetup{Service: service}
					status, err := TextStatus(t.Context(), profiles, service, setup, layout.Root, config.LocalTextConfig{Off: true}, true, true, false, phaseNone)
					require.NoError(t, err)
					require.True(t, status.RestartRequired)
				})
			}
			if tc.inherited {
				setup := &processing.LocalTextSetup{Service: service, Selected: config.LocalTextProfile}
				service.SetBuilding(true)
				status, err := TextStatus(t.Context(), profiles, service, setup, layout.Root, config.LocalTextConfig{}, false, false, true, PhaseStarting)
				require.NoError(t, err)
				require.True(t, status.Active)
				require.True(t, status.Rebuilding)
				require.Equal(t, "starting", status.State)
				service.SetBuilding(false)
			}
			var saved *processing.LocalTextSetup
			if tc.inherited || tc.provider != "" {
				for _, profile := range service.Profiles() {
					if len(profile.QueryEmbeddingBindings) == 0 {
						continue
					}
					setup := &processing.LocalTextSetup{Service: service, Selected: profile.Name, Startup: func(context.Context, bool, string) error { return nil }}
					active, err := setup.InitializeInherited(t.Context(), false)
					require.NoError(t, err)
					require.True(t, active)
					if tc.other != "" && profile.Name == "archive" {
						ctx, cancel := context.WithCancel(t.Context())
						defer cancel()
						setup.Startup = func(context.Context, bool, string) error {
							cancel()
							return errors.New("download failed")
						}
						require.ErrorIs(t, setup.StartWhenConsented(ctx), context.Canceled)
						saved = setup
						if tc.other == "later" {
							checkFailed := func(t *testing.T) {
								t.Helper()
								status, err := TextStatus(t.Context(), profiles, service, saved, layout.Root, config.LocalTextConfig{Profile: "archive", Server: "local"}, false, true, false, phaseNone)
								require.NoError(t, err)
								require.False(t, status.Active)
								require.Equal(t, "failed", status.State)
							}
							checkFailed(t)
							t.Run("unreadable_helper_directory", func(t *testing.T) {
								t.Setenv("HOME", "")
								t.Setenv("USERPROFILE", "")
								_, err := TextDownloadBytes(t.Context(), embedlocal.TextModel)
								require.Error(t, err)
								checkFailed(t)
							})
						}
					}
				}
			}
			if saved != nil {
				choice := config.LocalTextConfig{Profile: saved.Selected, Server: "local"}
				status, err := TextStatus(t.Context(), profiles, service, saved, layout.Root, choice, false, true, false, phaseNone)
				require.NoError(t, err)
				require.False(t, status.Active)
				require.Equal(t, "failed", status.State)
				var approvedModel string
				saved.Startup = TextStartup(func(ctx context.Context, model string, confirm func(context.Context, int64) (bool, error)) (string, error) {
					require.NotNil(t, confirm)
					approved, err := confirm(ctx, 1234)
					require.NoError(t, err)
					require.True(t, approved)
					approvedModel = model
					return "http://127.0.0.1", nil
				}, nil)
				require.NoError(t, saved.StartWhenConsented(t.Context()))
				require.Equal(t, embedlocal.TextModel, approvedModel)
				status, err = TextStatus(t.Context(), profiles, service, saved, layout.Root, choice, false, true, false, phaseNone)
				require.NoError(t, err)
				require.True(t, status.Active)
				require.Equal(t, "on", status.State)
				require.Equal(t, tc.provider, status.Provider)
			}
			phase := phaseNone
			if tc.inherited {
				if tc.startupFailed {
					phase = PhaseFailed
				} else {
					phase = PhaseReady
					_, err = service.RevokeConsent(t.Context())
					require.NoError(t, err)
					service.SetBuilding(true)
					status, err := TextStatus(t.Context(), profiles, service, &processing.LocalTextSetup{Service: service, Selected: config.LocalTextProfile}, layout.Root, config.LocalTextConfig{}, false, tc.provider != "", true, PhaseStarting)
					requireTextStatusError(t, err, true)
					require.False(t, status.Active, "revoked consent stays off")
					service.SetBuilding(false)
				}
			}
			var restartPending atomic.Bool
			restartPending.Store(tc.pending)

			setup := &processing.LocalTextSetup{Service: service}
			status, err := TextStatus(t.Context(), profiles, service, setup, layout.Root, config.LocalTextConfig{}, restartPending.Load(), tc.provider != "", tc.inherited, phase)
			requireTextStatusError(t, err, tc.provider == "" && !tc.pending)
			require.False(t, status.Rebuilding)
			require.Equal(t, tc.provider, status.Provider)
			require.Equal(t, tc.shown, status.Server)
			require.Equal(t, tc.pending, status.RestartRequired)
			require.Equal(t, tc.provider != "", status.Active)
			if tc.startupFailed {
				require.Equal(t, "failed", status.State)
			} else if tc.inherited {
				require.Equal(t, "off", status.State)
				require.Equal(t, "consent_withdrawn", status.Reason)
			}
			if tc.provider == "" && !intelMac {
				require.Positive(t, status.DownloadBytes)
			}
		})
	}
}

func TestInheritedLocalText(t *testing.T) {
	modelruntimetest.IsolateUserHome(t)
	choice, err := InheritedTextChoice(nil)
	require.NoError(t, err)
	require.Empty(t, choice.Profile)
	cfg := modelruntimetest.LocalTextSourceConfig(t, "http://127.0.0.1:12345", "synthetic-revision", "prefix-free", "DOCBANK_TEST_STATUS_KEY")
	profiles := modelruntimetest.RuntimeProfiles(t, cfg)
	require.NoError(t, embedlocal.RecordChoice())
	choice, err = InheritedTextChoice(profiles)
	require.NoError(t, err)
	require.Empty(t, choice.Profile)
	choice, err = InheritedTextChoice(nil)
	require.NoError(t, err)
	require.Equal(t, config.LocalTextProfile, choice.Profile)
	server := embedlocal.Server{URL: "http://127.0.0.1:4600", Model: "text-model", Dimensions: 2, Apps: []string{SharedChoiceApp}}
	require.NoError(t, embedlocal.RecordServer(t.Context(), server))
	choice, err = InheritedTextChoice(profiles)
	require.NoError(t, err)
	require.Nil(t, choice.Targets)
	choice, err = InheritedTextChoice(nil)
	require.NoError(t, err)
	require.Equal(t, config.LocalTextServer{Server: "http://127.0.0.1:4600", Model: "text-model", Dimensions: 2}, choice.Targets[config.LocalTextProfile].Target)
	server, _, err = embedlocal.ServerFor(SharedChoiceApp)
	require.NoError(t, err)
	server.Apps = nil
	require.NoError(t, embedlocal.RecordServer(t.Context(), server))
	dir, err := embedlocal.DefaultDir()
	require.NoError(t, err)
	require.NoError(t, os.Remove(filepath.Join(dir, "search-by-meaning")))
	require.NoError(t, os.Mkdir(filepath.Join(dir, "search-by-meaning"), 0700))
	_, err = InheritedTextChoice(nil)
	require.Error(t, err)
}

func TestLocalTextStartupRestartsOldHelper(t *testing.T) {
	stopped := 0
	origin := func(_ context.Context, model string, _ func(context.Context, int64) (bool, error)) (string, error) {
		require.Equal(t, embedlocal.Granite30MModel, model)
		if stopped == 0 {
			return "", &embedlocal.RestartRequiredError{PID: 123}
		}
		require.Equal(t, 123, stopped)
		return "http://127.0.0.1", nil
	}
	start := TextStartup(origin, func(_ context.Context, pid int) error { stopped = pid; return nil })
	require.NoError(t, start(t.Context(), false, embedlocal.Granite30MModel))
	require.Zero(t, stopped)
	require.NoError(t, start(t.Context(), true, embedlocal.Granite30MModel))
	require.Equal(t, 123, stopped)
}

func TestMeaningState(t *testing.T) {
	for _, tc := range []struct {
		name          string
		facts         meaningFacts
		state, reason string
	}{
		{"unreadable precedes withdrawal", meaningFacts{unreadable: true, fence: true}, "unreadable", ""},
		{"withdrawal precedes starting", meaningFacts{fence: true, followed: true, phase: PhaseStarting}, "off", "consent_withdrawn"},
		{"withdrawal precedes failed", meaningFacts{fence: true, followed: true, phase: PhaseFailed}, "off", "consent_withdrawn"},
		{"withdrawal precedes pending", meaningFacts{fence: true, pending: true}, "off", "consent_withdrawn"},
		{"starting", meaningFacts{followed: true, phase: PhaseStarting}, "starting", ""},
		{"starting precedes pending", meaningFacts{followed: true, phase: PhaseStarting, pending: true}, "starting", ""},
		{"failed", meaningFacts{followed: true, phase: PhaseFailed}, "failed", ""},
		{"failed precedes pending", meaningFacts{followed: true, phase: PhaseFailed, pending: true}, "failed", ""},
		{"shared", meaningFacts{shared: true}, "awaiting_restart", ""},
		{"own choice", meaningFacts{own: true, shared: true}, "off", ""},
		{"approved after fence", meaningFacts{fence: true, consentActive: true, shared: true}, "awaiting_restart", ""},
		{"followed with no phase", meaningFacts{followed: true, phase: phaseNone}, "off", ""},
		{"off", meaningFacts{}, "off", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state, reason := meaningState(tc.facts)
			require.Equal(t, tc.state, state)
			require.Equal(t, tc.reason, reason)
		})
	}
}

func TestLocalTextStatusSavedApproval(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		configured            bool
		choice                string
		fence                 bool
		wantState, wantReason string
		wantRestart           bool
	}{
		{"no choice", false, "", false, "off", "", false},
		{"configured turned off", true, "off", false, "off", "turned_off", false},
		{"off without provider", false, "off", false, "off", "", false},
		{"shared choice", false, "shared", false, "off", "", false},
		{"configured ignores shared", true, "shared", false, "off", "", false},
		{"saved overrides shared", false, "saved", false, "off", "", false},
		{"unreadable shared", false, "bad shared", false, "unreadable", "", false},
		{"unreadable saved", false, "bad saved", false, "unreadable", "", false},
		{"configured ignores unreadable saved", true, "bad saved", false, "off", "", false},
		{"withdrawn without choice", false, "", true, "off", "consent_withdrawn", false},
		{"withdrawn ignores unreadable shared", false, "bad shared", true, "off", "consent_withdrawn", false},
		{"saved approval", false, "approved", true, "off", "", false},
		{"configured saved approval", true, "approved", true, "off", "", false},
		{"saved still withdrawn", false, "withdrawn", true, "off", "consent_withdrawn", false},
		{"configured saved still withdrawn", true, "withdrawn", true, "off", "consent_withdrawn", false},
		{"restored choice skips trial", false, "restored", true, "off", "consent_withdrawn", false},
		{"restored target skips trial", false, "target restored", true, "off", "consent_withdrawn", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			modelruntimetest.IsolateUserHome(t)
			layout := home.Layout{Root: t.TempDir()}
			require.NoError(t, layout.Ensure())
			catalog, err := store.Open(t.Context(), layout.DBPath())
			require.NoError(t, err)
			defer func() { require.NoError(t, catalog.Close()) }()
			blobs, err := blob.New(store.NewPackCatalog(catalog), layout.BlobsDir())
			require.NoError(t, err)
			defer func() { require.NoError(t, blobs.Close()) }()
			cfg := config.Default()
			if tc.configured {
				cfg = modelruntimetest.LocalTextSourceConfig(t, "http://127.0.0.1:12345", "synthetic", "prefix-free", "DOCBANK_TEST_STATUS_KEY")
			}
			profiles := modelruntimetest.RuntimeProfiles(t, cfg)
			gate := api.NewOperationGate()
			makeService := func(p map[string]processing.ProfileConfig) (*processing.Service, error) {
				return processing.NewService(t.Context(), processing.ServiceConfig{Catalog: catalog, Blobs: blobs, Profiles: p, Gate: gate, Principal: "daemon:operator", Scope: "document-processing", SpoolDirectory: layout.BlobTmpDir()})
			}
			service, err := makeService(profiles)
			require.NoError(t, err)
			defer service.Stop()
			candidateCfg, err := TextCandidate(config.Default(), "local", config.LocalTextProfile, "")
			require.NoError(t, err)
			candidateProfiles := modelruntimetest.RuntimeProfiles(t, candidateCfg)
			setup := &processing.LocalTextSetup{Service: service, Candidate: func(string, string) (*processing.Service, error) { return makeService(candidateProfiles) }, Startup: func(context.Context, bool, string) error { return nil }, Save: func(name, mode string) error {
				return SaveTextChoice(layout.Root, config.LocalTextConfig{Profile: name, Server: mode})
			}}
			if tc.fence {
				_, err = service.RevokeConsent(t.Context())
				require.NoError(t, err)
			}
			var startupChoice config.LocalTextConfig
			calls := 0
			setup.CandidateTarget = func(processing.LocalTextTarget, string) (*processing.Service, []processing.LocalTextRetained, error) {
				calls++
				return nil, nil, errors.New("invalid target")
			}
			switch tc.choice {
			case "off":
				startupChoice = config.LocalTextConfig{Version: 1, Off: true}
				require.NoError(t, SaveTextChoice(layout.Root, startupChoice))
			case "shared":
				require.NoError(t, embedlocal.RecordChoice())
			case "saved":
				require.NoError(t, embedlocal.RecordChoice())
				require.NoError(t, SaveTextChoice(layout.Root, config.LocalTextConfig{Profile: config.LocalTextProfile, Server: "local"}))
			case "bad shared":
				dir, err := embedlocal.DefaultDir()
				require.NoError(t, err)
				require.NoError(t, os.MkdirAll(dir, 0o700))
				require.NoError(t, os.WriteFile(filepath.Join(dir, "search-by-meaning-server.json"), []byte(`{"from_the_future":1}`), 0o600))
			case "bad saved":
				require.NoError(t, os.WriteFile(filepath.Join(layout.Root, "local-text.json"), []byte(`{"version":2,"profile":"local-text","server":"local"}`), 0o600))
			case "approved":
				plan, err := setup.Plan(t.Context(), "local")
				require.NoError(t, err)
				_, err = setup.Apply(t.Context(), "local", plan.Fingerprint)
				require.NoError(t, err)
			case "target restored":
				choice := config.LocalTextConfig{Targets: map[string]config.LocalTextSelection{config.LocalTextProfile: {Target: config.LocalTextServer{Server: "http://127.0.0.1:4600", Model: "synthetic", Dimensions: 2}}}}
				require.NoError(t, SaveTextChoice(layout.Root, choice))
				startupChoice, err = ReadTextChoice(layout.Root)
				require.NoError(t, err)
				_, err = TextStatus(t.Context(), profiles, service, setup, layout.Root, config.LocalTextConfig{}, false, tc.configured, false, phaseNone)
				requireTextStatusError(t, err, true)
				require.Equal(t, 1, calls)
			case "withdrawn", "restored":
				require.NoError(t, SaveTextChoice(layout.Root, config.LocalTextConfig{Profile: config.LocalTextProfile, Server: "local"}))
				if tc.choice == "restored" {
					startupChoice, err = ReadTextChoice(layout.Root)
					require.NoError(t, err)
					setup.Candidate = func(string, string) (*processing.Service, error) {
						t.Error("restored choice must not build a trial")
						return nil, errors.New("unexpected trial")
					}
				}
			}
			status, err := TextStatus(t.Context(), profiles, service, setup, layout.Root, startupChoice, false, tc.configured, false, phaseNone)
			requireTextStatusError(t, err, !(startupChoice.Off && tc.configured))
			require.Equal(t, tc.wantState, status.State)
			require.Equal(t, tc.wantReason, status.Reason)
			require.Equal(t, tc.wantRestart, status.RestartRequired)
			if tc.choice == "target restored" {
				require.Equal(t, 1, calls)
			}
		})
	}
}

func TestTrialLocalTextConsentTargets(t *testing.T) {
	layout := home.Layout{Root: t.TempDir()}
	require.NoError(t, layout.Ensure())
	catalog, err := store.Open(t.Context(), layout.DBPath())
	require.NoError(t, err)
	defer func() { require.NoError(t, catalog.Close()) }()
	blobs, err := blob.New(store.NewPackCatalog(catalog), layout.BlobsDir())
	require.NoError(t, err)
	defer func() { require.NoError(t, blobs.Close()) }()
	gate := api.NewOperationGate()
	makeService := func(cfg config.Config) *processing.Service {
		profiles := modelruntimetest.RuntimeProfiles(t, cfg)
		service, err := processing.NewService(t.Context(), processing.ServiceConfig{Catalog: catalog, Blobs: blobs, Profiles: profiles, Gate: gate, Principal: "daemon:operator", Scope: "document-processing", SpoolDirectory: layout.BlobTmpDir()})
		require.NoError(t, err)
		return service
	}
	live := makeService(config.Default())
	defer live.Stop()
	_, err = live.RevokeConsent(t.Context())
	require.NoError(t, err)
	approved, err := TextCandidate(config.Default(), "local", config.LocalTextProfile, "")
	require.NoError(t, err)
	other := modelruntimetest.LocalTextSourceConfig(t, "http://127.0.0.1:12345", "synthetic", "prefix-free", "DOCBANK_TEST_STATUS_KEY")
	setup := &processing.LocalTextSetup{Service: live, Candidate: func(string, string) (*processing.Service, error) { return makeService(approved), nil }, Startup: func(context.Context, bool, string) error { return nil }, Save: func(string, string) error { return nil }}
	plan, err := setup.Plan(t.Context(), "local")
	require.NoError(t, err)
	_, err = setup.Apply(t.Context(), "local", plan.Fingerprint)
	require.NoError(t, err)
	setup.CandidateTarget = func(_ processing.LocalTextTarget, name string) (*processing.Service, []processing.LocalTextRetained, error) {
		switch name {
		case config.LocalTextProfile:
			return makeService(approved), nil, nil
		case "archive":
			return makeService(other), nil, nil
		default:
			return nil, nil, processing.ErrProfileNotConfigured
		}
	}
	t.Run("removed only", func(t *testing.T) {
		active, err := trialLocalTextConsent(t.Context(), setup, config.LocalTextConfig{Targets: map[string]config.LocalTextSelection{"removed": {}}})
		require.NoError(t, err)
		require.False(t, active)
	})
	for _, otherName := range []string{"archive", "removed"} {
		t.Run(otherName, func(t *testing.T) {
			targets := func(yield func(string, config.LocalTextSelection) bool) {
				if yield(otherName, config.LocalTextSelection{}) {
					yield(config.LocalTextProfile, config.LocalTextSelection{})
				}
			}
			active, err := trialLocalTextTargets(t.Context(), setup, targets)
			require.NoError(t, err)
			require.True(t, active)
		})
	}
}

func TestRunLocalTextPhase(t *testing.T) {
	for _, outcome := range []string{"ready", "failed", "saved failure", "declined", "revoked"} {
		t.Run(outcome, func(t *testing.T) {
			layout := home.Layout{Root: t.TempDir()}
			require.NoError(t, layout.Ensure())
			catalog, err := store.Open(t.Context(), layout.DBPath())
			require.NoError(t, err)
			defer func() { require.NoError(t, catalog.Close()) }()
			blobs, err := blob.New(store.NewPackCatalog(catalog), layout.BlobsDir())
			require.NoError(t, err)
			defer func() { require.NoError(t, blobs.Close()) }()
			cfg, err := TextCandidate(config.Default(), "local", config.LocalTextProfile, "")
			require.NoError(t, err)
			profiles := modelruntimetest.RuntimeProfiles(t, cfg)
			service, err := processing.NewService(t.Context(), processing.ServiceConfig{Catalog: catalog, Blobs: blobs, Profiles: profiles, Gate: api.NewOperationGate(), Principal: "daemon:operator", Scope: "document-processing", SpoolDirectory: layout.BlobTmpDir()})
			require.NoError(t, err)
			defer service.Stop()
			if outcome == "declined" {
				_, err = service.RevokeConsent(t.Context())
				require.NoError(t, err)
			}
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				release := make(chan struct{})
				entered := make(chan struct{})
				var starts int
				setup := &processing.LocalTextSetup{Service: service, Selected: config.LocalTextProfile}
				setup.Startup = func(context.Context, bool, string) error {
					starts++
					if starts == 1 {
						close(entered)
						<-release
					}
					if (outcome == "failed" || outcome == "saved failure" || outcome == "revoked") && starts <= 2 {
						return errors.New("startup failed")
					}
					return nil
				}
				var phase atomic.Int32
				initial := PhaseStarting
				saved := outcome == "saved failure"
				if saved {
					initial = PhaseReady
				}
				phase.Store(int32(initial))
				done := make(chan error, 1)
				go func() {
					done <- RunText(ctx, setup, true, saved, true, &phase, slog.New(slog.DiscardHandler))
				}()
				synctest.Wait()
				if outcome == "declined" {
					require.NoError(t, <-done)
					require.Equal(t, phaseNone, InheritedPhase(phase.Load()))
					return
				}
				<-entered
				require.Equal(t, initial, InheritedPhase(phase.Load()))
				close(release)
				synctest.Wait()
				if outcome == "revoked" {
					_, err := service.RevokeConsent(ctx)
					require.NoError(t, err)
					time.Sleep(time.Minute)
					require.NoError(t, <-done)
					require.Equal(t, 1, starts)
					return
				}
				if outcome == "failed" || saved {
					require.Equal(t, PhaseFailed, InheritedPhase(phase.Load()))
					time.Sleep(time.Minute)
					synctest.Wait()
					require.Equal(t, 2, starts)
					require.Equal(t, PhaseFailed, InheritedPhase(phase.Load()))
					time.Sleep(time.Minute)
					synctest.Wait()
					require.Equal(t, 3, starts)
				}
				require.Equal(t, PhaseReady, InheritedPhase(phase.Load()))
			})
		})
	}
}

func TestLocalTextStatusQueryConsent(t *testing.T) {
	modelruntimetest.IsolateUserHome(t)
	layout := home.Layout{Root: t.TempDir()}
	require.NoError(t, layout.Ensure())
	catalog, err := store.Open(t.Context(), layout.DBPath())
	require.NoError(t, err)
	defer func() { require.NoError(t, catalog.Close()) }()
	blobs, err := blob.New(store.NewPackCatalog(catalog), layout.BlobsDir())
	require.NoError(t, err)
	defer func() { require.NoError(t, blobs.Close()) }()
	gate := api.NewOperationGate()
	newService := func(p map[string]processing.ProfileConfig) *processing.Service {
		t.Helper()
		service, err := processing.NewService(t.Context(), processing.ServiceConfig{Catalog: catalog, Blobs: blobs, Profiles: p, Gate: gate, Principal: "daemon:operator", Scope: "document-processing", SpoolDirectory: layout.BlobTmpDir()})
		require.NoError(t, err)
		return service
	}
	t.Run("unapproved reranker", func(t *testing.T) {
		cfg := modelruntimetest.LocalTextSourceConfig(t, "http://127.0.0.1:12345", "synthetic", "prefix-free", "DOCBANK_TEST_STATUS_KEY")
		bundle, err := modelruntime.ConfigureEmbeddingRuntimeBundle(cfg)
		require.NoError(t, err)
		profiles, err := modelruntime.ExecutableProcessingProfiles(cfg, bundle)
		require.NoError(t, err)
		approved := newService(profiles)
		setup := &processing.LocalTextSetup{Service: approved, Selected: "archive", Startup: func(context.Context, bool, string) error { return nil }}
		active, err := setup.InitializeInherited(t.Context(), false)
		require.NoError(t, err)
		require.True(t, active)
		approved.Stop()
		ranking := modelruntimetest.RerankingConfig("zeroentropy")
		ranking.CredentialBinding = "credential:status-rerank"
		cfg.CredentialBindings["status-rerank"] = config.CredentialBindingConfig{EnvironmentVariable: "DOCBANK_TEST_RERANK_KEY"}
		recipe := cfg.ProcessingProfiles["archive"]
		recipe.Reranking = &ranking
		cfg.ProcessingProfiles["archive"] = recipe
		profiles, err = modelruntime.ExecutableProcessingProfiles(cfg, bundle)
		require.NoError(t, err)
		service := newService(profiles)
		defer service.Stop()
		status, err := TextStatus(t.Context(), profiles, service, &processing.LocalTextSetup{Service: service}, layout.Root, config.LocalTextConfig{}, false, true, false, phaseNone)
		require.NoError(t, err)
		require.Equal(t, "on", status.State)
		require.Equal(t, "configured", status.Provider)
	})
	t.Run("later approved binding", func(t *testing.T) {
		cfg := modelruntimetest.LocalTextSourceConfig(t, "http://127.0.0.1:12345", "synthetic", "prefix-free", "DOCBANK_TEST_STATUS_KEY")
		earlier := modelruntimetest.LocalTextSourceConfig(t, "http://127.0.0.1:11434", "synthetic", "prefix-free", "DOCBANK_TEST_STATUS_KEY")
		first, second := earlier.EmbeddingProfiles["semantic"], cfg.EmbeddingProfiles["semantic"]
		first.DisclosureFingerprint = modelruntimetest.ProcessingHash("first-disclosure")
		second.DisclosureFingerprint = modelruntimetest.ProcessingHash("second-disclosure")
		cfg.EmbeddingProfiles = map[string]config.EmbeddingProfileConfig{"a": first, "b": second}
		recipe := cfg.ProcessingProfiles["archive"]
		recipe.Embeddings = []string{"a", "b"}
		cfg.ProcessingProfiles["archive"] = recipe
		profiles := modelruntimetest.RuntimeProfiles(t, cfg)
		service := newService(profiles)
		defer service.Stop()
		summary := service.Profiles()[0]
		require.Equal(t, []string{"a", "b"}, summary.QueryEmbeddingBindings)
		var disclosure string
		for _, binding := range profiles["archive"].Profile.Embeddings {
			if binding.Name == "b" {
				disclosure = binding.DisclosureFingerprint
			}
		}
		require.NotEmpty(t, disclosure)
		_, err = catalog.GrantConsent(t.Context(), processingstore.ProcessingConsentGrantRequest{Principal: "daemon:operator", Scope: "document-processing", ProfileFingerprint: summary.Fingerprint, DisclosureFingerprint: disclosure, InputClasses: []string{"query_text"}})
		require.NoError(t, err)
		status, err := TextStatus(t.Context(), profiles, service, &processing.LocalTextSetup{Service: service}, layout.Root, config.LocalTextConfig{}, false, true, false, phaseNone)
		require.NoError(t, err)
		require.Equal(t, "on", status.State)
		require.Equal(t, "configured", status.Provider)
	})
}
