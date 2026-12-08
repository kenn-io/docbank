package main

import (
	"encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/misslog"
)

func TestMissLogLabelSurvivesRestart(t *testing.T) {
	home := t.TempDir()
	t.Setenv("DOCBANK_HOME", home)
	configure := func(enabled bool) {
		require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), fmt.Appendf(nil, "[miss_log]\nenabled = %t\n", enabled), 0o600))
	}
	list := func() []misslog.Receipt {
		out, err := runCLI(t, "miss-log", "list")
		require.NoError(t, err, out)
		var page api.MissLogPage
		require.NoError(t, json.Unmarshal([]byte(out), &page))
		return page.Items
	}

	configure(true)
	stop := startServe(t)
	out, err := runCLI(t, "search", "synthetic absent question", "--mode", "lexical", "--json")
	require.NoError(t, err, out)
	record := waitForDaemon(t, home)
	connection := daemonconn.New("http://"+record.Address, record.Metadata["api_key"])
	defer func() { _ = connection.Close() }()
	_, err = connection.Search(t.Context(), "synthetic bare api question", 20)
	require.NoError(t, err)
	rows := list()
	require.Len(t, rows, 1, "only the CLI's submitted empty search records a receipt")
	require.Nil(t, rows[0].Label)
	out, err = runCLI(t, "miss-log", "label", rows[0].ID, "--verdict", "none_in_vault")
	require.NoError(t, err, out)
	require.JSONEq(t, `{"verdict":"none_in_vault"}`, out)
	stop()

	// Recording off: the kept receipt and its label remain manageable.
	configure(false)
	stop = startServe(t)
	defer stop()
	_, err = runCLI(t, "search", "second synthetic absent question", "--mode", "lexical", "--json")
	require.NoError(t, err)
	reread := list()
	require.Len(t, reread, 1)
	require.Equal(t, rows[0].ID, reread[0].ID)
	require.Equal(t, rows[0].Query, reread[0].Query)
	require.Equal(t, &misslog.Label{Verdict: misslog.VerdictNoneInVault}, reread[0].Label)
	out, err = runCLI(t, "miss-log", "label", rows[0].ID, "--verdict", "none_in_vault", "--expected", "1")
	require.Error(t, err, out)
	out, err = runCLI(t, "miss-log", "label", rows[0].ID, "--verdict", "missing")
	require.NoError(t, err, out)
	require.Equal(t, &misslog.Label{Verdict: misslog.VerdictMissing}, list()[0].Label)
}
