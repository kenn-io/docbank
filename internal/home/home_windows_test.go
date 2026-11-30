//go:build windows

package home

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/testutil"
	"go.kenn.io/docbank/internal/winsecurity"
	"go.kenn.io/kit/safefileio"
	"golang.org/x/sys/windows"
)

func TestEnsureCreatesPrivateWindowsLayout(t *testing.T) {
	layout := Layout{Root: t.TempDir()}
	configPath := filepath.Join(layout.Root, "config.toml")
	require.NoError(t, os.WriteFile(configPath, []byte("[server]\napi_key = \"private\"\n"), 0o600))
	require.NoError(t, layout.Ensure())
	dirs := []string{layout.Root, filepath.Join(layout.Root, "blobs"), filepath.Join(layout.Root, "blobs", "tmp"), filepath.Join(layout.Root, "email-pdf-spool"), filepath.Join(layout.Root, "logs")}
	require.Equal(t, dirs, layout.directories())
	for _, dir := range dirs {
		require.NoError(t, safefileio.ValidatePrivateDir(dir))
	}
	database, err := safefileio.OpenCurrentUserFile(layout.DBPath())
	require.NoError(t, err)
	require.NoError(t, database.Close())
	configFile, err := winsecurity.OpenRestrictedCurrentUserFile(configPath)
	require.NoError(t, err)
	require.NoError(t, configFile.Close())
}

func TestEnsureDirectoriesLeavesMovedChildDACLUnchanged(t *testing.T) {
	for i, name := range (Layout{Root: "vault"}).directories() {
		t.Run(name, func(t *testing.T) {
			layout := Layout{Root: t.TempDir()}
			require.NoError(t, layout.EnsureDirectories())
			source := t.TempDir()
			testutil.SetEveryoneDACL(t, source)
			file := filepath.Join(source, "child")
			require.NoError(t, os.WriteFile(file, []byte("data"), 0o600))
			moved := filepath.Join(layout.directories()[i], "child")
			require.NoError(t, os.Rename(file, moved))
			before, err := windows.GetNamedSecurityInfo(moved, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
			require.NoError(t, err)
			require.Contains(t, before.String(), "WD")
			require.NoError(t, layout.EnsureDirectories())
			after, err := windows.GetNamedSecurityInfo(moved, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
			require.NoError(t, err)
			require.Contains(t, after.String(), "WD")
			require.Equal(t, before.String(), after.String())
		})
	}
}

func TestEnsureDirectoriesRepairsWrongFolder(t *testing.T) {
	for i, name := range (Layout{Root: "vault"}).directories() {
		t.Run(name, func(t *testing.T) {
			layout := Layout{Root: t.TempDir()}
			require.NoError(t, layout.EnsureDirectories())
			dir := layout.directories()[i]
			testutil.SetEveryoneDACL(t, dir)
			require.NoError(t, layout.EnsureDirectories())
			require.NoError(t, safefileio.ValidatePrivateDir(dir))
		})
	}
}

func TestOpenAndLockExclusiveCreatesWindowsDirectoriesPrivateAtomically(t *testing.T) {
	target := filepath.Join(t.TempDir(), "first", "second", "vault")
	seen := 0
	root, lock, err := (Layout{Root: target}).createAndLockExclusiveWith(
		nil,
		func(_ int, created *os.Root) error {
			seen++
			return safefileio.ValidatePrivateDir(created.Name())
		},
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, root.Close()) })
	t.Cleanup(func() { require.NoError(t, lock.Release()) })
	require.Equal(t, 3, seen)
}
