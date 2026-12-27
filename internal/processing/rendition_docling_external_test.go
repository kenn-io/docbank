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
	rejectPoll     bool               // the polling key is invalid
	failed         bool               // the first accepted task failed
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
		case server.rejectPoll:
			status = http.StatusUnauthorized
		case server.failed && task == "task-1":
			state = "failure"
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
	return doclingASRClientAt(t, server, 100_000)
}

// Each transcript limit is its own descriptor, as each profile's is.
func doclingASRClientAt(t *testing.T, server *doclingServer, maxChars int) *docling.ASRClient {
	t.Helper()
	server.asr = true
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
			setup, indexed, _ := processing.TwoFileLocalText(t, client())
			// Docling gets one recording at a time, and documents all at once.
			sent, ready := 2, 1
			if server.asr {
				sent, ready = 1, 0
			}
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan error, 1)
			go func() { done <- setup.Backfill(ctx, slog.New(slog.DiscardHandler)) }()

			time.Sleep(15 * time.Minute)
			synctest.Wait()
			require.Equal(t, sent, server.uploads)
			require.Equal(t, ready, indexed())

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
			setup, indexed, _ := processing.TwoFileLocalText(t, client())
			sent, ready := 2, 1
			if server.asr {
				sent, ready = 1, 0
			}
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
			require.Equal(t, sent, server.uploads)
			require.Equal(t, ready, indexed())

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
			setup, _, _ := processing.TwoFileLocalText(t, client())
			sent := 2
			if server.asr {
				sent = 1
			}
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan error, 1)
			go func() { done <- setup.Backfill(ctx, slog.New(slog.DiscardHandler)) }()
			time.Sleep(15 * time.Minute)
			synctest.Wait()
			cancel()
			require.ErrorIs(t, <-done, context.Canceled)
			require.Equal(t, sent, server.uploads)

			plan, err := setup.Plan(t.Context(), "local")
			require.NoError(t, err)
			apply := func() error {
				_, err := setup.Apply(t.Context(), "local", plan.Fingerprint)
				return err
			}
			require.ErrorIs(t, apply(), processing.ErrRenditionRuntimeUnavailable)
			require.Equal(t, sent, server.uploads)

			server.finished = true
			time.Sleep(time.Minute)
			processing.RunNextRendition(t, setup)
			if server.asr {
				// The second recording is still queued under the previous profile.
				plan, err = setup.Plan(t.Context(), "local")
				require.NoError(t, err)
				require.ErrorIs(t, apply(), processing.ErrRenditionRuntimeUnavailable)
				require.Equal(t, 1, server.uploads)
				processing.RunNextRendition(t, setup)
			}
			plan, err = setup.Plan(t.Context(), "local")
			require.NoError(t, err)
			require.NoError(t, apply())
			require.Equal(t, 2, server.uploads)

			time.Sleep(time.Minute)
			processing.RunNextRendition(t, setup)
			require.Equal(t, 2, server.uploads, "worker resent a recording after setup")
		})
	})
}

func TestLocalTextSetupWaitsForBusyDocling(t *testing.T) {
	t.Parallel()
	doclingKinds(t, func(t *testing.T, server *doclingServer, client func() document.RenditionProvider) {
		t.Helper()
		synctest.Test(t, func(t *testing.T) {
			server.busy, server.finished = true, true
			setup, indexed, _ := processing.TwoFileLocalText(t, client())
			plan, err := setup.Plan(t.Context(), "local")
			require.NoError(t, err)

			_, err = setup.Apply(t.Context(), "local", plan.Fingerprint)

			require.NoError(t, err)
			assert.Equal(t, 2, indexed())
			assert.Equal(t, 3, server.uploads)
		})
	})
}

func TestLocalTextSetupBehindAnotherDoclingTranscription(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct{ overdue, otherProfile bool }{
		"waits for a short one":       {},
		"waits for another profile's": {otherProfile: true},
		"stops at an overdue one":     {overdue: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				server := &doclingServer{}
				var other []document.RenditionProvider
				uploads := 2
				if test.otherProfile {
					// Its transcript doesn't serve setup's profile, which sends the file again.
					other = append(other, doclingASRClientAt(t, server, 50_000))
					uploads = 3
				}
				setup, _, transcribeLast := processing.TwoFileLocalText(t, doclingASRClient(t, server), other...)
				plan, err := setup.Plan(t.Context(), "local")
				require.NoError(t, err)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				transcribed, applied := make(chan error, 1), make(chan error, 1)
				apply := func() {
					_, err := setup.Apply(t.Context(), "local", plan.Fingerprint)
					applied <- err
				}
				go func() { transcribed <- transcribeLast(ctx) }()
				synctest.Wait()
				require.Equal(t, 1, server.uploads)

				if test.overdue {
					time.Sleep(15 * time.Minute)
					apply()
					require.ErrorContains(t, <-applied, "a file is still converting")
					cancel()
					require.ErrorIs(t, <-transcribed, context.Canceled)
					return
				}
				go apply()
				time.Sleep(time.Minute)
				synctest.Wait()
				require.Equal(t, 1, server.uploads)
				require.Empty(t, applied, "setup did not wait")

				server.finished = true
				require.NoError(t, <-transcribed)
				require.NoError(t, <-applied)
				assert.Equal(t, uploads, server.uploads)
			})
		})
	}
}

// A task saved by a profile that's gone is never collected, so it holds nothing.
func TestRemovedDoclingProfileDoesNotHoldRecordings(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		removed, kept := &doclingServer{}, &doclingServer{finished: true}
		transcribe, removeFirst := processing.TwoProfileRecordings(t, [2]document.RenditionProvider{
			doclingASRClientAt(t, removed, 100_000),
			doclingASRClientAt(t, kept, 50_000),
		})
		ctx, cancel := context.WithCancel(t.Context())
		first, second := make(chan error, 1), make(chan error, 1)
		go func() { first <- transcribe[0](ctx) }()
		synctest.Wait()
		require.Equal(t, 1, removed.uploads)
		time.Sleep(time.Minute)
		cancel()
		require.ErrorIs(t, <-first, context.Canceled)
		removeFirst()

		ctx, cancel = context.WithCancel(t.Context())
		go func() { second <- transcribe[1](ctx) }()
		time.Sleep(15 * time.Minute)
		synctest.Wait()

		require.Equal(t, 1, kept.uploads)
		require.NoError(t, <-second)
		cancel()
	})
}

// The old worker saved a generic terminal failure even when polling returned 401.
// Keep the real client and its checkpoint, but reproduce that classification.
type legacyPollingClient struct{ *docling.Client }

func (client legacyPollingClient) RenderResumable(ctx context.Context, upload document.AuthorizedUpload,
	auth document.RenditionAuthorization, resume *document.RenditionResumeHandle, checkpoint document.RenditionResumeCheckpoint,
) (document.RenditionResult, error) {
	result, err := client.Client.RenderResumable(ctx, upload, auth, resume, checkpoint)
	if failure, ok := errors.AsType[*document.RenditionProviderError](err); ok && failure.Code() == document.RenditionErrorAuthentication {
		legacy, invalid := document.NewRenditionProviderError(document.RenditionErrorMalformedEvidence, 0, failure)
		if invalid != nil {
			return result, invalid
		}
		return result, legacy
	}
	return result, err
}

func TestBuildResumesDoclingTaskAfterUpgrade(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		server := &doclingServer{rejectPoll: true}
		_, _, build := processing.TwoFileLocalText(t, legacyPollingClient{doclingClient(t, server, docling.Profile{})})
		var failure *store.RenditionJobFailedError
		require.ErrorAs(t, build(t.Context()), &failure)
		require.Equal(t, store.RenditionFailureTerminal, failure.Code)
		require.Equal(t, 1, server.polls)
		server.rejectPoll, server.finished = false, true
		require.NoError(t, build(t.Context()))
		require.Equal(t, 1, server.uploads, "the accepted task still has its result")
	})
}

func TestBuildRetriesFailedDoclingTaskWithNewUpload(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		server := &doclingServer{failed: true}
		_, _, build := processing.TwoFileLocalText(t, doclingClient(t, server, docling.Profile{}))
		require.ErrorIs(t, build(t.Context()), processing.ErrRenditionFailed)
		require.Equal(t, 1, server.uploads)
		require.NoError(t, build(t.Context()))
		require.Equal(t, 2, server.uploads)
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
