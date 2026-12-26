package daemonserver_test

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/daemonserver"
	"go.kenn.io/docbank/internal/daemonservertest"
)

func TestDaemonStartsWithRetainedBlobStagingFile(t *testing.T) {
	vault := t.TempDir()
	t.Setenv("DOCBANK_HOME", vault)
	stuck := filepath.Join(vault, "blobs", "tmp", "stuck")
	createUnremovableBlobStagingEntry(t, stuck)
	second := filepath.Join(vault, "blobs", "tmp", "stuck-second")
	createUnremovableBlobStagingEntry(t, second)

	var logs bytes.Buffer
	previous := daemonserver.ServeStderr
	daemonserver.ServeStderr = &logs
	t.Cleanup(func() { daemonserver.ServeStderr = previous })
	stop := daemonservertest.Start(t)
	_, info, ok, err := daemonconn.Find(t.Context(), vault)
	require.NoError(t, err)
	require.True(t, ok)
	assert.True(t, info.OK)
	stop()
	var warningFound bool
	for line := range strings.SplitSeq(logs.String(), "\n") {
		if strings.Contains(line, "blob staging file retained") {
			warningFound = true
			var record struct {
				Error string `json:"error"`
			}
			require.NoError(t, json.Unmarshal([]byte(line), &record))
			assert.Contains(t, record.Error, stuck)
			assert.NotContains(t, record.Error, "\n")
		}
	}
	require.True(t, warningFound, "blob staging warning was not logged")
}
