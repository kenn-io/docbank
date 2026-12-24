package store

import (
	"context"
	"fmt"
	"io"
	"os"

	"golang.org/x/sys/windows"

	"go.kenn.io/docbank/internal/winsecurity"
)

// readRefreshMarker shares delete access so a concurrent atomic replacement's
// rename handle can coexist with this reader, in either order.
func readRefreshMarker(_ context.Context, path string) ([]byte, error) {
	extended, err := winsecurity.ExtendedLengthPath(path)
	if err != nil {
		return nil, fmt.Errorf("resolving refresh marker path: %w", err)
	}
	name, err := windows.UTF16PtrFromString(extended)
	if err != nil {
		return nil, fmt.Errorf("encoding refresh marker path: %w", err)
	}
	handle, err := windows.CreateFile(name, windows.GENERIC_READ,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	file := os.NewFile(uintptr(handle), path)
	defer func() { _ = file.Close() }()
	return io.ReadAll(file)
}
