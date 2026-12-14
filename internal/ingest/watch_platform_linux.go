//go:build linux

package ingest

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

type watchMount uint64

func watchMetadataForFile(file *os.File, _ fs.FileInfo) (watchMount, watchFileIdentity, error) {
	var stat unix.Statx_t
	err := unix.Statx(int(file.Fd()), "", unix.AT_EMPTY_PATH|unix.AT_STATX_DONT_SYNC,
		unix.STATX_MNT_ID|unix.STATX_INO|unix.STATX_BTIME, &stat)
	if err != nil {
		return 0, watchFileIdentity{}, fmt.Errorf("reading reliable mount identity: %w", err)
	}
	if stat.Mask&unix.STATX_MNT_ID == 0 {
		return 0, watchFileIdentity{}, errors.New("kernel did not provide a reliable mount identity")
	}
	mount := watchMount(stat.Mnt_id)
	return mount, watchIdentityFromStatx(mount, stat), nil
}
func watchIdentityFromStatx(mount watchMount, stat unix.Statx_t) watchFileIdentity {
	identity := watchFileIdentity{object: watchObjectKey{mount: mount}}
	if stat.Mask&unix.STATX_INO != 0 {
		identity.object.file = stat.Ino
	}
	if stat.Mask&(unix.STATX_INO|unix.STATX_BTIME) == unix.STATX_INO|unix.STATX_BTIME {
		identity.birth = validWatchBirth(stat.Btime.Sec, int64(stat.Btime.Nsec))
	}
	return identity
}

func watchMountForFile(file *os.File) (watchMount, error) {
	info, err := file.Stat()
	if err != nil {
		return 0, err
	}
	mount, _, err := watchMetadataForFile(file, info)
	return mount, err
}
func (mount watchMount) same(other watchMount) bool { return mount == other }

func transientWatchObservationError(err error) bool {
	return errors.Is(err, fs.ErrNotExist)
}

func fileChangeTime(_ *os.File, info fs.FileInfo) int64 {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0
	}
	return stat.Ctim.Nano()
}

// A bind mount may cover a single file. Stat it relative to the pinned
// directory without opening any file contents during preview.
func memoryLeafOnMount(ctx context.Context, dir *os.File, name string, _ fs.FileInfo, mount watchMount) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	var st unix.Statx_t
	if err := unix.Statx(int(dir.Fd()), name, unix.AT_SYMLINK_NOFOLLOW|unix.AT_STATX_DONT_SYNC, unix.STATX_MNT_ID|unix.STATX_TYPE, &st); err != nil {
		return false, fmt.Errorf("checking Memory entry mount: %w", err)
	}
	if st.Mask&unix.STATX_MNT_ID == 0 || st.Mask&unix.STATX_TYPE == 0 {
		return false, errors.New("missing Memory entry mount or type")
	}
	return mount.same(watchMount(st.Mnt_id)) && st.Mode&unix.S_IFMT == unix.S_IFREG, nil
}

// A bind mount can place a protected descendant at the source root with
// no common ancestor visible to PathsOverlap. Fail closed on ambiguous
// aliases instead of scanning an unrelated backup or another watch.
func previewRootsOverlap(ctx context.Context, source, protected string) (bool, error) {
	if overlap, err := PathsOverlap(ctx, source, protected); overlap || err != nil {
		return overlap, err
	}
	var a, b unix.Statx_t
	for _, target := range []struct {
		name string
		stat *unix.Statx_t
	}{{source, &a}, {protected, &b}} {
		if err := unix.Statx(unix.AT_FDCWD, target.name, unix.AT_STATX_DONT_SYNC, unix.STATX_MNT_ID, target.stat); err != nil {
			return false, fmt.Errorf("checking preview root mount: %w", err)
		}
		if target.stat.Mask&unix.STATX_MNT_ID == 0 {
			return false, errors.New("missing preview root mount identity")
		}
	}
	return a.Dev_major == b.Dev_major && a.Dev_minor == b.Dev_minor && a.Mnt_id != b.Mnt_id, nil
}
