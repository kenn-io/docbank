package daemonserver

import (
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document/emailpdf"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/processing"
)

func TestConfigureEmailPDFMissingAndInvalidRuntime(t *testing.T) {
	registry := processing.NewRenditionRuntimeRegistry()
	r, err := configureEmailPDF(t.Context(), config.Default(), nil, nil, t.TempDir(), t.TempDir(), registry)
	require.NoError(t, err)
	require.Nil(t, r)
	cfg := config.Default()
	cfg.EmailPDF = &config.EmailPDFConfig{Chromium: "/missing/chrome"}
	r, err = configureEmailPDF(t.Context(), cfg, nil, nil, t.TempDir(), t.TempDir(), registry)
	if runtime.GOOS == "linux" {
		require.Error(t, err)
		require.NotErrorIs(t, err, emailpdf.ErrUnavailable, "malformed Linux configuration must abort startup")
	} else {
		require.ErrorIs(t, err, emailpdf.ErrUnavailable, "unsupported optional rendering must not abort daemon startup")
	}
	require.Nil(t, r)
	require.False(t, registry.Ready())
}
