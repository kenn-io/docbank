//go:build linux

package filepublish

import (
	"os"

	"golang.org/x/sys/unix"
)

func renameRootNoReplace(source *os.File, name string, destination *os.File, target string) error {
	return publishRootNoReplace(source, name, destination, target, renameAtNoReplace, unix.Linkat)
}
