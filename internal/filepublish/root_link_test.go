//go:build linux || darwin

package filepublish

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestRootPublicationFallsBackToNoReplaceLink(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		renameErr error
		linkErr   error // nil runs the real hard link
		existing  bool
		noStage   bool
		published bool
	}{
		{name: "rename flags unsupported", renameErr: unix.EINVAL, published: true},
		{name: "no-replace unsupported", renameErr: unix.ENOTSUP, published: true},
		{name: "fallback keeps existing name", renameErr: unix.EINVAL, existing: true},
		{name: "other rename failure", renameErr: unix.EXDEV},
		{name: "no hard links either", renameErr: unix.ENOTSUP, linkErr: unix.ENOTSUP, published: true},
		{name: "last fallback keeps existing name", renameErr: unix.ENOTSUP, linkErr: unix.EOPNOTSUPP, existing: true},
		{name: "last fallback removes its claim", renameErr: unix.ENOTSUP, linkErr: unix.ENOTSUP, noStage: true},
		{name: "other link failure", renameErr: unix.ENOTSUP, linkErr: unix.EACCES},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			if !tc.noStage {
				require.NoError(t, os.WriteFile(filepath.Join(dir, "stage"), []byte("copy"), 0o600))
			}
			if tc.existing {
				require.NoError(t, os.WriteFile(filepath.Join(dir, "photo.jpg"), []byte("edited"), 0o600))
			}
			handle, err := os.Open(dir)
			require.NoError(t, err)
			defer func() { require.NoError(t, handle.Close()) }()
			err = publishRootNoReplace(handle, "stage", handle, "photo.jpg", func(_ int, old string, _ int, target string) error {
				return &os.LinkError{Op: "renameat2", Old: old, New: target, Err: tc.renameErr}
			}, func(source int, old string, destination int, target string, flags int) error {
				if tc.linkErr != nil {
					return tc.linkErr
				}
				return unix.Linkat(source, old, destination, target, flags)
			})
			content, readErr := os.ReadFile(filepath.Join(dir, "photo.jpg"))
			switch {
			case tc.published:
				require.NoError(t, err)
				require.NoError(t, readErr)
				require.Equal(t, "copy", string(content))
			case tc.existing:
				require.ErrorIs(t, err, os.ErrExist)
				require.Equal(t, "edited", string(content))
			default:
				require.ErrorIs(t, err, tc.renameErr)
				if tc.noStage {
					require.ErrorIs(t, err, unix.ENOENT)
				}
				require.ErrorIs(t, readErr, os.ErrNotExist)
			}
		})
	}
}
