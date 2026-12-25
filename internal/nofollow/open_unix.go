//go:build unix

package nofollow

import (
	"os"
	"syscall"
)

// Open opens path refusing to traverse a final-component symlink,
// so a classified or hash-addressed file is the file that gets read even if
// it was swapped for a symlink in between. O_NONBLOCK keeps a swapped-in
// FIFO from hanging the open; it has no effect on regular-file I/O
// afterwards.
func Open(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
}
