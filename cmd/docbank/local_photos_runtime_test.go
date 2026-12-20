package main

import (
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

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

func TestLocalPhotoResolveReportsDownloadOnlyWhenMissing(t *testing.T) {
	for _, missing := range []bool{false, true} {
		t.Run(strconv.FormatBool(missing), func(t *testing.T) {
			setup := &photoSetup{state: "models_starting"}
			var calls []bool
			id, err := setup.resolveModel(t.Context(), embedlocal.Installation{}, func(_ context.Context, _ embedlocal.Installation, offline bool) (string, error) {
				calls = append(calls, offline)
				if offline && missing {
					return "", errors.New("not cached")
				}
				if !offline {
					require.Equal(t, "models_downloading", setup.status())
				}
				return config.LocalPhotosModelID, nil
			})
			require.NoError(t, err)
			require.Equal(t, config.LocalPhotosModelID, id)
			require.Equal(t, "models_starting", setup.status())
			if missing {
				require.Equal(t, []bool{true, false}, calls)
			} else {
				require.Equal(t, []bool{true}, calls)
			}
		})
	}
}

func TestLocalPhotoSetupCoalescesAndRespectsWithdrawal(t *testing.T) {
	t.Parallel()
	supervisor := jobs.New(t.Context(), slog.Default())
	t.Cleanup(supervisor.Stop)
	started, release := make(chan struct{}), make(chan struct{})
	calls := 0
	setup := &photoSetup{jobs: supervisor, eligible: func(context.Context) (bool, error) { return true, nil }, active: func(context.Context) (bool, error) { return false, nil }, initialize: func(context.Context) (bool, error) { calls++; close(started); <-release; return true, nil }}
	require.Equal(t, "models_starting", setup.start(t.Context()))
	<-started
	require.Equal(t, "models_starting", setup.start(t.Context()))
	require.Equal(t, "models_starting", setup.status())
	setup.setState("models_downloading")
	require.Equal(t, "models_downloading", setup.start(t.Context()))
	require.Equal(t, "models_downloading", setup.status())
	setup.setState("models_starting")
	require.Equal(t, "models_starting", setup.start(t.Context()))
	close(release)
	require.NoError(t, supervisor.Shutdown(t.Context()))
	require.Empty(t, setup.status())
	require.Equal(t, 1, calls)
	setup.eligible = func(context.Context) (bool, error) { return false, nil }
	require.Equal(t, "consent_required", setup.start(t.Context()))
	require.Equal(t, 1, calls)
	synctest.Test(t, func(t *testing.T) {
		supervisor := jobs.New(t.Context(), slog.Default())
		t.Cleanup(supervisor.Stop)
		calls := 0
		setup := &photoSetup{jobs: supervisor, eligible: func(context.Context) (bool, error) { return true, nil }, active: func(context.Context) (bool, error) { return calls >= 2, nil }, initialize: func(context.Context) (bool, error) {
			calls++
			if calls == 1 {
				return false, errors.New("download failed")
			}
			return true, nil
		}}
		require.Equal(t, "models_starting", setup.start(t.Context()))
		synctest.Wait()
		require.Equal(t, "provider_unavailable", setup.start(t.Context()))
		synctest.Wait()
		require.Empty(t, setup.start(t.Context()))
		require.Equal(t, 2, calls)
	})
}

func TestLocalPhotoSetupRenewsRevokedConsent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		supervisor := jobs.New(t.Context(), slog.Default())
		t.Cleanup(supervisor.Stop)
		eligible, active, calls := true, false, 0
		setup := &photoSetup{
			jobs:       supervisor,
			eligible:   func(context.Context) (bool, error) { return eligible, nil },
			active:     func(context.Context) (bool, error) { return active, nil },
			initialize: func(context.Context) (bool, error) { calls++; active = true; return true, nil },
		}
		require.Equal(t, "models_starting", setup.start(t.Context()))
		synctest.Wait()
		require.Empty(t, setup.start(t.Context()))
		eligible, active = false, false
		require.Equal(t, "consent_required", setup.start(t.Context()))
		eligible = true
		require.Equal(t, "models_starting", setup.start(t.Context()))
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
	require.False(t, hasTextEmbedding(nil))
	require.True(t, hasTextEmbedding(profiles))
	active, expiry, err := hasConsentedTextQuery(t.Context(), catalog, profiles)
	require.NoError(t, err)
	require.False(t, active)
	require.Nil(t, expiry)
	profile := profiles[config.LocalTextProfile]
	_, fingerprints, err := document.CanonicalProfile(profile.Profile)
	require.NoError(t, err)
	binding := profile.Profile.Embeddings[0]
	_, err = catalog.GrantConsent(t.Context(), store.ProcessingConsentGrantRequest{Principal: "daemon:operator", Scope: "document-processing", ProfileFingerprint: fingerprints.Profile, DisclosureFingerprint: binding.DisclosureFingerprint, InputClasses: []string{"query_text"}})
	require.NoError(t, err)
	active, expiry, err = hasConsentedTextQuery(t.Context(), catalog, profiles)
	require.NoError(t, err)
	require.True(t, active)
	require.Nil(t, expiry)
	expiresAt := time.Now().UTC().Add(time.Hour).Truncate(time.Microsecond)
	_, err = catalog.GrantConsent(t.Context(), store.ProcessingConsentGrantRequest{Principal: "daemon:operator", Scope: "document-processing", ProfileFingerprint: fingerprints.Profile, DisclosureFingerprint: binding.DisclosureFingerprint, InputClasses: []string{"query_text"}, ExpiresAt: &expiresAt})
	require.NoError(t, err)
	active, expiry, err = hasConsentedTextQuery(t.Context(), catalog, profiles)
	require.NoError(t, err)
	require.True(t, active)
	require.NotNil(t, expiry)
	require.True(t, expiresAt.Equal(*expiry))
}

func TestLocalPhotoSetupRestartWithActiveConsent(t *testing.T) {
	supervisor := jobs.New(t.Context(), slog.Default())
	t.Cleanup(supervisor.Stop)
	started, release := make(chan struct{}), make(chan struct{})
	setup := &photoSetup{jobs: supervisor, eligible: func(context.Context) (bool, error) { return true, nil }, active: func(context.Context) (bool, error) { return true, nil }, initialize: func(context.Context) (bool, error) { close(started); <-release; return true, nil }}
	t.Cleanup(func() { close(release) })
	require.Empty(t, setup.start(t.Context()))
	<-started
	require.Empty(t, setup.start(t.Context()))
}

func TestConsentedTextQueryUsesLongestConsent(t *testing.T) {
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
	first := profiles[config.LocalTextProfile]
	second := first
	second.Profile.Embeddings = slices.Clone(first.Profile.Embeddings)
	second.Profile.Embeddings[0].Name = "other-text"
	second.EmbeddingProviders = map[string]document.EmbeddingProvider{"other-text": first.EmbeddingProviders[first.Profile.Embeddings[0].Name]}
	profiles = map[string]processing.ProfileConfig{"first": first, "second": second}
	expires := time.Now().UTC().Add(time.Hour).Truncate(time.Microsecond)
	grant := func(profile processing.ProfileConfig, expiry *time.Time) {
		_, fingerprints, err := document.CanonicalProfile(profile.Profile)
		require.NoError(t, err)
		_, err = catalog.GrantConsent(t.Context(), store.ProcessingConsentGrantRequest{Principal: "daemon:operator", Scope: "document-processing", ProfileFingerprint: fingerprints.Profile, DisclosureFingerprint: profile.Profile.Embeddings[0].DisclosureFingerprint, InputClasses: []string{"query_text"}, ExpiresAt: expiry})
		require.NoError(t, err)
	}
	grant(first, &expires)
	grant(second, nil)
	for range 100 {
		active, expiry, err := hasConsentedTextQuery(t.Context(), catalog, profiles)
		require.NoError(t, err)
		require.True(t, active)
		require.Nil(t, expiry)
	}
	later := expires.Add(time.Hour)
	grant(second, &later)
	for range 100 {
		active, expiry, err := hasConsentedTextQuery(t.Context(), catalog, profiles)
		require.NoError(t, err)
		require.True(t, active)
		require.NotNil(t, expiry)
		require.True(t, later.Equal(*expiry))
	}
}
