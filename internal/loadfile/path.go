package loadfile

import (
	"errors"
	"strings"

	"go.kenn.io/docbank/internal/canonical"
)

var ErrUnsafeReference = errors.New("package_reference_unsafe: load-file reference escapes the approved root")

func splitVolumePrefix(path string, volumes map[string]Volume) (string, string) {
	if _, err := portablePackagePath(path); err != nil {
		return "", path
	}
	first, rest, found := strings.Cut(path, "/")
	if _, ok := volumes[first]; found && ok {
		return first, rest
	}
	return "", path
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
