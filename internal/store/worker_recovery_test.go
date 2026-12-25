package store

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func checkWorkerFailedTaskRetry(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	s := open(t)
	versions := seedRenditionCatalogVersions(t, s)
	profile := catalogProcessingProfile(t, false)
	request := renditionJobTestRequest(versions[0], profile)
	job, waiter := queueRendition(t, s, request)
	at := time.Now().UTC()
	claim, err := s.ClaimRenditionJob(t.Context(), job.ID, "worker", at, time.Minute)
	require.NoError(t, err)
	_, err = s.BeginRenditionProvider(t.Context(), claim, waiter.ID, at, renditionJobTestSnapshot(request))
	require.NoError(t, err)
	require.NoError(t, s.CheckpointRenditionProvider(t.Context(), claim, "retained-handle", at))
	require.NoError(t, s.MarkRenditionJobFailed(t.Context(), claim, RenditionFailureProviderTaskFailed, at))
	retried, _ := mustEnqueueRendition(t, s, request)
	require.Equal(t, job.ID, retried.ID)
	claim, err = s.ClaimRenditionJob(t.Context(), job.ID, "retry", time.Now().UTC().Add(time.Second), time.Minute)
	require.NoError(t, err)
	require.Empty(t, claim.ResumeHandle)
	work, err := s.RenditionJobWorkByClaim(t.Context(), claim, time.Now().UTC().Add(time.Second))
	require.NoError(t, err)
	require.Nil(t, work.ExecutionSnapshot)
	require.Equal(t, RenditionPhaseQueued, work.Job.Phase)
}

// A person's request sends a failed conversion again; automatic ones do not.
func checkFailedRenditionRetryOnRequest(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	s := open(t)
	versions := seedRenditionCatalogVersions(t, s)
	request := renditionJobTestRequest(versions[0], catalogProcessingProfile(t, false))
	job, waiter := queueRendition(t, s, request)
	for _, code := range []RenditionFailureCode{RenditionFailureTerminal, RenditionFailureProviderAuthentication,
		RenditionFailureUnsupportedInput, RenditionFailureDocumentCharsExceeded, "provider_rejected"} {
		at := time.Now().UTC().Add(time.Second)
		claim, err := s.ClaimRenditionJob(t.Context(), job.ID, "worker", at, time.Minute)
		require.NoError(t, err)
		_, err = s.BeginRenditionProvider(t.Context(), claim, waiter.ID, at, renditionJobTestSnapshot(request))
		require.NoError(t, err)
		if code == RenditionFailureDocumentCharsExceeded {
			require.NoError(t, s.MarkRenditionJobTooLong(t.Context(), claim, 131_900, 100_000, at))
			sized, err := s.RenditionJobByID(t.Context(), job.ID)
			require.NoError(t, err)
			require.Equal(t, code, sized.FailureCode)
			require.Equal(t, 131_900, sized.FailureCharacters)
			require.Equal(t, 100_000, sized.FailureCharacterLimit)
		} else {
			require.NoError(t, s.MarkRenditionJobFailed(t.Context(), claim, code, at))
		}
		_, _, err = s.EnqueueRenditionJob(t.Context(), request)
		require.ErrorIs(t, err, ErrRenditionJobTerminal, code)

		retry := request
		retry.RetryFailed = true
		// A job that failed during this run is not sent again.
		retry.RetryFailedBefore = at
		_, _, err = s.EnqueueRenditionJob(t.Context(), retry)
		var failed *RenditionJobFailedError
		require.ErrorAs(t, err, &failed)
		require.Equal(t, code, failed.Code)

		retry.RetryFailedBefore = at.Add(time.Nanosecond)
		retried, _ := mustEnqueueRendition(t, s, retry)
		require.Equal(t, job.ID, retried.ID)
		require.Equal(t, RenditionJobQueued, retried.State, code)
		require.Equal(t, RenditionPhaseQueued, retried.Phase, code)
		require.Zero(t, retried.ProviderAttempts, code)
		require.Empty(t, retried.FailureCode, code)
		// A job reads its sizes only for an over-limit failure, so check the row.
		var cleared int
		require.NoError(t, s.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM rendition_jobs
			WHERE job_id=$1 AND failure_characters IS NULL AND failure_character_limit IS NULL`, job.ID).Scan(&cleared))
		require.Equal(t, 1, cleared, code)
	}
}
