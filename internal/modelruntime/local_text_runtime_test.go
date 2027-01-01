package modelruntime_test

import (
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/modelruntime"
	"go.kenn.io/docbank/internal/modelruntimetest"
	"go.kenn.io/docbank/internal/processing"
	"go.kenn.io/kit/embedlocal"
	"go.kenn.io/kit/embedlocal/embedassets"
)

func TestBuiltInModelError(t *testing.T) {
	_, err := embedassets.PinnedBundle("darwin", "amd64")
	require.Error(t, err)
	wrapped := fmt.Errorf("install: %w", err)
	require.ErrorIs(t, modelruntime.BuiltInModelError("darwin", "amd64", wrapped), processing.ErrBuiltInModelUnsupported)
	require.Same(t, wrapped, modelruntime.BuiltInModelError("darwin", "arm64", wrapped))
	require.Same(t, wrapped, modelruntime.BuiltInModelError("linux", "amd64", wrapped))
	require.Same(t, context.Canceled, modelruntime.BuiltInModelError("darwin", "amd64", context.Canceled))
	require.NoError(t, modelruntime.BuiltInModelError("darwin", "amd64", nil))
}

func TestLocalEmbeddingOriginWithRuntime(t *testing.T) {
	modelruntimetest.IsolateUserHome(t)
	for _, tc := range []struct{ name, failure string }{
		{"installed", ""},
		{"discovery_failure", "discover local embeddings"},
		{"install_failure", "reuse local embeddings installation"},
		{"startup_failure", "start local embeddings"},
		{"restart_required", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			installed := false
			dataDir := t.TempDir()
			restart := &embedlocal.RestartRequiredError{PID: 12345}
			model := embedlocal.TextModel
			if tc.name == "restart_required" {
				model = embedlocal.FaceModel
			}
			origin, err := modelruntime.LocalEmbeddingOriginWithRuntime(t.Context(), model, nil, func(_ context.Context, opts embedlocal.Options) (string, error) {
				require.True(t, opts.SkipOllama)
				require.Equal(t, model, opts.Model)
				if tc.name == "restart_required" {
					require.False(t, installed, "restart must not start the old server")
					return "", restart
				}
				if tc.name == "discovery_failure" || (installed && tc.name == "startup_failure") {
					return "", errors.New("synthetic runtime failure")
				}
				if !installed {
					return "", embedlocal.ErrNotFound
				}
				require.Equal(t, "synthetic-kennembed", opts.Executable)
				require.Equal(t, dataDir, opts.DataDir)
				return "http://127.0.0.1:12345/v1", nil
			}, func(_ context.Context, opts embedlocal.InstallOptions) (embedlocal.Installation, error) {
				require.Equal(t, model, opts.Model)
				installed = true
				if tc.name == "install_failure" {
					return embedlocal.Installation{}, errors.New("synthetic install failure")
				}
				return embedlocal.Installation{Executable: "synthetic-kennembed", DataDir: dataDir}, nil
			})
			if tc.name == "restart_required" {
				require.ErrorIs(t, err, restart)
				require.True(t, installed)
				require.Empty(t, origin)
				return
			}
			if tc.failure != "" {
				require.ErrorContains(t, err, tc.failure)
				return
			}
			require.NoError(t, err)
			require.Equal(t, "http://127.0.0.1:12345", origin)
		})
	}
}

func TestFaceStartupReusesSelectedModel(t *testing.T) {
	modelruntimetest.IsolateUserHome(t)
	server := httptest.NewServer(modelruntimetest.LocalTextDiscoveryHandler(embedlocal.FaceModel))
	defer server.Close()
	modelruntimetest.RegisterLocalRuntime(t, server.URL)
	origin, err := modelruntime.LocalEmbeddingOrigin(t.Context(), embedlocal.FaceModel, nil)
	require.NoError(t, err)
	require.Equal(t, server.URL, origin)
}
