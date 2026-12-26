package vaultrecord

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// NormalizeName NFC-normalizes name and validates it for use as a node name.
// Names are stored as given (post-NFC) and compared case-sensitively.
func NormalizeName(name string) (string, error) {
	if !utf8.ValidString(name) {
		return "", fmt.Errorf("%w: name is not valid UTF-8", ErrInvalidName)
	}
	name = norm.NFC.String(name)
	switch {
	case name == "":
		return "", fmt.Errorf("%w: empty", ErrInvalidName)
	case name == "." || name == "..":
		return "", fmt.Errorf("%w: %q", ErrInvalidName, name)
	case strings.ContainsAny(name, "/\x00"):
		return "", fmt.Errorf("%w: %q contains '/' or NUL", ErrInvalidName, name)
	}
	return name, nil
}

// SplitSuffix splits a name into (base, ext) for collision suffixing.
// The extension is the final dot-segment; a leading dot (dotfile) is part
// of the base.
func SplitSuffix(name string) (base, ext string) {
	i := strings.LastIndex(name, ".")
	if i <= 0 {
		return name, ""
	}
	return name[:i], name[i:]
}

// SuffixedName renders the nth collision candidate: n==1 is the original
// name, n>=2 appends " (n)" before the extension.
func SuffixedName(base, ext string, n int) string {
	if n == 1 {
		return base + ext
	}
	return fmt.Sprintf("%s (%d)%s", base, n, ext)
}
