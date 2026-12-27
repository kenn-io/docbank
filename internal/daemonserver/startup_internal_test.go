package daemonserver

import (
	"context"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/home"
	"go.kenn.io/docbank/internal/jobs"
	"go.kenn.io/docbank/internal/modelruntimetest"
	"go.kenn.io/docbank/internal/packagetest"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/telemetry"
)

func TestDaemonFailedInitDoesNotCloseStoreUnderRunningJobs(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	layout := home.Layout{Root: dir}
	require.NoError(t, layout.Ensure())

	cfg, _ := modelruntimetest.MistralOCRProcessingConfig(t)
	profile := cfg.RenditionProfiles["documents"]
	profile.Runtime = nil
	cfg.RenditionProfiles["documents"] = profile
	cfg.Watches = []config.WatchConfig{{
		Name:            "inbox",
		Source:          t.TempDir(),
		Destination:     "/inbox",
		Profile:         "documents",
		CaptureOnChange: true,
		SettleTime:      config.Duration(time.Second),
		ScanInterval:    config.Duration(time.Second),
	}}
	// Configuration validation must pass so initialization opens the store and
	// hits the executable-runtime check inside initializeDaemonVault.
	require.NoError(t, cfg.Validate())

	supervisor := jobs.New(t.Context(), nil)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), packagetest.DaemonShutdownTimeout)
		defer cancel()
		_ = supervisor.Shutdown(ctx)
	})
	logger := slog.New(slog.DiscardHandler)
	reporter := telemetry.New(telemetry.Options{Dir: layout.Root, Logger: logger})
	t.Cleanup(func() { require.NoError(t, reporter.Close()) })
	registered := false
	_, err = initializeDaemonVault(daemonVaultParams{
		rootCtx:           t.Context(),
		sigCtx:            t.Context(),
		layout:            layout,
		cfg:               cfg,
		logger:            logger,
		telemetryReporter: reporter,
		jobSupervisor:     supervisor,
		tracker:           api.NewActivityTracker(),
		startedAt:         time.Now(),
		shutdownToken:     "test-token",
		stop:              func(bool) {},
		apiAddr:           "127.0.0.1:0",
		registerVault:     func(*daemonVault) { registered = true },
	})
	require.ErrorContains(t, err, `watch "inbox" profile "documents" has no executable runtime`)
	assert.False(t, registered, "failed initialization must not hand off vault ownership")
	assert.Empty(t, supervisor.Snapshot(), "failed initialization must not launch any supervised worker before closing storage")

	// Confirm the database was created during Phase 1 and cleanly closed on failure.
	reopened, err := store.Open(t.Context(), layout.DBPath())
	require.NoError(t, err)
	require.NoError(t, reopened.Close())
}
