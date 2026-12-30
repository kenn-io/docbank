package home

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAbsolutePathFollowsLinksBeforeParent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows removes .. from a path before it follows links")
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Join(root, "volume", "sub"), 0o700))
	require.NoError(t, os.Symlink(filepath.Join("volume", "sub"), filepath.Join(root, "current")))
	require.NoError(t, os.Symlink("nowhere", filepath.Join(root, "dangling")))
	t.Chdir(root)
	for _, tc := range []struct{ path, want string }{
		{"current/../recovery", "volume/recovery"},
		{root + "/current/../recovery", "volume/recovery"},
		{"current/../../recovery", "recovery"},
		{"volume/../recovery", "recovery"},
		{"missing/../recovery", "recovery"},
		{"current/recovery", "current/recovery"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			got, err := AbsolutePath(tc.path)
			require.NoError(t, err)
			require.Equal(t, filepath.Join(root, tc.want), got)
		})
	}
	_, err = AbsolutePath("dangling/../recovery")
	require.ErrorIs(t, err, os.ErrNotExist)
	require.NoError(t, os.WriteFile("file", nil, 0o600))
	_, err = AbsolutePath("file/../recovery")
	require.ErrorContains(t, err, "not a folder")
}
