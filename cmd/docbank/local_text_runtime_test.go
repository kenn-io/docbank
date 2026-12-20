package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/apiclient"
	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/home"
	"go.kenn.io/docbank/internal/processing"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/kit/atomicfile"
	kitdaemon "go.kenn.io/kit/daemon"
	"go.kenn.io/kit/embedlocal"
)

func localTextDiscoveryHandler(model string) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /api/ping", kitdaemon.NewPingHandler(kitdaemon.PingHandlerOptions{Service: embedlocal.Service, Version: embedlocal.Version}))
	mux.HandleFunc("GET /v1/models", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.MarshalWrite(w, map[string]any{"models": []string{embedlocal.TextModel, model}})
	})
	return mux
}

func TestLocalTextInstallWithoutPrompt(t *testing.T) {
	homeDir := t.TempDir()
	t.Setenv("HOME", homeDir)
	t.Setenv("USERPROFILE", homeDir)
	for _, tc := range []struct {
		name         string
		ready        bool
		missingBytes int64
		installed    bool
		output       string
		model        string
		restart      bool
	}{
		{"ready", true, 0, false, "", embedlocal.TextModel, false},
		{"installed_offline", false, 0, true, "", embedlocal.TextModel, false},
		{"missing", false, 295000000, true, "Downloading local embeddings: 295000000 bytes\n", embedlocal.TextModel, false},
		{"faces", false, 4096, true, "Downloading local embeddings: 4096 bytes\n", embedlocal.FaceModel, false},
		{"restart_required", false, 0, true, "", embedlocal.Granite30MModel, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := &cobra.Command{}
			cmd.SetContext(t.Context())
			// A failing stdin proves the command never waits for an answer.
			cmd.SetIn(iotest.ErrReader(errors.New("stdin must not be read")))
			output := new(bytes.Buffer)
			cmd.SetOut(output)
			installed := false
			stopped := 0
			err := installLocalTextWithRuntime(cmd, tc.model, func(_ context.Context, opts embedlocal.Options) (string, error) {
				require.True(t, opts.SkipOllama)
				require.Equal(t, tc.model, opts.Model)
				if tc.restart {
					if stopped == 0 {
						return "", &embedlocal.RestartRequiredError{PID: 123}
					}
					require.Equal(t, 123, stopped)
				}
				if tc.ready || installed {
					return "http://127.0.0.1:11434/v1", nil
				}
				return "", embedlocal.ErrNotFound
			}, func(ctx context.Context, opts embedlocal.InstallOptions) (embedlocal.Installation, error) {
				installed = true
				require.Equal(t, tc.model, opts.Model)
				if tc.missingBytes > 0 {
					approved, err := opts.Confirm(ctx, tc.missingBytes)
					require.NoError(t, err)
					require.True(t, approved, "running the command approves the download")
				}
				return embedlocal.Installation{Executable: "synthetic-kennembed", DataDir: t.TempDir()}, nil
			}, func(_ context.Context, pid int) error {
				require.True(t, tc.restart, "unexpected restart")
				stopped = pid
				return nil
			})
			require.NoError(t, err)
			require.Equal(t, tc.installed, installed)
			require.Equal(t, tc.output, output.String())
			if tc.restart {
				require.Equal(t, 123, stopped)
			}
		})
	}
}

func TestLocalEmbeddingOriginWithRuntime(t *testing.T) {
	homeDir := t.TempDir()
	t.Setenv("HOME", homeDir)
	t.Setenv("USERPROFILE", homeDir)
	for _, tc := range []struct{ name, failure string }{
		{"installed", ""},
		{"discovery_failure", "discover local embeddings"},
		{"install_failure", "reuse local embeddings installation"},
		{"startup_failure", "start local embeddings"},
		{"restart_required", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			installed := false
			dataDir := t.TempDir()
			restart := &embedlocal.RestartRequiredError{PID: 12345}
			model := embedlocal.TextModel
			if tc.name == "restart_required" {
				model = embedlocal.FaceModel
			}
			origin, err := localEmbeddingOriginWithRuntime(t.Context(), model, nil, func(_ context.Context, opts embedlocal.Options) (string, error) {
				require.True(t, opts.SkipOllama)
				require.Equal(t, model, opts.Model)
				if tc.name == "restart_required" {
					require.False(t, installed, "restart must not start the old server")
					return "", restart
				}
				if tc.name == "discovery_failure" || (installed && tc.name == "startup_failure") {
					return "", errors.New("synthetic runtime failure")
				}
				if !installed {
					return "", embedlocal.ErrNotFound
				}
				require.Equal(t, "synthetic-kennembed", opts.Executable)
				require.Equal(t, dataDir, opts.DataDir)
				return "http://127.0.0.1:12345/v1", nil
			}, func(_ context.Context, opts embedlocal.InstallOptions) (embedlocal.Installation, error) {
				require.Equal(t, model, opts.Model)
				installed = true
				if tc.name == "install_failure" {
					return embedlocal.Installation{}, errors.New("synthetic install failure")
				}
				return embedlocal.Installation{Executable: "synthetic-kennembed", DataDir: dataDir}, nil
			})
			if tc.name == "restart_required" {
				require.ErrorIs(t, err, restart)
				require.True(t, installed)
				require.Empty(t, origin)
				return
			}
			if tc.failure != "" {
				require.ErrorContains(t, err, tc.failure)
				return
			}
			require.NoError(t, err)
			require.Equal(t, "http://127.0.0.1:12345", origin)
		})
	}
}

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
			t.Setenv("HOME", t.TempDir())
			t.Setenv("USERPROFILE", os.Getenv("HOME"))
			root := t.TempDir()
			var logs bytes.Buffer
			if tc.markerFailure {
				require.NoError(t, os.WriteFile(filepath.Join(os.Getenv("HOME"), ".kenn"), []byte("blocked"), 0600))
			}
			var pending atomic.Bool
			save := localTextSave(root, &pending, func(root string, choice config.LocalTextConfig) error {
				if tc.published {
					require.NoError(t, saveLocalText(root, choice))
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
			choice, err := readLocalText(root)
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
	for _, data := range []string{`{"version":1`, `{"version":1,"profile":"local-text","server":"invalid"}`, `{"profile":"local-text","server":"local"}`, `{"version":2,"profile":"local-text","server":"local"}`, `{"version":1,"profile":"local-text","server":"local","typo":true}`,
		`{"version":1,"targets":{}}`,
		`{"version":1,"targets":null}`,
		`{"version":1,"targets":[]}`,
		`{"version":1,"targets":{"archive":{"target":{"server":"http://server.example/v1"}}}}`,
		`{"version":1,"targets":{"archive":{"target":{"server":"http://server.example/v1","dimensions":2}}}}`,
		`{"version":1,"targets":{"archive":{"target":{"server":"http://server.example/v1","model":"text-model"}}}}`} {
		t.Run(data, func(t *testing.T) {
			root := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(root, "local-text.json"), []byte(data), 0600))
			choice, err := readLocalText(root)
			require.Error(t, err)
			if strings.Contains(data, `"targets"`) {
				require.NotNil(t, choice.Targets)
			}
		})
	}
	root := t.TempDir()
	require.NoError(t, saveLocalText(root, config.LocalTextConfig{Profile: "archive", Server: "local"}))
	choice, err := readLocalText(root)
	require.NoError(t, err)
	require.Equal(t, "archive", choice.Profile)
}

func TestLocalTextStaleSelectionLeavesDaemonAvailable(t *testing.T) {
	for _, tc := range []struct{ name, data string }{
		{"malformed", `{"version":1`},
		{"missing_profile", `{"version":1,"profile":"missing-profile","server":"auto"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("DOCBANK_HOME", root)
			homeDir := t.TempDir()
			t.Setenv("HOME", homeDir)
			t.Setenv("USERPROFILE", homeDir)
			t.Setenv("DO_NOT_TRACK", "1")
			data := []byte(tc.data)
			require.NoError(t, os.WriteFile(filepath.Join(root, "local-text.json"), data, 0600))
			stop := startServe(t)
			defer stop()
			record := waitForDaemon(t, root)
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+record.Address+"/api/v1/jobs", nil)
			require.NoError(t, err)
			req.Header.Set("X-Api-Key", record.Metadata["api_key"])
			response, err := http.DefaultClient.Do(req)
			require.NoError(t, err)
			defer func() { require.NoError(t, response.Body.Close()) }()
			var jobs bytes.Buffer
			_, err = jobs.ReadFrom(response.Body)
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, response.StatusCode, jobs.String())
			require.NotContains(t, jobs.String(), "embed:local-text")
			saved, err := os.ReadFile(filepath.Join(root, "local-text.json"))
			require.NoError(t, err)
			require.Equal(t, data, saved)
			connection, err := daemonconn.Ensure(t.Context())
			require.NoError(t, err)
			defer func() { require.NoError(t, connection.Close()) }()
			status, err := connection.API().GetLocalTextStatus(t.Context())
			require.NoError(t, err)
			require.False(t, status.Active)
			require.False(t, status.RestartRequired)
		})
	}
}

func TestLocalTextBackfillHoldsDaemonUntilDrained(t *testing.T) {
	bin := buildDocbank(t)
	for _, result := range []struct {
		name       string
		lateImport bool
	}{{"completed", false}, {"new_import", true}} {
		t.Run(result.name, func(t *testing.T) {
			homeDir := t.TempDir()
			t.Setenv("HOME", homeDir)
			t.Setenv("USERPROFILE", homeDir)
			t.Setenv("DO_NOT_TRACK", "1")
			t.Setenv(daemonconn.EnvBackgroundDaemon, "1")
			root := t.TempDir()
			t.Setenv("DOCBANK_HOME", root)
			started, release := make(chan struct{}), make(chan struct{})
			releaseRequest := sync.OnceFunc(func() { close(release) })
			var once sync.Once
			var calls atomic.Int64
			ping := localTextDiscoveryHandler(embedlocal.Granite30MModel)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/embeddings" {
					ping.ServeHTTP(w, r)
					return
				}
				calls.Add(1)
				once.Do(func() { close(started) })
				select {
				case <-release:
				case <-r.Context().Done():
					return
				}
				var body struct {
					Input []string `json:"input"`
				}
				if !assert.NoError(t, json.UnmarshalRead(r.Body, &body)) {
					return
				}
				data := make([]map[string]any, len(body.Input))
				for i := range data {
					vector := make([]float32, 384)
					vector[0] = 1
					data[i] = map[string]any{"index": i, "object": "embedding", "embedding": vector}
				}
				w.Header().Set("Content-Type", "application/json")
				assert.NoError(t, json.MarshalWrite(w, map[string]any{"object": "list", "model": embedlocal.Granite30MModel, "data": data}))
			}))
			defer server.Close()
			defer releaseRequest()
			dir, err := embedlocal.DefaultDir()
			require.NoError(t, err)
			endpoint, err := kitdaemon.ParseEndpoint(server.URL, kitdaemon.ParseEndpointOptions{TCPPolicy: kitdaemon.RequireLoopback})
			require.NoError(t, err)
			_, err = (kitdaemon.RuntimeStore{Dir: dir, Prefix: embedlocal.Service}).Write(kitdaemon.NewRuntimeRecord(embedlocal.Service, embedlocal.Version, endpoint))
			require.NoError(t, err)
			layout := home.Layout{Root: root}
			require.NoError(t, layout.Ensure())
			var profileFingerprint, version string
			func() {
				catalog, err := store.Open(t.Context(), layout.DBPath())
				require.NoError(t, err)
				defer func() { require.NoError(t, catalog.Close()) }()
				blobs, err := blob.New(store.NewPackCatalog(catalog), layout.BlobsDir())
				require.NoError(t, err)
				defer func() { require.NoError(t, blobs.Close()) }()
				cfg, err := localTextCandidate(config.Default(), "local", "", embedlocal.Granite30MModel)
				require.NoError(t, err)
				bundle, err := configureEmbeddingRuntimeBundle(cfg)
				require.NoError(t, err)
				profiles, err := executableProcessingProfiles(cfg, bundle)
				require.NoError(t, err)
				service, err := processing.NewService(t.Context(), processing.ServiceConfig{Catalog: catalog, Blobs: blobs, Gate: api.NewOperationGate(), Profiles: profiles, Principal: "daemon:operator", Scope: "document-processing", SpoolDirectory: layout.BlobTmpDir()})
				require.NoError(t, err)
				defer service.Stop()
				written, err := blobs.WriteDetailedContext(t.Context(), strings.NewReader("synthetic local text"))
				require.NoError(t, err)
				encoding, err := written.EncodingName()
				require.NoError(t, err)
				node, err := catalog.CreateFile(t.Context(), catalog.RootID(), "document.txt", written.Hash, written.Size, "text/plain", store.BlobPhysical{Encoding: encoding, StoredBytes: written.StoredSize})
				require.NoError(t, err)
				selector := processing.Selector{Profile: config.LocalTextProfile, NodeID: node.ID, ContentVersionID: node.CurrentVersionID}
				plan, err := service.Plan(t.Context(), selector)
				require.NoError(t, err)
				_, err = service.GrantConsent(t.Context(), processing.ConsentGrantRequest{Selector: selector, PlanFingerprint: plan.Fingerprint})
				require.NoError(t, err)
				profileFingerprint, version = plan.ProfileFingerprint, node.CurrentVersionID
				if result.lateImport {
					_, _, err = catalog.Trash(t.Context(), node.ID, node.Revision)
					require.NoError(t, err)
					synctest.Test(t, func(t *testing.T) {
						setup := &processing.LocalTextSetup{Service: service, Selected: config.LocalTextProfile}
						tracker := api.NewActivityTracker()
						time.Sleep(time.Second)
						logger := slog.New(slog.DiscardHandler)
						require.True(t, localTextIdle(t.Context(), tracker, time.Second, setup.Pending, logger), "the initial scan has no pending work")
						imported, err := catalog.CreateFile(t.Context(), catalog.RootID(), "between-scans.txt", written.Hash, written.Size, "text/plain", store.BlobPhysical{Encoding: encoding, StoredBytes: written.StoredSize})
						require.NoError(t, err)
						require.False(t, localTextIdle(t.Context(), tracker, time.Second, setup.Pending, logger), "an import after the empty scan prevents idle shutdown")
						require.Zero(t, tracker.IdleFor(), "pending work resets the idle window")
						_, _, err = catalog.Trash(t.Context(), imported.ID, imported.Revision)
						require.NoError(t, err)
					})
				}
			}()
			require.NoError(t, saveLocalText(root, config.LocalTextConfig{Profile: config.LocalTextProfile, Server: "local"}))
			stop, daemon := startServeReady(t)
			defer stop()
			if result.lateImport {
				waitForDaemon(t, root)
				source := filepath.Join(t.TempDir(), "new.txt")
				require.NoError(t, os.WriteFile(source, []byte("new synthetic local text"), 0600))
				command := exec.CommandContext(t.Context(), bin, "add", source)
				output, err := command.CombinedOutput()
				require.NoError(t, err, string(output))
				catalog, err := store.Open(t.Context(), layout.DBPath())
				require.NoError(t, err)
				imported, err := catalog.NodeByPath(t.Context(), "/inbox/new.txt")
				require.NoError(t, err)
				version = imported.CurrentVersionID
				require.NoError(t, catalog.Close())
				wakeDaemon(t)
			}
			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatal("embedding request never started")
			}
			// The idle watcher stops the daemon only once the tracker is quiet,
			// and the backfill holds it for the whole request.
			require.Zero(t, daemon.tracker.IdleFor(), "an embedding request holds the daemon open")
			_, _, found, err := daemonconn.Find(t.Context(), root)
			require.NoError(t, err)
			require.True(t, found, "the daemon remains discoverable during an embedding request")
			releaseRequest()
			settleDaemon(t)
			catalog, err := store.Open(t.Context(), layout.DBPath())
			require.NoError(t, err)
			defer func() { require.NoError(t, catalog.Close()) }()
			spaces, err := catalog.ListVectorIndexSpaces(t.Context())
			require.NoError(t, err)
			require.Len(t, spaces, 1)
			source, err := catalog.CaptureVectorIndexSource(t.Context(), spaces[0])
			require.NoError(t, err)
			require.NotEmpty(t, source.Members)
			generation, err := catalog.ActiveVectorIndexGeneration(t.Context(), spaces[0])
			require.NoError(t, err)
			require.Equal(t, source.ManifestChecksum, generation.SourceManifestChecksum, "completed embeddings become search-visible")
			require.Positive(t, generation.RowCount)
			stop()
			waitForDaemonStop(t, root)
			jobs, err := catalog.EmbeddingJobsForVersionProfile(t.Context(), version, profileFingerprint)
			require.NoError(t, err)
			require.Len(t, jobs, 1)
			require.Equal(t, "completed", jobs[0].State)
			require.Equal(t, int64(1), calls.Load())
		})
	}
}

func TestLocalTextAutoSendsOnlyToOwnerEndpoint(t *testing.T) {
	homeDir := t.TempDir()
	t.Setenv("HOME", homeDir)
	t.Setenv("USERPROFILE", homeDir)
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
	ping := localTextDiscoveryHandler(embedlocal.TextModel)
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
	dir, err := embedlocal.DefaultDir()
	require.NoError(t, err)
	endpoint, err := kitdaemon.ParseEndpoint(owner.URL, kitdaemon.ParseEndpointOptions{TCPPolicy: kitdaemon.RequireLoopback})
	require.NoError(t, err)
	_, err = (kitdaemon.RuntimeStore{Dir: dir, Prefix: embedlocal.Service}).Write(kitdaemon.NewRuntimeRecord(embedlocal.Service, embedlocal.Version, endpoint))
	require.NoError(t, err)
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
	cfg, err := localTextCandidate(config.Default(), "auto", "", "")
	require.NoError(t, err)
	bundle, err := configureEmbeddingRuntimeBundle(cfg)
	require.NoError(t, err)
	provider := bundle.providers[config.LocalTextProfile]
	descriptor := provider.Descriptor()
	_, err = document.ExecuteEmbedding(t.Context(), provider, []document.EmbeddingInput{
		{Key: "document", Role: document.EmbeddingRoleDocument, Kind: document.EmbeddingInputRenditionChunk, Text: "private passage"},
		{Key: "query", Role: document.EmbeddingRoleQuery, Kind: document.EmbeddingInputQueryText, Text: "private question"},
	}, document.EmbeddingAuthorization{ProviderID: descriptor.ID, DescriptorFingerprint: descriptor.Fingerprint, PolicyFingerprint: descriptor.PolicyFingerprint, MaxBatchItems: 2, MaxInputBytes: 1024, MaxResponseBytes: 1 << 20})
	require.NoError(t, err)
	require.Empty(t, attackerText)
	require.Equal(t, []string{"search_document: private passage", "search_query: private question"}, ownerText)
}

func runLocalProcessingNoninteractive(t *testing.T, model string, args ...string) (string, kitdaemon.RuntimeRecord, string) {
	t.Helper()
	bin := buildDocbank(t)
	homeDir := t.TempDir()
	t.Setenv("HOME", homeDir)
	t.Setenv("USERPROFILE", homeDir)
	t.Setenv("DO_NOT_TRACK", "1")
	root := t.TempDir()
	t.Setenv("DOCBANK_HOME", root)
	server := httptest.NewServer(localTextDiscoveryHandler(model))
	t.Cleanup(server.Close)
	dir, err := embedlocal.DefaultDir()
	require.NoError(t, err)
	endpoint, err := kitdaemon.ParseEndpoint(server.URL, kitdaemon.ParseEndpointOptions{TCPPolicy: kitdaemon.RequireLoopback})
	require.NoError(t, err)
	_, err = (kitdaemon.RuntimeStore{Dir: dir, Prefix: embedlocal.Service}).Write(kitdaemon.NewRuntimeRecord(embedlocal.Service, embedlocal.Version, endpoint))
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	t.Cleanup(cancel)
	t.Cleanup(func() { _, _ = daemonconn.Stop(context.Background(), root) })
	data, err := exec.CommandContext(ctx, bin, "daemon", "start").CombinedOutput()
	require.NoError(t, err, string(data))
	before := waitForDaemon(t, root)
	command := exec.CommandContext(ctx, bin, args...)
	command.Stdin = nil
	data, err = command.CombinedOutput()
	require.NoError(t, err, string(data))
	return root, before, string(data)
}

func TestLocalProcessingEnablesNoninteractivelyAndRestartsExplicitDaemon(t *testing.T) {
	root, before, output := runLocalProcessingNoninteractive(t, embedlocal.Granite30MModel, "processing", "local", "--server", "local")
	require.Contains(t, output, "Text indexing enabled for this vault and new imports.")
	choice, err := readLocalText(root)
	require.NoError(t, err)
	require.Equal(t, config.LocalTextProfile, choice.Profile)
	after := waitForDaemon(t, root)
	require.NotEqual(t, before.PID, after.PID)
	require.True(t, daemonconn.Explicit(after))
}

func TestFacesEnableNoninteractively(t *testing.T) {
	_, _, output := runLocalProcessingNoninteractive(t, embedlocal.FaceModel, "processing", "faces")
	require.Contains(t, output, "Face suggestions enabled.")
}

func TestLocalTextCandidateRejections(t *testing.T) {
	cfg := localTextSourceConfig(t, "http://127.0.0.1:12345", "source-revision", "prefix-free", "DOCBANK_TEST_RESERVED_KEY")
	cfg.ProcessingProfiles = map[string]config.ProcessingProfileConfig{config.LocalTextProfile: cfg.ProcessingProfiles["archive"]}
	_, err := localTextCandidate(cfg, "local", config.LocalTextProfile, "")
	require.ErrorContains(t, err, "reserved for local text")
	cfg = localTextSourceConfig(t, "http://127.0.0.1:12345", "source-revision", "revision-header", "DOCBANK_TEST_REVISION_KEY")
	_, err = localTextCandidate(cfg, "local", "archive", "")
	require.ErrorIs(t, err, processing.ErrProfileNotConfigured)
}

func TestLocalTextStatusProvider(t *testing.T) {
	homeDir := t.TempDir()
	t.Setenv("HOME", homeDir)
	t.Setenv("USERPROFILE", homeDir)
	for _, tc := range []struct {
		name, endpoint, provider string
		server, shown            string
		pending                  bool
		moveFirst                bool
		inherited                bool
		startupFailed            bool
	}{
		{"off", "", "", "", "", false, false, false, false},
		{"restart_pending", "", "", "", "", true, false, false, false},
		{"ollama", "http://127.0.0.1:11434", "ollama", "", "", false, false, false, false},
		{"configured", "http://127.0.0.1:12345", "configured", "", "", false, false, false, false},
		{"server_on_ollama_port", "", "configured", "http://127.0.0.1:11434", "127.0.0.1:11434", false, false, false, false},
		{"server_with_path", "", "configured", "http://embed.example.test:4600/api/v1/servers/alpha", "embed.example.test:4600/api/v1/servers/alpha", false, false, false, false},
		{"shared_binding_after_move", "http://127.0.0.1:11434", "local", "", "", false, true, false, false},
		{"inherited_revoked", "", "", "", "", false, false, true, false},
		{"inherited_startup_failed", "", "", "", "", true, false, true, true},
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
				cfg = localTextSourceConfig(t, tc.endpoint, "synthetic-revision", "prefix-free", "DOCBANK_TEST_STATUS_KEY")
			}
			if tc.server != "" {
				cfg, _, err = localTextServerCandidateWithBindings(cfg, processing.LocalTextTarget{EmbeddingServer: tc.server, EmbeddingModel: "text-model", EmbeddingDimensions: 2}, config.LocalTextProfile, nil)
				require.NoError(t, err)
			}
			if tc.moveFirst {
				cfg.ProcessingProfiles["later"] = cfg.ProcessingProfiles["archive"]
			}
			bundle, err := configureEmbeddingRuntimeBundle(cfg)
			require.NoError(t, err)
			profiles, err := executableProcessingProfiles(cfg, bundle)
			require.NoError(t, err)
			if tc.moveFirst {
				candidate, err := localTextCandidate(cfg, "local", "archive", "")
				require.NoError(t, err)
				selectedBundle, err := configureEmbeddingRuntimeBundle(candidate)
				require.NoError(t, err)
				selectedProfiles, err := executableProcessingProfiles(candidate, selectedBundle)
				require.NoError(t, err)
				_, err = projectLocalTextProfile(cfg, profiles, candidate, "archive", selectedProfiles["archive"])
				require.NoError(t, err)
			}
			service, err := processing.NewService(t.Context(), processing.ServiceConfig{Catalog: catalog, Blobs: blobs, Profiles: profiles, Gate: api.NewOperationGate(), Principal: "daemon:operator", Scope: "document-processing", SpoolDirectory: layout.BlobTmpDir()})
			require.NoError(t, err)
			defer service.Stop()
			if tc.inherited {
				setup := &processing.LocalTextSetup{Service: service, Selected: config.LocalTextProfile}
				service.SetBuilding(true)
				status, err := localTextStatus(t.Context(), profiles, service, setup, layout.Root, config.LocalTextConfig{}, false, false, true, phaseStarting)
				require.NoError(t, err)
				require.True(t, status.Active)
				require.True(t, status.Rebuilding)
				require.Equal(t, "starting", status.State)
				service.SetBuilding(false)
			}
			if tc.inherited || tc.provider != "" {
				for _, profile := range service.Profiles() {
					if len(profile.QueryEmbeddingBindings) == 0 {
						continue
					}
					setup := &processing.LocalTextSetup{Service: service, Selected: profile.Name, Startup: func(context.Context, bool, string) error { return nil }}
					active, err := setup.InitializeInherited(t.Context(), false)
					require.NoError(t, err)
					require.True(t, active)
				}
			}
			phase := phaseNone
			if tc.inherited {
				if tc.startupFailed {
					phase = phaseFailed
				} else {
					phase = phaseReady
					_, err = service.RevokeConsent(t.Context())
					require.NoError(t, err)
					service.SetBuilding(true)
					status, err := localTextStatus(t.Context(), profiles, service, &processing.LocalTextSetup{Service: service, Selected: config.LocalTextProfile}, layout.Root, config.LocalTextConfig{}, false, tc.provider != "", true, phaseStarting)
					require.NoError(t, err)
					require.False(t, status.Active, "revoked consent stays off")
					service.SetBuilding(false)
				}
			}
			var restartPending atomic.Bool
			restartPending.Store(tc.pending)

			setup := &processing.LocalTextSetup{Service: service}
			status, err := localTextStatus(t.Context(), profiles, service, setup, layout.Root, config.LocalTextConfig{}, restartPending.Load(), tc.provider != "", tc.inherited, phase)
			require.NoError(t, err)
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
			if tc.provider == "" {
				require.Positive(t, status.DownloadBytes)
			}
		})
	}
}

func TestDaemonStatusConsentWithdrawal(t *testing.T) {
	homeDir := t.TempDir()
	t.Setenv("HOME", homeDir)
	t.Setenv("USERPROFILE", homeDir)
	t.Setenv("DOCBANK_HOME", t.TempDir())
	t.Setenv("DO_NOT_TRACK", "1")
	stop, _ := startServeReady(t)
	defer stop()
	connection, found, err := daemonconn.Running(t.Context())
	require.NoError(t, err)
	require.True(t, found)
	defer func() { require.NoError(t, connection.Close()) }()
	_, err = connection.API().RevokeDocumentProcessingConsent(t.Context())
	require.NoError(t, err)
	require.Equal(t, meaningStatus{State: "off", Reason: "consent_withdrawn"}, readDaemonMeaning(t))
}

func TestLocalTextStartupActivatesAfterRestart(t *testing.T) {
	for _, shared := range []bool{false, true} {
		name := "explicit"
		if shared {
			name = "shared"
		}
		t.Run(name, func(t *testing.T) {
			homeDir := t.TempDir()
			t.Setenv("HOME", homeDir)
			t.Setenv("USERPROFILE", homeDir)
			root := t.TempDir()
			t.Setenv("DOCBANK_HOME", root)
			t.Setenv("DO_NOT_TRACK", "1")
			if shared {
				require.NoError(t, embedlocal.RecordChoice())
			}
			var held atomic.Bool
			release := make(chan struct{})
			discovery := localTextDiscoveryHandler(embedlocal.Granite30MModel)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if held.Load() {
					select {
					case <-release:
					case <-r.Context().Done():
						return
					}
				}
				discovery.ServeHTTP(w, r)
			}))
			defer server.Close()
			dir, err := embedlocal.DefaultDir()
			require.NoError(t, err)
			endpoint, err := kitdaemon.ParseEndpoint(server.URL, kitdaemon.ParseEndpointOptions{TCPPolicy: kitdaemon.RequireLoopback})
			require.NoError(t, err)
			_, err = (kitdaemon.RuntimeStore{Dir: dir, Prefix: embedlocal.Service}).Write(kitdaemon.NewRuntimeRecord(embedlocal.Service, embedlocal.Version, endpoint))
			require.NoError(t, err)
			stop, _ := startServeReady(t)
			defer stop()
			if shared {
				settleDaemon(t)
			}
			connection, err := daemonconn.Ensure(t.Context())
			require.NoError(t, err)
			defer func() { require.NoError(t, connection.Close()) }()
			if !shared {
				plan, err := connection.API().PlanLocalText(t.Context(), &apiclient.PlanLocalTextRequestOptions{Body: &api.LocalTextPlanRequest{Server: "auto"}})
				require.NoError(t, err)
				_, err = connection.API().ApplyLocalText(t.Context(), &apiclient.ApplyLocalTextRequestOptions{Body: &api.LocalTextApplyRequest{Server: "auto", PlanFingerprint: plan.Fingerprint, Consent: true}})
				require.NoError(t, err)
				require.NoError(t, connection.Close())
				stop()
				waitForDaemonStop(t, root)
				stop, _ = startServeReady(t)
				defer stop()
				settleDaemon(t)
				connection, err = daemonconn.Ensure(t.Context())
				require.NoError(t, err)
			}
			status, err := connection.API().GetLocalTextStatus(t.Context())
			require.NoError(t, err)
			require.True(t, status.Active)
			require.Equal(t, "on", status.State)
			require.Equal(t, "local", status.Provider)
			if shared {
				require.NoFileExists(t, filepath.Join(root, "local-text.json"))
				return
			}

			// The index is finished; restart with the helper unable to answer.
			require.FileExists(t, filepath.Join(root, "local-text.covered"))
			require.NoError(t, connection.Close())
			stop()
			waitForDaemonStop(t, root)
			held.Store(true)
			stop, _ = startServeReady(t)
			defer stop()
			defer close(release)
			connection, err = daemonconn.Ensure(t.Context())
			require.NoError(t, err)
			defer func() { require.NoError(t, connection.Close()) }()
			status, err = connection.API().GetLocalTextStatus(t.Context())
			require.NoError(t, err)
			require.True(t, status.Active)
			require.False(t, status.Rebuilding)
		})
	}
}

func TestInheritedLocalText(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	choice, err := inheritedLocalText(nil)
	require.NoError(t, err)
	require.Empty(t, choice.Profile)
	cfg := localTextSourceConfig(t, "http://127.0.0.1:12345", "synthetic-revision", "prefix-free", "DOCBANK_TEST_STATUS_KEY")
	bundle, err := configureEmbeddingRuntimeBundle(cfg)
	require.NoError(t, err)
	profiles, err := executableProcessingProfiles(cfg, bundle)
	require.NoError(t, err)
	require.NoError(t, embedlocal.RecordChoice())
	choice, err = inheritedLocalText(profiles)
	require.NoError(t, err)
	require.Empty(t, choice.Profile)
	choice, err = inheritedLocalText(nil)
	require.NoError(t, err)
	require.Equal(t, config.LocalTextProfile, choice.Profile)
	server := embedlocal.Server{URL: "http://127.0.0.1:4600", Model: "text-model", Dimensions: 2, Apps: []string{sharedChoiceApp}}
	require.NoError(t, embedlocal.RecordServer(t.Context(), server))
	choice, err = inheritedLocalText(profiles)
	require.NoError(t, err)
	require.Nil(t, choice.Targets)
	choice, err = inheritedLocalText(nil)
	require.NoError(t, err)
	require.Equal(t, config.LocalTextServer{Server: "http://127.0.0.1:4600", Model: "text-model", Dimensions: 2}, choice.Targets[config.LocalTextProfile].Target)
	server, _, err = embedlocal.ServerFor(sharedChoiceApp)
	require.NoError(t, err)
	server.Apps = nil
	require.NoError(t, embedlocal.RecordServer(t.Context(), server))
	dir, err := embedlocal.DefaultDir()
	require.NoError(t, err)
	require.NoError(t, os.Remove(filepath.Join(dir, "search-by-meaning")))
	require.NoError(t, os.Mkdir(filepath.Join(dir, "search-by-meaning"), 0700))
	_, err = inheritedLocalText(nil)
	require.Error(t, err)
}

func TestLocalPlanPrintsScope(t *testing.T) {
	t.Parallel()
	var output bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&output)
	plan := api.LocalTextPlan{Profile: "synthetic-profile", Server: "local", Scope: "Selected synthetic documents"}
	require.NoError(t, writeLocalTextPlan(cmd, plan))
	var scope string
	for line := range strings.SplitSeq(output.String(), "\n") {
		if value, ok := strings.CutPrefix(line, "scope:"); ok {
			scope = strings.TrimSpace(value)
		}
	}
	require.Equal(t, "Selected synthetic documents", scope)
}

func TestFaceStartupReusesSelectedModel(t *testing.T) {
	homeDir := t.TempDir()
	t.Setenv("HOME", homeDir)
	t.Setenv("USERPROFILE", homeDir)
	server := httptest.NewServer(localTextDiscoveryHandler(embedlocal.FaceModel))
	defer server.Close()
	dir, err := embedlocal.DefaultDir()
	require.NoError(t, err)
	endpoint, err := kitdaemon.ParseEndpoint(server.URL, kitdaemon.ParseEndpointOptions{TCPPolicy: kitdaemon.RequireLoopback})
	require.NoError(t, err)
	_, err = (kitdaemon.RuntimeStore{Dir: dir, Prefix: embedlocal.Service}).Write(kitdaemon.NewRuntimeRecord(embedlocal.Service, embedlocal.Version, endpoint))
	require.NoError(t, err)
	origin, err := localEmbeddingOrigin(t.Context(), embedlocal.FaceModel, nil)
	require.NoError(t, err)
	require.Equal(t, server.URL, origin)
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
	start := localTextStartupWith(origin, func(_ context.Context, pid int) error { stopped = pid; return nil })
	require.NoError(t, start(t.Context(), false, embedlocal.Granite30MModel))
	require.Zero(t, stopped)
	require.NoError(t, start(t.Context(), true, embedlocal.Granite30MModel))
	require.Equal(t, 123, stopped)
}

func TestLocalTextSavedNomicGraniteBuild(t *testing.T) {
	homeDir, root := t.TempDir(), t.TempDir()
	t.Setenv("HOME", homeDir)
	t.Setenv("USERPROFILE", homeDir)
	t.Setenv("DOCBANK_HOME", root)
	t.Setenv("DO_NOT_TRACK", "1")
	started, release := make(chan struct{}), make(chan struct{})
	releaseRequest := sync.OnceFunc(func() { close(release) })
	var startedOnce sync.Once
	inputs := make(chan string, 20)
	discovery := localTextDiscoveryHandler(embedlocal.Granite30MModel)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/embeddings" {
			discovery.ServeHTTP(w, r)
			return
		}
		var req struct {
			Model string   `json:"model"`
			Input []string `json:"input"`
		}
		if !assert.NoError(t, json.UnmarshalRead(r.Body, &req)) {
			return
		}
		if req.Model == embedlocal.Granite30MModel {
			for _, input := range req.Input {
				inputs <- input
			}
			startedOnce.Do(func() { close(started) })
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		dimensions := 768
		if req.Model == embedlocal.Granite30MModel {
			dimensions = 384
		}
		data := make([]map[string]any, len(req.Input))
		for i := range data {
			vector := make([]float32, dimensions)
			vector[0] = 1
			data[i] = map[string]any{"index": i, "object": "embedding", "embedding": vector}
		}
		w.Header().Set("Content-Type", "application/json")
		assert.NoError(t, json.MarshalWrite(w, map[string]any{"object": "list", "model": req.Model, "data": data}))
	}))
	defer server.Close()
	defer releaseRequest()
	dir, err := embedlocal.DefaultDir()
	require.NoError(t, err)
	endpoint, err := kitdaemon.ParseEndpoint(server.URL, kitdaemon.ParseEndpointOptions{TCPPolicy: kitdaemon.RequireLoopback})
	require.NoError(t, err)
	_, err = (kitdaemon.RuntimeStore{Dir: dir, Prefix: embedlocal.Service}).Write(kitdaemon.NewRuntimeRecord(embedlocal.Service, embedlocal.Version, endpoint))
	require.NoError(t, err)
	layout := home.Layout{Root: root}
	require.NoError(t, layout.Ensure())
	catalog, err := store.Open(t.Context(), layout.DBPath())
	require.NoError(t, err)
	blobs, err := blob.New(store.NewPackCatalog(catalog), layout.BlobsDir())
	require.NoError(t, err)
	written, err := blobs.WriteDetailedContext(t.Context(), strings.NewReader("synthetic needle document"))
	require.NoError(t, err)
	encoding, err := written.EncodingName()
	require.NoError(t, err)
	node, err := catalog.CreateFile(t.Context(), catalog.RootID(), "needle.txt", written.Hash, written.Size, "text/plain", store.BlobPhysical{Encoding: encoding, StoredBytes: written.StoredSize})
	require.NoError(t, err)
	cfg, err := config.Default().WithLocalText(embedlocal.TextModel)
	require.NoError(t, err)
	bundle, err := configureEmbeddingRuntimeBundle(cfg)
	require.NoError(t, err)
	configured, err := executableProcessingProfiles(cfg, bundle)
	require.NoError(t, err)
	oldService, err := processing.NewService(t.Context(), processing.ServiceConfig{Catalog: catalog, Blobs: blobs, Gate: api.NewOperationGate(), Profiles: configured, Principal: "daemon:operator", Scope: "document-processing", SpoolDirectory: layout.BlobTmpDir()})
	require.NoError(t, err)
	selector := processing.Selector{Profile: config.LocalTextProfile, NodeID: node.ID, ContentVersionID: node.CurrentVersionID}
	plan, err := oldService.Plan(t.Context(), selector)
	require.NoError(t, err)
	_, err = oldService.Start(t.Context(), processing.StartRequest{Selector: selector, PlanFingerprint: plan.Fingerprint, Consent: true})
	require.NoError(t, err)
	oldService.Stop()
	require.NoError(t, blobs.Close())
	require.NoError(t, catalog.Close())
	require.NoError(t, saveLocalText(root, config.LocalTextConfig{Profile: config.LocalTextProfile, Server: "local"}))
	stop, _ := startServeReady(t)
	defer stop()
	select {
	case <-started:
	case <-t.Context().Done():
		t.Fatal("test ended before Granite indexing started")
	}
	connection, err := daemonconn.Ensure(t.Context())
	require.NoError(t, err)
	defer func() { require.NoError(t, connection.Close()) }()
	_, err = connection.SearchDocuments(t.Context(), api.DocumentSearchRequest{Profile: config.LocalTextProfile, BindingID: config.LocalTextProfile, Query: "needle", Mode: "semantic", Limit: 10, Scope: &api.DocumentSearchScope{Kind: "all_live"}})
	require.Error(t, err)
	code, _ := daemonconn.ProblemCode(err)
	require.Equal(t, "semantic_unavailable", code)
	lexical, err := connection.SearchDocuments(t.Context(), api.DocumentSearchRequest{Profile: config.LocalTextProfile, Query: "needle", Mode: "lexical", Limit: 10, Scope: &api.DocumentSearchScope{Kind: "all_live"}})
	require.NoError(t, err)
	require.NotEmpty(t, lexical.Results)
	<-inputs
	releaseRequest()
	settleDaemon(t)
	for len(inputs) > 0 {
		<-inputs
	}
	result, err := connection.SearchDocuments(t.Context(), api.DocumentSearchRequest{Profile: config.LocalTextProfile, Query: "needle", Mode: "hybrid", Limit: 10, Scope: &api.DocumentSearchScope{Kind: "all_live"}})
	require.NoError(t, err)
	require.NotEmpty(t, result.Results)
	require.Equal(t, "hybrid", result.ActualMode)
	require.Equal(t, node.ID, result.Results[0].NodeID)
	queryInput := <-inputs
	info, _ := embedlocal.TextInfoFor(embedlocal.Granite30MModel)
	require.Equal(t, info.QueryPrefix+"needle", queryInput)
	retained, err := store.Open(t.Context(), layout.DBPath())
	require.NoError(t, err)
	oldVectors, err := retained.HasEmbeddingHeads(t.Context(), plan.ProfileFingerprint, config.LocalTextProfile)
	require.NoError(t, err)
	require.True(t, oldVectors, "the previous Nomic vectors remain retained")
	require.NoError(t, retained.Close())
	localPlan, err := connection.API().PlanLocalText(t.Context(), &apiclient.PlanLocalTextRequestOptions{Body: &api.LocalTextPlanRequest{Server: "local"}})
	require.NoError(t, err)
	require.Equal(t, config.LocalTextProfile, localPlan.Profile)
	require.Contains(t, localPlan.Models, embedlocal.Granite30MModel)
}

func TestLocalTextPlanSelectsChunkModels(t *testing.T) {
	t.Parallel()
	plan := api.LocalTextPlan{Flow: []api.ProcessingFlowHop{
		{Capability: "embedding", InputClasses: []string{"image"}, RuntimeDisclosure: api.ProcessingRuntimeDisclosure{Model: "image-model"}},
		{Capability: "embedding", InputClasses: []string{"rendition_chunk"}, RuntimeDisclosure: api.ProcessingRuntimeDisclosure{Model: embedlocal.TextModel}},
		{Capability: "embedding", InputClasses: []string{"rendition_chunk"}, RuntimeDisclosure: api.ProcessingRuntimeDisclosure{Model: embedlocal.Granite30MModel}},
		{Capability: "embedding", InputClasses: []string{"rendition_chunk"}, RuntimeDisclosure: api.ProcessingRuntimeDisclosure{Model: embedlocal.TextModel}},
	}}
	require.Equal(t, []string{embedlocal.TextModel, embedlocal.Granite30MModel}, localTextPlanModels(plan))
}

func TestMeaningState(t *testing.T) {
	for _, tc := range []struct {
		name          string
		facts         meaningFacts
		state, reason string
	}{
		{"unreadable precedes withdrawal", meaningFacts{unreadable: true, fence: true}, "unreadable", ""},
		{"withdrawal precedes starting", meaningFacts{fence: true, followed: true, phase: phaseStarting}, "off", "consent_withdrawn"},
		{"withdrawal precedes failed", meaningFacts{fence: true, followed: true, phase: phaseFailed}, "off", "consent_withdrawn"},
		{"withdrawal precedes pending", meaningFacts{fence: true, pending: true}, "off", "consent_withdrawn"},
		{"starting", meaningFacts{followed: true, phase: phaseStarting}, "starting", ""},
		{"starting precedes pending", meaningFacts{followed: true, phase: phaseStarting, pending: true}, "starting", ""},
		{"failed", meaningFacts{followed: true, phase: phaseFailed}, "failed", ""},
		{"failed precedes pending", meaningFacts{followed: true, phase: phaseFailed, pending: true}, "failed", ""},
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
		{"shared choice", false, "shared", false, "awaiting_restart", "", true},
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
			homeDir := t.TempDir()
			t.Setenv("HOME", homeDir)
			t.Setenv("USERPROFILE", homeDir)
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
				cfg = localTextSourceConfig(t, "http://127.0.0.1:12345", "synthetic", "prefix-free", "DOCBANK_TEST_STATUS_KEY")
			}
			bundle, err := configureEmbeddingRuntimeBundle(cfg)
			require.NoError(t, err)
			profiles, err := executableProcessingProfiles(cfg, bundle)
			require.NoError(t, err)
			gate := api.NewOperationGate()
			makeService := func(p map[string]processing.ProfileConfig) (*processing.Service, error) {
				return processing.NewService(t.Context(), processing.ServiceConfig{Catalog: catalog, Blobs: blobs, Profiles: p, Gate: gate, Principal: "daemon:operator", Scope: "document-processing", SpoolDirectory: layout.BlobTmpDir()})
			}
			service, err := makeService(profiles)
			require.NoError(t, err)
			defer service.Stop()
			candidateCfg, err := localTextCandidate(config.Default(), "local", config.LocalTextProfile, "")
			require.NoError(t, err)
			candidateBundle, err := configureEmbeddingRuntimeBundle(candidateCfg)
			require.NoError(t, err)
			candidateProfiles, err := executableProcessingProfiles(candidateCfg, candidateBundle)
			require.NoError(t, err)
			setup := &processing.LocalTextSetup{Service: service, Candidate: func(string, string) (*processing.Service, error) { return makeService(candidateProfiles) }, Startup: func(context.Context, bool, string) error { return nil }, Save: func(name, mode string) error {
				return saveLocalText(layout.Root, config.LocalTextConfig{Profile: name, Server: mode})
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
			case "shared":
				require.NoError(t, embedlocal.RecordChoice())
			case "saved":
				require.NoError(t, embedlocal.RecordChoice())
				require.NoError(t, saveLocalText(layout.Root, config.LocalTextConfig{Profile: config.LocalTextProfile, Server: "local"}))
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
				require.NoError(t, saveLocalText(layout.Root, choice))
				startupChoice, err = readLocalText(layout.Root)
				require.NoError(t, err)
				_, err = localTextStatus(t.Context(), profiles, service, setup, layout.Root, config.LocalTextConfig{}, false, tc.configured, false, phaseNone)
				require.NoError(t, err)
				require.Equal(t, 1, calls)
			case "withdrawn", "restored":
				require.NoError(t, saveLocalText(layout.Root, config.LocalTextConfig{Profile: config.LocalTextProfile, Server: "local"}))
				if tc.choice == "restored" {
					startupChoice, err = readLocalText(layout.Root)
					require.NoError(t, err)
					setup.Candidate = func(string, string) (*processing.Service, error) {
						t.Error("restored choice must not build a trial")
						return nil, errors.New("unexpected trial")
					}
				}
			}
			status, err := localTextStatus(t.Context(), profiles, service, setup, layout.Root, startupChoice, false, tc.configured, false, phaseNone)
			require.NoError(t, err)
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
		bundle, err := configureEmbeddingRuntimeBundle(cfg)
		require.NoError(t, err)
		profiles, err := executableProcessingProfiles(cfg, bundle)
		require.NoError(t, err)
		service, err := processing.NewService(t.Context(), processing.ServiceConfig{Catalog: catalog, Blobs: blobs, Profiles: profiles, Gate: gate, Principal: "daemon:operator", Scope: "document-processing", SpoolDirectory: layout.BlobTmpDir()})
		require.NoError(t, err)
		return service
	}
	live := makeService(config.Default())
	defer live.Stop()
	_, err = live.RevokeConsent(t.Context())
	require.NoError(t, err)
	approved, err := localTextCandidate(config.Default(), "local", config.LocalTextProfile, "")
	require.NoError(t, err)
	other := localTextSourceConfig(t, "http://127.0.0.1:12345", "synthetic", "prefix-free", "DOCBANK_TEST_STATUS_KEY")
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
	for _, outcome := range []string{"ready", "failed", "declined"} {
		t.Run(outcome, func(t *testing.T) {
			layout := home.Layout{Root: t.TempDir()}
			require.NoError(t, layout.Ensure())
			catalog, err := store.Open(t.Context(), layout.DBPath())
			require.NoError(t, err)
			defer func() { require.NoError(t, catalog.Close()) }()
			blobs, err := blob.New(store.NewPackCatalog(catalog), layout.BlobsDir())
			require.NoError(t, err)
			defer func() { require.NoError(t, blobs.Close()) }()
			cfg, err := localTextCandidate(config.Default(), "local", config.LocalTextProfile, "")
			require.NoError(t, err)
			bundle, err := configureEmbeddingRuntimeBundle(cfg)
			require.NoError(t, err)
			profiles, err := executableProcessingProfiles(cfg, bundle)
			require.NoError(t, err)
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
				setup := &processing.LocalTextSetup{Service: service, Selected: config.LocalTextProfile, Startup: func(context.Context, bool, string) error {
					close(entered)
					<-release
					if outcome == "failed" {
						return errors.New("startup failed")
					}
					return nil
				}}
				var phase atomic.Int32
				phase.Store(int32(phaseStarting))
				done := make(chan error, 1)
				var restartPending atomic.Bool
				go func() {
					done <- runLocalText(ctx, setup, true, false, true, &phase, &restartPending, slog.New(slog.DiscardHandler))
				}()
				synctest.Wait()
				if outcome == "declined" {
					require.NoError(t, <-done)
					require.Equal(t, phaseNone, inheritedPhase(phase.Load()))
					return
				}
				<-entered
				require.Equal(t, phaseStarting, inheritedPhase(phase.Load()))
				close(release)
				synctest.Wait()
				if outcome == "failed" {
					require.Error(t, <-done)
					require.Equal(t, phaseFailed, inheritedPhase(phase.Load()))
					require.True(t, restartPending.Load())
					return
				}
				require.Equal(t, phaseReady, inheritedPhase(phase.Load()))
			})
		})
	}
}

func TestDaemonStatusRunningProviderNeedsRestart(t *testing.T) {
	setupFakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/processing/local/status", r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"state":"on","active":true,"provider":"configured","server":"embed.example.test","download_bytes":0,"restart_required":true}`)
	})
	out, err := runCLI(t, "daemon", "status", "--json")
	require.NoError(t, err)
	var result struct {
		Meaning map[string]any `json:"search_by_meaning"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &result))
	require.Equal(t, "on", result.Meaning["state"])
	require.Equal(t, "configured", result.Meaning["provider"])
	require.Equal(t, "embed.example.test", result.Meaning["server"])
	require.Equal(t, true, result.Meaning["restart_required"])
}

func TestDaemonStatusMeaningWireValues(t *testing.T) {
	t.Run("photo setup", func(t *testing.T) {
		setupFakeDaemon(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"state":"on","active":true,"provider":"local","download_bytes":0,"restart_required":false,"photo_setup":"models_downloading"}`)
		})
		require.Equal(t, "models_downloading", readDaemonMeaning(t).PhotoSetup)
		out, err := runCLI(t, "daemon", "status")
		require.NoError(t, err)
		require.Contains(t, out, "Downloading photo models")
	})
	t.Run("stopped", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("DOCBANK_HOME", dir)
		out, err := runCLI(t, "daemon", "status", "--json")
		require.NoError(t, err)
		var status map[string]any
		require.NoError(t, json.Unmarshal([]byte(out), &status))
		require.Equal(t, false, status["running"])
		require.NotContains(t, status, "search_by_meaning")
	})

	t.Run("damaged record", func(t *testing.T) {
		setupFakeDaemon(t, func(http.ResponseWriter, *http.Request) { t.Error("unexpected API call") })
		records, err := daemonconn.RuntimeStore(os.Getenv("DOCBANK_HOME")).List()
		require.NoError(t, err)
		require.Len(t, records, 1)
		require.NoError(t, os.WriteFile(records[0].SourcePath, []byte("{damaged"), 0o600))
		out, err := runCLI(t, "daemon", "status", "--json")
		require.ErrorContains(t, err, "daemon runtime record is damaged")
		require.Empty(t, out)
	})
	for _, failure := range []string{"token", "address"} {
		t.Run(failure, func(t *testing.T) {
			setupFakeDaemon(t, func(http.ResponseWriter, *http.Request) { t.Error("unexpected API call") })
			root := os.Getenv("DOCBANK_HOME")
			records, err := daemonconn.RuntimeStore(root).List()
			require.NoError(t, err)
			require.Len(t, records, 1)
			rec := records[0]
			if failure == "token" {
				rec.Metadata["shutdown_token"] = "incorrect-token"
			} else {
				rec.Address = "127.0.0.1:0"
			}
			_, err = daemonconn.RuntimeStore(root).Write(rec)
			require.NoError(t, err)
			require.Equal(t, "unreadable", readDaemonMeaning(t).State)
		})
	}
	for _, tc := range []struct{ state, provider string }{{"future", ""}, {"on", ""}, {"on", "local"}, {"on", "ollama"}, {"on", "configured"}, {"on", "future-provider"}} {
		t.Run(tc.state+"/"+tc.provider, func(t *testing.T) {
			setupFakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "/api/v1/processing/local/status", r.URL.Path)
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprintf(w, `{"state":%q,"active":true,"provider":%q,"download_bytes":0,"restart_required":false}`, tc.state, tc.provider)
			})
			want := meaningStatus{State: "on", Provider: tc.provider}
			if tc.state == "future" || tc.provider == "future-provider" {
				want = meaningStatus{State: "unreadable"}
			}
			require.Equal(t, want, readDaemonMeaning(t))
		})
	}
}

func readDaemonMeaning(t *testing.T) meaningStatus {
	t.Helper()
	out, err := runCLI(t, "daemon", "status", "--json")
	require.NoError(t, err)
	var result struct {
		Running bool          `json:"running"`
		Meaning meaningStatus `json:"search_by_meaning"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &result))
	require.True(t, result.Running)
	return result.Meaning
}

func TestLocalTextStatusQueryConsent(t *testing.T) {
	homeDir := t.TempDir()
	t.Setenv("HOME", homeDir)
	t.Setenv("USERPROFILE", homeDir)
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
		cfg := localTextSourceConfig(t, "http://127.0.0.1:12345", "synthetic", "prefix-free", "DOCBANK_TEST_STATUS_KEY")
		bundle, err := configureEmbeddingRuntimeBundle(cfg)
		require.NoError(t, err)
		profiles, err := executableProcessingProfiles(cfg, bundle)
		require.NoError(t, err)
		approved := newService(profiles)
		setup := &processing.LocalTextSetup{Service: approved, Selected: "archive", Startup: func(context.Context, bool, string) error { return nil }}
		active, err := setup.InitializeInherited(t.Context(), false)
		require.NoError(t, err)
		require.True(t, active)
		approved.Stop()
		ranking := validDaemonRerankingConfig("zeroentropy")
		ranking.CredentialBinding = "credential:status-rerank"
		cfg.CredentialBindings["status-rerank"] = config.CredentialBindingConfig{EnvironmentVariable: "DOCBANK_TEST_RERANK_KEY"}
		recipe := cfg.ProcessingProfiles["archive"]
		recipe.Reranking = &ranking
		cfg.ProcessingProfiles["archive"] = recipe
		profiles, err = executableProcessingProfiles(cfg, bundle)
		require.NoError(t, err)
		service := newService(profiles)
		defer service.Stop()
		status, err := localTextStatus(t.Context(), profiles, service, &processing.LocalTextSetup{Service: service}, layout.Root, config.LocalTextConfig{}, false, true, false, phaseNone)
		require.NoError(t, err)
		require.Equal(t, "on", status.State)
		require.Equal(t, "configured", status.Provider)
	})
	t.Run("later approved binding", func(t *testing.T) {
		cfg := localTextSourceConfig(t, "http://127.0.0.1:12345", "synthetic", "prefix-free", "DOCBANK_TEST_STATUS_KEY")
		earlier := localTextSourceConfig(t, "http://127.0.0.1:11434", "synthetic", "prefix-free", "DOCBANK_TEST_STATUS_KEY")
		first, second := earlier.EmbeddingProfiles["semantic"], cfg.EmbeddingProfiles["semantic"]
		first.DisclosureFingerprint = processingHashForRuntimeTest("first-disclosure")
		second.DisclosureFingerprint = processingHashForRuntimeTest("second-disclosure")
		cfg.EmbeddingProfiles = map[string]config.EmbeddingProfileConfig{"a": first, "b": second}
		recipe := cfg.ProcessingProfiles["archive"]
		recipe.Embeddings = []string{"a", "b"}
		cfg.ProcessingProfiles["archive"] = recipe
		bundle, err := configureEmbeddingRuntimeBundle(cfg)
		require.NoError(t, err)
		profiles, err := executableProcessingProfiles(cfg, bundle)
		require.NoError(t, err)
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
		_, err = catalog.GrantConsent(t.Context(), store.ProcessingConsentGrantRequest{Principal: "daemon:operator", Scope: "document-processing", ProfileFingerprint: summary.Fingerprint, DisclosureFingerprint: disclosure, InputClasses: []string{"query_text"}})
		require.NoError(t, err)
		status, err := localTextStatus(t.Context(), profiles, service, &processing.LocalTextSetup{Service: service}, layout.Root, config.LocalTextConfig{}, false, true, false, phaseNone)
		require.NoError(t, err)
		require.Equal(t, "on", status.State)
		require.Equal(t, "configured", status.Provider)
	})
}
