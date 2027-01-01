package main

import (
	"image/color"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/media/mediatest"
	"go.kenn.io/docbank/document/vision"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/apiclient"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/daemonservertest"
	"go.kenn.io/docbank/internal/modelruntimetest"
)

func TestDaemonDescribesAPhotoWithAConfiguredVisionProfile(t *testing.T) {
	daemon, _, asset := startVisionDaemonWithPhoto(t, vision.ProviderID, `{"caption":"A white panorama.","tags":["panorama"],"visible_text":""}`)
	daemonservertest.Settle(t)
	prepared, err := daemon.API().PreparePhotoAuthored(t.Context(), &apiclient.PreparePhotoAuthoredRequestOptions{Body: &api.PhotoAuthoredPrepareRequest{AssetIDs: []string{asset.ID}}})
	require.NoError(t, err)
	require.Len(t, prepared.Suggestions, 1)
}

func TestDaemonFindsFacesWithAConfiguredDetectionProfile(t *testing.T) {
	daemon, node, _ := startVisionDaemonWithPhoto(t, document.FaceDetectionProviderID, `{"faces":[{"box":{"x":0.25,"y":0.2,"width":0.2,"height":0.3},"roll":0,"facing":0.9,"eyes_open":true,"smile":false}]}`)
	daemonservertest.Settle(t)
	page, err := daemon.API().ListPhotoFaces(t.Context(), &apiclient.ListPhotoFacesRequestOptions{PathParams: &apiclient.ListPhotoFacesPath{ContentVersionID: uuid.MustParse(node.CurrentVersionID)}})
	require.NoError(t, err)
	require.Len(t, page.Faces, 1)
	assert.Equal(t, document.FaceBox{X: .25, Y: .2, Width: .2, Height: .3}, page.Faces[0].Box)
	assert.NotEmpty(t, page.Faces[0].DetectorFingerprint)
}

// startVisionDaemonWithPhoto serves a daemon whose vision profile runs task,
// adds a photo, and grants consent once the photo can be sent.
func startVisionDaemonWithPhoto(t *testing.T, task, reply string) (*daemonconn.Connection, *api.Node, *apiclient.GetPhotoAssetByNodeResponse) {
	t.Helper()
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/v1/chat/completions", r.URL.Path)
		assert.Equal(t, "Bearer synthetic-vision-key", r.Header.Get("Authorization"))
		body, err := io.ReadAll(r.Body)
		if !assert.NoError(t, err) {
			return
		}
		answer := reply
		if mediatest.IsVisionProbe(body) {
			answer = "red,blue"
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(mediatest.VisionCompletion(answer))
	}))
	t.Cleanup(provider.Close)
	cfg := modelruntimetest.VisionProcessingConfig(t, provider.URL, task)
	cfg.Server.APIKey = "synthetic-vision-daemon-key"
	t.Setenv("DOCBANK_TEST_VISION_KEY", "synthetic-vision-key")
	root := t.TempDir()
	require.NoError(t, modelruntimetest.WriteDaemonASRConfig(root, cfg))
	t.Setenv("DOCBANK_HOME", root)
	daemonservertest.Start(t)
	runtime := daemonservertest.WaitFor(t, root)
	daemon := daemonconn.New("http://"+runtime.Address, cfg.Server.APIKey)
	t.Cleanup(func() { require.NoError(t, daemon.Close()) })

	path := filepath.Join(t.TempDir(), "harbor.jpg")
	require.NoError(t, os.WriteFile(path, mediatest.JPEG(1024, 768, color.White), 0o600))
	mustCLI(t, "add", path, "--dest", "/photos")
	node := daemonservertest.ResolveNode(t, daemon, "/photos/harbor.jpg")
	asset, err := daemon.API().GetPhotoAssetByNode(t.Context(), &apiclient.GetPhotoAssetByNodeRequestOptions{PathParams: &apiclient.GetPhotoAssetByNodePath{NodeID: node.ID}})
	require.NoError(t, err)
	selector := api.ProcessingSelector{NodeID: node.ID, ContentVersionID: node.CurrentVersionID, Profile: "vision"}
	// The photo can be sent once its grid preview exists. Settling the
	// preview worker first keeps the plan from changing before the enqueue.
	daemonservertest.Settle(t)
	plan, err := daemon.API().PlanDocumentProcessing(t.Context(), &apiclient.PlanDocumentProcessingRequestOptions{Body: &api.ProcessingPlanRequest{Selector: selector}})
	require.NoError(t, err)
	require.Empty(t, plan.RenditionIneligibleReason)
	_, err = daemon.StartProcessing(t.Context(), api.StartProcessingRequest{Selector: selector, PlanFingerprint: plan.Fingerprint, Consent: true}, plan.ProfileFingerprint)
	require.NoError(t, err)
	return daemon, &node, asset
}
