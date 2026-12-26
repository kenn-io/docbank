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
	request.RetryFailed = new(RenditionRetry)
	job, waiter := queueRendition(t, s, request)
	at := time.Now().UTC()
	claim, err := s.ClaimRenditionJob(t.Context(), job.ID, "worker", at, time.Minute, nil)
	require.NoError(t, err)
	_, err = s.BeginRenditionProvider(t.Context(), claim, waiter.ID, at, renditionJobTestSnapshot(request))
	require.NoError(t, err)
	require.NoError(t, s.CheckpointRenditionProvider(t.Context(), claim, "retained-handle", at))
	require.NoError(t, s.MarkRenditionJobFailed(t.Context(), claim, RenditionFailureProviderTaskFailed, at))
	request.ContentVersionID = versions[1]
	_, _, err = s.EnqueueRenditionJob(t.Context(), request)
	require.ErrorIs(t, err, ErrRenditionJobTerminal, "a copy in the same setup must not resend a failed worker task")

	request.RetryFailed = new(RenditionRetry)
	retried, _ := mustEnqueueRendition(t, s, request)
	require.Equal(t, job.ID, retried.ID)
	claim, err = s.ClaimRenditionJob(t.Context(), job.ID, "retry", time.Now().UTC().Add(time.Second), time.Minute, nil)
	require.NoError(t, err)
	require.Empty(t, claim.ResumeHandle)
	work, err := s.RenditionJobWorkByClaim(t.Context(), claim, time.Now().UTC().Add(time.Second))
	require.NoError(t, err)
	require.Nil(t, work.ExecutionSnapshot)
	require.Equal(t, RenditionPhaseQueued, work.Job.Phase)
}

func TestRenditionRetryResumesTaskAfterRejectedKey(t *testing.T) {
	t.Parallel()
	s, versions := newRenditionCatalogFixture(t)
	request := renditionJobTestRequest(versions[0], catalogProcessingProfile(t, false))
	job, waiter := queueRendition(t, s, request)
	claim, now := claimRendition(t, s, job.ID, "worker")
	beginRendition(t, s, claim, waiter.ID, request, now)
	require.NoError(t, s.CheckpointRenditionProvider(t.Context(), claim, "accepted-task", now.Add(2*time.Second)))
	require.NoError(t, s.MarkRenditionJobFailed(t.Context(), claim, RenditionFailureProviderAuthentication, now.Add(3*time.Second)))
	_, _, err := s.EnqueueRenditionJob(t.Context(), request)
	require.ErrorIs(t, err, ErrRenditionJobTerminal)
	request.RetryFailed = new(RenditionRetry)
	retried, _ := mustEnqueueRendition(t, s, request)
	resumed, _ := claimRendition(t, s, retried.ID, "retry")
	require.Equal(t, "accepted-task", resumed.ResumeHandle)
}

// A person's request sends a failed conversion again; automatic ones do not.
func checkFailedRenditionRetryOnRequest(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	s := open(t)
	versions := seedRenditionCatalogVersions(t, s)
	request := renditionJobTestRequest(versions[0], catalogProcessingProfile(t, false))
	job, waiter := queueRendition(t, s, request)
	for _, code := range []RenditionFailureCode{RenditionFailureTerminal, RenditionFailureProviderAuthentication,
		RenditionFailureUnsupportedInput, RenditionFailureProviderRejected, RenditionFailureDocumentCharsExceeded} {
		at := time.Now().UTC().Add(time.Second)
		claim, err := s.ClaimRenditionJob(t.Context(), job.ID, "worker", at, time.Minute, nil)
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
		var failed *RenditionJobFailedError
		require.ErrorAs(t, err, &failed)
		require.Equal(t, code, failed.Code)

		retry := request
		retry.RetryFailed = new(RenditionRetry)
		if code == RenditionFailureDocumentCharsExceeded {
			// Only a new limit, which makes a new job, can change this result.
			_, _, err = s.EnqueueRenditionJob(t.Context(), retry)
			require.ErrorAs(t, err, &failed)
			require.Equal(t, code, failed.Code)
			require.Equal(t, 131_900, failed.Characters)
			require.Equal(t, 100_000, failed.CharacterLimit)
			continue
		}
		retried, _ := mustEnqueueRendition(t, s, retry)
		require.Equal(t, job.ID, retried.ID)
		require.Equal(t, RenditionJobQueued, retried.State, code)
		require.Equal(t, RenditionPhaseQueued, retried.Phase, code)
		require.Zero(t, retried.ProviderAttempts, code)
		require.Empty(t, retried.FailureCode, code)
	}
}
