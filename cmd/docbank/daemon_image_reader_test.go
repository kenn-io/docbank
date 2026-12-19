package main

import (
	"bytes"
	"crypto/sha256"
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
	"sync"
	"sync/atomic"
	"testing"

	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document/media/mediatest"
	"go.kenn.io/docbank/document/vision"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/apiclient"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/pdfproduction"
	"go.kenn.io/docbank/internal/recordtime"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/sqlite"
	"go.kenn.io/kit/safefileio"
)

const imageReaderKey = "synthetic-app-access"

// readerServer is a fake chat endpoint that answers every photo with word.
type readerServer struct {
	*httptest.Server

	failPages   atomic.Int64
	photos      atomic.Int64
	token       atomic.Value
	down        atomic.Bool
	onProbe     func()
	mu          sync.Mutex
	pages       [][]byte
	pageReplies map[[32]byte]string
}

func newReaderServer(t *testing.T, token, word string) *readerServer {
	t.Helper()
	reader := &readerServer{}
	reader.token.Store(token)
	reader.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if reader.down.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		token, ok := reader.token.Load().(string)
		if !assert.True(t, ok) {
			return
		}
		assert.Equal(t, "Bearer "+token, r.Header.Get("Authorization"))
		body, err := io.ReadAll(r.Body)
		if !assert.NoError(t, err) {
			return
		}
		answer := `{"caption":"A page.","tags":["page"],"visible_text":"` + word + `"}`
		if mediatest.IsVisionProbe(body) {
			if reader.onProbe != nil {
				reader.onProbe()
			}
			answer = "red,blue"
		} else {
			reader.photos.Add(1)
			if bytes.Contains(body, []byte("Transcribe the visible text")) && reader.failPages.Add(-1) >= 0 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			if bytes.Contains(body, []byte("Transcribe the visible text")) {
				var request struct {
					Messages []struct {
						Content []struct {
							ImageURL *struct {
								URL string `json:"url"`
							} `json:"image_url"`
						} `json:"content"`
					} `json:"messages"`
				}
				if !assert.NoError(t, json.Unmarshal(body, &request)) {
					return
				}
				for _, part := range request.Messages[0].Content {
					if part.ImageURL == nil {
						continue
					}
					data, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(part.ImageURL.URL, "data:image/jpeg;base64,"))
					if !assert.NoError(t, err) {
						return
					}
					_, format, err := image.DecodeConfig(bytes.NewReader(data))
					assert.NoError(t, err)
					assert.Equal(t, "jpeg", format)
					reader.mu.Lock()
					reader.pages = append(reader.pages, data)
					pageCount := len(reader.pages)
					pageReply, known := reader.pageReplies[sha256.Sum256(data)]
					if reader.pageReplies != nil {
						assert.True(t, known, "unexpected page image")
					}
					reader.mu.Unlock()
					if known {
						answer = pageReply
					} else if pageCount == 1 {
						answer = `{"text":"first page"}`
					} else {
						answer = `{"text":"` + word + `"}`
					}
				}
			} else {
				assertSmallImage(t, body)
			}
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
		"\"\nmodel = \"" + reader.Model + "\"\nendpoint = \"" + reader.Endpoint + "\"\ncredential_env = \"" + reader.CredentialEnv + "\"\ncredential_file = " + strconv.Quote(reader.CredentialFile) + "\n")
	require.NoError(t, err)
	if cfg.Media.PDFPasswordsFile != "" {
		_, err = file.WriteString("\n[media]\npdf_passwords_file = " + strconv.Quote(cfg.Media.PDFPasswordsFile) + "\n")
		require.NoError(t, err)
	}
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
// daemon finish its previews.
func addReaderPhoto(t *testing.T) {
	t.Helper()
	photoCount++
	name := "photo-" + strconv.Itoa(photoCount) + ".jpg"
	path := filepath.Join(t.TempDir(), name)
	require.NoError(t, os.WriteFile(path, mediatest.JPEG(1024, 700+photoCount, color.White), 0o600))
	_, err := runCLI(t, "add", path, "--dest", "/photos")
	require.NoError(t, err)
	settleDaemon(t)
}

func photosWithWord(t *testing.T, daemon *daemonconn.Connection) int {
	t.Helper()
	page, err := daemon.BrowsePhotoAlbum(t.Context(), api.PhotoBrowseRequest{Query: api.QueryPayload(`{"text":"RECEIPT"}`)})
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
	require.Zero(t, provider.photos.Load(), "nothing is sent before consent")
	require.Zero(t, photosWithWord(t, daemon))

	plan := planImageReader(t, daemon)
	require.Equal(t, "Example", plan.Manager)
	require.Equal(t, "Synthetic", plan.Provider)
	require.Equal(t, "synthetic-vision", plan.Model)
	require.NotNil(t, plan.Enabled)
	require.False(t, *plan.Enabled)

	apply := func(consent bool, fingerprint string) error {
		_, err := daemon.API().ApplyImageReader(t.Context(), &apiclient.ApplyImageReaderRequestOptions{Body: &apiclient.ImageReaderApplyRequest{PlanFingerprint: fingerprint, Consent: consent}})
		return err
	}
	require.Error(t, apply(false, plan.Fingerprint), "consent is required")
	require.Error(t, apply(true, strings.Repeat("0", 64)), "a changed plan is refused")
	require.Zero(t, provider.photos.Load())

	turnOnImageReader(t, daemon)
	require.Equal(t, 1, photosWithWord(t, daemon), "the photo is found by the word printed on it")
	plan = planImageReader(t, daemon)
	require.True(t, *plan.Enabled)

	// Consent survives a restart, but a changed model asks again.
	stop()
	stop, daemon = startImageReaderDaemonAt(t, root, config.Default(), managedReaderTable(provider.URL, "synthetic-vision"))
	require.True(t, *planImageReader(t, daemon).Enabled)
	stop()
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
}

func TestImageReaderDoesNotReplaceConfiguredReader(t *testing.T) {
	own := newReaderServer(t, "synthetic-vision-key", "HARBOR")
	managed := newReaderServer(t, imageReaderKey, "RECEIPT")
	t.Setenv("DOCBANK_TEST_VISION_KEY", "synthetic-vision-key")
	t.Setenv("DOCBANK_TEST_IMAGE_READER_KEY", imageReaderKey)
	stop, daemon := startImageReaderDaemon(t, visionProcessingConfig(t, own.URL, vision.ProviderID), managedReaderTable(managed.URL, "synthetic-vision"))
	defer stop()
	plan := planImageReader(t, daemon)
	require.Nil(t, plan.Enabled)
	require.Empty(t, plan.Manager)
	addReaderPhoto(t)
	require.Zero(t, managed.photos.Load())
}

func TestPDFReaderConsentIsSeparate(t *testing.T) {
	provider := newReaderServer(t, imageReaderKey, "RECEIPT")
	t.Setenv("DOCBANK_TEST_IMAGE_READER_KEY", imageReaderKey)
	stop, daemon := startImageReaderDaemon(t, config.Default(), managedReaderTable(provider.URL, "synthetic-vision"))
	defer stop()
	plan, err := daemon.API().PlanPDFReader(t.Context())
	require.NoError(t, err)
	require.NotNil(t, plan.Enabled)
	require.False(t, *plan.Enabled)
	turnOnImageReader(t, daemon)
	plan, err = daemon.API().PlanPDFReader(t.Context())
	require.NoError(t, err)
	require.False(t, *plan.Enabled)
	_, err = daemon.API().ApplyPDFReader(t.Context(), &apiclient.ApplyPDFReaderRequestOptions{Body: &apiclient.ImageReaderApplyRequest{PlanFingerprint: plan.Fingerprint, Consent: true}})
	require.NoError(t, err)
	plan, err = daemon.API().PlanPDFReader(t.Context())
	require.NoError(t, err)
	require.True(t, *plan.Enabled)
}

func TestPDFReaderIndexesExistingScans(t *testing.T) {
	provider := newReaderServer(t, imageReaderKey, "SCANNEEDLE")
	t.Setenv("DOCBANK_TEST_IMAGE_READER_KEY", imageReaderKey)
	stop, daemon := startImageReaderDaemon(t, config.Default(), managedReaderTable(provider.URL, "synthetic-vision"))
	defer stop()
	path := filepath.Join(t.TempDir(), "scan.pdf")
	data := mediatest.PDFScanPages(2, "1", "2")
	provider.mu.Lock()
	provider.pageReplies = make(map[[32]byte]string)
	for index, word := range []string{"first page", "SCANNEEDLE"} {
		pixels, err := pdfproduction.RenderPDFPage(t.Context(), data, index, 5000, 1600)
		require.NoError(t, err)
		provider.pageReplies[sha256.Sum256(pixels)] = `{"text":"` + word + `"}`
	}
	provider.mu.Unlock()
	require.NoError(t, os.WriteFile(path, data, 0o600))
	_, err := runCLI(t, "add", path, "--dest", "/scans")
	require.NoError(t, err)
	digitalPath := filepath.Join(t.TempDir(), "digital.pdf")
	require.NoError(t, os.WriteFile(digitalPath, mediatest.PDFTextPages([]string{"ordinary paragraph with enough native text"}, false), 0o600))
	_, err = runCLI(t, "add", digitalPath, "--dest", "/scans")
	require.NoError(t, err)
	settleDaemon(t)
	require.Zero(t, provider.photos.Load())
	turnOnImageReader(t, daemon)
	require.Zero(t, provider.photos.Load(), "photo consent does not send PDF pages")
	plan, err := daemon.API().PlanPDFReader(t.Context())
	require.NoError(t, err)
	_, err = daemon.API().ApplyPDFReader(t.Context(), &apiclient.ApplyPDFReaderRequestOptions{Body: &apiclient.ImageReaderApplyRequest{PlanFingerprint: plan.Fingerprint, Consent: true}})
	require.NoError(t, err)
	wakeDaemon(t)
	settleDaemon(t)
	require.EqualValues(t, 2, provider.photos.Load())
	provider.mu.Lock()
	defer provider.mu.Unlock()
	require.Len(t, provider.pages, 2)
	require.NotEqual(t, provider.pages[0], provider.pages[1])
	out, err := runCLI(t, "search", "SCANNEEDLE")
	require.NoError(t, err)
	require.Contains(t, out, "scan.pdf")
}

func TestPDFReaderWithOwnReaderIndexesExistingScans(t *testing.T) {
	provider := newReaderServer(t, imageReaderKey, "OWNNEEDLE")
	t.Setenv("DOCBANK_TEST_VISION_KEY", imageReaderKey)
	cfg := visionProcessingConfig(t, provider.URL, vision.ProviderID)
	stop, daemon := startImageReaderDaemon(t, cfg, config.ImageReaderConfig{})
	defer stop()
	path := filepath.Join(t.TempDir(), "own-scan.pdf")
	data := mediatest.PDFScanPages(2, "1", "2")
	provider.mu.Lock()
	provider.pageReplies = make(map[[32]byte]string)
	for index, word := range []string{"first page", "OWNNEEDLE"} {
		pixels, err := pdfproduction.RenderPDFPage(t.Context(), data, index, 5000, 1600)
		require.NoError(t, err)
		provider.pageReplies[sha256.Sum256(pixels)] = `{"text":"` + word + `"}`
	}
	provider.mu.Unlock()
	require.NoError(t, os.WriteFile(path, data, 0o600))
	_, err := runCLI(t, "add", path, "--dest", "/scans")
	require.NoError(t, err)
	settleDaemon(t)
	require.Zero(t, provider.photos.Load())
	plan, err := daemon.API().PlanPDFReader(t.Context())
	require.NoError(t, err)
	require.Empty(t, plan.Manager)
	require.NotNil(t, plan.Enabled)
	require.False(t, *plan.Enabled)
	_, err = daemon.API().ApplyPDFReader(t.Context(), &apiclient.ApplyPDFReaderRequestOptions{Body: &apiclient.ImageReaderApplyRequest{PlanFingerprint: plan.Fingerprint, Consent: true}})
	require.NoError(t, err)
	wakeDaemon(t)
	settleDaemon(t)
	require.EqualValues(t, 2, provider.photos.Load())
	provider.mu.Lock()
	require.Len(t, provider.pages, 2)
	require.NotEqual(t, provider.pages[0], provider.pages[1])
	provider.mu.Unlock()
	out, err := runCLI(t, "search", "OWNNEEDLE")
	require.NoError(t, err)
	require.Contains(t, out, "own-scan.pdf")
}

func TestPDFReaderIndexesEncryptedScan(t *testing.T) {
	provider := newReaderServer(t, imageReaderKey, "ENCRYPTEDNEEDLE")
	t.Setenv("DOCBANK_TEST_IMAGE_READER_KEY", imageReaderKey)
	root := t.TempDir()
	passwordFile := filepath.Join(root, "passwords")
	require.NoError(t, os.WriteFile(passwordFile, []byte("synthetic-password\n"), 0o600))
	cfg := config.Default()
	cfg.Media.PDFPasswordsFile = passwordFile
	stop, daemon := startImageReaderDaemonAt(t, root, cfg, managedReaderTable(provider.URL, "synthetic-vision"))
	defer stop()
	data, err := mediatest.EncryptPDF(t.Context(), mediatest.PDFScanPages(2), "synthetic-password", "synthetic-owner", 128)
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "encrypted-scan.pdf")
	require.NoError(t, os.WriteFile(path, data, 0o600))
	_, err = runCLI(t, "add", path, "--dest", "/scans")
	require.NoError(t, err)
	settleDaemon(t)
	require.Zero(t, provider.photos.Load())
	plan, err := daemon.API().PlanPDFReader(t.Context())
	require.NoError(t, err)
	_, err = daemon.API().ApplyPDFReader(t.Context(), &apiclient.ApplyPDFReaderRequestOptions{Body: &apiclient.ImageReaderApplyRequest{PlanFingerprint: plan.Fingerprint, Consent: true}})
	require.NoError(t, err)
	wakeDaemon(t)
	settleDaemon(t)
	require.EqualValues(t, 2, provider.photos.Load())
	out, err := runCLI(t, "search", "ENCRYPTEDNEEDLE")
	require.NoError(t, err)
	require.Contains(t, out, "encrypted-scan.pdf")
}

func TestImageReaderSkipsANameThePersonAlreadyUses(t *testing.T) {
	managed := newReaderServer(t, imageReaderKey, "RECEIPT")
	t.Setenv("DOCBANK_TEST_IMAGE_READER_KEY", imageReaderKey)
	cfg := config.Default()
	cfg.RetrievalProfiles[config.ImageReaderProfile] = config.RetrievalProfileConfig{LexicalLimit: 5, VectorLimit: 5}
	stop, daemon := startImageReaderDaemon(t, cfg, managedReaderTable(managed.URL, "other-model"))
	defer stop()
	plan := planImageReader(t, daemon)
	require.Nil(t, plan.Enabled, "no managed reader is offered")
	require.Empty(t, plan.Manager)
}

func TestImageReaderDoesNotDescribeWhenProviderDoesNotAnswer(t *testing.T) {
	provider := newReaderServer(t, imageReaderKey, "RECEIPT")
	provider.down.Store(true)
	t.Setenv("DOCBANK_TEST_IMAGE_READER_KEY", imageReaderKey)
	stop, daemon := startImageReaderDaemon(t, config.Default(), managedReaderTable(provider.URL, "synthetic-vision"))
	defer stop()
	turnOnImageReader(t, daemon)
	addReaderPhoto(t)
	require.Zero(t, photosWithWord(t, daemon))
}

func TestInvalidImageReaderDoesNotStopDaemon(t *testing.T) {
	t.Setenv("DOCBANK_TEST_IMAGE_READER_KEY", imageReaderKey)
	stop, daemon := startImageReaderDaemon(t, config.Default(), managedReaderTable("http://example.com:4100", "synthetic-vision"))
	defer stop()
	require.Nil(t, planImageReader(t, daemon).Enabled)
}

func TestImageReaderCredentialFileRecoversAndRotates(t *testing.T) {
	var offset atomic.Int64
	previousClock := processingServiceClock
	processingServiceClock = func() time.Time { return time.Now().Add(time.Duration(offset.Load())) }
	t.Cleanup(func() { processingServiceClock = previousClock })
	provider := newReaderServer(t, imageReaderKey, "RECEIPT")
	provider.onProbe = func() { offset.Store(0) }
	root := t.TempDir()
	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0o700))
	path := filepath.Join(dir, "token")
	writeSecret := func(value string) {
		t.Helper()
		file, err := safefileio.CreatePrivateFile(path)
		require.NoError(t, err)
		_, err = file.WriteString(value)
		require.NoError(t, err)
		require.NoError(t, file.Close())
	}
	reader := managedReaderTable(provider.URL, "synthetic-vision")
	reader.CredentialEnv = ""
	reader.CredentialFile = path
	stop, daemon := startImageReaderDaemonAt(t, root, config.Default(), reader)
	require.NotNil(t, planImageReader(t, daemon).Enabled)
	writeSecret(imageReaderKey + "\n")

	value, err := config.ReadSecretFile(path)
	require.NoError(t, err)
	require.Equal(t, imageReaderKey, value)
	turnOnImageReader(t, daemon)
	addReaderPhoto(t)
	require.Equal(t, 1, photosWithWord(t, daemon))
	stop()
	require.NoError(t, os.Remove(path))
	stop, daemon = startImageReaderDaemonAt(t, root, config.Default(), reader)
	defer stop()
	require.True(t, *planImageReader(t, daemon).Enabled)
	addReaderPhoto(t)
	require.Equal(t, 1, photosWithWord(t, daemon))
	writeSecret("invalid token")
	_, err = (environmentCredentialSecrets{files: map[string]string{config.ImageReaderProfile: path}}).ResolveSecret(t.Context(), config.ImageReaderProfile)
	require.Error(t, err)
	provider.token.Store("rotated-token")
	require.NoError(t, os.WriteFile(path, []byte("rotated-token"), 0o600))
	offset.Store(int64(2 * time.Minute))
	wakeDaemon(t)
	settleDaemon(t)
	require.Equal(t, 2, photosWithWord(t, daemon))

	provider.token.Store("live-rotated-token")
	require.NoError(t, os.WriteFile(path, []byte("live-rotated-token"), 0o600))
	addReaderPhoto(t)
	require.Equal(t, 3, photosWithWord(t, daemon))
}

func TestImageReaderRejectsMultilineCredential(t *testing.T) {
	t.Setenv("DOCBANK_TEST_IMAGE_READER_KEY", "first\nsecond")
	provider := newReaderServer(t, imageReaderKey, "synthetic")
	stop, daemon := startImageReaderDaemon(t, config.Default(), managedReaderTable(provider.URL, "synthetic-vision"))
	defer stop()
	require.Nil(t, planImageReader(t, daemon).Enabled)
}

func TestPDFReaderPublicationAndRetries(t *testing.T) {
	for _, tc := range []struct {
		name           string
		failures       int64
		digital        bool
		passwordChange bool
	}{
		{"omission only", 0, true, false}, {"retry succeeds", 2, false, false}, {"retry exhausted", 3, false, false}, {"password change", 3, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			previous := renditionWorkerClock
			renditionWorkerClock = recordtime.Now
			t.Cleanup(func() { renditionWorkerClock = previous; recordtime.Start(time.Time{}) })
			provider := newReaderServer(t, imageReaderKey, "RETRYNEEDLE")
			provider.failPages.Store(tc.failures)
			t.Setenv("DOCBANK_TEST_IMAGE_READER_KEY", imageReaderKey)
			root := t.TempDir()
			reader := managedReaderTable(provider.URL, "synthetic-vision")
			cfg := config.Default()
			cfg.Media.PDFPasswordsFile = filepath.Join(root, "passwords")
			require.NoError(t, os.MkdirAll(root, 0700))
			require.NoError(t, os.WriteFile(cfg.Media.PDFPasswordsFile, []byte("first\n"), 0600))
			stop, daemon := startImageReaderDaemonAt(t, root, cfg, reader)
			defer func() { stop() }()
			data := mediatest.PDFScanPages(2)
			if tc.digital {
				data = mediatest.PDFTextPages([]string{"ordinary native paragraph with enough text", "another ordinary native paragraph"}, false)
			}
			path := filepath.Join(t.TempDir(), "candidate.pdf")
			require.NoError(t, os.WriteFile(path, data, 0600))
			_, err := runCLI(t, "add", path, "--dest", "/scans")
			require.NoError(t, err)
			settleDaemon(t)
			plan, err := daemon.API().PlanPDFReader(t.Context())
			require.NoError(t, err)
			_, err = daemon.API().ApplyPDFReader(t.Context(), &apiclient.ApplyPDFReaderRequestOptions{Body: &apiclient.ImageReaderApplyRequest{PlanFingerprint: plan.Fingerprint, Consent: true}})
			require.NoError(t, err)
			wakeDaemon(t)
			settleDaemon(t)
			for attempt := int64(1); attempt < 3 && attempt <= tc.failures; attempt++ {
				require.Equal(t, attempt, provider.photos.Load(), "each retry waits for its backoff")
				recordtime.Start(recordtime.Now().Add(10 * time.Second))
				wakeDaemon(t)
				settleDaemon(t)
			}
			want := tc.failures + 2
			if tc.digital {
				want = 0
			}
			if tc.failures == 3 {
				want = 3
			}
			require.Equal(t, want, provider.photos.Load())
			recordtime.Start(recordtime.Now().Add(time.Minute))
			wakeDaemon(t)
			settleDaemon(t)
			require.Equal(t, want, provider.photos.Load(), "finished sources leave the runner's candidates")
			if tc.passwordChange {
				require.NoError(t, os.WriteFile(cfg.Media.PDFPasswordsFile, []byte("second-password\n"), 0600))
				wakeDaemon(t)
				settleDaemon(t)
				require.Equal(t, want+2, provider.photos.Load(), "changing passwords gives an exhausted PDF a fresh budget")
			}
			stop()
			db, err := store.DefaultSQLiteDriver().Open(filepath.Join(root, "docbank.db"), sqlite.OpenOptions{Access: sqlite.ReadOnlyImmutable, TransactionMode: sqlite.Deferred})
			require.NoError(t, err)
			var state string
			var attempts, heads int
			require.NoError(t, db.QueryRowContext(t.Context(), `SELECT j.state, j.provider_attempts FROM rendition_jobs j JOIN rendition_job_waiters w ON w.job_id=j.job_id WHERE w.profile_fingerprint=?`, plan.ProfileFingerprint).Scan(&state, &attempts))
			require.NoError(t, db.QueryRowContext(t.Context(), `SELECT count(*) FROM rendition_heads WHERE profile_fingerprint=?`, plan.ProfileFingerprint).Scan(&heads))
			if tc.failures == 3 && !tc.passwordChange {
				require.Equal(t, "failed", state)
				require.Equal(t, 3, attempts)
				require.Zero(t, heads)
			} else {
				require.Equal(t, 1, heads)
				if !tc.digital {
					var units int
					require.NoError(t, db.QueryRowContext(t.Context(), `SELECT b.unit_count FROM rendition_builds b JOIN rendition_attachments a ON a.build_id=b.build_id WHERE a.profile_fingerprint=?`, plan.ProfileFingerprint).Scan(&units))
					require.Equal(t, 2, units)
				}
			}
			if tc.digital {
				var completeness string
				var units int
				require.NoError(t, db.QueryRowContext(t.Context(), `SELECT b.completeness, b.unit_count FROM rendition_builds b JOIN rendition_attachments a ON a.build_id=b.build_id WHERE a.profile_fingerprint=?`, plan.ProfileFingerprint).Scan(&completeness, &units))
				require.Equal(t, "partial", completeness)
				require.Zero(t, units)
			}
			require.NoError(t, db.Close())
			if tc.failures == 3 && !tc.passwordChange {
				stop = startServe(t)
				waitForDaemon(t, root)
				settleDaemon(t)
				require.Equal(t, want+2, provider.photos.Load(), "restart gives an exhausted PDF a fresh attempt budget")
				wakeDaemon(t)
				settleDaemon(t)
				require.Equal(t, want+2, provider.photos.Load(), "the published PDF is not retried again")
			}
		})
	}
}
