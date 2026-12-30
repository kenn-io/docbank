package daemonserver_test

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document/media/mediatest"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/apiclient"
	"go.kenn.io/docbank/internal/daemonservertest"
	"go.kenn.io/docbank/internal/modelruntimetest"

	"go.kenn.io/docbank/internal/home"
	"go.kenn.io/kit/embedlocal"
)

func TestLocalTextSetupPreservesAudioCeiling(t *testing.T) {
	modelruntimetest.IsolateUserHome(t)
	t.Setenv("DOCBANK_TEST_DOCLING_KEY", daemonservertest.DoclingProviderKey)
	provider := daemonservertest.NewDoclingServer(t)
	var requests atomic.Int64
	discovery := modelruntimetest.LocalTextDiscoveryHandler(embedlocal.TextModel)
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		discovery.ServeHTTP(w, r)
	}))
	t.Cleanup(local.Close)
	modelruntimetest.RegisterLocalRuntime(t, local.URL)
	cfg, _ := modelruntimetest.DoclingASRProcessingConfig(t, provider.URL())
	embeddings := modelruntimetest.LocalTextSourceConfig(t, local.URL, "source-revision", "prefix-free", "DOCBANK_TEST_AUDIO_EMBED_KEY")
	cfg.EmbeddingProfiles = embeddings.EmbeddingProfiles
	maps.Copy(cfg.CredentialBindings, embeddings.CredentialBindings)
	recipe := cfg.ProcessingProfiles["asr"]
	recipe.Embeddings = []string{"semantic"}
	cfg.ProcessingProfiles["asr"] = recipe
	cfg.Media.MaxSourceBytes = 64
	require.NoError(t, cfg.Validate())
	layout := home.Layout{Root: t.TempDir()}
	require.NoError(t, layout.Ensure())
	daemonservertest.WriteEmbeddingConfig(t, layout.Root, cfg)
	file, err := os.OpenFile(filepath.Join(layout.Root, "config.toml"), os.O_APPEND|os.O_WRONLY, 0600)
	require.NoError(t, err)
	_, err = file.WriteString("\n[media]\nmax_source_bytes = 64\n")
	require.NoError(t, err)
	require.NoError(t, file.Close())
	// A saved selection survives consent revocation; Apply must grant approval
	// again before it can process this recipe.
	require.NoError(t, os.WriteFile(filepath.Join(layout.Root, "local-text.json"), []byte(`{"version":1,"profile":"asr","server":"local"}`), 0600))
	t.Setenv("DOCBANK_HOME", layout.Root)
	t.Setenv("DO_NOT_TRACK", "1")
	stop := daemonservertest.Start(t)
	defer stop()
	daemonservertest.WaitFor(t, layout.Root)
	connection := daemonservertest.Client(t)
	defer func() { require.NoError(t, connection.Close()) }()
	daemonservertest.Settle(t)
	require.Zero(t, requests.Load(), "startup must not contact the helper without consent")
	status, err := connection.API().GetLocalTextStatus(t.Context())
	require.NoError(t, err)
	require.False(t, status.Active, "restoring a saved recipe must not grant consent")
	content := mediatest.WAV()
	_, err = connection.Upload(t.Context(), 1, "recording.wav", "audio/wav", fmt.Sprintf("%x", sha256.Sum256(content)), int64(len(content)), bytes.NewReader(content))
	require.NoError(t, err)
	node := daemonservertest.ResolveNode(t, connection, "/recording.wav")
	ordinary, err := connection.API().PlanDocumentProcessing(t.Context(), &apiclient.PlanDocumentProcessingRequestOptions{Body: &api.ProcessingPlanRequest{Selector: api.ProcessingSelector{Profile: "asr", NodeID: node.ID, ContentVersionID: node.CurrentVersionID}}})
	require.NoError(t, err)
	require.Equal(t, "source_bytes_exceeded", ordinary.RenditionIneligibleReason)
	plan, err := connection.API().PlanLocalText(t.Context(), &apiclient.PlanLocalTextRequestOptions{Body: &api.LocalTextPlanRequest{Server: "local"}})
	require.NoError(t, err)
	require.Equal(t, "asr", plan.Profile)
	_, applyErr := connection.API().ApplyLocalText(t.Context(), &apiclient.ApplyLocalTextRequestOptions{Body: &api.LocalTextApplyRequest{Server: "local", PlanFingerprint: plan.Fingerprint, Consent: true}})
	require.Zero(t, provider.Submissions.Load(), "setup must preserve the ordinary processing source-size ceiling")
	require.NoError(t, applyErr)
}
