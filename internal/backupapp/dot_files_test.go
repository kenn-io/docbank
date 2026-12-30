package backupapp_test

import (
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/backupapp"
	"go.kenn.io/kit/backup"
)

// macOS adds a "._" file beside every file it copies to an exFAT drive.
func TestRepositoryWithAppleDoubleFilesStaysUsable(t *testing.T) {
	fixture := newArchiveFixture(t)
	repo := newBackupRepo(t)
	first := mustBackup(t, repo, "test-version", fixture.metadata, fixture.blobs, backup.CreateOptions{})

	var copied []string
	require.NoError(t, filepath.WalkDir(repo.Path(), func(path string, _ fs.DirEntry, err error) error {
		if err == nil && path != repo.Path() {
			copied = append(copied, path)
		}
		return err
	}))
	for _, path := range copied {
		companion := filepath.Join(filepath.Dir(path), "._"+filepath.Base(path))
		require.NoError(t, os.WriteFile(companion, []byte("\x00\x05\x16\x07 synthetic"), 0o600))
	}

	second := mustBackup(t, repo, "test-version", fixture.metadata, fixture.blobs, backup.CreateOptions{})
	snapshots, err := repo.ListSnapshots()
	require.NoError(t, err)
	require.Len(t, snapshots, 2)
	assert.ElementsMatch(t, []string{first.SnapshotID, second.SnapshotID},
		[]string{snapshots[0].SnapshotID, snapshots[1].SnapshotID})
	mustRestoreBackup(t, repo, "test-version", backup.RestoreOptions{
		TargetDir: filepath.Join(t.TempDir(), "restored"),
	})
	_, err = backup.Prune(t.Context(), repo, backupapp.New("test-version"), backup.PruneOptions{})
	require.NoError(t, err)
}
