package loadfile

import (
	"errors"
	"strings"

	"go.kenn.io/docbank/internal/canonical"
)

var ErrUnsafeReference = errors.New("package_reference_unsafe: load-file reference escapes the approved root")

// slashPath writes a load-file path with forward slashes and without leading
// "./" segments, which only name the folder the path is already relative to.
// portablePackagePath still refuses every other dot segment.
func slashPath(value string) string {
	value = strings.ReplaceAll(value, `\`, "/")
	for strings.HasPrefix(value, "./") {
		value = value[len("./"):]
	}
	return value
}

// Only use the stripped path when the first folder names a declared volume.
func splitVolumePath(path string) (string, string, bool) {
	first, rest, found := strings.Cut(strings.TrimPrefix(path, "/"), "/")
	if strings.HasPrefix(path, "/") && strings.Contains(first, ":") {
		return "", "", false
	}
	return first, rest, found && first != "" && first != "." && first != ".."
}

func portablePackagePath(value string) (string, error) {
	value = strings.ReplaceAll(value, `\`, "/")
	if value == "" || strings.HasPrefix(value, "/") || strings.ContainsAny(value, ":\x00") {
		return "", ErrUnsafeReference
	}
	for part := range strings.SplitSeq(value, "/") {
		if part == "" || part == "." || part == ".." || strings.HasSuffix(part, ".") || strings.HasSuffix(part, " ") {
			return "", ErrUnsafeReference
		}
		if canonical.IsWindowsDeviceName(part) {
			return "", ErrUnsafeReference
		}
	}
	return value, nil
}
