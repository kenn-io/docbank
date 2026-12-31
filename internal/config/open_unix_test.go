//go:build !windows

package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/home"
)

func TestStartupConfigPermissions(t *testing.T) {
	clearServerEnvironment(t)
	for name, start := range map[string]func(string) error{
		"load":   func(root string) error { _, err := Load(root); return err },
		"ensure": func(root string) error { return (home.Layout{Root: root}).Ensure() },
	} {
		for _, kind := range []string{"symlink", "directory", "group writable", "other writable", "foreign owner", "readable", "read only"} {
			t.Run(name+"/"+kind, func(t *testing.T) {
				root := t.TempDir()
				path := filepath.Join(root, "config.toml")
				switch kind {
				case "symlink":
					target := filepath.Join(root, "target")
					require.NoError(t, os.WriteFile(target, nil, 0600))
					require.NoError(t, os.Symlink(target, path))
				case "directory":
					require.NoError(t, os.Mkdir(path, 0700))
				default:
					require.NoError(t, os.WriteFile(path, []byte("[server]\napi_key='synthetic'\n"), 0600))
					if kind == "foreign owner" {
						if os.Geteuid() != 0 {
							t.Skip("changing the file owner requires root")
						}
						require.NoError(t, os.Chown(path, 1, -1))
					}
					require.NoError(t, os.Chmod(path, map[string]os.FileMode{
						"group writable": 0660, "other writable": 0602, "foreign owner": 0644, "readable": 0644, "read only": 0400,
					}[kind]))
				}
				err := start(root)
				want := map[string]os.FileMode{"readable": 0600, "read only": 0400}[kind]
				if want == 0 {
					require.Error(t, err)
					return
				}
				require.NoError(t, err)
				info, err := os.Stat(path)
				require.NoError(t, err)
				require.Equal(t, want, info.Mode().Perm())
			})
		}
	}
}
