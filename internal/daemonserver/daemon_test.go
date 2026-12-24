package daemonserver_test

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/daemonservertest"
	"go.kenn.io/kit/packstore"
)

func TestServeRecoversInterruptedRestoreBeforeInitializingVault(t *testing.T) {
	dir := t.TempDir()
	digest := ""
	handoff, err := blob.NewPrimaryRestoreHandoff(
		filepath.Join(dir, "blobs"),
		packstore.Ownership{
			Format: packstore.OwnershipFormatV1,
			Vault:  "50000000-0000-4000-8000-000000000001",
			Store:  "50000000-0000-4000-8000-000000000002",
			Epoch:  "50000000-0000-4000-8000-000000000003",
		},
		&digest,
	)
	require.NoError(t, err)
	require.NoError(t, handoff.Prepare(t.Context()))
	t.Setenv("DOCBANK_HOME", dir)

	daemonservertest.Start(t)
	daemonservertest.WaitFor(t, dir)
	pending, err := blob.PrimaryRestoreHandoffPending(filepath.Join(dir, "blobs"))
	require.NoError(t, err)
	assert.False(t, pending)
}
