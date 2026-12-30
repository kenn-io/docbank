package backupapp

import (
	"errors"

	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/home"
)

// RepositoryOverlapsVault reports whether the backup folder repo is not
// separate from the vault at root: one holds the other, or repo and the vault's
// blob folder or a filesystem blob store do, under any spelling or link. A blob
// folder that can't be checked, such as one on a drive that isn't connected,
// doesn't count, so that it can't stop backups elsewhere.
func RepositoryOverlapsVault(repo, root string, bindings map[string]config.StoreBindingConfig) (bool, error) {
	if err := ValidateDisjointRoots(repo, root); err != nil {
		if errors.Is(err, ErrRestoreTargetOverlap) {
			return true, nil
		}
		return false, err
	}
	folders := []string{(home.Layout{Root: root}).BlobsDir()}
	for _, binding := range bindings {
		if binding.Kind == restoreStoreKindFilesystem {
			folders = append(folders, binding.Path)
		}
	}
	for _, folder := range folders {
		if errors.Is(ValidateDisjointRoots(repo, folder), ErrRestoreTargetOverlap) {
			return true, nil
		}
	}
	return false, nil
}
