//go:build !windows

package home

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

// OpenConfig checks and tightens the same file that the caller will read.
func OpenConfig(path string) (*os.File, error) {
	// A named pipe must not block startup before we can check the file type.
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err == nil {
		stat, ok := info.Sys().(*syscall.Stat_t)
		privateMode := info.Mode() & 0o600
		switch {
		case !info.Mode().IsRegular():
			err = fmt.Errorf("%s must be a regular file", path)
		case !ok || int(stat.Uid) != os.Geteuid():
			err = fmt.Errorf("%s must belong to the current user", path)
		case info.Mode().Perm()&0o022 != 0:
			err = fmt.Errorf("%s must not be writable by group or others", path)
		case info.Mode() != privateMode:
			err = f.Chmod(privateMode)
		}
	}
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

func secureOptionalConfig(path string) error {
	f, err := OpenConfig(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return f.Close()
}
