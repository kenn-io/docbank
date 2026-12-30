package processingstore_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

func checkWorkerFailedTaskRetry(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s := open(t)
	versions := storetest.SeedRenditionCatalogVersions(t, s)
	profile := storetest.CatalogProcessingProfile(t, false)
	request := storetest.RenditionJobTestRequest(versions[0], profile)
	job, waiter := storetest.QueueRendition(t, s, request)
	at := time.Now().UTC()
	claim, err := s.ClaimRenditionJob(t.Context(), job.ID, "worker", at, time.Minute, nil)
	require.NoError(t, err)
	_, err = s.BeginRenditionProvider(t.Context(), claim, waiter.ID, at, storetest.RenditionJobTestSnapshot(request))
	require.NoError(t, err)
	require.NoError(t, s.CheckpointRenditionProvider(t.Context(), claim, "retained-handle", at))
	require.NoError(t, s.MarkRenditionJobFailed(t.Context(), claim, processingstore.RenditionFailureProviderTaskFailed, at))
	retried, _ := storetest.MustEnqueueRendition(t, s, request)
	require.Equal(t, job.ID, retried.ID)
	claim, err = s.ClaimRenditionJob(t.Context(), job.ID, "retry", time.Now().UTC().Add(time.Second), time.Minute, nil)
	require.NoError(t, err)
	require.Empty(t, claim.ResumeHandle)
	work, err := s.RenditionJobWorkByClaim(t.Context(), claim, time.Now().UTC().Add(time.Second))
	require.NoError(t, err)
	require.Nil(t, work.ExecutionSnapshot)
	require.Equal(t, processingstore.RenditionPhaseQueued, work.Job.Phase)
}

// A person's request sends a failed conversion again; automatic ones do not.
func checkFailedRenditionRetryOnRequest(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s := open(t)
	versions := storetest.SeedRenditionCatalogVersions(t, s)
	request := storetest.RenditionJobTestRequest(versions[0], storetest.CatalogProcessingProfile(t, false))
	job, waiter := storetest.QueueRendition(t, s, request)
	for _, code := range []processingstore.RenditionFailureCode{processingstore.RenditionFailureTerminal, processingstore.RenditionFailureProviderAuthentication,
		processingstore.RenditionFailureUnsupportedInput, processingstore.RenditionFailureProviderRejected, processingstore.RenditionFailureDocumentCharsExceeded} {
		at := time.Now().UTC().Add(time.Second)
		claim, err := s.ClaimRenditionJob(t.Context(), job.ID, "worker", at, time.Minute, nil)
		require.NoError(t, err)
		_, err = s.BeginRenditionProvider(t.Context(), claim, waiter.ID, at, storetest.RenditionJobTestSnapshot(request))
		require.NoError(t, err)
		if code == processingstore.RenditionFailureDocumentCharsExceeded {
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
		require.ErrorIs(t, err, processingstore.ErrRenditionJobTerminal, code)
		var failed *processingstore.RenditionJobFailedError
		require.ErrorAs(t, err, &failed)
		require.Equal(t, code, failed.Code)

		retry := request
		retry.ExplicitStart = true
		if code == processingstore.RenditionFailureDocumentCharsExceeded {
			// Only a new limit, which makes a new job, can change this result.
			_, _, err = s.EnqueueRenditionJob(t.Context(), retry)
			require.ErrorAs(t, err, &failed)
			require.Equal(t, code, failed.Code)
			require.Equal(t, 131_900, failed.Characters)
			require.Equal(t, 100_000, failed.CharacterLimit)
			continue
		}
		retried, _ := storetest.MustEnqueueRendition(t, s, retry)
		require.Equal(t, job.ID, retried.ID)
		require.Equal(t, processingstore.RenditionJobQueued, retried.State, code)
		require.Equal(t, processingstore.RenditionPhaseQueued, retried.Phase, code)
		require.Zero(t, retried.ProviderAttempts, code)
		require.Empty(t, retried.FailureCode, code)
	}
}
