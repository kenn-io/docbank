package vaultrecord

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// Tag is one stable organization label. Name is mutable; ID is permanent and
// never reused. AssignmentCount is the current number of tagged nodes.
type Tag struct {
	ID              string
	Name            string
	Revision        int64
	AssignmentCount int
}

// NormalizeTagName validates and NFC-normalizes a user-facing tag name.
// Names are compared case-sensitively and may contain spaces or '/'.
func NormalizeTagName(name string) (string, error) {
	if !utf8.ValidString(name) {
		return "", fmt.Errorf("%w: name is not valid UTF-8", ErrInvalidTag)
	}
	name = norm.NFC.String(name)
	if name == "" {
		return "", fmt.Errorf("%w: empty", ErrInvalidTag)
	}
	if strings.ContainsFunc(name, unicode.IsControl) {
		return "", fmt.Errorf("%w: contains a control character", ErrInvalidTag)
	}
	return name, nil
}
