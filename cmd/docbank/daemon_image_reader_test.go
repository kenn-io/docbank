package main

import (
	"crypto/sha256"
	"encoding/json/v2"
	"image/color"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/media/mediatest"
	"go.kenn.io/docbank/document/vision"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/apiclient"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/daemonserver"
	"go.kenn.io/docbank/internal/daemonservertest"
	"go.kenn.io/docbank/internal/modelruntime"
	"go.kenn.io/docbank/internal/modelruntimetest"
	"go.kenn.io/docbank/internal/packagetest"
	"go.kenn.io/docbank/internal/pdfproduction"
	"go.kenn.io/docbank/internal/recordtime"
	"go.kenn.io/docbank/sqlite"
	"go.kenn.io/kit/safefileio"
)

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
	daemonservertest.Settle(t)
}

func photosWithWord(t *testing.T, daemon *daemonconn.Connection) int {
	t.Helper()
	page, err := daemon.BrowsePhotoAlbum(t.Context(), api.PhotoBrowseRequest{Query: api.QueryPayload(`{"text":"RECEIPT"}`)})
	require.NoError(t, err)
	return len(page.Items)
}

func turnOnImageReader(t *testing.T, daemon *daemonconn.Connection) {
	t.Helper()
	plan := daemonservertest.PlanImageReader(t, daemon)
	_, err := daemon.API().ApplyImageReader(t.Context(), &apiclient.ApplyImageReaderRequestOptions{Body: &apiclient.ImageReaderApplyRequest{PlanFingerprint: plan.Fingerprint, Consent: true}})
	require.NoError(t, err)
	daemonservertest.Wake(t)
	daemonservertest.Settle(t)
}

func TestImageReaderFromAManagingAppDescribesPhotosAfterOneTurnOn(t *testing.T) {
	provider := daemonservertest.NewReaderServer(t, daemonservertest.ImageReaderKey, "RECEIPT")
	t.Setenv("DOCBANK_TEST_IMAGE_READER_KEY", daemonservertest.ImageReaderKey)
	root := t.TempDir()
	stop, daemon := daemonservertest.StartImageReaderAt(t, root, config.Default(), daemonservertest.ManagedReaderTable(provider.URL, "synthetic-vision"))
	addReaderPhoto(t)
	require.Zero(t, provider.Photos.Load(), "nothing is sent before consent")
	require.Zero(t, photosWithWord(t, daemon))

	plan := daemonservertest.PlanImageReader(t, daemon)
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
	require.Zero(t, provider.Photos.Load())

	turnOnImageReader(t, daemon)
	require.Equal(t, 1, photosWithWord(t, daemon), "the photo is found by the word printed on it")
	plan = daemonservertest.PlanImageReader(t, daemon)
	require.True(t, *plan.Enabled)

	// Consent survives a restart, but a changed model asks again.
	stop()
	stop, daemon = daemonservertest.StartImageReaderAt(t, root, config.Default(), daemonservertest.ManagedReaderTable(provider.URL, "synthetic-vision"))
	require.True(t, *daemonservertest.PlanImageReader(t, daemon).Enabled)
	stop()
	stop, daemon = daemonservertest.StartImageReaderAt(t, root, config.Default(), daemonservertest.ManagedReaderTable(provider.URL, "another-model"))
	defer stop()
	require.False(t, *daemonservertest.PlanImageReader(t, daemon).Enabled)
}

func TestImageReaderDoesNotReplaceConfiguredReader(t *testing.T) {
	own := daemonservertest.NewReaderServer(t, "synthetic-vision-key", "HARBOR")
	managed := daemonservertest.NewReaderServer(t, daemonservertest.ImageReaderKey, "RECEIPT")
	t.Setenv("DOCBANK_TEST_VISION_KEY", "synthetic-vision-key")
	t.Setenv("DOCBANK_TEST_IMAGE_READER_KEY", daemonservertest.ImageReaderKey)
	stop, daemon := daemonservertest.StartImageReader(t, modelruntimetest.VisionProcessingConfig(t, own.URL, vision.ProviderID), daemonservertest.ManagedReaderTable(managed.URL, "synthetic-vision"))
	defer stop()
	plan := daemonservertest.PlanImageReader(t, daemon)
	require.Nil(t, plan.Enabled)
	require.Empty(t, plan.Manager)
	addReaderPhoto(t)
	require.Zero(t, managed.Photos.Load())
}

const scanModel = "ggml-org/GLM-OCR-GGUF:Q8_0"

func separateReaderConfig(t *testing.T, scanURL, photoURL string, own bool) config.Config {
	t.Helper()
	t.Setenv("DOCBANK_TEST_VISION_KEY", "synthetic-vision-key")
	t.Setenv("DOCBANK_TEST_IMAGE_READER_KEY", daemonservertest.ImageReaderKey)
	cfg, err := modelruntimetest.VisionProcessingConfig(t, photoURL, vision.ProviderID).WithPDFReader("vision")
	require.NoError(t, err)
	const name = "vision-pdf-pages"
	scan := cfg.RenditionProfiles[name]
	descriptor, err := vision.Descriptor(document.PDFPagesProviderID, scanModel, document.RenditionTrustOperatorNetwork)
	require.NoError(t, err)
	scan.Model, scan.DescriptorFingerprint = scanModel, descriptor.Fingerprint
	scan.Runtime.Endpoint, scan.Runtime.RequestTimeout = scanURL, config.Duration(vision.MaxRequestTimeout)
	scan.DisclosureFingerprint = vision.DisclosureFingerprint(descriptor, scanURL, scan.DeploymentFingerprint)
	cfg.RenditionProfiles[name] = scan
	cfg.ProcessingProfiles["scans"] = cfg.ProcessingProfiles[name]
	delete(cfg.ProcessingProfiles, name)
	if own {
		cfg.ProcessingProfiles["photo-processing"] = cfg.ProcessingProfiles["vision"]
	} else {
		delete(cfg.RenditionProfiles, "vision")
	}
	delete(cfg.ProcessingProfiles, "vision")
	return cfg
}

func TestSeparatePDFReader(t *testing.T) {
	for _, own := range []bool{false, true} {
		name := "managed photos"
		if own {
			name = "configured photos"
		}
		t.Run(name, func(t *testing.T) {
			if !packagetest.RunIsolated(t) {
				return
			}
			scan := daemonservertest.NewReaderServer(t, "synthetic-vision-key", "SCANNEEDLE")
			key := daemonservertest.ImageReaderKey
			if own {
				key = "synthetic-vision-key"
			}
			photo := daemonservertest.NewReaderServer(t, key, "RECEIPT")
			cfg := separateReaderConfig(t, scan.URL, photo.URL, own)
			started, release, described := make(chan struct{}), make(chan struct{}), make(chan struct{}, 2)
			scan.OnPage = sync.OnceFunc(func() { close(started); <-release })
			photo.OnPhoto = func() { described <- struct{}{} }
			stop, daemon := daemonservertest.StartImageReader(t, cfg, daemonservertest.ManagedReaderTable(photo.URL, "managed-vision"))
			defer stop()
			resume := sync.OnceFunc(func() { close(release) })
			defer resume()
			addReaderPDF(t, mediatest.PDFScanPages(2), "invoice.pdf")
			photoPlan := daemonservertest.PlanImageReader(t, daemon)
			if own {
				require.Nil(t, photoPlan.Enabled)
				addReaderPhoto(t)
				path := "/photos/photo-" + strconv.Itoa(photoCount) + ".jpg"
				var plan api.ProcessingPlan
				require.NoError(t, json.Unmarshal([]byte(mustCLI(t, "processing", "plan", path, "--profile", "photo-processing", "--json")), &plan))
				mustCLI(t, "processing", "build", path, "--profile", "photo-processing", "--plan-fingerprint", plan.Fingerprint, "--consent")
				daemonservertest.Settle(t)
				require.Equal(t, 1, photosWithWord(t, daemon))
				<-described
			} else {
				require.Equal(t, "managed-vision", photoPlan.Model)
				turnOnImageReader(t, daemon)
			}
			plan, err := daemon.API().PlanPDFReader(t.Context())
			require.NoError(t, err)
			require.Equal(t, strings.TrimPrefix(scan.URL, "http://"), plan.Provider)
			require.Equal(t, scanModel, plan.Model)
			require.Empty(t, plan.Manager)
			require.Zero(t, scan.Photos.Load())
			_, err = daemon.API().ApplyPDFReader(t.Context(), &apiclient.ApplyPDFReaderRequestOptions{Body: &apiclient.ImageReaderApplyRequest{PlanFingerprint: plan.Fingerprint, Consent: true}})
			require.NoError(t, err)
			daemonservertest.Wake(t)
			select {
			case <-started:
			case <-time.After(packagetest.DaemonStartTimeout):
				t.Fatal("scan did not start")
			}
			path := filepath.Join(t.TempDir(), "during.jpg")
			require.NoError(t, os.WriteFile(path, mediatest.JPEG(1024, 768, color.White), 0600))
			mustCLI(t, "add", path, "--dest", "/photos")
			daemonservertest.Wake(t)
			select {
			case <-described:
			case <-time.After(packagetest.DaemonStartTimeout):
				t.Fatal("photo waited for the scan")
			}
			resume()
			daemonservertest.Settle(t)
			require.EqualValues(t, 2, scan.Photos.Load())
			require.Contains(t, mustCLI(t, "search", "SCANNEEDLE"), "invoice.pdf")
			require.Equal(t, int(photo.Photos.Load()), photosWithWord(t, daemon))
			photo.Mu.Lock()
			defer photo.Mu.Unlock()
			require.Empty(t, photo.Pages)
		})
	}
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
			if !packagetest.RunIsolated(t) {
				return
			}
			provider := daemonservertest.NewReaderServer(t, daemonservertest.ImageReaderKey, "SCANNEEDLE")
			t.Setenv("DOCBANK_TEST_IMAGE_READER_KEY", daemonservertest.ImageReaderKey)
			root := t.TempDir()
			cfg := config.Default()
			reader := daemonservertest.ManagedReaderTable(provider.URL, "synthetic-vision")
			if tc.own {
				t.Setenv("DOCBANK_TEST_VISION_KEY", daemonservertest.ImageReaderKey)
				cfg = modelruntimetest.VisionProcessingConfig(t, provider.URL, vision.ProviderID)
				cfg.RenditionProfiles["aaa-unused-reader"] = cfg.RenditionProfiles["vision"]
				cfg.ProcessingProfiles["photo-processing"] = cfg.ProcessingProfiles["vision"]
				delete(cfg.ProcessingProfiles, "vision")
				reader = config.ImageReaderConfig{}
			}
			data := mediatest.PDFScanPages(2)
			provider.Mu.Lock()
			provider.PageReplies = make(map[[32]byte]string)
			for index, word := range []string{"first page", "SCANNEEDLE"} {
				pixels, err := pdfproduction.RenderPDFPage(t.Context(), data, index, 5000, 1600)
				require.NoError(t, err)
				provider.PageReplies[sha256.Sum256(pixels)] = `{"text":"` + word + `"}`
				if tc.unreadable && index == 0 {
					provider.PageReplies[sha256.Sum256(pixels)] = "not JSON"
				}
			}
			provider.Mu.Unlock()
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
			stop, daemon := daemonservertest.StartImageReaderAt(t, root, cfg, reader)
			defer stop()
			addReaderPDF(t, data, "scan.pdf")
			daemonservertest.Settle(t)
			require.Zero(t, provider.Photos.Load())
			plan, err := daemon.API().PlanPDFReader(t.Context())
			require.NoError(t, err)
			require.NotNil(t, plan.Enabled)
			require.False(t, *plan.Enabled)
			if tc.own {
				require.Empty(t, plan.Manager)
			} else {
				turnOnImageReader(t, daemon)
				require.Zero(t, provider.Photos.Load(), "photo consent does not send PDF pages")
				plan, err = daemon.API().PlanPDFReader(t.Context())
				require.NoError(t, err)
				require.False(t, *plan.Enabled)
			}
			_, err = daemon.API().ApplyPDFReader(t.Context(), &apiclient.ApplyPDFReaderRequestOptions{Body: &apiclient.ImageReaderApplyRequest{PlanFingerprint: plan.Fingerprint, Consent: true}})
			require.NoError(t, err)
			plan, err = daemon.API().PlanPDFReader(t.Context())
			require.NoError(t, err)
			require.True(t, *plan.Enabled)
			daemonservertest.Wake(t)
			daemonservertest.Settle(t)
			require.EqualValues(t, 2, provider.Photos.Load())
			provider.Mu.Lock()
			require.NotEqual(t, provider.Pages[0], provider.Pages[1])
			provider.Mu.Unlock()
			out := mustCLI(t, "search", "SCANNEEDLE")
			require.Contains(t, out, "scan.pdf")
			if tc.unreadable {
				pixels, err := pdfproduction.RenderPDFPage(t.Context(), data, 0, 5000, 1600)
				require.NoError(t, err)
				provider.Mu.Lock()
				provider.PageReplies[sha256.Sum256(pixels)] = `{"text":"REPAIRED"}`
				provider.Mu.Unlock()
				daemonservertest.Wake(t)
				daemonservertest.Settle(t)
				require.EqualValues(t, 2, provider.Photos.Load(), "background work doesn't resend")

				args := []string{"processing", "build", "/scans/scan.pdf", "--profile", config.ImageReaderProfile + "-pdf-pages"}
				build := func() {
					var processingPlan api.ProcessingPlan
					require.NoError(t, json.Unmarshal([]byte(mustCLI(t, "processing", "plan", args[2], args[3], args[4], "--json")), &processingPlan))
					mustCLI(t, append(args, "--plan-fingerprint", processingPlan.Fingerprint, "--consent")...)
					daemonservertest.Wake(t)
					daemonservertest.Settle(t)
				}
				build()
				require.EqualValues(t, 4, provider.Photos.Load(), "building again reads both pages")
				require.Contains(t, mustCLI(t, "search", "REPAIRED"), "scan.pdf")
				build()
				require.EqualValues(t, 4, provider.Photos.Load(), "a whole scan isn't read again")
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
	if !packagetest.RunIsolated(t) {
		return
	}
	provider := daemonservertest.NewReaderServer(t, daemonservertest.ImageReaderKey, "unused")
	var heldClock atomic.Int64
	provider.OnDown = func() { heldClock.CompareAndSwap(0, time.Now().UTC().UnixNano()) }
	// Keep the failed pages waiting for a retry until after the search.
	previousClock := daemonserver.RenditionWorkerClock
	daemonserver.RenditionWorkerClock = func() time.Time {
		if held := heldClock.Load(); held != 0 {
			return time.Unix(0, held).UTC()
		}
		return time.Now().UTC()
	}
	t.Cleanup(func() { daemonserver.RenditionWorkerClock = previousClock })
	t.Setenv("DOCBANK_TEST_IMAGE_READER_KEY", daemonservertest.ImageReaderKey)
	stop, daemon := daemonservertest.StartImageReader(t, config.Default(), daemonservertest.ManagedReaderTable(provider.URL, "synthetic-vision"))
	defer stop()
	addReaderPDF(t, mediatest.PDFScanPages(1), "first.pdf")
	addReaderPDF(t, mediatest.PDFScanPages(2), "second.pdf")
	daemonservertest.Settle(t)
	plan, err := daemon.API().PlanPDFReader(t.Context())
	require.NoError(t, err)
	provider.Down.Store(true)
	_, err = daemon.API().ApplyPDFReader(t.Context(), &apiclient.ApplyPDFReaderRequestOptions{Body: &apiclient.ImageReaderApplyRequest{PlanFingerprint: plan.Fingerprint, Consent: true}})
	require.NoError(t, err)
	daemonservertest.Wake(t)
	daemonservertest.Settle(t)
	require.NotZero(t, heldClock.Load(), "the provider must have received a request")
	out := mustCLI(t, "search", "ZZZMISSING", "--json")
	require.Contains(t, out, "indexing_pending")
}

func TestImageReaderDoesNotDescribeWhenProviderDoesNotAnswer(t *testing.T) {
	provider := daemonservertest.NewReaderServer(t, daemonservertest.ImageReaderKey, "RECEIPT")
	provider.Down.Store(true)
	t.Setenv("DOCBANK_TEST_IMAGE_READER_KEY", daemonservertest.ImageReaderKey)
	stop, daemon := daemonservertest.StartImageReader(t, config.Default(), daemonservertest.ManagedReaderTable(provider.URL, "synthetic-vision"))
	defer stop()
	turnOnImageReader(t, daemon)
	addReaderPhoto(t)
	require.Zero(t, photosWithWord(t, daemon))
}

func TestImageReaderCredentialFileRecoversAndRotates(t *testing.T) {
	var offset atomic.Int64
	previousClock := daemonserver.ProcessingServiceClock
	daemonserver.ProcessingServiceClock = func() time.Time { return time.Now().Add(time.Duration(offset.Load())) }
	t.Cleanup(func() { daemonserver.ProcessingServiceClock = previousClock })
	provider := daemonservertest.NewReaderServer(t, daemonservertest.ImageReaderKey, "RECEIPT")
	provider.OnProbe = func() { offset.Store(0) }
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
	reader := daemonservertest.ManagedReaderTable(provider.URL, "synthetic-vision")
	reader.CredentialEnv = ""
	reader.CredentialFile = path
	stop, daemon := daemonservertest.StartImageReaderAt(t, root, config.Default(), reader)
	require.NotNil(t, daemonservertest.PlanImageReader(t, daemon).Enabled)
	writeSecret(daemonservertest.ImageReaderKey + "\n")

	value, err := config.ReadSecretFile(path)
	require.NoError(t, err)
	require.Equal(t, daemonservertest.ImageReaderKey, value)
	turnOnImageReader(t, daemon)
	addReaderPhoto(t)
	require.Equal(t, 1, photosWithWord(t, daemon))
	stop()
	require.NoError(t, os.Remove(path))
	stop, daemon = daemonservertest.StartImageReaderAt(t, root, config.Default(), reader)
	defer stop()
	require.True(t, *daemonservertest.PlanImageReader(t, daemon).Enabled)
	addReaderPhoto(t)
	require.Equal(t, 1, photosWithWord(t, daemon))
	writeSecret("invalid token")
	_, err = (modelruntime.EnvironmentCredentialSecrets{Files: map[string]string{config.ImageReaderProfile: path}}).ResolveSecret(t.Context(), config.ImageReaderProfile)
	require.Error(t, err)
	provider.Token.Store("rotated-token")
	require.NoError(t, os.WriteFile(path, []byte("rotated-token"), 0o600))
	offset.Store(int64(2 * time.Minute))
	daemonservertest.Wake(t)
	daemonservertest.Settle(t)
	require.Equal(t, 2, photosWithWord(t, daemon))

	provider.Token.Store("live-rotated-token")
	require.NoError(t, os.WriteFile(path, []byte("live-rotated-token"), 0o600))
	addReaderPhoto(t)
	require.Equal(t, 3, photosWithWord(t, daemon))
}

func startRetryingPDFReader(t *testing.T, failures int64) (*daemonservertest.ReaderServer, string, string, func()) {
	t.Helper()
	previous := daemonserver.RenditionWorkerClock
	daemonserver.RenditionWorkerClock = recordtime.Now
	t.Cleanup(func() { daemonserver.RenditionWorkerClock = previous; recordtime.Start(time.Time{}) })
	provider := daemonservertest.NewReaderServer(t, daemonservertest.ImageReaderKey, "RETRYNEEDLE")
	provider.FailPages.Store(failures)
	t.Setenv("DOCBANK_TEST_IMAGE_READER_KEY", daemonservertest.ImageReaderKey)
	root := t.TempDir()
	stop, daemon := daemonservertest.StartImageReaderAt(t, root, config.Default(), daemonservertest.ManagedReaderTable(provider.URL, "synthetic-vision"))
	t.Cleanup(func() { stop() })
	addReaderPDF(t, mediatest.PDFScanPages(2), "candidate.pdf")
	daemonservertest.Settle(t)
	plan, err := daemon.API().PlanPDFReader(t.Context())
	require.NoError(t, err)
	_, err = daemon.API().ApplyPDFReader(t.Context(), &apiclient.ApplyPDFReaderRequestOptions{Body: &apiclient.ImageReaderApplyRequest{PlanFingerprint: plan.Fingerprint, Consent: true}})
	require.NoError(t, err)
	daemonservertest.Wake(t)
	daemonservertest.Settle(t)
	return provider, root, plan.ProfileFingerprint, stop
}

func advancePDFRetry(t *testing.T, delta time.Duration) {
	t.Helper()
	recordtime.Start(recordtime.Now().Add(delta))
	daemonservertest.Wake(t)
	daemonservertest.Settle(t)
}

func TestPDFReaderRetriesSucceedAfterBackoff(t *testing.T) {
	if !packagetest.RunIsolated(t) {
		return
	}
	// Each job attempt makes up to three requests for the first page.
	provider, root, fingerprint, stop := startRetryingPDFReader(t, 6)
	advancePDFRetry(t, 10*time.Second)
	require.EqualValues(t, 6, provider.Photos.Load())
	advancePDFRetry(t, 10*time.Second)
	require.EqualValues(t, 8, provider.Photos.Load())
	stop()
	db, err := corestore.DefaultSQLiteDriver().Open(filepath.Join(root, "docbank.db"), sqlite.OpenOptions{Access: sqlite.ReadOnlyImmutable, TransactionMode: sqlite.Deferred})
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()
	var attempts int
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT j.provider_attempts FROM rendition_jobs j JOIN rendition_job_waiters w ON w.job_id=j.job_id WHERE w.profile_fingerprint=?`, fingerprint).Scan(&attempts))
	require.Equal(t, 3, attempts)
}

func TestPDFReaderExhaustedRetriesStayTerminal(t *testing.T) {
	if !packagetest.RunIsolated(t) {
		return
	}
	provider, root, fingerprint, stop := startRetryingPDFReader(t, 9)
	advancePDFRetry(t, 10*time.Second)
	advancePDFRetry(t, 10*time.Second)
	require.EqualValues(t, 9, provider.Photos.Load())
	advancePDFRetry(t, time.Minute)
	require.EqualValues(t, 9, provider.Photos.Load())
	stop()
	db, err := corestore.DefaultSQLiteDriver().Open(filepath.Join(root, "docbank.db"), sqlite.OpenOptions{Access: sqlite.ReadOnlyImmutable, TransactionMode: sqlite.Deferred})
	require.NoError(t, err)
	var state string
	var attempts, heads int
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT j.state, j.provider_attempts FROM rendition_jobs j JOIN rendition_job_waiters w ON w.job_id=j.job_id WHERE w.profile_fingerprint=?`, fingerprint).Scan(&state, &attempts))
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT count(*) FROM rendition_heads WHERE profile_fingerprint=?`, fingerprint).Scan(&heads))
	require.Equal(t, "failed", state)
	require.Equal(t, 3, attempts)
	require.Zero(t, heads)
	require.NoError(t, db.Close())
	stop = daemonservertest.Start(t)
	defer stop()
	daemonservertest.WaitFor(t, root)
	daemonservertest.Settle(t)
	require.EqualValues(t, 9, provider.Photos.Load(), "restart leaves an exhausted PDF terminal")
	daemonservertest.Wake(t)
	daemonservertest.Settle(t)
	require.EqualValues(t, 9, provider.Photos.Load())

	args := []string{"processing", "build", "/scans/candidate.pdf", "--profile", config.ImageReaderProfile + "-pdf-pages"}
	var processingPlan api.ProcessingPlan
	require.NoError(t, json.Unmarshal([]byte(mustCLI(t, "processing", "plan", args[2], args[3], args[4], "--json")), &processingPlan))
	mustCLI(t, append(args, "--plan-fingerprint", processingPlan.Fingerprint, "--consent")...)
	require.EqualValues(t, 11, provider.Photos.Load(), "building again reads both pages")
	require.Contains(t, mustCLI(t, "search", "RETRYNEEDLE"), "candidate.pdf")
}

func TestPDFReaderManualConsent(t *testing.T) {
	for _, model := range []string{"glm-ocr-lab/Qwen3-VL", scanModel} {
		t.Run(model, func(t *testing.T) {
			if !packagetest.RunIsolated(t) {
				return
			}
			reader := daemonservertest.NewReaderServer(t, "synthetic-vision-key", "WORD")
			cfg := separateReaderConfig(t, reader.URL, reader.URL, false)
			scan := cfg.RenditionProfiles["vision-pdf-pages"]
			descriptor, err := vision.Descriptor(document.PDFPagesProviderID, model, document.RenditionTrustOperatorNetwork)
			require.NoError(t, err)
			if model == scanModel {
				// The released reader requested JSON even for GLM-OCR.
				descriptor.Fingerprint = "b7b904492cf4c2cb928b2ec174e849c57a963966b8041a2fe59b9f088cb08b6c"
			}
			scan.Model, scan.DescriptorFingerprint = model, descriptor.Fingerprint
			scan.DisclosureFingerprint = vision.DisclosureFingerprint(descriptor, reader.URL, scan.DeploymentFingerprint)
			cfg.RenditionProfiles["vision-pdf-pages"] = scan
			root := t.TempDir()
			stop, _ := daemonservertest.StartImageReaderAt(t, root, cfg, config.ImageReaderConfig{})
			addReaderPDF(t, mediatest.PDFScanPages(1), "chosen.pdf")
			addReaderPDF(t, mediatest.PDFScanPages(2), "private.pdf")
			daemonservertest.Settle(t)
			var plan api.ProcessingPlan
			require.NoError(t, json.Unmarshal([]byte(mustCLI(t, "processing", "plan", "/scans/chosen.pdf", "--profile", "scans", "--json")), &plan))
			mustCLI(t, "processing", "build", "/scans/chosen.pdf", "--profile", "scans", "--plan-fingerprint", plan.Fingerprint, "--consent")
			daemonservertest.Wake(t)
			daemonservertest.Settle(t)
			stop()
			stop, daemon := daemonservertest.StartImageReaderAt(t, root, cfg, config.ImageReaderConfig{})
			defer stop()
			daemonservertest.Settle(t)
			status, err := daemon.API().PlanPDFReader(t.Context())
			require.NoError(t, err)
			require.EqualValues(t, 1, reader.Photos.Load())
			if model == scanModel {
				require.NotNil(t, status.Enabled)
				require.False(t, *status.Enabled)
				old, err := cfg.ProcessingProfile("scans")
				require.NoError(t, err)
				_, pins, err := document.CanonicalProfile(old.Document)
				require.NoError(t, err)
				require.NotEqual(t, pins.Profile, status.ProfileFingerprint)
			} else {
				require.Nil(t, status.Enabled)
			}
		})
	}
}
