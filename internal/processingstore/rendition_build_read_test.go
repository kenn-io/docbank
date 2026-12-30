package processingstore_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/storetest"
)

func TestRenditionBuildReadDormantAndValidated(t *testing.T) {
	t.Parallel()
	s, versions := storetest.NewRenditionCatalogFixture(t)
	profile := storetest.CatalogProcessingProfile(t, false)
	build := storetest.CatalogRenditionBuild(s, profile)
	_, err := s.RenditionBuild(t.Context(), build.ID)
	require.ErrorIs(t, err, corestore.ErrNotFound)
	_, err = s.RenditionBuild(t.Context(), "invalid")
	require.Error(t, err)
	require.NoError(t, s.StageRenditionBuild(t.Context(), build))
	got, err := s.RenditionBuild(t.Context(), build.ID)
	require.NoError(t, err)
	require.Equal(t, build, got)
	_, err = s.ActiveRendition(t.Context(), versions[0], profile.Fingerprint)
	require.ErrorIs(t, err, corestore.ErrNotFound)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = s.RenditionBuild(ctx, build.ID)
	require.ErrorIs(t, err, context.Canceled)
	// The private fixture deliberately bypasses immutable-row protection so the
	// read seam's validation and vault binding can be exercised against corrupt
	// stored state.
	storetest.MustExec(t, s.DB, "DROP TRIGGER rendition_builds_immutable_update")
	for _, tc := range []struct{ field, value string }{{"completed_at", "invalid"}} {
		t.Run(tc.field, func(t *testing.T) {
			var original string
			require.NoError(t, s.DB.QueryRowContext(t.Context(), "SELECT "+tc.field+" FROM rendition_builds WHERE build_id=?", build.ID).Scan(&original))
			storetest.MustExec(t, s.DB, "UPDATE rendition_builds SET "+tc.field+"=? WHERE build_id=?", tc.value, build.ID)
			_, err = s.RenditionBuild(t.Context(), build.ID)
			require.Error(t, err)
			storetest.MustExec(t, s.DB, "UPDATE rendition_builds SET "+tc.field+"=? WHERE build_id=?", original, build.ID)
		})
	}
	originalVaultID := s.Vault
	s.Vault = "00000000-0000-4000-8000-000000000000"
	_, err = s.RenditionBuild(t.Context(), build.ID)
	require.ErrorContains(t, err, "not store vault")
	s.Vault = originalVaultID
}
