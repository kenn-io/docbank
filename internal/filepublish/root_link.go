//go:build linux || darwin

package filepublish

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// publishRootNoReplace falls back to a hard link where the filesystem rejects
// no-replace renames, as NFS and some FUSE mounts do. A link also refuses to
// replace an existing name; RootStage.Cleanup removes the stage name.
// Drives such as exFAT on macOS have neither, and get publishOverReservation.
func publishRootNoReplace(source *os.File, name string, destination *os.File, target string,
	rename func(int, string, int, string) error, link func(int, string, int, string, int) error,
) error {
	err := rename(int(source.Fd()), name, int(destination.Fd()), target)
	if !errors.Is(err, unix.EINVAL) && !errors.Is(err, unix.ENOSYS) && !errors.Is(err, unix.ENOTSUP) {
		return err
	}
	linkErr := link(int(source.Fd()), name, int(destination.Fd()), target, 0)
	if linkErr == nil {
		return nil
	}
	err = errors.Join(err, &os.LinkError{Op: "linkat", Old: name, New: target, Err: linkErr})
	// errors.ErrUnsupported matches ENOSYS, ENOTSUP and EOPNOTSUPP.
	if !errors.Is(linkErr, errors.ErrUnsupported) {
		return err
	}
	if reservedErr := publishOverReservation(source, name, destination, target); reservedErr != nil {
		return errors.Join(err, reservedErr)
	}
	return nil
}

// publishOverReservation claims target by creating it empty, which fails if the
// name exists, then renames the stage over that empty file. It never replaces a
// file that existed before the claim. It is weaker than the other two ways: a
// crash in between leaves an empty file at target, and anything another program
// writes to the claimed name before the rename is replaced.
func publishOverReservation(source *os.File, name string, destination *os.File, target string) error {
	fd, err := unix.Openat(int(destination.Fd()), target,
		unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return &os.PathError{Op: "openat", Path: target, Err: err}
	}
	reserved := os.NewFile(uintptr(fd), target)
	defer func() { _ = reserved.Close() }()
	err = unix.Renameat(int(source.Fd()), name, int(destination.Fd()), target)
	if err == nil {
		return nil
	}
	err = &os.LinkError{Op: "renameat", Old: name, New: target, Err: err}
	// Remove the claim only while the name still holds the empty file made here.
	var held, named unix.Stat_t
	if statErr := unix.Fstat(fd, &held); statErr != nil {
		return errors.Join(err, statErr)
	}
	if statErr := unix.Fstatat(int(destination.Fd()), target, &named, unix.AT_SYMLINK_NOFOLLOW); statErr != nil {
		return errors.Join(err, statErr)
	}
	if held.Dev == named.Dev && held.Ino == named.Ino && named.Size == 0 {
		err = errors.Join(err, unix.Unlinkat(int(destination.Fd()), target, 0))
	}
	return err
}
