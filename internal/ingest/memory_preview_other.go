//go:build !linux

package ingest

import "context"

// PathsOverlap compares resolved paths and filesystem identities along
// both ancestor chains, including case-insensitive and symlink aliases.
func previewRootsOverlap(ctx context.Context, source, protected string) (bool, error) {
	return PathsOverlap(ctx, source, protected)
}
