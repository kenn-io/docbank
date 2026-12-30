package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
)

func TestPrintChanges(t *testing.T) {
	t.Parallel()
	watch := func(receive func(corestore.VaultChange) error) (string, error) {
		return "checkpoint", receive(corestore.VaultChange{Cursor: "saved", Kind: "created", NodeID: 42, Revision: 3})
	}
	var out, stderr bytes.Buffer
	require.NoError(t, printChanges(&out, &stderr, false, watch))
	require.Equal(t, "saved\tcreated\t42\t3\n", out.String())
	require.Equal(t, "cursor: checkpoint\n", stderr.String())
	out.Reset()
	stderr.Reset()
	require.NoError(t, printChanges(&out, &stderr, true, watch))
	require.True(t, strings.HasSuffix(out.String(), "\n"))
	require.Equal(t, 1, strings.Count(out.String(), "\n"))
	require.JSONEq(t, `{"cursor":"saved","kind":"created","node_id":42,"revision":3}`, out.String())
	require.Equal(t, "cursor: checkpoint\n", stderr.String())
}
