package main

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/winsecurity"
)

func assertRecoveryPrivate(t *testing.T, path string) {
	t.Helper()
	file, err := winsecurity.OpenRestrictedCurrentUserFile(path)
	require.NoError(t, err)
	require.NoError(t, file.Close())
}
