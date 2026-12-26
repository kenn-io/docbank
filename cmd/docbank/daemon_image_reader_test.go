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
	"go.kenn.io/docbank/internal/modelruntime"
	"go.kenn.io/docbank/internal/modelruntimetest"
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
	onDown      func()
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
			if reader.onDown != nil {
				reader.onDown()
			}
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
	require.NoError(t, modelruntimetest.WriteDaemonASRConfig(root, cfg))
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
	mustCLI(t, "add", path, "--dest", "/photos")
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
	stop, daemon := startImageReaderDaemon(t, modelruntimetest.VisionProcessingConfig(t, own.URL, vision.ProviderID), managedReaderTable(managed.URL, "synthetic-vision"))
	defer stop()
	plan := planImageReader(t, daemon)
	require.Nil(t, plan.Enabled)
	require.Empty(t, plan.Manager)
	addReaderPhoto(t)
	require.Zero(t, managed.photos.Load())
}

func TestPDFReaderIndexesExistingScans(t *testing.T) {
	for _, tc := range []struct {
		name                       string
		own, encrypted, unreadable bool
	}{
		{"managed", false, false, false}, {"own reader", true, false, false}, {"encrypted", false, true, false},
		{"unreadable page", false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !isolatedPDFTextRuntime(t) {
				return
			}
			provider := newReaderServer(t, imageReaderKey, "SCANNEEDLE")
			t.Setenv("DOCBANK_TEST_IMAGE_READER_KEY", imageReaderKey)
			root := t.TempDir()
			cfg := config.Default()
			reader := managedReaderTable(provider.URL, "synthetic-vision")
			if tc.own {
				t.Setenv("DOCBANK_TEST_VISION_KEY", imageReaderKey)
				cfg = modelruntimetest.VisionProcessingConfig(t, provider.URL, vision.ProviderID)
				cfg.RenditionProfiles["aaa-unused-reader"] = cfg.RenditionProfiles["vision"]
				cfg.ProcessingProfiles["photo-processing"] = cfg.ProcessingProfiles["vision"]
				delete(cfg.ProcessingProfiles, "vision")
				reader = config.ImageReaderConfig{}
			}
			data := mediatest.PDFScanPages(2)
			provider.mu.Lock()
			provider.pageReplies = make(map[[32]byte]string)
			for index, word := range []string{"first page", "SCANNEEDLE"} {
				pixels, err := pdfproduction.RenderPDFPage(t.Context(), data, index, 5000, 1600)
				require.NoError(t, err)
				provider.pageReplies[sha256.Sum256(pixels)] = `{"text":"` + word + `"}`
				if tc.unreadable && index == 0 {
					provider.pageReplies[sha256.Sum256(pixels)] = "not JSON"
				}
			}
			provider.mu.Unlock()
			if tc.encrypted {
				cfg.Media.PDFPasswordsFile = filepath.Join(t.TempDir(), "passwords")
				require.NoError(t, os.Chmod(filepath.Dir(cfg.Media.PDFPasswordsFile), 0o700))
				file, err := safefileio.CreatePrivateFile(cfg.Media.PDFPasswordsFile)
				require.NoError(t, err)
				_, err = file.WriteString("synthetic-password\n")
				require.NoError(t, err)
				require.NoError(t, file.Close())
				data, err = mediatest.EncryptPDF(t.Context(), data, "synthetic-password", "synthetic-owner", 128)
				require.NoError(t, err)
			}
			stop, daemon := startImageReaderDaemonAt(t, root, cfg, reader)
			defer stop()
			addReaderPDF(t, data, "scan.pdf")
			settleDaemon(t)
			require.Zero(t, provider.photos.Load())
			plan, err := daemon.API().PlanPDFReader(t.Context())
			require.NoError(t, err)
			require.NotNil(t, plan.Enabled)
			require.False(t, *plan.Enabled)
			if tc.own {
				require.Empty(t, plan.Manager)
			} else {
				turnOnImageReader(t, daemon)
				require.Zero(t, provider.photos.Load(), "photo consent does not send PDF pages")
				plan, err = daemon.API().PlanPDFReader(t.Context())
				require.NoError(t, err)
				require.False(t, *plan.Enabled)
			}
			_, err = daemon.API().ApplyPDFReader(t.Context(), &apiclient.ApplyPDFReaderRequestOptions{Body: &apiclient.ImageReaderApplyRequest{PlanFingerprint: plan.Fingerprint, Consent: true}})
			require.NoError(t, err)
			plan, err = daemon.API().PlanPDFReader(t.Context())
			require.NoError(t, err)
			require.True(t, *plan.Enabled)
			wakeDaemon(t)
			settleDaemon(t)
			require.EqualValues(t, 2, provider.photos.Load())
			provider.mu.Lock()
			require.NotEqual(t, provider.pages[0], provider.pages[1])
			provider.mu.Unlock()
			out := mustCLI(t, "search", "SCANNEEDLE")
			require.Contains(t, out, "scan.pdf")
			if tc.unreadable {
				pixels, err := pdfproduction.RenderPDFPage(t.Context(), data, 0, 5000, 1600)
				require.NoError(t, err)
				provider.mu.Lock()
				provider.pageReplies[sha256.Sum256(pixels)] = `{"text":"REPAIRED"}`
				provider.mu.Unlock()
				wakeDaemon(t)
				settleDaemon(t)
				require.EqualValues(t, 2, provider.photos.Load(), "background work doesn't resend")

				args := []string{"processing", "build", "/scans/scan.pdf", "--profile", config.ImageReaderProfile + "-pdf-pages"}
				build := func() {
					var processingPlan api.ProcessingPlan
					require.NoError(t, json.Unmarshal([]byte(mustCLI(t, "processing", "plan", args[2], args[3], args[4], "--json")), &processingPlan))
					mustCLI(t, append(args, "--plan-fingerprint", processingPlan.Fingerprint, "--consent")...)
					wakeDaemon(t)
					settleDaemon(t)
				}
				build()
				require.EqualValues(t, 4, provider.photos.Load(), "building again reads both pages")
				require.Contains(t, mustCLI(t, "search", "REPAIRED"), "scan.pdf")
				build()
				require.EqualValues(t, 4, provider.photos.Load(), "a whole scan isn't read again")
				require.Contains(t, mustCLI(t, "search", "REPAIRED"), "scan.pdf")
			}
		})
	}
}

func addReaderPDF(t *testing.T, data []byte, name string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	require.NoError(t, os.WriteFile(path, data, 0600))
	mustCLI(t, "add", path, "--dest", "/scans")
}

func TestPDFReaderBacklogAppearsInSearchHints(t *testing.T) {
	if !isolatedPDFTextRuntime(t) {
		return
	}
	provider := newReaderServer(t, imageReaderKey, "unused")
	var heldClock atomic.Int64
	provider.onDown = func() { heldClock.CompareAndSwap(0, time.Now().UTC().UnixNano()) }
	// Keep the failed pages waiting for a retry until after the search.
	previousClock := renditionWorkerClock
	renditionWorkerClock = func() time.Time {
		if held := heldClock.Load(); held != 0 {
			return time.Unix(0, held).UTC()
		}
		return time.Now().UTC()
	}
	t.Cleanup(func() { renditionWorkerClock = previousClock })
	t.Setenv("DOCBANK_TEST_IMAGE_READER_KEY", imageReaderKey)
	stop, daemon := startImageReaderDaemon(t, config.Default(), managedReaderTable(provider.URL, "synthetic-vision"))
	defer stop()
	addReaderPDF(t, mediatest.PDFScanPages(1), "first.pdf")
	addReaderPDF(t, mediatest.PDFScanPages(2), "second.pdf")
	settleDaemon(t)
	plan, err := daemon.API().PlanPDFReader(t.Context())
	require.NoError(t, err)
	provider.down.Store(true)
	_, err = daemon.API().ApplyPDFReader(t.Context(), &apiclient.ApplyPDFReaderRequestOptions{Body: &apiclient.ImageReaderApplyRequest{PlanFingerprint: plan.Fingerprint, Consent: true}})
	require.NoError(t, err)
	wakeDaemon(t)
	settleDaemon(t)
	require.NotZero(t, heldClock.Load(), "the provider must have received a request")
	out := mustCLI(t, "search", "ZZZMISSING", "--json")
	require.Contains(t, out, "indexing_pending")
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
	_, err = (modelruntime.EnvironmentCredentialSecrets{Files: map[string]string{config.ImageReaderProfile: path}}).ResolveSecret(t.Context(), config.ImageReaderProfile)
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

func startRetryingPDFReader(t *testing.T, failures int64) (*readerServer, string, string, func()) {
	t.Helper()
	previous := renditionWorkerClock
	renditionWorkerClock = recordtime.Now
	t.Cleanup(func() { renditionWorkerClock = previous; recordtime.Start(time.Time{}) })
	provider := newReaderServer(t, imageReaderKey, "RETRYNEEDLE")
	provider.failPages.Store(failures)
	t.Setenv("DOCBANK_TEST_IMAGE_READER_KEY", imageReaderKey)
	root := t.TempDir()
	stop, daemon := startImageReaderDaemonAt(t, root, config.Default(), managedReaderTable(provider.URL, "synthetic-vision"))
	t.Cleanup(func() { stop() })
	addReaderPDF(t, mediatest.PDFScanPages(2), "candidate.pdf")
	settleDaemon(t)
	plan, err := daemon.API().PlanPDFReader(t.Context())
	require.NoError(t, err)
	_, err = daemon.API().ApplyPDFReader(t.Context(), &apiclient.ApplyPDFReaderRequestOptions{Body: &apiclient.ImageReaderApplyRequest{PlanFingerprint: plan.Fingerprint, Consent: true}})
	require.NoError(t, err)
	wakeDaemon(t)
	settleDaemon(t)
	return provider, root, plan.ProfileFingerprint, stop
}

func advancePDFRetry(t *testing.T, delta time.Duration) {
	t.Helper()
	recordtime.Start(recordtime.Now().Add(delta))
	wakeDaemon(t)
	settleDaemon(t)
}

func TestPDFReaderRetriesSucceedAfterBackoff(t *testing.T) {
	if !isolatedPDFTextRuntime(t) {
		return
	}
	// Each job attempt makes up to three requests for the first page.
	provider, root, fingerprint, stop := startRetryingPDFReader(t, 6)
	advancePDFRetry(t, 10*time.Second)
	require.EqualValues(t, 6, provider.photos.Load())
	advancePDFRetry(t, 10*time.Second)
	require.EqualValues(t, 8, provider.photos.Load())
	stop()
	db, err := store.DefaultSQLiteDriver().Open(filepath.Join(root, "docbank.db"), sqlite.OpenOptions{Access: sqlite.ReadOnlyImmutable, TransactionMode: sqlite.Deferred})
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()
	var attempts int
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT j.provider_attempts FROM rendition_jobs j JOIN rendition_job_waiters w ON w.job_id=j.job_id WHERE w.profile_fingerprint=?`, fingerprint).Scan(&attempts))
	require.Equal(t, 3, attempts)
}

func TestPDFReaderExhaustedRetriesStayTerminal(t *testing.T) {
	if !isolatedPDFTextRuntime(t) {
		return
	}
	provider, root, fingerprint, stop := startRetryingPDFReader(t, 9)
	advancePDFRetry(t, 10*time.Second)
	advancePDFRetry(t, 10*time.Second)
	require.EqualValues(t, 9, provider.photos.Load())
	advancePDFRetry(t, time.Minute)
	require.EqualValues(t, 9, provider.photos.Load())
	stop()
	db, err := store.DefaultSQLiteDriver().Open(filepath.Join(root, "docbank.db"), sqlite.OpenOptions{Access: sqlite.ReadOnlyImmutable, TransactionMode: sqlite.Deferred})
	require.NoError(t, err)
	var state string
	var attempts, heads int
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT j.state, j.provider_attempts FROM rendition_jobs j JOIN rendition_job_waiters w ON w.job_id=j.job_id WHERE w.profile_fingerprint=?`, fingerprint).Scan(&state, &attempts))
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT count(*) FROM rendition_heads WHERE profile_fingerprint=?`, fingerprint).Scan(&heads))
	require.Equal(t, "failed", state)
	require.Equal(t, 3, attempts)
	require.Zero(t, heads)
	require.NoError(t, db.Close())
	stop = startServe(t)
	defer stop()
	waitForDaemon(t, root)
	settleDaemon(t)
	require.EqualValues(t, 9, provider.photos.Load(), "restart leaves an exhausted PDF terminal")
	wakeDaemon(t)
	settleDaemon(t)
	require.EqualValues(t, 9, provider.photos.Load())

	args := []string{"processing", "build", "/scans/candidate.pdf", "--profile", config.ImageReaderProfile + "-pdf-pages"}
	var processingPlan api.ProcessingPlan
	require.NoError(t, json.Unmarshal([]byte(mustCLI(t, "processing", "plan", args[2], args[3], args[4], "--json")), &processingPlan))
	mustCLI(t, append(args, "--plan-fingerprint", processingPlan.Fingerprint, "--consent")...)
	require.EqualValues(t, 11, provider.photos.Load(), "building again reads both pages")
	require.Contains(t, mustCLI(t, "search", "RETRYNEEDLE"), "candidate.pdf")
}
