package modelruntime_test

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document/media/mediatest"
	"go.kenn.io/docbank/document/mistral"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/apiclient"
	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/modelruntime"
	"go.kenn.io/docbank/internal/modelruntimetest"
	"go.kenn.io/docbank/internal/processing"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/kit/safefileio"
)

func TestExecutableProcessingProfilesRegistersMistralOCR(t *testing.T) {
	cfg, descriptor := modelruntimetest.MistralOCRProcessingConfig(t)
	require.NoError(t, cfg.Validate())
	profiles, err := modelruntime.ExecutableProcessingProfiles(cfg, modelruntime.EmbeddingRuntimeBundle{})
	require.NoError(t, err)
	require.Equal(t, descriptor, profiles["documents"].RenditionProvider.Descriptor())
	disclosure := profiles["documents"].RenditionDisclosure
	require.Equal(t, "docbank-mistral-ocr/v1", disclosure.ImmediateProcessor)
	require.Equal(t, "mistral.ocr-v1", disclosure.UltimateProcessor)
	require.Equal(t, "https://api.eu.mistral.ai", disclosure.Endpoint)
	require.Equal(t, strings.Repeat("2", 64), disclosure.Deployment)
	require.Equal(t, mistral.DefaultModel, disclosure.Model)
}

func TestMistralOCRRuntimeManifest(t *testing.T) {
	cfg, _ := modelruntimetest.MistralOCRProcessingConfig(t)
	cfg.RenditionProfiles["documents"].Runtime.CapabilityManifest = filepath.Join(t.TempDir(), "missing.json")
	_, err := modelruntime.ExecutableProcessingProfiles(cfg, modelruntime.EmbeddingRuntimeBundle{})
	require.ErrorContains(t, err, "manifest is unavailable")
	cfg.ProcessingProfiles = nil
	profiles, err := modelruntime.ExecutableProcessingProfiles(cfg, modelruntime.EmbeddingRuntimeBundle{})
	require.NoError(t, err)
	require.Empty(t, profiles)
}

func TestMistralPasswordFileProcessing(t *testing.T) {
	cfg, _ := modelruntimetest.MistralOCRProcessingConfig(t)
	path := filepath.Join(t.TempDir(), "passwords")
	require.NoError(t, os.Chmod(filepath.Dir(path), 0o700))
	cfg.Media.PDFPasswordsFile = path
	file, err := safefileio.CreatePrivateFile(path)
	require.NoError(t, err)
	_, err = file.WriteString("wrong\nopen\n")
	require.NoError(t, err)
	require.NoError(t, file.Close())
	source, err := mediatest.EncryptedPDF(t.Context(), "open", "owner", 256)
	require.NoError(t, err)
	transport := processMistralOCRSource(t, cfg, "statement.pdf", source)
	transport.Mu.Lock()
	requests := transport.Requests
	transport.Mu.Unlock()
	require.Equal(t, 1, requests)
}

// A scanned PDF holds JPEG page images and no text. Local inspection bounds
// the images and sends the original bytes to Mistral unchanged.
func TestMistralOCRProcessesScannedJPEGPDF(t *testing.T) {
	cfg, _ := modelruntimetest.MistralOCRProcessingConfig(t)
	source := mediatest.PDFTextPages([]string{""}, false)
	transport := processMistralOCRSource(t, cfg, "scan.pdf", source)
	transport.Mu.Lock()
	defer transport.Mu.Unlock()
	require.Equal(t, 1, transport.Requests)
	require.Equal(t, source, transport.Uploaded)
}

// processMistralOCRSource plans and runs one PDF through the daemon API with
// a recording Mistral transport. It requires an eligible plan and a completed run.
func processMistralOCRSource(t *testing.T, cfg config.Config, filename string, source []byte) *modelruntimetest.RecordingOCRTransport {
	t.Helper()
	t.Setenv("DOCBANK_TEST_MISTRAL_OCR_KEY", "synthetic-key")
	transport := &modelruntimetest.RecordingOCRTransport{}
	profiles, err := modelruntime.ExecutableProcessingProfiles(cfg, modelruntime.EmbeddingRuntimeBundle{})
	require.NoError(t, err)
	bound, ok := profiles["documents"].RenditionProvider.(*modelruntime.ConfiguredRenditionProvider)
	require.True(t, ok)
	adapter, err := modelruntime.ResolveRenditionAdapter(cfg.RenditionProfiles["documents"])
	require.NoError(t, err)
	bound.RenditionProvider, err = adapter.NewProvider(modelruntime.EnvironmentCredentialSecrets{Variables: map[string]string{"docling": "DOCBANK_TEST_MISTRAL_OCR_KEY"}}, &http.Client{Transport: transport})
	require.NoError(t, err)
	root := t.TempDir()
	catalog, err := store.Open(t.Context(), filepath.Join(root, "docbank.db"))
	require.NoError(t, err)
	defer func() { require.NoError(t, catalog.Close()) }()
	blobs, err := blob.New(store.NewPackCatalog(catalog), filepath.Join(root, "blobs"))
	require.NoError(t, err)
	defer func() { require.NoError(t, blobs.Close()) }()
	written, err := blobs.WriteDetailedContext(t.Context(), bytes.NewReader(source))
	require.NoError(t, err)
	encoding, err := written.EncodingName()
	require.NoError(t, err)
	node, err := catalog.CreateFile(t.Context(), catalog.RootID(), filename, written.Hash, written.Size, "application/pdf", corestore.BlobPhysical{Encoding: encoding, StoredBytes: written.StoredSize})
	require.NoError(t, err)
	service, err := processing.NewService(t.Context(), processing.ServiceConfig{Catalog: catalog, Blobs: blobs, Gate: api.NewOperationGate(), Profiles: profiles, SpoolDirectory: t.TempDir(), Lifecycle: t.Context()})
	require.NoError(t, err)
	defer func() { require.NoError(t, service.Shutdown(context.Background())) }()
	cfg.Server.APIKey = "synthetic-key"
	server := api.NewServer(api.Deps{Store: catalog, Blobs: blobs, VaultRoot: root, Cfg: cfg, Processing: service})
	defer server.Close()
	endpoint := httptest.NewServer(server.Handler())
	defer endpoint.Close()
	daemon := daemonconn.New(endpoint.URL, cfg.Server.APIKey)
	defer func() { require.NoError(t, daemon.Close()) }()
	selector := api.ProcessingSelector{NodeID: node.ID, ContentVersionID: node.CurrentVersionID, Profile: "documents"}
	plan, err := daemon.API().PlanDocumentProcessing(t.Context(), &apiclient.PlanDocumentProcessingRequestOptions{Body: &api.ProcessingPlanRequest{Selector: selector}})
	require.NoError(t, err)
	require.Empty(t, plan.RenditionIneligibleReason)
	// The stream's terminal event arrives once the run has finished.
	stream, err := daemon.StartProcessingStream(t.Context(), api.StartProcessingRequest{Selector: selector, PlanFingerprint: plan.Fingerprint, Consent: true}, plan.ProfileFingerprint)
	require.NoError(t, err)
	_, err = stream.Next()
	require.NoError(t, err)
	terminal, err := stream.Next()
	require.NoError(t, err)
	require.NotNil(t, terminal.Status)
	require.Equal(t, "completed", terminal.Status.State)
	return transport
}
