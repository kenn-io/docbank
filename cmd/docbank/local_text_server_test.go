package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json/v2"
	"fmt"
	"image/color"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/kenn-io/kennembed/embedserver"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/apiclient"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/home"
	"go.kenn.io/docbank/internal/localmodels"
	"go.kenn.io/docbank/internal/modelruntimetest"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/kit/embedlocal"
	"go.kenn.io/kit/secretref"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document/media/mediatest"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/processing"
)

func TestLocalTextServerDaemonRestart(t *testing.T) {
	bin := buildDocbank(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", os.Getenv("HOME"))
	t.Setenv("DO_NOT_TRACK", "1")
	t.Setenv("DOCBANK_TEST_SOURCE_KEY", "synthetic")
	const key = "synthetic-embedding-token"
	handler := http.StripPrefix("/api/v1/servers/example", embedserver.Handler(modelruntimetest.ServerTestBackend{}, []string{"gemini-embedding-2"}))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer wrong-key" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+key {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		handler.ServeHTTP(w, r)
	}))
	defer server.Close()
	root := t.TempDir()
	t.Setenv("DOCBANK_HOME", root)
	cfg := modelruntimetest.LocalTextSourceConfig(t, "http://127.0.0.1:12345", "source-revision", "prefix-free", "DOCBANK_TEST_SOURCE_KEY")
	cfg = modelruntimetest.AddSyntheticVoyageMedia(t, root, cfg)
	mixed := cfg.ProcessingProfiles["archive"]
	mixed.Embeddings = append(mixed.Embeddings, "media")
	cfg.ProcessingProfiles["mixed"] = mixed
	unused := cfg.ProcessingProfiles["archive"]
	unused.ConsentFingerprint = fmt.Sprintf("%x", sha256.Sum256([]byte("unused-consent")))
	cfg.ProcessingProfiles["unused"] = unused
	writeDaemonEmbeddingConfig(t, root, cfg)
	configPath := filepath.Join(root, "config.toml")
	configData, err := os.ReadFile(configPath)
	require.NoError(t, err)
	require.Contains(t, string(configData), "[embedding_profiles.media.runtime]\n")
	configData = bytes.Replace(configData, []byte("[embedding_profiles.media.runtime]\n"), []byte(fmt.Sprintf("[embedding_profiles.media.runtime]\ncapability_manifest = %q\n", cfg.EmbeddingProfiles["media"].Runtime.CapabilityManifest)), 1)
	require.NoError(t, os.WriteFile(configPath, configData, 0600))
	start := func() {
		output, err := exec.CommandContext(t.Context(), bin, "daemon", "start").CombinedOutput()
		require.NoError(t, err, string(output))
	}
	stop := func() { _, err := daemonconn.Stop(context.Background(), root); require.NoError(t, err) }
	t.Cleanup(func() { _, _ = daemonconn.Stop(context.Background(), root) })
	start()
	waitForDaemon(t, root)
	connection, err := daemonconn.Ensure(t.Context())
	require.NoError(t, err)
	layout, err := home.Resolve()
	require.NoError(t, err)
	catalog, err := store.Open(t.Context(), layout.DBPath())
	require.NoError(t, err)
	rootID := catalog.RootID()
	require.NoError(t, catalog.Close())
	var mixedSelector api.ProcessingSelector
	for _, item := range []struct{ name, mime, profile, content string }{
		{"before.txt", "text/plain", "archive", "existing text"},
		{"before.png", "image/png", "photos", string(mediatest.PNG(16, 16, color.White))},
		{"mixed.png", "image/png", "mixed", string(mediatest.PNG(16, 16, color.White))},
	} {
		hash := fmt.Sprintf("%x", sha256.Sum256([]byte(item.content)))
		receipt, err := connection.Upload(t.Context(), rootID, item.name, item.mime, hash, int64(len(item.content)), strings.NewReader(item.content))
		require.NoError(t, err)
		selector := api.ProcessingSelector{Profile: item.profile, NodeID: receipt.Node.ID, ContentVersionID: receipt.Node.CurrentVersionID}
		if item.profile == "mixed" {
			mixedSelector = selector
		}
		review, err := connection.API().PlanDocumentProcessing(t.Context(), &apiclient.PlanDocumentProcessingRequestOptions{Body: &api.ProcessingPlanRequest{Selector: selector}})
		require.NoError(t, err)
		_, err = connection.API().GrantDocumentProcessingConsent(t.Context(), &apiclient.GrantDocumentProcessingConsentRequestOptions{Body: &api.ProcessingConsentGrantRequest{Selector: selector, PlanFingerprint: review.Fingerprint}})
		require.NoError(t, err)
	}
	report, err := connection.API().ReportLocalTextLanes(t.Context(), &apiclient.ReportLocalTextLanesRequestOptions{Body: &api.LocalTextPlanRequest{Server: "auto", EmbeddingServer: server.URL + "/api/v1/servers/example", EmbeddingModel: "gemini-embedding-2", EmbeddingDimensions: 2}})
	require.NoError(t, err)
	require.True(t, slices.ContainsFunc(report.Lanes, func(lane processing.LocalTextLane) bool {
		return lane.Profile == "photos" && lane.Binding == "media-kit"
	}), "report must include the selected Kit media binding")
	require.NoError(t, connection.Close())
	args := []string{"processing", "local", "--embedding-server", server.URL + "/api/v1/servers/example", "--embedding-model", "gemini-embedding-2", "--embedding-dimensions", "2"}
	wrong := filepath.Join(root, "wrong.key")
	require.NoError(t, secretref.WriteFile(wrong, "wrong-key"))
	for _, attempt := range [][]string{args, append(args, "--embedding-api-key-file", wrong)} {
		output, err := exec.CommandContext(t.Context(), bin, attempt...).CombinedOutput()
		require.Error(t, err)
		require.Contains(t, string(output), "embedding_access_refused")
		require.Contains(t, string(output), "the embedding server refused access")
		require.Contains(t, string(output), "allows requests from this computer")
		require.Contains(t, string(output), "--embedding-api-key-file")
		require.NotContains(t, string(output), "running and reachable")
		require.NoFileExists(t, filepath.Join(root, "local-text.json"))
	}
	output, err := exec.CommandContext(t.Context(), bin, append(args, "--embedding-api-key-file", "relative.key")...).CombinedOutput()
	require.Error(t, err)
	require.Contains(t, string(output), "absolute server path or start with ~/")
	keyFile := filepath.Join(root, "api.key")
	args = append(args, "--embedding-api-key-file", keyFile)
	output, err = exec.CommandContext(t.Context(), bin, args...).CombinedOutput()
	require.Error(t, err)
	require.Contains(t, string(output), "file is missing")
	require.NoFileExists(t, filepath.Join(root, "local-text.json"))
	require.NoError(t, secretref.WriteFile(keyFile, key))
	output, err = exec.CommandContext(t.Context(), bin, args...).CombinedOutput()
	require.NoError(t, err, string(output))
	t.Logf("terminal output:\n%s", output)
	require.Contains(t, string(output), "profiles:    archive, mixed, photos\n")
	require.Contains(t, string(output), "kept:        mixed: "+localmodels.VoyageMediaRetained+"\n")
	require.Contains(t, string(output), "kept:        photos: "+localmodels.VoyageMediaRetained+"\n")
	require.Contains(t, string(output), "Switched to the embedding server.")
	choice, err := localmodels.ReadTextChoice(root)
	require.NoError(t, err)
	require.Equal(t, []string{"archive", "mixed", "photos"}, slices.Sorted(maps.Keys(choice.Targets)))
	require.Equal(t, keyFile, choice.Targets["archive"].Target.APIKeyFile)
	refusal, err := exec.CommandContext(t.Context(), bin, "processing", "local", "--server", "local").CombinedOutput()
	require.Error(t, err)
	t.Logf("local switch refusal:\n%s", refusal)
	require.Contains(t, string(refusal), "embedding server is selected; remove local-text.json")
	preserved, err := localmodels.ReadTextChoice(root)
	require.NoError(t, err)
	require.Equal(t, choice, preserved)
	stop()
	cfg.EmbeddingProfiles["media-kit"] = cfg.EmbeddingProfiles["semantic"]
	writeDaemonEmbeddingConfig(t, root, cfg)
	configData, err = os.ReadFile(configPath)
	require.NoError(t, err)
	configData = bytes.Replace(configData, []byte("[embedding_profiles.media.runtime]\n"), []byte(fmt.Sprintf("[embedding_profiles.media.runtime]\ncapability_manifest = %q\n", cfg.EmbeddingProfiles["media"].Runtime.CapabilityManifest)), 1)
	require.NoError(t, os.WriteFile(configPath, configData, 0600))
	stopInProcess := startServe(t)
	defer stopInProcess()
	waitForDaemon(t, root)
	connection, err = daemonconn.Ensure(t.Context())
	require.NoError(t, err)
	text := "lease renewal document"
	hash := fmt.Sprintf("%x", sha256.Sum256([]byte(text)))
	textReceipt, err := connection.Upload(t.Context(), rootID, "new.txt", "text/plain", hash, int64(len(text)), strings.NewReader(text))
	require.NoError(t, err)
	imageData := mediatest.PNG(16, 16, color.Black)
	imageHash := fmt.Sprintf("%x", sha256.Sum256(imageData))
	imageReceipt, err := connection.Upload(t.Context(), rootID, "image.png", "image/png", imageHash, int64(len(imageData)), bytes.NewReader(imageData))
	require.NoError(t, err)
	settleDaemon(t)
	imageSelector := api.ProcessingSelector{Profile: "photos", NodeID: imageReceipt.Node.ID, ContentVersionID: imageReceipt.Node.CurrentVersionID}
	imagePlan, err := connection.API().PlanDocumentProcessing(t.Context(), &apiclient.PlanDocumentProcessingRequestOptions{Body: &api.ProcessingPlanRequest{Selector: imageSelector}})
	require.NoError(t, err)
	imageJob, err := connection.StartProcessing(t.Context(), api.StartProcessingRequest{Selector: imageSelector, PlanFingerprint: imagePlan.Fingerprint}, imagePlan.ProfileFingerprint)
	require.NoError(t, err)
	imageStatus, err := connection.ProcessingStatus(t.Context(), imageJob.ID)
	require.NoError(t, err)
	require.Equal(t, "completed", imageStatus.State)
	imageResults, err := connection.SearchDocuments(t.Context(), api.DocumentSearchRequest{Profile: "photos", Query: "image", Mode: "semantic", Limit: 5, Scope: &api.DocumentSearchScope{Kind: "all_live"}})
	require.NoError(t, err)
	cliSearch, err := exec.CommandContext(t.Context(), bin, "search", "image", "--mode", "semantic", "--profile", "photos", "--source-version", imageReceipt.Node.CurrentVersionID, "--json").CombinedOutput()
	require.NoError(t, err, string(cliSearch))
	require.Contains(t, string(cliSearch), "image.png")
	var imageIDs []int64
	for _, item := range imageResults.Results {
		imageIDs = append(imageIDs, item.NodeID)
	}
	require.Contains(t, imageIDs, imageReceipt.Node.ID)
	mixedMedia, err := connection.SearchDocuments(t.Context(), api.DocumentSearchRequest{Profile: "mixed", BindingID: "media-kit", Query: "image", Mode: "semantic", Limit: 10, Scope: &api.DocumentSearchScope{Kind: "all_live"}})
	require.NoError(t, err)
	require.True(t, slices.ContainsFunc(mixedMedia.Results, func(result api.DocumentSearchResult) bool { return result.NodeID == mixedSelector.NodeID }), "setup must index the existing mixed-profile image")
	textResults, err := connection.SearchDocuments(t.Context(), api.DocumentSearchRequest{Profile: "archive", Query: "lease renewal", Mode: "semantic", Limit: 2, Scope: &api.DocumentSearchScope{Kind: "all_live"}})
	require.NoError(t, err)
	var textIDs []int64
	for _, item := range textResults.Results {
		textIDs = append(textIDs, item.NodeID)
	}
	require.Contains(t, textIDs, textReceipt.Node.ID)
	mixedText, err := connection.SearchDocuments(t.Context(), api.DocumentSearchRequest{Profile: "mixed", BindingID: "semantic", Query: "lease renewal", Mode: "semantic", Limit: 10, Scope: &api.DocumentSearchScope{Kind: "all_live"}})
	require.NoError(t, err)
	require.True(t, slices.ContainsFunc(mixedText.Results, func(result api.DocumentSearchResult) bool { return result.NodeID == textReceipt.Node.ID }), "mixed-profile text indexing must continue")
	reject := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	defer reject.Close()
	refusedOutput, err := exec.CommandContext(t.Context(), bin, "processing", "local", "--embedding-server", reject.URL, "--embedding-model", "gemini-embedding-2", "--embedding-dimensions", "2").CombinedOutput()
	require.Error(t, err)
	t.Logf("server refusal output:\n%s", refusedOutput)
	require.NotContains(t, string(refusedOutput), "processing consent was saved")
	require.Contains(t, string(refusedOutput), "embedding server choice was not saved.")
	require.NotContains(t, string(refusedOutput), "--embedding-api-key-file")
	after, err := localmodels.ReadTextChoice(root)
	require.NoError(t, err)
	require.Equal(t, choice, after)
	secondServer := httptest.NewServer(embedserver.Handler(modelruntimetest.ServerTestBackend{}, []string{"gemini-embedding-2"}))
	defer secondServer.Close()
	validBody := &api.LocalTextPlanRequest{Server: "auto", EmbeddingServer: secondServer.URL, EmbeddingModel: "gemini-embedding-2", EmbeddingDimensions: 2}
	secondBody := &api.LocalTextPlanRequest{Server: "auto", EmbeddingServer: server.URL, EmbeddingModel: "text-model", EmbeddingDimensions: 2}
	secondPlan, err := connection.API().PlanLocalText(t.Context(), &apiclient.PlanLocalTextRequestOptions{Body: secondBody})
	require.NoError(t, err)
	validPlan, err := connection.API().PlanLocalText(t.Context(), &apiclient.PlanLocalTextRequestOptions{Body: validBody})
	require.NoError(t, err)
	_, err = connection.API().ApplyLocalText(t.Context(), &apiclient.ApplyLocalTextRequestOptions{Body: &api.LocalTextApplyRequest{Server: validBody.Server, EmbeddingServer: validBody.EmbeddingServer, EmbeddingModel: validBody.EmbeddingModel, EmbeddingDimensions: validBody.EmbeddingDimensions, PlanFingerprint: validPlan.Fingerprint, Consent: true}})
	require.NoError(t, err)
	t.Run("pending restart", func(t *testing.T) {
		_, err := connection.API().PlanLocalText(t.Context(), &apiclient.PlanLocalTextRequestOptions{Body: secondBody})
		require.ErrorContains(t, err, "restart")
		_, err = connection.API().ApplyLocalText(t.Context(), &apiclient.ApplyLocalTextRequestOptions{Body: &api.LocalTextApplyRequest{Server: secondBody.Server, EmbeddingServer: secondBody.EmbeddingServer, EmbeddingModel: secondBody.EmbeddingModel, EmbeddingDimensions: secondBody.EmbeddingDimensions, PlanFingerprint: secondPlan.Fingerprint, Consent: true}})
		require.ErrorContains(t, err, "restart")
	})
	require.NoError(t, connection.Close())
	stopInProcess()
	start()
	textServer := httptest.NewServer(embedserver.Handler(modelruntimetest.ServerTestBackend{}, []string{embedlocal.Nemotron35Embed8BModel}))
	defer textServer.Close()
	output, err = exec.CommandContext(t.Context(), bin, "processing", "local", "--embedding-server", textServer.URL, "--embedding-model", embedlocal.Nemotron35Embed8BModel, "--embedding-dimensions", "4096").CombinedOutput()
	require.NoError(t, err, string(output))
	stop()
	stopAfterSwitch := startServe(t)
	defer stopAfterSwitch()
	connection, err = daemonconn.Ensure(t.Context())
	require.NoError(t, err)
	settleDaemon(t)
	imageStatus, err = connection.ProcessingStatus(t.Context(), imageJob.ID)
	require.NoError(t, err)
	require.Equal(t, "completed", imageStatus.State, "historical media work stays complete after the switch: %+v", imageStatus)
	newImage := mediatest.PNG(16, 16, color.RGBA{R: 255, A: 255})
	newImageHash := fmt.Sprintf("%x", sha256.Sum256(newImage))
	newImageReceipt, err := connection.Upload(t.Context(), rootID, "after-switch.png", "image/png", newImageHash, int64(len(newImage)), bytes.NewReader(newImage))
	require.NoError(t, err)
	settleDaemon(t)
	imageResults, err = connection.SearchDocuments(t.Context(), api.DocumentSearchRequest{Profile: "photos", Query: "image", Mode: "semantic", Limit: 5, Scope: &api.DocumentSearchScope{Kind: "all_live"}})
	require.NoError(t, err)
	imageIDs = nil
	for _, item := range imageResults.Results {
		imageIDs = append(imageIDs, item.NodeID)
	}
	require.Contains(t, imageIDs, imageReceipt.Node.ID)
	require.Contains(t, imageIDs, newImageReceipt.Node.ID)
	mixedMedia, err = connection.SearchDocuments(t.Context(), api.DocumentSearchRequest{Profile: "mixed", BindingID: "media-kit", Query: "image", Mode: "semantic", Limit: 10, Scope: &api.DocumentSearchScope{Kind: "all_live"}})
	require.NoError(t, err)
	require.True(t, slices.ContainsFunc(mixedMedia.Results, func(result api.DocumentSearchResult) bool { return result.NodeID == newImageReceipt.Node.ID }), "later imports must be indexed by the mixed profile")
	mixedPlan, err := connection.API().PlanDocumentProcessing(t.Context(), &apiclient.PlanDocumentProcessingRequestOptions{Body: &api.ProcessingPlanRequest{Selector: mixedSelector}})
	require.NoError(t, err)
	var actualMediaEndpoint, textEndpoint string
	for _, hop := range mixedPlan.Flow {
		if hop.Capability == "embedding" && slices.Contains(hop.InputClasses, "original_file") && hop.ProviderID == "openai-compatible.embeddings-v1" {
			actualMediaEndpoint = hop.RuntimeDisclosure.Endpoint
		}
		if hop.Capability == "embedding" && slices.Contains(hop.InputClasses, "rendition_chunk") {
			textEndpoint = hop.RuntimeDisclosure.Endpoint
		}
	}
	require.Equal(t, secondServer.URL, actualMediaEndpoint)
	require.Equal(t, textServer.URL, textEndpoint)
	nemotronResults, err := connection.SearchDocuments(t.Context(), api.DocumentSearchRequest{Profile: "archive", Query: "lease renewal", Mode: "semantic", Limit: 10, Scope: &api.DocumentSearchScope{Kind: "all_live"}})
	require.NoError(t, err)
	require.True(t, slices.ContainsFunc(nemotronResults.Results, func(result api.DocumentSearchResult) bool { return result.NodeID == textReceipt.Node.ID }), "selecting Nemotron must rebuild semantic search over existing extracted file text")
	require.NoError(t, connection.Close())
	stopAfterSwitch()
}

func TestLocalTextServerFlags(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", os.Getenv("HOME"))
	t.Setenv("DOCBANK_HOME", t.TempDir())
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--embedding-api-key-file", "key"}, "must be provided together"},
		{[]string{"--embedding-server", "http://example.test", "--embedding-model", "model", "--embedding-dimensions", "2", "--embedding-api-key-file="}, "--embedding-api-key-file needs a file path"},
		{[]string{"--embedding-server", "http://example.test"}, "must be provided together"},
		{[]string{"--embedding-server", "http://example.test", "--embedding-model", "model", "--embedding-dimensions", "2", "--server", "auto"}, "cannot be combined"},
	} {
		cmd := newProcessingLocalCommand()
		cmd.SetArgs(tc.args)
		require.ErrorContains(t, cmd.Execute(), tc.want)
	}
}

func TestSharedEmbeddingServer(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", os.Getenv("HOME"))
	t.Setenv("DO_NOT_TRACK", "1")
	root := t.TempDir()
	t.Setenv("DOCBANK_HOME", root)
	var mu sync.Mutex
	models := map[string]int{}
	handler := embedserver.Handler(modelruntimetest.ServerTestBackend{}, []string{"text-model", "text-model-2"})
	server := httptest.NewServer(http.StripPrefix("/api/v1/servers/alpha", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
			http.Error(w, "failed to read request body", http.StatusBadRequest)
			return
		}
		var request struct {
			Model string `json:"model"`
		}
		if json.Unmarshal(body, &request) == nil && request.Model != "" {
			mu.Lock()
			models[request.Model]++
			mu.Unlock()
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		handler.ServeHTTP(w, r)
	})))
	t.Cleanup(server.Close)
	record := func(model string, apps ...string) {
		t.Helper()
		current, _, err := embedlocal.ServerFor(localmodels.SharedChoiceApp)
		require.NoError(t, err)
		current.URL, current.Model, current.Dimensions, current.Apps = server.URL+"/api/v1/servers/alpha", model, 2, apps
		require.NoError(t, embedlocal.RecordServer(t.Context(), current))
	}
	var connection *daemonconn.Connection
	var stop func()
	start := func() {
		t.Helper()
		var err error
		stop, _ = startServeReady(t)
		connection, err = daemonconn.Ensure(t.Context())
		require.NoError(t, err)
		settleDaemon(t)
	}
	restart := func() {
		t.Helper()
		require.NoError(t, connection.Close())
		stop()
		waitForDaemonStop(t, root)
		start()
	}
	status := func() api.LocalTextStatus {
		t.Helper()
		status, err := connection.API().GetLocalTextStatus(t.Context())
		require.NoError(t, err)
		return *status
	}

	start()
	layout, err := home.Resolve()
	require.NoError(t, err)
	catalog, err := store.Open(t.Context(), layout.DBPath())
	require.NoError(t, err)
	rootID := catalog.RootID()
	require.NoError(t, catalog.Close())
	text := "lease renewal document"
	receipt, err := connection.Upload(t.Context(), rootID, "lease.txt", "text/plain", fmt.Sprintf("%x", sha256.Sum256([]byte(text))), int64(len(text)), strings.NewReader(text))
	require.NoError(t, err)
	settleDaemon(t)
	found := func() bool {
		t.Helper()
		results, err := connection.SearchDocuments(t.Context(), api.DocumentSearchRequest{Profile: config.LocalTextProfile, Query: "lease renewal", Mode: "semantic", Limit: 5, Scope: &api.DocumentSearchScope{Kind: "all_live"}})
		require.NoError(t, err)
		return slices.ContainsFunc(results.Results, func(result api.DocumentSearchResult) bool { return result.NodeID == receipt.Node.ID })
	}

	record("text-model", "other-app")
	restart()
	require.False(t, status().Active, "a server that doesn't list Docbank is ignored")

	record("text-model", localmodels.SharedChoiceApp)
	restart()
	got := status()
	require.True(t, got.Active)
	require.Equal(t, strings.TrimPrefix(server.URL, "http://")+"/api/v1/servers/alpha", got.Server)
	require.NoFileExists(t, filepath.Join(root, "local-text.json"))
	require.True(t, found(), "the existing document is embedded after restart")

	record("text-model-2", localmodels.SharedChoiceApp)
	restart()
	defer func() { require.NoError(t, connection.Close()); stop() }()
	require.True(t, status().Active)
	mu.Lock()
	newModel := models["text-model-2"]
	mu.Unlock()
	require.Positive(t, newModel)
	require.True(t, found(), "the existing document is embedded with the new model")
}
func TestLocalTextReportCLI(t *testing.T) {
	t.Run("unavailable", func(t *testing.T) {
		t.Setenv("DOCBANK_HOME", filepath.Join(t.TempDir(), "absent"))
		out, err := runCLI(t, "processing", "local", "--dry-run", "--json")
		require.NoError(t, err)
		require.JSONEq(t, `{"available":false,"reason":"daemon_unavailable"}`, out)
		_, err = os.Stat(os.Getenv("DOCBANK_HOME"))
		require.ErrorIs(t, err, os.ErrNotExist)
	})
	t.Run("flag pairing", func(t *testing.T) {
		for _, flag := range []string{"--dry-run", "--json"} {
			cmd := newProcessingLocalCommand()
			cmd.SetArgs([]string{flag})
			require.ErrorContains(t, cmd.Execute(), "must be provided together")
		}
	})
	for _, tc := range []struct{ name, response, want string }{
		{"running", `{"lanes":[{"profile":"pdf","binding":"chunk","input_kind":"text","provider":"example","model":"model","endpoint":"https://example.com/v1","dimensions":2,"existing":true,"moves":true,"reason":""}]}`, `{"available":true,"lanes":[{"profile":"pdf","binding":"chunk","input_kind":"text","provider":"example","model":"model","endpoint":"https://example.com/v1","dimensions":2,"existing":true,"moves":true,"reason":""}]}`},
		{"reason passthrough", `{"lanes":[],"reason":"processing profile is not configured"}`, `{"available":true,"lanes":[],"reason":"processing profile is not configured"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupFakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "/api/v1/processing/local/lanes", r.URL.Path)
				assert.Equal(t, http.MethodPost, r.Method)
				var body api.LocalTextPlanRequest
				if assert.NoError(t, json.UnmarshalRead(r.Body, &body)) {
					assert.Equal(t, api.LocalTextPlanRequest{Server: "auto", EmbeddingServer: "https://192.0.2.1/v1", EmbeddingModel: "model", EmbeddingDimensions: 2}, body)
				}
				w.Header().Set("Content-Type", "application/json")
				_, err := io.WriteString(w, tc.response)
				assert.NoError(t, err)
			})
			out, err := runCLI(t, "processing", "local", "--dry-run", "--json", "--embedding-server", "https://192.0.2.1/v1", "--embedding-model", "model", "--embedding-dimensions", "2")
			require.NoError(t, err)
			require.JSONEq(t, tc.want, out)
		})
	}
}
