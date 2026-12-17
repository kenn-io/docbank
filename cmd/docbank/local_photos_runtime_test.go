package main

import (
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/jobs"
	"go.kenn.io/docbank/internal/processing"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/kit/embedlocal"
)

func TestLocalPhotoModelIdentity(t *testing.T) {
	for _, tc := range []struct {
		id    string
		start bool
	}{{config.LocalPhotosModelID, true}, {"wrong-model", false}} {
		t.Run(tc.id, func(t *testing.T) {
			started := false
			err := resolveAndStartPhotos(t.Context(), embedlocal.Installation{}, func(context.Context, embedlocal.Installation) (string, error) { return tc.id, nil }, func(context.Context) error { started = true; return nil })
			if tc.start {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, "unexpected photo model identity")
			}
			require.Equal(t, tc.start, started)
		})
	}
}

func TestLocalPhotoSetupCoalescesAndRespectsWithdrawal(t *testing.T) {
	t.Parallel()
	supervisor := jobs.New(t.Context(), slog.Default())
	t.Cleanup(supervisor.Stop)
	started, release := make(chan struct{}), make(chan struct{})
	calls := 0
	setup := &photoSetup{jobs: supervisor, eligible: func(context.Context) (bool, error) { return true, nil }, initialize: func(context.Context) (bool, error) { calls++; close(started); <-release; return true, nil }}
	require.Equal(t, "models_downloading", setup.start(t.Context()))
	<-started
	require.Equal(t, "models_downloading", setup.start(t.Context()))
	close(release)
	require.NoError(t, supervisor.Shutdown(t.Context()))
	require.Equal(t, 1, calls)
	setup.eligible = func(context.Context) (bool, error) { return false, nil }
	require.Equal(t, "consent_required", setup.start(t.Context()))
	require.Equal(t, 1, calls)
}

func TestLocalPhotoSetupRetriesFailure(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		supervisor := jobs.New(t.Context(), slog.Default())
		t.Cleanup(supervisor.Stop)
		calls := 0
		setup := &photoSetup{jobs: supervisor, eligible: func(context.Context) (bool, error) { return true, nil }, initialize: func(context.Context) (bool, error) {
			calls++
			if calls == 1 {
				return false, errors.New("download failed")
			}
			return true, nil
		}}
		require.Equal(t, "models_downloading", setup.start(t.Context()))
		synctest.Wait()
		require.Equal(t, "provider_unavailable", setup.start(t.Context()))
		synctest.Wait()
		require.Empty(t, setup.start(t.Context()))
		require.Equal(t, 2, calls)
	})
}

func TestLocalPhotoProfileConfiguredImagePrecedence(t *testing.T) {
	photo, err := localPhotoProfile()
	require.NoError(t, err)
	require.False(t, hasImageQueryBinding(nil))
	require.True(t, hasImageQueryBinding(map[string]processing.ProfileConfig{"configured": photo}))
}

func TestLocalPhotosRequireConsentedTextProvider(t *testing.T) {
	t.Parallel()
	catalog, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "catalog.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, catalog.Close()) })
	cfg, err := config.Default().WithLocalText(embedlocal.TextModel)
	require.NoError(t, err)
	bundle, err := configureEmbeddingRuntimeBundle(cfg)
	require.NoError(t, err)
	profiles, err := executableProcessingProfiles(cfg, bundle)
	require.NoError(t, err)
	active, err := hasConsentedTextQuery(t.Context(), catalog, profiles)
	require.NoError(t, err)
	require.False(t, active)
	profile := profiles[config.LocalTextProfile]
	_, fingerprints, err := document.CanonicalProfile(profile.Profile)
	require.NoError(t, err)
	binding := profile.Profile.Embeddings[0]
	_, err = catalog.GrantConsent(t.Context(), store.ProcessingConsentGrantRequest{Principal: "daemon:operator", Scope: "document-processing", ProfileFingerprint: fingerprints.Profile, DisclosureFingerprint: binding.DisclosureFingerprint, InputClasses: []string{"query_text"}})
	require.NoError(t, err)
	active, err = hasConsentedTextQuery(t.Context(), catalog, profiles)
	require.NoError(t, err)
	require.True(t, active)
}
