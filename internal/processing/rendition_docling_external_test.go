package processing_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"path"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/docling"
	"go.kenn.io/docbank/internal/processing"
	"go.kenn.io/docbank/internal/store"
)

// doclingServer accepts every upload. The first task finishes only once told
// to; a task for a later upload has already finished.
type doclingServer struct {
	uploads, polls int
	accepted       time.Time
	busy           bool               // the next upload is refused
	asr            bool               // results are timed transcripts
	forgotten      bool               // task routes answer 404
	finished       bool               // the task succeeded and has a result
	stop           context.CancelFunc // stops the daemon at the next poll
}

func (server *doclingServer) RoundTrip(request *http.Request) (*http.Response, error) {
	status := http.StatusOK
	header := http.Header{"Content-Type": {"application/json"}}
	task, state := path.Base(request.URL.Path), "started"
	body := ""
	switch {
	case request.URL.Path == "/v1/convert/file/async":
		server.uploads++
		server.accepted = time.Now()
		_, err := io.Copy(io.Discard, request.Body)
		if err := errors.Join(err, request.Body.Close()); err != nil {
			return nil, err
		}
		task = "task-" + strconv.Itoa(server.uploads)
		if server.busy {
			server.busy, status = false, http.StatusTooManyRequests
			header.Set("Retry-After", "30")
		}
	case server.stop != nil:
		server.stop()
	default:
		server.polls++
		done := server.finished || task != "task-1"
		switch {
		case server.forgotten:
			status = http.StatusNotFound
		case done && server.asr && strings.HasPrefix(request.URL.Path, "/v1/result/"):
			body = `{"document":{"filename":"talk.wav","json_content":{"schema_name":"DoclingDocument","version":"1.10.0","texts":[{"text":"needle","source":[{"kind":"track","start_time":0,"end_time":0.001}]}]}},"status":"success","errors":[]}`
		case done && strings.HasPrefix(request.URL.Path, "/v1/result/"):
			body = `{"document":{"filename":"scan.pdf","md_content":"needle","json_content":{"schema_name":"DoclingDocument","version":"1.7.0","pages":{"1":{}},"texts":[{"text":"needle","prov":[{"page_no":1}]}]}},"status":"success","errors":[]}`
		case done:
			state = "success"
		}
	}
	if body == "" {
		body = `{"task_id":"` + task + `","task_type":"convert","task_status":"` + state + `"}`
	}
	return &http.Response{
		StatusCode: status, Header: header,
		Body: io.NopCloser(strings.NewReader(body)),
	}, nil
}

// doclingClient is the real direct Docling client talking to server.
func doclingClient(t *testing.T, server *doclingServer, profile docling.Profile) *docling.Client {
	t.Helper()
	descriptor, err := document.NewRenditionDescriptor(document.RenditionDescriptor{
		ID: document.DoclingProviderID, ContractVersion: document.RenditionProviderContractVersion,
		PolicyFingerprint: strings.Repeat("a", 64),
		TrustBoundary:     document.RenditionTrustOperatorNetwork,
		SupportedFormats: []document.RenditionFormatCapability{{
			MediaFamily: "pdf", MediaType: "application/pdf", InputKind: document.RenditionInputOriginalFile,
		}},
		ReturnsStructured: true,
		ArtifactRoles:     []document.EvidenceArtifactRole{document.EvidenceArtifactStructured},
	})
	require.NoError(t, err)
	profile.Origin, profile.Descriptor = "http://127.0.0.1:5001", descriptor
	client, err := docling.New(profile, nil, &http.Client{Transport: server})
	require.NoError(t, err)
	return client
}

// doclingASRClient is the real direct transcription client talking to server.
func doclingASRClient(t *testing.T, server *doclingServer) *docling.ASRClient {
	t.Helper()
	server.asr = true
	const maxChars = 100_000
	fingerprint, err := docling.ASRPolicyFingerprint(maxChars)
	require.NoError(t, err)
	descriptor, err := document.NewRenditionDescriptor(document.RenditionDescriptor{
		ID: document.DoclingProviderID, ContractVersion: document.RenditionProviderContractVersion,
		PolicyFingerprint: fingerprint, TrustBoundary: document.RenditionTrustOperatorNetwork,
		SupportedFormats: []document.RenditionFormatCapability{
			{MediaFamily: "audio", MediaType: "audio/mpeg", InputKind: document.RenditionInputOriginalFile},
			{MediaFamily: "audio", MediaType: "audio/wav", InputKind: document.RenditionInputOriginalFile},
		},
		ReturnsStructured: true,
		ArtifactRoles:     []document.EvidenceArtifactRole{document.EvidenceArtifactTranscript},
	})
	require.NoError(t, err)
	client, err := docling.NewASR(docling.ASRProfile{
		Origin: "http://127.0.0.1:5001", Descriptor: descriptor,
		MaxTranscriptChars: maxChars,
	}, nil, &http.Client{Transport: server})
	require.NoError(t, err)
	return client
}

// doclingKinds runs test against the document client and the transcription client.
func doclingKinds(t *testing.T, test func(*testing.T, *doclingServer, func() document.RenditionProvider)) {
	t.Helper()
	t.Run("document", func(t *testing.T) {
		t.Parallel()
		server := &doclingServer{}
		test(t, server, func() document.RenditionProvider { return doclingClient(t, server, docling.Profile{}) })
	})
	t.Run("audio", func(t *testing.T) {
		t.Parallel()
		server := &doclingServer{}
		test(t, server, func() document.RenditionProvider { return doclingASRClient(t, server) })
	})
}

// doclingWorker queues one job for server.
func doclingWorker(
	t *testing.T, server *doclingServer, profile docling.Profile,
) (*processing.RenditionWorker, *store.Store, string) {
	t.Helper()
	return processing.QueuedRenditionWorker(t, doclingClient(t, server, profile))
}

func TestLocalTextBackfillMovesPastUnfinishedDoclingConversion(t *testing.T) {
	t.Parallel()
	doclingKinds(t, func(t *testing.T, server *doclingServer, client func() document.RenditionProvider) {
		t.Helper()
		synctest.Test(t, func(t *testing.T) {
			setup, indexed := processing.TwoFileLocalText(t, client())
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan error, 1)
			go func() { done <- setup.Backfill(ctx, slog.New(slog.DiscardHandler)) }()

			time.Sleep(15 * time.Minute)
			synctest.Wait()
			require.Equal(t, 2, server.uploads)
			require.Equal(t, 1, indexed())

			server.finished = true
			time.Sleep(15 * time.Minute)
			synctest.Wait()
			require.Equal(t, 2, indexed())
			require.Equal(t, 2, server.uploads)

			cancel()
			require.ErrorIs(t, <-done, context.Canceled)
		})
	})
}

func TestLocalTextSetupStopsAtUnfinishedDoclingConversion(t *testing.T) {
	t.Parallel()
	doclingKinds(t, func(t *testing.T, server *doclingServer, client func() document.RenditionProvider) {
		t.Helper()
		synctest.Test(t, func(t *testing.T) {
			setup, indexed := processing.TwoFileLocalText(t, client())
			apply := func() error {
				plan, err := setup.Plan(t.Context(), "local")
				require.NoError(t, err)
				done := make(chan error, 1)
				go func() {
					_, err := setup.Apply(t.Context(), "local", plan.Fingerprint)
					done <- err
				}()
				time.Sleep(30 * time.Minute)
				synctest.Wait()
				select {
				case err = <-done:
				default:
					require.FailNow(t, "setup is still waiting")
				}
				return err
			}

			require.ErrorIs(t, apply(), processing.ErrRenditionRuntimeUnavailable)
			require.Equal(t, 2, server.uploads)
			require.Equal(t, 1, indexed())

			server.finished = true
			require.NoError(t, apply())
			require.Equal(t, 2, indexed())
			require.Equal(t, 2, server.uploads)
		})
	})
}

// Setup changes the processing profile, so it must find the conversion that
// the previous profile already sent.
func TestLocalTextSetupWaitsOnConversionAlreadySent(t *testing.T) {
	t.Parallel()
	doclingKinds(t, func(t *testing.T, server *doclingServer, client func() document.RenditionProvider) {
		t.Helper()
		synctest.Test(t, func(t *testing.T) {
			setup, _ := processing.TwoFileLocalText(t, client())
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan error, 1)
			go func() { done <- setup.Backfill(ctx, slog.New(slog.DiscardHandler)) }()
			time.Sleep(15 * time.Minute)
			synctest.Wait()
			cancel()
			require.ErrorIs(t, <-done, context.Canceled)
			require.Equal(t, 2, server.uploads)

			plan, err := setup.Plan(t.Context(), "local")
			require.NoError(t, err)
			apply := func() error {
				_, err := setup.Apply(t.Context(), "local", plan.Fingerprint)
				return err
			}
			require.ErrorIs(t, apply(), processing.ErrRenditionRuntimeUnavailable)
			require.Equal(t, 2, server.uploads)

			server.finished = true
			time.Sleep(time.Minute)
			processing.RunNextRendition(t, setup)
			plan, err = setup.Plan(t.Context(), "local")
			require.NoError(t, err)
			require.NoError(t, apply())
			require.Equal(t, 2, server.uploads)
		})
	})
}

// The sent conversion can only run under the settings that sent it. If their
// consent is revoked and Docling forgets the task, setup must still get the file
// converted rather than leave it out.
func TestLocalTextSetupSendsForgottenFileAfterConsentRevoked(t *testing.T) {
	t.Parallel()
	doclingKinds(t, func(t *testing.T, server *doclingServer, client func() document.RenditionProvider) {
		t.Helper()
		synctest.Test(t, func(t *testing.T) {
			setup, indexed := processing.TwoFileLocalText(t, client())
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan error, 1)
			go func() { done <- setup.Backfill(ctx, slog.New(slog.DiscardHandler)) }()
			time.Sleep(15 * time.Minute)
			synctest.Wait()
			cancel()
			require.ErrorIs(t, <-done, context.Canceled)
			require.Equal(t, 2, server.uploads)
			_, err := setup.Service.RevokeConsent(t.Context())
			require.NoError(t, err)
			server.forgotten = true

			apply := func() error {
				plan, err := setup.Plan(t.Context(), "local")
				require.NoError(t, err)
				_, err = setup.Apply(t.Context(), "local", plan.Fingerprint)
				return err
			}
			require.ErrorIs(t, apply(), processing.ErrRenditionRuntimeUnavailable)

			processing.RunNextRendition(t, setup)
			server.forgotten, server.finished = false, true
			require.NoError(t, apply())
			require.Equal(t, 3, server.uploads)
			// Both files under setup's settings, and one from before.
			require.Equal(t, 3, indexed())
		})
	})
}

func TestLocalTextSetupWaitsForBusyDocling(t *testing.T) {
	t.Parallel()
	doclingKinds(t, func(t *testing.T, server *doclingServer, client func() document.RenditionProvider) {
		t.Helper()
		synctest.Test(t, func(t *testing.T) {
			server.busy, server.finished = true, true
			setup, indexed := processing.TwoFileLocalText(t, client())
			plan, err := setup.Plan(t.Context(), "local")
			require.NoError(t, err)

			_, err = setup.Apply(t.Context(), "local", plan.Fingerprint)

			require.NoError(t, err)
			assert.Equal(t, 2, indexed())
			assert.Equal(t, 3, server.uploads)
		})
	})
}

func TestRenditionWorkerReuploadsForgottenDoclingTaskWithinLimit(t *testing.T) {
	t.Parallel()
	t.Run("first poll", func(t *testing.T) { testForgottenDoclingTask(t, false) })
	t.Run("after resume", func(t *testing.T) { testForgottenDoclingTask(t, true) })
}

func testForgottenDoclingTask(t *testing.T, resume bool) {
	t.Helper()
	t.Parallel()
	server := &doclingServer{forgotten: true}
	worker, catalog, jobID := doclingWorker(t, server, docling.Profile{})
	now := time.Now()
	synctest.Test(t, func(t *testing.T) {
		// Queued work keeps the timestamps assigned by the real fixture.
		time.Sleep(time.Until(now))
		for attempt := 1; attempt <= store.RenditionProviderAttemptLimit; attempt++ {
			if resume {
				stopped, stop := context.WithCancel(t.Context())
				server.stop = stop
				_, err := worker.RunOne(stopped)
				require.ErrorIs(t, err, context.Canceled)
				server.stop = nil
				require.Equal(t, attempt, server.uploads)
				time.Sleep(2 * time.Minute) // the stopped daemon's claim expires
			}
			processed, err := worker.RunOne(t.Context())
			require.NoError(t, err)
			require.True(t, processed)
			require.Equal(t, attempt, server.uploads)
			require.Equal(t, attempt, server.polls)
		}
		job, err := catalog.RenditionJobByID(t.Context(), jobID)
		require.NoError(t, err)
		assert.Equal(t, store.RenditionJobFailed, job.State)
		assert.Equal(t, store.RenditionFailureTerminal, job.FailureCode)
		processed, err := worker.RunOne(t.Context())
		require.NoError(t, err)
		require.False(t, processed)
	})
}

// A task that outlasts its bounded wait is checked again until Docling finishes.
func TestRenditionWorkerCollectsSlowDoclingTask(t *testing.T) {
	t.Parallel()
	for name, profile := range map[string]docling.Profile{
		"poll limit":    {MaxPollAttempts: 2},
		"total timeout": {TotalTimeout: time.Minute, MaxPollAttempts: 10_000},
		"upload window": {TotalTimeout: 24 * time.Hour, MaxPollAttempts: 10_000},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			// Every task is overdue after its first wait, so one case collects it.
			collect := name == "poll limit"
			t.Run("first run", func(t *testing.T) { testSlowDoclingTask(t, profile, 0, collect) })
			t.Run("restart soon", func(t *testing.T) { testSlowDoclingTask(t, profile, 4*time.Minute, false) })
			t.Run("restart overdue", func(t *testing.T) { testSlowDoclingTask(t, profile, time.Hour, false) })
		})
	}
}

// away is how long the daemon stays stopped during the first wait; zero keeps it running.
func testSlowDoclingTask(t *testing.T, profile docling.Profile, away time.Duration, collect bool) {
	t.Helper()
	t.Parallel()
	server := &doclingServer{}
	worker, catalog, jobID := doclingWorker(t, server, profile)
	now := time.Now()
	synctest.Test(t, func(t *testing.T) {
		// Queued work keeps the timestamps assigned by the real fixture.
		time.Sleep(time.Until(now))
		if away > 0 {
			stopped, stop := context.WithCancel(t.Context())
			server.stop = stop
			_, err := worker.RunOne(stopped)
			require.ErrorIs(t, err, context.Canceled)
			server.stop, server.polls = nil, 0
			time.Sleep(away)
		}
		started := time.Now()
		processed, err := worker.RunOne(t.Context())
		require.NoError(t, err)
		require.True(t, processed)
		// The bound counts from acceptance; an overdue task gets one more check.
		assert.LessOrEqual(t, time.Since(server.accepted), max(10*time.Minute, away+2*time.Second))
		if away == time.Hour || (profile.TotalTimeout > 0 && away >= profile.TotalTimeout) {
			assert.Equal(t, 1, server.polls)
			assert.LessOrEqual(t, time.Since(started), 2*time.Second)
		}
		job, err := catalog.RenditionJobByID(t.Context(), jobID)
		require.NoError(t, err)
		require.Equal(t, store.RenditionJobRetryWait, job.State)
		if !collect {
			return
		}

		// Past every profile's limit, after the retry delay.
		time.Sleep(max(10*time.Minute-time.Since(server.accepted), 0) + 30*time.Second)
		server.polls = 0
		processed, err = worker.RunOne(t.Context())
		require.NoError(t, err)
		require.True(t, processed)
		assert.Equal(t, 1, server.polls)

		server.finished = true
		time.Sleep(30 * time.Second)
		processed, err = worker.RunOne(t.Context())
		require.NoError(t, err)
		require.True(t, processed)
		job, err = catalog.RenditionJobByID(t.Context(), jobID)
		require.NoError(t, err)
		assert.Equal(t, store.RenditionJobCompleted, job.State)
		assert.Equal(t, 1, server.uploads)
	})
}
