package blob

import (
	"os"

	"go.kenn.io/docbank/internal/nofollow"
)

// OpenNoFollow opens a regular file without following a link in its final
// component.
func OpenNoFollow(path string) (*os.File, error) { return nofollow.Open(path) }
