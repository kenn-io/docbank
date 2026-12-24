package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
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
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/apiclient"
	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/home"
	"go.kenn.io/docbank/internal/localmodels"
	"go.kenn.io/docbank/internal/modelruntimetest"
	"go.kenn.io/docbank/internal/processing"
	"go.kenn.io/docbank/internal/store"
	kitdaemon "go.kenn.io/kit/daemon"
	"go.kenn.io/kit/embedlocal"
)

func TestLocalTextInstallWithoutPrompt(t *testing.T) {
	modelruntimetest.IsolateUserHome(t)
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

func TestLocalTextStaleSelectionLeavesDaemonAvailable(t *testing.T) {
	for _, tc := range []struct{ name, data string }{
		{"malformed", `{"version":1`},
		{"missing_profile", `{"version":1,"profile":"missing-profile","server":"auto"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("DOCBANK_HOME", root)
			modelruntimetest.IsolateUserHome(t)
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
			connection := daemonClient(t)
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
			modelruntimetest.IsolateUserHome(t)
			t.Setenv("DO_NOT_TRACK", "1")
			t.Setenv(daemonconn.EnvBackgroundDaemon, "1")
			root := t.TempDir()
			t.Setenv("DOCBANK_HOME", root)
			started, release := make(chan struct{}), make(chan struct{})
			releaseRequest := sync.OnceFunc(func() { close(release) })
			var once sync.Once
			var calls atomic.Int64
			ping := modelruntimetest.LocalTextDiscoveryHandler(embedlocal.Granite30MModel)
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
			modelruntimetest.RegisterLocalRuntime(t, server.URL)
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
				cfg, err := localmodels.TextCandidate(config.Default(), "local", "", embedlocal.Granite30MModel)
				require.NoError(t, err)
				profiles := modelruntimetest.RuntimeProfiles(t, cfg)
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
			require.NoError(t, localmodels.SaveTextChoice(root, config.LocalTextConfig{Profile: config.LocalTextProfile, Server: "local"}))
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

func runLocalProcessingNoninteractive(t *testing.T, model string, args ...string) (string, kitdaemon.RuntimeRecord, string) {
	t.Helper()
	bin := buildDocbank(t)
	modelruntimetest.IsolateUserHome(t)
	t.Setenv("DO_NOT_TRACK", "1")
	root := t.TempDir()
	t.Setenv("DOCBANK_HOME", root)
	server := httptest.NewServer(modelruntimetest.LocalTextDiscoveryHandler(model))
	t.Cleanup(server.Close)
	modelruntimetest.RegisterLocalRuntime(t, server.URL)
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
	choice, err := localmodels.ReadTextChoice(root)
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

func TestDaemonStatusConsentWithdrawal(t *testing.T) {
	modelruntimetest.IsolateUserHome(t)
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
			modelruntimetest.IsolateUserHome(t)
			root := t.TempDir()
			t.Setenv("DOCBANK_HOME", root)
			t.Setenv("DO_NOT_TRACK", "1")
			if shared {
				require.NoError(t, embedlocal.RecordChoice())
			}
			var held atomic.Bool
			release := make(chan struct{})
			discovery := modelruntimetest.LocalTextDiscoveryHandler(embedlocal.Granite30MModel)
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
			modelruntimetest.RegisterLocalRuntime(t, server.URL)
			stop, _ := startServeReady(t)
			defer stop()
			if shared {
				settleDaemon(t)
			}
			connection := daemonClient(t)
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
				connection = daemonClient(t)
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
			connection = daemonClient(t)
			defer func() { require.NoError(t, connection.Close()) }()
			status, err = connection.API().GetLocalTextStatus(t.Context())
			require.NoError(t, err)
			require.True(t, status.Active)
			require.False(t, status.Rebuilding)
		})
	}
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
	discovery := modelruntimetest.LocalTextDiscoveryHandler(embedlocal.Granite30MModel)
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
	modelruntimetest.RegisterLocalRuntime(t, server.URL)
	layout := home.Layout{Root: root}
	require.NoError(t, layout.Ensure())
	catalog, err := store.Open(t.Context(), layout.DBPath())
	require.NoError(t, err)
	blobs, err := blob.New(store.NewPackCatalog(catalog), layout.BlobsDir())
	require.NoError(t, err)
	node := storeFile(t, catalog, blobs, catalog.RootID(), "needle.txt", "synthetic needle document", "text/plain")
	cfg, err := config.Default().WithLocalText(embedlocal.TextModel)
	require.NoError(t, err)
	configured := modelruntimetest.RuntimeProfiles(t, cfg)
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
	require.NoError(t, localmodels.SaveTextChoice(root, config.LocalTextConfig{Profile: config.LocalTextProfile, Server: "local"}))
	stop, _ := startServeReady(t)
	defer stop()
	select {
	case <-started:
	case <-t.Context().Done():
		t.Fatal("test ended before Granite indexing started")
	}
	connection := daemonClient(t)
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

func TestDaemonStatusRunningProviderNeedsRestart(t *testing.T) {
	setupFakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/processing/local/status", r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"state":"on","active":true,"provider":"configured","server":"embed.example.test","download_bytes":0,"restart_required":true}`)
	})
	out := mustCLI(t, "daemon", "status", "--json")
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
		out := mustCLI(t, "daemon", "status")
		require.Contains(t, out, "Downloading photo models")
	})
	t.Run("stopped", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("DOCBANK_HOME", dir)
		out := mustCLI(t, "daemon", "status", "--json")
		status := decodeJSON[map[string]any](t, out)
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
	out := mustCLI(t, "daemon", "status", "--json")
	var result struct {
		Running bool          `json:"running"`
		Meaning meaningStatus `json:"search_by_meaning"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &result))
	require.True(t, result.Running)
	return result.Meaning
}
