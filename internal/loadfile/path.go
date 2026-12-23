package loadfile

import (
	"errors"
	"strings"

	"go.kenn.io/docbank/internal/canonical"
)

var ErrUnsafeReference = errors.New("package_reference_unsafe: load-file reference escapes the approved root")

// NormalizeVolumePrefix makes a delivery-relative page path relative to its declared volume.
func (image *ImageRef) NormalizeVolumePrefix() {
	first, rest, found := strings.Cut(image.RelPath, "/")
	if found && first == image.Volume {
		if _, err := portablePackagePath(first); err == nil {
			image.RelPath = rest
		}
	}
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
