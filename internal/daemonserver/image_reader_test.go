package daemonserver_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/daemonservertest"
)

func TestImageReaderWithoutItsVariableOffersNothing(t *testing.T) {
	provider := daemonservertest.NewReaderServer(t, daemonservertest.ImageReaderKey, "RECEIPT")
	t.Setenv("DOCBANK_TEST_IMAGE_READER_KEY", "")
	stop, daemon := daemonservertest.StartImageReader(t, config.Default(), daemonservertest.ManagedReaderTable(provider.URL, "synthetic-vision"))
	defer stop()
	plan := daemonservertest.PlanImageReader(t, daemon)
	require.Nil(t, plan.Enabled)
	require.Empty(t, plan.Manager)
}

func TestImageReaderSkipsANameThePersonAlreadyUses(t *testing.T) {
	managed := daemonservertest.NewReaderServer(t, daemonservertest.ImageReaderKey, "RECEIPT")
	t.Setenv("DOCBANK_TEST_IMAGE_READER_KEY", daemonservertest.ImageReaderKey)
	cfg := config.Default()
	cfg.RetrievalProfiles[config.ImageReaderProfile] = config.RetrievalProfileConfig{LexicalLimit: 5, VectorLimit: 5}
	stop, daemon := daemonservertest.StartImageReader(t, cfg, daemonservertest.ManagedReaderTable(managed.URL, "other-model"))
	defer stop()
	plan := daemonservertest.PlanImageReader(t, daemon)
	require.Nil(t, plan.Enabled, "no managed reader is offered")
	require.Empty(t, plan.Manager)
}

func TestInvalidImageReaderDoesNotStopDaemon(t *testing.T) {
	t.Setenv("DOCBANK_TEST_IMAGE_READER_KEY", daemonservertest.ImageReaderKey)
	stop, daemon := daemonservertest.StartImageReader(t, config.Default(), daemonservertest.ManagedReaderTable("http://example.com:4100", "synthetic-vision"))
	defer stop()
	require.Nil(t, daemonservertest.PlanImageReader(t, daemon).Enabled)
}

func TestImageReaderRejectsMultilineCredential(t *testing.T) {
	t.Setenv("DOCBANK_TEST_IMAGE_READER_KEY", "first\nsecond")
	provider := daemonservertest.NewReaderServer(t, daemonservertest.ImageReaderKey, "synthetic")
	stop, daemon := daemonservertest.StartImageReader(t, config.Default(), daemonservertest.ManagedReaderTable(provider.URL, "synthetic-vision"))
	defer stop()
	require.Nil(t, daemonservertest.PlanImageReader(t, daemon).Enabled)
}
