package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document/media/mediatest"
	"go.kenn.io/docbank/document/vision"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/apiclient"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/daemonconn"
)

const imageReaderKey = "synthetic-app-access"

// readerServer is a fake chat endpoint that answers every photo with word.
type readerServer struct {
	*httptest.Server

	photos atomic.Int64
	down   atomic.Bool
}

func newReaderServer(t *testing.T, token, word string) *readerServer {
	t.Helper()
	reader := &readerServer{}
	reader.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if reader.down.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		assert.Equal(t, "Bearer "+token, r.Header.Get("Authorization"))
		body, err := io.ReadAll(r.Body)
		if !assert.NoError(t, err) {
			return
		}
		answer := `{"caption":"A page.","tags":["page"],"visible_text":"` + word + `"}`
		if mediatest.IsVisionProbe(body) {
			answer = "red,blue"
		} else {
			reader.photos.Add(1)
			assertSmallImage(t, body)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(mediatest.VisionCompletion(answer))
	}))
	t.Cleanup(reader.Close)
	return reader
}

// assertSmallImage checks that the request carries one JPEG no longer than 512 pixels on a side.
func assertSmallImage(t *testing.T, body []byte) {
	t.Helper()
	var request struct {
		Messages []struct {
			Content []struct {
				ImageURL *struct {
					URL string `json:"url"`
				} `json:"image_url"`
			} `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(body, &request); !assert.NoError(t, err) {
		return
	}
	if !assert.NotEmpty(t, request.Messages) {
		return
	}
	images := 0
	for _, part := range request.Messages[0].Content {
		if part.ImageURL == nil {
			continue
		}
		images++
		data, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(part.ImageURL.URL, "data:image/jpeg;base64,"))
		if assert.NoError(t, err) {
			size, format, err := image.DecodeConfig(bytes.NewReader(data))
			if assert.NoError(t, err) {
				assert.Equal(t, "jpeg", format)
				assert.LessOrEqual(t, max(size.Width, size.Height), 512)
			}
		}
	}
	assert.Equal(t, 1, images)
}

func managedReaderTable(endpoint, model string) config.ImageReaderConfig {
	return config.ImageReaderConfig{Manager: "Example", Provider: "Synthetic", Model: model,
		Endpoint: endpoint, CredentialEnv: "DOCBANK_TEST_IMAGE_READER_KEY"}
}

// startImageReaderDaemon serves a daemon whose config.toml holds cfg and the managed reader table.
func startImageReaderDaemon(t *testing.T, cfg config.Config, reader config.ImageReaderConfig) (stop func(), daemon *daemonconn.Connection) {
	t.Helper()
	return startImageReaderDaemonAt(t, t.TempDir(), cfg, reader)
}

func startImageReaderDaemonAt(t *testing.T, root string, cfg config.Config, reader config.ImageReaderConfig) (stop func(), daemon *daemonconn.Connection) {
	t.Helper()
	cfg.Server.APIKey = "synthetic-reader-daemon-key"
	require.NoError(t, writeDaemonASRConfig(root, cfg))
	file, err := os.OpenFile(filepath.Join(root, "config.toml"), os.O_APPEND|os.O_WRONLY, 0o600)
	require.NoError(t, err)
	_, err = file.WriteString("\n[image_reader]\nmanager = \"" + reader.Manager + "\"\nprovider = \"" + reader.Provider +
		"\"\nmodel = \"" + reader.Model + "\"\nendpoint = \"" + reader.Endpoint + "\"\ncredential_env = \"" + reader.CredentialEnv + "\"\n")
	require.NoError(t, err)
	require.NoError(t, file.Close())
	t.Setenv("DOCBANK_HOME", root)
	stop = startServe(t)
	runtime := waitForDaemon(t, root)
	daemon = daemonconn.New("http://"+runtime.Address, cfg.Server.APIKey)
	t.Cleanup(func() { require.NoError(t, daemon.Close()) })
	return stop, daemon
}

var photoCount int

// addReaderPhoto imports a photo that differs from every earlier one, lets the
// daemon finish its previews, and returns the photo's path in the vault.
func addReaderPhoto(t *testing.T) string {
	t.Helper()
	photoCount++
	name := "photo-" + strconv.Itoa(photoCount) + ".jpg"
	path := filepath.Join(t.TempDir(), name)
	require.NoError(t, os.WriteFile(path, mediatest.JPEG(1024, 700+photoCount, color.White), 0o600))
	_, err := runCLI(t, "add", path, "--dest", "/photos")
	require.NoError(t, err)
	settleDaemon(t)
	return "/photos/" + name
}

func photosWithWord(t *testing.T, daemon *daemonconn.Connection, word string) int {
	t.Helper()
	page, err := daemon.BrowsePhotoAlbum(t.Context(), api.PhotoBrowseRequest{Query: api.QueryPayload(`{"text":"` + word + `"}`)})
	require.NoError(t, err)
	return len(page.Items)
}

func planImageReader(t *testing.T, daemon *daemonconn.Connection) *apiclient.PlanImageReaderResponse {
	t.Helper()
	plan, err := daemon.API().PlanImageReader(t.Context())
	require.NoError(t, err)
	return plan
}

func turnOnImageReader(t *testing.T, daemon *daemonconn.Connection) {
	t.Helper()
	plan := planImageReader(t, daemon)
	_, err := daemon.API().ApplyImageReader(t.Context(), &apiclient.ApplyImageReaderRequestOptions{Body: &apiclient.ImageReaderApplyRequest{PlanFingerprint: plan.Fingerprint, Consent: true}})
	require.NoError(t, err)
	wakeDaemon(t)
	settleDaemon(t)
}

func TestImageReaderFromAManagingAppDescribesPhotosAfterOneTurnOn(t *testing.T) {
	provider := newReaderServer(t, imageReaderKey, "RECEIPT")
	t.Setenv("DOCBANK_TEST_IMAGE_READER_KEY", imageReaderKey)
	root := t.TempDir()
	stop, daemon := startImageReaderDaemonAt(t, root, config.Default(), managedReaderTable(provider.URL, "synthetic-vision"))
	addReaderPhoto(t)
	require.Zero(t, provider.photos.Load()+int64(photosWithWord(t, daemon, "RECEIPT")), "nothing is sent before consent")

	plan := planImageReader(t, daemon)
	require.Equal(t, "Example", plan.Manager)
	require.Equal(t, "Synthetic", plan.Provider)
	require.Equal(t, "synthetic-vision", plan.Model)
	require.False(t, plan.OwnReader)
	require.NotNil(t, plan.Enabled)
	require.False(t, *plan.Enabled)
	require.Equal(t, "unprobed", plan.ReaderState)

	apply := func(consent bool, fingerprint string) error {
		_, err := daemon.API().ApplyImageReader(t.Context(), &apiclient.ApplyImageReaderRequestOptions{Body: &apiclient.ImageReaderApplyRequest{PlanFingerprint: fingerprint, Consent: consent}})
		return err
	}
	require.Error(t, apply(false, plan.Fingerprint), "consent is required")
	require.Error(t, apply(true, strings.Repeat("0", 64)), "a changed plan is refused")
	require.Zero(t, provider.photos.Load())

	turnOnImageReader(t, daemon)
	require.Equal(t, 1, photosWithWord(t, daemon, "RECEIPT"), "the photo is found by the word printed on it")
	plan = planImageReader(t, daemon)
	require.True(t, *plan.Enabled)
	require.Equal(t, "ready", plan.ReaderState)

	// Consent survives a restart, but a changed model asks again.
	stop()
	require.NoError(t, daemon.Close())
	stop, daemon = startImageReaderDaemonAt(t, root, config.Default(), managedReaderTable(provider.URL, "synthetic-vision"))
	require.True(t, *planImageReader(t, daemon).Enabled)
	stop()
	require.NoError(t, daemon.Close())
	stop, daemon = startImageReaderDaemonAt(t, root, config.Default(), managedReaderTable(provider.URL, "another-model"))
	defer stop()
	require.False(t, *planImageReader(t, daemon).Enabled)
}

func TestImageReaderWithoutItsVariableOffersNothing(t *testing.T) {
	provider := newReaderServer(t, imageReaderKey, "RECEIPT")
	t.Setenv("DOCBANK_TEST_IMAGE_READER_KEY", "")
	stop, daemon := startImageReaderDaemon(t, config.Default(), managedReaderTable(provider.URL, "synthetic-vision"))
	defer stop()
	plan := planImageReader(t, daemon)
	require.Nil(t, plan.Enabled)
	require.Empty(t, plan.Manager)
	require.False(t, plan.OwnReader)
}

func TestImageReaderRunsBesideAReaderWithTheSameModel(t *testing.T) {
	own := newReaderServer(t, "synthetic-vision-key", "HARBOR")
	managed := newReaderServer(t, imageReaderKey, "RECEIPT")
	t.Setenv("DOCBANK_TEST_VISION_KEY", "synthetic-vision-key")
	t.Setenv("DOCBANK_TEST_IMAGE_READER_KEY", imageReaderKey)
	// The person's reader and the managed one share a model and differ in endpoint.
	stop, daemon := startImageReaderDaemon(t, visionProcessingConfig(t, own.URL, vision.ProviderID), managedReaderTable(managed.URL, "synthetic-vision"))
	defer stop()
	plan := planImageReader(t, daemon)
	require.True(t, plan.OwnReader)
	require.False(t, *plan.Enabled)

	// A reader in config.toml that was never turned on is left out, so the managed one takes the photo.
	turnOnImageReader(t, daemon)
	first := addReaderPhoto(t)
	require.Positive(t, managed.photos.Load())
	require.Zero(t, own.photos.Load())
	require.Equal(t, 1, photosWithWord(t, daemon, "RECEIPT"))

	// Once it has consent the person's reader describes the next photo first, and the managed one gets none.
	selector := api.ProcessingSelector{Profile: "vision"}
	node, err := daemon.API().ResolvePath(t.Context(), &apiclient.ResolvePathRequestOptions{Query: &apiclient.ResolvePathQuery{Path: first}})
	require.NoError(t, err)
	selector.NodeID, selector.ContentVersionID = node.ID, node.CurrentVersionID
	processing, err := daemon.API().PlanDocumentProcessing(t.Context(), &apiclient.PlanDocumentProcessingRequestOptions{Body: &api.ProcessingPlanRequest{Selector: selector}})
	require.NoError(t, err)
	_, err = daemon.StartProcessing(t.Context(), api.StartProcessingRequest{Selector: selector, PlanFingerprint: processing.Fingerprint, Consent: true}, processing.ProfileFingerprint)
	require.NoError(t, err)
	settleDaemon(t)
	managedBefore, ownBefore := managed.photos.Load(), own.photos.Load()
	addReaderPhoto(t)
	require.Greater(t, own.photos.Load(), ownBefore)
	require.Equal(t, managedBefore, managed.photos.Load())
	require.Positive(t, photosWithWord(t, daemon, "HARBOR"))
}

func TestImageReaderSkipsANameThePersonAlreadyUses(t *testing.T) {
	own := newReaderServer(t, "synthetic-vision-key", "HARBOR")
	managed := newReaderServer(t, imageReaderKey, "RECEIPT")
	t.Setenv("DOCBANK_TEST_VISION_KEY", "synthetic-vision-key")
	t.Setenv("DOCBANK_TEST_IMAGE_READER_KEY", imageReaderKey)
	cfg := visionProcessingConfig(t, own.URL, vision.ProviderID)
	cfg.RetrievalProfiles[config.ImageReaderProfile] = config.RetrievalProfileConfig{LexicalLimit: 5, VectorLimit: 5}
	stop, daemon := startImageReaderDaemon(t, cfg, managedReaderTable(managed.URL, "other-model"))
	defer stop()
	plan := planImageReader(t, daemon)
	require.Nil(t, plan.Enabled, "no managed reader is offered")
	require.Empty(t, plan.Manager)
	require.True(t, plan.OwnReader, "the person's reader is the only one")
}

func TestImageReaderSaysWhenItsProviderDoesNotAnswer(t *testing.T) {
	provider := newReaderServer(t, imageReaderKey, "RECEIPT")
	provider.down.Store(true)
	t.Setenv("DOCBANK_TEST_IMAGE_READER_KEY", imageReaderKey)
	stop, daemon := startImageReaderDaemon(t, config.Default(), managedReaderTable(provider.URL, "synthetic-vision"))
	defer stop()
	turnOnImageReader(t, daemon)
	addReaderPhoto(t)
	require.Equal(t, "unavailable", planImageReader(t, daemon).ReaderState)
	require.Zero(t, photosWithWord(t, daemon, "RECEIPT"))
}

func TestInvalidImageReaderDoesNotStopDaemon(t *testing.T) {
	t.Setenv("DOCBANK_TEST_IMAGE_READER_KEY", imageReaderKey)
	stop, daemon := startImageReaderDaemon(t, config.Default(), managedReaderTable("http://example.com:4100", "synthetic-vision"))
	defer stop()
	require.Nil(t, planImageReader(t, daemon).Enabled)
}
