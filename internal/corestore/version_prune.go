package corestore

import (
	"fmt"
	"strings"
)

// NumberedPlaceholders: Numbered parameters can be reused by each arm of a UNION on both engines.
func NumberedPlaceholders(count, offset int) string {
	values := make([]string, count)
	for i := range values {
		values[i] = fmt.Sprintf("$%d", offset+i+1)
	}
	return strings.Join(values, ",")
}
