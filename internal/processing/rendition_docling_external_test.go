package processing_test

import (
	"context"
	"errors"
	"io"
	"net/http"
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

// doclingServer accepts every upload and never finishes a task.
type doclingServer struct {
	uploads, polls int
	accepted       time.Time
	forgotten      bool               // task routes answer 404
	stop           context.CancelFunc // stops the daemon at the next poll
}

func (server *doclingServer) RoundTrip(request *http.Request) (*http.Response, error) {
	status := http.StatusOK
	switch {
	case request.URL.Path == "/v1/convert/file/async":
		server.uploads++
		server.accepted = time.Now()
		_, err := io.Copy(io.Discard, request.Body)
		if err := errors.Join(err, request.Body.Close()); err != nil {
			return nil, err
		}
	case server.stop != nil:
		server.stop()
	default:
		server.polls++
		if server.forgotten {
			status = http.StatusNotFound
		}
	}
	return &http.Response{
		StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}},
		Body: io.NopCloser(strings.NewReader(`{"task_id":"task-1","task_type":"convert","task_status":"started"}`)),
	}, nil
}

// doclingWorker queues one job for the real direct Docling client talking to server.
func doclingWorker(
	t *testing.T, server *doclingServer, profile docling.Profile,
) (*processing.RenditionWorker, *store.Store, string) {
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
	return processing.QueuedRenditionWorker(t, client)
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

// A task that never finishes gets one bounded wait, then waits for an operator.
func TestRenditionWorkerStopsWaitingForUnfinishedDoclingTask(t *testing.T) {
	t.Parallel()
	for name, profile := range map[string]docling.Profile{
		"poll limit":    {MaxPollAttempts: 2},
		"total timeout": {TotalTimeout: time.Minute, MaxPollAttempts: 10_000},
		"upload window": {TotalTimeout: 24 * time.Hour, MaxPollAttempts: 10_000},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			t.Run("first run", func(t *testing.T) { testUnfinishedDoclingTask(t, profile, 0) })
			t.Run("restart soon", func(t *testing.T) { testUnfinishedDoclingTask(t, profile, 4*time.Minute) })
			t.Run("restart overdue", func(t *testing.T) { testUnfinishedDoclingTask(t, profile, time.Hour) })
		})
	}
}

// away is how long the daemon stays stopped during the first wait; zero keeps it running.
func testUnfinishedDoclingTask(t *testing.T, profile docling.Profile, away time.Duration) {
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
		assert.Equal(t, store.RenditionJobOperatorRequired, job.State)
		assert.Equal(t, 1, server.uploads)
	})
}
