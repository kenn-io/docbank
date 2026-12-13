//go:build !windows

package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestSecretRejectsFIFOWithoutOpeningAStream(t *testing.T) {
	clearServerEnvironment(t)
	path := filepath.Join(privateSecretDir(t), "fifo")
	require.NoError(t, unix.Mkfifo(path, 0o600))
	t.Setenv("DOCBANK_API_KEY_FILE", path)
	_, err := Load(t.TempDir())
	require.Error(t, err)
}

func TestSecretFileOwnershipModesAndSymlinks(t *testing.T) {
	clearServerEnvironment(t)
	for _, mode := range []os.FileMode{0o400, 0o600, 0o644, 0o640, 0o440, 0o700} {
		t.Run(mode.String(), func(t *testing.T) {
			path := filepath.Join(privateSecretDir(t), "key")
			require.NoError(t, os.WriteFile(path, []byte("synthetic-key"), 0o600))
			require.NoError(t, os.Chmod(path, mode))
			t.Setenv("DOCBANK_API_KEY_FILE", path)
			_, _, err := EnvironmentSecret("DOCBANK_API_KEY")
			if mode == 0o400 || mode == 0o600 {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}
	path := filepath.Join(privateSecretDir(t), "key")
	require.NoError(t, os.WriteFile(path, []byte("synthetic-key"), 0o600))
	link := filepath.Join(privateSecretDir(t), "link")
	require.NoError(t, os.Symlink(path, link))
	t.Setenv("DOCBANK_API_KEY_FILE", link)
	key, _, err := EnvironmentSecret("DOCBANK_API_KEY")
	require.NoError(t, err)
	require.Equal(t, "synthetic-key", key)
}

func TestPDFPasswordsHomePathFollowsSymlinkBeforeParent(t *testing.T) {
	clearServerEnvironment(t)
	home, other, root := privateSecretDir(t), privateSecretDir(t), t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(other, "sub"), 0o700))
	require.NoError(t, os.Symlink(filepath.Join(other, "sub"), filepath.Join(home, "link")))
	require.NoError(t, os.WriteFile(filepath.Join(other, "passwords"), []byte("synthetic\n"), 0o600))
	t.Setenv("HOME", home)
	require.NoError(t, os.WriteFile(filepath.Join(root, "config.toml"),
		[]byte("[media]\npdf_passwords_file='~/link/../passwords'\n"), 0o600))
	cfg, err := Load(root)
	require.NoError(t, err)
	got, err := ReadPDFPasswords(cfg.Media.PDFPasswordsFile)
	require.NoError(t, err)
	require.Equal(t, []string{"synthetic"}, got)
}

// Relative paths are joined lexically: "link/.." names the root, even when link
// is a symlink to a directory elsewhere.
func TestRelativeSecretPathsCleanParentLexically(t *testing.T) {
	clearServerEnvironment(t)
	base := privateSecretDir(t)
	t.Chdir(base)
	require.NoError(t, os.MkdirAll(filepath.Join("other", "sub"), 0o700))
	require.NoError(t, os.Mkdir("root", 0o700))
	require.NoError(t, os.Symlink(filepath.Join(base, "other", "sub"), filepath.Join("root", "link")))
	for _, name := range []string{"passwords", "key"} {
		require.NoError(t, os.WriteFile(filepath.Join("other", name), []byte("synthetic-target"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join("root", name), []byte("synthetic-lexical"), 0o600))
	}
	require.NoError(t, os.WriteFile(filepath.Join("root", "config.toml"),
		[]byte("[media]\npdf_passwords_file='link/../passwords'\n"), 0o600))

	cfg, err := Load("root")
	require.NoError(t, err)
	passwords, err := ReadPDFPasswords(cfg.Media.PDFPasswordsFile)
	require.NoError(t, err)
	require.Equal(t, []string{"synthetic-lexical"}, passwords)

	passwords, err = ReadPDFPasswords("root/link/../passwords")
	require.NoError(t, err)
	require.Equal(t, []string{"synthetic-lexical"}, passwords)

	kata := KataConfig{Enabled: true, Endpoint: "https://kata.example.com", APIKeyFile: "link/../key"}
	connection, err := kata.Resolve("root")
	require.NoError(t, err)
	require.Equal(t, "synthetic-lexical", connection.APIKey)
}
