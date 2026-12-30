package main

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestListingsKeepOneRowPerDocument(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows refuses control characters in file names")
	}
	setupVaultHome(t)
	folder := filepath.Join(t.TempDir(), "inbox")
	require.NoError(t, os.Mkdir(folder, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(folder, "invoice\nid:9  fake.txt"), []byte("synthetic"), 0o600))
	_, err := runCLI(t, "document", "add", folder, "--dest", "/")
	require.NoError(t, err)
	mustCLI(t, "tag", "create", "invoices")
	mustCLI(t, "tag", "assign", "invoices", "/inbox/invoice\nid:9  fake.txt")
	for _, args := range [][]string{
		{"document", "list", "/inbox"},
		{"document", "tree", "/inbox"},
		{"search", "invoice"},
		{"tag", "nodes", "invoices"},
		{"refs", fmt.Sprintf("%x", sha256.Sum256([]byte("synthetic")))},
	} {
		output, err := runCLI(t, args...)
		require.NoError(t, err)
		require.Contains(t, output, `invoice\nid:9  fake.txt`, "%v", args)
	}
	_, err = runCLI(t, "rm", "/inbox/invoice\nid:9  fake.txt")
	require.NoError(t, err)
	output, err := runCLI(t, "trash", "list")
	require.NoError(t, err)
	require.Contains(t, output, `invoice\nid:9  fake.txt`)
}

func TestDisplayNameEscapesWhatCanFakeARow(t *testing.T) {
	for name, want := range map[string]string{
		"Résumé 2026 (草案).pdf":     "Résumé 2026 (草案).pdf",
		"a.txt\nid:9  file  b.txt": `a.txt\nid:9  file  b.txt`,
		"a\tb\rc\x1b[2Kd\x7f":      `a\tb\rc\x1b[2Kd\x7f`,
		"a\u2028b\u202egpj.exe":    `a\u2028b\u202egpj.exe`,
		"a\u009b2Jb":               `a\u009b2Jb`,
	} {
		require.Equal(t, want, displayName(name))
	}
}
