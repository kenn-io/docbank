package api

import (
	"log/slog"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/jobs"
	"go.kenn.io/docbank/internal/processing"
)

// The job supervisor recovers a panic in a processing run, so the daemon
// keeps serving. The request that started the run waits for its result and
// must be answered, or the browser waits until the user gives up.
func TestProcessingRunThatPanicsStillAnswersItsRequest(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		supervisor := jobs.New(t.Context(), slog.New(slog.DiscardHandler))
		started, done := make(chan processing.Job, 1), make(chan processingStartResult, 1)
		// The run panics as soon as it uses the nil processing service.
		require.NoError(t, startProcessingRun(t.Context(), Deps{Jobs: supervisor}, processing.StartRequest{}, started, done))

		result := <-done
		require.ErrorIs(t, result.err, errProcessingRunEnded)
		require.NoError(t, supervisor.Shutdown(t.Context()))
	})
}
