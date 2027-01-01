package corestore

import (
	"strconv"
	"strings"
)

// ParseSuffix reports which candidate ordinal name is for the given
// base/ext, if any: base+ext -> 1, "base (n)"+ext -> n.
func ParseSuffix(name, base, ext string) (int, bool) {
	if name == base+ext {
		return 1, true
	}
	if !strings.HasPrefix(name, base+" (") || !strings.HasSuffix(name, ")"+ext) {
		return 0, false
	}
	inner := name[len(base)+2 : len(name)-len(ext)-1]
	n, err := strconv.Atoi(inner)
	if err != nil || n < 2 {
		return 0, false
	}
	return n, true
}
