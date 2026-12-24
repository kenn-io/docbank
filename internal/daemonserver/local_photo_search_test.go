package daemonserver_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/daemonservertest"
	"go.kenn.io/docbank/internal/localmodels"
	"go.kenn.io/docbank/internal/modelruntime"
	"go.kenn.io/docbank/internal/modelruntimetest"
	"go.kenn.io/kit/embedlocal"
)

func TestDaemonPhotoSetupAfterTextConsent(t *testing.T) {
	home, root := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("DOCBANK_HOME", root)
	t.Setenv("DO_NOT_TRACK", "1")
	cfg := modelruntimetest.LocalTextSourceConfig(t, "http://127.0.0.1:12345", "synthetic", "prefix-free", "DOCBANK_TEST_PHOTO_KEY")
	t.Setenv("DOCBANK_TEST_PHOTO_KEY", "synthetic")
	daemonservertest.WriteEmbeddingConfig(t, root, cfg)
	bundle, err := modelruntime.ConfigureEmbeddingRuntimeBundle(cfg)
	require.NoError(t, err)
	profiles, err := modelruntime.ExecutableProcessingProfiles(cfg, bundle)
	require.NoError(t, err)
	profile := profiles["archive"].Profile
	_, fingerprints, err := document.CanonicalProfile(profile)
	require.NoError(t, err)
	started := make(chan struct{})
	oldInstall := localmodels.InstallPhotoRuntime
	localmodels.InstallPhotoRuntime = func(ctx context.Context, _ embedlocal.InstallOptions) (embedlocal.Installation, error) {
		close(started)
		<-ctx.Done()
		return embedlocal.Installation{}, ctx.Err()
	}
	t.Cleanup(func() { localmodels.InstallPhotoRuntime = oldInstall })
	stop := daemonservertest.Start(t)
	defer stop()
	client, err := daemonconn.Ensure(t.Context())
	require.NoError(t, err)
	defer func() { require.NoError(t, client.Close()) }()
	search := func() api.PhotoBrowsePage {
		page, err := client.BrowsePhotoAlbum(t.Context(), api.PhotoBrowseRequest{Query: api.QueryPayload(`{"mode":"semantic","text":"synthetic"}`)})
		require.NoError(t, err)
		return page
	}
	require.Equal(t, "consent_required", search().FallbackReason)
	_, err = client.GrantScopedProcessingConsent(t.Context(), document.ProcessingConsentRequest{
		Principal: "daemon:operator", Scope: "document-processing", ProfileFingerprint: fingerprints.Profile,
		DisclosureFingerprint: profile.Embeddings[0].DisclosureFingerprint, InputClasses: []string{"query_text"},
	})
	require.NoError(t, err)
	require.Equal(t, "models_starting", search().FallbackReason)
	<-started
}
