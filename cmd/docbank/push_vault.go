package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"

	"go.kenn.io/docbank/internal/home"
	"go.kenn.io/docbank/internal/ingest"
)

// leaveOutLocalVault makes a push skip the vault on this computer, which holds
// its own API key, and refuses a push from inside it.
func leaveOutLocalVault(scanner *ingest.FolderScanner, source string) error {
	layout, err := home.Resolve()
	if err != nil {
		return fmt.Errorf("finding the local vault: %w", err)
	}
	info, err := os.Stat(layout.Root)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("checking the local vault: %w", err)
	}
	inside, err := layout.ContainsDirectory(source)
	if err != nil {
		return fmt.Errorf("checking push folder: %w", err)
	}
	if inside {
		return fmt.Errorf("push folder %s is inside the local vault %s", source, layout.Root)
	}
	scanner.SkipDir = info
	return nil
}
