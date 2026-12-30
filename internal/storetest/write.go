package storetest

import (
	"strings"
)

// FakeHash returns a deterministic 64-char hex-looking hash for tests.
func FakeHash(seed string) string {
	return strings.Repeat("0", 64-len(seed)) + seed
}
