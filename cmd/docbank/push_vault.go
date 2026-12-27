package main

import (
	"fmt"
	"path/filepath"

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
	// The check walks up through the parents, so a relative source needs its full path.
	source, err = filepath.Abs(source)
	if err != nil {
		return fmt.Errorf("checking push folder: %w", err)
	}
	inside, err := layout.ContainsDirectory(source)
	if err != nil {
		return fmt.Errorf("checking push folder: %w", err)
	}
	if inside {
		return fmt.Errorf("push folder %s is inside the local vault %s", source, layout.Root)
	}
	// A vault set up later, while --watch runs, must stay out too.
	scanner.SkipDir = layout.Root
	return nil
}
