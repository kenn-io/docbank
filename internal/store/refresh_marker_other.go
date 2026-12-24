//go:build !windows

package store

import (
	"context"
	"os"
)

func readRefreshMarker(_ context.Context, path string) ([]byte, error) {
	return os.ReadFile(path)
}
