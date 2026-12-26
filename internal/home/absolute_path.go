package home

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
)

// AbsolutePath makes a path that a person wrote absolute without changing which
// file it names. The system follows "link" before it applies the ".." in
// "link/../x", but filepath.Abs removes both as text. Windows also removes them
// as text, so there the result is the same.
func AbsolutePath(path string) (string, error) {
	const separator = string(filepath.Separator)
	if runtime.GOOS == "windows" || !slices.Contains(strings.Split(path, separator), "..") {
		return filepath.Abs(path)
	}
	if !filepath.IsAbs(path) {
		folder, err := os.Getwd()
		if err != nil {
			return "", err
		}
		path = folder + separator + path
	}
	current := separator
	for part := range strings.SplitSeq(path, separator) {
		switch part {
		case "", ".":
		case "..":
			// A folder that doesn't exist yet can't be a link.
			if _, err := os.Lstat(current); !errors.Is(err, fs.ErrNotExist) {
				resolved, err := filepath.EvalSymlinks(current)
				if err != nil {
					return "", fmt.Errorf("following %q before \"..\": %w", current, err)
				}
				if info, err := os.Stat(resolved); err != nil || !info.IsDir() {
					return "", fmt.Errorf("following %q before \"..\": not a folder", current)
				}
				current = resolved
			}
			current = filepath.Dir(current)
		default:
			current = filepath.Join(current, part)
		}
	}
	return current, nil
}
