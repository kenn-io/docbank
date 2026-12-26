package main

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/daemonservertest"
)

func TestDaemonProcessesEmailWithoutExternalRenditionProvider(t *testing.T) {
	_ = setupVaultHome(t)
	source := writeSourceFile(t, "message.eml", "Content-Type: text/plain; charset=utf-8\r\n\r\ndaemonemailmarker")
	mustCLI(t, "add", source, "--dest", "/mail")
	daemonservertest.Settle(t)
	out := mustCLI(t, "search", "daemonemailmarker")
	require.Contains(t, out, "/mail/message.eml")
}
